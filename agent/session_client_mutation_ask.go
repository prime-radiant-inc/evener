package agent

import (
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// clientMutationAskCapture is immutable acceptance evidence. Replacement
// records retain every source capture rather than sampling the later live set.
type clientMutationAskCapture struct {
	BootGeneration string               `json:"boot_generation"`
	Revision       uint64               `json:"revision"`
	Resolution     schema.AskResolution `json:"resolution"`
}

// composedAnswer reports whether a question form composed text.
func composedAnswer(text string) bool {
	firstLine, _, _ := strings.Cut(text, "\n")
	return firstLine == sysmsg.AnswersMarker
}

// questionReply is what a conversation says of its newest question and of the
// reply to it.
type questionReply struct {
	// asked names the calls that put the question. It is empty when they carry
	// no recorded identity.
	asked []appwire.PendingAskCall
	given bool
	// unread is the turn of the reply until the model has said something after
	// it, and ended whether that turn is over all the same.
	unread string
	ended  bool
}

// unanswered is the state of a question that calls of one turn have just put.
func unanswered(turnID string, callIDs ...string) questionReply {
	var r questionReply
	for _, callID := range callIDs {
		if turnID != "" && callID != "" {
			r.asked = append(r.asked, appwire.PendingAskCall{TurnID: turnID, CallID: callID})
		}
	}
	return r
}

// answeredBy reports whether a reply given for resolution answers the newest
// question. A reply that does not say what it was given for answers it.
func (r questionReply) answeredBy(resolution *schema.AskResolution) bool {
	return resolution == nil || len(r.asked) == 0 ||
		slices.ContainsFunc(resolution.Calls, func(call appwire.PendingAskCall) bool { return slices.Contains(r.asked, call) })
}

// after follows the conversation by one entry. A Stop and any other message
// close a question as well, and are no reply to it.
func (r questionReply) after(turn schema.Turn) questionReply {
	switch turn.Kind {
	case schema.TurnToolResults:
		var asked []string
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.Name == askUserToolName && !part.ToolResult.IsError {
				asked = append(asked, part.ToolResult.ToolCallID)
			}
		}
		if len(asked) != 0 {
			return unanswered(turn.TurnID, asked...)
		}
	case schema.TurnAssistant:
		r.unread, r.ended = "", false
	case schema.TurnCompletion:
		r.ended = r.ended || r.unread != "" && turn.TurnID == r.unread
	default:
		if turnResolvesAskBoundary(turn, nil) && (turn.AskResolution != nil || slices.ContainsFunc(turn.Message.Content, func(part llm.ContentPart) bool {
			return part.Kind == llm.ContentText && composedAnswer(part.Text)
		})) && r.answeredBy(turn.AskResolution) {
			return questionReply{asked: r.asked, given: true, unread: turn.TurnID}
		}
	}
	return r
}

// QuestionReplied reports whether the newest question has had the one reply it
// takes and none is open. A reply that the model never got to, because a failure,
// a Stop or a crash ended its turn, can be given again, unless recovery runs that
// turn once more.
func (s *Session) QuestionReplied() bool {
	s.mu.Lock()
	reply := s.conversation.reply
	open := len(s.askPending) > 0 || s.awaitingAnswer || s.awaitingAnswerTurnID != ""
	s.mu.Unlock()
	return reply.given && !open && (!reply.ended || s.turnsPendingWork()[reply.unread])
}

func captureAskFence(question *appwire.PendingQuestion, state *appwire.PendingAskState, expected *uint64, generation string) (clientMutationAskCapture, error) {
	if err := appwire.ValidateAskFence(expected, generation); err != nil {
		return clientMutationAskCapture{}, err
	}
	if expected == nil {
		return clientMutationAskCapture{}, nil
	}
	if question == nil || state == nil || state.BootGeneration != generation || state.Revision != *expected || (len(state.Calls) == 0 && state.CalllessCount == 0) {
		return clientMutationAskCapture{}, appwire.WireError{Code: appwire.CodeConflict, Message: "pending question set changed", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorAskFenceMismatch}}
	}
	return captureAsks(state), nil
}

