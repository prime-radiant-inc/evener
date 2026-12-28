package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// communicateCall builds a tool call to the communicate tool.
func communicateCall(id, message string) llm.ToolCallData {
	return communicateCallArgs(id, map[string]any{"content": message})
}

func communicateCallArgs(id string, args map[string]any) llm.ToolCallData {
	return agenttest.CommunicateCallArgs(id, args)
}

// TestCommunicate_ToolChoiceNotForced_OnEveryRequest pins the decision that
// evener asks for a tool call rather than forcing one, on the first request and
// on the rounds that follow a communicate. Forcing is unsafe against the
// arbitrary gateways and models evener targets: a model that cannot honor a
// forcing tool_choice has no legal way to stop, and glm-5.2-vision demonstrably
// runs away under it (measured 3/3 non-terminating responses, 83-373 tool calls,
// no finish_reason, against 3/3 clean single-call responses under "auto").
//
// The result-tool contract is enforced in software instead, by
// decideNoToolCalls' bare-text steering and the delegate communicate nudge; see
// TestBareText_RedirectsToCommunicate.
func TestCommunicate_ToolChoiceNotForced_OnEveryRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	status := communicateCallArgs("c1", map[string]any{
		"content": "Starting the work.",
		"next":    tool.CommunicateNextSendAndContinue,
	})
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(status)
	}, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("c2", "done"))
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	_, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want the first and the one after the communicate", len(reqs))
	}
	for i, req := range reqs {
		if req.ToolChoice == nil {
			t.Fatalf("request %d: ToolChoice is nil, expected an explicit mode", i)
		}
		if req.ToolChoice.Mode != "auto" {
			t.Fatalf("request %d: ToolChoice.Mode = %q, want %q", i, req.ToolChoice.Mode, "auto")
		}
	}
}

func TestCommunicate_ResultExitsLoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	comm := communicateCall("c1", "Here is your answer.")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach second LLM call after communicate")
		return llm.Response{}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "Here is your answer." {
		t.Fatalf("ProcessInput returned %q, want %q", out, "Here is your answer.")
	}
	sess.Close()

	// Only one LLM request should have been made.
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests: got %d want 1", got)
	}
}

func TestCommunicate_StatusMessageContinuesTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	status := communicateCallArgs("c1", map[string]any{
		"content": "Starting the work.",
		"next":    tool.CommunicateNextSendAndContinue,
	})
	final := communicateCall("c2", "Finished the work.")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(status)
	}, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(final)
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if strings.TrimSpace(out) != "Finished the work." {
		t.Fatalf("ProcessInput returned %q, want final message", out)
	}
	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests: got %d want 2", got)
	}
}

func TestCommunicateRejectsLegacyAwaitReply(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content":     "legacy",
		"await_reply": false,
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("legacy await_reply call succeeded: %s", res.Output)
	}
}

func TestCommunicateRejectsLegacyEndTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "end_turn_false", args: `{"content":"progress","end_turn":false}`},
		{name: "end_turn_true", args: `{"content":"done","end_turn":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withStateDir(t.TempDir()))
			call := llm.ToolCallData{ID: "legacy-" + tc.name, Name: "communicate", Arguments: json.RawMessage(tc.args), Type: "function"}
			if regRes := s.reg.ExecuteCall(context.Background(), s.env, call); !regRes.IsError {
				t.Fatalf("ExecuteCall accepted legacy %s: %s", tc.args, regRes.Output)
			}
			if execRes := s.execTool(context.Background(), call, ""); !execRes.IsError {
				t.Fatalf("execTool accepted legacy %s: %s", tc.args, execRes.FullOutput)
			}
			if s.communicated() || s.communicateUpdate() {
				t.Fatal("rejected legacy end_turn call mutated session communication state")
			}
		})
	}
}

func TestCommunicate_StructuredOutputExitsLoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	comm := communicateCallArgs("c1", map[string]any{
		"next": tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": "Structured final answer.",
			"data": map[string]any{
				"z": 1,
				"a": "x",
			},
		},
	})
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach second LLM call after communicate")
		return llm.Response{}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	want := `{"message":"Structured final answer.","data":{"a":"x","z":1},"artifacts":[]}`
	if strings.TrimSpace(out) != want {
		t.Fatalf("ProcessInput returned %q, want %q", out, want)
	}
	sess.Close()

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests: got %d want 1", got)
	}
}

func TestCommunicate_FirstTerminalResultWins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	first := communicateCallArgs("c1", map[string]any{
		"next": tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": "First final answer.",
			"data": map[string]any{
				"winner": "first",
			},
		},
	})
	second := communicateCallArgs("c2", map[string]any{
		"next": tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": "Second final answer.",
			"data": map[string]any{
				"winner": "second",
			},
		},
	})
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(first, second)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach second LLM call after terminal communicate")
		return llm.Response{}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	want := `{"message":"First final answer.","data":{"winner":"first"},"artifacts":[]}`
	if strings.TrimSpace(out) != want {
		t.Fatalf("ProcessInput returned %q, want %q", out, want)
	}
	sess.Close()

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests: got %d want 1", got)
	}
}

type communicateSessionRoutedAdapter struct {
	mu sync.Mutex

	rootSessionID string
	requests      []llm.Request
	rootRequests  int
	childRequests int

	delegate   llm.ToolCallData
	status     llm.ToolCallData
	childDone  llm.ToolCallData
	parentDone llm.ToolCallData
}

func (*communicateSessionRoutedAdapter) Name() string { return "openai" }

func (a *communicateSessionRoutedAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, req)

	var response llm.Response
	if req.SessionID == a.rootSessionID {
		a.rootRequests++
		if a.rootRequests == 1 {
			response = agenttest.ToolCallResponse(a.delegate, a.status)
		} else {
			response = agenttest.ToolCallResponse(a.parentDone)
		}
	} else {
		a.childRequests++
		response = agenttest.ToolCallResponse(a.childDone)
	}
	response.Provider = a.Name()
	response.Model = req.Model
	return response, nil
}

func (*communicateSessionRoutedAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *communicateSessionRoutedAdapter) setRootSessionID(id string) {
	a.mu.Lock()
	a.rootSessionID = id
	a.mu.Unlock()
}

func (a *communicateSessionRoutedAdapter) requestCounts() (total, root, child int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.requests), a.rootRequests, a.childRequests
}

func TestCommunicate_StatusBatchedWithDelegateDoesNotEndTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	delegateArgs, _ := json.Marshal(map[string]any{
		"prompt": "Return CHILD_DONE.",
	})
	delegate := llm.ToolCallData{
		ID:        "delegate_1",
		Name:      "delegate",
		Arguments: delegateArgs,
		Type:      "function",
	}
	status := communicateCallArgs("status_1", map[string]any{
		"content": "Starting observer delegate and watch flow.",
		"next":    tool.CommunicateNextSendAndContinue,
	})
	childDone := communicateCall("child_done", "CHILD_DONE")
	parentDone := communicateCall("parent_done", "Parent saw the delegate complete.")
	f := &communicateSessionRoutedAdapter{
		delegate:   delegate,
		status:     status,
		childDone:  childDone,
		parentDone: parentDone,
	}
	c.Register(f)

	rootIdle := make(chan struct{})
	deliveryClassified := make(chan bool, 1)
	var releaseChild sync.Once
	t.Cleanup(func() { releaseChild.Do(func() { close(rootIdle) }) })
	var boundaryOnce sync.Once
	var deliveryWasDeferred bool
	var sess *Session
	cfg := SessionConfig{StateDir: t.TempDir()}
	cfg.testOnly.subagentAfterFinalStatePublish = func(*subagent) { <-rootIdle }
	cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		if s != sess {
			return
		}
		boundaryOnce.Do(func() {
			releaseChild.Do(func() { close(rootIdle) })
			deliveryWasDeferred = <-deliveryClassified
		})
	}
	cfg.testOnly.delegateDeliveryClassified = func(s *Session, deferred bool) {
		if s == sess {
			deliveryClassified <- deferred
		}
	}

	var err error
	sess, err = NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	f.setRootSessionID(sess.ID())
	// TRIPWIRE: every step here is a scripted single/two-round adapter call
	// answered in-process with no I/O; the parent turn normally completes in
	// well under a second. 30s only fires on a genuine hang, not scheduler
	// contention under a loaded suite.
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "start the observer flow", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if !deliveryWasDeferred {
		t.Fatal("delegate completion crossed the terminal boundary instead of waiting for the ProcessInput drain")
	}
	if strings.TrimSpace(out) != "Parent saw the delegate complete." {
		t.Fatalf("ProcessInput returned %q, want parent final", out)
	}
	if total, root, child := f.requestCounts(); total != 3 || root != 2 || child != 1 {
		t.Fatalf("requests: got total=%d root=%d child=%d, want two parent turns and one child delegate turn", total, root, child)
	}
}

func TestCommunicateCapturesRawStructuredOutput(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort: func(context.Context) error {
			return nil
		},
		drainSteering: func() []steeringMessage {
			return nil
		},
		prependSteering: func([]steeringMessage) {},
		resultToolName: func() string {
			return "communicate"
		},
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := tool.NewRegistry()
	_ = registerCommunicateTool(reg, deps)
	rt := reg.Get("communicate")
	if rt == nil {
		t.Fatal("communicate not registered")
	}

	args := map[string]any{
		"content": "report",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"summary": "did the thing",
			"files":   []any{"a.go", "b.go"},
		},
	}
	if _, err := rt.Exec(context.Background(), execenv.ExecutionEnvironment(nil), args); err != nil {
		t.Fatalf("exec: %v", err)
	}

	want := map[string]any{"summary": "did the thing", "files": []any{"a.go", "b.go"}}
	if !reflect.DeepEqual(captured, want) {
		got, _ := json.Marshal(captured)
		t.Fatalf("captured structured = %s, want raw output preserved", got)
	}
}

// A structured-result integer outside binary64's exact range must reach the
// terminal capture unchanged. This goes through Registry.ExecuteCall, the real
// decode-and-dispatch path, so a handler-only test cannot hide an argument
// ingestion that rounds the value first.
func TestCommunicateRegistryDispatchPreservesExactStructuredIntegers(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort:              func(context.Context) error { return nil },
		drainSteering:      func() []steeringMessage { return nil },
		prependSteering:    func([]steeringMessage) {},
		resultToolName:     func() string { return "communicate" },
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := tool.NewRegistry()
	if err := registerCommunicateTool(reg, deps); err != nil {
		t.Fatalf("register communicate: %v", err)
	}
	call := communicateCallArgs("comm-exact", map[string]any{
		"content": "report",
		"output": map[string]any{
			"message":   "report",
			"data":      map[string]any{"large_id": uint64(9007199254740993)},
			"artifacts": []any{},
		},
	})
	res := reg.ExecuteCall(context.Background(), nil, call)
	if res.IsError {
		t.Fatalf("execute communicate: %s", res.Output)
	}
	encoded, err := json.Marshal(captured)
	if err != nil {
		t.Fatalf("marshal captured output: %v", err)
	}
	if !strings.Contains(string(encoded), `"large_id":9007199254740993`) {
		t.Fatalf("captured output = %s, want the exact integer 9007199254740993", encoded)
	}
	const rounded = `"large_id":9007199254740992`
	if strings.Contains(string(encoded), rounded) {
		t.Fatalf("captured output = %s, rounded through float64", encoded)
	}

	// The terminal packet re-decodes the structured value for schema
	// validation. exclusiveMinimum 9007199254740992 accepts the exact value
	// and rejects the float64-rounded 9007199254740992, so a float64 re-decode
	// marks a report the model got past communicate validation as invalid.
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		result:                  "report",
		communicated:            true,
		structuredResult:        captured,
		structuredResultPresent: true,
		descriptor: delegatestore.Descriptor{
			ResultSchema: json.RawMessage(`{"type":"object","properties":{"data":{"type":"object","properties":{"large_id":{"type":"integer","exclusiveMinimum":9007199254740992}}}},"required":["data"]}`),
		},
	})
	packet := finish.packet
	if packet == nil {
		t.Fatal("no terminal packet")
	}
	valid := packet.StructuredResultValid != nil && *packet.StructuredResultValid
	if !valid || packet.StructuredResultReason != "" {
		t.Fatalf("terminal packet marked the exact value invalid: valid=%v reason=%q result=%s", valid, packet.StructuredResultReason, packet.StructuredResult)
	}
	if !strings.Contains(string(packet.StructuredResult), `"large_id":9007199254740993`) {
		t.Fatalf("terminal structured result = %s, want the exact integer 9007199254740993", packet.StructuredResult)
	}
}

// A provider that double-encodes the output object reaches the same terminal
// capture through the repair promotion, which must preserve exact integers
// too: otherwise the guarantee depends on which JSON shape the model chose.
func TestStringifiedCommunicateOutputPreservesExactIntegers(t *testing.T) {
	t.Parallel()
	decoded, err := decodeDefaultCommunicateOutputString(
		`{"message":"report","data":{"large_id":9007199254740993},"artifacts":[]}`)
	if err != nil {
		t.Fatalf("decode stringified output: %v", err)
	}
	data, ok := decoded["data"].(map[string]any)
	if !ok {
		t.Fatalf("data = %#v, want an object", decoded["data"])
	}
	if got, ok := data["large_id"].(json.Number); !ok || got != json.Number("9007199254740993") {
		t.Fatalf("large_id = %#v, want json.Number 9007199254740993", data["large_id"])
	}
}

func TestCommunicateCapturesEmptyRawStructuredOutputForCustomSchema(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort: func(context.Context) error {
			return nil
		},
		drainSteering: func() []steeringMessage {
			return nil
		},
		prependSteering: func([]steeringMessage) {},
		resultToolName: func() string {
			return "communicate"
		},
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := tool.NewRegistry()
	def := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(def.Parameters)
	props := params["properties"].(map[string]any)
	props["output"] = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
	}
	def.Parameters = params
	if err := reg.Register(tool.RegisteredTool{
		Definition: def,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		t.Fatalf("pre-register communicate: %v", err)
	}
	_ = registerCommunicateTool(reg, deps)
	rt := reg.Get("communicate")
	if rt == nil {
		t.Fatal("communicate not registered")
	}

	output := map[string]any{}
	args := map[string]any{
		"content": "report",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output":  output,
	}
	if _, err := rt.Exec(context.Background(), execenv.ExecutionEnvironment(nil), args); err != nil {
		t.Fatalf("exec: %v", err)
	}

	if !reflect.DeepEqual(captured, output) {
		got, _ := json.Marshal(captured)
		t.Fatalf("captured structured = %s, want empty raw output preserved", got)
	}
}

func TestCommunicate_BareTextFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Model keeps returning bare text (no tool calls) — simulating a provider
	// that doesn't honor tool_choice=required.
	bareStep := func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("bare text response")} }
	f := newFakeAdapter("openai", agenttest.RepeatSteps(bareStep, 4)...)
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err == nil {
		t.Fatalf("expected bare-text contract error, got output %q", out)
	}
	if out != "" {
		t.Fatalf("out: %q, want empty string on error", out)
	}
	if !strings.Contains(err.Error(), "bare text without calling communicate") {
		t.Fatalf("unexpected error: %v", err)
	}
	sess.Close()
}

func TestCommunicate_InboxDrainsSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	// Queue a steering message, then call communicate directly through the registry.
	sess.Steer("change direction: do Y instead")

	res := sess.reg.ExecuteCall(context.Background(), sess.env, communicateCall("c1", "Working..."))
	if res.IsError {
		t.Fatalf("communicate error: %s", res.Output)
	}

	// The tool result should contain the steering message specifically inside the 'inbox' array.
	var resp1 map[string]any
	if err := json.Unmarshal([]byte(res.Output), &resp1); err != nil {
		t.Fatalf("unmarshal first response: %v", err)
	}
	inbox1, ok := resp1["inbox"].([]any)
	if !ok || len(inbox1) == 0 {
		t.Fatalf("expected non-empty inbox array in response, got: %v", resp1)
	}
	found := false
	for _, item := range inbox1 {
		if s, ok := item.(string); ok && strings.Contains(s, "change direction: do Y instead") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected steering message inside inbox array, got inbox: %v", inbox1)
	}

	// A second call should have an empty inbox (steering was already drained).
	res2 := sess.reg.ExecuteCall(context.Background(), sess.env, communicateCall("c2", "Still working..."))
	if res2.IsError {
		t.Fatalf("communicate error: %s", res2.Output)
	}

	// Parse the JSON to verify inbox is present but empty.
	var resp2 map[string]any
	if err := json.Unmarshal([]byte(res2.Output), &resp2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, exists := resp2["inbox"]; !exists {
		t.Fatal("inbox field missing from second response")
	}
	inbox2, _ := resp2["inbox"].([]any)
	if len(inbox2) != 0 {
		t.Fatalf("expected empty inbox on second call, got: %v", inbox2)
	}
}

func TestCommunicate_ClientSteeringBeforeResultProjectsValidNextRequest(t *testing.T) {
	t.Parallel()
	const callID = "communicate_with_client_steering"
	dir := t.TempDir()
	reachedTool := make(chan struct{})
	resumeTool := make(chan struct{})
	checkpointReached := false

	var requestErr error
	adapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall(callID, "Initial work complete."))
	}, func(req llm.Request) llm.Response {
		requestErr = validateSteeredCommunicateHistory(req.Messages, callID, "commit them")
		return agenttest.ToolCallResponse(communicateCall("communicate_after_steering", "Committed."))
	})
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("k3")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{
			metaFS: afero.NewMemMapFs(),
			execToolCheckpoint: func(name string) {
				if name != "before_side_effects" || checkpointReached {
					return
				}
				checkpointReached = true
				close(reachedTool)
				<-resumeTool
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	firstTurn := make(chan error, 1)
	go func() {
		_, runErr := sess.ProcessInput(ctx, "finish the current work", nil)
		firstTurn <- runErr
	}()

	select {
	case <-reachedTool:
	case <-ctx.Done():
		close(resumeTool)
		t.Fatalf("communicate tool did not reach deterministic checkpoint: %v", ctx.Err())
	}
	_, steerErr := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer_while_communicating",
		Input:            []appwire.InputItem{{Type: "text", Text: "commit them"}},
	})
	close(resumeTool)
	if steerErr != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", steerErr)
	}
	if err := <-firstTurn; err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}

	// The input that accepted the steer carries it before it ends: the
	// carrier turn runs inside ProcessInput, after the terminal result, so
	// the next request the model sees is already the steered one (#1308).
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider requests = %d, want the terminal turn plus the carrier the same input ran", got)
	}
}

func TestCommunicate_TerminalClientSteeringRunsAfterTheTerminalResult(t *testing.T) {
	t.Parallel()
	const steerText = "commit them"
	const firstCallID = "communicate_terminal_race"
	const secondCallID = "communicate_steering_carrier"

	reachedTool := make(chan struct{})
	wake := make(chan struct{}, 1)
	var sess *Session
	var steerErr error
	var requestErr error
	var once sync.Once

	adapter := newFakeAdapter("anthropic", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall(firstCallID, "Initial work complete."))
	}, func(req llm.Request) llm.Response {
		requestErr = validateSteeredCommunicateHistory(req.Messages, firstCallID, steerText)
		return agenttest.ToolCallResponse(communicateCall(secondCallID, "Committed."))
	})
	client := llm.NewClient()
	client.Register(adapter)

	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("k3")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{
			execToolCheckpoint: func(name string) {
				if name != "before_side_effects" {
					return
				}
				once.Do(func() {
					close(reachedTool)
					_, steerErr = sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
						ClientMutationID: "steer_terminal_race",
						Input:            []appwire.InputItem{{Type: "text", Text: steerText}},
					})
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	sess.SetPendingUserInputWakeFunc(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})

	if _, err := sess.ProcessInput(context.Background(), "finish the current work", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if steerErr != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", steerErr)
	}
	select {
	case <-reachedTool:
	default:
		t.Fatal("terminal communicate race checkpoint was not reached")
	}

	// The terminal result does not consume the steer, and the input does not
	// end without it either: the drain ladder runs the carrier turn inside
	// the same ProcessInput, after the terminal result, so no client ever
	// reads the session idle with the steer undispatched (#1308).
	if requestErr != nil {
		t.Fatal(requestErr)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider requests = %d, want initial terminal turn plus carrier turn", got)
	}

	// The acceptance-time wake still fires; it finds nothing left to carry.
	// The scripted in-process adapter and channel wake should complete well
	// within this bound; it only fires on a genuine synchronization hang.
	// TRIPWIRE: deterministic in-process wake, not synchronization; this
	// bound is far above the expected completion time and catches hangs.
	testwait.Receive(t, "the pending steering wake", wake)
	if _, ran, err := sess.ProcessPendingUserInput(context.Background(), nil); err != nil {
		t.Fatalf("ProcessPendingUserInput: %v", err)
	} else if ran {
		t.Fatal("the wake ran a second carrier for steering the input already carried")
	}

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 0 || len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("client steering remains pending after carrier: pending=%v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	record := snapshot.Journal["steer_terminal_race"]
	if record.ExecutionState != "incorporated" || record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("steering mutation state = operation=%q execution=%q, want terminal/incorporated", record.OperationState, record.ExecutionState)
	}
}

func validateSteeredCommunicateHistory(messages []llm.Message, callID, steering string) error {
	callIndex := -1
	resultIndex := -1
	steeringIndex := -1
	resultCount := 0
	for i, message := range messages {
		if message.Role == llm.RoleUser && message.Text() == steering {
			steeringIndex = i
		}
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID == callID {
				callIndex = i
			}
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				resultCount++
				resultIndex = i
				if !strings.Contains(fmt.Sprint(part.ToolResult.Content), `"accepted":true`) {
					return fmt.Errorf("communicate result content = %q, want the real accepted result", part.ToolResult.Content)
				}
			}
		}
	}
	if callIndex < 0 {
		return fmt.Errorf("communicate call %q missing from request", callID)
	}
	if resultCount != 1 {
		return fmt.Errorf("communicate results for %q = %d, want exactly 1", callID, resultCount)
	}
	if resultIndex != callIndex+1 {
		return fmt.Errorf("communicate result index = %d, want immediately after call index %d", resultIndex, callIndex)
	}
	if steeringIndex <= resultIndex {
		return fmt.Errorf("steering index = %d, want after communicate result index %d", steeringIndex, resultIndex)
	}
	return nil
}

func TestCommunicate_DrainedImageSteeringRequeuesForPostToolInjection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	sess.SteerWithImages("look at this", []ImageAttachment{{
		MediaType: "image/png",
		Data:      []byte("png bytes"),
		Name:      "shot.png",
	}})

	res := sess.reg.ExecuteCall(context.Background(), sess.env, communicateCall("c1", "Working..."))
	if res.IsError {
		t.Fatalf("communicate error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "look at this") {
		t.Fatalf("expected steering text in inbox, got: %s", res.Output)
	}

	drained := sess.drainSteering()
	if len(drained) != 1 {
		t.Fatalf("deferred steering entries=%d, want 1", len(drained))
	}
	msg := sess.steeringMessageToLLM(drained[0])
	var foundImage bool
	for _, part := range msg.Content {
		if part.Kind == llm.ContentImage && part.Image != nil && string(part.Image.Data) == "png bytes" {
			foundImage = true
		}
	}
	if !foundImage {
		t.Fatalf("deferred steering did not preserve image content: %+v", msg.Content)
	}
}

func TestCommunicate_SchemaRejectsMalformedOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content": "output.message must be a string",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": false,
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("expected schema error, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "schema validation failed") {
		t.Fatalf("expected schema validation error, got: %s", res.Output)
	}
}

func TestCommunicate_SchemaRejectsIntentInsideOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content": "RESULT_LIST_DIR visible-item.txt",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message":   "RESULT_LIST_DIR visible-item.txt",
			"data":      map[string]any{},
			"artifacts": []any{},
			"intent":    "final_result",
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("expected schema error, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties") || !strings.Contains(res.Output, "intent") {
		t.Fatalf("expected output.intent schema error, got: %s", res.Output)
	}
}

func TestCommunicate_SchemaRejectsTopLevelIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content": "RESULT_LIST_DIR visible-item.txt",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"intent":  "final_result",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []any{},
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("expected schema error, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties") || !strings.Contains(res.Output, "intent") {
		t.Fatalf("expected top-level intent schema error, got: %s", res.Output)
	}
}

func TestCommunicate_ModelFacingSchemaOmitsIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	var communicate *llm.ToolDefinition
	var readFile *llm.ToolDefinition
	for i := range sess.cachedToolDefs {
		switch sess.cachedToolDefs[i].Name {
		case "communicate":
			communicate = &sess.cachedToolDefs[i]
		case "read_file":
			readFile = &sess.cachedToolDefs[i]
		}
	}
	if communicate == nil {
		t.Fatal("communicate tool not advertised")
	}
	props, _ := communicate.Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; ok {
		t.Fatalf("communicate should not advertise intent: %#v", props["intent"])
	}
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, ok := outProps["intent"]; ok {
		t.Fatalf("communicate.output should not advertise intent: %#v", outProps["intent"])
	}
	if readFile == nil {
		t.Fatal("read_file tool not advertised")
	}
	readProps, _ := readFile.Parameters["properties"].(map[string]any)
	if _, ok := readProps["intent"]; !ok {
		t.Fatal("read_file should still advertise intent")
	}
}

func TestCommunicate_ModelFacingSchemaOmitsIntentForResultAlias(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResultToolName: "respond",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var respond *llm.ToolDefinition
	for i := range sess.cachedToolDefs {
		if sess.cachedToolDefs[i].Name == "respond" {
			respond = &sess.cachedToolDefs[i]
			break
		}
	}
	if respond == nil {
		t.Fatal("result alias not advertised")
	}
	props, _ := respond.Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; ok {
		t.Fatalf("result alias should not advertise intent: %#v", props["intent"])
	}
}

func TestCommunicate_EmitsEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := communicateCall("c1", "Final answer")

	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(result) })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	var evs []events.SessionEvent
	evDone := make(chan struct{})
	go func() {
		defer close(evDone)
		for ev := range sess.Events() {
			evs = append(evs, ev)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	_, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	<-evDone

	// Should have exactly 1 COMMUNICATE event.
	var srEvents []events.SessionEvent
	for _, ev := range evs {
		if ev.Kind == events.EventCommunicate {
			srEvents = append(srEvents, ev)
		}
	}
	if len(srEvents) != 1 {
		t.Fatalf("expected 1 COMMUNICATE event, got %d", len(srEvents))
	}

	d, ok := srEvents[0].Data.(events.CommunicateData)
	if !ok {
		t.Fatalf("event 0 data: got %T want events.CommunicateData", srEvents[0].Data)
	}
	if d.Message != "Final answer" {
		t.Fatalf("event 0 message: got %q want %q", d.Message, "Final answer")
	}
	if !d.EndTurn {
		t.Fatalf("event 0 end_turn: got %v want true", d.EndTurn)
	}
}

func TestCommunicate_AvailableImmediately(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	result := communicateCall("c1", "immediate answer")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(result) }, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach second step with MinResultRound=0")
		return llm.Response{}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "quick task", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "immediate answer" {
		t.Fatalf("ProcessInput returned %q, want %q", out, "immediate answer")
	}
	sess.Close()

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests: got %d want 1", got)
	}
}

// TestCommunicate_EndTurnWarnsAboutRunningJobs pins the task-4 contract:
// communicate(end_turn=true) while a session-launched job is still running
// returns a result carrying a structured warning naming the running job ids;
// with no running jobs, no warning; end_turn=false never warns. This is a
// warn-first affordance (2026-08-06 ruling) — the call still succeeds.
func TestCommunicate_EndTurnWarnsAboutRunningJobs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	shellRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	if shellOut.JobID == "" || shellOut.Status != "running" {
		t.Fatalf("shell output = %+v, want running job", shellOut)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})

	t.Run("send_and_continue never warns while a job is running", func(t *testing.T) {
		res := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("no-warn-not-end-turn", map[string]any{
			"content": "still working",
			"next":    tool.CommunicateNextSendAndContinue,
		}))
		if res.IsError {
			t.Fatalf("communicate error: %s", res.Output)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(res.Output), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, exists := resp["warning"]; exists {
			t.Fatalf("expected no warning for end_turn=false, got: %v", resp)
		}
	})

	t.Run("send_and_end_turn warns and names the running job id", func(t *testing.T) {
		res := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("warn-end-turn", map[string]any{
			"content": "done for now",
			"next":    tool.CommunicateNextSendAndEndTurn,
		}))
		if res.IsError {
			t.Fatalf("communicate error: %s", res.Output)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(res.Output), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		warning, ok := resp["warning"].(string)
		if !ok || warning == "" {
			t.Fatalf("expected non-empty warning naming the running job, got: %v", resp)
		}
		if !strings.Contains(warning, shellOut.JobID) {
			t.Fatalf("warning = %q, want it to name job id %q", warning, shellOut.JobID)
		}
		if accepted, _ := resp["accepted"].(bool); !accepted {
			t.Fatalf("expected accepted=true (warn-first, call still succeeds), got: %v", resp)
		}
	})

	if _, err := s.jobManager.stop(shellOut.JobID); err != nil {
		t.Fatalf("stop job: %v", err)
	}
	waitForShellDone(t, s.jobManager, shellOut.JobID)

	t.Run("no warning once no jobs are running", func(t *testing.T) {
		res := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("no-warn-no-jobs", map[string]any{
			"content": "all clear",
			"next":    tool.CommunicateNextSendAndEndTurn,
		}))
		if res.IsError {
			t.Fatalf("communicate error: %s", res.Output)
		}
		var resp map[string]any
		if err := json.Unmarshal([]byte(res.Output), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if _, exists := resp["warning"]; exists {
			t.Fatalf("expected no warning with no running jobs, got: %v", resp)
		}
	})
}
