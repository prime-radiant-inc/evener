package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/llm"
)

func TestSession_QueuedInput_ProcessesAfterCompletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("first") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("second") })
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "do second"); err != nil {
		t.Fatal(err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "do first", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "first\nsecond" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()
}

func TestSession_LoopDetection_EmitsEventAndInjectsSteering(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	toolMsg := func() llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "glob", Arguments: json.RawMessage(`{"pattern":"*.go","path":"."}`)}},
				},
			},
		}
	}
	toolReply := func(req llm.Request) llm.Response { return toolMsg() }
	f := newFakeAdapter("openai", append(agenttest.RepeatSteps(toolReply, 3), func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })...)
	c.Register(f)

	cfg := SessionConfig{LoopDetectionWindow: 3}
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	_, err = sess.ProcessInput(ctx, "loop", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Spec: loop detection warning is recorded as a SteeringTurn in history, and
	// carries SteeringKind on the turn itself — not only on
	// the live SteeringInjectedData event — so a reload labels it the same way
	// the live transcript did.
	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	foundSteering := false
	var steeringKind string
	for _, tr := range turns {
		if tr.Kind == schema.TurnSteering && tr.Message.Role == llm.RoleUser && strings.Contains(tr.Message.Text(), "stuck") {
			foundSteering = true
			steeringKind = tr.SteeringKind
		}
	}
	if !foundSteering {
		t.Fatalf("expected loop detection steering turn in history; got %+v", turns)
	}
	if steeringKind != events.SteeringKindLoopDetected {
		t.Errorf("loop detection turn SteeringKind = %q, want %q", steeringKind, events.SteeringKindLoopDetected)
	}
	sess.Close()

	// Verify loop detection event was emitted.
	loopEv := false
	steerEv := false
	for ev := range sess.Events() {
		if ev.Kind == events.EventLoopDetection {
			loopEv = true
		}
		if d, ok := ev.Data.(events.SteeringInjectedData); ok {
			if strings.Contains(d.Text, "stuck") {
				steerEv = true
			}
		}
	}
	if !loopEv {
		t.Fatalf("expected LOOP_DETECTION event")
	}
	if !steerEv {
		t.Fatalf("expected STEERING_INJECTED event for loop detection")
	}

	// Verify the steering message made it into a subsequent request.
	reqs := f.Requests()
	found := false
	for _, req := range reqs {
		for _, m := range req.Messages {
			if m.Role == llm.RoleUser && strings.Contains(m.Text(), "stuck") {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected loop detection steering message in request history")
	}
}

func TestSessionStateStringValues(t *testing.T) {
	t.Parallel()
	// Verify state constants have the expected wire-format string values.
	if SessionIdle != SessionState("idle") {
		t.Fatal("SessionIdle wrong")
	}
	if SessionProcessing != SessionState("active") {
		t.Fatal("SessionProcessing wrong")
	}
	if SessionClosed != SessionState("closed") {
		t.Fatal("SessionClosed wrong")
	}
	// Round-trip: confirm the constant value survives JSON serialisation in the
	// real event payload that carries it. A mutation that changes the constant
	// string (e.g. "closed" → "done") or the JSON field tag on SessionEndData
	// would break the wire format and fail here, whereas the constant == literal
	// comparisons above cannot be made to fail without also editing this test.
	payload := events.SessionEndData{Reason: "test", State: string(SessionClosed)}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal SessionEndData: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := m["state"]; got != string(SessionClosed) {
		t.Fatalf("SessionEndData.State wire value: got %v, want %q", got, string(SessionClosed))
	}
}

func TestSession_SessionEnd_EmittedExactlyOnce(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)
	dir := t.TempDir()
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	eventsPtr, mu, doneCh := collectEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	count := 0
	for _, ev := range *eventsPtr {
		if ev.Kind == events.EventSessionEnd {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 SESSION_END event, got %d", count)
	}
}

func TestSession_CloseForShutdownAfterCompletedTurnEmitsOneClosedBoundary(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	eventsPtr, mu, doneCh := collectEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.CloseForShutdown()
	sess.CloseForShutdown()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	var inputComplete, closed int
	for _, ev := range *eventsPtr {
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		d, ok := ev.Data.(events.SessionEndData)
		if !ok {
			continue
		}
		if d.Reason == "input_complete" {
			inputComplete++
		}
		if d.State == string(SessionClosed) {
			closed++
		}
	}
	if inputComplete != 1 || closed != 1 {
		t.Fatalf("session end boundaries = input_complete:%d closed:%d, want one each; events=%+v", inputComplete, closed, *eventsPtr)
	}
}

// TestSession_GenuineTurnFailureEmitsSessionEndWithFailedStatus covers kata
// hen0: kata r6y9 already made a genuine (non-cancelled) turn failure correct
// the session's own State() to idle, but processInputKindWithProvenance's
// genuine-failure fall-through emitted no EventSessionEnd to carry that
// correction onto the event stream — unlike every other terminal boundary in
// the loop (the cancellation branch right above it, and the successful-settle
// tail), which each emit one. A live subscriber saw turn/completed(Failed)
// and then silence; its belief that a turn was still running leaked until it
// left and re-entered the session. The failure exit announces systemError: the
// session is idle inside and takes the next message, and the wire reports it
// resting on a failed turn (restingWireState).
func TestSession_GenuineTurnFailureEmitsSessionEndWithFailedStatus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 429, "hen0-marker rate limited", nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsPtr, mu, doneCh := collectEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected genuine provider failure")
	}
	sess.Close()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	var found *events.SessionEndData
	for _, ev := range *eventsPtr {
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		if d, ok := ev.Data.(events.SessionEndData); ok && d.Reason == "turn_failed" {
			found = &d
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a SESSION_END with Reason=turn_failed restoring status, got events=%+v", *eventsPtr)
	}
	if found.State != appwire.ThreadStatusSystemError {
		t.Fatalf("turn_failed SESSION_END State=%q, want %q", found.State, appwire.ThreadStatusSystemError)
	}
	if found.Interrupted {
		t.Fatalf("genuine failure incorrectly marked Interrupted=true: %+v", *found)
	}
}

// TestSession_GenuineTurnFailureNotifiesLiveSubscriberOfFailedStatus is the
// end-to-end kata hen0 repro: it feeds the session's real events through the
// real appwire projector, exactly as server.RecordAppEvent does for a live
// subscriber, and asserts a thread/status/changed(systemError) notification
// follows the failed execution -- without re-reading the thread. It also pins
// that the specific failure text reaches clients unaltered (Jesse,
// 2026-07-30): the status notification carries no message of its own, so
// there is nothing to bury or duplicate it with.
func TestSession_GenuineTurnFailureNotifiesLiveSubscriberOfFailedStatus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	const marker = "hen0-marker: rate limited, retry later"
	f := &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 429, marker, nil, nil),
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsPtr, mu, doneCh := collectEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected genuine provider failure")
	}
	// Close so doneCh signals the collector has drained every buffered event
	// (the established race-free pattern in this file). Close() emits no
	// session_closed SESSION_END here: the failure exit's turn_failed
	// SESSION_END already claimed the sessionEndEmitted gate.
	sess.Close()
	<-doneCh

	mu.Lock()
	evs := append([]events.SessionEvent{}, (*eventsPtr)...)
	mu.Unlock()

	// The failure text reaches clients unaltered on its error event: the
	// TURN_FAILURE entry a session with a transcript records, or else the
	// overlay's error notice.
	carried := false
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok && strings.Contains(data.Error, marker) {
			carried = true
		}
	}
	if !carried {
		t.Fatalf("no error event carries the unaltered marker %q", marker)
	}

	// A live subscriber is told the thread went idle once the failed
	// execution ended, and nothing reports it active again before Close().
	projector := appprojector.NewAppEventProjector(sess.ID(), "local:"+sess.ID())
	ended := false
	var afterEnd []string
	for _, ev := range evs {
		for _, n := range projector.Project(ev) {
			if params, ok := n.Params.(appwire.ThreadStatusChangedParams); ok && ended {
				afterEnd = append(afterEnd, params.Status.Type)
			}
		}
		if data, ok := ev.Data.(events.ExecutionEndedData); ok && data.Status == string(schema.TurnFailed) {
			ended = true
		}
	}
	if !ended {
		t.Fatal("the failed execution never ended")
	}
	if len(afterEnd) == 0 || afterEnd[0] != appwire.ThreadStatusSystemError || slices.Contains(afterEnd, appwire.ThreadStatusActive) {
		t.Fatalf("statuses after the failed execution ended = %v, want systemError and never active again", afterEnd)
	}
}

