//go:build dst

package kernel

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"simrt"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	pass     = 0
	always   = 1
	pathAt   = 2
	pathOnly = 3
	stdio    = 4
)

func classes() *[1024]uint8 {
	t := new([1024]uint8)
	for i := range t {
		t[i] = always
	}
	set := func(c uint8, nrs ...int) {
		for _, n := range nrs {
			t[n] = c
		}
	}
	set(pass, unix.SYS_MMAP, unix.SYS_MUNMAP, unix.SYS_MADVISE, unix.SYS_MPROTECT, unix.SYS_MSYNC, unix.SYS_MREMAP,
		unix.SYS_PREAD64, unix.SYS_GETDENTS64, unix.SYS_EPOLL_CREATE1, unix.SYS_EPOLL_CTL, unix.SYS_EPOLL_WAIT, unix.SYS_EPOLL_PWAIT,
		unix.SYS_GETUID, unix.SYS_GETEUID, unix.SYS_GETGID, unix.SYS_GETEGID, unix.SYS_GETGROUPS, unix.SYS_UNAME, unix.SYS_SYSINFO,
		unix.SYS_GETRLIMIT, unix.SYS_GETRUSAGE, unix.SYS_FADVISE64, unix.SYS_FSTATFS, unix.SYS_INOTIFY_ADD_WATCH, unix.SYS_INOTIFY_RM_WATCH,
		unix.SYS_EVENTFD2, unix.SYS_SCHED_GETAFFINITY, unix.SYS_GETTID)
	set(stdio, unix.SYS_READ, unix.SYS_READV, unix.SYS_FSTAT, unix.SYS_LSEEK, unix.SYS_IOCTL)
	set(pathAt, unix.SYS_NEWFSTATAT, unix.SYS_STATX, unix.SYS_READLINKAT, unix.SYS_FACCESSAT, unix.SYS_FACCESSAT2)
	set(pathOnly, unix.SYS_STAT, unix.SYS_LSTAT, unix.SYS_ACCESS, unix.SYS_READLINK, unix.SYS_STATFS, unix.SYS_GETXATTR, unix.SYS_LISTXATTR, unix.SYS_LGETXATTR, unix.SYS_LLISTXATTR)
	return t
}

func raw(trap uintptr, a [6]uintptr) (uintptr, uintptr) {
	r, _, e := syscall.RawSyscall6(trap, a[0], a[1], a[2], a[3], a[4], a[5])
	return r, uintptr(e)
}

//go:nocheckptr
func cstr(p uintptr) string {
	if p == 0 {
		return ""
	}
	b := (*[1 << 16]byte)(unsafe.Pointer(p))
	n := 0
	for b[n] != 0 {
		n++
	}
	return string(b[:n])
}

//go:nocheckptr
func mem(p, n uintptr) []byte {
	if n == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(p)), n)
}

func fail(e syscall.Errno) (uintptr, uintptr) { return ^uintptr(0), uintptr(e) }

const (
	atFDCWD = ^uintptr(99) // -100
	minus1  = ^uintptr(0)
)

