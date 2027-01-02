package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/installid"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// roundLimitToolMsg builds a response pairing text with a glob tool call, the
// scripted round shape the MaxToolRoundsPerInput tests loop on.
func roundLimitToolMsg(id, text string) llm.Response {
	call := llm.ToolCallData{
		ID:        id,
		Name:      "glob",
		Arguments: json.RawMessage(`{"pattern":"*.go","path":"."}`),
		Type:      "function",
	}
	return llm.Response{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: text},
				{Kind: llm.ContentToolCall, ToolCall: &call},
			},
		},
	}
}

// roundLimitToolCallMsg is roundLimitToolMsg without the text part.
func roundLimitToolCallMsg(id string) llm.Response {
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

// newRoundLimitSession builds a session over a scripted openai adapter with
// MaxToolRoundsPerInput set to rounds.
func newRoundLimitSession(t *testing.T, rounds int, f *fakeAdapter) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(f)
	return newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{MaxToolRoundsPerInput: rounds}))
}

func TestSession_MaxToolRoundsPerInput_StopsLoop(t *testing.T) {
	t.Parallel()
	toolMsg := func(id string) llm.Response { return roundLimitToolMsg(id, "partial "+id) }

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return toolMsg("1") }, func(req llm.Request) llm.Response { return toolMsg("2") })
	sess := newRoundLimitSession(t, 2, f)
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "loop", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 2, true)
	if out != "partial 2" {
		t.Fatalf("round limit output = %q, want final assistant text %q", out, "partial 2")
	}
	sess.Close()

	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests: got %d want 2", got)
	}
}

func TestSession_MaxToolRoundsPerInput_EmitsTurnLimitEvent(t *testing.T) {
	t.Parallel()
	toolMsg := roundLimitToolCallMsg

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return toolMsg("1") }, func(req llm.Request) llm.Response { return toolMsg("2") })
	sess := newRoundLimitSession(t, 2, f)
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "loop", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 2, true)
	sess.Close()

	turnLimit := false
	for ev := range sess.Events() {
		if ev.Kind == events.EventTurnLimit {
			turnLimit = true
			if d, ok := ev.Data.(events.TurnLimitData); !ok || d.MaxToolRoundsPerInput != 2 {
				t.Fatalf("expected max_tool_rounds_per_input=2 in event data, got %v", ev.Data)
			}
		}
	}
	if !turnLimit {
		t.Fatalf("expected TURN_LIMIT event when round limit reached")
	}
}

func TestSession_MaxToolRoundsPerInput_NegativeMeansUnlimited(t *testing.T) {
	t.Parallel()
	toolMsg := roundLimitToolCallMsg

	// 3 rounds of tool calls, then fall through to fakeAdapter's default "done" response.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return toolMsg("1") }, func(req llm.Request) llm.Response { return toolMsg("2") }, func(req llm.Request) llm.Response { return toolMsg("3") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	sess := newRoundLimitSession(t, -1, f)
	ctx := tripwireCtx(t)
	result, err := sess.ProcessInput(ctx, "do stuff", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sess.Close()

	if result != "done" {
		t.Fatalf("expected result 'done', got %q", result)
	}
	// 4 total LLM calls: 3 tool rounds + 1 final communicate call.
	if got := len(f.Requests()); got != 4 {
		t.Fatalf("expected 4 LLM requests, got %d", got)
	}
}

func TestSessionConfig_ApplyDefaults_MaxToolRounds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input int
		want  int
	}{
		{"zero defaults to unlimited", 0, -1},
		{"positive preserved", 50, 50},
		{"negative preserved (unlimited)", -1, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := SessionConfig{MaxToolRoundsPerInput: tt.input}
			cfg.applyDefaults()
			if cfg.MaxToolRoundsPerInput != tt.want {
				t.Fatalf("MaxToolRoundsPerInput: got %d, want %d", cfg.MaxToolRoundsPerInput, tt.want)
			}
		})
	}
}

func TestSession_LifecycleEvents_BracketSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	sess.Close()

	var kinds []events.EventKind
	for ev := range sess.Events() {
		kinds = append(kinds, ev.Kind)
	}
	if len(kinds) < 2 {
		t.Fatalf("expected at least 2 events, got %v", kinds)
	}
	if kinds[0] != events.EventSessionStart {
		t.Fatalf("first event: got %q want %q (kinds=%v)", kinds[0], events.EventSessionStart, kinds)
	}
	if kinds[len(kinds)-1] != events.EventSessionEnd {
		t.Fatalf("last event: got %q want %q (kinds=%v)", kinds[len(kinds)-1], events.EventSessionEnd, kinds)
	}
}

func TestSession_EventSystem_NaturalCompletion_EmitsUserAndAssistantTextEventsInOrder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("hello") }))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	if out, err := sess.ProcessInput(ctx, "hi", nil); err != nil || strings.TrimSpace(out) != "hello" {
		t.Fatalf("ProcessInput: out=%q err=%v", out, err)
	}
	sess.Close()

	var kinds []events.EventKind
	for ev := range sess.Events() {
		kinds = append(kinds, ev.Kind)
	}

	// Assert ordered subsequence.
	want := []events.EventKind{
		events.EventSessionStart,
		events.EventUserInput,
		events.EventAssistantTextStart,
		events.EventAssistantTextEnd,
		events.EventToolCallStart,
		events.EventCommunicate,
		events.EventToolCallEnd,
		events.EventSessionEnd,
	}
	at := 0
	for _, k := range kinds {
		if at < len(want) && k == want[at] {
			at++
		}
	}
	if at != len(want) {
		t.Fatalf("event order missing; got kinds=%v want subsequence=%v", kinds, want)
	}
}

func TestSession_EventSystem_UserInputCarriesTurnIndex(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok-1") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok-2") }))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessID := sess.ID()
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "first", nil); err != nil {
		t.Fatalf("ProcessInput #1: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("ProcessInput #2: %v", err)
	}
	sess.Close()

	var emittedTurns []int
	for ev := range sess.Events() {
		if ev.Kind != events.EventUserInput {
			continue
		}
		d, ok := ev.Data.(events.UserInputData)
		if !ok {
			t.Fatalf("USER_INPUT data type: %T", ev.Data)
		}
		if d.Turn <= 0 {
			t.Fatalf("USER_INPUT.Turn = %d, want > 0", d.Turn)
		}
		emittedTurns = append(emittedTurns, d.Turn)
	}
	if len(emittedTurns) != 2 {
		t.Fatalf("expected 2 USER_INPUT events, got %d (turns=%v)", len(emittedTurns), emittedTurns)
	}

	tpath := schema.SessionTranscriptPath(dir, sessID)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	var transcriptTurns []int
	for i, e := range entries {
		if e.Turn.Kind == schema.TurnUserInput {
			transcriptTurns = append(transcriptTurns, i+1)
		}
	}
	if !reflect.DeepEqual(emittedTurns, transcriptTurns) {
		t.Fatalf("emitted USER_INPUT turns %v != transcript USER_INPUT entry indices %v", emittedTurns, transcriptTurns)
	}
}

