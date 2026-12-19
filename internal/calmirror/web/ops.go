package web

// The operational screens of §9.7: the errors table, the deletion-candidate list
// with its one-shot confirmation, the target-collection snapshot, the state
// rebuild and the restart.
//
// Two shapes are deliberate.
//
//  1. The candidate list is always the server's. The page shows exactly what
//     Runner.Candidates computed a moment ago and carries only two form values —
//     the run the list belongs to and the hash of the list — so a browser can
//     neither add an href nor approve a list the server did not compute. The
//     confirmation recomputes the list, compares hashes itself and writes
//     nothing when they differ.
//  2. The restart answers before it exits. The response is written and flushed
//     and only then does Deps.Exit run, so the operator (and the test) sees the
//     explanation instead of a dropped connection.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"

	"github.com/emersion/go-ical"

	"github.com/marriva/calmirror/internal/calmirror/engine"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

const (
	// maxErrorRows is how many errors the screen shows: the last 20, newest
	// first. status.json keeps every error of the last run, and a run may fail
	// on many objects.
	maxErrorRows = 20

	// deleteQuery marks the rule-deletion flow on the candidates page. The
	// query, not a second page, is what tells the page the rule is going away:
	// the delete action keeps the copies, so the two paths share one screen and
	// one confirmation.
	deleteQuery = "delete"

	// unknownRunID is what the confirmation form carries when status.json names
	// no run at all. The engine records the id as provenance only; a rule that
	// never ran has no copies, so this value cannot hide a real list.
	unknownRunID = "no-run"

	// snapshotCalendarProdID identifies the merged calendar in its PRODID, the
	// one property every iCalendar object carries.
	snapshotCalendarProdID = "-//calmirror//snapshot//RU"
)

// registerOpsRoutes adds the operational screens to the mux. Every pattern names
// its method, so the mux answers a wrong method with 405; the POST routes sit
// behind the same CSRF gate as every other unsafe request. POST
// /rules/{id}/delete is not here: the rules screen already owns it.
func (s *Server) registerOpsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /rules/{id}/errors", s.handleErrors)
	mux.HandleFunc("GET /rules/{id}/candidates", s.handleCandidates)
	mux.HandleFunc("POST /rules/{id}/confirm-delete", s.handleConfirmDelete)
	mux.HandleFunc("GET /rules/{id}/snapshot.ics", s.handleSnapshot)
	mux.HandleFunc("POST /state/rebuild", s.handleRebuild)
	mux.HandleFunc("POST /admin/restart", s.handleRestart)
}

// errorRow is one line of the errors table.
type errorRow struct {
	Time   string
	UID    string
	Href   string
	Action string
	Code   string
	Text   string
}

// errorsPage is what errors.html renders.
type errorsPage struct {
	Version     string
	Now         string
	CSRF        string
	RuleID      string
	RuleName    string
	LoadWarning string
	// Total is how many errors the last run recorded; Items is at most the
	// first maxErrorRows of them, newest first.
	Total int
	Shown int
	Items []errorRow
}

// handleErrors renders GET /rules/{id}/errors: the last 20 errors of one rule in
// reverse chronological order, with the action in words and the HTTP code the
// server answered.
func (s *Server) handleErrors(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, rule, ok := findRule(s.store.Accounts(), id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}

	page := errorsPage{RuleID: rule.ID, RuleName: ruleNameOf(rule)}
	statuses, err := status.Load(s.cfg.DataDir)
	if err != nil {
		// A broken status.json is worth showing, not a reason to fail the page:
		// the rule screen still works and the log has the details.
		s.log.Warn("status is unreadable, showing the errors page without it", "err", err)
		page.LoadWarning = "Failed to read status.json: " + err.Error() + ". Errors cannot be displayed."
	}
	rs := statuses.Rules[rule.ID]
	if rs != nil {
		page.Total = len(rs.Errors)
		page.Shown = min(page.Total, maxErrorRows)
	}
	page.Items = s.errorRows(rs)
	s.renderErrorsPage(w, r, http.StatusOK, page)
}