// trap answers one system call.
func (k *Kernel) trap(p *Proc, gp, nr uintptr, a [6]uintptr) {
	image := p.Image
	if mutates(nr, a) {
		p.Ops++
		if k.crashDue(p, nr, a) {
			p.crashAt, p.Crashed = 0, true
			k.crashIn(p, nr, a)
			return
		}
		if errno, failed := k.failDue(p, nr, a); failed {
			r, e := fail(errno)
			simrt.Finish(gp, r, 0, e, true)
			return
		}
		if r, e, failed := k.diskFault(p, nr, a); failed {
			simrt.Finish(gp, r, 0, e, true)
			return
		}
		if h := k.holdDue(p, nr, a); h != nil {
			k.Trace.add(p, "slow", unixName(nr)+" "+k.short(k.target(p, nr, a)))
			if h.Locks > 0 {
				of := gp
				if h.Any {
					of = 0
				}
				simrt.Stall(of, p.Image, int32(h.Locks), int64(h.For))
				r, e := k.call(p, nr, a)
				simrt.Finish(gp, r, 0, e, true)
				return
			}
			call := func() (uintptr, uintptr) { return k.call(p, nr, a) }
			if h.After {
				r, e := call()
				call = func() (uintptr, uintptr) { return r, e }
			}
			h.Begin()
			k.wait(gp, image, h.For, func() (uintptr, uintptr, bool) { return 0, 0, false }, call)
			return
		}
	}
	if len(p.On.Disk.Bad) > 0 {
		if b := k.badFile(p, nr, a); b != nil {
			end := func() (uintptr, uintptr) { return fail(b.Errno) }
			if b.Errno == 0 {
				end = func() (uintptr, uintptr) { return k.call(p, nr, a) }
			}
			if b.After > 0 {
				k.wait(gp, image, b.After, func() (uintptr, uintptr, bool) { return 0, 0, false }, end)
			} else {
				r, e := end()
				simrt.Finish(gp, r, 0, e, true)
			}
			return
		}
	}
	if a[0] > 2 && slices.Contains(reads, int(nr)) { // looked at only for the sake of bad files
		r, e := raw(nr, a)
		simrt.Finish(gp, r, 0, e, true)
		return
	}
	switch int(nr) {
	case unix.SYS_READ:
		if fd := p.realFD(int(int32(a[0]))); fd >= 0 && fifo(fd) {
			a[0] = uintptr(fd)
			k.readPipe(p, gp, a)
			return
		}
	case unix.SYS_WRITE:
		if fd := p.realFD(int(int32(a[0]))); fd >= 0 && fifo(fd) && (a[0] < 3 || blocks(fd)) {
			a[0] = uintptr(fd)
			k.writePipe(p, gp, a)
			return
		}
	case unix.SYS_FLOCK:
		k.flock(p, gp, a)
		return
	case unix.SYS_FCNTL:
		switch cmd := int(a[1]); cmd {
		case unix.F_SETLK, unix.F_SETLKW, unix.F_GETLK:
			k.recordLock(p, gp, a)
			return
		case unix.F_OFD_SETLKW:
			a[0] = uintptr(p.realFD(int(int32(a[0]))))
			a[1] = unix.F_OFD_SETLK
			k.ofd(a[2])
			k.wait(gp, image, -1, func() (uintptr, uintptr, bool) {
				r, e := raw(nr, a)
				return r, e, e != uintptr(syscall.EAGAIN) && e != uintptr(syscall.EACCES)
			}, nil)
			return
		}
	case unix.SYS_POLL, unix.SYS_PPOLL:
		k.poll(p, gp, nr, a)
		return
	case unix.SYS_WAIT4, unix.SYS_WAITID:
		k.waitChild(p, gp, nr, a)
		return
	case unix.SYS_NANOSLEEP, unix.SYS_CLOCK_NANOSLEEP:
		ts := a[0]
		if int(nr) == unix.SYS_CLOCK_NANOSLEEP {
			ts = a[2]
		}
		d := binary.LittleEndian.Uint64(mem(ts, 16))*1e9 + binary.LittleEndian.Uint64(mem(ts+8, 8))
		k.wait(gp, image, time.Duration(d), func() (uintptr, uintptr, bool) { return 0, 0, false }, func() (uintptr, uintptr) { return 0, 0 })
		return
	case unix.SYS_FSYNC, unix.SYS_FDATASYNC, unix.SYS_SYNC_FILE_RANGE:
		if f := p.fds[int(a[0])]; f != nil {
			k.Trace.file(p, "fsync", f.path, 0)
		}
		if p.On.Disk.SyncDelay > 0 {
			p.On.Disk.Slowed()
			k.wait(gp, image, p.On.Disk.SyncDelay, func() (uintptr, uintptr, bool) { return 0, 0, false }, func() (uintptr, uintptr) { return k.call(p, unix.SYS_FSYNC, a) })
			return
		}
		r, e := k.call(p, unix.SYS_FSYNC, a)
		simrt.Finish(gp, r, 0, e, false)
		return
	case unix.SYS_KILL, unix.SYS_PIDFD_SEND_SIGNAL:
		r, e := k.kill(p, nr, a)
		if !p.Exited && !p.Ending {
			simrt.Finish(gp, r, 0, e, false)
		}
		return
	}
	r, e := k.call(p, nr, a)
	// A state-changing call is a natural place for another goroutine or
	// process to run next.
	simrt.Finish(gp, r, 0, e, !mutates(nr, a) || simrt.Draw()&3 != 0)
}

func (k *Kernel) badFile(p *Proc, nr uintptr, a [6]uintptr) *BadFiles {
	op, path := "", ""
	counts := true
	switch int(nr) {
	case unix.SYS_READ, unix.SYS_PREAD64, unix.SYS_READV:
		if f := p.fds[p.realFD(int(a[0]))]; f != nil {
			op, path = "read", f.path
		}
	case unix.SYS_OPENAT:
		op, path = "read", cstr(a[1])
		if a[2]&(unix.O_CREAT|unix.O_TRUNC|unix.O_WRONLY|unix.O_RDWR) != 0 {
			op = "write"
		}
	case unix.SYS_WRITE, unix.SYS_PWRITE64, unix.SYS_WRITEV, unix.SYS_FTRUNCATE, unix.SYS_TRUNCATE:
		op, path = "write", k.target(p, nr, a)
	case unix.SYS_FSYNC, unix.SYS_FDATASYNC:
		op, path = "sync", k.target(p, nr, a)
	case unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2:
		op, path = "replace", cstr(a[3])
	case unix.SYS_RENAME:
		op, path = "replace", cstr(a[1])
	case unix.SYS_UNLINKAT, unix.SYS_UNLINK:
		op, path = "replace", k.target(p, nr, a)
		counts = !strings.Contains(filepath.Base(path), ".tmp") // what was to replace the file goes, and the file stays
	default:
		return nil
	}
	b := p.On.Disk.bad(op, k.short(path))
	if b != nil {
		how := " fails for "
		if b.Errno == 0 {
			how = " is slow for "
		}
		k.Trace.add(p, "disk", op+how+k.short(path))
		if counts {
			b.Begin()
		}
	}
	return b
}

// mutates reports whether a call changes state other processes can see.
func mutates(nr uintptr, a [6]uintptr) bool {
	switch int(nr) {
	case unix.SYS_WRITE, unix.SYS_PWRITE64, unix.SYS_WRITEV, unix.SYS_PWRITEV, unix.SYS_FTRUNCATE, unix.SYS_TRUNCATE,
		unix.SYS_MKDIR, unix.SYS_MKDIRAT, unix.SYS_MKNODAT, unix.SYS_RMDIR, unix.SYS_UNLINK, unix.SYS_UNLINKAT, unix.SYS_RENAME, unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2,
		unix.SYS_LINK, unix.SYS_LINKAT, unix.SYS_SYMLINK, unix.SYS_SYMLINKAT, unix.SYS_FSYNC, unix.SYS_FDATASYNC, unix.SYS_COPY_FILE_RANGE, unix.SYS_FALLOCATE:
		return true
	case unix.SYS_OPENAT:
		return a[2]&(unix.O_CREAT|unix.O_TRUNC) != 0
	case unix.SYS_OPEN:
		return a[1]&(unix.O_CREAT|unix.O_TRUNC) != 0
	}
	return false
}

