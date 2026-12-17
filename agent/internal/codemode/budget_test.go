package codemode

import (
	"context"
	"errors"
	"testing"
)

func TestRootCodeBudget_QueryAndAgentRunCaps(t *testing.T) {
	t.Parallel()

	t.Run("defaults and snapshot", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{})

		snap := b.Snapshot()
		if snap.MaxLLMQueries != DefaultMaxTreeLLMQueries {
			t.Fatalf("MaxLLMQueries = %d, want %d", snap.MaxLLMQueries, DefaultMaxTreeLLMQueries)
		}
		if snap.MaxAgentRuns != DefaultMaxTreeAgentRuns {
			t.Fatalf("MaxAgentRuns = %d, want %d", snap.MaxAgentRuns, DefaultMaxTreeAgentRuns)
		}
		if snap.LLMQueriesRemaining != DefaultMaxTreeLLMQueries ||
			snap.AgentRunsRemaining != DefaultMaxTreeAgentRuns {
			t.Fatalf("unexpected initial remaining snapshot: %+v", snap)
		}
	})

	t.Run("query cap and agent run cap with refund", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{
			MaxLLMQueries: 1,
			MaxAgentRuns:  1,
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
	})

	t.Run("context helpers are nil-safe", func(t *testing.T) {
		t.Parallel()
		if got := RootBudgetFromContext(context.Background()); got != nil {
			t.Fatalf("expected nil budget from empty context, got %v", got)
		}
		bg := context.Background()
		if got := WithRootBudget(bg, nil); got != bg {
			t.Fatal("WithRootBudget with nil budget must return ctx unchanged")
		}

		b := NewRootCodeBudget(BudgetConfig{MaxLLMQueries: 5})
		ctx := WithRootBudget(context.Background(), b)
		if RootBudgetFromContext(ctx) != b {
			t.Fatal("RootBudgetFromContext did not return attached budget")
		}
	})

	t.Run("nil receiver methods are no-ops", func(t *testing.T) {
		t.Parallel()
		var b *RootCodeBudget
		if err := b.AdmitLLMQuery(); err != nil {
			t.Fatalf("nil AdmitLLMQuery: %v", err)
		}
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
	b := NewRootCodeBudget(BudgetConfig{
		MaxLLMQueries: 1,
		MaxAgentRuns:  1,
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

	b.ResetTurn()
	snap := b.Snapshot()
	if snap.LLMQueriesUsed != 0 || snap.AgentRunsUsed != 0 {
		t.Fatalf("snapshot after ResetTurn = %+v, want all per-turn counters zero", snap)
	}
	if snap.MaxLLMQueries != 1 || snap.MaxAgentRuns != 1 {
		t.Fatalf("snapshot after ResetTurn = %+v, want configured limits preserved", snap)
	}

	// Every counter is usable again from zero.
	if err := b.AdmitLLMQuery(); err != nil {
		t.Fatalf("AdmitLLMQuery after reset: %v", err)
	}
	if _, err := b.ReserveAgentRun(); err != nil {
		t.Fatalf("ReserveAgentRun after reset: %v", err)
	}
}
