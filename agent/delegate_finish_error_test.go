package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A failed run's error text is bounded without splitting a character: a
// byte cut at the limit could leave half a rune, which the journal and the
// wire would then carry as invalid UTF-8.
func TestBoundedFinishTextKeepsWholeRunes(t *testing.T) {
	t.Parallel()
	// "€" is three bytes, so the limit lands mid-rune and the cut must walk back.
	long := strings.Repeat("€", delegateFinishReasonLimit)
	got := boundedFinishText("  " + long + "  ")
	if !utf8.ValidString(got) || len(got) > delegateFinishReasonLimit || got == "" {
		t.Fatalf("bounded text: %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
	if boundedFinishText("  provider returned 500 \n") != "provider returned 500" {
		t.Fatalf("short text should come back trimmed")
	}
}

// The run error's first line is the failed outcome's error, and the packet
// metadata carries it, so crash replay (delegatePreparedFinish) restores it.
func TestFailedRunCarriesItsErrorThroughReplay(t *testing.T) {
	t.Parallel()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")})
	if finish.outcome != delegatestore.OutcomeFailed || finish.errorText != "provider returned 500" {
		t.Fatalf("finish outcome=%q error=%q", finish.outcome, finish.errorText)
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(finish.packet.Metadata, &metadata); err != nil || metadata.Error != "provider returned 500" {
		t.Fatalf("metadata error=%q (%v)", metadata.Error, err)
	}
	if replayed := delegatePreparedFinish(*finish.packet); replayed.errorText != "provider returned 500" {
		t.Fatalf("replayed error=%q", replayed.errorText)
	}
	// A leading newline is not an empty first line.
	if leading := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("\n  provider returned 500\nmore")}); leading.errorText != "provider returned 500" {
		t.Fatalf("leading-newline error=%q", leading.errorText)
	}
	reported := delegateFinishFromRun(delegateTerminalRunInputs{result: "done", communicated: true})
	if reported.errorText != "" {
		t.Fatalf("a reported run has no error, got %q", reported.errorText)
	}
}

// The controller stamps a failed finish's error on the RunFinished event it
// appends, as it stamps an exhausted one's budget.
func TestFinishEventsCarryAFailedRunsError(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	finish := delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "failed", errorText: "provider returned 500"}
	events := delegateFinishMetadataEvents(
		[]delegatestore.Event{delegateRunFinishedEvent(lease, finish.outcome, delegatestore.DispositionTerminalError, finish.reason, time.Time{}, "", nil)},
		lease, finish, finish.outcome, finish.reason,
	)
	if got := events[0].RunFinished.Outcome.Error; got != "provider returned 500" {
		t.Fatalf("finish event error=%q", got)
	}
	stopped := delegateFinishMetadataEvents(
		[]delegatestore.Event{delegateRunFinishedEvent(lease, delegatestore.OutcomeCancelled, delegatestore.DispositionTerminalError, "cancelled", time.Time{}, "", nil)},
		lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, errorText: "context canceled"}, delegatestore.OutcomeCancelled, "cancelled",
	)
	if got := stopped[0].RunFinished.Outcome.Error; got != "" {
		t.Fatalf("a cancelled finish carries no error, got %q", got)
	}
}

