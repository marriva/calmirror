package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// The file names are part of what an operator sees, so the tests spell them out
// instead of reusing the package constants: renaming either file is a breaking
// change and must fail here.
const (
	testAccountsFile = "accounts.json"
	testBackupFile   = "accounts.json.bak"
)

func accountsPath(dir string) string { return filepath.Join(dir, testAccountsFile) }

// validAccounts is the smallest configuration the design allows: two
// connections and one enabled rule with a full field list.
func validAccounts() Accounts {
	return Accounts{
		Connections: []Connection{
			{
				ID:       "c-yandex",
				Name:     "Яндекс рабочий",
				URL:      "https://caldav.yandex.ru",
				Username: "me@yandex.ru",
				Password: "yandex-app-password",
				Calendars: []Calendar{
					{Path: "/calendars/me@yandex.ru/events-1234/", Name: "Рабочий"},
				},
			},
			{
				ID:       "c-icloud",
				Name:     "iCloud",
				URL:      "https://caldav.icloud.com",
				Username: "me@icloud.com",
				Password: "icloud-app-password",
				Calendars: []Calendar{
					{Path: "/123456789/calendars/work/", Name: "Family"},
				},
			},
		},
		Rules: []Rule{
			{
				ID:       "r-work-to-family",
				Name:     "Рабочий → семейный",
				Enabled:  true,
				Source:   Endpoint{Connection: "c-yandex", Calendar: "/calendars/me@yandex.ru/events-1234/"},
				Target:   Endpoint{Connection: "c-icloud", Calendar: "/123456789/calendars/work/"},
				Fields:   []string{"title", "date", "recurrence"},
				SyncFrom: "2026-11-13",
				Interval: "10m",
			},
		},
	}
}

// duplicatePair is a valid configuration plus a second rule that mirrors the
// same calendar onto the same target, which one calendar must never allow.
func duplicatePair() Accounts {
	accounts := validAccounts()
	second := accounts.Rules[0]
	second.ID = "r-work-to-family-copy"
	second.Name = "Вторая копия"
	accounts.Rules = append(accounts.Rules, second)
	return accounts
}

func openStore(t *testing.T, dir string) *Store {
	t.Helper()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open(%q): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close(%q): %v", dir, err)
		}
	})
	return st
}

func requireMode(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s mode = %04o, want %04o", path, got, want)
	}
}

// writeAccountsFile writes accounts as accounts.json without going through
// SaveAccounts, so tests can place a file that validation rejects or that
// carries keys this build does not know.
func writeAccountsFile(t *testing.T, dir string, accounts Accounts) {
	t.Helper()
	document := struct {
		Version     int          `json:"version"`
		Connections []Connection `json:"connections"`
		Rules       []Rule       `json:"rules"`
	}{Version: 1, Connections: accounts.Connections, Rules: accounts.Rules}
	body, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	if err := os.WriteFile(accountsPath(dir), body, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func readDocument(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatalf("decode %s: %v\n%s", path, err, body)
	}
	return document
}

func requireJSON(t *testing.T, object map[string]json.RawMessage, key string, want any) {
	t.Helper()
	raw, ok := object[key]
	if !ok {
		keys := make([]string, 0, len(object))
		for present := range object {
			keys = append(keys, present)
		}
		sort.Strings(keys)
		t.Fatalf("key %q is missing (have %v)", key, keys)
	}

	var got, expected any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode %q: %v (raw %s)", key, err, raw)
	}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("encode the expected value of %q: %v", key, err)
	}
	if err := json.Unmarshal(encoded, &expected); err != nil {
		t.Fatalf("normalise the expected value of %q: %v", key, err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("%q = %s, want %s", key, raw, encoded)
	}
}

func decodeObjects(t *testing.T, raw json.RawMessage) []map[string]json.RawMessage {
	t.Helper()
	var objects []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &objects); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return objects
}

