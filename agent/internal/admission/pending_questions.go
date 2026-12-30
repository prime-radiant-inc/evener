package admission

import (
	"slices"
	"strings"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// PendingQuestions owns the live pending ask_user set, the
// communicate(send_and_await_answer) pause, and the identity, revision and
// hold decisions derived from them. Session.mu guards its state; its methods
// do not lock.
type PendingQuestions struct {
	pending  []AskQuestion
	revision uint64
	// callArgs and callIDs describe the live calls that shared pending, one
	// entry per call rather than per question. Replacing pending clears both
	// because parsed questions cannot reconstruct a call's original arguments.
	callArgs [][]byte
	callIDs  []appwire.PendingAskCall
	// awaitingAnswer marks an accepted send_and_await_answer reply and
	// awaitingAnswerTurnID names the turn whose reply the answer answers.
	awaitingAnswer       bool
	awaitingAnswerTurnID string
}

// Questions returns a borrowed view for use under Session.mu.
func (p *PendingQuestions) Questions() []AskQuestion {
	return p.pending
}

func (p *PendingQuestions) HasQuestions() bool {
	return len(p.pending) > 0
}

// Snapshot projects the bounded first pending question and the complete named
// call set for the AppWire revision fence. instanceID and bootGeneration
// identify the session generation that published revision.
func (p *PendingQuestions) Snapshot(instanceID, bootGeneration string) (*appwire.PendingQuestion, *appwire.PendingAskState) {
	state := &appwire.PendingAskState{
		Version:        1,
		InstanceID:     instanceID,
		Revision:       p.revision,
		BootGeneration: bootGeneration,
		Calls:          []appwire.PendingAskCall{},
	}
	seen := make(map[appwire.PendingAskCall]bool)
	for _, question := range p.pending {
		ref := appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}
		if ref.TurnID == "" || ref.CallID == "" {
			state.CalllessCount++
		} else if !seen[ref] {
			seen[ref] = true
			state.Calls = append(state.Calls, ref)
		}
	}
	state.CompositeTotal = len(state.Calls)
	if len(p.pending) == 0 {
		return nil, state
	}
	first := p.pending[0]
	question := appwire.BoundedPendingQuestion(first.Question, first.Options, len(p.pending))
	if first.TurnID != "" && first.CallID != "" {
		question.TurnID, question.CallID = first.TurnID, first.CallID
	}
	question.Complete = appwire.ClonePointer(first.Complete)
	question.Truncated = appwire.ClonePointer(first.Truncated)
	return &question, state
}

// Replace sets pending from a clear or restore and invalidates the live-only
// call arguments and IDs.
func (p *PendingQuestions) Replace(pending []AskQuestion) {
	if pending != nil || len(p.pending) != 0 {
		p.revision++
	}
	p.pending = pending
	p.callArgs = nil
	p.callIDs = nil
}

// AppendCall adds one live ask_user call's parsed questions and its normalized
// arguments, stamping the call's turn and call identity and deriving the
// bounded excerpt's completeness from the full arguments.
func (p *PendingQuestions) AppendCall(parsed []AskQuestion, argsJSON []byte, turnID, callID string) {
	full, err := ParseAskUserCallArguments(argsJSON)
	for i := range parsed {
		parsed[i].TurnID = turnID
		parsed[i].CallID = callID
		if err == nil && i < len(full) {
			q := full[i]
			bounded := appwire.BoundedPendingQuestion(q.Question, parsed[i].Options, len(parsed))
			truncated := bounded.Question != appwire.Excerpt(q.Question, utf8.RuneCountInString(q.Question)+1) || len(bounded.Options) != len(q.Options)
			complete := len(full) == 1 && !q.MultiSelect && q.Why == "" && q.IfUnanswered == ""
			for j, option := range q.Options {
				if j < len(bounded.Options) && bounded.Options[j] != appwire.Excerpt(option.Label, utf8.RuneCountInString(option.Label)+1) {
					truncated = true
				}
				complete = complete && option.Description == "" && !option.Recommended
			}
			complete = complete && !truncated
			parsed[i].Complete, parsed[i].Truncated = &complete, &truncated
		}
	}
	p.pending = append(p.pending, parsed...)
	p.callArgs = append(p.callArgs, argsJSON)
	p.callIDs = append(p.callIDs, appwire.PendingAskCall{TurnID: turnID, CallID: callID})
	p.revision++
}

// Clear drops the pending set and awaited-answer pause together for a user act.
func (p *PendingQuestions) Clear() {
	p.Replace(nil)
	p.clearAwaitingAnswer()
}

// ClearResolution drops the calls a reply resolved. A nil resolution clears
// the whole set; any reply clears the awaited-answer pause, including a
// fenced reply whose resolution matches no pending call.
func (p *PendingQuestions) ClearResolution(resolution *schema.AskResolution) {
	p.clearAwaitingAnswer()
	if resolution == nil {
		p.Replace(nil)
		return
	}
	legacy := resolution.LegacyCount
	named := make(map[appwire.PendingAskCall]bool, len(resolution.Calls))
	for _, call := range resolution.Calls {
		named[call] = true
	}
	remaining := make([]AskQuestion, 0, len(p.pending))
	for _, question := range p.pending {
		call := appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}
		if call.TurnID == "" || call.CallID == "" {
			if legacy > 0 {
				legacy--
				continue
			}
		} else if named[call] {
			continue
		}
		remaining = append(remaining, question)
	}
	if len(remaining) == len(p.pending) {
		return
	}
	p.pending = remaining
	p.revision++
	stillPending := make(map[appwire.PendingAskCall]bool, len(remaining))
	for _, question := range remaining {
		stillPending[appwire.PendingAskCall{TurnID: question.TurnID, CallID: question.CallID}] = true
	}
	var args [][]byte
	var ids []appwire.PendingAskCall
	for i, call := range p.callIDs {
		if stillPending[call] {
			ids = append(ids, call)
			args = append(args, p.callArgs[i])
		}
	}
	p.callIDs, p.callArgs = ids, args
}