// TestSession_InterruptedTurnStillEmitsExactlyOneSessionEnd guards hazard #1
// (kata hen0): a per-turn interrupt (modeled on cmd/evener/serve.go's POST
// /interrupt — the outer context stays alive, only the turn context is
// cancelled) already emits its own EventSessionEnd(Reason=interrupted). The
// genuine-failure fix added by this kata sits in the same tail every
// error return falls through to, so it must NOT also fire for a cancelled
// turn — the sessionEndEmitted gate it reuses is what prevents that.
func TestSession_InterruptedTurnStillEmitsExactlyOneSessionEnd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	blocked := make(chan struct{})
	c.Register(&blockingAdapter{name: "openai", blocked: blocked})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	eventsPtr, mu, doneCh := collectEvents(sess)

	outerCtx, outerCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer outerCancel()
	turnCtx, cancelTurn := context.WithCancel(outerCtx)

	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(turnCtx, "hello", nil)
		done <- err
	}()

	<-blocked
	cancelTurn()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("ProcessInput did not return after per-turn cancel")
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after per-turn cancel: got %q want %q (session must stay alive)", got, SessionIdle)
	}

	sess.Close()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	interrupted := 0
	genuineFailure := 0
	for _, ev := range *eventsPtr {
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		d, ok := ev.Data.(events.SessionEndData)
		if !ok {
			continue
		}
		switch d.Reason {
		case "interrupted":
			interrupted++
		case "turn_failed":
			genuineFailure++
		}
	}
	if interrupted != 1 {
		t.Fatalf("expected exactly 1 interrupted SESSION_END, got %d: %+v", interrupted, *eventsPtr)
	}
	if genuineFailure != 0 {
		t.Fatalf("cancellation path also fired the genuine-failure SESSION_END (double emission): %d", genuineFailure)
	}
}

func TestSession_CloseForShutdownAfterInterruptedTurnEmitsClosedBoundary(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	blocked := make(chan struct{})
	c.Register(&blockingAdapter{name: "openai", blocked: blocked})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	eventsPtr, mu, doneCh := collectEvents(sess)
	turnCtx, cancelTurn := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancelTurn()
		sess.Close()
	})
	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(turnCtx, "hello", nil)
		done <- err
	}()
	<-blocked
	cancelTurn()
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("ProcessInput did not return after per-turn cancel")
	}
	sess.CloseForShutdown()
	<-doneCh

	mu.Lock()
	defer mu.Unlock()
	interrupted, closed := 0, 0
	for _, ev := range *eventsPtr {
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		d, ok := ev.Data.(events.SessionEndData)
		if !ok {
			continue
		}
		if d.Reason == "interrupted" {
			interrupted++
		}
		if d.State == string(SessionClosed) {
			closed++
		}
	}
	if interrupted != 1 || closed != 1 {
		t.Fatalf("session ends=(interrupted:%d,closed:%d), want exactly one of each", interrupted, closed)
	}
}

func TestSession_Close_CancelsInFlightLLMCall(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	c := llm.NewClient()
	c.Register(&blockingAdapter{name: "openai", blocked: blocked})
	dir := t.TempDir()
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))

	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(context.Background(), "hello", nil)
		done <- err
	}()

	<-blocked    // Wait until the LLM call is in-flight.
	sess.Close() // Should cancel the LLM call.

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("ProcessInput did not return after Close() -- in-flight LLM call not cancelled")
	}
}

func TestSession_CloseCannotBeReopenedByLateTurnCompletion(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	release := make(chan struct{})
	c := llm.NewClient()
	c.Register(&closeRaceAdapter{name: "openai", blocked: blocked, release: release})
	dir := t.TempDir()
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	drainSessionEvents(sess)

	processDone := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(context.Background(), "hello", nil)
		processDone <- err
	}()

	<-blocked
	sess.Close()
	close(release)

	var processErr error
	select {
	case processErr = <-processDone:
	case <-time.After(30 * time.Second):
		t.Fatal("ProcessInput did not return after releasing adapter")
	}
	if !errors.Is(processErr, context.Canceled) {
		t.Fatalf("ProcessInput error=%v, want context.Canceled", processErr)
	}
	if got := sess.State(); got != SessionClosed {
		t.Fatalf("late ProcessInput completion reopened session: got %s want %s", got, SessionClosed)
	}
	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(history) != 2 || history[0].Kind != schema.TurnEnvironment || history[1].Kind != schema.TurnUserInput {
		t.Fatalf("late model response was processed into history: %+v", history)
	}
}

func TestSession_ExecToolRefusesClosedSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	drainSessionEvents(sess)

	ran := false
	sess.registerTool("late_tool", "late tool", map[string]any{}, func(context.Context, any) (any, error) {
		ran = true
		return "ran", nil
	})
	sess.Close()

	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "late_call",
		Name:      "late_tool",
		Arguments: json.RawMessage(`{}`),
		Type:      "function",
	}, "")
	if ran {
		t.Fatal("tool executed after session close")
	}
	if !res.IsError || !strings.Contains(res.FullOutput, "session is closing") {
		t.Fatalf("closed execTool result=%+v, want skipped error", res)
	}
}

func TestSession_ExecToolEmitsEndWhenCloseBeginsAfterStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := &blockingCleanupEnv{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
		started:              make(chan struct{}),
		release:              make(chan struct{}),
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withEnv(env), withConfig(SessionConfig{}))

	toolStarted := make(chan struct{})
	releaseTool := make(chan struct{})
	sess.registerTool("slow_tool", "slow tool", map[string]any{}, func(context.Context, any) (any, error) {
		close(toolStarted)
		<-releaseTool
		return "ran", nil
	})

	eventsDone := make(chan []events.SessionEvent, 1)
	go func() {
		var evs []events.SessionEvent
		for ev := range sess.Events() {
			evs = append(evs, ev)
		}
		eventsDone <- evs
	}()

	resultDone := make(chan tool.ExecResult, 1)
	go func() {
		resultDone <- sess.execTool(context.Background(), llm.ToolCallData{
			ID:        "slow_call",
			Name:      "slow_tool",
			Arguments: json.RawMessage(`{}`),
			Type:      "function",
		}, "")
	}()

	select {
	case <-toolStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("tool did not start")
	}
	closeDone := make(chan struct{})
	go func() {
		sess.Close()
		close(closeDone)
	}()
	select {
	case <-env.started:
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not reach cleanup")
	}
	close(releaseTool)

	var res tool.ExecResult
	select {
	case res = <-resultDone:
	case <-time.After(30 * time.Second):
		t.Fatal("execTool did not return after close began")
	}
	if !res.IsError || !strings.Contains(res.FullOutput, "session is closing") {
		t.Fatalf("execTool result=%+v, want skipped closing error", res)
	}

	close(env.release)
	select {
	case <-closeDone:
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not finish")
	}
	var evs []events.SessionEvent
	select {
	case evs = <-eventsDone:
	case <-time.After(30 * time.Second):
		t.Fatal("events channel did not close")
	}

	starts := 0
	ends := 0
	var end events.ToolCallEndData
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventToolCallStart:
			if data, ok := ev.Data.(events.ToolCallStartData); ok && data.CallID == "slow_call" {
				starts++
			}
		case events.EventToolCallEnd:
			if data, ok := ev.Data.(events.ToolCallEndData); ok && data.CallID == "slow_call" {
				ends++
				end = data
			}
		}
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("tool events starts=%d ends=%d events=%+v", starts, ends, evs)
	}
	if !strings.Contains(end.Error, "session is closing") {
		t.Fatalf("terminal tool end error=%q, want closing error", end.Error)
	}
}

func TestSession_AppendCanceledToolResultsPreservesCompletedStatus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	t.Cleanup(sess.Close)
	drainSessionEvents(sess)

	calls := []llm.ToolCallData{
		{ID: "ok_call", Name: "tool_search", Arguments: json.RawMessage(`{"names":["job_status"],"intent":"Inspecting status"}`)},
		{ID: "canceled_call", Name: "tool_search", Arguments: json.RawMessage(`{"names":["job_watch"],"intent":"Watching progress"}`)},
	}
	results := []tool.ExecResult{sess.execTool(t.Context(), calls[0], "tool_calls")}
	sess.appendCanceledToolResults(calls, results, context.Canceled)

	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(history) != 1 || history[0].Kind != schema.TurnToolResults {
		t.Fatalf("history=%+v, want one tool-results turn", history)
	}
	parts := history[0].Message.Content
	if len(parts) != 2 {
		t.Fatalf("parts=%+v, want two tool results", parts)
	}
	if parts[0].ToolResult == nil || parts[0].ToolResult.IsError {
		t.Fatalf("completed result was not preserved as success: %+v", parts[0].ToolResult)
	}
	if parts[1].ToolResult == nil || !parts[1].ToolResult.IsError {
		t.Fatalf("synthetic canceled result was not marked error: %+v", parts[1].ToolResult)
	}
	sess.Close()
	restored := restoreQueuePersistTestSession(t, dir, sess.ID())
	t.Cleanup(restored.Close)
	restored.steerToolRoundSchemaDisclosures(toolRoundDisclosures{skillNames: []string{"running-jobs"}})
	notices := restored.SteeringQueueSnapshot()
	if len(notices) != 1 || len(schemaItemsInText(notices[0].Text, "job_status")) != 0 || len(schemaItemsInText(notices[0].Text, "job_watch")) != 1 {
		t.Fatal("after restart, the jobs notice must supply the canceled lookup and omit the completed definition")
	}
}

