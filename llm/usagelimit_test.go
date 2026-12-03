package llm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

// rawBody decodes a provider error body the way the adapters do (UseNumber, so
// resets_at arrives as json.Number rather than float64).
func rawBody(t *testing.T, body string) map[string]any {
	t.Helper()
	var raw map[string]any
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		t.Fatalf("decode %q: %v", body, err)
	}
	return raw
}

// The exact body ChatGPT-backed Codex returns when a plan's usage limit is
// exhausted. A multi-day wall must not be retried as a transient rate limit.
const chatGPTUsageLimitBody = `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"pro","resets_at":1785258150,"eligible_promo":null,"resets_in_seconds":320387}}`

// The exact body captured from session 0341i3MDP7PKYfPqGhqPWO, provider
// instance kimi-anthropic-api, attempt at 2026-08-05T05:48:28Z, HTTP 403.
// error.type is "permission_error" — a generic Anthropic-API error type, not
// one of usageLimitCodes — and there is no resets_at/resets_in_seconds; only
// the message text names the billing-cycle limit.
const kimiBillingCycle403Body = `{"error":{"type":"permission_error","message":"You've reached your usage limit for this billing cycle. Your quota will be refreshed in the next cycle. To continue now, purchase extra usage or upgrade your plan: https://www.kimi.com/code/#pricing"},"type":"error"}`

func TestParseUsageLimit_MessageOnlyFallback(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, kimiBillingCycle403Body)
	limit, ok := parseUsageLimit(raw, time.Unix(1785000000, 0))
	if !ok {
		t.Fatal("parseUsageLimit reported no usage limit, want a message-only match")
	}
	if !limit.resetsAt.IsZero() {
		t.Fatalf("resetsAt = %v, want zero: the body carries no reset fields", limit.resetsAt)
	}
	if !strings.Contains(limit.message, "usage limit for this billing cycle") {
		t.Fatalf("message = %q, want it to contain %q", limit.message, "usage limit for this billing cycle")
	}
}

// Same error.type ("permission_error") but an unrelated message must not
// match — proves the substring match keys on the phrase, not the error type.
func TestParseUsageLimit_PermissionErrorWithoutUsageLimitPhraseDoesNotMatch(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, `{"error":{"type":"permission_error","message":"you do not have access to this resource"}}`)
	if _, ok := parseUsageLimit(raw, time.Unix(1785000000, 0)); ok {
		t.Fatal("parseUsageLimit matched an unrelated permission_error, want no match")
	}
}

func TestUsageLimit429IsQuotaExceededAndNotRetryable(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, chatGPTUsageLimitBody)
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)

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
		t.Error("Retryable = true, want false: a usage limit that resets in days must not be retried")
	}
	if got := le.StatusCode(); got != 429 {
		t.Errorf("StatusCode = %d, want 429 preserved", got)
	}
}

// Classify is the single authority the retry chain consults. Its status switch
// maps 429 to Retryable, so a non-retryable usage limit must be recognized
// ahead of that switch or the retry budget burns anyway.
func TestClassifyUsageLimitIsPermanent(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, chatGPTUsageLimitBody)
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify = %v, want ErrorClassPermanent", got)
	}
}

func TestUsageLimitDoesNotRetry(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, chatGPTUsageLimitBody)
	quotaErr := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)

	calls := 0
	_, err := Retry(t.Context(), DefaultRetryPolicy(), noSleep, func() float64 { return 0.5 }, func() (int, error) {
		calls++
		return 0, quotaErr
	})
	if err == nil {
		t.Fatal("Retry returned nil error")
	}
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1: a usage limit must fail on the first attempt", calls)
	}
}

// A plain 429 with no usage-limit marker is still a transient rate limit.
func TestPlainRateLimit429StaysRetryable(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, `{"error":{"type":"rate_limit_exceeded","message":"Slow down"}}`)
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)

	if _, ok := errors.AsType[*rateLimitError](err); !ok {
		t.Fatalf("got %T, want *rateLimitError", err)
	}
	if got := Kind(err); got != KindRateLimit {
		t.Errorf("Kind = %v, want KindRateLimit", got)
	}
	if got := Classify(err); got != ErrorClassRetryable {
		t.Errorf("Classify = %v, want ErrorClassRetryable", got)
	}
}

