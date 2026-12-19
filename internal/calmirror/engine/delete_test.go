package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/status"
)

// seedSourceObjects seeds n eligible events in the source collection and returns
// their hrefs in listing order.
func seedSourceObjects(t *testing.T, h *harness, n int) []string {
	t.Helper()
	hrefs := make([]string, 0, n)
	for i := range n {
		href := fmt.Sprintf("%sev-%02d.ics", testSourceCal, i)
		uid := fmt.Sprintf("ev-%02d@yandex", i)
		h.src.seed(href, fmt.Sprintf(`"s%d"`, i+1), eventICS(uid, fmt.Sprintf("Event %d", i), "20260201T090000Z"))
		hrefs = append(hrefs, href)
	}
	return hrefs
}

// seedCopies seeds n source objects and runs the mirror once, so every object
// has a copy and a state record. It returns the source hrefs.
func seedCopies(t *testing.T, h *harness, n int) []string {
	t.Helper()
	hrefs := seedSourceObjects(t, h, n)
	result := h.run()
	if result.Counters.Created != n || result.Counters.Skipped != 0 {
		t.Fatalf("first run counters = %+v, want created %d", result.Counters, n)
	}
	return hrefs
}

// remove drops objects from the collection without counting as a call.
func (c *fakeCollection) remove(hrefs ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, href := range hrefs {
		delete(c.objects, href)
	}
}

// removeAll drops every object of the collection, which is how a test writes
// "somebody emptied the calendar" without a DELETE call.
func (c *fakeCollection) removeAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.objects = map[string]*fakeObject{}
}

