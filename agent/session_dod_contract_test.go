package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestSession_Subagent_AutoNudgeExplicitBuiltinSubagent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var mu sync.Mutex
	callCount := 0
	countingStep := func(req llm.Request) llm.Response {
		mu.Lock()
		callCount++
		mu.Unlock()
		return agenttest.EmptyResponse()
	}
	f := newFakeAdapter("openai", append(agenttest.RepeatSteps(countingStep, 4), func(req llm.Request) llm.Response {
		mu.Lock()
		callCount++
		mu.Unlock()
		return agenttest.FinalResponse("Explicit subagent recovered after nudge")
	})...)
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.3-codex")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainEvents(sess)
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "survey the project", AgentType: "subagent"})
	result := waitForRuntimeSubagent(t, sess, agentID)
	if !result.Success {
		t.Fatalf("expected explicit builtin subagent to recover, got failure: %+v", result)
	}
	if !strings.Contains(result.Output, "Explicit subagent recovered after nudge") {
		t.Errorf("expected nudged explicit subagent to report findings via communicate, got: %q", result.Output)
	}
	mu.Lock()
	cc := callCount
	mu.Unlock()
	if cc != 5 {
		t.Errorf("expected 5 LLM calls (4 empty + nudge), got %d", cc)
	}
}
func TestSubAgentStatus_Values(t *testing.T) {
	t.Parallel()
	// Validate the JSON wire format for each terminal status.  A bare string
	// constant check would miss a custom MarshalJSON that re-maps the value;
	// marshalling the constant directly verifies what the API actually emits.
	for _, tc := range []struct {
		status   SubagentStatus
		wantJSON string
	}{
		{SubagentRunning, `"running"`},
		{SubagentCompleted, `"completed"`},
		{SubagentFailed, `"failed"`},
		{SubagentCancelled, `"cancelled"`},
		{SubagentExhausted, `"exhausted"`},
	} {
		b, err := json.Marshal(tc.status)
		if err != nil {
			t.Fatalf("json.Marshal(%v): %v", tc.status, err)
		}
		if string(b) != tc.wantJSON {
			t.Fatalf("SubagentStatus %v JSON = %s, want %s", tc.status, b, tc.wantJSON)
		}
	}
}
func TestSession_ShellTool_UsesDefaultTimeout(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "shell", Arguments: json.RawMessage(`{"command":"echo hi"}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	env := &captureEnv{wd: "/tmp"}
	sess := newSession(t, withClient(c), withEnv(env), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "run", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	got, ok := env.TimeoutForCommand("echo hi")
	if !ok {
		t.Fatal("expected ExecCommand call with 'echo hi'")
	}
	if got != 120_000 {
		t.Fatalf("default shell timeout: got %d want %d", got, 120_000)
	}
}

func TestSession_ShellTool_CapsTimeoutToMaxCommandTimeoutMS(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "shell", Arguments: json.RawMessage(`{"command":"echo hi"}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	env := &captureEnv{wd: "/tmp"}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		MaxCommandTimeoutMS: 5000,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "run", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	got, ok := env.TimeoutForCommand("echo hi")
	if !ok {
		t.Fatal("expected ExecCommand call with 'echo hi'")
	}
	if got != 5000 {
		t.Fatalf("capped shell timeout: got %d want %d", got, 5000)
	}
}

func TestSession_ShellTool_TimeoutAppendsMessageToToolResult(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "shell", Arguments: idleShellJSON(``)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	env := &timeoutEnv{wd: dir}
	sess := newSession(t, withClient(c), withEnv(env), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "run", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: got %d want 2", len(reqs))
	}
	toolResult := ""
	for _, m := range reqs[1].Messages {
		if m.Role != llm.RoleTool {
			continue
		}
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
				if s, ok := p.ToolResult.Content.(string); ok {
					toolResult = s
				}
			}
		}
	}
	if toolResult == "" {
		t.Fatalf("expected tool result content in second request")
	}
	for _, want := range []string{
		"timed_out=true",
		"Command timed out after 120000ms",
		"You can retry with a longer timeout",
		"max_runtime_ms",
	} {
		if !strings.Contains(toolResult, want) {
			t.Fatalf("tool result missing %q:\n%s", want, toolResult)
		}
	}
}

func TestProcessInput_DrainsSteeringBeforeFirstLLMCall(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	var firstReqMessages []llm.Message
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		firstReqMessages = req.Messages
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Assistant("done"),
			Finish:  llm.FinishReason{Reason: "stop"},
		})
	})
	c.Register(f)

	dir := t.TempDir()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(sess)

	// Queue steering BEFORE ProcessInput
	sess.Steer("do it differently")
	_, _ = sess.ProcessInput(context.Background(), "hello", nil)

	// The steering message should appear in the first LLM request
	found := false
	for _, m := range firstReqMessages {
		if m.Role == llm.RoleUser && strings.Contains(m.Text(), "do it differently") {
			found = true
		}
	}
	if !found {
		t.Fatal("steering message not in first LLM request")
	}
}

