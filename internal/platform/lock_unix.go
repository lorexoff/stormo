//go:build unix

package platform

import (
	"errors"
	"os"
	"syscall"
)

// ErrLocked means another holder has the lock.
var ErrLocked = errors.New("locked elsewhere")

// TryLock takes an exclusive lock on the file at path without waiting. The
// kernel releases it if the process dies, so a crash never leaves it taken.
func TryLock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the caller picks the lock file
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
