package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-ical"

	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
)

// opsRunner is a stand-in for *engine.Runner on the operational screens: it
// answers with the candidate list the test hands it and remembers every call, so
// the page can be checked against the engine surface it is supposed to use.
type opsRunner struct {
	mu sync.Mutex

	candidates    map[string][]engine.Candidate
	candidatesErr error
	candidatesFor []string

	copies    map[string][]engine.Candidate
	copiesErr error
	copiesFor []string

	confirmCalls     []confirmCall
	confirmErr       error
	deleteCopyCalls  []confirmCall
	deleteCopyResult engine.Result
	deleteCopyErr    error
	rebuildCalls     []string
	rebuildErr       error
}

type confirmCall struct {
	RuleID   string
	RunID    string
	ListHash string
}

func (r *opsRunner) Run(context.Context, string, bool) (engine.Result, error) {
	return engine.Result{}, nil
}

func (r *opsRunner) Candidates(_ context.Context, ruleID string) ([]engine.Candidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.candidatesFor = append(r.candidatesFor, ruleID)
	return r.candidates[ruleID], r.candidatesErr
}

func (r *opsRunner) ConfirmDelete(_ context.Context, ruleID, runID, listHash string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.confirmCalls = append(r.confirmCalls, confirmCall{RuleID: ruleID, RunID: runID, ListHash: listHash})
	return r.confirmErr
}

func (r *opsRunner) RuleCopies(_ context.Context, ruleID string) ([]engine.Candidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.copiesFor = append(r.copiesFor, ruleID)
	return r.copies[ruleID], r.copiesErr
}

func (r *opsRunner) DeleteRuleCopies(_ context.Context, ruleID, runID, listHash string) (engine.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteCopyCalls = append(r.deleteCopyCalls, confirmCall{RuleID: ruleID, RunID: runID, ListHash: listHash})
	return r.deleteCopyResult, r.deleteCopyErr
}

func (r *opsRunner) Rebuild(_ context.Context, ruleID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rebuildCalls = append(r.rebuildCalls, ruleID)
	return r.rebuildErr
}

func (r *opsRunner) candidateQueries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.candidatesFor...)
}

func (r *opsRunner) confirms() []confirmCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]confirmCall(nil), r.confirmCalls...)
}

func (r *opsRunner) deletedCopies() []confirmCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]confirmCall(nil), r.deleteCopyCalls...)
}

func (r *opsRunner) copyQueries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.copiesFor...)
}

func (r *opsRunner) rebuilds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.rebuildCalls...)
}

// newSnapshotCalDAV serves the two calls a snapshot makes: a Depth: 1 PROPFIND
// on the target collection, then a GET per object. The snapshot therefore runs
// through the real caldavkit client rather than around it.
func newSnapshotCalDAV(t *testing.T, collection string, objects map[string]string) *httptest.Server {
	t.Helper()
	return newSnapshotCalDAVAt(t, collection, objects, false)
}