func TestLoopDetection_PatternLength2(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()

	toolA := func(id string) llm.Response {
		call := llm.ToolCallData{
			ID:        id,
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"a.txt"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}
	toolB := func(id string) llm.Response {
		call := llm.ToolCallData{
			ID:        id,
			Name:      "glob",
			Arguments: json.RawMessage(`{"pattern":"*.go","path":"."}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}

	// 6 alternating tool calls (A-B-A-B-A-B) then auto-"done" on step exhaustion.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return toolA("c1") }, func(req llm.Request) llm.Response { return toolB("c2") }, func(req llm.Request) llm.Response { return toolA("c3") }, func(req llm.Request) llm.Response { return toolB("c4") }, func(req llm.Request) llm.Response { return toolA("c5") }, func(req llm.Request) llm.Response { return toolB("c6") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	enableLoop := true
	dir := t.TempDir()
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{
			EnableLoopDetection:   &enableLoop,
			LoopDetectionWindow:   6,
			MaxToolRoundsPerInput: 20,
		})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	detected := make(chan bool, 1)
	go func() {
		found := false
		for ev := range sess.Events() {
			if ev.Kind == events.EventLoopDetection {
				found = true
			}
		}
		detected <- found
	}()

	ctx := tripwireCtx(t)
	_, err = sess.ProcessInput(ctx, "test", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if !<-detected {
		t.Fatal("expected loop detection for A-B-A-B pattern of length 2")
	}
}

func TestProviderOptions_PassedToLLMRequest(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("google", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Assistant("done"),
			Finish:  llm.FinishReason{Reason: "stop"},
		})
	})
	c.Register(f)

	// The Gemini profile carries the safety settings the agent adds for the
	// google protocol; verify they reach the LLM request.
	profile := newGeminiProfile("gemini-2.5-pro")

	dir := t.TempDir()
	sess := newSession(t, withClient(c), withProfile(profile), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()
	drainEvents(sess)

	_, err := sess.ProcessInput(context.Background(), "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	if reqs[0].ProviderOptions == nil {
		t.Fatal("expected ProviderOptions to be set on request")
	}
	google, ok := reqs[0].ProviderOptions[registry.ProtocolGoogle].(map[string]any)
	if !ok {
		t.Fatalf("expected %s key in ProviderOptions, got %v", registry.ProtocolGoogle, reqs[0].ProviderOptions)
	}
	if google["safety_settings"] == nil {
		t.Fatalf("expected safety_settings in the google provider options, got %v", google)
	}
}

func TestMaxTurns_CountsConversationTurns(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	callNum := 0
	var mu sync.Mutex
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		// First input: return a tool call (round 1 of input 1)
		call := llm.ToolCallData{
			ID:        "c1",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"a.txt"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		// First input: return text (round 2 of input 1)
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("done1"), Finish: llm.FinishReason{Reason: "stop"}})
	}, func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		// Second input: text only
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("done2"), Finish: llm.FinishReason{Reason: "stop"}})
	}, func(req llm.Request) llm.Response {
		mu.Lock()
		callNum++
		mu.Unlock()
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("done3"), Finish: llm.FinishReason{Reason: "stop"}})
	})
	c.Register(f)

	dir := t.TempDir()
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{MaxTurns: 2})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainEvents(sess)

	// First input (turn 1): should work (even with tool round)
	_, err = sess.ProcessInput(context.Background(), "first", nil)
	if err != nil {
		t.Fatalf("first input: %v", err)
	}
	// Second input (turn 2): should work
	_, err = sess.ProcessInput(context.Background(), "second", nil)
	if err != nil {
		t.Fatalf("second input: %v", err)
	}
	// Third input (turn 3): should hit the configured lifetime limit.
	_, err = sess.ProcessInput(context.Background(), "third", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 2, false)
}

func TestAssistantTurn_CapturesUsageAndResponseID(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			ID:      "resp-123",
			Message: llm.Assistant("hello"),
			Finish:  llm.FinishReason{Reason: "stop"},
			Usage:   llm.Usage{InputTokens: 10, OutputTokens: 5},
		})
	})
	c.Register(f)

	dir := t.TempDir()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnAssistant {
			if turn.ResponseID == "" {
				t.Fatal("expected non-empty ResponseID on assistant turn")
			}
			if turn.Usage.InputTokens == 0 {
				t.Fatal("expected non-zero usage on assistant turn")
			}
			return
		}
	}
	t.Fatal("no assistant turn found")
}

func TestSession_GracefulShutdown_ClosesSubagents(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("done"), Finish: llm.FinishReason{Reason: "stop"}})
	})
	c.Register(f)

	dir := t.TempDir()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(sess)

	// Create a sub-session and manually register it as a subagent.
	subSess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(subSess)

	sub := &subagent{
		id:   "test-sub",
		sess: subSess,
		done: make(chan struct{}),
	}
	sess.subagents.track(sub)

	sess.Close()

	// Verify subagent was cleaned up from the map.
	if remaining := len(sess.subagents.drainForClose()); remaining != 0 {
		t.Fatalf("expected 0 subagents after Close, got %d", remaining)
	}

	// Verify sub-session was closed.
	if subSess.State() != SessionClosed {
		t.Fatalf("subagent session state: got %q want %q", subSess.State(), SessionClosed)
	}
}

func TestSession_GracefulShutdown_SessionEndIncludesStateAndTurns(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("hello"), Finish: llm.FinishReason{Reason: "stop"}})
	}))

	dir := t.TempDir()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	var endPayload *events.SessionEndData
	for ev := range sess.Events() {
		if ev.Kind == events.EventSessionEnd {
			if d, ok := ev.Data.(events.SessionEndData); ok {
				endPayload = &d
			}
		}
	}
	if endPayload == nil {
		t.Fatal("expected SESSION_END event")
	}
	// SESSION_END is emitted exactly once (dedup). When ProcessInput completes
	// successfully, it emits with the current state (IDLE); when only Close()
	// fires it, the state is CLOSED. Either is valid.
	if endPayload.State == "" {
		t.Fatalf("SESSION_END state: got %q", endPayload.State)
	}
	if endPayload.Turns < 1 {
		t.Fatalf("SESSION_END turns: got %d", endPayload.Turns)
	}
}

func TestSession_ToolResults_AggregatedIntoSingleTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Model returns two parallel tool calls, then text.
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file", Arguments: json.RawMessage(`{"file_path":"a.txt","content":"A"}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "write_file", Arguments: json.RawMessage(`{"file_path":"b.txt","content":"B"}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)

	_, err := sess.ProcessInput(ctx, "write two files", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// After parallel tool calls, history should contain exactly one TurnToolResults turn (not two TurnTool turns).
	sess.mu.Lock()
	var toolResultTurns int
	var toolResultsTurns int
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnTool {
			toolResultTurns++
		}
		if turn.Kind == schema.TurnToolResults {
			hasNonCommunicate := false
			for _, p := range turn.Message.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Name != "communicate" {
					hasNonCommunicate = true
					break
				}
			}
			if hasNonCommunicate {
				toolResultsTurns++
			}
		}
	}
	sess.mu.Unlock()
	sess.Close()

	if toolResultTurns != 0 {
		t.Fatalf("expected 0 individual TurnTool turns, got %d", toolResultTurns)
	}
	if toolResultsTurns != 1 {
		t.Fatalf("expected 1 TurnToolResults turn, got %d", toolResultsTurns)
	}
}

func TestSession_ToolResults_ContainsAllCallIDs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file", Arguments: json.RawMessage(`{"file_path":"a.txt","content":"A"}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "write_file", Arguments: json.RawMessage(`{"file_path":"b.txt","content":"B"}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)

	_, err := sess.ProcessInput(ctx, "write two files", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// The aggregated turn should contain both call IDs.
	sess.mu.Lock()
	var callIDs []string
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnToolResults {
			for _, p := range turn.Message.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					if p.ToolResult.Name == "communicate" {
						continue
					}
					callIDs = append(callIDs, p.ToolResult.ToolCallID)
				}
			}
		}
	}
	sess.mu.Unlock()
	sess.Close()

	if len(callIDs) != 2 {
		t.Fatalf("expected 2 call IDs in aggregated turn, got %d: %v", len(callIDs), callIDs)
	}
	foundC1, foundC2 := false, false
	for _, id := range callIDs {
		if id == "c1" {
			foundC1 = true
		}
		if id == "c2" {
			foundC2 = true
		}
	}
	if !foundC1 || !foundC2 {
		t.Fatalf("expected call IDs c1 and c2, got %v", callIDs)
	}
}

func TestSession_ToolResults_SingleCallAlsoAggregated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "write_file", Arguments: json.RawMessage(`{"file_path":"a.txt","content":"A"}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)

	_, err := sess.ProcessInput(ctx, "write file", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Even a single tool call should use TurnToolResults.
	sess.mu.Lock()
	var foundToolResults bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnToolResults {
			foundToolResults = true
		}
		if turn.Kind == schema.TurnTool {
			t.Fatalf("found individual TurnTool; expected TurnToolResults")
		}
	}
	sess.mu.Unlock()
	sess.Close()

	if !foundToolResults {
		t.Fatalf("expected TurnToolResults turn in history")
	}
}

func TestSession_ToolNameMapping_ReverseDispatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Fake adapter returns a tool call using the OpenAI provider-specific name "exec_command".
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		call := llm.ToolCallData{
			ID:        "call-1",
			Name:      "exec_command",
			Arguments: json.RawMessage(`{"command":"echo hello"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "run a command", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	// Verify tool call events use the canonical name "shell" (not "exec_command").
	var toolStartNames, toolEndNames []string
	for _, ev := range evs {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			toolStartNames = append(toolStartNames, d.ToolName)
		}
		if d, ok := ev.Data.(events.ToolCallEndData); ok {
			toolEndNames = append(toolEndNames, d.ToolName)
		}
	}
	filteredStartNames := slices.DeleteFunc(append([]string(nil), toolStartNames...), func(name string) bool { return name == "communicate" })
	filteredEndNames := slices.DeleteFunc(append([]string(nil), toolEndNames...), func(name string) bool { return name == "communicate" })
	if len(filteredStartNames) != 1 || filteredStartNames[0] != "shell" {
		t.Fatalf("TOOL_CALL_START tool_name: got %v, want [shell]", toolStartNames)
	}
	if len(filteredEndNames) != 1 || filteredEndNames[0] != "shell" {
		t.Fatalf("TOOL_CALL_END tool_name: got %v, want [shell]", toolEndNames)
	}

	// Verify the LLM request contained "exec_command" (mapped name) in tool definitions.
	reqs := f.Requests()
	if len(reqs) < 1 {
		t.Fatal("expected at least 1 request")
	}
	foundExecCommand := false
	for _, td := range reqs[0].Tools {
		if td.Name == "exec_command" {
			foundExecCommand = true
		}
		if td.Name == "shell" {
			t.Fatal("LLM request should not contain canonical 'shell' — should be mapped to 'exec_command'")
		}
	}
	if !foundExecCommand {
		t.Fatal("LLM request tools should contain 'exec_command'")
	}
}

func TestSession_ToolNameMapping_EventsUseCanonicalName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Fake adapter returns grep_files (OpenAI provider name for grep).
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		call := llm.ToolCallData{
			ID:        "call-g",
			Name:      "grep_files",
			Arguments: json.RawMessage(`{"pattern":"foo"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "search files", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	sawCanonical := false
	for _, ev := range evs {
		var name string
		switch d := ev.Data.(type) {
		case events.ToolCallStartData:
			name = d.ToolName
		case events.ToolCallEndData:
			name = d.ToolName
		default:
			continue
		}
		if name == "grep_files" {
			t.Fatalf("event %s should use canonical name 'grep', got provider name 'grep_files'", ev.Kind)
		}
		if name != "grep" {
			continue // other tools (from other events)
		}
		sawCanonical = true
	}
	if !sawCanonical {
		t.Fatal("expected at least one event with canonical tool name 'grep', but none was observed (canonicalization may have returned an empty string on miss)")
	}
}

func TestSession_ToolIntent_IncludedInToolCallStartEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		call := llm.ToolCallData{
			ID:        "call-sh",
			Name:      "exec_command",
			Arguments: json.RawMessage(`{"command":"ls","intent":"List project files"}`),
			Type:      "function",
		}
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "list files", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	for _, ev := range evs {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			if d.Description == "List project files" {
				return // success
			}
		}
	}
	t.Fatal("TOOL_CALL_START event should include description field from tool intent")
}

// A write to an existing file the session never read carries the guard's warning
// ahead of the write's result; a write after a read, or of a new file, does not.
func TestSession_ReadBeforeWrite(t *testing.T) {
	t.Parallel()
	const content = "new content"
	for _, tc := range []struct {
		name      string
		exists    bool
		readFirst bool
		wantWarn  bool
	}{
		{name: "existing file never read", exists: true, wantWarn: true},
		{name: "existing file read first", exists: true, readFirst: true},
		{name: "new file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "target.txt")
			if tc.exists {
				if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var sess *Session
			var warning string
			var steps []func(llm.Request) llm.Response
			if tc.readFirst {
				steps = append(steps, func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"target.txt"}`)})
				})
			}
			steps = append(steps, func(llm.Request) llm.Response {
				// Sampled before the write runs: afterwards the guard counts the
				// file as known.
				warning = sess.fileToolTracker(sess.currentEnv()).ReadBeforeWriteWarning("target.txt")
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "c2", Name: "write_file", Arguments: json.RawMessage(`{"file_path":"target.txt","content":"` + content + `"}`)})
			}, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
			c := llm.NewClient()
			c.Register(newFakeAdapter("openai", steps...))
			sess = newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

			var writes []events.ToolCallEndData
			done := make(chan struct{})
			go func() {
				defer close(done)
				for ev := range sess.Events() {
					if d, ok := ev.Data.(events.ToolCallEndData); ok && d.ToolName == "write_file" {
						writes = append(writes, d)
					}
				}
			}()
			if _, err := sess.ProcessInput(t.Context(), "write the file", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()
			<-done

			if (warning != "") != tc.wantWarn {
				t.Fatalf("guard warning = %q, want one: %t", warning, tc.wantWarn)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != content {
				t.Fatalf("file = %q (%v), want %q", got, err, content)
			}
			// The same write again reports the plain result.
			plain, err := sess.currentEnv().WriteFile("target.txt", content)
			if err != nil {
				t.Fatal(err)
			}
			if len(writes) != 1 || writes[0].Error != "" || writes[0].Output != warning+plain {
				t.Fatalf("write_file results = %+v, want one reading %q", writes, warning+plain)
			}
		})
	}
}

func TestSession_ReasoningEffort_MediumPassedThrough(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "medium",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "medium" {
		t.Fatalf("reasoning_effort: got %#v, want 'medium'", reqs[0].ReasoningEffort)
	}
}

func TestSession_TaskListUpdateEscalatesReasoningEffort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	taskListCall := func(id string, args string) llm.Response {
		return llm.Response{Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: id, Name: "task_list", Arguments: json.RawMessage(args)},
			}},
		}}
	}

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return taskListCall("c1", `{"add":[{"type":"implement","description":"work","prompt":"do stuff"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskListCall("c2", `{"update":[{"id":1,"status":"in_progress"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskListCall("c3", `{"update":[{"id":1,"status":"in_progress","reasoning_effort":"high"}]}`)
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) < 4 {
		t.Fatalf("expected >=4 requests, got %d", len(reqs))
	}

	// Request 0-2 should have effort=low (session default, no task override yet or task has no effort set).
	for i := range 3 {
		if reqs[i].ReasoningEffort == nil || *reqs[i].ReasoningEffort != "low" {
			t.Fatalf("req[%d] reasoning_effort: got %#v, want 'low'", i, reqs[i].ReasoningEffort)
		}
	}

	// Request 3 (after task escalated to high) should have effort=high.
	if reqs[3].ReasoningEffort == nil || *reqs[3].ReasoningEffort != "high" {
		t.Fatalf("req[3] reasoning_effort after escalation: got %#v, want 'high'", reqs[3].ReasoningEffort)
	}
}

func TestSession_TaskList_AppendAndUpdate_EmitToolStateSnapshots(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	taskListCall := func(id, args string) llm.Response {
		return llm.Response{Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: id, Name: "task_list", Arguments: json.RawMessage(args)},
			}},
		}}
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return taskListCall("c1", `{"add":[{"type":"research","description":"Map criteria","prompt":"look at specs"},{"type":"implement","description":"Write tests","prompt":"add cases"}]}`)
	}, func(req llm.Request) llm.Response {
		return taskListCall("c2", `{"update":[{"id":1,"status":"done","notes":"reviewed specs"}]}`)
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "go", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	type endCall struct {
		callID string
		state  []task.Task
	}
	var ends []endCall
	for ev := range sess.Events() {
		d, ok := ev.Data.(events.ToolCallEndData)
		if !ok {
			continue
		}
		if d.ToolName != "task_list" {
			continue
		}
		if len(d.ToolState) == 0 {
			t.Fatalf("TOOL_CALL_END for task_list missing tool_state; data=%+v", d)
		}
		var tasks []task.Task
		if err := json.Unmarshal(d.ToolState, &tasks); err != nil {
			t.Fatalf("tool_state not a []Task: %v; raw=%s", err, d.ToolState)
		}
		ends = append(ends, endCall{callID: d.CallID, state: tasks})
	}

	if len(ends) < 2 {
		t.Fatalf("expected >=2 task_list TOOL_CALL_END events, got %d", len(ends))
	}

	// After append (c1): both tasks present, no statuses yet in "done".
	appendState := ends[0]
	if appendState.callID != "c1" {
		t.Errorf("first task_list end: call_id %q, want c1", appendState.callID)
	}
	if len(appendState.state) != 2 {
		t.Fatalf("append state should have 2 tasks, got %d: %+v", len(appendState.state), appendState.state)
	}
	if appendState.state[0].Description != "Map criteria" {
		t.Errorf("append state[0].Description: %q, want %q", appendState.state[0].Description, "Map criteria")
	}
	if appendState.state[0].ID != 1 {
		t.Errorf("append state[0].ID: %d, want 1", appendState.state[0].ID)
	}

	// After update (c2): task 1 marked done, description preserved.
	updateState := ends[1]
	if updateState.callID != "c2" {
		t.Errorf("second task_list end: call_id %q, want c2", updateState.callID)
	}
	if len(updateState.state) < 1 || updateState.state[0].Status != task.TaskDone {
		t.Errorf("update state[0].Status: %+v, want done", updateState.state)
	}
	if len(updateState.state) >= 1 && updateState.state[0].Description != "Map criteria" {
		t.Errorf("update state[0] description should be preserved; got %q", updateState.state[0].Description)
	}
}

func TestSession_ReasoningEffort_EmptyGetsDefaultEffort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		// ReasoningEffort left empty — no override.
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "medium" {
		t.Fatalf("expected the default medium ReasoningEffort (no override), got %#v", reqs[0].ReasoningEffort)
	}
}

// Disable aliases are accepted at session construction and behave as the
// explicit off: gpt-5.2's ladder lists a none level (gpt-5.1+ family), so the
// alias normalizes to "none" and rides the request as that level rather than
// being rejected or filled in with the medium default every unconfigured
// session gets. The Responses builder puts it on the wire from there.
func TestSession_ReasoningEffort_DisableAliasIsExplicitOff(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "off",
	})
	if err != nil {
		t.Fatalf("NewSession: %v (disable aliases must be accepted and normalized)", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "none" {
		t.Fatalf("ReasoningEffort = %v, want the explicit none level on the request", reqs[0].ReasoningEffort)
	}
}

func TestSubagent_MaxTurns_DefaultsTo500_NotInheritedFromParent(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)
	dir := t.TempDir()
	// Parent has MaxTurns=100.
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: t.TempDir(), MaxTurns: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "test task"})
	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatal("subagent not found")
	}
	sub.sess.mu.Lock()
	mt := sub.sess.cfg.MaxTurns
	sub.sess.mu.Unlock()
	if mt != 500 {
		t.Fatalf("subagent MaxTurns=%d, want 500 (should not inherit parent's 100)", mt)
	}
}

func TestSession_Subagent_IndependentHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "s1",
						Name:      "shell",
						Arguments: json.RawMessage(`{"command":"echo sub"}`),
						Type:      "function",
					}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("subagent done")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "do something"})
	waitForRuntimeSubagent(t, sess, agentID)

	// The parent may record the delegate's completion, but none of the
	// delegate's own tool traffic.
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for _, turn := range sess.history {
		for _, part := range turn.Message.Content {
			if part.ToolCall != nil && part.ToolCall.ID == "s1" {
				t.Fatalf("subagent tool call leaked into the parent history: %+v", turn.Kind)
			}
			if part.ToolResult != nil && part.ToolResult.ToolCallID == "s1" {
				t.Fatalf("subagent tool result leaked into the parent history: %+v", turn.Kind)
			}
		}
	}
}

func TestSession_Subagent_SharedFilesystem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	if err := os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("hello from parent"), 0644); err != nil {
		t.Fatal(err)
	}

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "s1",
						Name:      "read_file",
						Arguments: json.RawMessage(`{"file_path":"shared.txt"}`),
						Type:      "function",
					}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("read it")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "read shared.txt"})
	waitForRuntimeSubagent(t, sess, agentID)

	for _, req := range f.Requests() {
		for _, msg := range req.Messages {
			for _, p := range msg.Content {
				if p.Kind == llm.ContentToolResult && strings.Contains(fmt.Sprint(p.ToolResult.Content), "hello from parent") {
					return
				}
			}
		}
	}
	t.Fatal("subagent did not receive parent-written file content via shared filesystem")
}

// GAP-2.16: Round limit returns typed exhaustion and preserves partial text.
func TestSession_RoundLimit_ReturnsTypedErrorAndPartialOutput(t *testing.T) {
	t.Parallel()
	toolMsg := roundLimitToolMsg

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return toolMsg("1", "round one") }, func(req llm.Request) llm.Response { return toolMsg("2", "round two") })
	sess := newRoundLimitSession(t, 2, f)
	drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "loop", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 2, true)
	if out != "round two" {
		t.Fatalf("round limit output = %q, want %q", out, "round two")
	}
}

// GAP-2.17: Turn limit uses >= so MaxTurns=2 allows exactly 2 inputs.
func TestSession_TurnLimit_UsesGreaterEqual(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("ok1"), Finish: llm.FinishReason{Reason: "stop"}})
	}, func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("ok2"), Finish: llm.FinishReason{Reason: "stop"}})
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxTurns: 2,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)
	defer sess.Close()

	ctx := tripwireCtx(t)

	// Turn 1 succeeds.
	_, err = sess.ProcessInput(ctx, "first", nil)
	if err != nil {
		t.Fatalf("first input should succeed: %v", err)
	}

	// Turn 2 succeeds.
	_, err = sess.ProcessInput(ctx, "second", nil)
	if err != nil {
		t.Fatalf("second input should succeed: %v", err)
	}

	// Turn 3 should be rejected (turns=2 >= MaxTurns=2).
	_, err = sess.ProcessInput(ctx, "third", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 2, false)
}

// GAP-2.04: Turn limit returns typed, non-resumable exhaustion.
func TestSession_TurnLimit_ReturnsTypedError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("ok"), Finish: llm.FinishReason{Reason: "stop"}})
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxTurns: 1,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)
	defer sess.Close()

	ctx := tripwireCtx(t)

	// Turn 1 succeeds.
	_, err = sess.ProcessInput(ctx, "first", nil)
	if err != nil {
		t.Fatalf("first input should succeed: %v", err)
	}

	// Turn 2 should be rejected with typed exhaustion.
	_, err = sess.ProcessInput(ctx, "second", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
}
func TestSession_SetsIdleTimeoutWithoutTotalDeadline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	_, _ = sess.ProcessInput(context.Background(), "hello", nil)

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests) == 0 {
		t.Fatal("expected at least one request")
	}
	req := f.requests[0]
	if req.AdapterTimeout == nil {
		t.Fatal("Session should set AdapterTimeout on the LLM request")
	}
	if req.AdapterTimeout.Request != 0 {
		t.Errorf("Request timeout should be disabled, got %v", req.AdapterTimeout.Request)
	}
	if req.AdapterTimeout.StreamRead != 10*time.Minute {
		t.Errorf("Response idle timeout should be 10 minutes, got %v", req.AdapterTimeout.StreamRead)
	}
}

func TestSession_Subagent_AutoNudgeOnEmptyResponseExhaustion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	var mu sync.Mutex
	callCount := 0
	recoveringStep := func(req llm.Request) llm.Response {
		mu.Lock()
		callCount++
		mu.Unlock()
		return agenttest.EmptyResponse()
	}
	f := newFakeAdapter("openai", append(agenttest.RepeatSteps(recoveringStep, 4), func(req llm.Request) llm.Response {
		mu.Lock()
		callCount++
		mu.Unlock()
		return agenttest.FinalResponse("Recovered after nudge")
	})...)
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.3-codex")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainEvents(sess)
	defer sess.Close()

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "survey the project"})
	result := waitForRuntimeSubagent(t, sess, agentID)
	if !strings.Contains(result.Output, "Recovered after nudge") {
		t.Errorf("expected nudged subagent to report findings via communicate, got: %q", result.Output)
	}
	mu.Lock()
	cc := callCount
	mu.Unlock()
	if cc != 5 {
		t.Errorf("expected 5 LLM calls (4 empty + nudge), got %d", cc)
	}
}

// providerCase defines a profile + adapter name pair for cross-provider parity tests.
type providerCase struct {
	name        string // human-readable
	adapterName string // fakeAdapter.Name()
	profile     func(model string) *provider.Profile
}

var providerCases = []providerCase{
	{"openai", "openai", NewOpenAIProfile},
	{"anthropic", "anthropic", newAnthropicProfile},
	{"gemini", "google", newGeminiProfile},
}

// newParitySession creates a session with the given provider and fakeAdapter steps.
func newParitySession(t *testing.T, pc providerCase, steps []func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	return newParitySessionWithConfig(t, pc, steps, SessionConfig{})
}

func newParitySessionWithConfig(t *testing.T, pc providerCase, steps []func(llm.Request) llm.Response, cfg SessionConfig) (*Session, *fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter(pc.adapterName, steps...)
	c.Register(f)
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(c, pc.profile("test-model"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession(%s): %v", pc.name, err)
	}
	return sess, f
}

func TestParity_SimpleFileCreation(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: canonicalWriteFile(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"file_path":"test.txt","content":"hello world"}`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("done")
				},
			}
			sess, _ := newParitySession(t, pc, steps)
			defer sess.Close()

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "create test.txt", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			dir := sess.env.WorkingDirectory()
			data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
			if err != nil {
				t.Fatalf("file not created: %v", err)
			}
			if string(data) != "hello world" {
				t.Fatalf("content: got %q", string(data))
			}
		})
	}
}

func TestParity_ReadFileThenEdit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		file       string
		oldContent string
		newContent string
		input      string
		failPrefix string
	}{
		{"single", "target.txt", "foo", "bar", "edit target.txt", "edit failed: got "},
		{"multistep", "config.txt", "debug=false", "debug=true", "update config", "multi-step edit failed: got "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, pc := range providerCases {
				t.Run(pc.name, func(t *testing.T) {
					t.Parallel()
					steps := []func(llm.Request) llm.Response{
						func(req llm.Request) llm.Response {
							return llm.Response{
								Message: llm.Message{
									Role: llm.RoleAssistant,
									Content: []llm.ContentPart{
										{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
											ID: "c1", Name: canonicalReadFile(pc.name), Type: "function",
											Arguments: json.RawMessage(fmt.Sprintf(`{"file_path":%q}`, tc.file)),
										}},
									},
								},
							}
						},
						func(req llm.Request) llm.Response {
							return llm.Response{
								Message: llm.Message{
									Role: llm.RoleAssistant,
									Content: []llm.ContentPart{
										makeEditCall(pc.name, "c2", tc.file, tc.oldContent, tc.newContent),
									},
								},
							}
						},
						func(req llm.Request) llm.Response {
							return agenttest.FinalResponse("done")
						},
					}
					sess, _ := newParitySession(t, pc, steps)
					defer sess.Close()

					// Pre-create the file.
					dir := sess.env.WorkingDirectory()
					if err := os.WriteFile(filepath.Join(dir, tc.file), []byte(tc.oldContent), 0644); err != nil {
						t.Fatal(err)
					}

					ctx := tripwireCtx(t)
					if _, err := sess.ProcessInput(ctx, tc.input, nil); err != nil {
						t.Fatal(err)
					}
					sess.Close()

					data, _ := os.ReadFile(filepath.Join(dir, tc.file))
					if string(data) != tc.newContent {
						t.Fatalf("%s%q", tc.failPrefix, string(data))
					}
				})
			}
		})
	}
}

func TestParity_ShellCommandExecution(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: canonicalShell(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"command":"echo parity_ok"}`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("done")
				},
			}
			sess, f := newParitySession(t, pc, steps)
			defer sess.Close()

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "run echo", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			// Tool result should contain shell output.
			reqs := f.Requests()
			found := false
			for _, r := range reqs {
				for _, m := range r.Messages {
					for _, p := range m.Content {
						if p.Kind == llm.ContentToolResult && strings.Contains(fmt.Sprint(p.ToolResult.Content), "parity_ok") {
							found = true
						}
					}
				}
			}
			if !found {
				t.Fatal("shell output not found in tool results")
			}
		})
	}
}

func TestParity_ShellBackgroundLaunch(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: canonicalShell(pc.name), Type: "function",
									Arguments: idleShellJSON(`,"mode":"background"`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("timed out")
				},
			}
			sess, f := newParitySession(t, pc, steps)
			defer sess.Close()

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "run slow", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			// A background launch should be reflected consistently across providers:
			// the shell tool result reports the job is running in the background.
			reqs := f.Requests()
			found := false
			for _, r := range reqs {
				for _, m := range r.Messages {
					for _, p := range m.Content {
						if p.Kind != llm.ContentToolResult || p.ToolResult == nil {
							continue
						}
						if strings.Contains(fmt.Sprint(p.ToolResult.Content), "running in background") {
							found = true
						}
					}
				}
			}
			if !found {
				t.Fatal("background launch not reflected in tool results")
			}
		})
	}
}

func TestParity_GrepAndGlob(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: canonicalGlob(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"pattern":"*.txt"}`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c2", Name: canonicalGrep(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"pattern":"needle","path":"."}`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("done")
				},
			}
			sess, fa := newParitySession(t, pc, steps)
			defer sess.Close()

			// Create files to find.
			dir := sess.env.WorkingDirectory()
			if err := os.WriteFile(filepath.Join(dir, "haystack.txt"), []byte("needle in here"), 0644); err != nil {
				t.Fatal(err)
			}

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "search", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			// Verify the glob result (sent to the model in the second request) contains haystack.txt.
			reqs := fa.Requests()
			if len(reqs) < 3 {
				t.Fatalf("expected at least 3 requests (initial + after-glob + after-grep), got %d", len(reqs))
			}
			globFound := false
			for _, m := range reqs[1].Messages {
				for _, p := range m.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						if s, ok := p.ToolResult.Content.(string); ok && strings.Contains(s, "haystack.txt") {
							globFound = true
						}
					}
				}
			}
			if !globFound {
				t.Fatal("glob tool result should contain haystack.txt")
			}

			// Verify the grep result (sent to the model in the third request) contains the match.
			grepFound := false
			for _, m := range reqs[2].Messages {
				for _, p := range m.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						if s, ok := p.ToolResult.Content.(string); ok && strings.Contains(s, "needle in here") {
							grepFound = true
						}
					}
				}
			}
			if !grepFound {
				t.Fatal("grep tool result should contain 'needle in here'")
			}
		})
	}
}

