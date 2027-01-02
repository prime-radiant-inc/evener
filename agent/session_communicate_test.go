package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/internal/transcriptindex"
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
// bare-text steering and the delegate communicate nudge; see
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

// startRunningBackgroundShellJob starts a background shell on s and returns
// its job id, registering cleanup to stop and drain it when the test ends.
func startRunningBackgroundShellJob(t *testing.T, s *Session) string {
	t.Helper()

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
		t.Fatalf("shell output = %+v, want a running job", shellOut)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})
	return shellOut.JobID
}

// TestCommunicate_EndTurnWarnsAboutRunningJobs pins the task-4 contract:
// communicate(end_turn=true) while a session-launched job is still running
// returns a result carrying a structured warning naming the running job ids;
// with no running jobs, no warning; end_turn=false never warns. This is a
// warn-first affordance (2026-08-06 ruling) — the call still succeeds.
func TestCommunicate_EndTurnWarnsAboutRunningJobs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jobID := startRunningBackgroundShellJob(t, s)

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
		if !strings.Contains(warning, jobID) {
			t.Fatalf("warning = %q, want it to name job id %q", warning, jobID)
		}
		if accepted, _ := resp["accepted"].(bool); !accepted {
			t.Fatalf("expected accepted=true (warn-first, call still succeeds), got: %v", resp)
		}
	})

	if _, err := s.jobManager.stop(jobID); err != nil {
		t.Fatalf("stop job: %v", err)
	}
	waitForShellDone(t, s.jobManager, jobID)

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

// endTurnWarningWithRunningJob starts a background shell on s, ends the turn
// through the REAL tool registry, and returns the warning the model would
// actually see plus the job id.
//
// It deliberately drives s.reg.ExecuteCall rather than calling
// runningJobsEndTurnWarning: a session flag that never reaches the communicate
// handler produces a correct-looking helper and a wrong warning, which is the
// class of defect this test exists to catch.
func endTurnWarningWithRunningJob(t *testing.T, s *Session) (warning, jobID string) {
	t.Helper()
	jobID = startRunningBackgroundShellJob(t, s)

	res := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("end-turn-warning", map[string]any{
		"content": "done for now",
		"next":    "send_and_end_turn",
	}))
	if res.IsError {
		t.Fatalf("communicate error: %s", res.Output)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(res.Output), &resp); err != nil {
		t.Fatalf("unmarshal communicate output: %v", err)
	}
	got, ok := resp["warning"].(string)
	if !ok || got == "" {
		t.Fatalf("expected a non-empty warning naming the running job, got: %v", resp)
	}
	if !strings.Contains(got, jobID) {
		t.Fatalf("warning = %q, want it to name job id %q", got, jobID)
	}
	return got, jobID
}

func newEndTurnWarningSession(t *testing.T, oneShot bool) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		TurnEndsProcess:  oneShot,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
}

// newSessionWithRunningDelegates builds a session whose delegates park on a
// gate: a child's single turn blocks until cleanup releases it, so a delegate
// started through the real delegate tool, by the session itself or by one of
// its own delegates, stays lifecycle-running for the whole test.
func newSessionWithRunningDelegates(t *testing.T, maxSubagentDepth int) *Session {
	t.Helper()

	gate := make(chan struct{})
	childAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		<-gate
		return agenttest.ToolCallResponse(communicateCall("delegate-done", "delegate done"))
	})
	childClient := llm.NewClient()
	childClient.Register(childAdapter)
	registerTestSessionNamer(childClient)

	s := newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: maxSubagentDepth,
		TurnEndsProcess:  true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			childClientFactory:  func() *llm.Client { return childClient },
		},
	}))
	// Registered after newSession (whose t.Cleanup(sess.Close) ran first): LIFO
	// releases the parked turns before Close waits on them.
	t.Cleanup(func() { close(gate) })
	return s
}

// TestCommunicate_EndTurnWarningIsHonestInOneShot pins the correction to the
// warn-first text for a session whose process exits with the turn. The old
// wording promised "each job remains notification-armed and will report
// separately on completion" unconditionally; under `evener run` there is no
// separately, and a job still running when the drain gives up is killed rather
// than reported on. Telling the model otherwise is what led it to end the turn
// on a live server in Terminal-Bench trial hf-model-inference (#297).
func TestCommunicate_EndTurnWarningIsHonestInOneShot(t *testing.T) {
	t.Parallel()
	s := newEndTurnWarningSession(t, true)

	warning, _ := endTurnWarningWithRunningJob(t, s)

	if strings.Contains(warning, "report separately on completion") {
		t.Fatalf("one-shot warning = %q, want it NOT to promise separate reporting: this process exits with the turn", warning)
	}
	if !strings.Contains(warning, "killed at exit") {
		t.Fatalf("one-shot warning = %q, want it to say a job still running is killed at exit", warning)
	}
}

// TestCommunicate_EndTurnWarningKeepsTheServeContract pins the other side: a
// session that outlives its turn genuinely does report background jobs later,
// so docs/internals/job-control.md's notification contract is correct there and the
// warning must keep saying so.
func TestCommunicate_EndTurnWarningKeepsTheServeContract(t *testing.T) {
	t.Parallel()
	s := newEndTurnWarningSession(t, false)

	warning, _ := endTurnWarningWithRunningJob(t, s)

	if !strings.Contains(warning, "report separately on completion") {
		t.Fatalf("serve warning = %q, want today's notification contract preserved", warning)
	}
	if strings.Contains(warning, "killed at exit") {
		t.Fatalf("serve warning = %q, want no claim that the job dies: the session outlives the turn", warning)
	}
}

// TestCommunicate_EndTurnWarnsForLiveDetachedProcess drives mode:"detached"
// through the real shell and communicate tool handlers. A detached process is
// still owned by this session until it exits, so ending a one-shot turn must
// surface the same warning as a managed background job.
func TestCommunicate_EndTurnWarnsForLiveDetachedProcess(t *testing.T) {
	s := newEndTurnWarningSession(t, true)
	if reporter, ok := s.env.(interface{ DetachSupported() bool }); !ok || !reporter.DetachSupported() {
		t.Skip("detached execution is unsupported in this environment")
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "detached-shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"detached"`),
	})
	if res.IsError {
		t.Fatalf("detached shell returned error: %s", res.Output)
	}
	var shellOut struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &shellOut); err != nil {
		t.Fatalf("unmarshal detached shell output: %v (output: %s)", err, res.Output)
	}
	if shellOut.PID <= 0 {
		t.Fatalf("detached shell output = %s, want a positive pid", res.Output)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(shellOut.PID); err == nil {
			_ = p.Kill()
		}
	})

	communicate := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("detached-warning", map[string]any{
		"content": "done for now",
		"next":    "send_and_end_turn",
	}))
	if communicate.IsError {
		t.Fatalf("communicate error: %s", communicate.Output)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(communicate.Output), &response); err != nil {
		t.Fatalf("unmarshal communicate output: %v", err)
	}
	warning, ok := response["warning"].(string)
	if !ok || warning == "" {
		t.Fatalf("expected a warning for live detached pid %d, got: %v", shellOut.PID, response)
	}
	if !strings.Contains(warning, strconv.Itoa(shellOut.PID)) {
		t.Fatalf("warning = %q, want detached process pid %d", warning, shellOut.PID)
	}
}

func TestCommunicate_EndTurnDoesNotWarnForExitedDetachedProcess(t *testing.T) {
	t.Parallel()
	s := newEndTurnWarningSession(t, true)
	if reporter, ok := s.env.(interface{ DetachSupported() bool }); !ok || !reporter.DetachSupported() {
		t.Skip("detached execution is unsupported in this environment")
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "detached-exited-shell",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"exec true","mode":"detached"}`),
	})
	if res.IsError {
		t.Fatalf("detached shell returned error: %s", res.Output)
	}
	s.mu.Lock()
	if len(s.detachedProcesses) != 1 {
		s.mu.Unlock()
		t.Fatalf("detached process records = %d, want one", len(s.detachedProcesses))
	}
	done := s.detachedProcesses[0].done
	s.mu.Unlock()
	<-done

	communicate := s.reg.ExecuteCall(context.Background(), s.env, communicateCallArgs("detached-exited", map[string]any{
		"content": "done for now",
		"next":    "send_and_end_turn",
	}))
	if communicate.IsError {
		t.Fatalf("communicate error: %s", communicate.Output)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(communicate.Output), &response); err != nil {
		t.Fatalf("unmarshal communicate output: %v", err)
	}
	if _, warned := response["warning"]; warned {
		t.Fatalf("communicate response = %v, want no warning for an exited detached process", response)
	}
}

// TestCommunicate_EndTurnWarnsForLiveDelegate drives a real stable delegate
// through the delegate tool, holds its single child turn open on a gate, and
// ends the turn through the real communicate handler while a background shell
// job is also still running. The warning must name both or at minimum name the
// live delegate alongside the job, and the call must still succeed.
func TestCommunicate_EndTurnWarnsForLiveDelegate(t *testing.T) {
	s := newSessionWithRunningDelegates(t, 1)

	delegateRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "delegate",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"do something slowly"}`),
	})
	if delegateRes.IsError {
		t.Fatalf("delegate returned error: %s", delegateRes.Output)
	}
	var delegateOut struct {
		DelegateID string `json:"delegate_id"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(toolResultJSON(delegateRes), &delegateOut); err != nil {
		t.Fatalf("unmarshal delegate output: %v (output: %s)", err, delegateRes.Output)
	}
	if delegateOut.DelegateID == "" || delegateOut.Status != "running" {
		t.Fatalf("delegate output = %+v, want a running delegate", delegateOut)
	}

	// Starts the background shell job and asserts the warning names it; the live
	// delegate must be named alongside it.
	warning, _ := endTurnWarningWithRunningJob(t, s)
	if !strings.Contains(warning, delegateOut.DelegateID) {
		t.Fatalf("warning = %q, want it to name live delegate id %q", warning, delegateOut.DelegateID)
	}
}

// TestCommunicate_EndTurnWarnsForLiveGrandchildDelegate drives a real depth-2
// delegate tree: root creates A with a delegation_allowance, then A itself
// (not root) creates B and ends its own turn while B is still live. Each
// session's end_turn warning names only its own direct child delegates: A
// warns about B, while root warns about A and does not reach past A into B.
func TestCommunicate_EndTurnWarnsForLiveGrandchildDelegate(t *testing.T) {
	root := newSessionWithRunningDelegates(t, 2)

	parentRes := root.reg.ExecuteCall(context.Background(), root.env, llm.ToolCallData{
		ID:        "delegate-parent",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"supervise a child delegate","delegation_allowance":1}`),
	})
	if parentRes.IsError {
		t.Fatalf("root delegate returned error: %s", parentRes.Output)
	}
	var parentOut struct {
		DelegateID     string `json:"delegate_id"`
		ChildSessionID string `json:"child_session_id"`
	}
	if err := json.Unmarshal(toolResultJSON(parentRes), &parentOut); err != nil {
		t.Fatalf("unmarshal root delegate output: %v (output: %s)", err, parentRes.Output)
	}
	a := root.subagents.get(parentOut.ChildSessionID)
	if a == nil || a.sess == nil {
		t.Fatalf("A's child session %q is not tracked", parentOut.ChildSessionID)
	}

	// A's own tool calls need A's current lease in context, exactly as its real
	// run loop would supply it. Driving A.reg.ExecuteCall directly skips that
	// plumbing, so reconstruct the same lease context a real nested create sees.
	root.delegateController.mu.Lock()
	aLive := root.delegateController.live[parentOut.DelegateID]
	if aLive == nil || aLive.binding == nil {
		root.delegateController.mu.Unlock()
		t.Fatalf("A (%q) has no live generation binding", parentOut.DelegateID)
	}
	aLease := aLive.binding.Lease()
	root.delegateController.mu.Unlock()
	aCtx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, aLease)

	grandchildRes := a.sess.reg.ExecuteCall(aCtx, a.sess.env, llm.ToolCallData{
		ID:        "delegate-grandchild",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"do something slowly"}`),
	})
	if grandchildRes.IsError {
		t.Fatalf("A's own delegate call returned error: %s", grandchildRes.Output)
	}
	var grandchildOut struct {
		DelegateID string `json:"delegate_id"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal(toolResultJSON(grandchildRes), &grandchildOut); err != nil {
		t.Fatalf("unmarshal A's delegate output: %v (output: %s)", err, grandchildRes.Output)
	}
	if grandchildOut.DelegateID == "" || grandchildOut.Status != "running" {
		t.Fatalf("A's delegate output = %+v, want a running delegate", grandchildOut)
	}

	// Root's own end_turn, checked first (A is still running): root's warning
	// must name its own direct child A, but not reach past A into A's child B.
	rootRes := root.reg.ExecuteCall(context.Background(), root.env, communicateCallArgs("root-end-turn", map[string]any{
		"content": "pausing, my own child is still working",
		"next":    "send_and_end_turn",
	}))
	if rootRes.IsError {
		t.Fatalf("root's communicate error: %s", rootRes.Output)
	}
	var rootResp map[string]any
	if err := json.Unmarshal([]byte(rootRes.Output), &rootResp); err != nil {
		t.Fatalf("unmarshal root's communicate output: %v", err)
	}
	rootWarning, ok := rootResp["warning"].(string)
	if !ok || rootWarning == "" {
		t.Fatalf("expected root's end_turn to warn about root's own live child delegate, got: %v", rootResp)
	}
	if accepted, _ := rootResp["accepted"].(bool); !accepted {
		t.Fatalf("root end_turn response = %v, want accepted true", rootResp)
	}
	if !strings.Contains(rootWarning, parentOut.DelegateID) {
		t.Fatalf("root warning = %q, want it to name root's own live delegate id %q", rootWarning, parentOut.DelegateID)
	}
	if strings.Contains(rootWarning, grandchildOut.DelegateID) {
		t.Fatalf("root warning = %q, want it to NOT name grandchild delegate id %q (not root's direct child)", rootWarning, grandchildOut.DelegateID)
	}

	res := a.sess.reg.ExecuteCall(aCtx, a.sess.env, communicateCallArgs("a-end-turn", map[string]any{
		"content": "pausing, my child is still working",
		"next":    "send_and_end_turn",
	}))
	if res.IsError {
		t.Fatalf("A's communicate error: %s", res.Output)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(res.Output), &resp); err != nil {
		t.Fatalf("unmarshal A's communicate output: %v", err)
	}
	warning, ok := resp["warning"].(string)
	if !ok || warning == "" {
		t.Fatalf("expected A's end_turn to warn about A's own live child delegate, got: %v", resp)
	}
	if accepted, _ := resp["accepted"].(bool); !accepted {
		t.Fatalf("A's end_turn response = %v, want accepted true", resp)
	}
	if !strings.Contains(warning, grandchildOut.DelegateID) {
		t.Fatalf("warning = %q, want it to name A's own live delegate id %q", warning, grandchildOut.DelegateID)
	}
}

