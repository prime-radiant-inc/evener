package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func TestAcceptClientMutationStart_RequireIdle(t *testing.T) {
	t.Parallel()

	newSess := func(t *testing.T) *Session {
		t.Helper()
		dir := t.TempDir()
		s := newSkillSelectionDiskSession(t, dir, &agenttest.ScriptedAdapter{Provider: "anthropic"})
		if err := s.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		return s
	}

	assertBusyError := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected ErrorTargetBusy refusal, got nil")
		}
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("err = %T (%v), want appwire.WireError", err, err)
		}
		if wire.Code != appwire.CodeConflict {
			t.Fatalf("wire.Code = %d, want CodeConflict (%d)", wire.Code, appwire.CodeConflict)
		}
		data, ok := appwire.ErrorDataOf(wire.Data)
		if !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy {
			t.Fatalf("wire.Data = %#v, want EvenerErrorInfo == %q", wire.Data, appwire.ErrorTargetBusy)
		}
	}

	startParams := func(id string) appwire.TurnStartParams {
		return appwire.TurnStartParams{
			ClientMutationID: id,
			Input:            []appwire.InputItem{{Type: "text", Text: "scheduled prompt"}},
			RequireIdle:      true,
		}
	}

	t.Run("accepts clean idle session and replays idempotently while active", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		first, err := s.AcceptClientMutationStart(startParams("mut-idle-1"))
		if err != nil {
			t.Fatalf("AcceptClientMutationStart(idle) = %v, want nil", err)
		}
		if first.Turn.ID == "" {
			t.Fatal("first.Turn.ID is empty")
		}
		// Replay of the same ClientMutationID must succeed even though the turn is now active.
		replay, err := s.AcceptClientMutationStart(startParams("mut-idle-1"))
		if err != nil {
			t.Fatalf("replay AcceptClientMutationStart = %v, want nil", err)
		}
		if replay.Turn.ID != first.Turn.ID {
			t.Fatalf("replay turn ID = %q, want %q", replay.Turn.ID, first.Turn.ID)
		}
		// A distinct RequireIdle mutation while active must reject with ErrorTargetBusy.
		_, err = s.AcceptClientMutationStart(startParams("mut-idle-2"))
		assertBusyError(t, err)
	})

	t.Run("rejects when interrupt fence is pending", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1"}
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		_, err := s.AcceptClientMutationStart(startParams("mut-fence"))
		assertBusyError(t, err)
	})

	t.Run("accepts empty-queue post-Stop session and preserves QueueHeld", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		// Simulate InterruptClientMutation + admission.FinalizeInterrupt leaving
		// QueueHeld=true on an empty queue (e.g. after max_run timeout or empty-queue Stop).
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.QueueHeld = true
			snap.InputQueue = nil
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		res, err := s.AcceptClientMutationStart(startParams("mut-empty-queue-held"))
		if err != nil {
			t.Fatalf("AcceptClientMutationStart(empty queue with QueueHeld=true) = %v, want nil", err)
		}
		if res.Turn.ID == "" {
			t.Fatal("expected non-empty Turn.ID")
		}
		var held bool
		s.clientMutations.Read(func(snap *mutationstore.Snapshot) {
			held = snap.QueueHeld
		})
		if !held {
			t.Fatal("QueueHeld was cleared by accepted RequireIdle start; must preserve Stop hold")
		}
	})

	t.Run("rejects pending ask_user without clearing state", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		s.mu.Lock()
		s.questions.Replace([]admission.AskQuestion{{Header: "q", Question: "Proceed?"}})
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		_, err := s.AcceptClientMutationStart(startParams("mut-ask"))
		assertBusyError(t, err)
	})

	t.Run("rejects awaitingAnswer", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		s.mu.Lock()
		s.questions.SetAwaitingAnswer(true, "turn-await")
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		_, err := s.AcceptClientMutationStart(startParams("mut-await"))
		assertBusyError(t, err)
	})

	t.Run("rejects pending escalation", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		s.mu.Lock()
		s.pendingEscalations = map[string]*escalationWaiter{"esc-1": {}}
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		_, err := s.AcceptClientMutationStart(startParams("mut-esc"))
		assertBusyError(t, err)
	})

	t.Run("rejects resting queue and preserves QueueHeld", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.QueueHeld = true
			snap.InputQueue = []mutationstore.QueueEntry{{ID: "q-1", ClientMutationID: "m-q"}}
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		_, err := s.AcceptClientMutationStart(startParams("mut-queue"))
		assertBusyError(t, err)
		var held bool
		s.clientMutations.Read(func(snap *mutationstore.Snapshot) {
			held = snap.QueueHeld
		})
		if !held {
			t.Fatal("QueueHeld was cleared by rejected RequireIdle start")
		}
	})

	t.Run("rejects Stop-parked steering and whiteboard note and preserves SteeringHeld", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			method string
		}{
			{"start", appwire.MethodTurnStart},
			{"queue", appwire.MethodTurnQueue},
			{"steer", appwire.MethodTurnSteer},
			{"promote", appwire.MethodTurnPromoteQueuedAsSteer},
			{"drain", appwire.MethodTurnDrainAsSteer},
			{"whiteboard_note", appwire.MethodNotesHumanSet},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				s := newSess(t)
				if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
					snap.SteeringHeld = true
					snap.PendingExecutions["parked-1"] = appwire.PendingMutation{
						ClientMutationID: "parked-1",
						Method:           tc.method,
						ExecutionState:   "accepted",
					}
					return nil
				}); err != nil {
					t.Fatalf("mutate: %v", err)
				}
				_, err := s.AcceptClientMutationStart(startParams("mut-" + tc.name))
				assertBusyError(t, err)
				var held bool
				s.clientMutations.Read(func(snap *mutationstore.Snapshot) {
					held = snap.SteeringHeld
				})
				if !held {
					t.Fatalf("SteeringHeld was cleared by rejected RequireIdle start (%s)", tc.name)
				}
			})
		}
	})

	t.Run("maps MaxTurns exhaustion to a journaled conflict", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		s.cfg.MaxTurns = 1
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.AcceptedTurns = 1
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		_, err := s.AcceptClientMutationStart(startParams("mut-budget"))
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("err = %v, want WireError", err)
		}
		data, ok := appwire.ErrorDataOf(wire.Data)
		if !ok || data.EvenerErrorInfo != appwire.ErrorConflict {
			t.Fatalf("wire.Data = %#v, want EvenerErrorInfo == %q", wire.Data, appwire.ErrorConflict)
		}
		if wire.Code != appwire.CodeConflict || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Fatalf("wire.Code = %d outcome = %q, want conflict + not accepted", wire.Code, data.MutationOutcome)
		}
		if data.Cause != appwire.JournaledRejectionCause {
			t.Fatalf("Cause = %q, want %q", data.Cause, appwire.JournaledRejectionCause)
		}
	})
}