// errorRows turns the stored errors into table rows: newest first, at most
// maxErrorRows of them. Sorting is done on a copy, so the status value the page
// read is never reordered.
func (s *Server) errorRows(rs *status.RuleStatus) []errorRow {
	if rs == nil || len(rs.Errors) == 0 {
		return nil
	}
	ordered := slices.Clone(rs.Errors)
	slices.SortStableFunc(ordered, func(a, b status.Entry) int {
		return b.At.Compare(a.At)
	})
	if len(ordered) > maxErrorRows {
		ordered = ordered[:maxErrorRows]
	}

	rows := make([]errorRow, 0, len(ordered))
	for _, entry := range ordered {
		row := errorRow{
			UID:  entry.UID,
			Href: entry.Href,
			Text: entry.Text,
		}
		row.Time = s.formatTime(entry.At)
		if label, ok := errorActionLabels[entry.Action]; ok {
			row.Action = label
		} else {
			row.Action = entry.Action
		}
		if entry.Code != 0 {
			row.Code = fmt.Sprintf("%d", entry.Code)
		}
		if row.Text == "" {
			row.Text = "error with no message"
		}
		rows = append(rows, row)
	}
	return rows
}

// errorActionLabels says what the engine was doing when an error happened, in
// the words the rest of the page uses. The keys are the actions the engine
// writes into status.Entry.Action; one this build does not know is printed as
// it is, because a missing label must not hide an error.
var errorActionLabels = map[string]string{
	"run":         "run",
	"get":         "read source",
	"get-target":  "read copy",
	"put":         "write copy",
	"delete":      "delete copy",
	"parse":       "parse object",
	"state":       "save state",
	"connect":     "connect",
	"list-source": "list source",
	"list-target": "list target",
	"candidates":  "candidates list",
	"cancel":      "run cancelled",
	"rule":        "rule",
	// guard is §9.3.3 refusing to touch a copy that became an invitation or
	// could not be verified; the text next to it says which.
	"guard": "copy guard",
}

// candidateRow is one deletion candidate as the page prints it: the pair the
// server would delete and why.
type candidateRow struct {
	Href       string
	UID        string
	Reason     string
	ReasonText string
}

// candidatesPage is what candidates.html renders. It carries the two values the
// confirmation returns — RunID and ListHash — and nothing the browser could use
// to name a different list.
type candidatesPage struct {
	Version  string
	Now      string
	CSRF     string
	RuleID   string
	RuleName string
	RunID    string
	ListHash string

	// DeleteRule marks the rule-deletion flow: the page then shows every copy
	// the rule owns (not only the stale ones a run would delete) and offers the
	// separate "Delete copies" action and the existing rule-delete POST.
	DeleteRule bool

	// Notice is what a completed copy deletion did, shown above the refreshed
	// list: how many copies went and how many the guard kept.
	Notice string

	Error string
	Items []candidateRow
}

// handleCandidates renders GET /rules/{id}/candidates: the list a next run would
// consider deleting, computed on the spot. Nothing is written; the list is what
// the operator is asked to approve.
func (s *Server) handleCandidates(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, rule, ok := findRule(s.store.Accounts(), id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}

	page := candidatesPage{
		RuleID:     rule.ID,
		RuleName:   ruleNameOf(rule),
		DeleteRule: deletingRule(r),
		RunID:      s.lastRunID(),
	}
	if s.runner == nil {
		page.Error = "Candidate list unavailable: sync engine is not attached."
		s.renderCandidatesPage(w, r, http.StatusInternalServerError, page)
		return
	}

	candidates, err := s.candidateList(r.Context(), rule.ID, page.DeleteRule)
	if err != nil {
		s.log.Error("calmirror: computing deletion candidates failed", "rule", rule.ID, "err", err)
		page.Error = "Failed to compute candidate list: " + err.Error()
		s.renderCandidatesPage(w, r, http.StatusInternalServerError, page)
		return
	}
	page.Items = candidateRows(candidates)
	page.ListHash = engine.CandidateHash(candidates)
	s.renderCandidatesPage(w, r, http.StatusOK, page)
}

// candidateList is the server-computed list for one screen, so the page and the
// confirmation always ask the engine the same question: the stale copies a run
// would delete, or — in the rule-deletion flow — every copy the rule owns.
func (s *Server) candidateList(ctx context.Context, ruleID string, copies bool) ([]engine.Candidate, error) {
	if copies {
		return s.runner.RuleCopies(ctx, ruleID)
	}
	return s.runner.Candidates(ctx, ruleID)
}

// candidateRows turns the engine's list into the rows the template prints, with
// the reason in words.
func candidateRows(candidates []engine.Candidate) []candidateRow {
	rows := make([]candidateRow, 0, len(candidates))
	for _, candidate := range candidates {
		reasonText := "rule copy: deleted after confirmation"
		if candidate.Reason != "" {
			text, ok := candidateReasonTexts[candidate.Reason]
			if !ok {
				text = "unrecognised reason: " + candidate.Reason
			}
			reasonText = text
		}
		rows = append(rows, candidateRow{
			Href:       candidate.Href,
			UID:        candidate.UID,
			Reason:     candidate.Reason,
			ReasonText: reasonText,
		})
	}
	return rows
}