func TestSession_EventSystem_ToolCall_EmitsStartDeltaEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "write_file",
		Arguments: json.RawMessage(`{"file_path":"a.txt","content":"hello"}`),
		Type:      "function",
	}
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}}}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	if out, err := sess.ProcessInput(ctx, "write", nil); err != nil || strings.TrimSpace(out) != "ok" {
		t.Fatalf("ProcessInput: out=%q err=%v", out, err)
	}
	sess.Close()

	seenStart := false
	seenDelta := false
	seenEnd := false
	for ev := range sess.Events() {
		switch d := ev.Data.(type) {
		case events.ToolCallStartData:
			if d.CallID != "c1" || d.ToolName != "write_file" {
				continue
			}
			seenStart = true
		case events.ToolCallOutputDeltaData:
			if d.CallID != "c1" {
				continue
			}
			seenDelta = true
			if !seenStart || seenEnd {
				t.Fatalf("TOOL_CALL_OUTPUT_DELTA ordering violated (start=%t end=%t)", seenStart, seenEnd)
			}
		case events.ToolCallEndData:
			if d.CallID != "c1" {
				continue
			}
			seenEnd = true
			if !seenStart {
				t.Fatalf("TOOL_CALL_END before TOOL_CALL_START")
			}
		}
	}
	if !seenStart || !seenDelta || !seenEnd {
		t.Fatalf("expected TOOL_CALL_START/DELTA/END, got start=%t delta=%t end=%t", seenStart, seenDelta, seenEnd)
	}
}

func TestSession_MaxTurns_StopsAcrossInputsAndEmitsEvent(t *testing.T) {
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
	ctx := tripwireCtx(t)

	// First input should succeed (turn 1 of 1).
	_, err = sess.ProcessInput(ctx, "first input", nil)
	if err != nil {
		t.Fatalf("expected first input to succeed, got %v", err)
	}

	// Second input should hit the turn limit and return typed exhaustion.
	_, err = sess.ProcessInput(ctx, "second input", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
	sess.Close()

	turnLimit := false
	for ev := range sess.Events() {
		if ev.Kind == events.EventTurnLimit {
			turnLimit = true
		}
	}
	if !turnLimit {
		t.Fatalf("expected TURN_LIMIT event")
	}
}

func TestSession_MultipleSequentialInputs_Work(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("first") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("second") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	if out, err := sess.ProcessInput(ctx, "one", nil); err != nil || strings.TrimSpace(out) != "first" {
		t.Fatalf("first: out=%q err=%v", out, err)
	}
	if out, err := sess.ProcessInput(ctx, "two", nil); err != nil || strings.TrimSpace(out) != "second" {
		t.Fatalf("second: out=%q err=%v", out, err)
	}
	sess.Close()

	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests: got %d want 2", got)
	}
}

func TestSession_Steer_IsInjectedAfterCurrentToolRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	started := make(chan struct{}, 1)
	release := make(chan struct{})

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		found := false
		for _, m := range req.Messages {
			if m.Role == llm.RoleUser && strings.Contains(m.Text(), "steer: do X") {
				found = true
			}
		}
		if !found {
			return agenttest.FinalResponse("missing steering")
		}
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "slow", Description: "Wait for release or cancellation while steering is queued."},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			_ = args
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "ok", nil
			}
		},
	})

	ctx := tripwireCtx(t)

	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := sess.ProcessInput(ctx, "run", nil)
		done <- result{out: out, err: err}
	}()

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for tool to start")
	}
	sess.Steer("steer: do X")
	close(release)

	r := <-done
	if r.err != nil {
		t.Fatalf("ProcessInput: %v", r.err)
	}
	if strings.TrimSpace(r.out) != "ok" {
		t.Fatalf("out: %q", r.out)
	}

	// Spec: steering messages appear as SteeringTurn in history (converted to user-role messages for the LLM).
	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	foundSteering := false
	for _, tr := range turns {
		if tr.Kind == schema.TurnSteering && tr.Message.Role == llm.RoleUser && strings.Contains(tr.Message.Text(), "steer: do X") {
			foundSteering = true
		}
	}
	if !foundSteering {
		t.Fatalf("expected steering turn in history; got %+v", turns)
	}
	sess.Close()

	toolEndIdx := -1
	steerIdx := -1
	i := 0
	for ev := range sess.Events() {
		switch d := ev.Data.(type) {
		case events.ToolCallEndData:
			if d.ToolName == "slow" {
				toolEndIdx = i
			}
		case events.SteeringInjectedData:
			if d.Text != "steer: do X" {
				t.Fatalf("STEERING_INJECTED data: %+v", ev.Data)
			}
			steerIdx = i
		}
		i++
	}
	if toolEndIdx == -1 {
		t.Fatalf("expected TOOL_CALL_END event")
	}
	if steerIdx == -1 {
		t.Fatalf("expected STEERING_INJECTED event")
	}
	if steerIdx <= toolEndIdx {
		t.Fatalf("expected steering injection after tool round; TOOL_CALL_END=%d STEERING_INJECTED=%d", toolEndIdx, steerIdx)
	}
}

func TestSession_ReasoningEffort_PassedThroughAndCanChange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	started := make(chan struct{}, 1)
	release := make(chan struct{})

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "slow", Description: "Wait for release or cancellation while reasoning effort is changed."},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			_ = args
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "ok", nil
			}
		},
	})

	ctx := tripwireCtx(t)

	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(ctx, "run", nil)
		done <- err
	}()

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for tool to start")
	}
	sess.SetReasoningEffort("high")
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: got %d want 2", len(reqs))
	}
	if reqs[0].ReasoningEffort == nil || *reqs[0].ReasoningEffort != "low" {
		t.Fatalf("req1 reasoning_effort: %#v", reqs[0].ReasoningEffort)
	}
	if reqs[1].ReasoningEffort == nil || *reqs[1].ReasoningEffort != "high" {
		t.Fatalf("req2 reasoning_effort: %#v", reqs[1].ReasoningEffort)
	}
}

func TestSession_PopulatesModelRequestMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: stateDir,
		// forceRealIO: this test's contract includes the installation_id file
		// actually existing at StateDir on the real filesystem (asserted below);
		// the test-speed default resolves installID against an in-memory fs.
		testOnly: testConfig{forceRealIO: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	_, err = sess.ProcessInput(context.Background(), "run", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("requests: got 0 want at least 1")
	}
	req := reqs[0]
	if req.SessionID != sess.ID() {
		t.Fatalf("SessionID = %q, want %q", req.SessionID, sess.ID())
	}
	if req.ThreadID != sess.ID() {
		t.Fatalf("ThreadID = %q, want %q", req.ThreadID, sess.ID())
	}
	wantPromptCacheKey := "evener-session-" + sess.ID()
	if req.PromptCacheKey != wantPromptCacheKey {
		t.Fatalf("PromptCacheKey = %q, want %q", req.PromptCacheKey, wantPromptCacheKey)
	}
	if got := req.ClientMetadata[installid.CodexInstallationIDMetadataKey]; got == "" {
		t.Fatalf("client metadata missing %s: %#v", installid.CodexInstallationIDMetadataKey, req.ClientMetadata)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "installation_id")); err != nil {
		t.Fatalf("installation_id file: %v", err)
	}
}

