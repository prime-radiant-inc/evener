package admission_test

import (
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func askStep(llm.Request) llm.Response {
	return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
}

// The second step traps an extra round before an exhausted script could
// obscure the boundary failure with an unrelated bare-text retry.
func TestAskUser_EarlyAskStillEndsTurn(t *testing.T) {
	t.Parallel()
	sess, f := newAdmissionSession(t, "", askStep, func(llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call: the model had a read_file call queued for round 2, but an early ask must still end the turn at its own round's boundary")
		return llm.Response{}
	})

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "which db should we use?", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (an early ask still ends the turn at its round's boundary)", got)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, agent.SessionAwaiting)
	}
}

// A terminal communicate delivers its message while the ask keeps the
// session awaiting input.
func TestAskUser_ComposesWithCommunicate(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	message := t.Name()
	comm := agenttest.CommunicateCall("c1", message)
	sess, f := newAdmissionSession(t, "", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask, comm)
	})

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if strings.TrimSpace(out) != message {
		t.Fatalf("ProcessInput returned %q, want the communicate message delivered", out)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state = %q, want %q (the ask overrides communicate's idle boundary)", got, agent.SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

// The entry gate must refuse a continuation regardless of who offered it.
func TestAskUser_EntryGateRefusesContinuationWake(t *testing.T) {
	t.Parallel()
	sess, f := newAdmissionSession(t, "", askStep, func(llm.Request) llm.Response {
		t.Fatalf("should not reach a model call: the entry gate must refuse EntryContinuation while awaiting")
		return llm.Response{}
	})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state before entry-gate probe = %q, want %q", got, agent.SessionAwaiting)
	}

	out, err := sess.ProcessInputKind(ctx, "continue toward the goal", nil, agent.EntryContinuation)
	if err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation) while awaiting returned an error: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("ProcessInputKind(EntryContinuation) while awaiting returned %q, want empty (no-op)", out)
	}
	if got := sess.State(); got != agent.SessionAwaiting {
		t.Fatalf("state after refused continuation wake = %q, want %q (must not flip)", got, agent.SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests after refused continuation wake = %d, want 1 (no model call)", got)
	}
}

func sessionAwaitingAnswer(t *testing.T) *agent.Session {
	t.Helper()
	s, _ := newAdmissionSession(t, t.TempDir(), askStep)
	if _, err := s.ProcessInput(tripwireCtx(t), "which db should we use?", nil); err != nil {
		t.Fatalf("initial ProcessInput: %v", err)
	}
	if question, _ := s.PendingAskSnapshot(); question == nil || question.Count != 1 {
		t.Fatalf("initial pending question = %+v, want one", question)
	}
	if got := s.State(); got != agent.SessionAwaiting {
		t.Fatalf("pre-restore state = %q, want %q", got, agent.SessionAwaiting)
	}
	return s
}

func TestAskUser_RestoreRederivesAwaiting(t *testing.T) {
	t.Parallel()
	sess := sessionAwaitingAnswer(t)
	meta, dir := sess.Meta(), sess.StateDir()
	sess.Close()

	restored, _ := restoreAdmissionSession(t, meta, dir)

	if got := restored.State(); got != agent.SessionAwaiting {
		t.Fatalf("restored state = %q, want %q", got, agent.SessionAwaiting)
	}
}

func TestAskFenceRestartRevisionCollisionRefused(t *testing.T) {
	t.Parallel()
	s := sessionAwaitingAnswer(t)
	dir := s.StateDir()
	generation, err := schema.NextBootGeneration(dir, s.ID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	s.SetBootGeneration(appwire.BootGeneration(generation))
	_, before := s.PendingAskSnapshot()
	meta := s.Meta()
	s.Close()
	restored, _ := restoreAdmissionSession(t, meta, dir)
	generation, err = schema.NextBootGeneration(dir, restored.ID(), 0)
	if err != nil {
		t.Fatal(err)
	}
	restored.SetBootGeneration(appwire.BootGeneration(generation))
	_, after := restored.PendingAskSnapshot()
	if before.Revision != after.Revision || before.BootGeneration == after.BootGeneration || !reflect.DeepEqual(before.Calls, after.Calls) {
		t.Fatalf("collision scenario missing: before=%+v after=%+v", before, after)
	}
	_, err = restored.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "pre-restart-answer", Input: []appwire.InputItem{{Type: "text", Text: "answer"}},
		ExpectedAskRevision: &before.Revision, ExpectedAskBootGeneration: before.BootGeneration,
	})
	requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
	question, state := restored.PendingAskSnapshot()
	if question == nil || question.Count != 1 || len(state.Calls) != 1 || state.Calls[0].CallID != "ask1" {
		t.Fatalf("survivors=%+v question=%+v", state, question)
	}
}

func TestAskFenceSnapshotRestoreOmitsLiveOnlyTruthFlags(t *testing.T) {
	t.Parallel()
	s := sessionAwaitingAnswer(t)
	live, _ := s.PendingAskSnapshot()
	if live.Complete == nil || live.Truncated == nil {
		t.Fatal("live flags absent")
	}
	meta, dir := s.Meta(), s.StateDir()
	s.Close()
	restored, _ := restoreAdmissionSession(t, meta, dir)
	question, state := restored.PendingAskSnapshot()
	if question == nil || question.Complete != nil || question.Truncated != nil || question.TurnID != live.TurnID || question.CallID != live.CallID || state.CompositeTotal != 1 {
		t.Fatalf("restored truth flags fabricated question=%+v state=%+v", question, state)
	}
}
