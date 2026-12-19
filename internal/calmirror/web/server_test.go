package web

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/config"
	"github.com/marriva/calmirror/internal/calmirror/logbuf"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

// fixedNow is the clock every test runs on, so formatting and the overdue guard
// are deterministic. It is UTC; the config's Europe/Moscow is what the page
// shows, which also pins the time zone handling.
var fixedNow = time.Date(2026, time.November, 16, 12, 0, 0, 0, time.UTC)

const twoRulesAccounts = `{
  "version": 1,
  "connections": [
    {
      "id": "icloud",
      "name": "iCloud",
      "url": "https://caldav.icloud.com",
      "username": "me@example.com",
      "password": "super-secret-password",
      "calendars": [
        {"path": "/cal/work/", "name": "Работа"},
        {"path": "/cal/family/", "name": "Семья"}
      ]
    }
  ],
  "rules": [
    {
      "id": "family",
      "name": "Семейный календарь",
      "enabled": true,
      "source": {"connection": "icloud", "calendar": "/cal/work/"},
      "target": {"connection": "icloud", "calendar": "/cal/family/"},
      "fields": ["title", "date"],
      "include_private": false,
      "sync_from": "2025-01-01",
      "interval": "10m"
    },
    {
      "id": "work",
      "name": "Рабочий календарь",
      "enabled": true,
      "source": {"connection": "icloud", "calendar": "/cal/family/"},
      "target": {"connection": "icloud", "calendar": "/cal/work/"},
      "fields": ["title", "date", "description"],
      "include_private": true,
      "sync_from": "2025-01-01",
      "interval": "1h"
    }
  ]
}`

// twoRuleStatus is one quiet rule and one rule that has been failing for four
// hours: longer than three of its one-hour intervals.
func twoRuleStatus() status.Status {
	return status.Status{
		Version: 1,
		RunID:   "run-42",
		Rules: map[string]*status.RuleStatus{
			"family": {
				LastRunAt:     fixedNow.Add(-4 * time.Minute),
				LastSuccessAt: fixedNow.Add(-4 * time.Minute),
				SourceSize:    12,
				Counters: status.Counters{
					Created: 1, Updated: 2, Restored: 2, Adopted: 1, Skipped: 3,
				},
			},
			"work": {
				LastRunAt:      fixedNow.Add(-4 * time.Hour),
				LastSuccessAt:  fixedNow.Add(-4 * time.Hour),
				SourceSize:     5,
				FailStreak:     3,
				Notified:       "fail",
				SuppressedRuns: 2,
				Errors: []status.Entry{{
					At:     fixedNow.Add(-4 * time.Hour),
					UID:    "uid-1",
					Href:   "/cal/family/event.ics",
					Action: "put",
					Code:   403,
					Text:   "no-uid-conflict: UID занят другим объектом",
				}},
			},
		},
	}
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		Listen:          "127.0.0.1:8088",
		DataDir:         t.TempDir(),
		LogLines:        100,
		DefaultInterval: 10 * time.Minute,
		Timezone:        "Europe/Moscow",
	}
}

// newTestServer builds a Server over a real accounts.json and status.json in a
// temporary data directory: the page reads both from disk, so faking them in
// memory would test nothing.
func newTestServer(t *testing.T, cfg *config.Config, accountsJSON string, st status.Status, tweak ...func(*Deps)) *Server {
	t.Helper()

	if accountsJSON != "" {
		if err := os.WriteFile(filepath.Join(cfg.DataDir, "accounts.json"), []byte(accountsJSON), 0o600); err != nil {
			t.Fatalf("write accounts.json: %v", err)
		}
	}
	if err := status.Save(cfg.DataDir, st); err != nil {
		t.Fatalf("write status.json: %v", err)
	}
	accounts, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = accounts.Close() })

	deps := Deps{
		Config:    cfg,
		Store:     accounts,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Version:   "test-version",
		Now:       func() time.Time { return fixedNow },
		StartedAt: fixedNow,
	}
	for _, fn := range tweak {
		fn(&deps)
	}
	return New(deps)
}