func (k *Kernel) crashIn(p *Proc, nr uintptr, a [6]uintptr) {
	what := unixName(nr)
	switch p.crashTo {
	case During:
		if (int(nr) == unix.SYS_WRITE || int(nr) == unix.SYS_PWRITE64) && a[2] > 1 {
			a[2] = 1 + uintptr(simrt.Draw())%(a[2]-1)
		}
		k.call(p, nr, a)
		what = "part way through " + what
	case After:
		k.call(p, nr, a)
		what = "right after " + what
	default:
		what = "right before " + what
	}
	target := k.target(p, nr, a)
	k.end(p, uint32(syscall.SIGKILL), "crashed "+what+" "+k.short(target))
}

func (k *Kernel) target(p *Proc, nr uintptr, a [6]uintptr) string {
	switch int(nr) {
	case unix.SYS_WRITE, unix.SYS_PWRITE64, unix.SYS_WRITEV, unix.SYS_FTRUNCATE, unix.SYS_FSYNC, unix.SYS_FDATASYNC:
		if f := p.fds[p.realFD(int(a[0]))]; f != nil {
			return f.path
		}
	case unix.SYS_OPENAT, unix.SYS_MKDIRAT, unix.SYS_MKNODAT, unix.SYS_UNLINKAT, unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2, unix.SYS_LINKAT:
		return cstr(a[1])
	case unix.SYS_SYMLINKAT:
		return cstr(a[2])
	case unix.SYS_OPEN, unix.SYS_MKDIR, unix.SYS_UNLINK, unix.SYS_RENAME, unix.SYS_RMDIR, unix.SYS_LINK, unix.SYS_TRUNCATE:
		return cstr(a[0])
	}
	return ""
}

// Short cuts the root off a path.
func (k *Kernel) Short(path string) string { return k.short(path) }

func (k *Kernel) short(path string) string { return strings.TrimPrefix(path, k.Root+"/") }

func (k *Kernel) diskFault(p *Proc, nr uintptr, a [6]uintptr) (uintptr, uintptr, bool) {
	size := int64(0)
	switch int(nr) {
	case unix.SYS_WRITE, unix.SYS_PWRITE64:
		if int(a[0]) < 3 || !k.onDisk(p, int(a[0])) {
			return 0, 0, false
		}
		size = int64(a[2])
	case unix.SYS_OPENAT:
		if a[2]&unix.O_CREAT == 0 {
			return 0, 0, false
		}
		if _, err := os.Lstat(cstr(a[1])); err == nil {
			return 0, 0, false
		}
	case unix.SYS_MKDIRAT, unix.SYS_MKNODAT, unix.SYS_MKDIR, unix.SYS_LINKAT, unix.SYS_SYMLINKAT:
	default:
		return 0, 0, false
	}
	p.On.Disk.Written += size
	if p.On.Disk.FullAfter >= 0 && !p.On.Disk.Full {
		if p.On.Disk.FullAfter -= size; p.On.Disk.FullAfter < 0 {
			p.On.Disk.Full = true
			left := size + p.On.Disk.FullAfter
			p.On.Disk.FullAfter = -1
			k.Trace.add(p, "disk", "full")
			if left > 0 {
				p.On.Disk.Short()
				a[2] = uintptr(left)
				r, e := k.call(p, nr, a)
				return r, e, true
			}
		}
	}
	if p.On.Disk.Full {
		k.Trace.add(p, "disk", "no space for "+k.short(k.target(p, nr, a)))
		p.On.Disk.Short()
		r, e := fail(syscall.ENOSPC)
		return r, e, true
	}
	return 0, 0, false
}

func (k *Kernel) onDisk(p *Proc, fd int) bool {
	f := p.fds[fd]
	return f != nil && strings.HasPrefix(f.path, k.Root)
}

