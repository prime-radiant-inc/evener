// Package turn drives the rounds of one admitted native input. It owns round
// progression, timing, response classification and retry budgets. The agent
// Session samples the clock and orders model calls, hooks and dispatch.
package turn

import (
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/llm"
)

// Degenerate response retry budgets within a single input turn.
const (
	MaxEmptyRetries           = 3
	maxTotalEmptyResponses    = 8 // prevent repeated burst-and-recover spirals
	MaxBareTextRetries        = 3
	maxTotalBareTextResponses = 8 // prevent repeated burst-and-recover spirals
	// MaxServerContinuations bounds one input turn's run of consecutive
	// pause_turn responses. A pause is a legitimate protocol continuation, so
	// it still refunds its tool round, but a provider that returns them
	// forever must not keep a single turn alive indefinitely: the chain is a
	// distinct budget from the tool-round cap.
	MaxServerContinuations = 8
)

// retryTracker counts the degenerate (empty / bare-text) model responses seen
// so far in one input turn. consecutiveEmpty and consecutiveBareText reset once
// the model produces tool calls; totalEmpty and totalBareText bound
// burst-and-recover spirals across the whole turn.
type retryTracker struct {
	consecutiveEmpty    int
	totalEmpty          int
	consecutiveBareText int
	totalBareText       int
}

// Rounds owns execution for one admitted native input. Loop history, progress
// and the last reply text survive retries and round budget cuts.
type Rounds struct {
	// limit is the configured per-input cap verbatim, for the turn-limit notice.
	limit int
	// roundCap is the number of rounds this input may still run; negative
	// means unbounded.
	roundCap      int
	goalControls  bool
	round         int
	continuations int
	retries       retryTracker

	Loops               ToolLoops
	Progressed          bool
	LastText            string
	CommunicatePreviews map[string]struct{}

	roundStart time.Time
	askBefore  int
	Timings    events.RoundTimings
}

// NewRounds prepares the accounting for one input turn. A continuation turn
// clamps an unbounded (configured < 0) or at-least-goal-limit cap down to the
// goal limit, bounding per-goal-turn spend; any other kind uses the configured
// cap verbatim. Rounds the caller already spent, such as inline execution, come
// off a bounded cap and never off an unbounded one.
func NewRounds(continuation bool, configuredCap, spent int) Rounds {
	roundCap, goalControls := configuredCap, false
	if continuation && (configuredCap < 0 || configuredCap >= goal.GoalTurnMaxRounds) {
		roundCap, goalControls = goal.GoalTurnMaxRounds, true
	}
	if roundCap >= 0 {
		roundCap = max(roundCap-spent, 0)
	}
	return Rounds{
		limit:               configuredCap,
		roundCap:            roundCap,
		goalControls:        goalControls,
		CommunicatePreviews: make(map[string]struct{}),
	}
}

// Start captures fresh baselines even when retrying the same round index.
func (r *Rounds) Start(now time.Time, pendingAsks int) {
	r.roundStart = now
	r.askBefore = pendingAsks
	r.Timings = events.RoundTimings{Round: r.round}
}

func (r *Rounds) Asked(pendingAsks int) bool {
	return pendingAsks > r.askBefore
}

// TrackPreviews retains every preview that may need a reset on retry or exit.
func (r *Rounds) TrackPreviews(callIDs []string) {
	for _, callID := range callIDs {
		r.CommunicatePreviews[callID] = struct{}{}
	}
}

// ReplyClass classifies a settled reply for the round's next decision: the
// content history and retry class, the filtered tool calls, whether the
// provider paused for continuation, whether the reply is tool-free stop prose
// that the Session may deliver as a bare reply, whether Google supplied a
// non-authorizing finish that suppresses client tool calls, and whether that
// finish settles the interaction.
type ReplyClass struct {
	Content              ContentClass
	Calls                []llm.ToolCallData
	PauseTurn            bool
	ToolFreeStop         bool
	NonAuthorizingStatus bool
	TerminalSettlement   bool
}

