package codemode

import (
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
)

func TestRootCodeBudget_ChildScopesChargeParentAndEnforceTighterCaps(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clk := agenttest.NewFakeClockAt(now)
	root := NewRootCodeBudget(BudgetConfig{
		MaxLLMQueries: 10,
		MaxAgentRuns:  10,
		MaxTokens:     1000,
		Deadline:      now.Add(10 * time.Minute),
		Clock:         clk,
	})

	child := root.Child(BudgetConfig{
		MaxLLMQueries: 2,
		MaxTokens:     300,
		Deadline:      now.Add(2 * time.Minute),
	})

	// Effective snapshot clamps remaining to child's tighter bounds.
	snap := child.Snapshot()
	if snap.LLMQueriesRemaining != 2 || snap.TokensRemaining != 300 || snap.AgentRunsRemaining != 10 {
		t.Fatalf("child initial Snapshot = %+v, want queries=2 tokens=300 agents=10", snap)
	}
	if snap.RemainingMS == nil || *snap.RemainingMS != (2*time.Minute).Milliseconds() {
		t.Fatalf("child RemainingMS = %v, want %d", snap.RemainingMS, (2 * time.Minute).Milliseconds())
	}

	// Reserve on child charges both child and root.
	rec1, err := child.ReserveLLMQuery(150)
	if err != nil {
		t.Fatalf("child ReserveLLMQuery #1: %v", err)
	}
	rec1(120)

	if rs := root.Snapshot(); rs.LLMQueriesUsed != 1 || rs.TokensUsed != 120 {
		t.Fatalf("root after child query #1 = %+v, want queries=1 tokens=120", rs)
	}
	if cs := child.Snapshot(); cs.LLMQueriesUsed != 1 || cs.TokensUsed != 120 || cs.TokensRemaining != 180 {
		t.Fatalf("child after query #1 = %+v, want queries=1 tokens=120 remaining=180", cs)
	}

	// Exceeding child's token cap fails without leaking a charge on root.
	if _, err := child.ReserveLLMQuery(200); !errors.Is(err, ErrBudgetTokensExceeded) {
		t.Fatalf("child over-cap ReserveLLMQuery err = %v, want ErrBudgetTokensExceeded", err)
	}
	if rs := root.Snapshot(); rs.LLMQueriesUsed != 1 || rs.TokensReserved != 0 {
		t.Fatalf("root leaked reservation after child refusal: %+v", rs)
	}

	// Second valid query succeeds; third hits child query cap while root still has 8 left.
	rec2, err := child.ReserveLLMQuery(100)
	if err != nil {
		t.Fatalf("child ReserveLLMQuery #2: %v", err)
	}
	rec2(100)
	if _, err := child.ReserveLLMQuery(10); !errors.Is(err, ErrBudgetLLMQueriesExceeded) {
		t.Fatalf("child query #3 err = %v, want ErrBudgetLLMQueriesExceeded", err)
	}
	if rs := root.Snapshot(); rs.LLMQueriesRemaining != 8 {
		t.Fatalf("root LLMQueriesRemaining = %d, want 8", rs.LLMQueriesRemaining)
	}

	// Parent refusal rolls back child reservation cleanly.
	otherChild := root.Child(BudgetConfig{MaxTokens: 900})
	if _, err := otherChild.ReserveModelTokens(850); !errors.Is(err, ErrBudgetTokensExceeded) {
		t.Fatalf("otherChild exceeding root tokens err = %v, want ErrBudgetTokensExceeded", err)
	}
	if os := otherChild.Snapshot(); os.TokensReserved != 0 || os.TokensRemaining != 780 {
		t.Fatalf("otherChild after parent refusal = %+v, want reserved=0 effective remaining=780", os)
	}

	// Child deadline fires before parent deadline.
	clk.Advance(3 * time.Minute)
	if _, err := child.ReserveModelTokens(1); !errors.Is(err, ErrBudgetDeadlineExceeded) {
		t.Fatalf("expired child err = %v, want ErrBudgetDeadlineExceeded", err)
	}
	// Root itself is still live for 7 more minutes.
	recRoot, err := root.ReserveModelTokens(10)
	if err != nil {
		t.Fatalf("root ReserveModelTokens after child deadline expired: %v", err)
	}
	recRoot(10)
}
