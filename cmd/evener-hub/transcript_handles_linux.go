//go:build linux

package hub

import (
	"errors"

	"golang.org/x/sys/unix"
)

func checkLegacyTranscriptFD(fd uintptr, fs *unix.Statfs_t) (bool, error) {
	// Limit the proof to native ext inodes. A lease on a stacked filesystem
	// need not cover handles on its backing file.
	if fs.Type != unix.EXT4_SUPER_MAGIC {
		return false, errors.ErrUnsupported
	}
	// A read lease conflicts with every open writer, including an inherited
	// file description. Drop it immediately: a new writer can trigger SIGIO
	// (ignored by Go by default) and block until the lease is released.
	_, err := unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_RDLCK)
	if err == unix.EAGAIN {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = unix.FcntlInt(fd, unix.F_SETLEASE, unix.F_UNLCK)
	return err == nil, err
}