// TestDeletionsSuppressedOnSourceReadError pins the first of the four guards:
// when the source could not be read in full, the run knows too little about it
// to remove anything, so it removes nothing and says why.
func TestDeletionsSuppressedOnSourceReadError(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 2)

	// One source object disappears — its copy is a deletion candidate — and the
	// other cannot be read in the same run.
	h.src.remove(hrefs[0])
	h.src.seed(hrefs[1], `"s-changed"`, eventICS("ev-01@yandex", "Changed", "20260201T100000Z"))
	h.src.getErr = &caldavkit.StatusError{Code: 500}
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: a source read error suppresses every deletion", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionReadErrors, Count: 1}}
	if !slices.Equal(result.Suppressed, want) {
		t.Errorf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
	if result.Counters.Deleted != 0 {
		t.Errorf("Deleted = %d, want 0", result.Counters.Deleted)
	}
	if _, ok := h.tgt.object(expectedHref("ev-00@yandex")); !ok {
		t.Errorf("target objects = %v, want the candidate's copy kept", h.tgt.hrefs())
	}

	ruleStatus := h.loadStatus().Rules[testRuleID]
	if ruleStatus == nil {
		t.Fatalf("status has no entry for %q", testRuleID)
	}
	if ruleStatus.SuppressedRuns != 1 {
		t.Errorf("SuppressedRuns = %d, want 1", ruleStatus.SuppressedRuns)
	}
	if ruleStatus.SourceSize != 2 {
		t.Errorf("SourceSize = %d, want the last-known-good 2", ruleStatus.SourceSize)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 2 {
		t.Errorf("state objects = %d, want 2: nothing may be forgotten on a suppressed run", got)
	}
	if len(result.Errors) != 1 {
		t.Errorf("errors = %+v, want the one source read failure", result.Errors)
	}
}

// TestEmptySourceRequiresExplicitConfirmation pins the empty-source guard and the
// operator's way through it: the run deletes nothing, the server lists the five
// candidates, and the one-shot confirmation makes the next run delete exactly
// those five and rebase source_size.
func TestEmptySourceRequiresExplicitConfirmation(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 5)
	before := h.tgt.hrefs()
	if len(before) != 5 {
		t.Fatalf("target objects = %v, want five copies", before)
	}

	// The source collection comes back empty: a broken calendar move, a wrong
	// URL, an account that lost its data. It looks exactly like "the user
	// deleted everything", which is why it may not delete anything by itself.
	h.src.removeAll()
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: an empty source needs an explicit confirmation", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionEmptySource, Count: 5}}
	if !slices.Equal(result.Suppressed, want) {
		t.Fatalf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
	if !slices.Equal(before, h.tgt.hrefs()) {
		t.Errorf("target objects = %v, want the five copies kept", h.tgt.hrefs())
	}
	ruleStatus := h.loadStatus().Rules[testRuleID]
	if ruleStatus.SourceSize != 5 {
		t.Errorf("SourceSize = %d, want the last-known-good 5", ruleStatus.SourceSize)
	}
	if ruleStatus.SuppressedRuns != 1 {
		t.Errorf("SuppressedRuns = %d, want 1", ruleStatus.SuppressedRuns)
	}

	// The list the operator sees is the server's, computed from the current
	// source listing and state.
	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	if len(candidates) != 5 {
		t.Fatalf("candidates = %+v, want five", candidates)
	}
	for _, candidate := range candidates {
		if candidate.Reason != candidateSourceGone {
			t.Errorf("candidate %+v: reason = %q, want %q", candidate, candidate.Reason, candidateSourceGone)
		}
		if candidate.UID == "" || candidate.Href == "" {
			t.Errorf("candidate %+v: UID and Href must be filled in", candidate)
		}
	}

	// The confirmation names the run whose list the operator looked at.
	lastRun := h.loadStatus().RunID
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, lastRun, CandidateHash(candidates)); err != nil {
		t.Fatalf("ConfirmDelete = error %v, want nil", err)
	}

	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	result = h.run()
	if h.tgt.deletes != 5 {
		t.Fatalf("DELETEs = %d, want 5 after the confirmation", h.tgt.deletes)
	}
	if result.Counters.Deleted != 5 {
		t.Errorf("Deleted = %d, want 5", result.Counters.Deleted)
	}
	if len(result.Suppressed) != 0 {
		t.Errorf("suppressed = %+v, want none: the confirmation lifts the guard", result.Suppressed)
	}
	if got := h.tgt.hrefs(); len(got) != 0 {
		t.Errorf("target objects = %v, want none", got)
	}

	loaded := h.loadState()
	if got := len(loaded.Rules[testRuleID].Objects); got != 0 {
		t.Errorf("state objects = %d, want 0: a delete drops the record", got)
	}
	after := h.loadStatus().Rules[testRuleID]
	if after.SourceSize != 0 {
		t.Errorf("SourceSize = %d, want the confirmed run to rebase it to 0", after.SourceSize)
	}
	if after.SuppressedRuns != 0 {
		t.Errorf("SuppressedRuns = %d, want the streak reset", after.SuppressedRuns)
	}
	if after.PendingConfirm != nil {
		t.Errorf("PendingConfirm = %+v, want the confirmation consumed", after.PendingConfirm)
	}
}

// TestDryRunDoesNotSpendTheConfirmation pins that a dry run is a preview even
// for deletions: it reports what would be deleted, writes nothing, and leaves the
// operator's one-shot approval for the real run.
func TestDryRunDoesNotSpendTheConfirmation(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 5)
	h.src.removeAll()
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	h.run() // suppressed: empty source

	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, h.loadStatus().RunID, CandidateHash(candidates)); err != nil {
		t.Fatalf("ConfirmDelete = error %v, want nil", err)
	}
	statusBefore := h.readFile(t, statusFileName)

	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	preview, err := h.runner.Run(context.Background(), testRuleID, true)
	if err != nil {
		t.Fatalf("dry run = error %v, want nil", err)
	}
	if preview.Counters.Deleted != 5 {
		t.Errorf("dry-run Deleted = %d, want 5: the confirmation would apply", preview.Counters.Deleted)
	}
	if h.tgt.deletes != 0 {
		t.Errorf("dry run deleted %d copies, want 0", h.tgt.deletes)
	}
	if !slices.Equal(statusBefore, h.readFile(t, statusFileName)) {
		t.Errorf("dry run rewrote status.json")
	}
	if pending := h.loadStatus().Rules[testRuleID].PendingConfirm; pending == nil {
		t.Fatalf("PendingConfirm = nil, want the dry run to leave it alone")
	}

	// The real run still applies it.
	h.now = h.now.Add(time.Hour)
	result := h.run()
	if result.Counters.Deleted != 5 || h.tgt.deletes != 5 {
		t.Errorf("Deleted = %d, deletes = %d, want 5 and 5", result.Counters.Deleted, h.tgt.deletes)
	}
}

