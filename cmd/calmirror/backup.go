package main

// The two offline file commands: --backup writes one archive of an installation,
// --restore puts it back.
//
// A calmirror installation is five files: config.yaml, ui.pass and the three
// JSON files in the data directory. That small set is why the archive is a plain
// gzip tar with fixed names in its root instead of a database dump: a human can
// unpack it, and a restore does not have to guess where anything came from.
//
// Both commands take the data directory's lock, so neither runs next to the
// daemon, and neither is a migration: they do not touch any calendar.

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/marriva/calmirror/internal/calmirror/config"
	"github.com/marriva/calmirror/internal/calmirror/store"
)

const (
	// The archive's fixed layout. --backup writes these names, --restore accepts
	// only these; everything except the config belongs in the data directory.
	backupConfigName   = "config.yaml"
	backupPasswordName = "ui.pass"
	backupAccountsName = "accounts.json"
	backupStateName    = "state.json"
	backupStatusName   = "status.json"

	// maxArchiveBytes bounds what --restore reads out of one archive. The real
	// files are kilobytes; a terabyte-long entry is not a calmirror backup and
	// must not be read into memory.
	maxArchiveBytes = 64 << 20

	// backupFileMode is what every restored file and the archive itself get. The
	// password travels in the archive, so the file that holds it is a secret too.
	backupFileMode fs.FileMode = 0o600
)

// archiveFile is one file of the fixed layout: the name inside the archive and
// the path it lives at on this machine. The layout is symmetric — --restore
// writes an entry back where --backup read it from.
type archiveFile struct {
	name string
	path string
}

// archiveLayout is the fixed list, in a stable order so two backups of the same
// installation produce the same archive. The password path is the one Load
// resolved: <data_dir>/ui.pass unless the config names another file.
func archiveLayout(cfg *config.Config, configPath string) []archiveFile {
	return []archiveFile{
		{name: backupConfigName, path: configPath},
		{name: backupPasswordName, path: cfg.Auth.PasswordFile},
		{name: backupAccountsName, path: filepath.Join(cfg.DataDir, backupAccountsName)},
		{name: backupStateName, path: filepath.Join(cfg.DataDir, backupStateName)},
		{name: backupStatusName, path: filepath.Join(cfg.DataDir, backupStatusName)},
	}
}

// archiveFileNames is the list an error message shows and the only set
// checkArchiveName accepts.
func archiveFileNames() []string {
	return []string{backupConfigName, backupPasswordName, backupAccountsName, backupStateName, backupStatusName}
}

// runBackup writes the archive. It holds the data directory's lock for the
// duration, so the files it copies cannot change under it.
func runBackup(cfg *config.Config, configPath, archivePath string) error {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("config has no data_dir: --backup has nothing to back up without it")
	}
	release, err := store.LockDataDir(cfg.DataDir)
	if err != nil {
		return lockedStoreError(cfg.DataDir, "before backup", err)
	}
	defer func() { _ = release() }()

	// Write beside the destination and rename at the end: a backup interrupted
	// half way must not look like a complete archive.
	dir := filepath.Dir(archivePath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(archivePath)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create backup %s: %w", archivePath, err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(backupFileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("set mode on backup %s: %w", archivePath, err)
	}

	names, err := writeArchive(tmp, archiveLayout(cfg, configPath))
	if err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("write backup %s: %w", archivePath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write backup %s: %w", archivePath, err)
	}
	if err := os.Rename(tmpPath, archivePath); err != nil {
		return fmt.Errorf("move backup into place: %w", err)
	}

	fmt.Fprintf(output, "calmirror: --backup: %s: %d %s (%s)\n",
		archivePath, len(names), pluralFiles(len(names)), strings.Join(names, ", "))
	return nil
}

