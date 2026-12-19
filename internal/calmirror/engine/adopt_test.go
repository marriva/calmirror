package engine

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/caldavkit"
	"github.com/marriva/calmirror/internal/calmirror/store"
	"github.com/marriva/calmirror/internal/icskit"
)

// TestRebuildFromNamesAfterStateLoss pins the rebuild half of adoption (§9.4.3):
// a target full of deterministic copies plus an empty state must be read back
// into a full record map without a single write, and without reading a copy's
// body — the name is the whole index.
func TestRebuildFromNamesAfterStateLoss(t *testing.T) {
	h := newHarness(t)
	const copies = 40
	sourceHrefs := seedSourceObjects(t, h, copies)
	if result := h.run(); result.Counters.Created != copies {
		t.Fatalf("first run counters = %+v, want created %d", result.Counters, copies)
	}

	targetBefore := h.tgt.hrefs()
	if len(targetBefore) != copies {
		t.Fatalf("target objects = %d, want %d", len(targetBefore), copies)
	}

	// The memory is gone; the copies are not. This is a lost or rebuilt
	// state.json, and the next run may not duplicate, rewrite or delete a copy.
	if err := os.Remove(filepath.Join(h.dir, stateFileName)); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Fatalf("rebuild wrote to the target: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if h.tgt.getCount() != 0 {
		t.Errorf("target GETs = %d, want 0: adoption matches by name, not by body", h.tgt.getCount())
	}
	if result.Counters.Adopted != copies {
		t.Errorf("Adopted = %d, want %d", result.Counters.Adopted, copies)
	}
	if result.Counters.Created != 0 || result.Counters.Updated != 0 || result.Counters.Deleted != 0 {
		t.Errorf("counters = %+v, want only adopted", result.Counters)
	}
	if !slices.Equal(targetBefore, h.tgt.hrefs()) {
		t.Errorf("target objects changed on a rebuild: %v", h.tgt.hrefs())
	}

	ruleState := h.loadState().Rules[testRuleID]
	if ruleState == nil {
		t.Fatalf("state has no entry for %q after a rebuild", testRuleID)
	}
	if len(ruleState.Objects) != copies {
		t.Fatalf("state objects = %d, want %d", len(ruleState.Objects), copies)
	}
	for i := range copies {
		uid := fmt.Sprintf("ev-%02d@yandex", i)
		record := ruleState.Objects[uid]
		if record == nil {
			t.Errorf("state has no record for %q", uid)
			continue
		}
		wantHref := expectedHref(uid)
		if record.TargetHref != wantHref {
			t.Errorf("%s: TargetHref = %q, want %q", uid, record.TargetHref, wantHref)
		}
		if record.SourceHref != sourceHrefs[i] {
			t.Errorf("%s: SourceHref = %q, want %q", uid, record.SourceHref, sourceHrefs[i])
		}
		if record.TargetUID != expectedUID(uid) {
			t.Errorf("%s: TargetUID = %q, want %q", uid, record.TargetUID, expectedUID(uid))
		}
		copied, ok := h.tgt.object(wantHref)
		if !ok {
			t.Errorf("target lost the copy %s", wantHref)
			continue
		}
		if record.TargetETag != copied.etag {
			t.Errorf("%s: TargetETag = %q, want the listing's %q", uid, record.TargetETag, copied.etag)
		}
		if record.PendingETag != "" {
			t.Errorf("%s: PendingETag = %q, want empty: adoption is not a write", uid, record.PendingETag)
		}
		wantToken, err := icskit.SourceToken(fmt.Sprintf(`"s%d"`, i+1),
			eventICS(uid, fmt.Sprintf("Event %d", i), "20260201T090000Z"))
		if err != nil {
			t.Fatalf("SourceToken: %v", err)
		}
		if record.SourceToken != wantToken {
			t.Errorf("%s: SourceToken = %q, want %q", uid, record.SourceToken, wantToken)
		}
		if !record.UpdatedAt.Equal(h.now) {
			t.Errorf("%s: UpdatedAt = %v, want %v", uid, record.UpdatedAt, h.now)
		}
	}

	// A rebuilt state is as good as a written one: the next run is the cheap
	// quiet path — two listings, no source read, no write.
	h.src.resetCalls()
	h.tgt.resetCalls()
	result = h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("the run after a rebuild wrote: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if h.src.getCount() != 0 {
		t.Errorf("source GETs after a rebuild = %d, want 0: the adopted tokens are current", h.src.getCount())
	}
	if result.Counters.Adopted != 0 || result.Counters.Skipped != copies {
		t.Errorf("counters after a rebuild = %+v, want only skipped %d", result.Counters, copies)
	}
}

