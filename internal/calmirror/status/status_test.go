package status

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// The file name is part of what an operator and the spec talk about, so the
// tests spell it out instead of reusing the package constant.
const testStatusFile = "status.json"

func statusPath(dir string) string { return filepath.Join(dir, testStatusFile) }

// sampleStatus is a full status: a discovered origin, one rule with counters,
// a suppression and an error entry.
func sampleStatus() Status {
	return Status{
		Version: 1,
		RunID:   "run-20261113T080000Z",
		Connections: map[string]ConnectionStatus{
			"c-icloud": {
				Origin:       "https://p42-caldav.icloud.com",
				DiscoveredAt: time.Date(2026, 11, 13, 8, 0, 0, 0, time.UTC),
			},
		},
		Rules: map[string]*RuleStatus{
			"r-work-to-family": {
				LastRunAt:      time.Date(2026, 11, 13, 8, 0, 0, 0, time.UTC),
				LastSuccessAt:  time.Date(2026, 11, 13, 7, 50, 0, 0, time.UTC),
				SourceSize:     42,
				FailStreak:     1,
				Notified:       "ok",
				SuppressedRuns: 2,
				Partial:        true,
				Counters: Counters{
					Created:  1,
					Updated:  2,
					Repaired: 3,
					Restored: 4,
					Adopted:  5,
					Deleted:  6,
					Skipped:  7,
				},
				Suppressed: []Suppression{{Reason: "shrink", Count: 12}},
				Errors: []Entry{{
					At:     time.Date(2026, 11, 13, 8, 0, 0, 0, time.UTC),
					UID:    "event-1@yandex.ru",
					Href:   "/123456789/calendars/work/cm-3f2b1c.ics",
					Action: "put",
					Code:   403,
					Text:   "precondition failed",
				}},
			},
		},
	}
}

// TestMissingStatusIsEmpty pins that the first run sees an empty status at the
// current schema version instead of an error, and that Load creates nothing.
func TestMissingStatusIsEmpty(t *testing.T) {
	dir := t.TempDir()
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load of a missing status = error %v, want nil", err)
	}
	if got.RunID != "" || len(got.Connections) != 0 || len(got.Rules) != 0 {
		t.Errorf("Load of a missing status = %+v, want an empty Status", got)
	}
	if got.Version != 1 {
		t.Errorf("Load of a missing status: Version = %d, want 1", got.Version)
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatalf("read data directory: %v", err)
	} else if len(entries) != 0 {
		t.Errorf("Load created files: %v", entries)
	}
}

