package acpbridge

import (
	"errors"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// TranscriptMutationMark is one client mutation's presence in the transcript.
type TranscriptMutationMark struct {
	TurnID       string
	StableTurnID string
	User         bool
	Steering     bool
	Failure      bool
}

// TranscriptCompletionMark is a recorded completion row's outcome.
type TranscriptCompletionMark struct {
	Status    schema.TurnCompletionStatus
	Uncertain bool
}

// ClientMutationTranscriptIndex is the transcript's compact client-mutation
// identity view, built under the write lock at open. Native sessions build the
// same index from their restored entries, and a headless owner uses it to
// settle pending input after a crash.
type ClientMutationTranscriptIndex struct {
	Turns       map[string]TranscriptMutationMark
	Completions map[string]TranscriptCompletionMark
}

func buildClientMutationTranscriptIndex(entries []transcript.Entry) ClientMutationTranscriptIndex {
	index := ClientMutationTranscriptIndex{
		Turns:       make(map[string]TranscriptMutationMark),
		Completions: make(map[string]TranscriptCompletionMark),
	}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.ClientMutationID != "" {
			mark := index.Turns[turn.ClientMutationID]
			mark.TurnID = turn.TurnID
			mark.StableTurnID = turn.StableTurnID
			switch turn.Kind {
			case schema.TurnUserInput:
				mark.User = true
			case schema.TurnFailure:
				mark.Failure = true
			case schema.TurnSteering:
				mark.Steering = true
			}
			index.Turns[turn.ClientMutationID] = mark
		}
		if turn.Kind == schema.TurnCompletion && turn.TurnID != "" && turn.Completion != nil {
			index.Completions[turn.TurnID] = TranscriptCompletionMark{
				Status:    turn.Completion.Status,
				Uncertain: turn.Message.Text() != "",
			}
		}
	}
	return index
}

// TranscriptMutationIndex returns the compact client-mutation index built at
// open and kept current as this owner records prompt rows.
func (s *Store) TranscriptMutationIndex() ClientMutationTranscriptIndex {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transcriptIndex
}

// BeginPromptTurn opens the transcript execution for an input the shared
// headless engine owns. It replaces the admission-bound Begin for root ACP
// prompt turns; child delegates keep Begin/Finish.
func (s *Store) BeginPromptTurn(turnID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	if turnID == "" {
		return errors.New("prompt turn id is required")
	}
	if s.disk.Active != "" {
		return ErrBusy
	}
	if s.promptTurnID != "" && s.promptTurnID != turnID {
		return errors.New("another ACP prompt turn is active")
	}
	if s.promptTurnID == turnID {
		return nil
	}
	s.writer.BeginExecution(turnID, false)
	s.promptTurnID = turnID
	return nil
}

// RecordPromptTurn records one user-input or steering row in the open prompt
// turn. The caller writes every row before telling the engine the claim was
// incorporated.
func (s *Store) RecordPromptTurn(turn schema.Turn) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	if s.promptTurnID == "" {
		return errors.New("no active ACP prompt turn")
	}
	switch turn.Kind {
	case schema.TurnUserInput, schema.TurnSteering:
	default:
		return errors.New("not an ACP prompt input row")
	}
	if err := s.record(turn, transcript.PlaceSession); err != nil {
		return err
	}
	if turn.Kind != schema.TurnSteering {
		return nil
	}
	// A steering row licenses dropping the steer's pending journal copy when
	// the claim incorporates it; it must be durable, not merely recorded, or a
	// crash that loses the row would drop the steer from both the transcript
	// and the journal.
	return s.settleRecordDurabilityLocked()
}

// FinishPromptTurn writes the completion row for an engine-owned prompt turn
// and advances the indexed turn count. The completion shape matches settle's:
// an unconfirmed outcome is recorded as interrupted with the explanation the
// transcript projects, and a confirmed outcome stays status-only.
func (s *Store) FinishPromptTurn(turnID string, status ReceiptStatus, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	if turnID == "" || s.promptTurnID != turnID {
		return errors.New("no matching active ACP prompt turn")
	}
	if err := s.writeCompletionRowLocked(turnID, status, reason); err != nil {
		return err
	}
	// The recorded completion frees the prompt slot even while its durability
	// is still settling: the input journal retains the turn's outcome until
	// the barrier succeeds, and a slot left set by an unsettled barrier would
	// refuse every later prompt as already active.
	s.promptTurnID = ""
	s.countCompletedTurnLocked()
	// The completion row licenses retiring the input execution; it must be
	// durable, not merely recorded, or a crash that loses the row would
	// strand the turn with no journal payload left to repair from.
	if err := s.settleRecordDurabilityLocked(); err != nil {
		return err
	}
	return nil
}

// FinishRecoveredPromptTurn records the completion row for a turn whose user
// row already landed before the owner died. It does not open an execution: the
// transcript already holds the turn, and the caller settled the engine state
// from the same recovery decision.
func (s *Store) FinishRecoveredPromptTurn(turnID string, status ReceiptStatus, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fault != nil {
		return s.fault
	}
	if turnID == "" {
		return errors.New("prompt turn id is required")
	}
	if err := s.writeCompletionRowLocked(turnID, status, reason); err != nil {
		return err
	}
	// The recovered completion row licenses acknowledging the recovery
	// outcome; it must be durable, not merely recorded, or a crash that loses
	// the row would drop it from both the transcript and the journal.
	if err := s.settleRecordDurabilityLocked(); err != nil {
		return err
	}
	s.countCompletedTurnLocked()
	return nil
}

func (s *Store) writeCompletionRowLocked(turnID string, status ReceiptStatus, reason string) error {
	switch status {
	case StatusUncertain, StatusCompleted, StatusInterrupted, StatusFailed:
	default:
		return errors.New("invalid ACP terminal status")
	}
	completion := schema.TurnCompletionStatus(status)
	if status == StatusUncertain {
		completion = schema.TurnInterrupted
	}
	turn := schema.Turn{Kind: schema.TurnCompletion, Timestamp: time.Now().UTC()}
	if status == StatusUncertain {
		turn.Message = llm.System(reason)
	}
	turn.Completion = &schema.TurnCompletionInfo{Status: completion, CompletedAt: turn.Timestamp}
	return s.record(turn, transcript.PlaceInTurn(turnID))
}

func (s *Store) countCompletedTurnLocked() {
	_ = s.UpdateMeta(func(meta *schema.SessionMeta) {
		meta.TurnCount++
		meta.AcceptedInputTurns++
		meta.UpdatedAt = time.Now().UTC()
	})
}

// RecordTitleFallback records the first prompt as the session's
// OriginalPrompt when it has none.
func (s *Store) RecordTitleFallback(text string) {
	s.recordTitleFallback(text)
}
