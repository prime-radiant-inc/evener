//go:build dst

// Package replay lets a simulated program skip a computation that it has done
// before with the same input.
//
// A run does not show that. What the computation takes from the simulation,
// random numbers and points at which the program can lose the processor, is
// taken all the same. Whatever others change while the program has lost the
// processor counts as changed after the computation.
package replay

import (
	"fmt"
	"reflect"
	"simrt"
	"syscall"
	"unsafe"
)

// Check makes every table compute what it could have skipped. Wrong lists the
// calls whose result, or what they took, was not the same.
var (
	Check bool
	Wrong []string
)

// Table remembers calls of one function, each in the slot that it names. Out
// must not be changed by whoever gets it.
type Table[In, Out any] struct {
	slots [1 << 9]*call[In, Out]
}

type call[In, Out any] struct {
	in    In
	out   Out
	files []file
	took  *simrt.Meter
	times int // it took the same so often in a row; below 0, it did more than compute so often
}

// file is the state of a file that a call got.
type file struct {
	path  *[256]byte
	flags uintptr
	state syscall.Stat_t
	errno syscall.Errno
}

func (f *file) look() {
	f.state = syscall.Stat_t{}
	_, _, f.errno = syscall.Syscall6(syscall.SYS_NEWFSTATAT, 0, uintptr(unsafe.Pointer(f.path)), uintptr(unsafe.Pointer(&f.state)), f.flags, 0, 0)
}

var now file // only one goroutine at a time looks

func (c *call[In, Out]) changed() bool {
	for i := range c.files {
		now = c.files[i]
		if now.look(); now != c.files[i] {
			return true
		}
	}
	return false
}

// sure is how often a call has to take the same in a row before it is skipped:
// the first one also does what a program does only once.
const sure = 2

// hopeless is how often a call has to do more than compute before that is
// expected of it, and it is measured only now and then.
const hopeless = -3

// Do returns f() for the input that input returns, or false if that cannot be
// told. still reports whether an input is what input would return now. Both run
// aside, so they must not block. Memory is never freed during a run, so a
// skipped call should not allocate, and still should not either.
func (t *Table[In, Out]) Do(slot uintptr, input func() (In, bool), still func(*In) bool, f func() Out) Out {
	at := &t.slots[slot%uintptr(len(t.slots))]
	was, again := *at, false
	if was != nil && (was.times < 0 || was.took.Known()) {
		simrt.Aside(func() { again = still(&was.in) && !was.changed() })
	}
	if again && was.times >= sure && !Check {
		simrt.Again(was.took)
		return was.out
	}
	if !again {
		was = nil
	} else if was.times < 0 {
		if was.times--; was.times < hopeless && was.times%32 != 0 {
			return f()
		}
	}
	return compute(at, was, input, still, f)
}

// compute returns f() and remembers it at the place at. was is what that place
// holds if it is for the same input.
func compute[In, Out any](at **call[In, Out], was *call[In, Out], input func() (In, bool), still func(*In) bool, f func() Out) Out {
	c := &call[In, Out]{took: new(simrt.Meter), times: 1}
	known := false
	simrt.Aside(func() { c.in, known = input() })
	if !known {
		return f()
	}
	simrt.Measure(c.took, func() { c.out = f() })
	if c.took.More {
		if was == nil {
			c.times = -1
			*at = c
		}
		return c.out
	}
	simrt.Aside(func() {
		if !still(&c.in) || was != nil && was.changed() {
			return
		}
		if was != nil && was.times > 0 && was.took.Same(c.took) {
			c.times = was.times + 1
		}
		if Check && was != nil && was.times >= sure && (c.times == 1 || !reflect.DeepEqual(c.out, was.out)) {
			Wrong = append(Wrong, fmt.Sprintf("%T: %+v and then %+v", c.out, was.out, c.out))
		}
		for i := range c.took.Looks {
			l := &c.took.Looked[i]
			c.files = append(c.files, file{path: &l.Path, flags: l.Flags})
			c.files[i].look()
		}
		*at = c
	})
	return c.out
}