// TestShrinkOver20PercentSuppressed pins the third guard: a source that lost more
// than a fifth of its objects is treated as a broken read, not as mass deletion.
func TestShrinkOver20PercentSuppressed(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 42)

	// 42 objects were the last-known-good size; 30 arrive, a 28 % drop.
	h.src.remove(hrefs[:12]...)
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: a shrink over 20 %% suppresses deletions", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionShrink, Count: 12}}
	if !slices.Equal(result.Suppressed, want) {
		t.Errorf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
	ruleStatus := h.loadStatus().Rules[testRuleID]
	if ruleStatus.SourceSize != 42 {
		t.Errorf("SourceSize = %d, want the last-known-good 42", ruleStatus.SourceSize)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 42 {
		t.Errorf("state objects = %d, want 42", got)
	}
	if got := len(h.tgt.hrefs()); got != 42 {
		t.Errorf("target objects = %d, want 42", got)
	}
}

// TestThresholdSuppressesLargeDeletionLists pins the fourth guard, and the
// boundary below the shrink guard: a drop just under 20 % is not a shrink, but
// eight candidates are more than max(3, 10 % of 42).
func TestThresholdSuppressesLargeDeletionLists(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 42)

	h.src.remove(hrefs[:8]...)
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: a list over the budget needs confirmation", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionThreshold, Count: 8}}
	if !slices.Equal(result.Suppressed, want) {
		t.Errorf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
}

// TestConfirmedListMustMatchServerCandidates pins what makes a confirmation
// apply: only the hash of the list the run itself recomputes. A well-formed hash
// of some other list is ignored and cleared instead of applied; a token that
// cannot be a SHA-256 digest is refused outright.
func TestConfirmedListMustMatchServerCandidates(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 5)
	h.src.removeAll()
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	h.run() // suppressed: empty source

	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	if len(candidates) != 5 {
		t.Fatalf("candidates = %+v, want five", candidates)
	}

	// A list the server never computed for this run, with a perfectly valid
	// digest: it is accepted as a record and then fails to apply.
	foreign := CandidateHash(candidates[:4])
	runID := h.loadStatus().RunID
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, runID, foreign); err != nil {
		t.Fatalf("ConfirmDelete of a foreign list = error %v, want nil: it is stored, then ignored", err)
	}

	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: the confirmed list was not the run's own", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionEmptySource, Count: 5}}
	if !slices.Equal(result.Suppressed, want) {
		t.Errorf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
	if pending := h.loadStatus().Rules[testRuleID].PendingConfirm; pending != nil {
		t.Errorf("PendingConfirm = %+v, want the ignored confirmation cleared", pending)
	}

	// A token that cannot be a digest of any list is an error at confirm time:
	// nothing could ever match it.
	runID = h.loadStatus().RunID
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, runID, "not-a-sha256"); err == nil {
		t.Fatal("ConfirmDelete of a malformed token = nil error, want an error")
	}
	if pending := h.loadStatus().Rules[testRuleID].PendingConfirm; pending != nil {
		t.Errorf("PendingConfirm = %+v after a refused token, want nil", pending)
	}

	// The right list still applies.
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, runID, CandidateHash(candidates)); err != nil {
		t.Fatalf("ConfirmDelete = error %v, want nil", err)
	}
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	result = h.run()
	if h.tgt.deletes != 5 {
		t.Fatalf("DELETEs = %d, want 5 after confirming the server's own list", h.tgt.deletes)
	}
	if result.Counters.Deleted != 5 || len(result.Suppressed) != 0 {
		t.Errorf("counters = %+v, suppressed = %+v, want five deleted and no suppression",
			result.Counters, result.Suppressed)
	}
}

