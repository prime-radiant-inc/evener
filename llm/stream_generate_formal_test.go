package llm

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

// A forwarded content payload commits this high-level stream to the attempt:
// another attempt would append to content that the caller has already observed.
func TestStreamGenerate_RetryAfterPublishedContent(t *testing.T) {
	t.Parallel()
	tool := &ToolCallData{ID: "call_7", Name: "lookup", Type: "function", Arguments: []byte(`{"q":1}`)}
	cases := []struct {
		name      string
		prefix    []StreamEvent
		content   StreamEvent
		errorEnd  error // non-nil ends the first attempt in an explicit ERROR event instead of truncation
		noStart   bool
		retryText string // default "settled"
		// commits is the retry-commitment rule: any nonempty normalized payload
		// published to the caller commits the attempt, and a retry would
		// duplicate it. Empty and control-only frames stay retryable.
		commits bool
	}{
		{name: "text", prefix: []StreamEvent{{Type: StreamEventTextStart, TextID: "txt_7"}}, content: StreamEvent{Type: StreamEventTextDelta, TextID: "txt_7", Delta: "text-7"}, commits: true},
		{name: "empty text delta", content: StreamEvent{Type: StreamEventTextDelta, TextID: "txt_7"}},
		{name: "reasoning", prefix: []StreamEvent{{Type: StreamEventReasoningStart}}, content: StreamEvent{Type: StreamEventReasoningDelta, ReasoningDelta: "reason-7"}, commits: true},
		{name: "tool arguments in delta", prefix: []StreamEvent{{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: tool.ID, Name: tool.Name, Type: tool.Type}}}, content: StreamEvent{Type: StreamEventToolCallDelta, ToolCall: tool}, commits: true},
		{name: "complete tool arguments in start", content: StreamEvent{Type: StreamEventToolCallStart, ToolCall: tool}, commits: true},
		{name: "complete tool arguments in end", content: StreamEvent{Type: StreamEventToolCallEnd, ToolCall: tool}, commits: true},
		{name: "object delta", content: StreamEvent{Type: StreamEventObjectDelta, ObjectDelta: map[string]any{"item": 7}}, commits: true},
		{name: "control only retries", prefix: []StreamEvent{{Type: StreamEventTextStart, TextID: "txt_7"}}, content: StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: "call_7", Name: "lookup"}}},
		{
			name: "content-bearing provider event blocks retry", noStart: true, commits: true,
			content: StreamEvent{Type: StreamEventProviderEvent, Raw: map[string]any{"type": "response.refusal.delta", "delta": "I cannot help with that."}, ContentBearing: true},
		},
		{
			name: "control-only provider event still retries", retryText: "ok",
			content: StreamEvent{Type: StreamEventProviderEvent, Raw: map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}}},
		},
		{
			name: "partial data with explicit error blocks retry", commits: true,
			prefix:   []StreamEvent{{Type: StreamEventTextStart, TextID: "text_1"}},
			content:  StreamEvent{Type: StreamEventTextDelta, TextID: "text_1", Delta: "hi"},
			errorEnd: NewStreamError("openai", "boom", nil),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var first []StreamEvent
			if !tc.noStart {
				first = append(first, StreamEvent{Type: StreamEventStreamStart})
			}
			first = append(first, tc.prefix...)
			first = append(first, tc.content) // No FINISH: a retryable truncation unless errorEnd ends it.
			if tc.errorEnd != nil {
				first = append(first, StreamEvent{Type: StreamEventError, Err: tc.errorEnd})
			}
			retryText := tc.retryText
			if retryText == "" {
				retryText = "settled"
			}
			a := &scriptedStreamAdapter{name: "openai", scripts: []func(context.Context, Request) (Stream, error){
				replayEvents(first...),
				replayEvents(finishEvent(Response{Model: "m", Message: Assistant(retryText)})),
			}}
			client := NewClient()
			client.Register(a)
			prompt := "prompt"
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			sleeps := 0
			result, err := StreamGenerate(ctx, GenerateOptions{
				Client: client, Model: "m", Provider: "openai", Prompt: &prompt,
				RetryPolicy: &RetryPolicy{MaxRetries: 1, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
				Sleep:       func(context.Context, time.Duration) error { sleeps++; return nil },
			})
			if err != nil {
				t.Fatalf("StreamGenerate: %v", err)
			}
			defer result.Close() //nolint:errcheck
			var published []StreamEvent
			var terminalErrors []error
			var finishes int
			for ev := range result.Events() {
				if ev.Type == tc.content.Type {
					published = append(published, ev)
				}
				if ev.Type == StreamEventError {
					terminalErrors = append(terminalErrors, ev.Err)
				}
				if ev.Type == StreamEventFinish {
					finishes++
				}
			}
			response, responseErr := result.Response()
			if len(published) != 1 {
				t.Fatalf("published %s events = %d, want one", tc.content.Type, len(published))
			}
			got := published[0]
			if got.TextID != tc.content.TextID || got.Delta != tc.content.Delta || got.ReasoningDelta != tc.content.ReasoningDelta ||
				!reflect.DeepEqual(got.ToolCall, tc.content.ToolCall) || !reflect.DeepEqual(got.ObjectDelta, tc.content.ObjectDelta) ||
				!reflect.DeepEqual(got.Raw, tc.content.Raw) || got.ContentBearing != tc.content.ContentBearing {
				t.Fatalf("published payload = %+v, want %+v", got, tc.content)
			}
			if !tc.commits {
				if count := len(a.Requests()); count != 2 {
					t.Errorf("provider requests = %d, want a retry for non-committing content", count)
				}
				if responseErr != nil || response == nil || response.Text() != retryText {
					t.Errorf("Response() = (%+v, %v), want the successful retry %q", response, responseErr, retryText)
				}
				if len(terminalErrors) != 0 || finishes != 1 {
					t.Errorf("terminal events: errors=%v, finishes=%d, want none and one FINISH", terminalErrors, finishes)
				}
				if sleeps != 1 {
					t.Errorf("sleeps = %d, want one retry backoff", sleeps)
				}
				return
			}
			if count := len(a.Requests()); count != 1 {
				t.Errorf("provider requests = %d, want one after published content", count)
			}
			if sleeps != 0 {
				t.Errorf("sleeps = %d, want none after published content", sleeps)
			}
			var streamErr *StreamError
			if !errors.As(responseErr, &streamErr) || response != nil {
				t.Errorf("Response() = (%+v, %T), want nil and StreamError", response, responseErr)
			}
			if len(terminalErrors) != 1 || !errors.Is(terminalErrors[0], responseErr) || !errors.As(terminalErrors[0], &streamErr) || finishes != 0 {
				t.Errorf("terminal events: errors=%v, finishes=%d, want one Response() StreamError and no FINISH", terminalErrors, finishes)
			}
		})
	}
}

