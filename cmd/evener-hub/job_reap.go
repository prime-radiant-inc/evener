package hub

import (
	"context"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/acpbridge"
)

// reapDepartedSession reaps the background job process groups a session's
// daemon left running when it exited without teardown (SIGKILL, crash, OOM).
// A departing daemon leaves those groups adopted by init, and the roster is the
// process that sees it go (#4843). The reap covers the session's delegate
// subtree too: a nested delegate's job record never reaches the root's journal.
//
// stillLive guards a session that came back under a new daemon between the
// announcement and this reap: that daemon's own restore reaps the old groups,
// and signaling here could end one of its live jobs. It never fails — it is
// cleanup, and the reap itself only signals a group whose start time still
// matches the durable job record. Nil seams are no-ops so the announcement path
// needs no branches.
func reapDepartedSession(stillLive func(sessionID string) bool, reap func(stateDir, sessionID string, skip func(sessionID string) bool) int, gone hubcore.LiveEntry) {
	if reap == nil || gone.SessionID == "" || gone.StateDir == "" {
		return
	}
	reap(gone.StateDir, gone.SessionID, stillLive)
}

// sessionStillLive reports whether the roster holds a daemon that is not
// crashed for the session.
func sessionStillLive(roster *hubcore.Roster) func(sessionID string) bool {
	return func(sessionID string) bool {
		live, listed := roster.Find(sessionID)
		return listed && !live.Crashed
	}
}

// reapSessionJobs is the seam the hub wires for both durable cleanups a
// departed session owns: the background shell job groups recorded in its
// journals, and the ACP vendor process group its worker claimed at spawn. The
// vendor claim follows the same still-live rule the job records do: a session
// that came back under a new worker is skipped here, and that worker reaps the
// old vendor itself when it takes the session's livelock. The claim covers the
// committed delegate subtree too: a child's vendor group is the root's to reap
// once the root's worker is gone, and the root's single skip check gates every
// child with it.
func reapSessionJobs(stateDir, sessionID string, skip func(sessionID string) bool) int {
	reaped := agent.ReapSessionBackgroundJobs(stateDir, sessionID, skip)
	if skip == nil || !skip(sessionID) {
		reaped += acpbridge.ReapVendorGroup(stateDir, sessionID)
		// A journal that cannot be read names no children to reap.
		children, _ := agent.SessionOwnedDelegateIDs(context.Background(), stateDir, sessionID)
		for _, childID := range children {
			reaped += acpbridge.ReapVendorGroup(stateDir, childID)
		}
	}
	return reaped
}

// reapCrashedSessionJobs reaps the background job groups of every session the
// roster holds as crashed. It covers the daemons that died while the hub was
// down: no session-gone announcement fires for them, because the first roster
// publication after a hub start has no earlier listing to leave. List already
// holds one entry per session, so no session is reaped twice. It reports how
// many groups were signaled.
func reapCrashedSessionJobs(live []hubcore.LiveEntry, stillLive func(sessionID string) bool, reap func(stateDir, sessionID string, skip func(sessionID string) bool) int) int {
	if reap == nil {
		return 0
	}
	reaped := 0
	for _, entry := range live {
		if !entry.Crashed || entry.SessionID == "" || entry.StateDir == "" {
			continue
		}
		reaped += reap(entry.StateDir, entry.SessionID, stillLive)
	}
	return reaped
}
