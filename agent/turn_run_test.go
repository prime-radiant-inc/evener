package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

func TestTurnRunRoundLimitOutcome(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.rounds = turn.NewRounds(false, 4, 4)
	finished, err := run.finishRounds(false)
	if finished.GoalBoundary {
		t.Fatal("user round exhaustion resumed a goal")
	}
	exhausted, ok := budgetExhaustionFromError(err)
	if !ok || exhausted.Budget != exhaustedBudgetToolRounds || exhausted.Limit != 4 || !exhausted.Resumable {
		t.Fatalf("outcome error = %#v, want a resumable tool-round exhaustion at 4", err)
	}
}

func TestTurnRunDelegateAttentionWithPendingWork(t *testing.T) {
	t.Parallel()
	var s *Session
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		s.enqueueJobNotification(delivery.JobNotification{JobID: "finished-during-attention"})
		return bareTextResponse("Attention prose", llm.FinishReasonStop)
	})
	s, _, lease := newAttentionDelegateTestSession(t, t.TempDir(), adapter)
	ctx := context.WithValue(tripwireCtx(t), delegateRunLeaseContextKey{}, lease)
	text, _, err := s.processOneInput(ctx, "inspect attention", nil, EntryDelegateAttention, nil)
	if err != nil {
		t.Fatal(err)
	}
	if text != "" || !s.quietlyYielded() || s.peekNotifications() != 1 || len(adapter.Requests()) != 1 {
		t.Fatalf("text=%q quiet=%v pending=%d requests=%d", text, s.quietlyYielded(), s.peekNotifications(), len(adapter.Requests()))
	}
}

func TestTurnRunAttemptResultKeepsAttemptModel(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	primary := &provider.Profile{}
	used := &provider.Profile{}
	run.accepted = attemptResult{profile: primary, usedProfile: used}
	if run.dispatchProfile() != used {
		t.Fatal("tool dispatch did not use the model that answered")
	}
	run.accepted = attemptResult{profile: primary}
	if run.dispatchProfile() != primary {
		t.Fatal("tool dispatch did not fall back to the round profile without a used profile")
	}
}
