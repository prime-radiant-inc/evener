package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// recordedRound is the last model round of an execution, as its transcript
// entries tell it.
type recordedRound struct {
	started   time.Time
	assistant schema.Turn
	// messages are the round's COMMUNICATE entries, in delivery order.
	messages []schema.Turn
	// unresolved are the round's calls with no recorded result.
	unresolved []llm.ToolCallData
	// draft is whether the round's results hold its answer for a Stop hook.
	draft bool
	// over is whether a reopen marker or a recorded failure followed the
	// round, so that nothing in it ended the turn.
	over bool
	// spent is how many rounds with calls the execution recorded, this one
	// included.
	spent int
}

// lastRecordedRounds reads the last model round of every execution unsettled
// names, and which of them have their completion. A reopen marker takes the
// completion before it back.
func lastRecordedRounds(entries iter.Seq2[int, transcript.Entry], unsettled map[string]bool) (rounds map[string]*recordedRound, ended map[string]bool) {
	rounds, ended = map[string]*recordedRound{}, map[string]bool{}
	started := map[string]time.Time{}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Format == 0 || turn.OriginalOrdinal != nil || !unsettled[turn.TurnID] {
			continue
		}
		if started[turn.TurnID].IsZero() || turn.Kind == schema.TurnReopen {
			started[turn.TurnID] = turn.Timestamp
		}
		if turn.Kind == schema.TurnReopen || turn.Kind == schema.TurnCompletion {
			ended[turn.TurnID] = turn.Kind == schema.TurnCompletion
		}
		if round := rounds[turn.TurnID].with(turn, started[turn.TurnID]); round != nil {
			rounds[turn.TurnID] = round
		}
	}
	return rounds, ended
}

// with is the last round of an execution once turn, its next entry, is read: r,
// or a new one that a reply opens; nil before the first. started is when the
// execution, or its latest run, began.
func (r *recordedRound) with(turn schema.Turn, started time.Time) *recordedRound {
	switch {
	case turn.Kind == schema.TurnAssistant:
		next := &recordedRound{started: started, assistant: turn, unresolved: assistantToolCalls(turn.Message)}
		if r != nil {
			next.spent = r.spent
		}
		if len(next.unresolved) > 0 {
			next.spent++
		}
		return next
	case r == nil:
	case turn.Kind == schema.TurnReopen || turn.Kind == schema.TurnFailure:
		r.over = true
	case turn.Kind == schema.TurnCommunicate && turn.Communicate != nil:
		r.messages = append(r.messages, turn)
	case turn.Kind == schema.TurnToolResults:
		for _, part := range turn.Message.Content {
			if part.ToolResult == nil {
				continue
			}
			r.unresolved = slices.DeleteFunc(r.unresolved, func(call llm.ToolCallData) bool { return call.ID == part.ToolResult.ToolCallID })
			if state, ok := schema.DecodeCommunicateToolState(part.ToolResult.ToolState); ok && state.BoundaryPending {
				r.draft = true
			}
		}
	}
	return r
}

// answer is the entry that gave the round's final answer, or nil when the turn
// was not over: the round only reported progress, a Stop hook (stopHook tells
// whether one is configured) had yet to decide on the answer, a question asked
// beside it may never have been posted, or the turn failed or reopened after
// the round. What a Stop hook decided is recorded with the completion alone, so
// an answer it had allowed counts as undecided until then.
func (r *recordedRound) answer(stopHook bool, canonicalName func(string) string) *schema.Turn {
	if r.over {
		return nil
	}
	for _, call := range r.unresolved {
		if canonicalName(call.Name) == askUserToolName {
			return nil
		}
	}
	if r.assistant.AcceptedReply {
		return &r.assistant
	}
	for i, message := range r.messages {
		if !message.Communicate.EndTurn {
			continue
		}
		// An answer that waits for the user goes to no Stop hook, and a hook's
		// own replacement answer has already been decided on.
		if message.Communicate.AwaitAnswer || message.AcceptedReply || !stopHook && !r.draft {
			return &r.messages[i]
		}
		return nil
	}
	return nil
}

