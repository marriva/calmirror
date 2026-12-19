// Package web is calmirror's admin UI: a small server-rendered shell with no
// build step and no JavaScript framework, so the whole program stays one Go
// binary and the mirror's operator gets a page that works on any browser.
//
// The shell is deliberately thin. It reads accounts.json and status.json from
// disk on every request — the engine is the only writer of both, and a cached
// copy in the web server would be one more thing that can go stale after a run.
// Rendering goes through html/template, which escapes every value it prints:
// event titles and error texts reach the page, and neither may become markup.
//
// Authentication is HTTP basic auth, and only when the listener is reachable
// from other hosts (config.RequiresAuth). A loopback listener is not asked for
// a password: the UI is then as private as the machine. /livez and /healthz are
// the public routes in every case: a container healthcheck and a monitoring
// probe cannot carry credentials, and neither route reveals a secret.
//
// CSRF protection is a signed same-site cookie. On a page render the server
// puts a random nonce in a SameSite=Lax, HttpOnly cookie and prints
// HMAC-SHA256(secret, nonce) into the page (a hidden form field in every form,
// and a meta tag for this shell's tests and future no-JS pages). A POST must
// carry that token back, in the csrf_token form field or the X-CSRF-Token
// header, together with the cookie it was derived from. There is no server-side
// token store: the signature binds the token to the cookie, so a restart only
// makes the browser pick up a fresh nonce. The secret is generated per process
// and never leaves it.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/config"
	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/logbuf"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/timezone"
)

const (
	// csrfCookieName holds the nonce a token is signed with,
	// csrfFieldName and csrfHeaderName are the two places a form may carry the
	// token back. Every form rendered by this package uses the field.
	csrfCookieName = "calmirror_csrf"
	csrfFieldName  = "csrf_token"
	csrfHeaderName = "X-CSRF-Token"

	// overdueIntervals is how many rule intervals may pass without a successful
	// run before the status page raises the "overdue" banner.
	overdueIntervals = 3

	// fallbackInterval is only used when a rule and the config both leave the
	// interval empty; config.Load already applies a default.
	fallbackInterval = 10 * time.Minute

	// passwordFileName mirrors config's default when Auth.PasswordFile is empty,
	// so a Config built by hand behaves like one loaded from config.yaml.
	passwordFileName = "ui.pass"

	// realm is the basic auth realm shown by browsers.
	realm = "calmirror"
)

//go:embed templates/*.html
var templateFiles embed.FS

// templates is parsed once at startup. A template that does not parse is a
// build defect, not a runtime condition, so it fails immediately.
var templates = template.Must(template.ParseFS(templateFiles, "templates/*.html"))

// RuleRunner is the engine surface the admin screens need: one run of one rule
// (dry or real), the server-computed deletion candidate list, the operator's
// one-shot approval of it, and the rebuild of one rule's memory. *engine.Runner
// is what production passes; the tests pass a stand-in so the 409 for a second
// concurrent run, the 400 for a foreign confirmation hash and the restart exit
// need no real calendars and no real process death.
type RuleRunner interface {
	Run(ctx context.Context, ruleID string, dry bool) (engine.Result, error)
	Candidates(ctx context.Context, ruleID string) ([]engine.Candidate, error)
	ConfirmDelete(ctx context.Context, ruleID, runID, listHash string) error
	RuleCopies(ctx context.Context, ruleID string) ([]engine.Candidate, error)
	DeleteRuleCopies(ctx context.Context, ruleID, runID, listHash string) (engine.Result, error)
	Rebuild(ctx context.Context, ruleID string) error
}

