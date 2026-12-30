package agent

import (
	"errors"

	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/supervision/children"
)

// subagentManager coordinates the child registry with the parent's lock tracer.
//
// Close takes the manager mutex under Session.mu. Reconstruction holds the
// manager mutex while taking delegateTreeController.mu. Live paths release
// the manager mutex before taking sub.mu or calling into a child's Session.
type subagentManager struct {
	mu       locktrace.Mutex
	children children.Registry[*subagent]
	// testBeforeReconstructionWait observes the exact parent-close join boundary.
	// Nil in production.
	testBeforeReconstructionWait func()
}

// defaultMaxRetainedTerminal is the default cap on retained terminal child records.
const defaultMaxRetainedTerminal = 2048

// Lock rule names distinguish the manager from the children it tracks.
const (
	subagentManagerLockRule = "subagentManager.mu"
	subagentLockRule        = "subagent.mu"
)

func newSubagentManager(tracer *locktrace.Tracer) *subagentManager {
	return &subagentManager{
		mu: locktrace.Mutex{Rule: subagentManagerLockRule, Tracer: tracer},
	}
}

// childLock reports to the manager's tracer. A notification drive turn
// holds the child's mutex while taking Session.mu.
func (m *subagentManager) childLock() locktrace.Mutex {
	return locktrace.Mutex{Rule: subagentLockRule, Tracer: m.mu.Tracer}
}

// track registers a subagent under its id.
func (m *subagentManager) track(sub *subagent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.children.Track(sub.id, sub)
}

func (m *subagentManager) beginReconstruction(childID string) (*subagent, *children.Reconstruction[*subagent], bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.BeginReconstruction(childID)
}

func (m *subagentManager) finishReconstruction(childID string, pending *children.Reconstruction[*subagent], sub *subagent, err error) {
	m.mu.Lock()
	m.children.FinishReconstruction(childID, pending, sub, err)
	m.mu.Unlock()
}

// trackIfAbsent registers sub unless another runtime already owns that child id.
// The existing runtime is returned on collision; callers close the rejected
// candidate outside the manager lock.
func (m *subagentManager) trackIfAbsent(sub *subagent) (*subagent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.TrackIfAbsent(sub.id, sub)
}

// admitReconstructed makes a restored runtime visible only after bind accepts
// that exact runtime. Holding the manager lock across both steps makes parent
// close observe either the fully bound child or no child at all.
func (m *subagentManager) admitReconstructed(sub *subagent, bind func(*subagent) error) (*subagent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sub == nil || sub.sess == nil {
		return m.children.AdmitReconstructed("", nil, bind)
	}
	return m.children.AdmitReconstructed(sub.id, sub, func(selected *subagent) error {
		if selected.sess == nil {
			return errors.New("delegate session collision with unavailable retained runtime")
		}
		return bind(selected)
	})
}

func (m *subagentManager) waitForReconstructions() {
	m.mu.Lock()
	pending := m.children.Pending()
	m.mu.Unlock()
	if m.testBeforeReconstructionWait != nil {
		m.testBeforeReconstructionWait()
	}
	pending.Wait()
}

// get returns the subagent for id, or nil if absent. This is the single locked
// accessor for child lookup; both the agent-management tools and the send_input
// handler route through it so the read is always under the manager mutex.
func (m *subagentManager) get(id string) *subagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.Get(id)
}

// remove deletes the subagent for id.
func (m *subagentManager) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.children.Remove(id)
}

// removeSession removes only the exact resident child. A concurrently restored
// successor for the same stable identity remains tracked.
func (m *subagentManager) removeSession(id string, session *Session) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.children.RemoveIf(id, func(sub *subagent) bool { return sub.sess == session })
}

func (m *subagentManager) sessions() []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	sessions := make([]*Session, 0, m.children.Len())
	for _, sub := range m.children.All() {
		if sub != nil && sub.sess != nil {
			sessions = append(sessions, sub.sess)
		}
	}
	return sessions
}

// directSubagents returns every tracked direct-child subagent (matching
// sessions()' membership: sub != nil && sub.sess != nil), so a caller that needs
// the *subagent — its running/driving flags, not just its Session — can read
// them under each sub's own lock. Unlike liveDirectSubagents it does NOT filter
// closed children, so the set it yields is exactly what sessions() yields; the
// caller decides how to label each state.
func (m *subagentManager) directSubagents() []*subagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	subs := make([]*subagent, 0, m.children.Len())
	for _, sub := range m.children.All() {
		if sub != nil && sub.sess != nil {
			subs = append(subs, sub)
		}
	}
	return subs
}

// drainForClose collects all tracked subagents and clears the map under the
// mutex, returning the collected slice. The caller closes each child OUTSIDE
// the lock (the manager mutex must not be held while a child *Session closes).
func (m *subagentManager) drainForClose() []*subagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children.DrainForClose()
}

// hasRunningChildren reports whether any tracked child has unfinished work:
// a run still executing, a drive or committed start in flight, a finalization
// still draining, a restoration still reconstructing, or a runner whose done
// channel has not closed. An opportunistic release of the owning runtime
// must refuse while any of these hold instead of abandoning the child.
func (m *subagentManager) hasRunningChildren() bool {
	m.mu.Lock()
	if m.children.PendingCount() != 0 {
		m.mu.Unlock()
		return true
	}
	subs := m.children.Snapshot()
	m.mu.Unlock()
	for _, sub := range subs {
		sub.mu.Lock()
		busy := sub.running || sub.driving || sub.finalizing
		done := sub.done
		sub.mu.Unlock()
		if busy {
			return true
		}
		if done == nil {
			// A restored-idle record is built without a runner channel and
			// keeps it until its first run starts (resetSubagentForRunLocked
			// sets running and done under one hold), so nil done is the
			// restored-idle steady state, not liveness — treating it as busy
			// would pin the owner's release forever.
			continue
		}
		select {
		case <-done:
		default:
			return true
		}
	}
	return false
}
