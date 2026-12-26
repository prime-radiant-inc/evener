package llm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"primeradiant.com/evener/llm"
)

func usageLimitRawBody() map[string]any {
	return map[string]any{
		"error": map[string]any{
			"code":    "usage_limit_reached",
			"message": "The usage limit has been reached",
		},
	}
}

// TestKindAndDeclaredKindNonStatus pins the constructors that do not go
// through ErrorFromHTTPStatus, the safe defaults, and the one deliberate
// difference from Kind: DeclaredKind does not unwrap. DeclaredKind stops at
// the value in hand so it can be called on an error of unverified provenance
// without running caller-supplied Unwrap/Is/As code.
func TestKindAndDeclaredKindNonStatus(t *testing.T) {
	t.Parallel()
	inner := llm.ErrorFromHTTPStatus("openai", http.StatusTooManyRequests, "", usageLimitRawBody(), nil)
	cases := []struct {
		name             string
		err              error
		wantKind         llm.ErrorKind
		wantDeclaredKind llm.ErrorKind
	}{
		{
			name:             "non-HTTP timeout",
			err:              llm.NewRequestTimeoutError("openai", "deadline exceeded", context.DeadlineExceeded),
			wantKind:         llm.KindTimeout,
			wantDeclaredKind: llm.KindTimeout,
		},
		{
			name:             "request timeout without cause",
			err:              llm.NewRequestTimeoutError("openai", "deadline exceeded", nil),
			wantKind:         llm.KindTimeout,
			wantDeclaredKind: llm.KindTimeout,
		},
		{
			name:             "unsupported endpoint",
			err:              llm.NewUnsupportedEndpointError("gateway", "model did not speak the protocol", nil),
			wantKind:         llm.KindNotFound,
			wantDeclaredKind: llm.KindNotFound,
		},
		{name: "nil error", err: nil, wantKind: llm.KindUnknown, wantDeclaredKind: llm.KindUnknown},
		{name: "foreign error", err: errors.New("plain"), wantKind: llm.KindUnknown, wantDeclaredKind: llm.KindUnknown},
		{
			name:             "other foreign error",
			err:              errors.New("some other failure"),
			wantKind:         llm.KindUnknown,
			wantDeclaredKind: llm.KindUnknown,
		},
		{
			name:             "wrapped usage limit",
			err:              fmt.Errorf("session namer: %w", inner),
			wantKind:         llm.KindQuotaExceeded,
			wantDeclaredKind: llm.KindUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := llm.Kind(tc.err); got != tc.wantKind {
				t.Errorf("Kind = %v, want %v", got, tc.wantKind)
			}
			if got := llm.DeclaredKind(tc.err); got != tc.wantDeclaredKind {
				t.Errorf("DeclaredKind = %v, want %v", got, tc.wantDeclaredKind)
			}
		})
	}
}