// TestRuleRecreationAdoptsExistingCopies pins that identity carries no rule id:
// a rule recreated under a new id finds its copies by the same deterministic
// names, adopts them, and writes nothing. The informational marker in the copy
// still names the old rule and is deliberately not a decision input.
func TestRuleRecreationAdoptsExistingCopies(t *testing.T) {
	h := newHarness(t)
	const copies = 2
	seedCopies(t, h, copies)

	targetBefore := h.tgt.hrefs()
	bodies := make(map[string]string, len(targetBefore))
	for _, href := range targetBefore {
		object, ok := h.tgt.object(href)
		if !ok {
			t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), href)
		}
		bodies[href] = string(object.body)
	}

	const newRuleID = "r-work-to-family-v2"
	accounts := h.store.Accounts()
	if len(accounts.Rules) != 1 {
		t.Fatalf("accounts rules = %d, want 1", len(accounts.Rules))
	}
	accounts.Rules[0].ID = newRuleID
	if err := h.store.SaveAccounts(accounts); err != nil {
		t.Fatalf("save accounts: %v", err)
	}

	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)
	result, err := h.runner.Run(t.Context(), newRuleID, false)
	if err != nil {
		t.Fatalf("Run = error %v, want nil", err)
	}
	if result.Counters.Adopted != copies {
		t.Errorf("Adopted = %d, want %d", result.Counters.Adopted, copies)
	}
	if result.Counters.Created != 0 || result.Counters.Updated != 0 || result.Counters.Deleted != 0 {
		t.Errorf("counters = %+v, want only adopted: no new objects", result.Counters)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("recreation wrote to the target: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if h.tgt.getCount() != 0 {
		t.Errorf("target GETs = %d, want 0: adoption matches by name", h.tgt.getCount())
	}
	if !slices.Equal(targetBefore, h.tgt.hrefs()) {
		t.Errorf("target objects changed: %v, want %v", h.tgt.hrefs(), targetBefore)
	}
	for href, before := range bodies {
		after, _ := h.tgt.object(href)
		if string(after.body) != before {
			t.Errorf("the copy %s was rewritten on adoption", href)
		}
		if !strings.Contains(before, "X-CALMIRROR:"+testRuleID+"\r\n") {
			t.Errorf("the copy %s lost the old marker:\n%s", href, before)
		}
	}

	loaded := h.loadState()
	if loaded.Rules[testRuleID] == nil {
		t.Errorf("state lost the old rule's records")
	}
	recreated := loaded.Rules[newRuleID]
	if recreated == nil {
		t.Fatalf("state has no entry for %q", newRuleID)
	}
	if len(recreated.Objects) != copies {
		t.Errorf("the new rule's records = %d, want %d", len(recreated.Objects), copies)
	}
	for i := range copies {
		uid := fmt.Sprintf("ev-%02d@yandex", i)
		record := recreated.Objects[uid]
		if record == nil {
			t.Errorf("state has no record for %q under the new rule", uid)
			continue
		}
		if record.TargetHref != expectedHref(uid) {
			t.Errorf("%s: TargetHref = %q, want %q", uid, record.TargetHref, expectedHref(uid))
		}
	}

	// The recreated rule is a normal mirror again: the next run is a no-op.
	h.src.resetCalls()
	h.tgt.resetCalls()
	result, err = h.runner.Run(t.Context(), newRuleID, false)
	if err != nil {
		t.Fatalf("second Run = error %v, want nil", err)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 || h.src.getCount() != 0 {
		t.Errorf("the run after recreation was not quiet: %d PUT, %d DELETE, %d source GET",
			h.tgt.puts, h.tgt.deletes, h.src.getCount())
	}
	if result.Counters.Skipped != copies || result.Counters.Adopted != 0 {
		t.Errorf("counters after recreation = %+v, want only skipped %d", result.Counters, copies)
	}
}

// addRule appends a rule to accounts.json, which is how a test deletes and
// recreates a rule without touching the state or the target.
func (h *harness) addRule(t *testing.T, rule store.Rule) {
	t.Helper()
	accounts := h.store.Accounts()
	accounts.Rules = append(accounts.Rules, rule)
	if err := h.store.SaveAccounts(accounts); err != nil {
		t.Fatalf("save accounts: %v", err)
	}
}

// deleteRule removes one rule from accounts.json. The state records the rule
// wrote stay behind, exactly as they do in production.
func (h *harness) deleteRule(t *testing.T, id string) {
	t.Helper()
	accounts := h.store.Accounts()
	accounts.Rules = slices.DeleteFunc(accounts.Rules, func(rule store.Rule) bool {
		return rule.ID == id
	})
	if err := h.store.SaveAccounts(accounts); err != nil {
		t.Fatalf("save accounts: %v", err)
	}
}

// clearRules removes every rule: a collection nobody mirrors any more.
func (h *harness) clearRules(t *testing.T) {
	t.Helper()
	accounts := h.store.Accounts()
	accounts.Rules = nil
	if err := h.store.SaveAccounts(accounts); err != nil {
		t.Fatalf("save accounts: %v", err)
	}
}

// orphanHrefs returns the canonical hrefs of an Orphans result, sorted, so a
// test can compare them as a set.
func orphanHrefs(objects []caldavkit.Object) []string {
	hrefs := make([]string, 0, len(objects))
	for _, object := range objects {
		hrefs = append(hrefs, canonicalHref(object.Href))
	}
	slices.Sort(hrefs)
	return hrefs
}

// TestOrphanIsOnlyCopyOfDeletedRule pins the classification of §9.3: a disabled
// rule is still a live rule and its copies are its own, never orphans; a deleted
// rule's copies are candidates for the shared deletion budget. A copy without a
// state record is an adoption candidate, not an orphan, even after state loss.
func TestOrphanIsOnlyCopyOfDeletedRule(t *testing.T) {
	h := newHarness(t)
	const copies = 3
	seedCopies(t, h, copies)
	// A human object in the same collection is never ours and never a candidate.
	humanHref := testTargetCal + "human.ics"
	h.tgt.seed(humanHref, `"human1"`, eventICS("human@icloud.com", "Dentist", "20260301T090000Z"))

	wantCopies := make([]string, 0, copies)
	for i := range copies {
		wantCopies = append(wantCopies, expectedHref(fmt.Sprintf("ev-%02d@yandex", i)))
	}
	slices.Sort(wantCopies)

	// Disabled: the rule remains in accounts.json, so its copies stay.
	h.updateRule(t, func(rule *store.Rule) { rule.Enabled = false })
	h.tgt.resetCalls()
	orphans, err := h.runner.Orphans(t.Context(), testTargetConn, testTargetCal)
	if err != nil {
		t.Fatalf("Orphans = error %v, want nil", err)
	}
	if len(orphans) != 0 {
		t.Errorf("orphans of a disabled rule = %v, want none", orphanHrefs(orphans))
	}

	// Deleted: the rule is gone from accounts.json, so its copies have no live
	// owner and become candidates for the budget.
	h.deleteRule(t, testRuleID)
	h.tgt.resetCalls()
	orphans, err = h.runner.Orphans(t.Context(), testTargetConn, testTargetCal)
	if err != nil {
		t.Fatalf("Orphans = error %v, want nil", err)
	}
	if got := orphanHrefs(orphans); !slices.Equal(got, wantCopies) {
		t.Errorf("orphans = %v, want %v", got, wantCopies)
	}
	for _, object := range orphans {
		if object.ETag == "" {
			t.Errorf("orphan %s has no ETag: a conditional delete needs one", object.Href)
		}
	}
	if slices.Contains(orphanHrefs(orphans), humanHref) {
		t.Errorf("the human object %s was classified as an orphan", humanHref)
	}
	if h.tgt.getCount() != 0 {
		t.Errorf("target GETs = %d, want 0: classification reads listings, not copy bodies", h.tgt.getCount())
	}

	// A rule recreated under a new id adopts those same copies. Even though the
	// state records still name the deleted rule, the copies are not orphans: the
	// new rule's source produces their names.
	recreated := store.Rule{
		ID:             "r-recreated",
		Name:           "Recreated",
		Enabled:        true,
		Source:         store.Endpoint{Connection: testSourceConn, Calendar: testSourceCal},
		Target:         store.Endpoint{Connection: testTargetConn, Calendar: testTargetCal},
		Fields:         []string{"title", "date", "recurrence"},
		IncludePrivate: false,
		SyncFrom:       defaultSyncFrom,
		Interval:       "10m",
	}
	h.addRule(t, recreated)
	orphans, err = h.runner.Orphans(t.Context(), testTargetConn, testTargetCal)
	if err != nil {
		t.Fatalf("Orphans = error %v, want nil", err)
	}
	if len(orphans) != 0 {
		t.Errorf("orphans after recreating the rule = %v, want none: the copies are adoption candidates", orphanHrefs(orphans))
	}

	// Losing the state does not turn a live rule's copies into orphans either.
	if err := os.Remove(filepath.Join(h.dir, stateFileName)); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	orphans, err = h.runner.Orphans(t.Context(), testTargetConn, testTargetCal)
	if err != nil {
		t.Fatalf("Orphans = error %v, want nil", err)
	}
	if len(orphans) != 0 {
		t.Errorf("orphans after state loss = %v, want none: unrecorded copies are adoption candidates", orphanHrefs(orphans))
	}

	// With every rule deleted the same copies are orphans even though the state
	// is gone: their names no longer belong to any live rule.
	h.clearRules(t)
	orphans, err = h.runner.Orphans(t.Context(), testTargetConn, testTargetCal)
	if err != nil {
		t.Fatalf("Orphans = error %v, want nil", err)
	}
	if got := orphanHrefs(orphans); !slices.Equal(got, wantCopies) {
		t.Errorf("orphans with no rules = %v, want %v", got, wantCopies)
	}

	if _, err := h.runner.Orphans(t.Context(), "c-no-such-connection", testTargetCal); err == nil {
		t.Error("Orphans of an unknown connection = nil error, want an error")
	}
}

// TestAdoptByHrefMatchesDeterministicNames pins the name index itself: only
// cm-<sha1(uid)[:20]>.ics objects match, a full URL is canonicalised first, and
// a source UID with no copy simply does not appear.
func TestAdoptByHrefMatchesDeterministicNames(t *testing.T) {
	const uid = "a@yandex"
	targets := []caldavkit.Object{
		{Href: "https://caldav.icloud.com" + expectedHref(uid), ETag: `"a"`},
		{Href: testTargetCal + "human.ics", ETag: `"h"`},
		{Href: testTargetCal + "cm-00000000000000000000.ics", ETag: `"x"`},
	}
	matched := adoptByHref(targets, map[string]bool{uid: true, "b@yandex": true})
	if len(matched) != 1 {
		t.Fatalf("matched = %v, want one copy", matched)
	}
	if got := matched[expectedHref(uid)]; got != uid {
		t.Errorf("matched[%s] = %q, want %q", expectedHref(uid), got, uid)
	}
	if _, ok := matched[expectedHref("b@yandex")]; ok {
		t.Errorf("matched a UID that has no copy: %v", matched)
	}
}

// TestAdoptionNeverClaimsInvitation pins the guard against adoption: a copy
// that carries a schedule-tag is not ours to claim, even when the state that
// would have refused it is gone. It stays without a record, so a later purge
// still meets it through the guard.
func TestAdoptionNeverClaimsInvitation(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 1)

	copyHref := expectedHref("ev-00@yandex")
	h.tgt.setScheduleTag(copyHref, "1")
	if err := os.Remove(filepath.Join(h.dir, stateFileName)); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()
	if result.Counters.Adopted != 0 {
		t.Errorf("Adopted = %d, want 0: an invitation is never adopted", result.Counters.Adopted)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("the run touched the invitation: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if len(result.Errors) != 1 || result.Errors[0].Action != "guard" {
		t.Errorf("errors = %+v, want one guard entry", result.Errors)
	}
	if got := len(h.loadState().Rules[testRuleID].Objects); got != 0 {
		t.Errorf("state objects = %d, want 0: an invitation leaves no record", got)
	}
}

// TestOrphansFailsClosedWhenLiveSourceCannotBeRead pins that classification
// refuses to guess: an unreadable source object could be the one that covers an
// unrecorded copy, so a purge preflight must fail instead of reporting it.
func TestOrphansFailsClosedWhenLiveSourceCannotBeRead(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 2)
	if err := os.Remove(filepath.Join(h.dir, stateFileName)); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	h.src.getErr = errors.New("source collection is unavailable")

	if _, err := h.runner.Orphans(t.Context(), testTargetConn, testTargetCal); err == nil {
		t.Fatal("Orphans with an unreadable live source = nil error, want an error")
	}
}

