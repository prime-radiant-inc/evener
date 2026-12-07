package codemode

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestRootCodeBudget_AtomicReservationAndReconciliation(t *testing.T) {
	t.Parallel()

	t.Run("defaults and snapshot", func(t *testing.T) {
		t.Parallel()
		clk := agenttest.NewFakeClockAt(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC))
		deadline := clk.Now().Add(30 * time.Second)
		b := NewRootCodeBudget(BudgetConfig{
			Clock:    clk,
			Deadline: deadline,
		})

		snap := b.Snapshot()
		if snap.MaxLLMQueries != DefaultMaxTreeLLMQueries {
			t.Fatalf("MaxLLMQueries = %d, want %d", snap.MaxLLMQueries, DefaultMaxTreeLLMQueries)
		}
		if snap.MaxAgentRuns != DefaultMaxTreeAgentRuns {
			t.Fatalf("MaxAgentRuns = %d, want %d", snap.MaxAgentRuns, DefaultMaxTreeAgentRuns)
		}
		if snap.MaxTokens != DefaultMaxTreeTokens {
			t.Fatalf("MaxTokens = %d, want %d", snap.MaxTokens, DefaultMaxTreeTokens)
		}
		if snap.LLMQueriesRemaining != DefaultMaxTreeLLMQueries ||
			snap.AgentRunsRemaining != DefaultMaxTreeAgentRuns ||
			snap.TokensRemaining != DefaultMaxTreeTokens {
			t.Fatalf("unexpected initial remaining snapshot: %+v", snap)
		}
		if snap.RemainingMS == nil || *snap.RemainingMS != 30_000 {
			t.Fatalf("RemainingMS = %v, want 30000", snap.RemainingMS)
		}
	})

	t.Run("concurrent token reservation prevents overspend and reconciles", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{
			MaxLLMQueries: 100,
			MaxAgentRuns:  10,
			MaxTokens:     1000,
		})

		const workers = 32
		const estPerCall int64 = 300 // at most 3 concurrent calls fit in 1000 tokens
		var admitted atomic.Int32
		var rejected atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		reconcilers := make(chan func(int64), workers)

		for range workers {
			wg.Go(func() {
				<-start
				rec, err := b.ReserveLLMQuery(estPerCall)
				if err != nil {
					if !errors.Is(err, ErrBudgetTokensExceeded) || !errors.Is(err, ErrBudgetExceeded) {
						t.Errorf("unexpected error type: %v", err)
					}
					rejected.Add(1)
					return
				}
				admitted.Add(1)
				reconcilers <- rec
			})
		}
		close(start)
		wg.Wait()
		close(reconcilers)

		if got := admitted.Load(); got != 3 {
			t.Fatalf("admitted = %d, want 3 (no concurrent overspend)", got)
		}
		if got := rejected.Load(); got != workers-3 {
			t.Fatalf("rejected = %d, want %d", got, workers-3)
		}

		snapMid := b.Snapshot()
		if snapMid.TokensReserved != 900 || snapMid.TokensUsed != 0 || snapMid.TokensRemaining != 100 {
			t.Fatalf("mid-flight snapshot = %+v, want reserved=900 used=0 remaining=100", snapMid)
		}

		// Reconcile actual usage lower than estimate (150 each -> 450 total) and check idempotency.
		for rec := range reconcilers {
			rec(150)
			rec(9999) // second call must be a no-op
		}

		snapAfter := b.Snapshot()
		if snapAfter.TokensReserved != 0 || snapAfter.TokensUsed != 450 || snapAfter.TokensRemaining != 550 {
			t.Fatalf("post-reconcile snapshot = %+v, want reserved=0 used=450 remaining=550", snapAfter)
		}
	})

	t.Run("query cap, agent run cap with refund, and deadline", func(t *testing.T) {
		t.Parallel()
		clk := agenttest.NewFakeClockAt(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC))
		b := NewRootCodeBudget(BudgetConfig{
			MaxLLMQueries: 1,
			MaxAgentRuns:  1,
			MaxTokens:     10_000,
			Deadline:      clk.Now().Add(10 * time.Second),
			Clock:         clk,
		})

		rec, err := b.ReserveLLMQuery(10)
		if err != nil {
			t.Fatalf("first ReserveLLMQuery: %v", err)
		}
		rec(10)
		if _, err := b.ReserveLLMQuery(10); !errors.Is(err, ErrBudgetLLMQueriesExceeded) {
			t.Fatalf("second ReserveLLMQuery err = %v, want ErrBudgetLLMQueriesExceeded", err)
		}

		refund, err := b.ReserveAgentRun()
		if err != nil {
			t.Fatalf("first ReserveAgentRun: %v", err)
		}
		if _, err := b.ReserveAgentRun(); !errors.Is(err, ErrBudgetAgentRunsExceeded) {
			t.Fatalf("second ReserveAgentRun err = %v, want ErrBudgetAgentRunsExceeded", err)
		}
		// Refund restores the agent slot idempotently.
		refund()
		refund()
		if _, err := b.ReserveAgentRun(); err != nil {
			t.Fatalf("ReserveAgentRun after refund: %v", err)
		}

		clk.Advance(10 * time.Second)
		if _, err := b.ReserveModelTokens(1); !errors.Is(err, ErrBudgetDeadlineExceeded) {
			t.Fatalf("ReserveModelTokens after deadline err = %v, want ErrBudgetDeadlineExceeded", err)
		}
	})

	t.Run("context helpers and token estimation", func(t *testing.T) {
		t.Parallel()
		if got := RootBudgetFromContext(context.Background()); got != nil {
			t.Fatalf("expected nil budget from empty context, got %v", got)
		}
		noopRec, err := ChargeRootBudget(context.Background(), 50)
		if err != nil {
			t.Fatalf("ChargeRootBudget on empty context: %v", err)
		}
		noopRec(50)

		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 500})
		ctx := WithRootBudget(context.Background(), b)
		if RootBudgetFromContext(ctx) != b {
			t.Fatal("RootBudgetFromContext did not return attached budget")
		}
		est := EstimateLLMRequestTokens(llm.Request{
			Messages: []llm.Message{llm.User("hello world from code mode")},
		})
		if est <= 0 {
			t.Fatalf("EstimateLLMRequestTokens = %d, want > 0", est)
		}
		rec, err := ChargeRootBudget(ctx, est)
		if err != nil {
			t.Fatalf("ChargeRootBudget: %v", err)
		}
		rec(UsageTotalTokens(llm.Usage{InputTokens: 20, OutputTokens: 30}))
		if got := b.Snapshot().TokensUsed; got != 50 {
			t.Fatalf("TokensUsed = %d, want 50", got)
		}
	})

	t.Run("UsageBudgetTokens discounts cache reads and RecordTokens tracks un-gated spend", func(t *testing.T) {
		t.Parallel()
		cacheRead := 1_657_984
		cacheWrite := 1_000
		cacheWrite1h := 500
		got := UsageBudgetTokens(llm.Usage{
			InputTokens:        276_025,
			OutputTokens:       63_869,
			CacheReadTokens:    &cacheRead,
			CacheWriteTokens:   &cacheWrite,
			CacheWrite1hTokens: &cacheWrite1h,
			TotalTokens:        1_999_378,
		})
		// Expected weighted total is 276025 + 63869 + 1000 + 500 + ceil(1657984/10) = 507193.
		if want := int64(507_193); got != want {
			t.Fatalf("UsageBudgetTokens = %d, want %d", got, want)
		}
		tinyCache := 1
		if got := UsageBudgetTokens(llm.Usage{CacheReadTokens: &tinyCache}); got != 1 {
			t.Fatalf("UsageBudgetTokens(1 cache read) = %d, want 1", got)
		}
		if got := UsageBudgetTokens(llm.Usage{TotalTokens: 750}); got != 750 {
			t.Fatalf("UsageBudgetTokens(TotalTokens fallback) = %d, want 750", got)
		}

		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 500})
		b.RecordTokens(600)
		snap := b.Snapshot()
		if snap.TokensUsed != 600 || snap.TokensRemaining != 0 {
			t.Fatalf("Snapshot after RecordTokens(600) = %+v, want used=600 remaining=0", snap)
		}
		if _, err := b.ReserveModelTokens(1); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("ReserveModelTokens after RecordTokens overspend = %v, want ErrBudgetTokensExceeded", err)
		}
	})
}
