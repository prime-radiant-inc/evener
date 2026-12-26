package llm

import (
	"context"
	"testing"
	"time"
)

func TestRetry_RateLimitLongRunDeadlineOutlivesThirtyMinuteFallback(t *testing.T) {
	t.Parallel()
	clk := newBudgetClock()
	clk.now = time.Now()
	policy := budgetPolicy(clk, 30*time.Minute)
	policy.BaseDelay = time.Minute
	policy.MaxDelay = time.Minute
	ctx, cancel := context.WithDeadline(WithRunBudget(context.Background()), clk.now.Add(32*time.Minute))
	defer cancel()
	calls := 0
	_, err := Retry(ctx, policy, clk.sleep, func() float64 { return .5 }, func() (Response, error) {
		calls++
		if calls > 31 {
			return Response{Provider: "p", Model: "m", Message: Assistant("ok")}, nil
		}
		return Response{}, rateLimit429()
	})
	if err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if calls != 32 {
		t.Fatalf("calls = %d, want 32 (deadline budget must exceed old 30m fallback)", calls)
	}
}