// do runs a system call that never waits, see call.
func (k *Kernel) do(p *Proc, nr uintptr, a [6]uintptr) (uintptr, uintptr) {
	switch int(nr) {
	case unix.SYS_FSYNC, unix.SYS_FDATASYNC:
		return 0, 0
	case unix.SYS_OPENAT, unix.SYS_OPENAT2:
		path, dir := k.path(p, a[0], a[1])
		how := a[2]
		if int(nr) == unix.SYS_OPENAT2 {
			how = uintptr(binary.LittleEndian.Uint64(mem(a[2], 8)))
		}
		if dir {
			a[0], a[1] = atFDCWD, k.cpath(path)
		}
		existed := true
		if how&unix.O_CREAT != 0 {
			var st unix.Stat_t
			existed = unix.Fstatat(int(int32(a[0])), pathOr(path, a[1]), &st, unix.AT_SYMLINK_NOFOLLOW) == nil
		}
		r, e := raw(nr, a)
		if e != 0 {
			return r, e
		}
		full := path
		if !dir {
			full = k.fdPath(p, int(int32(a[0])), cstr(a[1]))
		}
		k.track(p, int(r), full, int(how), how&unix.O_CLOEXEC != 0)
		if !existed {
			k.stampFD(int(r))
			k.stampDir(full)
			k.Trace.file(p, "create", full, 0)
		} else if how&unix.O_TRUNC != 0 {
			k.stampFD(int(r))
		}
		return r, 0
	case unix.SYS_OPEN:
		return k.do(p, unix.SYS_OPENAT, [6]uintptr{atFDCWD, a[0], a[1], a[2]})
	case unix.SYS_CLOSE:
		fd := int(int32(a[0]))
		if fd >= 0 && fd < 3 {
			return 0, 0
		}
		if err := k.closeFD(p, fd); err != nil {
			return fail(err.(syscall.Errno))
		}
		return 0, 0
	case unix.SYS_WRITE, unix.SYS_PWRITE64, unix.SYS_WRITEV, unix.SYS_PWRITEV:
		fd := p.realFD(int(int32(a[0])))
		if fd < 0 {
			return a[2], 0
		}
		a[0] = uintptr(fd)
		if f := p.fds[fd]; k.Edit != nil && f != nil && int(nr) == unix.SYS_WRITE && strings.HasPrefix(f.path, k.Root) {
			watch(func() { k.Edit(p, f.path, mem(a[1], a[2])) })
		}
		r, e := raw(nr, a)
		k.wakeReaders()
		if f := p.fds[fd]; f != nil && e == 0 && strings.HasPrefix(f.path, k.Root) {
			k.stampFD(fd)
			if int(nr) == unix.SYS_WRITE || int(nr) == unix.SYS_PWRITE64 {
				k.Trace.write(p, f.path, mem(a[1], r))
			}
		}
		return r, e
	case unix.SYS_READ, unix.SYS_READV, unix.SYS_PREAD64, unix.SYS_FSTAT, unix.SYS_LSEEK, unix.SYS_IOCTL:
		fd := p.realFD(int(int32(a[0])))
		if fd < 0 {
			if int(nr) == unix.SYS_READ {
				return 0, 0
			}
			return fail(syscall.EBADF)
		}
		a[0] = uintptr(fd)
		return raw(nr, a)
	case unix.SYS_FTRUNCATE, unix.SYS_FALLOCATE:
		r, e := raw(nr, a)
		if e == 0 {
			k.stampFD(int(a[0]))
			if f := p.fds[int(a[0])]; f != nil {
				k.Trace.file(p, "truncate", f.path, int(a[1]))
			}
		}
		return r, e
	case unix.SYS_COPY_FILE_RANGE, unix.SYS_SENDFILE:
		return fail(syscall.ENOSYS)
	case unix.SYS_MKDIRAT, unix.SYS_MKNODAT, unix.SYS_UNLINKAT, unix.SYS_FCHMODAT, unix.SYS_UTIMENSAT, unix.SYS_FCHOWNAT, unix.SYS_FCHMODAT2,
		unix.SYS_NEWFSTATAT, unix.SYS_STATX, unix.SYS_READLINKAT, unix.SYS_FACCESSAT, unix.SYS_FACCESSAT2:
		path, dir := k.path(p, a[0], a[1])
		if dir {
			a[0], a[1] = atFDCWD, k.cpath(path)
		}
		r, e := raw(nr, a)
		if e == 0 && (int(nr) == unix.SYS_MKDIRAT || int(nr) == unix.SYS_MKNODAT || int(nr) == unix.SYS_UNLINKAT) {
			if !dir {
				path = k.fdPath(p, int(int32(a[0])), path)
			}
			k.stampDir(path)
			if int(nr) != unix.SYS_UNLINKAT {
				k.stamp(path)
			} else {
				k.Trace.file(p, "remove", path, 0)
			}
		}
		return r, e
	case unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2, unix.SYS_LINKAT:
		from, d1 := k.path(p, a[0], a[1])
		to, d2 := k.path(p, a[2], a[3])
		if d1 {
			a[0], a[1] = atFDCWD, k.cpath(from)
		} else {
			from = k.fdPath(p, int(int32(a[0])), from)
		}
		var keep []byte
		if d2 {
			keep = append([]byte(to), 0)
			a[2], a[3] = atFDCWD, uintptr(unsafe.Pointer(&keep[0]))
		} else {
			to = k.fdPath(p, int(int32(a[2])), to)
		}
		r, e := raw(nr, a)
		_ = keep
		if e == 0 {
			k.stampDir(from)
			k.stampDir(to)
			if int(nr) == unix.SYS_LINKAT {
				k.Trace.file(p, "link", to, 0)
			} else {
				k.Trace.rename(p, from, to)
			}
		}
		return r, e
	case unix.SYS_SYMLINKAT:
		path, dir := k.path(p, a[1], a[2])
		if dir {
			a[1], a[2] = atFDCWD, k.cpath(path)
		} else {
			path = k.fdPath(p, int(int32(a[1])), path)
		}
		r, e := raw(nr, a)
		if e == 0 {
			k.stampDir(path)
		}
		return r, e
	case unix.SYS_RENAME:
		return k.do(p, unix.SYS_RENAMEAT2, [6]uintptr{atFDCWD, a[0], atFDCWD, a[1], 0})
	case unix.SYS_MKDIR:
		return k.do(p, unix.SYS_MKDIRAT, [6]uintptr{atFDCWD, a[0], a[1]})
	case unix.SYS_UNLINK:
		return k.do(p, unix.SYS_UNLINKAT, [6]uintptr{atFDCWD, a[0], 0})
	case unix.SYS_RMDIR:
		return k.do(p, unix.SYS_UNLINKAT, [6]uintptr{atFDCWD, a[0], unix.AT_REMOVEDIR})
	case unix.SYS_LINK:
		return k.do(p, unix.SYS_LINKAT, [6]uintptr{atFDCWD, a[0], atFDCWD, a[1], 0})
	case unix.SYS_SYMLINK:
		return k.do(p, unix.SYS_SYMLINKAT, [6]uintptr{a[0], atFDCWD, a[1]})
	case unix.SYS_STAT, unix.SYS_LSTAT, unix.SYS_ACCESS, unix.SYS_READLINK, unix.SYS_STATFS, unix.SYS_CHMOD, unix.SYS_TRUNCATE,
		unix.SYS_GETXATTR, unix.SYS_LISTXATTR, unix.SYS_LGETXATTR, unix.SYS_LLISTXATTR, unix.SYS_CHOWN, unix.SYS_LCHOWN:
		if path, dir := k.path(p, atFDCWD, a[0]); dir {
			a[0] = k.cpath(path)
		}
		return raw(nr, a)
	case unix.SYS_DUP, unix.SYS_DUP2, unix.SYS_DUP3:
		if int(nr) != unix.SYS_DUP {
			return fail(syscall.ENOSYS)
		}
		a[0] = uintptr(p.realFD(int(int32(a[0]))))
		r, e := raw(nr, a)
		if e == 0 {
			k.copyFile(p, int(a[0]), int(r), false)
		}
		return r, e
	case unix.SYS_FCNTL:
		a[0] = uintptr(p.realFD(int(int32(a[0]))))
		switch int(a[1]) {
		case unix.F_DUPFD, unix.F_DUPFD_CLOEXEC:
			r, e := raw(nr, a)
			if e == 0 {
				k.copyFile(p, int(a[0]), int(r), int(a[1]) == unix.F_DUPFD_CLOEXEC)
			}
			return r, e
		case unix.F_SETFD:
			if f := p.fds[int(a[0])]; f != nil {
				f.cloexec = a[2]&unix.FD_CLOEXEC != 0
			}
			return 0, 0
		}
		r, e := raw(nr, a)
		if e == 0 && int(a[1]) == unix.F_OFD_SETLK {
			k.wake()
		}
		return r, e
	case unix.SYS_PIPE2, unix.SYS_PIPE:
		r, e := raw(nr, a)
		if e == 0 {
			b := mem(a[0], 8)
			for i := 0; i < 8; i += 4 {
				k.track(p, int(binary.LittleEndian.Uint32(b[i:])), "pipe", 0, true)
			}
		}
		return r, e
	case unix.SYS_INOTIFY_INIT1, unix.SYS_MEMFD_CREATE, unix.SYS_EPOLL_CREATE1, unix.SYS_EVENTFD2:
		r, e := raw(nr, a)
		if e == 0 {
			k.track(p, int(r), unixName(nr), 0, true)
		}
		return r, e
	case unix.SYS_GETPID, unix.SYS_GETTID:
		return uintptr(p.Pid), 0
	case unix.SYS_GETPPID:
		return uintptr(p.Ppid), 0
	case unix.SYS_GETPGID, unix.SYS_GETSID, unix.SYS_GETPGRP:
		t := p
		if int(nr) != unix.SYS_GETPGRP && a[0] != 0 {
			if t = p.On.Proc(int(a[0])); t == nil {
				return fail(syscall.ESRCH)
			}
		}
		if int(nr) == unix.SYS_GETSID {
			return uintptr(t.Sid), 0
		}
		return uintptr(t.Pgid), 0
	case unix.SYS_SETPGID:
		return 0, 0
	case unix.SYS_SETSID:
		p.Sid, p.Pgid = p.Pid, p.Pid
		return uintptr(p.Pid), 0
	case unix.SYS_CLOCK_GETTIME:
		now := time.Now().UnixNano()
		switch int(a[0]) {
		case unix.CLOCK_BOOTTIME, unix.CLOCK_MONOTONIC, unix.CLOCK_MONOTONIC_RAW, unix.CLOCK_MONOTONIC_COARSE:
			now -= p.On.bootAt
		}
		b := mem(a[1], 16)
		binary.LittleEndian.PutUint64(b, uint64(now/1e9))
		binary.LittleEndian.PutUint64(b[8:], uint64(now%1e9))
		return 0, 0
	case unix.SYS_GETTIMEOFDAY:
		now := time.Now().UnixNano()
		b := mem(a[0], 16)
		binary.LittleEndian.PutUint64(b, uint64(now/1e9))
		binary.LittleEndian.PutUint64(b[8:], uint64(now%1e9/1e3))
		return 0, 0
	case unix.SYS_GETRANDOM:
		simrt.Fill(mem(a[0], a[1]))
		return a[1], 0
	case unix.SYS_GETCWD:
		b := mem(a[0], a[1])
		n := copy(b, p.Cwd+"\x00")
		return uintptr(n), 0
	case unix.SYS_CHDIR:
		path, _ := k.path(p, atFDCWD, a[0])
		if st, err := os.Stat(path); err != nil || !st.IsDir() {
			return fail(syscall.ENOENT)
		}
		p.Cwd = path
		return 0, 0
	case unix.SYS_PIDFD_OPEN:
		t := p.On.Proc(int(a[0]))
		if t == nil {
			return fail(syscall.ESRCH)
		}
		var fds [2]int
		if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
			return fail(syscall.EMFILE)
		}
		f := k.track(p, fds[0], "pidfd", 0, true)
		f.pidfd = t
		w := fds[1]
		t.onExit = append(t.onExit, func() { unix.Close(w) })
		return uintptr(fds[0]), 0
	case unix.SYS_SETPRIORITY, unix.SYS_PRLIMIT64, unix.SYS_SETRLIMIT, unix.SYS_PRCTL, unix.SYS_UMASK, unix.SYS_SCHED_SETAFFINITY, unix.SYS_IOPRIO_SET:
		if int(nr) == unix.SYS_PRLIMIT64 && a[2] == 0 || int(nr) == unix.SYS_PRCTL {
			return raw(nr, a)
		}
		return 0, 0
	case unix.SYS_GETPRIORITY:
		return 20, 0
	case unix.SYS_UNAME:
		return p.On.uname(a)
	case unix.SYS_SOCKET, unix.SYS_SOCKETPAIR:
		return fail(syscall.EAFNOSUPPORT)
	case unix.SYS_GETSOCKOPT:
		return k.sockopt(p, a)
	case unix.SYS_FCHMOD, unix.SYS_FCHOWN, unix.SYS_FUTIMESAT, unix.SYS_FSETXATTR, unix.SYS_FGETXATTR, unix.SYS_FLISTXATTR,
		unix.SYS_SETXATTR, unix.SYS_LSETXATTR, unix.SYS_FREMOVEXATTR, unix.SYS_REMOVEXATTR, unix.SYS_FCHDIR:
		return raw(nr, a)
	}
	k.gap(p, fmt.Sprintf("system call %d %s", nr, unixName(nr)))
	return raw(nr, a)
}

