package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/status"
)

// The file name is part of what an operator and the spec talk about, so the
// tests spell it out instead of reusing the package constant: renaming the file
// is a breaking change and must fail here.
const (
	testStateFile     = "state.json"
	testCorruptPrefix = "state.corrupt."
)

func statePath(dir string) string { return filepath.Join(dir, testStateFile) }

// sampleState is the smallest state with one rule and one mirrored object; it
// exercises every field the engine relies on.
func sampleState() State {
	return State{
		Version:  1,
		RunID:    "run-20261113T080000Z",
		Complete: true,
		Rules: map[string]*RuleState{
			"r-work-to-family": {
				RuleFP: "sha256:abc123",
				Objects: map[string]*ObjectState{
					"event-1@yandex.ru": {
						SourceHref:  "/calendars/me@yandex.ru/events-1234/event-1.ics",
						SourceToken: "etag-src-1",
						TargetUID:   "cm-3f2b1c@calmirror",
						TargetHref:  "/123456789/calendars/work/cm-3f2b1c.ics",
						TargetETag:  `"etag-tgt-1"`,
						PendingETag: `"etag-pending"`,
						UpdatedAt:   time.Date(2026, 11, 13, 8, 0, 0, 0, time.UTC),
					},
				},
			},
		},
	}
}

// TestUnreadableStateIsQuarantined pins the design's recovery rule: a state
// file this build cannot parse is moved aside as state.corrupt.<timestamp>, the
// mirror continues from an empty state, and Load reports no error — a broken
// memory must never stop the mirror, because copies are rebuilt from their
// names.
func TestUnreadableStateIsQuarantined(t *testing.T) {
	cases := map[string]string{
		"truncated":     `{"run_id":"run-1","rules":`,
		"empty":         ``,
		"wrong type":    `{"run_id":42}`,
		"trailing junk": `{"run_id":"run-1"} {"run_id":"run-2"}`,
		"null rule":     `{"rules":{"r-work-to-family":null}}`,
		"null object":   `{"rules":{"r-work-to-family":{"objects":{"event-1":null}}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			corrupt := []byte(body)
			if err := os.WriteFile(statePath(dir), corrupt, 0o600); err != nil {
				t.Fatalf("write corrupt state: %v", err)
			}

			got, err := Load(dir)
			if err != nil {
				t.Fatalf("Load of a corrupt state = error %v, want nil", err)
			}
			if got.RunID != "" || got.Complete || len(got.Rules) != 0 {
				t.Errorf("Load of a corrupt state = %+v, want an empty state", got)
			}
			if got.Rules == nil {
				t.Error("Load of a corrupt state left a nil Rules map; a caller cannot record into it")
			}

			if _, err := os.Stat(statePath(dir)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("corrupt state file still exists, stat error = %v, want fs.ErrNotExist", err)
			}
			matches, err := filepath.Glob(filepath.Join(dir, testCorruptPrefix+"*"))
			if err != nil {
				t.Fatalf("glob quarantined state: %v", err)
			}
			if len(matches) != 1 {
				t.Fatalf("quarantined files = %v, want exactly one state.corrupt.*", matches)
			}
			kept, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatalf("read quarantined state: %v", err)
			}
			if !bytes.Equal(kept, corrupt) {
				t.Errorf("quarantined state = %q, want the original bytes %q", kept, corrupt)
			}
		})
	}
}

// TestInvalidVersionIsQuarantined pins the version rule for a file that names a
// version this build does not understand: an explicit version below the schema
// is damaged, not merely old, and a broken memory must be moved aside rather
// than stop the mirror. A file a newer build wrote is a different case and stays
// an error (TestNewerVersionIsRejected): it is valid data this build must not
// destroy.
func TestInvalidVersionIsQuarantined(t *testing.T) {
	for name, body := range map[string]string{
		"explicit zero": `{"version":0,"run_id":"run-zero"}`,
		"negative":      `{"version":-3,"run_id":"run-negative"}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(statePath(dir), []byte(body), 0o600); err != nil {
				t.Fatalf("write state: %v", err)
			}
			got, err := Load(dir)
			if err != nil {
				t.Fatalf("Load of an invalid version = error %v, want nil", err)
			}
			if got.RunID != "" || len(got.Rules) != 0 {
				t.Errorf("Load of an invalid version = %+v, want an empty state", got)
			}
			if _, err := os.Stat(statePath(dir)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the invalid file still exists, stat error = %v, want fs.ErrNotExist", err)
			}
			matches, err := filepath.Glob(filepath.Join(dir, testCorruptPrefix+"*"))
			if err != nil {
				t.Fatalf("glob quarantined state: %v", err)
			}
			if len(matches) != 1 {
				t.Errorf("quarantined files = %v, want exactly one", matches)
			}
		})
	}
}