// A failed run's reason is a code that says which failure it was (#3327): a
// run that errored is run_error, and one that ended without reporting,
// with no error, is ended_without_report. Neither says the bare "failed",
// which the outcome already says.
func TestFailedRunReasonNamesTheFailure(t *testing.T) {
	t.Parallel()
	errored := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500")})
	if errored.outcome != delegatestore.OutcomeFailed || errored.reason != "run_error" {
		t.Fatalf("errored run outcome=%q reason=%q, want failed/run_error", errored.outcome, errored.reason)
	}
	silent := delegateFinishFromRun(delegateTerminalRunInputs{result: "I looked around."})
	if silent.outcome != delegatestore.OutcomeFailed || silent.reason != "ended_without_report" || silent.errorText != "" {
		t.Fatalf("silent run outcome=%q reason=%q error=%q, want failed/ended_without_report and no error", silent.outcome, silent.reason, silent.errorText)
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(errored.packet.Metadata, &metadata); err != nil || metadata.Reason != "run_error" {
		t.Fatalf("metadata reason=%q (%v), want run_error", metadata.Reason, err)
	}
	if silentMap := decodeDelegatePacketMetadata(t, *silent.packet); silentMap["silent_failure"] != nil {
		t.Fatalf("silent finish without run evidence gained silent_failure metadata: %v", silentMap)
	}
}

// A delegate that stops a second time without calling communicate after its
// one runtime reminder settles failed/ended_without_report with an empty
// error. Its terminal record must carry the final provider attempt's evidence
// and the reminder delivery so the stop is diagnosable without API logging.
func TestDelegateSilentSecondStopRecordsProviderEvidence(t *testing.T) {
	t.Parallel()
	toolRound := func(t *testing.T, sess *Session, callID string, inputTokens int) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			sub := sess.getSub(req.SessionID)
			if sub == nil || sub.sess == nil {
				t.Errorf("request for unknown child session %q", req.SessionID)
				return agenttest.EmptyResponse()
			}
			// A non-terminal watch tick with no live timer ends the input turn
			// after its tool result, and the notification turn it wakes stands
			// down without a model call.
			sub.sess.enqueueJobNotification(delivery.JobNotification{
				Kind:    delivery.JobNotificationKindWatch,
				JobID:   "silent-watch",
				WatchID: "stale-timer",
				Status:  delivery.JobNotificationEventWatch,
			})
			resp := agenttest.ToolCallResponse(llm.ToolCallData{
				ID: callID, Name: "job_list", Arguments: json.RawMessage(`{}`), Type: "function",
			})
			resp.Finish = llm.FinishReason{Reason: llm.FinishReasonToolCalls}
			resp.Usage = llm.Usage{InputTokens: inputTokens, OutputTokens: 7, TotalTokens: inputTokens + 7}
			return resp
		}
	}

	t.Run("silent second stop", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(sess *Session) []func(llm.Request) llm.Response {
			return []func(llm.Request) llm.Response{
				toolRound(t, sess, "list-1", 11),
				toolRound(t, sess, "list-2", 23),
			}
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 2 {
			t.Fatalf("provider requests = %d, want one per stop without extra model calls", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 1 {
			t.Fatalf("delegate reminder turns = %d, want exactly one", nudges)
		}
		aggregate := foldedDelegateAggregate(t, sess, result.DelegateID)
		evidence := silentFailureEvidenceFor(t, aggregate)
		if evidence.usage["input_tokens"] != float64(23) || evidence.usage["output_tokens"] != float64(7) || evidence.usage["total_tokens"] != float64(30) {
			t.Fatalf("last_model_attempt attempt_usage = %v, want the final response's 23/7/30, not cumulative usage", evidence.usage)
		}
		cumulative, ok := evidence.metadata["cumulative_usage"].(map[string]any)
		if !ok || cumulative["input_tokens"] == evidence.usage["input_tokens"] {
			t.Fatalf("cumulative_usage = %v, want a run total distinct from the final attempt's usage", cumulative)
		}
		if evidence.silent["reminder_delivered"] != true {
			t.Fatalf("silent_failure reminder_delivered = %v, want true", evidence.silent["reminder_delivered"])
		}
		prior, ok := evidence.silent["prior_turn_hit_empty_retry_limit"]
		if !ok || prior != false {
			t.Fatalf("silent_failure prior_turn_hit_empty_retry_limit = %v (present=%t), want false", prior, ok)
		}
	})

	t.Run("prior empty exhaustion stays distinct and next generation has fresh evidence", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(sess *Session) []func(llm.Request) llm.Response {
			steps := make([]func(llm.Request) llm.Response, 0, 7)
			for range 4 {
				steps = append(steps, func(llm.Request) llm.Response { return agenttest.EmptyResponse() })
			}
			return append(steps,
				toolRound(t, sess, "list-after-empty", 29),
				toolRound(t, sess, "second-gen-1", 31),
				toolRound(t, sess, "second-gen-2", 37),
			)
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 5 {
			t.Fatalf("first generation provider requests = %d, want four empty attempts and one recovery tool round", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 1 {
			t.Fatalf("first generation delegate reminder turns = %d, want exactly one", nudges)
		}
		first := foldedDelegateAggregate(t, sess, result.DelegateID)
		firstEvidence := silentFailureEvidenceFor(t, first)
		if got := firstEvidence.usage["input_tokens"]; got != float64(29) {
			t.Fatalf("first last_model_attempt input tokens = %v, want 29 from the final recovery response", got)
		}
		if firstEvidence.silent["prior_turn_hit_empty_retry_limit"] != true {
			t.Fatalf("first prior_turn_hit_empty_retry_limit = %v, want true for the masked pre-reminder retry limit", firstEvidence.silent["prior_turn_hit_empty_retry_limit"])
		}
		if firstEvidence.silent["reminder_delivered"] != true {
			t.Fatalf("first reminder_delivered = %v, want true", firstEvidence.silent["reminder_delivered"])
		}

		outcome := (delegateRuntime{owner: sess}).send(context.Background(), result.DelegateID, "inspect again", 60_000)
		if outcome.result.Err != nil {
			t.Fatalf("second generation send: %v", outcome.result.Err)
		}
		abortUnpersistedDelegateOutcome(t, outcome)
		if got := len(adapter.Requests()); got != 7 {
			t.Fatalf("provider requests after second generation = %d, want the first generation's 5 plus two tool rounds", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 2 {
			t.Fatalf("delegate reminder turns after second generation = %d, want one per silent generation", nudges)
		}
		second := foldedDelegateAggregate(t, sess, result.DelegateID)
		secondEvidence := silentFailureEvidenceFor(t, second)
		if secondEvidence.usage["input_tokens"] != float64(37) || secondEvidence.usage["output_tokens"] != float64(7) || secondEvidence.usage["total_tokens"] != float64(44) {
			t.Fatalf("second last_model_attempt attempt_usage = %v, want only the second generation's final 37/7/44", secondEvidence.usage)
		}
		if secondEvidence.silent["prior_turn_hit_empty_retry_limit"] != false {
			t.Fatalf("second prior_turn_hit_empty_retry_limit = %v, want false without stale first-generation evidence", secondEvidence.silent["prior_turn_hit_empty_retry_limit"])
		}
		if secondEvidence.silent["reminder_delivered"] != true {
			t.Fatalf("second reminder_delivered = %v, want true", secondEvidence.silent["reminder_delivered"])
		}
	})

	t.Run("successful report carries no silent-failure evidence", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(*Session) []func(llm.Request) llm.Response {
			return []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return agenttest.FinalResponse("reported") },
			}
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 1 {
			t.Fatalf("provider requests = %d, want 1", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 0 {
			t.Fatalf("delegate reminder turns = %d, want 0", nudges)
		}
		aggregate := delegateAggregateSnapshot(t, sess.delegateController, result.DelegateID)
		if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted {
			t.Fatalf("reported outcome = %#v, want completed", aggregate.LatestOutcome)
		}
		if aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
			t.Fatalf("reported packet = %#v, want reported", aggregate.LatestPacket)
		}
		if metadata := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket); metadata["silent_failure"] != nil {
			t.Fatalf("successful report gained silent_failure metadata: %v", metadata)
		}
	})

	t.Run("empty exhaustion still ends run_error", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(*Session) []func(llm.Request) llm.Response {
			steps := make([]func(llm.Request) llm.Response, 0, 8)
			for range 8 {
				steps = append(steps, func(llm.Request) llm.Response { return agenttest.EmptyResponse() })
			}
			return steps
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 8 {
			t.Fatalf("provider requests = %d, want two exhausted empty-response turns", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 1 {
			t.Fatalf("delegate reminder turns = %d, want exactly one", nudges)
		}
		aggregate := delegateAggregateSnapshot(t, sess.delegateController, result.DelegateID)
		if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed ||
			aggregate.LatestOutcome.Reason != "run_error" || aggregate.LatestOutcome.Error == "" {
			t.Fatalf("empty exhaustion outcome = %#v, want failed/run_error with its error preserved", aggregate.LatestOutcome)
		}
		if aggregate.LatestPacket == nil {
			t.Fatal("empty exhaustion terminal packet missing")
		}
		if metadata := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket); metadata["silent_failure"] != nil {
			t.Fatalf("empty exhaustion gained silent_failure metadata: %v", metadata)
		}
	})
}

func newScriptedDelegateSession(t *testing.T, steps func(*Session) []func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai")
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.3-codex")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainEvents(sess)
	t.Cleanup(sess.Close)
	adapter.setSteps(steps(sess))
	return sess, adapter
}

func delegateNudgeTurns(t *testing.T, sess *Session, childSessionID string) int {
	t.Helper()
	sub := sess.getSub(childSessionID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("child session %q unavailable", childSessionID)
	}
	sub.sess.mu.Lock()
	nudges := 0
	for _, turn := range sub.sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindDelegateNudge {
			nudges++
		}
	}
	sub.sess.mu.Unlock()
	return nudges
}

func foldedDelegateAggregate(t *testing.T, sess *Session, delegateID string) delegatestore.Aggregate {
	t.Helper()
	events, err := delegatestore.ReadEvents(schema.SessionDelegateJournalPath(sess.stateDir, sess.ID()))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	aggregate, ok := folded[delegateID]
	if !ok || aggregate == nil {
		t.Fatalf("delegate %q missing from folded journal", delegateID)
	}
	return *aggregate
}

type silentFailureEvidence struct {
	metadata map[string]any
	silent   map[string]any
	usage    map[string]any
}

func silentFailureEvidenceFor(t *testing.T, aggregate delegatestore.Aggregate) silentFailureEvidence {
	t.Helper()
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed ||
		aggregate.LatestOutcome.Reason != "ended_without_report" || aggregate.LatestOutcome.Error != "" {
		t.Fatalf("silent outcome = %#v, want failed/ended_without_report with empty error", aggregate.LatestOutcome)
	}
	if aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("silent packet = %#v, want terminal error", aggregate.LatestPacket)
	}
	metadata := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket)
	silent, ok := metadata["silent_failure"].(map[string]any)
	if !ok {
		t.Fatalf("terminal metadata missing silent_failure evidence: %v", metadata)
	}
	attempt, ok := silent["last_model_attempt"].(map[string]any)
	if !ok {
		t.Fatalf("silent_failure missing last_model_attempt: %v", silent)
	}
	if attempt["finish_reason"] != llm.FinishReasonToolCalls || attempt["empty_content"] != false {
		t.Fatalf("last_model_attempt = %v, want non-empty tool_calls attempt", attempt)
	}
	usage, ok := attempt["attempt_usage"].(map[string]any)
	if !ok {
		t.Fatalf("last_model_attempt missing attempt_usage: %v", attempt)
	}
	return silentFailureEvidence{metadata: metadata, silent: silent, usage: usage}
}

// TestCovToolBatchPanicError_Error covers toolBatchPanicError with an error value.
func TestCovToolBatchPanicError_Error(t *testing.T) {
	t.Parallel()
	err := context.DeadlineExceeded
	got := toolBatchPanicError(err)
	if !errors.Is(got, err) {
		t.Fatalf("expected same error, got %v", got)
	}
}

// TestCovToolBatchPanicError_NonError covers toolBatchPanicError with a non-error
// value — it should re-panic.
func TestCovToolBatchPanicError_NonError(t *testing.T) {
	t.Parallel()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic for non-error value")
		}
		if s, ok := r.(string); !ok || s != "boom" {
			t.Fatalf("expected 'boom' panic, got %v", r)
		}
	}()
	toolBatchPanicError("boom")
}

