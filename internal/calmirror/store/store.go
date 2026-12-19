// Package store owns calmirror's accounts.json: the CalDAV connections and the
// rules that mirror one calendar onto another, plus the directory lock that
// keeps a single writer.
//
// It deliberately owns nothing else. state.json and status.json belong to the
// engine and to the run reporter, so a bug in the accounts writer cannot damage
// the mirror's memory of what it has already copied.
//
// accounts.json is the file a human edits, so the writer is conservative:
//
//   - a save is atomic — temp file in the same directory, chmod 0600, fsync,
//     rename, fsync of the directory — and keeps exactly one previous version
//     as accounts.json.bak;
//   - JSON keys this build does not know are carried through a load/save cycle
//     instead of being dropped, so an older build does not erase a newer one's
//     settings;
//   - Accounts carries the revision of the file it was loaded from, and a save
//     from an outdated revision is refused with StaleRevisionError rather than
//     silently overwriting someone else's edit;
//   - rules are validated on load and on save, because a wrong rule mirrors
//     events into the wrong calendar;
//   - no error ever contains a credential.
package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
)

const (
	accountsFileName = "accounts.json"
	backupFileName   = accountsFileName + ".bak"

	// accountsVersion is the format this build writes. A newer file is refused
	// instead of guessed at; see parseAccounts.
	accountsVersion = 1

	filePerm fs.FileMode = 0o600
)

// ErrLocked reports that another calmirror process holds the directory lock.
// The daemon takes it for its whole lifetime, so a second Open sees this error.
var ErrLocked = errors.New("accounts directory is locked by another calmirror process")

// errLockBusy is what the platform lock returns when someone else holds it;
// Open turns it into ErrLocked so callers do not have to import syscall.
var errLockBusy = errors.New("directory lock is held")

// StaleRevisionError reports that accounts.json changed on disk after the
// Accounts were loaded. SaveAccounts refuses to overwrite a newer file; it
// reloads the file instead, so the caller can load again and reapply its change.
type StaleRevisionError struct {
	// Path is the accounts file that changed.
	Path string
}

func (e *StaleRevisionError) Error() string {
	return fmt.Sprintf("accounts %s changed on disk since it was loaded: reload before saving", e.Path)
}

// Accounts is the whole of accounts.json.
type Accounts struct {
	Connections []Connection
	Rules       []Rule

	// Revision identifies the file contents these values were loaded from (or
	// last saved as). It is not part of the file: SaveAccounts compares it with
	// the file on disk and refuses a save from an outdated revision.
	Revision string `json:"-"`
}

// Connection is one CalDAV server and the calendars calmirror may use on it.
type Connection struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	URL       string     `json:"url"`
	Username  string     `json:"username"`
	Password  string     `json:"password"`
	Calendars []Calendar `json:"calendars"`

	// raw is the connection object as it was read, so that keys this build does
	// not know survive a save. It is nil for a connection built in memory.
	raw json.RawMessage
}

// Calendar is a calendar collection on a connection.
type Calendar struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// Rule mirrors one source calendar onto one target calendar.
type Rule struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Enabled bool     `json:"enabled"`
	Source  Endpoint `json:"source"`
	Target  Endpoint `json:"target"`
	// Fields lists what a copy keeps; "date" is mandatory.
	Fields         []string `json:"fields"`
	IncludePrivate bool     `json:"include_private"`
	SyncFrom       string   `json:"sync_from"`
	Interval       string   `json:"interval"`

	// raw keeps the rule object as it was read; see Connection.raw.
	raw json.RawMessage
}

// Endpoint names one calendar on one connection.
type Endpoint struct {
	Connection string `json:"connection"`
	Calendar   string `json:"calendar"`
}

// Store is an opened accounts file with the directory lock held.
type Store struct {
	dir     string
	path    string
	backup  string
	dirFile *os.File

	mu       sync.Mutex
	accounts Accounts
	// top holds the top-level document as it was read, so that unknown
	// top-level keys survive a save as well.
	top    map[string]json.RawMessage
	closed bool
}

