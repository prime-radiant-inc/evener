package llm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm/registry"
)

func TestParseRetryAfter_Seconds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 7, 0, 0, 0, 0, time.UTC)
	d := ParseRetryAfter("12", now)
	if d == nil || *d != 12*time.Second {
		t.Fatalf("got %v want 12s", d)
	}
}

// TestContextBudgetErrorRendersItsStructuredFacts pins that the local
// admission failure carries the facts a reader needs to act -- the instance,
// the model, the limit it tripped, and the numbers -- without asserting the
// sentence around them.
func TestContextBudgetErrorRendersItsStructuredFacts(t *testing.T) {
	t.Parallel()
	req := Request{Provider: "groq", Model: "glm-5", InputTokensEstimate: 5_000}
	res := registry.Resolved{Instance: "groq", ModelID: "glm-5", Caps: registry.Caps{MaxInputTokens: new(4_000)}}
	_, _, err := ApplyTokenBudget(req, res)
	if err == nil {
		t.Fatal("ApplyTokenBudget admitted a request over the row's max_input cap")
	}
	var budget *ContextBudgetError
	if !errors.As(err, &budget) {
		t.Fatalf("want *ContextBudgetError, got %T", err)
	}
	if budget.Provider != "groq" || budget.Model != "glm-5" || budget.Limit != "max_input" || budget.Maximum != 4_000 {
		t.Fatalf("structured facts = %+v", budget)
	}
	msg := err.Error()
	for _, fact := range []string{"groq", "glm-5", "max_input", "4000"} {
		if !strings.Contains(msg, fact) {
			t.Errorf("message omits the structured fact %q: %q", fact, msg)
		}
	}
}

func TestParseRetryAfter_HTTPDate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 7, 0, 0, 0, 0, time.UTC)
	d := ParseRetryAfter("Sat, 07 Feb 2026 00:00:10 GMT", now)
	if d == nil || *d != 10*time.Second {
		t.Fatalf("got %v want 10s", d)
	}
}