// newSnapshotCalDAVAt is newSnapshotCalDAV with a choice of href spelling: a
// server may answer the listing with a path (the usual case) or with an
// absolute URL (a shard redirect), and both name the same object.
func newSnapshotCalDAVAt(t *testing.T, collection string, objects map[string]string, absolute bool) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hrefOf := func(name string) string {
			if absolute {
				return srv.URL + collection + name
			}
			return collection + name
		}
		switch r.Method {
		case "PROPFIND":
			if got := r.Header.Get("Depth"); got != "1" {
				t.Errorf("snapshot PROPFIND Depth = %q, want 1", got)
			}
			var body strings.Builder
			body.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
			body.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`)
			// The collection itself, which ListObjects must skip.
			body.WriteString(`<d:response><d:href>` + collection + `</d:href><d:propstat><d:prop>` +
				`<d:resourcetype><d:collection/></d:resourcetype></d:prop>` +
				`<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			for href := range objects {
				body.WriteString(`<d:response><d:href>` + hrefOf(href) + `</d:href><d:propstat><d:prop>` +
					`<d:getetag>"` + href + `-etag"</d:getetag></d:prop>` +
					`<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
			}
			body.WriteString(`</d:multistatus>`)
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, body.String())
		case http.MethodGet:
			name := strings.TrimPrefix(r.URL.Path, collection)
			object, ok := objects[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
			_, _ = io.WriteString(w, object)
		default:
			t.Errorf("snapshot fake: unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// timezoneObject is one target object as a calendar client stores it: a VEVENT
// plus the VTIMEZONE its DTSTART refers to. Every object carries its own copy of
// the time zone, which is what the snapshot has to merge.
func timezoneObject(uid, summary string) string {
	return strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//calmirror test//EN",
		"BEGIN:VTIMEZONE",
		"TZID:Europe/Moscow",
		"BEGIN:STANDARD",
		"DTSTART:19700101T000000",
		"TZOFFSETFROM:+0300",
		"TZOFFSETTO:+0300",
		"TZNAME:MSK",
		"END:STANDARD",
		"END:VTIMEZONE",
		"BEGIN:VEVENT",
		"UID:" + uid,
		"DTSTAMP:20260101T000000Z",
		"DTSTART;TZID=Europe/Moscow:20260201T090000",
		"SUMMARY:" + summary,
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
}

func TestCandidatesPageListsServerComputedHrefs(t *testing.T) {
	candidates := []engine.Candidate{
		{Href: "/cal/family/cm-aaaa.ics", UID: "gone@example.com", Reason: "source-gone"},
		{Href: "/cal/family/cm-bbbb.ics", UID: "private@example.com", Reason: "private"},
	}
	runner := &opsRunner{candidates: map[string][]engine.Candidate{"family": candidates}}
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1, RunID: "run-7"},
		func(deps *Deps) { deps.Runner = runner })

	rec := get(t, srv, "/rules/family/candidates")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rules/family/candidates = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	for _, want := range []string{
		"/cal/family/cm-aaaa.ics",
		"/cal/family/cm-bbbb.ics",
		"gone@example.com",
		"private@example.com",
		// The reason is shown in words, not only as the engine's key.
		"source event disappeared",
		"private",
		`name="run_id" value="run-7"`,
		`name="list_hash" value="` + engine.CandidateHash(candidates) + `"`,
		`name="csrf_token"`,
		`action="/rules/family/confirm-delete"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("candidates page does not contain %q:\n%s", want, body)
		}
	}

	// The list is the server's: the form carries the run and the hash, never a
	// list of hrefs the browser could invent.
	if strings.Contains(body, `name="href"`) {
		t.Error("candidates page renders hrefs as form fields: the confirmation must carry the server-computed list only")
	}
	if got := runner.candidateQueries(); len(got) != 1 || got[0] != "family" {
		t.Errorf("Runner.Candidates calls = %v, want one for family", got)
	}
}