// candidateReasonTexts says why a copy is a deletion candidate, in Russian. The
// keys are the engine's own reason constants.
var candidateReasonTexts = map[string]string{
	"source-gone":    "source event disappeared (deleted or moved to another calendar)",
	"cancelled":      "source event was cancelled",
	"private":        "source event is private and this rule skips private events",
	"outside-window": "event fell outside the sync-from date window",
	"invitation":     "copy became an invitation: cannot delete without sending cancellations",
	"unverified":     "copy could not be verified: body unreadable, refusing blind delete",
}

// handleConfirmDelete serves POST /rules/{id}/confirm-delete. It accepts the run
// id and the hash of the list the page showed, recomputes the list and compares
// the hashes: anything but the list this server would compute right now is a 400
// and writes nothing. On a match the approval is recorded in status.json by the
// engine, where the next run either applies it or spends it.
func (s *Server) handleConfirmDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, rule, ok := findRule(s.store.Accounts(), id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}

	_ = r.ParseForm()
	page := candidatesPage{
		RuleID:     rule.ID,
		RuleName:   ruleNameOf(rule),
		DeleteRule: deletingRule(r),
		RunID:      strings.TrimSpace(r.PostFormValue("run_id")),
	}
	submitted := strings.TrimSpace(r.PostFormValue("list_hash"))
	if page.RunID == "" {
		page.RunID = s.lastRunID()
	}

	if s.runner == nil {
		page.Error = "Cannot confirm deletion: sync engine is not attached."
		s.renderCandidatesPage(w, r, http.StatusInternalServerError, page)
		return
	}

	candidates, err := s.candidateList(r.Context(), rule.ID, page.DeleteRule)
	if err != nil {
		s.log.Error("calmirror: recomputing deletion candidates failed", "rule", rule.ID, "err", err)
		page.Error = "Failed to recompute candidate list: " + err.Error()
		s.renderCandidatesPage(w, r, http.StatusInternalServerError, page)
		return
	}
	page.Items = candidateRows(candidates)
	page.ListHash = engine.CandidateHash(candidates)

	if !strings.EqualFold(submitted, page.ListHash) {
		// The hash is the whole point of the form: the list the operator saw is
		// the only list they approved, and a list that changed in between is a
		// different decision. Nothing is written.
		s.log.Warn("calmirror: deletion confirmation refused, the list changed",
			"rule", rule.ID, "run", page.RunID)
		page.Error = "Candidate list changed since this page was loaded: confirmation cancelled, nothing was written. " +
			"Review the updated list below and confirm again."
		s.renderCandidatesPage(w, r, http.StatusBadRequest, page)
		return
	}

	if page.DeleteRule {
		s.deleteRuleCopies(w, r, rule, page)
		return
	}

	// The server's own digest is what is recorded, never the submitted string:
	// the comparison is case-insensitive, and the engine stores one spelling.
	if err := s.runner.ConfirmDelete(r.Context(), rule.ID, page.RunID, page.ListHash); err != nil {
		s.log.Error("calmirror: recording the deletion confirmation failed", "rule", rule.ID, "err", err)
		page.Error = "Failed to save confirmation: " + err.Error()
		s.renderCandidatesPage(w, r, http.StatusInternalServerError, page)
		return
	}

	s.auditOps("confirm-delete", "rule", rule.ID, "run", page.RunID, "candidates", len(candidates))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// deleteRuleCopies is the rule-deletion flow's confirmation: the approved list
