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
	cyberPolicyDefaultRetry := 60 * time.Second
	serverRetryAfter := 90 * time.Second
	wantServerRetryAfter := 90 * time.Second
	cases := []struct {
		name           string
		provider       string
		message        string
		raw            any
		retryAfter     *time.Duration
		wantType       any
		wantKind       ErrorKind
		wantRetryable  bool
		wantErrorCode  string
		wantRetryAfter *time.Duration
		wantContains   string
	}{
		{
			name:          "cyber_policy_violation is retryable",
			provider:      "openai",
			message:       "flagged by cyber policy",
			raw:           cyberPolicyRaw,
			wantType:      &accessDeniedError{},
			wantKind:      KindAccessDenied,
			wantRetryable: true,
			wantErrorCode: "cyber_policy_violation",
		},
		{
			name:           "cyber_policy_violation defaults retry-after to 60s",
			provider:       "openai",
			message:        "flagged",
			raw:            cyberPolicyRaw,
			wantType:       &accessDeniedError{},
			wantKind:       KindAccessDenied,
			wantRetryable:  true,
			wantRetryAfter: &cyberPolicyDefaultRetry,
		},
		{
			name:           "cyber_policy_violation respects server retry-after",
			provider:       "openai",
			message:        "flagged",
			raw:            cyberPolicyRaw,
			retryAfter:     &serverRetryAfter,
			wantType:       &accessDeniedError{},
			wantKind:       KindAccessDenied,
			wantRetryable:  true,
			wantRetryAfter: &wantServerRetryAfter,
		},
		{
			name:     "regular 403 is not retryable",
			provider: "openai",
			message:  "access denied",
			wantType: &accessDeniedError{},
			wantKind: KindAccessDenied,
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
			wantType: &accessDeniedError{},
			wantKind: KindAccessDenied,
		},
		{
			// The real captured Kimi billing-cycle 403 body (session
			// 0341i3MDP7PKYfPqGhqPWO) must classify as quota-exceeded, not
			// access-denied, so orchestrators stop re-dispatching delegate
			// waves into a spent quota.
			name:         "usage limit 403 is quota exceeded",
			provider:     "kimi-anthropic",
			message:      "messages.create failed",
			raw:          rawBody(t, kimiBillingCycle403Body),
			wantType:     &quotaExceededError{},
			wantKind:     KindQuotaExceeded,
			wantContains: "usage limit for this billing cycle",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ErrorFromHTTPStatus(tc.provider, 403, tc.message, tc.raw, tc.retryAfter)
			e := requireError(t, err)
			if got, want := reflect.TypeOf(err), reflect.TypeOf(tc.wantType); got != want {
				t.Fatalf("got %v, want %v", got, want)
			}
			if got := Kind(err); got != tc.wantKind {
				t.Errorf("Kind = %v, want %v", got, tc.wantKind)
			}
			if e.Retryable() != tc.wantRetryable {
				t.Errorf("Retryable = %t, want %t", e.Retryable(), tc.wantRetryable)
			}
			if got := e.StatusCode(); got != 403 {
				t.Errorf("StatusCode = %d, want 403 preserved", got)
			}
			if tc.wantErrorCode != "" && e.ErrorCode() != tc.wantErrorCode {
				t.Fatalf("ErrorCode() = %q, want %q", e.ErrorCode(), tc.wantErrorCode)
			}
			if tc.wantRetryAfter != nil {
				ra := e.RetryAfter()
				if ra == nil {
					t.Fatal("RetryAfter() = nil, want the configured delay")
				}
				if *ra != *tc.wantRetryAfter {
					t.Fatalf("RetryAfter() = %v, want %v", *ra, *tc.wantRetryAfter)
				}
			}
			if tc.wantContains != "" && !strings.Contains(err.Error(), tc.wantContains) {
				t.Errorf("message = %q, want it to contain %q", err.Error(), tc.wantContains)
			}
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
		{name: "code on HTTP error", provider: "openai", status: 404, message: "not found", raw: map[string]any{"error": map[string]any{"code": "model_not_found"}}, want: "model_not_found"},
		{name: "falls back to type", provider: "anthropic", status: 400, message: "bad request", raw: map[string]any{"error": map[string]any{"type": "invalid_request_error"}}, want: "invalid_request_error"},
		{name: "empty when no raw", provider: "openai", status: 500, message: "server error", want: ""},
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
		name        string
		err         error
		wantCause   error
		unwrapCheck bool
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
			wantCause: serverCause,
		},
		{
			name: "non-HTTP abort error chain",
			err: &AbortError{nonHTTPBaseError{
				message: "aborted",
				cause:   abortCause,
			}},
			wantCause: abortCause,
		},
		{
			name:        "configuration error exposes cause",
			err:         &ConfigurationError{Message: "bad config", Cause: configCause},
			wantCause:   configCause,
			unwrapCheck: true,
		},
		{
			name:        "configuration error without cause",
			err:         &ConfigurationError{Message: "no cause"},
			unwrapCheck: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unwrapCheck {
				got := errors.Unwrap(tc.err)
				if tc.wantCause == nil {
					if got != nil {
						t.Fatalf("Unwrap() = %v, want nil", got)
					}
				} else if !errors.Is(got, tc.wantCause) {
					t.Fatalf("Unwrap() = %v, want %v", got, tc.wantCause)
				}
			}
			if tc.wantCause != nil && !errors.Is(tc.err, tc.wantCause) {
				t.Fatal("errors.Is should find cause through Unwrap")
			}
		})
	}
}

