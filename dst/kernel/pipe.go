//go:build dst

package kernel

import (
	"simrt"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A program reads and writes its standard streams with calls that may block.
// Pipes are real ones, so such a call must not reach the real system before
// it can finish: it would stop the whole simulator.

func fifo(fd int) bool {
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFIFO
}

func blocks(fd int) bool {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	return err == nil && flags&unix.O_NONBLOCK == 0
}

// readPipe reads from a pipe once there is something to read.
func (k *Kernel) readPipe(p *Proc, gp uintptr, a [6]uintptr) {
	w := &pending{gp: gp, image: p.Image, reads: true, try: func() (uintptr, uintptr, bool) {
		if n, _ := unix.Poll([]unix.PollFd{{Fd: int32(a[0]), Events: unix.POLLIN}}, 0); n == 0 {
			return 0, 0, false
		}
		r, e := raw(unix.SYS_READ, a)
		return r, e, true
	}}
	if r, e, done := w.try(); done {
		simrt.Finish(gp, r, 0, e, true)
		return
	}
	k.waits = append(k.waits, w)
}

// wakeReaders retries the reads that wait. It is called whenever a pipe may
// have been written to or closed.
func (k *Kernel) wakeReaders() {
	for i := 0; i < len(k.waits); {
		w := k.waits[i]
		if w.reads {
			if r, e, done := w.try(); done {
				k.waits = slices.Delete(k.waits, i, i+1)
				simrt.Finish(w.gp, r, 0, e, false)
				continue
			}
		}
		i++
	}
}

// writePipe writes everything to a pipe, however long the reader takes. Not
// every read passes through here, so a writer that found the pipe full looks
// again from time to time.
func (k *Kernel) writePipe(p *Proc, gp uintptr, a [6]uintptr) {
	fd, sent := int(a[0]), uintptr(0)
	try := func() (uintptr, uintptr, bool) {
		flags, _ := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK)
		defer func() {
			_, _ = unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags)
			k.wakeReaders()
		}()
		for {
			r, e := raw(unix.SYS_WRITE, [6]uintptr{a[0], a[1] + sent, a[2] - sent})
			switch {
			case e == uintptr(syscall.EAGAIN):
				return 0, 0, false
			case e != 0:
				return r, e, true
			}
			if sent += r; sent >= a[2] {
				return sent, 0, true
			}
		}
	}
	if r, e, done := try(); done {
		simrt.Finish(gp, r, 0, e, simrt.Draw()&3 != 0)
		return
	}
	w := &pending{gp: gp, image: p.Image, try: try}
	k.waits = append(k.waits, w)
	k.lookAgain(w, 50*time.Microsecond)
}

func (k *Kernel) lookAgain(w *pending, after time.Duration) {
	time.AfterFunc(after, func() {
		if !slices.Contains(k.waits, w) {
			return
		}
		if r, e, done := w.try(); done {
			i := slices.Index(k.waits, w)
			k.waits = slices.Delete(k.waits, i, i+1)
			simrt.Finish(w.gp, r, 0, e, false)
			return
		}
		k.lookAgain(w, min(2*after, 50*time.Millisecond))
	})
}