// Deps is what the server needs from the rest of calmirror. Config and Store are
// required; the rest has a sensible default.
type Deps struct {
	// Config carries the listener address (which decides whether auth is
	// required), the data directory, the time zone and the auth settings.
	Config *config.Config
	// Store is the open accounts file. Its directory lock stays with the
	// caller; the web server never closes it.
	Store *store.Store
	// Log receives operational messages. Defaults to slog.Default().
	Log *slog.Logger
	// Logs is the in-memory tail served at /logs. nil serves an empty page.
	Logs *logbuf.Buffer
	// ClientFor builds the CalDAV client of one connection for the accounts
	// screen and for the collection snapshot. nil uses caldavkit.New with the
	// connection's URL, username and password: the default is what production
	// uses, and a test can point it at an httptest server through the
	// connection's URL too.
	ClientFor func(conn store.Connection) (*caldavkit.Client, error)
	// Runner performs a rule's run for the "Run now" and "Dry run"
	// buttons, and backs the operational screens: the deletion candidates, the
	// confirmation of one list, and the state rebuild. nil hides the run buttons
	// and makes those routes a clean error: the editor still works, only work
	// that needs the engine does not.
	Runner RuleRunner
	// Exit ends the process after POST /admin/restart has answered. nil means
	// os.Exit. It is a field, not a direct call, so a test can assert the exit
	// code without killing the test binary.
	Exit func(code int)
	// Version is shown on the page and in /healthz.
	Version string
	// Now is the clock. Defaults to time.Now.
	Now func() time.Time
	// StartedAt is what /healthz reports. Zero means "when New was called".
	StartedAt time.Time
}

// Server serves the admin UI. It is immutable after New, so one value serves
// concurrent requests.
type Server struct {
	cfg       *config.Config
	store     *store.Store
	log       *slog.Logger
	logs      *logbuf.Buffer
	version   string
	now       func() time.Time
	startedAt time.Time
	loc       *time.Location
	clientFor func(conn store.Connection) (*caldavkit.Client, error)
	runner    RuleRunner
	exit      func(code int)

	csrfSecret []byte
	handler    http.Handler
}

// New builds the server and its routes.
func New(deps Deps) *Server {
	if deps.Config == nil {
		panic("web: Deps.Config is required")
	}
	if deps.Store == nil {
		panic("web: Deps.Store is required")
	}

	s := &Server{
		cfg:       deps.Config,
		store:     deps.Store,
		log:       deps.Log,
		logs:      deps.Logs,
		version:   deps.Version,
		now:       deps.Now,
		clientFor: deps.ClientFor,
		runner:    deps.Runner,
		exit:      deps.Exit,
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.clientFor == nil {
		s.clientFor = defaultClientFor
	}
	if s.exit == nil {
		s.exit = os.Exit
	}
	s.startedAt = deps.StartedAt
	if s.startedAt.IsZero() {
		s.startedAt = s.now()
	}
	s.loc = locationOr(s.cfg.Timezone, s.log)

	// rand.Text reads from the system CSPRNG and panics if it cannot, which is
	// the only reasonable response to a broken entropy source: without it no
	// CSRF token can be trusted.
	s.csrfSecret = []byte(rand.Text())

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleStatus)
	mux.HandleFunc("GET /livez", s.handleLivez)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /logs", s.handleLogs)
	s.registerConnectionRoutes(mux)
	s.registerRuleRoutes(mux)
	s.registerOpsRoutes(mux)

	// Headers wrap everything, including 401 and 403 responses. Auth comes
	// before CSRF so an unauthenticated POST is answered with 401 rather than a
	// confusing token mismatch.
	s.handler = s.securityHeaders(s.basicAuth(s.csrf(mux)))
	return s
}

// Handler returns the HTTP handler for the whole UI.
func (s *Server) Handler() http.Handler { return s.handler }

