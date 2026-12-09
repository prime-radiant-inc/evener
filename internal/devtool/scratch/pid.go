package scratch

import "primeradiant.com/evener/execsupport/proclive"

// pidAlive reports whether the pid that owns a leftover directory still
// answers signal 0. EPERM is an answer: the process exists, it just isn't
// ours, and an existing process keeps its directory. (bash's `kill -0`
// reports EPERM as failure, so the shell reclaimer would delete that
// directory; keeping it is the safe direction for a recursive delete to
// differ in.) A non-positive pid is not a process: 0 names the caller's own
// process group and a negative pid names every signalable process, so the
// probe would answer for processes that are not the owner at all.
func pidAlive(pid int) bool {
	return proclive.Alive(pid)
}
