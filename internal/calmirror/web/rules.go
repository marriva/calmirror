package web

// The rules screen is the editor the design promises §9.7: one page per rule
// with the two endpoints, the field checkboxes, sync_from, the interval and the
// enable switch, plus the operational buttons the status page links to.
//
// Two rules shape this file more than the rest:
//
//   - source and target are immutable on an existing rule. Changing them would
//     silently stop maintaining the copies already written and start writing a
//     second pair, so the edit form renders them read-only and a POST that
//     differs is refused: the operator deletes the rule and creates a new one,
//     which is also the operation the design gives them for "start over".
//   - the date field cannot be cleared. A VEVENT without DTSTART is not a valid
//     calendar object, so the form renders the checkbox checked and disabled and
//     a hidden field carries it; a POST that still lacks it is refused with a
//     Russian message instead of being written and failing in the engine.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

const (
	// rulesPath is both the list page and where a successful mutation lands, so
	// a reload does not repeat the POST.
	rulesPath = "/rules"

	// ruleDateFormat is the one date format the form and the engine share.
	ruleDateFormat = "2006-01-02"

	// lockedField is the field the form never lets the operator clear.
	lockedField = "date"
)

// ruleField is one checkbox of the rule form. The order is the order the page
// and the stored rule.Fields use, so a saved rule reads the same everywhere.
type ruleField struct {
	Key   string
	Label string
	Hint  string
}

// ruleFields is every field Phase 1 offers. "attendees" is deliberately absent:
// it may send invitations, and the design puts it in Phase 2 behind a red
// warning.
var ruleFields = []ruleField{
	{Key: "title", Label: "Title", Hint: "SUMMARY — the event name."},
	{Key: "date", Label: "Date and time", Hint: "DTSTART is required to place an event on a calendar."},
	{Key: "recurrence", Label: "Recurrence", Hint: "RRULE, EXDATE, RDATE, RECURRENCE-ID."},
	{Key: "description", Label: "Description", Hint: "DESCRIPTION — free-form event text."},
	{Key: "location", Label: "Location", Hint: "LOCATION and GEO."},
	{Key: "url", Label: "URL", Hint: "Event URL."},
	{Key: "alarms", Label: "Alarms", Hint: "VALARM."},
}

// ruleFieldChoice is one checkbox as the template renders it. Locked marks the
// date field, which is always checked and disabled.
type ruleFieldChoice struct {
	Key     string
	Label   string
	Hint    string
	Checked bool
	Locked  bool
}

// ruleForm is what an operator submitted or what the page pre-fills. It holds no
// ID: an existing rule's ID lives in the URL and in rulesPage.EditID.
type ruleForm struct {
	Name             string
	Enabled          bool
	SourceConnection string
	SourceCalendar   string
	TargetConnection string
	TargetCalendar   string
	Fields           []string
	IncludePrivate   bool
	SyncFrom         string
	Interval         string
}

// ruleConnectionOption is one connection with its cached calendars, the shape
// the two endpoint selects walk.
type ruleConnectionOption struct {
	ID        string
	Label     string
	Calendars []ruleCalendarOption
}

// ruleCalendarOption is one cached calendar offered by a connection.
type ruleCalendarOption struct {
	Path  string
	Label string
}

// ruleCard is one row of the rules list.
type ruleCard struct {
	ID             string
	Name           string
	Enabled        bool
	SourceText     string
	TargetText     string
	FieldsText     string
	IncludePrivate bool
	SyncFrom       string
	IntervalText   string
}

// rulesPage is what rule.html renders. One page serves both the list with the
// new-rule form and a single rule's editor, because the editor is the list's
// form with different values.
type rulesPage struct {
	Version string
	Now     string
	CSRF    string
	Error   string
	Notice  string

	// Editing shows one rule's form instead of the list.
	Editing bool
	EditID  string
	Form    ruleForm

	// Fields, Connections and the two endpoint texts are derived from Form by
	// the renderer, so the template never has to resolve an id.
	Fields      []ruleFieldChoice
	Connections []ruleConnectionOption
	SourceText  string
	TargetText  string

	FormAction string
	SubmitText string
	CanRun     bool
	Items      []ruleCard

	// StatusWarning is the one sentence the rule page shows when the last run
	// could not handle objects: the number, and a link to the errors screen.
	StatusWarning string
}