func TestAcceptClientMutationStart_RequireIdleRefusalsAreNotJournaled(t *testing.T) {
	t.Parallel()

	newSess := func(t *testing.T) *Session {
		t.Helper()
		dir := t.TempDir()
		s := newSkillSelectionDiskSession(t, dir, &agenttest.ScriptedAdapter{Provider: "anthropic"})
		if err := s.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		return s
	}
	params := func(id string) appwire.TurnStartParams {
		return appwire.TurnStartParams{
			ClientMutationID: id,
			Input:            []appwire.InputItem{{Type: "text", Text: "scheduled prompt"}},
			RequireIdle:      true,
		}
	}
	assertBusyAndNotJournaled := func(t *testing.T, s *Session, id string) {
		t.Helper()
		_, err := s.AcceptClientMutationStart(params(id))
		if err == nil {
			t.Fatal("AcceptClientMutationStart = nil, want ErrorTargetBusy")
		}
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("err = %T (%v), want appwire.WireError", err, err)
		}
		data, ok := appwire.ErrorDataOf(wire.Data)
		if wire.Code != appwire.CodeConflict || !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy {
			t.Fatalf("wire = %+v data=%+v, want typed target busy", wire, data)
		}
		if data.Cause == appwire.JournaledRejectionCause {
			t.Fatalf("transient RequireIdle refusal carried journaled rejection cause: %+v", data)
		}
		s.clientMutations.Read(func(snap *mutationstore.Snapshot) {
			if _, exists := snap.Journal[id]; exists {
				t.Fatalf("transient RequireIdle refusal journaled %q: %+v", id, snap.Journal[id])
			}
		})
	}

	t.Run("interrupt fence retries after clear", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1"}
			return nil
		}); err != nil {
			t.Fatalf("mutate fence: %v", err)
		}
		assertBusyAndNotJournaled(t, s, "mut-fence-retry")
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.InterruptFence = nil
			return nil
		}); err != nil {
			t.Fatalf("clear fence: %v", err)
		}
		res, err := s.AcceptClientMutationStart(params("mut-fence-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after fence clear = (%+v, %v), want accepted turn", res, err)
		}
	})

	t.Run("idle blocked escalation retries after clear", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		s.mu.Lock()
		s.pendingEscalations = map[string]*escalationWaiter{"esc-1": {}}
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		assertBusyAndNotJournaled(t, s, "mut-escalation-retry")
		s.mu.Lock()
		s.pendingEscalations = nil
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		res, err := s.AcceptClientMutationStart(params("mut-escalation-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after escalation clear = (%+v, %v), want accepted turn", res, err)
		}
	})

	t.Run("active turn retries after idle", func(t *testing.T) {
		t.Parallel()
		s := newSess(t)
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.ActiveTurnID = "turn-live"
			return nil
		}); err != nil {
			t.Fatalf("set active turn: %v", err)
		}
		assertBusyAndNotJournaled(t, s, "mut-active-retry")
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.ActiveTurnID = ""
			return nil
		}); err != nil {
			t.Fatalf("clear active turn: %v", err)
		}
		res, err := s.AcceptClientMutationStart(params("mut-active-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after turn idle = (%+v, %v), want accepted turn", res, err)
		}
	})
}
