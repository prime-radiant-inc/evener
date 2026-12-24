package main

import (
	"primeradiant.com/evener/envvars"
)

// The collector's target for evener's processes, measured rather than taken
// from a default. A 200-round scripted-provider run (test/e2e/turncpu, the
// harness that found issue #6408) allocates almost nothing that survives: a
// cycle ends with about 17 MiB of live heap behind a 35 MiB goal, so the 18 MiB
// it reclaimed is the request, event and transcript garbage of one stretch of
// rounds. Short-lived garbage is most of the heap, which is why collecting
// less often costs so little memory. Raising the target trades RSS for
// collector cycles and the marking CPU those cycles cost:
//
//	GOGC    cycles   GC cpu     peak RSS
//	100        69    ~740 ms    ~89 MiB
//	200        31    ~340 ms   ~110 MiB
//	400        15    ~170 ms   ~151 MiB
//
// The cycles and GC cpu are from gctrace on that harness; peak RSS is the
// daemon's VmHWM. 200 is the stopping point: it removes 55% of the cycles and
// 405 ms of the daemon's 2.85 s mean process CPU for 19 MiB, where 400 spends a
// further 43 MiB for another 139 ms. The hub spawns one `evener serve` process
// per session, so this cost is paid per live daemon and multiplies with the
// session count; that multiplication is why the cheaper of the two measured
// steps wins.
const (
	// gcDefaultPercent is Go's own startup target, which the tests use to start
	// from a known state.
	gcDefaultPercent = 100
	// gcTargetPercent is the target evener's processes run with.
	gcTargetPercent = 200
)

// serveMaxProcs bounds the processors a session daemon's Go code runs on. A
// daemon spends its life waiting on a provider, a tool or a disk, and the
// collector starts a mark worker on every idle processor, so on a wide host
// dozens of workers contend over a small heap. Resuming and closing a
// 63,817-entry session on 36 cores took 9.8 s of CPU on all of them, 8.3 s on 8
// and 7.5 s on 4, and no longer to finish on 4 than on 36.
const serveMaxProcs = 4

// limitServeProcs applies serveMaxProcs unless the operator exported a
// GOMAXPROCS, which the Go runtime has already applied. A host or container
// with fewer processors keeps its own count.
//
// procs is runtime.GOMAXPROCS in production and a recorder in tests.
func limitServeProcs(procs func(n int) int) {
	if envvars.GoMaxProcs.Getenv() != "" {
		return
	}
	if procs(0) > serveMaxProcs {
		procs(serveMaxProcs)
	}
}

// tuneGCTarget raises the collector's target for this process unless the
// operator named one. A non-empty value is the test, not the value itself:
// GOGC=100 is how an operator asks for Go's own default back on a memory-tight
// host, and it is indistinguishable from an unset GOGC by the collector's
// reported target. Overriding a named target would grow the RSS of exactly the
// host that set it.
//
// An empty GOGC is treated as unset, which is how the Go runtime reads it too.
// The value itself is never parsed here: the runtime reads GOGC at startup and
// silently falls back to 100 for a value it cannot parse, so evener delegates
// that parse exactly as it did before the knob was registered.
//
// set is debug.SetGCPercent in production and a recorder in tests.
func tuneGCTarget(set func(percent int) int) {
	if envvars.GoGC.Getenv() != "" {
		return
	}
	set(gcTargetPercent)
}

// paceGCForRestore paces the collector for a session restore and returns the
// function that ends it. gcTargetPercent buys fewer cycles for a heap where
// little survives; a restore is the opposite, with a large live set while it
// reads the session's journals and a small one afterward, so each cycle it
// saves costs twice that live set in peak RSS. The restore therefore runs at
// Go's own target, and its garbage goes back to the operating system when it
// ends: a daemon that resumes a session and then waits for input would
// otherwise hold the restore's peak through its idle time.
//
// An operator's GOGC governs the whole process, restore included, as in
// tuneGCTarget.
//
// set and release are debug.SetGCPercent and debug.FreeOSMemory in production
// and recorders in tests.
func paceGCForRestore(set func(percent int) int, release func()) (end func()) {
	if envvars.GoGC.Getenv() != "" {
		return func() {}
	}
	previous := set(gcDefaultPercent)
	return func() {
		set(previous)
		release()
	}
}