func TestConfirmDeleteRejectsForeignHash(t *testing.T) {
	candidates := []engine.Candidate{
		{Href: "/cal/family/cm-aaaa.ics", UID: "gone@example.com", Reason: "source-gone"},
	}
	cfg := testConfig(t)
	runner := &opsRunner{candidates: map[string][]engine.Candidate{"family": candidates}}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1, RunID: "run-7"},
		func(deps *Deps) { deps.Runner = runner })

	cookie, token := csrfFromPage(t, srv, "/rules/family/candidates")

	// A well-formed digest of some other list: the engine would accept its
	// shape, so the web layer's own comparison is the only gate.
	foreign := strings.Repeat("ab", 32)
	rec := postForm(t, srv, "/rules/family/confirm-delete", url.Values{
		"run_id":    {"run-7"},
		"list_hash": {foreign},
	}, cookie, token)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST confirm-delete with a foreign hash = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"changed", "nothing was written"} {
		if !strings.Contains(body, want) {
			t.Errorf("refusal does not contain %q:\n%s", want, body)
		}
	}
	if got := runner.confirms(); len(got) != 0 {
		t.Errorf("ConfirmDelete called for a foreign hash: %+v", got)
	}
	st, err := status.Load(cfg.DataDir)
	if err != nil {
		t.Fatalf("status.Load: %v", err)
	}
	if rs := st.Rules["family"]; rs != nil && rs.PendingConfirm != nil {
		t.Errorf("a refused confirmation was written: %+v", rs.PendingConfirm)
	}

	// The list the page actually showed is accepted, and the confirmation
	// carries the hash the server recomputed, not the one the form sent.
	want := engine.CandidateHash(candidates)
	cookie, token = csrfFromPage(t, srv, "/rules/family/candidates")
	rec = postForm(t, srv, "/rules/family/confirm-delete", url.Values{
		"run_id":    {"run-7"},
		"list_hash": {strings.ToUpper(want)},
	}, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST confirm-delete with the page's own hash = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("confirm-delete Location = %q, want / (the status page)", got)
	}
	got := runner.confirms()
	if len(got) != 1 || got[0] != (confirmCall{RuleID: "family", RunID: "run-7", ListHash: want}) {
		t.Errorf("ConfirmDelete calls = %+v, want one for family/run-7/the server's hash", got)
	}
}

func TestCandidatesPageOffersDeleteCopiesOnlyForARuleBeingDeleted(t *testing.T) {
	candidates := []engine.Candidate{
		{Href: "/cal/family/cm-aaaa.ics", UID: "gone@example.com", Reason: "source-gone"},
	}
	// The rule-deletion flow shows every copy the rule owns, live sources
	// included, so its list is not the ordinary candidate list.
	copies := []engine.Candidate{
		{Href: "/cal/family/cm-aaaa.ics", UID: "live@example.com"},
		{Href: "/cal/family/cm-bbbb.ics", UID: "invited@example.com", Reason: "invitation"},
	}
	runner := &opsRunner{
		candidates: map[string][]engine.Candidate{"family": candidates},
		copies:     map[string][]engine.Candidate{"family": copies},
	}
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1, RunID: "run-7"},
		func(deps *Deps) { deps.Runner = runner })

	plain := get(t, srv, "/rules/family/candidates").Body.String()
	if strings.Contains(plain, "Delete copies") {
		t.Error("the ordinary candidates page offers copy deletion: that action belongs to the rule-deletion flow only")
	}
	if !strings.Contains(plain, "Confirm") {
		t.Error("the ordinary candidates page does not offer the confirmation form")
	}

	duringDelete := get(t, srv, "/rules/family/candidates?delete=1").Body.String()
	for _, want := range []string{
		"Delete copies",
		`action="/rules/family/confirm-delete?delete=1"`,
		`action="/rules/family/delete"`,
		"/cal/family/cm-bbbb.ics",
		"copy became an invitation",
	} {
		if !strings.Contains(duringDelete, want) {
			t.Errorf("the candidates page of a rule being deleted does not contain %q:\n%s", want, duringDelete)
		}
	}
	// The rule-deletion flow reuses the existing delete POST and the existing
	// confirmation; it adds no second way to approve a list.
	if strings.Contains(duringDelete, `name="href"`) {
		t.Error("the rule-deletion flow renders hrefs as form fields")
	}
	if got := runner.copyQueries(); len(got) != 1 || got[0] != "family" {
		t.Errorf("Runner.RuleCopies calls = %v, want one for family", got)
	}
	if got := runner.candidateQueries(); len(got) != 1 || got[0] != "family" {
		t.Errorf("Runner.Candidates calls = %v, want only the plain page's one", got)
	}
}