// securityHeaders sets the two headers every response carries. nosniff stops a
// browser from guessing at a content type, and no-referrer keeps calmirror's
// address out of the links the page points at.
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// basicAuth enforces the configured password whenever the listener is reachable
// from other hosts. Comparison is constant time for both fields: a wrong
// username and a wrong password take the same path.
func (s *Server) basicAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.RequiresAuth() || publicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		user, password, ok := r.BasicAuth()
		if ok && s.correctCredentials(user, password) {
			next.ServeHTTP(w, r)
			return
		}
		s.log.Debug("rejecting unauthenticated request", "path", r.URL.Path)
		w.Header().Set("WWW-Authenticate", `Basic realm="`+realm+`"`)
		http.Error(w, "Authentication required: username and password from auth.password_file.", http.StatusUnauthorized)
	})
}

// publicPath reports whether path is served without basic auth. /livez is the
// container healthcheck and /healthz is the machine-readable status: a probe
// cannot carry credentials, and both routes hold only version, timestamps and
// counters — no secrets.
func publicPath(path string) bool {
	return path == "/livez" || path == "/healthz"
}

// correctCredentials reports whether user and password are the configured pair.
// The password file is read per request, so a rotated password takes effect
// without a restart.
func (s *Server) correctCredentials(user, password string) bool {
	wantUser := s.cfg.Auth.User
	if wantUser == "" {
		s.log.Error("auth is required but auth.user is empty: nobody can sign in")
		return false
	}
	wantPassword, err := s.readPassword()
	if err != nil {
		s.log.Warn("cannot read the admin password", "err", err)
		return false
	}

	// Both comparisons run before the result is combined; a short-circuit would
	// make a wrong username measurably cheaper than a wrong password.
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(wantUser)) == 1
	passwordOK := subtle.ConstantTimeCompare([]byte(password), wantPassword) == 1
	return userOK && passwordOK
}

