package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/status"
)

// errTestRunFailed is what the stand-in runner returns to exercise the 500 page.
var errTestRunFailed = errors.New("цель недоступна: сервер ответил 503")

// ruleFile is accounts.json's view of a rule as these tests read it back. It is
// deliberately independent of store.Rule, so a save that drops or renames a key
// is visible to the test.
type ruleFile struct {
	ID             string           `json:"id"`
	Name           string           `json:"name"`
	Enabled        bool             `json:"enabled"`
	Source         ruleFileEndpoint `json:"source"`
	Target         ruleFileEndpoint `json:"target"`
	Fields         []string         `json:"fields"`
	IncludePrivate bool             `json:"include_private"`
	SyncFrom       string           `json:"sync_from"`
	Interval       string           `json:"interval"`
	Custom         json.RawMessage  `json:"custom,omitempty"`
}

type ruleFileEndpoint struct {
	Connection string `json:"connection"`
	Calendar   string `json:"calendar"`
}

// readRulesFile reads the rules array out of accounts.json without going through
// the store, so the test sees exactly what was written.
func readRulesFile(t *testing.T, dir string) []ruleFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatalf("read accounts.json: %v", err)
	}
	var doc struct {
		Rules []ruleFile `json:"rules"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("accounts.json is not JSON: %v; body: %s", err, raw)
	}
	return doc.Rules
}

func findFileRule(t *testing.T, rules []ruleFile, id string) ruleFile {
	t.Helper()
	for _, rule := range rules {
		if rule.ID == id {
			return rule
		}
	}
	t.Fatalf("accounts.json has no rule %q: %+v", id, rules)
	return ruleFile{}
}

// validRuleValues is a create form that passes every check: it mirrors the
// family calendar into the work one, the reverse of the fixture's rule, so the
// pair is free.
func validRuleValues() url.Values {
	return url.Values{
		"name":              {"Обратное зеркало"},
		"enabled":           {"on"},
		"source_connection": {"icloud"},
		"source_calendar":   {"/cal/family/"},
		"target_connection": {"icloud"},
		"target_calendar":   {"/cal/work/"},
		"fields":            {"title", "date", "recurrence"},
		"include_private":   {"on"},
		"sync_from":         {"2025-01-01"},
		"interval":          {"30m"},
	}
}

// recordingRunner is a stand-in for *engine.Runner that remembers the calls it
// got and answers with a canned result.
type recordingRunner struct {
	mu     sync.Mutex
	calls  []runnerCall
	result engine.Result
	err    error
}

type runnerCall struct {
	RuleID string
	Dry    bool
}

func (r *recordingRunner) Run(_ context.Context, ruleID string, dry bool) (engine.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, runnerCall{RuleID: ruleID, Dry: dry})
	return r.result, r.err
}

// The operational routes are not what this double is for; they answer as a rule
// with no candidates and no confirmation, so RuleRunner stays satisfied without
// duplicating the ops screen's own stand-in (opsRunner).
func (r *recordingRunner) Candidates(context.Context, string) ([]engine.Candidate, error) {
	return nil, nil
}

func (r *recordingRunner) ConfirmDelete(context.Context, string, string, string) error {
	return nil
}

func (r *recordingRunner) RuleCopies(context.Context, string) ([]engine.Candidate, error) {
	return nil, nil
}

func (r *recordingRunner) DeleteRuleCopies(context.Context, string, string, string) (engine.Result, error) {
	return engine.Result{}, nil
}

func (r *recordingRunner) Rebuild(context.Context, string) error { return nil }

func (r *recordingRunner) recorded() []runnerCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runnerCall(nil), r.calls...)
}

// gatedRunner mirrors the engine's per-rule mutex: a second concurrent run of
// the same rule is refused with engine.ErrAlreadyRunning. The first run blocks
// until the test releases it, so the second call genuinely arrives mid-run.
type gatedRunner struct {
	mu       sync.Mutex
	inFlight bool

	started     chan struct{}
	startedOnce sync.Once
	release     chan struct{}
}

func (g *gatedRunner) Run(_ context.Context, _ string, _ bool) (engine.Result, error) {
	g.mu.Lock()
	if g.inFlight {
		g.mu.Unlock()
		return engine.Result{}, engine.ErrAlreadyRunning
	}
	g.inFlight = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.inFlight = false
		g.mu.Unlock()
	}()

	g.startedOnce.Do(func() { close(g.started) })
	<-g.release
	return engine.Result{}, nil
}

func (g *gatedRunner) Candidates(context.Context, string) ([]engine.Candidate, error) {
	return nil, nil
}

func (g *gatedRunner) ConfirmDelete(context.Context, string, string, string) error { return nil }

func (g *gatedRunner) RuleCopies(context.Context, string) ([]engine.Candidate, error) {
	return nil, nil
}

func (g *gatedRunner) DeleteRuleCopies(context.Context, string, string, string) (engine.Result, error) {
	return engine.Result{}, nil
}

func (g *gatedRunner) Rebuild(context.Context, string) error { return nil }

func TestRulesPageListsRulesAndNewForm(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	rec := get(t, srv, "/rules")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rules = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	for _, want := range []string{
		"Семейный календарь", "family", "Работа", "Семья", "/cal/work/", "/cal/family/",
		"Edit", "Disable", "Delete", "New rule", "Create rule",
		// Field checkboxes, minus attendees (Phase 2).
		`value="title"`, `value="recurrence"`, `value="description"`,
		`value="location"`, `value="url"`, `value="alarms"`,
		"Copy private events",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("rules page does not contain %q", want)
		}
	}
	if strings.Contains(body, "attendees") {
		t.Error("rules page offers the attendees field, which is Phase 2")
	}

	// The date field is checked and disabled, and a hidden input carries it, so
	// the browser can never submit the form without it.
	if !strings.Contains(body, `name="fields" value="date" checked disabled`) {
		t.Error("rules page does not render the date field checked and disabled")
	}
	if !strings.Contains(body, `<input type="hidden" name="fields" value="date">`) {
		t.Error("rules page does not carry the locked date field as a hidden input")
	}

	// The new-rule defaults: config's interval and today in the configured zone
	// (fixedNow is 12:00 UTC, which is 15:00 in Moscow).
	if !strings.Contains(body, `name="interval" value="10m"`) {
		t.Error("new-rule form does not default interval to the configured one")
	}
	if !strings.Contains(body, `name="sync_from" value="2026-11-16"`) {
		t.Error("new-rule form does not default sync_from to today in the configured zone")
	}
	if !csrfMetaPattern.MatchString(body) {
		t.Error("rules page rendered no csrf-token meta tag")
	}
}

// TestNewRuleDefaultsCopyPrivateEvents pins the safe default: Yandex marks
// almost every event of a corporate calendar CLASS:PRIVATE, so a fresh rule
// that filtered them out would mirror an empty calendar without saying so.
func TestNewRuleDefaultsCopyPrivateEvents(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	if !srv.newRuleDefaults().IncludePrivate {
		t.Error("newRuleDefaults().IncludePrivate = false, want true")
	}
	body := get(t, srv, "/rules").Body.String()
	if !strings.Contains(body, `name="include_private" checked`) {
		t.Error("the new-rule form does not render \"Copy private events\" checked")
	}
}

func TestRuleRejectsSameSourceAndTarget(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/rules")
	before := accountsBytes(t, cfg.DataDir)

	values := validRuleValues()
	values.Set("target_calendar", "/cal/family/")
	rec := postForm(t, srv, "/rules", values, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /rules with source == target = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "cannot be the same") {
		t.Errorf("refusal does not say the calendars are the same: %s", rec.Body.String())
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a refused rule changed accounts.json")
	}
	if strings.Contains(logs.String(), "action=create") {
		t.Errorf("a refused rule wrote an audit line:\n%s", logs.String())
	}
}

func TestRuleRejectsSecondPair(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules")
	before := accountsBytes(t, cfg.DataDir)

	// The fixture already mirrors work -> family; a second rule for the same
	// pair would copy every event twice.
	values := validRuleValues()
	values.Set("source_calendar", "/cal/work/")
	values.Set("target_calendar", "/cal/family/")
	rec := postForm(t, srv, "/rules", values, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /rules with a taken pair = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"already used", "Семейный календарь"} {
		if !strings.Contains(body, want) {
			t.Errorf("refusal does not contain %q: %s", want, body)
		}
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a refused rule changed accounts.json")
	}
}

func TestDateFieldCannotBeUnchecked(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules")
	before := accountsBytes(t, cfg.DataDir)

	values := validRuleValues()
	values.Set("fields", "title") // date removed: a VEVENT without DTSTART is invalid
	rec := postForm(t, srv, "/rules", values, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /rules without date = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "cannot be unchecked") {
		t.Errorf("refusal does not explain that date cannot be cleared: %s", body)
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a refused rule changed accounts.json")
	}
}

func TestEditCannotChangeEndpoints(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules/family")

	// Changing the target would silently start mirroring into another calendar
	// and stop maintaining the old copies.
	values := url.Values{
		"name":              {"Семейный календарь"},
		"enabled":           {"on"},
		"source_connection": {"icloud"},
		"source_calendar":   {"/cal/work/"},
		"target_connection": {"icloud"},
		"target_calendar":   {"/cal/work/"},
		"fields":            {"title", "date"},
		"sync_from":         {"2025-01-01"},
		"interval":          {"10m"},
	}
	rec := postForm(t, srv, "/rules/family", values, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /rules/family with new endpoints = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"cannot be changed", "delete", "create"} {
		if !strings.Contains(body, want) {
			t.Errorf("refusal does not contain %q: %s", want, body)
		}
	}
	rules := readRulesFile(t, cfg.DataDir)
	got := findFileRule(t, rules, "family")
	if got.Source.Calendar != "/cal/work/" || got.Target.Calendar != "/cal/family/" {
		t.Errorf("rule endpoints = %+v -> %+v, want the stored pair unchanged", got.Source, got.Target)
	}
}

func TestEditFormShowsEndpointsReadOnly(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	rec := get(t, srv, "/rules/family")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rules/family = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Source and target are fixed",
		`<input type="hidden" name="source_connection" value="icloud">`,
		`<input type="hidden" name="source_calendar" value="/cal/work/">`,
		`<input type="hidden" name="target_connection" value="icloud">`,
		`<input type="hidden" name="target_calendar" value="/cal/family/">`,
		"Save rule",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("edit form does not contain %q", want)
		}
	}
	// The endpoints are not offered as choices on an existing rule.
	if strings.Contains(body, `name="source_calendar" disabled`) {
		t.Error("edit form still offers a source calendar select")
	}
}

func TestCreateRuleSavesFields(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	values := validRuleValues()
	values.Set("name", "  Обратное зеркало  ")
	values.Set("fields", "description") // deliberately out of order; date is in the hidden field only
	values["fields"] = append(values["fields"], "title", "date", "recurrence")
	rec := postForm(t, srv, "/rules", values, cookie, token)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /rules = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/rules" {
		t.Errorf("Location = %q, want /rules", got)
	}

	rules := readRulesFile(t, cfg.DataDir)
	if len(rules) != 2 {
		t.Fatalf("accounts.json has %d rules, want the fixture rule plus the new one", len(rules))
	}
	var created ruleFile
	for _, rule := range rules {
		if rule.ID != "family" {
			created = rule
		}
	}
	if !strings.HasPrefix(created.ID, "r-") {
		t.Errorf("new rule id = %q, want an r- prefix", created.ID)
	}
	if created.Name != "Обратное зеркало" {
		t.Errorf("stored name = %q, want the trimmed submitted one", created.Name)
	}
	if !created.Enabled {
		t.Error("new rule is not enabled although the form said so")
	}
	if created.Source.Connection != "icloud" || created.Source.Calendar != "/cal/family/" ||
		created.Target.Connection != "icloud" || created.Target.Calendar != "/cal/work/" {
		t.Errorf("stored endpoints = %+v -> %+v, want icloud family -> work", created.Source, created.Target)
	}
	// Fields are stored in the form's canonical order, and always with date.
	wantFields := []string{"title", "date", "recurrence", "description"}
	if len(created.Fields) != len(wantFields) {
		t.Fatalf("stored fields = %v, want %v", created.Fields, wantFields)
	}
	for i := range wantFields {
		if created.Fields[i] != wantFields[i] {
			t.Fatalf("stored fields = %v, want %v", created.Fields, wantFields)
		}
	}
	if !created.IncludePrivate {
		t.Error("stored include_private = false, want true")
	}
	if created.SyncFrom != "2025-01-01" || created.Interval != "30m" {
		t.Errorf("stored sync_from/interval = %q/%q, want 2025-01-01/30m", created.SyncFrom, created.Interval)
	}

	audit := logs.String()
	for _, want := range []string{"action=create", "rule=" + created.ID} {
		if !strings.Contains(audit, want) {
			t.Errorf("audit log does not contain %q:\n%s", want, audit)
		}
	}
}

func TestCreateRuleRejectsUnknownCalendar(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules")
	before := accountsBytes(t, cfg.DataDir)

	values := validRuleValues()
	values.Set("source_calendar", "/cal/missing/")
	rec := postForm(t, srv, "/rules", values, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /rules with an unknown calendar = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "does not contain") {
		t.Errorf("refusal does not name the missing calendar: %s", body)
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a refused rule changed accounts.json")
	}
}

func TestCreateRuleRejectsBadSyncFromAndInterval(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value string
		want  string
	}{
		{"empty sync_from", "sync_from", "", "Enter a start date"},
		{"unparsable sync_from", "sync_from", "16.11.2026", "YYYY-MM-DD"},
		{"unparsable interval", "interval", "invalid", "Invalid interval"},
		{"zero interval", "interval", "0s", "greater than zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
			cookie, token := csrfFromPage(t, srv, "/rules")
			before := accountsBytes(t, cfg.DataDir)

			values := validRuleValues()
			values.Set(tc.key, tc.value)
			rec := postForm(t, srv, "/rules", values, cookie, token)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST /rules with %s = %d, want 400; body: %s", tc.name, rec.Code, rec.Body.String())
			}
			if body := rec.Body.String(); !strings.Contains(body, tc.want) {
				t.Errorf("refusal does not contain %q: %s", tc.want, body)
			}
			if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
				t.Error("a refused rule changed accounts.json")
			}
		})
	}
}

func TestEditRuleSavesChanges(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/rules/family")

	values := url.Values{
		"name":              {"Семья (новая)"},
		"source_connection": {"icloud"},
		"source_calendar":   {"/cal/work/"},
		"target_connection": {"icloud"},
		"target_calendar":   {"/cal/family/"},
		// enabled is omitted: the form's checkbox was cleared.
		"fields":          {"title", "date", "description", "location"},
		"include_private": {"on"},
		"sync_from":       {"2024-06-01"},
		"interval":        {"1h"},
	}
	rec := postForm(t, srv, "/rules/family", values, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /rules/family = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}

	rules := readRulesFile(t, cfg.DataDir)
	got := findFileRule(t, rules, "family")
	if got.Name != "Семья (новая)" || got.Enabled || got.SyncFrom != "2024-06-01" || got.Interval != "1h" {
		t.Errorf("stored rule = %+v, want the submitted name/disabled/sync_from/interval", got)
	}
	if len(got.Fields) != 4 || got.Fields[0] != "title" || got.Fields[2] != "description" {
		t.Errorf("stored fields = %v, want title,date,description,location", got.Fields)
	}
	if !got.IncludePrivate {
		t.Error("stored include_private = false, want true")
	}
	if !strings.Contains(logs.String(), "action=update") || !strings.Contains(logs.String(), "rule=family") {
		t.Errorf("audit log has no update line:\n%s", logs.String())
	}
}

func TestEditKeepsUnknownRuleKeys(t *testing.T) {
	fixture := strings.Replace(connectionsAccountsJSON,
		`"id": "family",`,
		`"id": "family", "custom": {"keep": "me"},`, 1)
	if fixture == connectionsAccountsJSON {
		t.Fatal("fixture edit did not apply")
	}
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, fixture, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules/family")

	values := url.Values{
		"name":              {"Семейный календарь"},
		"enabled":           {"on"},
		"source_connection": {"icloud"},
		"source_calendar":   {"/cal/work/"},
		"target_connection": {"icloud"},
		"target_calendar":   {"/cal/family/"},
		"fields":            {"title", "date"},
		"sync_from":         {"2025-01-01"},
		"interval":          {"10m"},
	}
	rec := postForm(t, srv, "/rules/family", values, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /rules/family = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}

	got := findFileRule(t, readRulesFile(t, cfg.DataDir), "family")
	var custom map[string]string
	if err := json.Unmarshal(got.Custom, &custom); err != nil {
		t.Fatalf("unknown key custom is not readable JSON: %v: %s", err, got.Custom)
	}
	if custom["keep"] != "me" {
		t.Errorf("unknown key custom = %s, want it carried through the save", got.Custom)
	}
}

func TestRuleSaveStaleRevisionDoesNotOverwrite(t *testing.T) {
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules/family")

	external := strings.Replace(connectionsAccountsJSON, `"name": "Запасной"`, `"name": "Запасной (правка на диске)"`, 1)
	external = strings.Replace(external, `"name": "iCloud"`, `"name": "iCloud (правка на диске)"`, 1)
	if err := os.WriteFile(filepath.Join(cfg.DataDir, "accounts.json"), []byte(external), 0o600); err != nil {
		t.Fatalf("edit accounts.json behind the server's back: %v", err)
	}

	values := url.Values{
		"name":              {"Семейный календарь"},
		"enabled":           {"on"},
		"source_connection": {"icloud"},
		"source_calendar":   {"/cal/work/"},
		"target_connection": {"icloud"},
		"target_calendar":   {"/cal/family/"},
		"fields":            {"title", "date"},
		"sync_from":         {"2025-01-01"},
		"interval":          {"10m"},
	}
	rec := postForm(t, srv, "/rules/family", values, cookie, token)

	if rec.Code != http.StatusConflict {
		t.Fatalf("POST /rules/family with a stale revision = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "changed on disk") {
		t.Errorf("conflict page has no Russian conflict message: %s", body)
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(after, []byte(external)) {
		t.Errorf("a stale save overwrote the file:\nwant: %s\ngot:  %s", external, after)
	}
}

func TestToggleFlipsEnabled(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	rec := postForm(t, srv, "/rules/family/toggle", url.Values{}, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /rules/family/toggle = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if got := findFileRule(t, readRulesFile(t, cfg.DataDir), "family"); got.Enabled {
		t.Error("toggle did not disable the enabled rule")
	}

	cookie, token = csrfFromPage(t, srv, "/rules")
	if rec := postForm(t, srv, "/rules/family/toggle", url.Values{}, cookie, token); rec.Code != http.StatusSeeOther {
		t.Fatalf("second POST /rules/family/toggle = %d, want 303", rec.Code)
	}
	if got := findFileRule(t, readRulesFile(t, cfg.DataDir), "family"); !got.Enabled {
		t.Error("second toggle did not re-enable the rule")
	}
	if !strings.Contains(logs.String(), "action=toggle") || !strings.Contains(logs.String(), "rule=family") {
		t.Errorf("audit log has no toggle line:\n%s", logs.String())
	}
}

func TestDeleteRuleRemovesOnlyTheRule(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	rec := postForm(t, srv, "/rules/family/delete", url.Values{}, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /rules/family/delete = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if rules := readRulesFile(t, cfg.DataDir); len(rules) != 0 {
		t.Errorf("accounts.json still has rules: %+v", rules)
	}
	_, doc := readAccounts(t, cfg.DataDir)
	if _, ok := connectionByID(doc, "icloud"); !ok {
		t.Error("deleting the rule removed the connection too")
	}
	if !strings.Contains(logs.String(), "action=delete") || !strings.Contains(logs.String(), "rule=family") {
		t.Errorf("audit log has no delete line:\n%s", logs.String())
	}
}

func TestUnknownRuleReturns404(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	rec := get(t, srv, "/rules/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /rules/nope = %d, want 404", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "not found") {
		t.Errorf("404 page has no Russian message: %s", body)
	}
}

func TestRunInvokesEngineAndRedirects(t *testing.T) {
	cfg := testConfig(t)
	runner := &recordingRunner{result: engine.Result{Counters: status.Counters{Created: 2, Updated: 1}}}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	rec := postForm(t, srv, "/rules/family/run", url.Values{}, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /rules/family/run = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("run Location = %q, want / (the status page)", got)
	}
	calls := runner.recorded()
	if len(calls) != 1 || calls[0].RuleID != "family" || calls[0].Dry {
		t.Errorf("runner calls = %+v, want one real run of family", calls)
	}
}

func TestDryRunRendersResultWithoutWriting(t *testing.T) {
	cfg := testConfig(t)
	runner := &recordingRunner{result: engine.Result{Counters: status.Counters{Created: 3, Skipped: 1}}}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
	})
	cookie, token := csrfFromPage(t, srv, "/rules")
	before := accountsBytes(t, cfg.DataDir)

	rec := postForm(t, srv, "/rules/family/dry-run", url.Values{}, cookie, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /rules/family/dry-run = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"Dry run", "created 3", "Nothing was written"} {
		if !strings.Contains(body, want) {
			t.Errorf("dry-run result does not contain %q: %s", want, body)
		}
	}
	calls := runner.recorded()
	if len(calls) != 1 || calls[0].RuleID != "family" || !calls[0].Dry {
		t.Errorf("runner calls = %+v, want one dry run of family", calls)
	}
	if after := accountsBytes(t, cfg.DataDir); !bytes.Equal(before, after) {
		t.Error("a dry run changed accounts.json")
	}
}

func TestRunErrorIsServerErrorWithText(t *testing.T) {
	cfg := testConfig(t)
	runner := &recordingRunner{err: errTestRunFailed}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	rec := postForm(t, srv, "/rules/family/run", url.Values{}, cookie, token)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /rules/family/run with a failing engine = %d, want 500; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, errTestRunFailed.Error()) {
		t.Errorf("run error page does not show the engine error text: %s", body)
	}
}

func TestRulePageEscapesEngineError(t *testing.T) {
	cfg := testConfig(t)
	runner := &recordingRunner{err: errors.New(`<script>alert("x")</script>`)}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	rec := postForm(t, srv, "/rules/family/run", url.Values{}, cookie, token)
	body := rec.Body.String()
	if strings.Contains(body, "<script>alert") {
		t.Error("rule page rendered the engine error as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("rule page did not escape the engine error")
	}
}

func TestRunWithoutRunnerIsServerError(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})
	cookie, token := csrfFromPage(t, srv, "/rules")

	rec := postForm(t, srv, "/rules/family/run", url.Values{}, cookie, token)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST /rules/family/run without a runner = %d, want 500; body: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "sync engine") {
		t.Errorf("refusal does not say the engine is missing: %s", body)
	}
}

func TestRunButtonsHiddenWithoutRunner(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})
	body := get(t, srv, "/rules").Body.String()
	if strings.Contains(body, "Dry run") || strings.Contains(body, "Run now") {
		t.Error("rules page offers run buttons although no runner is wired")
	}
}

func TestRunWhileRunningReturns409(t *testing.T) {
	cfg := testConfig(t)
	runner := &gatedRunner{started: make(chan struct{}), release: make(chan struct{})}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	firstDone := make(chan int, 1)
	go func() {
		rec := postForm(t, srv, "/rules/family/run", url.Values{}, cookie, token)
		firstDone <- rec.Code
	}()

	select {
	case <-runner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first run never reached the runner")
	}

	second := postForm(t, srv, "/rules/family/run", url.Values{}, cookie, token)
	if second.Code != http.StatusConflict {
		t.Fatalf("second concurrent run = %d, want 409; body: %s", second.Code, second.Body.String())
	}
	if body := second.Body.String(); !strings.Contains(body, "already in progress") {
		t.Errorf("409 page has no Russian message about the running rule: %s", body)
	}

	close(runner.release)
	select {
	case code := <-firstDone:
		if code != http.StatusSeeOther {
			t.Errorf("first run = %d, want 303 once the runner finished", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first run did not finish after being released")
	}
}

// TestRuleFormSaysCopyEditsAreReverted pins the contract the design requires a
// person to read before they rely on the mirror: the target copy is a shop
// window of the source, and editing it is undone by the next run.
func TestRuleFormSaysCopyEditsAreReverted(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	for _, path := range []string{"/rules", "/rules/family"} {
		body := get(t, srv, path).Body.String()
		if !strings.Contains(body, "Edits made to copies in the target calendar are not preserved") {
			t.Errorf("the rule form at %s does not warn that copy edits are reverted:\n%s", path, body)
		}
	}
}

// TestRulePageShowsLastRunErrorCount pins the rule page's half of the error
// visibility: the operator who opens a rule to act on a problem sees how many
// objects the last run could not handle, with the way to the errors screen.
func TestRulePageShowsLastRunErrorCount(t *testing.T) {
	st := status.Status{Version: 1, Rules: map[string]*status.RuleStatus{
		"family": {Errors: []status.Entry{{Action: "guard", Text: "приглашение"}}},
	}}
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, st)

	body := get(t, srv, "/rules/family").Body.String()
	for _, want := range []string{
		"Last run: 1 unhandled object.",
		`href="/rules/family/errors"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("rule page does not contain %q:\n%s", want, body)
		}
	}

	// A rule whose last run was clean says nothing about errors.
	quiet := status.Status{Version: 1, Rules: map[string]*status.RuleStatus{"family": {}}}
	quietServer := newTestServer(t, testConfig(t), connectionsAccountsJSON, quiet)
	if body := get(t, quietServer, "/rules/family").Body.String(); strings.Contains(body, "unhandled") {
		t.Errorf("rule page shows an error warning for a clean run:\n%s", body)
	}
}

