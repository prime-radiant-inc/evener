package hubcore

import "primeradiant.com/evener/execsupport/proclive"

// processAlive reports whether a process with the given PID currently exists.
// Hub-spawned daemons run on the same host, so signal 0 is a reliable presence
// check; EPERM (the process exists but is owned by another user) counts as
// alive. A false result evicts the entry from the roster, so on a platform
// with no probe every positive pid reads as alive: it costs a stale entry
// rather than silently dropping a live session (evener-hub never ships there).
func processAlive(pid int) bool {
	return proclive.Alive(pid)
}
