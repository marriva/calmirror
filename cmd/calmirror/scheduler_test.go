package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/status"
)

// wakeAccounts is one enabled ten-minute rule: the fixture both nextWake tests
// start from.
const wakeAccounts = `{"version":1,
	  "connections":[
	    {"id":"c-s","name":"s","url":"https://example.invalid","username":"u","password":"p","calendars":[]},
	    {"id":"c-t","name":"t","url":"https://example.invalid","username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-wake","name":"wake","enabled":true,
	    "source":{"connection":"c-s","calendar":"/src/"},
	    "target":{"connection":"c-t","calendar":"/dst/"},
	    "fields":["title","date"],"sync_from":"2026-01-01","interval":"10m"}]}`

// A run that outlives the moment it was due must not stretch the interval: the
// sleep is anchored to the rule's own clock, so a ten-minute rule with a
// two-minute run wakes again in eight minutes, not in a full tick.
func TestNextWakeIsAnchoredToTheRuleClock(t *testing.T) {
	dataDir := t.TempDir()
	writeAccounts(t, dataDir, wakeAccounts)

	cfg := testConfig(t, dataDir, 10*time.Minute)
	d := newDaemon(cfg, io.Discard)
	if err := d.open(); err != nil {
		t.Fatalf("open daemon: %v", err)
	}
	defer d.close()

	now := time.Now()
	save := func(run, success time.Time) {
		t.Helper()
		st := status.Status{Version: 1, Rules: map[string]*status.RuleStatus{
			"r-wake": {LastRunAt: run, LastSuccessAt: success},
		}}
		if err := status.Save(dataDir, st); err != nil {
			t.Fatalf("save status: %v", err)
		}
	}

	save(now.Add(-2*time.Minute), now.Add(-2*time.Minute))
	if got := d.nextWake(now); got < 7*time.Minute || got > 9*time.Minute {
		t.Fatalf("nextWake two minutes after a success = %v, want about 8m", got)
	}

	save(now.Add(-12*time.Minute), now.Add(-12*time.Minute))
	if got := d.nextWake(now); got != minWake {
		t.Fatalf("nextWake for a rule that is overdue = %v, want the %v floor", got, minWake)
	}

	// A failed run moves the clock as well: the retry waits for the next
	// interval instead of hammering a server that already refused.
	save(now.Add(-time.Minute), now.Add(-11*time.Minute))
	if got := d.nextWake(now); got < 8*time.Minute || got > 10*time.Minute {
		t.Fatalf("nextWake after a failed run = %v, want about 9m", got)
	}
}

// TestNextWakeFallsBackToTheTickWhenStatusIsUnreadable pins the price of a
// broken status.json: without timestamps the scheduler cannot know a rule is
// due, and guessing "due now" would wake at the five-second floor and start a
// full pass every time. One full tick is the honest wait.
func TestNextWakeFallsBackToTheTickWhenStatusIsUnreadable(t *testing.T) {
	dataDir := t.TempDir()
	writeAccounts(t, dataDir, wakeAccounts)

	cfg := testConfig(t, dataDir, 10*time.Minute)
	d := newDaemon(cfg, io.Discard)
	if err := d.open(); err != nil {
		t.Fatalf("open daemon: %v", err)
	}
	defer d.close()

	if err := os.WriteFile(filepath.Join(dataDir, "status.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("break status.json: %v", err)
	}
	if got := d.nextWake(time.Now()); got != 10*time.Minute {
		t.Fatalf("nextWake with an unreadable status.json = %v, want the 10m tick, not the %v floor", got, minWake)
	}
}
