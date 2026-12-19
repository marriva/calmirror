// Package state owns calmirror's state.json: the engine's memory of which
// source object is mirrored by which target object, and of the etags it last
// saw on both sides.
//
// The file is what lets a run update a copy instead of creating a duplicate,
// and what keeps a conditional write conditional across runs. It is written
// atomically and privately (0600).
//
// Losing the memory is recoverable: calmirror names a copy after its source
// object, so the next run can rebuild the map from names and uids. That is why
// a file this build cannot parse is moved aside as state.corrupt.<timestamp>
// and Load returns an empty state instead of an error — a broken memory must
// never stop the mirror. The moved-aside copy is kept as evidence and for an
// operator to inspect.
//
// This package deliberately knows nothing about accounts: state.json is the
// engine's, and a bug in the accounts writer must not be able to damage it.
package state

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const (
	// stateFileName is the file this package owns, inside the data directory.
	stateFileName = "state.json"
	// corruptPrefix is prepended to the timestamp of every quarantined state;
	// the design names the copy state.corrupt.<timestamp>, not state.json....
	corruptPrefix = "state.corrupt."
	// stateVersion is the schema this build writes. A file without a version is
	// an older one and reads as version 1; a newer file is refused instead of
	// guessed at, because overwriting it would erase what a newer build knows.
	stateVersion = 1
	// filePerm keeps the memory of mirrored events to the owner, like every
	// other calmirror file.
	filePerm fs.FileMode = 0o600
	// corruptAttempts bounds the search for a free state.corrupt.<ts> name, so a
	// directory full of them cannot hang the run.
	corruptAttempts = 1000
)

// State is the whole of state.json: the format version, the run that last wrote
// it, whether that run completed, and one entry per rule.
type State struct {
	Version  int                   `json:"version"`
	RunID    string                `json:"run_id"`
	Complete bool                  `json:"complete"`
	Rules    map[string]*RuleState `json:"rules"`

	// versionPresent records whether the file named a version at all. It is not
	// part of the format: a file written before the key existed is a legacy file
	// and reads as version 1, while an explicit version below the schema is
	// damaged and is quarantined. Load clears it before returning.
	versionPresent bool
}

// RuleState is what one rule has mirrored: the fingerprint of the rule that
// produced the objects, and the objects by source uid.
type RuleState struct {
	RuleFP  string                  `json:"rule_fp"`
	Objects map[string]*ObjectState `json:"objects"`
}

// ObjectState is the pair for one source object: where it came from, where it
// was written, and the etags of both. PendingETag is the etag of a write whose
// stable etag has not been read back yet. UpdatedAt records when the record
// last changed; it is the engine's to set.
//
// BodyReadAt records when a run last read and parsed the object's source body.
// The engine uses it for the hourly control pass of §9.4.4: a server may change
// the content without moving the ETag, so an unchanged listing only postpones
// the read, it never replaces it. A zero value means the body has not been read
// since the record was written (a state from an older build, or a copy adopted
// from its name), and the next run reads it.
type ObjectState struct {
	SourceHref  string    `json:"source_href"`
	SourceToken string    `json:"source_token"`
	TargetUID   string    `json:"target_uid"`
	TargetHref  string    `json:"target_href"`
	TargetETag  string    `json:"target_etag"`
	PendingETag string    `json:"pending_etag"`
	UpdatedAt   time.Time `json:"updated_at"`
	BodyReadAt  time.Time `json:"body_read_at"`
}

// New returns the state of a data directory that has never completed a run, or
// whose memory was lost: the current schema version, no run, not complete, and
// an empty rule map ready to be written into.
func New() State {
	return State{Version: stateVersion, Rules: map[string]*RuleState{}}
}

// Load reads state.json from dir. A missing file is an empty state and not an
// error. A file that exists but cannot be parsed is quarantined: Load logs a
// warning, returns an empty state and no error, so the run continues and the
// copies are rebuilt from their names.
//
// A file written by a newer calmirror (version greater than this build's) is an
// error and is left untouched: it is valid data, and an older build must not
// overwrite what a newer one recorded. A file without a version key is a legacy
// file and reads as version 1; an explicit version below 1 is damage and is
// quarantined like an unparsable file.
//
// A state file that exists but cannot be read at all (permissions, a directory
// in its place) is treated the same way: it is the same broken memory, so it is
// quarantined and the mirror continues empty. A quarantine that itself fails is
// an error — that is a broken data directory, and hiding it would be worse.
func Load(dir string) (State, error) {
	path := filepath.Join(dir, stateFileName)
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return New(), nil
	case err != nil:
		// A file that cannot be read at all — a directory in its place, an
		// unreadable mode — is the same broken memory as an unparsable one: move
		// it aside if the directory allows it, and continue empty.
		if qerr := quarantineState(dir, path, err); qerr != nil {
			return New(), qerr
		}
		return New(), nil
	}

	st, err := parse(data)
	if err != nil {
		// The design is explicit: a state file this build cannot read must not
		// stop the mirror. Move it aside, say so in the log, and start from
		// nothing. A quarantine that cannot move the file is a broken data
		// directory, and that is reported rather than hidden.
		if qerr := quarantineState(dir, path, err); qerr != nil {
			return New(), qerr
		}
		return New(), nil
	}
	if st.Version > stateVersion {
		// A file a newer build wrote is valid data this build must not destroy:
		// it is refused, never quarantined.
		return New(), fmt.Errorf("state %s: version %d is newer than this build supports (%d): upgrade calmirror",
			path, st.Version, stateVersion)
	}
	if st.versionPresent && st.Version < 1 {
		// An explicit version below the schema is damage, not age: a legacy file
		// simply has no version key. Quarantining it keeps the evidence and lets
		// the mirror rebuild its memory from the copies' names.
		cause := fmt.Errorf("invalid version %d", st.Version)
		if qerr := quarantineState(dir, path, cause); qerr != nil {
			return New(), qerr
		}
		return New(), nil
	}
	st.Version = stateVersion
	st.versionPresent = false
	return sanitize(st), nil
}

