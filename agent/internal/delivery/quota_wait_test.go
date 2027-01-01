package delivery

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/llm"
)

// quotaLimitError is the provider's usage-limit rejection as the openai
// adapter classifies it: a quota failure that names when the allowance
// returns.
func quotaLimitError(t *testing.T, provider string, resetAt time.Time) error {
	t.Helper()
	body := map[string]any{"error": map[string]any{
		"type":      "usage_limit_reached",
		"message":   "The usage limit has been reached",
		"resets_at": json.Number(strconv.FormatInt(resetAt.Unix(), 10)),
	}}
	err := llm.ErrorFromHTTPStatus(provider, http.StatusTooManyRequests, "responses.create(stream) failed", body, nil)
	if got, ok := llm.UsageLimitResetAt(err); llm.Kind(err) != llm.KindQuotaExceeded || !ok || !got.Equal(resetAt) {
		t.Fatalf("fixture: kind=%v reset=%v ok=%t, want a quota failure resetting at %v", llm.Kind(err), got, ok, resetAt)
	}
	return err
}

// The failure summary is the same headline and structured cause a failed
// turn's summary carries, with the absolute reset instant the allowance
// returns at.
func TestQuotaWaitFactsFailureSummarizesTheLimit(t *testing.T) {
	t.Parallel()
	resetAt := time.Unix(1_000_000, 0).UTC()
	limit := quotaLimitError(t, "openai", resetAt)
	facts := QuotaWaitFacts{Err: limit, Model: "gpt-5.6", ResetAt: resetAt, Elapsed: 90 * time.Second}
	failure := facts.Failure()
	if want := diagnostic.FromError(limit).Title; failure.Title != want {
		t.Fatalf("failure title = %q, want the diagnostic's %q", failure.Title, want)
	}
	if failure.ResumesAt != resetAt.UnixMilli() {
		t.Fatalf("failure resumesAt = %d, want the absolute reset %d", failure.ResumesAt, resetAt.UnixMilli())
	}
	if failure.Cause == nil {
		t.Fatal("failure summary carries no provider cause")
	}
	if failure.Cause.Kind != "provider" || failure.Cause.Provider != "openai" || failure.Cause.Model != "gpt-5.6" || failure.Cause.Status != http.StatusTooManyRequests {
		t.Fatalf("failure cause = %+v, want the provider's structured 429 for gpt-5.6", failure.Cause)
	}

	plainErr := errors.New("not a provider error")
	plain := QuotaWaitFacts{Err: plainErr, Model: "gpt-5.6", ResetAt: resetAt}.Failure()
	if plain.Cause != nil {
		t.Fatalf("non-provider failure cause = %+v, want none", plain.Cause)
	}
	if want := diagnostic.FromError(plainErr).Title; plain.Title != want {
		t.Fatalf("non-provider failure title = %q, want the diagnostic's %q", plain.Title, want)
	}
}