// Open locks dir for this process and loads accounts.json from it.
//
// A missing accounts.json is not an error: the store starts empty, and the first
// SaveAccounts creates the file. A second Open of the same directory fails with
// ErrLocked, because two writers would corrupt the file and, worse, mirror the
// same calendar twice.
func Open(dir string) (*Store, error) {
	dirFile, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open accounts directory %s: %w", dir, err)
	}
	info, err := dirFile.Stat()
	if err != nil {
		dirFile.Close()
		return nil, fmt.Errorf("inspect accounts directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		dirFile.Close()
		return nil, fmt.Errorf("open accounts directory %s: not a directory", dir)
	}
	if err := lockDir(dirFile); err != nil {
		dirFile.Close()
		if errors.Is(err, errLockBusy) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, dir)
		}
		return nil, fmt.Errorf("lock accounts directory %s: %w", dir, err)
	}

	path := filepath.Join(dir, accountsFileName)
	accounts, top, err := loadAccounts(path)
	if err != nil {
		// Closing the descriptor releases the lock, so a failed load does not
		// leave the data directory unusable.
		dirFile.Close()
		return nil, err
	}
	return &Store{
		dir:      dir,
		path:     path,
		backup:   filepath.Join(dir, backupFileName),
		dirFile:  dirFile,
		accounts: accounts,
		top:      top,
	}, nil
}

// Close releases the directory lock. It is safe to call more than once.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true

	var errs []error
	if err := unlockDir(s.dirFile); err != nil {
		errs = append(errs, fmt.Errorf("unlock accounts directory %s: %w", s.dir, err))
	}
	if err := s.dirFile.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close accounts directory %s: %w", s.dir, err))
	}
	return errors.Join(errs...)
}

// Accounts returns the loaded accounts. The result is a copy: changing it does
// not change the store, and it keeps the Revision the store will accept in the
// next SaveAccounts.
func (s *Store) Accounts() Accounts {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accounts.clone()
}

// SaveAccounts validates accounts, writes them atomically and replaces the
// store's in-memory copy.
//
// accounts.Revision must be the revision this store handed out: the file's
// revision from Open, or the revision of the last successful save. A save from
// an older revision means accounts.json changed underneath the caller — a hand
// edit or another writer — and returns StaleRevisionError without writing; the
// store reloads the file so Accounts() then reports what is actually on disk.
func (s *Store) SaveAccounts(accounts Accounts) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return errors.New("accounts: the store is closed")
	}
	if err := validate(accounts); err != nil {
		return fmt.Errorf("accounts: %w", err)
	}

	onDisk, exists, err := readAccountsFile(s.path)
	if err != nil {
		return err
	}
	revision := ""
	if exists {
		revision = revisionOf(onDisk)
	}
	if accounts.Revision != revision {
		return s.reloadAfterConflict()
	}

	body, merged, err := render(accounts, s.top)
	if err != nil {
		return fmt.Errorf("accounts %s: %w", s.path, err)
	}
	// The backup is written first: if the process dies between the two writes,
	// the previous version is already saved and accounts.json is still whole.
	if exists {
		if err := writeFileAtomic(s.backup, onDisk, filePerm); err != nil {
			return fmt.Errorf("back up accounts %s: %w", s.path, err)
		}
	}
	if err := writeFileAtomic(s.path, body, filePerm); err != nil {
		return fmt.Errorf("write accounts %s: %w", s.path, err)
	}

	merged.Revision = revisionOf(body)
	s.accounts = merged
	return nil
}

// reloadAfterConflict resynchronises the in-memory copy with the file and
// reports the conflict. Without the reload a single stray edit would fail every
// later save until calmirror restarted.
func (s *Store) reloadAfterConflict() error {
	stale := &StaleRevisionError{Path: s.path}
	reloaded, top, err := loadAccounts(s.path)
	if err != nil {
		return errors.Join(stale, err)
	}
	s.accounts, s.top = reloaded, top
	return stale
}

// loadAccounts reads and validates path. A missing or empty file is an empty
// configuration; anything else that cannot be understood is an error, because
// guessing at a broken accounts.json could mirror the wrong calendar.
func loadAccounts(path string) (Accounts, map[string]json.RawMessage, error) {
	data, exists, err := readAccountsFile(path)
	if err != nil {
		return Accounts{}, nil, err
	}
	if !exists {
		return Accounts{}, nil, nil
	}
	accounts, top, err := parseAccounts(data)
	if err != nil {
		return Accounts{}, nil, fmt.Errorf("accounts %s: %w", path, err)
	}
	accounts.Revision = revisionOf(data)
	return accounts, top, nil
}

