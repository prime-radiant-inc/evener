package anthropic

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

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

func TestInbandErrorStatusAllTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		errType string
		want    int
	}{
		{"invalid_request_error", 400},
		{"authentication_error", 401},
		{"permission_error", 403},
		{"not_found_error", 404},
		{"request_too_large", 413},
		{"unknown_error", 0},
	}
	for _, tt := range tests {
		got := inbandErrorStatus(tt.errType)
		if got != tt.want {
			t.Errorf("inbandErrorStatus(%q) = %d, want %d", tt.errType, got, tt.want)
		}
	}
}

// TestInbandStreamErrorPayloadFallbacks covers inbandStreamError payloads
// that omit the message or the error object.
func TestInbandStreamErrorPayloadFallbacks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "empty message",
			payload: map[string]any{
				"error": map[string]any{
					"type": "invalid_request_error",
				},
			},
		},
		{
			name:    "missing error object",
			payload: map[string]any{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := inbandStreamError(tt.payload); err == nil {
				t.Fatalf("inbandStreamError(%v) should return an error", tt.payload)
			}
		})
	}
}
