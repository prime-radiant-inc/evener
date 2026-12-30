package llm

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// budgetClock is the deterministic clock the wall-budget tests measure with.
// Now advances only when sleep is called, so a retry group's elapsed time is
// exactly the sum of the backoffs the policy asked for and no test ever waits
// on real time.
type budgetClock struct {
	now    time.Time
	sleeps []time.Duration
}

func newBudgetClock() *budgetClock {
	return &budgetClock{now: time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)}
}

func (c *budgetClock) Now() time.Time { return c.now }

func (c *budgetClock) sleep(_ context.Context, d time.Duration) error {
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	return nil
}

func (c *budgetClock) elapsed() time.Duration {
	return c.now.Sub(time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC))
}

// budgetPolicy is DefaultRetryPolicy's shape with jitter off and the clock
// injected, so backoff is the exact 1s/2s/4s/.../60s ladder.
func budgetPolicy(clk *budgetClock, budget time.Duration) RetryPolicy {
	p := DefaultRetryPolicy()
	p.Jitter = false
	p.Now = clk.Now
	p.RateLimitWallBudget = budget
	return p
}

func rateLimit429() error {
	return ErrorFromHTTPStatus("bedrock", 429, "Too many tokens, please wait before trying again.", nil, nil)
}

// retryBudgetErrors holds the per-arm error values the folded wall-budget
// scenarios inject. The Retry and RetryStream loops classify different
// non-rate-limit retryable errors, so each arm supplies its own.
type retryBudgetErrors struct {
	rateLimit error
	retryable error
}

func newRetryBudgetErrors(stream bool) retryBudgetErrors {
	retryable := ErrorFromHTTPStatus("bedrock", 503, "unavailable", nil, nil)
	if stream {
		retryable = NewStreamError("bedrock", "truncated", nil)
	}
	return retryBudgetErrors{
		rateLimit: rateLimit429(),
		retryable: retryable,
	}
}

// retryBudgetCase is one wall-budget scenario run against both the Retry and
// RetryStream loops. fail returns the failure for the 1-based attempt, or nil
// when the attempt succeeds.
type retryBudgetCase struct {
	name                     string
	budget                   time.Duration
	tweak                    func(*RetryPolicy)
	deadline                 time.Duration
	fail                     func(attempt int, errs retryBudgetErrors) error
	wantSuccess              bool
	wantResponseText         string
	wantKind                 ErrorKind
	wantErrIs                error
	wantErrIsLast            bool
	wantCalls                int
	wantOverAttemptCap       bool
	wantElapsedBelowBudget   bool
	wantElapsedAtLeastBudget bool
	wantElapsed              time.Duration
	wantSleeps               int
	wantSleepEach            time.Duration
	failFastAfter            int
}

func retryBudgetCases() []retryBudgetCase {
	ra45 := 45 * time.Second
	ra2m := 2 * time.Minute
	return []retryBudgetCase{
		{
			name:   "rate limit outlives the attempt cap while the wall budget remains",
			budget: 30 * time.Minute,
			fail: func(attempt int, errs retryBudgetErrors) error {
				if attempt <= 15 {
					return errs.rateLimit
				}
				return nil
			},
			wantSuccess:            true,
			wantResponseText:       "ok",
			wantCalls:              16,
			wantElapsedBelowBudget: true,
			failFastAfter:          4,
		},
		{
			name:   "rate limit settles when the wall budget elapses",
			budget: 10 * time.Minute,
			fail: func(_ int, errs retryBudgetErrors) error {
				return errs.rateLimit
			},
			wantKind:                 KindRateLimit,
			wantOverAttemptCap:       true,
			wantElapsedAtLeastBudget: true,
			failFastAfter:            4,
		},
		{
			name:   "wall budget preserves terminal error identity",
			budget: time.Second,
			fail: func(_ int, errs retryBudgetErrors) error {
				return errs.rateLimit
			},
			wantErrIsLast: true,
		},
		{
			name:   "non-rate-limit retryable still stops at the attempt cap",
			budget: 30 * time.Minute,
			tweak: func(p *RetryPolicy) {
				p.MaxRetries = 3
			},
			fail: func(_ int, errs retryBudgetErrors) error {
				return errs.retryable
			},
			wantCalls: 4,
		},
		{
			name:   "non-rate-limit after a rate-limit storm still stops",
			budget: 30 * time.Minute,
			tweak: func(p *RetryPolicy) {
				p.MaxRetries = 1
			},
			fail: func(attempt int, errs retryBudgetErrors) error {
				if attempt <= 2 {
					return errs.rateLimit
				}
				return errs.retryable
			},
			wantErrIsLast: true,
			wantCalls:     3,
		},
		{
			name:   "rate limit honors retry-after under the wall budget",
			budget: 30 * time.Minute,
			fail: func(attempt int, _ retryBudgetErrors) error {
				if attempt <= 12 {
					return ErrorFromHTTPStatus("bedrock", 429, "Too many tokens", nil, &ra45)
				}
				return nil
			},
			wantSuccess:   true,
			wantSleeps:    12,
			wantSleepEach: ra45,
		},
		{
			name:   "rate limit honors retry-after above max delay",
			budget: 5 * time.Minute,
			tweak: func(p *RetryPolicy) {
				p.MaxRetries = 0
				p.MaxDelay = time.Minute
			},
			fail: func(attempt int, _ retryBudgetErrors) error {
				if attempt == 1 {
					return ErrorFromHTTPStatus("bedrock", 429, "slow down", nil, &ra2m)
				}
				return nil
			},
			wantSuccess: true,
			wantCalls:   2,
			wantElapsed: ra2m,
		},
		{
			name:     "rate limit deadline uses the run budget",
			budget:   30 * time.Minute,
			deadline: 2 * time.Minute,
			fail: func(_ int, errs retryBudgetErrors) error {
				return errs.rateLimit
			},
			wantErrIs: context.DeadlineExceeded,
			wantCalls: 7,
		},
	}
}

