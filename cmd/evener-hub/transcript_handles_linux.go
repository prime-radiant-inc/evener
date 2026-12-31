//go:build linux

package hub

import (
	"golang.org/x/sys/unix"
)

func checkLegacyTranscriptFD(fd uintptr, fs *unix.Statfs_t) (bool, error) {
	// A lease on a stacked filesystem need not cover its backing inode.
	// Skip an unverified mount without delaying work on other volumes.
	switch fs.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC:
	default:
		return false, nil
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