// TestPhysicallyUnreadableStateIsQuarantined covers the other half of "a broken
// memory must never stop the mirror": the file cannot be read at all (here a
// directory sits in its place, which is EISDIR on every platform). It is moved
// aside like a corrupt one, and the run starts from an empty state.
func TestPhysicallyUnreadableStateIsQuarantined(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(statePath(dir), 0o700); err != nil {
		t.Fatalf("create a directory in place of state.json: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load of an unreadable state = error %v, want nil", err)
	}
	if got.RunID != "" || len(got.Rules) != 0 {
		t.Errorf("Load of an unreadable state = %+v, want an empty state", got)
	}
	if _, err := os.Stat(statePath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the unreadable state still exists, stat error = %v, want fs.ErrNotExist", err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, testCorruptPrefix+"*"))
	if err != nil {
		t.Fatalf("glob quarantined state: %v", err)
	}
	if len(matches) != 1 {
		t.Errorf("quarantined files = %v, want exactly one", matches)
	}
}

// TestQuarantineIsLogged makes the recovery visible: an operator reading the
// process log must see that the memory was moved aside, not silently lost.
func TestQuarantineIsLogged(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(previous)

	dir := t.TempDir()
	if err := os.WriteFile(statePath(dir), []byte("not json"), 0o600); err != nil {
		t.Fatalf("write corrupt state: %v", err)
	}
	if _, err := Load(dir); err != nil {
		t.Fatalf("Load of a corrupt state = error %v, want nil", err)
	}
	if !strings.Contains(logged.String(), "quarantined") {
		t.Errorf("quarantine was not logged: %q", logged.String())
	}
}

// TestStateAndStatusShareRunID checks the invariant that ties the two machine
// files together: both are written for the same run and carry its id, so an
// operator can match state.json and status.json for one run.
func TestStateAndStatusShareRunID(t *testing.T) {
	dir := t.TempDir()
	const runID = "run-20261113T080000Z"

	want := sampleState()
	want.RunID = runID
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save state: %v", err)
	}
	if err := status.Save(dir, status.Status{RunID: runID}); err != nil {
		t.Fatalf("Save status: %v", err)
	}

	gotState, err := Load(dir)
	if err != nil {
		t.Fatalf("Load state: %v", err)
	}
	gotStatus, err := status.Load(dir)
	if err != nil {
		t.Fatalf("Load status: %v", err)
	}
	if gotState.RunID != runID {
		t.Errorf("state RunID = %q, want %q", gotState.RunID, runID)
	}
	if gotStatus.RunID != runID {
		t.Errorf("status RunID = %q, want %q", gotStatus.RunID, runID)
	}
	if gotState.RunID != gotStatus.RunID {
		t.Errorf("state and status disagree on the run: %q != %q", gotState.RunID, gotStatus.RunID)
	}
}

// TestStateRoundTrip checks that every field the engine decides from survives a
// save and a load: the etags drive conditional writes, and the uids rebuild
// copies.
func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := sampleState()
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
	if got.Complete != want.Complete {
		t.Errorf("Complete = %t, want %t", got.Complete, want.Complete)
	}
	rule, ok := got.Rules["r-work-to-family"]
	if !ok {
		t.Fatalf("Rules has no r-work-to-family: %v", slices.Sorted(maps.Keys(got.Rules)))
	}
	if rule.RuleFP != "sha256:abc123" {
		t.Errorf("RuleFP = %q, want %q", rule.RuleFP, "sha256:abc123")
	}
	obj, ok := rule.Objects["event-1@yandex.ru"]
	if !ok {
		t.Fatalf("Objects has no event-1@yandex.ru: %v", slices.Sorted(maps.Keys(rule.Objects)))
	}
	wantObj := *want.Rules["r-work-to-family"].Objects["event-1@yandex.ru"]
	if !obj.UpdatedAt.Equal(wantObj.UpdatedAt) {
		t.Errorf("UpdatedAt = %s, want %s", obj.UpdatedAt, wantObj.UpdatedAt)
	}
	obj.UpdatedAt, wantObj.UpdatedAt = time.Time{}, time.Time{}
	if *obj != wantObj {
		t.Errorf("ObjectState = %+v, want %+v", *obj, wantObj)
	}
}