func TestSession_RetainsEncryptedReasoningAcrossToolRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{
						Kind: llm.ContentThinking,
						Thinking: &llm.ThinkingData{
							EncryptedContent: "enc_reasoning_123",
						},
					},
					{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        "call_1",
							Name:      "noop",
							Arguments: json.RawMessage(`{}`),
						},
					},
				},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "noop", Description: "Return a successful result without performing any action."},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			_ = args
			return "ok", nil
		},
	})

	_, err := sess.ProcessInput(context.Background(), "run", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: got %d want 2", len(reqs))
	}
	for _, msg := range reqs[1].Messages {
		if msg.Role != llm.RoleAssistant {
			continue
		}
		for _, part := range msg.Content {
			if part.Kind == llm.ContentThinking && part.Thinking != nil && part.Thinking.EncryptedContent == "enc_reasoning_123" {
				return
			}
		}
	}
	t.Fatalf("second request missing encrypted reasoning in history: %#v", reqs[1].Messages)
}

func TestSession_ContextWindowAwareness_DoesNotWarnUnderThreshold(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("tiny", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(withContextWindow(namedInstanceProfile("tiny", "openai", "m"), 1_000_000)), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, strings.Repeat("a", 40), nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	warned := false
	for ev := range sess.Events() {
		if ev.Kind == events.EventWarning {
			warned = true
		}
	}
	if warned {
		t.Fatalf("did not expect WARNING event")
	}
}

func TestSession_ContextWindowAwareness_DoesNotWarnForLargeImageBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("tiny", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(withContextWindow(namedInstanceProfile("tiny", "openai", "m"), 262_144)), withDir(dir), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "describe this image", []ImageAttachment{{
		MediaType: "image/png",
		Data:      bytes.Repeat([]byte{0x89}, 1_500_000),
	}})
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.WarningData); ok && d.Code == events.WarningCodeContextBudget {
			t.Fatalf("did not expect context-window warning: %q", d.Message)
		}
	}
}

// TestSession_AbortSignal_KeepsSessionAliveAndEmitsInterruptedSessionEnd
// asserts the kata 0ax1 semantics: aborting an in-flight turn cancels the
// current LLM/tool round but leaves the session in IDLE so the caller can
// immediately submit a follow-up. SESSION_END must fire with reason
// "interrupted" and Interrupted=true so consumers can render the turn as
// canceled while the thread status returns to idle.
func TestSession_AbortSignal_KeepsSessionAliveAndEmitsInterruptedSessionEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	started := make(chan struct{}, 1)

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
				},
			},
		}
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "slow", Description: "Wait for cancellation to exercise turn interruption."},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			_ = args
			started <- struct{}{}
			<-ctx.Done()
			return "", ctx.Err()
		},
	})

	// Per-turn cancel modeled on cmd/evener/serve.go: outer ctx stays alive,
	// only the turn ctx is cancelled.
	outerCtx := tripwireCtx(t)
	turnCtx, cancelTurn := context.WithCancel(outerCtx)

	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(turnCtx, "run", nil)
		done <- err
	}()

	select {
	case <-started:
	case <-outerCtx.Done():
		t.Fatalf("timed out waiting for tool to start")
	}
	cancelTurn()

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected abort error, got nil")
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("ProcessInput did not abort promptly")
	}

	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after abort: got %q want %q (session must stay alive)", got, SessionIdle)
	}

	// Drain events asynchronously so Close() can complete; we'll inspect
	// them after the session shuts down.
	var (
		evMu              sync.Mutex
		gotEnd            bool
		gotErr            bool
		gotToolEnd        bool
		gotSteering       bool
		sawInterruptedEnd bool
	)
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range sess.Events() {
			evMu.Lock()
			switch ev.Kind {
			case events.EventError:
				gotErr = true
			case events.EventSessionEnd:
				gotEnd = true
				if d, ok := ev.Data.(events.SessionEndData); ok && d.Interrupted && d.Reason == "interrupted" && d.State == string(SessionIdle) {
					sawInterruptedEnd = true
				}
			case events.EventToolCallEnd:
				gotToolEnd = true
			case events.EventSteeringInjected:
				gotSteering = true
			}
			evMu.Unlock()
		}
	}()

	sess.Close()
	<-evDone

	evMu.Lock()
	defer evMu.Unlock()
	if !gotEnd {
		t.Fatalf("expected SESSION_END event")
	}
	if !gotErr {
		t.Fatalf("expected ERROR event on abort signal")
	}
	if !gotToolEnd {
		t.Fatalf("expected TOOL_CALL_END event on abort signal")
	}
	if !sawInterruptedEnd {
		t.Fatalf("expected SESSION_END with Reason=interrupted, Interrupted=true, State=IDLE")
	}
	if !gotSteering {
		t.Fatalf("expected STEERING_INJECTED event for the interrupt transcript marker")
	}

	// The interrupt marker's SteeringKind must land on the
	// persisted schema.Turn itself, not only on the live SteeringInjectedData
	// event, so a reload labels it the same way the live transcript did.
	sess.mu.Lock()
	var sawInterruptedKind bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindInterrupted {
			sawInterruptedKind = true
		}
	}
	sess.mu.Unlock()
	if !sawInterruptedKind {
		t.Fatal("expected a TurnSteering turn with SteeringKind=interrupted")
	}
}

// TestSession_AbortThenFollowup verifies kata 0ax1's primary user-facing
// promise: after an interrupt the session is immediately ready to accept
// another ProcessInput, and that follow-up turn runs to completion.
func TestSession_AbortThenFollowup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	started := make(chan struct{}, 1)

	// Turn 1: model issues one tool call to "slow" (blocks on ctx).
	// Turn 2: model finishes with plain text.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("hello after interrupt")
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "slow", Description: "Wait for cancellation before the follow-up turn."},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			_ = args
			started <- struct{}{}
			<-ctx.Done()
			return "", ctx.Err()
		},
	})
	drainEvents(sess)
	defer sess.Close()

	outerCtx := tripwireCtx(t)

	// Turn 1: start and interrupt.
	turn1Ctx, cancel1 := context.WithCancel(outerCtx)
	done1 := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(turn1Ctx, "run the slow thing", nil)
		done1 <- err
	}()
	select {
	case <-started:
	case <-outerCtx.Done():
		t.Fatalf("turn 1: timed out waiting for tool to start")
	}
	cancel1()
	select {
	case err := <-done1:
		if err == nil {
			t.Fatalf("turn 1: expected abort error, got nil")
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("turn 1: ProcessInput did not abort promptly")
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after interrupt: got %q want %q", got, SessionIdle)
	}

	// Turn 2: follow-up runs to completion under a fresh per-turn ctx.
	turn2Ctx, cancel2 := context.WithCancel(outerCtx)
	defer cancel2()
	out, err := sess.ProcessInput(turn2Ctx, "what about now?", nil)
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !strings.Contains(out, "hello after interrupt") {
		t.Fatalf("turn 2 output: %q (want it to contain follow-up reply)", out)
	}
	// Turn 2 completes cleanly on a plain reply, so it rests idle.
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after turn 2: got %q want %q", got, SessionIdle)
	}
}

