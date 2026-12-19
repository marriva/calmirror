// Package status owns calmirror's status.json: the runtime facts and the
// results of the last run — discovered origins, last success times, fail
// streaks, counters, suppressions and errors.
//
// It is separate from state.json because state is written only when something
// changes, while status is written on every run: last_success_at and
// source_size change even when not a single object did. Both files carry the
// same run_id, so an operator can match them.
//
// status.json is disposable: a file this build cannot parse is reported to the
// caller, which simply writes a fresh one. Unlike state it is not quarantined,
// because no copy can be rebuilt from it and an operator rarely needs it.
//
// This package deliberately knows nothing about accounts or the engine.
package status

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const (
	// statusFileName is the file this package owns, inside the data directory.
	statusFileName = "status.json"
	// statusVersion is the schema this build writes. A file without a version
	// is an older one and reads as version 1; a newer file is refused instead of
	// guessed at, so an older build cannot overwrite what a newer one reported.
	statusVersion = 1
	// filePerm keeps run results to the owner, like every other calmirror file.
	filePerm fs.FileMode = 0o600
)

// Status is the whole of status.json: the format version, the run that wrote
// it, the origins discovered for the connections, and the result per rule.
type Status struct {
	Version     int                         `json:"version"`
	RunID       string                      `json:"run_id"`
	Connections map[string]ConnectionStatus `json:"connections"`
	Rules       map[string]*RuleStatus      `json:"rules"`
}

// ConnectionStatus is what discovery learned about one connection. The origin
// is a runtime fact, so it lives here rather than in the file a human edits.
type ConnectionStatus struct {
	Origin       string    `json:"origin"`
	DiscoveredAt time.Time `json:"discovered_at"`
}

// RuleStatus is the last run of one rule and the result it produced.
type RuleStatus struct {
	LastRunAt      time.Time `json:"last_run_at"`
	LastSuccessAt  time.Time `json:"last_success_at"`
	SourceSize     int       `json:"source_size"`
	FailStreak     int       `json:"fail_streak"`
	Notified       string    `json:"notified"`
	SuppressedRuns int       `json:"suppressed_runs"`
	Partial        bool      `json:"partial"`

	Counters   Counters      `json:"counters"`
	Suppressed []Suppression `json:"suppressed"`
	Errors     []Entry       `json:"errors"`

	// PendingConfirm is an operator's one-shot approval of one deletion list,
	// waiting for the next run to either apply it or spend it. nil when no
	// confirmation is waiting.
	PendingConfirm *PendingConfirm `json:"pending_confirm"`
}

// PendingConfirm is an approval of one deletion list. It names the run the
// operator looked at (RunID) and carries the hash of exactly the list they were
// shown (Hash): the run applies it only when its own recomputed list hashes to
// the same value, and clears it either way, so an approval is never reused.
type PendingConfirm struct {
	RunID string `json:"run_id"`
	Hash  string `json:"hash"`
}

// Counters is what a run did to the target. Restored counts a copy that had
// disappeared from the target and was recreated; adopted counts a copy found
// there without state, which was taken over instead of duplicated.
type Counters struct {
	Created  int `json:"created"`
	Updated  int `json:"updated"`
	Repaired int `json:"repaired"`
	Restored int `json:"restored"`
	Adopted  int `json:"adopted"`
	Deleted  int `json:"deleted"`
	Skipped  int `json:"skipped"`
}

// Suppression is one safety guard that held a run back, and how many objects it
// held back.
type Suppression struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// Entry is one error of a run, kept so the admin page can show what failed
// without the log.
type Entry struct {
	At     time.Time `json:"at"`
	UID    string    `json:"uid"`
	Href   string    `json:"href"`
	Action string    `json:"action"`
	Code   int       `json:"code"`
	Text   string    `json:"text"`
}