func get(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func getWithAuth(t *testing.T, srv *Server, path, user, password string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.SetBasicAuth(user, password)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func post(t *testing.T, srv *Server, path, body, contentType string, cookie *http.Cookie, tokenHeader string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if tokenHeader != "" {
		req.Header.Set(csrfHeaderName, tokenHeader)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

var csrfMetaPattern = regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)">`)

// csrfFromPage fetches path as a browser would, returning the CSRF cookie the
// server set and the token the page rendered.
func csrfFromPage(t *testing.T, srv *Server, path string) (*http.Cookie, string) {
	t.Helper()
	rec := get(t, srv, path)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", path, rec.Code)
	}
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == csrfCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatalf("GET %s did not set the %s cookie", path, csrfCookieName)
	}
	match := csrfMetaPattern.FindStringSubmatch(rec.Body.String())
	if match == nil {
		t.Fatalf("GET %s rendered no csrf-token meta tag", path)
	}
	return cookie, match[1]
}

func TestStatusPageShowsRulesAndCounters(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, twoRuleStatus())

	rec := get(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	wants := []string{
		"Семейный календарь",
		"Рабочий календарь",
		"every 10 minutes",
		"every hour",
		"12 events in source",
		"repaired 2",
		"adopted 1",
		"suppressed runs: 2",
	}
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("status page does not contain %q", want)
		}
	}
	if !strings.Contains(body, "no-uid-conflict: UID занят другим объектом") {
		t.Error("status page does not show the last error text")
	}
	if !strings.Contains(body, "enabled") {
		t.Error("status page does not show whether a rule is enabled")
	}
	if strings.Contains(body, "super-secret-password") {
		t.Error("status page rendered the CalDAV password")
	}

	// The page is for a human in Moscow, not in UTC.
	if !strings.Contains(body, "16.11.2026 15:00") {
		t.Error("status page does not format timestamps in the configured time zone")
	}
}

func TestStatusPageReadsStatusPerRequest(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, twoRulesAccounts, twoRuleStatus())

	first := get(t, srv, "/")
	if !strings.Contains(first.Body.String(), "repaired 2") {
		t.Fatalf("first status page does not show the first status: %s", first.Body.String())
	}

	changed := twoRuleStatus()
	changed.Rules["family"].Counters.Restored = 7
	if err := status.Save(cfg.DataDir, changed); err != nil {
		t.Fatalf("rewrite status.json: %v", err)
	}

	second := get(t, srv, "/")
	if !strings.Contains(second.Body.String(), "repaired 7") {
		t.Error("status page kept a cached status instead of reading status.json per request")
	}
}

func TestStatusPageShowsOverdueBanner(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, twoRuleStatus())

	body := get(t, srv, "/").Body.String()
	if got := strings.Count(body, "Overdue"); got != 1 {
		t.Fatalf("overdue banners = %d, want 1 (only the rule failing for four hours)", got)
	}
	if !strings.Contains(body, "Рабочий календарь") {
		t.Error("overdue banner is not tied to the overdue rule")
	}
}

// TestStatusPageShowsObjectErrors pins the difference between a failed run and
// a successful one that could not handle objects: the count is in the rule's
// row and a banner above the table says how many there were and where the
// details are.
func TestStatusPageShowsObjectErrors(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, twoRuleStatus())

	body := get(t, srv, "/").Body.String()
	for _, want := range []string{
		"errors in last run: 1",
		"errors in last run: 0",
		"Last run: 1 unhandled object",
		"Рабочий календарь",
		"Check the errors link",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status page does not contain %q:\n%s", want, body)
		}
	}
	// The banner belongs above the table, not in a row: it is the first thing
	// the operator reads.
	if banner, table := strings.Index(body, "Last run: 1 unhandled object"), strings.Index(body, "<table"); banner < 0 || table < 0 || banner > table {
		t.Errorf("the error banner is not above the rules table (banner %d, table %d)", banner, table)
	}

	// A quiet mirror gets no banner: the warning only appears when there is
	// something to act on.
	quiet := twoRuleStatus()
	quiet.Rules["work"].Errors = nil
	quietServer := newTestServer(t, testConfig(t), twoRulesAccounts, quiet)
	if body := get(t, quietServer, "/").Body.String(); strings.Contains(body, "unhandled") {
		t.Errorf("a mirror without object errors shows the error banner:\n%s", body)
	}
}

func TestStatusPageNoOverdueBannerWhenFresh(t *testing.T) {
	st := twoRuleStatus()
	st.Rules["work"].LastRunAt = fixedNow.Add(-2 * time.Minute)
	st.Rules["work"].LastSuccessAt = fixedNow.Add(-2 * time.Minute)
	st.Rules["work"].FailStreak = 0
	st.Rules["work"].Errors = nil

	srv := newTestServer(t, testConfig(t), twoRulesAccounts, st)
	body := get(t, srv, "/").Body.String()
	if strings.Contains(body, "Overdue") {
		t.Error("status page reports a fresh rule as overdue")
	}
}

func TestStatusPageDoesNotMarkNeverRunRulesOverdue(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, status.Status{Version: 1})
	body := get(t, srv, "/").Body.String()
	if strings.Contains(body, "Overdue") {
		t.Error("status page reports a rule that never ran as overdue")
	}
	if !strings.Contains(body, "never") {
		t.Error("status page does not say that a rule has not run yet")
	}
}

