package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marriva/calmirror/internal/calmirror/store"
)

// backupAccounts is the accounts.json these tests write and then expect to see
// restored byte for byte.
const backupAccounts = `{"version":1,
  "connections":[{"id":"c-main","name":"main","url":"https://example.test","username":"u","password":"p","calendars":[]}],
  "rules":[{"id":"r-keep","name":"keep","enabled":true,
    "source":{"connection":"c-main","calendar":"/src/"},
    "target":{"connection":"c-main","calendar":"/dst/"},
    "fields":["title","date"],"interval":"10m"}]}`

// backupStatus is a status.json with a run in it, so a restore that silently
// produced an empty file would be caught.
const backupStatus = `{"version":1,"run_id":"run-1","connections":{},"rules":{"r-keep":{"last_run_at":"2026-11-16T10:00:00Z","last_success_at":"2026-11-16T10:00:00Z"}}}`

// backupState is a state.json that remembers one copy.
const backupState = `{"version":1,"run_id":"run-1","complete":true,"rules":{"r-keep":{"objects":{"uid-1":{"source_href":"/src/uid-1.ics","target_href":"/dst/x.ics"}}}}}`

// TestBackupRestoreRoundTrip covers the whole file command: --backup writes the
// five files of an installation, wiping the data directory and the config leaves
// --restore as the only way back, and what comes back is what was written.
func TestBackupRestoreRoundTrip(t *testing.T) {
	resetFlags(t)

	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	writeAccounts(t, dataDir, backupAccounts)
	writeStatus(t, dataDir, backupStatus)
	writeDataFile(t, filepath.Join(dataDir, "state.json"), backupState)
	writeDataFile(t, filepath.Join(dataDir, "ui.pass"), "password-for-the-test")
	configPath := writeMigrationConfig(t, dataDir)
	originalConfig := readFile(t, configPath)

	archivePath := filepath.Join(root, "calmirror-backup.tar.gz")
	var out, errOut bytes.Buffer
	if code := realMain([]string{"--config", configPath, "--backup", archivePath}, &out, &errOut); code != 0 {
		t.Fatalf("--backup exited %d, want 0; stdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "config.yaml") {
		t.Errorf("--backup does not name what it wrote:\n%s", out.String())
	}

	// The archive is a secret: it holds the password. Its layout is exactly the
	// five files, in a stable order.
	info, err := os.Stat(archivePath)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("backup mode = %04o, want 0600", perm)
	}
	want := []string{"config.yaml", "ui.pass", "accounts.json", "state.json", "status.json"}
	if got := archiveEntries(t, archivePath); !equalStrings(got, want) {
		t.Fatalf("archive entries = %v, want %v", got, want)
	}

	// Wipe the data directory entirely and change the config, so the restore has
	// real work to do: the directory has to come back, and the archived config
	// has to win over the edited one.
	if err := os.RemoveAll(dataDir); err != nil {
		t.Fatalf("wipe data directory: %v", err)
	}
	edited := strings.Replace(originalConfig, "log_lines: 20", "log_lines: 99", 1)
	if edited == originalConfig {
		t.Fatalf("the test's config does not carry log_lines to edit:\n%s", originalConfig)
	}
	writeDataFile(t, configPath, edited)

	var restoreOut, restoreErr bytes.Buffer
	if code := realMain([]string{"--config", configPath, "--restore", archivePath}, &restoreOut, &restoreErr); code != 0 {
		t.Fatalf("--restore exited %d, want 0; stdout:\n%s\nstderr:\n%s",
			code, restoreOut.String(), restoreErr.String())
	}
	if !strings.Contains(restoreOut.String(), "restored") {
		t.Errorf("--restore does not say what it did:\n%s", restoreOut.String())
	}

	// Everything is back, byte for byte, with the modes calmirror promises.
	cases := []struct{ path, want string }{
		{filepath.Join(dataDir, "accounts.json"), backupAccounts},
		{filepath.Join(dataDir, "status.json"), backupStatus},
		{filepath.Join(dataDir, "state.json"), backupState},
		{filepath.Join(dataDir, "ui.pass"), "password-for-the-test"},
		{configPath, originalConfig},
	}
	for _, tc := range cases {
		if got := readFile(t, tc.path); got != tc.want {
			t.Errorf("%s after restore:\n got %q\nwant %q", tc.path, got, tc.want)
		}
		if tc.path == configPath {
			continue // the config keeps the mode the test gave it
		}
		info, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.path, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", tc.path, perm)
		}
	}
}

