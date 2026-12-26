package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestClassifyTimeoutIsRetryable(t *testing.T) {
	t.Parallel()
	if got := Classify(context.DeadlineExceeded); got != ErrorClassRetryable {
		t.Fatalf("Classify(DeadlineExceeded) = %v, want Retryable", got)
	}
	// Also a wrapped form via NewRequestTimeoutError (non-HTTP timeout).
	err := NewRequestTimeoutError("openai", "deadline exceeded", nil)
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(RequestTimeoutError) = %v, want Retryable", got)
	}
}

func TestClassify429IsRetryable(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(429) = %v, want Retryable", got)
	}
}

func TestClassify503IsRetryable(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 503, "service unavailable", nil, nil)
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(503) = %v, want Retryable", got)
	}
}

func TestClassify403IsPermanent(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(403) = %v, want Permanent", got)
	}
}

func TestClassify403CyberPolicyIsRetryable(t *testing.T) {
	t.Parallel()
	// A 403 that the provider marks as retryable (cyber_policy_violation)
	// must classify as Retryable so we don't lose the existing exemption.
	raw := map[string]any{"error": map[string]any{"code": "cyber_policy_violation"}}
	err := ErrorFromHTTPStatus("openai", 403, "flagged", raw, nil)
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(403 cyber_policy_violation) = %v, want Retryable", got)
	}
}

func TestClassify404IsPermanent(t *testing.T) {
	t.Parallel()
	// 404 model-not-found / endpoint-not-found is permanent for the retry
	// budget.
	err := ErrorFromHTTPStatus("openai", 404, "model not found", nil, nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(404) = %v, want Permanent", got)
	}
}

// TestClassifyOpenAIResponses404IsPermanent pins the flag day: a 404 naming the
// Responses endpoint is an ordinary permanent error now that the
// Responses->ChatCompletions handoff is gone, so it short-circuits the retry
// chain and feeds the model-fallback chain like any other permanent failure.
func TestClassifyOpenAIResponses404IsPermanent(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 404, "responses.create(stream) failed: model not found", nil, nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(openai responses 404) = %v, want Permanent", got)
	}
}

// TestClassifyOpenAIResponsesEmptyStreamIsPermanent pins the other half: a
// Responses stream that closes 200 OK without a single recognized event says
// the model does not speak this protocol. Retrying cannot help, so the retry
// chain must short-circuit and the caller's model-fallback chain must run —
// which needs both a permanent class and a kind the fallback routes act on.
func TestClassifyOpenAIResponsesEmptyStreamIsPermanent(t *testing.T) {
	t.Parallel()
	err := NewUnsupportedEndpointError("openai", "responses stream closed with no events", nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(openai responses empty stream) = %v, want Permanent", got)
	}
	if got := Kind(err); got != KindNotFound {
		t.Fatalf("Kind(openai responses empty stream) = %v, want KindNotFound", got)
	}
	var le Error
	if !errors.As(err, &le) {
		t.Fatalf("empty-stream sentinel %T does not implement llm.Error", err)
	}
	if le.Retryable() {
		t.Fatal("empty-stream sentinel reports itself retryable")
	}
}

func TestClassify400IsPermanent(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(400) = %v, want Permanent", got)
	}
}

func TestClassify401IsPermanent(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(401) = %v, want Permanent", got)
	}
}

func TestClassifyStreamEndedIsRetryable(t *testing.T) {
	t.Parallel()
	err := NewStreamError("openai", "stream ended without finish event", nil)
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(StreamError) = %v, want Retryable", got)
	}
}

func TestClassifyDefaultRetryable(t *testing.T) {
	t.Parallel()
	// Unknown / unwrapped errors fall through to Retryable (conservative).
	err := errors.New("some random transport hiccup")
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(unknown) = %v, want Retryable", got)
	}
}

func TestClassifyNilIsRetryable(t *testing.T) {
	t.Parallel()
	// nil sentinel: Classify on nil shouldn't panic. Default to Retryable
	// (callers should check err != nil before calling Classify anyway).
	if got := Classify(nil); got != ErrorClassRetryable {
		t.Fatalf("Classify(nil) = %v, want Retryable", got)
	}
}

func TestClassifyContextCanceledIsPermanent(t *testing.T) {
	t.Parallel()
	// User-initiated cancellation: permanent (do not retry). The existing
	// retryableError helper also bails on context.Canceled.
	if got := Classify(context.Canceled); got != ErrorClassPermanent {
		t.Fatalf("Classify(Canceled) = %v, want Permanent", got)
	}
}

func TestClassifyAbortErrorIsPermanent(t *testing.T) {
	t.Parallel()
	err := NewAbortError("user canceled", nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify(AbortError) = %v, want Permanent", got)
	}
}

// TestClassify_ProviderIdentityNeverChangesTheClass pins that the classifier
// does not key on provider identity at all: with the endpoint handoff
// deleted, a Responses 404 is Permanent whichever instance it arrives from.
func TestClassify_ProviderIdentityNeverChangesTheClass(t *testing.T) {
	t.Parallel()
	for _, instance := range []string{"work", "openai", "anthropic"} {
		err := ErrorFromHTTPStatus(instance, 404, "responses.create(stream) failed: model not found", nil, nil)
		if got := Classify(err); got != ErrorClassPermanent {
			t.Fatalf("Classify(%s responses 404) = %v, want Permanent", instance, got)
		}
	}
}

func TestClassifyStringerHasName(t *testing.T) {
	t.Parallel()
	// ErrorClass should stringify legibly for logs.
	got := fmt.Sprintf("%s/%s", ErrorClassRetryable, ErrorClassPermanent)
	want := "retryable/permanent"
	if got != want {
		t.Fatalf("ErrorClass strings = %q, want %q", got, want)
	}
}

func TestErrorClassStringExhaustive(t *testing.T) {
	t.Parallel()
	tests := []struct {
		class ErrorClass
		want  string
	}{
		{ErrorClassRetryable, "retryable"},
		{ErrorClassPermanent, "permanent"},
		{ErrorClass(99), "unknown"},
	}
	for _, tt := range tests {
		if got := tt.class.String(); got != tt.want {
			t.Errorf("ErrorClass(%d).String() = %q, want %q", int(tt.class), got, tt.want)
		}
	}
}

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
