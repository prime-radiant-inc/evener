package agent

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

func TestTurnRunRoundProgression(t *testing.T) {
	t.Parallel()
	t.Run("user rounds subtract spent execution rounds", func(t *testing.T) {
		run := newTurnRun("hello", nil, EntryUserInput, nil)
		run.configureRounds(3, 1)
		if got := run.round; got != 0 {
			t.Fatalf("starting round = %d, want 0", got)
		}
		for want := range 2 {
			if !run.moreRounds() {
				t.Fatalf("round %d: rounds ended early", want)
			}
			if got := run.round; got != want {
				t.Fatalf("round index = %d, want %d", got, want)
			}
			run.afterRound()
		}
		if run.moreRounds() {
			t.Fatal("rounds continued past the configured cap minus spent rounds")
		}
	})

	t.Run("spent rounds clamp the cap at zero", func(t *testing.T) {
		run := newTurnRun("hello", nil, EntryUserInput, nil)
		run.configureRounds(2, 5)
		if run.moreRounds() {
			t.Fatal("a cap exhausted by earlier rounds still ran a round")
		}
	})

	t.Run("an unbounded user cap keeps running", func(t *testing.T) {
		run := newTurnRun("hello", nil, EntryUserInput, nil)
		run.configureRounds(-1, 0)
		for range 100 {
			if !run.moreRounds() {
				t.Fatal("unbounded user rounds ended")
			}
			run.afterRound()
		}
		if got := run.round; got != 100 {
			t.Fatalf("round index = %d, want 100", got)
		}
	})

}

func TestTurnRunRoundLimitOutcome(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.configureRounds(4, 4)
	boundary, err := run.finishRounds(false)
	if boundary {
		t.Fatal("user round exhaustion resumed a goal")
	}
	exhausted, ok := budgetExhaustionFromError(err)
	if !ok || exhausted.Budget != exhaustedBudgetToolRounds || exhausted.Limit != 4 || !exhausted.Resumable {
		t.Fatalf("outcome error = %#v, want a resumable tool-round exhaustion at 4", err)
	}
}

func TestTurnRunNoToolCallsRetryBudget(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	for i := 1; i <= maxEmptyRetries; i++ {
		dec := run.decideNoToolCalls(true, "communicate")
		if !dec.Retry {
			t.Fatalf("empty response %d was not retried", i)
		}
	}
	dec := run.decideNoToolCalls(true, "communicate")
	if dec.Retry || dec.TerminalKind != noToolTerminalEmptyExhausted {
		t.Fatalf("empty response past budget = %+v, want the empty terminal", dec)
	}

	bare := newTurnRun("hello", nil, EntryUserInput, nil)
	for i := 1; i <= maxBareTextRetries; i++ {
		dec := bare.decideNoToolCalls(false, "communicate")
		if !dec.Retry {
			t.Fatalf("bare text %d was not retried", i)
		}
	}
	bare.noteToolCallRound()
	for i := 1; i <= maxBareTextRetries; i++ {
		if dec := bare.decideNoToolCalls(false, "communicate"); !dec.Retry {
			t.Fatalf("bare text %d after a tool call was not retried: %+v", i, dec)
		}
	}
	dec = bare.decideNoToolCalls(false, "communicate")
	if dec.Retry || dec.TerminalKind != noToolTerminalBareTextExhausted {
		t.Fatalf("bare text past budget = %+v, want the bare-text terminal", dec)
	}
}

func TestTurnRunDelegateAttentionWithPendingWork(t *testing.T) {
	t.Parallel()
	var s *Session
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		s.enqueueJobNotification(jobNotification{JobID: "finished-during-attention"})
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
	run.configureRounds(3, 0)
	run.afterRound()
	run.afterRound()
	run.startRound(time.Unix(0, 0), 0)
	run.timings.LLMCall = 3 * time.Millisecond
	run.timings.ToolExec = 2 * time.Millisecond
	run.timings.Persistence = 1 * time.Millisecond
	run.timings.AfterAction = 4 * time.Millisecond
	run.timings.SystemPrompt = 1 * time.Millisecond
	got := run.finishRoundTimings(20*time.Millisecond, true)
	if got.Round != 2 || got.TotalRound != 20*time.Millisecond || got.LoopOverhead != 9*time.Millisecond {
		t.Fatalf("round timings = %+v, want round 2 with 20ms total and 9ms overhead", got)
	}
	if got.LLMCall != 3*time.Millisecond || got.ToolExec != 2*time.Millisecond ||
		got.Persistence != time.Millisecond || got.AfterAction != 4*time.Millisecond {
		t.Fatalf("round phase timings = %+v, want the recorded attempt and tool phases", got)
	}
}
