// Package turn owns the decisions of one native input turn that depend only on
// counts and response shape: the tool-round cap, the pause_turn continuation
// budget, the degenerate-response retry budgets, and round-content
// classification. The agent Session keeps every effect: model calls, hooks,
// private errors, timing, dispatch and the order they run in.
package turn

import (
	"fmt"
	"strings"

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

// Rounds owns the round accounting of one native input turn: the round index,
// the per-input cap, the pause_turn continuation budget and the degenerate
// response retry budgets. Counters stay private; callers act on the decisions.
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
}

// NewRounds prepares the accounting for one input turn. A continuation turn
// clamps an unbounded (configured < 0) or at-least-goal-limit cap down to the
// goal limit, bounding per-goal-turn spend; any other kind uses the configured
// cap verbatim. Rounds the caller already spent, such as inline execution, come
// off a bounded cap and never off an unbounded one.
func NewRounds(continuation bool, configuredCap, spent int) Rounds {
	goalControls := continuation && (configuredCap < 0 || configuredCap >= goal.GoalTurnMaxRounds)
	roundCap := Cap(configuredCap, continuation)
	if roundCap >= 0 {
		roundCap = max(roundCap-spent, 0)
	}
	return Rounds{
		limit:        configuredCap,
		roundCap:     roundCap,
		goalControls: goalControls,
	}
}

// Cap selects the per-input tool-round cap: the goal limit for a continuation
// turn that configured an unbounded or larger cap, and the configured cap for
// every other turn.
func Cap(configuredCap int, continuation bool) int {
	if continuation && (configuredCap < 0 || configuredCap >= goal.GoalTurnMaxRounds) {
		return goal.GoalTurnMaxRounds
	}
	return configuredCap
}

// More reports whether the turn runs another round.
func (r *Rounds) More() bool {
	return r.roundCap < 0 || r.round < r.roundCap
}

// Index is the number of the round in progress, counting from zero.
func (r *Rounds) Index() int {
	return r.round
}

// Advance moves to the next round. A provider-attempt retry and a completed
// round both advance; a same-round response retry leaves the index.
func (r *Rounds) Advance() {
	r.round++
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

// DecideNoToolCalls reacts to a model response that produced no tool calls,
// advancing the retry budgets and deciding whether the round retries or the
// turn ends.
func (r *Rounds) DecideNoToolCalls(noContent bool, resultToolName string) NoToolCallsDecision {
	dec := decideNoToolCalls(noContent, r.retries, resultToolName)
	r.retries = dec.tracker
	return dec
}

// NoToolCallsTerminal names the terminal outcome when a no-tool-calls retry
// budget is exhausted (NoToolCallsNone when the round should retry instead).
type NoToolCallsTerminal int

const (
	NoToolCallsNone NoToolCallsTerminal = iota
	NoToolCallsEmptyExhausted
	NoToolCallsBareTextExhausted
)

// NoToolCallsDecision is the outcome of decideNoToolCalls: retry with the
// warning and steering text, or end the turn with the terminal kind. The
// caller performs every side effect.
type NoToolCallsDecision struct {
	Retry        bool
	WarningMsg   string
	SteeringText string
	Terminal     NoToolCallsTerminal
	tracker      retryTracker
}

// decideNoToolCalls is the pure decision core. noContent distinguishes a truly
// empty response (a model glitch, retried with escalating "you went silent"
// steering) from bare text that bypassed the result tool (which violates the
// all-user-facing-messages-go-through-the-result-tool contract and is retried
// with "use the result tool" steering).
func decideNoToolCalls(noContent bool, t retryTracker, resultToolName string) NoToolCallsDecision {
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
				tracker:      t,
				Retry:        true,
				WarningMsg:   fmt.Sprintf("empty response from model (retry %d/%d)", t.consecutiveEmpty, MaxEmptyRetries),
				SteeringText: sysmsg.ReminderBlock(steering),
			}
		}
		return NoToolCallsDecision{tracker: t, Terminal: NoToolCallsEmptyExhausted}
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
			tracker:      t,
			Retry:        true,
			WarningMsg:   fmt.Sprintf("bare text response without tool call (retry %d/%d)", t.consecutiveBareText, MaxBareTextRetries),
			SteeringText: sysmsg.ReminderBlock(steering),
		}
	}
	return NoToolCallsDecision{tracker: t, Terminal: NoToolCallsBareTextExhausted}
}

// ContentClass classifies a model round's assistant content. NoContent marks
// a round with no text and no tool calls (a model glitch that triggers the
// empty-retry path). HasPhase marks any content part carrying OpenAI Responses
// phase metadata (e.g. "final_answer"), which must be preserved in history even
// when otherwise empty so the model sees its own phase annotation and can
// course-correct. SkipHistory is a no-content round with no phase metadata:
// truly nothing to append.
type ContentClass struct {
	NoContent   bool
	HasPhase    bool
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
		HasPhase:    hasPhase,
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