func TestStatusPageSurvivesBrokenStatus(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, twoRulesAccounts, twoRuleStatus())
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "status.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("break status.json: %v", err)
	}

	rec := get(t, srv, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / with a broken status.json = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Семейный календарь") {
		t.Error("rules disappeared from the page when status.json was unreadable")
	}
}

func TestStatusPageEscapesErrorText(t *testing.T) {
	st := twoRuleStatus()
	st.Rules["family"].Errors = []status.Entry{{
		Action: "put",
		Text:   `<script>alert("x")</script>`,
	}}
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, st)

	body := get(t, srv, "/").Body.String()
	if strings.Contains(body, "<script>alert") {
		t.Error("status page rendered error text as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("status page did not escape the error text")
	}
}

func TestBasicAuthRequiredOnNonLoopback(t *testing.T) {
	cfg := testConfig(t)
	cfg.Listen = "0.0.0.0:8088"
	cfg.Auth.User = "admin"
	cfg.Auth.PasswordFile = filepath.Join(cfg.DataDir, "ui.pass")
	// A trailing newline is what an operator gets from echo; it is not part of
	// the password.
	if err := os.WriteFile(cfg.Auth.PasswordFile, []byte("correct horse\n"), 0o600); err != nil {
		t.Fatalf("write password file: %v", err)
	}
	srv := newTestServer(t, cfg, twoRulesAccounts, twoRuleStatus())

	rec := get(t, srv, "/")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET / without credentials = %d, want 401", rec.Code)
	}
	if got, want := rec.Header().Get("WWW-Authenticate"), `Basic realm="calmirror"`; got != want {
		t.Errorf("WWW-Authenticate = %q, want %q", got, want)
	}
	if strings.Contains(rec.Body.String(), "correct horse") {
		t.Error("401 response rendered the password")
	}

	for _, tc := range []struct {
		name, user, password string
		want                 int
	}{
		{"wrong password", "admin", "wrong", http.StatusUnauthorized},
		{"wrong user", "root", "correct horse", http.StatusUnauthorized},
		{"correct", "admin", "correct horse", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := getWithAuth(t, srv, "/", tc.user, tc.password)
			if rec.Code != tc.want {
				t.Fatalf("GET / with %q/%q = %d, want %d", tc.user, tc.password, rec.Code, tc.want)
			}
			if rec.Code == http.StatusOK && !strings.Contains(rec.Body.String(), "Семейный календарь") {
				t.Error("authenticated status page does not show rules")
			}
		})
	}

	// The container healthcheck cannot carry credentials, so /livez stays open.
	if rec := get(t, srv, "/livez"); rec.Code != http.StatusOK {
		t.Errorf("GET /livez without credentials = %d, want 200", rec.Code)
	}
}

func TestBasicAuthOptionalOnLoopback(t *testing.T) {
	cfg := testConfig(t)
	cfg.Auth.User = "admin"
	cfg.Auth.PasswordFile = filepath.Join(cfg.DataDir, "missing.pass")
	srv := newTestServer(t, cfg, twoRulesAccounts, twoRuleStatus())

	if rec := get(t, srv, "/"); rec.Code != http.StatusOK {
		t.Fatalf("GET / on a loopback listener without credentials = %d, want 200", rec.Code)
	}
}

func TestHealthzIsPublicWhenAuthIsRequired(t *testing.T) {
	cfg := testConfig(t)
	cfg.Listen = "0.0.0.0:8088"
	cfg.Auth.User = "admin"
	cfg.Auth.PasswordFile = filepath.Join(cfg.DataDir, "ui.pass")
	if err := os.WriteFile(cfg.Auth.PasswordFile, []byte("correct horse\n"), 0o600); err != nil {
		t.Fatalf("write password file: %v", err)
	}
	srv := newTestServer(t, cfg, twoRulesAccounts, twoRuleStatus())

	rec := get(t, srv, "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz without credentials = %d, want 200: monitoring must not need a password", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("GET /healthz sent WWW-Authenticate %q, want none", got)
	}
	var payload struct {
		Version string                     `json:"version"`
		Rules   map[string]json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("GET /healthz without credentials is not JSON: %v; body: %s", err, rec.Body.String())
	}
	if payload.Version != "test-version" {
		t.Errorf("healthz version = %q, want %q", payload.Version, "test-version")
	}
	if _, ok := payload.Rules["family"]; !ok {
		t.Error("healthz without credentials has no entry for the family rule")
	}

	// The rest of the UI stays behind the password.
	for _, path := range []string{"/", "/logs"} {
		if rec := get(t, srv, path); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without credentials = %d, want 401", path, rec.Code)
		}
	}
}

func TestLivezAlwaysOK(t *testing.T) {
	srv := newTestServer(t, testConfig(t), "", status.Status{Version: 1})

	rec := get(t, srv, "/livez")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /livez = %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); body != "ok\n" {
		t.Errorf("GET /livez body = %q, want %q", body, "ok\n")
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Errorf("GET /livez Content-Type = %q, want text/plain", got)
	}
}