func TestSession_AbortDrainsQueuedInputWithFreshContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	started := make(chan struct{}, 1)

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("queued turn completed")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "slow", Description: "Wait for cancellation before queued input is drained."},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			_ = args
			started <- struct{}{}
			<-ctx.Done()
			return "", ctx.Err()
		},
	})
	var (
		evMu     sync.Mutex
		endKinds []string
	)
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range sess.Events() {
			if ev.Kind == events.EventSessionEnd {
				if d, ok := ev.Data.(events.SessionEndData); ok {
					evMu.Lock()
					endKinds = append(endKinds, d.Reason)
					evMu.Unlock()
				}
			}
		}
	}()

	outerCtx := tripwireCtx(t)
	turnCtx, cancelTurn := context.WithCancel(outerCtx)
	turnCtx = WithQueuedInputDrainOnInterrupt(turnCtx, outerCtx)
	done := make(chan struct {
		out string
		err error
	}, 1)
	go func() {
		out, err := sess.ProcessInput(turnCtx, "run the slow thing", nil)
		done <- struct {
			out string
			err error
		}{out: out, err: err}
	}()

	select {
	case <-started:
	case <-outerCtx.Done():
		t.Fatalf("timed out waiting for tool to start")
	}
	if err := sess.Enqueue(context.Background(), "queued after interrupt"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cancelTurn()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("ProcessInput: %v", got.err)
		}
		if !strings.Contains(got.out, "queued turn completed") {
			t.Fatalf("ProcessInput output=%q, want queued turn completion", got.out)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("ProcessInput did not drain queued input after interrupt")
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after interrupted drain=%d, want 0", depth)
	}
	sess.Close()
	<-evDone
	evMu.Lock()
	defer evMu.Unlock()
	if len(endKinds) < 2 || endKinds[0] != "interrupted" || endKinds[1] != "input_complete" {
		t.Fatalf("SESSION_END reasons=%v, want interrupted then input_complete", endKinds)
	}
}

func TestSession_AbortErrorDrainsQueuedInputWithFreshContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	started := make(chan struct{}, 1)
	releaseAbort := make(chan struct{})

	c.Register(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			started <- struct{}{}
			<-releaseAbort
			return llm.Response{}, llm.NewAbortError("user canceled", nil)
		},
		func(req llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("queued turn completed after abort error"), nil
		},
	}))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	drainEvents(sess)
	defer sess.Close()

	outerCtx := tripwireCtx(t)
	turnCtx, cancelTurn := context.WithCancel(outerCtx)
	turnCtx = WithQueuedInputDrainOnInterrupt(turnCtx, outerCtx)
	done := make(chan struct {
		out string
		err error
	}, 1)
	go func() {
		out, err := sess.ProcessInput(turnCtx, "run the slow thing", nil)
		done <- struct {
			out string
			err error
		}{out: out, err: err}
	}()

	select {
	case <-started:
	case <-outerCtx.Done():
		t.Fatalf("timed out waiting for model call to start")
	}
	if err := sess.Enqueue(context.Background(), "queued after abort error"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	cancelTurn()
	close(releaseAbort)

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("ProcessInput: %v", got.err)
		}
		if !strings.Contains(got.out, "queued turn completed after abort error") {
			t.Fatalf("ProcessInput output=%q, want queued abort-error turn completion", got.out)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("ProcessInput did not drain queued input after abort error")
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after abort-error drain=%d, want 0", depth)
	}
}

func TestQueuedInputDrainRootAcceptsAbortErrorForCanceledMarkedTurn(t *testing.T) {
	t.Parallel()
	rootCtx := t.Context()
	turnCtx, cancelTurn := context.WithCancel(rootCtx)
	markedCtx := WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx)
	cancelTurn()

	cfg, ok := interruptDrainConfig(markedCtx, llm.NewAbortError("user canceled", context.Canceled))
	if !ok {
		t.Fatal("interruptDrainConfig rejected AbortError from canceled marked turn")
	}
	if got := cfg.nextTurnContext(); got != rootCtx {
		t.Fatal("nextTurnContext did not return the root context")
	}
}

// Regression (honest-Unwrap asymmetry): an *AbortError now satisfies
// errors.Is(_, context.Canceled), but it must still drain queued input ONLY when
// THIS turn's context was the one canceled — not when an abort surfaced from a
// sub-operation while the turn is still live.
func TestQueuedInputDrainRejectsAbortErrorWhenTurnLive(t *testing.T) {
	t.Parallel()
	rootCtx := t.Context()
	turnCtx, cancelTurn := context.WithCancel(rootCtx)
	defer cancelTurn()
	markedCtx := WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx)
	// Do NOT cancel the turn: markedCtx.Err() == nil.

	if _, ok := interruptDrainConfig(markedCtx, llm.NewAbortError("subop canceled", context.Canceled)); ok {
		t.Fatal("drained on an AbortError while the turn ctx was still live; the raw-Canceled-vs-AbortError asymmetry collapsed")
	}
}

// Regression (honest-Unwrap): a typed RequestTimeoutError now unwraps to
// context.DeadlineExceeded, but while the turn ctx is still alive it is a
// retryable adapter-level timeout, NOT the turn being interrupted.
func TestIsTurnCancellation_LiveTimeoutIsNotCancellation(t *testing.T) {
	t.Parallel()
	ctx := context.Background() // live: ctx.Err() == nil

	timeout := llm.WrapContextError("openai", context.DeadlineExceeded)
	if isTurnCancellation(ctx, timeout) {
		t.Fatal("classified a live-ctx RequestTimeoutError as a cancellation")
	}
	if abort := llm.WrapContextError("openai", context.Canceled); !isTurnCancellation(ctx, abort) {
		t.Fatal("failed to classify an AbortError as a cancellation")
	}
	if !isTurnCancellation(ctx, context.DeadlineExceeded) {
		t.Fatal("failed to classify a bare DeadlineExceeded as a cancellation")
	}
}

