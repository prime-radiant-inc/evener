//go:build linux || darwin

package hub

import (
	"errors"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// checkLegacyTranscriptHandles checks for existing writers on a fresh,
// read-only pin before ArchiveIdle opens its own writable descriptor. The
// caller keeps the pin, verifies identity and separately excludes reopens.
func checkLegacyTranscriptHandles(f *os.File) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	defer runtime.KeepAlive(f)
	fd := f.Fd()
	flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || flags&unix.O_ACCMODE != unix.O_RDONLY {
		return false, errors.ErrUnsupported
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(fd), &fs); err != nil {
		return false, err
	}
	return checkLegacyTranscriptFD(fd, &fs)
}
