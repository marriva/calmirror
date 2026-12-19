//go:build unix && !solaris && !aix

package store

import (
	"errors"
	"os"
	"syscall"
)

// lockDir takes an exclusive, non-blocking flock on the directory.
//
// The lock is on the directory inode rather than on a lock file, so there is no
// stale lock to clean up after a crash: the kernel drops a flock when the last
// descriptor for it closes. Solaris and AIX are excluded only because their
// syscall packages have no Flock; they fall back to the unsupported stub.
func lockDir(dir *os.File) error {
	err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.EWOULDBLOCK), errors.Is(err, syscall.EAGAIN):
		return errLockBusy
	default:
		return err
	}
}

func unlockDir(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
}