func TestSession_AppendToolResultsSynthesizesCanceledResultsOnCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()
	drainSessionEvents(sess)

	calls := []llm.ToolCallData{
		{ID: "ok_call", Name: "ok_tool"},
		{ID: "canceled_call", Name: "slow_tool"},
	}
	results := []tool.ExecResult{{
		ToolName:   "ok_tool",
		CallID:     "ok_call",
		Output:     "ok",
		FullOutput: "ok",
		IsError:    false,
	}}
	parts := []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "ok_call",
			Name:       "ok_tool",
			Content:    "ok",
		},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := sess.appendToolResults(ctx, calls, results, parts); !errors.Is(err, context.Canceled) {
		t.Fatalf("appendToolResults err=%v, want context.Canceled", err)
	}

	sess.mu.Lock()
	history := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	if len(history) != 1 || history[0].Kind != schema.TurnToolResults {
		t.Fatalf("history=%+v, want one fallback tool-results turn", history)
	}
	gotParts := history[0].Message.Content
	if len(gotParts) != 2 {
		t.Fatalf("parts=%+v, want two tool results", gotParts)
	}
	if gotParts[0].ToolResult == nil || gotParts[0].ToolResult.IsError {
		t.Fatalf("completed result was not preserved as success: %+v", gotParts[0].ToolResult)
	}
	if gotParts[1].ToolResult == nil || !gotParts[1].ToolResult.IsError {
		t.Fatalf("synthetic canceled result was not marked error: %+v", gotParts[1].ToolResult)
	}
}

func TestSession_CloseCancelsInFlightWithoutInterruptMarker(t *testing.T) {
	t.Parallel()
	blocked := make(chan struct{})
	c := llm.NewClient()
	c.Register(&blockingAdapter{name: "openai", blocked: blocked})
	dir := t.TempDir()
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))

	eventsDone := make(chan []events.SessionEvent, 1)
	go func() {
		var evs []events.SessionEvent
		for ev := range sess.Events() {
			evs = append(evs, ev)
		}
		eventsDone <- evs
	}()

	processDone := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(context.Background(), "hello", nil)
		processDone <- err
	}()

	<-blocked
	sess.Close()

	select {
	case <-processDone:
	case <-time.After(30 * time.Second):
		t.Fatal("ProcessInput did not return after Close()")
	}

	var evs []events.SessionEvent
	select {
	case evs = <-eventsDone:
	case <-time.After(30 * time.Second):
		t.Fatal("events channel did not close")
	}

	for _, ev := range evs {
		if ev.Kind == events.EventSteeringInjected {
			t.Fatalf("Close emitted interrupt steering marker: %+v", ev)
		}
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		data, ok := ev.Data.(events.SessionEndData)
		if !ok {
			continue
		}
		if data.Reason == "interrupted" || data.Interrupted {
			t.Fatalf("Close emitted interrupted SESSION_END: %+v", data)
		}
	}
}

// checkpointTrackingEnv wraps an execenv.ExecutionEnvironment and records the
// order of operations during shutdown, using a synchronous checkpoint handshake
// instead of a sleep. When Cleanup() is done with the actual environment
// teardown it closes checkpointCh to ask the consumer goroutine to drain all
// currently-buffered events; the consumer closes checkpointAck once done. This
// ensures that in the wrong ordering (SESSION_END emitted before Cleanup),
// "session_end_received" appears before "cleanup_end" in the shared log without
// any wall-clock dependency.
type checkpointTrackingEnv struct {
	execenv.ExecutionEnvironment
	mu            sync.Mutex
	log           []string
	checkpointCh  chan struct{} // closed by Cleanup() to trigger consumer drain
	checkpointAck chan struct{} // closed by consumer after draining buffered events
}

func (e *checkpointTrackingEnv) Log() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string{}, e.log...)
}

func (e *checkpointTrackingEnv) Append(op string) {
	e.mu.Lock()
	e.log = append(e.log, op)
	e.mu.Unlock()
}

func (e *checkpointTrackingEnv) Cleanup() {
	e.Append("cleanup_start")
	e.ExecutionEnvironment.Cleanup()
	// Signal the consumer to drain all buffered events before we record
	// "cleanup_end". In the correct ordering, no events are buffered yet
	// (SESSION_END hasn't been emitted), so the consumer acks immediately.
	// In the wrong ordering, the consumer drains SESSION_END first and records
	// "session_end_received" before acking, placing it before "cleanup_end"
	// in the log so the ordering assertion detects the violation.
	close(e.checkpointCh)
	<-e.checkpointAck
	e.Append("cleanup_end")
}

func TestSession_GracefulShutdown_CorrectOrdering(t *testing.T) {
	t.Parallel()
	// Use a blocking adapter so we can call Close() while the LLM call is
	// in-flight. This ensures Close() is the one that emits SESSION_END
	// (not ProcessInput), exercising the abort/shutdown path.
	blocked := make(chan struct{})
	c := llm.NewClient()
	c.Register(&blockingAdapter{name: "openai", blocked: blocked})
	dir := t.TempDir()

	inner := execenv.NewLocalExecutionEnvironment(dir)
	trackEnv := &checkpointTrackingEnv{
		ExecutionEnvironment: inner,
		checkpointCh:         make(chan struct{}),
		checkpointAck:        make(chan struct{}),
	}

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withEnv(trackEnv), withConfig(SessionConfig{}))

	// The event consumer records when SESSION_END is received and when the
	// channel closes. It uses a two-phase loop so it can participate in the
	// checkpoint handshake with Cleanup(): in Phase 1 it selects on both the
	// events channel and checkpointCh; when the checkpoint fires it drains all
	// buffered events before acking, then finishes in Phase 2 with a plain range.
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		eventsCh := sess.Events()
		recordIfEnd := func(ev events.SessionEvent) {
			if ev.Kind == events.EventSessionEnd {
				trackEnv.Append("session_end_received")
			}
		}
	phase1:
		for {
			select {
			case ev, ok := <-eventsCh:
				if !ok {
					trackEnv.Append("channel_closed")
					return
				}
				recordIfEnd(ev)
			case <-trackEnv.checkpointCh:
				// Drain all currently-buffered events before acking so that
				// "session_end_received" is logged before "cleanup_end" when
				// SESSION_END was already in the channel (wrong ordering).
				for {
					select {
					case ev, ok := <-eventsCh:
						if !ok {
							trackEnv.Append("channel_closed")
							close(trackEnv.checkpointAck)
							return
						}
						recordIfEnd(ev)
					default:
						close(trackEnv.checkpointAck)
						break phase1
					}
				}
			}
		}
		// Phase 2: drain remaining events after checkpoint.
		for ev := range eventsCh {
			recordIfEnd(ev)
		}
		trackEnv.Append("channel_closed")
	}()

	// Start ProcessInput in the background; it will block on the LLM call.
	processDone := make(chan struct{})
	go func() {
		defer close(processDone)
		_, _ = sess.ProcessInput(context.Background(), "hello", nil)
	}()

	// Wait until the LLM call is in-flight, then abort via Close().
	<-blocked
	sess.Close()
	<-processDone
	<-doneCh

	log := trackEnv.Log()

	// Find positions of key operations.
	indexOf := func(op string) int {
		for i, v := range log {
			if v == op {
				return i
			}
		}
		return -1
	}

	cleanupStart := indexOf("cleanup_start")
	cleanupEnd := indexOf("cleanup_end")
	sessionEnd := indexOf("session_end_received")
	channelClosed := indexOf("channel_closed")

	if cleanupStart == -1 || cleanupEnd == -1 {
		t.Fatalf("env.Cleanup() was never called; log: %v", log)
	}
	if sessionEnd == -1 {
		t.Fatalf("SESSION_END event was never emitted; log: %v", log)
	}
	if channelClosed == -1 {
		t.Fatalf("events channel was never closed; log: %v", log)
	}

	// Spec Appendix B ordering: Cleanup (kill processes) must complete
	// before SESSION_END is emitted.
	if cleanupEnd >= sessionEnd {
		t.Fatalf("env.Cleanup() must complete before SESSION_END is emitted (spec Appendix B);\n"+
			"cleanup_end at %d, session_end at %d; log: %v", cleanupEnd, sessionEnd, log)
	}

	// SESSION_END must be emitted before the events channel is closed.
	if sessionEnd >= channelClosed {
		t.Fatalf("SESSION_END must be emitted before events channel closes;\n"+
			"session_end at %d, channel_closed at %d; log: %v", sessionEnd, channelClosed, log)
	}

	// State should be CLOSED after Close() returns.
	if sess.State() != SessionClosed {
		t.Fatalf("state after Close(): got %s, want CLOSED", sess.State())
	}
}

func TestSession_LoopDetection_SteersWithoutEscalatingEffort(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	toolMsg := func() llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "glob", Arguments: json.RawMessage(`{"pattern":"*.go","path":"."}`)}},
				},
			},
		}
	}
	loopToolReply := func(req llm.Request) llm.Response { return toolMsg() }
	f := newFakeAdapter("openai", append(agenttest.RepeatSteps(loopToolReply, 3), func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })...)
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LoopDetectionWindow: 3,
	})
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

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "loop", nil); err != nil {
		t.Fatal(err)
	}
	sess.mu.Lock()
	effortAfterDetection := sess.cfg.ReasoningEffort
	sess.mu.Unlock()
	sess.Close()
	<-done

	// The detection reaches the model as a LOOP_DETECTION steering event.
	var loopMsg string
	for _, ev := range evs {
		if d, ok := ev.Data.(events.LoopDetectionData); ok {
			loopMsg = d.Message
			break
		}
	}
	if loopMsg == "" {
		t.Fatal("no LOOP_DETECTION event found")
	}
	// Detection steers; it must not silently raise the session's effort.
	if effortAfterDetection != "" {
		t.Fatalf("ReasoningEffort after loop detection = %q, want it unchanged (no hidden escalation)", effortAfterDetection)
	}
}

