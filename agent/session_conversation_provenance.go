package agent

import (
	"iter"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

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
