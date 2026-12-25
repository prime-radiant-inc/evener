package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type scriptedStreamAdapter struct {
	name string

	mu       sync.Mutex
	scripts  []func(ctx context.Context, req Request) (Stream, error)
	requests []Request
}

func (a *scriptedStreamAdapter) Name() string { return a.name }

func (a *scriptedStreamAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	_ = req
	return Response{}, errors.New("not implemented")
}

func (a *scriptedStreamAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	if len(a.scripts) == 0 {
		a.mu.Unlock()
		return nil, errors.New("no scripted stream remaining")
	}
	s := a.scripts[0]
	a.scripts = a.scripts[1:]
	a.mu.Unlock()
	return s(ctx, req)
}

func (a *scriptedStreamAdapter) Requests() []Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Request{}, a.requests...)
}

// replayEvents is a stream script that sends evs on a fresh channel stream in
// order and closes it, cancelling the stream's context once the last event has
// landed - the shape every scripted stream that runs to completion follows.
// Scripts that block on a context or an external signal stay hand-written.
func replayEvents(evs ...StreamEvent) func(ctx context.Context, req Request) (Stream, error) {
	return func(ctx context.Context, _ Request) (Stream, error) {
		_, cancel := context.WithCancel(ctx)
		st := NewChanStream(cancel)
		go func() {
			defer st.CloseSend()
			for _, ev := range evs {
				st.Send(ev)
			}
			cancel()
		}()
		return st, nil
	}
}

// finishEvent carries resp as the stream's finish event, the tail of every
// complete scripted stream.
func finishEvent(resp Response) StreamEvent {
	return StreamEvent{Type: StreamEventFinish, FinishReason: &resp.Finish, Response: &resp}
}

// newScriptedStreamClient returns a client whose "openai" adapter runs the
// given scripts in order, plus the adapter for request assertions.
func newScriptedStreamClient(scripts ...func(ctx context.Context, req Request) (Stream, error)) (*Client, *scriptedStreamAdapter) {
	a := &scriptedStreamAdapter{name: "openai", scripts: scripts}
	c := NewClient()
	c.Register(a)
	return c, a
}

func TestStreamGenerate_RejectsPromptAndMessagesTogether(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c := NewClient()
	c.Register(&scriptedStreamAdapter{name: "openai"})
	prompt := "hi"
	_, err := StreamGenerate(context.Background(), GenerateOptions{
		Client:   c,
		Model:    "m",
		Prompt:   &prompt,
		Messages: []Message{User("u")},
	})
	if err == nil {
		t.Fatalf("expected error")
	}
	if _, ok := errors.AsType[*ConfigurationError](err); !ok {
		t.Fatalf("expected ConfigurationError, got %T (%v)", err, err)
	}
}

func TestStreamGenerate_TimeoutPerStep_EmitsRequestTimeoutError(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					<-ctx.Done()
					cancel()
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:         c,
		Model:          "m",
		Provider:       "openai",
		Prompt:         &prompt,
		TimeoutPerStep: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var sawErr error
	for ev := range res.Events() {
		if ev.Type == StreamEventError && ev.Err != nil {
			sawErr = ev.Err
		}
	}
	if sawErr == nil {
		t.Fatalf("expected error event")
	}
	var rte *requestTimeoutError
	if !errors.As(sawErr, &rte) {
		t.Fatalf("expected RequestTimeoutError, got %T (%v)", sawErr, sawErr)
	}
	_, rerr := res.Response()
	if !errors.As(rerr, &rte) {
		t.Fatalf("Response error: expected RequestTimeoutError, got %T (%v)", rerr, rerr)
	}
}

func TestStreamGenerate_TimeoutTotal_EmitsRequestTimeoutError(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					<-ctx.Done()
					cancel()
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:       c,
		Model:        "m",
		Provider:     "openai",
		Prompt:       &prompt,
		TimeoutTotal: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var sawErr error
	for ev := range res.Events() {
		if ev.Type == StreamEventError && ev.Err != nil {
			sawErr = ev.Err
		}
	}
	if sawErr == nil {
		t.Fatalf("expected error event")
	}
	var rte *requestTimeoutError
	if !errors.As(sawErr, &rte) {
		t.Fatalf("expected RequestTimeoutError, got %T (%v)", sawErr, sawErr)
	}
	_, rerr := res.Response()
	if !errors.As(rerr, &rte) {
		t.Fatalf("Response error: expected RequestTimeoutError, got %T (%v)", rerr, rerr)
	}
}

func TestStreamGenerate_SimpleStreaming_YieldsDeltasAndFinish(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	fin := Response{Provider: "openai", Model: "m", Message: Assistant("Hello"), Finish: FinishReason{Reason: "stop"}}
	c, _ := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "Hel"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "lo"},
		StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"},
		finishEvent(fin),
	))

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var deltas []string
	var kinds []StreamEventType
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
		if ev.Type == StreamEventTextDelta {
			deltas = append(deltas, ev.Delta)
		}
	}
	if strings.Join(deltas, "") != "Hello" {
		t.Fatalf("deltas: %q", strings.Join(deltas, ""))
	}

	gotResp, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if gotResp == nil || strings.TrimSpace(gotResp.Text()) != "Hello" {
		t.Fatalf("final response: %+v", gotResp)
	}

	foundStart := false
	foundFinish := false
	for _, k := range kinds {
		if k == StreamEventStreamStart {
			foundStart = true
		}
		if k == StreamEventFinish {
			foundFinish = true
		}
	}
	if !foundStart || !foundFinish {
		t.Fatalf("expected STREAM_START and FINISH (kinds=%v)", kinds)
	}
}