// gap reports something a program relied on that this machine does not have.
// Whatever the program did next may differ from a real machine.
func (k *Kernel) gap(p *Proc, what string) {
	if k.gaps[what]++; k.gaps[what] == 1 && k.OnGap != nil {
		k.OnGap(p, what)
	}
}

// tmp keeps the machine's temporary directories inside its root.
func (m *Machine) tmp(s string) (string, bool) {
	s = strings.TrimPrefix(s, "/var")
	if s == "/tmp" || strings.HasPrefix(s, "/tmp/") {
		return m.Root + s, true
	}
	return "", false
}

// file is the path of a file of p's machine as the simulator reaches it.
func (p *Proc) file(s string) string {
	if t, ok := p.On.tmp(s); ok {
		return t
	}
	if !filepath.IsAbs(s) {
		return filepath.Join(p.Cwd, s)
	}
	return filepath.Clean(s)
}

func pathOr(path string, p uintptr) string {
	if path != "" {
		return path
	}
	return cstr(p)
}

// path resolves a path argument. whole is true when the result is absolute
// and differs from what the kernel would read, so the call must use it.
func (k *Kernel) path(p *Proc, dirfd, ptr uintptr) (path string, whole bool) {
	s := cstr(ptr)
	if k.Outside != nil && s != "" && s[0] == '/' && !strings.HasPrefix(s, k.Root) && !strings.HasPrefix(s, "/tmp") {
		k.Outside[s]++
	}
	if strings.HasPrefix(s, "/proc/") {
		if t := k.procPath(p, s); t != "" {
			return t, true
		}
		return s, false
	}
	if t, ok := p.On.tmp(s); ok {
		return t, true
	}
	if filepath.IsAbs(s) {
		if t, ok := p.On.absent(s); ok {
			k.Trace.add(p, "absent", k.short(s)+" is on another machine")
			return t, true
		}
		return s, true
	}
	if int32(dirfd) == unix.AT_FDCWD {
		if s == "" {
			return s, false
		}
		return p.Cwd + "/" + s, true
	}
	return s, false
}