func TestErrorFromHTTPStatus_MappingAndRetryable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		status    int
		wantType  any
		retryable bool
	}{
		{status: 400, wantType: &invalidRequestError{}, retryable: false},
		{status: 401, wantType: &authenticationError{}, retryable: false},
		{status: 402, wantType: &quotaExceededError{}, retryable: false},
		{status: 403, wantType: &accessDeniedError{}, retryable: false},
		{status: 404, wantType: &notFoundError{}, retryable: false},
		{status: 408, wantType: &requestTimeoutError{}, retryable: true},
		{status: 413, wantType: &contextLengthError{}, retryable: false},
		{status: 422, wantType: &invalidRequestError{}, retryable: false},
		{status: 429, wantType: &rateLimitError{}, retryable: true},
		{status: 500, wantType: &serverError{}, retryable: true},
		{status: 503, wantType: &serverError{}, retryable: true},
		{status: 599, wantType: &unknownHTTPError{}, retryable: true},
	}
	for _, tc := range cases {
		err := ErrorFromHTTPStatus("p", tc.status, "msg", nil, nil)
		switch tc.wantType.(type) {
		case *invalidRequestError:
			if _, ok := errors.AsType[*invalidRequestError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *authenticationError:
			if _, ok := errors.AsType[*authenticationError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *quotaExceededError:
			if _, ok := errors.AsType[*quotaExceededError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *accessDeniedError:
			if _, ok := errors.AsType[*accessDeniedError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *notFoundError:
			if _, ok := errors.AsType[*notFoundError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *requestTimeoutError:
			if _, ok := errors.AsType[*requestTimeoutError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *contextLengthError:
			if _, ok := errors.AsType[*contextLengthError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *rateLimitError:
			if _, ok := errors.AsType[*rateLimitError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *serverError:
			if _, ok := errors.AsType[*serverError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		case *unknownHTTPError:
			if _, ok := errors.AsType[*unknownHTTPError](err); !ok {
				t.Fatalf("status %d: got %T", tc.status, err)
			}
		}
		var e Error
		ok := errors.As(err, &e)
		if !ok {
			t.Fatalf("status %d: not an llm.Error (%T)", tc.status, err)
		}
		if e.Retryable() != tc.retryable {
			t.Fatalf("status %d: retryable=%t want %t", tc.status, e.Retryable(), tc.retryable)
		}
	}
}

func TestErrorCode_OnHTTPErrors(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": map[string]any{"code": "model_not_found"}}
	err := ErrorFromHTTPStatus("openai", 404, "not found", raw, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if e.ErrorCode() != "model_not_found" {
		t.Fatalf("ErrorCode() = %q, want %q", e.ErrorCode(), "model_not_found")
	}
}

func TestErrorCode_FallsBackToType(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": map[string]any{"type": "invalid_request_error"}}
	err := ErrorFromHTTPStatus("anthropic", 400, "bad request", raw, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if e.ErrorCode() != "invalid_request_error" {
		t.Fatalf("ErrorCode() = %q, want %q", e.ErrorCode(), "invalid_request_error")
	}
}

func TestErrorCode_EmptyWhenNoRaw(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 500, "server error", nil, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if e.ErrorCode() != "" {
		t.Fatalf("ErrorCode() = %q, want empty", e.ErrorCode())
	}
}

func TestRaw_ExposesRawResponse(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": "details"}
	err := ErrorFromHTTPStatus("openai", 500, "server error", raw, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	got := e.Raw()
	if got == nil {
		t.Fatal("Raw() returned nil")
	}
	rawMap, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("Raw() type = %T, want map[string]any", got)
	}
	if rawMap["error"] != "details" {
		t.Fatalf("Raw() = %v", rawMap)
	}
}

func TestUnwrap_ErrorChain(t *testing.T) {
	t.Parallel()
	cause := errors.New("underlying network problem")
	err := &serverError{httpBaseError{
		provider:   "openai",
		statusCode: 500,
		message:    "server error",
		retryable:  true,
		cause:      cause,
	}}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is should find cause through Unwrap")
	}
}

func TestNonHTTPError_Unwrap(t *testing.T) {
	t.Parallel()
	cause := errors.New("context canceled")
	err := &AbortError{nonHTTPBaseError{
		message: "aborted",
		cause:   cause,
	}}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is should find cause through Unwrap on non-HTTP errors")
	}
}

func TestNonHTTPError_ErrorCode_Raw(t *testing.T) {
	t.Parallel()
	err := &AbortError{nonHTTPBaseError{message: "aborted"}}
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if e.ErrorCode() != "" {
		t.Fatalf("ErrorCode() = %q, want empty", e.ErrorCode())
	}
	if e.Raw() != nil {
		t.Fatalf("Raw() = %v, want nil", e.Raw())
	}
}

func TestErrorFromHTTPStatus_ErrorCodeClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		status    int
		message   string
		errorCode string
		want      ErrorKind
	}{
		{
			"invalid_prompt code",
			400,
			"some generic message",
			"invalid_prompt",
			KindContentFilter,
		},
		{
			"content_policy_violation code",
			400,
			"some generic message",
			"content_policy_violation",
			KindContentFilter,
		},
		{
			"unrecognized code falls through",
			400,
			"bad request",
			"some_other_code",
			KindInvalidRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]any{"error": map[string]any{"code": tc.errorCode}}
			err := ErrorFromHTTPStatus("openai", tc.status, tc.message, raw, nil)
			if got := Kind(err); got != tc.want {
				t.Fatalf("ErrorFromHTTPStatus(%d, code=%q) kind = %v, want %v", tc.status, tc.errorCode, got, tc.want)
			}
		})
	}
}

func TestCyberPolicyViolation_403_IsRetryable(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": map[string]any{"code": "cyber_policy_violation"}}
	err := ErrorFromHTTPStatus("openai", 403, "flagged by cyber policy", raw, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if !e.Retryable() {
		t.Fatal("cyber_policy_violation should be retryable (temporary account ban)")
	}
	if e.ErrorCode() != "cyber_policy_violation" {
		t.Fatalf("ErrorCode() = %q, want %q", e.ErrorCode(), "cyber_policy_violation")
	}
}

func TestCyberPolicyViolation_403_DefaultsRetryAfterTo60s(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": map[string]any{"code": "cyber_policy_violation"}}
	err := ErrorFromHTTPStatus("openai", 403, "flagged", raw, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	ra := e.RetryAfter()
	if ra == nil {
		t.Fatal("RetryAfter() should default to 60s for cyber_policy_violation")
	}
	if *ra != 60*time.Second {
		t.Fatalf("RetryAfter() = %v, want 60s", *ra)
	}
}

func TestCyberPolicyViolation_403_RespectsServerRetryAfter(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": map[string]any{"code": "cyber_policy_violation"}}
	d := 90 * time.Second
	err := ErrorFromHTTPStatus("openai", 403, "flagged", raw, &d)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	ra := e.RetryAfter()
	if ra == nil || *ra != 90*time.Second {
		t.Fatalf("RetryAfter() = %v, want 90s (server-provided)", ra)
	}
}

func TestRegular403_StillNonRetryable(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if e.Retryable() {
		t.Fatal("regular 403 should NOT be retryable")
	}
}

// A 403 with a body-bearing error that names no usage limit must still
// classify as access-denied, not quota-exceeded — the message fallback added
// for the Kimi billing-cycle case must not over-fire on ordinary permission
// errors.
func TestRegular403WithBody_StillAccessDenied(t *testing.T) {
	t.Parallel()
	raw := map[string]any{"error": map[string]any{"type": "permission_error", "message": "insufficient permissions"}}
	err := ErrorFromHTTPStatus("openai", 403, "insufficient permissions", raw, nil)

	if _, ok := errors.AsType[*accessDeniedError](err); !ok {
		t.Fatalf("got %T, want *accessDeniedError", err)
	}
	if got := Kind(err); got != KindAccessDenied {
		t.Errorf("Kind = %v, want KindAccessDenied", got)
	}
	var le Error
	if !errors.As(err, &le) {
		t.Fatalf("not an llm.Error: %T", err)
	}
	if le.Retryable() {
		t.Error("Retryable = true, want false: a plain access-denied 403 is not retryable")
	}
}

// The real captured Kimi billing-cycle 403 body (session
// 0341i3MDP7PKYfPqGhqPWO) must classify as quota-exceeded, not access-denied,
// so orchestrators stop re-dispatching delegate waves into a spent quota.
func TestUsageLimit403IsQuotaExceededAndNotRetryable(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, kimiBillingCycle403Body)
	err := ErrorFromHTTPStatus("kimi-anthropic", 403, "messages.create failed", raw, nil)

	if _, ok := errors.AsType[*quotaExceededError](err); !ok {
		t.Fatalf("got %T, want *quotaExceededError", err)
	}
	if got := Kind(err); got != KindQuotaExceeded {
		t.Errorf("Kind = %v, want KindQuotaExceeded", got)
	}
	var le Error
	if !errors.As(err, &le) {
		t.Fatalf("not an llm.Error: %T", err)
	}
	if le.Retryable() {
		t.Error("Retryable = true, want false: a billing-cycle usage limit must not be retried")
	}
	if got := le.StatusCode(); got != 403 {
		t.Errorf("StatusCode = %d, want 403 preserved", got)
	}
	if !strings.Contains(err.Error(), "usage limit for this billing cycle") {
		t.Errorf("message = %q, want it to contain %q", err.Error(), "usage limit for this billing cycle")
	}
}

func TestPaymentRequired402QuotaExceeded(t *testing.T) {
	t.Parallel()

	t.Run("minimal JSON without reset", func(t *testing.T) {
		t.Parallel()
		raw := rawBody(t, `{"error":{"message":"You have exceeded your monthly quota"}}`)
		err := ErrorFromHTTPStatus("github-copilot", 402, "You have exceeded your monthly quota", raw, nil)
		if got := Kind(err); got != KindQuotaExceeded {
			t.Fatalf("Kind = %v, want %v", got, KindQuotaExceeded)
		}
		if got := Classify(err); got != ErrorClassPermanent {
			t.Errorf("Classify = %v, want %v", got, ErrorClassPermanent)
		}
		var le Error
		if !errors.As(err, &le) {
			t.Fatalf("not an llm.Error: %T", err)
		}
		if le.Retryable() {
			t.Error("Retryable = true, want false")
		}
		if reset, ok := UsageLimitResetAt(err); ok {
			t.Errorf("UsageLimitResetAt = %v, want none", reset)
		}
	})

	t.Run("structured reset timestamp preserved", func(t *testing.T) {
		t.Parallel()
		raw := rawBody(t, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"pro","resets_at":1785258150}}`)
		err := ErrorFromHTTPStatus("github-copilot", 402, "usage limit reached", raw, nil)
		if got := Kind(err); got != KindQuotaExceeded {
			t.Fatalf("Kind = %v, want %v", got, KindQuotaExceeded)
		}
		var le Error
		if !errors.As(err, &le) {
			t.Fatalf("not an llm.Error: %T", err)
		}
		if le.Retryable() {
			t.Error("Retryable = true, want false")
		}
		reset, ok := UsageLimitResetAt(err)
		if !ok {
			t.Fatal("UsageLimitResetAt ok = false, want true")
		}
		if want := time.Unix(1785258150, 0); !reset.Equal(want) {
			t.Errorf("UsageLimitResetAt = %v, want %v", reset, want)
		}
	})

	t.Run("retry-after header stays non-retryable", func(t *testing.T) {
		t.Parallel()
		delay := 60 * time.Second
		err := ErrorFromHTTPStatus("github-copilot", 402, "payment required", nil, &delay)
		if got := Kind(err); got != KindQuotaExceeded {
			t.Fatalf("Kind = %v, want %v", got, KindQuotaExceeded)
		}
		if got := Classify(err); got != ErrorClassPermanent {
			t.Errorf("Classify = %v, want %v", got, ErrorClassPermanent)
		}
		var le Error
		if !errors.As(err, &le) {
			t.Fatalf("not an llm.Error: %T", err)
		}
		if le.Retryable() {
			t.Error("Retryable = true, want false even when Retry-After is present")
		}
	})

	t.Run("rewrite provider and wrap preserve kind and attribution", func(t *testing.T) {
		t.Parallel()
		raw := rawBody(t, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_at":1785258150}}`)
		orig := ErrorFromHTTPStatus("github-copilot", 402, "quota exhausted", raw, nil)
		rewritten := RewriteErrorProvider(orig, "copilot-work")
		wrapped := fmt.Errorf("namer: %w", rewritten)

		if got := Kind(wrapped); got != KindQuotaExceeded {
			t.Fatalf("Kind(wrapped) = %v, want %v", got, KindQuotaExceeded)
		}
		var le Error
		if !errors.As(wrapped, &le) {
			t.Fatalf("not an llm.Error: %T", wrapped)
		}
		if le.Provider() != "copilot-work" {
			t.Errorf("Provider = %q, want %q", le.Provider(), "copilot-work")
		}
		if providerOf(orig) != "github-copilot" {
			t.Errorf("original Provider = %q, want %q", providerOf(orig), "github-copilot")
		}
		if reset, ok := UsageLimitResetAt(wrapped); !ok || !reset.Equal(time.Unix(1785258150, 0)) {
			t.Errorf("UsageLimitResetAt(wrapped) = (%v, %v), want 1785258150", reset, ok)
		}
	})
}

func TestConfigurationError_Unwrap_ExposesCause(t *testing.T) {
	t.Parallel()
	cause := errors.New("missing API key")
	err := &ConfigurationError{Message: "bad config", Cause: cause}

	// Unwrap returns cause.
	if got := errors.Unwrap(err); !errors.Is(got, cause) {
		t.Fatalf("Unwrap() = %v, want %v", got, cause)
	}
	// errors.Is traverses the chain.
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is should find cause through Unwrap")
	}
}

func TestConfigurationError_Unwrap_NilCause(t *testing.T) {
	t.Parallel()
	err := &ConfigurationError{Message: "no cause"}
	if got := errors.Unwrap(err); got != nil {
		t.Fatalf("Unwrap() = %v, want nil", got)
	}
}

func TestConfigurationError_ErrorCode_Raw(t *testing.T) {
	t.Parallel()
	err := &ConfigurationError{Message: "bad config"}
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if e.ErrorCode() != "" {
		t.Fatalf("ErrorCode() = %q, want empty", e.ErrorCode())
	}
	if e.Raw() != nil {
		t.Fatalf("Raw() = %v, want nil", e.Raw())
	}
}

func TestNewRequestTimeoutError_IsRetryable(t *testing.T) {
	t.Parallel()
	err := NewRequestTimeoutError("openai", `Post "https://api.openai.com/v1/responses": context deadline exceeded`, nil)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if !e.Retryable() {
		t.Fatal("NewRequestTimeoutError should be retryable (HTTP-level timeouts should be retried)")
	}
	if e.StatusCode() != 0 {
		t.Fatalf("StatusCode() = %d, want 0", e.StatusCode())
	}
	// Verify the retry util also considers it retryable.
	if !retryableError(err) {
		t.Fatal("retryableError() should return true for NewRequestTimeoutError")
	}
}

func TestNewAuthenticationError_IsNotRetryable(t *testing.T) {
	t.Parallel()
	refused := errors.New(`oauth2: "invalid_grant" "Token has been expired or revoked."`)
	err := NewAuthenticationError("vertex", `instance "vertex": application-default credentials were refused (invalid_grant)`, refused)
	var e Error
	if !errors.As(err, &e) {
		t.Fatal("expected Error interface")
	}
	if Kind(err) != KindAuthentication {
		t.Fatalf("Kind() = %v, want KindAuthentication", Kind(err))
	}
	if e.Retryable() || retryableError(err) {
		t.Fatal("a refused credential must not be retried")
	}
	if e.StatusCode() != 0 || providerOf(err) != "vertex" {
		t.Fatalf("StatusCode() = %d, provider = %q, want 0 / vertex", e.StatusCode(), providerOf(err))
	}
	if !errors.Is(err, refused) {
		t.Fatal("the refusal must stay in the chain")
	}
}

func TestResponseHeaderTimeoutError_IsRetryable(t *testing.T) {
	t.Parallel()
	err := newResponseHeaderTimeoutError("openai", "timed out awaiting response headers", context.DeadlineExceeded)

	if got := Kind(err); got != KindTimeout {
		t.Fatalf("Kind(error) = %v, want %v", got, KindTimeout)
	}
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify(error) = %v, want %v", got, ErrorClassRetryable)
	}
	var providerErr Error
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %T, want llm.Error", err)
	}
	if !providerErr.Retryable() {
		t.Fatal("response-header timeout must be retryable")
	}
	if !retryableError(err) {
		t.Fatal("retryableError(response-header timeout) = false, want true")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context deadline cause", err)
	}
}

