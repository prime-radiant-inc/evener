package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// appendTurnWithTranscriptMessage keeps the live model context and the durable
// semantic transcript distinct when a tool exposes explicitly private evidence.
func (s *Session) appendTurnWithTranscriptMessage(kind schema.TurnKind, live, persisted llm.Message) {
	t := schema.NewTurn(kind, live)
	persistedTurn := t
	persistedTurn.Message = persisted
	s.recordTurn(t, persistedTurn)
}

// appendTurnAfterTranscriptWrite runs one durability-first history-append/
// transcript-write pair atomically under attentionMu: write commits the
// turn's transcript entry (attentionMu already held — use the Locked write
// variants), and appendLocked appends it to s.history, plus any flags that
// must travel with the append, under s.mu. Holding attentionMu across the
// pair keeps it whole relative to a fold's publication transaction: the pair
// lands either entirely before the publish — the turn is in the fold's
// snapshot or merged tail, and its pre-marker entry
// gets a post-marker copy — or entirely after it, where its entry follows
// the markers on its own. A half-done pair could otherwise leave a
// pre-marker entry for a turn the publish never saw (lost on restart) or a
// post-marker entry racing the transaction's own tail rewrite (duplicated on
// restart). On write error nothing is appended; the error returns for the
// caller to report outside the locks.
//
// persisted is the exact transcript form write commits. It is recorded in
// the session's pair log so a fold publication can re-append that same form
// after its compaction markers — never the live turn, whose tool results
// deliberately retain the private evidence the persisted projection replaces
// with a placeholder.
func (s *Session) appendTurnAfterTranscriptWrite(persisted schema.Turn, write func() error, appendLocked func()) error {
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		return s.appendTurnAfterTranscriptWriteLocked(persisted, write, appendLocked)
	}()
	// A durable write whose whole line landed but did not sync returns nil —
	// the entry is a record, appended above — and leaves its sync failure on
	// the writer's warning queue. Surface it here, outside attentionMu: a
	// warning fires the notification hook, which must not run while this
	// session holds the transcript lock that hook's own records need.
	s.surfaceTranscriptWarnings()
	return err
}

func (s *Session) appendTurnAfterTranscriptWriteLocked(persisted schema.Turn, write func() error, appendLocked func()) error {
	// A write reports one of three things (see transcript.AppendSynced, and the
	// ordinary doors' recorded-or-nil): nil is recorded; ErrRetainedUnsynced is
	// ALSO recorded — the whole line is in the file — but not yet durable, so
	// the turn is adopted here (never re-appended, which would duplicate it on
	// restart) and the next fsync settles the debt; any other error recorded
	// nothing, so nothing is appended. Returning nil for the adopted case is
	// what keeps an owner from discarding its state and re-appending; the
	// retained diagnostic is on the writer's warning queue, surfaced outside the
	// lock by the caller's surfaceTranscriptWarnings.
	s.mu.Lock()
	s.recorder.BeginWrite()
	s.mu.Unlock()
	if err := write(); err != nil && !errors.Is(err, transcript.ErrRetainedUnsynced) {
		return err
	}
	s.mu.Lock()
	appendLocked()
	if s.stateDir != "" {
		s.recorder.LogPair(persisted)
		s.recorder.SettlePair()
	}
	s.recorder.StampStored(s.history, len(s.history)-1, persisted.Message)
	s.mu.Unlock()
	return nil
}

func (s *Session) appendTurnWithDurableTranscriptMessage(kind schema.TurnKind, live, persisted llm.Message) error {
	return s.appendPairedTurnVia(kind, live, persisted, s.writeTranscriptDurableLocked)
}