// A failed later model call cannot undo a completed tool round or turn its
// unsuccessful response into a successful final response.
func TestStreamGenerate_PreservesCompletedStepsOnFailure(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"permanent open", "truncated stream", "cancelled second open"} {
		t.Run(failure, func(t *testing.T) {
			call := ToolCallData{ID: "call_17", Name: "lookup", Type: "function", Arguments: []byte(`{"key":17}`)}
			usage := Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}
			first := Response{
				Provider: "openai", Model: "m",
				Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
				Finish:  FinishReason{Reason: FinishReasonToolCalls}, Usage: usage,
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			enteredSecondOpen := make(chan struct{})
			permanent := ErrorFromHTTPStatus("openai", 401, "refused", nil, nil)
			second := func(ctx context.Context, req Request) (Stream, error) {
				switch failure {
				case "permanent open":
					return nil, permanent
				case "truncated stream":
					return replayEvents(StreamEvent{Type: StreamEventStreamStart})(ctx, req)
				default:
					close(enteredSecondOpen)
					<-ctx.Done()
					return nil, ctx.Err()
				}
			}
			a := &scriptedStreamAdapter{name: "openai", scripts: []func(context.Context, Request) (Stream, error){
				replayEvents(
					StreamEvent{Type: StreamEventStreamStart},
					StreamEvent{Type: StreamEventToolCallStart, ToolCall: &ToolCallData{ID: call.ID, Name: call.Name, Type: call.Type}},
					StreamEvent{Type: StreamEventToolCallEnd, ToolCall: &call},
					StreamEvent{Type: StreamEventFinish, FinishReason: &first.Finish, Response: &first, Usage: &usage},
				),
				second,
			}}
			client := NewClient()
			client.Register(a)
			prompt := "prompt"
			rounds := 1
			executions := 0
			result, err := StreamGenerate(ctx, GenerateOptions{
				Client: client, Model: "m", Provider: "openai", Prompt: &prompt,
				MaxToolRounds: &rounds, RetryPolicy: &RetryPolicy{MaxRetries: 0},
				Tools: []Tool{{
					Definition: ToolDefinition{Name: "lookup", Parameters: map[string]any{"type": "object", "properties": map[string]any{"key": map[string]any{"type": "integer"}}}},
					Execute: func(_ context.Context, args any) (any, error) {
						executions++
						return "resolved-17", nil
					},
				}},
			})
			if err != nil {
				t.Fatalf("StreamGenerate: %v", err)
			}
			defer result.Close() //nolint:errcheck

			var stepFinishes, finishes int
			var terminalErrors []error
			for ev := range result.Events() {
				switch ev.Type {
				case StreamEventStepFinish:
					stepFinishes++
					if failure == "cancelled second open" {
						<-enteredSecondOpen
						cancel()
					}
				case StreamEventFinish:
					finishes++
				case StreamEventError:
					terminalErrors = append(terminalErrors, ev.Err)
				}
			}
			response, responseErr := result.Response()
			if response != nil || responseErr == nil {
				t.Errorf("Response() = (%+v, %v), want nil and terminal error", response, responseErr)
			}
			if stepFinishes != 1 || finishes != 0 || len(terminalErrors) != 1 {
				t.Errorf("STEP_FINISH=%d, FINISH=%d, ERROR=%d, want 1, 0, 1", stepFinishes, finishes, len(terminalErrors))
			}
			if len(terminalErrors) == 1 && !errors.Is(terminalErrors[0], responseErr) {
				t.Errorf("ERROR event = %v, Response error = %v", terminalErrors[0], responseErr)
			}
			switch failure {
			case "permanent open":
				var providerErr Error
				if !errors.As(responseErr, &providerErr) || providerErr.StatusCode() != 401 || providerErr.Retryable() {
					t.Errorf("Response error = %v, want permanent 401", responseErr)
				}
			case "truncated stream":
				if _, ok := errors.AsType[*StreamError](responseErr); !ok {
					t.Errorf("Response error = %v, want StreamError", responseErr)
				}
			default:
				if !errors.Is(responseErr, context.Canceled) {
					t.Errorf("Response error = %v, want cancellation", responseErr)
				}
			}
			if executions != 1 {
				t.Errorf("tool executions = %d, want 1", executions)
			}
			reqs := a.Requests()
			if len(reqs) != 2 {
				t.Fatalf("provider requests = %d, want 2", len(reqs))
			}
			for i, req := range reqs {
				if len(req.Tools) != 1 || req.Tools[0].Name != "lookup" {
					t.Errorf("request %d tools = %+v, want lookup", i, req.Tools)
				}
			}
			var forwarded bool
			for _, msg := range reqs[1].Messages {
				for _, part := range msg.Content {
					if part.Kind == ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "call_17" && part.ToolResult.Content == "resolved-17" {
						forwarded = true
					}
				}
			}
			if !forwarded {
				t.Error("second request lost completed lookup result")
			}
			steps := result.Steps()
			if len(steps) != 1 {
				t.Errorf("Steps() = %+v, want one completed tool step", steps)
			} else {
				if len(steps[0].ToolCalls) != 1 || steps[0].ToolCalls[0].ID != "call_17" {
					t.Errorf("completed step calls = %+v, want call_17", steps[0].ToolCalls)
				}
				if len(steps[0].ToolResults) != 1 || steps[0].ToolResults[0].ToolCallID != "call_17" || steps[0].ToolResults[0].Name != "lookup" || steps[0].ToolResults[0].Content != "resolved-17" || steps[0].ToolResults[0].IsError {
					t.Errorf("completed step results = %+v, want successful lookup call_17", steps[0].ToolResults)
				}
				if steps[0].Usage.InputTokens != 10 || steps[0].Usage.OutputTokens != 20 || steps[0].Usage.TotalTokens != 30 {
					t.Errorf("completed step usage = %+v, want 10/20/30", steps[0].Usage)
				}
			}
			got := result.TotalUsage()
			if got.InputTokens != 10 || got.OutputTokens != 20 || got.TotalTokens != 30 {
				t.Errorf("TotalUsage() = %+v, want 10/20/30", got)
			}
		})
	}
}