func TestStreamGenerate_ToolLoop_EmitsStepFinishAndContinues(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	call := ToolCallData{ID: "c1", Name: "t1", Arguments: json.RawMessage(`{"x":1}`), Type: "function"}
	step1Resp := Response{
		Provider: "openai",
		Model:    "m",
		Message: Message{Role: RoleAssistant, Content: []ContentPart{
			{Kind: ContentToolCall, ToolCall: &call},
		}},
		Finish: FinishReason{Reason: "tool_calls"},
	}
	step2Resp := Response{Provider: "openai", Model: "m", Message: Assistant("ok"), Finish: FinishReason{Reason: "stop"}}

	// Step 1: tool call. Step 2: final text.
	c, a := newScriptedStreamClient(
		replayEvents(
			StreamEvent{Type: StreamEventStreamStart},
			StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}},
			StreamEvent{Type: StreamEventToolCallDelta, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Arguments: call.Arguments, Type: "function"}},
			StreamEvent{Type: StreamEventToolCallEnd, ToolCall: &call},
			finishEvent(step1Resp),
		),
		replayEvents(
			StreamEvent{Type: StreamEventStreamStart},
			StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
			StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "ok"},
			StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"},
			finishEvent(step2Resp),
		),
	)

	prompt := "hi"
	rounds := 1
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:        c,
		Model:         "m",
		Provider:      "openai",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "t1", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
				Execute: func(ctx context.Context, args any) (any, error) {
					_ = ctx
					_ = args
					return "done", nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var kinds []StreamEventType
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
	}

	stepFinish := false
	finalFinish := false
	for _, k := range kinds {
		if k == StreamEventStepFinish {
			stepFinish = true
		}
		if k == StreamEventFinish {
			finalFinish = true
		}
	}
	if !stepFinish {
		t.Fatalf("expected STEP_FINISH event (kinds=%v)", kinds)
	}
	if !finalFinish {
		t.Fatalf("expected final FINISH event (kinds=%v)", kinds)
	}

	gotResp, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if gotResp == nil || strings.TrimSpace(gotResp.Text()) != "ok" {
		t.Fatalf("final response: %+v", gotResp)
	}

	reqs := a.Requests()
	if got := len(reqs); got != 2 {
		t.Fatalf("adapter stream calls: got %d want 2", got)
	}

	// Step-1 request must contain no tool-result messages.
	for _, m := range reqs[0].Messages {
		if m.Role == RoleTool {
			t.Fatalf("unexpected tool result in step-1 request: %+v", m)
		}
	}

	// Step-2 request must include a tool result for call "c1".
	foundToolResult := false
	for _, m := range reqs[1].Messages {
		if m.Role != RoleTool {
			continue
		}
		for _, p := range m.Content {
			if p.Kind == ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == "c1" {
				foundToolResult = true
			}
		}
	}
	if !foundToolResult {
		t.Fatalf("expected tool result for call c1 in step-2 request; msgs=%+v", reqs[1].Messages)
	}
}

func TestStreamGenerate_PassiveToolCall_StopsWithoutStepFinish(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	call := ToolCallData{ID: "c1", Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
	resp := Response{
		Provider: "openai",
		Model:    "m",
		Message: Message{Role: RoleAssistant, Content: []ContentPart{
			{Kind: ContentToolCall, ToolCall: &call},
		}},
		Finish: FinishReason{Reason: "tool_calls"},
	}

	c, _ := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}},
		StreamEvent{Type: StreamEventToolCallEnd, ToolCall: &call},
		finishEvent(resp),
	))

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		Tools: []Tool{
			// Defined but no execute handler => passive tool.
			{Definition: ToolDefinition{Name: "t1", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}},
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var kinds []StreamEventType
	finishCount := 0
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
		if ev.Type == StreamEventFinish {
			finishCount++
		}
	}
	for _, k := range kinds {
		if k == StreamEventStepFinish {
			t.Fatalf("did not expect STEP_FINISH for passive tool calls (kinds=%v)", kinds)
		}
	}
	if finishCount != 1 {
		t.Fatalf("expected exactly 1 FINISH event for passive tool call stop; got %d (kinds=%v)", finishCount, kinds)
	}
	gotResp, rerr := res.Response()
	if rerr != nil {
		t.Fatalf("Response() error: %v", rerr)
	}
	if gotResp == nil {
		t.Fatal("Response() returned nil")
	}
}