// registerRuleRoutes adds the rules screen to the mux. Every route is a method
// pattern, so a wrong method is answered with 405 by the mux; the POST routes
// sit behind the CSRF gate like every other unsafe request.
func (s *Server) registerRuleRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /rules", s.handleRules)
	mux.HandleFunc("POST /rules", s.handleRuleCreate)
	mux.HandleFunc("GET /rules/{id}", s.handleRuleEdit)
	mux.HandleFunc("POST /rules/{id}", s.handleRuleSave)
	mux.HandleFunc("POST /rules/{id}/toggle", s.handleRuleToggle)
	mux.HandleFunc("POST /rules/{id}/delete", s.handleRuleDelete)
	mux.HandleFunc("POST /rules/{id}/run", s.handleRuleRun(false))
	mux.HandleFunc("POST /rules/{id}/dry-run", s.handleRuleRun(true))
}

// handleRules renders GET /rules: every rule with its actions, and the form for
// a new one.
func (s *Server) handleRules(w http.ResponseWriter, r *http.Request) {
	s.renderRulesPage(w, r, http.StatusOK, rulesPage{Form: s.newRuleDefaults()})
}

// handleRuleCreate serves POST /rules. Nothing is written until the submitted
// rule passes every check, and a refusal re-renders the form with the values the
// operator typed.
func (s *Server) handleRuleCreate(w http.ResponseWriter, r *http.Request) {
	form := ruleFormFromRequest(r)
	accounts := s.store.Accounts()

	rule, problem := s.ruleFromForm(form, accounts, nil)
	if problem != "" {
		s.renderRulesPage(w, r, http.StatusBadRequest, rulesPage{Form: form, Error: problem})
		return
	}
	id, err := newRuleID(accounts.Rules)
	if err != nil {
		s.log.Error("calmirror: generating a rule id failed", "err", err)
		s.renderRulesPage(w, r, http.StatusInternalServerError, rulesPage{
			Form:  form,
			Error: "Failed to generate rule ID. See logs for details.",
		})
		return
	}
	rule.ID = id

	accounts.Rules = append(accounts.Rules, rule)
	if err := s.store.SaveAccounts(accounts); err != nil {
		code, text := s.ruleSaveFailure(err, id)
		s.renderRulesPage(w, r, code, rulesPage{Form: form, Error: text})
		return
	}
	s.auditRule("create", id)
	http.Redirect(w, r, rulesPath, http.StatusSeeOther)
}

// handleRuleEdit renders GET /rules/{id}: the editor for one existing rule.
func (s *Server) handleRuleEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, rule, ok := findRule(s.store.Accounts(), id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}
	s.renderRulesPage(w, r, http.StatusOK, rulesPage{
		Editing: true,
		EditID:  id,
		Form:    formOf(rule),
	})
}

// handleRuleSave serves POST /rules/{id}. The endpoints must be the stored ones;
// everything else is replaceable.
func (s *Server) handleRuleSave(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	form := ruleFormFromRequest(r)
	accounts := s.store.Accounts()

	index, existing, ok := findRule(accounts, id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}
	rule, problem := s.ruleFromForm(form, accounts, &existing)
	if problem != "" {
		// Keep the editable values the operator typed, but put the stored
		// endpoints back: the form must not resubmit the change it refused.
		form.SourceConnection, form.SourceCalendar = existing.Source.Connection, existing.Source.Calendar
		form.TargetConnection, form.TargetCalendar = existing.Target.Connection, existing.Target.Calendar
		s.renderRulesPage(w, r, http.StatusBadRequest, rulesPage{
			Editing: true,
			EditID:  id,
			Form:    form,
			Error:   problem,
		})
		return
	}

	accounts.Rules[index] = rule
	if err := s.store.SaveAccounts(accounts); err != nil {
		code, text := s.ruleSaveFailure(err, id)
		s.renderRulesPage(w, r, code, rulesPage{Editing: true, EditID: id, Form: form, Error: text})
		return
	}
	s.auditRule("update", id)
	http.Redirect(w, r, rulesPath, http.StatusSeeOther)
}

