//go:build darwin

package hub

import (
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func checkLegacyTranscriptFD(fd uintptr, fs *unix.Statfs_t) (bool, error) {
	if fs.Flags&unix.MNT_LOCAL == 0 || unix.ByteSliceToString(fs.Fstypename[:]) != "apfs" {
		return false, errors.ErrUnsupported
	}
	// XNU's FSIOC_FD_ONLY_OPEN_ONCE (_IOWR('A', 21, uint32_t)) checks
	// vnode usecount against our one fresh open. Other readers also defer.
	const onlyOpenOnce = 0xc0044115
	var zero uint32
	_, _, errno := syscall.Syscall6(syscall.SYS_FFSCTL, fd, onlyOpenOnce, uintptr(unsafe.Pointer(&zero)), 0, 0, 0)
	switch errno {
	case 0:
		return true, nil
	case unix.EBUSY:
		return false, nil
	default:
		return false, errno
	}
}