// results is the tool-results message the crash cut off. A delivered message
// gets the result its call would have returned: only the first that ended the
// turn was accepted as its answer. Any other call's outcome is unknown.
func (r *recordedRound) results(canonicalName func(string) string) llm.Message {
	message := syntheticToolResultsTurn(r.unresolved).Message
	answered := false
	for _, delivered := range r.messages {
		info := delivered.Communicate
		accepted := !info.EndTurn || !answered
		answered = answered || info.EndTurn
		for _, part := range message.Content {
			if part.ToolResult.ToolCallID != info.CallID {
				continue
			}
			next := tool.CommunicateNextSendAndContinue
			if info.AwaitAnswer {
				next = tool.CommunicateNextSendAndAwaitAnswer
			} else if info.EndTurn {
				next = tool.CommunicateNextSendAndEndTurn
			}
			response, state := communicateVerdict(next, accepted, []string{})
			// A turn that runs on did not end with this answer. Its completion
			// names the one it does end with.
			state.BoundaryPending = r.over && accepted && info.EndTurn && !info.AwaitAnswer
			output, _ := json.Marshal(response)
			toolState, _ := json.Marshal(state)
			*part.ToolResult = llm.ToolResultData{
				ToolCallID: info.CallID,
				Name:       canonicalName(part.ToolResult.Name),
				Content:    string(output),
				ToolState:  toolState,
			}
		}
	}
	return message
}

// settleEndedInputs settles the client message of every turn ended names, whose
// completion the transcript holds: that turn is over, and only the disk kept
// its message owed.
func (s *Session) settleEndedInputs(ended map[string]bool, failed func(error)) {
	for _, turnID := range slices.Sorted(maps.Keys(ended)) {
		if !ended[turnID] {
			continue
		}
		if _, err := s.settleEndedInput(turnID); err != nil {
			failed(unfinishedAnswer(err))
		}
	}
}

// finishAnsweredExecutions finishes every open execution whose final answer the
// transcript holds in its last round: the user has that answer, so running the
// turn again would give another. It marks each closed in executions and reports
// whether it recorded anything.
//
// A client message's work is settled before the entries that finish its turn
// are written, as when a turn ends normally: a crash in between leaves an open
// execution that owes no run, which the next restore finishes the same way. A
// turn an accepted Stop names stays the Stop's to end.
func (s *Session) finishAnsweredExecutions(rounds map[string]*recordedRound, executions map[string]bool, failed func(error)) bool {
	recorded := false
	for _, turnID := range slices.Sorted(maps.Keys(rounds)) {
		if !executions[turnID] {
			continue
		}
		round := rounds[turnID]
		answer := round.answer(s.hasReplyStopHook(), s.canonicalToolName)
		if answer == nil {
			continue
		}
		settled, err := s.settleEndedInput(turnID)
		if err != nil {
			failed(unfinishedAnswer(err))
		}
		if !settled {
			continue
		}
		executions[turnID] = false
		wrote, err := s.recordAnsweredTurnEnd(turnID, round, answer)
		if err != nil {
			failed(unfinishedAnswer(err))
		}
		recorded = recorded || wrote
	}
	return recorded
}

func unfinishedAnswer(err error) error {
	return fmt.Errorf("finishing an answered turn failed: %w", err)
}

// settleEndedInput retires the client message turnID ran for, if any. It
// reports false when the turn is not this recovery's to finish: a Stop names
// it, or its message is still in another state than running. A settled message
// the disk refused to save is an error beside true. A turn that waited for no
// message waits no longer.
func (s *Session) settleEndedInput(turnID string) (bool, error) {
	if s.clientMutations == nil {
		return true, nil
	}
	snapshot := s.clientMutations.snapshot()
	if stopEndsTurn(snapshot, turnID) {
		return false, nil
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.TurnID != turnID {
			continue
		}
		if !s.clientMutationUserTranscriptIncorporated(id, turnID) {
			return false, nil
		}
		if _, err := s.completeClientMutationTurnWithState(id, "terminal"); err != nil {
			return errors.Is(err, errClientMutationUnsaved), err
		}
	}
	s.endWait(turnID)
	return true, nil
}

// stopEndsTurn reports whether an accepted Stop ends turnID: its fence names
// the turn, or it has already settled the turn's message as interrupted, which
// comes before the turn's completion is recorded. The Stop's own record proves
// it only for a turn no message is named after: a message the Stop put back on
// the queue, or a steer it left pending, runs again under the same name.
func stopEndsTurn(snapshot clientMutationSnapshot, turnID string) bool {
	if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == turnID {
		return true
	}
	stopped, named := false, false
	for id, record := range snapshot.Journal {
		if record.StableTurnID != turnID {
			continue
		}
		interrupted := record.ExecutionState == "interrupted"
		switch _, pending := snapshot.PendingExecutions[id]; {
		case record.Method == clientMutationMethodInterrupt:
			stopped = stopped || interrupted
		case record.Method == clientMutationMethodStart || record.Method == clientMutationMethodQueue:
			if interrupted {
				return true
			}
			named = true
		default:
			named = named || pending
		}
	}
	return stopped && !named
}