func TestSession_Meta_PopulatesOriginalPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") }))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "write a haiku about goroutines", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	meta := sess.Meta()
	if meta.OriginalPrompt != "write a haiku about goroutines" {
		t.Fatalf("OriginalPrompt: got %q, want %q",
			meta.OriginalPrompt, "write a haiku about goroutines")
	}
}

func TestSession_Meta_OriginalPrompt_EmptyForFreshSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	meta := sess.Meta()
	if meta.OriginalPrompt != "" {
		t.Fatalf("OriginalPrompt: got %q, want empty", meta.OriginalPrompt)
	}
}

func TestSession_ProcessInput_WithImage_BuildsMultiPartUserMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	imgs := []ImageAttachment{
		{MediaType: "image/png", Data: imgBytes, Name: "test.png"},
	}

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "caption", imgs); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// Check the transcript: the user-input turn should carry both a text part
	// and an image part.
	var userTurn *schema.Turn
	for i := range sess.history {
		if sess.history[i].Kind == schema.TurnUserInput {
			userTurn = &sess.history[i]
			break
		}
	}
	if userTurn == nil {
		t.Fatal("no TurnUserInput in history")
	}

	parts := userTurn.Message.Content
	if len(parts) != 2 {
		t.Fatalf("user message parts: got %d, want 2 (text + image)", len(parts))
	}

	var sawText, sawImage bool
	for _, p := range parts {
		switch p.Kind {
		case llm.ContentText:
			if p.Text != "caption" {
				t.Errorf("text part: got %q, want %q", p.Text, "caption")
			}
			sawText = true
		case llm.ContentImage:
			if p.Image == nil {
				t.Fatal("image part has nil Image")
			}
			if p.Image.MediaType != "image/png" {
				t.Errorf("image media_type: got %q, want image/png", p.Image.MediaType)
			}
			if !bytes.Equal(p.Image.Data, imgBytes) {
				t.Errorf("image bytes mismatch")
			}
			sawImage = true
		}
	}
	if !sawText || !sawImage {
		t.Fatalf("expected both text and image parts; sawText=%v sawImage=%v", sawText, sawImage)
	}
}

func TestSession_ProcessInput_ImageOnly_OmitsEmptyTextPart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	imgs := []ImageAttachment{
		{MediaType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff}, Name: "p.jpg"},
	}

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "", imgs); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	var userTurn *schema.Turn
	for i := range sess.history {
		if sess.history[i].Kind == schema.TurnUserInput {
			userTurn = &sess.history[i]
			break
		}
	}
	if userTurn == nil {
		t.Fatal("no TurnUserInput in history")
	}
	parts := userTurn.Message.Content
	if len(parts) != 1 {
		t.Fatalf("parts: got %d, want 1 (image only)", len(parts))
	}
	if parts[0].Kind != llm.ContentImage {
		t.Fatalf("part kind: got %q, want %q", parts[0].Kind, llm.ContentImage)
	}
}

// TestSession_Enqueue_DrainsAfterTurnCompletes verifies that a message
// enqueued during an in-flight turn is processed as a fresh user turn once
// the active turn completes. Kata 111a.
func TestSession_Enqueue_DrainsAfterTurnCompletes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Two LLM responses: one for the first user input, one for the queued
	// message. Each finalResponse satisfies the communicate result tool, so
	// ProcessInput completes one user turn per LLM call.
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("first reply") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("second reply") })
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Enqueue before ProcessInput so the outer loop drains the queue once
	// the first user turn finishes naturally.
	if err := sess.Enqueue(context.Background(), "queued message"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if depth := sess.queueDepth(); depth != 1 {
		t.Fatalf("QueueDepth after Enqueue: got %d, want 1", depth)
	}

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "first user input", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "first reply") || !strings.Contains(out, "second reply") {
		t.Fatalf("ProcessInput output should contain both replies; got %q", out)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after drain: got %d, want 0", depth)
	}

	// Two user-input turns must appear in history: the original and the
	// queued one, in that order.
	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	var userTexts []string
	for _, tr := range turns {
		if tr.Kind == schema.TurnUserInput {
			userTexts = append(userTexts, tr.Message.Text())
		}
	}
	if len(userTexts) != 2 {
		t.Fatalf("user turns: got %d (%v), want 2", len(userTexts), userTexts)
	}
	if !strings.Contains(userTexts[0], "first user input") {
		t.Fatalf("first user turn: got %q", userTexts[0])
	}
	if !strings.Contains(userTexts[1], "queued message") {
		t.Fatalf("second user turn: got %q", userTexts[1])
	}
}

func TestSession_QueueMutationWaitsForQueuePublicationSlot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	unlockQueue := sess.admission.HoldQueueEventsLock()
	done := make(chan error, 1)
	go func() {
		done <- sess.Enqueue(context.Background(), "queued while publisher busy")
	}()

	if !awaitParkedOnAMutexIn(t, "agent.(*Session).Enqueue") {
		unlockQueue()
		return
	}
	select {
	case err := <-done:
		t.Fatalf("Enqueue completed while queue publication slot was held: %v", err)
	default:
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth while publication slot held = %d, want 0", depth)
	}

	unlockQueue()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Enqueue did not complete after queue publication slot was released")
	}
	if depth := sess.queueDepth(); depth != 1 {
		t.Fatalf("QueueDepth after Enqueue = %d, want 1", depth)
	}
}

// TestSession_DrainAsSteer_JoinsWithDoubleNewline verifies that
// DrainAsSteer pops every queued message and combines them into a single
// STEERING message joined by "\n\n". Kata 0bq1.
func TestSession_DrainAsSteer_JoinsWithDoubleNewline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "charlie"); err != nil {
		t.Fatalf("Enqueue charlie: %v", err)
	}
	if depth := sess.queueDepth(); depth != 3 {
		t.Fatalf("QueueDepth: got %d, want 3", depth)
	}
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()

	if err := sess.DrainAsSteer(context.Background()); err != nil {
		t.Fatalf("DrainAsSteer: %v", err)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after drain: got %d, want 0", depth)
	}

	// The combined message must have landed on the steeringQueue with the
	// expected join.
	sess.mu.Lock()
	steering := make([]string, 0, len(sess.inbox.SteeringSnapshot()))
	for _, m := range sess.inbox.SteeringSnapshot() {
		steering = append(steering, m.Text)
	}
	sess.mu.Unlock()
	want := "alpha\n\nbravo\n\ncharlie"
	if len(steering) != 1 || steering[0] != want {
		t.Fatalf("steeringQueue: got %#v, want [%q]", steering, want)
	}
}

// TestSession_Enqueue_OnEmptyText_ReturnsError verifies that the queue
// rejects blank input rather than silently dropping it.
func TestSession_Enqueue_OnEmptyText_ReturnsError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()
	err := sess.Enqueue(context.Background(), "   ")
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("Enqueue blank text error = %v, want an invalid-params refusal", err)
	}
	if depth := sess.queueDepth(); depth != 0 {
		t.Fatalf("QueueDepth after blank: got %d, want 0", depth)
	}
}

// TestSession_DrainAsSteer_Empty_ReturnsError verifies the no-op case.
func TestSession_DrainAsSteer_Empty_ReturnsError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()
	assertClientMutationConflict(t, sess.DrainAsSteer(context.Background()))
}

// TestSession_QueuePreview_ReturnsCopy verifies preview is a defensive copy.
func TestSession_QueuePreview_ReturnsCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()
	_ = sess.Enqueue(context.Background(), "first")
	_ = sess.Enqueue(context.Background(), "second")
	preview := sess.QueuePreview()
	if len(preview) != 2 || preview[0] != "first" || preview[1] != "second" {
		t.Fatalf("preview: %#v", preview)
	}
	preview[0] = "mutated"
	// Underlying queue should not reflect the local mutation.
	fresh := sess.QueuePreview()
	if fresh[0] != "first" {
		t.Fatalf("preview leaked underlying slice: %#v", fresh)
	}
}

// TestSession_QueuePreview_FirstLineTruncated_FIFO verifies that
// QueuePreview returns each queued entry collapsed to its first line in
// FIFO order (kata r80p). Multi-line input must surface only the first
// line so wire consumers can render the preview directly without
// re-parsing.
func TestSession_QueuePreview_FirstLineTruncated_FIFO(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := &fakeAdapter{name: "openai"}
	c.Register(f)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()
	// Single-line, multi-line with LF, and CRLF terminator. The CRLF case
	// catches an easy bug where we forget to trim the trailing CR after
	// splitting on the first newline.
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo line 1\nbravo line 2\nbravo line 3"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "charlie\r\nwith CR"); err != nil {
		t.Fatalf("Enqueue charlie: %v", err)
	}
	preview := sess.QueuePreview()
	want := []string{"alpha", "bravo line 1", "charlie"}
	if len(preview) != len(want) {
		t.Fatalf("preview len=%d, want %d (%#v)", len(preview), len(want), preview)
	}
	for i, expected := range want {
		if preview[i] != expected {
			t.Fatalf("preview[%d]=%q, want %q", i, preview[i], expected)
		}
	}
}