func TestErrorFromHTTPStatus_MessageBasedClassification(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		status    int
		message   string
		want      ErrorKind
		retryable bool
	}{
		// Ambiguous 400 classified by message — classifyByMessage must not set retryable.
		{"400 content filter", 400, "content filter policy violated", KindContentFilter, false},
		{"400 safety", 400, "blocked by safety settings", KindContentFilter, false},
		{"400 context length", 400, "context length exceeded", KindContextLength, false},
		{"400 too many tokens", 400, "too many tokens in request", KindContextLength, false},
		{"400 quota", 400, "quota exceeded for billing account", KindQuotaExceeded, false},
		{"400 billing", 400, "billing issue on account", KindQuotaExceeded, false},
		{"400 not found", 400, "model does not exist", KindNotFound, false},
		{"400 plain", 400, "bad request", KindInvalidRequest, false},

		// Unambiguous status codes should NOT be overridden by message.
		{"401 always auth", 401, "content filter something", KindAuthentication, false},
		{"429 always rate", 429, "quota exceeded", KindRateLimit, true},
		{"404 always notfound", 404, "quota exceeded", KindNotFound, false},

		// 422 is ambiguous like 400.
		{"422 content filter", 422, "this violates safety policy", KindContentFilter, false},
		{"422 plain", 422, "invalid field", KindInvalidRequest, false},

		// OpenAI usage policy violation (invalid_prompt).
		{"400 usage policy", 400, "Your prompt was flagged as potentially violating our usage policy", KindContentFilter, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ErrorFromHTTPStatus("p", tc.status, tc.message, nil, nil)
			if got := Kind(err); got != tc.want {
				t.Fatalf("ErrorFromHTTPStatus(%d, %q) kind = %v, want %v", tc.status, tc.message, got, tc.want)
			}
			var e Error
			if !errors.As(err, &e) {
				t.Fatalf("ErrorFromHTTPStatus(%d, %q): not an llm.Error", tc.status, tc.message)
			}
			if e.Retryable() != tc.retryable {
				t.Fatalf("ErrorFromHTTPStatus(%d, %q) retryable = %v, want %v", tc.status, tc.message, e.Retryable(), tc.retryable)
			}
		})
	}
}