// recordAnsweredTurnEnd records what the crash cut off after answer: the
// round's missing tool results, while they can still follow it, and the
// completion, which carries the time the answer was given. It reports whether it
// recorded anything.
func (s *Session) recordAnsweredTurnEnd(turnID string, round *recordedRound, answer *schema.Turn) (recorded bool, err error) {
	recorded, err = s.recordMissingResults(turnID, round)
	if err != nil && !recorded {
		return false, err
	}
	message := lastAgentText(answer.Message)
	if answer.Communicate != nil {
		message = answer.Communicate.Message
	}
	s.mu.Lock()
	s.noteAgentMessageLocked(message)
	if answer.Timestamp.After(s.lastTurnEndedAt) {
		s.lastTurnEndedAt = answer.Timestamp
	}
	s.mu.Unlock()
	rec, err := s.recordInTurn(turnID, schema.Turn{Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{
		Status:      schema.TurnCompleted,
		CompletedAt: answer.Timestamp,
		DurationMS:  max(answer.Timestamp.Sub(round.started).Milliseconds(), 0),
	}})
	return recorded || rec.Recorded, err
}

// resumeCutOffRound goes on from the last round turnID recorded before it was
// cut short, its reopen marker being recorded: the rounds it ran stay spent, and
// every call that round left without a result gets one. The marker comes first,
// so readers know that the call's run had ended and the result only explains it.
// A crash in between leaves the round as it was, and the next restore finds the
// same calls again. It returns the error of a write that did not record them.
func (s *Session) resumeCutOffRound(turnID string) error {
	s.mu.Lock()
	round := s.cutOffRounds[turnID]
	delete(s.cutOffRounds, turnID)
	if round != nil {
		s.execution.spentRounds = round.spent
	}
	s.mu.Unlock()
	if round == nil {
		return nil
	}
	round.over = true
	_, err := s.recordMissingResults(turnID, round)
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// recordMissingResults records a result for every call of round that has none,
// and reports whether it did.
//
// A result can only be recorded while it still follows its round in the model's
// history. Behind any other turn, a reload would hand the provider a result
// without its call, so such a round keeps the history repair's stand-in alone.
func (s *Session) recordMissingResults(turnID string, round *recordedRound) (recorded bool, err error) {
	if len(round.unresolved) == 0 {
		return false, nil
	}
	callID := round.unresolved[0].ID
	s.mu.Lock()
	follows := s.toolResultStandInLocked(callID, true) >= 0
	s.mu.Unlock()
	if !follows {
		return false, nil
	}
	rec, err := s.recordInTurn(turnID, s.newToolResultsTurn(round.results(s.canonicalToolName)))
	if rec.Recorded {
		s.replaceToolResultStandIn(callID, rec.Turn)
	}
	return rec.Recorded, err
}

// replaceToolResultStandIn puts a recorded tool-results turn where the history
// repair stood in for it, behind the last assistant turn, so the model reads
// the outcomes the transcript holds.
func (s *Session) replaceToolResultStandIn(callID string, recorded schema.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := s.toolResultStandInLocked(callID, false); at >= 0 {
		s.history[at] = recorded
		s.bumpHistoryRevisionLocked()
	}
}

// toolResultStandInLocked is the place in history of the tool results that
// answer callID behind the last assistant turn, or -1. With latest, nothing
// that ends a tool round may follow them. Callers hold s.mu.
func (s *Session) toolResultStandInLocked(callID string, latest bool) int {
	for i, turn := range slices.Backward(s.history) {
		switch {
		case turn.Kind == schema.TurnToolResults && slices.ContainsFunc(turn.Message.Content, func(part llm.ContentPart) bool {
			return part.ToolResult != nil && part.ToolResult.ToolCallID == callID
		}):
			return i
		case turn.Kind == schema.TurnAssistant || latest && !keepsToolRoundOpen(turn.Kind):
			return -1
		}
	}
	return -1
}
