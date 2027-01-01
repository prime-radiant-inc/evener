package turn_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestMain(m *testing.M) {
	sessiontest.Main(m)
}

func newExecutionSession(t *testing.T) (*agent.Session, *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	profile := provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), agenttest.RegisterSessionNamer(client))
	s, err := agent.NewSession(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:         func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, adapter
}

func transcriptTurnsOf(t *testing.T, s *agent.Session) []schema.Turn {
	t.Helper()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var turns []schema.Turn
	for _, entry := range entries {
		turns = append(turns, entry.Turn)
	}
	return turns
}

func onlyEntry(t *testing.T, turns []schema.Turn, kind schema.TurnKind) schema.Turn {
	t.Helper()
	var matches []schema.Turn
	for _, turn := range turns {
		if turn.Kind == kind {
			matches = append(matches, turn)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("%d %s entries, want 1", len(matches), kind)
	}
	return matches[0]
}

// Callers run serially: the close pass budget is process-wide. Closing the
// stream can abandon producers, so draining it alone cannot prove a clean close.
func captureExecutionEvents(t *testing.T, s *agent.Session) func() []events.SessionEvent {
	t.Helper()
	var evs []events.SessionEvent
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		evs = append(evs, ev)
	}, func() { close(drained) })
	return func() []events.SessionEvent {
		t.Helper()
		budget := testwait.Budget(t)
		defer agent.SetLaneClosePassBudget(budget)()
		start := time.Now()
		s.Close()
		if elapsed := time.Since(start); elapsed >= budget {
			t.Fatalf("session close took %s, exhausted budget %s", elapsed, budget)
		}
		testwait.Receive(t, "the session's events to drain", drained)
		for _, ev := range evs {
			if data, ok := ev.Data.(events.WarningData); ok && data.Code == events.WarningCodeSessionCloseBudget {
				t.Fatalf("session close abandoned work: %+v", data)
			}
		}
		return evs
	}
}

// roundAndExecutionEvents renders the round and execution events of evs, in
// order, as "KIND id" lines (EXECUTION_ENDED adds its status).
func roundAndExecutionEvents(evs []events.SessionEvent) []string {
	var out []string
	for _, ev := range evs {
		switch data := ev.Data.(type) {
		case events.RoundStartedData:
			out = append(out, fmt.Sprintf("%s %s", ev.Kind, data.RoundID))
		case events.RoundEndedData:
			out = append(out, fmt.Sprintf("%s %s", ev.Kind, data.RoundID))
		case events.ExecutionStartedData:
			out = append(out, fmt.Sprintf("%s %s", ev.Kind, data.TurnID))
		case events.ExecutionEndedData:
			out = append(out, fmt.Sprintf("%s %s %s", ev.Kind, data.TurnID, data.Status))
		}
	}
	return out
}

// Each round must end before the next starts, within the recorded execution.
func requirePairedRounds(t *testing.T, evs []events.SessionEvent, turns []schema.Turn, status string) []string {
	t.Helper()
	turnID := onlyEntry(t, turns, schema.TurnUserInput).TurnID
	got := roundAndExecutionEvents(evs)
	if len(got) < 2 || got[0] != "EXECUTION_STARTED "+turnID || got[len(got)-1] != "EXECUTION_ENDED "+turnID+" "+status {
		t.Fatalf("round and execution events:\n%s\nwant execution %s bracketing them, ending %s", strings.Join(got, "\n"), turnID, status)
	}
	rounds := got[1 : len(got)-1]
	if len(rounds)%2 != 0 {
		t.Fatalf("unpaired round events:\n%s", strings.Join(rounds, "\n"))
	}
	var ids []string
	for i := 0; i < len(rounds); i += 2 {
		roundID, ok := strings.CutPrefix(rounds[i], "ROUND_STARTED ")
		if !ok || rounds[i+1] != "ROUND_ENDED "+roundID || slices.Contains(ids, roundID) {
			t.Fatalf("round events are not start/end pairs of distinct rounds:\n%s", strings.Join(rounds, "\n"))
		}
		ids = append(ids, roundID)
	}
	return ids
}

func requireRecordedRounds(t *testing.T, evs []events.SessionEvent, turns []schema.Turn) []schema.Turn {
	t.Helper()
	assistants := sessiontest.AssistantEntries(turns)
	var want []string
	for _, assistant := range assistants {
		want = append(want, assistant.RoundID)
	}
	if got := requirePairedRounds(t, evs, turns, "completed"); !slices.Equal(got, want) {
		t.Fatalf("rounds %v, want the assistant entries' rounds %v", got, want)
	}
	return assistants
}

