package codemode

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestRootCodeBudget_SpentOnlyAccounting(t *testing.T) {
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

	t.Run("token admission refuses only after recorded spend reaches the cap", func(t *testing.T) {
		t.Parallel()
		cacheRead := 100_000 // bills at 0.1x = 10_000
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 10_050})
		if err := b.CheckTokens(); err != nil {
			t.Fatalf("CheckTokens with no spend: %v", err)
		}
		if err := b.AdmitLLMQuery(); err != nil {
			t.Fatalf("AdmitLLMQuery with no spend: %v", err)
		}
		b.RecordUsage(llm.Usage{
			InputTokens:     40,
			OutputTokens:    10,
			CacheReadTokens: &cacheRead,
			TotalTokens:     110_000,
		})
		if got := b.Snapshot().TokensUsed; got != 10_050 {
			t.Fatalf("TokensUsed = %d, want 10050 (cache reads bill at 0.1x)", got)
		}
		if err := b.CheckTokens(); !errors.Is(err, ErrBudgetTokensExceeded) || !errors.Is(err, ErrBudgetExceeded) {
			t.Fatalf("CheckTokens at cap = %v, want ErrBudgetTokensExceeded and ErrBudgetExceeded", err)
		}
		if err := b.AdmitLLMQuery(); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("AdmitLLMQuery at cap = %v, want ErrBudgetTokensExceeded", err)
		}
		if got := b.Snapshot().LLMQueriesUsed; got != 1 {
			t.Fatalf("LLMQueriesUsed = %d, want the refused admission not to consume a slot", got)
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

		if err := b.AdmitLLMQuery(); err != nil {
			t.Fatalf("first AdmitLLMQuery: %v", err)
		}
		if err := b.AdmitLLMQuery(); !errors.Is(err, ErrBudgetLLMQueriesExceeded) || !errors.Is(err, ErrBudgetExceeded) {
			t.Fatalf("second AdmitLLMQuery err = %v, want ErrBudgetLLMQueriesExceeded", err)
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
		if err := b.CheckTokens(); !errors.Is(err, ErrBudgetDeadlineExceeded) {
			t.Fatalf("CheckTokens after deadline err = %v, want ErrBudgetDeadlineExceeded", err)
		}
		if err := b.AdmitLLMQuery(); !errors.Is(err, ErrBudgetDeadlineExceeded) {
			t.Fatalf("AdmitLLMQuery after deadline err = %v, want ErrBudgetDeadlineExceeded", err)
		}
		if _, err := b.ReserveAgentRun(); !errors.Is(err, ErrBudgetDeadlineExceeded) {
			t.Fatalf("ReserveAgentRun after deadline err = %v, want ErrBudgetDeadlineExceeded", err)
		}
	})

	t.Run("context helpers are nil-safe and record usage", func(t *testing.T) {
		t.Parallel()
		if got := RootBudgetFromContext(context.Background()); got != nil {
			t.Fatalf("expected nil budget from empty context, got %v", got)
		}
		if err := CheckRootBudgetTokens(context.Background()); err != nil {
			t.Fatalf("CheckRootBudgetTokens on empty context: %v", err)
		}
		RecordRootBudgetUsage(context.Background(), llm.Usage{TotalTokens: 50})
		bg := context.Background()
		if got := WithRootBudget(bg, nil); got != bg {
			t.Fatal("WithRootBudget with nil budget must return ctx unchanged")
		}

		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 500})
		ctx := WithRootBudget(context.Background(), b)
		if RootBudgetFromContext(ctx) != b {
			t.Fatal("RootBudgetFromContext did not return attached budget")
		}
		if err := CheckRootBudgetTokens(ctx); err != nil {
			t.Fatalf("CheckRootBudgetTokens: %v", err)
		}
		RecordRootBudgetUsage(ctx, llm.Usage{InputTokens: 20, OutputTokens: 30})
		if got := b.Snapshot().TokensUsed; got != 50 {
			t.Fatalf("TokensUsed = %d, want 50", got)
		}
	})

	t.Run("RecordTokens tracks un-gated spend and refuses later admissions", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 500})
		b.RecordTokens(600)
		snap := b.Snapshot()
		if snap.TokensUsed != 600 || snap.TokensRemaining != 0 {
			t.Fatalf("Snapshot after RecordTokens(600) = %+v, want used=600 remaining=0", snap)
		}
		if err := b.CheckTokens(); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("CheckTokens after RecordTokens overspend = %v, want ErrBudgetTokensExceeded", err)
		}
	})

	t.Run("nil receiver methods are no-ops", func(t *testing.T) {
		t.Parallel()
		var b *RootCodeBudget
		if err := b.AdmitLLMQuery(); err != nil {
			t.Fatalf("nil AdmitLLMQuery: %v", err)
		}
		if err := b.CheckTokens(); err != nil {
			t.Fatalf("nil CheckTokens: %v", err)
		}
		b.RecordUsage(llm.Usage{TotalTokens: 50})
		b.RecordTokens(50)
		b.ResetTurn()
		refund, err := b.ReserveAgentRun()
		if err != nil {
			t.Fatalf("nil ReserveAgentRun: %v", err)
		}
		refund()
		if got := b.Snapshot(); got != (BudgetSnapshot{}) {
			t.Fatalf("nil Snapshot = %+v, want zero value", got)
		}
	})
}

