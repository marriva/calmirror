package engine

import (
	"testing"
	"time"
)

// TestRunRecordsDiscoveredOrigins covers status.json's connections map: after a
// run, the origin each connection actually answered from is recorded with the
// run's timestamp. It matters for iCloud, whose origin moves when the account is
// migrated to another shard: the admin page and status.json then say where the
// rule really talked, which the accounts file (a file a human edits) does not.
func TestRunRecordsDiscoveredOrigins(t *testing.T) {
	h := newHarness(t)
	h.src.origin = "https://caldav.yandex.ru"
	// A fresh client answers from the configured URL and only follows the iCloud
	// shard redirect during the run. The fake changes its origin inside the first
	// listing, so a value read before the requests would be the configured host,
	// not the shard the run actually talked to.
	h.tgt.origin = "https://caldav.icloud.com"
	h.tgt.afterList = func() { h.tgt.origin = "https://p42-caldav.icloud.com" }
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))

	h.run()

	statuses := h.loadStatus()
	source, ok := statuses.Connections[testSourceConn]
	if !ok {
		t.Fatalf("status has no connection %q: %+v", testSourceConn, statuses.Connections)
	}
	if source.Origin != "https://caldav.yandex.ru" {
		t.Errorf("source origin = %q, want https://caldav.yandex.ru", source.Origin)
	}
	if !source.DiscoveredAt.Equal(h.now) {
		t.Errorf("source discovered_at = %v, want %v", source.DiscoveredAt, h.now)
	}
	target, ok := statuses.Connections[testTargetConn]
	if !ok {
		t.Fatalf("status has no connection %q: %+v", testTargetConn, statuses.Connections)
	}
	if target.Origin != "https://p42-caldav.icloud.com" {
		t.Errorf("target origin = %q, want https://p42-caldav.icloud.com", target.Origin)
	}
	if !target.DiscoveredAt.Equal(h.now) {
		t.Errorf("target discovered_at = %v, want %v", target.DiscoveredAt, h.now)
	}

	// A later run that answers from a moved shard updates the recorded origin
	// instead of keeping the first one forever. The move is again discovered
	// during the listing, not before it.
	h.tgt.origin = "https://p42-caldav.icloud.com"
	h.tgt.afterList = func() { h.tgt.origin = "https://p43-caldav.icloud.com" }
	h.now = h.now.Add(time.Hour)
	h.run()
	updated := h.loadStatus().Connections[testTargetConn]
	if updated.Origin != "https://p43-caldav.icloud.com" {
		t.Errorf("target origin after the move = %q, want https://p43-caldav.icloud.com", updated.Origin)
	}
	if !updated.DiscoveredAt.Equal(h.now) {
		t.Errorf("target discovered_at after the move = %v, want %v", updated.DiscoveredAt, h.now)
	}
}

// TestRunWithoutOriginRecordsNoConnection pins the other half: an in-memory
// client that cannot report an origin (or reports an empty one) must not invent
// a connection entry.
func TestRunWithoutOriginRecordsNoConnection(t *testing.T) {
	h := newHarness(t)
	h.src.seed(testSourceHref, `"s1"`, eventICS(testSourceUID, "Meeting", "20260201T090000Z"))
	h.run()

	if got := len(h.loadStatus().Connections); got != 0 {
		t.Errorf("status connections = %d, want 0: no client reported an origin", got)
	}
}