func TestQueuedInputDrainContextUsesFreshCancelableTurnContext(t *testing.T) {
	t.Parallel()
	rootCtx := t.Context()
	turnCtx, cancelTurn := context.WithCancel(rootCtx)
	var cancelDrain context.CancelFunc
	markedCtx := WithQueuedInputDrainOnInterruptHandler(turnCtx, rootCtx, func(root context.Context) (context.Context, context.CancelFunc) {
		drainCtx, cancel := context.WithCancel(root)
		cancelDrain = cancel
		return drainCtx, cancel
	})
	cancelTurn()

	cfg, ok := interruptDrainConfig(markedCtx, context.Canceled)
	if !ok {
		t.Fatal("interruptDrainConfig rejected canceled marked turn")
	}
	got := cfg.nextTurnContext()
	if got == rootCtx {
		t.Fatal("nextTurnContext returned root context, want fresh turn context")
	}
	if got.Err() != nil {
		t.Fatalf("fresh drain context is already canceled: %v", got.Err())
	}
	cancelDrain()
	if !errors.Is(got.Err(), context.Canceled) {
		t.Fatalf("fresh drain context err=%v, want context.Canceled after cancelDrain", got.Err())
	}
}

func TestSession_CustomToolRegistration_OverridesExistingTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	// Override a built-in tool implementation.
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "read_file",
			Description: "Return a fixed result to exercise overriding the built-in file reader.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
				"required":   []string{"file_path"},
			},
		},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			_ = args
			return "OVERRIDE", nil
		},
	}); err != nil {
		t.Fatalf("Register override: %v", err)
	}
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":"x"}`),
		Type:      "function",
	})
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Output)
	}
	if strings.TrimSpace(res.Output) != "OVERRIDE" {
		t.Fatalf("output: %q", res.Output)
	}
	sess.Close()
}

// driveTerminalProviderError builds a session over an adapter that fails every
// call with adapterErr, drives one input, and requires the call to fail, the
// shared shape of the terminal-provider-error tests below. The session is left
// open for the caller's state assertions and event drain.
func driveTerminalProviderError(t *testing.T, adapterErr error, noRetry bool) (*errAdapter, *Session) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	a := &errAdapter{name: "openai", err: adapterErr}
	c.Register(a)
	cfg := SessionConfig{}
	if noRetry {
		policy := llm.RetryPolicy{MaxRetries: 0}
		cfg.LLMRetryPolicy = &policy
	}
	sess := newSession(t, withClient(c), withDir(dir), withConfig(cfg))
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatalf("expected error")
	}
	return a, sess
}

func TestSession_AuthenticationError_LeavesSessionIdle(t *testing.T) {
	t.Parallel()
	a, sess := driveTerminalProviderError(t, llm.ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil), false)

	// Terminal provider errors settle the session at idle, still open, so the
	// operator can fix credentials and continue in place.
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after authentication error = %q, want %q", got, SessionIdle)
	}
	if a.calls != 1 {
		t.Fatalf("adapter calls: got %d want 1", a.calls)
	}
	sess.Close()

	gotEnd := false
	for ev := range sess.Events() {
		if ev.Kind == events.EventSessionEnd {
			gotEnd = true
		}
	}
	if !gotEnd {
		t.Fatalf("expected SESSION_END event")
	}
}

func TestSession_ContextLengthError_EmitsWarningAndLeavesSessionIdle(t *testing.T) {
	t.Parallel()
	_, sess := driveTerminalProviderError(t, llm.ErrorFromHTTPStatus("openai", 413, "too large", nil, nil), false)

	// Terminal provider errors settle the session at idle, still open.
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after context length error = %q, want %q", got, SessionIdle)
	}
	sess.Close()

	warn := false
	end := false
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.WarningData); ok && strings.Contains(d.Message, "Context length") {
			if d.Source != "provider" || d.Title != "Provider error" {
				t.Fatalf("warning diagnostic=%+v", d)
			}
			warn = true
		}
		if ev.Kind == events.EventSessionEnd {
			end = true
		}
	}
	if !warn {
		t.Fatalf("expected WARNING event for context length overflow")
	}
	if !end {
		t.Fatalf("expected SESSION_END event")
	}
}

func TestSession_LLMError_EmitsErrorEvent(t *testing.T) {
	t.Parallel()
	_, sess := driveTerminalProviderError(t, llm.ErrorFromHTTPStatus("openai", 500, "boom", nil, nil), true)
	sess.Close()

	errEv := false
	for ev := range sess.Events() {
		if d, ok := ev.Data.(events.ErrorData); ok && strings.Contains(d.Error, "openai") {
			if d.Source != "provider" || d.Title != "Provider error" {
				t.Fatalf("error diagnostic=%+v", d)
			}
			errEv = true
		}
	}
	if !errEv {
		t.Fatalf("expected ERROR event")
	}
}

func TestSession_ConfigurationError_EmitsEvenerDiagnosticEvent(t *testing.T) {
	t.Parallel()
	_, sess := driveTerminalProviderError(t, &llm.ConfigurationError{Message: "unknown provider: openrouter"}, true)
	sess.Close()

	for ev := range sess.Events() {
		d, ok := ev.Data.(events.ErrorData)
		if !ok {
			continue
		}
		if d.Source != "evener" || d.Title != "Evener configuration error" {
			t.Fatalf("error diagnostic=%+v", d)
		}
		return
	}
	t.Fatalf("expected ERROR event")
}

func TestSession_RuntimeError_EmitsEvenerDiagnosticEvent(t *testing.T) {
	t.Parallel()
	_, sess := driveTerminalProviderError(t, errors.New("session runtime exploded"), true)
	sess.Close()

	for ev := range sess.Events() {
		d, ok := ev.Data.(events.ErrorData)
		if !ok {
			continue
		}
		if d.Source != "evener" || d.Title != "Evener error" {
			t.Fatalf("error diagnostic=%+v", d)
		}
		return
	}
	t.Fatalf("expected ERROR event")
}

func TestSession_LLMTransientErrors_RetryWithBackoff(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	ad := &flaky429Adapter{name: "openai", failCount: 2}
	c.Register(ad)

	var sleeps []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		_ = ctx
		sleeps = append(sleeps, d)
		return nil
	}

	policy := llm.RetryPolicy{
		MaxRetries:        5,
		BaseDelay:         1 * time.Millisecond,
		MaxDelay:          1 * time.Second,
		BackoffMultiplier: 2.0,
		Jitter:            false,
	}

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       sleep,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()

	if got, want := ad.calls, 3; got != want {
		t.Fatalf("adapter calls: got %d want %d", got, want)
	}
	if got, want := len(sleeps), 2; got != want {
		t.Fatalf("sleep calls: got %d want %d (%v)", got, want, sleeps)
	}
	if sleeps[0] != 1*time.Millisecond {
		t.Fatalf("sleep[0]: got %s want %s", sleeps[0], 1*time.Millisecond)
	}
	if sleeps[1] != 2*time.Millisecond {
		t.Fatalf("sleep[1]: got %s want %s", sleeps[1], 2*time.Millisecond)
	}
}

