//go:build linux || darwin

package hubcore

import (
	"os"

	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// processIdentity is ProcessIdentity's unix reading (see that type for why the
// roster asks): a dead process is NotOwner; a live one is judged by
// daemonprocess.IdentifyEntry. The hub is never a daemon, so a file naming the hub's
// own PID is a stale one whose PID the hub reused. An entry without the fields
// verification needs answers Unknown.
func processIdentity(entry rendezvous.Entry) ProcessIdentity {
	// Positive evidence that needs nothing from the entry comes first: the
	// hub's own PID, and a process that is gone. A legacy entry naming
	// either, without the fields verification needs, must not read as
	// unknown and stay parked.
	if entry.PID == os.Getpid() || !processAlive(entry.PID) {
		return ProcessNotOwner
	}
	switch identity := daemonprocess.IdentifyEntry(entry); identity {
	case daemonprocess.IdentityOwner:
		return ProcessOwnsEntry
	case daemonprocess.IdentityNotOwner:
		return ProcessNotOwner
	default:
		return ProcessIdentityUnknown
	}
}