// TestCovDelegateFinish_NilSession covers buildDelegateFinish with nil session.
func TestCovDelegateFinish_NilSession(t *testing.T) {
	t.Parallel()
	finish := buildDelegateFinish(nil, "result", nil)
	if finish.outcome != delegatestore.OutcomeFailed || finish.disposition != delegatestore.DispositionTerminalError || finish.reason != "ended_without_report" {
		t.Fatalf("unreported finish = outcome:%q disposition:%q reason:%q", finish.outcome, finish.disposition, finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("unreported packet = %+v, want terminal error", finish.packet)
	}
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil || message != "result" {
		t.Fatalf("unreported packet message = %q, err=%v, want result", message, err)
	}

	const report = "accepted human report"
	const reply = "generic reported result"
	sess := &Session{}
	if !sess.acceptCommunicateTerminal(context.Background(), report, reply, "", nil) {
		t.Fatal("terminal report was not accepted")
	}
	reported := buildDelegateFinish(sess, reply, nil)
	if reported.outcome != delegatestore.OutcomeCompleted || reported.disposition != delegatestore.DispositionReported || reported.reason != "" {
		t.Fatalf("reported finish = outcome:%q disposition:%q reason:%q", reported.outcome, reported.disposition, reported.reason)
	}
	if reported.packet == nil || reported.packet.Kind != delegatestore.PacketReported {
		t.Fatalf("reported packet = %+v, want reported", reported.packet)
	}
	if err := json.Unmarshal(reported.packet.Message, &message); err != nil || message != report {
		t.Fatalf("reported packet message = %q, err=%v, want %q", message, err, report)
	}
}

// TestCovDelegateFinish_WithError covers buildDelegateFinish with error
func TestCovDelegateFinish_WithError(t *testing.T) {
	t.Parallel()
	finish := buildDelegateFinish(&Session{comm: communicateResult{phase: commBoundarySettled}}, "", context.DeadlineExceeded)
	if finish.outcome != delegatestore.OutcomeFailed || finish.disposition != delegatestore.DispositionTerminalError || finish.reason != "run_error" {
		t.Fatalf("error finish = outcome:%q disposition:%q reason:%q", finish.outcome, finish.disposition, finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("error packet = %+v, want terminal error", finish.packet)
	}
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil || message != context.DeadlineExceeded.Error() {
		t.Fatalf("error packet message = %q, err=%v, want %q", message, err, context.DeadlineExceeded)
	}
}
