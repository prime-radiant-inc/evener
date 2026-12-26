package llm

import (
	"context"
	"net/http"
	"testing"
	"time"
)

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
