//go:build dst

package kernel

import (
	"encoding/binary"
	"math"
	"syscall"

	"golang.org/x/sys/unix"
)

// Record locks belong to a process and a file: a process may take one through
// one descriptor and give it up through another, and loses all it has on a
// file when it closes any descriptor of that file. Every simulated process
// lives in one real process, so the machine keeps these locks itself.

type inode struct{ dev, ino uint64 }

type recordLock struct {
	p          *Proc
	start, end int64 // end is exclusive
	write      bool
}

type flockArg struct {
	kind, whence int16
	start, len   int64
}

func readFlock(p uintptr) flockArg {
	b := mem(p, 32)
	return flockArg{int16(binary.LittleEndian.Uint16(b)), int16(binary.LittleEndian.Uint16(b[2:])),
		int64(binary.LittleEndian.Uint64(b[8:])), int64(binary.LittleEndian.Uint64(b[16:]))}
}

// recordLock answers F_GETLK, F_SETLK and F_SETLKW.
func (k *Kernel) recordLock(p *Proc, gp uintptr, a [6]uintptr) {
	done := func(e syscall.Errno) (uintptr, uintptr, bool) {
		if e != 0 {
			r, n := fail(e)
			return r, n, true
		}
		return 0, 0, true
	}
	cmd := int(a[1])
	f := p.fds[p.realFD(int(int32(a[0])))]
	x := readFlock(a[2])
	want := recordLock{p: p, start: x.start, write: x.kind == unix.F_WRLCK}
	if f == nil || x.whence != unix.SEEK_SET || x.start < 0 || x.len < 0 {
		k.wait(gp, p.Image, -1, func() (uintptr, uintptr, bool) { return done(syscall.EINVAL) }, nil)
		return
	}
	if want.end = x.start + x.len; x.len == 0 {
		want.end = math.MaxInt64
	}
	file := inode{f.dev, f.ino}
	blocker := func() *recordLock {
		for i := range k.locks[file] {
			l := &k.locks[file][i]
			if l.p != p && l.start < want.end && want.start < l.end && (l.write || want.write) {
				return l
			}
		}
		return nil
	}
	k.wait(gp, p.Image, -1, func() (uintptr, uintptr, bool) {
		if cmd == unix.F_GETLK {
			b := mem(a[2], 32)
			l := blocker()
			if l == nil { // locks that belong to an open file are real ones
				r, e := raw(unix.SYS_FCNTL, [6]uintptr{uintptr(f.fd), a[1], a[2]})
				return r, e, true
			}
			kind := uint16(unix.F_RDLCK)
			if l.write {
				kind = unix.F_WRLCK
			}
			n := l.end - l.start
			if l.end == math.MaxInt64 {
				n = 0
			}
			binary.LittleEndian.PutUint16(b, kind)
			binary.LittleEndian.PutUint16(b[2:], unix.SEEK_SET)
			binary.LittleEndian.PutUint64(b[8:], uint64(l.start))
			binary.LittleEndian.PutUint64(b[16:], uint64(n))
			binary.LittleEndian.PutUint32(b[24:], uint32(l.p.Pid))
			return done(0)
		}
		if x.kind != unix.F_UNLCK && blocker() != nil {
			if cmd == unix.F_SETLKW {
				return 0, 0, false
			}
			return done(syscall.EAGAIN)
		}
		var kept []recordLock
		for _, l := range k.locks[file] {
			if l.p != p || l.end <= want.start || want.end <= l.start {
				kept = append(kept, l)
				continue
			}
			if l.start < want.start {
				kept = append(kept, recordLock{p, l.start, want.start, l.write})
			}
			if want.end < l.end {
				kept = append(kept, recordLock{p, want.end, l.end, l.write})
			}
		}
		if x.kind != unix.F_UNLCK {
			kept = append(kept, want)
		}
		k.setLocks(file, kept)
		return done(0)
	}, nil)
	if cmd != unix.F_GETLK {
		k.wake()
	}
}

func (k *Kernel) setLocks(file inode, locks []recordLock) {
	if len(locks) == 0 {
		delete(k.locks, file)
		return
	}
	k.locks[file] = locks
}

// dropLocks gives up what p holds on a file, as closing any descriptor of it
// does.
func (k *Kernel) dropLocks(p *Proc, file inode) {
	var kept []recordLock
	for _, l := range k.locks[file] {
		if l.p != p {
			kept = append(kept, l)
		}
	}
	if len(kept) != len(k.locks[file]) {
		k.setLocks(file, kept)
		k.wake()
	}
}
