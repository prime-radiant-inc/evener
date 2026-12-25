package llm

import (
	"context"
	"errors"
	"testing"
	"time"
)

func noSleepRetry(context.Context, time.Duration) error { return nil }

func fastPolicy(maxRetries int) RetryPolicy {
	return RetryPolicy{MaxRetries: maxRetries, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, BackoffMultiplier: 2.0}
}

func TestRetryStream_SucceedsFirstAttempt(t *testing.T) {
	t.Parallel()
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: fastPolicy(5), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, nil
	})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestRetryStream_RetriesRetryableThenSucceeds(t *testing.T) {
	t.Parallel()
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: fastPolicy(5), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		if calls < 3 {
			return AttemptReport{}, NewStreamError("openai", "truncated", nil)
		}
		return AttemptReport{}, nil
	})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if calls != 3 {
		t.Fatalf("calls=%d, want 3", calls)
	}
}

func TestRetryStream_ExhaustsBudget(t *testing.T) {
	t.Parallel()
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: fastPolicy(4), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, NewStreamError("openai", "truncated", nil)
	})
	if err == nil {
		t.Fatal("expected error after exhausting budget")
	}
	if calls != 5 {
		t.Fatalf("calls=%d, want 5 (1 initial + 4 retries)", calls)
	}
}

func TestRetryStream_DoesNotRetryPermanent(t *testing.T) {
	t.Parallel()
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: fastPolicy(5), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, ErrorFromHTTPStatus("openai", 403, "forbidden", nil, nil)
	})
	if err == nil {
		t.Fatal("expected permanent error")
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1 (no retry on permanent)", calls)
	}
}

func TestRetryStream_PartialOutputBlocksRetryByDefault(t *testing.T) {
	t.Parallel()
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: fastPolicy(5), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{PartialOutput: true}, NewStreamError("openai", "truncated", nil)
	})
	if err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1 (partial output blocks retry by default)", calls)
	}
}

func TestRetryStream_RetryAfterPartialResetsAndRetries(t *testing.T) {
	t.Parallel()
	calls := 0
	resets := 0
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:            fastPolicy(5),
		Sleep:             noSleepRetry,
		RetryAfterPartial: true,
		OnReset:           func() { resets++ },
	}, func(context.Context) (AttemptReport, error) {
		calls++
		if calls < 3 {
			return AttemptReport{PartialOutput: true}, NewStreamError("openai", "truncated", nil)
		}
		return AttemptReport{}, nil
	})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if calls != 3 {
		t.Fatalf("calls=%d, want 3", calls)
	}
	if resets != 2 {
		t.Fatalf("resets=%d, want 2 (one before each retry after partial output)", resets)
	}
}

func TestRetryStream_StopsOnContextCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := RetryStream(ctx, RetryStreamOptions{Policy: fastPolicy(5), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		cancel()
		return AttemptReport{}, NewStreamError("openai", "truncated", nil)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func attemptScript(t *testing.T, reports []AttemptReport, errs []error) (StreamAttempt, *int) {
	calls := 0
	return func(ctx context.Context) (AttemptReport, error) {
		i := calls
		calls++
		if i >= len(reports) {
			t.Fatalf("unexpected attempt %d", i)
		}
		return reports[i], errs[i]
	}, &calls
}

func TestRetryStream_StreakStopsAtFailFastAfter(t *testing.T) {
	t.Parallel()
	// 4 consume-phase failures -> ProviderUnhealthyError, exactly 4 attempts.
	rep := AttemptReport{Phase: PhaseConsume}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t,
		[]AttemptReport{rep, rep, rep, rep}, []error{e, e, e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 10, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 4,
	}, attempt)
	var pu *ProviderUnhealthyError
	if !errors.As(err, &pu) {
		t.Fatalf("want ProviderUnhealthyError, got %v", err)
	}
	if *calls != 4 {
		t.Fatalf("attempts = %d, want 4", *calls)
	}
	if pu.Attempts != 4 || pu.Shape != "stall" {
		t.Fatalf("bad stats: %+v", pu)
	}
}

func TestRetryStream_OpenPhaseTransparent(t *testing.T) {
	t.Parallel()
	// stall,429,stall,429,stall,stall -> trips at the 4th stall (6 attempts total).
	stall := AttemptReport{Phase: PhaseSilentStall}
	open := AttemptReport{Phase: PhaseOpen}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t,
		[]AttemptReport{stall, open, stall, open, stall, stall},
		[]error{e, e, e, e, e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 10, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 4,
	}, attempt)
	var pu *ProviderUnhealthyError
	if !errors.As(err, &pu) || *calls != 6 {
		t.Fatalf("calls=%d err=%v", *calls, err)
	}
}

func TestRetryStream_CapDetectionStopsAtTwo(t *testing.T) {
	t.Parallel()
	long := AttemptReport{Phase: PhaseConsume, ContentWindow: 70 * time.Second, SalvagedBytes: 100}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t, []AttemptReport{long, long}, []error{e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 10, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 4,
	}, attempt)
	var pu *ProviderUnhealthyError
	if !errors.As(err, &pu) {
		t.Fatalf("want ProviderUnhealthyError, got %v", err)
	}
	if *calls != 2 || pu.Shape != "cap" {
		t.Fatalf("calls=%d shape=%q", *calls, pu.Shape)
	}
}

