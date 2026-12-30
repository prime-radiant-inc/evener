package turn_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
