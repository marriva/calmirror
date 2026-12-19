//go:build !unix || solaris || aix

package store

import (
	"errors"
	"os"
)

// errLockUnsupported makes Open fail on platforms without flock. Refusing to
// start is the safe answer: two calmirror processes on one data directory would
// duplicate every mirrored event, and a process that cannot lock cannot promise
// otherwise.
var errLockUnsupported = errors.New("file locking (flock) is not supported on this platform")

func lockDir(*os.File) error {
	return errLockUnsupported
}

// unlockDir has nothing to release: Open fails before a store exists, so Close
// is never reached on these platforms.
func unlockDir(*os.File) error {
	return nil
}