// writeArchive copies the files that exist into one gzip tar. A file that was
// never created — state.json and status.json on a fresh mirror, ui.pass when the
// UI never needed auth — is skipped, not an error: the archive describes an
// installation, not a set of promises.
func writeArchive(w io.Writer, files []archiveFile) ([]string, error) {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	var written []string
	for _, f := range files {
		data, err := os.ReadFile(f.path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f.path, err)
		}
		header := &tar.Header{
			Name:     f.name,
			Typeflag: tar.TypeReg,
			Mode:     int64(backupFileMode),
			Size:     int64(len(data)),
			ModTime:  time.Now(),
		}
		if err := tw.WriteHeader(header); err != nil {
			return nil, fmt.Errorf("write archive entry %s: %w", f.name, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, fmt.Errorf("write archive entry %s: %w", f.name, err)
		}
		written = append(written, f.name)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	return written, nil
}

// runRestore puts an archive written by --backup back. The whole archive is read
// and validated before the first byte is written, so a malformed or hostile
// archive changes nothing.
func runRestore(cfg *config.Config, configPath, archivePath string) error {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("config has no data_dir: --restore does not know where the files belong")
	}

	files, err := readArchive(archivePath)
	if err != nil {
		return err
	}
	if _, ok := files[backupConfigName]; !ok {
		return fmt.Errorf("archive %s has no %s: it is not a calmirror backup", archivePath, backupConfigName)
	}

	// A restore happens exactly when the data directory is gone or broken, so
	// the command recreates it instead of refusing.
	if _, err := os.Stat(cfg.DataDir); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			return fmt.Errorf("create data directory %s: %w", cfg.DataDir, err)
		}
	} else if err != nil {
		return fmt.Errorf("inspect data directory %s: %w", cfg.DataDir, err)
	}

	release, err := store.LockDataDir(cfg.DataDir)
	if err != nil {
		return lockedStoreError(cfg.DataDir, "before restore", err)
	}
	defer func() { _ = release() }()

	var restored []string
	for _, f := range archiveLayout(cfg, configPath) {
		data, ok := files[f.name]
		if !ok {
			continue
		}
		if err := writeRestoredFile(f.path, data); err != nil {
			return err
		}
		restored = append(restored, f.name)
	}

	fmt.Fprintf(output, "calmirror: --restore: %s: restored %d %s (%s)\n",
		archivePath, len(restored), pluralFiles(len(restored)), strings.Join(restored, ", "))
	return nil
}

// readArchive reads every entry into memory after checking its name. Nothing is
// written until the whole archive is valid: an entry with "../" must not leave a
// half-restored installation behind.
func readArchive(archivePath string) (map[string][]byte, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open archive %s: %w", archivePath, err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("read archive %s: %w", archivePath, err)
	}
	defer gz.Close()

	files := make(map[string][]byte, len(archiveFileNames()))
	tr := tar.NewReader(gz)
	var total int64
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read archive %s: %w", archivePath, err)
		}
		if err := checkArchiveName(header); err != nil {
			return nil, fmt.Errorf("archive %s: %w", archivePath, err)
		}
		if _, duplicate := files[header.Name]; duplicate {
			return nil, fmt.Errorf("archive %s holds %s twice: a restore would not know which one wins", archivePath, header.Name)
		}
		total += header.Size
		if header.Size < 0 || total > maxArchiveBytes {
			return nil, fmt.Errorf("archive %s is larger than %d bytes: not a calmirror backup", archivePath, maxArchiveBytes)
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxArchiveBytes))
		if err != nil {
			return nil, fmt.Errorf("read archive %s: %w", archivePath, err)
		}
		files[header.Name] = data
	}
}

// checkArchiveName refuses anything a backup never writes. The layout is five
// flat regular files, so a path with a separator, a parent reference or an
// unknown name is an unexpected layout — this is also what makes a hostile
// "../" entry useless.
func checkArchiveName(header *tar.Header) error {
	name := header.Name
	if header.Typeflag != tar.TypeReg {
		return fmt.Errorf("entry %q is not a regular file: calmirror backs up files only", name)
	}
	if name == "" {
		return errors.New("an entry has no name")
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("entry name %q walks out of the archive: a restore writes no file outside the layout", name)
	}
	if strings.ContainsAny(name, `/\`) {
		return fmt.Errorf("entry name %q holds a path separator: the archive keeps its files in the root", name)
	}
	if !slices.Contains(archiveFileNames(), name) {
		return fmt.Errorf("entry name %q is not part of a calmirror backup (expected %s)",
			name, strings.Join(archiveFileNames(), ", "))
	}
	return nil
}

// writeRestoredFile replaces path with data in one rename, mode 0600. The
// parent directory must exist: the data directory is recreated by the caller,
// and a hand-written password_file pointing at a missing directory is the
// operator's path to fix, not ours to invent.
func writeRestoredFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".restore-*")
	if err != nil {
		return fmt.Errorf("restore %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	if err := tmp.Chmod(backupFileMode); err != nil {
		tmp.Close()
		return fmt.Errorf("restore %s: %w", path, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("restore %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("restore %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("restore %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("restore %s: %w", path, err)
	}
	return nil
}

// pluralFiles picks the English noun form for a file count.
func pluralFiles(n int) string {
	if n == 1 {
		return "file"
	}
	return "files"
}