// TestClassifyByMessageAuthenticationSignals covers the unauthorized/invalid-key
// message-classification arm of a 400 response.
func TestClassifyByMessageAuthenticationSignals(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("openai", 400, "invalid key supplied", nil, nil)
	if Kind(err) != KindAuthentication {
		t.Fatalf("Kind(invalid key) = %v, want authentication", Kind(err))
	}
}

// A non-HTTP error always renders some text, names its provider when it has
// one, and is exactly the caller's message when it has none.
func TestNonHTTPBaseErrorMessage(t *testing.T) {
	t.Parallel()
	t.Run("message without provider", func(t *testing.T) {
		if got := NewAbortError("cancelled by user", nil).Error(); got != "cancelled by user" {
			t.Errorf("Error() = %q, want the caller's message alone", got)
		}
	})
	t.Run("empty message without provider", func(t *testing.T) {
		if got := NewAbortError("", nil).Error(); strings.TrimSpace(got) == "" {
			t.Error("Error() is blank, want fallback text")
		}
	})
	t.Run("provider and message", func(t *testing.T) {
		got := NewStreamError("openai", "boom", nil).Error()
		if !strings.Contains(got, "openai") || !strings.Contains(got, "boom") {
			t.Errorf("Error() = %q, want the provider and the message", got)
		}
	})
	t.Run("empty message with provider", func(t *testing.T) {
		got := NewStreamError("openai", "   ", nil).Error()
		if !strings.Contains(got, "openai") || strings.TrimSpace(strings.Replace(got, "openai", "", 1)) == "" {
			t.Errorf("Error() = %q, want the provider plus fallback text", got)
		}
	})
}