func TestRootCodeBudget_ResetTurn(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC))
	deadline := clk.Now().Add(10 * time.Second)
	b := NewRootCodeBudget(BudgetConfig{
		MaxLLMQueries: 1,
		MaxAgentRuns:  1,
		MaxTokens:     100,
		Deadline:      deadline,
		Clock:         clk,
	})

	if err := b.AdmitLLMQuery(); err != nil {
		t.Fatalf("AdmitLLMQuery: %v", err)
	}
	if err := b.AdmitLLMQuery(); !errors.Is(err, ErrBudgetLLMQueriesExceeded) {
		t.Fatalf("second AdmitLLMQuery err = %v, want ErrBudgetLLMQueriesExceeded", err)
	}
	if _, err := b.ReserveAgentRun(); err != nil {
		t.Fatalf("ReserveAgentRun: %v", err)
	}
	if _, err := b.ReserveAgentRun(); !errors.Is(err, ErrBudgetAgentRunsExceeded) {
		t.Fatalf("second ReserveAgentRun err = %v, want ErrBudgetAgentRunsExceeded", err)
	}
	b.RecordTokens(100)
	if err := b.CheckTokens(); !errors.Is(err, ErrBudgetTokensExceeded) {
		t.Fatalf("CheckTokens before reset = %v, want ErrBudgetTokensExceeded", err)
	}

	b.ResetTurn()
	snap := b.Snapshot()
	if snap.LLMQueriesUsed != 0 || snap.AgentRunsUsed != 0 || snap.TokensUsed != 0 {
		t.Fatalf("snapshot after ResetTurn = %+v, want all per-turn counters zero", snap)
	}
	if snap.MaxLLMQueries != 1 || snap.MaxAgentRuns != 1 || snap.MaxTokens != 100 {
		t.Fatalf("snapshot after ResetTurn = %+v, want configured limits preserved", snap)
	}
	if snap.DeadlineUnixMS != deadline.UnixMilli() {
		t.Fatalf("DeadlineUnixMS = %d, want %d preserved", snap.DeadlineUnixMS, deadline.UnixMilli())
	}

	// Every counter is usable again from zero.
	if err := b.AdmitLLMQuery(); err != nil {
		t.Fatalf("AdmitLLMQuery after reset: %v", err)
	}
	if _, err := b.ReserveAgentRun(); err != nil {
		t.Fatalf("ReserveAgentRun after reset: %v", err)
	}
	if err := b.CheckTokens(); err != nil {
		t.Fatalf("CheckTokens after reset: %v", err)
	}

	// The deadline is not reset with the counters.
	clk.Advance(10 * time.Second)
	if err := b.CheckTokens(); !errors.Is(err, ErrBudgetDeadlineExceeded) {
		t.Fatalf("CheckTokens after deadline err = %v, want ErrBudgetDeadlineExceeded", err)
	}
}

func TestUsageBudgetTokens(t *testing.T) {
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
}
