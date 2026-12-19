package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/marriva/calmirror/internal/icskit"
)

// TestDeleteRuleCopiesConfirmedList covers the rule-deletion flow: the server
// computes every copy the rule owns — including the copies of live sources,
// which no ordinary run deletes — the operator confirms that list by hash, and
// exactly those copies are deleted. A copy that became an invitation is listed
// as refused and survives.
func TestDeleteRuleCopiesConfirmedList(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 3)

	invitedHref := expectedHref("ev-01@yandex")
	h.tgt.setScheduleTag(invitedHref, "1")
	h.src.resetCalls()
	h.tgt.resetCalls()

	copies, err := h.runner.RuleCopies(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("RuleCopies = error %v, want nil", err)
	}
	if len(copies) != 3 {
		t.Fatalf("RuleCopies returned %d copies, want all 3: %+v", len(copies), copies)
	}
	reasons := make(map[string]string, len(copies))
	for _, copy := range copies {
		reasons[copy.UID] = copy.Reason
	}
	if got := reasons["ev-00@yandex"]; got != "" {
		t.Errorf("clean copy reason = %q, want empty", got)
	}
	if got := reasons["ev-01@yandex"]; got != candidateInvitation {
		t.Errorf("invitation reason = %q, want %q", got, candidateInvitation)
	}

	// A hash of some other list approves nothing: the list is recomputed and
	// compared before a single DELETE.
	if _, err := h.runner.DeleteRuleCopies(context.Background(), testRuleID, "run-x", strings.Repeat("ab", 32)); !errors.Is(err, ErrListChanged) {
		t.Fatalf("DeleteRuleCopies with a foreign hash = %v, want ErrListChanged", err)
	}
	if h.tgt.deletes != 0 {
		t.Fatalf("a refused confirmation deleted %d copies, want 0", h.tgt.deletes)
	}

	result, err := h.runner.DeleteRuleCopies(context.Background(), testRuleID, "run-x", CandidateHash(copies))
	if err != nil {
		t.Fatalf("DeleteRuleCopies = error %v, want nil", err)
	}
	if result.Counters.Deleted != 2 {
		t.Errorf("deleted = %d, want 2 (the invitation is never deleted); counters = %+v",
			result.Counters.Deleted, result.Counters)
	}
	if len(result.Errors) != 1 || result.Errors[0].Action != "guard" || result.Errors[0].UID != "ev-01@yandex" {
		t.Errorf("errors = %+v, want one guard entry for the invitation", result.Errors)
	}
	if h.tgt.deletes != 2 {
		t.Errorf("target DELETEs = %d, want 2", h.tgt.deletes)
	}
	if _, ok := h.tgt.object(expectedHref("ev-00@yandex")); ok {
		t.Error("the clean copy of ev-00 survived")
	}
	if _, ok := h.tgt.object(expectedHref("ev-02@yandex")); ok {
		t.Error("the clean copy of ev-02 survived")
	}
	if _, ok := h.tgt.object(invitedHref); !ok {
		t.Error("the invitation was deleted: the guard must keep it")
	}
	if h.src.getCount() != 0 {
		t.Errorf("source GETs = %d, want 0: deleting copies reads no source", h.src.getCount())
	}

	// The records of the deleted copies are gone, so the next run does not read
	// them as disappeared copies to restore. The invitation keeps its record.
	records := h.loadState().Rules[testRuleID].Objects
	if len(records) != 1 || records["ev-01@yandex"] == nil {
		t.Errorf("state records = %v, want only the invitation", records)
	}
}

// TestRuleCopiesFindsMarkerOnlyCopies pins the second half of the list: a cm-
// object whose state record is gone is still the rule's copy when it carries the
// rule's marker, and a cm- object with another rule's marker (or a human object)
// is never claimed.
func TestRuleCopiesFindsMarkerOnlyCopies(t *testing.T) {
	h := newHarness(t)
	seedCopies(t, h, 1)

	lostHref := expectedHref("lost@yandex")
	lostBody, err := icskit.Stamp(eventICS("lost-copy", "Lost copy", "20260201T090000Z"), testRuleID, "lost@yandex")
	if err != nil {
		t.Fatalf("stamp the lost copy: %v", err)
	}
	h.tgt.seed(lostHref, `"lost-1"`, lostBody)

	foreignHref := expectedHref("foreign@yandex")
	foreignBody, err := icskit.Stamp(eventICS("foreign-copy", "Other rule", "20260202T090000Z"), "r-other-rule", "foreign@yandex")
	if err != nil {
		t.Fatalf("stamp the foreign copy: %v", err)
	}
	h.tgt.seed(foreignHref, `"foreign-1"`, foreignBody)

	humanHref := testTargetCal + "human.ics"
	h.tgt.seed(humanHref, `"human-1"`, eventICS("human", "A human's event", "20260203T090000Z"))

	copies, err := h.runner.RuleCopies(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("RuleCopies = error %v, want nil", err)
	}
	hrefs := make(map[string]bool, len(copies))
	for _, copy := range copies {
		hrefs[copy.Href] = true
	}
	want := []string{expectedHref("ev-00@yandex"), lostHref}
	if len(copies) != len(want) {
		t.Fatalf("RuleCopies = %+v, want exactly %v", copies, want)
	}
	for _, href := range want {
		if !hrefs[href] {
			t.Errorf("RuleCopies is missing %s: %+v", href, copies)
		}
	}
	if hrefs[foreignHref] {
		t.Error("RuleCopies claimed another rule's copy")
	}
	if hrefs[humanHref] {
		t.Error("RuleCopies claimed a human's object")
	}

	// The confirmed deletion removes the marker-only copy too, and leaves the
	// foreign and human objects alone.
	h.tgt.resetCalls()
	if _, err := h.runner.DeleteRuleCopies(context.Background(), testRuleID, "run-x", CandidateHash(copies)); err != nil {
		t.Fatalf("DeleteRuleCopies = error %v, want nil", err)
	}
	if _, ok := h.tgt.object(lostHref); ok {
		t.Error("the marker-only copy survived the confirmed deletion")
	}
	if _, ok := h.tgt.object(foreignHref); !ok {
		t.Error("another rule's copy was deleted")
	}
	if _, ok := h.tgt.object(humanHref); !ok {
		t.Error("a human's object was deleted")
	}
}