func (k *Kernel) fdPath(p *Proc, dirfd int, rel string) string {
	if t, ok := p.On.tmp(rel); ok {
		return t
	}
	if filepath.IsAbs(rel) {
		return rel
	}
	if f := p.fds[dirfd]; f != nil {
		return filepath.Join(f.path, rel)
	}
	return rel
}

func (k *Kernel) cpath(s string) uintptr {
	k.scratch = append(append(k.scratch[:0], s...), 0)
	return uintptr(unsafe.Pointer(&k.scratch[0]))
}

func (k *Kernel) copyFile(p *Proc, from, to int, cloexec bool) {
	f := k.track(p, to, "", 0, cloexec)
	if o := p.fds[from]; o != nil {
		f.path, f.flags, f.locked = o.path, o.flags, 0
	}
}

// File times come from the simulated clock: programs compare them.
func (k *Kernel) stampFD(fd int) {
	now := time.Now().UnixNano()
	ts := [2]unix.Timespec{{Nsec: unix.UTIME_OMIT}, {Sec: now / 1e9, Nsec: now % 1e9}}
	syscall.RawSyscall6(unix.SYS_UTIMENSAT, uintptr(fd), 0, uintptr(unsafe.Pointer(&ts)), 0, 0, 0)
}

func (k *Kernel) stamp(path string) {
	now := time.Now().UnixNano()
	ts := []unix.Timespec{{Nsec: unix.UTIME_OMIT}, {Sec: now / 1e9, Nsec: now % 1e9}}
	_ = unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, unix.AT_SYMLINK_NOFOLLOW)
}

func (k *Kernel) stampDir(path string) { k.stamp(filepath.Dir(path)) }

func (k *Kernel) ofd(p uintptr) {
	// l_pid must be zero for open-file locks.
	b := mem(p, 32)
	clear(b[24:28])
}

