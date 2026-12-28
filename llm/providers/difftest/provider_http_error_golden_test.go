package difftest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/internal/transporttest"
	"primeradiant.com/evener/llm/providers/anthropic"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

// goldenWant is the complete error observation a row pins for one provider.
// DelaySet distinguishes a nil RetryAfter from a non-nil zero duration. Cause
// records the wrapper/cause chain: the three controls return their classified
// error directly, while Google rewrites the provider by copying the error (and
// the derived regional Vertex 404 wraps that copy in a ConfigurationError).
type goldenWant struct {
	Kind      llm.ErrorKind `json:",omitempty"`
	Declared  llm.ErrorKind `json:",omitempty"`
	Retryable bool          `json:",omitempty"`
	DelaySet  bool          `json:",omitempty"`
	Delay     time.Duration `json:",omitempty"`
	Status    int           `json:",omitempty"`
	Provider  string        `json:",omitempty"`
	Protocol  string        `json:",omitempty"`
	Code      string        `json:",omitempty"`
	Rejected  string        `json:",omitempty"`
	Hint      bool          `json:",omitempty"`
	ResetAt   string        `json:",omitempty"`
	Image     bool          `json:",omitempty"`
	Config    bool          `json:",omitempty"`
	Cause     *goldenWant   `json:",omitempty"`
}

type goldenCase struct {
	name    string
	status  int
	headers map[string]string
	body    string
	// googleRes overrides the resolved Google instance configuration for the
	// Vertex location rows. The other three protocols keep resolvedFor's
	// baseline.
	googleRes func(*registry.Resolved)
	// want is the fixed expectation for each control protocol (Anthropic,
	// Responses, Chat Completions). The test stamps the target instance and
	// protocol onto it.
	want goldenWant
	// google, when set, turns the stamped control expectation into Google's
	// expectation. Nil means Google returns the copied control error.
	google func(goldenWant) goldenWant
}

type goldenTarget struct {
	protocol string
	instance string
}

type goldenOperation struct {
	name string
	run  func(context.Context, goldenProtocol, llm.Request, registry.Resolved) error
}

type goldenProtocol interface {
	Complete(context.Context, llm.Request, registry.Resolved) (llm.Response, error)
	Stream(context.Context, llm.Request, registry.Resolved) (llm.Stream, error)
}

func newGoldenProtocol(protocol string, client *http.Client) goldenProtocol {
	switch protocol {
	case registry.ProtocolAnthropic:
		return &anthropic.Protocol{Client: client}
	case registry.ProtocolOpenAIResponses:
		return &responses.Protocol{Client: client}
	case registry.ProtocolOpenAIChat:
		return &chatcompletions.Protocol{Client: client}
	case registry.ProtocolGoogle:
		return &google.Protocol{Client: client}
	default:
		panic("unknown protocol " + protocol)
	}
}

var goldenTargets = []goldenTarget{
	{protocol: registry.ProtocolAnthropic, instance: "anthropic-instance"},
	{protocol: registry.ProtocolOpenAIResponses, instance: "responses-instance"},
	{protocol: registry.ProtocolOpenAIChat, instance: "chat-instance"},
	{protocol: registry.ProtocolGoogle, instance: "google-instance"},
}

var goldenOperations = []goldenOperation{
	{name: "complete", run: func(ctx context.Context, p goldenProtocol, req llm.Request, res registry.Resolved) error {
		_, err := p.Complete(ctx, req, res)
		return err
	}},
	{name: "stream", run: func(ctx context.Context, p goldenProtocol, req llm.Request, res registry.Resolved) error {
		_, err := p.Stream(ctx, req, res)
		return err
	}},
}

// TestProviderHTTPErrorGolden pins the pre-classification outcome of fixed
// non-2xx responses across all four protocol implementations for both
// Complete and failed stream opening. It runs in a synctest bubble so the fake
// clock stands at 2000-01-01T00:00:00Z and delay parsing is deterministic, and
// uses an in-memory HTTP transport with no sockets or provider credentials.
func TestProviderHTTPErrorGolden(t *testing.T) {
	t.Parallel()
	req := llm.Request{Model: "test-model", Messages: []llm.Message{llm.User("hello")}}
	for _, tc := range goldenCases {
		t.Run(tc.name, func(t *testing.T) {
			wantRaw := goldenRawBody(tc.body)
			for _, target := range goldenTargets {
				t.Run(target.protocol, func(t *testing.T) {
					for _, op := range goldenOperations {
						t.Run(op.name, func(t *testing.T) {
							synctest.Test(t, func(t *testing.T) {
								assertGoldenCase(t, tc, target, op, req, wantRaw)
							})
						})
					}
				})
			}
		})
	}
}

