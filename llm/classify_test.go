package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestClassify(t *testing.T) {
	t.Parallel()
	httpErr := func(status int, message string, raw any) error {
		return ErrorFromHTTPStatus("openai", status, message, raw, nil)
	}
	responses404 := func(instance string) error {
		return ErrorFromHTTPStatus(instance, 404, "responses.create(stream) failed: model not found", nil, nil)
	}
	cases := []struct {
		name  string
		err   error
		extra []error
		want  ErrorClass
		kind  ErrorKind
		check func(*testing.T, error)
	}{
		{
			name:  "timeout is retryable",
			err:   context.DeadlineExceeded,
			extra: []error{NewRequestTimeoutError("openai", "deadline exceeded", nil)},
			want:  ErrorClassRetryable,
		},
		{name: "429 is retryable", err: httpErr(429, "rate limited", nil), want: ErrorClassRetryable},
		{name: "503 is retryable", err: httpErr(503, "service unavailable", nil), want: ErrorClassRetryable},
		{name: "403 is permanent", err: httpErr(403, "access denied", nil), want: ErrorClassPermanent},
		{
			name: "403 cyber_policy_violation is retryable",
			err:  httpErr(403, "flagged", map[string]any{"error": map[string]any{"code": "cyber_policy_violation"}}),
			want: ErrorClassRetryable,
		},
		{name: "404 is permanent", err: httpErr(404, "model not found", nil), want: ErrorClassPermanent},
		{name: "openai responses 404 is permanent", err: responses404("openai"), want: ErrorClassPermanent},
		{
			name: "openai responses empty stream is permanent",
			err:  NewUnsupportedEndpointError("openai", "responses stream closed with no events", nil),
			want: ErrorClassPermanent,
			kind: KindNotFound,
			check: func(t *testing.T, err error) {
				var le Error
				if !errors.As(err, &le) {
					t.Fatalf("empty-stream sentinel %T does not implement llm.Error", err)
				}
				if le.Retryable() {
					t.Fatal("empty-stream sentinel reports itself retryable")
				}
			},
		},
		{name: "400 is permanent", err: httpErr(400, "bad request", nil), want: ErrorClassPermanent},
		{name: "401 is permanent", err: httpErr(401, "bad key", nil), want: ErrorClassPermanent},
		{name: "stream ended is retryable", err: NewStreamError("openai", "stream ended without finish event", nil), want: ErrorClassRetryable},
		{name: "unknown error defaults to retryable", err: errors.New("some random transport hiccup"), want: ErrorClassRetryable},
		{name: "nil is retryable", err: nil, want: ErrorClassRetryable},
		{name: "context canceled is permanent", err: context.Canceled, want: ErrorClassPermanent},
		{name: "abort error is permanent", err: NewAbortError("user canceled", nil), want: ErrorClassPermanent},
		{
			name:  "provider identity never changes the class",
			err:   responses404("work"),
			extra: []error{responses404("openai"), responses404("anthropic")},
			want:  ErrorClassPermanent,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, err := range append([]error{tc.err}, tc.extra...) {
				if got := Classify(err); got != tc.want {
					t.Fatalf("Classify(%v) = %v, want %v", err, got, tc.want)
				}
				if tc.kind != 0 && Kind(err) != tc.kind {
					t.Fatalf("Kind(%v) = %v, want %v", err, Kind(err), tc.kind)
				}
				if tc.check != nil {
					tc.check(t, err)
				}
			}
		})
	}
}

func TestErrorClassString(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		class ErrorClass
		want  string
	}{
		{"retryable", ErrorClassRetryable, "retryable"},
		{"permanent", ErrorClassPermanent, "permanent"},
		{"unknown class", ErrorClass(99), "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.class.String(); got != tc.want {
				t.Errorf("ErrorClass(%d).String() = %q, want %q", int(tc.class), got, tc.want)
			}
		})
	}
	t.Run("formatted pair", func(t *testing.T) {
		got := fmt.Sprintf("%s/%s", ErrorClassRetryable, ErrorClassPermanent)
		want := "retryable/permanent"
		if got != want {
			t.Errorf("ErrorClass strings = %q, want %q", got, want)
		}
	})
}