// Load reads status.json from dir. A missing file is an empty status of the
// current schema version and not an error: the first run has nothing to report
// yet. A file that cannot be read or parsed returns the zero Status and an
// error — the caller reports the run as failed and writes a fresh status, so a
// broken file cannot poison every later run. A file written by a newer calmirror
// is also an error and is left untouched.
//
// A status that was read comes back with its maps in place. The Status returned
// for a missing file has nil maps, so a caller that records results into the
// value it loaded must initialize them.
func Load(dir string) (Status, error) {
	path := filepath.Join(dir, statusFileName)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// The first run has no status yet; it still starts at the current schema
		// version, so the file it writes is recognisable.
		return Status{Version: statusVersion}, nil
	case err != nil:
		return Status{}, fmt.Errorf("read status %s: %w", path, err)
	}

	var st Status
	if err := json.Unmarshal(data, &st); err != nil {
		return Status{}, fmt.Errorf("parse status %s: %w", path, err)
	}
	if err := checkVersion(path, st.Version); err != nil {
		return Status{}, err
	}
	st.Version = normalizeVersion(st.Version)
	// A file written by an older build, or edited by hand, may omit the maps.
	// Return them initialized so a caller can record into the value it loaded.
	return sanitize(st), nil
}

// Save writes st to status.json in dir atomically: a temp file in the same
// directory, chmod 0600, fsync, rename, fsync of the directory. A reader never
// sees a half-written status, and a crash does not leave one.
func Save(dir string, st Status) error {
	path := filepath.Join(dir, statusFileName)
	if err := checkVersion(path, st.Version); err != nil {
		return err
	}
	st.Version = normalizeVersion(st.Version)
	body, err := marshal(sanitize(st))
	if err != nil {
		return fmt.Errorf("encode status: %w", err)
	}
	if err := writeFileAtomic(path, body, filePerm); err != nil {
		return fmt.Errorf("write status %s: %w", path, err)
	}
	return nil
}

// checkVersion accepts the current schema and older files, and refuses a file
// this build cannot understand. A missing version is version 1.
func checkVersion(path string, version int) error {
	switch {
	case version == 0, version == statusVersion:
		return nil
	case version < 0:
		return fmt.Errorf("status %s: invalid version %d", path, version)
	default:
		return fmt.Errorf("status %s: version %d is newer than this build supports (%d): upgrade calmirror",
			path, version, statusVersion)
	}
}

// normalizeVersion turns the version of an older file into the one this build
// writes.
func normalizeVersion(version int) int {
	if version == 0 {
		return statusVersion
	}
	return version
}

// sanitize returns st with no nil maps or slices, so that the file always has
// objects and arrays where the schema says it does — jq and the admin UI never
// have to special-case null.
func sanitize(st Status) Status {
	out := Status{
		Version:     st.Version,
		RunID:       st.RunID,
		Connections: make(map[string]ConnectionStatus, len(st.Connections)),
		Rules:       make(map[string]*RuleStatus, len(st.Rules)),
	}
	for id, conn := range st.Connections {
		out.Connections[id] = conn
	}
	for id, rule := range st.Rules {
		clean := &RuleStatus{}
		if rule != nil {
			copied := *rule
			clean = &copied
		}
		if clean.Suppressed == nil {
			clean.Suppressed = []Suppression{}
		}
		if clean.Errors == nil {
			clean.Errors = []Entry{}
		}
		out.Rules[id] = clean
	}
	return out
}

// marshal encodes st as the two-space-indented JSON the design shows for its
// machine files, with a trailing newline for line-oriented tools.
func marshal(st Status) ([]byte, error) {
	compact, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return nil, err
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), nil
}

// writeFileAtomic writes data to path in one rename so a reader never sees a
// half-written file, and fsyncs both the file and its directory so a crash
// does not lose the result. The temp file lives in the target directory, so the
// rename cannot cross filesystems; perm is set before the rename, so the file
// is never briefly readable by anyone else.
func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir fsyncs a directory so a rename in it survives a crash.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
