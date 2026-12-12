package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm/registry"
)

func TestParseRetryAfter_Seconds(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
	now := time.Date(2026, 2, 7, 0, 0, 0, 0, time.UTC)
	d := ParseRetryAfter("Sat, 07 Feb 2026 00:00:10 GMT", now)
	if d == nil || *d != 10*time.Second {
		t.Fatalf("got %v want 10s", d)
	}
}

func TestErrorFromHTTPStatus_MappingAndRetryable(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
	err := &ConfigurationError{Message: "no cause"}
	if got := errors.Unwrap(err); got != nil {
		t.Fatalf("Unwrap() = %v, want nil", got)
	}
}

func TestConfigurationError_ErrorCode_Raw(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
	err := ErrorFromHTTPStatus("openai", 400, "invalid key supplied", nil, nil)
	if Kind(err) != KindAuthentication {
		t.Fatalf("Kind(invalid key) = %v, want authentication", Kind(err))
	}
}

// A non-HTTP error always renders some text, names its provider when it has
// one, and is exactly the caller's message when it has none.
func TestNonHTTPBaseErrorMessage(t *testing.T) {
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
	// Not parallel: FuzzRootScenarioReplay calls this test directly with a shared t.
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
