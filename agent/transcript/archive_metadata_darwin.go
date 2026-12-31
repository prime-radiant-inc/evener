package transcript

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func idleChangeTime(st *syscall.Stat_t) syscall.Timespec { return st.Ctimespec }

// Only the filesystem can transfer Apple's protected provenance attribute.
// Check access policy before cloning any content into the staging slot.
func cloneIdleStage(src, dir *os.File, name string, source os.FileInfo) (bool, error) {
	defer runtime.KeepAlive(src)
	defer runtime.KeepAlive(dir)
	fd := int(src.Fd())
	if _, err := unix.Fgetxattr(fd, idleProvenance, nil); errors.Is(err, unix.ENOATTR) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if source.Mode() != source.Mode().Perm() {
		return false, ErrIdleSourceMetadata
	}
	if err := checkIdleFlags(fd, source.Sys().(*syscall.Stat_t), ErrIdleSourceMetadata); err != nil {
		return false, err
	}
	if err := unix.Fclonefileat(fd, int(dir.Fd()), name, 0); err != nil {
		return false, err
	}
	return true, nil
}

// The attribute operations must follow the open inode across rename. Go's
// libSystem wrappers only expose the path-based variants.
func checkIdleFlags(fd int, st *syscall.Stat_t, refusal error) error {
	if st.Flags != 0 {
		return fmt.Errorf("idle archive file flags: %w", refusal)
	}
	// Darwin keeps ACLs outside the xattr list. Request the result size and
	// attrreference_t only: any security payload is unsupported, even if it
	// would not fit in the result buffer.
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_EXTENDED_SECURITY}
	var result struct {
		Size   uint32
		Offset int32
		Length uint32
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_FGETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&result)), unsafe.Sizeof(result), unix.FSOPT_REPORT_FULLSIZE, 0)
	if errno != 0 {
		return errno
	}
	if result.Size != uint32(unsafe.Sizeof(result)) || result.Length != 0 {
		return fmt.Errorf("idle archive ACL: %w", refusal)
	}
	return nil
}

func setIdleModTime(fd int, mtime unix.Timespec) error {
	attrs := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_MODTIME}
	_, _, errno := syscall.Syscall6(syscall.SYS_FSETATTRLIST, uintptr(fd), uintptr(unsafe.Pointer(&attrs)),
		uintptr(unsafe.Pointer(&mtime)), unsafe.Sizeof(mtime), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func reserveIdleRestore(dst *os.File, size int64) error {
	defer runtime.KeepAlive(dst)
	store := unix.Fstore_t{Flags: unix.F_ALLOCATEALL, Posmode: unix.F_PEOFPOSMODE, Length: size}
	if err := unix.FcntlFstore(dst.Fd(), unix.F_PREALLOCATE, &store); err != nil {
		return err
	}
	if store.Bytesalloc < size {
		return unix.ENOSPC
	}
	return dst.Truncate(size)
}