func assertGoldenCase(t *testing.T, tc goldenCase, target goldenTarget, op goldenOperation, req llm.Request, wantRaw string) {
	t.Helper()
	body := []byte(tc.body)
	headers := make(http.Header)
	for key, value := range tc.headers {
		headers.Set(key, value)
	}
	if headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", "application/json")
	}
	client := &http.Client{Transport: transporttest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: tc.status,
			Status:     fmt.Sprintf("%d %s", tc.status, http.StatusText(tc.status)),
			Header:     headers.Clone(),
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    r,
		}, nil
	})}
	res := resolvedFor(target.protocol, "http://provider.test")
	res.Instance = target.instance
	if tc.googleRes != nil && target.protocol == registry.ProtocolGoogle {
		tc.googleRes(&res)
	}

	sink := &transporttest.CaptureSink{}
	ctx := llm.WithAPIAttemptSink(
		llm.WithAPIAttemptGroup(context.Background(), llm.NewAPIAttemptGroup(identifier.MustNewAgentCallID())),
		sink,
	)
	err := op.run(ctx, newGoldenProtocol(target.protocol, client), req, res)
	llm.WaitForPriorAPIAttempts(ctx)
	if err == nil {
		t.Fatal("error = nil, want classified non-2xx error")
	}

	attempts := sink.Records()
	if len(attempts) != 1 {
		t.Fatalf("recorded attempts = %d, want 1", len(attempts))
	}
	if attempts[0].Response == nil || attempts[0].Response.StatusCode == nil {
		t.Fatalf("recorded attempt has no wire status: %+v", attempts[0].Response)
	}
	if got := *attempts[0].Response.StatusCode; got != tc.status {
		t.Fatalf("recorded attempt wire status = %d, want %d", got, tc.status)
	}

	want := expectedGolden(tc, target)
	got := observeGoldenError(err)
	if !reflect.DeepEqual(got, &want) {
		t.Fatalf("error observation mismatch\nwant: %s\ngot:  %s", goldenJSON(&want), goldenJSON(got))
	}
	assertGoldenRaw(t, err, &want, wantRaw)
}

func expectedGolden(tc goldenCase, target goldenTarget) goldenWant {
	want := tc.want
	want.Provider = target.instance
	want.Protocol = target.protocol
	if target.protocol != registry.ProtocolGoogle {
		return want
	}
	if tc.google != nil {
		return tc.google(want)
	}
	return googleCopy(want)
}

// googleCopy expects the copy llm.RewriteErrorProvider leaves around an
// ordinary Google classification: the outer copy and its cause carry the same
// fields and resolved instance.
func googleCopy(want goldenWant) goldenWant {
	inner := want
	want.Cause = &inner
	return want
}

// googleRemap expects Google's ErrorFromHTTPStatus construction followed by the
// provider rewrite: the cause is the pre-rewrite error naming the wire provider
// "google" and carrying no protocol stamp, and the outer copy keeps that empty
// protocol stamp while naming the resolved instance.
func googleRemap(want goldenWant) goldenWant {
	inner := want
	inner.Provider = "google"
	inner.Protocol = ""
	want.Cause = &inner
	want.Protocol = ""
	return want
}

// googleRegionalWrapper expects the derived regional Vertex 404 remedy: an
// outer ConfigurationError whose declared kind is unknown, wrapping Google's
// provider-rewritten 404 copy and its original cause.
func googleRegionalWrapper(inner goldenWant) goldenWant {
	original := inner
	copied := inner
	copied.Cause = &original
	return goldenWant{
		Kind:     inner.Kind,
		Declared: llm.KindUnknown,
		Status:   0,
		Provider: inner.Provider,
		Protocol: inner.Protocol,
		Config:   true,
		Cause:    &copied,
	}
}

