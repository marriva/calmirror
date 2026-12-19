package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestRebuildRecordsCopiesWithoutWrites pins the admin "пересобрать состояние"
// action: with an empty state and copies already in the target, Rebuild rebuilds
// one record per copy from the target listing and each copy's own marker. It
// reads no source object and writes nothing to either calendar — the rebuild is
// a repair of the memory, not a sync.
func TestRebuildRecordsCopiesWithoutWrites(t *testing.T) {
	h := newHarness(t)
	const copies = 3
	seedCopies(t, h, copies)

	// The memory is gone; the copies are not. This is the state a lost or
	// replaced state.json leaves behind.
	if err := os.Remove(filepath.Join(h.dir, stateFileName)); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()

	if err := h.runner.Rebuild(context.Background(), testRuleID); err != nil {
		t.Fatalf("Rebuild = error %v, want nil", err)
	}
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Fatalf("rebuild wrote to the target: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if got := h.src.getCount(); got != 0 {
		t.Errorf("source GETs = %d, want 0: the rebuild reads the copies, not the source", got)
	}

	ruleState := h.loadState().Rules[testRuleID]
	if ruleState == nil {
		t.Fatalf("state has no entry for %q after a rebuild", testRuleID)
	}
	if len(ruleState.Objects) != copies {
		t.Fatalf("state objects = %d, want %d: %+v", len(ruleState.Objects), copies, ruleState.Objects)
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
			t.Errorf("%s: PendingETag = %q, want empty: a rebuild is not a write", uid, record.PendingETag)
		}
	}

	// A rebuilt record knows the pair but not the source side of it: the copy
	// marker names the source UID, and nothing in the target names where that
	// object lives or what token it had. That must not make the copies look
	// deletable — a record without a source href proves nothing about the
	// source.
	candidates, err := h.runner.Candidates(context.Background(), testRuleID)
	if err != nil {
		t.Fatalf("Candidates after a rebuild = error %v, want nil", err)
	}
	if len(candidates) != 0 {
		t.Errorf("candidates after a rebuild = %+v, want none: the rebuild must not mark every copy for deletion", candidates)
	}

	// The next real run repairs the missing source half through the same
	// adoption path a first run uses: nothing is deleted, nothing is duplicated.
	h.src.resetCalls()
	h.tgt.resetCalls()
	result := h.run()
	if result.Counters.Deleted != 0 || result.Counters.Created != 0 {
		t.Errorf("counters after a rebuild = %+v, want no deletions and no new copies", result.Counters)
	}
	if h.tgt.deletes != 0 {
		t.Errorf("the run after a rebuild deleted %d objects", h.tgt.deletes)
	}
	ruleState = h.loadState().Rules[testRuleID]
	if len(ruleState.Objects) != copies {
		t.Fatalf("state objects after the run = %d, want %d", len(ruleState.Objects), copies)
	}
	for uid, record := range ruleState.Objects {
		if record.SourceHref == "" || record.SourceToken == "" {
			t.Errorf("%s: record still has no source side after a run: %+v", uid, record)
		}
	}

	// And once the tokens are stored, the run after that is the quiet path
	// again: two listings and nothing else.
	h.src.resetCalls()
	h.tgt.resetCalls()
	result = h.run()
	if h.tgt.puts != 0 || h.tgt.deletes != 0 {
		t.Errorf("the quiet-path run after a rebuild wrote: %d PUT, %d DELETE", h.tgt.puts, h.tgt.deletes)
	}
	if got := h.src.getCount(); got != 0 {
		t.Errorf("quiet-path source GETs = %d, want 0", got)
	}
	if result.Counters.Skipped != copies {
		t.Errorf("quiet-path counters = %+v, want only skipped %d", result.Counters, copies)
	}
}
