package delivery

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
)

// TestRetryEventDataCarriesSharedMeasurements pins the fields regular retry
// events and quota-wait announcements both measure: attempt, raw delay,
// error class, HTTP status and message, model, and group elapsed time.
// Delay stays raw so a quota start keeps its own sub-millisecond clamp while
// a wake still encodes zero.
func TestRetryEventDataCarriesSharedMeasurements(t *testing.T) {
	t.Parallel()
	limit := llm.ErrorFromHTTPStatus("openai", http.StatusTooManyRequests, "rate limited", nil, nil)
	data := RetryEventData(limit, "gpt-5.6", 3, 0, 90*time.Second)
	if data.Attempt != 3 || data.DelayMS != 0 || data.ErrorClass != "rate_limit" ||
		data.StatusCode != http.StatusTooManyRequests || data.Message != limit.Error() ||
		data.Model != "gpt-5.6" || data.GroupElapsedMS != 90_000 {
		t.Fatalf("RetryEventData = %+v, want attempt 3, raw zero delay, rate_limit 429, model gpt-5.6, elapsed 90000ms", data)
	}
	if data.MaxAttempts != 0 || data.AttemptCap != 0 || data.WaitStartedAt != 0 ||
		data.ResumesAt != 0 || data.WaitFailure != nil {
		t.Fatalf("RetryEventData filled caller-owned fields: %+v", data)
	}

	plain := RetryEventData(errors.New("plain"), "m", 1, 2*time.Millisecond, 1500*time.Millisecond)
	if plain.Attempt != 1 || plain.DelayMS != 2 || plain.ErrorClass != "unknown" ||
		plain.StatusCode != 0 || plain.Message != "plain" || plain.Model != "m" || plain.GroupElapsedMS != 1500 {
		t.Fatalf("plain RetryEventData = %+v, want attempt 1, 2ms delay, unknown class, no status, message, model and 1500ms elapsed", plain)
	}

	empty := RetryEventData(nil, "m", 1, 0, 0)
	if empty.Message != "" || empty.StatusCode != 0 || empty.ErrorClass != "unknown" {
		t.Fatalf("nil-error RetryEventData = %+v, want empty message, no status, unknown class", empty)
	}
}