func observeGoldenError(err error) *goldenWant {
	if err == nil {
		return nil
	}
	obs := &goldenWant{
		Kind:     llm.Kind(err),
		Declared: llm.DeclaredKind(err),
		Protocol: llm.ErrorProtocol(err),
		Rejected: llm.RejectedParameter(err),
		Hint:     llm.ErrorHint(err) != "",
		Image:    llm.IsImageNormalizationError(err),
	}
	if le, ok := err.(llm.Error); ok {
		obs.Retryable = le.Retryable()
		obs.Status = le.StatusCode()
		obs.Provider = le.Provider()
		obs.Code = le.ErrorCode()
		if delay := le.RetryAfter(); delay != nil {
			obs.DelaySet = true
			obs.Delay = *delay
		}
	}
	if reset, ok := llm.UsageLimitResetAt(err); ok {
		obs.ResetAt = reset.UTC().Format(time.RFC3339Nano)
	}
	_, obs.Config = err.(*llm.ConfigurationError)
	if cause := errors.Unwrap(err); cause != nil {
		obs.Cause = observeGoldenError(cause)
	}
	return obs
}

// goldenRawBody is the canonical JSON encoding of the raw object an error
// retains for the fixed synthetic body, which marshal as "null" when the body
// yields no decoded object.
func goldenRawBody(body string) string {
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil || raw == nil {
		return "null"
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func assertGoldenRaw(t *testing.T, err error, want *goldenWant, wantRaw string) {
	t.Helper()
	for layer := 0; err != nil; layer++ {
		if want == nil {
			t.Fatalf("layer %d (%T): error chain has an unexpected extra cause", layer, err)
		}
		var raw any
		if le, ok := err.(llm.Error); ok {
			raw = le.Raw()
		}
		expected := wantRaw
		if want.Config {
			expected = "null"
		}
		encoded, merr := json.Marshal(raw)
		if merr != nil {
			t.Fatalf("layer %d: marshal Raw(): %v", layer, merr)
		}
		if string(encoded) != expected {
			t.Fatalf("layer %d: Raw() = %s, want %s", layer, encoded, expected)
		}
		err = errors.Unwrap(err)
		want = want.Cause
	}
	if want != nil {
		t.Fatalf("error chain ended before expected cause %s", goldenJSON(want))
	}
}

func goldenJSON(v any) string {
	encoded, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	return string(encoded)
}

func rpcBody(status int, rpcStatus, message string) string {
	return fmt.Sprintf(`{"error":{"code":%d,"message":%q,"status":%q}}`, status, message, rpcStatus)
}

func zeroQuotaRPCBody(status int) string {
	return fmt.Sprintf(`{"error":{"code":%d,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaValue":"0"}]}]}}`, status)
}

const (
	googleZeroQuota429Body = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaValue":"0"}]}]}}`
	googleQuotaNonzeroBody = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_paid_tier_requests","quotaId":"GenerateRequestsPerMinutePerProjectPerModel","quotaValue":"60"}]}]}}`
	googleQuotaMissingBody = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_requests","quotaId":"GenerateRequestsPerMinutePerProjectPerModel"}]}]}}`
	googleQuotaMixedBody   = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaValue":"0"},{"quotaValue":"60"}]}]}}`
	kimiBillingCycleBody   = `{"error":{"type":"permission_error","message":"You've reached your usage limit for this billing cycle. Your quota will be refreshed in the next cycle. To continue now, purchase extra usage or upgrade your plan: https://www.kimi.com/code/#pricing"},"type":"error"}`
)

var retryAfter7 = map[string]string{"Retry-After": "7"}

var goldenCases = []goldenCase{
	// throttle
	{
		name:   "throttle_plain_429",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"type":"rate_limit_exceeded","message":"Slow down"}}`,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429, Code: "rate_limit_exceeded"},
	},
	{
		name:    "throttle_429_retry_after_7",
		status:  http.StatusTooManyRequests,
		headers: retryAfter7,
		body:    `{"error":{"type":"rate_limit_exceeded","message":"Slow down"}}`,
		want:    goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 7 * time.Second, Status: 429, Code: "rate_limit_exceeded"},
	},
	{
		name:   "throttle_resource_exhausted_alone",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},
	{
		name:   "throttle_vague_quota_advice",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"message":"Please check your quota soon; slow down"}}`,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},
	{
		name:   "throttle_quota_missing_values",
		status: http.StatusTooManyRequests,
		body:   googleQuotaMissingBody,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},
	{
		name:   "throttle_quota_nonzero_value",
		status: http.StatusTooManyRequests,
		body:   googleQuotaNonzeroBody,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},
	{
		name:   "throttle_quota_mixed_zero_nonzero",
		status: http.StatusTooManyRequests,
		body:   googleQuotaMixedBody,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},

	// allowance
	{
		name:   "allowance_usage_limit_reached",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 429, Code: "usage_limit_reached"},
	},
	{
		name:    "allowance_usage_limit_reached_retry_after_7",
		status:  http.StatusTooManyRequests,
		headers: retryAfter7,
		body:    `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`,
		want:    goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, DelaySet: true, Delay: 7 * time.Second, Status: 429, Code: "usage_limit_reached"},
	},
	{
		name:   "allowance_insufficient_quota",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 429, Code: "insufficient_quota"},
	},
	{
		name:   "allowance_spent_quota_phrasing",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"message":"You exceeded your current quota, please check your plan and billing details."}}`,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 429},
	},
	{
		name:   "allowance_rolling_reset_precedence",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"type":"usage_limit_reached","message":"You exceeded your current quota, please check your plan and billing details.","resets_at":1785258150,"resets_in_seconds":320387}}`,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 429, Code: "usage_limit_reached", ResetAt: "2026-07-28T17:02:30Z"},
	},
	{
		name:   "allowance_rolling_resets_in_seconds",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":3600}}`,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 429, Code: "usage_limit_reached", ResetAt: "2000-01-01T01:00:00Z"},
	},
	{
		name:   "allowance_google_zero_quota",
		status: http.StatusTooManyRequests,
		body:   googleZeroQuota429Body,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 429},
	},
	{
		name:    "allowance_google_zero_quota_retry_after_7",
		status:  http.StatusTooManyRequests,
		headers: retryAfter7,
		body:    googleZeroQuota429Body,
		want:    goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, DelaySet: true, Delay: 7 * time.Second, Status: 429},
	},

	// server
	{
		name:   "server_500_empty",
		status: http.StatusInternalServerError,
		body:   "",
		want:   goldenWant{Kind: llm.KindServer, Declared: llm.KindServer, Retryable: true, Status: 500},
	},
	{
		name:   "server_502_plain_text",
		status: http.StatusBadGateway,
		body:   "bad gateway",
		want:   goldenWant{Kind: llm.KindServer, Declared: llm.KindServer, Retryable: true, Status: 502},
	},
	{
		name:    "server_503_retry_after_7",
		status:  http.StatusServiceUnavailable,
		headers: retryAfter7,
		body:    "",
		want:    goldenWant{Kind: llm.KindServer, Declared: llm.KindServer, Retryable: true, DelaySet: true, Delay: 7 * time.Second, Status: 503},
	},
	{
		name:   "server_504_malformed",
		status: http.StatusGatewayTimeout,
		body:   `{"error":`,
		want:   goldenWant{Kind: llm.KindServer, Declared: llm.KindServer, Retryable: true, Status: 504},
	},
	{
		name:   "server_529",
		status: 529,
		body:   `{"error":{"message":"Overloaded"}}`,
		want:   goldenWant{Kind: llm.KindUnknown, Declared: llm.KindUnknown, Retryable: true, Status: 529},
	},

	// access
	{
		name:   "access_402",
		status: http.StatusPaymentRequired,
		body:   `{"error":{"message":"You have exceeded your monthly quota"}}`,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 402},
	},
	{
		name:    "access_402_retry_after_7",
		status:  http.StatusPaymentRequired,
		headers: retryAfter7,
		body:    `{"error":{"message":"You have exceeded your monthly quota"}}`,
		want:    goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, DelaySet: true, Delay: 7 * time.Second, Status: 402},
	},
	{
		name:   "access_403_plain",
		status: http.StatusForbidden,
		body:   "",
		want:   goldenWant{Kind: llm.KindAccessDenied, Declared: llm.KindAccessDenied, Status: 403},
	},
	{
		name:   "access_403_usage_limit",
		status: http.StatusForbidden,
		body:   kimiBillingCycleBody,
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 403, Code: "permission_error"},
	},
	{
		name:   "access_403_cyber_policy",
		status: http.StatusForbidden,
		body:   `{"error":{"code":"cyber_policy_violation","message":"Blocked by policy"}}`,
		want:   goldenWant{Kind: llm.KindAccessDenied, Declared: llm.KindAccessDenied, Retryable: true, DelaySet: true, Delay: 60 * time.Second, Status: 403, Code: "cyber_policy_violation"},
	},
	{
		name:    "access_403_cyber_policy_retry_after_7",
		status:  http.StatusForbidden,
		headers: retryAfter7,
		body:    `{"error":{"code":"cyber_policy_violation","message":"Blocked by policy"}}`,
		want:    goldenWant{Kind: llm.KindAccessDenied, Declared: llm.KindAccessDenied, Retryable: true, DelaySet: true, Delay: 7 * time.Second, Status: 403, Code: "cyber_policy_violation"},
	},
	{
		name:    "access_403_retry_after_7",
		status:  http.StatusForbidden,
		headers: retryAfter7,
		body:    "",
		want:    goldenWant{Kind: llm.KindAccessDenied, Declared: llm.KindAccessDenied, DelaySet: true, Delay: 7 * time.Second, Status: 403},
	},

	// context
	{
		name:   "context_413_parameter",
		status: http.StatusRequestEntityTooLarge,
		body:   `{"error":{"code":"unknown_parameter","param":"temperature","message":"Unknown parameter: 'temperature'"}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 413, Code: "unknown_parameter", Rejected: "temperature"},
	},
	{
		name:   "context_code_length_exceeded_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"code":"context_length_exceeded","message":"Request too long"}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 400, Code: "context_length_exceeded"},
	},
	{
		name:   "context_request_too_large_422",
		status: http.StatusUnprocessableEntity,
		body:   `{"error":{"code":"request_too_large","message":"Payload too large"}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 422, Code: "request_too_large"},
	},
	{
		name:   "context_message_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"message":"This model's maximum context length is 8192 tokens."}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 400},
	},
	{
		name:   "context_message_422",
		status: http.StatusUnprocessableEntity,
		body:   `{"error":{"message":"prompt is too long"}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 422},
	},
	{
		name:    "context_413_retry_after_7",
		status:  http.StatusRequestEntityTooLarge,
		headers: retryAfter7,
		body:    `{"error":{"message":"Payload too large"}}`,
		want:    goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, DelaySet: true, Delay: 7 * time.Second, Status: 413},
	},

	// invalid
	{
		name:   "invalid_400_plain",
		status: http.StatusBadRequest,
		body:   `{"error":{"message":"Invalid request"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "invalid_422_plain",
		status: http.StatusUnprocessableEntity,
		body:   `{"error":{"message":"Unprocessable"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 422},
	},
	{
		name:   "invalid_unknown_parameter",
		status: http.StatusBadRequest,
		body:   `{"error":{"code":"unknown_parameter","param":"temperature","message":"Unknown parameter: 'temperature'"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400, Code: "unknown_parameter", Rejected: "temperature", Hint: true},
	},
	{
		name:   "invalid_unsupported_parameter",
		status: http.StatusUnprocessableEntity,
		body:   `{"error":{"code":"unsupported_parameter","param":"temperature","message":"Unsupported parameter: 'temperature'"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 422, Code: "unsupported_parameter", Rejected: "temperature", Hint: true},
	},
	{
		name:   "invalid_message_parameter",
		status: http.StatusBadRequest,
		body:   `{"error":{"message":"Unrecognized request argument supplied: temperature"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400, Rejected: "temperature", Hint: true},
	},

	// image
	{
		name:   "image_json_mixed_case_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"message":"IMAGE NORMALIZATION FAILED: corrupt image"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400, Image: true},
	},
	{
		name:   "image_plain_text_422",
		status: http.StatusUnprocessableEntity,
		body:   `"Image Normalization Failed"`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 422, Image: true},
	},
	{
		name:    "image_json_400_retry_after_7",
		status:  http.StatusBadRequest,
		headers: retryAfter7,
		body:    `{"error":{"message":"image normalization failed"}}`,
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 400, Image: true},
	},
	{
		name:   "image_contrast_ordinary_invalid_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"message":"invalid image format"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "image_contrast_413",
		status: http.StatusRequestEntityTooLarge,
		body:   `{"error":{"message":"Image normalization failed: too large"}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 413},
	},
	{
		name:   "image_contrast_500",
		status: http.StatusInternalServerError,
		body:   `{"error":{"message":"Image normalization failed"}}`,
		want:   goldenWant{Kind: llm.KindServer, Declared: llm.KindServer, Retryable: true, Status: 500},
	},

	// delay
	{
		name:   "delay_absent",
		status: http.StatusTooManyRequests,
		body:   `{"error":{"message":"Slow down"}}`,
		want:   goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},
	{
		name:    "delay_zero",
		status:  http.StatusTooManyRequests,
		headers: map[string]string{"Retry-After": "0"},
		body:    `{"error":{"message":"Slow down"}}`,
		want:    goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 0, Status: 429},
	},
	{
		name:    "delay_positive",
		status:  http.StatusTooManyRequests,
		headers: retryAfter7,
		body:    `{"error":{"message":"Slow down"}}`,
		want:    goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 7 * time.Second, Status: 429},
	},
	{
		name:    "delay_oversized_seconds",
		status:  http.StatusTooManyRequests,
		headers: map[string]string{"Retry-After": "9223372037"},
		body:    `{"error":{"message":"Slow down"}}`,
		want:    goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: time.Duration(1<<63 - 1), Status: 429},
	},
	{
		name:    "delay_future_http_date",
		status:  http.StatusTooManyRequests,
		headers: map[string]string{"Retry-After": "Sat, 01 Jan 2000 00:00:07 GMT"},
		body:    `{"error":{"message":"Slow down"}}`,
		want:    goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 7 * time.Second, Status: 429},
	},
	{
		name:    "delay_past_http_date",
		status:  http.StatusTooManyRequests,
		headers: map[string]string{"Retry-After": "Fri, 31 Dec 1999 23:59:55 GMT"},
		body:    `{"error":{"message":"Slow down"}}`,
		want:    goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 0, Status: 429},
	},
	{
		name:   "delay_invalid_with_expired_reset",
		status: http.StatusTooManyRequests,
		headers: map[string]string{
			"Retry-After":                "not-a-date",
			"x-ratelimit-reset-requests": "1999-12-31T23:59:00Z",
		},
		body: `{"error":{"message":"Slow down"}}`,
		want: goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, Status: 429},
	},
	{
		name:   "delay_invalid_with_valid_reset_requests",
		status: http.StatusTooManyRequests,
		headers: map[string]string{
			"Retry-After":                "not-a-date",
			"x-ratelimit-reset-requests": "2000-01-01T00:00:11Z",
		},
		body: `{"error":{"message":"Slow down"}}`,
		want: goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 11 * time.Second, Status: 429},
	},
	{
		name:   "delay_reset_tokens_when_requests_blank",
		status: http.StatusTooManyRequests,
		headers: map[string]string{
			"x-ratelimit-reset-tokens": "2000-01-01T00:00:23Z",
		},
		body: `{"error":{"message":"Slow down"}}`,
		want: goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 23 * time.Second, Status: 429},
	},
	{
		name:   "delay_competing_reset_headers",
		status: http.StatusTooManyRequests,
		headers: map[string]string{
			"x-ratelimit-reset-requests": "2000-01-01T00:00:11Z",
			"x-ratelimit-reset-tokens":   "2000-01-01T00:00:23Z",
		},
		body: `{"error":{"message":"Slow down"}}`,
		want: goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 11 * time.Second, Status: 429},
	},
	{
		name:   "delay_retry_after_beats_reset",
		status: http.StatusTooManyRequests,
		headers: map[string]string{
			"Retry-After":                "7",
			"x-ratelimit-reset-requests": "2000-01-01T00:00:11Z",
			"x-ratelimit-reset-tokens":   "2000-01-01T00:00:23Z",
		},
		body: `{"error":{"message":"Slow down"}}`,
		want: goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 7 * time.Second, Status: 429},
	},
	{
		name:   "delay_zero_retry_after_beats_reset",
		status: http.StatusTooManyRequests,
		headers: map[string]string{
			"Retry-After":                "0",
			"x-ratelimit-reset-requests": "2000-01-01T00:00:11Z",
		},
		body: `{"error":{"message":"Slow down"}}`,
		want: goldenWant{Kind: llm.KindRateLimit, Declared: llm.KindRateLimit, Retryable: true, DelaySet: true, Delay: 0, Status: 429},
	},

	// rpc: each mapped name on 400 and 422, with and without Retry-After.
	{
		name:   "rpc_resource_exhausted_400",
		status: http.StatusBadRequest,
		body:   rpcBody(400, "RESOURCE_EXHAUSTED", "Resource has been exhausted (e.g. check quota)."),
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindRateLimit
			base.Declared = llm.KindRateLimit
			base.Retryable = true
			base.Status = 429
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_resource_exhausted_400_retry_after_7",
		status:  http.StatusBadRequest,
		headers: retryAfter7,
		body:    rpcBody(400, "RESOURCE_EXHAUSTED", "Resource has been exhausted (e.g. check quota)."),
		want:    goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, DelaySet: true, Delay: 7 * time.Second, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindRateLimit
			base.Declared = llm.KindRateLimit
			base.Retryable = true
			base.Status = 429
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_resource_exhausted_422",
		status: http.StatusUnprocessableEntity,
		body:   rpcBody(422, "RESOURCE_EXHAUSTED", "Resource has been exhausted (e.g. check quota)."),
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindRateLimit
			base.Declared = llm.KindRateLimit
			base.Retryable = true
			base.Status = 429
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_resource_exhausted_422_retry_after_7",
		status:  http.StatusUnprocessableEntity,
		headers: retryAfter7,
		body:    rpcBody(422, "RESOURCE_EXHAUSTED", "Resource has been exhausted (e.g. check quota)."),
		want:    goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, DelaySet: true, Delay: 7 * time.Second, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindRateLimit
			base.Declared = llm.KindRateLimit
			base.Retryable = true
			base.Status = 429
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_deadline_exceeded_400",
		status: http.StatusBadRequest,
		body:   rpcBody(400, "DEADLINE_EXCEEDED", "Deadline exceeded"),
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindTimeout
			base.Declared = llm.KindTimeout
			base.Retryable = true
			base.Status = 408
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_deadline_exceeded_400_retry_after_7",
		status:  http.StatusBadRequest,
		headers: retryAfter7,
		body:    rpcBody(400, "DEADLINE_EXCEEDED", "Deadline exceeded"),
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindTimeout
			base.Declared = llm.KindTimeout
			base.Retryable = true
			base.Status = 408
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_deadline_exceeded_422",
		status: http.StatusUnprocessableEntity,
		body:   rpcBody(422, "DEADLINE_EXCEEDED", "Deadline exceeded"),
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindTimeout
			base.Declared = llm.KindTimeout
			base.Retryable = true
			base.Status = 408
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_deadline_exceeded_422_retry_after_7",
		status:  http.StatusUnprocessableEntity,
		headers: retryAfter7,
		body:    rpcBody(422, "DEADLINE_EXCEEDED", "Deadline exceeded"),
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindTimeout
			base.Declared = llm.KindTimeout
			base.Retryable = true
			base.Status = 408
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_unavailable_400",
		status: http.StatusBadRequest,
		body:   rpcBody(400, "UNAVAILABLE", "Service unavailable"),
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_unavailable_400_retry_after_7",
		status:  http.StatusBadRequest,
		headers: retryAfter7,
		body:    rpcBody(400, "UNAVAILABLE", "Service unavailable"),
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_unavailable_422",
		status: http.StatusUnprocessableEntity,
		body:   rpcBody(422, "UNAVAILABLE", "Service unavailable"),
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_unavailable_422_retry_after_7",
		status:  http.StatusUnprocessableEntity,
		headers: retryAfter7,
		body:    rpcBody(422, "UNAVAILABLE", "Service unavailable"),
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_internal_400",
		status: http.StatusBadRequest,
		body:   rpcBody(400, "INTERNAL", "Internal error"),
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_internal_400_retry_after_7",
		status:  http.StatusBadRequest,
		headers: retryAfter7,
		body:    rpcBody(400, "INTERNAL", "Internal error"),
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_internal_422",
		status: http.StatusUnprocessableEntity,
		body:   rpcBody(422, "INTERNAL", "Internal error"),
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_internal_422_retry_after_7",
		status:  http.StatusUnprocessableEntity,
		headers: retryAfter7,
		body:    rpcBody(422, "INTERNAL", "Internal error"),
		want:    goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, DelaySet: true, Delay: 7 * time.Second, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_resource_exhausted_zero_400",
		status: http.StatusBadRequest,
		body:   zeroQuotaRPCBody(400),
		want:   goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, Status: 400},
		google: func(base goldenWant) goldenWant {
			base.Status = 429
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_resource_exhausted_zero_422_retry_after_7",
		status:  http.StatusUnprocessableEntity,
		headers: retryAfter7,
		body:    zeroQuotaRPCBody(422),
		want:    goldenWant{Kind: llm.KindQuotaExceeded, Declared: llm.KindQuotaExceeded, DelaySet: true, Delay: 7 * time.Second, Status: 422},
		google: func(base goldenWant) goldenWant {
			base.Status = 429
			return googleRemap(base)
		},
	},
	{
		name:   "rpc_unavailable_context_type_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"type":"context_length_exceeded","message":"context length exceeded","status":"UNAVAILABLE"}}`,
		want:   goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, Status: 400, Code: "context_length_exceeded"},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},
	{
		name:    "rpc_unavailable_context_type_422_retry_after_7",
		status:  http.StatusUnprocessableEntity,
		headers: retryAfter7,
		body:    `{"error":{"type":"context_length_exceeded","message":"context length exceeded","status":"UNAVAILABLE"}}`,
		want:    goldenWant{Kind: llm.KindContextLength, Declared: llm.KindContextLength, DelaySet: true, Delay: 7 * time.Second, Status: 422, Code: "context_length_exceeded"},
		google: func(base goldenWant) goldenWant {
			base.Kind = llm.KindServer
			base.Declared = llm.KindServer
			base.Retryable = true
			base.Status = 503
			return googleRemap(base)
		},
	},

	// fallback
	{
		name:   "fallback_unknown_rpc_name_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"code":400,"message":"Unknown failure","status":"NOT_A_STATUS"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "fallback_missing_status_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"code":400,"message":"Missing status"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "fallback_wrong_field_types_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"code":400,"message":"Wrong type","status":123}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "fallback_string_code_400",
		status: http.StatusBadRequest,
		body:   `{"error":{"code":"RESOURCE_EXHAUSTED","message":"Wrong code type","status":"RESOURCE_EXHAUSTED"}}`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400, Code: "RESOURCE_EXHAUSTED"},
	},
	{
		name:   "fallback_malformed_json_400",
		status: http.StatusBadRequest,
		body:   `{"error":`,
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "fallback_empty_body_400",
		status: http.StatusBadRequest,
		body:   "",
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "fallback_plain_text_400",
		status: http.StatusBadRequest,
		body:   "Bad Request",
		want:   goldenWant{Kind: llm.KindInvalidRequest, Declared: llm.KindInvalidRequest, Status: 400},
	},
	{
		name:   "fallback_rpc_name_on_404",
		status: http.StatusNotFound,
		body:   rpcBody(404, "RESOURCE_EXHAUSTED", "Not found"),
		want:   goldenWant{Kind: llm.KindNotFound, Declared: llm.KindNotFound, Status: 404},
	},
	{
		name:   "fallback_rpc_name_on_500",
		status: http.StatusInternalServerError,
		body:   rpcBody(500, "INTERNAL", "Internal"),
		want:   goldenWant{Kind: llm.KindServer, Declared: llm.KindServer, Retryable: true, Status: 500},
	},
	{
		name:   "fallback_vertex_regional_404",
		status: http.StatusNotFound,
		body:   `{"error":{"code":404,"message":"not found in us-central1"}}`,
		googleRes: func(res *registry.Resolved) {
			res.Transport.Preset = registry.PresetVertexGemini
			res.Transport.HostRule = registry.HostRuleVertexLocation
			res.Transport.BaseURL = "http://provider.test/v1/projects/p/locations/us-central1"
			res.Transport.Vars = map[string]string{"GOOGLE_VERTEX_LOCATION": "us-central1", "GOOGLE_VERTEX_PROJECT": "p"}
			res.HostDerivedByRule = true
		},
		want: goldenWant{Kind: llm.KindNotFound, Declared: llm.KindNotFound, Status: 404},
		google: func(base goldenWant) goldenWant {
			return googleRegionalWrapper(base)
		},
	},
	{
		name:   "fallback_vertex_global_404",
		status: http.StatusNotFound,
		body:   `{"error":{"code":404,"message":"not found"}}`,
		googleRes: func(res *registry.Resolved) {
			res.Transport.Preset = registry.PresetVertexGemini
			res.Transport.HostRule = registry.HostRuleVertexLocation
			res.Transport.BaseURL = "http://provider.test/v1/projects/p/locations/global"
			res.Transport.Vars = map[string]string{"GOOGLE_VERTEX_LOCATION": "global", "GOOGLE_VERTEX_PROJECT": "p"}
			res.HostDerivedByRule = true
		},
		want: goldenWant{Kind: llm.KindNotFound, Declared: llm.KindNotFound, Status: 404},
	},
	{
		name:   "fallback_vertex_explicit_host_404",
		status: http.StatusNotFound,
		body:   `{"error":{"code":404,"message":"not found in us-central1"}}`,
		googleRes: func(res *registry.Resolved) {
			res.Transport.HostRule = registry.HostRuleVertexLocation
			res.Transport.Vars = map[string]string{
				"GOOGLE_VERTEX_LOCATION": "us-central1",
				"GOOGLE_VERTEX_PROJECT":  "p",
				"GOOGLE_VERTEX_HOST":     "https://gw.example.test",
			}
		},
		want: goldenWant{Kind: llm.KindNotFound, Declared: llm.KindNotFound, Status: 404},
	},
}
