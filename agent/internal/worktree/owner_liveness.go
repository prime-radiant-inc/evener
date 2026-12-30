package worktree

import (
	"cmp"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/execsupport/proclive"
	"primeradiant.com/evener/rendezvous"
)

// OwnerProbe reads evidence about delegate lane owners from the observing
// session's state and the directory where its host registers daemons.
type OwnerProbe struct {
	SessionID     string
	StateDir      string
	RendezvousDir string
}

// OwnerLiveness describes the evidence reported when a sweep skips a locked lane.
type OwnerLiveness int

const (
	ownerUnknown OwnerLiveness = iota
	ownerLive
	ownerDeadLooking
)

// String renders the model-facing sweep skip reason token.
func (l OwnerLiveness) String() string {
	switch l {
	case ownerLive:
		return "owner-live"
	case ownerDeadLooking:
		return "owner-dead-looking"
	default:
		return "owner-unverifiable"
	}
}

// Liveness reports on the tree hosting the marker's parent session. A free
// livelock can also mean an idle, resumable root, so a dead-looking report
// never authorizes collection or unlocking.
func (p OwnerProbe) Liveness(m Marker) OwnerLiveness {
	verdict, _ := p.livenessDetail(m)
	return verdict
}

// ParentMayBeLive withholds orphan release when a live owner is proven or
// its lock cannot be inspected. If ancestry is missing, the marker may name
// a root directly, so probe that lock even without a readable transcript.
func (p OwnerProbe) ParentMayBeLive(m Marker) bool {
	if p.StateDir == "" || m.SessionID == "" {
		return false
	}
	owner := m.SessionID
	if root, ok := p.treeRoot(m.SessionID); ok {
		owner = root
	}
	held, _, err := schema.SessionLivelockHeld(p.StateDir, owner)
	if err != nil || held {
		return true
	}
	verdict, liveDoubt := p.livenessDetail(m)
	return verdict == ownerLive || liveDoubt
}

// Live doubt is narrower than an unknown report: an attributed process is
// alive but its identity cannot be verified. It blocks orphan release and a
// dead-looking report, but cannot overrule positive evidence of liveness.
func (p OwnerProbe) livenessDetail(m Marker) (verdict OwnerLiveness, liveDoubt bool) {
	root, ok := p.treeRoot(m.SessionID)
	if !ok {
		return ownerUnknown, false
	}
	if root == p.SessionID {
		return ownerLive, false
	}
	live, liveDoubt := p.daemonEvidence(root)
	if live {
		return ownerLive, liveDoubt
	}
	held, exists, err := schema.SessionLivelockHeld(p.StateDir, root)
	switch {
	case err != nil:
		return ownerUnknown, liveDoubt
	case held:
		return ownerLive, liveDoubt
	case exists && !liveDoubt:
		return ownerDeadLooking, false
	default:
		return ownerUnknown, liveDoubt
	}
}

func (p OwnerProbe) daemonEvidence(root string) (live, doubt bool) {
	if p.RendezvousDir == "" {
		return false, false
	}
	entries, err := rendezvous.List(p.RendezvousDir)
	if err != nil {
		return false, false
	}
	for _, e := range entries {
		if e.PID <= 0 {
			continue
		}
		// An independently resumed coordinator registers under its own
		// session ID while its original root's livelock may sit free.
		identity := cmp.Or(e.SessionID, e.ThreadID, e.InstanceID)
		entryRoot, ok := p.treeRoot(identity)
		if !ok || entryRoot != root || !proclive.Alive(e.PID) {
			continue
		}
		// A daemon must have started by the time it registered. A later
		// start refutes this PID; missing timestamps only leave doubt.
		if e.StartedAt.IsZero() {
			doubt = true
			continue
		}
		started, ok := procgroup.ProcessStartTime(e.PID)
		if !ok {
			doubt = true
			continue
		}
		if !started.After(e.StartedAt) {
			return true, doubt
		}
	}
	return false, doubt
}

// Only subagents share their parent's host. A fork is its own root.
// Missing links and cycles leave ownership unresolved.
func (p OwnerProbe) treeRoot(sid string) (string, bool) {
	if p.StateDir == "" || sid == "" {
		return "", false
	}
	const hopLimit = 64
	for range hopLimit {
		meta, err := schema.LoadSessionMeta(p.StateDir, sid)
		if err != nil {
			return "", false
		}
		if !meta.IsSubagent {
			return sid, true
		}
		if meta.ParentSessionID == "" {
			return "", false
		}
		sid = meta.ParentSessionID
	}
	return "", false
}
