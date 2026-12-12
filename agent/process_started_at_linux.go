//go:build linux

package agent

import (
	"time"

	"primeradiant.com/evener/execsupport/procgroup"
)

// processStartedAt reports when the process named by pid began, on the shared
// /proc reader in execsupport/procgroup (the same one the durable ACP
// vendor-group claim verifies against). It exists so the owner-liveness oracle
// can verify a rendezvous entry's daemon identity (review round 6, finding 2):
// an entry records when its daemon registered, so a pid whose current process
// began AFTER that instant is a reused pid wearing a dead daemon's entry —
// signal-0 liveness alone would read the unrelated process as the daemon and
// hide an abandoned lane from recovery.
//
// ok=false means the start time could not be established (the process is
// gone, or /proc could not be read); callers must treat that as doubt about
// the entry's identity, never as proof either way.
func processStartedAt(pid int) (time.Time, bool) {
	return procgroup.ProcessStartTime(pid)
}