func TestRetryStream_FastRejectTransparent_AndDisabledWhenZero(t *testing.T) {
	t.Parallel()
	// FailFastAfter=0: 4 consume failures ride the policy budget (MaxRetries=3 -> 4 attempts, last err returned raw).
	rep := AttemptReport{Phase: PhaseConsume}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t, []AttemptReport{rep, rep, rep, rep}, []error{e, e, e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy: RetryPolicy{MaxRetries: 3, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
	}, attempt)
	if _, ok := errors.AsType[*ProviderUnhealthyError](err); ok {
		t.Fatal("FailFastAfter=0 must not early-stop")
	}
	if *calls != 4 {
		t.Fatalf("calls=%d", *calls)
	}
}

func TestRetryStream_FastRejectTransparent(t *testing.T) {
	t.Parallel()
	// Four fast rejections must never trip the streak (FailFastAfter=4): spec
	// requires PhaseFastReject be transparent like PhaseOpen, so a provider that
	// fails fast with zero content events every time must never produce the
	// "provider stopped responding mid-stream" steering. 8 attempts (double
	// FailFastAfter) proves this isn't a coincidence of the budget running out
	// at the same count as the streak threshold.
	reject := AttemptReport{Phase: PhaseFastReject}
	e := NewStreamError("p", "cut", nil)
	reports := []AttemptReport{reject, reject, reject, reject, reject, reject, reject, reject}
	errs := []error{e, e, e, e, e, e, e, e}
	attempt, calls := attemptScript(t, reports, errs)
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 7, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 4,
	}, attempt)
	if _, ok := errors.AsType[*ProviderUnhealthyError](err); ok {
		t.Fatalf("fast-reject attempts must not trip ProviderUnhealthyError, got %v", err)
	}
	if *calls != 8 {
		t.Fatalf("calls=%d, want 8", *calls)
	}
}

func TestRetryStream_CapStreakResetsOnNonCapAttempt(t *testing.T) {
	t.Parallel()
	// long, short(<60s consume), long, long: the short attempt in the middle
	// breaks the cap streak's consecutive-attempt requirement, so the cap
	// rule must not trip on the 2nd cap-shaped attempt (index 0) pairing with
	// a later one — it only trips once two cap-shaped attempts land back to
	// back, which first happens at attempts 3 and 4.
	long := AttemptReport{Phase: PhaseConsume, ContentWindow: 70 * time.Second}
	short := AttemptReport{Phase: PhaseConsume, ContentWindow: 10 * time.Second}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t,
		[]AttemptReport{long, short, long, long}, []error{e, e, e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 10, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 4,
	}, attempt)
	var pu *ProviderUnhealthyError
	if !errors.As(err, &pu) {
		t.Fatalf("want ProviderUnhealthyError, got %v", err)
	}
	if *calls != 4 || pu.Shape != "cap" {
		t.Fatalf("calls=%d shape=%q, want 4 calls shape=cap", *calls, pu.Shape)
	}
}

func TestRetryStream_CapStreakDoesNotTripAcrossReset(t *testing.T) {
	t.Parallel()
	// long, short, long: only 3 attempts, so if the cap streak wrongly
	// survived the short attempt's reset, attempt 1 and attempt 3 would
	// (wrongly) combine into a trip. The reset must hold, so this rides the
	// retry budget instead (MaxRetries=2 -> exactly 3 attempts, raw error).
	long := AttemptReport{Phase: PhaseConsume, ContentWindow: 70 * time.Second}
	short := AttemptReport{Phase: PhaseConsume, ContentWindow: 10 * time.Second}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t,
		[]AttemptReport{long, short, long}, []error{e, e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 2, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 4,
	}, attempt)
	if _, ok := errors.AsType[*ProviderUnhealthyError](err); ok {
		t.Fatalf("cap rule must not trip across a reset, got %v", err)
	}
	if *calls != 3 {
		t.Fatalf("calls=%d, want 3", *calls)
	}
}

func TestRetryStream_CapDetectionDisabledWhenZero(t *testing.T) {
	t.Parallel()
	// FailFastAfter=0 must disable the cap rule too, not just the streak
	// rule — the earlier disabled-case test only used zero-value
	// ContentWindow reports, which never exercised the cap-shaped path.
	long := AttemptReport{Phase: PhaseConsume, ContentWindow: 70 * time.Second}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t, []AttemptReport{long, long, long, long}, []error{e, e, e, e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy: RetryPolicy{MaxRetries: 3, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
	}, attempt)
	if _, ok := errors.AsType[*ProviderUnhealthyError](err); ok {
		t.Fatal("FailFastAfter=0 must not early-stop even for cap-shaped attempts")
	}
	if *calls != 4 {
		t.Fatalf("calls=%d, want 4", *calls)
	}
}

