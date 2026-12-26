package anthropic

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// collectStream serves body as an SSE response and drains the stream the
// protocol decodes from it, returning the text and the terminal error.
func collectStream(t *testing.T, body string) (text string, streamErr error) {
	t.Helper()
	srv, _ := protoServer(t, func(*http.Request) (int, string) { return 200, body })
	stream, err := (&Protocol{Client: srv.Client()}).Stream(context.Background(), protoReq(""), protoLive(srv))
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for ev := range stream.Events() {
		switch ev.Type {
		case llm.StreamEventTextDelta:
			text += ev.Delta
		case llm.StreamEventError:
			streamErr = ev.Err
		}
	}
	return text, streamErr
}

// Anthropic reports an overloaded upstream as an in-band error event on an
// HTTP 200 stream. It must surface as a typed provider error carrying the
// documented 529 status, not as the generic incomplete-stream error.
func TestInbandError_Overloaded_TypedError(t *testing.T) {
	t.Parallel()
	body := "event: error\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"
	_, streamErr := collectStream(t, body)
	if streamErr == nil {
		t.Fatal("expected a terminal stream error, got none")
	}
	if _, ok := errors.AsType[*llm.StreamError](streamErr); ok {
		t.Fatalf("in-band error degraded to generic incomplete-stream error: %v", streamErr)
	}
	var le llm.Error
	if !errors.As(streamErr, &le) {
		t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
	}
	if le.StatusCode() != 529 {
		t.Fatalf("StatusCode = %d, want 529 (overloaded_error): %v", le.StatusCode(), streamErr)
	}
	if le.ErrorCode() != "overloaded_error" {
		t.Fatalf("ErrorCode = %q, want overloaded_error: %v", le.ErrorCode(), streamErr)
	}
	if !le.Retryable() {
		t.Fatalf("overloaded_error must stay retryable: %v", streamErr)
	}
	if !strings.Contains(streamErr.Error(), "Overloaded") {
		t.Fatalf("provider message lost: %v", streamErr)
	}
}

// A rate_limit_error event maps to the 429 class so retry logic sees a rate
// limit rather than an opaque stream failure.
func TestInbandError_RateLimit_TypedRateLimit(t *testing.T) {
	t.Parallel()
	body := "event: error\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Number of requests has exceeded your rate limit\"}}\n\n"
	_, streamErr := collectStream(t, body)
	if streamErr == nil {
		t.Fatal("expected a terminal stream error, got none")
	}
	var le llm.Error
	if !errors.As(streamErr, &le) {
		t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
	}
	if le.StatusCode() != 429 || llm.Kind(streamErr) != llm.KindRateLimit {
		t.Fatalf("got status=%d kind=%v, want 429/KindRateLimit: %v", le.StatusCode(), llm.Kind(streamErr), streamErr)
	}
	if !strings.Contains(streamErr.Error(), "exceeded your rate limit") {
		t.Fatalf("provider message lost: %v", streamErr)
	}
}

// An authentication_error event maps to the permanent 401 class: retrying a
// rejected credential just burns the retry budget.
func TestInbandError_Authentication_TypedAuth(t *testing.T) {
	t.Parallel()
	body := "event: error\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"invalid x-api-key\"}}\n\n"
	_, streamErr := collectStream(t, body)
	if streamErr == nil {
		t.Fatal("expected a terminal stream error, got none")
	}
	var le llm.Error
	if !errors.As(streamErr, &le) {
		t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
	}
	if le.StatusCode() != 401 || llm.Kind(streamErr) != llm.KindAuthentication {
		t.Fatalf("got status=%d kind=%v, want 401/KindAuthentication: %v", le.StatusCode(), llm.Kind(streamErr), streamErr)
	}
	if le.Retryable() {
		t.Fatalf("authentication_error must not be retryable: %v", streamErr)
	}
}

// An error event arriving after real content must still terminate with the
// typed error; the already-delivered deltas stay delivered.
func TestInbandError_AfterContent(t *testing.T) {
	t.Parallel()
	body := "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":1}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial \"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\n\n" +
		"event: error\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"Internal server error\"}}\n\n"
	text, streamErr := collectStream(t, body)
	if text != "partial answer" {
		t.Fatalf("delivered text = %q, want %q", text, "partial answer")
	}
	if streamErr == nil {
		t.Fatal("expected a terminal stream error, got none")
	}
	var le llm.Error
	if !errors.As(streamErr, &le) {
		t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
	}
	if le.StatusCode() != 500 || llm.Kind(streamErr) != llm.KindServer {
		t.Fatalf("got status=%d kind=%v, want 500/KindServer: %v", le.StatusCode(), llm.Kind(streamErr), streamErr)
	}
}

// An error type outside the documented set still yields a typed error rather
// than the generic stream error: the unknown class is retryable and the
// provider's own error type rides along as the error code.
func TestInbandError_UnknownType_TypedUnknown(t *testing.T) {
	t.Parallel()
	body := "event: error\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"tenant_quarantined_error\",\"message\":\"tenant quarantined\"}}\n\n"
	_, streamErr := collectStream(t, body)
	if streamErr == nil {
		t.Fatal("expected a terminal stream error, got none")
	}
	if _, ok := errors.AsType[*llm.StreamError](streamErr); ok {
		t.Fatalf("in-band error degraded to generic incomplete-stream error: %v", streamErr)
	}
	var le llm.Error
	if !errors.As(streamErr, &le) {
		t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
	}
	if le.ErrorCode() != "tenant_quarantined_error" {
		t.Fatalf("ErrorCode = %q, want tenant_quarantined_error: %v", le.ErrorCode(), streamErr)
	}
	if !le.Retryable() {
		t.Fatalf("unknown error class must default to retryable: %v", streamErr)
	}
}