// TestExecTool_CommunicateIssue627ShapeSucceeds drives the same call through
// the full execTool path (prevalidation, hooks, dispatch) to prove the
// delegate-report scenario from the issue — an agent delivering its final
// report with structured data — no longer fails four times in a row.
func TestExecTool_CommunicateIssue627ShapeSucceeds(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.stateDir = t.TempDir()

	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "issue627-exec",
		Name:      "communicate",
		Arguments: json.RawMessage(issue627OutputArgs),
	}, "")
	if res.IsError {
		t.Fatalf("communicate with issue-627 output shape failed: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, `"accepted":true`) {
		t.Fatalf("communicate result not accepted: %s", res.FullOutput)
	}
}

// newPreToolUseHookSession builds a session whose PreToolUse prompt hook
// receives each call's raw input. The returned snapshot reports the hook
// prompts the session recorded.
func newPreToolUseHookSession(t *testing.T, answer string) (*Session, func() []string) {
	t.Helper()
	sess := newSession(t)
	sess.stateDir = t.TempDir()
	var mu sync.Mutex
	var prompts []string
	hookClient := llm.NewClient()
	hookClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
		mu.Lock()
		prompts = append(prompts, req.Messages[0].Text())
		mu.Unlock()
		return llm.Response{Message: llm.Assistant(answer)}
	}})
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "input=$TOOL_INPUT"})
	sess.hookRunner = runner
	return sess, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), prompts...)
	}
}

func TestSession_PreToolUseHookDoesNotDecodeOrMergeInvalidRawArgumentsIssue831(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args func() []byte
		want func([]byte) string
	}{
		{
			name: "over limit",
			args: func() []byte {
				base := `{"next":"send_and_end_turn","intent":"must not become a start description","content":"top-level"}`
				return []byte(base + strings.Repeat(" ", tool.MaxToolArgumentBytes+1-len(base)))
			},
			want: func(args []byte) string {
				return fmt.Sprintf("tool arguments too large: %d bytes exceeds the %d byte limit", len(args), tool.MaxToolArgumentBytes)
			},
		},
		{
			name: "invalid UTF-8",
			args: func() []byte {
				args := append([]byte(`{"next":"send_and_end_turn","intent":"must not become a start description","content":"`), 0xff)
				return append(args, []byte(`"}`)...)
			},
			want: func([]byte) string { return "invalid tool arguments JSON: input is not valid UTF-8" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, recordedPrompts := newPreToolUseHookSession(t, `{"hookSpecificOutput":{"updatedInput":{"next":"send_and_end_turn","content":"hook replacement","output":{"message":"","data":{},"artifacts":[]}}}}`)

			observed := make(chan struct {
				repaired []events.ToolCallRepairedData
				start    *events.ToolCallStartData
				end      *events.ToolCallEndData
			}, 1)
			go func() {
				var got struct {
					repaired []events.ToolCallRepairedData
					start    *events.ToolCallStartData
					end      *events.ToolCallEndData
				}
				for event := range sess.Events() {
					switch data := event.Data.(type) {
					case events.ToolCallRepairedData:
						got.repaired = append(got.repaired, data)
					case events.ToolCallStartData:
						if data.CallID == "issue831-hook-raw" {
							data := data
							got.start = &data
						}
					case events.ToolCallEndData:
						if data.CallID == "issue831-hook-raw" {
							data := data
							got.end = &data
						}
					}
				}
				observed <- got
			}()

			args := tc.args()
			res := sess.execTool(context.Background(), llm.ToolCallData{ID: "issue831-hook-raw", Name: "communicate", Arguments: args}, "")
			if !res.IsError || !res.PrevalOnly || res.FullOutput != tc.want(args) {
				t.Fatalf("result = %+v, want raw prevalidation error %q", res, tc.want(args))
			}
			if len(res.FullOutput) > 256 {
				t.Fatalf("error was not bounded: %d bytes", len(res.FullOutput))
			}

			sess.Close()
			got := <-observed
			prompts := recordedPrompts()
			if len(prompts) != 1 || prompts[0] != "input=null" {
				t.Fatalf("hook prompts = %d/%q, want one bounded null input", len(prompts), boundedStringForIssue831(prompts))
			}
			if len(got.repaired) != 0 {
				t.Fatalf("invalid raw hook call emitted repairs: %+v", got.repaired)
			}
			if got.start == nil || got.start.Description != "" {
				t.Fatalf("start = %+v, want no description derived from raw-invalid arguments", got.start)
			}
			// The end event's ArgumentsJSON matches the reload path: valid JSON
			// is canonicalized (compacted + HTML-escaped) exactly as the transcript
			// persistence path encodes it; invalid-JSON bytes are preserved raw.
			expectedArgsJSON := string(args)
			if json.Valid(args) {
				if canonical, err := json.Marshal(json.RawMessage(args)); err == nil {
					expectedArgsJSON = string(canonical)
				}
			}
			if got.end == nil || got.end.ArgumentsJSON != expectedArgsJSON {
				t.Fatalf("end = %+v, want ArgumentsJSON matching reload (canonical for valid JSON, raw for invalid)", got.end)
			}
		})
	}
}

func TestSession_PreToolUseHookDenialCannotOverrideInvalidRawArgumentsIssue831(t *testing.T) {
	t.Parallel()
	sess, recordedPrompts := newPreToolUseHookSession(t, `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"hook denial"}}`)
	args := []byte(`{"next":"send_and_end_turn","content":"top-level"}` + strings.Repeat(" ", tool.MaxToolArgumentBytes+1-len(`{"next":"send_and_end_turn","content":"top-level"}`)))

	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "issue831-hook-deny-raw", Name: "communicate", Arguments: args}, "")
	if !res.IsError || !res.PrevalOnly || res.FullOutput != fmt.Sprintf("tool arguments too large: %d bytes exceeds the %d byte limit", len(args), tool.MaxToolArgumentBytes) {
		t.Fatalf("result = %+v, want raw prevalidation error", res)
	}
	sess.Close()
	prompts := recordedPrompts()
	if len(prompts) != 1 || prompts[0] != "input=null" {
		t.Fatalf("hook prompts = %d/%q, want one bounded null input", len(prompts), boundedStringForIssue831(prompts))
	}
}

func TestSession_PreToolUseHookCanDenyOrUpdateValidSchemaInvalidArgumentsIssue831(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		hookResponse string
		wantError    bool
		wantPreval   bool
		wantOutput   string
		wantUpdated  bool
	}{
		{
			name:         "deny",
			hookResponse: `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"hook denial"}}`,
			wantError:    true,
			wantOutput:   "hook denial",
		},
		{
			name:         "update",
			hookResponse: `{"hookSpecificOutput":{"permissionDecision":"allow","updatedInput":{"next":"send_and_end_turn"}}}`,
			wantError:    true,
			wantPreval:   true,
			wantUpdated:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, recordedPrompts := newPreToolUseHookSession(t, tc.hookResponse)
			callID := "issue831-hook-schema-" + tc.name
			observed := make(chan *events.ToolCallEndData, 1)
			go func() {
				var end *events.ToolCallEndData
				for event := range sess.Events() {
					if data, ok := event.Data.(events.ToolCallEndData); ok && data.CallID == callID {
						data := data
						end = &data
					}
				}
				observed <- end
			}()

			res := sess.execTool(context.Background(), llm.ToolCallData{ID: callID, Name: "communicate", Arguments: json.RawMessage(`{"next":"not-a-valid-next","content":"top-level","output":{"message":"","data":{},"artifacts":[]}}`)}, "")
			if res.IsError != tc.wantError || res.PrevalOnly != tc.wantPreval || (tc.wantOutput != "" && res.FullOutput != tc.wantOutput) {
				t.Fatalf("result = %+v, want error=%t preval=%t output=%q", res, tc.wantError, tc.wantPreval, tc.wantOutput)
			}
			sess.Close()
			end := <-observed
			prompts := recordedPrompts()
			if len(prompts) != 1 || prompts[0] == "input=null" || !strings.Contains(prompts[0], `"next":"not-a-valid-next"`) {
				t.Fatalf("valid schema-invalid input did not reach hook: %q", boundedStringForIssue831(prompts))
			}
			// The end event carries the model's original argument bytes (before
			// hook updates) so live display matches reload, which uses
			// SentArguments() = the original valid-JSON bytes. The hook update
			// is applied to the call for dispatch but does not override the
			// event's ArgumentsJSON.
			if tc.wantUpdated && (end == nil || !strings.Contains(end.ArgumentsJSON, `"next":"not-a-valid-next"`)) {
				t.Fatalf("updated raw-valid call end = %+v, want original model args (not hook-updated form)", end)
			}
		})
	}
}

