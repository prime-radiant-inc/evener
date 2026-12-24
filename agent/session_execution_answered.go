package agent

import (
	"encoding/json"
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
}

// lastRecordedRounds reads the last model round of every execution open names
// true. A reopen marker or a recorded failure leaves an execution without one:
// what came before it did not end the turn.
func lastRecordedRounds(entries iter.Seq2[int, transcript.Entry], open map[string]bool) map[string]*recordedRound {
	rounds := map[string]*recordedRound{}
	started := map[string]time.Time{}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Format == 0 || turn.OriginalOrdinal != nil || !open[turn.TurnID] {
			continue
		}
		if started[turn.TurnID].IsZero() || turn.Kind == schema.TurnReopen {
			started[turn.TurnID] = turn.Timestamp
		}
		round := rounds[turn.TurnID]
		switch {
		case turn.Kind == schema.TurnAssistant:
			rounds[turn.TurnID] = &recordedRound{started: started[turn.TurnID], assistant: turn, unresolved: assistantToolCalls(turn.Message)}
		case turn.Kind == schema.TurnReopen || turn.Kind == schema.TurnFailure:
			delete(rounds, turn.TurnID)
		case round == nil:
		case turn.Kind == schema.TurnCommunicate && turn.Communicate != nil:
			round.messages = append(round.messages, turn)
		case turn.Kind == schema.TurnToolResults:
			for _, part := range turn.Message.Content {
				if part.ToolResult == nil {
					continue
				}
				round.unresolved = slices.DeleteFunc(round.unresolved, func(call llm.ToolCallData) bool { return call.ID == part.ToolResult.ToolCallID })
				if state, ok := schema.DecodeCommunicateToolState(part.ToolResult.ToolState); ok && state.BoundaryPending {
					round.draft = true
				}
			}
		}
	}
	return rounds
}

// answer is the entry that gave the round's final answer, or nil when the turn
// was not over: the round only reported progress, a Stop hook (stopHook tells
// whether one is configured) had yet to decide on the answer, or a question
// asked beside it may never have been posted.
func (r *recordedRound) answer(stopHook bool, canonicalName func(string) string) *schema.Turn {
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

// finishAnsweredExecutions finishes every open execution whose final answer the
// transcript holds: the user has that answer, so running the turn again would
// give another. It marks each closed in executions and reports whether it
// recorded anything.
//
// A client message's work is settled before the entries that finish its turn
// are written, as when a turn ends normally: a crash in between leaves an open
// execution that owes no run, which the next restore finishes the same way. A
// turn an accepted Stop names stays the Stop's to end.
func (s *Session) finishAnsweredExecutions(entries iter.Seq2[int, transcript.Entry], executions map[string]bool) bool {
	rounds := lastRecordedRounds(entries, executions)
	recorded := false
	for _, turnID := range slices.Sorted(maps.Keys(rounds)) {
		round := rounds[turnID]
		answer := round.answer(s.hasReplyStopHook(), s.canonicalToolName)
		if answer == nil {
			continue
		}
		settled, err := s.settleAnsweredInput(turnID)
		if settled {
			executions[turnID] = false
			var wrote bool
			wrote, err = s.recordAnsweredTurnEnd(turnID, round, answer)
			recorded = recorded || wrote
		}
		if err != nil {
			s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: fmt.Sprintf("finishing an answered turn failed: %v", err)})
		}
	}
	return recorded
}

// settleAnsweredInput retires the client message turnID ran for, if any. It
// reports false when the turn is not this recovery's to finish: a Stop names
// it, or its message is still in another state than running.
func (s *Session) settleAnsweredInput(turnID string) (bool, error) {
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
		if err := s.completeClientMutationTurn(id); err != nil {
			return false, err
		}
	}
	return true, nil
}

// stopEndsTurn reports whether an accepted Stop ends turnID: its fence names
// the turn, or it has already settled the turn's message as interrupted, which
// comes before the turn's completion is recorded. The Stop's own record proves
// nothing: a message it put back on the queue runs again under the same name.
func stopEndsTurn(snapshot clientMutationSnapshot, turnID string) bool {
	if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == turnID {
		return true
	}
	for _, record := range snapshot.Journal {
		if record.StableTurnID == turnID && record.ExecutionState == "interrupted" &&
			(record.Method == clientMutationMethodStart || record.Method == clientMutationMethodQueue) {
			return true
		}
	}
	return false
}

// recordAnsweredTurnEnd records what the crash cut off after answer: the
// round's missing tool results and the completion, which carries the time the
// answer was given. It reports whether it recorded anything.
func (s *Session) recordAnsweredTurnEnd(turnID string, round *recordedRound, answer *schema.Turn) (recorded bool, err error) {
	if len(round.unresolved) > 0 {
		rec, err := s.recordInTurn(turnID, s.newToolResultsTurn(round.results(s.canonicalToolName)))
		if !rec.Recorded {
			return false, err
		}
		recorded = true
		s.replaceToolResultStandIn(round.unresolved[0].ID, rec.Turn)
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

// replaceToolResultStandIn puts a recorded tool-results turn where the history
// repair stood in for it, behind the last assistant turn, so the model reads
// the outcomes the transcript holds.
func (s *Session) replaceToolResultStandIn(callID string, recorded schema.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, turn := range slices.Backward(s.history) {
		if turn.Kind == schema.TurnAssistant {
			return
		}
		if turn.Kind == schema.TurnToolResults && slices.ContainsFunc(turn.Message.Content, func(part llm.ContentPart) bool {
			return part.ToolResult != nil && part.ToolResult.ToolCallID == callID
		}) {
			s.history[i] = recorded
			s.bumpHistoryRevisionLocked()
			return
		}
	}
}