func TestSession_EndTurnQuestionAllowsNextInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	f := newFakeAdapter("openai", askAwaitingResponse, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCallArgs("msg2", map[string]any{
			"next":    "send_and_end_turn",
			"content": "Done writing Go code.",
		}))
	})
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// First input: a question that needs a response -> AWAITING (output, no
	// autonomy in flight)
	_, err = sess.ProcessInput(ctx, "write code", nil)
	if err != nil {
		t.Fatalf("ProcessInput #1: %v", err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after question: got %q want %q", got, SessionAwaiting)
	}

	// Second input: AWAITING -> PROCESSING -> IDLE (awaiting must accept the
	// next ProcessInput just like idle does; the plain reply rests idle).
	_, err = sess.ProcessInput(ctx, "Go", nil)
	if err != nil {
		t.Fatalf("ProcessInput #2: %v", err)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after answer: got %q want %q", got, SessionIdle)
	}
	sess.Close()
}

// WS2b: MaxTurns → IDLE transition
func TestSession_MaxTurns_SetsStateToIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("ok"), Finish: llm.FinishReason{Reason: "stop"}})
	}))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{MaxTurns: 1})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx := context.Background()
	// First input succeeds (turn 1 of 1).
	_, err = sess.ProcessInput(ctx, "first", nil)
	if err != nil {
		t.Fatalf("first input: %v", err)
	}

	// Second input hits the configured turn limit.
	_, err = sess.ProcessInput(ctx, "second", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)

	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after MaxTurns: got %q want %q", got, SessionIdle)
	}
	sess.Close()
}

// WS2c: SESSION_END after process_input
func TestSession_SessionEnd_AfterProcessInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("hello"), Finish: llm.FinishReason{Reason: "stop"}})
	}))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var evs []events.SessionEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			evs = append(evs, ev)
		}
	}()

	ctx := context.Background()
	_, err = sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// After ProcessInput returns, exactly one SESSION_END with reason "input_complete" should be emitted.
	// Close() must not emit a second SESSION_END (dedup via sessionEndEmitted flag).
	sess.Close()
	<-done

	endCount := 0
	var inputCompleteEnd bool
	for _, ev := range evs {
		if d, ok := ev.Data.(events.SessionEndData); ok {
			endCount++
			if d.Reason == "input_complete" {
				inputCompleteEnd = true
			}
		}
	}
	if !inputCompleteEnd {
		t.Fatalf("expected SESSION_END with reason=input_complete")
	}
	if endCount != 1 {
		t.Fatalf("expected exactly 1 SESSION_END event, got %d", endCount)
	}
}

type errAdapter struct {
	name  string
	err   error
	calls int
}

func (a *errAdapter) Name() string { return a.name }
func (a *errAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	_ = req
	a.calls++
	return llm.Response{}, a.err
}
func (a *errAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

type flaky429Adapter struct {
	name      string
	failCount int
	calls     int
}

func (a *flaky429Adapter) Name() string { return a.name }
func (a *flaky429Adapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	_ = req
	a.calls++
	if a.calls <= a.failCount {
		return llm.Response{}, llm.ErrorFromHTTPStatus(a.name, 429, "rate limited", nil, nil)
	}
	return agenttest.FinalResponse("ok"), nil
}
func (a *flaky429Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

type captureEnv struct {
	wd string

	mu        sync.Mutex
	lastCmd   string
	lastTOms  int
	lastWdArg string
	calls     []captureCall // all ExecCommand invocations
}

type captureCall struct {
	Command   string
	TimeoutMS int
	WorkDir   string
}

func (e *captureEnv) Initialize() error { return nil }
func (e *captureEnv) Cleanup()          {}

func (e *captureEnv) WorkingDirectory() string { return e.wd }
func (e *captureEnv) Platform() string         { return "linux" }
func (e *captureEnv) OSVersion() string        { return "test" }

func (e *captureEnv) ReadFile(path string, offsetLine *int, limitLines *int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *captureEnv) WriteFile(path string, content string) (string, error) {
	return "", errors.New("not implemented")
}
func (e *captureEnv) EditFile(path string, oldString string, newString string, replaceAll bool) (string, error) {
	return "", errors.New("not implemented")
}
func (e *captureEnv) FileExists(path string) bool { return false }
func (e *captureEnv) Glob(_ context.Context, pattern string, basePath string, includeIgnored ...bool) ([]string, error) {
	return nil, errors.New("not implemented")
}
func (e *captureEnv) Grep(ctx context.Context, pattern string, path string, globFilter string, caseInsensitive bool, maxResults int, outputMode string, contextLines ...int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *captureEnv) ListDirectory(path string, depth int) ([]execenv.DirEntry, error) {
	return nil, errors.New("not implemented")
}
func (e *captureEnv) ExecCommand(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (execenv.ExecResult, error) {
	_ = ctx
	_ = envVars
	e.mu.Lock()
	e.lastCmd = command
	e.lastTOms = timeoutMS
	e.lastWdArg = workingDir
	e.calls = append(e.calls, captureCall{Command: command, TimeoutMS: timeoutMS, WorkDir: workingDir})
	e.mu.Unlock()
	return execenv.ExecResult{Stdout: "ok", Stderr: "", ExitCode: 0, TimedOut: false, DurationMS: 1}, nil
}

func (e *captureEnv) LastTimeoutMS() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastTOms
}

// TimeoutForCommand returns the timeout used for the first ExecCommand call matching cmd.
func (e *captureEnv) TimeoutForCommand(cmd string) (int, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.calls {
		if strings.Contains(c.Command, cmd) {
			return c.TimeoutMS, true
		}
	}
	return 0, false
}

type timeoutEnv struct {
	wd string
}

func (e *timeoutEnv) Initialize() error { return nil }
func (e *timeoutEnv) Cleanup()          {}

func (e *timeoutEnv) WorkingDirectory() string { return e.wd }
func (e *timeoutEnv) Platform() string         { return "linux" }
func (e *timeoutEnv) OSVersion() string        { return "test" }
func (e *timeoutEnv) ReadFile(path string, offsetLine *int, limitLines *int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *timeoutEnv) WriteFile(path string, content string) (string, error) {
	return "", errors.New("not implemented")
}
func (e *timeoutEnv) EditFile(path string, oldString string, newString string, replaceAll bool) (string, error) {
	return "", errors.New("not implemented")
}
func (e *timeoutEnv) FileExists(path string) bool { return false }
func (e *timeoutEnv) Glob(_ context.Context, pattern string, basePath string, includeIgnored ...bool) ([]string, error) {
	return nil, errors.New("not implemented")
}
func (e *timeoutEnv) Grep(ctx context.Context, pattern string, path string, globFilter string, caseInsensitive bool, maxResults int, outputMode string, contextLines ...int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *timeoutEnv) ListDirectory(path string, depth int) ([]execenv.DirEntry, error) {
	return nil, errors.New("not implemented")
}
func (e *timeoutEnv) ExecCommand(ctx context.Context, command string, timeoutMS int, workingDir string, envVars map[string]string) (execenv.ExecResult, error) {
	_ = ctx
	_ = workingDir
	_ = envVars
	// Pretend git isn't available for this environment (session snapshot + doc discovery fall back cleanly).
	if strings.HasPrefix(strings.TrimSpace(command), "git ") {
		return execenv.ExecResult{ExitCode: 1}, errors.New("not a git repo")
	}
	return execenv.ExecResult{
		Stdout:     "partial output\n",
		Stderr:     "",
		ExitCode:   124,
		TimedOut:   true,
		DurationMS: int64(timeoutMS),
	}, context.DeadlineExceeded
}

func registerProbeTool(t *testing.T, sess *Session, counter *atomic.Int32) {
	t.Helper()
	err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "probe_tool",
			Description: "test probe tool",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			counter.Add(1)
			return "executed", nil
		},
	})
	if err != nil {
		t.Fatalf("registerProbeTool: %v", err)
	}
}

