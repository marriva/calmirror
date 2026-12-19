package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/status"
	"github.com/marriva/calmirror/internal/icskit"
)

// TestUpdateRetriesOnceAfter412 covers §9.4.4's first 412 case: the copy moved
// between the target listing and the conditional write, so If-Match failed. The
// run re-reads the copy, retries once with the fresh ETag, and records the ETag
// the server settled on.
func TestUpdateRetriesOnceAfter412(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "First", "20260201T090000Z"))
	h.run()

	// The source moves (a normal update) and another client edits the copy in
	// the same window, after the listing that supplied our If-Match.
	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Second", "20260201T100000Z"))
	copyHref := expectedHref(testSourceUID)
	h.tgt.afterList = func() {
		h.tgt.seed(copyHref, `"t-manual"`, eventICS(expectedUID(testSourceUID), "Edited by hand", "20260201T090000Z"))
	}
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()

	if result.Counters.Updated != 1 {
		t.Errorf("updated = %d, want 1; counters = %+v", result.Counters.Updated, result.Counters)
	}
	if len(result.Errors) != 0 {
		t.Errorf("errors = %+v, want none: the retry must succeed", result.Errors)
	}
	if h.tgt.puts != 2 {
		t.Errorf("target PUTs = %d, want 2 (the refused one and the retry)", h.tgt.puts)
	}
	if got := h.tgt.lastCond.IfMatch; got != `"t-manual"` {
		t.Errorf("retry If-Match = %q, want the fresh ETag %q", got, `"t-manual"`)
	}
	object, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}
	if !containsLine(string(object.body), "SUMMARY:Second") {
		t.Errorf("the copy was not rewritten from the source:\n%s", object.body)
	}
	record := h.loadState().Rules[testRuleID].Objects[testSourceUID]
	if record == nil {
		t.Fatal("state lost the record after a 412 retry")
	}
	if record.TargetETag != object.etag {
		t.Errorf("state TargetETag = %q, want the settled %q", record.TargetETag, object.etag)
	}
}

// TestCreate412AdoptsOurCopy covers the second 412 case: If-None-Match failed
// because the copy appeared after the listing, and it is calmirror's own — the
// name is the deterministic one and the body carries this rule's source-uid
// marker. The run adopts it instead of overwriting it, and counts it as adopted,
// not created.
func TestCreate412AdoptsOurCopy(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))

	copyHref := expectedHref(testSourceUID)
	existing, err := icskit.Stamp(
		eventICS(expectedUID(testSourceUID), "Written earlier", "20260201T090000Z"),
		testRuleID, testSourceUID)
	if err != nil {
		t.Fatalf("stamp the existing copy: %v", err)
	}
	h.tgt.afterList = func() { h.tgt.seed(copyHref, `"t-old"`, existing) }
	h.tgt.resetCalls()

	result := h.run()

	if result.Counters.Adopted != 1 {
		t.Errorf("adopted = %d, want 1; counters = %+v", result.Counters.Adopted, result.Counters)
	}
	if result.Counters.Created != 0 {
		t.Errorf("created = %d, want 0: the copy was already there", result.Counters.Created)
	}
	if len(result.Errors) != 0 {
		t.Errorf("errors = %+v, want none: the copy is ours", result.Errors)
	}
	if h.tgt.puts != 1 {
		t.Errorf("target PUTs = %d, want 1 (the refused create)", h.tgt.puts)
	}
	object, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}
	if !strings.Contains(string(object.body), "SUMMARY:Written earlier") {
		t.Errorf("adoption overwrote the existing copy:\n%s", object.body)
	}
	record := h.loadState().Rules[testRuleID].Objects[testSourceUID]
	if record == nil {
		t.Fatal("state has no record for the adopted copy")
	}
	if record.TargetETag != `"t-old"` {
		t.Errorf("state TargetETag = %q, want the adopted copy's %q", record.TargetETag, `"t-old"`)
	}
	if record.PendingETag != "" {
		t.Errorf("state PendingETag = %q, want empty: nothing was written", record.PendingETag)
	}
}

