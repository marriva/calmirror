package engine

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

// setScheduleTag marks a target object as a scheduling object, the way a server
// reports an invitation in its listing.
func (c *fakeCollection) setScheduleTag(href, tag string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if object, ok := c.objects[href]; ok {
		object.scheduleTag = tag
	}
}

// TestGuardAllowsSignals pins the two independent signals of the guard and the
// fail-closed answer when neither is available. The word ATTENDEE is not a
// signal by itself: only a parsed property is, so the same text inside SUMMARY
// leaves the copy alone.
func TestGuardAllowsSignals(t *testing.T) {
	clean := eventICS("x@yandex", "Meeting", "20260201T090000Z")
	invitation := eventICS("x@yandex", "Meeting", "20260201T090000Z",
		"ORGANIZER:mailto:me@yandex.ru", "ATTENDEE:mailto:wife@icloud.com")
	wordOnly := eventICS("x@yandex", "ATTENDEE:mailto:wife@icloud.com", "20260201T090000Z")

	cases := []struct {
		name       string
		obj        caldavkit.Object
		body       []byte
		want       bool
		wantReason string
	}{
		{
			name:       "schedule tag refuses",
			obj:        caldavkit.Object{Href: "/c/x.ics", ETag: `"1"`, ScheduleTag: "7"},
			body:       nil,
			want:       false,
			wantReason: "schedule-tag",
		},
		{
			name:       "attendee in body refuses",
			obj:        caldavkit.Object{Href: "/c/x.ics", ETag: `"1"`},
			body:       invitation,
			want:       false,
			wantReason: "ATTENDEE",
		},
		{
			name:       "clean body allows",
			obj:        caldavkit.Object{Href: "/c/x.ics", ETag: `"1"`},
			body:       clean,
			want:       true,
			wantReason: "",
		},
		{
			name:       "word in summary is not a signal",
			obj:        caldavkit.Object{Href: "/c/x.ics", ETag: `"1"`},
			body:       wordOnly,
			want:       true,
			wantReason: "",
		},
		{
			name:       "no signal fails closed",
			obj:        caldavkit.Object{Href: "/c/x.ics", ETag: `"1"`},
			body:       nil,
			want:       false,
			wantReason: "could not be verified",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			allowed, reason := guardAllows(tc.obj, tc.body)
			if allowed != tc.want {
				t.Fatalf("guardAllows = %v (%q), want %v", allowed, reason, tc.want)
			}
			if !strings.Contains(reason, tc.wantReason) {
				t.Errorf("reason %q does not contain %q", reason, tc.wantReason)
			}
		})
	}
}

// TestGuardBlocksSchedulingCopyOnSourceChange pins the first signal in place:
// the listing says the copy is an invitation, the source changed, and the run
// must write nothing and report the copy instead.
func TestGuardBlocksSchedulingCopyOnSourceChange(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	created, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}

	// Somebody added an attendee from another CalDAV client: the copy is an
	// invitation now, and the server says so with a schedule-tag.
	h.tgt.setScheduleTag(copyHref, "1")
	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Meeting moved", "20260201T100000Z"))
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Fatalf("the run touched a copy that is an invitation: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if result.Counters.Updated != 0 || result.Counters.Skipped != 1 {
		t.Errorf("counters = %+v, want the invitation skipped", result.Counters)
	}
	if h.tgt.getCount() != 0 {
		t.Errorf("target GETs = %d, want 0: the schedule-tag settles it without reading the body", h.tgt.getCount())
	}

	if len(result.Errors) != 1 {
		t.Fatalf("errors = %+v, want one guard entry", result.Errors)
	}
	entry := result.Errors[0]
	if entry.Action != "guard" || entry.UID != testSourceUID || entry.Href != copyHref {
		t.Errorf("guard entry = %+v, want action guard, uid %q, href %q", entry, testSourceUID, copyHref)
	}
	if !strings.Contains(entry.Text, "schedule-tag") {
		t.Errorf("guard entry %q does not name the schedule-tag", entry.Text)
	}

	// The refusal is in status.json too, where the admin page reads it.
	ruleStatus := h.loadStatus().Rules[testRuleID]
	if ruleStatus == nil {
		t.Fatalf("status has no entry for %q", testRuleID)
	}
	if len(ruleStatus.Errors) != 1 || !strings.Contains(ruleStatus.Errors[0].Text, "schedule-tag") {
		t.Errorf("status errors = %+v, want the schedule-tag refusal", ruleStatus.Errors)
	}

	after, _ := h.tgt.object(copyHref)
	if !bytes.Equal(created.body, after.body) {
		t.Errorf("the copy was rewritten on a blocked run")
	}
}