// An unsupported tool_choice mode is a permanent, provider-attributed error
// that names the mode it refused.
func TestNewUnsupportedToolChoiceError(t *testing.T) {
	t.Parallel()
	err := NewUnsupportedToolChoiceError("anthropic", "required")
	target, ok := errors.AsType[*UnsupportedToolChoiceError](err)
	if !ok {
		t.Fatalf("error %T is not an *UnsupportedToolChoiceError", err)
	}
	if target.Retryable() || target.Provider() != "anthropic" {
		t.Fatalf("Retryable() = %v, Provider() = %q; want permanent and attributed", target.Retryable(), target.Provider())
	}
	if !strings.Contains(err.Error(), "required") {
		t.Fatalf("Error() = %q, want the refused mode", err.Error())
	}
	if NewUnsupportedToolChoiceError("openai", "  ").Error() == "" {
		t.Fatal("an empty mode renders no text")
	}
}

// Errors that did not come from an HTTP response carry no status, code or raw
// body, and never a retry hint, and each stays reachable through the Error
// interface and its cause.
func TestNonHTTPErrorsHaveNoHTTPFacts(t *testing.T) {
	t.Parallel()
	cause := errors.New("cause")
	cases := []struct {
		name         string
		err          error
		wantProvider string
		hasCause     bool
	}{
		{"configuration", &ConfigurationError{Message: " bad ", Cause: cause}, "", true},
		{"configuration error facts", &ConfigurationError{Message: "bad config"}, "", false},
		{"abort", NewAbortError("", cause), "", true},
		{"abort error facts", &AbortError{nonHTTPBaseError{message: "aborted"}}, "", false},
		{"stream", NewStreamError("p", "", cause), "p", true},
		{"no object", NewNoObjectGeneratedError("bad", "raw", cause), "", true},
		{"unsupported tool choice", NewUnsupportedToolChoiceError("p", ""), "p", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var e Error
			if !errors.As(tc.err, &e) {
				t.Fatalf("%T does not satisfy Error", tc.err)
			}
			if e.Provider() != tc.wantProvider || e.StatusCode() != 0 || e.ErrorCode() != "" || e.RetryAfter() != nil || e.Raw() != nil {
				t.Fatalf("%T carries HTTP facts: provider=%q status=%d code=%q retryAfter=%v raw=%v",
					tc.err, e.Provider(), e.StatusCode(), e.ErrorCode(), e.RetryAfter(), e.Raw())
			}
			if errors.Is(tc.err, cause) != tc.hasCause {
				t.Fatalf("errors.Is(cause) = %v, want %v", !tc.hasCause, tc.hasCause)
			}
		})
	}
	var cfg Error = &ConfigurationError{Message: "bad"}
	if cfg.Retryable() {
		t.Fatal("a configuration error must not be retryable")
	}
}

func requireError(t *testing.T, err error) Error {
	t.Helper()
	var e Error
	if !errors.As(err, &e) {
		t.Fatalf("error %T does not satisfy llm.Error", err)
	}
	return e
}

// TestParseRetryAfter pins both Retry-After forms against a fixed clock.
func TestParseRetryAfter(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 2, 7, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"seconds", "12", 12 * time.Second},
		{"HTTP date", "Sat, 07 Feb 2026 00:00:10 GMT", 10 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := ParseRetryAfter(tc.value, now)
			if d == nil || *d != tc.want {
				t.Fatalf("ParseRetryAfter(%q) = %v, want %v", tc.value, d, tc.want)
			}
		})
	}
}

