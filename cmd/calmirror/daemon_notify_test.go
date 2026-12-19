package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/status"
)

// TestDaemonNotifiesOnFailureAndRecovery covers the two transitions notify
// exists for (§9.9): a run that has failed enough times in a row is announced,
// and the first success after an announced failure says the mirror is back.
//
// The daemon used to return from a failed run before calling the notifier, so
// the status row the notifier reads was never reached and neither transition
// could ever fire. The test drives runRule directly — three failures against a
// dead source, then one success against a working one — and counts the webhook
// POSTs: exactly one failure message and exactly one recovery message.
func TestDaemonNotifiesOnFailureAndRecovery(t *testing.T) {
	resetFlags(t)

	posts := make(chan string, 8)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("webhook body is not the {\"text\": ...} payload: %v", err)
		}
		posts <- payload.Text
		w.WriteHeader(http.StatusOK)
	}))
	defer webhook.Close()

	// The source starts dead: a server that was listening once and is gone makes
	// every connection attempt fail at once, without the retry ladder a 5xx
	// answer would trigger.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	fixture := newFakeCalDAV(t)

	dataDir := t.TempDir()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	writeAccounts(t, dataDir, `{"version":1,
	  "connections":[
	    {"id":"c-source","name":"source","url":`+quote(deadURL)+`,"username":"u","password":"p","calendars":[]},
	    {"id":"c-target","name":"target","url":`+quote(fixture.URL)+`,"username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-notify","name":"notify","enabled":true,
	    "source":{"connection":"c-source","calendar":"/src/"},
	    "target":{"connection":"c-target","calendar":"/dst/"},
	    "fields":["title","date"],"sync_from":"2026-01-01","interval":"1m"}]}`)

	cfg := testConfig(t, dataDir, time.Minute)
	cfg.Notify.WebhookURL = webhook.URL

	d := newDaemon(cfg, io.Discard)
	if err := d.open(); err != nil {
		t.Fatalf("open daemon: %v", err)
	}
	defer d.close()

	rule := d.store.Accounts().Rules[0]

	for i := range 3 {
		d.runRule(context.Background(), rule, time.Minute)
		if i < 2 {
			if got := len(posts); got != 0 {
				t.Fatalf("after %d failed runs the webhook got %d POSTs, want 0 until the threshold", i+1, got)
			}
		}
	}
	// The third failure reaches after_failures and is announced exactly once.
	if got := len(posts); got != 1 {
		t.Fatalf("after three failed runs the webhook got %d POSTs, want exactly 1", got)
	}
	failure := <-posts
	if !strings.Contains(failure, "failed 3 runs in a row") {
		t.Errorf("failure message = %q, want it to say the rule failed three runs in a row", failure)
	}

	// The source comes back, and the next run succeeds: one recovery message.
	accounts := d.store.Accounts()
	for i := range accounts.Connections {
		if accounts.Connections[i].ID == "c-source" {
			accounts.Connections[i].URL = fixture.URL
		}
	}
	if err := d.store.SaveAccounts(accounts); err != nil {
		t.Fatalf("point the source at the working fixture: %v", err)
	}
	d.runRule(context.Background(), rule, time.Minute)

	if got := len(posts); got != 1 {
		t.Fatalf("after the recovery run the webhook got %d more POSTs, want exactly 1", got)
	}
	recovery := <-posts
	if !strings.Contains(recovery, "working again") {
		t.Errorf("recovery message = %q, want it to say the mirror is back", recovery)
	}

	// A quiet success says nothing: only transitions are news.
	d.runRule(context.Background(), rule, time.Minute)
	if got := len(posts); got != 0 {
		t.Fatalf("a second successful run sent %d POSTs, want none", got)
	}
}

