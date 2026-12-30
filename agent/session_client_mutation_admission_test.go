package agent

import (
	"context"
	"errors"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func newFinalSlotSession(t *testing.T) *Session {
	t.Helper()
	sess := newSession(t, withConfig(SessionConfig{
		MaxTurns:         1,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	return sess
}

func TestClientMutation_BudgetRejectionSurvivesSlotRelease(t *testing.T) {
	t.Parallel()
	for _, method := range []string{appwire.MethodTurnQueue, appwire.MethodTurnStart} {
		t.Run(method, func(t *testing.T) {
			sess := newFinalSlotSession(t)
			if err := sess.Enqueue(t.Context(), "holder"); err != nil {
				t.Fatal(err)
			}
			try := func(id string) error {
				input := []appwire.InputItem{{Type: "text", Text: "retry"}}
				if method == appwire.MethodTurnQueue {
					_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: input})
					return err
				}
				_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: input})
				return err
			}
			assertClientMutationConflict(t, try("rejected"))
			if _, _, err := sess.CancelQueued(t.Context(), 0, sess.QueueIDs()[0]); err != nil {
				t.Fatal(err)
			}

			// The budget now admits a new request. Only the journal can refuse the retry.
			wire := assertClientMutationConflict(t, try("rejected"))
			if data, ok := appwire.ErrorDataOf(wire.Data); !ok || data.Cause != appwire.JournaledRejectionCause {
				t.Fatalf("replayed rejection data = %+v", wire.Data)
			}
			if err := try("fresh"); err != nil {
				t.Fatalf("new request after releasing the slot: %v", err)
			}
		})
	}
}

func TestClientMutation_BudgetSerializesConcurrentFinalSlot(t *testing.T) {
	t.Parallel()
	sess := newFinalSlotSession(t)
	queue := func(id string) error {
		_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: id,
			Input:            []appwire.InputItem{{Type: "text", Text: id}},
		})
		return err
	}

	start := make(chan struct{})
	ids := [...]string{"mutation-a", "mutation-b"}
	var errs [len(ids)]error
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			<-start
			errs[i] = queue(id)
		})
	}
	close(start)
	wg.Wait()

	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("queue results = %v, want exactly one winner", errs)
	}
	rejected := 0
	if errs[0] == nil {
		rejected = 1
	}
	assertClientMutationConflict(t, errs[rejected])
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || admission.ReservedTurns(&snapshot) != 1 {
		t.Fatalf("durable final-slot state: depth=%d reserved=%d", len(snapshot.InputQueue), admission.ReservedTurns(&snapshot))
	}
	id := ids[rejected]
	if got := snapshot.Journal[id].OperationState; got != mutationstore.OperationRejected {
		t.Fatalf("journal state for %s = %q, want rejection", id, got)
	}
	assertClientMutationConflict(t, queue(id))
}