// cancelAwareRunner blocks in Run until the test releases it and records the
// context it was handed, which is how the test tells whether a cancelled HTTP
// request reached the engine.
type cancelAwareRunner struct {
	*recordingRunner
	started chan struct{}
	release chan struct{}
	ctxErr  chan error
}

func (r *cancelAwareRunner) Run(ctx context.Context, _ string, _ bool) (engine.Result, error) {
	close(r.started)
	<-r.release
	r.ctxErr <- ctx.Err()
	return engine.Result{}, nil
}

// TestCancelledRequestDoesNotAbortTheManualRun pins the operator's contract: a
// browser that gives up, a proxy with a short timeout or a closed tab must not
// abort a pass that is already reading hundreds of objects. The run outlives
// the request; only its own deadline can stop it.
func TestCancelledRequestDoesNotAbortTheManualRun(t *testing.T) {
	cfg := testConfig(t)
	runner := &cancelAwareRunner{
		recordingRunner: &recordingRunner{},
		started:         make(chan struct{}),
		release:         make(chan struct{}),
		ctxErr:          make(chan error, 1),
	}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
	})
	cookie, token := csrfFromPage(t, srv, "/rules")

	reqCtx, cancelRequest := context.WithCancel(context.Background())
	values := url.Values{csrfFieldName: {token}}
	req := httptest.NewRequest(http.MethodPost, "/rules/family/run", strings.NewReader(values.Encode())).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()

	handlerDone := make(chan struct{})
	go func() {
		srv.Handler().ServeHTTP(rec, req)
		close(handlerDone)
	}()

	select {
	case <-runner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the manual run never reached the runner")
	}

	// The browser is gone while the run is still working.
	cancelRequest()
	close(runner.release)

	select {
	case err := <-runner.ctxErr:
		if err != nil {
			t.Errorf("the manual run was cancelled with the request: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not finish after the request was cancelled")
	}
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not finish after the run ended")
	}
	if rec.Code != http.StatusSeeOther {
		t.Errorf("POST /rules/family/run after a cancelled request = %d, want 303", rec.Code)
	}
}