// is every copy the rule owns, so it is deleted now, under the rule's run lock,
// and the page says what happened to each kind. Nothing is queued for a later
// run: a scheduled run would recreate the copies of live sources before the
// operator could delete the rule.
func (s *Server) deleteRuleCopies(w http.ResponseWriter, r *http.Request, rule store.Rule, page candidatesPage) {
	result, err := s.runner.DeleteRuleCopies(r.Context(), rule.ID, page.RunID, page.ListHash)
	switch {
	case errors.Is(err, engine.ErrListChanged):
		// The engine recomputed the list itself and it is not the one the form
		// carried. The page shows the current list; nothing was deleted.
		s.log.Warn("calmirror: copy deletion refused, the list changed", "rule", rule.ID, "run", page.RunID)
		page.Error = "Copy list changed since this page was loaded: deletion cancelled, nothing was deleted. " +
			"Review the updated list below and confirm again."
		s.refreshCopyRows(r, rule.ID, &page)
		s.renderCandidatesPage(w, r, http.StatusBadRequest, page)
		return
	case errors.Is(err, engine.ErrAlreadyRunning):
		page.Error = "This rule is currently running: wait for it to finish and confirm deletion again."
		s.refreshCopyRows(r, rule.ID, &page)
		s.renderCandidatesPage(w, r, http.StatusConflict, page)
		return
	case err != nil:
		s.log.Error("calmirror: deleting the rule's copies failed", "rule", rule.ID, "err", err)
		page.Error = "Failed to delete copies: " + err.Error()
		s.refreshCopyRows(r, rule.ID, &page)
		s.renderCandidatesPage(w, r, http.StatusInternalServerError, page)
		return
	}

	s.auditOps("delete-copies", "rule", rule.ID, "run", page.RunID,
		"deleted", result.Counters.Deleted, "kept", len(result.Errors))
	page.Notice = fmt.Sprintf("Deleted copies: %d.", result.Counters.Deleted)
	if kept := len(result.Errors); kept > 0 {
		page.Notice += fmt.Sprintf(" Kept: %d — see the reason in the list below.", kept)
	}
	s.refreshCopyRows(r, rule.ID, &page)
	s.renderCandidatesPage(w, r, http.StatusOK, page)
}

// refreshCopyRows reloads the list after a deletion attempt, so the page shows
// what the target holds now rather than the list the operator had approved.
func (s *Server) refreshCopyRows(r *http.Request, ruleID string, page *candidatesPage) {
	copies, err := s.runner.RuleCopies(r.Context(), ruleID)
	if err != nil {
		s.log.Warn("calmirror: reloading the copy list failed", "rule", ruleID, "err", err)
		return
	}
	page.Items = candidateRows(copies)
	page.ListHash = engine.CandidateHash(copies)
}

// deletingRule reports whether the request belongs to the rule-deletion flow.
// The flag travels in the query, so the confirmation body still carries only the
// run id and the hash.
func deletingRule(r *http.Request) bool {
	return r.URL.Query().Get(deleteQuery) == "1"
}

// lastRunID names the run whose memory a candidate list reflects: status.json
// carries the id of the last finished run, and its state is what Candidates
// reads. The id is provenance for a person reading status.json, not a decision
// input.
func (s *Server) lastRunID() string {
	statuses, err := status.Load(s.cfg.DataDir)
	if err != nil || statuses.RunID == "" {
		return unknownRunID
	}
	return statuses.RunID
}

// renderErrorsPage renders errors.html into a buffer first, so a template error
// is a clean 500 instead of half a page under another status.
func (s *Server) renderErrorsPage(w http.ResponseWriter, r *http.Request, code int, page errorsPage) {
	page.Version = s.version
	page.Now = s.formatTime(s.now())
	page.CSRF = s.csrfToken(w, r)
	s.renderPage(w, "errors.html", code, page)
}

// renderCandidatesPage renders candidates.html the same way.
func (s *Server) renderCandidatesPage(w http.ResponseWriter, r *http.Request, code int, page candidatesPage) {
	page.Version = s.version
	page.Now = s.formatTime(s.now())
	page.CSRF = s.csrfToken(w, r)
	s.renderPage(w, "candidates.html", code, page)
}