// TestErrorConstructors pins the non-HTTP constructors' retryability, status,
// attribution, and cause chain.
func TestErrorConstructors(t *testing.T) {
	t.Parallel()
	refused := errors.New(`oauth2: "invalid_grant" "Token has been expired or revoked."`)
	retryableClass := ErrorClassRetryable
	cases := []struct {
		name         string
		err          error
		wantKind     ErrorKind
		wantClass    *ErrorClass
		wantRetry    bool
		wantProvider string
		wantCause    error
	}{
		{
			name:         "request timeout is retryable",
			err:          NewRequestTimeoutError("openai", `Post "https://api.openai.com/v1/responses": context deadline exceeded`, nil),
			wantKind:     KindTimeout,
			wantRetry:    true,
			wantProvider: "openai",
		},
		{
			name:         "authentication error is not retryable",
			err:          NewAuthenticationError("vertex", `instance "vertex": application-default credentials were refused (invalid_grant)`, refused),
			wantKind:     KindAuthentication,
			wantProvider: "vertex",
			wantCause:    refused,
		},
		{
			name:         "response header timeout is retryable",
			err:          newResponseHeaderTimeoutError("openai", "timed out awaiting response headers", context.DeadlineExceeded),
			wantKind:     KindTimeout,
			wantClass:    &retryableClass,
			wantRetry:    true,
			wantProvider: "openai",
			wantCause:    context.DeadlineExceeded,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := requireError(t, tc.err)
			if got := Kind(tc.err); got != tc.wantKind {
				t.Fatalf("Kind() = %v, want %v", got, tc.wantKind)
			}
			if tc.wantClass != nil {
				if got := Classify(tc.err); got != *tc.wantClass {
					t.Fatalf("Classify() = %v, want %v", got, *tc.wantClass)
				}
			}
			if e.Retryable() != tc.wantRetry {
				t.Fatalf("Retryable() = %t, want %t", e.Retryable(), tc.wantRetry)
			}
			if got := retryableError(tc.err); got != tc.wantRetry {
				t.Fatalf("retryableError() = %t, want %t", got, tc.wantRetry)
			}
			if got := e.StatusCode(); got != 0 {
				t.Fatalf("StatusCode() = %d, want 0", got)
			}
			if got := providerOf(tc.err); got != tc.wantProvider {
				t.Fatalf("provider = %q, want %q", got, tc.wantProvider)
			}
			if tc.wantCause != nil && !errors.Is(tc.err, tc.wantCause) {
				t.Fatalf("cause %v not in error chain", tc.wantCause)
			}
		})
	}
}