// TestErrorFromHTTPStatusCases pins the concrete error type, category, and
// retryability ErrorFromHTTPStatus constructs for each status, error code and
// message shape. Rows from the status-only table also check the concrete type;
// rows from the message and error-code tables check the copied kind and
// retryable flag.
func TestErrorFromHTTPStatusCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		provider  string
		status    int
		message   string
		raw       any
		wantType  any
		wantKind  ErrorKind
		retryable bool
	}{
		// Status-only mapping.
		{name: "400 invalid request", status: 400, message: "msg", wantType: &invalidRequestError{}, wantKind: KindInvalidRequest},
		{name: "401 authentication", status: 401, message: "msg", wantType: &authenticationError{}, wantKind: KindAuthentication},
		{name: "402 quota exceeded", status: 402, message: "msg", wantType: &quotaExceededError{}, wantKind: KindQuotaExceeded},
		{name: "403 access denied", status: 403, message: "msg", wantType: &accessDeniedError{}, wantKind: KindAccessDenied},
		{name: "404 not found", status: 404, message: "msg", wantType: &notFoundError{}, wantKind: KindNotFound},
		{name: "408 timeout", status: 408, message: "msg", wantType: &requestTimeoutError{}, wantKind: KindTimeout, retryable: true},
		{name: "413 context length", status: 413, message: "msg", wantType: &contextLengthError{}, wantKind: KindContextLength},
		{name: "422 invalid request", status: 422, message: "msg", wantType: &invalidRequestError{}, wantKind: KindInvalidRequest},
		{name: "429 rate limit", status: 429, message: "msg", wantType: &rateLimitError{}, wantKind: KindRateLimit, retryable: true},
		{name: "500 server error", status: 500, message: "msg", wantType: &serverError{}, wantKind: KindServer, retryable: true},
		{name: "503 server error", status: 503, message: "msg", wantType: &serverError{}, wantKind: KindServer, retryable: true},
		{name: "599 unknown HTTP error", status: 599, message: "msg", wantType: &unknownHTTPError{}, wantKind: KindUnknown, retryable: true},

		// Error-code classification on an ambiguous 400.
		{
			name:     "invalid_prompt code",
			provider: "openai",
			status:   400,
			message:  "some generic message",
			raw:      map[string]any{"error": map[string]any{"code": "invalid_prompt"}},
			wantKind: KindContentFilter,
		},
		{
			name:     "content_policy_violation code",
			provider: "openai",
			status:   400,
			message:  "some generic message",
			raw:      map[string]any{"error": map[string]any{"code": "content_policy_violation"}},
			wantKind: KindContentFilter,
		},
		{
			name:     "unrecognized code falls through",
			provider: "openai",
			status:   400,
			message:  "bad request",
			raw:      map[string]any{"error": map[string]any{"code": "some_other_code"}},
			wantKind: KindInvalidRequest,
		},

		// Ambiguous 400/422 classified by message — classifyByMessage must not set retryable.
		{name: "400 content filter", status: 400, message: "content filter policy violated", wantKind: KindContentFilter},
		{name: "400 safety", status: 400, message: "blocked by safety settings", wantKind: KindContentFilter},
		{name: "400 context length", status: 400, message: "context length exceeded", wantKind: KindContextLength},
		{name: "400 too many tokens", status: 400, message: "too many tokens in request", wantKind: KindContextLength},
		{name: "400 quota", status: 400, message: "quota exceeded for billing account", wantKind: KindQuotaExceeded},
		{name: "400 billing", status: 400, message: "billing issue on account", wantKind: KindQuotaExceeded},
		{name: "400 not found", status: 400, message: "model does not exist", wantKind: KindNotFound},
		{name: "400 plain", status: 400, message: "bad request", wantKind: KindInvalidRequest},

		// Unambiguous status codes are not overridden by message.
		{name: "401 always auth", status: 401, message: "content filter something", wantKind: KindAuthentication},
		{name: "429 always rate", status: 429, message: "quota exceeded", wantKind: KindRateLimit, retryable: true},
		{name: "404 always notfound", status: 404, message: "quota exceeded", wantKind: KindNotFound},

		// 422 is ambiguous like 400.
		{name: "422 content filter", status: 422, message: "this violates safety policy", wantKind: KindContentFilter},
		{name: "422 plain", status: 422, message: "invalid field", wantKind: KindInvalidRequest},

		// OpenAI usage policy violation (invalid_prompt).
		{name: "400 usage policy", status: 400, message: "Your prompt was flagged as potentially violating our usage policy", wantKind: KindContentFilter},

		// Message-classification authentication arm.
		{name: "400 invalid key", provider: "openai", status: 400, message: "invalid key supplied", wantKind: KindAuthentication},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := tc.provider
			if provider == "" {
				provider = "p"
			}
			err := ErrorFromHTTPStatus(provider, tc.status, tc.message, tc.raw, nil)
			if tc.wantType != nil {
				if got, want := reflect.TypeOf(err), reflect.TypeOf(tc.wantType); got != want {
					t.Fatalf("status %d: got %v, want %v", tc.status, got, want)
				}
			}
			e := requireError(t, err)
			if got := Kind(err); got != tc.wantKind {
				t.Fatalf("ErrorFromHTTPStatus(%d, %q) kind = %v, want %v", tc.status, tc.message, got, tc.wantKind)
			}
			if e.Retryable() != tc.retryable {
				t.Fatalf("status %d: retryable=%t want %t", tc.status, e.Retryable(), tc.retryable)
			}
		})
	}
}