// TestMissingStateIsEmpty pins that a fresh data directory is not an error and
// that Load does not create the file: only a save writes state.
func TestMissingStateIsEmpty(t *testing.T) {
	dir := t.TempDir()
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load of a missing state = error %v, want nil", err)
	}
	if got.RunID != "" || got.Complete || len(got.Rules) != 0 {
		t.Errorf("Load of a missing state = %+v, want an empty state", got)
	}
	if got.Version != 1 {
		t.Errorf("Load of a missing state: Version = %d, want 1", got.Version)
	}
	if got.Rules == nil {
		t.Error("Load of a missing state left a nil Rules map")
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatalf("read data directory: %v", err)
	} else if len(entries) != 0 {
		t.Errorf("Load created files: %v", entries)
	}
}

// TestStateJSONKeys pins the schema from the design. The keys are spelled out
// here so that a rename in the structs is a test failure, not a silent change
// to the on-disk format.
func TestStateJSONKeys(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, sampleState()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(statePath(dir))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}

	top := rawObject(t, data)
	requireKeys(t, "state", top, "version", "run_id", "complete", "rules")
	if string(top["version"]) != "1" {
		t.Errorf(`state "version" = %s, want 1`, top["version"])
	}

	rules := rawObject(t, top["rules"])
	rule := rawObject(t, rules["r-work-to-family"])
	requireKeys(t, "rule", rule, "rule_fp", "objects")

	objects := rawObject(t, rule["objects"])
	object := rawObject(t, objects["event-1@yandex.ru"])
	requireKeys(t, "object", object,
		"source_href", "source_token", "target_uid",
		"target_href", "target_etag", "pending_etag", "updated_at", "body_read_at")
}

