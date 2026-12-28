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
	if s.state == SessionProcessing || s.goalInTurn || !s.turnStartedAt.IsZero() {
		blockers = append(blockers, RetirementBlocker{Category: "turn", SessionID: s.id})
	}
	if len(s.inbox.inputQueue) != 0 || len(s.inbox.steeringQueue) != 0 {
		blockers = append(blockers, RetirementBlocker{Category: "input", SessionID: s.id})
	}
	s.mu.Unlock()
	s.clientMutationsInitMu.Lock()
	store := s.clientMutations
	s.clientMutationsInitMu.Unlock()
	if store != nil && store.retirementInputPending() {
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
		blocked = blocked || len(m.reconstructing) != 0 || m.closing
		subs := make([]*subagent, 0, len(m.subs))
		for _, sub := range m.subs {
			subs = append(subs, sub)
		}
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

// Read only eligibility evidence, not historical payloads/results/input bytes.
// Like queueHeld, this reads the committed generation under stateMu, never the
// serializer that may be holding an in-progress filesystem write.
func (s *clientMutationStore) retirementInputPending() bool {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	state := &s.state
	if state.ActiveTurnID != "" || len(state.InputQueue) != 0 || len(state.PendingExecutions) != 0 || state.InterruptFence != nil || len(state.SteeringOrder) != 0 {
		return true
	}
	// A dead process's request runs only if its client retries it, so neither it
	// nor the turn it reserved owes this daemon anything.
	for id := range state.BudgetReservations {
		if !state.Journal[id].reservationReleased {
			return true
		}
	}
	for _, record := range state.Journal {
		if record.reservationReleased {
			continue
		}
		if record.OperationState == clientMutationOperationInFlight || record.ExecutionState == "accepted" || record.ExecutionState == "claimed" {
			return true
		}
	}
	return false
}