func TestStreamGenerate_DoesNotRetryAfterPartialDataDelivered(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c, a := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "hi"},
		StreamEvent{Type: StreamEventError, Err: NewStreamError("openai", "boom", nil)},
	))

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		RetryPolicy: &RetryPolicy{
			MaxRetries: 2,
			BaseDelay:  1 * time.Millisecond,
			MaxDelay:   1 * time.Millisecond,
			Jitter:     false,
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			_ = ctx
			_ = d
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var sawError bool
	for ev := range res.Events() {
		if ev.Type == StreamEventError {
			sawError = true
		}
	}
	if !sawError {
		t.Fatalf("expected ERROR event")
	}
	if got := len(a.Requests()); got != 1 {
		t.Fatalf("expected exactly 1 stream attempt; got %d", got)
	}
	_, rerr := res.Response()
	if rerr == nil {
		t.Fatalf("expected Response() error")
	}
	if _, ok := errors.AsType[*StreamError](rerr); !ok {
		t.Fatalf("expected StreamError, got %T (%v)", rerr, rerr)
	}
}

// TestStreamGenerate_RetriesStreamTruncation verifies that when a stream ends
// without a finish event and no partial output has been delivered, the
// StreamGenerate loop retries the full open+consume cycle with exponential
// backoff — matching the Codex run_with_retry pattern.
func TestStreamGenerate_RetriesStreamTruncation(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c := NewClient()
	var sleepCalls []time.Duration
	sleepMu := sync.Mutex{}
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			// Attempt 1: stream opens but closes without a finish event (truncated).
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					// No finish event — stream truncated.
				}()
				_ = sctx
				return st, nil
			},
			// Attempt 2: stream opens but truncates again.
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					// Nothing at all.
				}()
				_ = sctx
				return st, nil
			},
			// Attempt 3: success.
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					st.Send(StreamEvent{Type: StreamEventTextStart, TextID: "t0"})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "t0", Delta: "hello"})
					fr := FinishReason{Reason: FinishReasonStop}
					st.Send(StreamEvent{
						Type:         StreamEventFinish,
						FinishReason: &fr,
						Response: &Response{
							Provider: "openai",
							Model:    "m",
							Message:  Assistant("hello"),
						},
					})
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		RetryPolicy: &RetryPolicy{
			MaxRetries:        3,
			BaseDelay:         1 * time.Millisecond,
			MaxDelay:          10 * time.Millisecond,
			BackoffMultiplier: 2.0,
			Jitter:            false,
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			sleepMu.Lock()
			sleepCalls = append(sleepCalls, d)
			sleepMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var gotText strings.Builder
	for ev := range res.Events() {
		if ev.Type == StreamEventTextDelta {
			gotText.WriteString(ev.Delta)
		}
		if ev.Type == StreamEventError {
			t.Fatalf("unexpected ERROR event: %v", ev.Err)
		}
	}
	if got, want := gotText.String(), "hello"; got != want {
		t.Fatalf("text: got %q want %q", got, want)
	}
	if got := len(a.Requests()); got != 3 {
		t.Fatalf("expected 3 stream attempts (2 retries); got %d", got)
	}
	sleepMu.Lock()
	sleepCount := len(sleepCalls)
	sleepMu.Unlock()
	if sleepCount != 2 {
		t.Fatalf("expected 2 backoff sleeps; got %d", sleepCount)
	}
	// Verify exponential backoff: 1ms × 2^0 = 1ms, 1ms × 2^1 = 2ms.
	if sleepCalls[0] != 1*time.Millisecond {
		t.Fatalf("sleep[0]: got %s want 1ms", sleepCalls[0])
	}
	if sleepCalls[1] != 2*time.Millisecond {
		t.Fatalf("sleep[1]: got %s want 2ms", sleepCalls[1])
	}
}

func TestStreamGenerate_RetriesErrorEventWithoutForwardingAttemptError(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			replayEvents(
				StreamEvent{Type: StreamEventStreamStart},
				StreamEvent{Type: StreamEventError, Err: ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)},
			),
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					st.Send(StreamEvent{Type: StreamEventTextStart, TextID: "t0"})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "t0", Delta: "ok"})
					fr := FinishReason{Reason: FinishReasonStop}
					st.Send(StreamEvent{
						Type:         StreamEventFinish,
						FinishReason: &fr,
						Response: &Response{
							Provider: "openai",
							Model:    "m",
							Message:  Assistant("ok"),
						},
					})
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c := NewClient()
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		RetryPolicy: &RetryPolicy{
			MaxRetries: 1,
			BaseDelay:  1 * time.Millisecond,
			MaxDelay:   1 * time.Millisecond,
			Jitter:     false,
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			_ = ctx
			_ = d
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var gotText strings.Builder
	for ev := range res.Events() {
		if ev.Type == StreamEventTextDelta {
			gotText.WriteString(ev.Delta)
		}
		if ev.Type == StreamEventError {
			t.Fatalf("retryable attempt error was forwarded before successful retry: %v", ev.Err)
		}
	}
	if gotText.String() != "ok" {
		t.Fatalf("text: got %q want ok", gotText.String())
	}
	if got := len(a.Requests()); got != 2 {
		t.Fatalf("expected retry after attempt error; got %d attempts", got)
	}
	resp, rerr := res.Response()
	if rerr != nil {
		t.Fatalf("Response error: %v", rerr)
	}
	if resp == nil || resp.Text() != "ok" {
		t.Fatalf("response=%+v, want ok", resp)
	}
}