// TestLoadInitializesMaps checks that a status file which omits the maps comes
// back usable: a caller records new results into the value it loaded.
func TestLoadInitializesMaps(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(statusPath(dir), []byte(`{"run_id":"run-1"}`), 0o600); err != nil {
		t.Fatalf("write status: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.RunID != "run-1" {
		t.Errorf("RunID = %q, want %q", got.RunID, "run-1")
	}
	if got.Version != 1 {
		t.Errorf("Version = %d, want 1 for a file without the key", got.Version)
	}
	if got.Connections == nil {
		t.Error("Connections = nil, want an empty map")
	}
	if got.Rules == nil {
		t.Error("Rules = nil, want an empty map")
	}
}

// TestUnparseableStatusIsAnError checks the deliberate difference from state: a
// broken status.json is reported to the caller, which writes a fresh one. The
// file is left alone so an operator can still look at it.
func TestUnparseableStatusIsAnError(t *testing.T) {
	cases := map[string]string{
		"truncated":     `{"run_id":"run-1","rules":`,
		"empty":         ``,
		"wrong type":    `{"run_id":42}`,
		"trailing junk": `{"run_id":"run-1"} {"run_id":"run-2"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			corrupt := []byte(body)
			if err := os.WriteFile(statusPath(dir), corrupt, 0o600); err != nil {
				t.Fatalf("write corrupt status: %v", err)
			}

			got, err := Load(dir)
			if err == nil {
				t.Fatal("Load of an unparseable status = nil error, want an error")
			}
			if got.RunID != "" || len(got.Connections) != 0 || len(got.Rules) != 0 {
				t.Errorf("Load of an unparseable status = %+v, want a zero Status", got)
			}
			matches, err := filepath.Glob(statusPath(dir) + ".corrupt.*")
			if err != nil {
				t.Fatalf("glob: %v", err)
			}
			if len(matches) != 0 {
				t.Errorf("status was quarantined to %v, want it left in place", matches)
			}
			kept, err := os.ReadFile(statusPath(dir))
			if err != nil {
				t.Fatalf("read status: %v", err)
			}
			if !bytes.Equal(kept, corrupt) {
				t.Errorf("status file = %q, want the original bytes %q", kept, corrupt)
			}
		})
	}
}

// TestStatusRoundTrip checks that a run's results survive a save and a load:
// the next run reads them for counters, fail streaks and notifications.
func TestStatusRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := sampleStatus()
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Version != 1 {
		t.Errorf("Version = %d, want 1", got.Version)
	}
	if got.RunID != want.RunID {
		t.Errorf("RunID = %q, want %q", got.RunID, want.RunID)
	}
	conn, ok := got.Connections["c-icloud"]
	if !ok {
		t.Fatalf("Connections has no c-icloud: %v", slices.Sorted(maps.Keys(got.Connections)))
	}
	if conn.Origin != "https://p42-caldav.icloud.com" {
		t.Errorf("Origin = %q, want %q", conn.Origin, "https://p42-caldav.icloud.com")
	}
	if !conn.DiscoveredAt.Equal(time.Date(2026, 11, 13, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("DiscoveredAt = %s, want 2026-11-13T08:00:00Z", conn.DiscoveredAt)
	}

	rule, ok := got.Rules["r-work-to-family"]
	if !ok {
		t.Fatalf("Rules has no r-work-to-family: %v", slices.Sorted(maps.Keys(got.Rules)))
	}
	wantRule := want.Rules["r-work-to-family"]
	if !rule.LastRunAt.Equal(wantRule.LastRunAt) {
		t.Errorf("LastRunAt = %s, want %s", rule.LastRunAt, wantRule.LastRunAt)
	}
	if !rule.LastSuccessAt.Equal(wantRule.LastSuccessAt) {
		t.Errorf("LastSuccessAt = %s, want %s", rule.LastSuccessAt, wantRule.LastSuccessAt)
	}
	if rule.SourceSize != wantRule.SourceSize {
		t.Errorf("SourceSize = %d, want %d", rule.SourceSize, wantRule.SourceSize)
	}
	if rule.FailStreak != wantRule.FailStreak {
		t.Errorf("FailStreak = %d, want %d", rule.FailStreak, wantRule.FailStreak)
	}
	if rule.Notified != wantRule.Notified {
		t.Errorf("Notified = %q, want %q", rule.Notified, wantRule.Notified)
	}
	if rule.SuppressedRuns != wantRule.SuppressedRuns {
		t.Errorf("SuppressedRuns = %d, want %d", rule.SuppressedRuns, wantRule.SuppressedRuns)
	}
	if rule.Partial != wantRule.Partial {
		t.Errorf("Partial = %t, want %t", rule.Partial, wantRule.Partial)
	}
	if rule.Counters != wantRule.Counters {
		t.Errorf("Counters = %+v, want %+v", rule.Counters, wantRule.Counters)
	}
	if !slices.Equal(rule.Suppressed, wantRule.Suppressed) {
		t.Errorf("Suppressed = %+v, want %+v", rule.Suppressed, wantRule.Suppressed)
	}
	if len(rule.Errors) != 1 {
		t.Fatalf("Errors = %+v, want one entry", rule.Errors)
	}
	gotErr, wantErr := rule.Errors[0], wantRule.Errors[0]
	if !gotErr.At.Equal(wantErr.At) || gotErr.UID != wantErr.UID || gotErr.Href != wantErr.Href ||
		gotErr.Action != wantErr.Action || gotErr.Code != wantErr.Code || gotErr.Text != wantErr.Text {
		t.Errorf("Error entry = %+v, want %+v", gotErr, wantErr)
	}
}

// TestCountersHaveRestoredAndAdopted guards the two counters the design added
// on top of the obvious create/update/delete: restored is a copy that
// disappeared from the target, adopted is a copy found there without state.
func TestCountersHaveRestoredAndAdopted(t *testing.T) {
	dir := t.TempDir()
	want := sampleStatus()
	saveErr := Save(dir, want)
	if saveErr != nil {
		t.Fatalf("Save: %v", saveErr)
	}

	data, err := os.ReadFile(statusPath(dir))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	counters := rawObject(t, rawObject(t, rawObject(t, data)["rules"])["r-work-to-family"])["counters"]
	var got map[string]int
	if err := json.Unmarshal(counters, &got); err != nil {
		t.Fatalf("decode counters %s: %v", counters, err)
	}
	if got["restored"] != 4 {
		t.Errorf("counters.restored = %d, want 4", got["restored"])
	}
	if got["adopted"] != 5 {
		t.Errorf("counters.adopted = %d, want 5", got["adopted"])
	}

	back, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	gotCounters := back.Rules["r-work-to-family"].Counters
	if gotCounters.Restored != 4 || gotCounters.Adopted != 5 {
		t.Errorf("loaded Restored, Adopted = %d, %d, want 4, 5", gotCounters.Restored, gotCounters.Adopted)
	}
}

// TestStatusJSONKeys pins the schema from the design, key by key, so that a
// rename in the structs is a test failure instead of a silent format change.
func TestStatusJSONKeys(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, sampleStatus()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(statusPath(dir))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}

	top := rawObject(t, data)
	requireKeys(t, "status", top, "version", "run_id", "connections", "rules")
	if string(top["version"]) != "1" {
		t.Errorf(`status "version" = %s, want 1`, top["version"])
	}

	conn := rawObject(t, rawObject(t, top["connections"])["c-icloud"])
	requireKeys(t, "connection", conn, "origin", "discovered_at")

	rule := rawObject(t, rawObject(t, top["rules"])["r-work-to-family"])
	requireKeys(t, "rule", rule,
		"last_run_at", "last_success_at", "source_size", "fail_streak", "notified",
		"suppressed_runs", "partial", "counters", "suppressed", "errors", "pending_confirm")

	requireKeys(t, "counters", rawObject(t, rule["counters"]),
		"created", "updated", "repaired", "restored", "adopted", "deleted", "skipped")

	suppressed := rawArray(t, rule["suppressed"])
	if len(suppressed) != 1 {
		t.Fatalf("suppressed = %s, want one entry", rule["suppressed"])
	}
	requireKeys(t, "suppression", rawObject(t, suppressed[0]), "reason", "count")

	errs := rawArray(t, rule["errors"])
	if len(errs) != 1 {
		t.Fatalf("errors = %s, want one entry", rule["errors"])
	}
	requireKeys(t, "error", rawObject(t, errs[0]), "at", "uid", "href", "action", "code", "text")
}

// TestSaveWritesEmptyMapsNotNil keeps the schema stable on a fresh status: the
// maps are objects, not JSON null, so jq and the admin UI never special-case it.
func TestSaveWritesEmptyMapsNotNil(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, Status{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(statusPath(dir))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	top := rawObject(t, data)
	if string(top["connections"]) != "{}" {
		t.Errorf(`status "connections" = %s, want {}`, top["connections"])
	}
	if string(top["rules"]) != "{}" {
		t.Errorf(`status "rules" = %s, want {}`, top["rules"])
	}

	if err := Save(dir, Status{Rules: map[string]*RuleStatus{"r-empty": {}}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err = os.ReadFile(statusPath(dir))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	rule := rawObject(t, rawObject(t, rawObject(t, data)["rules"])["r-empty"])
	if string(rule["suppressed"]) != "[]" {
		t.Errorf(`rule "suppressed" = %s, want []`, rule["suppressed"])
	}
	if string(rule["errors"]) != "[]" {
		t.Errorf(`rule "errors" = %s, want []`, rule["errors"])
	}
}

// TestStatusIsWrittenAtomicallyAndPrivately checks the design's write contract:
// 0600 even over a looser file, no surviving temp file, and nothing else in the
// directory.
func TestStatusIsWrittenAtomicallyAndPrivately(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(statusPath(dir), []byte("{}"), 0o644); err != nil {
		t.Fatalf("write old status: %v", err)
	}

	if err := Save(dir, sampleStatus()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(statusPath(dir))
	if err != nil {
		t.Fatalf("stat status: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("status mode = %04o, want 0600", got)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read data directory: %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{testStatusFile}; !slices.Equal(names, want) {
		t.Errorf("data directory = %v, want %v (a temp file survived or the save left debris)", names, want)
	}
}

// TestVersionIsWritten pins the schema marker the design shows and that store
// already writes for accounts.json: even an empty status is written as version
// 1, not version 0.
func TestVersionIsWritten(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, Status{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(statusPath(dir))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if got := string(rawObject(t, data)["version"]); got != "1" {
		t.Errorf("written version = %s, want 1", got)
	}
}

// TestNewerVersionIsRejected checks that an older build refuses a file a newer
// one wrote instead of overwriting it, and that the file is left in place.
func TestNewerVersionIsRejected(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`{"version":2,"run_id":"from-the-future"}`)
	if err := os.WriteFile(statusPath(dir), body, 0o600); err != nil {
		t.Fatalf("write status: %v", err)
	}

	if _, err := Load(dir); err == nil {
		t.Fatal("Load of version 2 = nil error, want an error")
	}
	kept, err := os.ReadFile(statusPath(dir))
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !bytes.Equal(kept, body) {
		t.Errorf("status file = %q, want it left untouched (%q)", kept, body)
	}
	future := sampleStatus()
	future.Version = 2
	if err := Save(dir, future); err == nil {
		t.Error("Save of version 2 = nil error, want an error")
	}
	if kept, err := os.ReadFile(statusPath(dir)); err != nil {
		t.Fatalf("read status: %v", err)
	} else if !bytes.Equal(kept, body) {
		t.Errorf("refused save changed the file to %q, want the original %q", kept, body)
	}
}

// rawObject decodes data as a JSON object, failing the test on anything else.
func rawObject(t *testing.T, data []byte) map[string]json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatalf("decode JSON object %s: %v", data, err)
	}
	if object == nil {
		t.Fatalf("decode JSON object %s: got null, want an object", data)
	}
	return object
}

// rawArray decodes data as a JSON array, failing the test on anything else.
func rawArray(t *testing.T, data []byte) []json.RawMessage {
	t.Helper()
	var array []json.RawMessage
	if err := json.Unmarshal(data, &array); err != nil {
		t.Fatalf("decode JSON array %s: %v", data, err)
	}
	return array
}

// requireKeys asserts that object has exactly want as its keys.
func requireKeys(t *testing.T, path string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(object))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s keys = %v, want exactly %v", path, got, want)
	}
}
