package agent

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/askargs"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// executeAskUserCall runs one ask_user call through the session's real registry.
func executeAskUserCall(t *testing.T, sess *Session, args map[string]any) tool.ExecResult {
	t.Helper()
	return sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
}

// TestRegisterAskTool_AbortError covers the deps.abort error path: a closed
// session refuses ask_user before recording anything.
func TestRegisterAskTool_AbortError(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	if !hasToolDef(sess.reg.Definitions(), "ask_user") {
		t.Fatal("ask_user not registered")
	}
	sess.Close()
	res := executeAskUserCall(t, sess, agenttest.AskUserArgsValid())
	if !res.IsError {
		t.Fatalf("expected abort error, got result=%+v", res)
	}
}

// TestRegisterAskTool_NonInteractive covers the NonInteractive guard.
func TestRegisterAskTool_NonInteractive(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{NonInteractive: true})
	registerAskTool(sess.reg, sess, newToolDeps(sess))
	res := executeAskUserCall(t, sess, agenttest.AskUserArgsValid())
	if !res.IsError {
		t.Fatal("expected unavailable error for non-interactive session")
	}
}

// TestAskUserAcceptsItsOwnErrorExample: a rejected ask_user call shows the model
// this example to copy, so the tool must accept it.
func TestAskUserAcceptsItsOwnErrorExample(t *testing.T) {
	t.Parallel()
	var example map[string]any
	if err := json.Unmarshal([]byte(askargs.MinimalExampleQuestionsArray()), &example); err != nil {
		t.Fatalf("example is not a JSON object: %v", err)
	}
	sess := newAskTestSession(t, SessionConfig{})
	res := executeAskUserCall(t, sess, example)
	if res.IsError {
		t.Fatalf("ask_user rejected its own example: %+v", res)
	}
}

// TestPendingAskArguments_AvailableWithNoEventConsumer proves an external
// ask-responder (evener run --ask-responder) can read the full pending
// ask_user questions from durable session state, with NOBODY ever reading
// Session.Events() — the event channel is best-effort (session_events.go:
// "a full buffer drops"), so a caller for whom missing one would leave state
// permanently wrong (a real pending question the responder never sees) must
// not depend on it. registerAskTool's Exec records each call's own
// arguments into this state the moment it runs, independent of whether
// anything ever drains the event stream.
func TestPendingAskArguments_AvailableWithNoEventConsumer(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess := newSession(t, withSteps(func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }))
	// No goroutine, no select, nothing: sess.Events() is never called.

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	pending := sess.PendingAskArguments()
	if len(pending) != 1 {
		t.Fatalf("PendingAskArguments = %d entries, want 1", len(pending))
	}
	questions, err := ParseAskUserCallArguments(pending[0])
	if err != nil {
		t.Fatalf("ParseAskUserCallArguments(PendingAskArguments()[0]): %v", err)
	}
	if len(questions) != 1 || questions[0].Question != "Which datastore for the ingest path?" {
		t.Fatalf("questions = %+v", questions)
	}
	if len(questions[0].Options) != 2 || questions[0].Options[0].Description == "" {
		t.Fatalf("option detail lost: %+v", questions[0].Options)
	}
}

// TestPendingAskArguments_OneEntryPerCallInOrder: two ask_user calls in one
// round record two entries, in call order, each parseable to its own
// question — a responder answering the whole round needs every call's
// questions, not just the first.
func TestPendingAskArguments_OneEntryPerCallInOrder(t *testing.T) {
	t.Parallel()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2 := agenttest.AskUserCall("ask2", agenttest.AskUserArgsTwoQuestions())
	sess := newSession(t, withSteps(func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1, ask2) }))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db and a name", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	pending := sess.PendingAskArguments()
	if len(pending) != 2 {
		t.Fatalf("PendingAskArguments = %d entries, want 2", len(pending))
	}
	q1, err := ParseAskUserCallArguments(pending[0])
	if err != nil || len(q1) != 1 {
		t.Fatalf("first entry = %+v, %v", q1, err)
	}
	q2, err := ParseAskUserCallArguments(pending[1])
	if err != nil || len(q2) != 2 {
		t.Fatalf("second entry = %+v, %v", q2, err)
	}
}