func TestParity_ParallelToolCalls(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: canonicalShell(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"command":"echo first"}`),
								}},
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c2", Name: canonicalShell(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"command":"echo second"}`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("done")
				},
			}
			sess, f := newParitySession(t, pc, steps)
			defer sess.Close()

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "run both", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			// Both tool results should be in the second request.
			reqs := f.Requests()
			if len(reqs) < 2 {
				t.Fatalf("expected at least 2 requests, got %d", len(reqs))
			}
			toolResults := 0
			for _, m := range reqs[1].Messages {
				for _, p := range m.Content {
					if p.Kind == llm.ContentToolResult {
						toolResults++
					}
				}
			}
			if toolResults < 2 {
				t.Fatalf("expected 2 tool results in second request, got %d", toolResults)
			}
		})
	}
}

func TestParity_ErrorRecovery(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			step := 0
			steps := []func(llm.Request) llm.Response{
				// First call: read a nonexistent file (will error).
				func(req llm.Request) llm.Response {
					step++
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: canonicalReadFile(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"file_path":"nonexistent.txt"}`),
								}},
							},
						},
					}
				},
				// Second call: model should see the error and try something else.
				func(req llm.Request) llm.Response {
					step++
					// Verify the error was received.
					for _, m := range req.Messages {
						for _, p := range m.Content {
							if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.IsError {
								return agenttest.FinalResponse("handled error")
							}
						}
					}
					return agenttest.FinalResponse("no error seen")
				},
			}
			sess, _ := newParitySession(t, pc, steps)
			defer sess.Close()

			ctx := tripwireCtx(t)
			result, err := sess.ProcessInput(ctx, "try reading", nil)
			sess.Close()

			if err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if !strings.Contains(result, "handled error") {
				t.Fatalf("error recovery failed: got %q", result)
			}
		})
	}
}

func TestParity_LoopDetectionWarning(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			// Deliberately create a repeating pattern to trigger loop detection.
			callNum := 0
			steps := []func(llm.Request) llm.Response{
				// Repeat the same tool call many times.
				func(req llm.Request) llm.Response {
					callNum++
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: fmt.Sprintf("c%d", callNum), Name: canonicalShell(pc.name), Type: "function",
									Arguments: json.RawMessage(`{"command":"echo loop"}`),
								}},
							},
						},
					}
				},
			}
			// Use a small loop window here: parity needs to prove provider-mapped
			// tool calls reach loop detection, not re-test the default window size.
			base := steps[0]
			for range 2 {
				steps = append(steps, base)
			}
			// Final response to end the session.
			steps = append(steps, func(req llm.Request) llm.Response {
				return agenttest.FinalResponse("done")
			})

			// The assertion is loop detection, not process execution: skip the
			// launch-time git, environment, sandbox and capability-probe
			// subprocesses, and serve the repeated shell call from an in-process
			// tool, so this test's wall time cannot track a forked command's.
			sess, _ := newParitySessionWithConfig(t, pc, steps, SessionConfig{
				LoopDetectionWindow:   3,
				MaxToolRoundsPerInput: 8,
				testOnly: testConfig{
					// skipGitSnapshot also gates probeCapabilities (session_init.go).
					skipGitSnapshot: true,
					environmentInfo: scriptedEnvironmentInfo,
					sandboxProber:   unsandboxedProber(t.TempDir()),
				},
			})

			defer sess.Close()

			if sess.reg.Get("shell") == nil {
				t.Fatal("session registry has no canonical shell tool to replace")
			}
			var shellCalls atomic.Int32
			if err := sess.reg.Register(tool.RegisteredTool{
				Definition: llm.ToolDefinition{Name: "shell", Description: "Return a fixed result for the loop-detection parity test."},
				Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
					shellCalls.Add(1)
					return "loop", nil
				},
			}); err != nil {
				t.Fatalf("register scripted shell: %v", err)
			}

			collect := drainEvents(sess)

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "do something", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()
			evs := collect()

			loopDetected := false
			for _, ev := range evs {
				if ev.Kind == events.EventLoopDetection {
					loopDetected = true
				}
			}
			if !loopDetected {
				t.Fatal("expected LOOP_DETECTION event")
			}
			if got := shellCalls.Load(); got != 3 {
				t.Fatalf("provider-mapped shell calls that reached the tool = %d, want 3", got)
			}
		})
	}
}

func TestParity_SteeringMidTask(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			started := make(chan struct{}, 1)
			release := make(chan struct{})

			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentPart{
								{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
									ID: "c1", Name: "slow_tool", Type: "function",
									Arguments: json.RawMessage(`{}`),
								}},
							},
						},
					}
				},
				func(req llm.Request) llm.Response {
					// Check that steering message is injected.
					for _, m := range req.Messages {
						if m.Role == llm.RoleUser {
							for _, p := range m.Content {
								if p.Kind == llm.ContentText && strings.Contains(p.Text, "steer me") {
									return agenttest.FinalResponse("steered")
								}
							}
						}
					}
					return agenttest.FinalResponse("not steered")
				},
			}
			sess, _ := newParitySession(t, pc, steps)
			defer sess.Close()
			_ = sess.reg.Register(tool.RegisteredTool{
				Definition: llm.ToolDefinition{Name: "slow_tool", Description: "Wait for release while a steering message is queued."},
				Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
					started <- struct{}{}
					<-release
					return "ok", nil
				},
			})

			ctx := tripwireCtx(t)
			done := make(chan string, 1)
			go func() {
				result, _ := sess.ProcessInput(ctx, "start", nil)
				done <- result
			}()

			<-started
			sess.Steer("steer me")
			close(release)

			result := <-done
			sess.Close()
			if result != "steered" {
				t.Fatalf("steering not applied: got %q, want %q", result, "steered")
			}
		})
	}
}

func TestParity_MultiFileEdit(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				// Round 1: Read both files.
				func(req llm.Request) llm.Response {
					return llm.Response{Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
								ID: "r1", Name: canonicalReadFile(pc.name), Type: "function",
								Arguments: json.RawMessage(`{"file_path":"a.txt"}`),
							}},
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
								ID: "r2", Name: canonicalReadFile(pc.name), Type: "function",
								Arguments: json.RawMessage(`{"file_path":"b.txt"}`),
							}},
						},
					}}
				},
				// Round 2: Edit both files.
				func(req llm.Request) llm.Response {
					return llm.Response{Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							makeEditCall(pc.name, "e1", "a.txt", "alpha", "ALPHA"),
							makeEditCall(pc.name, "e2", "b.txt", "beta", "BETA"),
						},
					}}
				},
				// Round 3: Done.
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("done")
				},
			}

			sess, _ := newParitySession(t, pc, steps)
			defer sess.Close()

			// Pre-create both files.
			dir := sess.env.WorkingDirectory()
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta"), 0644); err != nil {
				t.Fatal(err)
			}

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "edit both files", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			// Verify both files were edited.
			dataA, err := os.ReadFile(filepath.Join(dir, "a.txt"))
			if err != nil {
				t.Fatalf("a.txt: %v", err)
			}
			if string(dataA) != "ALPHA" {
				t.Errorf("a.txt: got %q, want %q", string(dataA), "ALPHA")
			}

			dataB, err := os.ReadFile(filepath.Join(dir, "b.txt"))
			if err != nil {
				t.Fatalf("b.txt: %v", err)
			}
			if string(dataB) != "BETA" {
				t.Errorf("b.txt: got %q, want %q", string(dataB), "BETA")
			}
		})
	}
}

func TestParity_ToolOutputTruncation(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return llm.Response{Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID: "c1", Name: canonicalReadFile(pc.name), Type: "function",
							Arguments: json.RawMessage(`{"file_path":"big.txt"}`),
						}}},
					}}
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("done")
				},
			}
			sess, f := newParitySession(t, pc, steps)
			defer sess.Close()

			// Create a file larger than the read_file limit (50,000 chars).
			dir := sess.env.WorkingDirectory()
			const totalLines = 1200
			big := strings.Repeat(strings.Repeat("x", 60)+"\n", totalLines)
			if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(big), 0644); err != nil {
				t.Fatal(err)
			}

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "read big file", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			// Verify the tool result sent to the model was truncated.
			reqs := f.Requests()
			if len(reqs) < 2 {
				t.Fatalf("expected at least 2 requests, got %d", len(reqs))
			}
			var toolOut string
			for _, m := range reqs[1].Messages {
				for _, p := range m.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						if s, ok := p.ToolResult.Content.(string); ok {
							toolOut = s
						}
					}
				}
			}
			if toolOut == "" {
				t.Fatal("expected tool result content for oversized read_file output")
			}
			if len(toolOut) >= len(big) || len(toolOut) > 50_000 {
				t.Fatalf("read_file result length = %d, want strictly bounded below %d and <= 50000", len(toolOut), len(big))
			}
			if !strings.HasPrefix(toolOut, "1\t") || strings.Contains(toolOut, "1200\t") {
				t.Fatalf("expected head-only page starting at line 1 and stopping before line 1200; len=%d", len(toolOut))
			}
			if !strings.Contains(toolOut, "1200") || !strings.Contains(toolOut, "offset=") {
				t.Fatalf("expected continuation footer naming total lines (1200) and next offset=; tail=%q", toolOut[max(0, len(toolOut)-200):])
			}
		})
	}
}

func TestParity_ReasoningEffort(t *testing.T) {
	t.Parallel()
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			steps := []func(llm.Request) llm.Response{
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("first")
				},
				func(req llm.Request) llm.Response {
					return agenttest.FinalResponse("second")
				},
			}
			sess, f := newParitySession(t, pc, steps)
			sess.cfg.ReasoningEffort = "low"
			defer sess.Close()

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "first", nil); err != nil {
				t.Fatal(err)
			}

			sess.SetReasoningEffort("high")
			if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			reqs := f.Requests()
			if len(reqs) < 2 {
				t.Fatalf("expected at least 2 requests, got %d", len(reqs))
			}
			if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "low" {
				t.Errorf("first call: got %v, want 'low'", reqs[0].ReasoningEffort)
			}
			if reqs[1].ReasoningEffort == nil || *reqs[1].ReasoningEffort != "high" {
				t.Errorf("second call: got %v, want 'high'", reqs[1].ReasoningEffort)
			}
		})
	}
}

func TestParity_SubagentNoMCPInheritance(t *testing.T) {
	t.Parallel()
	pc := providerCases[0]
	steps := []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			return agenttest.FinalResponse("subagent done")
		},
		func(req llm.Request) llm.Response {
			return agenttest.FinalResponse("subagent done")
		},
	}
	sess, _ := newParitySessionWithConfig(t, pc, steps, SessionConfig{StateDir: t.TempDir()})
	defer sess.Close()

	sess.cfg.MCPConfigFiles = []string{"/fake/mcp.json"}
	sess.cfg.MCPInline = []string{"test:echo hello"}

	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "check mcp"})
	sub := sess.getSub(agentID)
	if sub == nil {
		t.Fatal("subagent not found")
	}
	if len(sub.sess.cfg.MCPConfigFiles) != 0 {
		t.Errorf("subagent should not inherit MCPConfigFiles, got: %v", sub.sess.cfg.MCPConfigFiles)
	}
	if len(sub.sess.cfg.MCPInline) != 0 {
		t.Errorf("subagent should not inherit MCPInline, got: %v", sub.sess.cfg.MCPInline)
	}
	waitForRuntimeSubagent(t, sess, agentID)
}

func TestParity_WorkingDirRemovedFromSchema(t *testing.T) {
	t.Parallel()
	// working_dir is not model-configurable; delegated jobs always use the parent's working dir.
	for _, pc := range providerCases {
		t.Run(pc.name, func(t *testing.T) {
			t.Parallel()
			found := false
			for _, td := range pc.profile("test-model").ToolDefinitions() {
				if td.Name == "delegate" {
					found = true
					props := td.Parameters["properties"].(map[string]any)
					if _, ok := props["working_dir"]; ok {
						t.Fatalf("delegate should NOT have working_dir parameter (%s profile)", pc.name)
					}
					break
				}
			}
			if !found {
				t.Fatalf("delegate not found in %s profile", pc.name)
			}
		})
	}
}

// canonicalXxx returns the wire-name for a tool given the provider name.
// This mirrors the ToolNameMap applied by each profile.
func canonicalWriteFile(_ string) string { return "write_file" }
func canonicalReadFile(_ string) string  { return "read_file" }
func canonicalShell(provider string) string {
	switch provider {
	case "openai":
		return "exec_command"
	case "gemini":
		return "run_shell_command"
	default:
		return "shell"
	}
}

func canonicalGlob(provider string) string {
	switch provider {
	case "openai":
		return "find_files"
	default:
		// anthropic and gemini both expose "glob" without renaming in their ToolNameMaps.
		return "glob"
	}
}

func canonicalGrep(provider string) string {
	switch provider {
	case "openai":
		return "grep_files"
	case "gemini":
		return "grep_search"
	default:
		return "grep"
	}
}

// makeEditCall constructs a tool call for editing a file, using the provider-aligned tool.
// OpenAI uses apply_patch with v4a format; Anthropic/Gemini use edit_file.
func makeEditCall(provider, id, file, old, new_ string) llm.ContentPart {
	if provider == "openai" {
		patch := fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-%s\n+%s\n*** End Patch", file, old, new_)
		return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			ID: id, Name: "apply_patch", Type: "function",
			Arguments: json.RawMessage(fmt.Sprintf(`{"patch":%q}`, patch)),
		}}
	}
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
		ID: id, Name: "edit_file", Type: "function",
		Arguments: json.RawMessage(fmt.Sprintf(`{"file_path":%q,"edits":[{"old_string":%q,"new_string":%q}]}`, file, old, new_)),
	}}
}