func TestSessionGoogleSettlement_NonAuthorizingStatusesSuppressToolsAndSettleOnce(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		finish llm.FinishReason
	}{
		{name: "incomplete", finish: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}},
		{name: "budget_exceeded", finish: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "budget_exceeded"}},
		{name: "requires_continuation", finish: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "requires_continuation"}},
		{name: "cancelled", finish: llm.FinishReason{Reason: llm.FinishReasonOther, Raw: "cancelled"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			interactionID := "int_" + tc.name + "_123"
			var modelCalls atomic.Int32
			var toolCalls atomic.Int32

			fa := newFakeAdapter("google", func(req llm.Request) llm.Response {
				modelCalls.Add(1)
				return llm.Response{
					ID:    interactionID,
					Model: "gemini-3-pro",
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{
								GoogleInteraction: true,
								GoogleInstance:    "google",
								GoogleModel:       "gemini-3-pro",
								Signature:         "sig_partial_" + tc.name,
								Summary:           []string{"partial reasoning"},
							}},
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
								ID:        "call_probe_1",
								Name:      "probe_tool",
								Arguments: json.RawMessage(`{}`),
								Type:      "function",
							}},
						},
					},
					Finish: tc.finish,
				}
			})

			c := llm.NewClient()
			c.Register(fa)
			sess, err := NewSession(c, withTestSessionNamer(c, newGeminiProfile("gemini-3-pro")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
				StateDir: stateDir,
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()
			registerProbeTool(t, sess, &toolCalls)

			var collected []events.SessionEvent
			doneDrain := make(chan struct{})
			go func() {
				defer close(doneDrain)
				for ev := range sess.Events() {
					collected = append(collected, ev)
				}
			}()

			_, runErr := sess.ProcessInput(context.Background(), "run tool", nil)
			if runErr == nil {
				t.Fatalf("expected non-nil error for non-authorizing status %q", tc.name)
			}
			if got := modelCalls.Load(); got != 1 {
				t.Fatalf("model calls = %d, want 1", got)
			}
			if got := toolCalls.Load(); got != 0 {
				t.Fatalf("tool handler calls = %d, want 0", got)
			}
			if got := sess.State(); got != SessionIdle {
				t.Fatalf("State = %q, want %q", got, SessionIdle)
			}
			if got := sess.WireState(); got != appwire.ThreadStatusSystemError {
				t.Fatalf("WireState = %q, want %q", got, appwire.ThreadStatusSystemError)
			}

			sess.Close()
			<-doneDrain

			// Verify EventError surfaced interaction ID and raw status.
			var sawError bool
			for _, ev := range collected {
				if ev.Kind == events.EventError {
					if data, ok := ev.Data.(events.ErrorData); ok {
						sawError = true
						if !strings.Contains(data.Error, interactionID) || !strings.Contains(data.Error, tc.finish.Raw) {
							t.Fatalf("EventError.Error = %q, want both %q and %q", data.Error, interactionID, tc.finish.Raw)
						}
					}
				}
			}
			if !sawError {
				t.Fatal("missing EventError on failure settlement")
			}

			// Verify .transcript.jsonl persisted TurnAssistant with surviving ContentThinking
			// (skipHistory=false even with empty text) and zero ContentToolCall parts, plus TurnFailure.
			entries := transcripttest.ReadPersistedEntries(t, stateDir, sess.ID())
			var sawAssistant, sawThinking, sawFailure bool
			for _, entry := range entries {
				switch entry.Turn.Kind {
				case schema.TurnAssistant:
					sawAssistant = true
					for _, p := range entry.Turn.Message.Content {
						if p.Kind == llm.ContentToolCall {
							t.Fatalf("persisted TurnAssistant still contained ContentToolCall: %+v", p.ToolCall)
						}
						if p.Kind == llm.ContentThinking && p.Thinking != nil && p.Thinking.Signature == "sig_partial_"+tc.name {
							sawThinking = true
						}
					}
				case schema.TurnFailure:
					sawFailure = true
					if entry.Turn.Error == nil || !strings.Contains(entry.Turn.Error.Message, interactionID) || !strings.Contains(entry.Turn.Error.Message, tc.finish.Raw) {
						t.Fatalf("TurnFailure = %+v, want interaction ID %q and status %q", entry.Turn.Error, interactionID, tc.finish.Raw)
					}
				}
			}
			if !sawAssistant || !sawThinking {
				t.Fatalf("surviving thinking not persisted in TurnAssistant: sawAssistant=%v sawThinking=%v", sawAssistant, sawThinking)
			}
			if !sawFailure {
				t.Fatal("missing TurnFailure in transcript")
			}
		})
	}
}

func TestSessionGoogleSettlement_ContentFilterSuppressesToolsAndFallsThroughToNoToolCalls(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	var modelCalls atomic.Int32
	var toolCalls atomic.Int32

	fa := newFakeAdapter("google",
		func(req llm.Request) llm.Response {
			modelCalls.Add(1)
			return llm.Response{
				ID:    "int_cf_1",
				Model: "gemini-3-pro",
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:        "call_cf_1",
							Name:      "probe_tool",
							Arguments: json.RawMessage(`{}`),
							Type:      "function",
						}},
					},
				},
				Finish: llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "safety"},
			}
		},
		func(req llm.Request) llm.Response {
			modelCalls.Add(1)
			return agenttest.CommunicateResponse(true, "recovered after content filter")
		},
	)

	c := llm.NewClient()
	c.Register(fa)
	sess, err := NewSession(c, withTestSessionNamer(c, newGeminiProfile("gemini-3-pro")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	eventsDone := captureSessionEvents(sess)
	registerProbeTool(t, sess, &toolCalls)

	out, runErr := sess.ProcessInput(context.Background(), "trigger safety", nil)
	sess.Close()
	captured := <-eventsDone
	if runErr != nil {
		t.Fatalf("ProcessInput: %v", runErr)
	}
	if out != "recovered after content filter" {
		t.Fatalf("output = %q, want recovered message", out)
	}
	if got := toolCalls.Load(); got != 0 {
		t.Fatalf("tool handler calls = %d, want 0", got)
	}
	if got := modelCalls.Load(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (fell through to no-tool-call recovery)", got)
	}
	if got := refusalWarnings(captured); len(got) != 0 {
		t.Fatalf("google content_filter emitted unexpected refusal warnings: %+v", got)
	}

	entries := transcripttest.ReadPersistedEntries(t, stateDir, sess.ID())
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			for _, p := range entry.Turn.Message.Content {
				if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.ID == "call_cf_1" {
					t.Fatal("content_filter response persisted suppressed ContentToolCall")
				}
			}
		}
	}
}