// Unparseable line noise keeps today's behavior: forwarded raw, and a stream
// that then ends without message_stop still reports the generic error.
func TestInbandError_LineNoiseStillSkipped(t *testing.T) {
	t.Parallel()
	body := "event: content_block_delta\n" +
		"data: this is not json\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n"
	text, streamErr := collectStream(t, body)
	if text != "x" {
		t.Fatalf("delivered text = %q, want %q", text, "x")
	}
	if _, ok := errors.AsType[*llm.StreamError](streamErr); !ok {
		t.Fatalf("expected generic incomplete-stream error for noise+EOF, got: %v", streamErr)
	}
}

// TestInbandError_StreamEvent covers the in-band SSE error event delivered on
// an HTTP 200 stream.
func TestInbandError_StreamEvent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		body  string
		check func(*testing.T, string, error)
	}{
		{
			name: "overloaded maps to typed retryable 529",
			body: "event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n",
			check: func(t *testing.T, _ string, streamErr error) {
				if _, ok := errors.AsType[*llm.StreamError](streamErr); ok {
					t.Fatalf("in-band error degraded to generic incomplete-stream error: %v", streamErr)
				}
				var le llm.Error
				if !errors.As(streamErr, &le) {
					t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
				}
				if le.StatusCode() != 529 {
					t.Fatalf("StatusCode = %d, want 529 (overloaded_error): %v", le.StatusCode(), streamErr)
				}
				if le.ErrorCode() != "overloaded_error" {
					t.Fatalf("ErrorCode = %q, want overloaded_error: %v", le.ErrorCode(), streamErr)
				}
				if !le.Retryable() {
					t.Fatalf("overloaded_error must stay retryable: %v", streamErr)
				}
				if !strings.Contains(streamErr.Error(), "Overloaded") {
					t.Fatalf("provider message lost: %v", streamErr)
				}
			},
		},
		{
			name: "rate limit maps to typed rate limit 429",
			body: "event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Number of requests has exceeded your rate limit\"}}\n\n",
			check: func(t *testing.T, _ string, streamErr error) {
				var le llm.Error
				if !errors.As(streamErr, &le) {
					t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
				}
				if le.StatusCode() != 429 || llm.Kind(streamErr) != llm.KindRateLimit {
					t.Fatalf("got status=%d kind=%v, want 429/KindRateLimit: %v", le.StatusCode(), llm.Kind(streamErr), streamErr)
				}
				if !strings.Contains(streamErr.Error(), "exceeded your rate limit") {
					t.Fatalf("provider message lost: %v", streamErr)
				}
			},
		},
		{
			name: "authentication maps to permanent 401",
			body: "event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"invalid x-api-key\"}}\n\n",
			check: func(t *testing.T, _ string, streamErr error) {
				var le llm.Error
				if !errors.As(streamErr, &le) {
					t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
				}
				if le.StatusCode() != 401 || llm.Kind(streamErr) != llm.KindAuthentication {
					t.Fatalf("got status=%d kind=%v, want 401/KindAuthentication: %v", le.StatusCode(), llm.Kind(streamErr), streamErr)
				}
				if le.Retryable() {
					t.Fatalf("authentication_error must not be retryable: %v", streamErr)
				}
			},
		},
		{
			name: "error after content keeps delivered deltas",
			body: "event: message_start\n" +
				"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":1}}}\n\n" +
				"event: content_block_start\n" +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"event: content_block_delta\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial \"}}\n\n" +
				"event: content_block_delta\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"answer\"}}\n\n" +
				"event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"Internal server error\"}}\n\n",
			check: func(t *testing.T, text string, streamErr error) {
				if text != "partial answer" {
					t.Fatalf("delivered text = %q, want %q", text, "partial answer")
				}
				var le llm.Error
				if !errors.As(streamErr, &le) {
					t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
				}
				if le.StatusCode() != 500 || llm.Kind(streamErr) != llm.KindServer {
					t.Fatalf("got status=%d kind=%v, want 500/KindServer: %v", le.StatusCode(), llm.Kind(streamErr), streamErr)
				}
			},
		},
		{
			name: "unknown type stays typed retryable",
			body: "event: error\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"tenant_quarantined_error\",\"message\":\"tenant quarantined\"}}\n\n",
			check: func(t *testing.T, _ string, streamErr error) {
				if _, ok := errors.AsType[*llm.StreamError](streamErr); ok {
					t.Fatalf("in-band error degraded to generic incomplete-stream error: %v", streamErr)
				}
				var le llm.Error
				if !errors.As(streamErr, &le) {
					t.Fatalf("terminal error is not a typed llm.Error: %T %v", streamErr, streamErr)
				}
				if le.ErrorCode() != "tenant_quarantined_error" {
					t.Fatalf("ErrorCode = %q, want tenant_quarantined_error: %v", le.ErrorCode(), streamErr)
				}
				if !le.Retryable() {
					t.Fatalf("unknown error class must default to retryable: %v", streamErr)
				}
			},
		},
		{
			name: "line noise still skipped",
			body: "event: content_block_delta\n" +
				"data: this is not json\n\n" +
				"event: content_block_delta\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n",
			check: func(t *testing.T, text string, streamErr error) {
				if text != "x" {
					t.Fatalf("delivered text = %q, want %q", text, "x")
				}
				if _, ok := errors.AsType[*llm.StreamError](streamErr); !ok {
					t.Fatalf("expected generic incomplete-stream error for noise+EOF, got: %v", streamErr)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			text, _, streamErr := streamResult(t, tt.body)
			if streamErr == nil {
				t.Fatal("expected a terminal stream error, got none")
			}
			tt.check(t, text, streamErr)
		})
	}
}