// TestFailureDoesNotRepeatSuppressionMessage is the parked ruling: a failed run
// is not a suppressed one. Three suppressed runs announce the guard once; a
// later failure must not look like a fourth suppressed run and re-post the same
// message with a count of zero.
func TestFailureDoesNotRepeatSuppressionMessage(t *testing.T) {
	resetFlags(t)

	posts := make(chan string, 8)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("webhook body is not the {\"text\": ...} payload: %v", err)
		}
		posts <- payload.Text
		w.WriteHeader(http.StatusOK)
	}))
	defer webhook.Close()

	fixture := newFakeCalDAV(t)
	dataDir := t.TempDir()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	// One server serves both ends: /src/ holds one event, /dst/ starts empty.
	writeAccounts(t, dataDir, `{"version":1,
	  "connections":[{"id":"c-fixture","name":"fixture","url":`+quote(fixture.URL)+`,
	    "username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-suppressed","name":"suppressed","enabled":true,
	    "source":{"connection":"c-fixture","calendar":"/src/"},
	    "target":{"connection":"c-fixture","calendar":"/dst/"},
	    "fields":["title","date"],"sync_from":"2026-01-01","interval":"1m"}]}`)

	cfg := testConfig(t, dataDir, time.Minute)
	cfg.Notify.WebhookURL = webhook.URL

	d := newDaemon(cfg, io.Discard)
	if err := d.open(); err != nil {
		t.Fatalf("open daemon: %v", err)
	}
	defer d.close()

	rule := d.store.Accounts().Rules[0]

	// The first run mirrors the event, so the target holds a copy.
	d.runRule(context.Background(), rule, time.Minute)
	if got := len(posts); got != 0 {
		t.Fatalf("the first successful run sent %d notifications, want none", got)
	}

	// The event disappears while its copy stays: every run sees an empty source
	// and holds the deletion back. Three in a row is the one message.
	fixture.remove("/src/event.ics")
	for range 3 {
		d.runRule(context.Background(), rule, time.Minute)
	}
	if got := len(posts); got != 1 {
		t.Fatalf("three suppressed runs sent %d notifications, want exactly 1", got)
	}
	suppression := <-posts
	if !strings.Contains(suppression, "3 runs in a row") {
		t.Errorf("suppression message = %q, want it to say this is the third suppressed run", suppression)
	}

	// The source connection dies: the next run fails before it can write status.
	// The row it leaves must not carry the suppressed streak forward, or the
	// notifier would post the suppression text again — now counting no objects.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	accounts := d.store.Accounts()
	for i := range accounts.Connections {
		if accounts.Connections[i].ID == "c-fixture" {
			accounts.Connections[i].URL = deadURL
		}
	}
	if err := d.store.SaveAccounts(accounts); err != nil {
		t.Fatalf("point the connection at a dead source: %v", err)
	}
	d.runRule(context.Background(), rule, time.Minute)

	if got := len(posts); got != 0 {
		t.Fatalf("a failed run re-posted %d suppression messages, want none", got)
	}
	row, err := status.Load(dataDir)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if row.Rules["r-suppressed"] == nil || row.Rules["r-suppressed"].SuppressedRuns != 0 {
		t.Errorf("SuppressedRuns after a failed run = %v, want 0", row.Rules["r-suppressed"])
	}
}

// TestDaemonDoesNotNotifyOnInterruption pins the other half of the rule: a run
// stopped by a shutdown is neither a success nor a failure, so it must not turn
// into a failure message. The run is cancelled before its first write.
func TestDaemonDoesNotNotifyOnInterruption(t *testing.T) {
	resetFlags(t)

	posts := make(chan string, 4)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts <- "post"
		w.WriteHeader(http.StatusOK)
	}))
	defer webhook.Close()

	fixture := newFakeCalDAV(t)
	dataDir := t.TempDir()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	// The same fixture serves source and target, so the run would succeed if it
	// were allowed to finish; it is cancelled before it starts.
	writeAccounts(t, dataDir, `{"version":1,
	  "connections":[{"id":"c-fixture","name":"fixture","url":`+quote(fixture.URL)+`,
	    "username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-interrupted","name":"interrupted","enabled":true,
	    "source":{"connection":"c-fixture","calendar":"/src/"},
	    "target":{"connection":"c-fixture","calendar":"/dst/"},
	    "fields":["title","date"],"sync_from":"2026-01-01","interval":"1m"}]}`)

	cfg := testConfig(t, dataDir, time.Minute)
	cfg.Notify.WebhookURL = webhook.URL

	d := newDaemon(cfg, io.Discard)
	if err := d.open(); err != nil {
		t.Fatalf("open daemon: %v", err)
	}
	defer d.close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.runRule(ctx, d.store.Accounts().Rules[0], time.Minute)

	if got := len(posts); got != 0 {
		t.Fatalf("an interrupted run sent %d notifications, want none", got)
	}
	row, err := status.Load(dataDir)
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if row.Rules["r-interrupted"] != nil && row.Rules["r-interrupted"].FailStreak != 0 {
		t.Errorf("FailStreak after an interruption = %d, want 0", row.Rules["r-interrupted"].FailStreak)
	}
}