func captureAsks(state *appwire.PendingAskState) clientMutationAskCapture {
	return clientMutationAskCapture{BootGeneration: state.BootGeneration, Revision: state.Revision, Resolution: schema.AskResolution{Calls: slices.Clone(state.Calls), LegacyCount: state.CalllessCount}}
}

// captureComposedAnswer names the questions a composed answer is given for: the
// open ones or, once something has closed them, the newest one. The answer
// closes no question that is asked before it runs.
func (s *Session) captureComposedAnswer(newest questionReply) clientMutationAskCapture {
	question, state := s.PendingAskSnapshot()
	capture := captureAsks(state)
	if question == nil {
		capture.Resolution.Calls = slices.Clone(newest.asked)
	}
	return capture
}

func cloneAskCaptures(src []clientMutationAskCapture) []clientMutationAskCapture {
	out := slices.Clone(src)
	for i := range out {
		out[i].Resolution.Calls = slices.Clone(out[i].Resolution.Calls)
	}
	return out
}

// askResolution returns nil for an unfenced record. Named calls are a union,
// while unnamed restored populations are nested, so their count takes MAX.
func (p clientMutationPreconditions) askResolution() *schema.AskResolution {
	if len(p.AskCaptures) == 0 {
		return nil
	}
	out := &schema.AskResolution{Calls: []appwire.PendingAskCall{}}
	seen := make(map[appwire.PendingAskCall]bool)
	for _, capture := range p.AskCaptures {
		out.LegacyCount = max(out.LegacyCount, capture.Resolution.LegacyCount)
		for _, call := range capture.Resolution.Calls {
			if !seen[call] {
				seen[call] = true
				out.Calls = append(out.Calls, call)
			}
		}
	}
	return out
}

func (s *Session) clientMutationAskResolution(id string) *schema.AskResolution {
	if id == "" || s.clientMutations == nil {
		return nil
	}
	store := s.clientMutations
	store.stateMu.RLock()
	preconditions := cloneClientMutationPreconditions(store.state.Journal[id].Preconditions)
	store.stateMu.RUnlock()
	return preconditions.askResolution()
}

func askResolutionTurnIDs(resolution *schema.AskResolution, exclude string) []string {
	var ids []string
	for _, call := range resolution.Calls {
		if call.TurnID != exclude {
			ids = appendAnswerTurnIDs(ids, call.TurnID)
		}
	}
	return ids
}

func (s *Session) setClientMutationAskEvidence(turn *schema.Turn, id, exclude string) {
	turn.AskResolution = s.clientMutationAskResolution(id)
	if turn.AskResolution != nil {
		ids := askResolutionTurnIDs(turn.AskResolution, exclude)
		if awaitID := s.awaitingAnswerTurnIDValue(); awaitID != "" && awaitID != exclude {
			ids = appendAnswerTurnIDs(ids, awaitID)
		}
		turn.AnswerToTurnIDs = ids
	} else {
		turn.AnswerToTurnIDs = s.pendingAnswerTurnIDs()
	}
}

// carryAskCaptures keeps unfenced dominance, including fresh text added by a
// drain. That text is a new unfenced user input, not a captured source entry.
func carryAskCaptures(snapshot *clientMutationSnapshot, record *clientMutationRecord, entries []clientMutationQueueEntry, extraInput bool) {
	record.Preconditions.AskCaptures = nil
	if extraInput || len(entries) == 0 {
		return
	}
	var captures []clientMutationAskCapture
	for _, entry := range entries {
		source := snapshot.Journal[entry.ClientMutationID].Preconditions.AskCaptures
		if len(source) == 0 {
			return
		}
		captures = append(captures, cloneAskCaptures(source)...)
	}
	record.Preconditions.AskCaptures = captures
}