func (s *Session) appendPairedTurnVia(kind schema.TurnKind, live, persisted llm.Message, write func(schema.Turn) error) error {
	t := schema.NewTurn(kind, live)
	persistedTurn := t
	persistedTurn.Message = persisted
	err := s.appendTurnAfterTranscriptWrite(
		persistedTurn,
		func() error { return write(persistedTurn) },
		func() { s.history = append(s.history, t) },
	)
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// recordTurn adds a turn to the live model history and writes its persisted
// counterpart to the durable transcript — one atomic pair under attentionMu
// (append first, then the entry), for the same publication-transaction
// wholeness appendTurnAfterTranscriptWrite documents. The two turns differ
// only when a tool exposes explicitly private evidence; every other caller
// passes the same turn twice. It reports the entry's record.
func (s *Session) recordTurn(live, persisted schema.Turn) transcript.Record {
	return s.recordTurnOn(delivery.NoBound{}, func(w events.WarningData) { s.emit(w) }, live, persisted)
}

// recordTurnOn is recordTurn with the sink a recording failure is reported on.
// A hook completion recorded on a close publication bound passes a sink that
// publishes on that bound AND cannot redispatch the hook: the failure is an
// EventWarning, and the ordinary warning path fires the Notification hook, so a
// writer that keeps refusing would dispatch that hook again on every completion
// it could not record. Diagnosis, not a fresh dispatch.
//
// bound is the publication bound the caller's record runs under, nil on the
// ordinary path. It reaches the fail-closed announcement too: a poisoned writer
// latches a refusal, and announcing it on the ordinary path would hold a full
// authoritative buffer until the whole close cascade expired.
func (s *Session) recordTurnOn(bound context.Context, warn func(events.WarningData), live, persisted schema.Turn) transcript.Record {
	rec, _ := s.recordTurnVia(bound, transcript.DoorBuffered, false, warn, live, persisted)
	return rec
}

// recordToolResults is recordTurn for a tool round's results, through door. The
// turn goes on with them, so an entry the disk refused is owed until it takes
// one. It returns the write's error.
func (s *Session) recordToolResults(door transcript.Door, live, persisted schema.Turn) error {
	_, err := s.recordTurnVia(delivery.NoBound{}, door, true, func(w events.WarningData) { s.emit(w) }, live, persisted)
	return err
}

// recordTurnVia is recordTurnOn through door, reporting the write's error too.
// owed makes persisted a debt when the disk refuses it.
func (s *Session) recordTurnVia(bound context.Context, door transcript.Door, owed bool, warn func(events.WarningData), live, persisted schema.Turn) (transcript.Record, error) {
	live.SkillState = live.SkillState.Clone()
	persisted.SkillState = persisted.SkillState.Clone()
	s.attentionMu.Lock()
	s.mu.Lock()
	index := len(s.history)
	s.history = append(s.history, live)
	if s.stateDir != "" {
		s.recorder.LogPair(persisted)
	}
	s.recorder.BeginWrite()
	s.mu.Unlock()
	rec, err := s.recordTranscriptLocked(persisted, door, transcript.PlaceSession)
	if err == nil {
		s.mu.Lock()
		s.recorder.SettlePair()
		s.recorder.StampStored(s.history, index, persisted.Message)
		s.mu.Unlock()
	} else if owed && !errors.Is(err, transcript.ErrUnencodable) {
		s.oweResultsLocked(persisted)
	} else {
		// The write recorded nothing and failed: the ordinary Append door
		// returns an error only when no complete line was recorded (a whole
		// line that landed but did not sync returns nil and is retained), so
		// the ref is emptied as a tombstone — it must not ride the fold
		// rewrite tail back in after the markers as durable state the live
		// side never settled. The live turn stays for the caller's own
		// failure handling.
		s.mu.Lock()
		s.recorder.DiscardPair()
		s.mu.Unlock()
	}
	s.attentionMu.Unlock()
	if err != nil {
		warn(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	s.surfaceTranscriptWarningsOn(bound, warn)
	return rec, err
}

// oweResultsLocked keeps persisted, the pair just logged, until
// recordOwedResultsLocked records it. An entry no line can hold must not be
// owed: it would stand in the way of every later one. The caller holds
// attentionMu.
func (s *Session) oweResultsLocked(persisted schema.Turn) {
	persisted = s.withEntryModel(persisted)
	persisted.Usage = s.recordedUsage(persisted.Usage)
	running := s.attachedTranscript().RunningTurnID()
	s.mu.Lock()
	s.recorder.OweResults(persisted, running)
	s.mu.Unlock()
}

// recordOwedResultsLocked records the results the disk refused, once each and in
// order. An error leaves them owed, and nothing else may be recorded before
// them. The caller holds attentionMu.
func (s *Session) recordOwedResultsLocked() error {
	for {
		turn, place, ok := s.recorder.Owed()
		if !ok {
			return nil
		}
		rec, err := s.appendTranscriptLocked(turn, transcript.DoorDeferred, place)
		if err != nil && !errors.Is(err, transcript.ErrUnencodable) {
			return err
		}
		s.mu.Lock()
		s.recorder.SettleOwed(rec)
		s.mu.Unlock()
	}
}

// appendAssistantTurn appends an assistant turn that carries the full response
// metadata (usage stats and response ID) alongside the message content.
func (s *Session) appendAssistantTurn(resp llm.Response, finalAttempt ModelAttemptMetadata) error {
	return s.appendAssistantTurnWithAcceptance(resp, finalAttempt, false, false, false)
}

func (s *Session) appendAssistantTurnWithAcceptance(resp llm.Response, finalAttempt ModelAttemptMetadata, acceptedReply, quietYield, quietCompanion bool) error {
	t := schema.Turn{
		AcceptedReply:                   acceptedReply,
		QuietYield:                      quietYield,
		QuietCompanion:                  quietCompanion,
		Kind:                            schema.TurnAssistant,
		Message:                         conversation.AssistantHistoryMessage(resp.Message),
		Timestamp:                       s.sclock().Now().UTC(),
		Usage:                           resp.Usage,
		ResponseID:                      resp.ID,
		ResponseIDHash:                  finalAttempt.ResponseIDHash,
		ResponseProvider:                resp.Provider,
		ResponseModel:                   resp.Model,
		ResponseRequestModel:            finalAttempt.RequestModel,
		AttemptGroupID:                  finalAttempt.AttemptGroupID,
		ResponseEndpointFamily:          finalAttempt.EndpointFamily,
		ResponseProtocol:                finalAttempt.Protocol,
		ResponseEndpoint:                finalAttempt.EndpointURL,
		ResponseFinishReason:            resp.Finish.Reason,
		ResponseStorageScopeFingerprint: finalAttempt.StorageScopeFingerprint,
		ResponseRequestFingerprint:      finalAttempt.RequestFingerprint,
		ResponseContextMarker:           finalAttempt.ContextMarker,
		ResponseContextBoundary:         finalAttempt.ContextBoundary,
		ResultToolName:                  s.resultToolNameOverride(),
		RoundID:                         s.roundIDForModelCall(),
	}
	t.Authorship = s.roundTranscriptAuthorship()
	if !quietYield && !quietCompanion {
		t.AnswerToTurnIDs = s.executionAwaitingAnswerLinks()
	}
	if acceptedReply {
		t.CausalKnown, t.Causal = true, s.activeCausalProvenance()
	}
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		if request := finalAttempt.conversation; request != nil {
			// Compaction may publish while the provider is running. Base the
			// delta on the current canonical frontier under the transcript door,
			// but keep exactly the inputs that this request actually presented.
			s.mu.Lock()
			t.ConversationFrontier, t.ConversationProvenance = s.conversation.OutputForRequest(request)
			s.mu.Unlock()
		}
		return s.appendTurnAfterTranscriptWriteLocked(
			t,
			func() error { return s.writeTranscriptDeferredLocked(t) },
			func() { s.adoptReplyLocked(t) },
		)
	}()
	s.surfaceTranscriptWarnings()
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// adoptReplyLocked adds the model's recorded reply t to the live history.
// Callers hold s.mu.
func (s *Session) adoptReplyLocked(t schema.Turn) {
	s.history = append(s.history, t)
	s.proseBeforeTurn = s.runProse
	if t.Message.Text() != "" {
		s.runProse = true
	}
	// The round's entry is recorded: the next model call is a new round (a
	// pause_turn continuation, a bare-text retry, the next tool round).
	s.roundID = ""
	s.noteAgentMessageLocked(lastAgentText(t.Message))
}

// lastAgentText is the text of the agent message an assistant response records
// last: its last text part that says something, the one the transcript shows
// last (internal/apptranscript projects each text part as its own agentMessage
// item). Reasoning, redacted reasoning and tool calls are not agent messages,
// so none of them reaches a row.
func lastAgentText(message llm.Message) string {
	for _, part := range slices.Backward(message.Content) {
		if part.Kind == llm.ContentText && strings.TrimSpace(part.Text) != "" {
			return part.Text
		}
	}
	return ""
}

// noteAgentMessageLocked records the opening of an agent message the session
// just wrote to its transcript, which its Finished row shows (S1d): one line
// cut to the wire's bound. A message with no text leaves the last one
// standing. The caller holds s.mu.
func (s *Session) noteAgentMessageLocked(text string) {
	if excerpt := appwire.Excerpt(text, appwire.MaxMessageExcerptRunes); excerpt != "" {
		s.lastMessage = excerpt
	}
}

type internalTranscriptInputKey struct{}

// Call before session/transcript leaf locks. The descriptor's physical store
// owner is not necessarily the delegate's logical parent.
func (s *Session) transcriptAuthor() schema.TranscriptAuthor {
	if s.delegateController != nil && s.owningDelegateID != "" {
		c := s.delegateController
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.durable.TranscriptAuthor(s.owningDelegateID, c.rootSessionID)
	}
	if s.id == "" {
		return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: s.id}
}

func (c *delegateTreeController) transcriptActorAuthorLocked(actor delegateActor) schema.TranscriptAuthor {
	if actor.lease != nil {
		return c.durable.TranscriptAuthor(actor.lease.delegateID, c.rootSessionID)
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: actor.rootSessionID}
}

func (s *Session) roundTranscriptAuthorship() *schema.TranscriptAuthorship {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roundAuthorship.Clone()
}