// TestGuardBlocksByAttendeeInBodyWhenNoScheduleTag pins the second signal: a
// server that reports no schedule-tag still cannot make the copy safe to
// overwrite once its body carries ORGANIZER/ATTENDEE. The body is read because
// the copy's ETag is not one calmirror wrote.
func TestGuardBlocksByAttendeeInBodyWhenNoScheduleTag(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	invitation := eventICS(expectedUID(testSourceUID), "Meeting", "20260201T090000Z",
		"ORGANIZER:mailto:me@yandex.ru", "ATTENDEE:mailto:wife@icloud.com")
	// A foreign edit: the copy's ETag is one calmirror never wrote, and the
	// listing reports no schedule-tag at all.
	h.tgt.seed(copyHref, `"foreign1"`, invitation)
	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Meeting moved", "20260201T100000Z"))
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Fatalf("the run touched a copy that carries ATTENDEE: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if result.Counters.Updated != 0 || result.Counters.Skipped != 1 {
		t.Errorf("counters = %+v, want the invitation skipped", result.Counters)
	}
	if h.tgt.getCount() != 1 {
		t.Errorf("target GETs = %d, want 1: the changed ETag is what asked for the body", h.tgt.getCount())
	}

	if len(result.Errors) != 1 {
		t.Fatalf("errors = %+v, want one guard entry", result.Errors)
	}
	entry := result.Errors[0]
	if entry.Action != "guard" || entry.UID != testSourceUID || entry.Href != copyHref {
		t.Errorf("guard entry = %+v, want action guard, uid %q, href %q", entry, testSourceUID, copyHref)
	}
	if !strings.Contains(entry.Text, "ATTENDEE") && !strings.Contains(entry.Text, "ORGANIZER") {
		t.Errorf("guard entry %q names neither ATTENDEE nor ORGANIZER", entry.Text)
	}

	after, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want the copy kept", h.tgt.hrefs())
	}
	if !bytes.Equal(invitation, after.body) {
		t.Errorf("the invitation was overwritten on a blocked run:\n%s", after.body)
	}
}

// TestGuardFailsClosedWhenCopyCannotBeRead pins the third answer of the guard:
// an invitation is possible, the body that would rule it out cannot be read, so
// the copy is left alone.
func TestGuardFailsClosedWhenCopyCannotBeRead(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	// The copy's ETag is not calmirror's, so its body is needed — and reading it
	// fails.
	h.tgt.seed(copyHref, `"foreign1"`, eventICS(expectedUID(testSourceUID), "Meeting", "20260201T090000Z"))
	h.tgt.getErr = errors.New("target object is unavailable")
	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Meeting moved", "20260201T100000Z"))
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Fatalf("the run touched a copy it could not verify: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Text, "could not be verified") {
		t.Errorf("errors = %+v, want one unverified-copy entry", result.Errors)
	}
	if !strings.Contains(result.Errors[0].Text, "target object is unavailable") {
		t.Errorf("entry %q does not carry the read failure", result.Errors[0].Text)
	}
}