// TestSession_DoubleCloseCannotRecoverATerminalBoundary pins that a second
// close is exactly a no-op, because the call sites make the opposite easy to
// assume: cmd/evener/serve.go's closeSupersededSession picks between Close and
// CloseForShutdown for a session a concurrent clear replaced, and reads as
// though the shutdown form could still publish a boundary an earlier ordinary
// close had swallowed.
//
// It cannot. Both forms run through closeOnce, so the FIRST call is the whole
// close and the second returns having done nothing -- including when the first
// published no closed boundary at all, which is what an ordinary close does
// after a turn already ended the session (the sessionEndEmitted gate). Double
// close is not a second chance at the terminal boundary; the close that runs
// first has to be the one that wants it. What CloseForShutdown adds is
// forceTerminal, which overrides that gate for the close it actually performs,
// pinned by TestSession_CloseForShutdownAfterInterruptedTurnEmitsClosedBoundary
// and TestSession_CloseForShutdownAfterCompletedTurnEmitsOneClosedBoundary.
func TestSession_DoubleCloseCannotRecoverATerminalBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		runTurn  bool
		wantEnds int
	}{
		// Nothing ended the session first, so the ordinary close owns the
		// boundary and publishes it; the shutdown close behind it adds none.
		{name: "close owns the boundary", runTurn: false, wantEnds: 1},
		// The completed turn already ended the session, so the ordinary close
		// declines the boundary -- and the shutdown close behind it cannot take
		// the decision back.
		{name: "close declined the boundary", runTurn: true, wantEnds: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := llm.NewClient()
			c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
			sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(t.TempDir()), withConfig(SessionConfig{}))
			eventsPtr, mu, doneCh := collectEvents(sess)
			if tc.runTurn {
				if _, err := sess.ProcessInput(context.Background(), "hello", nil); err != nil {
					t.Fatal(err)
				}
			}
			sess.Close()
			sess.CloseForShutdown()
			<-doneCh

			mu.Lock()
			defer mu.Unlock()
			closed := 0
			for _, ev := range *eventsPtr {
				if ev.Kind != events.EventSessionEnd {
					continue
				}
				if d, ok := ev.Data.(events.SessionEndData); ok && d.State == string(SessionClosed) {
					closed++
				}
			}
			if closed != tc.wantEnds {
				t.Fatalf("closed SESSION_END boundaries = %d, want %d", closed, tc.wantEnds)
			}
		})
	}
}

// TestSession_TerminalBoundaryReachesNoJobWatch pins what a dropped terminal
// boundary costs the job manager, which is nothing.
//
// The emit site hands the terminal SESSION_END to jobManager.onSessionEvent
// only when the event channel accepted it, while every other emitter fans out
// unconditionally, and that asymmetry reads as a projection gap: a full buffer
// with nothing draining, or a bridge wedged until the close deadline, drops
// the event and skips the fan-out with it.
//
// Nothing is lost, because close settles the job manager's runtime state --
// every watch detached, the manager marked closing -- in its durable-jobs step,
// well before it emits the terminal boundary. A fan-out at the emit would find
// an empty registry. The watch registered here is live across the whole close,
// crosses it, and still records no fire from the terminal boundary.
func TestSession_TerminalBoundaryReachesNoJobWatch(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	jm := sess.jobManager
	if jm == nil {
		t.Fatal("session has no job manager; this test would prove nothing")
	}
	if _, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"*"}}); err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	jm.mu.Lock()
	var watched *watchConfig
	for cfg := range jm.watches.Values() {
		watched = cfg
	}
	firesBefore := 0
	if watched != nil {
		firesBefore = watched.accounting.Matches()
	}
	jm.mu.Unlock()
	if watched == nil {
		t.Fatal("wildcard session watch was not registered")
	}

	// Fill the event buffer with nothing draining it, so the terminal boundary
	// below cannot be delivered and takes exactly the path the asymmetry is
	// about. Emitting past the buffer is what proves it is full: a session with
	// no authoritative consumer drops rather than waiting.
	emitN(sess, cap(sess.Events())*2)
	if got := len(sess.Events()); got != cap(sess.Events()) {
		t.Fatalf("buffered %d events, want the buffer full at %d", got, cap(sess.Events()))
	}
	sess.CloseForShutdown()

	terminal := 0
	for ev := range sess.Events() {
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		if d, ok := ev.Data.(events.SessionEndData); ok && d.State == string(SessionClosed) {
			terminal++
		}
	}
	if terminal != 0 {
		t.Fatalf("terminal boundary was delivered %d times; the full-buffer drop this test is about did not happen", terminal)
	}

	if !jm.isClosing() {
		t.Fatal("job manager is not closing after the session closed")
	}
	if watches := jm.watchStatusSnapshots(); len(watches) != 0 {
		t.Fatalf("job manager still holds %d watch(es) after close; the terminal boundary's fan-out would have had a registry to reach", len(watches))
	}
	jm.mu.Lock()
	fires := watched.accounting.Matches()
	jm.mu.Unlock()
	if fires != firesBefore {
		t.Fatalf("watch fires = %d, want %d unchanged: the terminal boundary reached job-tree projection after all", fires, firesBefore)
	}
}

// Close's environment-work join waits on exactly the admissions it can name:
// ending one admission's handle twice must not let the join past another that
// is still live. The seam runs on the joining goroutine just before it blocks,
// so ending the second admission there is the only way the join returns.
func TestEnvWorkJoinOutlastsARepeatedEnd(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	first, ok := s.beginEnvWork("first")
	if !ok {
		t.Fatal("first environment work was refused")
	}
	second, ok := s.beginEnvWork("second")
	if !ok {
		t.Fatal("second environment work was refused")
	}
	s.endEnvWork(first)
	s.endEnvWork(first)
	if got := s.outstandingEnvWork(); !slices.Equal(got, []string{"second"}) {
		t.Fatalf("outstanding after ending first twice = %q, want [second]", got)
	}
	waited := false
	s.cfg.testOnly.closeAwaitingEnvWork = func() {
		waited = true
		s.endEnvWork(second)
	}
	s.joinEnvWorkWithinCloseBudget(context.Background())
	if !waited {
		t.Fatal("the join returned without waiting for the admission still live")
	}
	if got := s.outstandingEnvWork(); len(got) != 0 {
		t.Fatalf("outstanding after the join = %q, want none", got)
	}
}

// closeAwaitingEnvWork is the fence tests' signal that a close is waiting at
// its environment-work join, so the join must actually wait once it has fired.
// Spending the budget from inside the seam proves it: a join parked in its
// select can only leave through the budget arm, which names the held work in a
// warning, while a join that fired the seam and then walked on would return
// with the work still held and say nothing.
func TestEnvWorkJoinWaitsAfterSignallingUntilItsBudgetEnds(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	held, ok := s.beginEnvWork("held work")
	if !ok {
		t.Fatal("environment work was refused")
	}
	defer s.endEnvWork(held)
	drainBufferedWarnings(s)
	ctx, spendBudget := context.WithCancel(context.Background())
	defer spendBudget()
	s.cfg.testOnly.closeAwaitingEnvWork = spendBudget
	s.joinEnvWorkWithinCloseBudget(ctx)
	if ctx.Err() == nil {
		t.Fatal("the join never signalled it was waiting on the held work")
	}
	warnings := fenceWarnings(drainBufferedWarnings(s))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "held work") {
		t.Fatalf("fence warnings = %q, want one naming the held work", warnings)
	}
}

// An input that cannot start, because the caller's context is already
// cancelled or the session is closed, ends with an error before any model
// request is sent.
func TestProcessInputKindDoesNotStartWhenCancelledOrClosed(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		closed  bool
		wantErr error
	}{
		{name: "cancelled context", ctx: cancelled, wantErr: context.Canceled},
		{name: "closed session", ctx: context.Background(), closed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }}
			s := newSession(t, withAdapter(adapter))
			if tc.closed {
				s.Close()
			}
			if _, err := s.ProcessInputKind(tc.ctx, "scripted input", nil, EntryUserInput); err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("ProcessInputKind error = %v, want %v", err, tc.wantErr)
			}
			if got := len(adapter.Requests()); got != 0 {
				t.Fatalf("model requests = %d, want none", got)
			}
		})
	}
}

// processOneInput refuses a session that is closing, without running a turn.
func TestProcessOneInputRefusesAClosingSession(t *testing.T) {
	t.Parallel()
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }}
	s := newSession(t, withAdapter(adapter))
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	if _, _, err := s.processOneInput(context.Background(), "closed", nil, EntryUserInput, nil); err == nil {
		t.Fatal("processOneInput on a closing session returned no error")
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("model requests = %d, want none", got)
	}
}

// An autonomous wake that arrives while a question is pending does not run a
// turn: the session keeps waiting for the answer.
func TestProcessInputKindContinuationWakeWaitsForAPendingQuestion(t *testing.T) {
	t.Parallel()
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }}
	s := newSession(t, withAdapter(adapter))
	s.mu.Lock()
	s.questions.Replace([]admission.AskQuestion{{Header: "question", Question: "pending"}})
	s.syncIdleBlockedLocked()
	s.mu.Unlock()
	out, err := s.ProcessInputKind(context.Background(), "wake", nil, EntryContinuation)
	if err != nil || out != "" {
		t.Fatalf("wake while awaiting = (%q, %v), want no output and no error", out, err)
	}
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("model requests = %d, want none", got)
	}
}