// TestPendingAskArguments_ClearedByAnsweringSteeringCarrierNotStale:
// processOneInput's steering-carrier entry clear (session_lifecycle.go)
// used to assign s.askPending = nil directly, bypassing the shared
// setAskPendingLocked/clearAskPending path — leaving askPendingCallArgs
// holding the PREVIOUS call's arguments after the clear. Driven through
// the real steering-carrier entry point (AcceptClientMutationSteer,
// claimSteeringCarrierTurn, acceptSteeringCarrierInput — the same
// production path TestAskUser_RestoreResolvesAcrossUserSteer drives, minus
// its restore/assert tail), a new ask_user call the carrier's own turn
// posts must not sit alongside that stale entry.
func TestPendingAskArguments_ClearedByAnsweringSteeringCarrierNotStale(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2 := agenttest.AskUserCall("ask2", agenttest.AskUserArgsTwoQuestions())
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask2) })
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(sess.PendingAskArguments()); got != 1 {
		t.Fatalf("pre-carrier PendingAskArguments = %d, want 1 (test setup broken)", got)
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-1",
		Input:            clientMutationInput("please hold", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	// Drive processOneInput's own steering-carrier entry clear directly: a
	// context carrying "steer-1"'s identity (now a real journal record, so
	// steeringCarrierClaimAnswersAsk resolves it as answering, not failing
	// closed on an unknown id) through ProcessInputKind, the same context
	// shape ProcessPendingUserInput/acceptUserInputWithSkillSelection build
	// for a claimed carrier (session_client_mutation_queue.go's
	// withQueuedClientMutation), without those callers' own additional
	// clearing paths in between.
	carrierCtx := withQueuedClientMutation(ctx, queuedInput{ClientMutationID: "steer-1", SteeringCarrier: true})
	if _, err := sess.ProcessInputKind(carrierCtx, "", nil, EntryUserInput); err != nil {
		t.Fatalf("ProcessInputKind (carrier turn): %v", err)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider saw %d requests, want 2 (test setup broken)", got)
	}
	pending := sess.PendingAskArguments()
	if len(pending) != 1 {
		t.Fatalf("PendingAskArguments after the new ask_user call = %d entries, want 1 (only the new call, no stale leftover)", len(pending))
	}
	questions, err := ParseAskUserCallArguments(pending[0])
	if err != nil || len(questions) != 2 {
		t.Fatalf("new call's questions = %+v, %v, want the two-question call (agenttest.AskUserArgsTwoQuestions)", questions, err)
	}
}

// TestPendingAskArguments_ClearedWithAskPending: answering the question
// clears PendingAskArguments the same moment it clears askPending, so a
// caller reading it after the reply never sees stale questions.
func TestPendingAskArguments_ClearedWithAskPending(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	comm := communicateCall("c1", "Using Postgres.")
	sess := newSession(t, withSteps(
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) },
	))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(sess.PendingAskArguments()) != 1 {
		t.Fatal("want the pending call recorded before the reply")
	}
	if _, err := sess.ProcessInput(ctx, "Postgres", nil); err != nil {
		t.Fatalf("ProcessInput (reply): %v", err)
	}
	if got := sess.PendingAskArguments(); len(got) != 0 {
		t.Fatalf("PendingAskArguments after the reply = %+v, want empty", got)
	}
}

// TestSetAskPendingLockedAlwaysClearsCallArgs pins setAskPendingLocked's own
// invariant directly, isolated from any masking a later admission clear in
// a full round might otherwise apply: every REPLACEMENT of the pending-ask
// set — a clear (nil), or a restore re-derivation's rebuilt []askQuestion —
// must also clear askPendingCallArgs. A rebuilt slice carries parsed
// questions, never the calls' original JSON, so a live-only cache that no
// longer matches what is pending is worse than an absent one. This is the
// exact property session_lifecycle.go's steering-carrier entry clear and
// session_state.go's restored-failure boundary used to violate by assigning
// s.askPending directly.
func TestSetAskPendingLockedAlwaysClearsCallArgs(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	res := executeAskUserCall(t, sess, agenttest.AskUserArgsValid())
	if res.IsError {
		t.Fatalf("ask_user call errored: %s", res.Output)
	}
	if got := len(sess.PendingAskArguments()); got != 1 {
		t.Fatalf("PendingAskArguments = %d, want 1 (test setup broken)", got)
	}

	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{Question: "rebuilt from history, no raw args"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()

	if got := len(sess.PendingAskArguments()); got != 0 {
		t.Fatalf("PendingAskArguments after setAskPendingLocked = %d entries, want 0 (stale call args from the previous call)", got)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount after setAskPendingLocked = %d, want 1 (the rebuilt question)", got)
	}
}

// abortError is a simple error type used by tests that need a named non-nil error.
type abortError string

func (e abortError) Error() string { return string(e) }
