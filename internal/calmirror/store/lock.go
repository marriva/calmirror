package store

import (
	"errors"
	"fmt"
	"os"
)

// LockDataDir takes the same exclusive lock the daemon holds for its whole
// lifetime, without opening accounts.json.
//
// It exists for the offline commands that only touch files (--backup,
// --restore): they must not run next to a daemon, and they must still work when
// the store itself would refuse to load — a backup of a corrupt accounts.json is
// exactly what an operator wants, and a restore happens while the files it
// replaces are half broken.
//
// A locked directory is reported as ErrLocked, like Open does. The returned
// release function unlocks and closes the directory; calling it once is enough.
func LockDataDir(dir string) (release func() error, err error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("open data directory %s: %w", dir, err)
	}
	if info, err := f.Stat(); err != nil {
		f.Close()
		return nil, fmt.Errorf("inspect data directory %s: %w", dir, err)
	} else if !info.IsDir() {
		f.Close()
		return nil, fmt.Errorf("data directory %s is not a directory", dir)
	}

	if err := lockDir(f); err != nil {
		f.Close()
		if errors.Is(err, errLockBusy) {
			return nil, fmt.Errorf("%w: %s", ErrLocked, dir)
		}
		return nil, fmt.Errorf("lock data directory %s: %w", dir, err)
	}

	return func() error {
		return errors.Join(unlockDir(f), f.Close())
	}, nil
}