func TestSession_PreToolUseHookStillReceivesValidSchemaInvalidArgumentsIssue831(t *testing.T) {
	t.Parallel()
	sess, recordedPrompts := newPreToolUseHookSession(t, `{}`)

	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "issue831-hook-schema", Name: "communicate", Arguments: json.RawMessage(`{"next":"not-a-valid-next","content":"top-level","output":{"message":"","data":{},"artifacts":[]}}`)}, "")
	if !res.IsError || !res.PrevalOnly {
		t.Fatalf("result = %+v, want schema prevalidation failure", res)
	}
	sess.Close()
	prompts := recordedPrompts()
	if len(prompts) != 1 || prompts[0] == "input=null" || !strings.Contains(prompts[0], `"next":"not-a-valid-next"`) {
		t.Fatalf("valid schema-invalid input did not reach hook: %q", boundedStringForIssue831(prompts))
	}
}

func boundedStringForIssue831(values []string) string {
	if len(values) == 0 {
		return ""
	}
	const outputLimit = 200
	if len(values[0]) <= outputLimit {
		return values[0]
	}
	return values[0][:outputLimit] + "…"
}

func TestCommunicateSchemaIsUniformAcrossRoles(t *testing.T) {
	t.Parallel()
	child := SessionConfig{}
	child.spawn.depth = 1
	child.spawn.parentSessionID = "parent-session"
	for _, cfg := range []SessionConfig{{}, {NonInteractive: true}, child} {
		s := newAskTestSession(t, cfg)
		found := false
		for _, def := range s.ToolDefinitions() {
			if def.Name != "communicate" {
				continue
			}
			found = true
			props, _ := def.Parameters["properties"].(map[string]any)
			if len(props) != 3 || props["content"] == nil || props["next"] == nil || props["output"] == nil {
				t.Fatalf("advertised properties = %#v, want only content, next, output", props)
			}
			for key, want := range map[string]string{"content": "string", "next": "string", "output": "object"} {
				prop, _ := props[key].(map[string]any)
				if prop["type"] != want || (key == "next" && prop["default"] != tool.CommunicateNextSendAndEndTurn) {
					t.Fatalf("property %s = %#v, want type %s and next default %q", key, prop, want, tool.CommunicateNextSendAndEndTurn)
				}
			}
			if req, _ := def.Parameters["required"].([]string); len(req) != 1 || req[0] != "content" {
				t.Fatalf("required = %#v, want [content]", def.Parameters["required"])
			}
		}
		if !found {
			t.Fatal("communicate not advertised")
		}
	}
}

func TestCommunicateCustomSchemaUsesPresenceNotTruthiness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typ, value string }{{"boolean", "false"}, {"integer", "0"}, {"null", "null"}} {
		t.Run(tc.typ, func(t *testing.T) {
			t.Parallel()
			profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": tc.typ})
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return quietYieldResponse("progress", `{"content":"working","next":"send_and_continue"}`)
			}, func(llm.Request) llm.Response {
				return quietYieldResponse("structured-only", `{"output":`+tc.value+`}`)
			}, func(llm.Request) llm.Response {
				return quietYieldResponse("final", `{"content":"done","output":`+tc.value+`}`)
			})
			s := newSession(t, withAdapter(adapter), withProfile(profile))
			if reply, err := s.ProcessInput(tripwireCtx(t), "start", nil); err != nil || reply != "done" {
				t.Fatalf("reply=%q, err=%v, want done", reply, err)
			}
			if communicateToolResult(t, s, "progress").IsError || !communicateToolResult(t, s, "structured-only").IsError || communicateToolResult(t, s, "final").IsError {
				t.Fatal("omitted progress output and present final output must pass, and structured-only reply must fail")
			}
			if out, err := json.Marshal(s.communicateStructured()); err != nil || s.communicateStructured() == nil || string(out) != tc.value {
				t.Fatalf("captured output=%s, err=%v, want present %s", out, err, tc.value)
			}
		})
	}
}

func TestCommunicateExplicitDefaultOutputSchema(t *testing.T) {
	t.Parallel()
	defaultOutput := tool.DefCommunicate().Parameters["properties"].(map[string]any)["output"].(map[string]any)
	for _, tc := range []struct {
		name, args  string
		wantError   bool
		wantQuiet   bool
		wantFinal   bool
		wantOutput  string
		copyBinding bool
	}{
		{name: "final without output", args: `{"content":"done"}`, wantError: true},
		{name: "copied binding rejects final without output", args: `{"content":"done"}`, wantError: true, copyBinding: true},
		{name: "progress without output", args: `{"content":"working","next":"send_and_continue"}`},
		{name: "quiet notification", args: `{"content":"no action needed","next":"log_quietly_and_end_turn"}`, wantQuiet: true},
		{name: "quiet with empty output object rejected under bound schema", args: `{"content":"no action needed","next":"log_quietly_and_end_turn","output":{}}`, wantError: true},
		{name: "empty object rejected under bound schema", args: `{}`, wantError: true},
		{name: "final with empty object", args: `{"content":"done","output":{}}`, wantFinal: true, wantOutput: `{}`},
		{name: "missing top-level message rejected under bound schema", args: `{"output":{"message":"nested"}}`, wantError: true},
		{name: "blank top-level message uses output.message", args: `{"content":"   ","output":{"message":"nested report","data":{"ok":true}}}`, wantFinal: true, wantOutput: `{"data":{"ok":true},"message":"nested report"}`},
		{name: "blank top-level and blank output.message rejected", args: `{"content":"   ","output":{"message":"   "}}`, wantError: true},
		{name: "output encoded as string", args: `{"content":"done","output":"{}"}`, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), defaultOutput)
			if tc.copyBinding {
				profile = NewOpenAIProfile("gpt-5.2").WithCommunicateOverridesFrom(profile)
			}
			s := newSession(t, withProfile(profile))
			ctx := context.WithValue(t.Context(), communicateEntryKindKey{}, EntryNotification)
			res := s.execTool(ctx, rawCommunicateCall("explicit-default-schema", tc.args), "")
			if res.IsError != tc.wantError {
				t.Fatalf("IsError=%v, want %v; ToolState=%s", res.IsError, tc.wantError, res.ToolState)
			}
			if gotQuiet, gotFinal := s.quietlyYielded(), s.communicated(); gotQuiet != tc.wantQuiet || gotFinal != tc.wantFinal {
				t.Fatalf("quiet=%v, final=%v; want quiet=%v, final=%v", gotQuiet, gotFinal, tc.wantQuiet, tc.wantFinal)
			}
			if tc.wantOutput != "" {
				if got, err := json.Marshal(s.communicateStructured()); err != nil || string(got) != tc.wantOutput {
					t.Fatalf("captured output=%s, err=%v, want %s", got, err, tc.wantOutput)
				}
			}
		})
	}
}

