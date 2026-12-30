package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/llm"
)

// TestRoundRecorder_FallbackTrickleNeverShadowsPrimaryPartial drives the real
// chain: the primary streams a long draft before dying mid-stream, the first
// fallback trickles a few bytes before dying the same way, and the second
// fallback is rejected at open. The round's salvage must be the primary's
// draft, and the steering group must be the primary — not whichever group
// happened to fail last.
func TestRoundRecorder_FallbackTrickleNeverShadowsPrimaryPartial(t *testing.T) {
	t.Parallel()
	primaryDraft := strings.Repeat("draft ", 200)
	const trickle = "he"
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "cut off", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"fallback-c": llm.ErrorFromHTTPStatus("openai", 403, "fallback-c denied", nil, nil),
		},
		script: map[string]func(*llm.ChanStream){
			"primary":    streamThenFail(primaryDraft, permErr),
			"fallback-b": streamThenFail(trickle, permErr),
		},
	}
	sess := unhealthyChainSession(t, a)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err == nil {
		t.Fatal("callModelWithFallback: got nil error, want the exhausted chain's last error")
	}

	rec := sess.roundSalvageRecorder()
	if rec == nil {
		t.Fatal("currentRoundRecord = nil, want the round's recorder")
	}
	if rec.GroupCount() != 3 {
		t.Fatalf("recorded groups = %d, want 3 (primary, fallback-b, fallback-c)", rec.GroupCount())
	}
	partial, from := rec.BestSalvage()
	if from == nil || partial == nil {
		t.Fatalf("BestSalvage = (%+v, %+v), want the primary group's draft", partial, from)
	}
	if from.Model != "primary" {
		t.Fatalf("salvage group = %q, want primary", from.Model)
	}
	if partial.Text() != primaryDraft {
		t.Fatalf("salvage text = %q, want the primary's draft", partial.Text())
	}
	if g := rec.SteeringGroup(); g == nil || g.Model != "primary" {
		t.Fatalf("SteeringGroup = %+v, want the primary group", g)
	}
	if !rec.HasConsumePhaseFailure() {
		t.Fatal("HasConsumePhaseFailure = false, want true (both streaming groups died mid-stream)")
	}
	// The chain walked on to fallback-c, which was rejected at open: it ran
	// last and contributed no salvage of its own.
	if sample := rec.QuotaSample(); sample.Model != "fallback-c" {
		t.Fatalf("last group = %q, want fallback-c (rejected at open)", sample.Model)
	}

	// Settling the round persists the primary's draft, and steers with the
	// draft-reuse wording that only a substantial salvage earns. The same
	// evidence composed over the fallback's trickle instead renders the
	// fragment wording, so the persisted steering proves the salvage carried
	// the draft's bytes rather than the trickle's or the rejected group's.
	before := len(sessionHistory(sess))
	sess.settleFailedRound(err)
	hist := sessionHistory(sess)
	if len(hist) != before+2 {
		t.Fatalf("settlement persisted %v, want a salvage turn and a steering turn", settledKinds(hist[before:]))
	}
	if got := hist[before].Message.Text(); got != primaryDraft {
		t.Errorf("salvaged turn carried %d bytes, want the %d-byte primary draft", len(got), len(primaryDraft))
	}
	steering := hist[before+1].Message.Text()
	if got := model.ComposeFailureSteering(rec, err, len(primaryDraft), sess.resultToolName()); got != steering {
		t.Errorf("persisted steering = %q, want the composition over the draft's bytes: %q", steering, got)
	}
	// The draft wording does not name a size; a fragment report does. The same
	// evidence over another substantial salvage must compose the identical
	// text, while the trickle's bytes compose something else.
	if other := model.ComposeFailureSteering(rec, err, len(primaryDraft)+4096, sess.resultToolName()); other != steering {
		t.Errorf("persisted steering = %q, varies with the salvage's size, want the size-independent draft wording: %q", steering, other)
	}
	if trickleSteering := model.ComposeFailureSteering(rec, err, len(trickle), sess.resultToolName()); trickleSteering == steering {
		t.Errorf("persisted steering = %q, equals the wording for a %d-byte fragment salvage", steering, len(trickle))
	}
}

// TestRoundRecorder_EmptyRecorderSettlesNothing: a round that dies before its
// first model call — a pre-flight failure, a spawn error, a tool gate — leaves
// the recorder with zero groups. The salvage accessors must read that as
// "nothing happened" rather than indexing into an empty slice, and both
// settlement paths must persist nothing: no salvage, no steering, and above all
// no phantom assistant turn claiming the model produced output it never
// produced.
func TestRoundRecorder_EmptyRecorderSettlesNothing(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	sess.beginRoundRecorder()

	rec := sess.roundSalvageRecorder()
	if rec == nil || rec.GroupCount() != 0 {
		t.Fatalf("recorder = %+v, want an empty one for a round that never called the model", rec)
	}
	if partial, from := rec.BestSalvage(); partial != nil || from != nil {
		t.Fatalf("BestSalvage on an empty recorder = (%+v, %+v), want (nil, nil)", partial, from)
	}
	if rec.HasConsumePhaseFailure() {
		t.Fatal("HasConsumePhaseFailure on an empty recorder = true, want false")
	}
	// A failure that never reached the provider is not a provider failure, so
	// the round is in the excluded class and settles nothing at all.
	abortErr := errors.New("round aborted before the model call")
	if got := model.ClassifySettlement(rec, abortErr, 0); got != model.SettleNone {
		t.Fatalf("ClassifySettlement on an empty recorder = %v, want SettleNone", got)
	}

	before := len(sessionHistory(sess))
	sess.settleFailedRound(abortErr)
	sess.settleInterruptedRound()

	hist := sessionHistory(sess)
	if len(hist) != before {
		t.Fatalf("settlement persisted %v on an empty recorder, want nothing", settledKinds(hist[before:]))
	}
}

// TestRoundRecorder_FreshPerRound: the recorder rides on the ROUND, so a
// multi-round turn never settles on a previous round's salvage — after two
// rounds the session holds only the second round's groups.
func TestRoundRecorder_FreshPerRound(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(shellExecCall("s1")) },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	))
	drainSessionEvents(sess)

	if _, err := sess.ProcessInput(context.Background(), "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	rec := sess.roundSalvageRecorder()
	if rec == nil {
		t.Fatal("currentRoundRecord = nil, want the last round's recorder")
	}
	if rec.GroupCount() != 1 {
		t.Fatalf("recorded groups = %d, want 1 (a per-turn recorder would have accumulated both rounds)", rec.GroupCount())
	}
}