func (k *Kernel) flock(p *Proc, gp uintptr, a [6]uintptr) {
	fd := p.realFD(int(int32(a[0])))
	how := int(a[1])
	f := p.fds[fd]
	try := func() (uintptr, uintptr, bool) {
		r, e := raw(unix.SYS_FLOCK, [6]uintptr{uintptr(fd), uintptr(how | unix.LOCK_NB)})
		if e == uintptr(syscall.EWOULDBLOCK) && how&unix.LOCK_NB == 0 {
			return 0, 0, false
		}
		if e == 0 && f != nil {
			f.locked = how &^ unix.LOCK_NB
			if f.locked == unix.LOCK_UN {
				f.locked = 0
			}
		}
		return r, e, true
	}
	k.wait(gp, p.Image, -1, try, nil)
	if how&^unix.LOCK_NB != unix.LOCK_EX {
		k.wake()
	}
}

func (k *Kernel) poll(p *Proc, gp, nr uintptr, a [6]uintptr) {
	timeout := time.Duration(-1)
	if int(nr) == unix.SYS_POLL {
		if ms := int(int32(a[2])); ms >= 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
	} else if a[2] != 0 {
		b := mem(a[2], 16)
		timeout = time.Duration(binary.LittleEndian.Uint64(b)*1e9 + binary.LittleEndian.Uint64(b[8:]))
	}
	try := func() (uintptr, uintptr, bool) {
		r, e := raw(unix.SYS_POLL, [6]uintptr{a[0], a[1], 0})
		return r, e, e != 0 || r != 0 || timeout == 0
	}
	k.wait(gp, p.Image, timeout, try, func() (uintptr, uintptr) {
		return raw(unix.SYS_POLL, [6]uintptr{a[0], a[1], 0})
	})
}

func (k *Kernel) kill(p *Proc, nr uintptr, a [6]uintptr) (uintptr, uintptr) {
	pid, sig := int(int32(a[0])), syscall.Signal(a[1])
	if int(nr) == unix.SYS_PIDFD_SEND_SIGNAL {
		f := p.fds[pid]
		if f == nil || f.pidfd == nil {
			return fail(syscall.EBADF)
		}
		if f.pidfd.Exited {
			return fail(syscall.ESRCH)
		}
		pid = f.pidfd.Pid
	}
	var targets []*Proc
	if pid > 0 {
		if t := p.On.Proc(pid); t != nil {
			targets = append(targets, t)
		} else if t := p.On.procs[pid]; t != nil && !t.reaped {
			return 0, 0 // a zombie accepts signals
		}
	} else {
		for _, t := range p.On.Procs() {
			if t.Pgid == -pid || pid == 0 && t.Pgid == p.Pgid {
				targets = append(targets, t)
			}
		}
	}
	if len(targets) == 0 {
		return fail(syscall.ESRCH)
	}
	for _, t := range targets {
		k.Signal(t, sig)
	}
	return 0, 0
}

func (k *Kernel) waitChild(p *Proc, gp, nr uintptr, a [6]uintptr) {
	pid := int(int32(a[0]))
	options := int(a[2])
	if int(nr) == unix.SYS_WAITID {
		pid = int(int32(a[1]))
		options = int(a[3])
		if a[0] == unix.P_ALL {
			pid = -1
		} else if a[0] == unix.P_PIDFD {
			if f := p.fds[pid]; f != nil && f.pidfd != nil {
				pid = f.pidfd.Pid
			}
		}
	}
	try := func() (uintptr, uintptr, bool) {
		any := false
		var found *Proc
		for _, c := range p.On.procs {
			if c.Ppid != p.Pid || c.reaped || pid > 0 && c.Pid != pid {
				continue
			}
			any = true
			if c.Exited && (found == nil || c.Pid < found.Pid) {
				found = c
			}
		}
		if !any {
			r, e := fail(syscall.ECHILD)
			return r, e, true
		}
		if found == nil {
			return 0, 0, options&unix.WNOHANG != 0
		}
		if int(nr) == unix.SYS_WAIT4 {
			if a[1] != 0 {
				binary.LittleEndian.PutUint32(mem(a[1], 4), found.WaitStatus)
			}
			if a[3] != 0 {
				clear(mem(a[3], unsafe.Sizeof(syscall.Rusage{})))
			}
			found.reaped = true
			return uintptr(found.Pid), 0, true
		}
		if a[2] != 0 {
			b := mem(a[2], 128)
			clear(b)
			binary.LittleEndian.PutUint32(b, uint32(syscall.SIGCHLD))
			code, status := uint32(1), found.WaitStatus>>8
			if found.WaitStatus&0x7f != 0 {
				code, status = 2, found.WaitStatus&0x7f
			}
			binary.LittleEndian.PutUint32(b[8:], code)
			binary.LittleEndian.PutUint32(b[16:], uint32(found.Pid))
			binary.LittleEndian.PutUint32(b[24:], status)
		}
		if options&unix.WNOWAIT == 0 {
			found.reaped = true
		}
		return 0, 0, true
	}
	k.wait(gp, p.Image, -1, try, nil)
}