func TestRetryStream_UnhealthyWinsOverPartialOutputBlock(t *testing.T) {
	t.Parallel()
	// FailFastAfter=1 trips on the very first attempt. Partial output alone
	// would otherwise end the chain immediately with the raw error (partial
	// blocks retry by default) — the early-stop check must run first and win,
	// since later salvage logic keys off ProviderUnhealthyError specifically.
	rep := AttemptReport{Phase: PhaseConsume, PartialOutput: true}
	e := NewStreamError("p", "cut", nil)
	attempt, calls := attemptScript(t, []AttemptReport{rep}, []error{e})
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy:        RetryPolicy{MaxRetries: 10, BaseDelay: time.Nanosecond, BackoffMultiplier: 1},
		FailFastAfter: 1,
	}, attempt)
	if _, ok := errors.AsType[*ProviderUnhealthyError](err); !ok {
		t.Fatalf("want ProviderUnhealthyError (must win over partial-output block), got %v", err)
	}
	if *calls != 1 {
		t.Fatalf("calls=%d, want 1", *calls)
	}
}

// A wall budget already spent when the first rate-limited stream failure
// arrives ends the group there, handing back the provider's own error without
// another attempt. The step clock pins which budget check observes the
// exhaustion: the one before the wait for the first case, the one computing
// the remaining slice for the second.
func TestRetryStreamWallBudgetExhaustion(t *testing.T) {
	t.Parallel()
	rateLimited := ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)
	for _, tc := range []struct {
		name  string
		steps []time.Duration
	}{
		{"exhausted before the first wait", []time.Duration{0, 30 * time.Second}},
		{"exhausted while computing the wait", []time.Duration{0, 0, 30 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &stepClock{steps: tc.steps}
			calls := 0
			slept := 0
			err := RetryStream(context.Background(), RetryStreamOptions{
				Policy: wallBudgetPolicy(clock.now, 10*time.Second, 0),
				Sleep: func(context.Context, time.Duration) error {
					slept++
					return nil
				},
			}, func(context.Context) (AttemptReport, error) {
				calls++
				return AttemptReport{}, rateLimited
			})
			//nolint:errorlint // identity is the assertion: the spent budget hands back the provider's own error
			if err != rateLimited {
				t.Fatalf("err = %v, want the original rate-limit error handed back unchanged", err)
			}
			if calls != 1 || slept != 0 {
				t.Fatalf("calls = %d slept = %d, want 1 and no sleep", calls, slept)
			}
		})
	}
}

func TestRetryStream_CanceledContextSkipsAttempt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := RetryStream(ctx, RetryStreamOptions{Policy: fastPolicy(5), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if calls != 0 {
		t.Fatalf("calls=%d, want 0 (attempt must not run on a canceled context)", calls)
	}
}

// A cancellation during the last allowed attempt is reported as a cancellation,
// not as the transient error the attempt happened to return.
func TestRetryStream_CancelDuringLastAttemptReturnsCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	err := RetryStream(ctx, RetryStreamOptions{Policy: fastPolicy(0), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		cancel()
		return AttemptReport{}, NewStreamError("openai", "truncated", nil)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
}

func TestRetryStream_NegativeMaxRetriesMeansNoRetries(t *testing.T) {
	t.Parallel()
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: fastPolicy(-3), Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, NewStreamError("openai", "truncated", nil)
	})
	if err == nil {
		t.Fatal("expected the attempt error")
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}

func TestRetryStream_OnRetryRunsOncePerRetry(t *testing.T) {
	t.Parallel()
	var attemptsSeen []int
	policy := fastPolicy(5)
	policy.OnRetry = func(_ error, attempt int, _ time.Duration) { attemptsSeen = append(attemptsSeen, attempt) }
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: policy, Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		if calls < 3 {
			return AttemptReport{}, NewStreamError("openai", "truncated", nil)
		}
		return AttemptReport{}, nil
	})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	if len(attemptsSeen) != 2 || attemptsSeen[0] != 1 || attemptsSeen[1] != 2 {
		t.Fatalf("OnRetry attempts=%v, want [1 2]", attemptsSeen)
	}
}

func TestRetryStream_ReturnsSleepError(t *testing.T) {
	t.Parallel()
	sleepErr := errors.New("sleep interrupted")
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{
		Policy: fastPolicy(5),
		Sleep:  func(context.Context, time.Duration) error { return sleepErr },
	}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, NewStreamError("openai", "truncated", nil)
	})
	if !errors.Is(err, sleepErr) {
		t.Fatalf("err=%v, want the sleep error", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1 (no attempt after a failed sleep)", calls)
	}
}

func TestRetryStream_RetryAfterAboveMaxDelayStopsRetries(t *testing.T) {
	t.Parallel()
	retryAfter := 2 * time.Second
	limited := ErrorFromHTTPStatus("openai", 429, "slow down", nil, &retryAfter)
	policy := fastPolicy(5)
	policy.MaxDelay = time.Second
	calls := 0
	err := RetryStream(context.Background(), RetryStreamOptions{Policy: policy, Sleep: noSleepRetry}, func(context.Context) (AttemptReport, error) {
		calls++
		return AttemptReport{}, limited
	})
	if !errors.Is(err, limited) {
		t.Fatalf("err=%v, want the rate limit error", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1", calls)
	}
}
