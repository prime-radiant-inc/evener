package agent

import (
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
)

// activeCausalProvenance returns a clone of the provenance carried by the input
// currently being processed, or nil when the active set is empty. Emitted events
// are stamped with this value (see sendEvent).
func (s *Session) activeCausalProvenance() *provenance.Causal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return provenance.Clone(provenance.NilIfEmpty(&s.activeProvenance))
}

func (s *Session) completedCausalProvenance() *provenance.Causal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return provenance.Clone(provenance.NilIfEmpty(&s.completedInputProvenance))
}

// replaceActiveProvenance overwrites the active provenance set. Each new external
// top-level human input calls this with nil to reset provenance so a fresh turn
// inherits neither a prior watch origin nor an earlier peer-message exchange.
func (s *Session) replaceActiveProvenance(p *provenance.Causal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeProvenance = provenance.Causal{}
	s.completedInputProvenance = provenance.Causal{}
	s.unrenewedSessionMessageIDs = nil
	if cloned := provenance.Clone(p); cloned != nil {
		s.activeProvenance = *cloned
		s.unrenewedSessionMessageIDs = slices.Clone(cloned.SessionMessageIDs)
	}
}

// replaceActiveProvenanceKeepingSessionMessages resets per-turn watch and
// completed provenance for an autonomous turn while retaining the peer-message
// exchange depth accumulated since the last human user input.
func (s *Session) replaceActiveProvenanceKeepingSessionMessages(p *provenance.Causal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var carried *provenance.Causal
	if len(s.unrenewedSessionMessageIDs) > 0 {
		carried = &provenance.Causal{SessionMessageIDs: s.unrenewedSessionMessageIDs}
	}
	merged := provenance.Union(carried, p)
	s.activeProvenance = provenance.Causal{}
	s.completedInputProvenance = provenance.Causal{}
	s.unrenewedSessionMessageIDs = nil
	if merged != nil {
		s.activeProvenance = *merged
		s.unrenewedSessionMessageIDs = slices.Clone(merged.SessionMessageIDs)
	}
}

func (s *Session) resetUnrenewedSessionMessages() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unrenewedSessionMessageIDs = nil
	s.activeProvenance.SessionMessageIDs = nil
}

func (s *Session) isHumanSteeringMessage(msg steeringMessage) bool {
	if msg.Source != events.SteeringSourceUser || msg.Kind == events.SteeringKindHumanNote {
		return false
	}
	return msg.ClientMutationID == "" || s.clientMutationActor(msg.ClientMutationID).Kind != "manager"
}

func (s *Session) finishActiveProvenance() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completedInputProvenance = provenance.Causal{}
	if cloned := provenance.Clone(provenance.NilIfEmpty(&s.activeProvenance)); cloned != nil {
		s.completedInputProvenance = *cloned
	}
	s.activeProvenance = provenance.Causal{}
}

// unionActiveProvenance merges p into the active provenance set. Consuming a
// steering message folds its provenance in so events emitted by the resulting turn
// carry the watch origins that drove them.
func (s *Session) unionActiveProvenance(p *provenance.Causal) {
	if s == nil || p == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	merged := provenance.Union(provenance.NilIfEmpty(&s.activeProvenance), p)
	s.activeProvenance = provenance.Causal{}
	s.unrenewedSessionMessageIDs = nil
	if merged != nil {
		s.activeProvenance = *merged
		s.unrenewedSessionMessageIDs = slices.Clone(merged.SessionMessageIDs)
	}
}

func (s *Session) foldDrainedSteeringProvenance(msgs []steeringMessage) {
	if slices.ContainsFunc(msgs, s.isHumanSteeringMessage) ||
		slices.ContainsFunc(msgs, func(msg steeringMessage) bool { return msg.Kind == events.SteeringKindSessionMessage }) {
		s.resetUnrenewedSessionMessages()
	}
	for _, msg := range msgs {
		s.unionActiveProvenance(msg.Provenance)
	}
}

// drainSteeringForTurn drains the steering queue and unions each drained
// message's provenance into the active set before returning the messages. It is
// the provenance-aware drain used at every turn boundary and mid-turn injection
// point.
func (s *Session) drainSteeringForTurn() []steeringMessage {
	msgs := s.drainSteering()
	s.foldDrainedSteeringProvenance(msgs)
	return msgs
}

// drainSteeringForCommunicate returns daemon-authored steering context for a
// terminal communicate inbox. Client-authored steering remains durable pending
// work for wakeForPendingSteering and the steering carrier: marking it
// incorporated in a result that ends the turn would create a durable transcript
// item without a model request that can act on it.
func (s *Session) drainSteeringForCommunicate() []steeringMessage {
	// Snapshot only the daemon-authored prefix. A client-authored entry is
	// intentionally left in the durable queue for the steering carrier.
	s.mu.Lock()
	daemon := make([]steeringMessage, 0, len(s.steeringQueue))
	for _, msg := range s.steeringQueue {
		if msg.ClientMutationID != "" {
			break
		}
		daemon = append(daemon, msg)
	}
	s.mu.Unlock()

	// Preserve batch-up-front provenance for the entries actually being
	// consumed, without unioning provenance from the pending client suffix.
	for _, msg := range daemon {
		s.unionActiveProvenance(msg.Provenance)
	}

	drained := make([]steeringMessage, 0, len(daemon))
	for range daemon {
		msg, ok := s.popSteeringHead()
		if !ok {
			break
		}
		drained = append(drained, msg)
	}
	return drained
}

// peekSteeringForTurn snapshots the pending steering batch WITHOUT removing it
// from the queue, folding every message's provenance into the active set
// UPFRONT — before any message is consumed — exactly as drainSteeringForTurn
// does for the whole batch. injectDrainedSteering pairs it with a
// pop-one/persist/consume loop (popSteeringHead) so the queue shrinks as each
// message is durably recorded, narrowing the crash window to a single in-flight
// message instead of the whole batch. Unioning here, upfront, rather than
// per-message at consume time, is what keeps emit()'s active-provenance stamp
// identical for every message in the batch — the watch-loop-suppression timing
// the causal-provenance machinery depends on (see the injectDrainedSteering
// crash-window note).
//
// What waits for the user is left out of the batch, and so is its provenance;
// the caller's pops must apply the returned holds to leave it too.
func (s *Session) peekSteeringForTurn() ([]steeringMessage, steeringHolds) {
	s.mu.Lock()
	s.noteSteeringDrainLocked()
	msgs := slices.Clone(s.steeringQueue)
	s.mu.Unlock()
	msgs, holds := s.withoutHeldSteering(msgs)
	s.foldDrainedSteeringProvenance(msgs)
	return msgs, holds
}
