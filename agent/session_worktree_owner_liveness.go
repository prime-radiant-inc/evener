package agent

import (
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/rendezvous"
)

// Match the host's rendezvous directory. If the default cannot be resolved,
// the probe can still inspect transcript ancestry and livelocks.
func (s *Session) worktreeOwnerProbe() worktree.OwnerProbe {
	s.mu.Lock()
	probe := worktree.OwnerProbe{
		SessionID:     s.id,
		StateDir:      s.stateDir,
		RendezvousDir: s.worktreeRendezvousDir,
	}
	s.mu.Unlock()
	if probe.RendezvousDir == "" {
		probe.RendezvousDir = s.cfg.RendezvousDir
	}
	if probe.RendezvousDir == "" {
		probe.RendezvousDir = envvars.EVENERRunDir.Getenv()
	}
	if probe.RendezvousDir == "" {
		probe.RendezvousDir, _ = rendezvous.DefaultDir()
	}
	return probe
}

// acquireSessionLivelock takes this root session's process livelock: the
// lifetime flock whose release-by-OS at process death is what lets a later
// probe tell a live owner from a dead-looking one. Root sessions only — a
// subagent is hosted by its root's process. The take is non-blocking and
// silent on every failure: nothing gates, retries or blocks on this lock, and
// a session that could not take it (a same-id second process holds it, a
// transient fs error) simply runs with liveness visibility only — the cost is
// a less certain verdict on ITS lanes, never a lost lane or stalled work.
func (s *Session) acquireSessionLivelock() {
	if s.isSubagentSession() {
		return
	}
	stateDir := s.currentStateDir()
	if stateDir == "" {
		return
	}
	release, applied, err := schema.AcquireSessionLivelock(stateDir, s.id)
	if err != nil || !applied || release == nil {
		return
	}
	s.mu.Lock()
	s.livelockRelease = release
	s.mu.Unlock()
}

// releaseSessionLivelock drops this session's process livelock. Called last
// in both close policies, after every piece of worktree-adjacent work a live
// process might still owe. Idempotent. The FILE stays: a present-but-free
// livelock is exactly the dead-looking evidence a later probe reports.
func (s *Session) releaseSessionLivelock() {
	s.mu.Lock()
	release := s.livelockRelease
	s.livelockRelease = nil
	s.mu.Unlock()
	if release != nil {
		release()
	}
}
