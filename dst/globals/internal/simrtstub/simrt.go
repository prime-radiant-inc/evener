// Package simrt stands in for the simulator kernel's runtime support package,
// so that rewritten programs can be built and tested without the kernel. The
// overlay installs it as the standard-library package "simrt".
//
// It keeps the current node in the goroutine's profiler labels, which new
// goroutines inherit. A program that sets profiler labels itself can therefore
// only be run as a single node.
package simrt

import (
	"sync/atomic"
	"unsafe"
)

type node struct {
	_  []struct{ k, v string } // the runtime prints profiler labels in tracebacks through this header
	id int32
}

var multi atomic.Bool

//go:linkname getProfLabel runtime/pprof.runtime_getProfLabel
func getProfLabel() unsafe.Pointer

//go:linkname setProfLabel runtime/pprof.runtime_setProfLabel
func setProfLabel(p unsafe.Pointer)

// Node returns the current node's number.
func Node() int32 {
	if multi.Load() {
		if p := getProfLabel(); p != nil {
			return (*node)(p).id
		}
	}
	return 0
}

// Run runs f as node id, in the current goroutine and those it starts.
func Run(id int32, f func()) {
	multi.Store(true)
	old := getProfLabel()
	defer setProfLabel(old)
	setProfLabel(unsafe.Pointer(&node{id: id}))
	f()
}