// quarantineState moves an unusable state file aside and warns about it. The
// warning is the operator's only sign that the mirror lost its memory and will
// rebuild the map from copy names; keeping it here means every caller of Load —
// a run, a rebuild, the admin screen — reports the same thing the same way.
func quarantineState(dir, path string, cause error) error {
	if err := Quarantine(dir); err != nil {
		return fmt.Errorf("state %s is unusable (%v) and could not be quarantined: %w", path, cause, err)
	}
	slog.Warn("calmirror: state.json quarantined; the mirror starts from an empty memory and rebuilds the copies by name",
		"path", path, "reason", cause)
	return nil
}

// Save writes st to state.json in dir atomically: a temp file in the same
// directory, chmod 0600, fsync, rename, fsync of the directory. A reader never
// sees a half-written state, and a crash does not lose the previous one.
func Save(dir string, st State) error {
	path := filepath.Join(dir, stateFileName)
	if err := checkVersion(path, st.Version); err != nil {
		return err
	}
	st.Version = normalizeVersion(st.Version)
	body, err := marshal(sanitize(st))
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	if err := writeFileAtomic(path, body, filePerm); err != nil {
		return fmt.Errorf("write state %s: %w", path, err)
	}
	return nil
}

// checkVersion accepts the current schema and older files, and refuses a file
// this build cannot understand. A missing version is version 1.
func checkVersion(path string, version int) error {
	switch {
	case version == 0, version == stateVersion:
		return nil
	case version < 0:
		return fmt.Errorf("state %s: invalid version %d", path, version)
	default:
		return fmt.Errorf("state %s: version %d is newer than this build supports (%d): upgrade calmirror",
			path, version, stateVersion)
	}
}

// normalizeVersion turns the version of an older file into the one this build
// writes.
func normalizeVersion(version int) int {
	if version == 0 {
		return stateVersion
	}
	return version
}

// Quarantine moves state.json aside as state.corrupt.<timestamp>, keeping its
// contents unchanged, so the next run starts from an empty state. It is also
// the admin "rebuild state" action. A missing file is not an error.
func Quarantine(dir string) error {
	path := filepath.Join(dir, stateFileName)
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect state %s: %w", path, err)
	}

	dest, err := freeCorruptPath(dir)
	if err != nil {
		return err
	}
	if err := os.Rename(path, dest); err != nil {
		return fmt.Errorf("quarantine state %s as %s: %w", path, dest, err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("sync data directory %s: %w", dir, err)
	}
	return nil
}

// parse turns the file's bytes into a State. Anything that is not a state this
// build understands — malformed JSON, a null rule, a null object — is an error,
// because a half-understood memory is worse than an empty one.
func parse(data []byte) (State, error) {
	// The version key's presence is part of what the file says: an absent key is
	// a legacy file, an explicit value below 1 is damage. Decoding the object
	// twice is cheap and keeps that distinction without a second type.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return State{}, err
	}
	if top == nil {
		return State{}, errors.New("not a JSON object")
	}
	var st State
	// json.Unmarshal, not a Decoder: trailing bytes after the object mean the
	// file is damaged, and a damaged memory must be quarantined, not read.
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, err
	}
	_, st.versionPresent = top["version"]
	for id, rule := range st.Rules {
		if rule == nil {
			return State{}, fmt.Errorf("rule %q is null", id)
		}
		for uid, object := range rule.Objects {
			if object == nil {
				return State{}, fmt.Errorf("rule %q object %q is null", id, uid)
			}
		}
	}
	return st, nil
}

// sanitize returns st with no nil maps, so that both the file and the value a
// caller gets back are safe to write into. Nil object entries carry no memory,
// so they are dropped; nil rule entries become empty rules rather than
// disappearing, which would silently forget that the rule exists.
func sanitize(st State) State {
	out := State{
		Version:  st.Version,
		RunID:    st.RunID,
		Complete: st.Complete,
		Rules:    make(map[string]*RuleState, len(st.Rules)),
	}
	for id, rule := range st.Rules {
		clean := &RuleState{Objects: map[string]*ObjectState{}}
		if rule != nil {
			clean.RuleFP = rule.RuleFP
			for uid, object := range rule.Objects {
				if object != nil {
					clean.Objects[uid] = object
				}
			}
		}
		out.Rules[id] = clean
	}
	return out
}

// marshal encodes st as the two-space-indented JSON the design shows for its
// machine files, with a trailing newline for line-oriented tools.
func marshal(st State) ([]byte, error) {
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

// freeCorruptPath returns a state.corrupt.<timestamp> path that does not exist
// yet. A second quarantine in the same second gets a suffix instead of
// overwriting the first copy, which is evidence.
func freeCorruptPath(dir string) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for i := range corruptAttempts {
		name := corruptPrefix + stamp
		if i > 0 {
			name = fmt.Sprintf("%s%s-%d", corruptPrefix, stamp, i)
		}
		path := filepath.Join(dir, name)
		_, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return path, nil
		case err != nil:
			return "", fmt.Errorf("inspect quarantine target %s: %w", path, err)
		}
	}
	return "", fmt.Errorf("no free %s%s* name in %s after %d attempts", corruptPrefix, stamp, dir, corruptAttempts)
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