// TestAdoptedCopyIsVerifiedBeforeItsFirstWrite pins the guard's one remaining
// signal for an adopted copy. Adoption records the listing's ETag without
// reading the body, and that ETag only proves the copy has not moved since — not
// that calmirror wrote it. The first run that could write the copy must read the
// body and hand it to the guard, or a copy that was already an invitation at
// adoption (or changed without moving its ETag) would be rewritten unverified.
func TestAdoptedCopyIsVerifiedBeforeItsFirstWrite(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 2)
	if err := os.Remove(filepath.Join(h.dir, stateFileName)); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()
	if result := h.run(); result.Counters.Adopted != 2 {
		t.Fatalf("Adopted = %d, want 2", result.Counters.Adopted)
	}
	if h.tgt.getCount() != 0 {
		t.Fatalf("target GETs = %d, want 0: adoption reads no body", h.tgt.getCount())
	}

	// The adopted copy of ev-00 is an invitation already, under the ETag the
	// adoption recorded: the state cannot tell it apart from a clean copy.
	invitedHref := expectedHref("ev-00@yandex")
	adopted, ok := h.tgt.object(invitedHref)
	if !ok {
		t.Fatalf("target objects = %v, want %s", h.tgt.hrefs(), invitedHref)
	}
	invitation := eventICS(expectedUID("ev-00@yandex"), "Invitation", "20260201T090000Z",
		"ORGANIZER:mailto:boss@example.com",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bob@example.com")
	h.tgt.seed(invitedHref, adopted.etag, invitation)

	// Both sources move, so both copies need a write.
	h.src.seed(testSourceCal+"ev-00.ics", `"s-updated-0"`, eventICS("ev-00@yandex", "Changed 0", "20260201T100000Z"))
	h.src.seed(testSourceCal+"ev-01.ics", `"s-updated-1"`, eventICS("ev-01@yandex", "Changed 1", "20260201T100000Z"))
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.now = h.now.Add(time.Hour)

	result := h.run()
	if h.tgt.puts != 1 {
		t.Errorf("PUTs = %d, want 1: only the clean copy may be written", h.tgt.puts)
	}
	if h.tgt.getCount() != 2 {
		t.Errorf("target GETs = %d, want 2: each adopted copy is verified before its write", h.tgt.getCount())
	}
	after, _ := h.tgt.object(invitedHref)
	if !bytes.Equal(after.body, invitation) {
		t.Errorf("the adopted invitation was rewritten:\n%s", after.body)
	}
	clean, _ := h.tgt.object(expectedHref("ev-01@yandex"))
	if !strings.Contains(string(clean.body), "SUMMARY:Changed 1") {
		t.Errorf("the clean adopted copy was not updated:\n%s", clean.body)
	}
	if len(result.Errors) != 1 || result.Errors[0].UID != "ev-00@yandex" || result.Errors[0].Action != "guard" {
		t.Errorf("errors = %+v, want one guard entry for ev-00", result.Errors)
	}

	loaded := h.loadState().Rules[testRuleID]
	if record := loaded.Objects["ev-00@yandex"]; record == nil || record.PendingETag != "" {
		t.Errorf("the blocked copy's record = %+v, want it kept without a pending ETag", record)
	}
	if record := loaded.Objects["ev-01@yandex"]; record == nil || record.PendingETag == "" {
		t.Errorf("the written copy's record = %+v, want a settled pending ETag", record)
	}
}