func TestCommunicateOptionalOutputEmitsNoRepairNotice(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "message only", args: `{"content":"done"}`},
		{name: "progress without output", args: `{"content":"working","next":"send_and_continue"}`},
		{name: "quiet log note", args: `{"content":"no action needed","next":"log_quietly_and_end_turn"}`},
		{name: "partial default output", args: `{"content":"done","output":{"data":{"sum":1000}}}`},
		{name: "empty default output", args: `{"content":"done","output":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withStateDir(t.TempDir()))
			repairedCh := drainRepairedEvents(s)
			if strings.Contains(tc.args, "log_quietly_and_end_turn") {
				enqueueCompletedJobNotification(t, s, "notify-repair")
			}
			res := s.execTool(t.Context(), rawCommunicateCall("valid-"+tc.name, tc.args), "")
			if res.IsError {
				t.Fatalf("execTool(%s) failed: %s", tc.args, res.FullOutput)
			}
			s.Close()
			if repaired := <-repairedCh; len(repaired) != 0 {
				t.Fatalf("schema-valid communicate(%s) emitted spurious repair notice: %+v", tc.args, repaired)
			}
		})
	}
}

func TestRestoredLegacyPromptEmitsCommunicateContractDiffOnce(t *testing.T) {
	t.Parallel()
	legacyPrompt := "Legacy prompt fixture. Use communicate with end_turn=false for updates and communicate({}) to wait."
	upgradedPrompt := "Upgraded prompt fixture. Use communicate with next=\"log_quietly_and_end_turn\" to end quietly."
	legacyWhiteboardPrompt := "Prompt. Use communicate with next=\"log_quietly_and_end_turn\" to end quietly. Update notes_agent_set before reporting: a single `note` string holding the mission/progress line."
	upgradedWhiteboardPrompt := "Prompt. Use communicate with next=\"log_quietly_and_end_turn\" to end quietly. Update notes_agent_set before reporting: a single `content` string holding the mission/progress line."

	setupLegacySession := func(t *testing.T, stateDir string, prompt, resultTool string, withInitialTurn bool) string {
		t.Helper()
		seedToolName := resultTool
		if seedToolName == "" {
			seedToolName = tool.DefaultResultToolName
		}
		s := newSession(t, withDir(stateDir), withSteps(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID: "seed-call", Name: seedToolName, Arguments: json.RawMessage(`{"content":"seed","next":"send_and_end_turn"}`), Type: "function",
			})
		}), withConfig(SessionConfig{
			StateDir:       stateDir,
			ResultToolName: resultTool,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
				envProbes:           fixedEnvProbes(),
			},
		}))
		if withInitialTurn {
			if _, err := s.ProcessInput(tripwireCtx(t), "seed turn", nil); err != nil {
				t.Fatalf("seed ProcessInput: %v", err)
			}
		}
		id := s.ID()
		s.Close()
		rewriteLegacyForkHeader(t, stateDir, id, prompt)
		meta, err := schema.LoadSessionMeta(stateDir, id)
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		meta.LaunchSystemPrompt = ""
		meta.LaunchEnvBaseline.CommunicateContract = ""
		if !withInitialTurn {
			meta.EnvContext = nil
		}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		return id
	}

	for _, tc := range []struct {
		name            string
		prompt          string
		resultTool      string
		withInitialTurn bool
		entryKind       EntryKind
		wantDiff        bool
	}{
		{
			name:            "legacy_user_input_emits_once_and_replays_silently",
			prompt:          legacyPrompt,
			withInitialTurn: true,
			entryKind:       EntryUserInput,
			wantDiff:        true,
		},
		{
			name:            "legacy_notification_first_wake_emits_before_steering",
			prompt:          legacyPrompt,
			withInitialTurn: false,
			entryKind:       EntryNotification,
			wantDiff:        true,
		},
		{
			name:            "legacy_custom_result_tool_named_respond",
			prompt:          "Legacy prompt fixture. Call respond({}) when waiting.",
			resultTool:      "respond",
			withInitialTurn: true,
			entryKind:       EntryUserInput,
			wantDiff:        true,
		},
		{
			name:            "legacy_whiteboard_note_emits_contract_diff",
			prompt:          legacyWhiteboardPrompt,
			withInitialTurn: true,
			entryKind:       EntryUserInput,
			wantDiff:        true,
		},
		{
			name:            "upgraded_prompt_emits_no_contract_diff",
			prompt:          upgradedPrompt,
			withInitialTurn: true,
			entryKind:       EntryUserInput,
			wantDiff:        false,
		},
		{
			name:            "upgraded_whiteboard_prompt_emits_no_contract_diff",
			prompt:          upgradedWhiteboardPrompt,
			withInitialTurn: true,
			entryKind:       EntryUserInput,
			wantDiff:        false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			id := setupLegacySession(t, stateDir, tc.prompt, tc.resultTool, tc.withInitialTurn)

			toolName := tc.resultTool
			if toolName == "" {
				toolName = tool.DefaultResultToolName
			}
			finalResp := func(msg string) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "done-" + msg,
					Name:      toolName,
					Arguments: json.RawMessage(`{"content":` + mustJSONString(msg) + `,"next":"send_and_end_turn"}`),
					Type:      "function",
				})
			}

			r1 := restoreQueuePersistTestSessionWith(t, stateDir, id, RestoreSessionConfig{
				testOnly: testConfig{
					skipGitSnapshot: true,
					noSyncJobStore:  true,
					envProbes:       fixedEnvProbes(),
				},
			})
			adapter1 := newFakeAdapter("openai", func(llm.Request) llm.Response { return finalResp("first") }, func(llm.Request) llm.Response { return finalResp("second") })
			r1.client.Register(adapter1)
			if tc.entryKind == EntryNotification {
				enqueueCompletedJobNotification(t, r1, "job_legacy_restore")
				if _, err := r1.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatalf("ProcessInputKind(notification): %v", err)
				}
			} else {
				if _, err := r1.ProcessInput(tripwireCtx(t), "after restore", nil); err != nil {
					t.Fatalf("ProcessInput(turn 1): %v", err)
				}
			}
			reqs1 := adapter1.Requests()
			if len(reqs1) != 1 {
				t.Fatalf("restored turn 1 requests = %d, want 1", len(reqs1))
			}
			if gotSys := reqs1[0].Messages[0].Text(); gotSys != tc.prompt {
				t.Fatalf("saved system prompt was altered (prefix cache broken):\ngot  %q\nwant %q", gotSys, tc.prompt)
			}
			contractCount := 0
			for _, msg := range reqs1[0].Messages {
				txt := msg.Text()
				if strings.Contains(txt, "<environment_context>") && strings.Contains(txt, "communicate contract:") {
					contractCount++
					if !strings.Contains(txt, toolName) ||
						!strings.Contains(txt, schema.CommunicateNextSendAndEndTurn) ||
						!strings.Contains(txt, schema.CommunicateNextSendAndContinue) ||
						!strings.Contains(txt, schema.CommunicateNextLogQuietlyAndEndTurn) {
						t.Fatalf("contract diff missing result tool or next values:\n%s", txt)
					}
					if strings.Contains(tc.prompt, "notes_agent_set") && !strings.Contains(txt, `notes_agent_set uses required "content"`) {
						t.Fatalf("contract diff missing whiteboard content guidance:\n%s", txt)
					}
				}
			}
			if want := map[bool]int{false: 0, true: 1}[tc.wantDiff]; contractCount != want {
				t.Fatalf("first restored request contract diff count = %d, want %d", contractCount, want)
			}
			beforeSecondTurn := countEnvironmentTurns(r1)
			if _, err := r1.ProcessInput(tripwireCtx(t), "follow up", nil); err != nil {
				t.Fatalf("ProcessInput(turn 2): %v", err)
			}
			if countEnvironmentTurns(r1) != beforeSecondTurn {
				t.Fatalf("second turn in same process re-emitted environment turn: before=%d after=%d", beforeSecondTurn, countEnvironmentTurns(r1))
			}
			r1.Close()

			r2 := restoreQueuePersistTestSessionWith(t, stateDir, id, RestoreSessionConfig{
				testOnly: testConfig{
					skipGitSnapshot: true,
					noSyncJobStore:  true,
					envProbes:       fixedEnvProbes(),
				},
			})
			adapter2 := newFakeAdapter("openai", func(llm.Request) llm.Response { return finalResp("third") })
			r2.client.Register(adapter2)
			defer r2.Close()
			beforeSecondRestoreTurn := countEnvironmentTurns(r2)
			if _, err := r2.ProcessInput(tripwireCtx(t), "after second restore", nil); err != nil {
				t.Fatalf("ProcessInput(second restore): %v", err)
			}
			if countEnvironmentTurns(r2) != beforeSecondRestoreTurn {
				t.Fatalf("second restore duplicated environment turn (ReplayBlock missed communicate contract): before=%d after=%d",
					beforeSecondRestoreTurn, countEnvironmentTurns(r2))
			}
		})
	}
}

func TestCommunicateBoundaryStateMachine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "None -> Settled",
			run: func(t *testing.T) {
				s := newSession(t)
				s.mu.Lock()
				s.state = SessionProcessing
				s.mu.Unlock()
				s.beginCommunicateRound()
				if !s.acceptCommunicateTerminal(t.Context(), "msg", "reply", "out", nil) {
					t.Fatal("expected terminal communicate to be accepted")
				}
				if s.comm.phase != commBoundarySettled || !s.comm.roundVisible || !s.communicated() || !s.communicatedUnblocked() || s.quietlyYielded() {
					t.Fatalf("after accept: comm=%+v", s.comm)
				}
				done, text, err := s.deliverIfCommunicated(t.Context(), false)
				if err != nil || !done || text != "reply" {
					t.Fatalf("deliverIfCommunicated = done:%v text:%q err:%v, want done=true reply=reply", done, text, err)
				}
				if s.comm.phase != commBoundarySettled || s.latestReport.phase != commBoundarySettled || s.State() != SessionIdle {
					t.Fatalf("after deliver: phase=%v latest=%v state=%v", s.comm.phase, s.latestReport.phase, s.State())
				}
			},
		},
		{
			name: "None -> StopPending -> Settled",
			run: func(t *testing.T) {
				s := newSession(t)
				installCommunicateStopHook(s, func() string { return `{}` })
				s.mu.Lock()
				s.state = SessionProcessing
				s.mu.Unlock()
				s.beginCommunicateRound()
				ctx := context.WithValue(t.Context(), ctxToolCallID, "call-pending")
				if !s.acceptCommunicateTerminal(ctx, "msg", "reply", "out", nil) {
					t.Fatal("expected terminal communicate to be accepted")
				}
				if s.comm.phase != commBoundaryStopPending || s.comm.stopPendingCallID != "call-pending" || s.latestReport.phase != commBoundaryNone {
					t.Fatalf("after pending accept: comm=%+v latest=%+v", s.comm, s.latestReport)
				}
				done, text, err := s.deliverIfCommunicated(ctx, false)
				if err != nil || !done || text != "reply" {
					t.Fatalf("deliverIfCommunicated = done:%v text:%q err:%v", done, text, err)
				}
				if s.comm.phase != commBoundarySettled || s.latestReport.phase != commBoundarySettled || s.execution.acceptedCommunicateCallID != "call-pending" {
					t.Fatalf("after settle: phase=%v latest=%v callID=%q", s.comm.phase, s.latestReport.phase, s.execution.acceptedCommunicateCallID)
				}
			},
		},
		{
			name: "None -> StopPending -> StopBlocked -> RoundVisible -> Settled",
			run: func(t *testing.T) {
				s := newSession(t)
				var calls atomic.Int32
				installCommunicateStopHook(s, func() string {
					if calls.Add(1) == 1 {
						return `{"decision":"block","reason":"verify first"}`
					}
					return `{}`
				})
				s.mu.Lock()
				s.state = SessionProcessing
				s.mu.Unlock()
				s.beginCommunicateRound()
				if !s.acceptCommunicateTerminal(t.Context(), "first", "first", "", nil) {
					t.Fatal("expected first terminal communicate to win")
				}
				if done, _, err := s.deliverIfCommunicated(t.Context(), false); err != nil || done {
					t.Fatalf("round 1 deliverIfCommunicated = done:%v err:%v, want blocked", done, err)
				}
				s.beginCommunicateRound()
				s.recordQuietYield()
				if s.acceptCommunicateTerminal(t.Context(), "second", "second", "", nil) {
					t.Fatal("competing visible communicate must lose to blocked first winner")
				}
				if s.comm.phase != commBoundaryStopBlocked || !s.comm.roundVisible || s.quietlyYielded() {
					t.Fatalf("after competing visible call: comm=%+v", s.comm)
				}
				done, text, err := s.deliverIfCommunicated(t.Context(), false)
				if err != nil || !done || text != "first" {
					t.Fatalf("round 2 deliverIfCommunicated = done:%v text:%q err:%v, want first", done, text, err)
				}
				if s.comm.phase != commBoundarySettled || s.quietlyYielded() {
					t.Fatalf("after settle: comm=%+v", s.comm)
				}
			},
		},
		{
			name: "Quiet + batchBlocked cleared",
			run: func(t *testing.T) {
				s := newSession(t)
				s.beginCommunicateRound()
				s.recordQuietYield()
				if !s.comm.roundQuiet || !s.quietlyYielded() {
					t.Fatalf("after recordQuietYield: comm=%+v", s.comm)
				}
				s.clearQuietBoundaryForBatchStop()
				if s.comm.phase != commBoundaryNone || s.comm.roundQuiet || s.quietlyYielded() {
					t.Fatalf("after clearQuietBoundaryForBatchStop: comm=%+v", s.comm)
				}
			},
		},
		{
			name: "canRecordAttentionNoAction is read-only, reportRequired quiet settle is no-op, and stale lease keeps SessionProcessing",
			run: func(t *testing.T) {
				s, c, lease := newAttentionDelegateTestSession(t, t.TempDir(), newFakeAdapter("openai"))
				c.mu.Lock()
				versionBefore := c.evidenceVersion
				c.mu.Unlock()

				eligible, err := c.canRecordAttentionNoAction(lease)
				if err != nil || !eligible {
					t.Fatalf("canRecordAttentionNoAction = %t, %v; want true, nil", eligible, err)
				}
				snap, err := c.completionSnapshot(lease)
				if err != nil {
					t.Fatalf("completionSnapshot: %v", err)
				}
				c.mu.Lock()
				versionAfter := c.evidenceVersion
				c.mu.Unlock()
				if snap.outcome != children.NoOutcome || versionAfter != versionBefore {
					t.Fatalf("read-only probe mutated state: outcome=%v version=%d->%d", snap.outcome, versionBefore, versionAfter)
				}

				// Escalated reportRequired delegate with quiet boundary: finishReplyBoundary
				// rechecks via recordAttentionNoAction safely without latching outcome.
				if err := c.escalateCompletionRequirement(lease); err != nil {
					t.Fatalf("escalateCompletionRequirement: %v", err)
				}
				attnCtx := context.WithValue(
					context.WithValue(t.Context(), delegateRunLeaseContextKey{}, lease),
					communicateEntryKindKey{}, EntryDelegateAttention,
				)
				s.mu.Lock()
				s.state = SessionProcessing
				s.mu.Unlock()
				s.beginCommunicateRound()
				s.recordQuietYield()
				done, _, err := s.finishReplyBoundary(attnCtx, SessionIdle, false, "", nil)
				if err != nil || !done || s.State() != SessionIdle {
					t.Fatalf("reportRequired quiet finishReplyBoundary = done:%t err:%v state:%v; want done, nil, idle", done, err, s.State())
				}
				snap, err = c.completionSnapshot(lease)
				if err != nil || snap.outcome != children.NoOutcome {
					t.Fatalf("reportRequired snapshot = %+v, err=%v; want outcome=None", snap, err)
				}

				s.mu.Lock()
				s.state = SessionProcessing
				s.mu.Unlock()
				if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "stale"}); err != nil {
					t.Fatalf("FinishGeneration: %v", err)
				}
				done, _, err = s.finishReplyBoundary(attnCtx, SessionIdle, false, "", nil)
				if err == nil || done || s.State() != SessionProcessing {
					t.Fatalf("stale finishReplyBoundary = done:%t err:%v state:%v; want error, done=false, state=processing", done, err, s.State())
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

func TestKeepingReportRestoresSettledReportWhenFollowUpAbortsBeforeStopSettles(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return quietYieldResponse("settled-call", `{"content":"settled report","output":{"message":"settled summary","data":{"version":1}}}`)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("aborted-call", `{"content":"aborted follow-up","output":{"message":"aborted summary","data":{"version":2}}}`)
		},
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	installCommunicateStopHook(s, func() string { return `{}` })

	ctx := tripwireCtx(t)
	const wantReply = `{"message":"settled summary","data":{"version":1},"artifacts":[]}`
	reply, err := s.ProcessInput(ctx, "initial work", nil)
	if err != nil || reply != wantReply {
		t.Fatalf("initial ProcessInput = (%q, %v), want (%q, nil)", reply, err, wantReply)
	}

	execFault := errors.New("tool batch aborted before stop")
	enqueueCompletedJobNotification(t, s, "followup-job")
	faultCtx := context.WithValue(ctx, sessionLifecycleFaultsKey{}, map[string]error{"exec_tools": execFault})
	res, err := s.keepingReport(s.ProcessInputKind)(faultCtx, "", nil, EntryNotification)
	if !errors.Is(err, execFault) {
		t.Fatalf("keepingReport err = %v, want preserved %v", err, execFault)
	}
	if res != wantReply {
		t.Fatalf("keepingReport res = %q, want %q", res, wantReply)
	}

	inputs := delegateTerminalRunInputs{runErr: err}
	inputs.captureCommunicateReport(s)
	if !inputs.communicated || !inputs.structuredResultPresent || !errors.Is(inputs.runErr, execFault) {
		t.Fatalf("captureCommunicateReport = communicated:%t structuredPresent:%t runErr:%v, want settled report and preserved error", inputs.communicated, inputs.structuredResultPresent, inputs.runErr)
	}
	gotStructured, marshalErr := json.Marshal(inputs.structuredResult)
	if marshalErr != nil || string(gotStructured) != `{"data":{"version":1},"message":"settled summary"}` {
		t.Fatalf("captured structuredResult = %s (err=%v), want prior settled output", gotStructured, marshalErr)
	}
}

func TestStopHookContinuationPreservesOrInjectsInFlightSteer(t *testing.T) {
	t.Parallel()
	t.Run("stop_allows_after_check_leaves_steer_for_carrier", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		probePath := filepath.Join(dir, "check.txt")
		if err := os.WriteFile(probePath, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var s *Session
		steered := false
		carrierSawSteer := make(chan struct{})
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return quietYieldResponse("draft-reply", `{"content":"draft reply"}`)
		}, func(llm.Request) llm.Response {
			if !steered {
				steered = true
				if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
					ClientMutationID: "steer-during-stop-check",
					Input:            []appwire.InputItem{{Type: "text", Text: "STEER_DURING_STOP_CHECK"}},
				}); err != nil {
					t.Errorf("AcceptClientMutationSteer: %v", err)
				}
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "check-file",
				Name:      "read_file",
				Arguments: json.RawMessage(`{"file_path":` + mustJSONString(probePath) + `}`),
				Type:      "function",
			})
		}, func(req llm.Request) llm.Response {
			if requestContainsText(req, "STEER_DURING_STOP_CHECK") {
				close(carrierSawSteer)
			}
			return quietYieldResponse("carrier-reply", `{"content":"handled steer"}`)
		})
		s = newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()))
		if err := s.ensureClientMutationStore(); err != nil {
			t.Fatal(err)
		}
		var stopCalls atomic.Int32
		installCommunicateStopHook(s, func() string {
			if stopCalls.Add(1) == 1 {
				return `{"decision":"block","reason":"read check.txt before finishing"}`
			}
			return `{}`
		})

		ctx := tripwireCtx(t)
		if _, err := s.ProcessInput(ctx, "answer after checking", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		select {
		case <-carrierSawSteer:
		default:
			t.Fatal("in-flight steer during Stop-hook check was consumed before Stop allowed the reply; carrier never ran")
		}
	})

	t.Run("stop_blocks_again_injects_steer_into_next_round", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		probePath := filepath.Join(dir, "check.txt")
		if err := os.WriteFile(probePath, []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var s *Session
		steered := false
		nextRoundSawSteer := false
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return quietYieldResponse("draft-reply", `{"content":"draft reply"}`)
		}, func(llm.Request) llm.Response {
			if !steered {
				steered = true
				if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
					ClientMutationID: "steer-during-second-block",
					Input:            []appwire.InputItem{{Type: "text", Text: "STEER_DURING_SECOND_BLOCK"}},
				}); err != nil {
					t.Errorf("AcceptClientMutationSteer: %v", err)
				}
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "check-file-1",
				Name:      "read_file",
				Arguments: json.RawMessage(`{"file_path":` + mustJSONString(probePath) + `}`),
				Type:      "function",
			})
		}, func(req llm.Request) llm.Response {
			nextRoundSawSteer = requestContainsText(req, "STEER_DURING_SECOND_BLOCK")
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "check-file-2",
				Name:      "read_file",
				Arguments: json.RawMessage(`{"file_path":` + mustJSONString(probePath) + `}`),
				Type:      "function",
			})
		})
		s = newSession(t, withDir(dir), withAdapter(adapter), withStateDir(t.TempDir()))
		if err := s.ensureClientMutationStore(); err != nil {
			t.Fatal(err)
		}
		var stopCalls atomic.Int32
		installCommunicateStopHook(s, func() string {
			if stopCalls.Add(1) <= 2 {
				return `{"decision":"block","reason":"keep checking"}`
			}
			return `{}`
		})

		ctx := tripwireCtx(t)
		reply, err := s.ProcessInput(ctx, "answer after two checks", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if !nextRoundSawSteer {
			t.Fatal("when Stop blocked again, pending steer was not injected before the next model request")
		}
		if reply != "draft reply" {
			t.Fatalf("reply = %q, want %q", reply, "draft reply")
		}
	})
}

func TestAskUser_AnswerLinkInlineSuccessiveQuestions(t *testing.T) {
	t.Parallel()
	sess, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	ctx := tripwireCtx(t)
	fifoDir := t.TempDir()
	readyFIFO := filepath.Join(fifoDir, "ready")
	releaseFIFO := filepath.Join(fifoDir, "release")
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("FIFO execution barrier is supported on Darwin and Linux, not %s", runtime.GOOS)
	}
	if output, err := exec.Command("mkfifo", readyFIFO, releaseFIFO).CombinedOutput(); err != nil {
		t.Fatalf("create execution barrier FIFOs: %v: %s", err, output)
	}
	shellArgs, err := json.Marshal(map[string]any{
		"command": "printf x > '" + readyFIFO + "'; cat '" + releaseFIFO + "' >/dev/null",
	})
	if err != nil {
		t.Fatal(err)
	}
	adapter.setStepAt(0, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(
			agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()),
			llm.ToolCallData{ID: "barrier", Name: "shell", Arguments: shellArgs},
		)
	})
	adapter.appendSteps(func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask2", agenttest.AskUserArgsValid()))
	})
	adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "completed") })
	process := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(ctx, "which db should we use?", nil)
		process <- err
	}()
	marker, err := readFIFOByte(ctx, readyFIFO)
	if err != nil || marker != 'x' {
		t.Fatalf("execution barrier marker=%q err=%v", marker, err)
	}
	if !sess.HasPendingAsk() {
		t.Fatal("first question was not pending while execution A was active")
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "inline-answer",
		Input:            clientMutationInput("clarify before answer", nil, nil),
	}); err != nil {
		t.Fatal(err)
	}
	if err := writeFIFO(ctx, releaseFIFO, "continue"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-process:
		if err != nil {
			t.Fatalf("first execution: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("first execution did not finish: %v", ctx.Err())
	}
	var questions []string
	for _, turn := range answerLinkRecords(t, sess) {
		if turn.Kind == schema.TurnToolResults {
			for _, part := range turn.Message.Content {
				if part.ToolResult != nil && part.ToolResult.Name == "ask_user" {
					questions = append(questions, turn.TurnID)
				}
			}
		}
	}
	if len(questions) != 2 || questions[0] == "" || questions[0] != questions[1] || !sess.HasPendingAsk() {
		t.Fatalf("successive questions must belong to execution A and leave the second pending: questions=%v pending=%v", questions, sess.HasPendingAsk())
	}
	firstQuestion := questions[0]
	if _, err := sess.ProcessInput(ctx, "answer second question", nil); err != nil {
		t.Fatal(err)
	}

	var completion string
	inlineRecorded := false
	for _, turn := range answerLinkRecords(t, sess) {
		if turn.Kind == schema.TurnSteering && turn.ClientMutationID == "inline-answer" {
			inlineRecorded = true
			if turn.TurnID != firstQuestion {
				t.Fatalf("inline steering was stamped into execution %s, want execution A %s", turn.TurnID, firstQuestion)
			}
			for _, linked := range turn.AnswerToTurnIDs {
				if linked == firstQuestion {
					t.Fatalf("inline answer retained a self-link: execution=%s links=%v", turn.TurnID, turn.AnswerToTurnIDs)
				}
			}
		}
		if turn.Communicate != nil && turn.Communicate.EndTurn {
			completion = turn.TurnID
		}
	}
	if !inlineRecorded {
		t.Fatal("accepted inline answer was not recorded")
	}
	if completion == "" || completion == firstQuestion {
		t.Fatalf("second answer did not complete a later execution: completion=%s question=%s", completion, firstQuestion)
	}

	index, err := transcriptindex.Open(sess.TranscriptPath(), filepath.Join(t.TempDir(), "index"))
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	matches, _, err := index.AnswerContinuation(ctx, firstQuestion, completion, nil)
	if err != nil {
		t.Fatalf("continuation lookup for completion %s from question %s: %v", completion, firstQuestion, err)
	}
	if !matches {
		t.Fatalf("completion %s did not continue question %s", completion, firstQuestion)
	}
}

// readFIFOByte uses a context-bound helper process so cancellation can interrupt
// a FIFO open even when the execution never reaches its writer.
func readFIFOByte(ctx context.Context, path string) (byte, error) {
	cmd := exec.CommandContext(ctx, "cat", path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	type result struct {
		marker byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		var marker [1]byte
		_, readErr := io.ReadFull(stdout, marker[:])
		waitErr := cmd.Wait()
		if readErr == nil {
			readErr = waitErr
		}
		done <- result{marker: marker[0], err: readErr}
	}()
	select {
	case got := <-done:
		return got.marker, got.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// writeFIFO runs the blocking FIFO writer in a process that the tripwire can
// kill, rather than opening the FIFO in the test goroutine.
func writeFIFO(ctx context.Context, path, value string) error {
	cmd := exec.CommandContext(ctx, "sh", "-c", `printf '%s' "$2" > "$1"`, "fifo-writer", path, value)
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// communicate checks for an abort when the call starts and again after it has
// parsed and validated the call, before it delivers anything: a session aborted
// at either point gets the abort back, and the message is neither announced nor
// captured as the terminal result.
func TestCommunicateAbortDeliversNothing(t *testing.T) {
	t.Parallel()
	for _, abortOnCheck := range []int{1, 2} {
		t.Run(fmt.Sprintf("check %d", abortOnCheck), func(t *testing.T) {
			t.Parallel()
			assertCommunicateAbortedOnCheck(t, abortOnCheck)
		})
	}
}

func assertCommunicateAbortedOnCheck(t *testing.T, abortOnCheck int) {
	t.Helper()
	abortErr := errors.New("session aborted")
	checks := 0
	delivered, captured := 0, 0
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { delivered++; return nil },
		abort: func(context.Context) error {
			checks++
			if checks == abortOnCheck {
				return abortErr
			}
			return nil
		},
		drainSteering:   func() []steeringMessage { return nil },
		prependSteering: func([]steeringMessage) {},
		resultToolName:  func() string { return "communicate" },
		setCommunicateTerminal: func(context.Context, string, string, string, any) bool {
			captured++
			return true
		},
	}
	reg := tool.NewRegistry()
	if err := registerCommunicateTool(reg, deps); err != nil {
		t.Fatalf("registerCommunicateTool: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"content": "all done", "next": tool.CommunicateNextSendAndEndTurn})
	if err != nil {
		t.Fatal(err)
	}

	result := reg.ExecuteCall(context.Background(), &agenttest.DenyEnv{}, llm.ToolCallData{
		ID: "communicate-1", Name: "communicate", Arguments: raw, Type: "function",
	})
	if !result.IsError || !errors.Is(result.Err, abortErr) {
		t.Fatalf("result = %#v, want the abort error", result)
	}
	if checks != abortOnCheck || delivered != 0 || captured != 0 {
		t.Fatalf("abort checks = %d, delivered = %d, captured = %d; want %d, 0, 0", checks, delivered, captured, abortOnCheck)
	}
}

// standDownHarness is a served session on a fake clock with a notify counter,
// which is everything the notification stand-down's two failure paths need: the
// stand-down's whole output is "did it kick the serve loop, and when".
type standDownHarness struct {
	sess  *Session
	clock *agenttest.FakeClock

	// woken receives one value per notify(). The fake clock runs an AfterFunc
	// callback on its own goroutine (matching time.AfterFunc), so a retried wake
	// has to be waited for rather than counted; wakes covers the immediate case,
	// which the stand-down fires inline on the caller's goroutine.
	woken chan struct{}

	// drained receives one value per drain barrier the consumer observes; see
	// warningsMatching.
	drained chan struct{}

	// warned carries every delivered warning message. warningsMatching's
	// barrier only makes counts exact for warnings the TEST goroutine emitted
	// before it; a warning emitted from a clock callback has no such ordering,
	// so a test that waits for one waits here. Sends drop when full, which no
	// test in this file comes close to.
	warned chan string

	mu       sync.Mutex
	wakes    int
	warnings []string
}

func newStandDownHarness(t *testing.T, opts ...sessionOpt) *standDownHarness {
	t.Helper()
	h := &standDownHarness{
		clock:   agenttest.NewFakeClock(),
		woken:   make(chan struct{}, 64),
		drained: make(chan struct{}, 1),
		warned:  make(chan string, 64),
	}
	h.sess = newTestSessionForEnvctx(t, opts...)
	h.sess.clock = h.clock
	// A real drain, not a flag: ConsumeEventsLossless is the only writer of
	// authoritativeConsumer, and an unserved session never stands down at all.
	h.sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		// The drain barrier warningsMatching emits: nothing else in these
		// tests loads a prompt, so every one of these is a barrier.
		if ev.Kind == events.EventPromptLoaded {
			h.drained <- struct{}{}
			return
		}
		if ev.Kind != events.EventWarning {
			return
		}
		data, ok := ev.Data.(events.WarningData)
		if !ok {
			return
		}
		h.mu.Lock()
		h.warnings = append(h.warnings, data.Message)
		h.mu.Unlock()
		// After the append, so a test that returns from awaitWarning can read
		// an exact count immediately.
		select {
		case h.warned <- data.Message:
		default:
		}
	}, func() {})
	h.sess.SetNotifyFunc(func() {
		h.mu.Lock()
		h.wakes++
		h.mu.Unlock()
		select {
		case h.woken <- struct{}{}:
		default:
			t.Error("more wakes than this harness can hold; the stand-down is spinning")
		}
	})
	if err := h.sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	return h
}

func (h *standDownHarness) wakeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wakes
}

// warningsMatching counts delivered warnings containing substr. A warning
// travels emit -> the session's buffered event channel -> the
// ConsumeEventsLossless drain goroutine, so the count trails the emit: a
// buffered send never yields the processor, and at GOMAXPROCS=1 the drain
// goroutine stays runnable-but-unscheduled while the test goroutine reads a
// stale count. The barrier rides the same FIFO stream, so once the consumer
// hands it back every warning emitted before this call has been counted --
// which makes the counts exact, not merely eventual.
func (h *standDownHarness) warningsMatching(substr string) int {
	h.sess.emit(events.PromptLoadedData{Label: "warningsMatching drain barrier"})
	<-h.drained
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, w := range h.warnings {
		if strings.Contains(w, substr) {
			n++
		}
	}
	return n
}

// awaitWarning blocks until a delivered warning contains substr. A blocking
// receive is the assertion: the package test timeout fails the run if the
// warning never comes.
func (h *standDownHarness) awaitWarning(t *testing.T, substr string) {
	t.Helper()
	for message := range h.warned {
		if strings.Contains(message, substr) {
			return
		}
	}
}

// seedOwnedRunningTurn puts the durable slot in the state a live turn/start
// leaves behind: a name, and a pending execution that claims it.
func (h *standDownHarness) seedOwnedRunningTurn(t *testing.T) {
	t.Helper()
	if err := h.sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence++
		turnID := appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
		snapshot.ActiveTurnID = turnID
		snapshot.PendingExecutions["cm-owner"] = appwire.PendingMutation{
			ClientMutationID: "cm-owner",
			Method:           mutationstore.MethodStart,
			ExecutionState:   "accepted",
			TurnID:           turnID,
			ProjectionState:  appwire.MutationProjectionPending,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed an owned running turn: %v", err)
	}
	if !h.sess.runningTurnNameHasOwner() {
		t.Fatal("seeded slot has no owner; the test needs one")
	}
}

// failWrites makes every later durable mutation fail, which is the precondition
// both of this kata's paths need and neither can be reached without.
func (h *standDownHarness) failWrites(t *testing.T) error {
	t.Helper()
	injected := errors.New("injected client mutation write failure")
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return injected }
	return injected
}

// standDown drives one notification wake through the serve loop's shape: the
// loop dequeues the wake, hands it to the session, and the session decides
// whether to ask for another.
func (h *standDownHarness) standDown(t *testing.T) {
	t.Helper()
	if _, err := h.sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}
}

// TestNotificationStandDownDoesNotSpinWhileWritesFail is kata ajg5's first
// path. runningTurnNameHasOwner reads a matching pending execution as proof the
// name will be handed back, so the stand-down kicks the serve loop immediately.
// With store writes failing the pending turn can neither be claimed nor
// released, so the answer stays "owned" forever: the loop dequeues the wake,
// stands down, kicks, and dequeues again — the exact hot loop the owner check
// was added to prevent, reached by a different route.
//
// The loop below IS the serve loop: each iteration is one dequeue of a wake the
// previous stand-down asked for. A kick per iteration means it never terminates.
func TestNotificationStandDownDoesNotSpinWhileWritesFail(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	h.seedOwnedRunningTurn(t)
	h.failWrites(t)

	const serveLoopIterations = 10
	timersBefore := h.clock.BlockedCount()
	for range serveLoopIterations {
		h.standDown(t)
	}

	if got := h.wakeCount(); got != 0 {
		t.Fatalf("stand-downs kicked the serve loop %d times immediately (want 0): every kick is another dequeue of a wake that will stand down again, which is the spin",
			got)
	}
	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("armed retry timers = %d, want baseline %d plus exactly one: repeated stand-downs must coalesce into one paced wake",
			got, timersBefore)
	}

	// Paced, not dropped: the wake still arrives. A blocking receive is the
	// assertion -- the package test timeout fails the run if it never comes.
	h.clock.Advance(backoff.InitialDelay)
	<-h.woken
	if got := h.wakeCount(); got != 1 {
		t.Fatalf("wakes after the retry delay = %d, want exactly 1: the coalesced stand-downs owe one wake, not %d", got, got)
	}
}

// TestNotificationStandDownRetriesAfterAStorageFailure is kata ajg5's second
// path. mintRunningTurnID returns "" for a store that would not take the write
// just as it does for a name someone else holds, so the stand-down read a
// disk failure as a stale name: it warned and did NOT re-arm. Nothing else
// would — rootAttentionWake is still set, which is exactly what suppresses
// armRootDelegateAttention's notify and scheduleRootAttentionRetryLocked — so
// one transient write error left delegate attention waiting on a wake that was
// never coming.
func TestNotificationStandDownRetriesAfterAStorageFailure(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	h.failWrites(t)

	// No name is held: only the failing write stops this turn being named.
	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q, want empty: this path is about the store, not the name", got)
	}

	timersBefore := h.clock.BlockedCount()
	h.standDown(t)

	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("armed retry timers = %d, want baseline %d plus one: a storage failure says nothing about the name and must be retried",
			got, timersBefore)
	}
	if got := h.warningsMatching("a turn name is held"); got != 0 {
		t.Fatalf("storage failure emitted the stale-name warning %d times, want 0: no name is held here", got)
	}

	h.clock.Advance(backoff.InitialDelay)
	<-h.woken
	if got := h.wakeCount(); got != 1 {
		t.Fatalf("wakes after the retry delay = %d, want exactly 1: a transient write error must not strand the wake", got)
	}
}

// TestNotificationStandDownStillRefusesToWaitOnAnOwnerlessName keeps the guard
// this kata narrows rather than removes. A name held by no pending execution
// belongs to a turn that will never finish — a crash between reserving and
// releasing, or a release write that failed. Waiting on it IS the hot loop the
// guard exists for, so that case still says so once and stops.
func TestNotificationStandDownStillRefusesToWaitOnAnOwnerlessName(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	if err := h.sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence++
		snapshot.ActiveTurnID = appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
		return nil
	}); err != nil {
		t.Fatalf("seed an ownerless running turn: %v", err)
	}
	if h.sess.runningTurnNameHasOwner() {
		t.Fatal("seeded slot has an owner; the test needs none")
	}

	timersBefore := h.clock.BlockedCount()
	h.standDown(t)

	if got := h.wakeCount(); got != 0 {
		t.Fatalf("ownerless name kicked the serve loop %d times, want 0", got)
	}
	if got := h.clock.BlockedCount(); got != timersBefore {
		t.Fatalf("armed retry timers = %d, want the baseline %d: nothing will hand this name back, so retrying only paces the same hot loop",
			got, timersBefore)
	}
	if got := h.warningsMatching("a turn name is held"); got != 1 {
		t.Fatalf("stale-name warnings = %d, want exactly 1", got)
	}
}

// TestNotificationStandDownRetriesUnderAnInterruptFence closes the third door
// into kata ajg5's strand. mintRunningTurnID refuses under an interrupt fence
// and under an occupied name, and the first taxonomy spelled both turnNameHeld
// — but the stand-down decides with runningTurnNameHasOwner, which asks about
// ActiveTurnID alone.
//
// A Stop pressed on a turn the daemon never named writes a fence whose
// ExpectedTurnID is the empty name that turn had (session_client_mutation.go's
// "the empty name when that turn had none"). That is a fence with NO active
// name, so the owner check answers false, and the wake fell into the
// stale-name arm: a warning about a name that is not held, and no re-arm. The
// fence clears two durable writes later — the name is coming back.
func TestNotificationStandDownRetriesUnderAnInterruptFence(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	if err := h.sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: "cm-stop",
			// Empty: the interrupted turn had no durable name.
			ExpectedTurnID: "",
		}
		return nil
	}); err != nil {
		t.Fatalf("seed an interrupt fence over an unnamed turn: %v", err)
	}
	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q, want empty: this path is a fence with no name behind it", got)
	}
	if h.sess.runningTurnNameHasOwner() {
		t.Fatal("fenced-but-unnamed slot reports an owner; the test needs none")
	}

	timersBefore := h.clock.BlockedCount()
	h.standDown(t)

	if got := h.warningsMatching("a turn name is held"); got != 0 {
		t.Fatalf("fenced stand-down emitted the stale-name warning %d times, want 0: no name is held under this fence", got)
	}
	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("armed retry timers = %d, want baseline %d plus one: the fence clears in two durable writes, so this wake must wait for it",
			got, timersBefore)
	}

	h.clock.Advance(backoff.InitialDelay)
	<-h.woken
	if got := h.wakeCount(); got != 1 {
		t.Fatalf("wakes after the retry delay = %d, want exactly 1", got)
	}
}

// TestNotificationStandDownWarnsOncePerStorageEpisode bounds what the paced
// retry costs when the store is not transiently but PERMANENTLY unwritable —
// a read-only mount, a full disk, a deleted state dir.
//
// Every retry re-runs mintRunningTurnID, and its failure warning goes out
// through s.emit, which fires the user's Notification hook unconditionally
// (unlike emitDiagnosticWarning). Warning per retry forever means a
// user-visible warning and a hook SUBPROCESS every few seconds for the life of
// the daemon. The diagnostic is worth saying; it is worth saying once.
func TestNotificationStandDownWarnsOncePerStorageEpisode(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	h.failWrites(t)

	const retries = 6
	for range retries {
		h.standDown(t)
		// Advance past the ceiling: the store-failure retry backs off toward
		// turnNameStoreRetryMaxDelay, so a fixed seconds-scale advance stops
		// firing the timer after a few doublings.
		h.clock.Advance(turnNameStoreRetryMaxDelay)
		<-h.woken
	}
	if got := h.warningsMatching("name running turn failed"); got != 1 {
		t.Fatalf("store-failure warnings across %d retries = %d, want 1: one unhealthy episode is one diagnostic, not one per retry",
			retries, got)
	}

	// A new episode still speaks. The latch tracks the condition, not the
	// process: once the store takes a write again, the next failure is news.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	turnID, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || turnID == "" {
		t.Fatalf("recovered mint = (%q, %v), want a name", turnID, refusal)
	}
	h.sess.releaseRunningTurnID(turnID)
	h.failWrites(t)
	h.standDown(t)
	if got := h.warningsMatching("name running turn failed"); got != 2 {
		t.Fatalf("store-failure warnings after recovery and a fresh failure = %d, want 2", got)
	}
}

// TestNotificationStandDownDoesNotSpendAnOwedCompletionsRetry pins that a wake
// which stands down before it is admitted is not one of the turns an owed
// completion is allowed to end without a request. The completion is left owed
// by a turn whose requests local admission refused; the next wake cannot be
// named while the mutation store refuses writes; once the store recovers, the
// following wake still carries the completion to the model.
func TestNotificationStandDownDoesNotSpendAnOwedCompletionsRetry(t *testing.T) {
	t.Parallel()
	const jobA = "job_owed_across_stand_down"
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("handled it") })
	// The first turn's request and its post-compaction retry are both refused.
	h := newStandDownHarness(t, withClient(admissionRefusingClient(adapter, func(call int) bool { return call < 2 })))
	enqueueCompletedJobNotification(t, h.sess, jobA)

	// The refused turn fails; that error is expected.
	_, _ = h.sess.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if h.sess.peekNotifications() != 1 || notificationDeliveredCount(t, h.sess.jobManager, jobA) != 0 {
		t.Fatal("this test is not in the state it means to be: job A should be owed after the refused turn")
	}

	h.failWrites(t)
	h.standDown(t)
	if n := notificationDeliveredCount(t, h.sess.jobManager, jobA); n != 0 {
		t.Fatalf("job A recorded delivered %d times by a wake that stood down before any turn ran", n)
	}
	if h.sess.peekNotifications() != 1 {
		t.Fatal("job A is no longer owed after a wake that stood down")
	}

	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if _, err := h.sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn after the store recovered: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 1 || !requestsContain(reqs, "<job-notification", fmt.Sprintf(`job_id=%q`, jobA)) {
		t.Fatalf("the turn after recovery did not carry job A in its one request (requests sent = %d)", len(reqs))
	}
	if n := notificationDeliveredCount(t, h.sess.jobManager, jobA); n != 1 {
		t.Errorf("job A recorded delivered %d times, want 1", n)
	}
	if n := countHistoryNeedle(h.sess, fmt.Sprintf(`job_id=%q`, jobA)); n != 1 {
		t.Errorf("job A appears in the transcript %d times, want 1", n)
	}
}

// appendForwardedChildCallerWatchSend journals a caller-targeted watch send
// pending that a child session left visible to the parent.
func appendForwardedChildCallerWatchSend(t *testing.T, jm *jobManager, childSessionID, watchedJobID string) {
	t.Helper()
	for _, event := range restoredWatchSendPendingEvents(childSessionID, watchedJobID, watch.Caller, jm.now()) {
		if err := jm.appendEvent(event); err != nil {
			t.Fatalf("append forwarded watch send for %q: %v", watchedJobID, err)
		}
	}
}

func pendingWatchSendTargets(t *testing.T, jm *jobManager) []string {
	t.Helper()
	rec, err := jm.store.LoadWatchSends()
	if err != nil {
		t.Fatal(err)
	}
	var targets []string
	for _, state := range rec.Pending {
		targets = append(targets, state.Key.ResolvedWatchedIdentity)
	}
	return targets
}

func queuedJobIDs(t *testing.T, s *Session) []string {
	t.Helper()
	var ids []string
	for _, n := range queuedJobNotifications(t, s) {
		ids = append(ids, n.JobID)
	}
	return ids
}

// A job notice or watch send that a child left in the parent's store is
// rendered by the parent only when nobody can drive that child: a live child is
// driven, a resumable child keeps its pending for its own turn, and the
// parent's own watch sends are not forwarded copies. Job notices are queued
// before watch notices.
func TestRenderUnreachableChildPendingsEscalatesOnlyWhatNobodyCanDrive(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	jm := s.jobManager
	now := jm.now()
	seedStableToolDelegate(t, s, "dlg_resumable_tail", "", now.Add(-2*time.Second), now.Add(-time.Second))
	const resumableChild = "child-dlg_resumable_tail"

	seedForwardedChildPending(t, jm, "job_live_tail", "child-live")
	seedForwardedChildPending(t, jm, "job_gone_tail", "child-gone")
	seedForwardedChildPending(t, jm, "job_resumable_tail", resumableChild)
	appendForwardedChildCallerWatchSend(t, jm, "child-live", "job_live_watch_tail")
	appendForwardedChildCallerWatchSend(t, jm, "child-gone", "job_gone_watch_tail")
	appendForwardedChildCallerWatchSend(t, jm, resumableChild, "job_resumable_watch_tail")
	appendForwardedChildCallerWatchSend(t, jm, s.id, "job_same_session_watch_tail")

	s.renderUnreachableChildPendings(map[string]bool{"child-live": true})

	if got := queuedJobIDs(t, s); len(got) != 2 || got[0] != "job_gone_tail" || got[1] != "job_gone_watch_tail" {
		t.Fatalf("queued notices = %v, want the unreachable child's job notice and then its watch notice", got)
	}
	remaining := pendingWatchSendTargets(t, jm)
	for _, kept := range []string{"job_live_watch_tail", "job_resumable_watch_tail", "job_same_session_watch_tail"} {
		if !slices.Contains(remaining, kept) {
			t.Errorf("pending watch sends = %v, want %q left for its own drive", remaining, kept)
		}
	}
	if slices.Contains(remaining, "job_gone_watch_tail") {
		t.Errorf("pending watch sends = %v, want the unreachable child's send dropped", remaining)
	}
}

// When the durable drop of an unreachable child's watch send fails, the send
// stays pending with nothing queued and the session says so; the next pass
// drops it and raises its notice.
func TestRenderUnreachableChildPendingsRetriesAWatchSendDropThatFailed(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	jm := s.jobManager
	appendForwardedChildCallerWatchSend(t, jm, "child-drop-error", "job_drop_error_watch_tail")
	failAppendN(jm, jobstore.EventWatchSendDropped, 1)

	s.renderUnreachableChildPendings(nil)
	if got := queuedJobIDs(t, s); len(got) != 0 {
		t.Fatalf("queued notices = %v after a failed drop, want none", got)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 1 {
		t.Fatalf("pending watch sends = %v after a failed drop, want the send kept", got)
	}

	s.renderUnreachableChildPendings(nil)
	if got := queuedJobIDs(t, s); len(got) != 1 || got[0] != "job_drop_error_watch_tail" {
		t.Fatalf("queued notices = %v after the retry, want the watch notice", got)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 0 {
		t.Fatalf("pending watch sends = %v after the retry, want none", got)
	}
	if warnings := drainWarnings(t, s); len(warnings) != 1 {
		t.Fatalf("warnings = %d, want one for the failed drop", len(warnings))
	}
}

// A store that cannot be read ends the render quietly: if the job pendings
// cannot be loaded nothing is queued, and if only the watch sends cannot be
// loaded the job notices already queued stay and no watch notice follows.
func TestRenderUnreachableChildPendingsSurvivesUnreadableStore(t *testing.T) {
	t.Parallel()
	loadFault := errors.New("load fault")
	loadNoJobs := func() (map[string]*jobstore.JobRecord, error) { return nil, loadFault }
	loadOneJob := func() (map[string]*jobstore.JobRecord, error) {
		return map[string]*jobstore.JobRecord{"job_gone_tail": {JobID: "job_gone_tail", OwnerSessionID: "child-gone", Status: jobstore.StatusCompleted}}, nil
	}
	loadNoSends := func() (jobstore.WatchSendRecord, error) { return jobstore.WatchSendRecord{}, loadFault }
	loadNeverReached := func() (jobstore.WatchSendRecord, error) {
		t.Error("watch sends were loaded after the job pendings failed to load")
		return jobstore.WatchSendRecord{}, nil
	}

	s := newSession(t)
	s.renderUnreachableChildPendingsWithLoaders(nil, loadNoJobs, loadNeverReached)
	if got := queuedJobIDs(t, s); len(got) != 0 {
		t.Fatalf("queued notices = %v, want none when the job pendings cannot be read", got)
	}
	s.renderUnreachableChildPendingsWithLoaders(nil, loadOneJob, loadNoSends)
	if got := queuedJobIDs(t, s); len(got) != 1 || got[0] != "job_gone_tail" {
		t.Fatalf("queued notices = %v, want only the job notice when the watch sends cannot be read", got)
	}
}

// A failed mark of a driven child's forwarded job pending leaves it pending for
// the next handoff and warns the session; the next handoff marks it delivered.
func TestSettleDrivenChildForwardedPendingsKeepsAPendingWhoseMarkFailed(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	jm := s.jobManager
	seedForwardedChildPending(t, jm, "job_settle", "child-settle")
	failAppendN(jm, jobstore.EventJobNotificationDelivered, 1)

	s.settleDrivenChildForwardedPendings("child-settle")
	if got := forwardedPendingNotifyState(t, jm, "job_settle"); got != jobstore.NotifyPending {
		t.Fatalf("notify state = %v after a failed mark, want it still pending", got)
	}
	s.settleDrivenChildForwardedPendings("child-settle")
	if got := forwardedPendingNotifyState(t, jm, "job_settle"); got == jobstore.NotifyPending {
		t.Fatalf("notify state = %v after the retry, want it settled", got)
	}
	if warnings := drainWarnings(t, s); len(warnings) != 1 {
		t.Fatalf("warnings = %d, want one for the failed mark", len(warnings))
	}
}

// Caller-targeted pending watch sends are put on the session's own rail as
// tokens, and watch sends addressed to anyone else are not.
func TestEnqueueOwnCallerWatchSendTokensQueuesOnlyCallerSends(t *testing.T) {
	t.Parallel()
	jm := newSession(t).jobManager
	var tokens []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { tokens = append(tokens, n) }
	appendForwardedChildCallerWatchSend(t, jm, jm.sessionID, "job_caller_watch")
	for _, event := range restoredWatchSendPendingEvents(jm.sessionID, "job_delegate_watch", "dlg_observer", jm.now()) {
		event.WatchSend.DeliveryID = "delivery_to_delegate"
		event.WatchSend.Key.WatchGeneration = "watch_delegate_generation"
		if err := jm.appendEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := jm.restoreWatchSendPending(); err != nil {
		t.Fatal(err)
	}

	jm.enqueueOwnCallerWatchSendTokens()
	if len(tokens) != 1 || tokens[0].JobID != "job_caller_watch" || tokens[0].WatchSend == nil {
		t.Fatalf("tokens = %+v, want the one caller-targeted watch send", tokens)
	}
}

// Retrying the watch sends a restart restored drops loose receivers' frames
// durably. A drop that fails is reported to the caller and leaves the send
// pending, so the next retry still has it.
func TestRetryRestoredPendingWatchSendsKeepsASendWhoseDropFailed(t *testing.T) {
	t.Parallel()
	jm := newSession(t).jobManager
	for _, event := range restoredWatchSendPendingEvents(jm.sessionID, "job_loose", "job_loose_receiver", jm.now()) {
		if err := jm.appendEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := jm.restoreWatchSendPending(); err != nil {
		t.Fatal(err)
	}
	dropFault := errors.New("drop fault")
	realAppend := jm.appendEvent
	failing := true
	jm.appendEvent = func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventWatchSendDropped {
			return dropFault
		}
		return realAppend(e)
	}

	if err := jm.retryRestoredPendingWatchSends(); !errors.Is(err, dropFault) {
		t.Fatalf("retry error = %v, want the drop fault", err)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 1 {
		t.Fatalf("pending watch sends = %v after a failed drop, want the send kept", got)
	}
	failing = false
	if err := jm.retryRestoredPendingWatchSends(); err != nil {
		t.Fatalf("retry after the fault cleared: %v", err)
	}
	if got := pendingWatchSendTargets(t, jm); len(got) != 0 {
		t.Fatalf("pending watch sends = %v after the retry, want the loose receiver's send dropped", got)
	}
}

// A child that has no job manager of its own has no watch sends to drain, and
// the parent's drain reports no error for it.
func TestDrainPendingWatchSendsSkipsAChildWithoutAJobManager(t *testing.T) {
	t.Parallel()
	parent := &Session{subagents: newSubagentManager(nil)}
	parent.subagents.track(&subagent{id: "child-no-jm", sess: &Session{id: "child-no-jm"}, closed: true})

	if _, err := parent.drainPendingWatchSendsReport(context.Background()); err != nil {
		t.Fatalf("drain with a child that has no job manager: %v", err)
	}
}

type heldFatalDelegate struct {
	parent  *Session
	adapter *fakeErrAdapter
	release func()
}

// holdFatalDelegateBeforeAnnouncement starts a delegate whose first turn fails
// fatally and holds its finalize tail immediately before it announces the
// terminal result to the parent. At that point the child's automatic-drive gate
// is already set, but its terminal result has not reached the parent yet.
func holdFatalDelegateBeforeAnnouncement(t *testing.T, steps []func(llm.Request) (llm.Response, error)) heldFatalDelegate {
	t.Helper()
	fatalErr := llm.ErrorFromHTTPStatus("openai", 403, "fatal child failure", nil, nil)
	allSteps := append([]func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) { return llm.Response{}, fatalErr },
	}, steps...)
	adapter := newFakeErrAdapter("openai", allSteps)
	client := llm.NewClient()
	client.Register(adapter)

	held, releaseCh := make(chan struct{}), make(chan struct{})
	var heldOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	var childMu sync.Mutex
	var child *subagent

	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			subagentBeforeGenerationAnnounced: func(a *subagent) {
				childMu.Lock()
				child = a
				childMu.Unlock()
				heldOnce.Do(func() {
					close(held)
					<-releaseCh
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(parent.Close)
	t.Cleanup(release)

	result := parent.createDelegate(context.Background(), delegateArgs{Task: "fail once"})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	select {
	case <-held:
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("fatal delegate never reached the pre-announcement hook")
	}
	childMu.Lock()
	gotChild := child
	childMu.Unlock()
	if gotChild == nil {
		t.Fatal("delegate finalization hook did not capture the child")
	}
	if !gotChild.fatalRunGatedSnapshot() {
		t.Fatal("fatal child run did not set its automatic-drive gate")
	}
	return heldFatalDelegate{parent: parent, adapter: adapter, release: release}
}

// A fatal child run sets its automatic-drive gate before its finalize tail
// announces the terminal result to the parent. Until that announcement lands,
// the child is still active drain work: the one-shot drain must not read the
// tree as quiescent and shut the root down before the root can receive the
// child's terminal error.
func TestFatalDelegateFinalizationKeepsDrainWaiting(t *testing.T) {
	held := holdFatalDelegateBeforeAnnouncement(t, nil)

	outstanding, err := held.parent.treeHasOutstandingWork()
	if err != nil {
		t.Fatalf("treeHasOutstandingWork: %v", err)
	}
	if !outstanding {
		t.Fatal("tree read quiescent while a fatal delegate's terminal result was unannounced")
	}
	live, err := held.parent.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent: %v", err)
	}
	if !live {
		t.Fatal("drain read no live component while a fatal delegate's terminal result was unannounced")
	}
	held.parent.acceptTerminalCommunicate()
	terminalLive, err := held.parent.subtreeHasLiveTerminalDrainWork()
	if err != nil {
		t.Fatalf("subtreeHasLiveTerminalDrainWork: %v", err)
	}
	if !terminalLive {
		t.Fatal("terminal drain read dead while a fatal delegate's terminal result was unannounced")
	}
}

// After the fatal delegate's finalize tail announces its terminal result, the
// root's drain must wake and run a notification turn with that result instead
// of returning quiescent while the child's drive gate is set.
func TestFatalDelegateAnnouncementWakesQuietRoot(t *testing.T) {
	held := holdFatalDelegateBeforeAnnouncement(t, []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("root handled fatal child"), nil
		},
	})
	held.parent.acceptTerminalCommunicate()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recheck := make(chan time.Time)
	firstKick := make(chan struct{})
	secondKick := make(chan struct{})
	releaseKick := make(chan struct{})
	var kickCount atomic.Int32
	kick := func(ctx context.Context) error {
		switch kickCount.Add(1) {
		case 1:
			close(firstKick)
		case 2:
			close(secondKick)
			<-releaseKick
		}
		return held.parent.kickDriveTree(ctx)
	}
	type drainResult struct {
		output string
		err    error
	}
	done := make(chan drainResult, 1)
	go func() {
		output, err := held.parent.drainJobTreeWith(ctx, recheck, kick, held.parent.ProcessInputKind)
		done <- drainResult{output: output, err: err}
	}()

	<-firstKick
	select {
	case recheck <- agenttest.ClockStart():
	case got := <-done:
		held.release()
		t.Fatalf("drain returned while a fatal delegate's terminal result was unannounced: output=%q err=%v", got.output, got.err)
	}
	<-secondKick
	held.release()
	close(releaseKick)

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("drain returned error: %v", got.err)
		}
		if got.output != "root handled fatal child" {
			t.Fatalf("drain output = %q, want the root notification-turn response", got.output)
		}
	case <-time.After(stallHandshakeTimeout):
		t.Fatal("quiet root drain did not wake for the fatal delegate terminal result")
	}
	if got := len(held.adapter.Requests()); got != 2 {
		t.Fatalf("provider calls = %d, want child fatal turn plus root notification turn", got)
	}
}

// injectRunningShell inserts a synthetic running background-shell job into a
// session's own job manager rooted at dir, mirroring the shape a real
// runShell(Background:true) leaves in jm.runs (jobs.go liveShellHandles). It
// returns the job id and registers cleanup.
func injectRunningShell(t *testing.T, s *Session, jobID, dir string) string {
	t.Helper()
	jm := s.jobManager
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: &jobstore.JobRecord{
		JobID:      jobID,
		Type:       jobstore.JobShell,
		Status:     jobstore.StatusRunning,
		WorkingDir: dir,
	}})
	jm.mu.Unlock()
	t.Cleanup(func() {
		jm.mu.Lock()
		jm.runs.Remove(jobID)
		jm.mu.Unlock()
	})
	return jobID
}

// TestLiveShellsUnderTree_FindsGrandchildShell_ParentScanMisses is the brief's
// red-first proof (spec §P1 step 3): a background shell running in a
// GRANDCHILD's own job manager, rooted under a path, is invisible to a
// parent-only scan (jm.liveShellHandles) because each manager only sees its own
// run registry — but the tree-wide walk liveShellsUnderTree finds it.
func TestLiveShellsUnderTree_FindsGrandchildShell_ParentScanMisses(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	lane := filepath.Join(base, "lane")
	gcDir := filepath.Join(lane, "gc")
	if err := os.MkdirAll(gcDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	parent := newSession(t, withDir(base))
	child := newSession(t, withDir(lane))
	parent.subagents.track(&subagent{id: child.id, sess: child})
	grandchild := newSession(t, withDir(gcDir))
	child.subagents.track(&subagent{id: grandchild.id, sess: grandchild})

	shellID := injectRunningShell(t, grandchild, "job_gc_shell", gcDir)

	// Parent-only scan cannot see the grandchild's shell.
	for _, h := range parent.jobManager.liveShellHandles() {
		if strings.Contains(h.handle, shellID) {
			t.Fatalf("parent-only scan unexpectedly saw the grandchild shell: %q", h.handle)
		}
	}

	// The tree-wide walk finds it.
	live := parent.liveShellsUnderTree(lane)
	found := false
	for _, l := range live {
		if strings.Contains(l, shellID) {
			found = true
		}
	}
	if !found {
		t.Fatalf("liveShellsUnderTree(%q) = %v, want it to include the grandchild shell %s", lane, live, shellID)
	}
}

// TestLiveWorkUnder_LabelsRetainedIdleVsRunning covers the brief's honest-label
// deliverable (spec §P1 step 3): a retained child that is neither running nor
// driving is labeled "(subagent, retained — idle)", while a genuinely running
// child keeps "(subagent, running)". The false "running" label on idle retained
// children is what dead-ends models trying to remove a clean, merged lane.
func TestLiveWorkUnder_LabelsRetainedIdleVsRunning(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	lane := filepath.Join(base, "lane")
	idleDir := filepath.Join(lane, "idle")
	runningDir := filepath.Join(lane, "running")
	for _, d := range []string{idleDir, runningDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	parent := newSession(t, withDir(base))
	idleChild := newSession(t, withDir(idleDir))
	runningChild := newSession(t, withDir(runningDir))
	parent.subagents.track(&subagent{id: idleChild.id, sess: idleChild, running: false})
	parent.subagents.track(&subagent{id: runningChild.id, sess: runningChild, running: true})

	live := parent.liveWorkUnder(lane)
	var idleLabel, runningLabel string
	for _, l := range live {
		if strings.HasPrefix(l, idleChild.id) {
			idleLabel = l
		}
		if strings.HasPrefix(l, runningChild.id) {
			runningLabel = l
		}
	}
	if idleLabel != idleChild.id+" (subagent, retained — idle)" {
		t.Errorf("idle child label = %q, want retained — idle", idleLabel)
	}
	if runningLabel != runningChild.id+" (subagent, running)" {
		t.Errorf("running child label = %q, want running", runningLabel)
	}

	// A driving (mid-drive) child is in flight just like a running one.
	drivingDir := filepath.Join(lane, "driving")
	if err := os.MkdirAll(drivingDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	drivingChild := newSession(t, withDir(drivingDir))
	parent.subagents.track(&subagent{id: drivingChild.id, sess: drivingChild, driving: true})
	live = parent.liveWorkUnder(lane)
	var drivingLabel string
	for _, l := range live {
		if strings.HasPrefix(l, drivingChild.id) {
			drivingLabel = l
		}
	}
	if drivingLabel != drivingChild.id+" (subagent, running)" {
		t.Errorf("driving child label = %q, want running", drivingLabel)
	}
}

// TestLiveShellsUnderTree_FiltersByPath confirms the walk excludes a grandchild
// shell rooted outside the target path.
func TestLiveShellsUnderTree_FiltersByPathAndType(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	lane := filepath.Join(base, "lane")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(lane, 0o755); err != nil {
		t.Fatalf("mkdir lane: %v", err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}

	parent := newSession(t, withDir(base))
	child := newSession(t, withDir(lane))
	parent.subagents.track(&subagent{id: child.id, sess: child})

	inLane := injectRunningShell(t, child, "job_in_lane", lane)
	injectRunningShell(t, child, "job_outside", outside)

	live := parent.liveShellsUnderTree(lane)
	joined := strings.Join(live, ", ")
	if !strings.Contains(joined, inLane) {
		t.Errorf("want in-lane shell %s reported, got %v", inLane, live)
	}
	if strings.Contains(joined, "job_outside") {
		t.Errorf("outside-lane shell should be filtered, got %v", live)
	}
}