func runTwoRounds(t *testing.T, s *agent.Session, adapter *agenttest.ExecutionAdapter) {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"file_path": "missing.txt"})
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "read-1", Name: "read_file", Arguments: args, Type: "function"}},
		}}}, nil
	})
	if _, err := s.ProcessInput(context.Background(), "two rounds", nil); err != nil {
		t.Fatal(err)
	}
}

func TestEachRecordedAssistantEntryHasItsOwnRoundID(t *testing.T) {
	s, adapter := newExecutionSession(t)
	runTwoRounds(t, s, adapter)
	sessiontest.RequireDistinctRoundIDs(t, sessiontest.AssistantEntries(transcriptTurnsOf(t, s)), 2)
}

func TestRoundEventsBracketEachRoundOfAnExecution(t *testing.T) {
	s, adapter := newExecutionSession(t)
	settle := captureExecutionEvents(t, s)
	runTwoRounds(t, s, adapter)
	evs := settle()
	assistants := requireRecordedRounds(t, evs, transcriptTurnsOf(t, s))
	sessiontest.RequireDistinctRoundIDs(t, assistants, 2)
}

func runRetriedRequest(t *testing.T, s *agent.Session, adapter *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "overloaded", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "retry", nil); err != nil {
		t.Fatal(err)
	}
}

func TestARetriedRequestKeepsItsRound(t *testing.T) {
	s, adapter := newExecutionSession(t)
	runRetriedRequest(t, s, adapter)
	sessiontest.RequireDistinctRoundIDs(t, sessiontest.AssistantEntries(transcriptTurnsOf(t, s)), 1)
}

// A request retried after a 503 stays in its round: one ROUND_STARTED.
func TestRoundEventsARetriedRoundStartsOnce(t *testing.T) {
	s, adapter := newExecutionSession(t)
	settle := captureExecutionEvents(t, s)
	runRetriedRequest(t, s, adapter)
	evs := settle()
	assistants := requireRecordedRounds(t, evs, transcriptTurnsOf(t, s))
	sessiontest.RequireDistinctRoundIDs(t, assistants, 1)
}

func runBareTextRetry(t *testing.T, s *agent.Session, adapter *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant("thinking out loud")}, nil
	})
	if _, err := s.ProcessInput(context.Background(), "bare text first", nil); err != nil {
		t.Fatal(err)
	}
}

func TestTheBareTextRetryStartsANewRound(t *testing.T) {
	s, adapter := newExecutionSession(t)
	runBareTextRetry(t, s, adapter)
	assistants := sessiontest.AssistantEntries(transcriptTurnsOf(t, s))
	if len(assistants) < 2 {
		t.Fatalf("%d assistant entries; the bare text was not recorded before the retry", len(assistants))
	}
	sessiontest.RequireDistinctRoundIDs(t, assistants, len(assistants))
}

func TestRoundEventsTheBareTextRetryIsARoundOfItsOwn(t *testing.T) {
	s, adapter := newExecutionSession(t)
	settle := captureExecutionEvents(t, s)
	runBareTextRetry(t, s, adapter)
	evs := settle()
	assistants := requireRecordedRounds(t, evs, transcriptTurnsOf(t, s))
	if len(assistants) < 2 {
		t.Fatalf("%d assistant entries; the bare text was not recorded before the retry", len(assistants))
	}
}

// The execution-started func learns the execution's TurnID before any of its
// entries is in the file.
func TestRoundEventsExecutionStartedFuncRunsBeforeTheFirstEntry(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	var mu sync.Mutex
	var started []string
	var recordedAtStart []string
	s.SetExecutionStartedFunc(func(turnID string) {
		var already []string
		for _, turn := range transcriptTurnsOf(t, s) {
			if turn.TurnID == turnID {
				already = append(already, string(turn.Kind))
			}
		}
		mu.Lock()
		defer mu.Unlock()
		started = append(started, turnID)
		recordedAtStart = append(recordedAtStart, already...)
	})
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{onlyEntry(t, transcriptTurnsOf(t, s), schema.TurnUserInput).TurnID}; !slices.Equal(started, want) {
		t.Fatalf("execution-started func saw %v, want %v", started, want)
	}
	if len(recordedAtStart) != 0 {
		t.Fatalf("entries of the execution already recorded when it started: %v", recordedAtStart)
	}
}

