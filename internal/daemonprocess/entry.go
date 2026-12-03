package daemonprocess

import (
	"path/filepath"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/rendezvous"
)

// DaemonTarget is the daemon a rendezvous entry names, as the process verifier
// wants it: the session id (the thread id for an entry that carries none), the
// state directory whose API log the daemon holds, and the start the process
// must not postdate.
func DaemonTarget(entry rendezvous.Entry) Target {
	return Target{
		PID:       entry.PID,
		SessionID: envvars.FirstNonEmpty(entry.SessionID, entry.ThreadID),
		StateDir:  entry.StateDir,
		StartedAt: entry.StartedAt,
	}
}

// IdentifyEntry reports whether the process at an entry's PID is the daemon
// that wrote it. A process that is gone is positively not the owner; a live
// PID is handed to Identify, which answers Unknown for an entry missing the
// fields verification needs (and for a PID that is the caller's own).
func IdentifyEntry(entry rendezvous.Entry) Identity {
	if !entryProcessAlive(entry.PID) {
		return IdentityNotOwner
	}
	identity, _ := Identify(DaemonTarget(entry))
	return identity
}

// Supersedes reports whether a confirmed daemon for sessionID may reclaim a
// leftover entry: the leftover names a different PID, resolves to the same
// session identity, and records a compatible state directory. It does not
// decide whether the leftover's process is gone; each caller verifies that.
func Supersedes(sessionID string, pid int, stateDir string, stale rendezvous.Entry) bool {
	if stale.PID == pid {
		return false
	}
	if envvars.FirstNonEmpty(stale.SessionID, stale.ThreadID) != sessionID {
		return false
	}
	return compatibleStateDir(stale.StateDir, stateDir)
}

// compatibleStateDir reports whether two entries may describe the same
// session's state directory. An entry that recorded none imposes no
// constraint; two recorded paths must name the same cleaned directory.
func compatibleStateDir(a, b string) bool {
	return a == "" || b == "" || filepath.Clean(a) == filepath.Clean(b)
}