// TestConfirmDeleteCopiesDeletesAfterHashCheck covers the ?delete=1 confirmation:
// the page's own hash approves the list and the engine deletes it now, while a
// foreign hash approves nothing and changes nothing.
func TestConfirmDeleteCopiesDeletesAfterHashCheck(t *testing.T) {
	copies := []engine.Candidate{
		{Href: "/cal/family/cm-aaaa.ics", UID: "live@example.com"},
		{Href: "/cal/family/cm-bbbb.ics", UID: "invited@example.com", Reason: "invitation"},
	}
	cfg := testConfig(t)
	runner := &opsRunner{
		copies: map[string][]engine.Candidate{"family": copies},
	}
	runner.deleteCopyResult = engine.Result{
		Counters: status.Counters{Deleted: 1, Skipped: 1},
		Errors:   []status.Entry{{Action: "guard", UID: "invited@example.com"}},
	}
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1, RunID: "run-7"},
		func(deps *Deps) { deps.Runner = runner })

	cookie, token := csrfFromPage(t, srv, "/rules/family/candidates?delete=1")

	// A well-formed digest of some other list approves nothing.
	rec := postForm(t, srv, "/rules/family/confirm-delete?delete=1", url.Values{
		"run_id":    {"run-7"},
		"list_hash": {strings.Repeat("ab", 32)},
	}, cookie, token)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST confirm-delete with a foreign hash = %d, want 400; body: %s", rec.Code, rec.Body.String())
	}
	if got := runner.deletedCopies(); len(got) != 0 {
		t.Errorf("DeleteRuleCopies called for a foreign hash: %+v", got)
	}

	// The page's own hash approves the list, and the answer says what was done.
	want := engine.CandidateHash(copies)
	cookie, token = csrfFromPage(t, srv, "/rules/family/candidates?delete=1")
	rec = postForm(t, srv, "/rules/family/confirm-delete?delete=1", url.Values{
		"run_id":    {"run-7"},
		"list_hash": {want},
	}, cookie, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST confirm-delete with the page's own hash = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, text := range []string{"Deleted copies: 1.", "Kept: 1"} {
		if !strings.Contains(body, text) {
			t.Errorf("the result page does not contain %q:\n%s", text, body)
		}
	}
	got := runner.deletedCopies()
	if len(got) != 1 || got[0] != (confirmCall{RuleID: "family", RunID: "run-7", ListHash: want}) {
		t.Errorf("DeleteRuleCopies calls = %+v, want one for family/run-7/the server's hash", got)
	}
	// The confirmation is not also written as a pending approval: the list was
	// deleted now, and a later run must not inherit an old one-shot marker.
	if calls := runner.confirms(); len(calls) != 0 {
		t.Errorf("ConfirmDelete was called in the rule-deletion flow: %+v", calls)
	}
}

