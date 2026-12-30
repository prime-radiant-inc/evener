package agent

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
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

func TestTurnRunAttemptRecoveryDecisions(t *testing.T) {
	t.Parallel()
	docRequest := llm.Request{Messages: []llm.Message{{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     "doc-1",
				ImageData:      []byte("%PDF-1.7"),
				ImageMediaType: "application/pdf",
			},
		}},
	}}}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "payload too large", nil, nil)
	localCompaction := &llm.ContextBudgetError{Limit: "max_input"}

	for _, tc := range []struct {
		name  string
		check func(*turnRun) bool
	}{
		{"local admission compaction claims once", func(run *turnRun) bool {
			if !run.claimLocalAdmissionCompaction(localCompaction, true) {
				return false
			}
			return !run.claimLocalAdmissionCompaction(localCompaction, true)
		}},
		{"local admission compaction needs a context manager", func(run *turnRun) bool {
			return !run.claimLocalAdmissionCompaction(localCompaction, false)
		}},
		{"preview context retry needs an uncached tail", func(run *turnRun) bool {
			if !run.needsPreviewContextRetry(tooLarge, llm.Request{UncachedTailMessages: 1}) {
				return false
			}
			return !run.needsPreviewContextRetry(tooLarge, llm.Request{})
		}},
		{"document payload retry claims once and names the document", func(run *turnRun) bool {
			if _, retry := run.claimDocumentRetry(false, docRequest); retry {
				return false
			}
			ids, retry := run.claimDocumentRetry(isDocumentPayloadSizeRejection(tooLarge), docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.claimDocumentRetry(isDocumentPayloadSizeRejection(tooLarge), docRequest)
			return !retry
		}},
		{"provider context recovery claims once and needs a context manager", func(run *turnRun) bool {
			if run.claimProviderContextRecovery(tooLarge, false) {
				return false
			}
			if !run.claimProviderContextRecovery(tooLarge, true) {
				return false
			}
			return !run.claimProviderContextRecovery(tooLarge, true)
		}},
		{"context-length document retry claims once", func(run *turnRun) bool {
			ids, retry := run.claimDocumentRetry(isProviderContextLengthError(tooLarge), docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.claimDocumentRetry(isProviderContextLengthError(tooLarge), docRequest)
			return !retry
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newTurnRun("hello", nil, EntryUserInput, nil)
			if !tc.check(run) {
				t.Fatal("recovery decision did not hold")
			}
		})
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

func TestTurnRunRoundTimings(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.rounds = turn.NewRounds(false, 3, 0)
	var got events.RoundTimings
	calls := 0
	_, atLimit, err := run.rounds.Run(func() turn.RoundResult {
		run.startRound(time.Unix(0, 0), 0)
		if calls >= 3 || run.timings.Round != calls {
			t.Fatalf("round %d on call %d", run.timings.Round, calls)
		}
		calls++
		run.timings.LLMCall = 3 * time.Millisecond
		run.timings.ToolExec = 2 * time.Millisecond
		run.timings.Persistence = 1 * time.Millisecond
		run.timings.AfterAction = 4 * time.Millisecond
		run.timings.SystemPrompt = 1 * time.Millisecond
		got = run.finishRoundTimings(20*time.Millisecond, true)
		return turn.NextRound()
	})
	if !atLimit || err != nil {
		t.Fatalf("atLimit=%t, err=%v", atLimit, err)
	}
	if got.Round != 2 || got.TotalRound != 20*time.Millisecond || got.LoopOverhead != 9*time.Millisecond {
		t.Fatalf("round timings = %+v, want round 2 with 20ms total and 9ms overhead", got)
	}
	if got.LLMCall != 3*time.Millisecond || got.ToolExec != 2*time.Millisecond ||
		got.Persistence != time.Millisecond || got.AfterAction != 4*time.Millisecond {
		t.Fatalf("round phase timings = %+v, want the recorded attempt and tool phases", got)
	}
}
