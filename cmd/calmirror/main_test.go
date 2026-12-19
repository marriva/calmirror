package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/config"
	"github.com/marriva/calmirror/internal/calmirror/state"
	"github.com/marriva/calmirror/internal/calmirror/status"
)

// resetFlags puts the package-level command line back where a test found it, so
// one test's flags cannot steer another test's run.
func resetFlags(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		configPath, initOnly, once, dryRun = defaultConfigPath, false, false, false
		purgeRule = ""
		backupPath, restorePath = "", ""
		output = os.Stdout
	})
	configPath, initOnly, once, dryRun = defaultConfigPath, false, false, false
	purgeRule = ""
	backupPath, restorePath = "", ""
	output = os.Stdout
}

// TestFirstStartInitializesAndPrintsPassword covers the whole install: an empty
// data directory gets the directory, a config file and a random password, the
// password is printed exactly once, and the run carries on with the files it
// just wrote. A second start prints nothing, because the secret is shown once.
func TestFirstStartInitializesAndPrintsPassword(t *testing.T) {
	resetFlags(t)

	root := t.TempDir()
	dataDir := filepath.Join(root, "data") // deliberately absent: this is a first start
	configPath := filepath.Join(root, "config.yaml")
	original := "listen: \"127.0.0.1:0\"\ndata_dir: " + quote(dataDir) + "\n"
	if err := os.WriteFile(configPath, []byte(original), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var first bytes.Buffer
	if code := realMain([]string{"--config", configPath, "--once"}, &first, io.Discard); code != 0 {
		t.Fatalf("first start exited %d, want 0; output:\n%s", code, first.String())
	}

	// The data directory and the password exist, with the modes calmirror
	// promises: nobody but the operator can read the secret.
	info, err := os.Stat(dataDir)
	if err != nil {
		t.Fatalf("data directory was not created: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("data_dir mode = %o, want 700", perm)
	}
	passwordPath := filepath.Join(dataDir, "ui.pass")
	password := readFile(t, passwordPath)
	if info, err := os.Stat(passwordPath); err != nil {
		t.Fatalf("password file: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("password file mode = %o, want 600", perm)
	}
	if len(password) < 24 {
		t.Errorf("generated password is %d characters, want at least 24", len(password))
	}

	// The password is in the output once, and no other line carries it.
	if got := passwordLines(first.String(), password); got != 1 {
		t.Fatalf("the password appears on %d lines of the first start, want exactly 1; output:\n%s",
			got, first.String())
	}
	if !strings.Contains(first.String(), "first start") {
		t.Errorf("the output does not say this was a first start:\n%s", first.String())
	}

	// The existing config file is the operator's, not ours: a first start creates
	// only what is missing.
	if got := readFile(t, configPath); got != original {
		t.Errorf("config.yaml was rewritten on a first start:\n got %q\nwant %q", got, original)
	}

	// The second start creates nothing and repeats no secret.
	var second bytes.Buffer
	if code := realMain([]string{"--config", configPath, "--once"}, &second, io.Discard); code != 0 {
		t.Fatalf("second start exited %d, want 0; output:\n%s", code, second.String())
	}
	if strings.Contains(second.String(), password) {
		t.Fatalf("the password was printed again on a second start:\n%s", second.String())
	}
	if got := readFile(t, passwordPath); got != password {
		t.Errorf("a second start replaced the password: %q, want %q", got, password)
	}
}

// TestSelfExitOnlyWithEnabledRules covers both halves of the self-exit rule: an
// empty mirror is not an outage, so the process keeps running and never pings
// the deadman; a mirror with an enabled rule that cannot make progress exits so
// the supervisor can restart it.
func TestSelfExitOnlyWithEnabledRules(t *testing.T) {
	resetFlags(t)

	t.Run("no enabled rules keeps running and stays silent", func(t *testing.T) {
		var pings atomic.Int64
		heartbeat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pings.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer heartbeat.Close()

		cfg := testConfig(t, t.TempDir(), 20*time.Millisecond)
		cfg.Notify.HeartbeatURL = heartbeat.URL

		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		started := time.Now()
		if err := run(ctx, cfg); err != nil {
			t.Fatalf("run = %v, want no error: an empty mirror must keep running", err)
		}
		if elapsed := time.Since(started); elapsed < 350*time.Millisecond {
			t.Errorf("run returned after %s, before its context expired: it must not exit with no enabled rules", elapsed)
		}
		if got := pings.Load(); got != 0 {
			t.Errorf("the deadman was pinged %d times with no enabled rules, want 0", got)
		}
	})

	t.Run("an enabled rule without progress exits", func(t *testing.T) {
		dir := t.TempDir()
		writeAccounts(t, dir, `{"version":1,
		  "connections":[{"id":"c-test","name":"test","url":"http://127.0.0.1:1",
		    "username":"u","password":"p","calendars":[]}],
		  "rules":[{"id":"r-stalled","name":"stalled","enabled":true,
		    "source":{"connection":"c-test","calendar":"/src/"},
		    "target":{"connection":"c-test","calendar":"/dst/"},
		    "fields":["title","date"],"interval":"50ms"}]}`)
		// A success an hour ago is stale: it must not count as progress this
		// process never made, and it must not make the process exit instantly
		// either. Three intervals after the start is the deadline.
		writeStatus(t, dir, `{"version":1,"run_id":"run-old","connections":{},
		  "rules":{"r-stalled":{"last_run_at":"2026-11-13T10:00:00Z",
		    "last_success_at":"2026-11-13T10:00:00Z","source_size":1,"fail_streak":0,
		    "notified":"","suppressed_runs":0,"partial":false,
		    "counters":{},"suppressed":[],"errors":[],"pending_confirm":null}}}`)

		cfg := testConfig(t, dir, 50*time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		started := time.Now()
		err := run(ctx, cfg)
		elapsed := time.Since(started)
		var selfExit *selfExitError
		if !errors.As(err, &selfExit) {
			t.Fatalf("run = %v, want a selfExitError", err)
		}
		if selfExit.RuleID != "r-stalled" {
			t.Errorf("self-exit names rule %q, want %q", selfExit.RuleID, "r-stalled")
		}
		if ctx.Err() != nil {
			t.Fatalf("the process stopped because the test's context expired, not on its own: %v", err)
		}
		if elapsed < 3*50*time.Millisecond {
			t.Errorf("exited after %s, before three intervals of the rule: an old success must not trigger an immediate exit, "+
				"the process gets three intervals of its own to make progress", elapsed)
		}
	})

	t.Run("a last success in the future is due and does not disable the exit", func(t *testing.T) {
		// A clock correction can move last_success_at into the future. Such a
		// timestamp is not progress: the rule must still be due, and the exit
		// check must not go negative and stay quiet forever.
		dir := t.TempDir()
		writeAccounts(t, dir, `{"version":1,
		  "connections":[{"id":"c-test","name":"test","url":"http://127.0.0.1:1",
		    "username":"u","password":"p","calendars":[]}],
		  "rules":[{"id":"r-future","name":"future","enabled":true,
		    "source":{"connection":"c-test","calendar":"/src/"},
		    "target":{"connection":"c-test","calendar":"/dst/"},
		    "fields":["title","date"],"interval":"50ms"}]}`)
		oldRun := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
		future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		writeStatus(t, dir, `{"version":1,"run_id":"run-old","connections":{},
		  "rules":{"r-future":{"last_run_at":"`+oldRun.Format(time.RFC3339)+`",
		    "last_success_at":"`+future+`","source_size":1,"fail_streak":0,
		    "notified":"","suppressed_runs":0,"partial":false,
		    "counters":{},"suppressed":[],"errors":[],"pending_confirm":null}}}`)

		cfg := testConfig(t, dir, 50*time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		started := time.Now()
		err := run(ctx, cfg)
		var selfExit *selfExitError
		if !errors.As(err, &selfExit) {
			t.Fatalf("run = %v, want a selfExitError: a future timestamp must not disable the exit", err)
		}
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Errorf("exited after %s: the exit check was disabled by the future timestamp", elapsed)
		}

		// The rule was due despite the timestamp in the future: it ran and its
		// last_run_at moved.
		st, err := status.Load(dir)
		if err != nil {
			t.Fatalf("load status: %v", err)
		}
		row := st.Rules["r-future"]
		if row == nil {
			t.Fatalf("status has no row for r-future")
		}
		if !row.LastRunAt.After(oldRun) {
			t.Errorf("last_run_at = %s, want a run after %s: a last success in the future must not keep the rule from being due",
				row.LastRunAt, oldRun)
		}
	})
}

// TestOnceInterruptedIsNotAFailure covers the other half of the interrupted-run
// contract in the daemon: a cancelled --once pass reports the interruption and
// does not count it as a failed rule.
func TestOnceInterruptedIsNotAFailure(t *testing.T) {
	resetFlags(t)

	fixture := newFakeCalDAV(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	writeAccounts(t, dataDir, `{"version":1,
	  "connections":[{"id":"c-fixture","name":"fixture","url":`+quote(fixture.URL)+`,
	    "username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-once","name":"once","enabled":true,
	    "source":{"connection":"c-fixture","calendar":"/src/"},
	    "target":{"connection":"c-fixture","calendar":"/dst/"},
	    "fields":["title","date"],"interval":"1m"}]}`)

	cfg := testConfig(t, dataDir, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the operator interrupted the pass before it started

	var out bytes.Buffer
	d := newDaemon(cfg, &out)
	if err := d.runOnce(ctx, false); err != nil {
		t.Fatalf("runOnce = %v, want no error: an interruption is not a failure of the command", err)
	}
	if !strings.Contains(out.String(), "interrupted") {
		t.Errorf("the summary does not report the interruption:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "0 failed") {
		t.Errorf("the interrupted run was counted as a failure:\n%s", out.String())
	}
	if puts := fixture.puts.Load(); puts != 0 {
		t.Errorf("the interrupted pass wrote %d copies, want 0", puts)
	}

	st, err := status.Load(dataDir)
	if err != nil {
		t.Fatalf("load status: %v", err)
	}
	row := st.Rules["r-once"]
	if row == nil {
		t.Fatalf("status has no row for r-once: %+v", st.Rules)
	}
	if row.FailStreak != 0 {
		t.Errorf("FailStreak = %d after an interrupted run, want 0", row.FailStreak)
	}
	if !row.Partial {
		t.Error("Partial = false, want true after an interrupted run")
	}
	if !row.LastSuccessAt.IsZero() {
		t.Errorf("LastSuccessAt = %v, want zero: an interrupted run is not a success", row.LastSuccessAt)
	}
}

// TestOnceRunsAndExits covers --once: one pass over the enabled rules against a
// CalDAV fixture, a summary on stdout, and exit code 0. No scheduler and no
// admin UI are started.
func TestOnceRunsAndExits(t *testing.T) {
	resetFlags(t)

	fixture := newFakeCalDAV(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("create data dir: %v", err)
	}
	writeAccounts(t, dataDir, `{"version":1,
	  "connections":[{"id":"c-fixture","name":"fixture","url":`+quote(fixture.URL)+`,
	    "username":"u","password":"p","calendars":[]}],
	  "rules":[{"id":"r-once","name":"once","enabled":true,
	    "source":{"connection":"c-fixture","calendar":"/src/"},
	    "target":{"connection":"c-fixture","calendar":"/dst/"},
	    "fields":["title","date"],"interval":"1m"}]}`)
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte("listen: \"127.0.0.1:0\"\ndata_dir: "+quote(dataDir)+
		"\ndefault_interval: \"1m\"\nlog_lines: 20\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var out, errOut bytes.Buffer
	code := realMain([]string{"--config", configPath, "--once"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("--once exited %d, want 0; stdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}

	// Exactly one run: the source was read once, one copy was written, one status
	// row and one state record.
	if puts := fixture.puts.Load(); puts != 1 {
		t.Errorf("the fixture received %d PUTs, want exactly 1", puts)
	}
	if gets := fixture.gets.Load(); gets != 1 {
		t.Errorf("the fixture served %d source bodies, want exactly 1", gets)
	}
	if errOut.Len() != 0 {
		t.Errorf("--once wrote to stderr:\n%s", errOut.String())
	}
	st, err := status.Load(dataDir)
	if err != nil {
		t.Fatalf("load status: %v", err)
	}
	row := st.Rules["r-once"]
	if row == nil {
		t.Fatalf("status has no row for r-once: %+v", st.Rules)
	}
	if row.LastSuccessAt.IsZero() {
		t.Errorf("the run did not record a success: %+v", row)
	}
	if row.Counters.Created != 1 {
		t.Errorf("created = %d, want 1: %+v", row.Counters.Created, row.Counters)
	}
	memory, err := state.Load(dataDir)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	ruleState := memory.Rules["r-once"]
	if ruleState == nil || len(ruleState.Objects) != 1 {
		t.Errorf("state does not remember the copy it made: %+v", memory.Rules)
	}

	// The operator gets a summary on stdout, and it names the rule.
	if !strings.Contains(out.String(), "r-once") {
		t.Errorf("the --once summary does not name the rule it ran:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "--once") {
		t.Errorf("the --once summary is missing:\n%s", out.String())
	}

	t.Run("a dry run writes nothing", func(t *testing.T) {
		var dryOut bytes.Buffer
		if code := realMain([]string{"--config", configPath, "--once", "--dry-run"}, &dryOut, &errOut); code != 0 {
			t.Fatalf("--dry-run exited %d, want 0; output:\n%s", code, dryOut.String())
		}
		if puts := fixture.puts.Load(); puts != 1 {
			t.Errorf("a dry run wrote %d more copies; it must write nothing", puts-1)
		}
		after, err := status.Load(dataDir)
		if err != nil {
			t.Fatalf("load status: %v", err)
		}
		if !after.Rules["r-once"].LastSuccessAt.Equal(row.LastSuccessAt) {
			t.Errorf("a dry run moved last_success_at: %s -> %s",
				row.LastSuccessAt, after.Rules["r-once"].LastSuccessAt)
		}
		if !strings.Contains(dryOut.String(), "dry run") {
			t.Errorf("the dry run does not say so:\n%s", dryOut.String())
		}
	})

	t.Run("--dry-run without --once is refused", func(t *testing.T) {
		var refused bytes.Buffer
		code := realMain([]string{"--config", configPath, "--dry-run"}, &refused, io.Discard)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 for a flag combination that cannot work", code)
		}
	})
}

// TestPurgeRuleRequiresID covers the argument contract for --purge-rule.
func TestPurgeRuleRequiresID(t *testing.T) {
	resetFlags(t)

	var out, errOut bytes.Buffer
	if code := realMain([]string{"--purge-rule="}, &out, &errOut); code != 2 {
		t.Fatalf("--purge-rule= exited %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "rule ID") {
		t.Errorf("the error does not ask for a rule ID:\n%s", errOut.String())
	}
}

// TestPurgeRuleRemovesOnlyRule covers --purge-rule: it edits accounts.json and
// nothing else. The other rule and the connection survive, no mirror state is
// written, and an unknown id is an operation error (exit 1) that leaves the file
// alone.
func TestPurgeRuleRemovesOnlyRule(t *testing.T) {
	resetFlags(t)

	dir := t.TempDir()
	writeAccounts(t, dir, `{"version":1,
	  "connections":[{"id":"c-fixture","name":"fixture","url":"http://127.0.0.1:1",
	    "username":"u","password":"p","calendars":[]}],
	  "rules":[
	    {"id":"r-a","name":"a","enabled":false,
	     "source":{"connection":"c-fixture","calendar":"/src-a/"},
	     "target":{"connection":"c-fixture","calendar":"/dst-a/"},
	     "fields":["title","date"],"interval":"1m"},
	    {"id":"r-b","name":"b","enabled":false,
	     "source":{"connection":"c-fixture","calendar":"/src-b/"},
	     "target":{"connection":"c-fixture","calendar":"/dst-b/"},
	     "fields":["title","date"],"interval":"1m"}]}`)
	configPath := writeMigrationConfig(t, dir)

	var out, errOut bytes.Buffer
	if code := realMain([]string{"--config", configPath, "--purge-rule", "r-a"}, &out, &errOut); code != 0 {
		t.Fatalf("--purge-rule exited %d, want 0; stdout:\n%s\nstderr:\n%s",
			code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "r-a") || !strings.Contains(out.String(), "accounts.json") {
		t.Errorf("the command does not report what it removed:\n%s", out.String())
	}

	accounts := readMigrationAccounts(t, dir)
	if len(accounts.Rules) != 1 || accounts.Rules[0].ID != "r-b" {
		t.Fatalf("accounts.json holds rules %v, want only r-b", ids(accounts.Rules))
	}
	if len(accounts.Connections) != 1 || accounts.Connections[0].ID != "c-fixture" {
		t.Errorf("the connection was removed with the rule: %+v", accounts.Connections)
	}
	for _, name := range []string{"state.json", "status.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("--purge-rule wrote %s; it must touch accounts.json only", name)
		}
	}

	t.Run("an unknown rule id is an operation error", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if code := realMain([]string{"--config", configPath, "--purge-rule", "r-missing"}, &out, &errOut); code != 1 {
			t.Fatalf("--purge-rule r-missing exited %d, want 1", code)
		}
		if !strings.Contains(errOut.String(), "r-missing") {
			t.Errorf("the error does not name the missing rule:\n%s", errOut.String())
		}
		after := readMigrationAccounts(t, dir)
		if len(after.Rules) != 1 || after.Rules[0].ID != "r-b" {
			t.Errorf("a failed --purge-rule changed accounts.json: rules %v", ids(after.Rules))
		}
	})
}

// writeMigrationConfig writes the configuration a migration command loads.
func writeMigrationConfig(t *testing.T, dataDir string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	body := "listen: \"127.0.0.1:0\"\ndata_dir: " + quote(dataDir) + "\nlog_lines: 20\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write migration config: %v", err)
	}
	return path
}

// migrationAccounts is the part of accounts.json these tests inspect.
type migrationAccounts struct {
	Connections []migrationItem `json:"connections"`
	Rules       []migrationItem `json:"rules"`
}

// migrationItem is an object that is identified only by its id here.
type migrationItem struct {
	ID string `json:"id"`
}

func readMigrationAccounts(t *testing.T, dir string) migrationAccounts {
	t.Helper()
	var accounts migrationAccounts
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, "accounts.json"))), &accounts); err != nil {
		t.Fatalf("parse accounts.json: %v", err)
	}
	return accounts
}

func ids(items []migrationItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	return out
}

// testConfig builds the configuration a loaded config.yaml would produce, so a
// test can drive run without a file.
func testConfig(t *testing.T, dataDir string, interval time.Duration) *config.Config {
	t.Helper()
	return &config.Config{
		Listen:          "127.0.0.1:0",
		DataDir:         dataDir,
		LogLines:        20,
		DefaultInterval: interval,
		Timezone:        "Europe/Moscow",
		Auth:            config.Auth{User: "admin"},
		Notify:          config.Notify{AfterFailures: 3, HeartbeatGrace: 45 * time.Minute},
	}
}

// writeAccounts writes accounts.json into dir.
func writeAccounts(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "accounts.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write accounts: %v", err)
	}
}

// writeStatus writes status.json into dir.
func writeStatus(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(body), 0o600); err != nil {
		t.Fatalf("write status: %v", err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// passwordLines counts the lines of output that carry the password.
func passwordLines(output, password string) int {
	count := 0
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, password) {
			count++
		}
	}
	return count
}

// quote renders a string as a JSON/YAML double-quoted scalar.
func quote(s string) string {
	encoded, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// testEvent is the one source object the CalDAV fixture serves.
const testEvent = "BEGIN:VCALENDAR\r\n" +
	"VERSION:2.0\r\n" +
	"PRODID:-//calmirror//test//EN\r\n" +
	"BEGIN:VEVENT\r\n" +
	"UID:source-1@example.com\r\n" +
	"DTSTAMP:20261113T090000Z\r\n" +
	"DTSTART:20261120T090000Z\r\n" +
	"DTEND:20261120T100000Z\r\n" +
	"SUMMARY:Event one\r\n" +
	"END:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// fakeCalDAV is one account holding one source collection with one event and an
// empty target collection. It is enough for --once to create exactly one copy,
// and it counts the writes so a test can tell one run from two. The migration
// tests seed extra objects, bodies and DELETEs into the target collection.
type fakeCalDAV struct {
	*httptest.Server
	puts    atomic.Int64
	gets    atomic.Int64
	deletes atomic.Int64

	mu      sync.Mutex
	objects map[string]string // href -> ETag
	bodies  map[string]string // href -> stored object body
}

func newFakeCalDAV(t *testing.T) *fakeCalDAV {
	t.Helper()
	f := &fakeCalDAV{
		objects: map[string]string{"/src/event.ics": `"source-1"`},
		bodies:  map[string]string{"/src/event.ics": testEvent},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.Close)
	return f
}

// seed adds one object to the fake server. An empty body makes the object
// appear in the listing but makes its GET fail with 404.
func (f *fakeCalDAV) seed(href, etag, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[href] = etag
	if body != "" {
		f.bodies[href] = body
	}
}

// remove drops one object from the fake server, as a user deleting an event in
// the source calendar does.
func (f *fakeCalDAV) remove(href string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, href)
	delete(f.bodies, href)
}

// has reports whether the fake server still holds href.
func (f *fakeCalDAV) has(href string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[href]
	return ok
}

// hasPrefix reports whether any object of the fake server lives under prefix.
func (f *fakeCalDAV) hasPrefix(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for href := range f.objects {
		if strings.HasPrefix(href, prefix) {
			return true
		}
	}
	return false
}

// hrefs returns the object paths the fake server holds, sorted.
func (f *fakeCalDAV) hrefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.objects))
	for href := range f.objects {
		out = append(out, href)
	}
	slices.Sort(out)
	return out
}

