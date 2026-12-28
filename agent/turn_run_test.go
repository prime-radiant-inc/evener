package agent

import (
	"errors"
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
		if got := run.roundIndex(); got != 0 {
			t.Fatalf("starting round = %d, want 0", got)
		}
		for want := 0; want < 2; want++ {
			if !run.moreRounds() {
				t.Fatalf("round %d: rounds ended early", want)
			}
			if got := run.roundIndex(); got != want {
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
		if got := run.roundIndex(); got != 100 {
			t.Fatalf("round index = %d, want 100", got)
		}
	})

	t.Run("goal continuation clamps an unbounded cap", func(t *testing.T) {
		run := newTurnRun("", nil, EntryContinuation, nil)
		run.configureRounds(-1, 0)
		run.afterRound()
		run.afterRound()
		outcome := run.finishRounds(true)
		if !outcome.GoalBoundary || outcome.NoticeTurnLimit || outcome.Err != nil {
			t.Fatalf("live goal outcome = %+v, want goal boundary without notice or error", outcome)
		}
	})
}

func TestTurnRunRoundLimitOutcome(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.configureRounds(4, 0)
	run.lastText = "partial"
	run.noteToolProgress(true)
	outcome := run.finishRounds(false)
	if !outcome.NoticeTurnLimit || outcome.GoalBoundary {
		t.Fatalf("outcome = %+v, want a round-limit notice", outcome)
	}
	if outcome.MaxToolRounds != 4 {
		t.Fatalf("max tool rounds = %d, want 4", outcome.MaxToolRounds)
	}
	if outcome.Text != "partial" || !outcome.Progressed {
		t.Fatalf("outcome text/progress = %q/%v, want last text and progress", outcome.Text, outcome.Progressed)
	}
	exhausted, ok := budgetExhaustionFromError(outcome.Err)
	if !ok || exhausted.Budget != exhaustedBudgetToolRounds || exhausted.Limit != 4 || !exhausted.Resumable {
		t.Fatalf("outcome error = %#v, want a resumable tool-round exhaustion at 4", outcome.Err)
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

func TestTurnRunBareReplyDecision(t *testing.T) {
	t.Parallel()
	base := bareReplyInputs{UsesDefaultEnvelope: true}
	cases := []struct {
		name           string
		kind           EntryKind
		carrier        bool
		carrierAnswers bool
		inputs         bareReplyInputs
		want           bareReplyDecision
	}{
		{
			name:   "user default envelope sends a reply",
			kind:   EntryUserInput,
			inputs: base,
			want:   bareReplyDecision{Reply: true},
		},
		{
			name:           "steering carrier acknowledging while awaiting answer yields quietly",
			kind:           EntryUserInput,
			carrier:        true,
			carrierAnswers: false,
			inputs: bareReplyInputs{
				UsesDefaultEnvelope: true,
				AwaitingAnswer:      true,
			},
			want: bareReplyDecision{Quiet: true},
		},
		{
			name: "parent with drainable work yields quietly",
			kind: EntryUserInput,
			inputs: bareReplyInputs{
				ReportsToParent:     true,
				DrainableWork:       true,
				UsesDefaultEnvelope: true,
			},
			want: bareReplyDecision{Quiet: true},
		},
		{
			name: "parent with no drainable work sends a reply",
			kind: EntryUserInput,
			inputs: bareReplyInputs{
				ReportsToParent:     true,
				UsesDefaultEnvelope: true,
			},
			want: bareReplyDecision{Reply: true},
		},
		{
			name: "parent drainable-work error neither replies nor yields quietly",
			kind: EntryUserInput,
			inputs: bareReplyInputs{
				ReportsToParent:     true,
				WorkErr:             errors.New("job lookup failed"),
				UsesDefaultEnvelope: true,
			},
		},
		{
			name: "delegate attention allowed to yield quietly does",
			kind: EntryDelegateAttention,
			inputs: bareReplyInputs{
				ReportsToParent:   true,
				QuietYieldAllowed: true,
			},
			want: bareReplyDecision{Quiet: true},
		},
		{
			name: "notification after a terminal communicate yields quietly",
			kind: EntryNotification,
			inputs: bareReplyInputs{
				TerminalCommunicate: true,
			},
			want: bareReplyDecision{Quiet: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := newTurnRun("hello", nil, tc.kind, nil)
			if tc.carrier {
				run.setQueuedIdentity(queuedClientMutationIdentity{SteeringCarrier: true})
			}
			run.setCarrierAnswersAsk(tc.carrierAnswers)
			if got := run.decideBareReply(true, tc.inputs); got != tc.want {
				t.Fatalf("decision = %+v, want %+v", got, tc.want)
			}
			if got := run.decideBareReply(false, tc.inputs); got != (bareReplyDecision{}) {
				t.Fatalf("decision without a bare-text stop = %+v, want zero", got)
			}
		})
	}
}

func TestTurnRunBareTextStop(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.lastText = "hello"
	run.resp.Finish.Reason = llm.FinishReasonStop
	cls := responseClassification{}
	if !run.isBareTextStop(cls, false) {
		t.Fatal("a stopped non-empty response without calls was not a bare-text stop")
	}
	if run.isBareTextStop(cls, true) {
		t.Fatal("a communicated response was treated as an unhandled bare-text stop")
	}
	cls.NoContent = true
	if run.isBareTextStop(cls, false) {
		t.Fatal("an empty response was treated as bare text")
	}
	cls.NoContent = false
	cls.Calls = []llm.ToolCallData{{Name: "read_file"}}
	if run.isBareTextStop(cls, false) {
		t.Fatal("a response with tool calls was treated as bare text")
	}
	cls.Calls = nil
	run.lastText = " \n\t"
	if run.isBareTextStop(cls, false) {
		t.Fatal("a whitespace-only response was treated as bare text")
	}
	run.lastText = "hello"
	run.resp.Finish.Reason = llm.FinishReasonLength
	if run.isBareTextStop(cls, false) {
		t.Fatal("a length-limited response was treated as bare text")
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
			ids, retry := run.claimDocumentPayloadRetry(tooLarge, docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.claimDocumentPayloadRetry(tooLarge, docRequest)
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
			ids, retry := run.claimDocumentContextLengthRetry(tooLarge, docRequest)
			if !retry || len(ids) != 1 || ids[0] != "doc-1" {
				return false
			}
			_, retry = run.claimDocumentContextLengthRetry(tooLarge, docRequest)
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

	t.Run("image cap retries stay within budget", func(t *testing.T) {
		run := newTurnRun("hello", nil, EntryUserInput, nil)
		for i := 0; i < maxImageCapRecoveryRetries; i++ {
			if !run.canRetryImageCap() {
				t.Fatalf("image cap retry %d was refused early", i)
			}
			run.noteImageCapRetry()
		}
		if run.canRetryImageCap() {
			t.Fatal("image cap retries exceeded the bound")
		}
	})
}

func TestTurnRunAttemptResultKeepsAttemptModel(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	primary := &provider.Profile{}
	used := &provider.Profile{}
	req := llm.Request{Model: "picked-model"}
	resp := llm.Response{Message: llm.Assistant("answer")}
	run.acceptAttempt(attemptOutcome{
		Profile:       primary,
		UsedProfile:   used,
		System:        "system",
		Request:       req,
		ModelResponse: sessionModelResponse{Response: resp},
		Metadata:      ModelAttemptMetadata{RequestModel: "picked-model"},
		Resp:          resp,
	})
	if run.profile != primary || run.usedProfile != used {
		t.Fatal("attempt profiles were not recorded")
	}
	if run.dispatchProfile() != used {
		t.Fatal("tool dispatch did not use the model that answered")
	}
	if run.req.Model != "picked-model" || run.resp.Text() != "answer" {
		t.Fatalf("attempt result = %q/%q, want the recorded request and response", run.req.Model, run.resp.Text())
	}
	run.acceptAttempt(attemptOutcome{Profile: primary, System: "system", Resp: resp})
	if run.dispatchProfile() != primary {
		t.Fatal("tool dispatch did not fall back to the round profile without a used profile")
	}
}

func TestTurnRunToolRoundDecisions(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.startRound(0, time.Unix(0, 0), 2)
	if run.askedThisRound(2) {
		t.Fatal("an unchanged ask count was treated as a new question")
	}
	if !run.askedThisRound(3) {
		t.Fatal("a higher ask count was not treated as a new question")
	}
	if !run.batchStopYieldsToQuietBoundary(true, false) {
		t.Fatal("a batch stop without a new question did not clear the quiet boundary")
	}
	if run.batchStopYieldsToQuietBoundary(true, true) {
		t.Fatal("a batch stop with a new question cleared the quiet boundary")
	}
	if run.batchStopYieldsToQuietBoundary(false, false) {
		t.Fatal("a round with no batch stop cleared the quiet boundary")
	}
	if !run.observerYields(true, false) || !run.observerYields(false, true) || run.observerYields(false, false) {
		t.Fatal("observer yield decision did not match the cut signals")
	}
	notification := newTurnRun("", nil, EntryNotification, nil)
	if notification.notificationsInterpose(3) {
		t.Fatal("a notification turn interposed another notification")
	}
	if !run.notificationsInterpose(1) {
		t.Fatal("a user input round did not interpose pending notifications")
	}

	run.tracker = retryTracker{consecutiveEmpty: 2, consecutiveBareText: 3}
	run.noteToolCallRound()
	if run.tracker.consecutiveEmpty != 0 || run.tracker.consecutiveBareText != 0 {
		t.Fatalf("tool call did not reset consecutive retry counters: %+v", run.tracker)
	}
	run.noteToolProgress(false)
	if run.progressed {
		t.Fatal("non-progressing tools were recorded as progress")
	}
	run.noteToolProgress(true)
	run.noteToolProgress(false)
	if !run.progressed {
		t.Fatal("tool progress did not accumulate for the input")
	}
}

func TestTurnRunRoundTimings(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.startRound(2, time.Unix(0, 0), 0)
	run.noteLLMCall(3 * time.Millisecond)
	run.noteToolExec(2 * time.Millisecond)
	run.notePersistence(1 * time.Millisecond)
	run.noteAfterAction(4 * time.Millisecond)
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
