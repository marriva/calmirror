package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOnceExitsOneWhenARuleFails covers the cron contract: --once does what it
// was asked even when a rule fails, so it still prints a summary, but the exit
// code tells a script that the pass was not clean. A pass with no failures keeps
// exiting 0 (TestOnceRunsAndExits).
func TestOnceExitsOneWhenARuleFails(t *testing.T) {
	resetFlags(t)

	// A source that refused the connection: the run fails at its first listing.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	fixture := newFakeCalDAV(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	writeAccounts(t, dataDir, `{"version":1,
	  "connections":[
	    {"id":"c-dead","name":"dead","url":`+quote(deadURL)+`,"username":"u","password":"p","calendars":[]},
	    {"id":"c-target","name":"target","url":`+quote(fixture.URL)+`,"username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-broken","name":"broken","enabled":true,
	    "source":{"connection":"c-dead","calendar":"/src/"},
	    "target":{"connection":"c-target","calendar":"/dst/"},
	    "fields":["title","date"],"sync_from":"2026-01-01","interval":"1m"}]}`)
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte("listen: \"127.0.0.1:0\"\ndata_dir: "+quote(dataDir)+
		"\ndefault_interval: \"1m\"\nlog_lines: 20\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out bytes.Buffer
	code := realMain([]string{"--config", configPath, "--once"}, &out, io.Discard)
	if code != 1 {
		t.Fatalf("--once with a failed rule exited %d, want 1; stdout:\n%s", code, out.String())
	}
	// The summary still names the rule and counts the failure.
	for _, want := range []string{"r-broken", "failed", "1 rules, 1 failed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the --once summary does not contain %q:\n%s", want, out.String())
		}
	}
}
