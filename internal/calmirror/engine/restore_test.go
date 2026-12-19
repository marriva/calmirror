package engine

import (
	"context"
	"testing"
)

// TestRestoresDeletedCopy covers §9.3 step 7: a copy the rule remembers but the
// target no longer holds is written again, with If-None-Match so a copy that
// reappears in the same moment is never overwritten. The run counts it as
// restored, not as created, and records the ETag the server settled on, so the
// next run's If-Match has something to match.
func TestRestoresDeletedCopy(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	href := expectedHref(testSourceUID)
	before, ok := h.tgt.object(href)
	if !ok {
		t.Fatalf("target objects = %v, want the copy at %s", h.tgt.hrefs(), href)
	}

	// Somebody deletes the copy in the target calendar. The source is untouched,
	// so the next run must put the copy back.
	if err := h.tgt.DeleteObject(context.Background(), href); err != nil {
		t.Fatalf("delete the copy from the fake target: %v", err)
	}
	h.src.resetCalls()
	h.tgt.resetCalls()

	result := h.run()

	if result.Counters.Restored != 1 {
		t.Errorf("restored = %d, want 1; counters = %+v", result.Counters.Restored, result.Counters)
	}
	if result.Counters.Created != 0 {
		t.Errorf("created = %d, want 0: a copy that comes back is restored, not created", result.Counters.Created)
	}
	if h.tgt.puts != 1 {
		t.Errorf("target PUTs = %d, want exactly 1", h.tgt.puts)
	}
	if !h.tgt.lastCond.IfNoneMatch {
		t.Errorf("restore PUT condition = %+v, want If-None-Match: the copy may have reappeared", h.tgt.lastCond)
	}

	after, ok := h.tgt.object(href)
	if !ok {
		t.Fatalf("the copy was not restored: target objects = %v", h.tgt.hrefs())
	}
	if after.etag == before.etag {
		t.Errorf("restored copy ETag = %q, want a new one from the PUT answer", after.etag)
	}

	loaded := h.loadState()
	ruleState := loaded.Rules[testRuleID]
	if ruleState == nil {
		t.Fatalf("state has no entry for %q", testRuleID)
	}
	record := ruleState.Objects[testSourceUID]
	if record == nil {
		t.Fatalf("state lost the record of %q after the restore", testSourceUID)
	}
	if record.TargetETag != after.etag {
		t.Errorf("state TargetETag = %q, want the restored copy's ETag %q", record.TargetETag, after.etag)
	}
	if record.PendingETag != after.etag {
		t.Errorf("state PendingETag = %q, want %q: the restore is settled", record.PendingETag, after.etag)
	}
	if record.TargetHref != href {
		t.Errorf("state TargetHref = %q, want %q", record.TargetHref, href)
	}
}