// TestStreamGenerate_TruncationAfterPartialOutput_NoRetry confirms that once
// text has been delivered to the caller, a subsequent stream truncation is
// surfaced immediately — no retry, no second attempt.
func TestStreamGenerate_TruncationAfterPartialOutput_NoRetry(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					st.Send(StreamEvent{Type: StreamEventTextStart, TextID: "t0"})
					st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "t0", Delta: "partial"})
					// No finish event — truncated after delivering partial text.
				}()
				_ = sctx
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		RetryPolicy: &RetryPolicy{
			MaxRetries:        3,
			BaseDelay:         1 * time.Millisecond,
			MaxDelay:          10 * time.Millisecond,
			BackoffMultiplier: 2.0,
			Jitter:            false,
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			t.Fatalf("unexpected sleep call after partial output")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var sawError bool
	for ev := range res.Events() {
		if ev.Type == StreamEventError {
			sawError = true
		}
	}
	if !sawError {
		t.Fatalf("expected ERROR event after partial-output truncation")
	}
	// Only one stream attempt — no retry after partial output.
	if got := len(a.Requests()); got != 1 {
		t.Fatalf("expected exactly 1 stream attempt; got %d", got)
	}
	_, rerr := res.Response()
	if rerr == nil {
		t.Fatalf("expected Response() error")
	}
	if _, ok := errors.AsType[*StreamError](rerr); !ok {
		t.Fatalf("expected StreamError, got %T (%v)", rerr, rerr)
	}
}

func TestStreamGenerate_Cancellation_EmitsAbortError(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				sctx, cancel := context.WithCancel(ctx)
				st := NewChanStream(cancel)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					<-sctx.Done()
				}()
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	seenStart := false
	seenAbort := false
	for ev := range res.Events() {
		if ev.Type == StreamEventStreamStart {
			seenStart = true
			cancel()
		}
		if ev.Type == StreamEventError {
			if _, ok := errors.AsType[*AbortError](ev.Err); ok {
				seenAbort = true
			}
		}
	}
	if !seenStart {
		t.Fatalf("expected STREAM_START event")
	}
	if !seenAbort {
		t.Fatalf("expected ERROR event with AbortError")
	}

	_, rerr := res.Response()
	if rerr == nil {
		t.Fatalf("expected Response() error")
	}
	if _, ok := errors.AsType[*AbortError](rerr); !ok {
		t.Fatalf("expected AbortError, got %T (%v)", rerr, rerr)
	}
}

func TestStreamResult_TextStream_FiltersToTextDeltasOnly(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	fin := Response{Provider: "openai", Model: "m", Message: Assistant("Hello"), Finish: FinishReason{Reason: "stop"}}
	c, _ := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "Hel"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "lo"},
		StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"},
		finishEvent(fin),
	))

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var deltas []string
	for delta := range res.TextStream() {
		deltas = append(deltas, delta)
	}
	if strings.Join(deltas, "") != "Hello" {
		t.Fatalf("TextStream deltas: %q", strings.Join(deltas, ""))
	}
}

// TestStreamResult_TextStream_CloseUnblocksAbandonedConsumer pins LLM-01: a
// consumer that abandons the channel after its buffer fills must be released by
// the supported Close operation, and a closed stream must not keep forwarding
// text. The oracle is the channel contract itself: after Close, draining the
// channel must find only what the forwarder had already buffered (at most its
// 16-entry capacity) and then the channel must close. Before the fix the
// forwarder stayed parked on its downstream send and, once drained, delivered
// every delta still queued upstream.
func TestStreamResult_TextStream_CloseUnblocksAbandonedConsumer(t *testing.T) {
	t.Parallel()
	const deltas = 256 // well beyond the TextStream buffer (16) and event buffer (128)
	c := NewClient()
	a := &scriptedStreamAdapter{
		name: "openai",
		scripts: []func(ctx context.Context, req Request) (Stream, error){
			func(ctx context.Context, req Request) (Stream, error) {
				_ = req
				st := NewChanStream(nil)
				go func() {
					defer st.CloseSend()
					st.Send(StreamEvent{Type: StreamEventStreamStart})
					for range deltas {
						st.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "x"})
					}
					<-ctx.Done()
				}()
				return st, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = res.Close()
		}
	})

	ch := res.TextStream() // the consumer abandons it: it never reads.

	// Wait until the forwarder has filled the channel buffer and parked on its
	// downstream send, with more deltas still queued on the event stream — the
	// exact leaked state the audit describes.
	deadline := time.Now().Add(2 * time.Second)
	for (len(ch) < cap(ch) || len(res.Events()) == 0) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(ch) < cap(ch) {
		t.Fatalf("forwarder never filled its channel buffer (len=%d cap=%d)", len(ch), cap(ch))
	}
	if len(res.Events()) == 0 {
		t.Fatal("precondition: expected deltas still queued on the event stream")
	}

	// The supported close operation must release the abandoned forwarder.
	if cerr := res.Close(); cerr != nil {
		t.Fatalf("Close: %v", cerr)
	}
	closed = true

	drained := make(chan int, 1)
	go func() {
		n := 0
		for range ch {
			n++
		}
		drained <- n
	}()
	select {
	case n := <-drained:
		// The buffer's worth plus the one delta that may have been in flight
		// when Close landed, as TextStream documents.
		if n > cap(ch)+1 {
			t.Fatalf("TextStream forwarded %d deltas after Close, want at most its %d-entry buffer plus one in flight", n, cap(ch))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TextStream channel did not close after Close (forwarder leak)")
	}
}

