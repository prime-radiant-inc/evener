//go:build unix

package schema

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/spf13/afero"
)

func tryWithTranscriptLock(f *os.File, fn func() error) (bool, error) {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	if err := checkTranscriptLock(f); err != nil {
		return false, err
	}
	return true, fn()
}

func checkTranscriptLock(f *os.File) error {
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || opened.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errors.ErrUnsupported
	}
	named, err := os.Lstat(f.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(opened, named) {
		return errors.New("transcript lock replaced during acquisition")
	}
	return nil
}

// lockSessionMetaCrossProcess takes an exclusive advisory whole-file lock on the
// session's lock file for the duration of a save, serializing the
// load/increment/rename of Revision across processes. The in-process striped
// mutex orders writers within one process, but the daemon rewrites the same
// session's meta out of process (maybeAutoSave), so a second process could
// otherwise read revision N, write N+1, and lose the other's update — leaving
// two rows whose revisions cannot be ordered.
//
// The returned bool reports whether cross-process locking applied: an injected
// non-OS filesystem (tests) has no shared file to lock, so only the in-process
// mutex serializes those writers. The returned func releases the lock. The lock
// file is left in place; flock releases it on close.
func lockSessionMetaCrossProcess(fs afero.Fs, dir, id string) (func(), bool, error) {
	// afero.NewOsFs returns *afero.OsFs — its OsFs methods have pointer
	// receivers — and that pointer form is what production constructs and what
	// the check below must accept. The value form is accepted too so a caller
	// that hands us an afero.OsFs by value still gets the flock: it is the same
	// OS-backed filesystem, so enabling locking on it cannot weaken a real guard.
	switch fs.(type) {
	case *afero.OsFs, afero.OsFs:
	default:
		return func() {}, false, nil
	}
	release, err := LockFile(filepath.Join(SessionsDir(dir), id+SessionMetaLockSuffix))
	return release, true, err
}

// LockFile waits for the exclusive advisory lock on the file at path, which it
// creates when absent, so that processes sharing a store can each read, change
// and replace it whole. Lock a file beside the store: a rename gives the store
// itself a new inode, which the old lock does not cover. release gives the lock
// back and leaves the file in place.
func LockFile(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