func TestSnapshotReturnsParsableICS(t *testing.T) {
	objects := map[string]string{
		"cm-ev1.ics": timezoneObject("uid-1", "One"),
		"cm-ev2.ics": timezoneObject("uid-2", "Two"),
	}
	t.Run("merges the collection into one calendar", func(t *testing.T) {
		fake := newSnapshotCalDAV(t, "/cal/family/", objects)
		srv := newTestServer(t, testConfig(t), replaceURL(connectionsAccountsJSON, fake.URL),
			status.Status{Version: 1})

		rec := get(t, srv, "/rules/family/snapshot.ics")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET snapshot = %d, want 200; body: %s", rec.Code, rec.Body.String())
		}
		if got, want := rec.Header().Get("Content-Type"), "text/calendar; charset=utf-8"; got != want {
			t.Errorf("snapshot Content-Type = %q, want %q", got, want)
		}
		if got, want := rec.Header().Get("Content-Disposition"), `attachment; filename="family.ics"`; got != want {
			t.Errorf("snapshot Content-Disposition = %q, want %q", got, want)
		}

		calendar, err := ical.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode()
		if err != nil {
			t.Fatalf("the snapshot does not parse as iCalendar: %v\n%s", err, rec.Body.String())
		}
		var events, timezones int
		uids := map[string]bool{}
		for _, component := range calendar.Children {
			switch component.Name {
			case ical.CompEvent:
				events++
				if uid, err := component.Props.Text(ical.PropUID); err == nil {
					uids[uid] = true
				}
			case ical.CompTimezone:
				timezones++
			}
		}
		if events != 2 {
			t.Errorf("snapshot VEVENTs = %d, want 2", events)
		}
		if !uids["uid-1"] || !uids["uid-2"] {
			t.Errorf("snapshot UIDs = %v, want both objects", uids)
		}
		// Both objects carry the same VTIMEZONE; the merged calendar must have
		// it once or the file repeats a definition.
		if timezones != 1 {
			t.Errorf("snapshot VTIMEZONEs = %d, want 1 after merging duplicates", timezones)
		}
	})

	t.Run("an empty collection is still a calendar", func(t *testing.T) {
		fake := newSnapshotCalDAV(t, "/cal/family/", nil)
		srv := newTestServer(t, testConfig(t), replaceURL(connectionsAccountsJSON, fake.URL),
			status.Status{Version: 1})

		rec := get(t, srv, "/rules/family/snapshot.ics")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET an empty snapshot = %d, want 200; body: %s", rec.Code, rec.Body.String())
		}
		calendar, err := ical.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode()
		if err != nil {
			t.Fatalf("an empty snapshot does not parse as iCalendar: %v\n%s", err, rec.Body.String())
		}
		if len(calendar.Children) != 0 {
			t.Errorf("an empty snapshot has %d components, want none", len(calendar.Children))
		}
	})

	t.Run("an unknown rule is a 404", func(t *testing.T) {
		srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})
		if rec := get(t, srv, "/rules/nope/snapshot.ics"); rec.Code != http.StatusNotFound {
			t.Fatalf("GET the snapshot of an unknown rule = %d, want 404", rec.Code)
		}
	})
}

func TestRestartDrainsAndExits(t *testing.T) {
	cfg := testConfig(t)

	var (
		exitCalls     int
		exitCode      = -1
		bodyAtExit    string
		flushedAtExit bool
	)
	rec := httptest.NewRecorder()
	srv := newTestServer(t, cfg, connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
		deps.Exit = func(code int) {
			exitCalls++
			exitCode = code
			bodyAtExit = rec.Body.String()
			flushedAtExit = rec.Flushed
		}
	})
	cookie, token := csrfFromPage(t, srv, "/")

	values := url.Values{csrfFieldName: {token}}
	req := httptest.NewRequest(http.MethodPost, "/admin/restart", strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	srv.Handler().ServeHTTP(rec, req)

	if exitCalls != 1 {
		t.Fatalf("Exit calls = %d, want exactly one", exitCalls)
	}
	if exitCode != 0 {
		t.Errorf("Exit code = %d, want 0", exitCode)
	}
	if got := rec.Code; got != http.StatusOK {
		t.Errorf("POST /admin/restart = %d, want 200", got)
	}
	// The response has to reach the browser before the process disappears, or
	// the operator sees a dropped connection instead of the explanation.
	if bodyAtExit == "" {
		t.Error("the process exited before the response body was written")
	}
	if !flushedAtExit {
		t.Error("the process exited before the response was flushed")
	}
	if body := rec.Body.String(); !strings.Contains(body, "Restarting") {
		t.Errorf("restart page does not say what happened:\n%s", body)
	}
}