// procPath serves /proc/<pid>/... for simulated processes from files written
// on demand. It returns "" for paths the real /proc answers.
func (k *Kernel) procPath(p *Proc, path string) string {
	rest := strings.TrimPrefix(path, "/proc/")
	name, tail, _ := strings.Cut(rest, "/")
	text, ok := machine[rest]
	if rest == "stat" {
		text, ok = fmt.Sprintf("cpu  1000 0 1000 100000 0 0 0 0 0 0\nbtime %d\n", p.On.bootAt/1e9), true
	}
	if own, mine := p.On.proc(rest); mine {
		text, ok = own, true
	}
	if ok {
		file := filepath.Join(p.On.Root, ".proc", strings.ReplaceAll(rest, "/", "_"))
		_ = os.WriteFile(file, []byte(text), 0o600)
		return file
	}
	if name == "self" && !strings.HasPrefix(tail, "fd/") {
		name = strconv.Itoa(p.Pid)
	}
	pid, err := strconv.Atoi(name)
	if err != nil {
		if !strings.HasPrefix(rest, "self/fd/") {
			k.gap(p, "file "+path)
		}
		return ""
	}
	dir := filepath.Join(p.On.Root, ".proc", name)
	os.RemoveAll(dir)
	t := p.On.Proc(pid)
	if t == nil {
		return filepath.Join(dir, tail)
	}
	write := func(name, text string) {
		_ = os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600)
	}
	_ = os.MkdirAll(filepath.Join(dir, "fd"), 0o700)
	_ = os.MkdirAll(filepath.Join(dir, "fdinfo"), 0o700)
	flags, args := 0x400000, strings.Join(t.Argv, "\x00")+"\x00"
	if t.Ending {
		flags, args = flags|0x4 /* PF_EXITING */, ""
	}
	write("cmdline", args)
	write("comm", filepath.Base(t.Exe)+"\n")
	ticks := (t.Start - p.On.bootAt) / 1e7
	fields := []string{"S", strconv.Itoa(t.Ppid), strconv.Itoa(t.Pgid), strconv.Itoa(t.Sid), "0", "-1", strconv.Itoa(flags)}
	for len(fields) < 19 {
		fields = append(fields, "0")
	}
	fields = append(fields, strconv.FormatInt(ticks, 10), "0", "0", "0")
	write("stat", fmt.Sprintf("%d (%s) %s\n", t.Pid, filepath.Base(t.Exe), strings.Join(fields, " ")))
	if strings.HasPrefix(tail, "fd") {
		for _, f := range sortedFiles(t.fds) {
			n := strconv.Itoa(f.fd)
			_ = os.Symlink("/proc/self/fd/"+n, filepath.Join(dir, "fd", n))
			var b bytes.Buffer
			flags := f.flags
			if f.cloexec {
				flags |= unix.O_CLOEXEC
			}
			fmt.Fprintf(&b, "pos:\t0\nflags:\t0%o\nmnt_id:\t1\nino:\t%d\n", flags, f.ino)
			if f.locked != 0 {
				kind := "WRITE"
				if f.locked == unix.LOCK_SH {
					kind = "READ"
				}
				fmt.Fprintf(&b, "lock:\t1: FLOCK  ADVISORY  %s %d %02x:%02x:%d 0 EOF\n", kind, t.Pid, unix.Major(f.dev), unix.Minor(f.dev), f.ino)
			}
			write("fdinfo/"+n, b.String())
		}
	}
	_ = os.Symlink(t.Cwd, filepath.Join(dir, "cwd"))
	_ = os.Symlink(t.Exe, filepath.Join(dir, "exe"))
	if _, err := os.Lstat(filepath.Join(dir, tail)); err != nil && !strings.HasPrefix(tail, "fd") {
		k.gap(p, "file "+path)
	}
	return filepath.Join(dir, tail)
}

func unixName(nr uintptr) string {
	if n, ok := names[int(nr)]; ok {
		return n
	}
	return "syscall " + strconv.Itoa(int(nr))
}

var names = map[int]string{
	unix.SYS_WRITE: "write", unix.SYS_PWRITE64: "pwrite", unix.SYS_WRITEV: "writev", unix.SYS_OPENAT: "open", unix.SYS_OPEN: "open", unix.SYS_FTRUNCATE: "truncate",
	unix.SYS_MKDIRAT: "mkdir", unix.SYS_MKDIR: "mkdir", unix.SYS_MKNODAT: "bind", unix.SYS_UNLINKAT: "remove", unix.SYS_UNLINK: "remove", unix.SYS_RMDIR: "remove",
	unix.SYS_RENAMEAT: "rename", unix.SYS_RENAMEAT2: "rename", unix.SYS_RENAME: "rename", unix.SYS_LINKAT: "link", unix.SYS_LINK: "link",
	unix.SYS_SYMLINKAT: "symlink", unix.SYS_FSYNC: "fsync", unix.SYS_FDATASYNC: "fsync", unix.SYS_INOTIFY_INIT1: "inotify", unix.SYS_MEMFD_CREATE: "memfd",
}

// machine is what the simulated machine says about itself in /proc.
var machine = map[string]string{
	// Tag and value pairs of eight bytes: AT_PAGESZ 4096, AT_CLKTCK 100, AT_NULL.
	"self/auxv":                       "\x06\x00\x00\x00\x00\x00\x00\x00\x00\x10\x00\x00\x00\x00\x00\x00\x11\x00\x00\x00\x00\x00\x00\x00\x64\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00",
	"self/cgroup":                     "0::/\n",
	"self/mountinfo":                  "1 0 8:1 / / rw,relatime - ext4 /dev/root rw\n",
	"loadavg":                         "0.40 0.30 0.20 1/100 1000\n",
	"meminfo":                         "MemTotal:       16000000 kB\nMemFree:         8000000 kB\nMemAvailable:   12000000 kB\nSwapTotal:             0 kB\nSwapFree:              0 kB\n",
	"version":                         "Linux version 6.8.0 (simulated)\n",
	"cpuinfo":                         "processor\t: 0\nprocessor\t: 1\nprocessor\t: 2\nprocessor\t: 3\n",
	"sys/kernel/random/boot_id":       "5eed0000-0000-4000-8000-000000000001\n",
	"sys/kernel/osrelease":            "6.8.0-simulated\n",
	"sys/fs/inotify/max_user_watches": "524288\n",
}