// TestErrorFromHTTPStatusForbidden pins every 403 arm: the transient
// cyber_policy_violation ban and its retry-after default, ordinary access
// denials, and the billing-cycle usage limit body.
func TestErrorFromHTTPStatusForbidden(t *testing.T) {
	t.Parallel()
	cyberPolicyRaw := map[string]any{"error": map[string]any{"code": "cyber_policy_violation"}}
	serverRetryAfter := 90 * time.Second
	cases := []struct {
		name       string
		provider   string
		message    string
		raw        any
		retryAfter *time.Duration
		check      func(t *testing.T, err error, e Error)
	}{
		{
			name:     "cyber_policy_violation is retryable",
			provider: "openai",
			message:  "flagged by cyber policy",
			raw:      cyberPolicyRaw,
			check: func(t *testing.T, _ error, e Error) {
				if !e.Retryable() {
					t.Fatal("cyber_policy_violation should be retryable (temporary account ban)")
				}
				if e.ErrorCode() != "cyber_policy_violation" {
					t.Fatalf("ErrorCode() = %q, want %q", e.ErrorCode(), "cyber_policy_violation")
				}
			},
		},
		{
			name:     "cyber_policy_violation defaults retry-after to 60s",
			provider: "openai",
			message:  "flagged",
			raw:      cyberPolicyRaw,
			check: func(t *testing.T, _ error, e Error) {
				ra := e.RetryAfter()
				if ra == nil {
					t.Fatal("RetryAfter() should default to 60s for cyber_policy_violation")
				}
				if *ra != 60*time.Second {
					t.Fatalf("RetryAfter() = %v, want 60s", *ra)
				}
			},
		},
		{
			name:       "cyber_policy_violation respects server retry-after",
			provider:   "openai",
			message:    "flagged",
			raw:        cyberPolicyRaw,
			retryAfter: &serverRetryAfter,
			check: func(t *testing.T, _ error, e Error) {
				ra := e.RetryAfter()
				if ra == nil || *ra != 90*time.Second {
					t.Fatalf("RetryAfter() = %v, want 90s (server-provided)", ra)
				}
			},
		},
		{
			name:     "regular 403 is not retryable",
			provider: "openai",
			message:  "access denied",
			check: func(t *testing.T, _ error, e Error) {
				if e.Retryable() {
					t.Fatal("regular 403 should NOT be retryable")
				}
			},
		},
		{
			// A 403 with a body-bearing error that names no usage limit must
			// still classify as access-denied, not quota-exceeded — the
			// message fallback added for the Kimi billing-cycle case must not
			// over-fire on ordinary permission errors.
			name:     "regular 403 with body stays access denied",
			provider: "openai",
			message:  "insufficient permissions",
			raw:      map[string]any{"error": map[string]any{"type": "permission_error", "message": "insufficient permissions"}},
			check: func(t *testing.T, err error, e Error) {
				if _, ok := errors.AsType[*accessDeniedError](err); !ok {
					t.Fatalf("got %T, want *accessDeniedError", err)
				}
				if got := Kind(err); got != KindAccessDenied {
					t.Errorf("Kind = %v, want KindAccessDenied", got)
				}
				if e.Retryable() {
					t.Error("Retryable = true, want false: a plain access-denied 403 is not retryable")
				}
			},
		},
		{
			// The real captured Kimi billing-cycle 403 body (session
			// 0341i3MDP7PKYfPqGhqPWO) must classify as quota-exceeded, not
			// access-denied, so orchestrators stop re-dispatching delegate
			// waves into a spent quota.
			name:     "usage limit 403 is quota exceeded",
			provider: "kimi-anthropic",
			message:  "messages.create failed",
			raw:      rawBody(t, kimiBillingCycle403Body),
			check: func(t *testing.T, err error, e Error) {
				if _, ok := errors.AsType[*quotaExceededError](err); !ok {
					t.Fatalf("got %T, want *quotaExceededError", err)
				}
				if got := Kind(err); got != KindQuotaExceeded {
					t.Errorf("Kind = %v, want KindQuotaExceeded", got)
				}
				if e.Retryable() {
					t.Error("Retryable = true, want false: a billing-cycle usage limit must not be retried")
				}
				if got := e.StatusCode(); got != 403 {
					t.Errorf("StatusCode = %d, want 403 preserved", got)
				}
				if !strings.Contains(err.Error(), "usage limit for this billing cycle") {
					t.Errorf("message = %q, want it to contain %q", err.Error(), "usage limit for this billing cycle")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ErrorFromHTTPStatus(tc.provider, 403, tc.message, tc.raw, tc.retryAfter)
			e := requireError(t, err)
			tc.check(t, err, e)
		})
	}
}

// TestErrorCode pins ErrorCode's extraction: a structured code first, the
// provider's error type as fallback, empty when no raw body is present.
func TestErrorCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		provider string
		status   int
		message  string
		raw      any
		want     string
	}{
		{
			name:     "code on HTTP error",
			provider: "openai",
			status:   404,
			message:  "not found",
			raw:      map[string]any{"error": map[string]any{"code": "model_not_found"}},
			want:     "model_not_found",
		},
		{
			name:     "falls back to type",
			provider: "anthropic",
			status:   400,
			message:  "bad request",
			raw:      map[string]any{"error": map[string]any{"type": "invalid_request_error"}},
			want:     "invalid_request_error",
		},
		{
			name:     "empty when no raw",
			provider: "openai",
			status:   500,
			message:  "server error",
			want:     "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := requireError(t, ErrorFromHTTPStatus(tc.provider, tc.status, tc.message, tc.raw, nil))
			if e.ErrorCode() != tc.want {
				t.Fatalf("ErrorCode() = %q, want %q", e.ErrorCode(), tc.want)
			}
		})
	}
}