// A notification turn that reaches the model with deliverable steering and
// answers with a quiet yield ends on its first model response; it is not asked
// again.
func TestQuietYieldEndsANotificationTurnOnItsFirstModelResponse(t *testing.T) {
	t.Parallel()
	adapter := &agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return quietYieldResponse("quiet-ack", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}}
	s := newSession(t, withAdapter(adapter))
	s.mu.Lock()
	s.inbox.AppendSteering(steeringMessage{Text: "quiet steering"})
	s.mu.Unlock()
	if _, err := s.ProcessInputKind(tripwireCtx(t), "scripted input", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: the quiet yield should end the notification turn on its first round", got)
	}
}

// The empty-response exhaustion error is the empty-response sentinel and no
// other.
func TestEmptyResponseExhaustedErrorMatchesOnlyItsSentinel(t *testing.T) {
	t.Parallel()
	err := &emptyResponseExhaustedError{retries: turn.MaxEmptyRetries}
	if !errors.Is(err, errEmptyResponseExhausted) {
		t.Fatal("empty-response exhaustion lost sentinel identity")
	}
	if errors.Is(err, errBareTextWithoutResultTool) {
		t.Fatal("empty-response exhaustion matched an unrelated sentinel")
	}
}

// TestS2Cov_HandleCompactionTurn_WritesTranscriptAndEmitsEvent covers the
// handleCompactionTurn artifact contract: a SUMMARY turn is appended to the
// transcript and emits EventCompactionTurn.
func TestS2Cov_HandleCompactionTurn_WritesTranscriptAndEmitsEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	path := transcriptPath(dir, sess.ID())
	before, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("read transcript before compaction: %v", err)
	}
	if got := len(before.Entries); got != 0 {
		t.Fatalf("pre-compaction transcript entries = %d, want 0", got)
	}

	var sawCompactionEvent bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if ev.Kind == events.EventCompactionTurn {
				sawCompactionEvent = true
			}
		}
	}()

	sess.handleCompactionTurn(schema.NewTurn(schema.TurnSummary, llm.Assistant("a compaction summary")))

	after, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("read transcript after compaction: %v", err)
	}
	if got := len(after.Entries); got != len(before.Entries)+1 {
		t.Fatalf("post-compaction transcript entries = %d, want %d", got, len(before.Entries)+1)
	}
	entry := after.Entries[len(after.Entries)-1]
	if entry.Turn.Kind != schema.TurnSummary {
		t.Fatalf("appended turn kind = %v, want %v", entry.Turn.Kind, schema.TurnSummary)
	}
	if got, want := entry.Turn.Message.Text(), "a compaction summary"; got != want {
		t.Fatalf("appended turn text = %q, want %q", got, want)
	}

	sess.Close()
	<-done
	if !sawCompactionEvent {
		t.Fatal("EventCompactionTurn was not emitted")
	}
}

// TestS2Cov_AcceptContinuationInput_AppendsSteeringAndMarker covers the goal
// continuation acceptance: it emits EventGoalContinuation and records the full
// prompt as a steering turn (not a user bubble).
func TestS2Cov_AcceptContinuationInput_AppendsSteeringAndMarker(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	var sawGoal bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if ev.Kind == events.EventGoalContinuation {
				sawGoal = true
			}
		}
	}()

	sess.acceptContinuationInput(context.Background(), "keep going toward the objective", "")

	if k := s2cov_lastTurnKind(sess); k != schema.TurnSteering {
		t.Fatalf("last turn kind = %v, want TurnSteering", k)
	}
	sess.mu.Lock()
	var sawInput bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == "keep going toward the objective" {
			sawInput = true
		}
	}
	sess.mu.Unlock()
	if !sawInput {
		t.Fatal("continuation prompt not recorded as a steering turn")
	}

	sess.Close()
	<-done
	if !sawGoal {
		t.Fatal("EventGoalContinuation was not emitted")
	}
}

// TestW2Conc_ProcessOneInputClosedSessionBails pins the entry guard: driving an
// input turn on an already-closed session returns a "session is closed" error
// without processing, so a late input racing Close does not resurrect the loop.
func TestW2Conc_ProcessOneInputClosedSessionBails(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.Close()

	_, _, err := s.processOneInput(context.Background(), "hello", nil, EntryUserInput, nil)
	if err == nil || !strings.Contains(err.Error(), "session is closed") {
		t.Fatalf("processOneInput on a closed session err = %v, want 'session is closed'", err)
	}
}

func TestSessionAwaitingStringIsWireAwaiting(t *testing.T) {
	t.Parallel()
	// The string is load-bearing: SessionProcessing is "active", and every
	// status switch on the wire journey defaults unknown strings to idle.
	if got := string(SessionAwaiting); got != "awaiting" {
		t.Fatalf("SessionAwaiting = %q, want %q", got, "awaiting")
	}
}

// TestMeta_CreatedAtStableAcrossCalls pins the WS2 A2 fix: Meta().CreatedAt
// must reflect the session's true creation time and stay stable across
// repeated calls (i.e. across autosaves), not get re-stamped to "now" every
// time Meta() is called. UpdatedAt, by contrast, is expected to keep tracking
// the clock.
func TestMeta_CreatedAtStableAcrossCalls(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	first := sess.Meta()

	clk.Advance(time.Hour)

	second := sess.Meta()

	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("CreatedAt changed across Meta() calls: first=%v second=%v", first.CreatedAt, second.CreatedAt)
	}
	if !second.UpdatedAt.After(first.UpdatedAt) {
		t.Fatalf("UpdatedAt did not advance: first=%v second=%v", first.UpdatedAt, second.UpdatedAt)
	}
}

// TestRestoreSeedsMetricsIntoMeta pins the WS2 A3 K2-seeding-half fix: restoring
// a session from a SessionMeta carrying persisted WorkMillis/CumulativeUsage
// must seed those totals into the live session so Meta(), read immediately
// after restore (before any autosave has a chance to run), reflects the
// persisted values rather than a freshly constructed session's zeroes.
func TestRestoreSeedsMetricsIntoMeta(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	meta := schema.SessionMeta{
		ID:         "01RESTOREMETRICSSEED0001",
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		CreatedAt:  time.Now().UTC(),
		WorkMillis: 5000,
		CumulativeUsage: schema.CumulativeUsage{
			InputTokens:     100,
			OutputTokens:    200,
			CacheReadTokens: 50,
			TotalTokens:     300,
		},
	}

	sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), env, meta, "")
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	got := sess.Meta()
	if got.WorkMillis != 5000 {
		t.Fatalf("Meta().WorkMillis = %d, want 5000", got.WorkMillis)
	}
	if got.CumulativeUsage != meta.CumulativeUsage {
		t.Fatalf("Meta().CumulativeUsage = %+v, want %+v", got.CumulativeUsage, meta.CumulativeUsage)
	}
}

// TestActiveTurnStartedAtMillis_MidTurnVsIdle pins the WS2 A7 accessor: an idle
// session reports 0, while a session mid-turn (SessionProcessing with a
// stamped turnStartedAt) reports that instant as a Unix timestamp in
// milliseconds — the wire contract for EvenerThread.ActiveTurnStartedAt, which
// the web reducer reads as epoch-ms. Directly sets the unexported
// state/turnStartedAt fields to simulate mid-turn without driving a real model
// call, mirroring TestWorkMillis_CloseMidTurnCounts' established idiom in
// session_workmillis_test.go.
func TestActiveTurnStartedAtMillis_MidTurnVsIdle(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	if got := sess.ActiveTurnStartedAtMillis(); got != 0 {
		t.Fatalf("idle ActiveTurnStartedAtMillis() = %d, want 0", got)
	}

	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.turnStartedAt = clk.Now()
	sess.mu.Unlock()

	if want, got := clk.Now().UnixMilli(), sess.ActiveTurnStartedAtMillis(); got != want {
		t.Fatalf("mid-turn ActiveTurnStartedAtMillis() = %d, want %d", got, want)
	}
}

// TestWorkMillisSnapshot_MatchesAccumulatedWork pins the WS2 A7 accessor:
// WorkMillisSnapshot reads the same accumulated total Meta().WorkMillis
// reports, without requiring a full Meta() call.
func TestWorkMillisSnapshot_MatchesAccumulatedWork(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	sess.mu.Lock()
	sess.workMillis = 4200
	sess.mu.Unlock()

	if got := sess.WorkMillisSnapshot(); got != 4200 {
		t.Fatalf("WorkMillisSnapshot() = %d, want 4200", got)
	}
}

// TestCumulativeUsageSnapshot_MatchesContextManagerTotal pins the WS2 A7
// accessor: CumulativeUsageSnapshot mirrors the context manager's running
// total directly (the same source Meta().CumulativeUsage derives from).
func TestCumulativeUsageSnapshot_MatchesContextManagerTotal(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	want := llm.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}
	sess.contextMgr.SetCumulativeUsage(want)

	got := sess.CumulativeUsageSnapshot()
	if got.InputTokens != want.InputTokens || got.OutputTokens != want.OutputTokens || got.TotalTokens != want.TotalTokens {
		t.Fatalf("CumulativeUsageSnapshot() = %+v, want %+v", got, want)
	}
}