func TestStateRebuildRebuildsEveryRule(t *testing.T) {
	cfg := testConfig(t)
	var logs bytes.Buffer
	runner := &opsRunner{}
	srv := newTestServer(t, cfg, twoRulesAccounts, status.Status{Version: 1}, func(deps *Deps) {
		deps.Runner = runner
		deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	})
	cookie, token := csrfFromPage(t, srv, "/")

	rec := postForm(t, srv, "/state/rebuild", url.Values{}, cookie, token)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /state/rebuild = %d, want 303; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("rebuild Location = %q, want / (the status page)", got)
	}
	if got := runner.rebuilds(); len(got) != 2 || got[0] != "family" || got[1] != "work" {
		t.Errorf("Rebuild calls = %v, want one per stored rule", got)
	}
	if audit := logs.String(); !strings.Contains(audit, "action=rebuild") {
		t.Errorf("audit log has no rebuild line:\n%s", audit)
	}

	t.Run("a failed rebuild is reported", func(t *testing.T) {
		runner := &opsRunner{rebuildErr: errors.New("цель недоступна")}
		srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1}, func(deps *Deps) {
			deps.Runner = runner
		})
		cookie, token := csrfFromPage(t, srv, "/")
		rec := postForm(t, srv, "/state/rebuild", url.Values{}, cookie, token)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("POST /state/rebuild with a failing engine = %d, want 500; body: %s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range []string{"State", "цель недоступна"} {
			if !strings.Contains(body, want) {
				t.Errorf("failed rebuild does not contain %q:\n%s", want, body)
			}
		}
	})
}

func TestErrorsPageListsRecentErrorsNewestFirst(t *testing.T) {
	entries := make([]status.Entry, 0, 25)
	for i := range 25 {
		entries = append(entries, status.Entry{
			At:     fixedNow.Add(-time.Duration(i) * time.Minute),
			UID:    fmt.Sprintf("uid-%02d", i),
			Href:   fmt.Sprintf("/cal/work/ev-%02d.ics", i),
			Action: "put",
			Code:   403,
			Text:   "no-uid-conflict",
		})
	}
	// The newest entry is also the one with markup in it: the page must escape it.
	entries[0].Text = `<script>alert("x")</script>`
	// One refusal comes from the §9.3.3 guard; its action is shown in Russian
	// like every other action.
	entries[5].Action = "guard"
	st := status.Status{
		Version: 1,
		Rules:   map[string]*status.RuleStatus{"family": {Errors: entries}},
	}
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, st)

	rec := get(t, srv, "/rules/family/errors")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /rules/family/errors = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	// The page is the last 20 errors in reverse chronological order: the
	// fixtures are one minute apart with uid-00 the newest, so uid-00..uid-19
	// belong on it and uid-20..uid-24 are too old.
	for _, want := range []string{"uid-00", "uid-19"} {
		if !strings.Contains(body, want) {
			t.Errorf("errors page does not contain %q", want)
		}
	}
	for _, gone := range []string{"uid-20", "uid-21", "uid-24"} {
		if strings.Contains(body, gone) {
			t.Errorf("errors page shows %q: only the last 20 errors belong on it", gone)
		}
	}
	if strings.Index(body, "uid-00") > strings.Index(body, "uid-19") {
		t.Error("errors page is not in reverse chronological order")
	}
	// The page says how many errors the run recorded and that it shows only the
	// first 20 of them, so the truncation is visible.
	for _, want := range []string{"Total errors: 25", "Showing first 20"} {
		if !strings.Contains(body, want) {
			t.Errorf("errors page does not contain %q", want)
		}
	}

	// Labels for the action and the code, and the configured zone.
	for _, want := range []string{"write copy", "copy guard", "403", "16.11.2026 15:00"} {
		if !strings.Contains(body, want) {
			t.Errorf("errors page does not contain %q", want)
		}
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("errors page rendered the error text as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("errors page did not escape the error text")
	}

	if rec := get(t, srv, "/rules/nope/errors"); rec.Code != http.StatusNotFound {
		t.Errorf("GET the errors of an unknown rule = %d, want 404", rec.Code)
	}
}

func TestStatusPageReachesOperationalScreens(t *testing.T) {
	srv := newTestServer(t, testConfig(t), connectionsAccountsJSON, status.Status{Version: 1})

	body := get(t, srv, "/").Body.String()
	for _, want := range []string{
		`action="/state/rebuild"`,
		`action="/admin/restart"`,
		"Rebuild state",
		"Restart process",
		"/rules/family/errors",
		"/rules/family/candidates",
		"/rules/family/snapshot.ics",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status page does not contain %q", want)
		}
	}
}