// readPassword reads the admin password. A trailing newline is dropped, because
// an operator who writes the file with echo does not mean it to be part of the
// secret; no other whitespace is touched.
func (s *Server) readPassword() ([]byte, error) {
	path := s.cfg.Auth.PasswordFile
	if path == "" {
		path = filepath.Join(s.cfg.DataDir, passwordFileName)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	password := bytes.TrimRight(raw, "\r\n")
	if len(password) == 0 {
		return nil, fmt.Errorf("password file %s is empty", path)
	}
	return password, nil
}

// csrf rejects every unsafe request that does not carry the token the page was
// rendered with. It runs for all routes so a future POST cannot be added
// without passing through it.
func (s *Server) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			next.ServeHTTP(w, r)
			return
		}

		if err := r.ParseForm(); err != nil {
			http.Error(w, "Failed to read form data.", http.StatusBadRequest)
			return
		}
		token := r.PostFormValue(csrfFieldName)
		if token == "" {
			token = r.Header.Get(csrfHeaderName)
		}
		if !s.tokenValid(r, token) {
			s.log.Debug("rejecting request with a missing or wrong CSRF token", "path", r.URL.Path)
			http.Error(w, "The form expired or was not submitted from calmirror. Reload the page and try again.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// csrfToken returns the token for the page being rendered, setting the nonce
// cookie when the request does not have one yet. It must be called before the
// response body is written.
func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	nonce := ""
	if cookie, err := r.Cookie(csrfCookieName); err == nil {
		nonce = cookie.Value
	}
	if nonce == "" {
		nonce = rand.Text()
		http.SetCookie(w, &http.Cookie{
			Name:  csrfCookieName,
			Value: nonce,
			Path:  "/",
			// HttpOnly: the token lives in the markup, not in scripts. Secure is
			// not set because calmirror serves plain HTTP on a private network;
			// a TLS-terminating proxy does not need the cookie flag to protect
			// this path.
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
	}
	return s.sign(nonce)
}

// sign derives the token for a nonce. HMAC with a per-process secret means a
// cookie alone is not a token: an attacker who stuffs a known nonce into the
// browser still cannot produce the matching signature.
func (s *Server) sign(nonce string) string {
	mac := hmac.New(sha256.New, s.csrfSecret)
	mac.Write([]byte(nonce))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// tokenValid reports whether token matches the cookie carried by r.
func (s *Server) tokenValid(r *http.Request, token string) bool {
	if token == "" {
		return false
	}
	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || cookie.Value == "" {
		return false
	}
	want := s.sign(cookie.Value)
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

// handleStatus renders GET /: one row per rule with the facts an operator needs
// to decide whether the mirror is healthy.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	st, err := status.Load(s.cfg.DataDir)
	page := statusPageData{
		Version: s.version,
		Now:     s.formatTime(s.now()),
		CSRF:    s.csrfToken(w, r),
	}
	if err != nil {
		// A broken status.json is a fact worth showing, not a reason to fail the
		// page: the rules are still readable and are usually what the operator
		// came for.
		s.log.Warn("status is unreadable, showing rules without it", "err", err)
		page.LoadWarning = "Failed to read status.json: " + err.Error() + ". Showing rules from accounts.json only."
	}
	page.RunID = st.RunID

	accounts := s.store.Accounts()
	for _, rule := range accounts.Rules {
		page.Rules = append(page.Rules, s.viewOf(rule, st.Rules[rule.ID]))
	}
	page.ErrorBanner = errorBanner(page.Rules)

	// Render before writing anything: a template error then becomes a clean 500
	// instead of half a page under a 200.
	var body bytes.Buffer
	if err := templates.ExecuteTemplate(&body, "status.html", page); err != nil {
		s.log.Error("render status page", "err", err)
		http.Error(w, "Failed to render page. See logs for details.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body.Bytes())
}

// viewOf turns one rule and its last status into what the template prints.
func (s *Server) viewOf(rule store.Rule, rs *status.RuleStatus) ruleRow {
	now := s.now()
	interval := s.ruleInterval(rule)
	view := ruleRow{
		ID:             rule.ID,
		Name:           rule.Name,
		Enabled:        rule.Enabled,
		IntervalText:   every(interval),
		SourceSizeText: "no source data",
	}
	if view.Name == "" {
		view.Name = rule.ID
	}
	if rule.Enabled {
		view.StateText = "enabled"
	} else {
		view.StateText = "disabled"
	}
	if rs == nil {
		return view
	}

	view.HasRun = !rs.LastRunAt.IsZero()
	view.LastRun = s.formatTime(rs.LastRunAt)
	if !rs.LastRunAt.IsZero() {
		view.LastRunAgo = ago(now.Sub(rs.LastRunAt))
	}
	view.LastSuccess = s.formatTime(rs.LastSuccessAt)
	if !rs.LastSuccessAt.IsZero() {
		view.LastSuccessAgo = ago(now.Sub(rs.LastSuccessAt))
	}
	view.SourceSizeText = fmt.Sprintf("%d %s in source", rs.SourceSize, plural(rs.SourceSize, "event", "events"))
	view.FailStreak = rs.FailStreak
	view.SuppressedRuns = rs.SuppressedRuns
	view.CountersText = countersText(rs.Counters)
	view.LastError = lastError(rs.Errors)
	view.ErrorCount = len(rs.Errors)

	if rule.Enabled {
		view.Overdue, view.OverdueReason = overdueReason(rs, interval, now)
	}
	return view
}

// overdueReason reports whether a rule has gone too long without a successful
// run, and says it in a sentence a person would say. A rule that never ran is
// not overdue; a rule whose runs all failed is.
func overdueReason(rs *status.RuleStatus, interval time.Duration, now time.Time) (bool, string) {
	switch {
	case rs.LastSuccessAt.IsZero() && rs.LastRunAt.IsZero():
		return false, ""
	case rs.LastSuccessAt.IsZero():
		if rs.FailStreak == 0 {
			return false, ""
		}
		return true, "no successful run yet, and the rule is scheduled " + every(interval)
	case now.Sub(rs.LastSuccessAt) <= overdueIntervals*interval:
		return false, ""
	default:
		return true, "last successful run was " + ago(now.Sub(rs.LastSuccessAt)) +
			", and the rule is scheduled " + every(interval)
	}
}

// ruleInterval is the interval a rule runs on, falling back to the configured
// default. An unparsable value cannot reach this point through config.Load, but
// a hand-built Config is not trusted either.
func (s *Server) ruleInterval(rule store.Rule) time.Duration {
	if parsed, err := time.ParseDuration(rule.Interval); err == nil && parsed > 0 {
		return parsed
	}
	if s.cfg.DefaultInterval > 0 {
		return s.cfg.DefaultInterval
	}
	return fallbackInterval
}

// handleLivez answers "the process is alive" and nothing else. It reads no
// files: a broken status.json or accounts.json must not make a container
// healthcheck restart a process that is working.
func (s *Server) handleLivez(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, "ok\n")
}

// healthRule is one rule in /healthz.
type healthRule struct {
	LastSuccessAt *time.Time `json:"last_success_at"`
	FailStreak    int        `json:"fail_streak"`
	Notified      string     `json:"notified"`
	Errors        int        `json:"errors"`
}

// healthPayload is the /healthz document.
type healthPayload struct {
	Version     string                `json:"version"`
	StartedAt   time.Time             `json:"started_at"`
	Rules       map[string]healthRule `json:"rules"`
	StatusError string                `json:"status_error,omitempty"`
}

// handleHealthz serves the machine-readable status. It is always 200 and, like
// /livez, needs no password: a monitoring probe cannot carry credentials. The
// deadman switch, not this route, decides whether the mirror is healthy, and a
// 503 here would make a monitoring system restart a process that is fine.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	payload := healthPayload{
		Version:   s.version,
		StartedAt: s.startedAt,
		Rules:     make(map[string]healthRule),
	}

	st, err := status.Load(s.cfg.DataDir)
	if err != nil {
		s.log.Warn("status is unreadable, healthz reports rules without it", "err", err)
		payload.StatusError = err.Error()
	}
	for _, rule := range s.store.Accounts().Rules {
		entry := healthRule{}
		if rs := st.Rules[rule.ID]; rs != nil {
			entry.FailStreak = rs.FailStreak
			entry.Notified = rs.Notified
			entry.Errors = len(rs.Errors)
			if !rs.LastSuccessAt.IsZero() {
				lastSuccess := rs.LastSuccessAt
				entry.LastSuccessAt = &lastSuccess
			}
		}
		payload.Rules[rule.ID] = entry
	}

	body, err := json.Marshal(payload)
	if err != nil {
		s.log.Error("encode healthz", "err", err)
		body = []byte(`{}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(append(body, '\n'))
}

// handleLogs serves the in-memory tail of the log as plain text.
func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if s.logs != nil {
		_, _ = io.WriteString(w, s.logs.String())
	}
}

// statusPageData is what status.html renders.
type statusPageData struct {
	Version     string
	Now         string
	CSRF        string
	RunID       string
	LoadWarning string
	// ErrorBanner sums the last run's object errors across the rules and points
	// at the per-rule screens: a run that could not handle objects is not a
	// quiet run, even though it is still a successful one.
	ErrorBanner string
	Rules       []ruleRow
}

// ruleRow is one row of the status table.
type ruleRow struct {
	ID             string
	Name           string
	Enabled        bool
	StateText      string
	IntervalText   string
	HasRun         bool
	LastRun        string
	LastRunAgo     string
	LastSuccess    string
	LastSuccessAgo string
	SourceSizeText string
	FailStreak     int
	SuppressedRuns int
	CountersText   string
	LastError      string
	// ErrorCount is how many objects the last run could not handle. The run
	// still counts as a success (§9.4): these are objects, not a failed pass.
	ErrorCount    int
	Overdue       bool
	OverdueReason string
}

// countersText is the one line that says what the last run did.
func countersText(c status.Counters) string {
	return fmt.Sprintf("created %d · updated %d · repaired %d · adopted %d · deleted %d · skipped %d",
		c.Created, c.Updated, c.Restored, c.Adopted, c.Deleted, c.Skipped)
}

// ruleErrorCount is how many objects the rule's last run could not handle. It
// is the same number the status row shows, for the page an operator opens to
// act on it. A broken status.json is not an error here: the rule screen must
// still open, and the status page already reports the broken file.
func (s *Server) ruleErrorCount(ruleID string) int {
	st, err := status.Load(s.cfg.DataDir)
	if err != nil {
		return 0
	}
	if rs := st.Rules[ruleID]; rs != nil {
		return len(rs.Errors)
	}
	return 0
}

// errorBanner turns the per-rule error counts into the one sentence above the
// status table: how many objects the last runs could not handle, and where the
// details are. A quiet mirror gets no banner, so the warning only appears when
// there is something to act on.
func errorBanner(rows []ruleRow) string {
	total := 0
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ErrorCount == 0 {
			continue
		}
		total += row.ErrorCount
		names = append(names, "\""+row.Name+"\"")
	}
	if total == 0 {
		return ""
	}
	which := ""
	if len(names) == 1 {
		which = " (" + names[0] + ")"
	} else if len(names) > 1 {
		which = " (rules " + strings.Join(names, ", ") + ")"
	}
	return fmt.Sprintf("Last run: %d unhandled %s%s. Check the errors link in the rule row.",
		total, plural(total, "object", "objects"), which)
}

// lastError renders the most recent error of a run. The engine appends errors in
// the order they happened, so the last element is what an operator wants first.
// Nothing from a connection or an event body is included: action, code and the
// engine's own text only.
func lastError(entries []status.Entry) string {
	if len(entries) == 0 {
		return ""
	}
	entry := entries[len(entries)-1]
	text := entry.Text
	if text == "" {
		text = "error with no message"
	}
	if entry.Action != "" {
		text = entry.Action + ": " + text
	}
	if entry.Code != 0 {
		text = fmt.Sprintf("%s (code %d)", text, entry.Code)
	}
	return text
}

// formatTime renders a timestamp in the configured time zone, in the form the
// rest of calmirror's Russian text uses.
func (s *Server) formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(s.loc).Format("02.01.2006 15:04")
}

// locationOr resolves the configured time zone. An invalid name cannot pass
// config.Validate, but a hand-built Config should still get usable timestamps
// rather than a panic.
func locationOr(name string, log *slog.Logger) *time.Location {
	if loc, ok := timezone.Parse(name); ok {
		return loc
	}
	log.Warn("unknown time zone, timestamps use the machine's zone", "timezone", name)
	return time.Local
}

// every says how often a rule runs, in words rather than in "10m0s".
func every(d time.Duration) string {
	switch {
	case d <= 0:
		return "at the default interval"
	case d == time.Minute:
		return "every minute"
	case d == time.Hour:
		return "every hour"
	case d%time.Hour == 0:
		n := int(d / time.Hour)
		return fmt.Sprintf("every %d %s", n, plural(n, "hour", "hours"))
	case d < time.Hour && d%time.Minute == 0:
		n := int(d / time.Minute)
		return fmt.Sprintf("every %d %s", n, plural(n, "minute", "minutes"))
	default:
		return "every " + d.String()
	}
}

// ago says how long ago something was, in words.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		n := int(d / time.Minute)
		return fmt.Sprintf("%d %s ago", n, plural(n, "minute", "minutes"))
	case d < 24*time.Hour:
		n := int(d / time.Hour)
		return fmt.Sprintf("%d %s ago", n, plural(n, "hour", "hours"))
	default:
		n := int(d / (24 * time.Hour))
		return fmt.Sprintf("%d %s ago", n, plural(n, "day", "days"))
	}
}

// plural picks the English singular/plural form for n.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
