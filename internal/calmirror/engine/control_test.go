package engine

import (
	"strings"
	"testing"
	"time"
)

// TestControlReadRereadsQuietSourceHourly covers §9.4.4's control pass: even when
// the listing ETag has not moved, the source body is read once an hour, because
// a server (Yandex) sometimes changes the content without changing the ETag. The
// clock is frozen for the test, so the hour is exact.
func TestControlReadRereadsQuietSourceHourly(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	created := h.loadState().Rules[testRuleID].Objects[testSourceUID]
	if created == nil {
		t.Fatalf("state has no record for %q", testSourceUID)
	}
	if !created.BodyReadAt.Equal(h.now) {
		t.Fatalf("BodyReadAt after the create = %v, want %v", created.BodyReadAt, h.now)
	}

	// Half an hour later the object is still quiet: no body is read.
	h.now = h.now.Add(30 * time.Minute)
	h.src.resetCalls()
	h.tgt.resetCalls()
	if result := h.run(); result.Counters.Skipped != 1 {
		t.Errorf("counters at +30m = %+v, want only skipped 1", result.Counters)
	}
	if got := h.src.getCount(); got != 0 {
		t.Fatalf("source GETs at +30m = %d, want 0: the hour has not passed", got)
	}

	// Just past the hour the body is read again, even with the same ETag.
	h.now = h.now.Add(31 * time.Minute)
	h.src.resetCalls()
	h.tgt.resetCalls()
	result := h.run()
	if got := h.src.getCount(); got != 1 {
		t.Errorf("source GETs at +61m = %d, want the one control read", got)
	}
	if result.Counters.Skipped != 1 || result.Counters.Updated != 0 || result.Counters.Created != 0 {
		t.Errorf("counters at +61m = %+v, want the unchanged object skipped, not rewritten", result.Counters)
	}
	if h.tgt.puts != 0 {
		t.Errorf("the control read wrote %d copies, want 0: the token did not change", h.tgt.puts)
	}
	read := h.loadState().Rules[testRuleID].Objects[testSourceUID]
	if !read.BodyReadAt.Equal(h.now) {
		t.Errorf("BodyReadAt after the control read = %v, want %v", read.BodyReadAt, h.now)
	}

	// The next run is quiet again: the control read has just happened.
	h.src.resetCalls()
	h.tgt.resetCalls()
	h.run()
	if got := h.src.getCount(); got != 0 {
		t.Errorf("source GETs right after a control read = %d, want 0", got)
	}
}

// TestControlReadSeesContentChangeWithoutETag pins why the control pass exists:
// the server changed the event but kept the ETag, so only reading the body can
// notice, and the run then rewrites the copy.
func TestControlReadSeesContentChangeWithoutETag(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	// The same ETag, a different body: exactly the Yandex quirk §6 describes.
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting, moved", "20260201T110000Z"))

	// Before the hour the listing ETag is trusted and nothing is noticed.
	h.now = h.now.Add(30 * time.Minute)
	h.src.resetCalls()
	h.tgt.resetCalls()
	if result := h.run(); result.Counters.Skipped != 1 || h.tgt.puts != 0 {
		t.Fatalf("at +30m counters = %+v, PUTs = %d; want the unchanged ETag trusted", result.Counters, h.tgt.puts)
	}

	// After it, the control read sees the new body and updates the copy.
	h.now = h.now.Add(31 * time.Minute)
	h.src.resetCalls()
	h.tgt.resetCalls()
	result := h.run()
	if result.Counters.Updated != 1 {
		t.Errorf("counters at +61m = %+v, want the copy updated", result.Counters)
	}
	if h.tgt.puts != 1 {
		t.Errorf("target PUTs = %d, want 1", h.tgt.puts)
	}
	object, ok := h.tgt.object(expectedHref(testSourceUID))
	if !ok {
		t.Fatalf("target objects = %v, want the copy", h.tgt.hrefs())
	}
	if !containsLine(string(object.body), "SUMMARY:Meeting, moved") {
		t.Errorf("the copy does not carry the changed summary:\n%s", object.body)
	}
}

// containsLine reports whether data has line as a whole content line. A plain
// substring search would accept a longer value that merely starts the same way.
func containsLine(data, line string) bool {
	for _, candidate := range strings.Split(data, "\r\n") {
		if candidate == line {
			return true
		}
	}
	return false
}