// TestStreamResult_TextStream_ClosePriority pins the fail-fast shutdown check: a
// stream closed while the TextStream buffer still has room must forward nothing.
// The full-buffer test above only reaches the send select's close arm; this one
// covers the check that runs before the send, so deleting that check fails here.
func TestStreamResult_TextStream_ClosePriority(t *testing.T) {
	t.Parallel()
	// The send/close select picks randomly among ready cases, so a single
	// instance cannot tell the fail-fast check apart from the select arm. Run
	// many independent instances: with the check every one forwards nothing,
	// without it at least one reliably forwards a delta.
	for i := range 200 {
		// White-box setup: close the stream's shutdown signal directly so that
		// Events() stays open (the forwarder has work) while the TextStream
		// buffer is empty (a plain send would succeed). CloseSend releases the
		// constructed stream's channels when the iteration ends.
		func() {
			stream := NewChanStream(nil)
			defer stream.CloseSend()
			res := &StreamResult{stream: stream, done: make(chan struct{})}

			stream.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "x"})
			stream.Send(StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "y"})
			close(stream.closing)

			ch := res.TextStream()
			select {
			case delta, ok := <-ch:
				if ok {
					t.Fatalf("iteration %d: forwarded %q after the stream was closed, want none", i, delta)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("iteration %d: TextStream did not close after the stream was closed", i)
			}
		}()
	}
}

// TestStreamResult_TextStream_CloseUnblocksIdleForwarder pins shutdown while the
// forwarder is idle: parked waiting for the next event, it must still stop when
// the stream is closed, even if Events() never closes. CloseSend releases the
// constructed stream when the test ends.
func TestStreamResult_TextStream_CloseUnblocksIdleForwarder(t *testing.T) {
	t.Parallel()
	stream := NewChanStream(nil)
	defer stream.CloseSend()
	res := &StreamResult{stream: stream, done: make(chan struct{})}

	ch := res.TextStream() // nothing queued: the forwarder waits on Events().
	close(stream.closing)  // Close signalled, but Events() stays open.

	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("idle TextStream forwarded a delta, want none")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("idle forwarder did not stop when the stream was closed")
	}
}

