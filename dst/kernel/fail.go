//go:build dst

package kernel

import (
	"bytes"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Failure makes one state-changing call of a process on a file fail, wherever
// in its work that is, and tells the simulator when it does.
type Failure struct {
	Op    int    // which call that can fail so, from 1
	File  string // count only calls on files whose path contains this
	Line  string // and only writes that contain this
	Errno syscall.Errno
	For   time.Duration // how long further calls on the same file fail as well; 0: none does
	Begin func()

	path string // the file, once it has begun
	end  time.Time
}

// FailAt arms f, or disarms the last one if f is nil.
func (p *Proc) FailAt(f *Failure) { p.failure = f }

// failDue reports whether the armed failure applies to this call.
func (k *Kernel) failDue(p *Proc, nr uintptr, a [6]uintptr) (syscall.Errno, bool) {
	f := p.failure
	if f == nil {
		return 0, false
	}
	path := k.target(p, nr, a)
	if !strings.HasPrefix(path, k.Root) || !within(k.short(path), f.File) || strings.Contains(path, "/logs/") {
		return 0, false
	}
	if f.Errno == syscall.ENOSPC && !allocates(nr) {
		return 0, false
	}
	if f.path == "" {
		if !writes(nr, a, f.Line) {
			return 0, false
		}
		if f.Op--; f.Op > 0 {
			return 0, false
		}
		f.path, f.end = path, time.Now().Add(f.For)
		f.Begin()
	} else if path != f.path || !time.Now().Before(f.end) {
		return 0, false
	}
	k.Trace.add(p, "disk", unixName(nr)+" fails for "+k.short(path))
	return f.Errno, true
}

// writes reports whether a call is a write of something that contains line.
func writes(nr uintptr, a [6]uintptr, line string) bool {
	return line == "" || nr == unix.SYS_WRITE && bytes.Contains(mem(a[1], a[2]), []byte(line))
}

// allocates reports whether a call may need more room on the disk.
func allocates(nr uintptr) bool {
	switch int(nr) {
	case unix.SYS_WRITE, unix.SYS_PWRITE64, unix.SYS_WRITEV, unix.SYS_PWRITEV, unix.SYS_OPENAT, unix.SYS_OPEN, unix.SYS_MKDIR, unix.SYS_MKDIRAT, unix.SYS_RENAME, unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2:
		return true
	}
	return false
}