// readAccountsFile returns the raw file and whether it exists.
func readAccountsFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read accounts %s: %w", path, err)
	}
	return data, true, nil
}

// parseAccounts decodes and validates the document.
func parseAccounts(data []byte) (Accounts, map[string]json.RawMessage, error) {
	// A whitespace-only file is an empty configuration, like a missing one: the
	// operator cleared it and calmirror should start with no rules rather than
	// refuse to start.
	if len(bytes.TrimSpace(data)) == 0 {
		return Accounts{}, nil, nil
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return Accounts{}, nil, fmt.Errorf("not a JSON object: %w", err)
	}
	if raw, ok := top["version"]; ok {
		var version int
		if err := json.Unmarshal(raw, &version); err != nil {
			return Accounts{}, nil, fmt.Errorf("version: %w", err)
		}
		if version > accountsVersion {
			return Accounts{}, nil, fmt.Errorf("version %d is newer than %d, the newest this build understands: upgrade calmirror", version, accountsVersion)
		}
	}

	connections, err := parseConnections(top["connections"])
	if err != nil {
		return Accounts{}, nil, err
	}
	rules, err := parseRules(top["rules"])
	if err != nil {
		return Accounts{}, nil, err
	}
	accounts := Accounts{Connections: connections, Rules: rules}
	if err := validate(accounts); err != nil {
		return Accounts{}, nil, err
	}
	return accounts, top, nil
}

func parseConnections(raw json.RawMessage) ([]Connection, error) {
	items, err := rawObjects(raw, "connections")
	if err != nil {
		return nil, err
	}
	connections := make([]Connection, 0, len(items))
	for i, item := range items {
		var connection Connection
		if err := json.Unmarshal(item, &connection); err != nil {
			return nil, fmt.Errorf("connections[%d]: %w", i, err)
		}
		connection.raw = item
		connections = append(connections, connection)
	}
	return connections, nil
}

func parseRules(raw json.RawMessage) ([]Rule, error) {
	items, err := rawObjects(raw, "rules")
	if err != nil {
		return nil, err
	}
	rules := make([]Rule, 0, len(items))
	for i, item := range items {
		var rule Rule
		if err := json.Unmarshal(item, &rule); err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", i, err)
		}
		rule.raw = item
		rules = append(rules, rule)
	}
	return rules, nil
}

// rawObjects splits a JSON array into its elements and insists on objects: a
// string or a null in connections or rules is a mistake, not something to skip.
func rawObjects(raw json.RawMessage, name string) ([]json.RawMessage, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	for i, item := range items {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, fmt.Errorf("%s[%d]: want a JSON object, got %s", name, i, trimmed)
		}
	}
	return items, nil
}

// validate refuses the rules that would make calmirror mirror a calendar where
// it does not belong. It runs on load and on save, so a hand edit is caught too.
func validate(accounts Accounts) error {
	type pair struct {
		source, target Endpoint
	}
	seen := make(map[pair]string, len(accounts.Rules))
	for i, rule := range accounts.Rules {
		label := ruleLabel(i, rule)
		if rule.Source == rule.Target {
			return fmt.Errorf("%s: source and target are the same calendar (%s): a rule cannot mirror a calendar onto itself",
				label, describeEndpoint(rule.Source))
		}
		if len(rule.Fields) == 0 {
			return fmt.Errorf("%s: fields is empty: at least %q must be listed, for example %v",
				label, "date", []string{"title", "date"})
		}
		if !slices.Contains(rule.Fields, "date") {
			return fmt.Errorf("%s: fields %q has no %q: a copy without a date cannot be placed on the calendar",
				label, rule.Fields, "date")
		}
		key := pair{source: rule.Source, target: rule.Target}
		if previous, ok := seen[key]; ok {
			return fmt.Errorf("%s and %s have the same source and target (%s to %s): one calendar can be mirrored by only one rule",
				label, previous, describeEndpoint(rule.Source), describeEndpoint(rule.Target))
		}
		seen[key] = label
	}
	return nil
}