// OpenAI's standard-API billing wall uses error.code instead of error.type.
func TestInsufficientQuota429IsQuotaExceeded(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, `{"error":{"code":"insufficient_quota","message":"You exceeded your current quota"}}`)
	err := ErrorFromHTTPStatus("openai", 429, "chat.completions(stream) failed", raw, nil)

	if got := Kind(err); got != KindQuotaExceeded {
		t.Fatalf("Kind = %v, want KindQuotaExceeded", got)
	}
	if got := Classify(err); got != ErrorClassPermanent {
		t.Errorf("Classify = %v, want ErrorClassPermanent", got)
	}
}

func TestUsageLimitResetAt(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, chatGPTUsageLimitBody)
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)

	got, ok := UsageLimitResetAt(err)
	if !ok {
		t.Fatal("UsageLimitResetAt reported no reset time, want the parsed resets_at")
	}
	if want := time.Unix(1785258150, 0); !got.Equal(want) {
		t.Fatalf("UsageLimitResetAt = %v, want %v", got, want)
	}
}

func TestUsageLimitResetAtAbsentForOtherErrors(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		nil,
		errors.New("boom"),
		ErrorFromHTTPStatus("openai", 500, "server exploded", nil, nil),
		ErrorFromHTTPStatus("openai", 429, "slow down", nil, nil),
	} {
		if _, ok := UsageLimitResetAt(err); ok {
			t.Errorf("UsageLimitResetAt(%v) reported a reset time, want none", err)
		}
	}
}

// resets_in_seconds is the fallback when resets_at is missing, and is relative
// to the moment the response was received.
func TestUsageLimitFallsBackToResetsInSeconds(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","resets_in_seconds":3600}}`)
	now := time.Unix(1785000000, 0)

	limit, ok := parseUsageLimit(raw, now)
	if !ok {
		t.Fatal("parseUsageLimit reported no usage limit")
	}
	if want := now.Add(time.Hour); !limit.resetsAt.Equal(want) {
		t.Fatalf("resetsAt = %v, want %v", limit.resetsAt, want)
	}
}

// A usage limit with no reset information at all is still a usage limit: the
// classification must not depend on the provider volunteering a reset time.
func TestUsageLimitWithoutResetTime(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`)
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)

	if got := Kind(err); got != KindQuotaExceeded {
		t.Fatalf("Kind = %v, want KindQuotaExceeded", got)
	}
	if _, ok := UsageLimitResetAt(err); ok {
		t.Error("UsageLimitResetAt reported a reset time, want none")
	}
	if strings.Contains(err.Error(), "resets") {
		t.Errorf("message mentions a reset it does not know: %q", err.Error())
	}
}

// Nonsense reset values must not produce a bogus timestamp.
func TestUsageLimitIgnoresUnusableResetValues(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		body string
	}{
		{"zero resets_at", `{"error":{"type":"usage_limit_reached","resets_at":0}}`},
		{"negative resets_at", `{"error":{"type":"usage_limit_reached","resets_at":-5}}`},
		{"non-numeric resets_at", `{"error":{"type":"usage_limit_reached","resets_at":"soon"}}`},
		{"negative resets_in_seconds", `{"error":{"type":"usage_limit_reached","resets_in_seconds":-60}}`},
		{"absurd resets_in_seconds", `{"error":{"type":"usage_limit_reached","resets_in_seconds":1e20}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit, ok := parseUsageLimit(rawBody(t, tc.body), time.Unix(1785000000, 0))
			if !ok {
				t.Fatal("parseUsageLimit reported no usage limit, want one with no reset time")
			}
			if !limit.resetsAt.IsZero() {
				t.Fatalf("resetsAt = %v, want zero", limit.resetsAt)
			}
		})
	}
}