// renderPage executes one template and writes the result, or a clean 500 when
// the template itself fails.
func (s *Server) renderPage(w http.ResponseWriter, name string, code int, data any) {
	var body bytes.Buffer
	if err := templates.ExecuteTemplate(&body, name, data); err != nil {
		s.log.Error("render page", "template", name, "err", err)
		http.Error(w, "Failed to render page. See logs for details.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(body.Bytes())
}

// handleSnapshot serves GET /rules/{id}/snapshot.ics: the rule's copies in its
// target collection, merged into one VCALENDAR. It is built from the
// collection as the server has it right now and is served only when it parsed.
func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, rule, ok := findRule(s.store.Accounts(), id)
	if !ok {
		s.renderRuleNotFound(w, r, id)
		return
	}

	body, err := s.snapshot(r.Context(), rule)
	if err != nil {
		s.log.Error("calmirror: building the snapshot failed", "rule", rule.ID, "err", err)
		http.Error(w, "Failed to build target calendar snapshot: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+snapshotFileName(rule)+`"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(body)
}

// snapshot lists the target collection and merges the rule's own copies into
// one calendar. Foreign objects are not ours to roll back or to read: a shared
// family calendar holds thousands of them, and one GET per object turned the
// page into a multi-minute request. Every component that is not the VCALENDAR
// wrapper is kept — VEVENT, VTODO, VJOURNAL, anything a server writes — because
// the snapshot is the rollback artefact of those objects. A VTIMEZONE repeated
// across objects (every object with a TZID carries its own) is written once:
// the merged file must not redefine a zone. A collection with nothing of ours
// in it still yields a calendar that parses, because an empty rollback
// artefact is a valid answer and a broken file is not.
func (s *Server) snapshot(ctx context.Context, rule store.Rule) ([]byte, error) {
	_, connection, ok := findConnection(s.store.Accounts(), rule.Target.Connection)
	if !ok {
		return nil, fmt.Errorf("account %q not found", rule.Target.Connection)
	}
	client, err := s.clientFor(connection)
	if err != nil {
		return nil, err
	}
	objects, err := client.ListObjects(ctx, rule.Target.Calendar)
	if err != nil {
		return nil, err
	}

	own := s.snapshotHrefs(rule.ID)
	var timezones, others []*ical.Component
	seenZones := make(map[string]bool, len(objects))
	for _, object := range objects {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !inSnapshot(own, object.Href) {
			continue
		}
		data, _, err := client.GetObject(ctx, object.Href)
		if err != nil {
			return nil, fmt.Errorf("object %s: %w", object.Href, err)
		}
		calendar, err := decodeSnapshotObject(data)
		if err != nil {
			return nil, fmt.Errorf("object %s: %w", object.Href, err)
		}
		for _, component := range calendar.Component.Children {
			// Everything that is not a VCALENDAR is part of the collection and
			// belongs in the rollback artefact: VEVENT, VTODO, VJOURNAL and any
			// component a server adds. A snapshot that dropped a VTODO would
			// restore an incomplete calendar after the purge it protects.
			if component.Name == ical.CompTimezone {
				tzid, err := component.Props.Text(ical.PropTimezoneID)
				if err != nil {
					return nil, fmt.Errorf("object %s: timezone: %w", object.Href, err)
				}
				if tzid != "" {
					if seenZones[tzid] {
						continue
					}
					seenZones[tzid] = true
				}
				timezones = append(timezones, component)
				continue
			}
			others = append(others, component)
		}
	}

	if len(others) == 0 && len(timezones) == 0 {
		// go-ical refuses to encode a VCALENDAR with no children ("calendar is
		// empty"), and an empty calendar is exactly what a collection without
		// the rule's copies should produce. The three content lines are the
		// smallest calendar that parses; there is nothing else to write.
		var empty bytes.Buffer
		empty.WriteString("BEGIN:VCALENDAR\r\n")
		empty.WriteString("VERSION:2.0\r\n")
		empty.WriteString("PRODID:" + snapshotCalendarProdID + "\r\n")
		empty.WriteString("END:VCALENDAR\r\n")
		return empty.Bytes(), nil
	}

	merged := ical.NewCalendar()
	merged.Props.SetText(ical.PropVersion, "2.0")
	merged.Props.SetText(ical.PropProductID, snapshotCalendarProdID)
	merged.Children = append(merged.Children, timezones...)
	merged.Children = append(merged.Children, others...)

	var out bytes.Buffer
	if err := ical.NewEncoder(&out).Encode(merged); err != nil {
		return nil, fmt.Errorf("encode snapshot: %w", err)
	}
	return out.Bytes(), nil
}

// decodeSnapshotObject parses one target object. go-ical panics on some
// malformed content lines, and one corrupt object must become an ordinary error,
// not a crash of the daemon.
func decodeSnapshotObject(data []byte) (calendar *ical.Calendar, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			calendar, err = nil, fmt.Errorf("parse ICS: malformed object: %v", recovered)
		}
	}()
	calendar, err = ical.NewDecoder(bytes.NewReader(data)).Decode()
	if err != nil {
		return nil, fmt.Errorf("parse ICS: %w", err)
	}
	return calendar, nil
}

// snapshotFileName is the download name, built from the rule id: ids are short,
// ASCII and unique, while a rule name may be Russian and may contain anything.
func snapshotFileName(rule store.Rule) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '-'
		}
	}, rule.ID)
	name = strings.Trim(name, "-.")
	if name == "" {
		name = "rule"
	}
	return name + ".ics"
}