// TestCandidatesReasons pins that the server's list says why each copy is a
// candidate, and that computing it changes neither machine file.
func TestCandidatesReasons(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 3)

	// One object is cancelled in place, one disappears, and one becomes private.
	h.src.seed(hrefs[0], `"s-cancelled"`, eventICS("ev-00@yandex", "Cancelled", "20260201T090000Z", "STATUS:CANCELLED"))
	h.src.remove(hrefs[1])
	h.src.seed(hrefs[2], `"s-private"`, eventICS("ev-02@yandex", "Private", "20260201T090000Z", "CLASS:PRIVATE"))
	stateBefore := h.readFile(t, stateFileName)
	statusBefore := h.readFile(t, statusFileName)

	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	want := []Candidate{
		{Href: expectedHref("ev-00@yandex"), UID: "ev-00@yandex", Reason: candidateCancelled},
		{Href: expectedHref("ev-01@yandex"), UID: "ev-01@yandex", Reason: candidateSourceGone},
		{Href: expectedHref("ev-02@yandex"), UID: "ev-02@yandex", Reason: candidatePrivate},
	}
	if !slices.Equal(candidates, want) {
		t.Errorf("candidates = %+v, want %+v", candidates, want)
	}
	if !slices.Equal(h.readFile(t, stateFileName), stateBefore) {
		t.Errorf("Candidates rewrote state.json")
	}
	if !slices.Equal(h.readFile(t, statusFileName), statusBefore) {
		t.Errorf("Candidates rewrote status.json")
	}
}