// TestSaveAccountsIsAtomicAndPerm0600 pins the write protocol: the new file is a
// different inode (a rename, not an in-place rewrite), accounts.json and the
// single accounts.json.bak are 0600, no temp file survives, and the backup holds
// exactly the previous version.
func TestSaveAccountsIsAtomicAndPerm0600(t *testing.T) {
	dir := t.TempDir()
	st := openStore(t, dir)
	path := accountsPath(dir)
	backupPath := filepath.Join(dir, testBackupFile)

	if err := st.SaveAccounts(validAccounts()); err != nil {
		t.Fatalf("first SaveAccounts: %v", err)
	}
	// The first save has no previous version, so there is nothing to keep.
	if _, err := os.Stat(backupPath); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("accounts.json.bak after the first save: %v, want fs.ErrNotExist", err)
	}
	requireMode(t, path, 0o600)

	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	previous, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	renamed := st.Accounts()
	renamed.Connections[0].Name = "Яндекс личный"
	if err := st.SaveAccounts(renamed); err != nil {
		t.Fatalf("second SaveAccounts: %v", err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s after the second save: %v", path, err)
	}
	if os.SameFile(before, after) {
		t.Error("accounts.json kept its inode: the file was rewritten in place, want a temp file and a rename")
	}
	requireMode(t, path, 0o600)
	requireMode(t, backupPath, 0o600)

	backup, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatalf("read %s: %v", backupPath, err)
	}
	if !bytes.Equal(backup, previous) {
		t.Errorf("accounts.json.bak is not the previous version:\n got %s\nwant %s", backup, previous)
	}

	document := readDocument(t, path)
	requireJSON(t, document, "version", 1)
	requireJSON(t, decodeObjects(t, document["connections"])[0], "name", "Яндекс личный")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	if len(entries) != 2 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Errorf("the data directory holds %v, want only accounts.json and accounts.json.bak", names)
	}
	for _, entry := range entries {
		if entry.Name() != testAccountsFile && entry.Name() != testBackupFile {
			t.Errorf("unexpected leftover file %q in the data directory", entry.Name())
		}
	}
}

// TestSaveAccountsKeepsUnknownFields pins forward compatibility: keys this build
// does not know must survive a load/save round trip, while the known keys are
// written from the structs.
func TestSaveAccountsKeepsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := accountsPath(dir)
	const handWritten = `{
  "version": 1,
  "comment": "edited by ops",
  "connections": [
    {
      "id": "c-yandex",
      "name": "Яндекс рабочий",
      "url": "https://caldav.yandex.ru",
      "username": "me@yandex.ru",
      "password": "yandex-app-password",
      "calendars": [{"path": "/calendars/me@yandex.ru/events-1234/", "name": "Рабочий"}],
      "x-owner": "ops",
      "scopes": ["read", "write"]
    }
  ],
  "rules": [
    {
      "id": "r-work-to-family",
      "name": "Рабочий → семейный",
      "enabled": true,
      "source": {"connection": "c-yandex", "calendar": "/calendars/me@yandex.ru/events-1234/"},
      "target": {"connection": "c-icloud", "calendar": "/123456789/calendars/work/"},
      "fields": ["title", "date"],
      "include_private": false,
      "sync_from": "2026-11-13",
      "interval": "10m",
      "x-note": {"by": "ops", "at": "2026-11-13T10:00:00Z"}
    }
  ]
}`
	if err := os.WriteFile(path, []byte(handWritten), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}

	st := openStore(t, dir)
	accounts := st.Accounts()
	// Change known fields so the file is provably the new state, not the old one.
	accounts.Connections[0].Name = "Яндекс личный"
	accounts.Rules[0].Fields = []string{"title", "date", "recurrence"}
	if err := st.SaveAccounts(accounts); err != nil {
		t.Fatalf("SaveAccounts: %v", err)
	}

	document := readDocument(t, path)
	requireJSON(t, document, "comment", "edited by ops")
	connection := decodeObjects(t, document["connections"])[0]
	requireJSON(t, connection, "x-owner", "ops")
	requireJSON(t, connection, "scopes", []string{"read", "write"})
	requireJSON(t, connection, "name", "Яндекс личный")
	requireJSON(t, connection, "password", "yandex-app-password")
	rule := decodeObjects(t, document["rules"])[0]
	requireJSON(t, rule, "x-note", map[string]string{"by": "ops", "at": "2026-11-13T10:00:00Z"})
	requireJSON(t, rule, "fields", []string{"title", "date", "recurrence"})

	// The keys also survive a close/reopen cycle and a second save.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	reopened := openStore(t, dir)
	again := reopened.Accounts()
	if got := again.Connections[0].Name; got != "Яндекс личный" {
		t.Fatalf("Connections[0].Name after reopen = %q, want %q", got, "Яндекс личный")
	}
	if got := len(again.Rules[0].Fields); got != 3 {
		t.Fatalf("Rules[0].Fields after reopen has %d entries, want 3", got)
	}
	if err := reopened.SaveAccounts(again); err != nil {
		t.Fatalf("SaveAccounts after reopen: %v", err)
	}
	document = readDocument(t, path)
	requireJSON(t, document, "comment", "edited by ops")
	requireJSON(t, decodeObjects(t, document["connections"])[0], "scopes", []string{"read", "write"})
	requireJSON(t, decodeObjects(t, document["rules"])[0], "x-note",
		map[string]string{"by": "ops", "at": "2026-11-13T10:00:00Z"})
}