func TestHealthzAlwaysOK(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, twoRulesAccounts, twoRuleStatus())

	rec := get(t, srv, "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}
	var got struct {
		Version   string    `json:"version"`
		StartedAt time.Time `json:"started_at"`
		Rules     map[string]struct {
			LastSuccessAt *time.Time `json:"last_success_at"`
			FailStreak    int        `json:"fail_streak"`
			Notified      string     `json:"notified"`
			Errors        int        `json:"errors"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /healthz is not JSON: %v; body: %s", err, rec.Body.String())
	}
	if got.Version != "test-version" {
		t.Errorf("version = %q, want %q", got.Version, "test-version")
	}
	if !got.StartedAt.Equal(fixedNow) {
		t.Errorf("started_at = %s, want %s", got.StartedAt, fixedNow)
	}
	if rule, ok := got.Rules["family"]; !ok {
		t.Error("healthz has no entry for the family rule")
	} else if rule.FailStreak != 0 || rule.LastSuccessAt == nil || !rule.LastSuccessAt.Equal(fixedNow.Add(-4*time.Minute)) {
		t.Errorf("healthz family rule = %+v, want fail_streak 0 and last_success_at 4 minutes back", rule)
	}
	if rule := got.Rules["work"]; rule.FailStreak != 3 || rule.Notified != "fail" {
		t.Errorf("healthz work rule = %+v, want fail_streak 3 and notified fail", rule)
	}
	// The object error count is part of the machine-readable status too: a
	// monitoring system must see a run that could not handle objects.
	if rule := got.Rules["work"]; rule.Errors != 1 {
		t.Errorf("healthz work rule errors = %d, want 1", rule.Errors)
	}
	if rule := got.Rules["family"]; rule.Errors != 0 {
		t.Errorf("healthz family rule errors = %d, want 0", rule.Errors)
	}

	// A broken status.json must not turn healthz into a 503: the deadman owns
	// the "is everything fine" question.
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "status.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("break status.json: %v", err)
	}
	if rec := get(t, srv, "/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz with a broken status.json = %d, want 200", rec.Code)
	}
}

func TestLogsServesPlainText(t *testing.T) {
	logs := logbuf.New(10)
	if _, err := logs.Write([]byte("первая строка\nвторая строка\n")); err != nil {
		t.Fatalf("write log buffer: %v", err)
	}
	srv := newTestServer(t, testConfig(t), "", status.Status{Version: 1}, func(deps *Deps) {
		deps.Logs = logs
	})

	rec := get(t, srv, "/logs")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /logs = %d, want 200", rec.Code)
	}
	if got, want := rec.Header().Get("Content-Type"), "text/plain; charset=utf-8"; got != want {
		t.Errorf("GET /logs Content-Type = %q, want %q", got, want)
	}
	if got, want := rec.Body.String(), "первая строка\nвторая строка\n"; got != want {
		t.Errorf("GET /logs body = %q, want %q", got, want)
	}
}

func TestSecurityHeaders(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, twoRuleStatus())

	for _, path := range []string{"/", "/livez", "/healthz", "/logs"} {
		rec := get(t, srv, path)
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("GET %s X-Content-Type-Options = %q, want nosniff", path, got)
		}
		if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("GET %s Referrer-Policy = %q, want no-referrer", path, got)
		}
	}
}

func TestCSRFRejectsPostWithoutToken(t *testing.T) {
	srv := newTestServer(t, testConfig(t), twoRulesAccounts, twoRuleStatus())
	cookie, token := csrfFromPage(t, srv, "/")

	if !cookie.HttpOnly {
		t.Error("CSRF cookie is not HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("CSRF cookie SameSite = %v, want Lax", cookie.SameSite)
	}

	form := func(token string) string {
		values := url.Values{}
		if token != "" {
			values.Set(csrfFieldName, token)
		}
		return values.Encode()
	}

	for _, tc := range []struct {
		name   string
		cookie *http.Cookie
		header string
		body   string
		want   int
	}{
		{"no token, no cookie", nil, "", "", http.StatusForbidden},
		{"cookie but no token", cookie, "", form(""), http.StatusForbidden},
		{"cookie and wrong token", cookie, "", form("not-the-token"), http.StatusForbidden},
		{"token but no cookie", nil, "", form(token), http.StatusForbidden},
		{"valid token in form", cookie, "", form(token), http.StatusMethodNotAllowed},
		{"valid token in header", cookie, token, "", http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(t, srv, "/", tc.body, "application/x-www-form-urlencoded", tc.cookie, tc.header)
			if rec.Code != tc.want {
				t.Fatalf("POST / = %d, want %d; body: %s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