func retryBudgetSetup(tc retryBudgetCase) (*budgetClock, RetryPolicy, context.Context, context.CancelFunc) {
	clk := newBudgetClock()
	if tc.deadline > 0 {
		// ownedRunBudget snapshots time.Until(deadline), so the clock starts at
		// the real current time for a caller-owned run deadline.
		clk.now = time.Now()
	}
	policy := budgetPolicy(clk, tc.budget)
	if tc.tweak != nil {
		tc.tweak(&policy)
	}
	if tc.deadline <= 0 {
		return clk, policy, context.Background(), func() {}
	}
	ctx, cancel := context.WithDeadline(WithRunBudget(context.Background()), clk.now.Add(tc.deadline))
	return clk, policy, ctx, cancel
}

type retryBudgetOutcome struct {
	err     error
	calls   int
	elapsed time.Duration
	sleeps  []time.Duration
	lastErr error
}

func checkRetryBudgetOutcome(t *testing.T, tc retryBudgetCase, policy RetryPolicy, got retryBudgetOutcome) {
	t.Helper()
	if tc.wantSuccess {
		if got.err != nil {
			t.Fatalf("unexpected error: %v", got.err)
		}
	} else {
		if got.err == nil {
			t.Fatal("expected an error")
		}
		if tc.wantKind != KindUnknown && Kind(got.err) != tc.wantKind {
			t.Fatalf("Kind(err) = %s, want %s", Kind(got.err), tc.wantKind)
		}
		if tc.wantErrIs != nil && !errors.Is(got.err, tc.wantErrIs) {
			t.Fatalf("error = %v, want %v", got.err, tc.wantErrIs)
		}
		if tc.wantErrIsLast && (got.lastErr == nil || !errors.Is(got.err, got.lastErr)) {
			t.Fatalf("error = %v, want the original %v", got.err, got.lastErr)
		}
	}
	if tc.wantCalls > 0 && got.calls != tc.wantCalls {
		t.Fatalf("calls = %d, want %d", got.calls, tc.wantCalls)
	}
	if tc.wantOverAttemptCap && got.calls <= policy.MaxRetries+1 {
		t.Fatalf("calls = %d, want more than the %d-attempt cap", got.calls, policy.MaxRetries+1)
	}
	if tc.wantElapsedBelowBudget && got.elapsed >= tc.budget {
		t.Fatalf("elapsed %s consumed the whole %s budget", got.elapsed, tc.budget)
	}
	if tc.wantElapsedAtLeastBudget && got.elapsed < tc.budget {
		t.Fatalf("elapsed = %s, want >= the %s budget", got.elapsed, tc.budget)
	}
	if tc.wantElapsed > 0 && got.elapsed != tc.wantElapsed {
		t.Fatalf("elapsed = %s, want %s", got.elapsed, tc.wantElapsed)
	}
	if tc.wantSleeps > 0 && len(got.sleeps) != tc.wantSleeps {
		t.Fatalf("sleeps = %d, want %d", len(got.sleeps), tc.wantSleeps)
	}
	if tc.wantSleepEach > 0 {
		for i, d := range got.sleeps {
			if d != tc.wantSleepEach {
				t.Fatalf("sleeps[%d] = %s, want %s", i, d, tc.wantSleepEach)
			}
		}
	}
}