// TestUnwrap pins cause exposure through errors.Is/errors.Unwrap for HTTP,
// non-HTTP, and configuration errors, including a configuration error with no
// cause.
func TestUnwrap(t *testing.T) {
	t.Parallel()
	serverCause := errors.New("underlying network problem")
	abortCause := errors.New("context canceled")
	configCause := errors.New("missing API key")
	cases := []struct {
		name  string
		err   error
		check func(t *testing.T, err error)
	}{
		{
			name: "HTTP error chain",
			err: &serverError{httpBaseError{
				provider:   "openai",
				statusCode: 500,
				message:    "server error",
				retryable:  true,
				cause:      serverCause,
			}},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, serverCause) {
					t.Fatal("errors.Is should find cause through Unwrap")
				}
			},
		},
		{
			name: "non-HTTP abort error chain",
			err: &AbortError{nonHTTPBaseError{
				message: "aborted",
				cause:   abortCause,
			}},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, abortCause) {
					t.Fatal("errors.Is should find cause through Unwrap on non-HTTP errors")
				}
			},
		},
		{
			name: "configuration error exposes cause",
			err:  &ConfigurationError{Message: "bad config", Cause: configCause},
			check: func(t *testing.T, err error) {
				// Unwrap returns cause.
				if got := errors.Unwrap(err); !errors.Is(got, configCause) {
					t.Fatalf("Unwrap() = %v, want %v", got, configCause)
				}
				// errors.Is traverses the chain.
				if !errors.Is(err, configCause) {
					t.Fatal("errors.Is should find cause through Unwrap")
				}
			},
		},
		{
			name: "configuration error without cause",
			err:  &ConfigurationError{Message: "no cause"},
			check: func(t *testing.T, err error) {
				if got := errors.Unwrap(err); got != nil {
					t.Fatalf("Unwrap() = %v, want nil", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, tc.err)
		})
	}
}

// TestErrorConstructors pins the non-HTTP constructors' retryability, status,
// attribution, and cause chain.
func TestErrorConstructors(t *testing.T) {
	t.Parallel()
	refused := errors.New(`oauth2: "invalid_grant" "Token has been expired or revoked."`)
	cases := []struct {
		name  string
		err   error
		check func(t *testing.T, err error, e Error)
	}{
		{
			name: "request timeout is retryable",
			err:  NewRequestTimeoutError("openai", `Post "https://api.openai.com/v1/responses": context deadline exceeded`, nil),
			check: func(t *testing.T, err error, e Error) {
				if !e.Retryable() {
					t.Fatal("NewRequestTimeoutError should be retryable (HTTP-level timeouts should be retried)")
				}
				if e.StatusCode() != 0 {
					t.Fatalf("StatusCode() = %d, want 0", e.StatusCode())
				}
				// Verify the retry util also considers it retryable.
				if !retryableError(err) {
					t.Fatal("retryableError() should return true for NewRequestTimeoutError")
				}
			},
		},
		{
			name: "authentication error is not retryable",
			err:  NewAuthenticationError("vertex", `instance "vertex": application-default credentials were refused (invalid_grant)`, refused),
			check: func(t *testing.T, err error, e Error) {
				if Kind(err) != KindAuthentication {
					t.Fatalf("Kind() = %v, want KindAuthentication", Kind(err))
				}
				if e.Retryable() || retryableError(err) {
					t.Fatal("a refused credential must not be retried")
				}
				if e.StatusCode() != 0 || providerOf(err) != "vertex" {
					t.Fatalf("StatusCode() = %d, provider = %q, want 0 / vertex", e.StatusCode(), providerOf(err))
				}
				if !errors.Is(err, refused) {
					t.Fatal("the refusal must stay in the chain")
				}
			},
		},
		{
			name: "response header timeout is retryable",
			err:  newResponseHeaderTimeoutError("openai", "timed out awaiting response headers", context.DeadlineExceeded),
			check: func(t *testing.T, err error, e Error) {
				if got := Kind(err); got != KindTimeout {
					t.Fatalf("Kind(error) = %v, want %v", got, KindTimeout)
				}
				if got := Classify(err); got != ErrorClassRetryable {
					t.Fatalf("Classify(error) = %v, want %v", got, ErrorClassRetryable)
				}
				if !e.Retryable() {
					t.Fatal("response-header timeout must be retryable")
				}
				if !retryableError(err) {
					t.Fatal("retryableError(response-header timeout) = false, want true")
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("error = %v, want context deadline cause", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := requireError(t, tc.err)
			tc.check(t, tc.err, e)
		})
	}
}