// TestDeletionRemovesCopyAndRecord pins the deletion itself: the copy goes from
// the target, the record goes from state, the counter says one delete, and a
// run small enough to stay under every guard needs no confirmation.
func TestDeletionRemovesCopyAndRecord(t *testing.T) {
	h := newHarness(t)
	hrefs := seedSourceObjects(t, h, 1)
	h.run()

	// The source cancels the event; the object stays in the listing, so the
	// source does not shrink and the candidate list is below the budget.
	h.src.seed(hrefs[0], `"s-cancelled"`, eventICS("ev-00@yandex", "Cancelled", "20260201T090000Z", "STATUS:CANCELLED"))
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 1 {
		t.Fatalf("DELETEs = %d, want 1", h.tgt.deletes)
	}
	if result.Counters.Deleted != 1 || result.Counters.Skipped != 0 {
		t.Errorf("counters = %+v, want deleted 1 and nothing skipped", result.Counters)
	}
	if len(result.Suppressed) != 0 {
		t.Errorf("suppressed = %+v, want none", result.Suppressed)
	}
	if got := h.tgt.hrefs(); len(got) != 0 {
		t.Errorf("target objects = %v, want the cancelled copy deleted", got)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 0 {
		t.Errorf("state objects = %d, want the record gone", got)
	}
	if len(result.Errors) != 0 {
		t.Errorf("errors = %+v, want none", result.Errors)
	}
}

// TestDeleteTreats404AsSuccess pins that a copy the server no longer has is a
// success, not an error: the mirror wanted it gone and it is gone.
func TestDeleteTreats404AsSuccess(t *testing.T) {
	h := newHarness(t)
	hrefs := seedSourceObjects(t, h, 1)
	h.run()

	h.src.seed(hrefs[0], `"s-cancelled"`, eventICS("ev-00@yandex", "Cancelled", "20260201T090000Z", "STATUS:CANCELLED"))
	h.tgt.deleteErr = &caldavkit.StatusError{Code: 404}
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if len(result.Errors) != 0 {
		t.Fatalf("errors = %+v, want none: a 404 is success", result.Errors)
	}
	if result.Counters.Deleted != 1 {
		t.Errorf("Deleted = %d, want 1", result.Counters.Deleted)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 0 {
		t.Errorf("state objects = %d, want the record dropped", got)
	}
}

// TestGuardRefusesDeletionOfInvitation pins §9.3.3 before the delete: a copy that
// has become an invitation is refused, reported, and kept — deleting it would
// send the attendees a cancellation calmirror never should have sent.
func TestGuardRefusesDeletionOfInvitation(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 42)

	// Four sources disappear: over the per-run budget is 8 here, and a 9.5 %
	// drop is under the shrink guard, so the deletions are allowed to run.
	h.src.remove(hrefs[:4]...)
	victim := expectedHref("ev-00@yandex")
	h.tgt.setScheduleTag(victim, "1")
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if got := len(result.Suppressed); got != 0 {
		t.Fatalf("suppressed = %+v, want none: the budget allows four deletions", result.Suppressed)
	}
	if h.tgt.deletes != 3 {
		t.Fatalf("DELETEs = %d, want 3: the invitation is not deleted", h.tgt.deletes)
	}
	if _, ok := h.tgt.object(victim); !ok {
		t.Fatalf("target objects = %v, want the invitation kept", h.tgt.hrefs())
	}
	if len(result.Errors) != 1 {
		t.Fatalf("errors = %+v, want one guard entry", result.Errors)
	}
	entry := result.Errors[0]
	if entry.Action != "guard" || entry.UID != "ev-00@yandex" || entry.Href != victim {
		t.Errorf("guard entry = %+v, want action guard, uid ev-00@yandex, href %q", entry, victim)
	}
	if !strings.Contains(entry.Text, "schedule-tag") {
		t.Errorf("guard entry %q does not name the schedule-tag", entry.Text)
	}
	records := h.loadState().Rules[testRuleID].Objects
	if _, ok := records["ev-00@yandex"]; !ok {
		t.Errorf("state objects = %v, want the refused copy's record kept", records)
	}
	if len(records) != 39 {
		t.Errorf("state objects = %d, want 39: three copies deleted", len(records))
	}
}

// TestCandidatesReadsWhatTheRunWouldRead pins that the server list reproduces
// the run's own reading decisions, not a cheaper approximation of them: a copy
// edited from outside makes the run read its source, so the candidate list must
// read that source too — even though the source's ETag did not move — or the
// operator would confirm a list the run can never recompute.
func TestCandidatesReadsWhatTheRunWouldRead(t *testing.T) {
	h := newHarness(t)
	hrefs := seedSourceObjects(t, h, 1)
	h.run()

	copyHref := expectedHref("ev-00@yandex")
	// The source changes its content without moving its ETag (Yandex does
	// this), and the copy was edited from outside, which is what makes the run
	// read the source at all.
	cancelled := eventICS("ev-00@yandex", "Cancelled", "20260201T090000Z", "STATUS:CANCELLED")
	h.src.seed(hrefs[0], `"s1"`, cancelled)
	h.tgt.seed(copyHref, `"manual1"`, eventICS(expectedUID("ev-00@yandex"), "Edited by hand", "20260201T090000Z"))

	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	want := []Candidate{{Href: copyHref, UID: "ev-00@yandex", Reason: candidateCancelled}}
	if !slices.Equal(candidates, want) {
		t.Errorf("candidates = %+v, want %+v", candidates, want)
	}

	// The run agrees with the list it would have shown.
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	result := h.run()
	if h.tgt.deletes != 1 || result.Counters.Deleted != 1 {
		t.Errorf("deletes = %d, deleted counter = %d, want 1 and 1", h.tgt.deletes, result.Counters.Deleted)
	}
	if _, ok := h.tgt.object(copyHref); ok {
		t.Errorf("target objects = %v, want the cancelled event's copy deleted", h.tgt.hrefs())
	}
}

// TestConfirmedDeletionUnderReadErrorDeletesOnlyReadableCandidates pins the
// precondition that makes lifting the read-errors guard safe (controller ruling):
// a source object whose read failed is not a candidate, so a confirmed run deletes
// only copies whose source was read or was absent from the listing — and the
// unreadable object keeps its copy and its state record.
func TestConfirmedDeletionUnderReadErrorDeletesOnlyReadableCandidates(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 2)

	// One source object is gone from the listing; the one that remains has moved,
	// so the upcoming run will read it.
	h.src.remove(hrefs[0])
	h.src.seed(hrefs[1], `"s-changed"`, eventICS("ev-01@yandex", "Changed", "20260201T100000Z"))

	// The list the server computes holds the absent object only: a source that
	// cannot be read is not a source that is gone.
	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	want := []Candidate{{Href: expectedHref("ev-00@yandex"), UID: "ev-00@yandex", Reason: candidateSourceGone}}
	if !slices.Equal(candidates, want) {
		t.Fatalf("candidates = %+v, want %+v", candidates, want)
	}
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, h.loadStatus().RunID, CandidateHash(candidates)); err != nil {
		t.Fatalf("ConfirmDelete = error %v, want nil", err)
	}

	// The remaining source object stops answering: the run now has a read error
	// and a confirmed candidate in the same pass.
	h.src.getErr = &caldavkit.StatusError{Code: 500}
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if len(result.Suppressed) != 0 {
		t.Fatalf("suppressed = %+v, want none: the confirmation lifts the read-errors guard", result.Suppressed)
	}
	if h.tgt.deletes != 1 {
		t.Fatalf("DELETEs = %d, want 1: only the absent object's copy", h.tgt.deletes)
	}
	if result.Counters.Deleted != 1 {
		t.Errorf("Deleted = %d, want 1", result.Counters.Deleted)
	}
	if _, ok := h.tgt.object(expectedHref("ev-00@yandex")); ok {
		t.Errorf("the absent object's copy was not deleted")
	}
	if _, ok := h.tgt.object(expectedHref("ev-01@yandex")); !ok {
		t.Errorf("the unreadable object's copy was deleted, want it kept")
	}
	records := h.loadState().Rules[testRuleID].Objects
	if len(records) != 1 {
		t.Fatalf("state objects = %+v, want the unreadable object's record only", records)
	}
	if _, ok := records["ev-01@yandex"]; !ok {
		t.Errorf("state objects = %+v, want ev-01@yandex kept", records)
	}
	if h.tgt.puts != 0 {
		t.Errorf("PUTs = %d, want 0: nothing may be rewritten", h.tgt.puts)
	}
	if len(result.Errors) != 1 || result.Errors[0].Action != "get" {
		t.Errorf("errors = %+v, want the one source read failure", result.Errors)
	}
}

