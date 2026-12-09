package daemonprocess

import "primeradiant.com/evener/execsupport/proclive"

// entryProcessAlive reports whether a process with the given PID currently
// exists. Daemons run on the same host, so signal 0 is a reliable presence
// check; EPERM (the process exists but is owned by another user) counts as
// alive. An exited process still answers until its parent reaps it, so a
// zombie reads as alive here; Identify then finds no command line and answers
// Unknown, which leaves the entry parked rather than reclaimed until the reap.
func entryProcessAlive(pid int) bool {
	return proclive.Alive(pid)
}
