package agent

import "primeradiant.com/evener/execsupport/proclive"

// processAlive reports whether pid names a live process — the owner-liveness
// oracle a false answer unlocks the lane for. The probe's mechanics and its
// conservative non-unix fallback are proclive.Alive's contract.
func processAlive(pid int) bool {
	return proclive.Alive(pid)
}