// TestSnapshotKeepsEveryComponent pins that the rollback artefact is the whole
// target collection, not only its events: a VTODO (or any other non-VCALENDAR
// component) must survive the merge, because the snapshot is what an operator
// restores from after a purge.
func TestSnapshotKeepsEveryComponent(t *testing.T) {
	objects := map[string]string{
		"cm-event.ics":   timezoneObject("uid-1", "One"),
		"cm-todo.ics":    "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calmirror//test//EN\r\nBEGIN:VTODO\r\nUID:todo-1\r\nDTSTAMP:20260101T000000Z\r\nSUMMARY:Buy milk\r\nEND:VTODO\r\nEND:VCALENDAR\r\n",
		"cm-journal.ics": "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calmirror//test//EN\r\nBEGIN:VJOURNAL\r\nUID:journal-1\r\nDTSTAMP:20260101T000000Z\r\nSUMMARY:A note\r\nEND:VJOURNAL\r\nEND:VCALENDAR\r\n",
	}
	fake := newSnapshotCalDAV(t, "/cal/family/", objects)
	srv := newTestServer(t, testConfig(t), replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1})

	rec := get(t, srv, "/rules/family/snapshot.ics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET snapshot = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	calendar, err := ical.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode()
	if err != nil {
		t.Fatalf("the snapshot does not parse as iCalendar: %v\n%s", err, rec.Body.String())
	}
	counts := map[string]int{}
	for _, component := range calendar.Component.Children {
		counts[component.Name]++
	}
	for name, want := range map[string]int{"VEVENT": 1, "VTODO": 1, "VJOURNAL": 1} {
		if counts[name] != want {
			t.Errorf("snapshot has %d %s components, want %d; body:\n%s", counts[name], name, want, rec.Body.String())
		}
	}
}

// A shared family calendar holds objects calmirror never wrote. The snapshot is
// the rollback artefact of this rule's copies only: reading a foreign body costs
// a request and hands the operator somebody else's events.
func TestSnapshotSkipsForeignObjects(t *testing.T) {
	var foreignRead atomic.Int32
	objects := map[string]string{
		"cm-ours.ics": timezoneObject("uid-1", "Ours"),
		"foreign.ics": timezoneObject("uid-2", "Theirs"),
	}
	fake := newSnapshotCalDAV(t, "/cal/family/", objects)
	inner := fake.Config.Handler
	fake.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/foreign.ics") {
			foreignRead.Add(1)
		}
		inner.ServeHTTP(w, r)
	})

	srv := newTestServer(t, testConfig(t), replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1})
	rec := get(t, srv, "/rules/family/snapshot.ics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET snapshot = %d, want 200", rec.Code)
	}
	if got := strings.Count(rec.Body.String(), "BEGIN:VEVENT"); got != 1 {
		t.Fatalf("snapshot has %d VEVENTs, want 1 (only the rule's own copy)", got)
	}
	if foreignRead.Load() != 0 {
		t.Fatalf("snapshot read %d foreign objects, want 0", foreignRead.Load())
	}
}

// saveSnapshotState records one rule's copies in state.json, the way a finished
// run leaves them.
func saveSnapshotState(t *testing.T, dataDir, ruleID string, hrefs ...string) {
	t.Helper()
	st := state.New()
	ruleState := &state.RuleState{RuleFP: "fp", Objects: map[string]*state.ObjectState{}}
	for i, href := range hrefs {
		ruleState.Objects[fmt.Sprintf("source-%d@yandex", i)] = &state.ObjectState{TargetHref: href}
	}
	st.Rules[ruleID] = ruleState
	if err := state.Save(dataDir, st); err != nil {
		t.Fatalf("save state.json: %v", err)
	}
}