func TestRetry_RateLimitBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range retryBudgetCases() {
		t.Run(tc.name, func(t *testing.T) {
			errs := newRetryBudgetErrors(false)
			clk, policy, ctx, cancel := retryBudgetSetup(tc)
			defer cancel()
			calls := 0
			var lastErr error
			resp, err := Retry(ctx, policy, clk.sleep, nil, func() (Response, error) {
				calls++
				if failErr := tc.fail(calls, errs); failErr != nil {
					lastErr = failErr
					return Response{}, failErr
				}
				return Response{Provider: "bedrock", Model: "m", Message: Assistant("ok")}, nil
			})
			checkRetryBudgetOutcome(t, tc, policy, retryBudgetOutcome{
				err: err, calls: calls, elapsed: clk.elapsed(), sleeps: clk.sleeps, lastErr: lastErr,
			})
			if tc.wantResponseText != "" && resp.Text() != tc.wantResponseText {
				t.Fatalf("response text = %q, want %q", resp.Text(), tc.wantResponseText)
			}
		})
	}
}

func TestRetryStream_RateLimitBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range retryBudgetCases() {
		t.Run(tc.name, func(t *testing.T) {
			errs := newRetryBudgetErrors(true)
			clk, policy, ctx, cancel := retryBudgetSetup(tc)
			defer cancel()
			calls := 0
			var lastErr error
			err := RetryStream(ctx, RetryStreamOptions{
				Policy:        policy,
				Sleep:         clk.sleep,
				FailFastAfter: tc.failFastAfter,
			}, func(context.Context) (AttemptReport, error) {
				calls++
				if failErr := tc.fail(calls, errs); failErr != nil {
					lastErr = failErr
					return AttemptReport{Phase: PhaseOpen}, failErr
				}
				return AttemptReport{}, nil
			})
			checkRetryBudgetOutcome(t, tc, policy, retryBudgetOutcome{
				err: err, calls: calls, elapsed: clk.elapsed(), sleeps: clk.sleeps, lastErr: lastErr,
			})
		})
	}
}

func TestDefaultRetryPolicy_CarriesRateLimitWallBudget(t *testing.T) {
	t.Parallel()
	p := DefaultRetryPolicy()
	if p.RateLimitWallBudget != 30*time.Minute {
		t.Fatalf("RateLimitWallBudget = %s, want 30m", p.RateLimitWallBudget)
	}
}

// A zero budget is the off switch: rate limits stay attempt-counted, which is
// what every policy literal that predates the budget gets.
func TestRetry_ZeroWallBudgetKeepsAttemptCountedRateLimits(t *testing.T) {
	t.Parallel()
	clk := newBudgetClock()
	policy := budgetPolicy(clk, 0)
	policy.MaxRetries = 2

	attempts := 0
	fn := func() (Response, error) {
		attempts++
		return Response{}, rateLimit429()
	}

	if _, err := Retry(context.Background(), policy, clk.sleep, nil, fn); err == nil {
		t.Fatal("expected error after exhausting the attempt budget")
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (1 initial + 2 retries)", attempts)
	}
}

// An exhausted allowance is a 429 too, but it is KindQuotaExceeded and
// Permanent: the wall budget must not resurrect it into a 30-minute wait.
func TestRetry_QuotaExceeded429IsNotWallBudgeted(t *testing.T) {
	t.Parallel()
	clk := newBudgetClock()
	policy := budgetPolicy(clk, 30*time.Minute)

	raw := map[string]any{"error": map[string]any{
		"code":    "insufficient_quota",
		"message": "You exceeded your current quota",
	}}
	attempts := 0
	fn := func() (Response, error) {
		attempts++
		return Response{}, ErrorFromHTTPStatus("bedrock", 429, "quota exceeded", raw, nil)
	}

	_, err := Retry(context.Background(), policy, clk.sleep, nil, fn)
	if err == nil {
		t.Fatal("expected the quota error")
	}
	if Kind(err) != KindQuotaExceeded {
		t.Fatalf("Kind(err) = %s, want quota_exceeded", Kind(err))
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (quota exhaustion is permanent, not a rate-limit storm)", attempts)
	}
}