func TestStreamGenerate_CompletedAccountingAtToolRoundLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		maxRounds  int
		requests   int
		executions int
		wantUsage  Usage
	}{
		{"zero rounds", 0, 1, 0, Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}},
		{"exhausted after one round", 1, 2, 1, Usage{InputTokens: 20, OutputTokens: 40, TotalTokens: 60}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			makeResponse := func(id string) []StreamEvent {
				call := ToolCallData{ID: id, Name: "lookup", Type: "function", Arguments: []byte(`{}`)}
				resp := Response{
					Provider: "openai", Model: "m",
					Message: Message{Role: RoleAssistant, Content: []ContentPart{{Kind: ContentToolCall, ToolCall: &call}}},
					Finish:  FinishReason{Reason: FinishReasonToolCalls},
					Usage:   Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
				}
				return []StreamEvent{{Type: StreamEventFinish, Response: &resp, FinishReason: &resp.Finish}}
			}
			a := &scriptedStreamAdapter{name: "openai", scripts: []func(context.Context, Request) (Stream, error){
				replayEvents(makeResponse("call_1")...),
				replayEvents(makeResponse("call_2")...),
			}}
			client := NewClient()
			client.Register(a)
			prompt := "prompt"
			executions := 0
			result, err := StreamGenerate(context.Background(), GenerateOptions{
				Client: client, Model: "m", Provider: "openai", Prompt: &prompt,
				MaxToolRounds: &tc.maxRounds,
				Tools: []Tool{{Definition: ToolDefinition{Name: "lookup", Parameters: map[string]any{"type": "object"}},
					Execute: func(context.Context, any) (any, error) { executions++; return "ok", nil }}},
			})
			if err != nil {
				t.Fatalf("StreamGenerate: %v", err)
			}
			defer result.Close() //nolint:errcheck
			for range result.Events() {
			}
			response, responseErr := result.Response()
			if responseErr != nil || response == nil || response.Finish.Reason != FinishReasonToolCalls {
				t.Errorf("Response() = (%+v, %v), want bounded tool-call completion", response, responseErr)
			}
			if got := len(a.Requests()); got != tc.requests || executions != tc.executions {
				t.Errorf("requests=%d, tool executions=%d, want %d, %d", got, executions, tc.requests, tc.executions)
			}
			steps := result.Steps()
			if len(steps) != tc.requests {
				t.Fatalf("Steps() = %+v, want %d", steps, tc.requests)
			}
			for i, step := range steps {
				if len(step.ToolCalls) != 1 || step.ToolCalls[0].ID != []string{"call_1", "call_2"}[i] {
					t.Errorf("step %d calls = %+v", i, step.ToolCalls)
				}
				wantResults := 0
				if i == 0 && tc.executions == 1 {
					wantResults = 1
				}
				if len(step.ToolResults) != wantResults {
					t.Errorf("step %d results = %+v, want %d", i, step.ToolResults, wantResults)
				}
			}
			got := result.TotalUsage()
			if got.InputTokens != tc.wantUsage.InputTokens || got.OutputTokens != tc.wantUsage.OutputTokens || got.TotalTokens != tc.wantUsage.TotalTokens {
				t.Errorf("TotalUsage() = %+v, want %+v", got, tc.wantUsage)
			}
		})
	}
}
