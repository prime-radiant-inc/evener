package agent

// beginRetirementMutation must be called before any owner lock or first effect.
// Ordinary sessions have no process controller and preserve their existing path.
func (s *Session) beginRetirementMutation(category string) (func(), error) {
	if c := s.retirementController.Load(); c != nil {
		return c.BeginMutation(s.id, category)
	}
	return func() {}, nil
}

// beginNamingRetirementMutation is beginRetirementMutation for a session namer
// naming this session, which a manual retire waits for rather than being
// refused over (RetirementController.TryManualClaim).
func (s *Session) beginNamingRetirementMutation() (func(), error) {
	if c := s.retirementController.Load(); c != nil {
		return c.BeginNamingMutation(s.id)
	}
	return func() {}, nil
}

// retirementInputBlockers is the root-only predicate. The full runtime-tree
// proof is supplied by later retirement tasks; this does not enable retirement.
// The caller has closed admission, but holds no controller or session lock.
func (s *Session) retirementInputBlockers() []RetirementBlocker {
	var blockers []RetirementBlocker
	s.mu.Lock()
	if s.state == SessionProcessing || s.goal.InTurnLocked() || !s.turnStartedAt.IsZero() {
		blockers = append(blockers, RetirementBlocker{Category: "turn", SessionID: s.id})
	}
	// External startup output waits for the first prompt. Resume hooks cannot
	// reproduce it, and reading it must not start an autonomous turn.
	startup := len(s.externalStartupContext) != 0 || s.externalStartupStop != ""
	if s.inbox.HasQueued() || startup || (!s.cfg.ToolsOnly && s.sessionStartHookStop != "") {
		blockers = append(blockers, RetirementBlocker{Category: "input", SessionID: s.id})
	}
	s.mu.Unlock()
	s.clientMutationsInitMu.Lock()
	store := s.clientMutations
	s.clientMutationsInitMu.Unlock()
	if store != nil && store.RetirementInputPending() {
		blockers = append(blockers, RetirementBlocker{Category: "input", SessionID: s.id})
	}
	return blockers
}

// retirementDelegateBlockers checks only this runtime's local obligations.
// No other lock is taken under the manager mutex: each child guards its own state.
func (s *Session) retirementDelegateBlockers() []RetirementBlocker {
	blocked := s.delegateDeliveryResiduePending()
	if m := s.subagents; m != nil {
		m.mu.Lock()
		blocked = blocked || m.children.PendingCount() != 0 || m.children.Closing()
		subs := m.children.Snapshot()
		m.mu.Unlock()
		for _, sub := range subs {
			sub.mu.Lock()
			blocked = blocked || sub.running || sub.driving || sub.finalizing
			sub.mu.Unlock()
		}
	}
	if blocked {
		return []RetirementBlocker{{Category: "delegate", SessionID: s.id, DelegateID: s.owningDelegateID}}
	}
	return nil
}