// TestResumedSubagentMetaSurvivesAutosave pins that a bare `serve --resume
// <delegate-id>` keeps the whole persisted lineage pair — is_subagent AND
// parent_session_id. That restore leaves the spawn carrier empty (spawn is
// json:"-", never persisted), so a Meta() deriving either field from cfg.spawn
// alone rewrites the delegate as a parentless root on the next autosave. The
// pair has to hold together: the hub's tree hides is_subagent rows from the
// top level and nests them under their parent, so a delegate saved with the
// flag but no parent id disappears from both views.
func TestResumedSubagentMetaSurvivesAutosave(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	const parentID = "spawning-root"
	meta := schema.SessionMeta{
		ID:              "resumed-delegate",
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
		ParentSessionID: parentID,
		Config:          (SessionConfig{}).toSnapshot(),
	}
	// restoreCfg.spawn intentionally left zero: the bare-resume case.
	sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if sess.cfg.spawn.parentSessionID != "" {
		t.Fatalf("test setup: spawn carrier not empty (%q) — the case under test requires it empty", sess.cfg.spawn.parentSessionID)
	}
	live := sess.Meta()
	if !live.IsSubagent {
		t.Error("Meta().IsSubagent = false right after resuming a delegate, want true")
	}
	if live.ParentSessionID != parentID {
		t.Errorf("Meta().ParentSessionID = %q right after resuming a delegate, want %q", live.ParentSessionID, parentID)
	}

	sess.maybeAutoSave()
	saved, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if !saved.IsSubagent {
		t.Error("autosave rewrote is_subagent to false for a resumed delegate")
	}
	if saved.ParentSessionID != parentID {
		t.Errorf("autosave rewrote parent_session_id to %q for a resumed delegate, want %q", saved.ParentSessionID, parentID)
	}
	if saved.DivergenceTurn != 0 {
		t.Errorf("autosave invented a divergence turn (%d) for a spawned delegate, want 0", saved.DivergenceTurn)
	}
}

// TestMeta_VisionModelSurvivesRoundTrip pins that the SessionMeta population
// path in agent/session_state.go carries cfg.VisionModel through to the wire
// form with the correct JSON tag.
func TestMeta_VisionModelSurvivesRoundTrip(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{VisionModel: "anthropic/claude-haiku-4-5"}))

	meta := sess.Meta()
	if meta.VisionModel != "anthropic/claude-haiku-4-5" {
		t.Fatalf("Meta().VisionModel = %q, want %q", meta.VisionModel, "anthropic/claude-haiku-4-5")
	}

	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if !strings.Contains(string(data), `"vision_model":"anthropic/claude-haiku-4-5"`) {
		t.Fatalf("meta JSON missing vision_model: %s", data)
	}
}

// Queued input or a pending notification means the session still has work of
// its own, even while it rests idle.
func TestAutonomyInFlightCountsQueuedInputAndPendingNotifications(t *testing.T) {
	t.Parallel()
	if (&Session{state: SessionIdle}).autonomyInFlight() {
		t.Fatal("an idle session with nothing pending reported work in flight")
	}
	notified := &Session{state: SessionIdle}
	notified.enqueueJobNotification(delivery.JobNotification{JobID: "pending"})
	if !notified.autonomyInFlight() {
		t.Fatal("a pending notification was not reported as work in flight")
	}
	queued := &Session{state: SessionIdle}
	queued.inbox.PrependInput(queuedInput{})
	if !queued.autonomyInFlight() {
		t.Fatal("queued input was not reported as work in flight")
	}
}

func TestCumulativeUsageSnapshotCarriesCacheReads(t *testing.T) {
	t.Parallel()
	cache := 3
	got := cumulativeUsageSnapshot(llm.Usage{InputTokens: 10, OutputTokens: 4, TotalTokens: 14, CacheReadTokens: &cache})
	want := schema.CumulativeUsage{InputTokens: 10, OutputTokens: 4, CacheReadTokens: 3, TotalTokens: 14}
	if got != want {
		t.Fatalf("snapshot = %+v, want %+v", got, want)
	}
	if got := cumulativeUsageSnapshot(llm.Usage{InputTokens: 10}); got.CacheReadTokens != 0 {
		t.Fatalf("cache reads without a reported count = %d, want 0", got.CacheReadTokens)
	}
}

// A session without a context manager reports no context pressure.
func TestContextPressureIsZeroWithoutAContextManager(t *testing.T) {
	t.Parallel()
	if got := (&Session{}).contextPressure(); got != 0 {
		t.Fatalf("context pressure = %v, want 0", got)
	}
}

// Once a session is closing, no state change reopens it.
func TestSetStateIfOpenLockedLeavesAClosingSessionAlone(t *testing.T) {
	t.Parallel()
	closing := &Session{closing: true, state: SessionIdle}
	closing.setStateIfOpenLocked(SessionProcessing)
	if closing.state != SessionIdle {
		t.Fatalf("state = %q, want a closing session left idle", closing.state)
	}
	open := &Session{state: SessionIdle}
	open.setStateIfOpenLocked(SessionProcessing)
	if open.state != SessionProcessing {
		t.Fatalf("state = %q, want an open session moved to processing", open.state)
	}
}

// A turn's wall-clock is added to the session's work time once, and a clock that
// reads before the turn started adds nothing.
func TestAccumulateWorkLockedClampsNegativeDurations(t *testing.T) {
	t.Parallel()
	now := time.Unix(20, 0)
	skewed := &Session{turnStartedAt: now.Add(time.Second)}
	if got := skewed.accumulateWorkLocked(now); got != 0 || skewed.workMillis != 0 {
		t.Fatalf("skewed turn added %d ms (total %d), want 0", got, skewed.workMillis)
	}
	timed := &Session{turnStartedAt: now.Add(-1500 * time.Millisecond)}
	if got := timed.accumulateWorkLocked(now); got != 1500 || timed.workMillis != 1500 {
		t.Fatalf("timed turn added %d ms (total %d), want 1500", got, timed.workMillis)
	}
	if got := timed.accumulateWorkLocked(now); got != 0 {
		t.Fatalf("the same turn counted twice: %d ms", got)
	}
}

// A closing session aborts every guarded step with context.Canceled.
func TestClosingGuardsReportCancellation(t *testing.T) {
	t.Parallel()
	closing := &Session{closing: true}
	if err := closing.abortIfClosing(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("abortIfClosing = %v, want context.Canceled", err)
	}
	if err := closing.errIfClosing(); !errors.Is(err, context.Canceled) {
		t.Fatalf("errIfClosing = %v, want context.Canceled", err)
	}
	open := &Session{}
	if err := open.abortIfClosing(context.Background()); err != nil {
		t.Fatalf("abortIfClosing on an open session = %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := open.abortIfClosing(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("abortIfClosing with a cancelled context = %v, want context.Canceled", err)
	}
	if err := open.errIfClosing(); err != nil {
		t.Fatalf("errIfClosing on an open session = %v", err)
	}
}

// A metadata save that fails during autosave surfaces as one warning event
// instead of being dropped.
func TestMaybeAutoSave_FailureEmitsWarning(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	profile := NewOpenAIProfile("gpt-5")
	s := &Session{
		id:         "autosave",
		stateDir:   blocker,
		profile:    profile,
		contextMgr: contextmgr.NewManager(profile, nil, newAuxCaller(nil)),
		clock:      agenttest.NewFakeClock(),
		stream:     newEventStream(1),
	}
	s.maybeAutoSave()
	select {
	case ev := <-s.Events():
		if ev.Kind != events.EventWarning {
			t.Fatalf("event kind = %v, want warning", ev.Kind)
		}
	default:
		t.Fatal("failed autosave emitted no warning")
	}
}

// TestContextPressure_NilContextMgr covers the nil contextMgr path (line
// 200-201).
func TestContextPressure_NilContextMgr(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.contextPressure(); got != 0 {
		t.Fatalf("expected 0, got %f", got)
	}
}

// TestClosingOrClosedLocked covers the closing/closed check.
func TestClosingOrClosedLocked(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.closingOrClosedLocked() {
		t.Fatal("expected false for non-closing, non-closed session")
	}
	s.closing = true
	if !s.closingOrClosedLocked() {
		t.Fatal("expected true for closing session")
	}
	s.closing = false
	s.state = SessionClosed
	if !s.closingOrClosedLocked() {
		t.Fatal("expected true for closed session")
	}
}

// TestSetStateIfOpenLocked covers the setStateIfOpenLocked function (lines
// 213-218).
func TestSetStateIfOpenLocked(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionIdle}
	s.setStateIfOpenLocked(SessionProcessing)
	if s.state != SessionProcessing {
		t.Fatalf("state = %v, want SessionProcessing", s.state)
	}

	// Should be a no-op when closing.
	s.closing = true
	s.setStateIfOpenLocked(SessionIdle)
	if s.state != SessionProcessing {
		t.Fatalf("state changed while closing: %v", s.state)
	}
}