// TestRestoreRejectsPathTraversal covers the archive check: a name that escapes
// the layout is refused, and because the whole archive is validated first, even
// the valid entry that precedes it is not written.
func TestRestoreRejectsPathTraversal(t *testing.T) {
	resetFlags(t)

	badNames := []string{
		"../evil.txt",
		"../../evil.txt",
		"/etc/evil.txt",
		"sub/accounts.json",
		"not-a-calmirror-file.txt",
	}

	for _, bad := range badNames {
		t.Run(bad, func(t *testing.T) {
			root := t.TempDir()
			dataDir := filepath.Join(root, "data")
			if err := os.Mkdir(dataDir, 0o700); err != nil {
				t.Fatalf("create data directory: %v", err)
			}
			configPath := writeMigrationConfig(t, dataDir)
			archivePath := filepath.Join(root, "bad.tar.gz")
			// The valid entry comes first on purpose: a restore that wrote as it
			// read would leave accounts.json behind before noticing the bad name.
			writeTestArchive(t, archivePath, []testArchiveEntry{
				{name: "accounts.json", body: `{"version":1}`},
				{name: bad, body: "pwned"},
			})

			var out, errOut bytes.Buffer
			code := realMain([]string{"--config", configPath, "--restore", archivePath}, &out, &errOut)
			if code != 1 {
				t.Fatalf("--restore of a hostile archive exited %d, want 1; stdout:\n%s\nstderr:\n%s",
					code, out.String(), errOut.String())
			}
			if !strings.Contains(errOut.String(), bad) {
				t.Errorf("the error does not name the offending entry %q:\n%s", bad, errOut.String())
			}

			if _, err := os.Stat(filepath.Join(dataDir, "accounts.json")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the restore wrote accounts.json before refusing the archive (err = %v)", err)
			}
			for _, escaped := range []string{
				filepath.Join(root, "evil.txt"),
				filepath.Join(filepath.Dir(root), "evil.txt"),
				"/etc/evil.txt",
			} {
				if _, err := os.Stat(escaped); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the restore wrote %s outside the layout (err = %v)", escaped, err)
				}
			}
		})
	}
}

// TestBackupRestoreRefuseWhenDaemonRuns covers the lock: both commands replace
// or copy the files the daemon owns, so a running process must produce one clear
// instruction instead of a backup taken mid-run or a half-restored directory.
func TestBackupRestoreRefuseWhenDaemonRuns(t *testing.T) {
	resetFlags(t)

	dir := t.TempDir()
	writeAccounts(t, dir, backupAccounts)
	writeStatus(t, dir, backupStatus)
	writeDataFile(t, filepath.Join(dir, "ui.pass"), "password-for-the-test")
	configPath := writeMigrationConfig(t, dir)

	goodArchive := filepath.Join(t.TempDir(), "good.tar.gz")
	if code := realMain([]string{"--config", configPath, "--backup", goodArchive}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("--backup before the daemon started exited %d, want 0", code)
	}

	// A store holds the directory's flock for as long as it is open — exactly
	// what the daemon does for its whole lifetime.
	held, err := store.Open(dir)
	if err != nil {
		t.Fatalf("hold the data directory: %v", err)
	}
	defer func() {
		if err := held.Close(); err != nil {
			t.Fatalf("release the data directory: %v", err)
		}
	}()

	refusedArchive := filepath.Join(t.TempDir(), "refused.tar.gz")
	cases := []struct {
		name    string
		args    []string
		message string
	}{
		{
			name:    "--backup",
			args:    []string{"--config", configPath, "--backup", refusedArchive},
			message: "stop calmirror before backup",
		},
		{
			name:    "--restore",
			args:    []string{"--config", configPath, "--restore", goodArchive},
			message: "stop calmirror before restore",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := realMain(tc.args, &out, &errOut); code != 1 {
				t.Fatalf("%s against a locked data directory exited %d, want 1; stdout:\n%s\nstderr:\n%s",
					tc.name, code, out.String(), errOut.String())
			}
			if !strings.Contains(strings.ToLower(errOut.String()), tc.message) {
				t.Errorf("the error does not say %q:\n%s", tc.message, errOut.String())
			}
		})
	}

	// A refused backup left no archive that could be mistaken for a good one.
	if _, err := os.Stat(refusedArchive); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused --backup created %s (err = %v)", refusedArchive, err)
	}
}

// testArchiveEntry is one entry of a hand-made archive.
type testArchiveEntry struct {
	name string
	body string
}

// writeTestArchive writes entries as a gzip tar. The header is as plain as tar
// gets: the command's checks are about names and types, not about who wrote the
// archive.
func writeTestArchive(t *testing.T, path string, entries []testArchiveEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create archive: %v", err)
	}
	defer f.Close()

	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		header := &tar.Header{
			Name:     entry.name,
			Typeflag: tar.TypeReg,
			Mode:     0o600,
			Size:     int64(len(entry.body)),
		}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatalf("write header %q: %v", entry.name, err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			t.Fatalf("write entry %q: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
}

// archiveEntries lists the entry names of an archive in order.
func archiveEntries(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	defer gz.Close()

	var names []string
	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		if err != nil {
			t.Fatalf("read tar entry: %v", err)
		}
		names = append(names, header.Name)
	}
}

// writeDataFile writes a file into a test installation.
func writeDataFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// equalStrings compares two string slices in order.
func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