// TestShrinkGuardSurvivesUnreadableStatus pins the ruling that a disposable
// status file may not weaken a deletion guard: with status.json unreadable, the
// number of remembered copies stands in for the lost last-known-good size, so the
// shrink guard still fires.
func TestShrinkGuardSurvivesUnreadableStatus(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 10)

	// Nine source objects disappear, and the file that holds the last-known-good
	// size cannot be read.
	h.src.remove(hrefs[1:]...)
	if err := os.WriteFile(filepath.Join(h.dir, statusFileName), []byte(`{"rules":`), 0o600); err != nil {
		t.Fatalf("corrupt status: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: a disposable status may not weaken the shrink guard", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionShrink, Count: 9}}
	if !slices.Equal(result.Suppressed, want) {
		t.Errorf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
	if got := len(h.tgt.hrefs()); got != 10 {
		t.Errorf("target objects = %d, want 10", got)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 10 {
		t.Errorf("state objects = %d, want 10", got)
	}
}

// TestUnreadableStatusStillGuardsASmallDeletionList pins the same ruling where it
// matters most: three deletions fit under the per-run threshold, so without the
// remembered-copy baseline a lost status would let them through.
func TestUnreadableStatusStillGuardsASmallDeletionList(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 10)

	// Three of ten source objects disappear: a 30 % drop, but only three
	// candidates, which is not more than the empty baseline's max(3, 0).
	h.src.remove(hrefs[7:]...)
	if err := os.WriteFile(filepath.Join(h.dir, statusFileName), []byte(`not json`), 0o600); err != nil {
		t.Fatalf("corrupt status: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.deletes != 0 {
		t.Fatalf("DELETEs = %d, want 0: three deletions are over the 20 %% shrink", h.tgt.deletes)
	}
	want := []status.Suppression{{Reason: SuppressionShrink, Count: 3}}
	if !slices.Equal(result.Suppressed, want) {
		t.Errorf("suppressed = %+v, want %+v", result.Suppressed, want)
	}
	if got := len(h.tgt.hrefs()); got != 10 {
		t.Errorf("target objects = %d, want 10", got)
	}
}

// TestCandidateListNamesCopiesAndHashesOrderIndependently pins the shape of the
// server list — every candidate's UID is a source UID and its href is the copy's
// canonical target href, so the form can never point a DELETE anywhere else — and
// that the confirmation token ignores the order the listing reported.
func TestCandidateListNamesCopiesAndHashesOrderIndependently(t *testing.T) {
	h := newHarness(t)
	hrefs := seedCopies(t, h, 2)
	h.src.remove(hrefs[1])

	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidates = %+v, want one", candidates)
	}
	candidate := candidates[0]
	if candidate.UID != "ev-01@yandex" {
		t.Errorf("UID = %q, want ev-01@yandex", candidate.UID)
	}
	if candidate.Href != expectedHref("ev-01@yandex") {
		t.Errorf("Href = %q, want the copy's canonical href %q", candidate.Href, expectedHref("ev-01@yandex"))
	}
	if candidate.Reason != candidateSourceGone {
		t.Errorf("Reason = %q, want %q", candidate.Reason, candidateSourceGone)
	}

	// The hash does not depend on the order the listing reported.
	forward := []Candidate{
		{Href: expectedHref("ev-00@yandex"), UID: "ev-00@yandex", Reason: candidateSourceGone},
		candidate,
	}
	reversed := slices.Clone(forward)
	slices.Reverse(reversed)
	if CandidateHash(forward) != CandidateHash(reversed) {
		t.Errorf("CandidateHash depends on the candidate order")
	}
	if CandidateHash(forward) == CandidateHash([]Candidate{candidate}) {
		t.Errorf("CandidateHash ignores a candidate")
	}
}