// Arguments copies the normalized arguments of live pending ask_user calls in
// call order.
func (p *PendingQuestions) Arguments() [][]byte {
	out := make([][]byte, len(p.callArgs))
	for i, args := range p.callArgs {
		out[i] = append([]byte(nil), args...)
	}
	return out
}

// RebindCallID updates a live pending ask's synthetic call ID to the real ACP
// tool call ID and bumps the revision the wire fences on.
func (p *PendingQuestions) RebindCallID(oldCallID, newCallID string) {
	changed := false
	for i := range p.pending {
		if p.pending[i].CallID == oldCallID {
			p.pending[i].CallID = newCallID
			changed = true
		}
	}
	for i := range p.callIDs {
		if p.callIDs[i].CallID == oldCallID {
			p.callIDs[i].CallID = newCallID
			changed = true
		}
	}
	if changed {
		p.revision++
	}
}

// AskTurnIDs lists the distinct execution turn IDs that own pending questions.
// A restored question without recorded execution identity supplies no link.
func (p *PendingQuestions) AskTurnIDs() []string {
	var ids []string
	for _, question := range p.pending {
		ids = AppendAnswerTurnIDs(ids, question.TurnID)
	}
	return ids
}

// AnswerTurnIDs lists every turn a user reply answers: the pending ask
// questions plus the turn whose send_and_await_answer reply paused the session.
func (p *PendingQuestions) AnswerTurnIDs() []string {
	return AppendAnswerTurnIDs(p.AskTurnIDs(), p.awaitingAnswerTurnID)
}

// AppendAwaitingAnswerLink adds the paused turn whose reply an answer answers,
// skipping the execution that is itself recording the answer.
func (p *PendingQuestions) AppendAwaitingAnswerLink(ids []string, exclude string) []string {
	if p.awaitingAnswerTurnID != "" && p.awaitingAnswerTurnID != exclude {
		return AppendAnswerTurnIDs(ids, p.awaitingAnswerTurnID)
	}
	return ids
}

// AwaitingOriginFor reports the paused turn whose reply the running execution
// answers. A pending ask or the same execution owns the pause instead.
func (p *PendingQuestions) AwaitingOriginFor(running bool, executionTurnID string) string {
	if running && p.awaitingAnswer && len(p.pending) == 0 && p.awaitingAnswerTurnID != "" && p.awaitingAnswerTurnID != executionTurnID {
		return p.awaitingAnswerTurnID
	}
	return ""
}

// AwaitingAnswerState samples the pause and its turn identity together.
func (p *PendingQuestions) AwaitingAnswerState() (bool, string) {
	if !p.awaitingAnswer {
		return false, ""
	}
	return true, p.awaitingAnswerTurnID
}

// SetAwaitingAnswer sets or clears the awaiting-answer pause. Clearing ignores
// turnID so the pause and its identity never diverge.
func (p *PendingQuestions) SetAwaitingAnswer(awaiting bool, turnID string) {
	if !awaiting {
		p.clearAwaitingAnswer()
		return
	}
	p.awaitingAnswer = true
	p.awaitingAnswerTurnID = turnID
}

// clearAwaitingAnswer drops the awaiting-answer pause.
func (p *PendingQuestions) clearAwaitingAnswer() {
	p.awaitingAnswer = false
	p.awaitingAnswerTurnID = ""
}

// ClearAwaitingAnswerIfNoQuestions clears the answer pause when no ask_user
// question is pending, reporting whether it cleared the pause.
func (p *PendingQuestions) ClearAwaitingAnswerIfNoQuestions() bool {
	if len(p.pending) > 0 || !p.awaitingAnswer {
		return false
	}
	p.clearAwaitingAnswer()
	return true
}

// HasPendingAskOrAnswer reports whether an unresolved ask_user question or an
// awaited communicate answer is active.
func (p *PendingQuestions) HasPendingAskOrAnswer() bool {
	return len(p.pending) > 0 || p.awaitingAnswer
}

// HasPendingAnswerPrompt reports whether a pending question or awaited reply
// is still waiting for the human's answer.
func (p *PendingQuestions) HasPendingAnswerPrompt() bool {
	return len(p.pending) > 0 || p.awaitingAnswer || p.awaitingAnswerTurnID != ""
}

// BlocksIdle reports whether a pending question or awaited answer blocks
// RequireIdle admission.
func (p *PendingQuestions) BlocksIdle() bool {
	return len(p.pending) > 0 || p.awaitingAnswer || strings.TrimSpace(p.awaitingAnswerTurnID) != ""
}

// DrainGates reports which human-wait hold blocks the drain ladder:
// askAwaiting covers an unresolved ask_user question, including a restored
// unparseable ask round resting appwire.SessionStateAwaiting without awaitingAnswer;
// awaitingAnswer covers a send_and_await_answer pause.
func (p *PendingQuestions) DrainGates(sessionAwaiting bool) (askAwaiting, awaitingAnswer bool) {
	awaitingAnswer = p.awaitingAnswer
	askAwaiting = (sessionAwaiting && !awaitingAnswer) || len(p.pending) > 0
	return askAwaiting, awaitingAnswer
}

func AppendAnswerTurnIDs(ids []string, more ...string) []string {
	for _, id := range more {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}
