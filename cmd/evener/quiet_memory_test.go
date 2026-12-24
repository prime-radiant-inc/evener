package main

import (
	"runtime"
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
		name    string
		samples []heapSample
		want    int
	}{
		{name: "quiet with unused heap", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes}}, want: 1},
		{name: "a trickle of work is still quiet", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated + quietAllocBytes, quietReleaseBytes}}, want: 1},
		{name: "working", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated + quietAllocBytes + 1, quietReleaseBytes}}},
		{name: "little to return", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes - 1}}},
		{name: "what a release could not return is left alone", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes}, {allocated, quietReleaseBytes}}, want: 1},
		{name: "released again after more work", samples: []heapSample{{allocated, quietReleaseBytes}, {allocated, quietReleaseBytes}, {2 * allocated, quietReleaseBytes}, {2 * allocated, quietReleaseBytes}}, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ticks := make(chan time.Time)
			next, released := 0, 0
			done, ended := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(ended)
				releaseHeapWhenQuiet(done, ticks, func() heapSample {
					sample := tc.samples[next]
					next++
					return sample
				}, func() { released++ })
			}()
			for range len(tc.samples) - 1 {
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
	runtime.GC()
	before := readHeapSample()
	burst := make([][]byte, 64)
	for i := range burst {
		burst[i] = make([]byte, 1<<20)
	}
	runtime.KeepAlive(burst)
	after := readHeapSample()
	if grown := after.allocated - before.allocated; grown < 64<<20 {
		t.Errorf("allocation grew %d bytes over a 64 MiB burst", grown)
	}
	burst = nil
	runtime.GC()
	if unused := readHeapSample().unused; unused < quietReleaseBytes {
		t.Errorf("unused heap = %d bytes after dropping a 64 MiB burst, want at least %d", unused, quietReleaseBytes)
	}
}

func TestQuietReleaseLeavesAnOperatorsCollectorAlone(t *testing.T) {
	t.Setenv(envvars.GoGC.Name, "off")
	before := runtime.NumGoroutine()
	stop := startQuietRelease()
	defer stop()
	if after := runtime.NumGoroutine(); after != before {
		t.Errorf("goroutines = %d, want %d: an exported GOGC must start no release", after, before)
	}
}
