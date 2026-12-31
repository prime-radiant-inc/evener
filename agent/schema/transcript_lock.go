//go:build linux || darwin

package schema

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

func tryHistoryLock(path string, claim int64, exclusive bool) (func(), error) {
	// ID-prefixed flat artifacts are swept. The lock must survive the sweep
	// or another process could take the same claim on a new inode.
	id := strings.TrimSuffix(filepath.Base(path), SessionTranscriptSuffix)
	name := filepath.Join(filepath.Dir(path), "."+id+".history-lock")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	kind := int16(unix.F_RDLCK)
	if exclusive {
		kind = unix.F_WRLCK
	}
	if err := LockTranscriptByte(f, claim, kind, false); err != nil {
		_ = f.Close()
		if claim == admissionByte && errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrTranscriptBusy
		}
		return nil, err
	}
	// A fork can retain this open description until exec. Release only
	// our byte before closing, even if the name changed during acquisition.
	release := sync.OnceFunc(func() {
		_ = LockTranscriptByte(f, claim, unix.F_UNLCK, false)
		_ = f.Close()
	})
	if err := checkTranscriptLock(f); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// LockTranscriptByte binds a claim to an open file description. Closing an
// unrelated reader in this process must never release a writer's claim.
func LockTranscriptByte(f *os.File, start int64, kind int16, wait bool) error {
	cmd := ofdSetLock
	if wait {
		cmd = ofdSetLockWait
	}
	lock := unix.Flock_t{Type: kind, Start: start, Len: 1}
	for {
		err := unix.FcntlFlock(f.Fd(), cmd, &lock)
		if err == unix.EACCES || err == unix.EAGAIN {
			return unix.EWOULDBLOCK
		}
		if err != unix.EINTR {
			return err
		}
	}
}
