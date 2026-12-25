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
// top-level input calls this with nil to reset provenance so a fresh turn does not
// inherit a prior watch origin.
func (s *Session) replaceActiveProvenance(p *provenance.Causal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activeProvenance = provenance.Causal{}
	s.completedInputProvenance = provenance.Causal{}
	if cloned := provenance.Clone(p); cloned != nil {
		s.activeProvenance = *cloned
	}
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
	if merged != nil {
		s.activeProvenance = *merged
	}
}

// drainSteeringForTurn drains the steering queue and unions each drained
// message's provenance into the active set before returning the messages. It is
// the provenance-aware drain used at every turn boundary and mid-turn injection
// point.
func (s *Session) drainSteeringForTurn() []steeringMessage {
	msgs := s.drainSteering()
	for _, msg := range msgs {
		s.unionActiveProvenance(msg.Provenance)
	}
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
// holdPeers reports whether other sessions' messages, and their provenance, were
// left out; the caller's pops must leave them too. It is read after the queue:
// a message is queued only once its hold is stored, so a held one cannot be in
// the batch unseen.
func (s *Session) peekSteeringForTurn() (msgs []steeringMessage, holdPeers bool) {
	s.mu.Lock()
	s.noteSteeringDrainLocked()
	msgs = slices.Clone(s.steeringQueue)
	s.mu.Unlock()
	if holdPeers = s.holdsPeerMessages(); holdPeers {
		msgs = slices.DeleteFunc(msgs, func(msg steeringMessage) bool { return msg.Source == events.SteeringSourcePeer })
	}
	for _, msg := range msgs {
		s.unionActiveProvenance(msg.Provenance)
	}
	return msgs, holdPeers
}
