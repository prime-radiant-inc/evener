package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type scriptedAdapter struct {
	name  string
	steps []func(req Request) (Response, error)
	i     int
	reqs  []Request
}

func (a *scriptedAdapter) Name() string { return a.name }
func (a *scriptedAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = ctx
	a.reqs = append(a.reqs, req)
	if a.i >= len(a.steps) {
		return Response{Provider: a.name, Model: req.Model, Message: Assistant("done")}, nil
	}
	fn := a.steps[a.i]
	a.i++
	resp, err := fn(req)
	resp.Provider = a.name
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, err
}
func (a *scriptedAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	_ = ctx
	_ = req
	return nil, ErrStreamUnsupported
}

type blockingAdapter struct {
	name    string
	started chan struct{}
}

func (a *blockingAdapter) Name() string { return a.name }
func (a *blockingAdapter) Complete(ctx context.Context, req Request) (Response, error) {
	_ = req
	if a.started != nil {
		select {
		case a.started <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return Response{}, ctx.Err()
}
func (a *blockingAdapter) Stream(ctx context.Context, req Request) (Stream, error) {
	_ = ctx
	_ = req
	return nil, ErrStreamUnsupported
}

func TestGenerate_SimplePrompt(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				return Response{Message: Assistant("Hello")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	res, err := Generate(context.Background(), GenerateOptions{
		Client: c,
		Model:  "m",
		Prompt: &prompt,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.TrimSpace(res.Text) != "Hello" {
		t.Fatalf("text: %q", res.Text)
	}
	if got, want := len(res.Steps), 1; got != want {
		t.Fatalf("steps: got %d want %d", got, want)
	}
}

func TestGenerate_MessagesList(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				if got, want := len(req.Messages), 2; got != want {
					return Response{}, fmt.Errorf("messages: got %d want %d (%+v)", got, want, req.Messages)
				}
				if req.Messages[0].Role != RoleUser || strings.TrimSpace(req.Messages[0].Text()) != "hi" {
					return Response{}, fmt.Errorf("msg0: %+v", req.Messages[0])
				}
				if req.Messages[1].Role != RoleAssistant || strings.TrimSpace(req.Messages[1].Text()) != "hello" {
					return Response{}, fmt.Errorf("msg1: %+v", req.Messages[1])
				}
				return Response{Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	res, err := Generate(context.Background(), GenerateOptions{
		Client:   c,
		Model:    "m",
		Messages: []Message{User("hi"), Assistant("hello")},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.TrimSpace(res.Text) != "ok" {
		t.Fatalf("text: %q", res.Text)
	}
}

func TestGenerate_RejectsPromptAndMessagesTogether(t *testing.T) {
	t.Parallel()
	c := NewClient()
	c.Register(&scriptedAdapter{name: "openai"})
	prompt := "hi"
	_, err := Generate(context.Background(), GenerateOptions{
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

func TestGenerate_ToolLoop_ExecutesToolsAndContinues(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call1", Name: "add", Arguments: json.RawMessage(`{"a":1,"b":2}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				// Expect tool result in the continuation request.
				found := false
				for _, m := range req.Messages {
					if m.Role != RoleTool {
						continue
					}
					for _, p := range m.Content {
						if p.Kind == ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == "call1" {
							found = true
						}
					}
				}
				if !found {
					return Response{}, fmt.Errorf("expected tool result message in continuation request; got %+v", req.Messages)
				}
				return Response{Message: Assistant("Done")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "compute"
	rounds := 1
	res, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{
				Definition: ToolDefinition{
					Name:       "add",
					Parameters: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "integer"}, "b": map[string]any{"type": "integer"}}, "required": []string{"a", "b"}},
				},
				Execute: func(ctx context.Context, args any) (any, error) {
					_ = ctx
					m, _ := args.(map[string]any)
					ai, _ := m["a"].(float64)
					bi, _ := m["b"].(float64)
					return int(ai) + int(bi), nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.TrimSpace(res.Text) != "Done" {
		t.Fatalf("text: %q", res.Text)
	}
	if got, want := len(res.Steps), 2; got != want {
		t.Fatalf("steps: got %d want %d", got, want)
	}
	if got, want := len(res.Steps[0].ToolCalls), 1; got != want {
		t.Fatalf("tool calls: got %d want %d", got, want)
	}
	if got, want := len(res.Steps[0].ToolResults), 1; got != want {
		t.Fatalf("tool results: got %d want %d", got, want)
	}
	if res.Steps[0].ToolResults[0].IsError {
		t.Fatalf("unexpected tool error: %+v", res.Steps[0].ToolResults[0])
	}
}

func TestGenerate_PassiveToolCall_ReturnsToolCallsWithoutLooping(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call1", Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
		},
	}
	c.Register(a)

	prompt := "do"
	res, err := Generate(context.Background(), GenerateOptions{
		Client: c,
		Model:  "m",
		Prompt: &prompt,
		Tools: []Tool{
			// Defined but no execute handler => passive tool.
			{Definition: ToolDefinition{Name: "t1", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}}},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got, want := len(a.reqs), 1; got != want {
		t.Fatalf("adapter calls: got %d want %d", got, want)
	}
	if got, want := len(res.Steps), 1; got != want {
		t.Fatalf("steps: got %d want %d", got, want)
	}
	if got, want := len(res.ToolCalls), 1; got != want {
		t.Fatalf("tool_calls: got %d want %d", got, want)
	}
	if got := len(res.ToolResults); got != 0 {
		t.Fatalf("unexpected tool_results: %+v", res.ToolResults)
	}
}

func TestGenerate_ToolArgsSchemaValidationError_SentAsErrorResult_AndDoesNotExecute(t *testing.T) {
	t.Parallel()
	c := NewClient()

	var execCalls atomic.Int32
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call1", Name: "add", Arguments: json.RawMessage(`{"a":"nope","b":2}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				// The continuation should include an is_error tool result, and the tool should not have executed.
				foundErr := false
				for _, m := range req.Messages {
					if m.Role != RoleTool {
						continue
					}
					for _, p := range m.Content {
						if p.Kind != ContentToolResult || p.ToolResult == nil {
							continue
						}
						if p.ToolResult.ToolCallID != "call1" {
							continue
						}
						if !p.ToolResult.IsError {
							return Response{}, fmt.Errorf("expected is_error=true tool result; got %+v", p.ToolResult)
						}
						if content, _ := p.ToolResult.Content.(string); content == "" {
							return Response{}, errors.New("expected the validation error to explain itself; got empty content")
						}
						foundErr = true
					}
				}
				if !foundErr {
					return Response{}, fmt.Errorf("expected tool error result message in continuation request; got %+v", req.Messages)
				}
				if got := execCalls.Load(); got != 0 {
					return Response{}, fmt.Errorf("expected tool not to execute; execCalls=%d", got)
				}
				return Response{Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "compute"
	rounds := 1
	res, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{
				Definition: ToolDefinition{
					Name:       "add",
					Parameters: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "integer"}, "b": map[string]any{"type": "integer"}}, "required": []string{"a", "b"}},
				},
				Execute: func(ctx context.Context, args any) (any, error) {
					_ = ctx
					execCalls.Add(1)
					return 0, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.TrimSpace(res.Text) != "ok" {
		t.Fatalf("text: %q", res.Text)
	}
}

func TestGenerate_MaxToolRoundsZero_DisablesAutoExecution(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call1", Name: "add", Arguments: json.RawMessage(`{"a":1,"b":2}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
		},
	}
	c.Register(a)

	prompt := "compute"
	rounds := 0
	res, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{Definition: ToolDefinition{Name: "add"}, Execute: func(ctx context.Context, args any) (any, error) { return nil, nil }},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got, want := len(res.Steps), 1; got != want {
		t.Fatalf("steps: got %d want %d", got, want)
	}
	if got, want := len(res.Steps[0].ToolCalls), 1; got != want {
		t.Fatalf("tool calls: got %d want %d", got, want)
	}
	if got, want := len(res.Steps[0].ToolResults), 0; got != want {
		t.Fatalf("tool results: got %d want %d", got, want)
	}
}

func TestGenerate_ParallelToolCalls_ExecuteConcurrently(t *testing.T) {
	// Not parallel: fails if a step takes longer than a real-time limit of under a second.
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call1 := ToolCallData{ID: "c1", Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
				call2 := ToolCallData{ID: "c2", Name: "t2", Arguments: json.RawMessage(`{}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &call1},
						{Kind: ContentToolCall, ToolCall: &call2},
					}},
					Finish: FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) { return Response{Message: Assistant("ok")}, nil },
		},
	}
	c.Register(a)

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	exec := func(name string) func(ctx context.Context, args any) (any, error) {
		return func(ctx context.Context, args any) (any, error) {
			_ = args
			select {
			case started <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return name, nil
		}
	}

	prompt := "go"
	rounds := 1
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Generate(ctx, GenerateOptions{
			Client:        c,
			Model:         "m",
			Prompt:        &prompt,
			MaxToolRounds: &rounds,
			Tools: []Tool{
				{Definition: ToolDefinition{Name: "t1"}, Execute: exec("t1"), ReadOnly: true},
				{Definition: ToolDefinition{Name: "t2"}, Execute: exec("t2"), ReadOnly: true},
			},
		})
		done <- err
	}()

	// If tool calls aren't executed concurrently, the first execution blocks and the
	// second never starts. Use a timeout on each receive so a serial implementation
	// produces a clean, attributable failure rather than a silent hang until the
	// global test timeout.
	for i := range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatalf("tool %d did not start within 1s; tools may be serialized", i+1)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Generate: %v", err)
	}
}

func TestGenerate_TimeoutPerStep_CancelsLLMCall(t *testing.T) {
	// Not parallel: fails if a step takes longer than a real-time limit of under a second.
	c := NewClient()
	started := make(chan struct{}, 1)
	c.Register(&blockingAdapter{name: "openai", started: started})

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Generate(ctx, GenerateOptions{
			Client:         c,
			Model:          "m",
			Prompt:         &prompt,
			TimeoutPerStep: 50 * time.Millisecond,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timeout waiting for adapter call")
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected error")
		}
		var te *requestTimeoutError
		if !errors.As(err, &te) {
			t.Fatalf("expected RequestTimeoutError, got %T (%v)", err, err)
		}
		if !te.Retryable() {
			t.Fatalf("expected retryable timeout error")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Generate did not time out promptly")
	}
}

func TestGenerate_TimeoutTotal_CancelsOperation(t *testing.T) {
	// Not parallel: fails if a step takes longer than a real-time limit of under a second.
	c := NewClient()
	started := make(chan struct{}, 1)
	c.Register(&blockingAdapter{name: "openai", started: started})

	prompt := "hi"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := Generate(ctx, GenerateOptions{
			Client:         c,
			Model:          "m",
			Prompt:         &prompt,
			TimeoutTotal:   50 * time.Millisecond,
			TimeoutPerStep: 0,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timeout waiting for adapter call")
	}

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected error")
		}
		var te *requestTimeoutError
		if !errors.As(err, &te) {
			t.Fatalf("expected RequestTimeoutError, got %T (%v)", err, err)
		}
		if !te.Retryable() {
			t.Fatalf("expected retryable timeout error")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Generate did not time out promptly")
	}
}

func TestGenerate_Cancellation_ReturnsAbortError(t *testing.T) {
	// Not parallel: fails if a step takes longer than a real-time limit of under a second.
	c := NewClient()
	started := make(chan struct{}, 1)
	c.Register(&blockingAdapter{name: "openai", started: started})

	prompt := "hi"
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		_, err := Generate(ctx, GenerateOptions{
			Client: c,
			Model:  "m",
			Prompt: &prompt,
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timeout waiting for adapter call")
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("expected error")
		}
		var ae *AbortError
		if !errors.As(err, &ae) {
			t.Fatalf("expected AbortError, got %T (%v)", err, err)
		}
		if ae.Retryable() {
			t.Fatalf("expected non-retryable abort error")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("Generate did not cancel promptly")
	}
}

func TestGenerate_RetriesApplyPerStep_NotWholeOperation(t *testing.T) {
	t.Parallel()
	c := NewClient()
	var toolExec atomic.Int32

	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			// Step 1: model asks for a tool call.
			func(req Request) (Response, error) {
				// No tool results yet.
				for _, m := range req.Messages {
					if m.Role == RoleTool {
						t.Fatalf("unexpected tool results in step-1 request: %+v", req.Messages)
					}
				}
				call := ToolCallData{ID: "call1", Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			// Step 2 attempt 1: transient error.
			func(req Request) (Response, error) {
				// Tool results from step 1 must be present.
				foundToolResult := false
				for _, m := range req.Messages {
					if m.Role != RoleTool {
						continue
					}
					for _, p := range m.Content {
						if p.Kind == ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == "call1" {
							foundToolResult = true
						}
					}
				}
				if !foundToolResult {
					t.Fatalf("expected tool result message in step-2 request; msgs=%+v", req.Messages)
				}
				return Response{}, ErrorFromHTTPStatus("openai", 429, "rate limited", map[string]any{"error": "rate limited"}, nil)
			},
			// Step 2 attempt 2: success.
			func(req Request) (Response, error) {
				return Response{Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "hi"
	rounds := 1
	_, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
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
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "t1", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
			Execute: func(ctx context.Context, args any) (any, error) {
				_ = ctx
				_ = args
				toolExec.Add(1)
				return "done", nil
			},
		}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if got := toolExec.Load(); got != 1 {
		t.Fatalf("tool execute count: got %d want 1", got)
	}
	if got := len(a.reqs); got != 3 {
		t.Fatalf("adapter calls: got %d want 3", got)
	}
}

func TestGenerate_ToolCallContext_AvailableInHandler(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call1", Name: "t1", Arguments: json.RawMessage(`{}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				return Response{Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	var gotCtx ToolCallContext
	var gotOK bool
	prompt := "do"
	rounds := 1
	_, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{
				Definition: ToolDefinition{Name: "t1"},
				Execute: func(ctx context.Context, args any) (any, error) {
					gotCtx, gotOK = ToolCallContextFromCtx(ctx)
					return "done", nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !gotOK {
		t.Fatalf("ToolCallContextFromCtx returned ok=false")
	}
	if gotCtx.ToolCallID != "call1" {
		t.Fatalf("ToolCallID: %q, want %q", gotCtx.ToolCallID, "call1")
	}
	if len(gotCtx.Messages) == 0 {
		t.Fatalf("Messages is empty")
	}
}

func TestGenerate_RepairToolCall_FixesInvalidArgs(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				// Model sends invalid args (a should be integer).
				call := ToolCallData{ID: "call1", Name: "add", Arguments: json.RawMessage(`{"a":"nope","b":2}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				// Should receive the repaired tool result, not an error.
				for _, m := range req.Messages {
					if m.Role != RoleTool {
						continue
					}
					for _, p := range m.Content {
						if p.Kind == ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == "call1" {
							if p.ToolResult.IsError {
								return Response{}, fmt.Errorf("expected non-error tool result after repair; got %+v", p.ToolResult)
							}
							return Response{Message: Assistant("ok")}, nil
						}
					}
				}
				return Response{}, errors.New("expected tool result for call1")
			},
		},
	}
	c.Register(a)

	var repairCalled bool
	prompt := "compute"
	rounds := 1
	_, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		RepairToolCall: func(ctx context.Context, call ToolCallData, validationError error) (json.RawMessage, error) {
			repairCalled = true
			// Fix the args.
			return json.RawMessage(`{"a":1,"b":2}`), nil
		},
		Tools: []Tool{
			{
				Definition: ToolDefinition{
					Name:       "add",
					Parameters: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "integer"}, "b": map[string]any{"type": "integer"}}, "required": []string{"a", "b"}},
				},
				Execute: func(ctx context.Context, args any) (any, error) {
					m, _ := args.(map[string]any)
					ai, _ := m["a"].(float64)
					bi, _ := m["b"].(float64)
					return int(ai) + int(bi), nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !repairCalled {
		t.Fatalf("RepairToolCall was not called")
	}
}

func TestGenerate_RepairToolCall_FailedRepair_SendsErrorToModel(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call1", Name: "add", Arguments: json.RawMessage(`{"a":"nope","b":2}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				// Should receive an error tool result since repair failed.
				for _, m := range req.Messages {
					if m.Role != RoleTool {
						continue
					}
					for _, p := range m.Content {
						if p.Kind == ContentToolResult && p.ToolResult != nil && p.ToolResult.IsError {
							return Response{Message: Assistant("ok")}, nil
						}
					}
				}
				return Response{}, errors.New("expected error tool result")
			},
		},
	}
	c.Register(a)

	prompt := "compute"
	rounds := 1
	_, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		RepairToolCall: func(ctx context.Context, call ToolCallData, validationError error) (json.RawMessage, error) {
			return nil, errors.New("cannot repair")
		},
		Tools: []Tool{
			{
				Definition: ToolDefinition{
					Name:       "add",
					Parameters: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "integer"}, "b": map[string]any{"type": "integer"}}, "required": []string{"a", "b"}},
				},
				Execute: func(ctx context.Context, args any) (any, error) {
					return 0, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
}

func TestGenerate_UnknownToolCall_SendsErrorResultToModel(t *testing.T) {
	t.Parallel()
	c := NewClient()
	var sawErrorResult atomic.Bool
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "c1", Name: "missing", Arguments: json.RawMessage(`{}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				for _, m := range req.Messages {
					if m.Role != RoleTool {
						continue
					}
					for _, p := range m.Content {
						if p.Kind == ContentToolResult && p.ToolResult != nil && p.ToolResult.IsError {
							sawErrorResult.Store(true)
						}
					}
				}
				return Response{Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "go"
	rounds := 1
	res, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &rounds,
		Tools: []Tool{
			{Definition: ToolDefinition{Name: "t1"}, Execute: func(ctx context.Context, args any) (any, error) { return "x", nil }},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.TrimSpace(res.Text) != "ok" {
		t.Fatalf("text: %q", res.Text)
	}
	if !sawErrorResult.Load() {
		t.Fatalf("expected error tool result to be sent to model for unknown tool call")
	}
}

func TestGenerate_StopWhen(t *testing.T) {
	t.Parallel()
	c := NewClient()
	callCount := 0
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: fmt.Sprintf("call_%d", callCount), Name: "my_tool",
							Arguments: json.RawMessage(`{}`), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: fmt.Sprintf("call_%d", callCount), Name: "my_tool",
							Arguments: json.RawMessage(`{}`), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: fmt.Sprintf("call_%d", callCount), Name: "my_tool",
							Arguments: json.RawMessage(`{}`), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				return Response{Message: Assistant("done")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "go"
	maxRounds := 10
	result, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &maxRounds,
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "my_tool", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
			Execute:    func(ctx context.Context, args any) (any, error) { return "ok", nil },
		}},
		StopWhen: func(steps []StepResult) bool {
			return len(steps) >= 2 // stop after 2 tool rounds
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Steps) != 2 {
		t.Fatalf("steps = %d, want 2 (StopWhen should have stopped)", len(result.Steps))
	}
}

func TestGenerate_ToolExecuteError_SentAsIsError(t *testing.T) {
	t.Parallel()
	callCount := 0
	c := NewClient()
	a := &scriptedAdapter{
		name: "mock",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: "call_1", Name: "failing_tool",
							Arguments: json.RawMessage(`{}`), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: "tool_calls"},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				// Verify tool result was sent as is_error
				for _, m := range req.Messages {
					if m.Role == RoleTool {
						for _, p := range m.Content {
							if p.Kind == ContentToolResult && p.ToolResult != nil {
								if !p.ToolResult.IsError {
									t.Error("expected is_error=true in tool result")
								}
								content, _ := p.ToolResult.Content.(string)
								if !strings.Contains(content, "something went wrong") {
									t.Errorf("error content = %q, want to contain 'something went wrong'", content)
								}
							}
						}
					}
				}
				return Response{
					Message: Assistant("recovered"),
					Finish:  FinishReason{Reason: "stop"},
				}, nil
			},
		},
	}
	c.Register(a)

	prompt := "use the tool"
	maxRounds := 2
	result, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "test",
		Prompt:        &prompt,
		MaxToolRounds: &maxRounds,
		Tools: []Tool{{
			Definition: ToolDefinition{Name: "failing_tool", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
			Execute: func(ctx context.Context, args any) (any, error) {
				return nil, errors.New("something went wrong")
			},
		}},
	})
	if err != nil {
		t.Fatalf("Generate should NOT error when tool fails: %v", err)
	}
	if result.Text != "recovered" {
		t.Fatalf("text = %q, want %q", result.Text, "recovered")
	}
	if callCount != 2 {
		t.Fatalf("callCount = %d, want 2", callCount)
	}
}

func TestGenerate_MultiStepToolLoop_ThreeRounds(t *testing.T) {
	t.Parallel()
	callCount := 0
	c := NewClient()
	a := &scriptedAdapter{
		name: "mock",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: fmt.Sprintf("call_%d", callCount), Name: "step_tool",
							Arguments: json.RawMessage(fmt.Sprintf(`{"step":%d}`, callCount)), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: "tool_calls"},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: fmt.Sprintf("call_%d", callCount), Name: "step_tool",
							Arguments: json.RawMessage(fmt.Sprintf(`{"step":%d}`, callCount)), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: "tool_calls"},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentToolCall, ToolCall: &ToolCallData{
							ID: fmt.Sprintf("call_%d", callCount), Name: "step_tool",
							Arguments: json.RawMessage(fmt.Sprintf(`{"step":%d}`, callCount)), Type: "function",
						}},
					}},
					Finish: FinishReason{Reason: "tool_calls"},
				}, nil
			},
			func(req Request) (Response, error) {
				callCount++
				return Response{
					Message: Assistant("done after 3 rounds"),
					Finish:  FinishReason{Reason: "stop"},
				}, nil
			},
		},
	}
	c.Register(a)

	prompt := "run steps"
	maxRounds := 5
	result, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "test",
		Prompt:        &prompt,
		MaxToolRounds: &maxRounds,
		Tools: []Tool{{
			Definition: ToolDefinition{
				Name:        "step_tool",
				Description: "a multi-step tool",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{"step": map[string]any{"type": "integer"}}},
			},
			Execute: func(ctx context.Context, args any) (any, error) {
				m, _ := args.(map[string]any)
				return fmt.Sprintf("completed step %v", m["step"]), nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 4 total LLM calls: 3 tool rounds + 1 final
	if len(result.Steps) != 4 {
		t.Fatalf("steps = %d, want 4", len(result.Steps))
	}
	// 3 steps should have tool results
	for i := range 3 {
		if len(result.Steps[i].ToolResults) != 1 {
			t.Fatalf("step %d tool results = %d, want 1", i, len(result.Steps[i].ToolResults))
		}
		if result.Steps[i].ToolResults[0].IsError {
			t.Fatalf("step %d tool result is_error", i)
		}
	}
	// Final step should be text only
	if result.Text != "done after 3 rounds" {
		t.Fatalf("final text = %q", result.Text)
	}
	if callCount != 4 {
		t.Fatalf("callCount = %d, want 4", callCount)
	}
}

func TestGenerate_AdapterTimeout_FlowsToRequest(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				return Response{Message: Assistant("hi")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "hello"
	timeout := AdapterTimeout{
		Connect:    5 * time.Second,
		Request:    60 * time.Second,
		StreamRead: 15 * time.Second,
	}
	_, err := Generate(context.Background(), GenerateOptions{
		Client:         c,
		Model:          "m",
		Prompt:         &prompt,
		AdapterTimeout: &timeout,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(a.reqs) != 1 {
		t.Fatalf("adapter calls: got %d want 1", len(a.reqs))
	}
	got := a.reqs[0].AdapterTimeout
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

func TestGenerate_StepResult_ToolCallsHaveParsedArguments(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{
					ID:        "call1",
					Name:      "get_weather",
					Arguments: json.RawMessage(`{"city":"Seattle"}`),
					Type:      "function",
				}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
				}, nil
			},
		},
	}
	c.Register(a)

	prompt := "what's the weather?"
	zero := 0
	res, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
		Prompt:        &prompt,
		MaxToolRounds: &zero,
		Tools: []Tool{
			{Definition: ToolDefinition{Name: "get_weather", Parameters: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(res.ToolCalls) != 1 {
		t.Fatalf("tool_calls: got %d want 1", len(res.ToolCalls))
	}
	tc := res.ToolCalls[0]
	if tc.ParsedArguments == nil {
		t.Fatal("ParsedArguments is nil on result ToolCall")
	}
	if tc.ParsedArguments["city"] != "Seattle" {
		t.Fatalf("ParsedArguments[city] = %v", tc.ParsedArguments["city"])
	}
	// Also check the step's copy.
	if len(res.Steps) != 1 {
		t.Fatalf("steps: got %d want 1", len(res.Steps))
	}
	stc := res.Steps[0].ToolCalls[0]
	if stc.ParsedArguments == nil {
		t.Fatal("step ToolCall ParsedArguments is nil")
	}
	if stc.ParsedArguments["city"] != "Seattle" {
		t.Fatalf("step ParsedArguments[city] = %v", stc.ParsedArguments["city"])
	}
}

func TestGenerate_ToolCallsWithStopFinish_DoesNotExecute(t *testing.T) {
	t.Parallel()
	// Model returns tool call content parts BUT with finish_reason="stop" (not "tool_calls").
	// Per spec section 5.6, tools should NOT be executed.
	c := NewClient()
	executed := false
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				call := ToolCallData{ID: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{}`), Type: "function"}
				return Response{
					Message: Message{Role: RoleAssistant, Content: []ContentPart{
						{Kind: ContentText, Text: "Here is the weather"},
						{Kind: ContentToolCall, ToolCall: &call},
					}},
					Finish: FinishReason{Reason: FinishReasonStop, Raw: "stop"},
					Usage:  Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
				}, nil
			},
		},
	}
	c.Register(a)

	prompt := "weather?"
	rounds := 1
	result, err := Generate(context.Background(), GenerateOptions{
		Client:        c,
		Model:         "m",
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
		t.Fatal(err)
	}
	if executed {
		t.Error("tool was executed but finish_reason was 'stop', not 'tool_calls'")
	}
	// The tool calls should still be in the result (for the caller to see).
	if len(result.ToolCalls) == 0 {
		t.Error("expected tool calls in result even though they weren't executed")
	}
}

func TestGenerate_WebSearch_PropagatedToRequest(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				if !req.WebSearch {
					return Response{}, errors.New("expected req.WebSearch=true, got false")
				}
				return Response{Message: Assistant("searched")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "search the web"
	res, err := Generate(context.Background(), GenerateOptions{
		Client:    c,
		Model:     "m",
		Prompt:    &prompt,
		WebSearch: true,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if strings.TrimSpace(res.Text) != "searched" {
		t.Fatalf("text: %q", res.Text)
	}
	// Also verify via captured request.
	if len(a.reqs) != 1 {
		t.Fatalf("adapter calls: got %d want 1", len(a.reqs))
	}
	if !a.reqs[0].WebSearch {
		t.Fatal("Request.WebSearch should be true")
	}
}

func TestGenerate_WebSearch_DefaultFalse(t *testing.T) {
	t.Parallel()
	c := NewClient()
	a := &scriptedAdapter{
		name: "openai",
		steps: []func(req Request) (Response, error){
			func(req Request) (Response, error) {
				if req.WebSearch {
					return Response{}, errors.New("expected req.WebSearch=false by default, got true")
				}
				return Response{Message: Assistant("ok")}, nil
			},
		},
	}
	c.Register(a)

	prompt := "hello"
	_, err := Generate(context.Background(), GenerateOptions{
		Client: c,
		Model:  "m",
		Prompt: &prompt,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if a.reqs[0].WebSearch {
		t.Fatal("Request.WebSearch should be false by default")
	}
}

// TestParseAndValidateArgs covers the malformed-JSON, nil-schema, and
// schema-validation-failure arms of parseAndValidateArgs.
func TestParseAndValidateArgs(t *testing.T) {
	t.Parallel()
	if _, err := parseAndValidateArgs(nil, json.RawMessage("{not json")); err == nil {
		t.Fatal("parseAndValidateArgs(bad json) error = nil, want unmarshal failure")
	}

	v, err := parseAndValidateArgs(nil, json.RawMessage(`{"a":1}`))
	if err != nil {
		t.Fatalf("parseAndValidateArgs(nil schema) error = %v", err)
	}
	if m, ok := v.(map[string]any); !ok || m["a"] != float64(1) {
		t.Fatalf("parseAndValidateArgs(nil schema) = %v", v)
	}

	schema, err := compileSchema(map[string]any{
		"type":     "object",
		"required": []any{"name"},
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
	})
	if err != nil {
		t.Fatalf("compileSchema() error = %v", err)
	}
	if _, err := parseAndValidateArgs(schema, json.RawMessage(`{}`)); err == nil {
		t.Fatal("parseAndValidateArgs(missing required) error = nil, want validation failure")
	}
}

// TestPrepareGenerationInputValidation covers prepareGeneration's request-shape
// guards using an explicit client so the DefaultClient path is skipped, and
// that a system prompt leads the prepared history.
func TestPrepareGenerationInputValidation(t *testing.T) {
	t.Parallel()
	c := NewClient()
	prompt := "hi"

	if _, err := prepareGeneration(GenerateOptions{Client: c}); err == nil {
		t.Fatal("prepareGeneration(no model) error = nil, want validation failure")
	}

	both := GenerateOptions{Client: c, Model: "m", Prompt: &prompt, Messages: []Message{User("x")}}
	if _, err := prepareGeneration(both); err == nil {
		t.Fatal("prepareGeneration(prompt+messages) error = nil, want mutual-exclusion failure")
	}

	if _, err := prepareGeneration(GenerateOptions{Client: c, Model: "m"}); err == nil {
		t.Fatal("prepareGeneration(no prompt/messages) error = nil, want required failure")
	}

	badTool := GenerateOptions{Client: c, Model: "m", Prompt: &prompt, Tools: []Tool{{Definition: ToolDefinition{Name: ""}}}}
	if _, err := prepareGeneration(badTool); err == nil {
		t.Fatal("prepareGeneration(bad tool) error = nil, want tool-preparation failure")
	}

	// A caller that names no client gets a bare one; the request still has
	// to validate.
	if _, err := prepareGeneration(GenerateOptions{Model: "m", Prompt: &prompt}); err != nil {
		t.Fatalf("prepareGeneration(no client) error = %v, want success", err)
	}
	if _, err := prepareGeneration(GenerateOptions{Prompt: &prompt}); err == nil {
		t.Fatal("prepareGeneration(no client, no model) error = nil, want validation failure")
	}

	negative := -1
	if gs, err := prepareGeneration(GenerateOptions{Client: c, Model: "m", Prompt: &prompt, MaxToolRounds: &negative}); err != nil || gs.maxToolRounds != 0 {
		t.Fatalf("prepareGeneration(MaxToolRounds=-1) = rounds %d, err %v, want 0 rounds", gs.maxToolRounds, err)
	}

	sys := "be terse"
	state, err := prepareGeneration(GenerateOptions{Client: c, Model: "m", System: &sys, Prompt: &prompt})
	if err != nil {
		t.Fatalf("prepareGeneration(system+prompt) error = %v, want success", err)
	}
	if len(state.history) != 2 || state.history[0].Role != RoleSystem || state.history[0].Text() != sys ||
		state.history[1].Role != RoleUser || state.history[1].Text() != prompt {
		t.Fatalf("prepared history = %+v, want the system prompt then the user prompt", state.history)
	}
}

// A tool call whose arguments fail the schema runs only if a repair produces
// arguments that pass it. A repair that fails, or that returns arguments the
// schema still rejects, leaves the call unexecuted with an error result.
func TestExecuteSingleToolCallRepairOutcomes(t *testing.T) {
	t.Parallel()
	if _, ok := ToolCallContextFromCtx(context.Background()); ok {
		t.Fatal("a bare context carries a tool call context")
	}
	// Empty arguments are valid for this schema, so a failed repair that is
	// mistaken for "repaired to nothing" would let the call through.
	schema, err := compileSchema(map[string]any{
		"type":       "object",
		"properties": map[string]any{"n": map[string]any{"type": "integer"}},
	})
	if err != nil {
		t.Fatalf("compileSchema: %v", err)
	}
	cases := []struct {
		name         string
		repair       func(context.Context, ToolCallData, error) (json.RawMessage, error)
		wantExecuted bool
	}{
		{"no repair function", nil, false},
		{"repair fails", func(context.Context, ToolCallData, error) (json.RawMessage, error) {
			return nil, errors.New("cannot repair")
		}, false},
		{"repair still invalid", func(context.Context, ToolCallData, error) (json.RawMessage, error) {
			return json.RawMessage(`{"n":"still wrong"}`), nil
		}, false},
		{"repair valid", func(context.Context, ToolCallData, error) (json.RawMessage, error) {
			return json.RawMessage(`{"n":1}`), nil
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			executed := false
			tools := map[string]Tool{"t": {schema: schema, Execute: func(context.Context, any) (any, error) {
				executed = true
				return "ran", nil
			}}}
			results := make([]ToolResultData, 1)
			call := ToolCallData{ID: "c", Name: "t", Arguments: json.RawMessage(`{"n":"wrong"}`)}
			executeSingleToolCall(context.Background(), tools, call, nil, tc.repair, results, 0)
			if executed != tc.wantExecuted {
				t.Fatalf("tool executed = %v, want %v", executed, tc.wantExecuted)
			}
			if results[0].IsError == tc.wantExecuted {
				t.Fatalf("IsError = %v, want %v", results[0].IsError, !tc.wantExecuted)
			}
		})
	}
}
