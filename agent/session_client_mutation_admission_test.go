package agent

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// The turn ID returned to a client must never alias a transcript entry ID.
func TestClientMutation_StartReceiptTurnIDIsOutsideTheEntryIndexNamespace(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	sess.SetClientMutationStartWakeFunc(func() {})

	response, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "namespace-check",
		Input:            []appwire.InputItem{{Type: "text", Text: "answer"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if response.Receipt.TurnID == "" {
		t.Fatal("start receipt carried no turn id")
	}
	for entryIndex := 1; entryIndex <= 500; entryIndex++ {
		if response.Receipt.TurnID == fmt.Sprintf("turn_%d", entryIndex) {
			t.Fatalf("start receipt turn id %q is the id transcript entry %d carries", response.Receipt.TurnID, entryIndex)
		}
	}
}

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