func (f *fakeCalDAV) handle(w http.ResponseWriter, r *http.Request) {
	if user, password, ok := r.BasicAuth(); !ok || user != "u" || password != "p" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case "PROPFIND":
		f.list(w, r.URL.Path)
	case http.MethodGet:
		f.get(w, r.URL.Path)
	case http.MethodPut:
		f.put(w, r.URL.Path)
	case http.MethodDelete:
		f.del(w, r.URL.Path)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// list answers a Depth: 1 PROPFIND with the collection and its objects.
func (f *fakeCalDAV) list(w http.ResponseWriter, path string) {
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	body.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`)
	body.WriteString(`<d:response><d:href>` + path + `</d:href><d:propstat><d:prop>`)
	body.WriteString(`<d:resourcetype><d:collection/></d:resourcetype>`)
	body.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	f.mu.Lock()
	for href, etag := range f.objects {
		if !strings.HasPrefix(href, path) {
			continue
		}
		body.WriteString(`<d:response><d:href>` + href + `</d:href><d:propstat><d:prop>`)
		body.WriteString(`<d:getetag>` + etag + `</d:getetag><d:resourcetype/>`)
		body.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
	}
	f.mu.Unlock()
	body.WriteString(`</d:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, body.String())
}

func (f *fakeCalDAV) get(w http.ResponseWriter, path string) {
	f.mu.Lock()
	body, ok := f.bodies[path]
	etag := f.objects[path]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.gets.Add(1)
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	_, _ = io.WriteString(w, body)
}

func (f *fakeCalDAV) put(w http.ResponseWriter, path string) {
	f.puts.Add(1)
	f.mu.Lock()
	f.objects[path] = `"target-1"`
	f.mu.Unlock()
	w.Header().Set("ETag", `"target-1"`)
	w.WriteHeader(http.StatusCreated)
}

func (f *fakeCalDAV) del(w http.ResponseWriter, path string) {
	f.mu.Lock()
	_, ok := f.objects[path]
	delete(f.objects, path)
	delete(f.bodies, path)
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.deletes.Add(1)
	w.WriteHeader(http.StatusNoContent)
}