// TestSnapshotFallsBackToPrefixWhenStateEmpty verifies that when state.json has
// no records for the rule, the snapshot includes cm-* objects and skips
// unrelated events.
func TestSnapshotFallsBackToPrefixWhenStateEmpty(t *testing.T) {
	objects := map[string]string{
		"cm-0123456789ab.ics": timezoneObject("copy-1@example.com", "Copy one"),
		"cm-cdef.ics":         timezoneObject("copy-2@example.com", "Copy two"),
		"birthday.ics":        timezoneObject("friend@example.com", "Birthday"),
	}
	fake := newSnapshotCalDAV(t, "/cal/family/", objects)
	cfg := testConfig(t)
	srv := newTestServer(t, cfg, replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1})

	rec := get(t, srv, "/rules/family/snapshot.ics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET snapshot = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	calendar, err := ical.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode()
	if err != nil {
		t.Fatalf("the snapshot does not parse as iCalendar: %v\n%s", err, rec.Body.String())
	}
	uids := map[string]bool{}
	for _, component := range calendar.Children {
		if component.Name != ical.CompEvent {
			continue
		}
		if uid, err := component.Props.Text(ical.PropUID); err == nil {
			uids[uid] = true
		}
	}
	for _, want := range []string{"copy-1@example.com", "copy-2@example.com"} {
		if !uids[want] {
			t.Errorf("snapshot UIDs = %v, want copy %q", uids, want)
		}
	}
	if uids["friend@example.com"] {
		t.Error("snapshot holds a foreign event: only the rule's copies belong in it")
	}
}

// TestSnapshotUsesStateRecords verifies that when state records the rule's
// copies, only those records are included in the snapshot.
func TestSnapshotUsesStateRecords(t *testing.T) {
	objects := map[string]string{
		"cm-ours.ics":   timezoneObject("uid-1@example.com", "Ours"),
		"cm-other.ics":  timezoneObject("other-rule@example.com", "Other rule"),
		"unrelated.ics": timezoneObject("other@example.com", "Other"),
	}
	fake := newSnapshotCalDAV(t, "/cal/family/", objects)
	cfg := testConfig(t)
	saveSnapshotState(t, cfg.DataDir, "family", "/cal/family/cm-ours.ics")
	srv := newTestServer(t, cfg, replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1})

	rec := get(t, srv, "/rules/family/snapshot.ics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET snapshot = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	calendar, err := ical.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode()
	if err != nil {
		t.Fatalf("the snapshot does not parse as iCalendar: %v\n%s", err, rec.Body.String())
	}
	var uids []string
	for _, component := range calendar.Children {
		if component.Name != ical.CompEvent {
			continue
		}
		if uid, err := component.Props.Text(ical.PropUID); err == nil {
			uids = append(uids, uid)
		}
	}
	slices.Sort(uids)
	want := []string{"uid-1@example.com"}
	if !slices.Equal(uids, want) {
		t.Errorf("snapshot UIDs = %v, want %v", uids, want)
	}
}

// TestSnapshotMatchesAbsoluteListingHrefs pins the comparison of §9.5: state
// stores a canonical path, a listing may answer an absolute URL for the same
// resource. Comparing the two spellings verbatim would silently drop the copy
// from the snapshot.
func TestSnapshotMatchesAbsoluteListingHrefs(t *testing.T) {
	objects := map[string]string{
		"cm-ours.ics": timezoneObject("uid-1@yandex", "Ours"),
	}
	fake := newSnapshotCalDAVAt(t, "/cal/family/", objects, true)
	cfg := testConfig(t)
	saveSnapshotState(t, cfg.DataDir, "family", "/cal/family/cm-ours.ics")
	srv := newTestServer(t, cfg, replaceURL(connectionsAccountsJSON, fake.URL), status.Status{Version: 1})

	rec := get(t, srv, "/rules/family/snapshot.ics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET snapshot = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if got := strings.Count(rec.Body.String(), "BEGIN:VEVENT"); got != 1 {
		t.Fatalf("snapshot has %d VEVENTs, want 1: an absolute listing href names the copy state recorded; body:\n%s",
			got, rec.Body.String())
	}
}
