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
	times int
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

func (c *call[In, Out]) changed() bool {
	for _, f := range c.files {
		now := f
		if now.look(); now != f {
			return true
		}
	}
	return false
}

// sure is how often a call has to take the same in a row before it is skipped:
// the first one also does what a program does only once.
const sure = 2

// Do returns f() for the input that input returns. same compares two inputs.
// input and same run aside, so they must not block; input returns false if the
// input cannot be told.
func (t *Table[In, Out]) Do(slot uintptr, input func() (In, bool), same func(a, b *In) bool, f func() Out) (out Out) {
	at := &t.slots[slot%uintptr(len(t.slots))]
	var in In
	known, again := false, false
	was := *at
	simrt.Aside(func() {
		if in, known = input(); known {
			again = was != nil && same(&was.in, &in) && !was.changed()
		}
	})
	if !known {
		return f()
	}
	again = again && was.took.Known()
	if again && was.times >= sure && !Check {
		simrt.Again(was.took)
		return was.out
	}
	c := &call[In, Out]{in: in, took: new(simrt.Meter), times: 1}
	simrt.Measure(c.took, func() { out = f() })
	if c.took.More {
		return out
	}
	simrt.Aside(func() {
		if in, known = input(); !known || !same(&c.in, &in) || again && was.changed() {
			return
		}
		c.out = out
		if again && was.took.Same(c.took) {
			c.times = was.times + 1
		}
		if Check && again && was.times >= sure && (c.times == 1 || !reflect.DeepEqual(out, was.out)) {
			Wrong = append(Wrong, fmt.Sprintf("%T: %+v and then %+v", out, was.out, out))
		}
		for i := range c.took.Looks {
			l := &c.took.Looked[i]
			c.files = append(c.files, file{path: &l.Path, flags: l.Flags})
			c.files[i].look()
		}
		*at = c
	})
	return out
}
