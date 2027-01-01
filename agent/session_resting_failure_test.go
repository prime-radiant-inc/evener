package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// transcriptFailureTurns returns every TurnFailure entry recorded in a
// session's transcript.
func transcriptFailureTurns(t *testing.T, path string) []schema.Turn {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var out []schema.Turn
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnFailure {
			out = append(out, entry.Turn)
		}
	}
	return out
}

// newTranscriptSession starts a served session with adapter registered on a
// fresh state dir and in-memory session metadata, so a transcript test can
// drive one scripted turn and read the written transcript back.
func newTranscriptSession(t *testing.T, adapter llm.ProviderAdapter, policy *llm.RetryPolicy) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(adapter)
	cfg := SessionConfig{
		StateDir: dir,
		testOnly: testConfig{metaFS: afero.NewMemMapFs()},
	}
	if policy != nil {
		cfg.LLMRetryPolicy = policy
	}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)
	return sess
}

// kata mcgh: a terminal provider failure must be written to the transcript,
// not merely broadcast live. Before this, the transcript stopped at the
// USER_INPUT entry and a reload showed a prompt with no answer and no error —
// indistinguishable from a hang.
func TestProviderErrorPersistsFailedTurn(t *testing.T) {
	t.Parallel()
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := newTranscriptSession(t, &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil),
	}, &policy)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected provider error from ProcessInput")
	}
	tpath := sess.TranscriptPath()
	sess.Close()

	failures := transcriptFailureTurns(t, tpath)
	if len(failures) != 1 {
		t.Fatalf("TurnFailure entries: got %d, want 1", len(failures))
	}
	got := failures[0]
	if got.Error == nil {
		t.Fatal("TurnFailure entry carries no Error diagnostic")
	}
	if got.Error.Message == "" {
		t.Error("TurnFailure diagnostic has an empty Message")
	}
	// The human-readable text also rides the message so every renderer that
	// only reads turn text still shows the failure.
	if got.Message.Text() != got.Error.Message {
		t.Errorf("turn text = %q, want it to match the diagnostic message %q", got.Message.Text(), got.Error.Message)
	}
	if got.Error.Cause == nil {
		t.Fatal("TurnFailure diagnostic has no structured Cause; the live error event carries one")
	}
	if want := "provider"; got.Error.Cause.Kind != want {
		t.Errorf("Cause.Kind = %q, want %q", got.Error.Cause.Kind, want)
	}
	if want := "openai"; got.Error.Cause.Provider != want {
		t.Errorf("Cause.Provider = %q, want %q", got.Error.Cause.Provider, want)
	}
	if want := "gpt-5.2"; got.Error.Cause.Model != want {
		t.Errorf("Cause.Model = %q, want %q", got.Error.Cause.Model, want)
	}
	if want := 403; got.Error.Cause.Status != want {
		t.Errorf("Cause.Status = %d, want %d", got.Error.Cause.Status, want)
	}
}

// A user cancellation is not a failure. The live projector deliberately routes
// it to a warning and lets the interrupted SessionEnd own the turn's terminal
// state, so the transcript must not claim the turn broke either.
func TestCancelledTurnPersistsNoFailedTurn(t *testing.T) {
	t.Parallel()
	sess := newTranscriptSession(t, newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("hi back") }), nil)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("happy turn: %v", err)
	}

	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := sess.ProcessInput(cancelledCtx, "again", nil); err == nil {
		t.Fatal("expected context.Canceled from ProcessInput")
	}
	tpath := sess.TranscriptPath()
	sess.Close()

	if failures := transcriptFailureTurns(t, tpath); len(failures) != 0 {
		t.Fatalf("cancellation recorded %d TurnFailure entries, want 0: %+v", len(failures), failures)
	}
}

// A persisted failure is presentational. It must never be replayed to the
// model as conversation, exactly like the TurnModelSwitch marker.
func TestExpandHistoryDropsFailedTurns(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hi")),
		{
			Kind:    schema.TurnFailure,
			Message: llm.System("provider error: access denied"),
			Error:   &schema.TurnFailureInfo{Message: "provider error: access denied"},
		},
		schema.NewTurn(schema.TurnUserInput, llm.User("still there?")),
	}

	msgs := replay.Expand(history, replay.Scope{})

	if len(msgs) != 2 {
		t.Fatalf("replay.Expand produced %d messages, want 2 (the failure marker must be dropped)", len(msgs))
	}
	for _, m := range msgs {
		if m.Text() == "provider error: access denied" {
			t.Fatal("replay.Expand sent the failure marker to the model")
		}
	}
}