func TestFormatResetWindow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, time.July, 25, 0, 6, 0, 0, time.UTC)
	cases := []struct {
		name     string
		resetsAt time.Time
		want     string
	}{
		{"days and hours", now.Add(89*time.Hour + 56*time.Minute), "in 3d 17h"},
		{"hours and minutes", now.Add(2*time.Hour + 15*time.Minute), "in 2h 15m"},
		{"minutes only", now.Add(45 * time.Minute), "in 45m"},
		{"under a minute", now.Add(20 * time.Second), "in under a minute"},
		{"already elapsed", now.Add(-time.Hour), "now"},
		{"whole hours drop the zero minutes", now.Add(3 * time.Hour), "in 3h"},
		{"whole days drop the zero hours", now.Add(48 * time.Hour), "in 2d"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatResetWindow(tc.resetsAt, now)
			if !strings.HasPrefix(got, tc.want+" (") {
				t.Fatalf("formatResetWindow = %q, want relative part %q", got, tc.want)
			}
			// The absolute half is what makes the message actionable across a
			// long wait; it is rendered in the reader's own timezone.
			abs := tc.resetsAt.Local().Format(resetTimeLayout)
			if !strings.Contains(got, "("+abs+")") {
				t.Fatalf("formatResetWindow = %q, want absolute time %q", got, abs)
			}
		})
	}
}

func TestUsageLimitMessageCarriesBothTimeForms(t *testing.T) {
	t.Parallel()
	raw := rawBody(t, chatGPTUsageLimitBody)
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", raw, nil)
	msg := err.Error()

	for _, want := range []string{
		"The usage limit has been reached",
		"plan: pro",
		"resets ",
		time.Unix(1785258150, 0).Local().Format(resetTimeLayout),
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "map[") {
		t.Errorf("message leaks a Go map dump: %q", msg)
	}
}