func ruleLabel(index int, rule Rule) string {
	switch {
	case rule.ID != "":
		return fmt.Sprintf("rule %q", rule.ID)
	case rule.Name != "":
		return fmt.Sprintf("rule %q", rule.Name)
	default:
		return fmt.Sprintf("rule #%d", index+1)
	}
}

func describeEndpoint(endpoint Endpoint) string {
	return fmt.Sprintf("connection %q calendar %q", endpoint.Connection, endpoint.Calendar)
}

// render encodes accounts as the whole accounts.json document, merging the keys
// this build does not know from top and from each item's raw JSON. It returns
// the body and the accounts with their raw JSON updated, so a value that came
// back from Accounts() keeps the unknown keys on the next save.
func render(accounts Accounts, top map[string]json.RawMessage) ([]byte, Accounts, error) {
	document := make(map[string]json.RawMessage, len(top)+3)
	for key, value := range top {
		document[key] = value
	}
	document["version"] = json.RawMessage(strconv.Itoa(accountsVersion))

	merged := accounts.clone()
	connections := make([]json.RawMessage, 0, len(merged.Connections))
	for i := range merged.Connections {
		connection := merged.Connections[i]
		if connection.Calendars == nil {
			connection.Calendars = []Calendar{}
		}
		raw, err := mergeKnown(connection.raw, connection)
		if err != nil {
			return nil, Accounts{}, fmt.Errorf("connection %q: %w", connection.ID, err)
		}
		connection.raw = raw
		merged.Connections[i] = connection
		connections = append(connections, raw)
	}
	rules := make([]json.RawMessage, 0, len(merged.Rules))
	for i := range merged.Rules {
		rule := merged.Rules[i]
		if rule.Fields == nil {
			rule.Fields = []string{}
		}
		raw, err := mergeKnown(rule.raw, rule)
		if err != nil {
			return nil, Accounts{}, fmt.Errorf("rule %q: %w", rule.ID, err)
		}
		rule.raw = raw
		merged.Rules[i] = rule
		rules = append(rules, raw)
	}

	var err error
	if document["connections"], err = json.Marshal(connections); err != nil {
		return nil, Accounts{}, err
	}
	if document["rules"], err = json.Marshal(rules); err != nil {
		return nil, Accounts{}, err
	}

	compact, err := json.Marshal(document)
	if err != nil {
		return nil, Accounts{}, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return nil, Accounts{}, err
	}
	pretty.WriteByte('\n')
	return pretty.Bytes(), merged, nil
}

// mergeKnown writes the known fields of known over the keys in raw, keeping
// every other key. known must marshal to a JSON object whose keys are exactly
// the ones this build owns.
func mergeKnown(raw json.RawMessage, known any) (json.RawMessage, error) {
	fields := make(map[string]json.RawMessage)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(known)
	if err != nil {
		return nil, err
	}
	var knownFields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &knownFields); err != nil {
		return nil, err
	}
	for key, value := range knownFields {
		fields[key] = value
	}
	return json.Marshal(fields)
}

// revisionOf identifies file contents. A hash, not mtime+size: it notices an
// edit that kept the file's length, and it never collides with the empty
// revision of a missing file.
func revisionOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// clone copies accounts deeply enough that a caller cannot change what the store
// holds through a shared slice.
func (a Accounts) clone() Accounts {
	out := Accounts{Revision: a.Revision}
	if a.Connections != nil {
		out.Connections = make([]Connection, len(a.Connections))
		for i, connection := range a.Connections {
			connection.Calendars = slices.Clone(connection.Calendars)
			connection.raw = slices.Clone(connection.raw)
			out.Connections[i] = connection
		}
	}
	if a.Rules != nil {
		out.Rules = make([]Rule, len(a.Rules))
		for i, rule := range a.Rules {
			rule.Fields = slices.Clone(rule.Fields)
			rule.raw = slices.Clone(rule.raw)
			out.Rules[i] = rule
		}
	}
	return out
}

// writeFileAtomic writes data to path in one rename so a reader never sees a
// half-written file, and fsyncs the file and its directory so a crash does not
// lose the result. The temp file lives in the target directory, so the rename
// cannot cross filesystems; perm is set before the rename, so the file is never
// briefly world-readable.
func writeFileAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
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

	dirFile, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer dirFile.Close()
	return dirFile.Sync()
}
