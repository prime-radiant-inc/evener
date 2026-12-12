//go:build !linux && !darwin

package hubcore

import "primeradiant.com/evener/rendezvous"

// processIdentity: no generation-bound process inspection here, so liveness
// alone decides, as it always has.
func processIdentity(entry rendezvous.Entry) ProcessIdentity {
	if !processAlive(entry.PID) {
		return ProcessNotOwner
	}
	return ProcessIdentityUnknown
}