// TestForeignEdit pins what counts as a copy edited from outside: an ETag that
// matches neither calmirror's stable one nor its pending one, a listing that
// carries no ETag at all, and a copy calmirror has no record of. All three are
// foreign — none of them proves the copy is the one calmirror wrote.
func TestForeignEdit(t *testing.T) {
	record := &state.ObjectState{TargetETag: `"stable"`, PendingETag: `"pending"`}
	cases := []struct {
		name string
		st   *state.ObjectState
		etag string
		want bool
	}{
		{name: "own stable write", st: record, etag: `"stable"`, want: false},
		{name: "own pending write", st: record, etag: `"pending"`, want: false},
		{name: "edit from outside", st: record, etag: `"manual"`, want: true},
		{name: "no record at all", st: nil, etag: `"manual"`, want: true},
		{name: "listing without an ETag", st: record, etag: "", want: true},
		{name: "listing without an ETag, none stored", st: &state.ObjectState{}, etag: "", want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := foreignEdit(tc.st, caldavkit.Object{Href: "/c/x.ics", ETag: tc.etag}); got != tc.want {
				t.Errorf("foreignEdit = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGuardSeesUnchangedSourceCopy pins the guard against the quiet-source fast
// path: the copy can become an invitation while the source does not move at all,
// and that is the commonest way it happens.
func TestGuardSeesUnchangedSourceCopy(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	h.tgt.setScheduleTag(copyHref, "1")
	// The source does not change at all: same href, same ETag, same body.
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Fatalf("the run touched a copy that is an invitation: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if h.src.getCount() != 0 {
		t.Errorf("source GETs = %d, want 0: the source did not change", h.src.getCount())
	}
	if h.tgt.getCount() != 0 {
		t.Errorf("target GETs = %d, want 0: the schedule-tag settles it without reading the body", h.tgt.getCount())
	}
	if result.Counters.Skipped != 1 || result.Counters.Updated != 0 {
		t.Errorf("counters = %+v, want the invitation skipped and nothing updated", result.Counters)
	}

	if len(result.Errors) != 1 {
		t.Fatalf("errors = %+v, want one guard entry", result.Errors)
	}
	entry := result.Errors[0]
	if entry.Action != "guard" || entry.UID != testSourceUID || entry.Href != copyHref {
		t.Errorf("guard entry = %+v, want action guard, uid %q, href %q", entry, testSourceUID, copyHref)
	}
	if !strings.Contains(entry.Text, "schedule-tag") {
		t.Errorf("guard entry %q does not name the schedule-tag", entry.Text)
	}

	ruleStatus := h.loadStatus().Rules[testRuleID]
	if ruleStatus == nil {
		t.Fatalf("status has no entry for %q", testRuleID)
	}
	if len(ruleStatus.Errors) != 1 || !strings.Contains(ruleStatus.Errors[0].Text, "schedule-tag") {
		t.Errorf("status errors = %+v, want the schedule-tag refusal", ruleStatus.Errors)
	}
}

// TestRuleFingerprintChangeRewritesCopies pins §9.3.8: when the rule starts
// copying different fields, every existing copy is stale and is rewritten even
// though the source did not move. The new fingerprint is stored with the run, so
// the rewrite happens once.
func TestRuleFingerprintChangeRewritesCopies(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z", "DESCRIPTION:Talk"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	created, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}
	if strings.Contains(string(created.body), "DESCRIPTION:") {
		t.Fatalf("the first copy already carries the description:\n%s", created.body)
	}

	// The rule now copies the description too, while the source stays put.
	h.updateRule(t, func(rule *store.Rule) {
		rule.Fields = []string{"title", "date", "description"}
	})
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if result.Counters.Updated != 1 || result.Counters.Created != 0 || result.Counters.Repaired != 0 {
		t.Fatalf("counters = %+v, want updated 1, created 0, repaired 0", result.Counters)
	}
	if h.tgt.puts != 1 {
		t.Errorf("PUTs = %d, want 1: a changed rule rewrites the copy", h.tgt.puts)
	}
	if h.tgt.lastCond.IfMatch != created.etag {
		t.Errorf("PUT condition = %+v, want If-Match %q", h.tgt.lastCond, created.etag)
	}

	rewritten, _ := h.tgt.object(copyHref)
	if !strings.Contains(string(rewritten.body), "DESCRIPTION:Talk") {
		t.Errorf("the rewritten copy does not carry the description:\n%s", rewritten.body)
	}

	// The new fingerprint is stored with the run, so the rewrite happens once.
	stored := h.loadState().Rules[testRuleID]
	if stored == nil {
		t.Fatalf("state has no entry for %q", testRuleID)
	}
	var current store.Rule
	for _, rule := range h.store.Accounts().Rules {
		if rule.ID == testRuleID {
			current = rule
		}
	}
	if want := ruleFingerprint(current); stored.RuleFP != want {
		t.Errorf("stored RuleFP = %q, want the current rule's %q", stored.RuleFP, want)
	}

	h.src.resetCalls()
	h.tgt.resetCalls()
	result = h.run()
	if result.Counters.Updated != 0 || result.Counters.Skipped != 1 {
		t.Errorf("counters after the rewrite = %+v, want only skipped 1", result.Counters)
	}
	if h.tgt.puts != 0 || h.src.getCount() != 0 {
		t.Errorf("the second run after the rewrite wrote: %d PUT, %d source GET", h.tgt.puts, h.src.getCount())
	}
}

// TestForeignEditIncrementsRepaired pins §9.3.9: a copy whose ETag is neither of
// calmirror's own was edited by hand, so it is rewritten and counted as repaired
// — apart from an ordinary update, and without blocking on the guard, because
// the edited copy carries no ATTENDEE.
func TestForeignEditIncrementsRepaired(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	edited := eventICS(expectedUID(testSourceUID), "Renamed by hand", "20260201T090000Z")
	h.tgt.seed(copyHref, `"manual1"`, edited)
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if result.Counters.Repaired != 1 {
		t.Fatalf("Repaired = %d, want 1: the copy was edited from outside", result.Counters.Repaired)
	}
	if result.Counters.Updated != 1 {
		t.Errorf("Updated = %d, want 1: the repair is a rewrite too", result.Counters.Updated)
	}
	if h.tgt.puts != 1 {
		t.Errorf("PUTs = %d, want 1", h.tgt.puts)
	}
	if h.tgt.lastCond.IfMatch != `"manual1"` {
		t.Errorf("PUT condition = %+v, want If-Match the edited copy's ETag", h.tgt.lastCond)
	}
	if h.tgt.getCount() != 1 {
		t.Errorf("target GETs = %d, want 1: the guard checks the edited copy's body", h.tgt.getCount())
	}

	restored, _ := h.tgt.object(copyHref)
	if strings.Contains(string(restored.body), "Renamed by hand") {
		t.Errorf("the manual edit survived the repair:\n%s", restored.body)
	}
	if !strings.Contains(string(restored.body), "SUMMARY:Meeting") {
		t.Errorf("the copy was not restored from the source:\n%s", restored.body)
	}

	// The copy is calmirror's own again: the next run repairs nothing.
	h.src.resetCalls()
	h.tgt.resetCalls()
	result = h.run()
	if result.Counters.Repaired != 0 || result.Counters.Skipped != 1 {
		t.Errorf("counters after the repair = %+v, want only skipped 1", result.Counters)
	}
	if h.tgt.puts != 0 || h.tgt.getCount() != 0 {
		t.Errorf("the second run touched the repaired copy: %d PUT, %d GET", h.tgt.puts, h.tgt.getCount())
	}
}

// TestGuardDoesNotTreatOwnWriteAsForeignEdit pins the pending ETag: a copy whose
// ETag is calmirror's own pending write is not a foreign edit, so it is neither
// read by the guard nor counted as repaired — the update goes through.
func TestGuardDoesNotTreatOwnWriteAsForeignEdit(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "First", "20260201T090000Z"))
	h.run()

	copyHref := expectedHref(testSourceUID)
	copied, ok := h.tgt.object(copyHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), copyHref)
	}

	// The stable ETag was never read back, so the record holds an older target
	// ETag and the pending ETag is the one the target currently has.
	st := h.loadState()
	record := st.Rules[testRuleID].Objects[testSourceUID]
	if record == nil {
		t.Fatalf("state has no object for %q", testSourceUID)
	}
	record.TargetETag = `"older"`
	record.PendingETag = copied.etag
	if err := state.Save(h.dir, st); err != nil {
		t.Fatalf("save state: %v", err)
	}

	h.src.seed(testSourceHref, `"s2"`, eventICS(testSourceUID, "Second", "20260201T090000Z"))
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if result.Counters.Updated != 1 {
		t.Fatalf("counters = %+v, want updated 1: an own write is not a foreign edit", result.Counters)
	}
	if result.Counters.Repaired != 0 {
		t.Errorf("Repaired = %d, want 0: the ETag matches calmirror's own pending write", result.Counters.Repaired)
	}
	if h.tgt.puts != 1 {
		t.Errorf("PUTs = %d, want 1", h.tgt.puts)
	}
	if h.tgt.getCount() != 0 {
		t.Errorf("target GETs = %d, want 0: an own write is not re-read by the guard", h.tgt.getCount())
	}
	if len(result.Errors) != 0 {
		t.Errorf("errors = %+v, want none", result.Errors)
	}

	updated, _ := h.tgt.object(copyHref)
	if !strings.Contains(string(updated.body), "SUMMARY:Second") {
		t.Errorf("the copy was not updated:\n%s", updated.body)
	}
}