// TestStateRecordWithoutCopyIsCleanedUp pins that a candidate whose copy has
// already disappeared costs no DELETE and only drops the stale record.
func TestStateRecordWithoutCopyIsCleanedUp(t *testing.T) {
	h := newHarness(t)
	seedSourceObjects(t, h, 1)
	h.run()

	h.src.removeAll()
	h.tgt.removeAll()
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	// The empty source suppresses the deletions, so no record may be dropped...
	result := h.run()
	if len(result.Suppressed) != 1 {
		t.Fatalf("suppressed = %+v, want empty-source", result.Suppressed)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 1 {
		t.Fatalf("state objects = %d, want the record kept on a suppressed run", got)
	}

	// ...until the operator confirms the list. Then there is nothing to DELETE,
	// and the record is still cleaned up.
	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates = error %v, want nil", err)
	}
	if err := h.runner.ConfirmDelete(context.Background(), testRuleID, h.loadStatus().RunID, CandidateHash(candidates)); err != nil {
		t.Fatalf("ConfirmDelete = error %v, want nil", err)
	}
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	result = h.run()
	if h.tgt.deletes != 0 {
		t.Errorf("DELETEs = %d, want 0: the copy was already gone", h.tgt.deletes)
	}
	if result.Counters.Deleted != 0 {
		t.Errorf("Deleted = %d, want 0", result.Counters.Deleted)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 0 {
		t.Errorf("state objects = %d, want the stale record dropped", got)
	}
	if !h.loadStatus().Rules[testRuleID].LastSuccessAt.Equal(h.now) {
		t.Errorf("LastSuccessAt = %v, want the cleanup run's %v", h.loadStatus().Rules[testRuleID].LastSuccessAt, h.now)
	}
}
