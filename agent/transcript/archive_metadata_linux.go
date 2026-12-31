package transcript

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

func idleChangeTime(st *syscall.Stat_t) syscall.Timespec { return st.Ctim }

func cloneIdleStage(_, _ *os.File, _ string, _ os.FileInfo) (bool, error) {
	return false, nil
}

func checkIdleFlags(fd int, _ *syscall.Stat_t) error {
	flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
	if err != nil {
		return err
	}
	// FS_EXTENT_FL describes the filesystem's block mapping, not user policy.
	const extentFlag = 0x80000
	if flags&^extentFlag != 0 {
		return fmt.Errorf("idle archive file flags: %w", errors.ErrUnsupported)
	}
	return nil
}

func setIdleModTime(fd int, mtime unix.Timespec) error {
	return unix.UtimesNanoAt(fd, "", []unix.Timespec{{Nsec: unix.UTIME_OMIT}, mtime}, unix.AT_EMPTY_PATH)
}

func reserveIdleRestore(dst *os.File, size int64) error {
	defer runtime.KeepAlive(dst)
	return unix.Fallocate(int(dst.Fd()), 0, 0, size)
}