// handleRuleToggle flips Enabled. It is a POST of its own so the list page needs
// no JavaScript.
func (s *Server) handleRuleToggle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	accounts := s.store.Accounts()
	index, rule, ok := findRule(accounts, id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}

	rule.Enabled = !rule.Enabled
	accounts.Rules[index] = rule
	if err := s.store.SaveAccounts(accounts); err != nil {
		code, text := s.ruleSaveFailure(err, id)
		s.renderRulesPage(w, r, code, rulesPage{Form: s.newRuleDefaults(), Error: text})
		return
	}
	s.auditRule("toggle", id)
	http.Redirect(w, r, rulesPath, http.StatusSeeOther)
}

// handleRuleDelete removes the rule and nothing else. Its copies stay in the
// target calendar: deleting them is a separate, confirmed action (Task 16), and
// a rule delete that also wiped a family calendar would be a trap.
func (s *Server) handleRuleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	accounts := s.store.Accounts()
	index, rule, ok := findRule(accounts, id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}

	accounts.Rules = slices.Delete(accounts.Rules, index, index+1)
	if err := s.store.SaveAccounts(accounts); err != nil {
		code, text := s.ruleSaveFailure(err, id)
		s.renderRulesPage(w, r, code, rulesPage{Form: s.newRuleDefaults(), Error: text})
		return
	}
	s.auditRule("delete", rule.ID)
	http.Redirect(w, r, rulesPath, http.StatusSeeOther)
}

// manualRunTimeout is how long a run started from the page may take. A full
// read of a big calendar takes minutes through a proxy; the run outlives the
// request but not the operator's patience.
const manualRunTimeout = 10 * time.Minute

// handleRuleRun serves POST /rules/{id}/run and /rules/{id}/dry-run. The second
// concurrent run of a rule is the engine's decision (ErrAlreadyRunning); the web
// layer only turns it into the 409 the design promises. A real run lands on the
// status page, where its counters and errors are visible; a dry run has no
// status entry by design, so its result is rendered right here.
func (s *Server) handleRuleRun(dry bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		_, rule, ok := findRule(s.store.Accounts(), id)
		if !ok {
			s.renderRuleNotFound(w, r, id)
			return
		}

		if s.runner == nil {
			s.renderRulePageError(w, r, http.StatusInternalServerError, rule,
				"Run unavailable: sync engine is not attached. Saving rules works, manual runs do not.")
			return
		}

		// A manual run is the operator's, not the request's: a browser that
		// gives up, a proxy with a short read timeout or a closed tab must not
		// abort a pass that is already reading 400 objects. The deadline keeps a
		// hung run from pinning the rule forever.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), manualRunTimeout)
		defer cancel()
		result, err := s.runner.Run(ctx, id, dry)
		if err != nil {
			switch {
			case errors.Is(err, engine.ErrAlreadyRunning):
				s.renderRulePageError(w, r, http.StatusConflict, rule,
					"A run of this rule is already in progress: the second request was cancelled to avoid duplicate writes. Wait for the current run to finish and reload.")
			default:
				s.log.Error("calmirror: manual run failed", "rule", id, "dry", dry, "err", err)
				s.renderRulePageError(w, r, http.StatusInternalServerError, rule, "Run failed: "+err.Error())
			}
			return
		}

		action := "run"
		if dry {
			action = "dry-run"
		}
		s.log.Info("calmirror: rule run", "action", action, "rule", id)

		if dry {
			s.renderRulesPage(w, r, http.StatusOK, rulesPage{
				Editing: true,
				EditID:  id,
				Form:    formOf(rule),
				Notice:  dryRunNotice(result),
			})
			return
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
	}
}

