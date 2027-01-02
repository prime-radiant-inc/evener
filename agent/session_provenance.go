package agent

import (
	"iter"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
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
	daemon := s.inbox.DaemonSteeringPrefix()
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
func (s *Session) peekSteeringForTurn() ([]steeringMessage, admission.Holds) {
	s.mu.Lock()
	s.inbox.NoteSteeringDrain()
	msgs := s.inbox.SteeringSnapshot()
	s.mu.Unlock()
	msgs, holds := s.withoutHeldSteering(msgs)
	s.foldDrainedSteeringProvenance(msgs)
	return msgs, holds
}

// restoreConversation replays canonical records, not their fold copies. The
// latest frontier is sufficient to continue the delta chain without rewriting
// every earlier input on the next request.
func (s *Session) restoreConversation(entries iter.Seq2[int, transcript.Entry]) {
	for _, entry := range entries {
		t := entry.Turn
		if t.OriginalOrdinal != nil {
			continue
		}
		s.noteConversationTurnLocked(t)
	}
	if s.conversation.FrontierID != "" && !s.conversation.Unknown {
		s.conversation.VerifyRestoredFrontier(s.conversationSnapshot(mutationstore.Snapshot{}))
	}
	s.stageConversationInputs(s.history)
}

// noteConversationTurnLocked adopts one recorded turn and rewrites retained
// history references when it settles a retracted live frontier. Callers hold
// s.mu, except exclusive pre-publication restore in restoreConversation.
func (s *Session) noteConversationTurnLocked(turn schema.Turn) {
	s.rewriteRetractedFrontierLocked(s.conversation.NoteTurn(turn, s.id))
}

func (s *Session) rewriteRetractedFrontierLocked(replacement conversation.FrontierReplacement) {
	if replacement.Retracted == "" {
		return
	}
	for j := range s.history {
		if s.history[j].ConversationCoverageRef == replacement.Retracted {
			s.history[j].ConversationCoverageRef = replacement.Durable
		}
	}
}

// retainRetractedFrontierLocked keeps node as a live-only frontier head and
// applies its reference replacement to retained history. Callers hold s.mu.
func (s *Session) retainRetractedFrontierLocked(node *schema.ConversationFrontier) {
	s.rewriteRetractedFrontierLocked(s.conversation.RetainRetractedFrontier(node))
}

// ConversationProvenance samples only in-memory published state. A revision
// check prevents mixed admission cuts without nesting the session and journal
// locks or waiting for the filesystem serializer.
func (s *Session) ConversationProvenance() *appwire.ConversationProvenanceState {
	for {
		var journal mutationstore.Snapshot
		if s.clientMutations != nil {
			journal = s.clientMutations.Committed()
		}
		state := s.conversationSnapshot(journal)
		if s.clientMutations == nil {
			return state
		}
		if journal.ConversationRevision == s.clientMutations.Committed().ConversationRevision {
			return state
		}
	}
}

func (s *Session) conversationSnapshot(journal mutationstore.Snapshot) *appwire.ConversationProvenanceState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversation.SnapshotState(s.id, journal)
}

// SetTranscriptPublishedFunc installs the completed-publication handoff and
// seeds it at one canonical boundary. The snapshot is immutable. fn may take
// only its owner's leaf lock, never call Session or enter a projection gate.
// The raw SetTranscriptRecordedFunc hook retains its append-lock contract.
func (s *Session) SetTranscriptPublishedFunc(fn func(int64, *appwire.ConversationProvenanceState)) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	s.mu.Lock()
	s.transcriptPublished = fn
	s.mu.Unlock()
	s.publishTranscriptLocked(s.TranscriptRecordedLength())
}

func (s *Session) publishTranscriptLocked(length int64) {
	s.mu.Lock()
	fn := s.transcriptPublished
	s.mu.Unlock()
	if fn != nil {
		fn(length, s.ConversationProvenance())
	}
	// The readable boundary now covers what was just recorded, so the recorded
	// executions may be announced (#6816).
	if wake, turnID, ok := s.announcements.AdvanceReadable(); ok {
		s.announceFrontier(wake, turnID)
	}
}

// TranscriptPublicationHooks binds publication and frontier registration to one
// producer lifetime. Recorded retains Writer.OnRecorded's leaf-lock contract.
// Published runs after adoption with the immutable snapshot and byte boundary.
// RegisterFrontier runs at attach, outside Session.mu. A nil register means no
// registration and no release. PublishFrontier and ReleaseFrontier retain this
// runtime's identity, so neither can alter a replacement's registration.
type TranscriptPublicationHooks struct {
	Recorded         func(transcript.Record)
	Published        func(int64, *appwire.ConversationProvenanceState)
	RegisterFrontier func(func() events.ExecutionFrontier)
	PublishFrontier  func(string)
	ReleaseFrontier  func()
}

// SetDescendantTranscriptPublicationFunc installs a factory invoked once per
// new or restored descendant, before its writer attaches. Each invocation
// binds fresh hooks, so a retired producer cannot publish into its replacement.
func (s *Session) SetDescendantTranscriptPublicationFunc(fn func(string) TranscriptPublicationHooks) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.spawn.descendantPublication = fn
}

func (s *Session) bindDescendantTranscriptPublication() {
	if fn := s.cfg.spawn.descendantPublication; fn != nil {
		hooks := fn(s.id)
		s.transcriptRecorded, s.transcriptPublished = hooks.Recorded, hooks.Published
		if hooks.RegisterFrontier != nil {
			s.transcriptFrontier = transcriptFrontierBinding{hooks.RegisterFrontier, hooks.PublishFrontier, hooks.ReleaseFrontier}
		}
	}
}

func (s *Session) stageConversationInputs(turns []schema.Turn) {
	s.stageConversationInputsWithCoverage(turns, nil)
}

func (s *Session) stageConversationInputsWithCoverage(turns []schema.Turn, coverage map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conversation.StageInputs(turns, coverage)
}

func (s *Session) freezeConversationRequest() *conversation.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversation.FreezeRequest(s.id)
}

func (s *Session) activeConversationProvenance() *schema.ConversationOutputProvenance {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conversation.ActiveOutput()
}

func (s *Session) conversationInputIDs(mutationID string) []string {
	if mutationID != "" {
		if s.clientMutations == nil {
			return nil
		}
		return s.clientMutations.ConversationInputIDs(mutationID)
	}
	return []string{identifier.MustNewTurnID()}
}