// TestLoadRejectsDuplicatePair covers the duplicate-rule check on the load path
// and that a rejected load releases the directory lock.
func TestLoadRejectsDuplicatePair(t *testing.T) {
	dir := t.TempDir()
	writeAccountsFile(t, dir, duplicatePair())

	_, err := Open(dir)
	if err == nil {
		t.Fatal("Open accepted two rules with the same source and target")
	}
	for _, want := range []string{"r-work-to-family", "r-work-to-family-copy", "same source and target"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Open error = %v, want it to contain %q", err, want)
		}
	}

	// A failed Open must not keep the directory locked.
	writeAccountsFile(t, dir, validAccounts())
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after a rejected load: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestOpenTwiceFails pins the single-writer lock: the second Open on the same
// directory reports a clear conflict and names the directory, and closing the
// first store lets the next Open in.
func TestOpenTwiceFails(t *testing.T) {
	dir := t.TempDir()
	first, err := Open(dir)
	if err != nil {
		t.Fatalf("first Open(%q): %v", dir, err)
	}

	second, err := Open(dir)
	if err == nil {
		if closeErr := second.Close(); closeErr != nil {
			t.Fatalf("Close: %v", closeErr)
		}
		t.Fatal("second Open on the same directory succeeded, want a lock conflict")
	}
	if !errors.Is(err, ErrLocked) {
		t.Errorf("second Open error = %v, want errors.Is(err, ErrLocked)", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("second Open error %q does not name the locked directory", err)
	}
	if !strings.Contains(err.Error(), "another") {
		t.Errorf("second Open error %q does not say another process holds the lock", err)
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Close is idempotent: a deferred second Close must not fail.
	if err := first.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}

	third, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after Close: %v", err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestSaveRejectsStaleRevision pins the optimistic lock: a hand edit of
// accounts.json is detected, refused, and not overwritten. The store then
// reports the file's truth so the caller can retry from the fresh revision.
func TestSaveRejectsStaleRevision(t *testing.T) {
	dir := t.TempDir()
	path := accountsPath(dir)
	st := openStore(t, dir)

	if err := st.SaveAccounts(validAccounts()); err != nil {
		t.Fatalf("first SaveAccounts: %v", err)
	}
	loaded := st.Accounts()

	// Someone edits the file behind the store's back.
	const handEdit = `{"version":1,"comment":"edited by hand","connections":[],"rules":[]}`
	if err := os.WriteFile(path, []byte(handEdit), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}

	stale := loaded
	stale.Rules[0].Name = "записано поверх правки"
	err := st.SaveAccounts(stale)
	if err == nil {
		t.Fatal("SaveAccounts accepted a revision that is older than the file on disk")
	}
	var conflict *StaleRevisionError
	if !errors.As(err, &conflict) {
		t.Fatalf("SaveAccounts error = %v, want errors.As(err, *StaleRevisionError)", err)
	}

	// The hand edit is intact: the refused save wrote nothing.
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(onDisk) != handEdit {
		t.Errorf("accounts.json after a refused save = %s, want the hand edit %s", onDisk, handEdit)
	}

	// The store resynchronised with the file: the next load sees the edit and
	// the fresh revision, and a retry from there is accepted.
	refreshed := st.Accounts()
	if refreshed.Revision == loaded.Revision {
		t.Errorf("Accounts().Revision = %q after a conflict, want the revision of the file on disk", refreshed.Revision)
	}
	if len(refreshed.Rules) != 0 {
		t.Errorf("Accounts() after a conflict has %d rules, want the 0 rules of the hand edit", len(refreshed.Rules))
	}
	if err := st.SaveAccounts(refreshed); err != nil {
		t.Fatalf("SaveAccounts from the refreshed revision: %v", err)
	}
}

// TestOpenMissingAccountsIsEmpty pins the first-run behaviour: no accounts.json
// is not an error, and Open does not create the file.
func TestOpenMissingAccountsIsEmpty(t *testing.T) {
	dir := t.TempDir()
	st := openStore(t, dir)

	accounts := st.Accounts()
	if len(accounts.Connections) != 0 || len(accounts.Rules) != 0 {
		t.Errorf("Accounts() on an empty directory = %d connections and %d rules, want none",
			len(accounts.Connections), len(accounts.Rules))
	}
	if accounts.Revision != "" {
		t.Errorf("Accounts().Revision = %q for a missing file, want the empty revision", accounts.Revision)
	}
	if _, err := os.Stat(accountsPath(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open created accounts.json: %v, want fs.ErrNotExist", err)
	}

	// The empty state is saveable without a prior load.
	if err := st.SaveAccounts(accounts); err != nil {
		t.Fatalf("SaveAccounts of the empty state: %v", err)
	}
	if _, err := os.Stat(accountsPath(dir)); err != nil {
		t.Errorf("accounts.json was not created: %v", err)
	}
}

// TestValidateRejectsBadRules walks the rule checks the same way the two call
// sites do: once through SaveAccounts and once through Open.
func TestValidateRejectsBadRules(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Accounts)
		want   string
	}{
		{
			name:   "source equals target",
			mutate: func(accounts *Accounts) { accounts.Rules[0].Target = accounts.Rules[0].Source },
			want:   "same calendar",
		},
		{
			name: "duplicate pair",
			mutate: func(accounts *Accounts) {
				second := accounts.Rules[0]
				second.ID = "r-second"
				accounts.Rules = append(accounts.Rules, second)
			},
			want: "same source and target",
		},
		{
			name:   "empty fields",
			mutate: func(accounts *Accounts) { accounts.Rules[0].Fields = nil },
			want:   "fields is empty",
		},
		{
			name:   "fields without date",
			mutate: func(accounts *Accounts) { accounts.Rules[0].Fields = []string{"title", "recurrence"} },
			want:   `"date"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			invalid := validAccounts()
			test.mutate(&invalid)

			t.Run("save", func(t *testing.T) {
				dir := t.TempDir()
				st := openStore(t, dir)
				err := st.SaveAccounts(invalid)
				if err == nil {
					t.Fatal("SaveAccounts accepted an invalid rule")
				}
				if !strings.Contains(err.Error(), test.want) {
					t.Errorf("SaveAccounts error = %v, want it to contain %q", err, test.want)
				}
				if _, statErr := os.Stat(accountsPath(dir)); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("a rejected save created accounts.json: %v", statErr)
				}
			})

			t.Run("load", func(t *testing.T) {
				dir := t.TempDir()
				writeAccountsFile(t, dir, invalid)
				_, err := Open(dir)
				if err == nil {
					t.Fatal("Open accepted an invalid rule")
				}
				if !strings.Contains(err.Error(), test.want) {
					t.Errorf("Open error = %v, want it to contain %q", err, test.want)
				}
			})
		})
	}
}

// TestErrorsNeverContainCredentials pins the promise that a password never ends
// up in a log line through an error message.
func TestErrorsNeverContainCredentials(t *testing.T) {
	passwords := []string{"yandex-app-password", "icloud-app-password"}

	requireNoSecret := func(t *testing.T, err error) {
		t.Helper()
		for _, password := range passwords {
			if strings.Contains(err.Error(), password) {
				t.Errorf("error contains a credential: %v", err)
			}
		}
	}

	t.Run("load", func(t *testing.T) {
		dir := t.TempDir()
		writeAccountsFile(t, dir, duplicatePair())
		_, err := Open(dir)
		if err == nil {
			t.Fatal("Open accepted two rules with the same source and target")
		}
		requireNoSecret(t, err)
	})

	t.Run("save", func(t *testing.T) {
		dir := t.TempDir()
		st := openStore(t, dir)
		invalid := validAccounts()
		invalid.Rules[0].Fields = nil
		err := st.SaveAccounts(invalid)
		if err == nil {
			t.Fatal("SaveAccounts accepted an empty field list")
		}
		requireNoSecret(t, err)
	})

	t.Run("stale revision", func(t *testing.T) {
		dir := t.TempDir()
		st := openStore(t, dir)
		if err := st.SaveAccounts(validAccounts()); err != nil {
			t.Fatalf("SaveAccounts: %v", err)
		}
		stale := st.Accounts()
		if err := os.WriteFile(accountsPath(dir), []byte(`{"version":1,"connections":[],"rules":[]}`), 0o600); err != nil {
			t.Fatalf("write accounts.json: %v", err)
		}
		err := st.SaveAccounts(stale)
		if err == nil {
			t.Fatal("SaveAccounts accepted a stale revision")
		}
		requireNoSecret(t, err)
	})
}

// TestSaveAfterCloseFails pins that a closed store refuses to write: the
// directory lock is gone, so writing would break the single-writer promise.
func TestSaveAfterCloseFails(t *testing.T) {
	dir := t.TempDir()
	st := openStore(t, dir)
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.SaveAccounts(validAccounts()); err == nil {
		t.Fatal("SaveAccounts on a closed store succeeded, want an error")
	}
}