func TestSessionGoogleSettlement_StreamingResetsCommunicatePreviewOnNonAuthorizingStatus(t *testing.T) {
	t.Parallel()

	call := communicateCall("comm_preview_1", "partial message")
	client := llm.NewClient()
	client.Register(&streamingAdapter{
		name: "google",
		streamScript: func(st *llm.ChanStream) {
			st.Send(llm.StreamEvent{Type: llm.StreamEventStreamStart})
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}})
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: call.ID, Arguments: []byte(`{"message":"partial`)}})
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
			finish := llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}
			st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
		},
	})
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(client, withTestSessionNamer(client, newGeminiProfile("gemini-3-pro")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		LLMRetryPolicy: &policy,
		testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	recorder := startPreviewEventRecorder(sess)

	_, runErr := sess.ProcessInput(context.Background(), "stream incomplete", nil)
	if runErr == nil {
		t.Fatal("expected error for streamed incomplete Google status")
	}
	evs := recorder.stop(sess)

	var sawPreviewStart, sawPreviewReset bool
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventCommunicatePreviewStart:
			if d, ok := ev.Data.(events.CommunicatePreviewStartData); ok && d.CallID == call.ID {
				sawPreviewStart = true
			}
		case events.EventCommunicatePreviewReset:
			if d, ok := ev.Data.(events.CommunicatePreviewResetData); ok && d.CallID == call.ID {
				sawPreviewReset = true
			}
		case events.EventToolCallStart, events.EventToolCallEnd:
			t.Fatalf("unexpected tool execution event on incomplete status: %+v", ev)
		}
	}
	if !sawPreviewStart || !sawPreviewReset {
		t.Fatalf("expected streamed communicate preview start and reset, got start=%v reset=%v", sawPreviewStart, sawPreviewReset)
	}
}

// ── Site 2: registerCoreTools (no legacy web_search function tool) ────────

// webSearchIsWired reports whether registerCoreTools registers the web_search
// function tool for the given session.
func webSearchIsWired(t *testing.T, sess *Session) bool {
	t.Helper()
	reg := tool.NewRegistry()
	if err := registerCoreTools(reg, sess); err != nil {
		t.Fatalf("registerCoreTools: %v", err)
	}
	return reg.Get("web_search") != nil
}

// TestWebSearchToolAbsentForANamedGoogleInstance verifies that even a named
// google instance with WebSearch enabled never gets a client-side web_search
// function tool registered.
func TestWebSearchToolAbsentForANamedGoogleInstance(t *testing.T) {
	t.Parallel()
	renamedGemini := withWebSearch(namedInstanceProfile("myai", "google", "gemini-2.5-pro"), true)

	dir := t.TempDir()
	sess := &Session{
		profile: renamedGemini,
		env:     execenv.NewLocalExecutionEnvironment(dir),
	}

	if webSearchIsWired(t, sess) {
		t.Fatalf("web_search unexpectedly registered by registerCoreTools for renamed google instance (protocol %q)",
			renamedGemini.Protocol())
	}
}

// TestWebSearchToolAbsentForTheGoogleInstance verifies the baseline google
// instance does not register web_search.
func TestWebSearchToolAbsentForTheGoogleInstance(t *testing.T) {
	t.Parallel()
	geminiProfile := withWebSearch(newGeminiProfile("gemini-2.5-pro"), true)

	dir := t.TempDir()
	sess := &Session{
		profile: geminiProfile,
		env:     execenv.NewLocalExecutionEnvironment(dir),
	}

	if webSearchIsWired(t, sess) {
		t.Fatalf("web_search unexpectedly registered by registerCoreTools for gemini profile (protocol %q)",
			geminiProfile.Protocol())
	}
}

// TestWebSearchToolAbsentWhenTheRowServesNone verifies no web_search tool is registered.
func TestWebSearchToolAbsentWhenTheRowServesNone(t *testing.T) {
	t.Parallel()
	profile := withWebSearch(newGeminiProfile("gemini-2.5-pro"), false)
	if profile.SupportsWebSearch() {
		t.Fatal("pre-condition: SupportsWebSearch = true, want false")
	}

	sess := &Session{
		profile: profile,
		env:     execenv.NewLocalExecutionEnvironment(t.TempDir()),
	}

	if webSearchIsWired(t, sess) {
		t.Fatal("registerCoreTools wired web_search for a google model that serves none")
	}
}

// TestWebSearchToolAbsentOnTheOpenAISurface verifies that registerCoreTools
// does NOT wire the web_search function tool on the OpenAI surface, which uses
// native web search via req.WebSearch instead.
func TestWebSearchToolAbsentOnTheOpenAISurface(t *testing.T) {
	t.Parallel()
	openaiProfile := NewOpenAIProfile("gpt-5.5")

	dir := t.TempDir()
	sess := &Session{
		profile: openaiProfile,
		env:     execenv.NewLocalExecutionEnvironment(dir),
	}

	if webSearchIsWired(t, sess) {
		t.Fatalf("registerCoreTools wired web_search for openai (protocol %q) — must use native web search instead",
			openaiProfile.Protocol())
	}
}

// ── Site 3: renderSystemPrompt surface ─────────────────────────────────────

// TestSystemPromptSurfaceFollowsTheVendorForANamedInstance: a session on an
// openai instance under a user-assigned name (id "work") renders its prompt
// for the openai surface. The prompt keys on the surface, so it follows the
// vendor rather than the name.
func TestSystemPromptSurfaceFollowsTheVendorForANamedInstance(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "work"})
	renamedProfile := namedOpenAIInstanceProfile("work", "gpt-5.5")
	sess := newSession(t, withClient(c), withProfile(renamedProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	data, _ := sess.buildPromptData(sess.env)
	if got := data.Surface; got != registry.SurfaceOpenAI {
		t.Fatalf("prompt surface = %q, want %q for instance %q", got, registry.SurfaceOpenAI, renamedProfile.ID())
	}
}

// TestSystemPromptSurfaceIsGenericForACompatInstance: a chat-completions
// instance renders its prompt for the generic surface, so it gets none of the
// openai-only guidance.
func TestSystemPromptSurfaceIsGenericForACompatInstance(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai-compatible"})
	compatProfile := testOpenAICompatProfile("openai-compatible", "gpt-4o", 128_000)
	sess := newSession(t, withClient(c), withProfile(compatProfile), withDir(t.TempDir()), withConfig(SessionConfig{}))
	defer sess.Close()
	data, _ := sess.buildPromptData(sess.env)
	if got := data.Surface; got != registry.SurfaceGeneric {
		t.Fatalf("prompt surface = %q, want %q", got, registry.SurfaceGeneric)
	}
}