// renderRulePageError renders one rule's editor with an error, so a failed run
// leaves the operator on the rule they pressed the button for.
func (s *Server) renderRulePageError(w http.ResponseWriter, r *http.Request, code int, rule store.Rule, text string) {
	s.renderRulesPage(w, r, code, rulesPage{
		Editing: true,
		EditID:  rule.ID,
		Form:    formOf(rule),
		Error:   text,
	})
}

// renderRuleNotFound answers every route that named a rule that is not there.
func (s *Server) renderRuleNotFound(w http.ResponseWriter, r *http.Request, id string) {
	s.renderRulesPage(w, r, http.StatusNotFound, rulesPage{
		Form:  s.newRuleDefaults(),
		Error: "Rule \"" + id + "\" was not found: it may have been deleted. Reload the page.",
	})
}

// renderRulesPage renders rule.html into a buffer first, so a template error is
// a clean 500 instead of half a page under another status.
func (s *Server) renderRulesPage(w http.ResponseWriter, r *http.Request, code int, page rulesPage) {
	page.Version = s.version
	page.Now = s.formatTime(s.now())
	page.CSRF = s.csrfToken(w, r)
	page.Connections = s.ruleConnections()
	page.CanRun = s.runner != nil
	page.Fields = fieldChoices(page.Form)
	if page.Editing {
		page.FormAction = rulesPath + "/" + url.PathEscape(page.EditID)
		page.SubmitText = "Save rule"
		page.SourceText = s.endpointText(store.Endpoint{
			Connection: page.Form.SourceConnection,
			Calendar:   page.Form.SourceCalendar,
		})
		page.TargetText = s.endpointText(store.Endpoint{
			Connection: page.Form.TargetConnection,
			Calendar:   page.Form.TargetCalendar,
		})
		if count := s.ruleErrorCount(page.EditID); count > 0 {
			page.StatusWarning = fmt.Sprintf("Last run: %d unhandled %s.", count, plural(count, "object", "objects"))
		}
	} else {
		page.FormAction = rulesPath
		page.SubmitText = "Create rule"
		page.Items = s.ruleCards()
	}

	var body bytes.Buffer
	if err := templates.ExecuteTemplate(&body, "rule.html", page); err != nil {
		s.log.Error("render rules page", "err", err)
		http.Error(w, "Failed to render page. See logs for details.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(body.Bytes())
}

// ruleFromForm validates a submitted rule and builds the value to save. It
// returns a non-empty Russian message and the zero-value-ish rule when the form
// must not be written.
//
// existing is nil for a create. For a save it carries the stored rule, whose raw
// JSON is copied along so keys this build does not know survive the rewrite.
func (s *Server) ruleFromForm(form ruleForm, accounts store.Accounts, existing *store.Rule) (store.Rule, string) {
	var rule store.Rule
	if existing != nil {
		rule = *existing
	}

	source := store.Endpoint{Connection: form.SourceConnection, Calendar: form.SourceCalendar}
	target := store.Endpoint{Connection: form.TargetConnection, Calendar: form.TargetCalendar}

	// Immutability comes first: a changed endpoint must get the "delete and
	// create" message, not a confusing complaint about the calendar it names.
	if existing != nil && (source != existing.Source || target != existing.Target) {
		return rule, "Source and target of an existing rule cannot be changed: to mirror a different " +
			"pair of calendars, delete this rule and create a new one."
	}
	if problem := endpointProblem(accounts, "source", source); problem != "" {
		return rule, problem
	}
	if problem := endpointProblem(accounts, "target", target); problem != "" {
		return rule, problem
	}
	if source == target {
		return rule, "Source and target cannot be the same calendar."
	}
	for _, other := range accounts.Rules {
		if existing != nil && other.ID == existing.ID {
			continue
		}
		if other.Source == source && other.Target == target {
			return rule, "The pair \"" + endpointPair(source, target) + "\" is already used by rule \"" +
				ruleNameOf(other) + "\": only one rule is allowed per calendar pair."
		}
	}

	fields := normalizeFields(form.Fields)
	if !slices.Contains(fields, lockedField) {
		return rule, "Date and time cannot be unchecked: events require DTSTART to be placed on a calendar."
	}
	if form.SyncFrom == "" {
		return rule, "Enter a start date in YYYY-MM-DD format, e.g. " + s.today() + "."
	}
	syncFrom, err := time.Parse(ruleDateFormat, form.SyncFrom)
	if err != nil {
		return rule, "Invalid start date: expected YYYY-MM-DD, e.g. " + s.today() + "."
	}
	if form.Interval == "" {
		return rule, "Enter an interval, e.g. 10m (every 10 minutes) or 1h (every hour)."
	}
	interval, err := time.ParseDuration(form.Interval)
	if err != nil {
		return rule, "Invalid interval \"" + form.Interval + "\": expected Go duration like 10m, 1h, or 90m."
	}
	if interval <= 0 {
		return rule, "Interval must be greater than zero."
	}

	rule.Name = form.Name
	rule.Enabled = form.Enabled
	rule.Source = source
	rule.Target = target
	rule.Fields = fields
	rule.IncludePrivate = form.IncludePrivate
	rule.SyncFrom = syncFrom.Format(ruleDateFormat)
	rule.Interval = form.Interval
	return rule, ""
}

// ruleFormFromRequest reads the submitted form. Values are trimmed except the
// field list, which is a set of keys.
func ruleFormFromRequest(r *http.Request) ruleForm {
	_ = r.ParseForm()
	return ruleForm{
		Name:             strings.TrimSpace(r.PostFormValue("name")),
		Enabled:          r.PostFormValue("enabled") != "",
		SourceConnection: strings.TrimSpace(r.PostFormValue("source_connection")),
		SourceCalendar:   strings.TrimSpace(r.PostFormValue("source_calendar")),
		TargetConnection: strings.TrimSpace(r.PostFormValue("target_connection")),
		TargetCalendar:   strings.TrimSpace(r.PostFormValue("target_calendar")),
		Fields:           r.PostForm["fields"],
		IncludePrivate:   r.PostFormValue("include_private") != "",
		SyncFrom:         strings.TrimSpace(r.PostFormValue("sync_from")),
		Interval:         strings.TrimSpace(r.PostFormValue("interval")),
	}
}

// normalizeFields keeps the known keys, in the form's canonical order, so the
// stored list reads the same as the page and two equal sets always compare
// equal.
func normalizeFields(submitted []string) []string {
	fields := make([]string, 0, len(ruleFields))
	for _, field := range ruleFields {
		if slices.Contains(submitted, field.Key) {
			fields = append(fields, field.Key)
		}
	}
	return fields
}

// fieldChoices turns the form's field keys into the rows the template prints.
// The date row is locked: always checked, always disabled.
func fieldChoices(form ruleForm) []ruleFieldChoice {
	choices := make([]ruleFieldChoice, 0, len(ruleFields))
	for _, field := range ruleFields {
		choices = append(choices, ruleFieldChoice{
			Key:     field.Key,
			Label:   field.Label,
			Hint:    field.Hint,
			Checked: slices.Contains(form.Fields, field.Key),
			Locked:  field.Key == lockedField,
		})
	}
	return choices
}

// endpointProblem checks one endpoint against the cached calendars. It names the
// calendar path and the connection, never a credential.
func endpointProblem(accounts store.Accounts, role string, endpoint store.Endpoint) string {
	_, connection, ok := findConnection(accounts, endpoint.Connection)
	if !ok {
		return role + " account not found: it may have been deleted. Reload the page and choose a calendar again."
	}
	if slices.ContainsFunc(connection.Calendars, func(calendar store.Calendar) bool {
		return calendar.Path == endpoint.Calendar
	}) {
		return ""
	}
	return "Account \"" + connectionLabel(connection) + "\" does not contain " + role + " calendar \"" +
		endpoint.Calendar + "\": the calendar list may have changed. Reload the page."
}

// endpointPair renders a pair for an error message, short enough to read.
func endpointPair(source, target store.Endpoint) string {
	return source.Calendar + " → " + target.Calendar
}

// ruleNameOf is the label a person recognises, falling back to the id.
func ruleNameOf(rule store.Rule) string {
	if rule.Name != "" {
		return rule.Name
	}
	return rule.ID
}

// formOf turns a stored rule into the editor's values.
func formOf(rule store.Rule) ruleForm {
	return ruleForm{
		Name:             rule.Name,
		Enabled:          rule.Enabled,
		SourceConnection: rule.Source.Connection,
		SourceCalendar:   rule.Source.Calendar,
		TargetConnection: rule.Target.Connection,
		TargetCalendar:   rule.Target.Calendar,
		Fields:           slices.Clone(rule.Fields),
		IncludePrivate:   rule.IncludePrivate,
		SyncFrom:         rule.SyncFrom,
		Interval:         rule.Interval,
	}
}

// newRuleDefaults is what a blank form starts with: the configured interval,
// today in the configured zone, and the three fields the design calls defaults.
func (s *Server) newRuleDefaults() ruleForm {
	return ruleForm{
		Enabled: true,
		// Yandex marks almost every event of a corporate calendar CLASS:PRIVATE,
		// so "copy private" is the safe default: a filter that silently drops
		// the whole calendar is worse than a copy the operator did not expect.
		IncludePrivate: true,
		Fields:         []string{"title", "date", "recurrence"},
		SyncFrom:       s.today(),
		Interval:       intervalInput(s.defaultInterval()),
	}
}

// today is the current date in the configured time zone: sync_from is a date,
// and "today" must mean the operator's today, not UTC's.
func (s *Server) today() string {
	return s.now().In(s.loc).Format(ruleDateFormat)
}

// defaultInterval is the configured interval, falling back to the same value the
// status page uses when config is hand-built without one.
func (s *Server) defaultInterval() time.Duration {
	if s.cfg.DefaultInterval > 0 {
		return s.cfg.DefaultInterval
	}
	return fallbackInterval
}

// intervalInput renders a duration the way the config file writes it: 10m, 1h,
// not 10m0s.
func intervalInput(d time.Duration) string {
	switch {
	case d <= 0:
		return ""
	case d >= time.Hour && d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	case d >= time.Minute && d%time.Minute == 0:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d%time.Second == 0:
		return strconv.Itoa(int(d/time.Second)) + "s"
	default:
		return d.String()
	}
}

// newRuleID generates a short, URL-friendly id that a rule can carry.
func newRuleID(existing []store.Rule) (string, error) {
	for attempt := 0; attempt < 8; attempt++ {
		raw := make([]byte, 4)
		if _, err := rand.Read(raw); err != nil {
			return "", fmt.Errorf("generate rule id: %w", err)
		}
		id := "r-" + hex.EncodeToString(raw)
		taken := slices.ContainsFunc(existing, func(rule store.Rule) bool { return rule.ID == id })
		if !taken {
			return id, nil
		}
	}
	return "", errors.New("generate rule id: no unique value after 8 tries")
}

// findRule returns the index and the value of one rule.
func findRule(accounts store.Accounts, id string) (int, store.Rule, bool) {
	for i, rule := range accounts.Rules {
		if rule.ID == id {
			return i, rule, true
		}
	}
	return -1, store.Rule{}, false
}

// ruleConnections is the endpoint select's data: the connections and the
// calendars already discovered for them. No discovery happens on this page —
// the accounts screen owns it — so a rule can only name a cached calendar.
func (s *Server) ruleConnections() []ruleConnectionOption {
	accounts := s.store.Accounts()
	options := make([]ruleConnectionOption, 0, len(accounts.Connections))
	for _, connection := range accounts.Connections {
		option := ruleConnectionOption{ID: connection.ID, Label: connectionLabel(connection)}
		for _, calendar := range connection.Calendars {
			option.Calendars = append(option.Calendars, ruleCalendarOption{
				Path:  calendar.Path,
				Label: calendarLabel(calendar),
			})
		}
		options = append(options, option)
	}
	return options
}

// calendarLabel is the name a person recognises, falling back to the path.
func calendarLabel(calendar store.Calendar) string {
	if calendar.Name != "" {
		return calendar.Name
	}
	return calendar.Path
}

// ruleCards turns the stored rules into list rows.
func (s *Server) ruleCards() []ruleCard {
	accounts := s.store.Accounts()
	cards := make([]ruleCard, 0, len(accounts.Rules))
	for _, rule := range accounts.Rules {
		cards = append(cards, ruleCard{
			ID:             rule.ID,
			Name:           ruleNameOf(rule),
			Enabled:        rule.Enabled,
			SourceText:     s.endpointText(rule.Source),
			TargetText:     s.endpointText(rule.Target),
			FieldsText:     fieldsText(rule.Fields),
			IncludePrivate: rule.IncludePrivate,
			SyncFrom:       rule.SyncFrom,
			IntervalText:   every(s.ruleInterval(rule)),
		})
	}
	return cards
}

// endpointText renders one endpoint for a page: the connection's name and the
// calendar's name, with the path, because two calendars may share a name.
func (s *Server) endpointText(endpoint store.Endpoint) string {
	_, connection, ok := findConnection(s.store.Accounts(), endpoint.Connection)
	if !ok {
		return "account \"" + endpoint.Connection + "\" not found"
	}
	for _, calendar := range connection.Calendars {
		if calendar.Path == endpoint.Calendar {
			return "«" + connectionLabel(connection) + "» → «" + calendarLabel(calendar) + "» (" + endpoint.Calendar + ")"
		}
	}
	return "\"" + connectionLabel(connection) + "\" → calendar \"" + endpoint.Calendar + "\" not found"
}

// fieldsText is one line of what a rule copies, in Russian.
func fieldsText(fields []string) string {
	names := make([]string, 0, len(fields))
	for _, field := range ruleFields {
		if slices.Contains(fields, field.Key) {
			names = append(names, strings.ToLower(field.Label))
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// dryRunNotice is what a preview page says: the counters it would have written
// and the fact that nothing was written. Object-level errors are counted, not
// repeated: the log has the texts.
func dryRunNotice(result engine.Result) string {
	text := "Dry run: " + countersText(result.Counters) + ". Nothing was written (no copies, state, or status)."
	if len(result.Errors) > 0 {
		text += fmt.Sprintf(" Objects with errors: %d — check the logs for details.", len(result.Errors))
	}
	return text
}

// auditRule writes the one line every mutating rule POST leaves behind.
func (s *Server) auditRule(action, ruleID string) {
	s.log.Info("calmirror: rule changed", "action", action, "rule", ruleID)
}

// ruleSaveFailure maps a SaveAccounts error to a status and a Russian sentence.
// A stale revision is a conflict with another writer, not a server fault.
func (s *Server) ruleSaveFailure(err error, ruleID string) (int, string) {
	var stale *store.StaleRevisionError
	if errors.As(err, &stale) {
		s.log.Warn("calmirror: accounts.json changed on disk, rule save refused", "rule", ruleID)
		return http.StatusConflict, "accounts.json changed on disk while this page was open: " +
			"save cancelled to avoid overwriting other edits. Reload and try again."
	}
	s.log.Error("calmirror: saving accounts.json failed", "rule", ruleID, "err", err)
	return http.StatusInternalServerError, "Failed to save accounts.json. See logs for details."
}
