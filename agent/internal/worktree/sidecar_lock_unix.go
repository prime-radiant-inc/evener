//go:build unix

package worktree

import (
	"os"
	"syscall"
)

// lockSidecars takes an exclusive advisory lock on path, across processes. The
// file is left in place; closing it releases the lock.
func lockSidecars(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}