func TestTheNextTurnStartsANewRound(t *testing.T) {
	s, _ := newExecutionSession(t)
	for _, input := range []string{"first", "second"} {
		if _, err := s.ProcessInput(context.Background(), input, nil); err != nil {
			t.Fatal(err)
		}
	}
	sessiontest.RequireDistinctRoundIDs(t, sessiontest.AssistantEntries(transcriptTurnsOf(t, s)), 2)
}

func TestClientMutationStartRunsUnderItsReservedTurnID(t *testing.T) {
	s, _ := newExecutionSession(t)
	s.SetClientMutationStartWakeFunc(func() {})
	accepted, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-1", ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: "start"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	turnID := accepted.Turn.ID
	if !strings.HasPrefix(turnID, "turn_m") {
		t.Fatalf("reserved id %q", turnID)
	}
	_, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	sessiontest.RequireExecution(t, byTurn[turnID], schema.TurnCompleted)
}

func runTerminalFailure(t *testing.T, s *agent.Session, adapter *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "fail", nil); err == nil {
		t.Fatal("the failing request succeeded")
	}
}

func TestTerminalFailureCompletesTheTurnFailed(t *testing.T) {
	s, adapter := newExecutionSession(t)
	runTerminalFailure(t, s, adapter)
	order, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	span := byTurn[order[len(order)-1]]
	sessiontest.RequireExecution(t, span, schema.TurnFailed)
	if span[len(span)-2].Kind != schema.TurnFailure {
		t.Fatalf("the completion follows %s, want the TURN_FAILURE", span[len(span)-2].Kind)
	}
}

func TestRoundEventsATurnFailureErrorIsMarkedRecorded(t *testing.T) {
	s, adapter := newExecutionSession(t)
	settle := captureExecutionEvents(t, s)
	runTerminalFailure(t, s, adapter)
	evs := settle()
	turns := transcriptTurnsOf(t, s)
	onlyEntry(t, turns, schema.TurnFailure)
	var errs []events.ErrorData
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok {
			errs = append(errs, data)
		}
	}
	if len(errs) != 1 || !errs[0].Recorded {
		t.Fatalf("error events = %+v, want one marked recorded", errs)
	}
	if rounds := requirePairedRounds(t, evs, turns, "failed"); len(rounds) != 1 {
		t.Fatalf("the failing execution ran rounds %v, want one", rounds)
	}
}

func runInterruptedTurn(t *testing.T, s *agent.Session, adapter *agenttest.ExecutionAdapter) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	adapter.Script(func(reqCtx context.Context) (llm.Response, error) {
		cancel()
		<-reqCtx.Done()
		return llm.Response{}, reqCtx.Err()
	})
	if _, err := s.ProcessInput(ctx, "interrupt me", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted input returned %v", err)
	}
}

func TestInterruptedTurnCompletesInterrupted(t *testing.T) {
	s, adapter := newExecutionSession(t)
	runInterruptedTurn(t, s, adapter)
	order, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	span := byTurn[order[len(order)-1]]
	sessiontest.RequireExecution(t, span, schema.TurnInterrupted)
}

func TestRoundEventsAnInterruptedExecutionEndsItsRound(t *testing.T) {
	s, adapter := newExecutionSession(t)
	settle := captureExecutionEvents(t, s)
	runInterruptedTurn(t, s, adapter)
	evs := settle()
	if rounds := requirePairedRounds(t, evs, transcriptTurnsOf(t, s), "interrupted"); len(rounds) != 1 {
		t.Fatalf("the interrupted execution ran rounds %v, want one", rounds)
	}
}

func TestRetriedRoundStaysInOneExecution(t *testing.T) {
	s, adapter := newExecutionSession(t)
	runRetriedRequest(t, s, adapter)
	onlyEntry(t, transcriptTurnsOf(t, s), schema.TurnCompletion)
}

// emptyResponseShellCall builds the benign tool call the empty-response and
// bare-text recovery journeys use to make real tool-round progress.
func emptyResponseShellCall(id string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{
		"command":     "echo ok",
		"description": "filler",
	})
	return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
}

func TestEmptyResponse_RetriesWithSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := agenttest.CommunicateCall("c1", "final answer")

	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		// Round 0: model returns empty response.
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() },
		// Round 1: after steering nudge, model resumes with communicate.
		func(req llm.Request) llm.Response {
			// Verify a steering message was injected into the conversation.
			lastMsg := req.Messages[len(req.Messages)-1]
			if lastMsg.Role != llm.RoleUser {
				t.Errorf("expected user-role steering message after empty response, got role %q", lastMsg.Role)
			}
			foundSteering := false
			for _, p := range lastMsg.Content {
				if p.Kind == llm.ContentText && strings.Contains(p.Text, "continue") {
					foundSteering = true
				}
			}
			if !foundSteering {
				t.Errorf("expected steering message containing 'continue', got: %+v", lastMsg.Content)
			}
			return agenttest.ToolCallResponse(result)
		},
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "final answer" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "final answer")
	}
	sess.Close()

	// Two LLM requests: empty response + retry with steering.
	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests: got %d want 2", got)
	}
}