func TestClientMutation_BudgetSerializesDirectTurnAgainstQueuedFinalSlot(t *testing.T) {
	t.Parallel()
	sess := newFinalSlotSession(t)
	start := make(chan struct{})
	results := make(chan error, 2)

	go func() {
		<-start
		results <- sess.claimDirectClientMutationTurn(0, true)
	}()
	go func() {
		<-start
		_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue-final-slot",
			Input:            []appwire.InputItem{{Type: "text", Text: "queued"}},
		})
		results <- err
	}()
	close(start)

	var accepted, rejected int
	for range 2 {
		err := <-results
		if err == nil {
			accepted++
		} else {
			rejected++
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("accepted=%d rejected=%d, want exactly one final-slot winner", accepted, rejected)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.AcceptedTurns + admission.ReservedTurns(&snapshot); got != 1 {
		t.Fatalf("durable turn allocation = %d, want 1", got)
	}
}

func TestClientMutation_CancelPublicPathReleasesDurableReservation(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "cancel me"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := sess.QueueIDs()[0]

	removed, images, err := sess.CancelQueued(context.Background(), 0, id)
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if removed != "cancel me" || images != 0 {
		t.Fatalf("removed=(%q,%d), want (cancel me,0)", removed, images)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 2 {
		t.Fatalf("durable cancel state: depth=%d revision=%d, want 0 and 2", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if got := admission.ReservedTurns(&snapshot); got != 0 {
		t.Fatalf("reserved turns after cancel = %d, want 0", got)
	}
}

func TestClientMutation_DrainPublicPathReleasesDurableReservations(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	markProcessing(sess)

	if err := sess.DrainAsSteer(context.Background()); err != nil {
		t.Fatalf("DrainAsSteer: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 3 {
		t.Fatalf("durable drain state: depth=%d revision=%d, want 0 and 3", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if got := admission.ReservedTurns(&snapshot); got != 0 {
		t.Fatalf("reserved turns after drain = %d, want 0", got)
	}
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
}

func TestClientMutation_PromotePublicPathReleasesDurableReservation(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "promote me"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := sess.QueueIDs()[0]
	markProcessing(sess)

	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, id); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 2 {
		t.Fatalf("durable promote state: depth=%d revision=%d, want 0 and 2", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if got := admission.ReservedTurns(&snapshot); got != 0 {
		t.Fatalf("reserved turns after promote = %d, want 0", got)
	}
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
}

func newIdleStartSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	s := newSkillSelectionDiskSession(t, dir, &agenttest.ScriptedAdapter{Provider: "anthropic"})
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	return s
}

func requireIdleStartBusy(t *testing.T, err error) appwire.ErrorData {
	t.Helper()
	wire := requireWireCode(t, err, appwire.CodeConflict)
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy {
		t.Fatalf("wire.Data = %#v, want EvenerErrorInfo == %q", wire.Data, appwire.ErrorTargetBusy)
	}
	return data
}

func idleStartParams(id string) appwire.TurnStartParams {
	return appwire.TurnStartParams{
		ClientMutationID: id,
		Input:            []appwire.InputItem{{Type: "text", Text: "scheduled prompt"}},
		RequireIdle:      true,
	}
}

func TestAcceptClientMutationStart_RequireIdle(t *testing.T) {
	t.Parallel()

	t.Run("accepts clean idle session and replays idempotently while active", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		first, err := s.AcceptClientMutationStart(idleStartParams("mut-idle-1"))
		if err != nil {
			t.Fatalf("AcceptClientMutationStart(idle) = %v, want nil", err)
		}
		if first.Turn.ID == "" {
			t.Fatal("first.Turn.ID is empty")
		}
		// Replay of the same ClientMutationID must succeed even though the turn is now active.
		replay, err := s.AcceptClientMutationStart(idleStartParams("mut-idle-1"))
		if err != nil {
			t.Fatalf("replay AcceptClientMutationStart = %v, want nil", err)
		}
		if replay.Turn.ID != first.Turn.ID {
			t.Fatalf("replay turn ID = %q, want %q", replay.Turn.ID, first.Turn.ID)
		}
		// A distinct RequireIdle mutation while active must reject with ErrorTargetBusy.
		_, err = s.AcceptClientMutationStart(idleStartParams("mut-idle-2"))
		requireIdleStartBusy(t, err)
	})

	t.Run("rejects when interrupt fence is pending", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1"}
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		_, err := s.AcceptClientMutationStart(idleStartParams("mut-fence"))
		requireIdleStartBusy(t, err)
	})

	t.Run("accepts empty-queue post-Stop session and preserves QueueHeld", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		// Simulate InterruptClientMutation + admission.FinalizeInterrupt leaving
		// QueueHeld=true on an empty queue (e.g. after max_run timeout or empty-queue Stop).
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.QueueHeld = true
			snap.InputQueue = nil
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		res, err := s.AcceptClientMutationStart(idleStartParams("mut-empty-queue-held"))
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
		s := newIdleStartSession(t)
		s.mu.Lock()
		s.questions.Replace([]admission.AskQuestion{{Header: "q", Question: "Proceed?"}})
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		_, err := s.AcceptClientMutationStart(idleStartParams("mut-ask"))
		requireIdleStartBusy(t, err)
	})

	t.Run("rejects awaitingAnswer", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		s.mu.Lock()
		s.questions.SetAwaitingAnswer(true, "turn-await")
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		_, err := s.AcceptClientMutationStart(idleStartParams("mut-await"))
		requireIdleStartBusy(t, err)
	})

	t.Run("rejects pending escalation", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		s.mu.Lock()
		s.pendingEscalations = map[string]*escalationWaiter{"esc-1": {}}
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		_, err := s.AcceptClientMutationStart(idleStartParams("mut-esc"))
		requireIdleStartBusy(t, err)
	})

	t.Run("rejects resting queue and preserves QueueHeld", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.QueueHeld = true
			snap.InputQueue = []mutationstore.QueueEntry{{ID: "q-1", ClientMutationID: "m-q"}}
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		_, err := s.AcceptClientMutationStart(idleStartParams("mut-queue"))
		requireIdleStartBusy(t, err)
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
				s := newIdleStartSession(t)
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
				_, err := s.AcceptClientMutationStart(idleStartParams("mut-" + tc.name))
				requireIdleStartBusy(t, err)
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
		s := newIdleStartSession(t)
		s.cfg.MaxTurns = 1
		if err := s.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
			snap.AcceptedTurns = 1
			return nil
		}); err != nil {
			t.Fatalf("mutate: %v", err)
		}
		_, err := s.AcceptClientMutationStart(idleStartParams("mut-budget"))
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

	assertBusyAndNotJournaled := func(t *testing.T, s *Session, id string) {
		t.Helper()
		_, err := s.AcceptClientMutationStart(idleStartParams(id))
		data := requireIdleStartBusy(t, err)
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
		s := newIdleStartSession(t)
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
		res, err := s.AcceptClientMutationStart(idleStartParams("mut-fence-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after fence clear = (%+v, %v), want accepted turn", res, err)
		}
	})

	t.Run("idle blocked escalation retries after clear", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		s.mu.Lock()
		s.pendingEscalations = map[string]*escalationWaiter{"esc-1": {}}
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		assertBusyAndNotJournaled(t, s, "mut-escalation-retry")
		s.mu.Lock()
		s.pendingEscalations = nil
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		res, err := s.AcceptClientMutationStart(idleStartParams("mut-escalation-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after escalation clear = (%+v, %v), want accepted turn", res, err)
		}
	})

	t.Run("active turn retries after idle", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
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
		res, err := s.AcceptClientMutationStart(idleStartParams("mut-active-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after turn idle = (%+v, %v), want accepted turn", res, err)
		}
	})
}