// ReadReply keeps the last text for budget exhaustion and classifies the
// reply for protocol. Non-authorizing Google finishes strip client tool calls
// from the reply; tool calls belong to the filtered reply alone. A pause_turn
// or a non-authorizing Google terminal settlement keeps partial provider
// state, such as a server-side web search, in history even when it has no
// text or client tool calls.
func (r *Rounds) ReadReply(reply *llm.Response, protocol string) ReplyClass {
	nonAuthorizingStatus, terminalSettlement := classifyGoogleFinish(protocol, reply.Finish)
	if nonAuthorizingStatus {
		reply.Message = stripToolCallsFromMessage(reply.Message)
	}
	r.LastText = reply.Text()
	calls := reply.ToolCalls()
	content := ClassifyContent(r.LastText, len(calls), reply.Message.Content)
	pauseTurn := reply.Finish.Reason == llm.FinishReasonPauseTurn
	if (pauseTurn || terminalSettlement) && len(reply.Message.Content) > 0 {
		content.SkipHistory = false
	}
	return ReplyClass{
		Content:              content,
		Calls:                calls,
		PauseTurn:            pauseTurn,
		ToolFreeStop:         len(calls) == 0 && reply.Finish.Reason == llm.FinishReasonStop && !content.NoContent,
		NonAuthorizingStatus: nonAuthorizingStatus,
		TerminalSettlement:   terminalSettlement,
	}
}

func (r *Rounds) RecordToolExecution(elapsed time.Duration, progressed bool) {
	r.Timings.ToolExec = elapsed
	r.Progressed = r.Progressed || progressed
}

func (r *Rounds) FinishTimings(now time.Time, includeToolPhases bool) events.RoundTimings {
	t := &r.Timings
	t.TotalRound = now.Sub(r.roundStart)
	t.LoopOverhead = t.TotalRound - t.SystemPrompt - t.ContextMgmt - t.HistoryExpand - t.ToolDefs - t.RequestBuild - t.LLMCall
	if includeToolPhases {
		t.LoopOverhead -= t.ToolExec + t.Persistence + t.AfterAction
	}
	return *t
}

type roundAction uint8

const (
	endTurn roundAction = iota
	nextRound
	retrySameRound
)

// RoundResult tells the driver how the live round settled. Only a terminal
// result carries the text and error returned to the caller.
type RoundResult struct {
	action roundAction
	text   string
	err    error
}

func End(text string, err error) RoundResult {
	return RoundResult{action: endTurn, text: text, err: err}
}

func NextRound() RoundResult { return RoundResult{action: nextRound} }

func RetrySameRound() RoundResult { return RoundResult{action: retrySameRound} }

// Run invokes one live round at a time. Only a budget cut needs the caller
// to sample the live goal and finalize the input through Finish.
func (r *Rounds) Run(one func() RoundResult) (text string, atLimit bool, err error) {
	for r.roundCap < 0 || r.round < r.roundCap {
		result := one()
		switch result.action {
		case endTurn:
			return result.text, false, result.err
		case nextRound:
			r.round++
		case retrySameRound:
			continue
		}
	}
	return "", true, nil
}

// Index is the number of the round in progress, counting from zero.
func (r *Rounds) Index() int {
	return r.round
}

// Outcome is how a turn ends once its rounds run out. Limit is the configured
// cap the caller reports. GoalBoundary means a live goal resumes silently.
// Exhausted means the input's own cap ran out, as opposed to a
// goal-controlled scheduling cut, so the caller reports the typed exhaustion.
type Outcome struct {
	Limit        int
	GoalBoundary bool
	Exhausted    bool
}

// Finish decides the outcome of a turn that used its rounds. A clamped goal
// continuation never reports exhaustion; only a live goal resumes silently.
func (r Rounds) Finish(goalLive bool) Outcome {
	return Outcome{
		Limit:        r.limit,
		GoalBoundary: r.goalControls && goalLive,
		Exhausted:    !r.goalControls,
	}
}

// NotePause records a pause_turn response, which spends the continuation
// budget and not a tool round. It reports whether the turn may continue.
func (r *Rounds) NotePause() bool {
	r.continuations++
	return r.continuations < MaxServerContinuations
}

// ResetPauses ends the run of consecutive pauses: the response was not a
// pause_turn.
func (r *Rounds) ResetPauses() {
	r.continuations = 0
}

// NoteToolCalls records a round that produced tool calls, which ends the run
// of consecutive degenerate responses while leaving the whole-turn totals.
func (r *Rounds) NoteToolCalls() {
	r.retries.consecutiveEmpty = 0
	r.retries.consecutiveBareText = 0
}

// NoToolCallsTerminal names the terminal outcome when a no-tool-calls retry
// budget is exhausted (NoToolCallsNone when the round should retry instead).
type NoToolCallsTerminal int