// Start and wake announcements carry the one wait's identity stamp, model,
// elapsed time and provider facts; only the start carries the reset instant
// and the wait's own failure summary.
func TestQuotaWaitFactsPairsStartAndWakeRetries(t *testing.T) {
	t.Parallel()
	resetAt := time.Unix(1_000_000, 0).UTC()
	limit := quotaLimitError(t, "openai", resetAt)
	now := resetAt.Add(-2 * time.Hour)
	facts := QuotaWaitFacts{Err: limit, Model: "gpt-5.6", ResetAt: resetAt, Elapsed: 90 * time.Second}
	failure := facts.Failure()
	failure.WaitStartedAt = 42
	start := facts.RetryStart(now, &failure)
	if start.WaitFailure != &failure {
		t.Fatal("start announcement carries a different failure summary than the wait's own")
	}
	if start.WaitStartedAt != failure.WaitStartedAt || start.WaitStartedAt != 42 {
		t.Fatalf("start stamp = %d, want the wait summary's %d", start.WaitStartedAt, failure.WaitStartedAt)
	}
	if start.ResumesAt != resetAt.UnixMilli() || start.ResumesAt != start.WaitFailure.ResumesAt {
		t.Fatalf("start resumesAt = %d (summary %d), want the absolute reset %d", start.ResumesAt, start.WaitFailure.ResumesAt, resetAt.UnixMilli())
	}
	if want := (2 * time.Hour).Milliseconds(); start.DelayMS != want {
		t.Fatalf("start delay = %dms, want %dms to the reset", start.DelayMS, want)
	}
	if start.GroupElapsedMS != 90_000 {
		t.Fatalf("start group elapsed = %dms, want the call's 90000ms", start.GroupElapsedMS)
	}
	if start.Attempt != 1 || start.MaxAttempts != 0 || start.AttemptCap != 0 {
		t.Fatalf("start attempt fields = attempt %d max %d cap %d, want attempt 1 and no attempt budget", start.Attempt, start.MaxAttempts, start.AttemptCap)
	}
	if start.Model != "gpt-5.6" || start.ErrorClass != "quota_exceeded" || start.StatusCode != http.StatusTooManyRequests || start.Message != limit.Error() {
		t.Fatalf("start payload facts = model %q class %q status %d message %q, want the limited call's facts", start.Model, start.ErrorClass, start.StatusCode, start.Message)
	}

	wake := facts.RetryWake(&failure)
	if wake.WaitFailure != nil {
		t.Fatalf("wake carries failure summary %+v, want none", wake.WaitFailure)
	}
	if wake.WaitStartedAt != start.WaitStartedAt || wake.WaitStartedAt != 42 {
		t.Fatalf("wake stamp = %d, want the wait's %d", wake.WaitStartedAt, start.WaitStartedAt)
	}
	if wake.DelayMS != 0 || wake.ResumesAt != 0 {
		t.Fatalf("wake delay = %dms resumesAt = %d, want zero delay and no resume instant", wake.DelayMS, wake.ResumesAt)
	}
	if wake.GroupElapsedMS != start.GroupElapsedMS || wake.Model != start.Model || wake.ErrorClass != start.ErrorClass ||
		wake.StatusCode != start.StatusCode || wake.Message != start.Message || wake.Attempt != start.Attempt ||
		wake.MaxAttempts != start.MaxAttempts || wake.AttemptCap != start.AttemptCap {
		t.Fatalf("wake payload = %+v, want the start's facts without a delay, reset or failure summary", wake)
	}
}

// A start whose reset is closer than a millisecond still encodes at least
// 1ms, because zero is the wake's meaning alone; the exact reset instant
// rides resumesAt untouched.
func TestQuotaWaitFactsStartRetryNeverAnnouncesZeroDelay(t *testing.T) {
	t.Parallel()
	resetAt := time.Unix(1_000_000, 0).UTC()
	limit := quotaLimitError(t, "openai", resetAt)
	for _, tc := range []struct {
		name string
		now  time.Time
		want int64
	}{
		{"reset two hours ahead", resetAt.Add(-2 * time.Hour), (2 * time.Hour).Milliseconds()},
		{"sub-millisecond remainder", resetAt.Add(-500 * time.Microsecond), 1},
		{"reset reached", resetAt, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := QuotaWaitFacts{Err: limit, Model: "gpt-5.6", ResetAt: resetAt, Elapsed: 1500 * time.Millisecond}
			failure := facts.Failure()
			failure.WaitStartedAt = 9
			start := facts.RetryStart(tc.now, &failure)
			if start.DelayMS != tc.want {
				t.Fatalf("start delay = %dms, want %dms: a start must never carry the wake's zero delay", start.DelayMS, tc.want)
			}
			if start.ResumesAt != resetAt.UnixMilli() {
				t.Fatalf("start resumesAt = %d, want the exact reset instant %d", start.ResumesAt, resetAt.UnixMilli())
			}
			if start.GroupElapsedMS != 1500 {
				t.Fatalf("start group elapsed = %dms, want 1500ms", start.GroupElapsedMS)
			}
			if start.WaitStartedAt != 9 || start.WaitFailure != &failure {
				t.Fatalf("start wait = stamp %d failure %p, want stamp 9 and the wait's own summary %p", start.WaitStartedAt, start.WaitFailure, &failure)
			}
		})
	}
}