func TestIdleLifecycleJobsHooksAndCloseExport(t *testing.T) {
	t.Parallel()
	root, work := t.TempDir(), t.TempDir()
	owner, err := llm.NewSessionOwnershipAPILogger(root)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	contender, err := llm.NewSessionOwnershipAPILogger(root)
	if err != nil {
		t.Fatal(err)
	}
	defer contender.Close()
	client := llm.NewClient()
	client.Use(owner)
	env := execenv.NewLocalExecutionEnvironment(work)
	tests := testConfig{skipGitSnapshot: true, minimalSystemPrompt: true}
	plainExport := filepath.Join(root, "plain.json")
	s, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		StateDir: root, AcquireSessionOwnership: owner.ReserveSession, ExportATIFPath: plainExport, testOnly: tests,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := s.ID()
	path := schema.SessionTranscriptPath(root, id)
	input := strings.Repeat("a", 128<<10)
	s.appendTurn(schema.TurnUserInput, llm.User(input))

	runJob := func(s *Session, env *execenv.LocalExecutionEnvironment, output string) string {
		t.Helper()
		result := runShell(t.Context(), s.jobManager, env, shelltool.Request{
			Command: "printf %s " + shellquote.Literal(output), Mode: shelltool.Foreground, WorkingDir: work,
		})
		if result.ExitCode == nil || *result.ExitCode != 0 || result.Settle == nil {
			t.Fatalf("shell job: %+v", result)
		}
		return result.Settle(true)
	}
	checkOutput := func(job, want string) string {
		t.Helper()
		read, err := jobview.LoadSessionJobRecord(root, id, job, nil)
		if err != nil || !read.Found() || !filepath.IsAbs(read.Record().OutputPath) {
			t.Fatalf("absolute output reference for %s: %+v, %v", job, read.Record(), err)
		}
		page, ok, err := LoadSessionJobOutputPage(root, id, job, nil, 1024, nil)
		if err != nil || !ok || page.Data != want {
			t.Fatalf("job %s output: %q, found=%v, err=%v", job, page.Data, ok, err)
		}
		return read.Record().OutputPath
	}
	oldJob := runJob(s, env, "one")
	oldOutput := checkOutput(oldJob, "one")
	closeWithIdleHook(t, s, path, contender)
	control := readExportedATIF(t, plainExport)
	if control.SessionID != id || len(control.Steps) != 1 || control.Steps[0].Message != input {
		t.Fatalf("plain export: session=%q steps=%d", control.SessionID, len(control.Steps))
	}

	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	transcripttest.Archive(t, path)
	if checkOutput(oldJob, "one") != oldOutput {
		t.Fatal("archive moved retained output")
	}
	meta, err := schema.LoadSessionMeta(root, id)
	if err != nil {
		t.Fatal(err)
	}
	resumedExport := filepath.Join(root, "resumed.json")
	env = execenv.NewLocalExecutionEnvironment(work)
	resumed, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
		StateDir: root, AcquireSessionOwnership: owner.ReserveSession, ExportATIFPath: resumedExport, testOnly: tests,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	// Append through the restored writer without changing the model-visible trajectory.
	notice := schema.NoticeInfo{Kind: schema.NoticeTurnLimit, TurnLimit: &schema.TurnLimitNotice{MaxTurns: 1}}
	if !resumed.recordTranscriptOnlyAt(schema.Turn{Kind: schema.TurnNotice, Notice: &notice}, transcript.PlaceSession).Recorded {
		t.Fatal("restored session did not record the notice")
	}
	newJob := runJob(resumed, env, "two")
	newOutput := checkOutput(newJob, "two")
	closeWithIdleHook(t, resumed, path, contender)
	if checkOutput(oldJob, "one") != oldOutput || checkOutput(newJob, "two") != newOutput {
		t.Fatal("restore moved retained output")
	}
	if got := readExportedATIF(t, resumedExport); !reflect.DeepEqual(got, control) {
		t.Fatalf("resumed export differs: session=%q steps=%d", got.SessionID, len(got.Steps))
	}
}

func TestIdleLifecycleHookWithoutPersistence(t *testing.T) {
	t.Parallel()
	s, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	closeWithIdleHook(t, s, "", nil)
}

func closeWithIdleHook(t *testing.T, s *Session, path string, contender *llm.APILogger) {
	t.Helper()
	input := filepath.Join(t.TempDir(), "hook.json")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSessionEnd, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Command: "cat > " + shellquote.Literal(input), Timeout: 30,
	})
	var checked bool
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, _ events.EventData) {
		if kind != events.EventHookEnd || path == "" {
			return
		}
		checked = true
		if err := contender.ReserveSession(s.ID()); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Errorf("session reservation at hook end: %v", err)
		}
		release, err := transcript.GuardRemoval(path)
		if release != nil {
			release()
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("writer claim at hook end: %v", err)
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) == 0 {
			t.Errorf("hook transcript: bytes=%d err=%v", len(raw), err)
		}
		for line := range bytes.Lines(raw) {
			if !json.Valid(line) {
				t.Errorf("hook transcript is not plain JSONL")
				break
			}
		}
	})
	s.hookRunner = runner
	s.Close()
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	var hook map[string]any
	if err := json.Unmarshal(data, &hook); err != nil {
		t.Fatal(err)
	}
	got, present := hook["transcript_path"]
	if path == "" {
		if present {
			t.Fatalf("unpersisted hook got path %v", got)
		}
	} else if !checked || got != path {
		t.Fatalf("hook path=%v want=%q checked=%v", got, path, checked)
	}
}

// lifecycleTestSession builds a session matching the lifecycle harness config
// (fake clock, deny env, per-child factory), returning it plus the fake clock and
// an events-drain join. It is the shared rig for the C1/C2 op tests below.
func lifecycleTestSession(t *testing.T, parentResponder func(llm.Request) llm.Response, factory func() *llm.Client) (*Session, *agenttest.FakeClock) {
	t.Helper()
	clk := agenttest.NewFakeClock()
	env := &agenttest.DenyEnv{WorkDir: lifecycleWorkDir}

	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: parentResponder})
	cfg := SessionConfig{
		clock:                 clk,
		MaxSubagentDepth:      1,
		MaxToolRoundsPerInput: 10,
		LLMSleep:              func(_ context.Context, d time.Duration) error { clk.Sleep(d); return nil },
	}
	cfg.testOnly.childClientFactory = factory

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainDone := make(chan struct{})
	go func() {
		for range sess.Events() {
		}
		close(drainDone)
	}()
	t.Cleanup(func() {
		sess.Close()
		<-drainDone
	})
	return sess, clk
}

// TestRestoreSessionConfigUsesInjectedClock keeps the restore path on the same
// deterministic clock boundary as NewSession. Stateful fuzzers advance this
// clock to settle job and watch work without relying on wall time.
func TestRestoreSessionConfigUsesInjectedClock(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider:  "openai",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	})

	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		&agenttest.DenyEnv{WorkDir: t.TempDir()},
		schema.SessionMeta{ID: ulid.Make().String(), ProfileID: "openai", Model: "gpt-5.2", CreatedAt: clk.Now()},
		RestoreSessionConfig{
			StateDir: t.TempDir(),
			clock:    clk,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if sess.clock != clk {
		t.Fatalf("restored session clock = %T, want injected fake clock", sess.clock)
	}
	if sess.jobManager.clock != clk {
		t.Fatalf("restored job manager clock = %T, want injected fake clock", sess.jobManager.clock)
	}
}

func TestRestoreSessionLifetimeOwnsRootAndChild(t *testing.T) {
	t.Parallel()
	owner, cancelOwner := context.WithCancel(context.Background())
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider:  "openai",
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	})
	meta := schema.SessionMeta{
		ID:        ulid.Make().String(),
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		&agenttest.DenyEnv{WorkDir: t.TempDir()},
		meta,
		RestoreSessionConfig{
			LifetimeContext: owner,
			StateDir:        t.TempDir(),
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)

	prepared := prepareStableChild(t, restored, delegateArgs{Task: "child task"})
	t.Cleanup(prepared.runCancel)
	t.Cleanup(prepared.sub.sess.Close)

	for name, done := range map[string]<-chan struct{}{
		"root":  restored.sessionCtx.Done(),
		"child": prepared.sub.sess.sessionCtx.Done(),
	} {
		select {
		case <-done:
			t.Fatalf("%s context ended before owner cancellation", name)
		default:
		}
	}

	cancelOwner()
	for name, done := range map[string]<-chan struct{}{
		"root":  restored.sessionCtx.Done(),
		"child": prepared.sub.sess.sessionCtx.Done(),
	} {
		select {
		case <-done:
		default:
			t.Fatalf("%s context outlived restored-session owner", name)
		}
	}
}

// TestLifecycleBackgroundShellQuiesces proves the C2 path: a turn that issues a
// background shell tool call actually starts a background job, and quiesceJobs
// drives it to a terminal status deterministically.
func TestLifecycleBackgroundShellQuiesces(t *testing.T) {
	t.Parallel()
	var round atomic.Int64
	responder := func(llm.Request) llm.Response {
		if round.Add(1) == 1 {
			return buildResponse(kindShellBackground, 0)
		}
		return agenttest.FinalResponse("done")
	}
	sess, clk := lifecycleTestSession(t, responder, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "run a background job", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	quiesceJobs(sess, clk)

	if running := sess.jobManager.runningJobIDs(); len(running) != 0 {
		t.Fatalf("after quiesce, %d jobs still running, want 0", len(running))
	}
	jobs := sess.jobManager.listing().List(jobview.Filter{})
	var shellJobs int
	for _, rec := range jobs {
		if rec.Type == jobstore.JobShell {
			shellJobs++
			if !rec.Status.IsTerminal() {
				t.Fatalf("background shell job %s status = %s, want terminal", rec.JobID, rec.Status)
			}
		}
	}
	if shellJobs != 1 {
		t.Fatalf("found %d shell jobs, want exactly 1 (background job must actually start)", shellJobs)
	}
}