const (
	NoToolCallsNone NoToolCallsTerminal = iota
	NoToolCallsEmptyExhausted
	NoToolCallsBareTextExhausted
)

// NoToolCallsDecision is the outcome of DecideNoToolCalls: retry with the
// warning and steering text, or end the turn with the terminal kind. The
// caller performs every side effect.
type NoToolCallsDecision struct {
	Retry        bool
	WarningMsg   string
	SteeringText string
	Terminal     NoToolCallsTerminal
}

// DecideNoToolCalls advances the retry budget for an empty response or for
// bare text that bypassed the result tool. The two use different steering.
func (r *Rounds) DecideNoToolCalls(noContent bool, resultToolName string) NoToolCallsDecision {
	t := &r.retries
	if noContent {
		t.consecutiveEmpty++
		t.totalEmpty++
		if t.consecutiveEmpty <= MaxEmptyRetries && t.totalEmpty <= maxTotalEmptyResponses {
			var steering string
			switch t.consecutiveEmpty {
			case 1:
				steering = "Your previous response was empty. Please continue working on the task."
			case 2:
				steering = "Your response was empty again. If you're stuck, write what you've tried so far " +
					"to notes.txt, then try a different approach. You have plenty of rounds left."
			default:
				steering = "You've produced multiple empty responses. You MUST either call a tool to continue " +
					"working, or call " + resultToolName + " with your best effort so far. Take a breath — you've " +
					"got this. Try a completely different approach."
			}
			return NoToolCallsDecision{
				Retry:        true,
				WarningMsg:   fmt.Sprintf("empty response from model (retry %d/%d)", t.consecutiveEmpty, MaxEmptyRetries),
				SteeringText: sysmsg.ReminderBlock(steering),
			}
		}
		return NoToolCallsDecision{Terminal: NoToolCallsEmptyExhausted}
	}

	t.consecutiveEmpty = 0
	t.consecutiveBareText++
	t.totalBareText++
	if t.consecutiveBareText <= MaxBareTextRetries && t.totalBareText <= maxTotalBareTextResponses {
		steering := "You responded with bare text instead of a tool call. " +
			"All user-facing messages MUST use " + resultToolName + ". " +
			"If that bare text was meant for the user or caller, call " + resultToolName + " now with that text in content (and output when required by your schema). " +
			"If you are waiting on running work or a notification/watch frame needs nothing from you, call " + resultToolName + ` with next="log_quietly_and_end_turn" and a brief wait note in content. ` +
			"Otherwise call your next tool and keep working."
		return NoToolCallsDecision{
			Retry:        true,
			WarningMsg:   fmt.Sprintf("bare text response without tool call (retry %d/%d)", t.consecutiveBareText, MaxBareTextRetries),
			SteeringText: sysmsg.ReminderBlock(steering),
		}
	}
	return NoToolCallsDecision{Terminal: NoToolCallsBareTextExhausted}
}

// ContentClass classifies a model round's assistant content. NoContent marks
// a round with no text and no tool calls (a model glitch that triggers the
// empty-retry path). SkipHistory excludes only empty rounds without a phase:
// the model needs its own phase annotation even when it produced no text.
type ContentClass struct {
	NoContent   bool
	SkipHistory bool
}

// ClassifyContent derives the round-content classification from the assistant
// text, the tool-call count, and the response content parts.
func ClassifyContent(txt string, callCount int, content []llm.ContentPart) ContentClass {
	noContent := strings.TrimSpace(txt) == "" && callCount == 0
	hasPhase := false
	for _, p := range content {
		if p.Phase != "" {
			hasPhase = true
			break
		}
	}
	return ContentClass{
		NoContent:   noContent,
		SkipHistory: noContent && !hasPhase,
	}
}

// NoToolCallsRoute selects how the round handles a response that produced no
// tool calls.
type NoToolCallsRoute int

const (
	// FinishIdle ends a notification turn without resurrecting a completed run.
	FinishIdle NoToolCallsRoute = iota
	// RunNoToolCalls routes through the empty/bare-text retry budget.
	RunNoToolCalls
)

// RouteNoToolCalls keeps notification silence after a terminal communicate
// from resurrecting a completed run.
func RouteNoToolCalls(notification, afterTerminalCommunicate bool) NoToolCallsRoute {
	if notification && afterTerminalCommunicate {
		return FinishIdle
	}
	return RunNoToolCalls
}
