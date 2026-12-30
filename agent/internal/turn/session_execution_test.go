package turn_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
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

func TestEachRecordedAssistantEntryHasItsOwnRoundID(t *testing.T) {
	s, adapter := newExecutionSession(t)
	args, _ := json.Marshal(map[string]any{"file_path": "missing.txt"})
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "read-1", Name: "read_file", Arguments: args, Type: "function"}},
		}}}, nil
	})
	if _, err := s.ProcessInput(context.Background(), "two rounds", nil); err != nil {
		t.Fatal(err)
	}
	sessiontest.RequireDistinctRoundIDs(t, sessiontest.AssistantEntries(transcriptTurnsOf(t, s)), 2)
}

func TestARetriedRequestKeepsItsRound(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "overloaded", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "retry", nil); err != nil {
		t.Fatal(err)
	}
	sessiontest.RequireDistinctRoundIDs(t, sessiontest.AssistantEntries(transcriptTurnsOf(t, s)), 1)
}

func TestTheBareTextRetryStartsANewRound(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant("thinking out loud")}, nil
	})
	if _, err := s.ProcessInput(context.Background(), "bare text first", nil); err != nil {
		t.Fatal(err)
	}
	assistants := sessiontest.AssistantEntries(transcriptTurnsOf(t, s))
	if len(assistants) < 2 {
		t.Fatalf("%d assistant entries; the bare text was not recorded before the retry", len(assistants))
	}
	sessiontest.RequireDistinctRoundIDs(t, assistants, len(assistants))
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

func TestTerminalFailureCompletesTheTurnFailed(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "fail", nil); err == nil {
		t.Fatal("the failing request succeeded")
	}
	order, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	span := byTurn[order[len(order)-1]]
	sessiontest.RequireExecution(t, span, schema.TurnFailed)
	if span[len(span)-2].Kind != schema.TurnFailure {
		t.Fatalf("the completion follows %s, want the TURN_FAILURE", span[len(span)-2].Kind)
	}
}

func TestInterruptedTurnCompletesInterrupted(t *testing.T) {
	s, adapter := newExecutionSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	adapter.Script(func(reqCtx context.Context) (llm.Response, error) {
		cancel()
		<-reqCtx.Done()
		return llm.Response{}, reqCtx.Err()
	})
	if _, err := s.ProcessInput(ctx, "interrupt me", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted input returned %v", err)
	}
	order, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	span := byTurn[order[len(order)-1]]
	sessiontest.RequireExecution(t, span, schema.TurnInterrupted)
}

func TestRetriedRoundStaysInOneExecution(t *testing.T) {
	s, adapter := newExecutionSession(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "overloaded", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "retry", nil); err != nil {
		t.Fatal(err)
	}
	completions := 0
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnCompletion {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("%d completions, want one", completions)
	}
}