func TestStreamGenerate_AdapterTimeout_FlowsToRequest(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
	fin := Response{Provider: "openai", Model: "m", Message: Assistant("ok"), Finish: FinishReason{Reason: "stop"}}
	c, a := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "ok"},
		finishEvent(fin),
	))

	prompt := "hi"
	timeout := AdapterTimeout{
		Connect:    5 * time.Second,
		Request:    60 * time.Second,
		StreamRead: 15 * time.Second,
	}
	res, err := StreamGenerate(context.Background(), GenerateOptions{
		Client:         c,
		Model:          "m",
		Provider:       "openai",
		Prompt:         &prompt,
		AdapterTimeout: &timeout,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	// Drain events.
	for range res.Events() {
	}
	_, _ = res.Response()

	reqs := a.Requests()
	if len(reqs) != 1 {
		t.Fatalf("adapter calls: got %d want 1", len(reqs))
	}
	got := reqs[0].AdapterTimeout
	if got == nil {
		t.Fatal("Request.AdapterTimeout is nil")
	}
	if got.Connect != 5*time.Second {
		t.Fatalf("Connect = %v, want 5s", got.Connect)
	}
	if got.Request != 60*time.Second {
		t.Fatalf("Request = %v, want 60s", got.Request)
	}
	if got.StreamRead != 15*time.Second {
		t.Fatalf("StreamRead = %v, want 15s", got.StreamRead)
	}
}

func TestStreamGenerate_ToolCallsWithStopFinish_DoesNotExecute(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	// Model returns tool call content parts BUT with finish_reason="stop" (not "tool_calls").
	// Per spec section 5.6, tools should NOT be executed; response should be returned as-is.
	executed := false
	call := ToolCallData{ID: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{}`), Type: "function"}
	resp := Response{
		Provider: "openai",
		Model:    "m",
		Message: Message{Role: RoleAssistant, Content: []ContentPart{
			{Kind: ContentText, Text: "Here is the weather"},
			{Kind: ContentToolCall, ToolCall: &call},
		}},
		Finish: FinishReason{Reason: FinishReasonStop, Raw: "stop"},
		Usage:  Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}

	c, _ := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "Here is the weather"},
		StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"},
		StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}},
		StreamEvent{Type: StreamEventToolCallEnd, ToolCall: &call},
		finishEvent(resp),
	))

	prompt := "weather?"
	rounds := 1
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:        c,
		Model:         "m",
		Provider:      "openai",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{{
			Definition: ToolDefinition{
				Name:        "get_weather",
				Description: "Get weather",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			Execute: func(ctx context.Context, args any) (any, error) {
				executed = true
				return "sunny", nil
			},
		}},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	// Drain all events.
	var kinds []StreamEventType
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
	}

	if executed {
		t.Error("tool was executed but finish_reason was 'stop', not 'tool_calls'")
	}

	// Should get a FINISH, not a STEP_FINISH (no tool round happened).
	foundStepFinish := false
	foundFinish := false
	for _, k := range kinds {
		if k == StreamEventStepFinish {
			foundStepFinish = true
		}
		if k == StreamEventFinish {
			foundFinish = true
		}
	}
	if foundStepFinish {
		t.Error("should not emit STEP_FINISH when finish_reason != tool_calls")
	}
	if !foundFinish {
		t.Errorf("expected FINISH event (kinds=%v)", kinds)
	}

	// Should still have tool calls in the final response.
	gotResp, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if gotResp == nil {
		t.Fatal("response is nil")
	}
	if len(gotResp.ToolCalls()) == 0 {
		t.Error("expected tool calls in response even though they weren't executed")
	}
}

func TestStreamGenerate_WebSearch_PropagatedToRequest(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
	fin := Response{Provider: "openai", Model: "m", Message: Assistant("searched"), Finish: FinishReason{Reason: "stop"}}
	c, a := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventStreamStart},
		StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
		StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "searched"},
		StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"},
		finishEvent(fin),
	))

	prompt := "search the web"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:    c,
		Model:     "m",
		Provider:  "openai",
		Prompt:    &prompt,
		WebSearch: true,
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	// Drain events.
	for range res.Events() {
	}

	gotResp, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if gotResp == nil || strings.TrimSpace(gotResp.Text()) != "searched" {
		t.Fatalf("final response: %+v", gotResp)
	}

	// Verify WebSearch was propagated to the adapter request.
	reqs := a.Requests()
	if len(reqs) != 1 {
		t.Fatalf("adapter calls: got %d want 1", len(reqs))
	}
	if !reqs[0].WebSearch {
		t.Fatal("Request.WebSearch should be true")
	}
}

func TestStreamGenerate_TotalUsage_AggregatesAcrossSteps(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	// Two-step tool loop: step 1 (tool call) + step 2 (final response).
	// Verify TotalUsage aggregates across both steps and Steps() returns both.
	call := ToolCallData{ID: "c1", Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
	step1Resp := Response{
		Provider: "openai",
		Model:    "m",
		Message: Message{Role: RoleAssistant, Content: []ContentPart{
			{Kind: ContentToolCall, ToolCall: &call},
		}},
		Finish: FinishReason{Reason: FinishReasonToolCalls},
		Usage:  Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}
	step2Resp := Response{
		Provider: "openai",
		Model:    "m",
		Message:  Assistant("done"),
		Finish:   FinishReason{Reason: FinishReasonStop},
		Usage:    Usage{InputTokens: 15, OutputTokens: 25, TotalTokens: 40},
	}
	step1Fin := finishEvent(step1Resp)
	step1Fin.Usage = &step1Resp.Usage
	step2Fin := finishEvent(step2Resp)
	step2Fin.Usage = &step2Resp.Usage

	// Step 1: tool call with usage {Input: 10, Output: 20, Total: 30}.
	// Step 2: final text with usage {Input: 15, Output: 25, Total: 40}.
	c, _ := newScriptedStreamClient(
		replayEvents(
			StreamEvent{Type: StreamEventStreamStart},
			StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}},
			StreamEvent{Type: StreamEventToolCallEnd, ToolCall: &call},
			step1Fin,
		),
		replayEvents(
			StreamEvent{Type: StreamEventStreamStart},
			StreamEvent{Type: StreamEventTextStart, TextID: "text_1"},
			StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "done"},
			StreamEvent{Type: StreamEventTextEnd, TextID: "text_1"},
			step2Fin,
		),
	)

	prompt := "hi"
	rounds := 1
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:        c,
		Model:         "m",
		Provider:      "openai",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "t1", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
				Execute: func(ctx context.Context, args any) (any, error) {
					return "ok", nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	// Drain all events.
	for range res.Events() {
	}

	// Wait for response to ensure goroutine finished.
	_, err = res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}

	// TotalUsage should aggregate: 10+15=25 input, 20+25=45 output, 30+40=70 total.
	total := res.TotalUsage()
	if total.InputTokens != 25 {
		t.Errorf("TotalUsage.InputTokens = %d, want 25", total.InputTokens)
	}
	if total.OutputTokens != 45 {
		t.Errorf("TotalUsage.OutputTokens = %d, want 45", total.OutputTokens)
	}
	if total.TotalTokens != 70 {
		t.Errorf("TotalUsage.TotalTokens = %d, want 70", total.TotalTokens)
	}

	// Steps should contain 2 entries.
	steps := res.Steps()
	if len(steps) != 2 {
		t.Fatalf("Steps() len = %d, want 2", len(steps))
	}

	// Step 1: tool call step.
	if steps[0].Usage.InputTokens != 10 {
		t.Errorf("Steps[0].Usage.InputTokens = %d, want 10", steps[0].Usage.InputTokens)
	}
	if len(steps[0].ToolCalls) != 1 {
		t.Errorf("Steps[0].ToolCalls len = %d, want 1", len(steps[0].ToolCalls))
	}

	// Step 2: final text step.
	if steps[1].Usage.InputTokens != 15 {
		t.Errorf("Steps[1].Usage.InputTokens = %d, want 15", steps[1].Usage.InputTokens)
	}
	if steps[1].Text != "done" {
		t.Errorf("Steps[1].Text = %q, want %q", steps[1].Text, "done")
	}

	// Steps() should return a copy (modifying it shouldn't affect the original).
	steps[0].Text = "modified"
	steps2 := res.Steps()
	if steps2[0].Text == "modified" {
		t.Error("Steps() should return a copy, not a reference to internal slice")
	}
}

func TestStreamGenerate_StopWhen_TerminatesToolLoopEarly(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay and FuzzStreamGenerateCoverage call this test directly with a shared t.
	// Setup: 3 scripted rounds. StopWhen fires after 2 tool rounds.
	// Round 1: tool call -> execute -> StopWhen([step1]) = false
	// Round 2: tool call -> execute -> StopWhen([step1,step2]) = true -> STOP
	// Round 3: should never be reached.
	makeToolCallStream := func(callID string) func(ctx context.Context, req Request) (Stream, error) {
		call := ToolCallData{ID: callID, Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
		resp := Response{
			Provider: "openai",
			Model:    "m",
			Message: Message{Role: RoleAssistant, Content: []ContentPart{
				{Kind: ContentToolCall, ToolCall: &call},
			}},
			Finish: FinishReason{Reason: FinishReasonToolCalls},
		}
		return replayEvents(
			StreamEvent{Type: StreamEventStreamStart},
			StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}},
			StreamEvent{Type: StreamEventToolCallEnd, ToolCall: &call},
			finishEvent(resp),
		)
	}

	// Round 3: should never be reached.
	c, a := newScriptedStreamClient(
		makeToolCallStream("c1"),
		makeToolCallStream("c2"),
		func(ctx context.Context, req Request) (Stream, error) {
			t.Fatal("StopWhen should have prevented round 3")
			return nil, errors.New("unreachable")
		},
	)

	prompt := "hi"
	rounds := 5 // plenty of budget; StopWhen should stop us at 2
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:        c,
		Model:         "m",
		Provider:      "openai",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "t1", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
				Execute: func(ctx context.Context, args any) (any, error) {
					return "ok", nil
				},
			},
		},
		StopWhen: func(steps []StepResult) bool {
			return len(steps) >= 2
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var kinds []StreamEventType
	stepFinishCount := 0
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
		if ev.Type == StreamEventStepFinish {
			stepFinishCount++
		}
	}

	// Should have exactly 2 STEP_FINISH events (one per tool round).
	if stepFinishCount != 2 {
		t.Fatalf("expected 2 STEP_FINISH events, got %d (kinds=%v)", stepFinishCount, kinds)
	}

	// Should have a FINISH event (emitted when StopWhen triggers).
	foundFinish := false
	for _, k := range kinds {
		if k == StreamEventFinish {
			foundFinish = true
		}
	}
	if !foundFinish {
		t.Fatalf("expected FINISH event after StopWhen triggered (kinds=%v)", kinds)
	}

	// Adapter should have been called exactly 2 times, not 3.
	if got := len(a.Requests()); got != 2 {
		t.Fatalf("adapter calls: got %d want 2", got)
	}

	// Response() should succeed (not error).
	gotResp, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if gotResp == nil {
		t.Fatal("response is nil")
	}
}

func TestStreamResult_NilAndUnsettledAccessors(t *testing.T) {
	t.Parallel()
	var nilResult *StreamResult
	if got := nilResult.PartialResponse(); got != nil {
		t.Fatalf("nil PartialResponse = %#v, want nil", got)
	}
	if got, err := nilResult.Response(); got != nil || err == nil {
		t.Fatalf("nil Response = %#v, %v; want nil and an error", got, err)
	}

	failure := errors.New("settled with failure")
	done := make(chan struct{})
	close(done)
	failed := &StreamResult{done: done, err: failure}
	if got := failed.PartialResponse(); got != nil {
		t.Fatalf("PartialResponse with no text = %#v, want nil", got)
	}
	if got, err := failed.Response(); got != nil || !errors.Is(err, failure) {
		t.Fatalf("Response = %#v, %v; want nil and the settled error", got, err)
	}
}

func TestStreamGenerate_FinishWithoutResponseUsesAccumulatedText(t *testing.T) {
	t.Parallel()
	finish := FinishReason{Reason: FinishReasonStop}
	c, _ := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventTextDelta, Delta: "accumu"},
		StreamEvent{Type: StreamEventTextDelta, Delta: "lated"},
		StreamEvent{Type: StreamEventFinish, FinishReason: &finish},
	))
	prompt := "hi"
	res, err := StreamGenerate(context.Background(), GenerateOptions{Client: c, Model: "m", Provider: "openai", Prompt: &prompt})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var forwardedFinish *Response
	for ev := range res.Events() {
		if ev.Type == StreamEventFinish {
			forwardedFinish = ev.Response
		}
	}
	got, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if got.Text() != "accumulated" {
		t.Fatalf("Response text = %q, want the accumulated deltas", got.Text())
	}
	if got.Finish.Reason != FinishReasonStop {
		t.Fatalf("Response finish reason = %q, want %q", got.Finish.Reason, FinishReasonStop)
	}
	if forwardedFinish == nil || forwardedFinish.Text() != "accumulated" {
		t.Fatalf("forwarded FINISH response = %#v, want the accumulated text", forwardedFinish)
	}
}

func TestStreamGenerate_ErrorEventWithoutErrorIsForwardedNotFatal(t *testing.T) {
	t.Parallel()
	resp := Response{Model: "m", Provider: "openai", Message: Assistant("done"), Finish: FinishReason{Reason: FinishReasonStop}}
	c, a := newScriptedStreamClient(replayEvents(
		StreamEvent{Type: StreamEventError},
		finishEvent(resp),
	))
	prompt := "hi"
	res, err := StreamGenerate(context.Background(), GenerateOptions{Client: c, Model: "m", Provider: "openai", Prompt: &prompt})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var kinds []StreamEventType
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
	}
	if len(kinds) != 2 || kinds[0] != StreamEventError || kinds[1] != StreamEventFinish {
		t.Fatalf("event kinds = %v, want [ERROR FINISH]", kinds)
	}
	got, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if got.Text() != "done" {
		t.Fatalf("Response text = %q, want %q", got.Text(), "done")
	}
	if n := len(a.Requests()); n != 1 {
		t.Fatalf("adapter called %d times, want 1 (a nil-error ERROR event must not trigger a retry)", n)
	}
}

func TestStreamGenerate_CanceledContextDoesNotCallAdapter(t *testing.T) {
	t.Parallel()
	c, a := newScriptedStreamClient(replayEvents(finishEvent(Response{Model: "m", Provider: "openai", Message: Assistant("unused")})))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prompt := "hi"
	res, err := StreamGenerate(ctx, GenerateOptions{Client: c, Model: "m", Provider: "openai", Prompt: &prompt})
	if err == nil {
		defer res.Close() //nolint:errcheck
		for range res.Events() {
		}
		_, err = res.Response()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if n := len(a.Requests()); n != 0 {
		t.Fatalf("adapter called %d times with a canceled context, want 0", n)
	}
}

func TestStreamGenerate_PassiveAmongActiveToolCallsExecutesNothingAndReturnsAllCalls(t *testing.T) {
	t.Parallel()
	activeCall := ToolCallData{ID: "c1", Name: "active", Arguments: json.RawMessage(`{}`), Type: "function"}
	passiveCall := ToolCallData{ID: "c2", Name: "passive", Arguments: json.RawMessage(`{}`), Type: "function"}
	resp := Response{
		Provider: "openai",
		Model:    "m",
		Message: Message{Role: RoleAssistant, Content: []ContentPart{
			{Kind: ContentToolCall, ToolCall: &activeCall},
			{Kind: ContentToolCall, ToolCall: &passiveCall},
		}},
		Finish: FinishReason{Reason: FinishReasonToolCalls},
	}
	c, a := newScriptedStreamClient(replayEvents(finishEvent(resp)))

	var executed atomic.Int32
	schema := map[string]any{"type": "object", "properties": map[string]any{}}
	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := StreamGenerate(ctx, GenerateOptions{
		Client:   c,
		Model:    "m",
		Provider: "openai",
		Prompt:   &prompt,
		Tools: []Tool{
			{Definition: ToolDefinition{Name: "active", Parameters: schema}, Execute: func(context.Context, any) (any, error) {
				executed.Add(1)
				return "unused", nil
			}},
			{Definition: ToolDefinition{Name: "passive", Parameters: schema}},
		},
	})
	if err != nil {
		t.Fatalf("StreamGenerate: %v", err)
	}
	defer res.Close() //nolint:errcheck

	var kinds []StreamEventType
	for ev := range res.Events() {
		kinds = append(kinds, ev.Type)
	}
	if len(kinds) != 1 || kinds[0] != StreamEventFinish {
		t.Fatalf("event kinds = %v, want a single FINISH", kinds)
	}
	got, err := res.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	calls := got.ToolCalls()
	if len(calls) != 2 || calls[0].ID != "c1" || calls[1].ID != "c2" {
		t.Fatalf("returned tool calls = %#v, want both calls in order", calls)
	}
	if n := executed.Load(); n != 0 {
		t.Fatalf("active tool executed %d times, want 0 when the step includes a passive call", n)
	}
	if n := len(a.Requests()); n != 1 {
		t.Fatalf("adapter called %d times, want 1", n)
	}
}