// failureJSON is a failure summary as the wire carries it.
func failureJSON(t *testing.T, failure *appwire.ThreadFailure) string {
	t.Helper()
	raw, err := json.Marshal(failure)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A session resting on a failed turn summarizes it for its row (S1c): the
// failure's headline and its structured cause, and never its message ("sign-in
// rejected" here), which can quote a provider's error body. The next turn to
// start clears it.
func TestRestingFailure_SummarizesTheFailedTurnUntilTheNextTurn(t *testing.T) {
	t.Parallel()
	sess := failingThenRecoveringSession(t, t.TempDir())
	defer sess.Close()
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("a session that has not failed rests on %s", failureJSON(t, got))
	}
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	want := `{"title":"Provider error","cause":{"kind":"provider","provider":"openai","model":"test-model","status":403}}`
	if got := failureJSON(t, sess.RestingFailure()); got != want {
		t.Fatalf("RestingFailure = %s, want %s", got, want)
	}
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("after the next clean turn RestingFailure = %s, want none", failureJSON(t, got))
	}
}

// A question still pending outranks the failure: the session reads awaiting on
// the wire, and its row names the question, not the failure (S1c).
func TestRestingFailure_NoneWhileAQuestionWaits(t *testing.T) {
	t.Parallel()
	sess := failedCarrierWithPendingQuestion(t, t.TempDir(), SessionConfig{})
	defer sess.Close()
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("RestingFailure with a pending question = %s, want none", failureJSON(t, got))
	}
}

// A daemon restarted after a failed turn summarizes the failure the live
// session did: restore rebuilds the history the summary reads (S1c).
func TestRestingFailure_SurvivesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := failingThenRecoveringSession(t, dir)
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	live := sess.RestingFailure()
	if live == nil {
		t.Fatal("the live session summarizes no failure")
	}
	restored, _ := restoreClosedSession(t, sess, dir, "test-model")
	if got, want := failureJSON(t, restored.RestingFailure()), failureJSON(t, live); got != want {
		t.Fatalf("restored RestingFailure = %s, want the live %s", got, want)
	}
}

// A failure recorded with no diagnostic (a legacy entry) still reads Failed on
// the wire, and has nothing to summarize.
func TestRestingFailure_NoneForAFailureWithNoDiagnostic(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.mu.Lock()
	sess.history = append(sess.history, schema.NewTurn(schema.TurnUserInput, llm.User("go")), schema.NewTurn(schema.TurnFailure, llm.System("it broke")))
	sess.mu.Unlock()
	if got := sess.restingWireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("RestingWireState = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("RestingFailure = %s, want none: the failure recorded no diagnostic", failureJSON(t, got))
	}
}

// TestRestingStateLiveMatchesRestore replays every generated input history
// through the live settle and through a restore of the saved session, and
// requires the two to rest in the same state. Live settle reads pending asks;
// restore re-derives them from the transcript, so a
// divergence here is a session that rests differently after a daemon restart.
func TestRestingStateLiveMatchesRestore(t *testing.T) {
	t.Parallel()
	type move struct {
		name string
		step func(llm.Request) llm.Response
	}
	finals := []move{
		{name: "plain reply", step: func(llm.Request) llm.Response { return agenttest.FinalResponse("answer") }},
		{name: "quiet wait", step: func(llm.Request) llm.Response {
			return quietYieldResponse("rest-wait", `{"content":"waiting on timer","next":"log_quietly_and_end_turn"}`)
		}},
		{name: "ask_user", step: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		}},
	}
	// Each prelude is a first input that leaves the session resting somewhere,
	// so the generated final input runs on top of a non-empty history.
	preludes := []move{
		{name: "fresh session"},
		{name: "after a reply", step: finals[0].step},
		{name: "after a quiet wait", step: finals[1].step},
		{name: "after a pending question", step: finals[2].step},
	}
	for _, prelude := range preludes {
		for _, final := range finals {
			t.Run(prelude.name+"/"+final.name, func(t *testing.T) {
				t.Parallel()
				var steps []func(llm.Request) llm.Response
				if prelude.step != nil {
					steps = append(steps, prelude.step)
				}
				steps = append(steps, final.step)
				live, restored := restoreAfter(t, steps, func(ctx context.Context, sess *Session) {
					// A quiet wait on an initiating turn is legitimate only while
					// something can wake the session; arm a timer so every scripted
					// ending is admitted. The watch does not affect the settle state
					// this test compares.
					if _, err := sess.jobManager.configureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
						t.Fatal(err)
					}
					inputs := []string{"final input"}
					if prelude.step != nil {
						inputs = []string{"prelude input", "final input"}
					}
					for _, in := range inputs {
						if _, err := sess.ProcessInput(ctx, in, nil); err != nil {
							t.Fatal(err)
						}
					}
				})
				if live != restored {
					t.Fatalf("live settle rests %q but restore rests %q", live, restored)
				}
			})
		}
	}
}
