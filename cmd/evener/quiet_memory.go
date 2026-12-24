package main

import (
	"runtime/debug"
	"runtime/metrics"
	"time"

	"primeradiant.com/evener/envvars"
)

// A hub or session daemon works in bursts and then waits, often for hours. The
// collector sizes the heap for the burst, and once allocation stops it runs
// only every two minutes and keeps free memory in hand for a next burst. So a
// process that has gone quiet collects at once and returns what it is not using.
const (
	quietInterval = 15 * time.Second
	// quietAllocBytes is the most a process allocates in an interval and still
	// counts as quiet: keepalives and status polls, not a turn or a session read.
	quietAllocBytes = 4 << 20
	// quietReleaseBytes is the least unused heap worth a collection.
	quietReleaseBytes = 16 << 20
)

// heapSample is what the process has allocated since it started, and the heap
// bytes a collection could return: free spans, and objects beyond the ones the
// last collection found live. The gaps between live objects are left out, since
// no collection returns those.
type heapSample struct {
	allocated, unused uint64
}

func readHeapSample() heapSample {
	samples := []metrics.Sample{
		{Name: "/gc/heap/allocs:bytes"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
	}
	metrics.Read(samples)
	live, objects, free := samples[1].Value.Uint64(), samples[2].Value.Uint64(), samples[3].Value.Uint64()
	return heapSample{allocated: samples[0].Value.Uint64(), unused: free + objects - min(live, objects)}
}

// releaseHeapWhenQuiet samples the heap on each tick and calls release after an
// interval that allocated little and left enough to return, until done closes.
// A release cannot return everything the sample counts, so what the last one
// left behind is no reason for another.
func releaseHeapWhenQuiet(done <-chan struct{}, ticks <-chan time.Time, read func() heapSample, release func()) {
	previous := read()
	var left uint64
	for {
		select {
		case <-done:
			return
		case <-ticks:
		}
		current := read()
		quiet := current.allocated-previous.allocated <= quietAllocBytes
		left = min(left, current.unused)
		if quiet && current.unused-left >= quietReleaseBytes {
			release()
			left = read().unused
		}
		previous = current
	}
}

// startQuietRelease runs releaseHeapWhenQuiet for a long-lived process and
// returns the function that ends it. An operator's GOGC governs every
// collection, as in tuneGCTarget, so an exported one starts nothing. It is a
// variable so a test can see which commands start it.
var startQuietRelease = func() (stop func()) {
	if envvars.GoGC.Getenv() != "" {
		return func() {}
	}
	done := make(chan struct{})
	ticker := time.NewTicker(quietInterval)
	go releaseHeapWhenQuiet(done, ticker.C, readHeapSample, debug.FreeOSMemory)
	return func() {
		ticker.Stop()
		close(done)
	}
}