// TestCreate412ReportsNameTaken covers the other half of the create-412 rule: an
// object that is not this rule's copy keeps its name, and the operator is told
// so instead of losing it to an overwrite.
func TestCreate412ReportsNameTaken(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))

	copyHref := expectedHref(testSourceUID)
	foreign := eventICS("somebody-else", "Not ours", "20260201T090000Z")
	h.tgt.afterList = func() { h.tgt.seed(copyHref, `"t-foreign"`, foreign) }
	h.tgt.resetCalls()

	result := h.run()

	if result.Counters.Created != 0 || result.Counters.Adopted != 0 {
		t.Errorf("counters = %+v, want neither created nor adopted", result.Counters)
	}
	if len(result.Errors) != 1 {
		t.Fatalf("errors = %+v, want one name-taken entry", result.Errors)
	}
	entry := result.Errors[0]
	if entry.Action != "put" || entry.Code != 412 {
		t.Errorf("entry = %+v, want action put and code 412", entry)
	}
	if !strings.Contains(entry.Text, "name is taken") {
		t.Errorf("error text = %q, want it to say the name is taken", entry.Text)
	}
	object, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}
	if !strings.Contains(string(object.body), "SUMMARY:Not ours") {
		t.Errorf("a foreign object was overwritten:\n%s", object.body)
	}
	if records := h.loadState().Rules[testRuleID].Objects; len(records) != 0 {
		t.Errorf("state records = %v, want none for a foreign object", records)
	}
}

// TestTargetCalendarNotFoundIsActionable pins the message an operator gets when
// the target collection is gone (an iCloud shard moved it): automatic
// rediscovery is phase two, so the run must end and say what to do — recreate
// the rule with the new path, and the copies will be adopted rather than
// duplicated.
func TestTargetCalendarNotFoundIsActionable(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.tgt.listErr = &caldavkit.StatusError{Code: 404}

	_, err := h.runner.Run(context.Background(), testRuleID, false)
	if err == nil {
		t.Fatal("Run = nil error, want the missing target collection")
	}
	text := err.Error()
	for _, want := range []string{"was not found", "Recreate the rule", "adopted"} {
		if !strings.Contains(text, want) {
			t.Errorf("error = %q, want it to contain %q", text, want)
		}
	}
	if h.src.getCount() != 0 {
		t.Errorf("source GETs = %d, want 0: the run ends at the target listing", h.src.getCount())
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("the run wrote to a missing collection: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}

	row := h.loadStatus().Rules[testRuleID]
	if row == nil {
		t.Fatal("status has no row for the rule")
	}
	if row.FailStreak != 1 {
		t.Errorf("FailStreak = %d, want 1", row.FailStreak)
	}
	if len(row.Errors) != 1 || row.Errors[0].Action != "list-target" {
		t.Errorf("status errors = %+v, want one list-target entry", row.Errors)
	}
	if row.Counters != (status.Counters{}) {
		t.Errorf("counters = %+v, want zero", row.Counters)
	}
}

// TestUpdate412RefusesAnInvitation pins the guard over the retry: a 412 means
// somebody changed the copy, and if that change made it an invitation, the run
// must not overwrite it just because the retry would succeed.
func TestUpdate412RefusesAnInvitation(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "First", "20260201T090000Z"))
	h.run()

	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Second", "20260201T100000Z"))
	copyHref := expectedHref(testSourceUID)
	invitation := eventICS(expectedUID(testSourceUID), "Invited", "20260201T090000Z",
		"ORGANIZER:mailto:host@example.com",
		"ATTENDEE:mailto:guest@example.com")
	h.tgt.afterList = func() { h.tgt.seed(copyHref, `"t-invited"`, invitation) }
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()

	if h.tgt.puts != 1 {
		t.Errorf("target PUTs = %d, want 1: the retry must not happen", h.tgt.puts)
	}
	if result.Counters.Updated != 0 {
		t.Errorf("updated = %d, want 0", result.Counters.Updated)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Text, "invitation") {
		t.Errorf("errors = %+v, want one entry saying the copy became an invitation", result.Errors)
	}
	object, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}
	if !strings.Contains(string(object.body), "ATTENDEE:mailto:guest@example.com") {
		t.Errorf("the invitation was overwritten:\n%s", object.body)
	}
}
