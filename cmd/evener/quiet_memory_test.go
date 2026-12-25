package main

import (
	"io"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/envvars"
)

// A long-lived process hands back the heap a burst of work left behind once it
// goes quiet, and leaves the collector alone while it is working or has
// nothing worth returning.
func TestQuietProcessReturnsUnusedHeap(t *testing.T) {
	const allocated = 1 << 30
	for _, tc := range []struct {
		name string
		// samples are successive reads: one at the start, one a tick, and one
		// after each release.
		samples []heapSample
		want    int
	}{
		{name: "quiet with unused heap", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes}, {allocated, 0}}, want: 1},
		{name: "a trickle of work is still quiet", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated + quietAllocBytes, quietReleaseBytes}, {allocated + quietAllocBytes, 0}}, want: 1},
		{name: "working", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated + quietAllocBytes + 1, quietReleaseBytes}}},
		{name: "little to return", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes - 1}}},
		{name: "what a release could not return is left alone", samples: []heapSample{{allocated, 3 * quietReleaseBytes}, {allocated, 3 * quietReleaseBytes}, {allocated, 2 * quietReleaseBytes}, {allocated, 2 * quietReleaseBytes}}, want: 1},
		{name: "memory dropped after a release is returned too", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes}, {allocated, 0}, {allocated, 0}, {allocated, quietReleaseBytes}, {allocated, 0}}, want: 2},
		{name: "less unused than a release left", samples: []heapSample{{allocated, 3 * quietReleaseBytes}, {allocated, 3 * quietReleaseBytes}, {allocated, 2 * quietReleaseBytes}, {allocated, 1 << 20}}, want: 1},
		{name: "work that reused what a release left", samples: []heapSample{{allocated, 3 * quietReleaseBytes}, {allocated, 3 * quietReleaseBytes}, {allocated, 2 * quietReleaseBytes}, {2 * allocated, 0}, {2 * allocated, quietReleaseBytes}, {2 * allocated, 0}}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticks := make(chan time.Time)
			next, released := 0, 0
			done, ended := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(ended)
				releaseHeapWhenQuiet(done, ticks, func() heapSample {
					sample := tc.samples[min(next, len(tc.samples)-1)]
					next++
					return sample
				}, func() { released++ })
			}()
			for range len(tc.samples) - 1 - tc.want {
				ticks <- time.Time{}
			}
			close(done)
			<-ended
			if released != tc.want {
				t.Errorf("released %d times, want %d", released, tc.want)
			}
		})
	}
}

// The sample has to see real unused heap, or the release never runs.
func TestHeapSampleSeesGarbageAndAllocation(t *testing.T) {
	const (
		blocks    = 8
		blockSize = 8 << 20
	)
	previous := debug.SetGCPercent(-1)
	t.Cleanup(func() { debug.SetGCPercent(previous) })
	// Free heap counts as unused too, and could hide a block the sample misses.
	// The runtime keeps a megabyte or two of it, less than half a block.
	debug.FreeOSMemory()
	before := readHeapSample()
	burst := make([][]byte, blocks)
	for i := range burst {
		burst[i] = make([]byte, blockSize)
	}
	runtime.KeepAlive(burst)
	after := readHeapSample()
	if grown := after.allocated - before.allocated; grown < blocks*blockSize {
		t.Errorf("allocation grew %d bytes over a 64 MiB burst", grown)
	}
	// The collector counts an object with a finalizer, such as every open file,
	// twice as live, so the sample can fall short by some of those. They come to
	// far less than half a block; a block it misses does not. What was free
	// before the burst is no part of the bound, because the burst can reuse it.
	if after.unused < blocks*blockSize-blockSize/2 {
		t.Errorf("unused heap = %d bytes before a 64 MiB burst and %d before the burst is collected, want all of it", before.unused, after.unused)
	}
	runtime.GC()
	if unused := readHeapSample().unused; unused < quietReleaseBytes {
		t.Errorf("unused heap = %d bytes after a 64 MiB burst is collected, want at least %d", unused, quietReleaseBytes)
	}
}

func TestQuietReleaseLeavesAnOperatorsCollectorAlone(t *testing.T) {
	t.Setenv(envvars.GoGC.Name, "off")
	before := runtime.NumGoroutine()
	stop := startQuietRelease()
	defer stop()
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines = %d, want %d: an exported GOGC must start no release", after, before)
	}
}

// Both long-lived processes return their unused heap, and stop doing so when
// they end.
func TestLongLivedCommandsReturnUnusedHeap(t *testing.T) {
	previousProcs := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })
	original := startQuietRelease
	t.Cleanup(func() { startQuietRelease = original })
	for _, args := range [][]string{
		{"hub", "--version"},
		// A refused flag value ends serve before any session work.
		{"serve", "--daemon-idle-timeout=-1s"},
	} {
		t.Run(args[0], func(t *testing.T) {
			started, stopped := 0, 0
			startQuietRelease = func() func() {
				started++
				return func() { stopped++ }
			}
			_, _, _ = dispatchCLICommand(args, strings.NewReader(""), io.Discard, io.Discard)
			if started != 1 || stopped != 1 {
				t.Errorf("started %d and stopped %d times, want 1 and 1", started, stopped)
			}
		})
	}
}