// jsonInt64 accepts a decoded JSON number as seconds only while it fits a
// Duration: integral and fractional forms in every decoded type, and nothing
// past ±MaxInt64 nanoseconds.
func TestJSONInt64(t *testing.T) {
	t.Parallel()
	maxSecs := int64(math.MaxInt64) / int64(time.Second)
	for _, tc := range []struct {
		name   string
		in     any
		want   int64
		wantOK bool
	}{
		{"json.Number fraction truncates", json.Number("1.5"), 1, true},
		{"json.Number past the cap", json.Number(strconv.FormatInt(maxSecs+1, 10)), 0, false},
		{"huge json.Number", json.Number("99999999999999999999999"), 0, false},
		{"float64", float64(42), 42, true},
		{"float64 overflow", 1e30, 0, false},
		{"MaxFloat64", math.MaxFloat64, 0, false},
		{"float64 negative overflow", -1e30, 0, false},
		{"int64", int64(99), 99, true},
		{"int64 overflow", maxSecs + 1, 0, false},
		{"int64 far overflow", int64(1) << 62, 0, false},
		{"int64 negative overflow", -maxSecs - 1, 0, false},
		{"int64 far negative overflow", int64(-1) << 62, 0, false},
		{"unknown type", "not-a-number", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := jsonInt64(tc.in)
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Fatalf("jsonInt64(%v) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// With no provider message the rendered limit still leads with a headline
// before its plan and reset details.
func TestUsagelimitMessageEmpty(t *testing.T) {
	t.Parallel()
	msg := usageLimitMessage(usageLimit{planType: "pro", resetsAt: time.Now().Add(time.Hour)}, time.Now())
	lead, _, found := strings.Cut(msg, "pro")
	if !found {
		t.Fatalf("message %q does not carry the plan", msg)
	}
	if strings.TrimSpace(lead) == "" || lead[0] == ' ' || lead[0] == '(' {
		t.Fatalf("message %q has no headline before its details", msg)
	}
}

// Google's free-tier zero-quota 429. The message is deliberately the generic
// transient wording so only the structured QuotaFailure detail can classify it.
const googleZeroQuotaQuotaFailureBody = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaValue":"0"}]}]}}`

// The same shape with a transient per-minute allowance still remaining.
const googleNonzeroQuotaFailureBody = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_paid_tier_requests","quotaId":"GenerateRequestsPerMinutePerProjectPerModel","quotaValue":"60"}]}]}}`

// A generic RESOURCE_EXHAUSTED throttle: violations name no quotaValue at all.
const googleQuotavaluelessFailureBody = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_requests","quotaId":"GenerateRequestsPerMinutePerProjectPerModel"}]}]}}`

// Google's generic transient throttle, without any details.
const googleTransientResourceExhaustedBody = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`

func assertQuotaExceeded(t *testing.T, err error) {
	t.Helper()
	var le Error
	if !errors.As(err, &le) {
		t.Fatalf("not an llm.Error: %T %v", err, err)
	}
	if got := Kind(err); got != KindQuotaExceeded {
		t.Fatalf("Kind = %v, want KindQuotaExceeded (%v)", got, err)
	}
	if le.Retryable() {
		t.Fatalf("Retryable = true, want false: a spent quota must not be retried (%v)", err)
	}
	if got := Classify(err); got != ErrorClassPermanent {
		t.Fatalf("Classify = %v, want ErrorClassPermanent", got)
	}
	if reset, ok := UsageLimitResetAt(err); ok {
		t.Fatalf("UsageLimitResetAt = %v, want none: a zero quota has no reset to wait for", reset)
	}
}

func TestGoogleZeroQuotaQuotaFailureIsQuotaExceeded(t *testing.T) {
	t.Parallel()
	bodies := []struct {
		name string
		body string
	}{
		{"string zero", googleZeroQuotaQuotaFailureBody},
		{"numeric zero", strings.Replace(googleZeroQuotaQuotaFailureBody, `"quotaValue":"0"`, `"quotaValue":0`, 1)},
		{"bare detail type", strings.Replace(googleZeroQuotaQuotaFailureBody, `"@type":"type.googleapis.com/google.rpc.QuotaFailure"`, `"@type":"QuotaFailure"`, 1)},
	}
	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := rawBody(t, tc.body)
			limit, ok := parseUsageLimit(raw, time.Unix(1785000000, 0))
			if !ok {
				t.Fatal("parseUsageLimit reported no usage limit, want the zero-quota QuotaFailure")
			}
			if !limit.resetsAt.IsZero() {
				t.Fatalf("resetsAt = %v, want zero", limit.resetsAt)
			}
			assertQuotaExceeded(t, ErrorFromHTTPStatus("google", 429, "generateContent failed", raw, nil))
		})
	}
}

// LunaRoute and other OpenAI-compatible gateways may forward only the message:
// Google's zero-quota wording must classify without any structured detail.
func TestGoogleZeroQuotaMessageFallbacks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "spent plan wording",
			body: `{"error":{"code":429,"message":"You exceeded your current quota, please check your plan and billing details.","status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name: "free-tier zero limit wording",
			body: `{"error":{"code":429,"message":"Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 0","status":"RESOURCE_EXHAUSTED"}}`,
		},
		{
			name: "gateway-forwarded rate limit type",
			body: `{"error":{"type":"rate_limit_error","message":"You exceeded your current quota, please check your plan and billing details."}}`,
		},
		{
			name: "spent plan wording with forwarded reset",
			body: `{"error":{"type":"rate_limit_error","message":"You exceeded your current quota, please check your plan and billing details.","resets_at":1785258150,"resets_in_seconds":3600}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertQuotaExceeded(t, ErrorFromHTTPStatus("google", 429, "generateContent failed", rawBody(t, tc.body), nil))
		})
	}
}

// A rolling-window plan rejection names usage_limit_reached and carries an
// explicit reset. Spent-plan prose alone must not strip that reset window.
func TestUsageLimitReachedKeepsResetDespiteQuotaWording(t *testing.T) {
	t.Parallel()
	const body = `{"error":{"type":"usage_limit_reached","message":"You exceeded your current quota, please check your plan and billing details.","resets_in_seconds":3600}}`
	err := ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed", rawBody(t, body), nil)
	if got := Kind(err); got != KindQuotaExceeded {
		t.Fatalf("Kind = %v, want KindQuotaExceeded (%v)", got, err)
	}
	reset, ok := UsageLimitResetAt(err)
	if !ok || reset.IsZero() {
		t.Fatalf("UsageLimitResetAt = (%v, %v), want the provider's rolling reset", reset, ok)
	}
}

// A QuotaFailure that names a nonzero allowance is a transient throttle, not a
// spent account, and must keep the rate-limit wall budget.
func TestGoogleQuotaFailureWithNonzeroValueStaysRateLimit(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("google", 429, "generateContent failed", rawBody(t, googleNonzeroQuotaFailureBody), nil)
	if got := Kind(err); got != KindRateLimit {
		t.Fatalf("Kind = %v, want KindRateLimit (%v)", got, err)
	}
	var le Error
	if !errors.As(err, &le) {
		t.Fatalf("not an llm.Error: %T", err)
	}
	if !le.Retryable() {
		t.Fatalf("Retryable = false, want true for a nonzero allowance")
	}
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify = %v, want ErrorClassRetryable", got)
	}
}

// A non-empty violations list with no quotaValue field describes a transient
// RPM/TPM throttle and must fall through to the message patterns.
func TestGoogleQuotaFailureWithoutQuotaValueStaysRateLimit(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("google", 429, "generateContent failed", rawBody(t, googleQuotavaluelessFailureBody), nil)
	if got := Kind(err); got != KindRateLimit {
		t.Fatalf("Kind = %v, want KindRateLimit (%v)", got, err)
	}
}

// One nonzero violation disqualifies the zero-quota reading even when another
// violation reports zero.
func TestGoogleQuotaFailureMixedQuotaValuesStaysRateLimit(t *testing.T) {
	t.Parallel()
	bodies := []struct {
		name string
		body string
	}{
		{
			name: "one detail",
			body: `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaValue":"0"},{"quotaValue":"60"}]}]}}`,
		},
		{
			name: "two details",
			body: `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaValue":"0"}]},{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaValue":"60"}]}]}}`,
		},
	}
	for _, tc := range bodies {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ErrorFromHTTPStatus("google", 429, "generateContent failed", rawBody(t, tc.body), nil)
			if got := Kind(err); got != KindRateLimit {
				t.Fatalf("Kind = %v, want KindRateLimit (%v)", got, err)
			}
		})
	}
}

// The generic RESOURCE_EXHAUSTED throttle pinned by the google provider tests
// must stay a retryable rate limit.
func TestGenericResourceExhaustedStaysRateLimit(t *testing.T) {
	t.Parallel()
	err := ErrorFromHTTPStatus("google", 429, "generateContent failed", rawBody(t, googleTransientResourceExhaustedBody), nil)
	if got := Kind(err); got != KindRateLimit {
		t.Fatalf("Kind = %v, want KindRateLimit (%v)", got, err)
	}
	var le Error
	if !errors.As(err, &le) {
		t.Fatalf("not an llm.Error: %T", err)
	}
	if !le.Retryable() {
		t.Fatalf("got %T, want a retryable rate limit", err)
	}
	if got := Classify(err); got != ErrorClassRetryable {
		t.Fatalf("Classify = %v, want ErrorClassRetryable", got)
	}
	if _, ok := UsageLimitResetAt(err); ok {
		t.Fatal("UsageLimitResetAt reported a reset for a transient rate limit")
	}
}

// The default policy grants a rate limit a 30-minute wall budget; a zero-quota
// rejection must fail the stream on the first attempt instead.
func TestGoogleZeroQuotaFailsFirstRetryStreamAttempt(t *testing.T) {
	t.Parallel()
	quotaErr := ErrorFromHTTPStatus("google", 429, "generateContent failed", rawBody(t, googleZeroQuotaQuotaFailureBody), nil)
	calls := 0
	err := RetryStream(t.Context(), RetryStreamOptions{Policy: DefaultRetryPolicy(), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, quotaErr
	})
	if err == nil {
		t.Fatal("RetryStream returned nil error")
	}
	if calls != 1 {
		t.Fatalf("attempts = %d, want 1: a zero quota must fail on the first attempt", calls)
	}
}