// WallBudgetedRateLimit is the one home for "is this failure wall-budgeted",
// shared with the agent's retry-chip denominator so the two cannot drift.
func TestWallBudgetedRateLimit(t *testing.T) {
	t.Parallel()
	budgeted := DefaultRetryPolicy()
	unbudgeted := budgeted
	unbudgeted.RateLimitWallBudget = 0

	if !budgeted.WallBudgetedRateLimit(rateLimit429()) {
		t.Error("a 429 under a budgeted policy should be wall-budgeted")
	}
	if unbudgeted.WallBudgetedRateLimit(rateLimit429()) {
		t.Error("a 429 under a zero-budget policy should not be wall-budgeted")
	}
	if budgeted.WallBudgetedRateLimit(ErrorFromHTTPStatus("bedrock", 503, "unavailable", nil, nil)) {
		t.Error("a 503 should not be wall-budgeted")
	}
	if budgeted.WallBudgetedRateLimit(nil) {
		t.Error("nil should not be wall-budgeted")
	}
	if budgeted.WallBudgetedRateLimit(errors.New("boom")) {
		t.Error("an untyped error should not be wall-budgeted")
	}
}

func TestRetryAfterUsesBackoffForNonPositiveAndPreservesPositive(t *testing.T) {
	t.Parallel()
	past := newBudgetClock().Now().Add(-time.Second).Format(http.TimeFormat)
	cases := []struct {
		name     string
		header   string
		want     time.Duration
		wantZero bool
	}{
		{name: "zero", header: "0", want: 25 * time.Millisecond, wantZero: true},
		{name: "past_date", header: past, want: 25 * time.Millisecond, wantZero: true},
		{name: "positive", header: "2", want: 2 * time.Second},
		{name: "positive_over_max_delay", header: "5", want: 5 * time.Second},
	}
	arms := []struct {
		name string
		run  func(context.Context, RetryPolicy, SleepFunc, error, *int) error
	}{
		{"complete", func(ctx context.Context, policy RetryPolicy, sleep SleepFunc, err429 error, attempts *int) error {
			_, err := Retry(ctx, policy, sleep, func() float64 { return 0.5 }, func() (Response, error) {
				(*attempts)++
				if *attempts == 1 {
					return Response{}, err429
				}
				return Response{Provider: "openai", Model: "m", Message: Assistant("ok")}, nil
			})
			return err
		}},
		{"stream", func(ctx context.Context, policy RetryPolicy, sleep SleepFunc, err429 error, attempts *int) error {
			return RetryStream(ctx, RetryStreamOptions{Policy: policy, Sleep: sleep}, func(context.Context) (AttemptReport, error) {
				(*attempts)++
				if *attempts == 1 {
					return AttemptReport{Phase: PhaseOpen}, err429
				}
				return AttemptReport{}, nil
			})
		}},
	}

	for _, tc := range cases {
		for _, arm := range arms {
			t.Run(tc.name+"/"+arm.name, func(t *testing.T) {
				clk := newBudgetClock()
				ra := ParseRetryAfter(tc.header, clk.Now())
				if ra == nil {
					t.Fatalf("ParseRetryAfter(%q) = nil", tc.header)
				}
				if tc.wantZero && *ra != 0 {
					t.Fatalf("ParseRetryAfter(%q) = %s, want zero", tc.header, *ra)
				}
				policy := budgetPolicy(clk, 10*time.Second)
				policy.MaxRetries = 0
				policy.BaseDelay = 25 * time.Millisecond
				policy.MaxDelay = time.Second
				policy.BackoffMultiplier = 2
				err429 := ErrorFromHTTPStatus("openai", 429, "rate limited", nil, ra)
				attempts := 0
				if err := arm.run(context.Background(), policy, clk.sleep, err429, &attempts); err != nil {
					t.Fatalf("%s: %v", arm.name, err)
				}
				if attempts != 2 {
					t.Fatalf("attempts = %d, want 2", attempts)
				}
				if len(clk.sleeps) != 1 || clk.sleeps[0] != tc.want {
					t.Fatalf("attempts = %d; sleeps = %v, want attempts=2 and sleeps=[%s]", attempts, clk.sleeps, tc.want)
				}
			})
		}
	}
}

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