// TestSaveWritesEmptyMapsNotNil keeps the schema stable for a run that has not
// recorded anything yet: an empty map is an object, not JSON null, so jq and the
// admin UI never have to special-case it.
func TestSaveWritesEmptyMapsNotNil(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, State{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(statePath(dir))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	top := rawObject(t, data)
	if string(top["rules"]) != "{}" {
		t.Errorf(`state "rules" = %s, want {}`, top["rules"])
	}

	if err := Save(dir, State{Rules: map[string]*RuleState{"r-empty": {}}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err = os.ReadFile(statePath(dir))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	rule := rawObject(t, rawObject(t, rawObject(t, data)["rules"])["r-empty"])
	if string(rule["objects"]) != "{}" {
		t.Errorf(`rule "objects" = %s, want {}`, rule["objects"])
	}
}

// TestStateIsWrittenAtomicallyAndPrivately checks the design's write contract:
// the file is 0600 even when it replaces a looser one, no temp file survives,
// and the directory holds only state.json.
func TestStateIsWrittenAtomicallyAndPrivately(t *testing.T) {
	dir := t.TempDir()
	// A pre-existing file is deliberately world-readable: the save must narrow it.
	if err := os.WriteFile(statePath(dir), []byte("{}"), 0o644); err != nil {
		t.Fatalf("write old state: %v", err)
	}

	if err := Save(dir, sampleState()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	info, err := os.Stat(statePath(dir))
	if err != nil {
		t.Fatalf("stat state: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("state mode = %04o, want 0600", got)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read data directory: %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if want := []string{testStateFile}; !slices.Equal(names, want) {
		t.Errorf("data directory = %v, want %v (a temp file survived or the save left debris)", names, want)
	}
}

// TestQuarantineRemovesStateFile covers the admin "rebuild state" action: it
// moves the file aside whether or not it is readable, and it is a no-op when
// there is nothing to move.
func TestQuarantineRemovesStateFile(t *testing.T) {
	dir := t.TempDir()
	if err := Quarantine(dir); err != nil {
		t.Fatalf("Quarantine of a missing state = error %v, want nil", err)
	}

	if err := Save(dir, sampleState()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := Quarantine(dir); err != nil {
		t.Fatalf("Quarantine: %v", err)
	}
	if _, err := os.Stat(statePath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("state file still exists after Quarantine, stat error = %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(dir, testCorruptPrefix+"*"))
	if err != nil {
		t.Fatalf("glob quarantined state: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("quarantined files = %v, want exactly one", matches)
	}
	name := filepath.Base(matches[0])
	if want := regexp.MustCompile(`^state\.corrupt\.[0-9]{8}T[0-9]{6}Z(-[0-9]+)?$`); !want.MatchString(name) {
		t.Errorf("quarantined name = %q, want state.corrupt.<timestamp>", name)
	}
}

// TestQuarantineKeepsEveryCopy makes sure a second quarantine in the same
// second does not overwrite the first: a corrupt file is evidence and must not
// be destroyed by the next one.
func TestQuarantineKeepsEveryCopy(t *testing.T) {
	dir := t.TempDir()
	for i, body := range []string{`{"run_id":"first"}`, `{"run_id":"second"}`} {
		if err := os.WriteFile(statePath(dir), []byte(body), 0o600); err != nil {
			t.Fatalf("write state %d: %v", i, err)
		}
		if err := Quarantine(dir); err != nil {
			t.Fatalf("Quarantine %d: %v", i, err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(dir, testCorruptPrefix+"*"))
	if err != nil {
		t.Fatalf("glob quarantined state: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("quarantined files = %v, want two distinct names", matches)
	}
}

// TestVersionIsWritten pins the schema marker the design shows and that store
// already writes for accounts.json: even an empty state is written as version 1,
// not version 0.
func TestVersionIsWritten(t *testing.T) {
	dir := t.TempDir()
	if err := Save(dir, State{}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(statePath(dir))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if got := string(rawObject(t, data)["version"]); got != "1" {
		t.Errorf("written version = %s, want 1", got)
	}
}

// TestNewerVersionIsRejected checks that an older build refuses a file a newer
// one wrote instead of overwriting it, and that the file is left in place: it is
// not damaged, so it must not be quarantined.
func TestNewerVersionIsRejected(t *testing.T) {
	dir := t.TempDir()
	body := []byte(`{"version":2,"run_id":"from-the-future"}`)
	if err := os.WriteFile(statePath(dir), body, 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}

	if _, err := Load(dir); err == nil {
		t.Fatal("Load of version 2 = nil error, want an error")
	}
	kept, err := os.ReadFile(statePath(dir))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if !bytes.Equal(kept, body) {
		t.Errorf("state file = %q, want it left untouched (%q)", kept, body)
	}
	if matches, err := filepath.Glob(filepath.Join(dir, testCorruptPrefix+"*")); err != nil {
		t.Fatalf("glob: %v", err)
	} else if len(matches) != 0 {
		t.Errorf("a newer state was quarantined to %v, want it left alone", matches)
	}
	future := sampleState()
	future.Version = 2
	if err := Save(dir, future); err == nil {
		t.Error("Save of version 2 = nil error, want an error")
	}
	if kept, err := os.ReadFile(statePath(dir)); err != nil {
		t.Fatalf("read state: %v", err)
	} else if !bytes.Equal(kept, body) {
		t.Errorf("refused save changed the file to %q, want the original %q", kept, body)
	}
}

// TestUnversionedStateReadsAsOne keeps old files readable: the version key is
// new, and a state written before it must not be quarantined.
func TestUnversionedStateReadsAsOne(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(statePath(dir), []byte(`{"run_id":"run-old"}`), 0o600); err != nil {
		t.Fatalf("write state: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Version != 1 {
		t.Errorf("Version = %d, want 1", got.Version)
	}
	if got.RunID != "run-old" {
		t.Errorf("RunID = %q, want %q", got.RunID, "run-old")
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

// requireKeys asserts that object has exactly want as its keys.
func requireKeys(t *testing.T, path string, object map[string]json.RawMessage, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(object))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s keys = %v, want exactly %v", path, got, want)
	}
}