// handleRebuild serves POST /state/rebuild: one Runner.Rebuild per stored rule.
// Rules are rebuilt one after another on purpose — the engine serializes the
// state file itself, and doing them concurrently would only add contention — and
// every failure is reported, so a rebuild that worked for two rules and failed
// for the third says so instead of a bare 500.
func (s *Server) handleRebuild(w http.ResponseWriter, r *http.Request) {
	if s.runner == nil {
		http.Error(w, "Cannot rebuild state: sync engine is not attached.", http.StatusInternalServerError)
		return
	}

	accounts := s.store.Accounts()
	failures := make([]string, 0)
	for _, rule := range accounts.Rules {
		if err := s.runner.Rebuild(r.Context(), rule.ID); err != nil {
			s.log.Error("calmirror: rebuilding the state failed", "rule", rule.ID, "err", err)
			failures = append(failures, ruleNameOf(rule)+": "+err.Error())
			continue
		}
		s.log.Info("calmirror: state rebuilt for rule", "rule", rule.ID)
	}
	if len(failures) > 0 {
		http.Error(w, "State rebuild failed for some rules (nothing was written for failed rules):\n"+
			strings.Join(failures, "\n"), http.StatusInternalServerError)
		return
	}

	s.auditOps("rebuild", "rules", len(accounts.Rules))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// restartPage is what the operator sees between the click and the process
// coming back. It is static: a template could only fail at the one moment there
// is no time to handle a failure.
const restartPage = `<!DOCTYPE html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Calmirror — Restarting</title>
<style>
  body { margin: 0 auto; padding: 3rem 1.25rem; max-width: 42rem; font: 16px/1.55 -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Arial, sans-serif; }
  h1 { font-size: 1.4rem; }
  p { margin: 1rem 0; }
  code { background: #f0ece3; padding: .1rem .3rem; border-radius: 4px; }
</style>
</head>
<body>
<h1>Restarting</h1>
<p>The process is exiting with code 0 so your supervisor can start it again (<code>restart: unless-stopped</code> in Docker).</p>
<p>The status page should respond in a few seconds. If it does not, check the container logs.</p>
<p><a href="/">Rule status</a></p>
</body>
</html>
`

// handleRestart serves POST /admin/restart: it answers, flushes the answer and
// only then ends the process through Deps.Exit. Exiting before the flush would
// leave the browser with a dropped connection instead of the explanation above,
// and the restart itself is the container's job — this handler starts nothing.
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	s.auditOps("restart")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, restartPage)

	// The response controller reaches the real ResponseWriter through whatever
	// middleware is in front of this handler, so the bytes are on the wire before
	// the process goes away.
	if err := http.NewResponseController(w).Flush(); err != nil {
		s.log.Warn("calmirror: flushing the restart response failed", "err", err)
	}
	s.exit(0)
}

// auditOps writes the one line every mutating operational POST leaves behind:
// the action and the facts that made it what it was.
func (s *Server) auditOps(action string, kv ...any) {
	s.log.Info("calmirror: operational action", append([]any{"action", action}, kv...)...)
}

// snapshotHrefs is the set of target objects the rule's state records, keyed by
// canonical href. state.json is disposable, so a missing entry is not an error:
// the engine derives every copy's name from its source, and inSnapshot falls
// back to that name for a rule whose state was lost.
func (s *Server) snapshotHrefs(ruleID string) map[string]bool {
	own := make(map[string]bool)
	st, err := state.Load(s.cfg.DataDir)
	if err != nil {
		return own
	}
	ruleState, ok := st.Rules[ruleID]
	if !ok || ruleState == nil {
		return own
	}
	for _, record := range ruleState.Objects {
		if record != nil && record.TargetHref != "" {
			// State stores the canonical href, but a hand-edited or older file
			// may carry the spelling the server answered; normalizing both
			// sides is what makes the comparison survive a redirect to another
			// shard.
			own[engine.CanonicalHref(record.TargetHref)] = true
		}
	}
	return own
}

// inSnapshot reports whether a listed target object belongs in the snapshot.
// Copies come from state; when state records none, they are recognised by the
// cm- name prefix every copy carries.
//
// Both sides are compared in canonical form: state stores a canonical href and
// a listing may answer an absolute URL for the same resource.
func inSnapshot(own map[string]bool, href string) bool {
	canonical := engine.CanonicalHref(href)
	if own[canonical] {
		return true
	}
	name := path.Base(canonical)
	return len(own) == 0 && strings.HasPrefix(name, "cm-")
}