func TestEmptyResponse_ExhaustsRetries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() }, // retry 1
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() }, // retry 2
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() }, // retry 3
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() }, // exhausted — should not reach
		func(req llm.Request) llm.Response {
			t.Fatalf("should not reach 5th request")
			return llm.Response{}
		},
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err == nil {
		t.Fatalf("expected empty-response contract error, got output %q", out)
	}
	if out != "" {
		t.Fatalf("expected empty output on error, got %q", out)
	}
	if !strings.Contains(err.Error(), "empty response") {
		t.Fatalf("unexpected error: %v", err)
	}
	sess.Close()

	// 1 initial + 3 retries = 4 total requests (the 4th empty exits).
	// Actually: first empty triggers retry 1, second empty triggers retry 2,
	// third empty triggers retry 3, fourth empty exits = 4 requests.
	if got := len(f.Requests()); got != 4 {
		t.Fatalf("requests: got %d want 4", got)
	}
}

func TestEmptyResponse_ResetsOnProgress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := agenttest.CommunicateCall("c1", "done")

	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		// Round 0: empty (triggers retry 1).
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() },
		// Round 0 retry: model recovers with tool call.
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(emptyResponseShellCall("s1")) },
		// Round 1: empty again (should be fresh retry counter).
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() },
		// Round 1 retry: model recovers and submits result.
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(result) },
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "done")
	}
	sess.Close()

	if got := len(f.Requests()); got != 4 {
		t.Fatalf("requests: got %d want 4", got)
	}
}

func TestEmptyResponse_DoesNotConsumeToolRounds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := agenttest.CommunicateCall("c1", "done")

	// With MaxToolRoundsPerInput=3, agent gets 3 real tool rounds.
	// Two empty responses should NOT consume rounds, leaving all 3 for real work.
	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(emptyResponseShellCall("s1")) }, // round 0
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() },                                // empty — not a round
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(emptyResponseShellCall("s2")) }, // round 1
		func(req llm.Request) llm.Response { return agenttest.EmptyResponse() },                                // empty — not a round
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(result) },                       // round 2 (submit)
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{
		MaxToolRoundsPerInput: 3,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "done")
	}
	sess.Close()

	// All 5 requests should have been made (3 real + 2 empty).
	if got := len(f.Requests()); got != 5 {
		t.Fatalf("requests: got %d want 5", got)
	}
}

func TestBareText_DoesNotConsumeToolRounds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := agenttest.CommunicateCall("c1", "done")

	// With MaxToolRoundsPerInput=3, bare text retries should not consume rounds.
	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(emptyResponseShellCall("s1")) }, // round 0
		func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("oops")} },             // bare text — not a round
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(emptyResponseShellCall("s2")) }, // round 1
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(result) },                       // round 2 (submit)
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{
		MaxToolRoundsPerInput: 3,
		NonInteractive:        true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "done" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "done")
	}
	sess.Close()

	if got := len(f.Requests()); got != 4 {
		t.Fatalf("requests: got %d want 4", got)
	}
}

func TestBareText_RedirectsToCommunicate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := agenttest.CommunicateCall("c1", "final answer")

	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		// Round 0: model returns bare text (no tools) — should be redirected.
		func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("here is my answer")}
		},
		// Round 1: after steering, model uses communicate.
		func(req llm.Request) llm.Response {
			// The retry steers the model back to the result tool with words,
			// not with a forcing tool_choice — the recovery must work on a
			// model that cannot be forced at all.
			if req.ToolChoice == nil || req.ToolChoice.Mode != "auto" {
				t.Errorf("expected bare-text retry to keep tool_choice auto, got %#v", req.ToolChoice)
			}
			// Verify a steering message was injected.
			lastMsg := req.Messages[len(req.Messages)-1]
			if lastMsg.Role != llm.RoleUser {
				t.Errorf("expected user-role steering after bare text, got %q", lastMsg.Role)
			}
			foundSteering := false
			for _, p := range lastMsg.Content {
				if p.Kind == llm.ContentText && strings.Contains(p.Text, "call communicate now") {
					foundSteering = true
				}
			}
			if !foundSteering {
				t.Errorf("expected steering to allow immediate communicate, got: %+v", lastMsg.Content)
			}
			return agenttest.ToolCallResponse(result)
		},
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{NonInteractive: true})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "final answer" {
		t.Fatalf("out: %q, want %q", out, "final answer")
	}
	sess.Close()

	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests: got %d want 2", got)
	}
	if req := f.Requests()[0]; req.ToolChoice == nil || req.ToolChoice.Mode != "auto" {
		t.Fatalf("initial request should be auto, got %#v", req.ToolChoice)
	}
}

func TestBareText_ExhaustsRetries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("text 1")} },
		func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("text 2")} },
		func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("text 3")} },
		func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("text 4")} },
		func(req llm.Request) llm.Response {
			t.Fatalf("should not reach 5th request")
			return llm.Response{}
		},
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{NonInteractive: true})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err == nil {
		t.Fatalf("expected bare-text contract error, got output %q", out)
	}
	if out != "" {
		t.Fatalf("expected empty output on error, got %q", out)
	}
	if !strings.Contains(err.Error(), "bare text without calling communicate") {
		t.Fatalf("unexpected error: %v", err)
	}
	sess.Close()

	// 1 initial + 3 retries = 4 total.
	if got := len(f.Requests()); got != 4 {
		t.Fatalf("requests: got %d want 4", got)
	}
}

// TestBareText_TotalRetryCapAcrossToolCalls proves a single input turn cannot
// spin forever by alternating rejected bare text and dummy tool calls: the 9th
// bare-text response terminates with bare-text exhaustion even though
// consecutiveBareText is only 1.
func TestBareText_TotalRetryCapAcrossToolCalls(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "probe.txt")
	if err := os.WriteFile(target, []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	readArgs, _ := json.Marshal(map[string]any{"file_path": target})
	var steps []func(llm.Request) llm.Response
	for i := range 9 {
		steps = append(steps, func(llm.Request) llm.Response {
			// Non-empty text without FinishReasonStop is rejected bare text on EntryUserInput.
			return llm.Response{Message: llm.Assistant("stuck bare text")}
		})
		if i < 8 {
			callID := "read-" + string(rune('a'+i))
			steps = append(steps, func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        callID,
					Name:      "read_file",
					Arguments: readArgs,
					Type:      "function",
				})
			})
		}
	}
	steps = append(steps, func(llm.Request) llm.Response {
		t.Fatal("exceeded maxTotalBareTextResponses without terminating")
		return agenttest.FinalResponse("unreachable")
	})
	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps(steps)
	c := llm.NewClient()
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{NonInteractive: true})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "spiral", nil)
	if err == nil {
		t.Fatalf("expected bare-text contract error, got output %q", out)
	}
	if out != "" {
		t.Fatalf("expected empty output on error, got %q", out)
	}
	if !strings.Contains(err.Error(), "bare text without calling communicate") {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := len(f.Requests()); got != 17 {
		t.Fatalf("requests = %d, want 17 (8 bare-text + 8 read_file + 9th bare-text)", got)
	}
}

// TestEmptyResponse_PhasePreservedInHistory verifies that when a response has
// empty text but a phase annotation (e.g., "final_answer"), the turn is still
// appended to history. This ensures the model sees its previous phase in context
// so it can course-correct instead of repeating the empty final_answer.
func TestEmptyResponse_PhasePreservedInHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := agenttest.CommunicateCall("c1", "final answer")

	// emptyResponseWithPhase simulates gpt-5.3-codex emitting an empty text
	// response with phase="final_answer".
	emptyWithPhase := llm.Response{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "", Phase: "final_answer"},
			},
		},
	}

	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		// Round 0: model returns empty text with final_answer phase.
		func(req llm.Request) llm.Response { return emptyWithPhase },
		// Round 1: after steering, model should have the empty final_answer
		// in its history. Verify by checking message count increased.
		func(req llm.Request) llm.Response {
			// The empty final_answer turn should be in the messages.
			foundPhase := false
			for _, m := range req.Messages {
				if m.Role == llm.RoleAssistant {
					for _, p := range m.Content {
						if p.Phase == "final_answer" {
							foundPhase = true
						}
					}
				}
			}
			if !foundPhase {
				t.Errorf("expected empty final_answer phase in history, not found in request messages")
			}
			return agenttest.ToolCallResponse(result)
		},
	})
	c.Register(f)

	sess, err := agent.NewSession(c, provider.NewOpenAIProfile("gpt-5.3-codex"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "do the task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "final answer" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "final answer")
	}
	sess.Close()
}
