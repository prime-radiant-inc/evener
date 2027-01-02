package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/llm"
)

// ── Client mutation: queue ───────────────────────────────────────────────────

func TestClientMutation_QueuePublicPathUsesDurableAuthority(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)

	if err := sess.Enqueue(context.Background(), "durable follow-up"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("durable queue length = %d, want 1", len(snapshot.InputQueue))
	}
	if snapshot.QueueRevision != 1 {
		t.Fatalf("durable queue revision = %d, want 1", snapshot.QueueRevision)
	}
	entry := snapshot.InputQueue[0]
	if entry.ID == "" {
		t.Fatal("durable queue entry has no stable ID")
	}
	if entry.ClientMutationID == "" {
		t.Fatal("durable queue entry has no client mutation ID")
	}
	if len(entry.Input) != 1 || entry.Input[0].Type != "text" || entry.Input[0].Text != "durable follow-up" {
		t.Fatalf("durable queue input = %#v, want text input", entry.Input)
	}
}

func TestClientMutation_QueuePublicationRejectsOlderRevision(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "durable"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	sess.admission.RecordQueueRevision(2)
	unlockQueue := sess.admission.HoldQueueEventsLock()
	sess.mu.Lock()
	sess.inbox.ReflectClientInput([]queuedInput{{ID: "newer", Text: "newer projection"}})
	sess.mu.Unlock()
	unlockQueue()

	sess.reflectDurableInputQueue()
	if got := sess.QueueTexts(); len(got) != 1 || got[0] != "newer projection" {
		t.Fatalf("older revision clobbered newer projection: %#v", got)
	}
}

func TestClientMutation_QueuePushAndReadNameEachSender(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "human input"); err != nil {
		t.Fatal(err)
	}
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	evs, stop := captureEvents(sess)
	_, err := sess.AcceptClientMutationQueueAs(appwire.TurnQueueParams{
		ClientMutationID: "manager-input",
		Input:            []appwire.InputItem{{Type: "text", Text: "manager input"}},
	}, manager)
	stop()
	if err != nil {
		t.Fatal(err)
	}
	want := []appwire.SessionActor{{Kind: "human"}, admission.WireActor(manager)}
	projector := appprojector.NewAppEventProjector(sess.ID(), "local:"+sess.ID())
	var pushed appwire.QueueState
	for _, ev := range *evs {
		if ev.Kind == events.EventQueueChanged {
			pushed = projector.Project(ev)[0].Params.(appwire.ThreadQueueChangedParams).Queue
		}
	}
	queue, _ := sess.ClientMutationProjection()
	if !slices.Equal(pushed.Actors, want) || !slices.Equal(queue.Actors, want) {
		t.Fatalf("queue actors: push=%v read=%v, want %v", pushed.Actors, queue.Actors, want)
	}
}

func TestClientMutation_QueueReplayDoesNotDuplicateEffect(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-replay",
		Input:            []appwire.InputItem{{Type: "text", Text: "once"}},
	}

	first, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("first queue: %v", err)
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replayed queue: %v", err)
	}
	if first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("first disposition = %q, want applied", first.Receipt.Disposition)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
		t.Fatalf("replay duplicated effect: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
}

func TestClientMutation_DrainRejectsStaleQueueRevisionDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "queued"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-stale",
		ExpectedQueueRevision: 0,
	})
	assertClientMutationConflict(t, err)
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
		t.Fatalf("stale drain changed queue: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if snapshot.Journal["drain-stale"].OperationState != mutationstore.OperationRejected {
		t.Fatalf("stale drain state = %q, want rejected", snapshot.Journal["drain-stale"].OperationState)
	}
}

func TestClientMutation_DrainPreservesMessageBoundaries(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	_, revision := enqueueAlphaAndBravo(t, sess)

	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-boundaries",
		ExpectedQueueRevision: revision,
		Input:                 []appwire.InputItem{{Type: "text", Text: "charlie"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	pending := sess.clientMutations.Snapshot().PendingExecutions["drain-boundaries"]
	queued := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
	if queued.Text != "alpha\n\nbravo\n\ncharlie" {
		t.Fatalf("drained text = %q, want blank-line message boundaries", queued.Text)
	}
}

// enqueueAlphaAndBravo queues alpha and bravo behind an active turn and returns
// their client mutation IDs and resulting queue revision.
func enqueueAlphaAndBravo(t *testing.T, sess *Session) ([]string, uint64) {
	t.Helper()
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	wantConsumed := make([]string, len(snapshot.InputQueue))
	for i, entry := range snapshot.InputQueue {
		wantConsumed[i] = entry.ClientMutationID
	}
	return wantConsumed, snapshot.QueueRevision
}

// latestQueueChangedData returns the last QueueChanged payload one operation
// published, failing when it published none.
func latestQueueChangedData(t *testing.T, captured []events.SessionEvent, operation string) events.QueueChangedData {
	t.Helper()
	var latest *events.QueueChangedData
	for _, ev := range captured {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatalf("no QueueChanged event observed for the %s", operation)
	}
	return *latest
}

// TestClientMutation_DrainEmitsConsumedClientMutationIDs (issue #1704) verifies
// the drain's own QueueChanged push names the client mutation ids it consumed,
// so a client can settle those optimistic records by positive evidence instead
// of inferring consumption from sequence order.
func TestClientMutation_DrainEmitsConsumedClientMutationIDs(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	wantConsumed, revision := enqueueAlphaAndBravo(t, sess)

	evs, stop := captureEvents(sess)
	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-consumed",
		ExpectedQueueRevision: revision,
	})
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}

	latest := latestQueueChangedData(t, *evs, "drain")
	if !slices.Equal(latest.ConsumedClientMutationIDs, wantConsumed) {
		t.Fatalf("ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, wantConsumed)
	}
}

// TestClientMutation_DrainReplayCarriesConsumedClientMutationIDs (issue #1704)
// verifies the consumed ids ride the durable mutation result: a replayed
// drain (no fresh push, since reflectDurableInputQueue never runs on replay)
// still reports them, so a client whose first receipt was lost can settle
// those optimistic records from the retry's own response.
func TestClientMutation_DrainReplayCarriesConsumedClientMutationIDs(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	wantConsumed, revision := enqueueAlphaAndBravo(t, sess)
	params := appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-replay-consumed",
		ExpectedQueueRevision: revision,
	}

	first, err := sess.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	if !slices.Equal(first.Receipt.ConsumedClientMutationIDs, wantConsumed) {
		t.Fatalf("first receipt ConsumedClientMutationIDs = %v, want %v", first.Receipt.ConsumedClientMutationIDs, wantConsumed)
	}

	replayed, err := sess.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer (replay): %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	if !slices.Equal(replayed.Receipt.ConsumedClientMutationIDs, wantConsumed) {
		t.Fatalf("replayed receipt ConsumedClientMutationIDs = %v, want %v", replayed.Receipt.ConsumedClientMutationIDs, wantConsumed)
	}
}

func TestClientMutation_CancelEmitsConsumedClientMutationID(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	entry := sess.clientMutations.Snapshot().InputQueue[0]
	params := appwire.TurnCancelQueuedParams{
		ClientMutationID: "cancel-consumed",
		Index:            0,
		ExpectedEntryID:  entry.ID,
	}

	evs, stop := captureEvents(sess)
	first, err := sess.AcceptClientMutationCancelQueued(params)
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(first.Receipt.ConsumedClientMutationIDs, want) {
		t.Fatalf("receipt ConsumedClientMutationIDs = %v, want %v", first.Receipt.ConsumedClientMutationIDs, want)
	}
	latest := latestQueueChangedData(t, *evs, "cancellation")
	if want := []string{entry.ClientMutationID}; !slices.Equal(latest.ConsumedClientMutationIDs, want) {
		t.Fatalf("push ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, want)
	}

	replayed, err := sess.AcceptClientMutationCancelQueued(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued (replay): %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(replayed.Receipt.ConsumedClientMutationIDs, want) {
		t.Fatalf("replayed ConsumedClientMutationIDs = %v, want %v", replayed.Receipt.ConsumedClientMutationIDs, want)
	}
}

func TestClientMutation_PromoteEmitsConsumedClientMutationID(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	entry := sess.clientMutations.Snapshot().InputQueue[0]
	params := appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "promote-consumed",
		Index:            0,
		ExpectedEntryID:  entry.ID,
	}

	evs, stop := captureEvents(sess)
	first, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(first.Receipt.ConsumedClientMutationIDs, want) {
		t.Fatalf("receipt ConsumedClientMutationIDs = %v, want %v", first.Receipt.ConsumedClientMutationIDs, want)
	}
	latest := latestQueueChangedData(t, *evs, "promotion")
	if want := []string{entry.ClientMutationID}; !slices.Equal(latest.ConsumedClientMutationIDs, want) {
		t.Fatalf("push ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, want)
	}
}

func TestClientMutation_PromoteRejectsShiftedEntryDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	enqueueAlphaAndBravo(t, sess)
	staleID := sess.QueueIDs()[0]
	if _, _, err := sess.CancelQueued(context.Background(), 0, staleID); err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}

	promoted, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-stale",
		ExpectedEntryID:  staleID,
	})
	if err != nil || promoted.Receipt.TurnID != "" {
		t.Fatalf("promote of a message that is gone = %+v %v, want nothing to do", promoted.Receipt, err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("steering = %v, want none", snapshot.SteeringOrder)
	}
	if len(snapshot.InputQueue) != 1 || queuedInputFromClientMutation(snapshot.InputQueue[0]).Text != "bravo" {
		t.Fatalf("shifted promote changed queue: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_PromoteSteeringUsesQueuedAuthor(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	queuedBy := schema.SessionActor{Kind: "human"}
	promotedBy := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-authored",
		Input:            []appwire.InputItem{{Type: "text", Text: "authored input"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteerAs(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-authored",
		ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
	}, promotedBy); err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteerAs: %v", err)
	}
	pending := sess.clientMutations.Snapshot().PendingExecutions["promote-authored"]
	want := admission.WireActor(queuedBy)
	if pending.Actor != want {
		t.Fatalf("pending steering actor = %#v, want queued author %#v", pending.Actor, want)
	}
}

func TestClientMutation_QueueReplayReportsRemovedAfterTransform(t *testing.T) {
	for _, transform := range []string{"cancel", "promote", "drain"} {
		t.Run(transform, func(t *testing.T) {
			sess := newTestSession(t)
			setTestClientMutationActiveTurn(t, sess, "turn-1")
			queueParams := appwire.TurnQueueParams{
				ClientMutationID: "queue-source-" + transform,
				Input:            []appwire.InputItem{{Type: "text", Text: "source payload"}},
			}
			queued, err := sess.AcceptClientMutationQueue(queueParams)
			if err != nil {
				t.Fatalf("AcceptClientMutationQueue: %v", err)
			}
			entryID := queued.Receipt.QueueEntryIDs[0]

			switch transform {
			case "cancel":
				_, err = sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            0,
					ClientMutationID: "cancel-transform",
					ExpectedEntryID:  entryID,
				})
			case "promote":
				_, err = sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
					Index:            0,
					ClientMutationID: "promote-transform",
					ExpectedEntryID:  entryID,
				})
			case "drain":
				_, err = sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "drain-transform",
					ExpectedQueueRevision: 1,
				})
			}
			if err != nil {
				t.Fatalf("%s transform: %v", transform, err)
			}

			replayed, err := sess.AcceptClientMutationQueue(queueParams)
			if err != nil {
				t.Fatalf("replay source queue: %v", err)
			}
			if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
				replayed.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
				t.Fatalf("source replay receipt = %#v, want replayed/removed", replayed.Receipt)
			}
			snapshot := sess.clientMutations.Snapshot()
			if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 2 {
				t.Fatalf("source replay changed queue: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
			}
			if transform != "cancel" {
				pending, ok := snapshot.PendingExecutions[transform+"-transform"]
				if !ok || len(pending.Input) == 0 || pending.Input[0].Text != "source payload" {
					t.Fatalf("resulting steering does not own source input: %#v, ok=%v", pending, ok)
				}
			}
		})
	}
}

func TestClientMutation_PromoteSerializerSpansValidationAndEffect(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	enqueueAlphaAndBravo(t, sess)
	firstID := sess.QueueIDs()[0]

	checkedSerializer := false
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		checkedSerializer = true
		if sess.clientMutations.SerializerFreeForTest() {
			return errors.New("mutation serializer was released before effect commit")
		}
		return nil
	}

	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-first",
		ExpectedEntryID:  firstID,
	}); err != nil {
		t.Fatalf("first promote: %v", err)
	}
	if !checkedSerializer {
		t.Fatal("effect-commit serializer seam was not reached")
	}
	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-second",
		ExpectedEntryID:  firstID,
	}); err != nil {
		t.Fatalf("second promote: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if !slices.Equal(snapshot.SteeringOrder, []string{"promote-first"}) {
		t.Fatalf("steering = %v, want the message steered once", snapshot.SteeringOrder)
	}
	if len(snapshot.InputQueue) != 1 || queuedInputFromClientMutation(snapshot.InputQueue[0]).Text != "bravo" {
		t.Fatalf("serialized promotes changed shifted entry: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_QueueCrashBoundariesDoNotDuplicateEffect(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		setFault   func(*mutationstore.Faults, func() error)
		firstDepth int
	}{
		{
			name: "after reservation",
			setFault: func(faults *mutationstore.Faults, fail func() error) {
				faults.AfterReservation = fail
			},
		},
		{
			name: "before effect rename",
			setFault: func(faults *mutationstore.Faults, fail func() error) {
				faults.BeforeEffectSnapshotRename = fail
			},
		},
		{
			name:       "after effect rename",
			firstDepth: 1,
			setFault: func(faults *mutationstore.Faults, fail func() error) {
				faults.AfterEffectSnapshotRename = fail
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()
			setTestClientMutationActiveTurn(t, sess, "turn-1")
			var once sync.Once
			tt.setFault(&sess.clientMutations.Faults, func() error {
				var err error
				once.Do(func() { err = fmt.Errorf("injected %s crash", tt.name) })
				return err
			})
			params := appwire.TurnQueueParams{
				ClientMutationID: "queue-crash",
				Input:            []appwire.InputItem{{Type: "text", Text: "once"}},
			}

			if _, err := sess.AcceptClientMutationQueue(params); err == nil {
				t.Fatal("first queue unexpectedly succeeded")
			}
			if depth := len(sess.clientMutations.Snapshot().InputQueue); depth != tt.firstDepth {
				t.Fatalf("depth after injected crash = %d, want %d", depth, tt.firstDepth)
			}
			if _, err := sess.AcceptClientMutationQueue(params); err != nil {
				t.Fatalf("retry queue: %v", err)
			}
			snapshot := sess.clientMutations.Snapshot()
			if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
				t.Fatalf("retry duplicated effect: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
			}
		})
	}
}

func TestClientMutation_QueueRecoveryRunsAfterReservationSeamOnTakeover(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	calls := 0
	sess.clientMutations.Faults.AfterReservation = func() error {
		calls++
		if calls <= 2 {
			return fmt.Errorf("injected reservation crash %d", calls)
		}
		return nil
	}
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-takeover-seam",
		Input:            []appwire.InputItem{{Type: "text", Text: "once"}},
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := sess.AcceptClientMutationQueue(params); err == nil {
			t.Fatalf("attempt %d unexpectedly succeeded", attempt)
		}
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("third attempt: %v", err)
	}
	if calls != 3 {
		t.Fatalf("AfterReservation calls = %d, want first attempt plus both takeovers", calls)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
		t.Fatalf("takeover duplicated effect: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
}

func TestClientMutation_TransformTakeoverTargetsReservedEntryIDs(t *testing.T) {
	t.Parallel()
	for _, transform := range []string{"drain", "promote", "cancel"} {
		t.Run(transform, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()
			setTestClientMutationActiveTurn(t, sess, "turn-1")
			alpha := appwire.TurnQueueParams{
				ClientMutationID: "alpha-" + transform,
				Input:            []appwire.InputItem{{Type: "text", Text: "alpha"}},
			}
			bravo := appwire.TurnQueueParams{
				ClientMutationID: "bravo-" + transform,
				Input:            []appwire.InputItem{{Type: "text", Text: "bravo"}},
			}
			alphaResponse, err := sess.AcceptClientMutationQueue(alpha)
			if err != nil {
				t.Fatalf("queue alpha: %v", err)
			}
			bravoResponse, err := sess.AcceptClientMutationQueue(bravo)
			if err != nil {
				t.Fatalf("queue bravo: %v", err)
			}

			failed := false
			sess.clientMutations.Faults.AfterReservation = func() error {
				if !failed {
					failed = true
					return errors.New("crash after transform reservation")
				}
				return nil
			}
			var retry func() error
			switch transform {
			case "drain":
				params := appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "drain-reserved",
					ExpectedQueueRevision: 2,
				}
				retry = func() error {
					_, err := sess.AcceptClientMutationDrainAsSteer(params)
					return err
				}
			case "promote":
				params := appwire.TurnPromoteQueuedAsSteerParams{
					Index:            1,
					ClientMutationID: "promote-reserved",
					ExpectedEntryID:  bravoResponse.Receipt.QueueEntryIDs[0],
				}
				retry = func() error {
					_, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
					return err
				}
			case "cancel":
				params := appwire.TurnCancelQueuedParams{
					Index:            1,
					ClientMutationID: "cancel-reserved",
					ExpectedEntryID:  bravoResponse.Receipt.QueueEntryIDs[0],
				}
				retry = func() error {
					_, err := sess.AcceptClientMutationCancelQueued(params)
					return err
				}
			}
			if err := retry(); err == nil {
				t.Fatal("first transform unexpectedly succeeded")
			}

			if transform == "drain" {
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            0,
					ClientMutationID: "overlap-cancel-drain",
					ExpectedEntryID:  alphaResponse.Receipt.QueueEntryIDs[0],
				}); err == nil {
					t.Fatal("overlapping cancel took drain-reserved entry")
				}
				if popped := sess.popQueueHead(); popped.ClientMutationID != "" {
					t.Fatalf("pop claimed drain-reserved head: %#v", popped)
				}
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "charlie-drain",
					Input:            []appwire.InputItem{{Type: "text", Text: "charlie"}},
				}); err != nil {
					t.Fatalf("intervening queue: %v", err)
				}
			} else {
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            1,
					ClientMutationID: "overlap-cancel-" + transform,
					ExpectedEntryID:  bravoResponse.Receipt.QueueEntryIDs[0],
				}); err == nil {
					t.Fatal("overlapping cancel took reserved target")
				}
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            0,
					ClientMutationID: "intervening-cancel-" + transform,
					ExpectedEntryID:  alphaResponse.Receipt.QueueEntryIDs[0],
				}); err != nil {
					t.Fatalf("intervening cancel: %v", err)
				}
				if popped := sess.popQueueHead(); popped.ClientMutationID != "" {
					t.Fatalf("pop claimed reserved shifted head: %#v", popped)
				}
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "charlie-" + transform,
					Input:            []appwire.InputItem{{Type: "text", Text: "charlie"}},
				}); err != nil {
					t.Fatalf("intervening queue: %v", err)
				}
			}
			if err := retry(); err != nil {
				t.Fatalf("transform takeover: %v", err)
			}

			snapshot := sess.clientMutations.Snapshot()
			if len(snapshot.InputQueue) != 1 || queuedInputFromClientMutation(snapshot.InputQueue[0]).Text != "charlie" {
				t.Fatalf("takeover targeted shifted/new entry: %#v", snapshot.InputQueue)
			}
			if transform != "cancel" {
				pending := snapshot.PendingExecutions[transform+"-reserved"]
				steered := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
				want := "bravo"
				if transform == "drain" {
					want = "alpha\n\nbravo"
				}
				if steered.Text != want {
					t.Fatalf("takeover steering text = %q, want %q", steered.Text, want)
				}
			}
		})
	}
}

func TestClientMutation_QueueRestoreFencesPreRestartRevision(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	if err := sess.Enqueue(context.Background(), "accepted"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	preRestartRevision := sess.clientMutations.Snapshot().QueueRevision
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if snapshot.QueueRevision != preRestartRevision+1 {
		t.Fatalf("restored queue revision = %d, want %d", snapshot.QueueRevision, preRestartRevision+1)
	}
	setTestClientMutationActiveTurn(t, restored, "turn-1")
	_, err := restored.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "stale-pre-restart-drain",
		ExpectedQueueRevision: preRestartRevision,
	})
	assertClientMutationConflict(t, err)
	if got := restored.QueueTexts(); len(got) != 1 || got[0] != "accepted" {
		t.Fatalf("stale pre-restart drain changed queue: %#v", got)
	}
}

func TestClientMutation_EmptyQueueRestoreStillFencesRevision(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	before := sess.clientMutations.Snapshot().QueueRevision
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	if got := restored.clientMutations.Snapshot().QueueRevision; got != before+1 {
		t.Fatalf("empty restore revision = %d, want %d", got, before+1)
	}
}

func TestClientMutation_CancelCompactsImagePayloadButKeepsHashReplay(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-image-payload",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte("large-sensitive-image-bytes"),
			Name:      "capture.png",
		}},
	}
	response, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
		Index:            0,
		ClientMutationID: "cancel-image-payload",
		ExpectedEntryID:  response.Receipt.QueueEntryIDs[0],
	}); err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
	if len(record.Payload) != 0 || record.PayloadHash == "" || len(record.Result) == 0 {
		t.Fatalf("compacted record payload=%d hash=%q result=%d", len(record.Payload), record.PayloadHash, len(record.Result))
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("identical replay: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("compacted replay receipt = %#v", replayed.Receipt)
	}
	mismatch := params
	mismatch.Input[0].Data = []byte("different-image")
	if _, err := sess.AcceptClientMutationQueue(mismatch); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("mismatched compacted replay error = %v, want %v", err, mutationstore.ErrMismatch)
	}
}

func TestClientMutation_CancelOperationIsCompactRemovedTombstone(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cancel-operation-source",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte("image-to-cancel"),
			Name:      "cancel.png",
		}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	params := appwire.TurnCancelQueuedParams{
		Index:            0,
		ClientMutationID: "cancel-operation",
		ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
	}
	initial, err := sess.AcceptClientMutationCancelQueued(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	if initial.Receipt.Disposition != appwire.MutationDispositionApplied ||
		initial.Receipt.ProjectionState != appwire.MutationProjectionRemoved ||
		initial.RemovedImages != 1 {
		t.Fatalf("initial cancel response = %#v, want applied/removed with one image", initial)
	}

	record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "canceled" ||
		record.ProjectionState != appwire.MutationProjectionRemoved ||
		len(record.Payload) != 0 ||
		record.PayloadHash == "" ||
		len(record.Result) == 0 {
		t.Fatalf("cancel operation record = %#v, want compact terminal removed tombstone", record)
	}

	replayed, err := sess.AcceptClientMutationCancelQueued(params)
	if err != nil {
		t.Fatalf("replay cancel operation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionRemoved ||
		replayed.RemovedImages != 1 {
		t.Fatalf("replayed cancel response = %#v, want replayed/removed original result", replayed)
	}

	mismatch := params
	mismatch.ExpectedEntryID = "different-entry"
	if _, err := sess.AcceptClientMutationCancelQueued(mismatch); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("mismatched compacted cancel error = %v, want %v", err, mutationstore.ErrMismatch)
	}
}

// acceptAndPopQueuedMutation queues one text mutation and claims it from the
// queue head, returning the request for replay checks and the claim.
func acceptAndPopQueuedMutation(t *testing.T, sess *Session, id, text string) (appwire.TurnQueueParams, appwire.TurnQueueResponse, queuedInput) {
	t.Helper()
	params := appwire.TurnQueueParams{
		ClientMutationID: id,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}
	response, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	return params, response, sess.popQueueHead()
}

func TestClientMutation_QueueClaimAndTranscriptIncorporationRetainsRunnableIdentity(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params, response, queued := acceptAndPopQueuedMutation(t, sess, "queue-claim", "run me")
	if queued.ClientMutationID != params.ClientMutationID || queued.StableTurnID == "" {
		t.Fatalf("claimed identity = (%q,%q)", queued.ClientMutationID, queued.StableTurnID)
	}
	claimed := sess.clientMutations.Snapshot()
	if claimed.QueueRevision != 2 || claimed.PendingExecutions[params.ClientMutationID].ExecutionState != "claimed" {
		t.Fatalf("claimed snapshot: revision=%d pending=%#v", claimed.QueueRevision, claimed.PendingExecutions[params.ClientMutationID])
	}
	if response.Receipt.QueueEntryIDs[0] != queued.ID {
		t.Fatalf("claimed queue ID = %q, receipt = %#v", queued.ID, response.Receipt.QueueEntryIDs)
	}

	ctx := withQueuedClientMutation(context.Background(), queued)
	if err := sess.acceptUserInput(ctx, queued.Text, queued.Images, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	incorporated := sess.clientMutations.Snapshot()
	pending, ok := incorporated.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "incorporated" || pending.TurnID != queued.StableTurnID {
		t.Fatalf("incorporated pending execution = %#v, ok=%v", pending, ok)
	}
	record := incorporated.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied || record.ExecutionState != "incorporated" {
		t.Fatalf("incorporated record = (%q,%q), want applied/incorporated", record.OperationState, record.ExecutionState)
	}
	last := sess.history[len(sess.history)-1]
	if last.ClientMutationID != params.ClientMutationID || last.StableTurnID != queued.StableTurnID {
		t.Fatalf("transcript identity = (%q,%q)", last.ClientMutationID, last.StableTurnID)
	}
	assertUserInputEventIdentity(t, sess, params.ClientMutationID, queued.StableTurnID)
}

// TestClientMutation_QueueReplayStaysPendingWhileClaimed pins the contract for
// the window between claim and transcript incorporation: popQueueHead makes
// the input durable and claimed, but no transcript item exists for it yet, so
// nothing a client can read may describe it as visible. A retry of the same
// client mutation ID inside that window must still see `pending` -- only
// markClaimedUserTranscriptIncorporated (which runs after the durable
// transcript append) may advance it to `reflected`. Reporting `reflected` here
// would tell the browser its optimistic copy is safe to drop
// (mutationOutboxIndexedDB.ts:172 retains only on "pending") while nothing had
// replaced it.
func TestClientMutation_QueueReplayStaysPendingWhileClaimed(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claimed-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	author := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	if _, err := sess.AcceptClientMutationQueueAs(params, author); err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimed mutation ID = %q, want %q", claimed.ClientMutationID, params.ClientMutationID)
	}
	_, pending := sess.ClientMutationProjection()
	if len(pending) != 1 || pending[0].Actor != admission.WireActor(author) {
		t.Fatalf("claimed pending input = %+v, want author %+v", pending, author)
	}

	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay claimed queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("claimed replay receipt = %#v, want replayed/pending", replayed.Receipt)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("claimed pending projection = %q, want pending", got)
	}
}

func TestClientMutation_CompletedQueueReplayStaysReflectedByTranscript(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params, _, queued := acceptAndPopQueuedMutation(t, sess, "queue-terminal-reflection", "complete me")
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), queued), queued.Text, nil, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	if err := sess.completeClientMutationTurn(params.ClientMutationID); err != nil {
		t.Fatalf("completeClientMutationTurn: %v", err)
	}

	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "terminal" ||
		record.ProjectionState != appwire.MutationProjectionReflected ||
		len(record.Payload) != 0 {
		t.Fatalf("completed queue record = %#v, want compact terminal reflected tombstone", record)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("completed queue mutation remained pending")
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay completed queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("completed queue replay = %#v, want replayed/reflected", replayed.Receipt)
	}
}

func TestClientMutation_QueueAppendFailureReturnsSameIdentityRunnable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	_, _, queued := acceptAndPopQueuedMutation(t, sess, "queue-append-failure", "retry me")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error {
		return errors.New("injected transcript append failure")
	}

	ctx := withQueuedClientMutation(context.Background(), queued)
	if err := sess.acceptUserInput(ctx, queued.Text, queued.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput unexpectedly succeeded")
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != queued.ClientMutationID ||
		snapshot.InputQueue[0].ID != queued.ID {
		t.Fatalf("runnable queue identity = %#v, want original", snapshot.InputQueue)
	}
	if snapshot.Journal[queued.ClientMutationID].StableTurnID != queued.StableTurnID {
		t.Fatalf("stable turn changed after append failure: %q -> %q", queued.StableTurnID, snapshot.Journal[queued.ClientMutationID].StableTurnID)
	}
	if snapshot.QueueRevision != 3 {
		t.Fatalf("queue revision = %d, want enqueue+claim+return = 3", snapshot.QueueRevision)
	}
	// pushQueueHead moves this mutation BACKWARD to queued state -- no
	// transcript item describes it, so a retry inside this window must still
	// see pending, the same contract as a fresh claim.
	if got := snapshot.Journal[queued.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("returned-to-queue projection state = %q, want pending", got)
	}
}

func TestClientMutation_QueueRecoveryUsesFullTranscriptIdentityAfterCompaction(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	_, _, queued := acceptAndPopQueuedMutation(t, sess, "queue-compacted-identity", "already appended")
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant("compacted context"))}
	sess.admission.SetRestoredTranscript(map[string]string{
		queued.ClientMutationID: queued.StableTurnID,
	}, nil)

	sess.restoreDurableClientMutationQueues()
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[queued.ClientMutationID]
	if pending.ExecutionState != "incorporated" || pending.TurnID != queued.StableTurnID {
		t.Fatalf("full-transcript recovery identity = %#v", pending)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("compacted history caused duplicate requeue: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_QueueRestoreKeepsIncorporatedTurnWithoutDuplicateInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params, _, queued := acceptAndPopQueuedMutation(t, sess, "queue-incorporated-restore", "resume work")
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), queued), queued.Text, nil, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	stableTurnID := queued.StableTurnID
	beforeRestart := sess.clientMutations.Snapshot()
	if got := beforeRestart.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated projection before restart = %q, want reflected", got)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "incorporated" || pending.TurnID != stableTurnID {
		t.Fatalf("restored runnable turn = %#v, ok=%v", pending, ok)
	}
	if pending.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("restored incorporated projection = %q, want reflected", pending.ProjectionState)
	}
	replayed, err := restored.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay incorporated queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated replay receipt = %#v, want replayed/reflected", replayed.Receipt)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("already-incorporated input was requeued: %#v", snapshot.InputQueue)
	}
	var matches int
	for _, turn := range restored.history {
		if turn.ClientMutationID == params.ClientMutationID {
			matches++
			if turn.StableTurnID != stableTurnID {
				t.Fatalf("restored stable turn = %q, want %q", turn.StableTurnID, stableTurnID)
			}
		}
	}
	if matches != 1 {
		t.Fatalf("restored transcript identity count = %d, want 1", matches)
	}
	resumed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim restored incorporated queue turn: resumed=%#v ok=%v err=%v", resumed, ok, err)
	}
	if resumed.ClientMutationID != params.ClientMutationID ||
		resumed.StableTurnID != stableTurnID ||
		resumed.Text != "resume work" {
		t.Fatalf("restored queue lifecycle claim = %#v", resumed)
	}
	if err := restored.acceptUserInput(
		withQueuedClientMutation(context.Background(), resumed),
		resumed.Text,
		resumed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("resume incorporated queue turn: %v", err)
	}
	var afterResume int
	for _, turn := range restored.history {
		if turn.ClientMutationID == params.ClientMutationID {
			afterResume++
		}
	}
	if afterResume != 1 {
		t.Fatalf("resumed incorporated queue duplicated transcript: count=%d", afterResume)
	}
}

// TestClientMutation_QueueClaimedWithoutTranscriptRestoresPendingOnRequeue is
// the crash-recovery counterpart to the test above: a queue entry claimed but
// never incorporated before the crash has no transcript item describing it,
// so restoreDurableClientMutationQueues must requeue it as pending -- the
// same not-yet-visible state a fresh queue entry starts in -- not reassert
// the reflected state that only a genuine transcript append earns.
func TestClientMutation_QueueClaimedWithoutTranscriptRestoresPendingOnRequeue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params, _, claimed := acceptAndPopQueuedMutation(t, sess, "queue-claimed-recovery", "resume claimed queue")
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 ||
		snapshot.InputQueue[0].ClientMutationID != params.ClientMutationID ||
		snapshot.InputQueue[0].ID != claimed.ID {
		t.Fatalf("restored requeued entry = %#v, want original claimed entry", snapshot.InputQueue)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("restored requeued mutation remained runnable in PendingExecutions")
	}
	if got := snapshot.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("restored requeued projection = %q, want pending", got)
	}
}

// TestClientMutation_QueueHeadReclaimAfterReturnStaysPending pins
// claimClientMutationStart's third reclaim path: a queue entry claimed once
// (earning a stable turn ID that became the active turn), then returned to
// the head of the input queue without ever reaching transcript incorporation,
// still has no transcript item describing it when the active turn's owner
// reclaims it straight off the queue head. That reclaim must report pending,
// not reflected.
func TestClientMutation_QueueHeadReclaimAfterReturnStaysPending(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params, _, claimed := acceptAndPopQueuedMutation(t, sess, "queue-head-reclaim", "run me")
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	// Return the claim to the queue head without incorporating it. The
	// journal record keeps the stable turn ID popQueueHead assigned, and
	// ActiveTurnID (never touched by pushQueueHead) still names that same
	// turn, so claimClientMutationStart's third loop -- not its first two --
	// is what reclaims this entry.
	if err := sess.pushQueueHead(claimed); err != nil {
		t.Fatal(err)
	}

	reclaimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok || reclaimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimClientMutationStart reclaim: reclaimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}

	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("queue head reclaim record projection = %q, want pending", got)
	}
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("queue head reclaim pending projection = %q, want pending", got)
	}
}

// TestClientMutation_PushQueueHeadKeepsClaimedAuthor pins the other half of
// requeue attribution: a Manager-queued claim returned to the queue head must
// keep its author, because promotion (AcceptClientMutationPromoteQueuedAsSteer)
// reads the queue entry's actor. A requeue that rebuilt the entry without the
// author would let the Manager's message be promoted and delivered as human
// input.
func TestClientMutation_PushQueueHeadKeepsClaimedAuthor(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	params := appwire.TurnQueueParams{
		ClientMutationID: "requeue-author",
		Input:            []appwire.InputItem{{Type: "text", Text: "manager queued input"}},
	}
	if _, err := sess.AcceptClientMutationQueueAs(params, manager); err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	if err := sess.pushQueueHead(claimed); err != nil {
		t.Fatal(err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != params.ClientMutationID {
		t.Fatalf("requeued queue = %#v, want the returned claim at the head", snapshot.InputQueue)
	}
	if got := snapshot.InputQueue[0].Actor; got != manager {
		t.Fatalf("requeued entry actor = %#v, want the manager author %#v", got, manager)
	}
}

func pushBackQueuedMutation(t *testing.T, sess *Session, id, text string) queuedInput {
	t.Helper()
	queueOneMutation(t, sess, id, text)
	claimed, refusal := sess.popQueueHeadRefusingPoison()
	if refusal != nil || claimed.ClientMutationID != id {
		t.Fatalf("setup: claimed = %#v refusal = %v", claimed, refusal)
	}
	if err := sess.pushQueueHead(claimed); err != nil {
		t.Fatalf("pushQueueHead: %v", err)
	}
	return claimed
}

func TestQueueHeadTurnIDRespectsInterruptFenceAndQueueHold(t *testing.T) {
	t.Parallel()

	t.Run("fenced queue head is neither runnable nor claimable", func(t *testing.T) {
		t.Parallel()
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()

		claimed := pushBackQueuedMutation(t, sess, "queued-head-fenced", "waits behind stop fence")
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.InterruptFence = &mutationstore.InterruptFence{
				ClientMutationID: "stop-1",
				ExpectedTurnID:   claimed.StableTurnID,
			}
			return nil
		}); err != nil {
			t.Fatalf("set interrupt fence: %v", err)
		}

		if turnID, runnable := sess.runnableClientMutationStartTurnID(); runnable {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, true), want false while InterruptFence is active", turnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if admission.UnfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = true, want false while InterruptFence is active")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil {
			t.Fatalf("claimClientMutationStart: %v", err)
		}
		if ok {
			t.Fatalf("claimClientMutationStart claimed %#v while InterruptFence is active", got)
		}
		after := sess.clientMutations.Snapshot()
		if len(after.InputQueue) != 1 || after.InputQueue[0].ClientMutationID != "queued-head-fenced" {
			t.Fatalf("InputQueue = %+v, want queued head preserved", after.InputQueue)
		}
		if after.ActiveTurnID != claimed.StableTurnID {
			t.Fatalf("ActiveTurnID = %q, want %q", after.ActiveTurnID, claimed.StableTurnID)
		}
	})

	t.Run("held queue head is neither runnable nor claimable nor persisted runnable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sess := newQueuePersistTestSession(t, dir)
		sessionID := sess.ID()

		pushBackQueuedMutation(t, sess, "queued-head-held", "parked by stop")
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.QueueHeld = true
			return nil
		}); err != nil {
			t.Fatalf("set QueueHeld: %v", err)
		}

		if turnID, runnable := sess.runnableClientMutationStartTurnID(); runnable {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, true), want false while QueueHeld is true", turnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if admission.UnfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = true, want false while QueueHeld is true")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil {
			t.Fatalf("claimClientMutationStart: %v", err)
		}
		if ok {
			t.Fatalf("claimClientMutationStart claimed %#v while QueueHeld is true", got)
		}
		after := sess.clientMutations.Snapshot()
		if !after.QueueHeld {
			t.Fatal("QueueHeld cleared by refused claim")
		}
		if len(after.InputQueue) != 1 || after.InputQueue[0].ClientMutationID != "queued-head-held" {
			t.Fatalf("InputQueue = %+v, want queued head preserved", after.InputQueue)
		}
		sess.Close()

		unfinished, runs, err := ReadPersistedUnfinishedInput(t.Context(), dir, sessionID)
		if err != nil {
			t.Fatalf("ReadPersistedUnfinishedInput: %v", err)
		}
		if !slices.Equal(unfinished, []string{"queued-head-held"}) {
			t.Fatalf("ReadPersistedUnfinishedInput ids = %q, want [queued-head-held]", unfinished)
		}
		if runs {
			t.Fatal("ReadPersistedUnfinishedInput runs = true, want false while QueueHeld is true")
		}
	})

	t.Run("unfenced unheld queue head remains reclaimable", func(t *testing.T) {
		t.Parallel()
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()

		claimed := pushBackQueuedMutation(t, sess, "queued-head-reclaimable", "resumes after crash")

		turnID, runnable := sess.runnableClientMutationStartTurnID()
		if !runnable || turnID != claimed.StableTurnID {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, %v), want (%q, true)", turnID, runnable, claimed.StableTurnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if !admission.UnfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = false, want true for unfenced unheld queue head")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil || !ok {
			t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
		}
		if got.ClientMutationID != "queued-head-reclaimable" || got.StableTurnID != claimed.StableTurnID {
			t.Fatalf("claimed = %#v, want (queued-head-reclaimable, %q)", got, claimed.StableTurnID)
		}
	})
}

// TestWithQueuedClientMutationAndExtraction covers withQueuedClientMutation
// and queuedClientMutationFromContext.
func TestWithQueuedClientMutationAndExtraction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// No queued mutation in bare context.
	if got := queuedClientMutationFromContext(ctx); got.ClientMutationID != "" || got.StableTurnID != "" || got.QueueEntryID != "" {
		t.Fatalf("bare context: %+v, want zero", got)
	}
	// With a queued mutation.
	queued := queuedInput{
		ClientMutationID: "mut_1",
		StableTurnID:     "turn_1",
		ID:               "queue_1",
	}
	ctx = withQueuedClientMutation(ctx, queued)
	got := queuedClientMutationFromContext(ctx)
	if got.ClientMutationID != "mut_1" || got.StableTurnID != "turn_1" || got.QueueEntryID != "queue_1" {
		t.Fatalf("extracted: %+v, want mut_1/turn_1/queue_1", got)
	}
}

// These fixtures spell UTF-16 offsets independently of the queue serializers.
// The two /same atoms deliberately select different kinds in command-first order.
func mentionRecoveryInput() []appwire.InputItem {
	return []appwire.InputItem{
		{Type: "text", Text: "/same /same", Mentions: []appwire.InputMention{
			{Kind: "command", Name: "same", Offset: 0},
			{Kind: "skill", Name: "same", Offset: 6},
		}},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"},
		{Type: "text", Text: " 😀 /tail  ", Mentions: []appwire.InputMention{{Kind: "skill", Name: "tail", Offset: 4}}},
		{Type: "skill", Name: "same"},
		{Type: "skill", Name: "tail"},
		{Type: "command", Name: "same"},
	}
}

func mentionRecoveryWant() queuedInput {
	return queuedInput{
		Text:       "/same /same 😀 /tail  ",
		Images:     []ImageAttachment{{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"}},
		SkillNames: []string{"same", "tail"}, CommandNames: []string{"same"},
		Mentions: []appwire.InputMention{
			{Kind: "command", Name: "same", Offset: 0},
			{Kind: "skill", Name: "same", Offset: 6},
			{Kind: "skill", Name: "tail", Offset: 15},
		},
	}
}

func assertMentionRecoveryQueue(t *testing.T, s *Session, ids, mutationIDs []string, want []queuedInput) {
	t.Helper()
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != len(want) || !reflect.DeepEqual(queue.IDs, ids) || !reflect.DeepEqual(queue.ClientMutationIDs, mutationIDs) {
		t.Fatalf("queue identities = %+v, want IDs %v and mutations %v", queue, ids, mutationIDs)
	}
	if len(queue.Texts) != len(want) || len(queue.SkillNames) != len(want) || len(queue.CommandNames) != len(want) || len(queue.Mentions) != len(want) {
		t.Fatalf("queue arrays not aligned: %+v", queue)
	}
	s.mu.Lock()
	runtime := s.inbox.QueueChangedData()
	s.mu.Unlock()
	if runtime.Depth != len(want) {
		t.Fatalf("runtime queue depth = %d, want %d", runtime.Depth, len(want))
	}
	for i, expected := range want {
		if queue.Texts[i] != expected.Text || !reflect.DeepEqual(queue.SkillNames[i], expected.SkillNames) || !reflect.DeepEqual(queue.CommandNames[i], expected.CommandNames) {
			t.Errorf("queue content[%d] = %+v, want %+v", i, queue, expected)
		}
		if !reflect.DeepEqual(queue.Mentions[i], expected.Mentions) {
			t.Errorf("queue mentions[%d] = %+v, want %+v", i, queue.Mentions[i], expected.Mentions)
		}
		if runtime.IDs[i] != ids[i] || runtime.Texts[i] != expected.Text || runtime.ImageCounts[i] != len(expected.Images) || !reflect.DeepEqual(runtime.SkillNames[i], expected.SkillNames) || !reflect.DeepEqual(runtime.CommandNames[i], expected.CommandNames) || !reflect.DeepEqual(runtime.Mentions[i], expected.Mentions) {
			t.Errorf("runtime queue[%d] = %+v, want %+v", i, runtime, expected)
		}
		var found bool
		for _, mutation := range pending {
			if mutation.ClientMutationID == mutationIDs[i] {
				found = true
				if mutation.ExecutionState != "accepted" || mutation.ProjectionState != appwire.MutationProjectionPending || !reflect.DeepEqual(mutation.QueueEntryIDs, []string{ids[i]}) {
					t.Errorf("queue pending mutation = %+v", mutation)
				}
				// Read the authoritative pending payload, not a copy from the runtime queue.
				projected := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: mutation.Input})
				if projected.Text != expected.Text || !reflect.DeepEqual(projected.Images, expected.Images) || !reflect.DeepEqual(projected.SkillNames, expected.SkillNames) || !reflect.DeepEqual(projected.CommandNames, expected.CommandNames) || !reflect.DeepEqual(projected.Mentions, expected.Mentions) {
					t.Errorf("pending queue input[%d] = %+v, want %+v", i, projected, expected)
				}
			}
		}
		if !found {
			t.Errorf("queue mutation %q absent from authoritative pending projection", mutationIDs[i])
		}
	}
}

func assertMentionRecoveryQueueEvent(t *testing.T, captured []events.SessionEvent, want []queuedInput) {
	t.Helper()
	var latest *events.QueueChangedData
	for _, event := range captured {
		switch event.Kind {
		case events.EventQueueChanged:
			data, ok := event.Data.(events.QueueChangedData)
			if !ok {
				t.Fatalf("queue event payload = %T", event.Data)
			}
			latest = &data
		case events.EventError, events.EventWarning:
			t.Errorf("unexpected diagnostic: kind=%s data=%+v", event.Kind, event.Data)
		}
	}
	if latest == nil || latest.Depth != len(want) || len(latest.Mentions) != len(want) {
		t.Fatalf("latest queue event = %+v, want depth %d", latest, len(want))
	}
	for i, entry := range want {
		if latest.Texts[i] != entry.Text || !reflect.DeepEqual(latest.SkillNames[i], entry.SkillNames) || !reflect.DeepEqual(latest.CommandNames[i], entry.CommandNames) || !reflect.DeepEqual(latest.Mentions[i], entry.Mentions) {
			t.Errorf("queue event[%d] = %+v, want %+v", i, latest, entry)
		}
	}
}

func TestClientMutationMentionsClaimReturn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	params := appwire.TurnQueueParams{ClientMutationID: "mentions-return", Input: mentionRecoveryInput()}
	accepted, err := s.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mentions-fifo", Input: []appwire.InputItem{{Type: "text", Text: "FIFO_SENTINEL_318"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{accepted.Receipt.QueueEntryIDs[0], second.Receipt.QueueEntryIDs[0]}
	mutations := []string{"mentions-return", "mentions-fifo"}
	want := []queuedInput{mentionRecoveryWant(), {Text: "FIFO_SENTINEL_318"}}
	assertMentionRecoveryQueue(t, s, ids, mutations, want)
	claimed, err := s.popQueueHeadRefusingPoison()
	if err != nil || claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claim = %+v, err = %v", claimed, err)
	}
	if !reflect.DeepEqual(claimed.Mentions, want[0].Mentions) {
		t.Fatalf("claim mentions = %+v, want %+v", claimed.Mentions, want[0].Mentions)
	}
	// Exercise the queue's explicit push-back, not completion's raw-payload
	// return. The latter already preserves mentions and is guarded separately.
	if err := s.pushQueueHead(claimed); err != nil {
		t.Fatal(err)
	}
	assertMentionRecoveryQueue(t, s, ids, mutations, want)
	snapshot := s.clientMutations.Snapshot()
	if snapshot.QueueRevision != 4 || snapshot.AcceptedTurns != 0 || snapshot.Journal[params.ClientMutationID].StableTurnID != claimed.StableTurnID {
		t.Fatalf("claim return changed revision, budget or identity: %+v", snapshot)
	}
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, want)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoveryQueue(t, restored, ids, mutations, want)
	replayed, err := restored.AcceptClientMutationQueue(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("queue replay = %+v, err = %v", replayed, err)
	}
	assertMentionRecoveryQueue(t, restored, ids, mutations, want)
}

func TestClientMutationMentionsClaimRefusal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	accepted, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mentions-refusal", Input: mentionRecoveryInput(),
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := s.popQueueHeadRefusingPoison()
	if err != nil || claimed.ClientMutationID != "mentions-refusal" {
		t.Fatalf("claim = %+v, err = %v", claimed, err)
	}
	// Refuse the real user-input executor after a durable claim. Its failure
	// boundary returns the original payload through completeClientMutationTurn.
	if err := s.attachedTranscript().Close(); err != nil {
		t.Fatal(err)
	}
	_, err = s.ProcessInputKind(withQueuedClientMutation(t.Context(), claimed), claimed.Text, claimed.Images, EntryUserInput)
	if !errors.Is(err, transcript.ErrWriterClosed) || errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("claimed execution error = %T %v, want closed-writer refusal", err, err)
	}
	want := []queuedInput{mentionRecoveryWant()}
	assertMentionRecoveryQueue(t, s, accepted.Receipt.QueueEntryIDs, []string{"mentions-refusal"}, want)
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, want)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoveryQueue(t, restored, accepted.Receipt.QueueEntryIDs, []string{"mentions-refusal"}, want)
}

func assertMentionRecoverySteering(t *testing.T, s *Session, mutationID, method, turnID string, input []appwire.InputItem, want SteeringEntry) {
	t.Helper()
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != 0 || len(pending) != 1 {
		t.Fatalf("drained/promoted projection: queue=%+v pending=%+v", queue, pending)
	}
	mutation := pending[0]
	if mutation.ClientMutationID != mutationID || mutation.Method != method || mutation.TurnID != turnID || mutation.ExecutionState != "accepted" || mutation.ProjectionState != appwire.MutationProjectionPending {
		t.Errorf("pending steering identity = %+v", mutation)
	}
	if !reflect.DeepEqual(mutation.Input, input) {
		t.Errorf("authoritative steering input = %+v, want %+v", mutation.Input, input)
	}
	if got := s.SteeringQueueSnapshot(); !reflect.DeepEqual(got, []SteeringEntry{want}) {
		t.Errorf("runtime steering = %+v, want %+v", got, want)
	}
}

func TestClientMutationMentionsDrain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	inputs := [][]appwire.InputItem{
		mentionRecoveryInput(),
		// Normalization removes whitespace, but its image still travels FIFO.
		{{Type: "text", Text: " \t\n "}, {Type: "image", MediaType: "image/jpeg", Data: []byte{4}, Name: "blank.jpg"}},
		{
			{Type: "text", Text: "B😀 "},
			{Type: "text", Text: "/same /same ", Mentions: []appwire.InputMention{
				{Kind: "skill", Name: "same", Offset: 0}, {Kind: "command", Name: "same", Offset: 6},
			}},
			{Type: "skill", Name: "same"}, {Type: "command", Name: "same"},
		},
	}
	for i, mutationID := range []string{"mentions-drain-first", "mentions-drain-image", "mentions-drain-second"} {
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: mutationID, Input: inputs[i]}); err != nil {
			t.Fatal(err)
		}
	}
	params := appwire.TurnDrainAsSteerParams{
		ClientMutationID: "mentions-drain", ExpectedQueueRevision: 3,
		Input: []appwire.InputItem{
			{Type: "text", Text: " 🐈 "},
			{Type: "text", Text: "/extra ", Mentions: []appwire.InputMention{{Kind: "command", Name: "extra", Offset: 0}}},
			{Type: "image", MediaType: "image/png", Data: []byte{5, 6}, Name: "extra.png"},
			{Type: "command", Name: "extra"},
		},
	}
	accepted, err := s.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(accepted.Receipt.ConsumedClientMutationIDs, []string{"mentions-drain-first", "mentions-drain-image", "mentions-drain-second"}) {
		t.Fatalf("drain consumed = %+v", accepted.Receipt)
	}
	const text = "/same /same 😀 /tail  \n\nB😀 /same /same \n\n 🐈 /extra "
	// The first entry is 22 UTF-16 units, the second text entry is 16.
	// An image-only entry adds no separator. Extra input starts at 42.
	wantInput := []appwire.InputItem{
		{Type: "text", Text: text, Mentions: []appwire.InputMention{
			{Kind: "command", Name: "same", Offset: 0}, {Kind: "skill", Name: "same", Offset: 6},
			{Kind: "skill", Name: "tail", Offset: 15}, {Kind: "skill", Name: "same", Offset: 28},
			{Kind: "command", Name: "same", Offset: 34}, {Kind: "command", Name: "extra", Offset: 46},
		}},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"},
		{Type: "image", MediaType: "image/jpeg", Data: []byte{4}, Name: "blank.jpg"},
		{Type: "image", MediaType: "image/png", Data: []byte{5, 6}, Name: "extra.png"},
		{Type: "skill", Name: "same"}, {Type: "skill", Name: "tail"}, {Type: "skill", Name: "same"},
		{Type: "command", Name: "same"}, {Type: "command", Name: "same"}, {Type: "command", Name: "extra"},
	}
	wantSteering := SteeringEntry{
		Text: text,
		Images: []ImageAttachment{
			{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"},
			{MediaType: "image/jpeg", Data: []byte{4}, Name: "blank.jpg"},
			{MediaType: "image/png", Data: []byte{5, 6}, Name: "extra.png"},
		},
		SkillNames: []string{"same", "tail", "same"}, CommandNames: []string{"same", "same", "extra"},
	}
	assertMentionRecoverySteering(t, s, params.ClientMutationID, mutationstore.MethodDrain, accepted.Receipt.TurnID, wantInput, wantSteering)
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, nil)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodDrain, accepted.Receipt.TurnID, wantInput, wantSteering)
	replayed, err := restored.AcceptClientMutationDrainAsSteer(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.Receipt.TurnID != accepted.Receipt.TurnID {
		t.Fatalf("drain replay = %+v, err = %v", replayed, err)
	}
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodDrain, accepted.Receipt.TurnID, wantInput, wantSteering)
}

func TestClientMutationMentionsDirectPromote(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	captured, stop := captureEvents(s)
	defer stop()
	id := s.ID()
	input := mentionRecoveryInput()
	queued, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "mentions-promote-source", Input: input})
	if err != nil {
		t.Fatal(err)
	}
	assertMentionRecoveryQueue(t, s, queued.Receipt.QueueEntryIDs, []string{"mentions-promote-source"}, []queuedInput{mentionRecoveryWant()})
	params := appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "mentions-promote", Index: 0, ExpectedEntryID: queued.Receipt.QueueEntryIDs[0],
	}
	accepted, err := s.AcceptClientMutationPromoteQueuedAsSteer(params)
	if err != nil {
		t.Fatal(err)
	}
	want := SteeringEntry{
		Text:       "/same /same 😀 /tail  ",
		Images:     []ImageAttachment{{MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "first.png"}},
		SkillNames: []string{"same", "tail"}, CommandNames: []string{"same"},
	}
	// Direct promotion owns the raw, multi-text-item input, not a reserialization.
	assertMentionRecoverySteering(t, s, params.ClientMutationID, mutationstore.MethodPromote, accepted.Receipt.TurnID, input, want)
	stop()
	assertMentionRecoveryQueueEvent(t, *captured, nil)
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodPromote, accepted.Receipt.TurnID, input, want)
	replayed, err := restored.AcceptClientMutationPromoteQueuedAsSteer(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.Receipt.TurnID != accepted.Receipt.TurnID {
		t.Fatalf("promote replay = %+v, err = %v", replayed, err)
	}
	assertMentionRecoverySteering(t, restored, params.ClientMutationID, mutationstore.MethodPromote, accepted.Receipt.TurnID, input, want)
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
	enqueueTexts(t, sess, "cancel me")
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
	enqueueTexts(t, sess, "alpha", "bravo")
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
	enqueueTexts(t, sess, "promote me")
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
	s := newSkillSelectionDiskSession(t, t.TempDir(), &agenttest.ScriptedAdapter{Provider: "anthropic"})
	t.Cleanup(s.Close)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	return s
}

func newIdleStartSessionWithEscalation(t *testing.T) *Session {
	t.Helper()
	s := newIdleStartSession(t)
	s.mu.Lock()
	s.pendingEscalations = map[string]*escalationWaiter{"esc-1": {ch: make(chan sandbox.EscalationDecision, 1)}}
	s.syncIdleBlockedLocked()
	s.mu.Unlock()
	return s
}

func requireIdleStartBusy(t *testing.T, err error) appwire.ErrorData {
	t.Helper()
	wire := assertClientMutationConflict(t, err)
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

// requireIdleStartRefusal submits one RequireIdle start and requires the busy
// refusal a blocked session reports.
func requireIdleStartRefusal(t *testing.T, s *Session, id string) appwire.ErrorData {
	t.Helper()
	_, err := s.AcceptClientMutationStart(idleStartParams(id))
	return requireIdleStartBusy(t, err)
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
		requireIdleStartRefusal(t, s, "mut-idle-2")
	})

	t.Run("rejects when interrupt fence is pending", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		armTestInterruptFence(t, s, "stop-1")
		requireIdleStartRefusal(t, s, "mut-fence")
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
		requireIdleStartRefusal(t, s, "mut-ask")
	})

	t.Run("rejects awaitingAnswer", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSession(t)
		s.mu.Lock()
		s.questions.SetAwaitingAnswer(true, "turn-await")
		s.syncIdleBlockedLocked()
		s.mu.Unlock()
		requireIdleStartRefusal(t, s, "mut-await")
	})

	t.Run("rejects pending escalation", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSessionWithEscalation(t)
		requireIdleStartRefusal(t, s, "mut-esc")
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
		requireIdleStartRefusal(t, s, "mut-queue")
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
				requireIdleStartRefusal(t, s, "mut-"+tc.name)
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
		wire := assertClientMutationConflict(t, err)
		data, ok := appwire.ErrorDataOf(wire.Data)
		if !ok || data.EvenerErrorInfo != appwire.ErrorConflict {
			t.Fatalf("wire.Data = %#v, want EvenerErrorInfo == %q", wire.Data, appwire.ErrorConflict)
		}
		if data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Fatalf("outcome = %q, want not accepted", data.MutationOutcome)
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
		data := requireIdleStartRefusal(t, s, id)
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
		armTestInterruptFence(t, s, "stop-1")
		assertBusyAndNotJournaled(t, s, "mut-fence-retry")
		disarmTestInterruptFence(t, s)
		res, err := s.AcceptClientMutationStart(idleStartParams("mut-fence-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after fence clear = (%+v, %v), want accepted turn", res, err)
		}
	})

	t.Run("idle blocked escalation retries after clear", func(t *testing.T) {
		t.Parallel()
		s := newIdleStartSessionWithEscalation(t)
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
		setTestClientMutationActiveTurn(t, s, "turn-live")
		assertBusyAndNotJournaled(t, s, "mut-active-retry")
		setTestClientMutationActiveTurn(t, s, "")
		res, err := s.AcceptClientMutationStart(idleStartParams("mut-active-retry"))
		if err != nil || res.Turn.ID == "" {
			t.Fatalf("retry after turn idle = (%+v, %v), want accepted turn", res, err)
		}
	})
}

// ── Client mutation: startup steering ────────────────────────────────────────

// System steering must not provoke a turn of its own.
//
// A session injects daemon-authored steering during startup -- the current-task
// reminder, hook context, a transcript pointer -- and that steering is meant to
// ride whatever turn happens next, not to manufacture one. A turn started for
// it takes the durable ActiveTurnID, and the first message the user sends waits
// behind a turn nobody asked for.
//
// Only the user's own steering justifies provoking a turn: that is input they
// gave that nothing else will deliver.

func TestSystemSteeringDoesNotProvokeATurn(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)

	s.steerKind("<SYSTEM-REMINDER>startup context</SYSTEM-REMINDER>", events.SteeringKindCurrentTask)
	if !s.hasPendingSteering() {
		t.Fatal("system steering did not queue; this test is not in the state it means to be")
	}

	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil {
		t.Fatalf("ProcessPendingUserInput: %v", err)
	} else if ran {
		t.Fatal("system steering provoked a user turn of its own; it is meant to ride the next real turn")
	}

	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after startup steering, want empty", got)
	}
	// The symptom this protects: the user's first turn/start is refused because
	// something else already took the turn.
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-first-start",
		Input:            []appwire.InputItem{{Type: "text", Text: "the user's opening message"}},
	}); err != nil {
		t.Fatalf("the user's first turn/start was refused: %v", err)
	}
}

// TestSystemSteeringDoesNotWakeThePendingUserInputPath is the same rule one
// level up: the wake itself must not fire, or the daemon submits work the
// session then declines to do, once per registration.
func TestSystemSteeringDoesNotWakeThePendingUserInputPath(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)

	s.steerKind("<SYSTEM-REMINDER>startup context</SYSTEM-REMINDER>", events.SteeringKindCurrentTask)

	wakes := 0
	s.SetPendingUserInputWakeFunc(func() { wakes++ })
	if wakes != 0 {
		t.Fatalf("registering the wake fired %d times for system steering, want 0", wakes)
	}
}

// TestUserSteeringStillProvokesATurn keeps the fix from swallowing the case it
// was built for: a steer the user sent, with no turn to land in, still runs.
func TestUserSteeringStillProvokesATurn(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-user-steer",
		Input:            []appwire.InputItem{{Type: "text", Text: "take this into account"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}

	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("user steering did not run: ran=%v err=%v", ran, err)
	}
	if s.hasPendingSteering() {
		t.Fatal("the user's steer is still pending after the turn that should have carried it")
	}
}

// TestNoTurnRunsBeforeTheUsersFirstPrompt is the rule, and it is stronger than
// "the opening turn/start is accepted".
//
// A session that has never received user input must not run a turn at all. The
// daemon injects its own context during startup -- the current-task reminder,
// hook context, a transcript pointer -- and that context exists to accompany
// the user's first turn, not to provoke one before they have said anything. The
// round loop drains steering into whatever turn runs next, so nothing has to be
// woken for it.
//
// The symptom when something does wake: the turn it starts can hold the
// session's turn identity when the hub issues turn/start for the opening prompt
// (app_threadlifecycle.go calls StartTurn right after the spawn), so the prompt
// waits behind the daemon's own turn.
func TestNoTurnRunsBeforeTheUsersFirstPrompt(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)

	// The daemon's own startup context, injected before any client is served.
	s.steerKind("<SYSTEM-REMINDER>startup context</SYSTEM-REMINDER>", events.SteeringKindCurrentTask)

	// Installing the notify callback is what the daemon does next. Nothing may
	// ask the session to run: there is no user input yet, so there is no turn to
	// have.
	woke := 0
	s.SetNotifyFunc(func() { woke++ })
	if woke != 0 {
		t.Fatalf("the daemon was asked to run %d turns before the user said anything", woke)
	}
	if s.hasPendingUserSteering() || s.queueDepth() > 0 {
		t.Fatal("the pending-user-input path would run a turn for the daemon's own startup context")
	}

	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after startup context was delivered, want empty", got)
	}
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-opening-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "the user's opening prompt"}},
	}); err != nil {
		t.Fatalf("the opening turn/start was refused after startup context: %v", err)
	}
}

// TestDaemonSteeringAloneNeverWakes guards the steering wake itself. It fires
// from every path that adds user steering -- a steer, a drain, a promote -- and
// from an interrupt once its fence clears, and at that last one the only
// steering pending can be the daemon's own. Waking there would start a turn to
// carry context that is meant to ride the next real one.
func TestDaemonSteeringAloneNeverWakes(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	s.steerKind("<SYSTEM-REMINDER>daemon context</SYSTEM-REMINDER>", events.SteeringKindCurrentTask)

	wakes := 0
	s.SetNotifyFunc(func() { wakes++ })
	s.SetPendingUserInputWakeFunc(func() { wakes++ })
	if wakes != 0 {
		t.Fatalf("installing the wakes fired %d times for daemon steering alone", wakes)
	}

	s.wakeForPendingSteering()
	if wakes != 0 {
		t.Fatalf("wakeForPendingSteering fired %d times with only daemon steering pending", wakes)
	}
	if !s.hasPendingSteering() {
		t.Fatal("the daemon steering was consumed; it must stay queued for the next real turn")
	}
}

// ── Client mutation: legacy claimed steer recovery ───────────────────────────

// TestRestoreQueuesALegacyClaimedSteerOnce: a store written before the
// accepted-until-recorded series can hold ExecutionState "claimed" for a steer
// (the pre-series popSteeringHead wrote it). Such a steer whose turn the
// transcript does not hold is a steer that never landed: restore normalizes it
// to accepted and queues it exactly once, rather than leaving it neither
// queued nor finalized.
func TestRestoreQueuesALegacyClaimedSteerOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	serveSession(t, crashed)
	if err := crashed.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := crashed.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-legacy-claimed",
		Input:            []appwire.InputItem{{Type: "text", Text: "claimed by the old code"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	// The pre-series claimed-mark, as the old popSteeringHead wrote it.
	if err := crashed.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions["steer-legacy-claimed"]
		pending.ExecutionState = "claimed"
		snapshot.PendingExecutions["steer-legacy-claimed"] = pending
		record := snapshot.Journal["steer-legacy-claimed"]
		record.ExecutionState = "claimed"
		snapshot.Journal["steer-legacy-claimed"] = record
		return nil
	}); err != nil {
		t.Fatalf("write the legacy shape: %v", err)
	}
	crashed.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions["steer-legacy-claimed"]
	if !ok || pending.ExecutionState != "accepted" || snapshot.Journal["steer-legacy-claimed"].ExecutionState != "accepted" {
		t.Fatalf("the legacy claimed steer reads pending=%v state=%q journal=%q after restore, want accepted in both", ok, pending.ExecutionState, snapshot.Journal["steer-legacy-claimed"].ExecutionState)
	}
	restored.mu.Lock()
	queued := 0
	for _, entry := range restored.inbox.SteeringSnapshot() {
		if entry.ClientMutationID == "steer-legacy-claimed" {
			queued++
		}
	}
	restored.mu.Unlock()
	if queued != 1 {
		t.Fatalf("the legacy claimed steer is queued %d time(s) after restore, want once", queued)
	}
	if carrier, _ := restored.claimSteeringCarrierInput(); !carrier.SteeringCarrier {
		t.Fatal("the restored steer cannot claim a carrier: it will never reach the model")
	}
}

// ── Client mutation: session start/restore recovery ──────────────────────────

// acceptAndClaimStart accepts a durable start and claims it as its runner does.
func acceptAndClaimStart(t *testing.T, sess *Session, params appwire.TurnStartParams) (appwire.TurnStartResponse, queuedInput) {
	t.Helper()
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	return started, claimed
}

// closeAndRestorePersistedSession closes sess and restores it from dir as a
// later daemon process does. The caller closes the restored session.
func closeAndRestorePersistedSession(t *testing.T, sess *Session, dir string) *Session {
	t.Helper()
	id := sess.ID()
	sess.Close()
	return restoreQueuePersistTestSession(t, dir, id)
}

func TestClientMutation_StartAcceptedRecordRestoresAsRunnableStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-accepted-recovery",
		Input: []appwire.InputItem{
			{Type: "text", Text: "resume this exact start"},
			{Type: "image", MediaType: "image/png", Data: []byte("start-image"), Name: "start.png"},
		},
	}
	request := testClientMutationRequest(t, "turn/start", params.ClientMutationID, params)
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence = 1
		snapshot.Journal[params.ClientMutationID] = mutationstore.Record{
			ClientMutationID:  params.ClientMutationID,
			Method:            "turn/start",
			Payload:           append(json.RawMessage(nil), request.Payload...),
			StableTurnID:      "turn_1",
			PayloadHash:       request.PayloadHash,
			OperationState:    mutationstore.OperationApplied,
			ExecutionState:    "accepted",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		snapshot.BudgetReservations[params.ClientMutationID] = mutationstore.BudgetReservation{
			TurnID: "turn_1",
			Slots:  1,
		}
		snapshot.PendingExecutions[params.ClientMutationID] = appwire.PendingMutation{
			ClientMutationID: params.ClientMutationID,
			Method:           "turn/start",
			Input:            mutationstore.CloneInput(params.Input),
			ExecutionState:   "accepted",
			TurnID:           "turn_1",
			ProjectionState:  appwire.MutationProjectionReflected,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed accepted start: %v", err)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()

	wakes := 0
	restored.SetClientMutationStartWakeFunc(func() { wakes++ })
	if wakes != 1 {
		t.Fatalf("restored accepted start wake count = %d, want 1", wakes)
	}
	if got := restored.WireState(); got != string(SessionProcessing) {
		t.Fatalf("restored accepted start wire state = %q, want runnable %q", got, SessionProcessing)
	}
	if got := restored.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("restored accepted start was projected as steering: %#v", got)
	}
	pending := restored.clientMutations.Snapshot().PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" ||
		pending.TurnID != "turn_1" ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored accepted start = %#v, want complete runnable input with stable identity", pending)
	}
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claimClientMutationStart after restore: %v", err)
	}
	if !ok ||
		claimed.ClientMutationID != params.ClientMutationID ||
		claimed.StableTurnID != "turn_1" ||
		claimed.Text != "resume this exact start" ||
		len(claimed.Images) != 1 {
		t.Fatalf("restored claimed start = %#v, ok=%v", claimed, ok)
	}
}

func TestClientMutation_StartAcceptanceOwnsRunnableInputBeforeWake(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-before-wake",
		Input: []appwire.InputItem{
			{Type: "text", Text: "run after durable acceptance"},
			{Type: "image", MediaType: "image/png", Data: []byte("start-image"), Name: "start.png"},
		},
	}
	var atWake mutationstore.Snapshot
	wakes := 0
	sess.SetClientMutationStartWakeFunc(func() {
		wakes++
		atWake = sess.clientMutations.Snapshot()
	})

	response, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if wakes != 1 {
		t.Fatalf("wake count = %d, want 1", wakes)
	}
	record := atWake.Journal[params.ClientMutationID]
	pending := atWake.PendingExecutions[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied ||
		record.ExecutionState != "accepted" ||
		record.StableTurnID == "" ||
		pending.ExecutionState != "accepted" ||
		pending.TurnID != record.StableTurnID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("state visible to wake = record %#v pending %#v", record, pending)
	}
	reservation, reserved := atWake.BudgetReservations[params.ClientMutationID]
	if !reserved || reservation.TurnID != record.StableTurnID || reservation.Slots != 1 {
		t.Fatalf("budget reservation visible to wake = %#v, present=%v", reservation, reserved)
	}
	if atWake.ActiveTurnID != record.StableTurnID ||
		response.Turn.ID != record.StableTurnID ||
		response.Receipt.TurnID != record.StableTurnID {
		t.Fatalf("stable turn identities: active=%q turn=%q receipt=%q record=%q",
			atWake.ActiveTurnID, response.Turn.ID, response.Receipt.TurnID, record.StableTurnID)
	}

	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay accepted start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != response.Turn.ID {
		t.Fatalf("replayed start = %#v, want same turn with replayed receipt", replayed)
	}
	if wakes != 2 {
		t.Fatalf("wake count after replayed still-runnable start = %d, want 2", wakes)
	}

	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claimClientMutationStart: %v", err)
	}
	if !ok ||
		claimed.ClientMutationID != params.ClientMutationID ||
		claimed.StableTurnID != record.StableTurnID ||
		claimed.Text != "run after durable acceptance" ||
		len(claimed.Images) != 1 {
		t.Fatalf("claimed start = %#v, ok=%v", claimed, ok)
	}
	claimedSnapshot := sess.clientMutations.Snapshot()
	if got := claimedSnapshot.PendingExecutions[params.ClientMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("claimed execution state = %q, want claimed", got)
	}
	if _, reserved := claimedSnapshot.BudgetReservations[params.ClientMutationID]; reserved {
		t.Fatal("claimed start retained its budget reservation")
	}
	if claimedSnapshot.AcceptedTurns != 1 {
		t.Fatalf("accepted turns after claim = %d, want 1", claimedSnapshot.AcceptedTurns)
	}
}

func TestClientMutation_ProcessStartUsesDurablePayloadAndIdentity(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)
	params := appwire.TurnStartParams{
		ClientMutationID: "process-durable-start",
		Input: []appwire.InputItem{
			{Type: "text", Text: "process this durable input"},
			{Type: "image", MediaType: "image/png", Data: []byte("image-bytes"), Name: "input.png"},
		},
	}
	accepted, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}

	result, claimed, err := sess.ProcessClientMutationStart(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProcessClientMutationStart: %v", err)
	}
	if !claimed {
		t.Fatal("ProcessClientMutationStart reported no durable start")
	}
	if result != "done" {
		t.Fatalf("ProcessClientMutationStart result = %q, want done", result)
	}

	sess.mu.Lock()
	var userTurn *schema.Turn
	for i := range sess.history {
		if sess.history[i].ClientMutationID == params.ClientMutationID &&
			sess.history[i].Kind == schema.TurnUserInput {
			turn := sess.history[i]
			userTurn = &turn
			break
		}
	}
	sess.mu.Unlock()
	if userTurn == nil {
		t.Fatal("durable start produced no identity-bearing user turn")
	}
	if userTurn.StableTurnID != accepted.Turn.ID {
		t.Fatalf("user turn stable ID = %q, want %q", userTurn.StableTurnID, accepted.Turn.ID)
	}
	if userTurn.Message.Role != llm.RoleUser {
		t.Fatalf("user turn role = %q, want %q", userTurn.Message.Role, llm.RoleUser)
	}
	if len(userTurn.Message.Content) != 2 {
		t.Fatalf("user turn content = %#v, want text and image parts", userTurn.Message.Content)
	}
	textPart := userTurn.Message.Content[0]
	if textPart.Kind != llm.ContentText || textPart.Text != "process this durable input" {
		t.Fatalf("user turn text part = %#v, want durable text", textPart)
	}
	imagePart := userTurn.Message.Content[1]
	if imagePart.Kind != llm.ContentImage || imagePart.Image == nil {
		t.Fatalf("user turn image part = %#v, want durable image", imagePart)
	}
	if imagePart.Image.MediaType != "image/png" || string(imagePart.Image.Data) != "image-bytes" {
		t.Fatalf("user turn image = %#v, want durable PNG bytes", imagePart.Image)
	}
}

func TestClientMutation_StartCrashAfterReservationRecoversCompleteIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-reservation-crash",
		Input: []appwire.InputItem{
			{Type: "text", Text: "recover complete reservation"},
			{Type: "image", MediaType: "image/png", Data: []byte("reserved-image"), Name: "reserved.png"},
		},
	}
	injected := errors.New("crash after start reservation")
	sess.clientMutations.Faults.AfterReservation = func() error { return injected }
	if _, err := sess.AcceptClientMutationStart(params); !errors.Is(err, injected) {
		t.Fatalf("AcceptClientMutationStart error = %v, want %v", err, injected)
	}
	reserved := sess.clientMutations.Snapshot()
	record := reserved.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationInFlight ||
		record.StableTurnID == "" ||
		record.AttemptGeneration != 1 {
		t.Fatalf("reserved start record = %#v", record)
	}
	if reservation, ok := reserved.BudgetReservations[params.ClientMutationID]; !ok ||
		reservation.TurnID != record.StableTurnID ||
		reservation.Slots != 1 {
		t.Fatalf("reserved start budget = %#v, ok=%v", reservation, ok)
	}
	var payload appwire.TurnStartParams
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		t.Fatalf("decode reserved start payload: %v", err)
	}
	if !reflect.DeepEqual(payload.Input, params.Input) {
		t.Fatalf("reserved start input = %#v, want %#v", payload.Input, params.Input)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	response, err := restored.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("recover reserved start: %v", err)
	}
	if response.Turn.ID != record.StableTurnID {
		t.Fatalf("recovered turn ID = %q, want %q", response.Turn.ID, record.StableTurnID)
	}
	recovered := restored.clientMutations.Snapshot()
	if recovered.Journal[params.ClientMutationID].AttemptGeneration != 2 ||
		!reflect.DeepEqual(recovered.PendingExecutions[params.ClientMutationID].Input, params.Input) {
		t.Fatalf("recovered start snapshot = %#v", recovered)
	}
}

func TestClientMutation_StartClaimedWithoutTranscriptRestoresRunnableSameTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume claimed start"}},
	}
	started, _ := acceptAndClaimStart(t, sess, params)
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.Method != mutationstore.MethodStart ||
		pending.ExecutionState != "accepted" ||
		pending.TurnID != started.Turn.ID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored claimed start = %#v", pending)
	}
	if _, reserved := snapshot.BudgetReservations[params.ClientMutationID]; !reserved {
		t.Fatal("restored claimed start has no turn-budget reservation")
	}
	if snapshot.AcceptedTurns != 0 {
		t.Fatalf("accepted turns after returning claimed start = %d, want 0", snapshot.AcceptedTurns)
	}
	reclaimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("reclaim restored start: claimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}
	if reclaimed.ClientMutationID != params.ClientMutationID ||
		reclaimed.StableTurnID != started.Turn.ID ||
		reclaimed.Text != "resume claimed start" {
		t.Fatalf("reclaimed start = %#v, want original logical turn", reclaimed)
	}
}

// TestClientMutation_StartReplayStaysPendingWhileClaimed pins the contract on
// the PRIMARY start path: AcceptClientMutationStart's replay branch copies
// lookup.Record.ProjectionState straight into the receipt
// (session_client_mutation.go's replay-disposition handling), so a turn/start
// retry between claim and transcript incorporation must still read pending.
// The input is durable and claimed, but nothing describes it as visible until
// markClaimedUserTranscriptIncorporated runs; reporting reflected here is the
// exact browser symptom this task exists to fix
// (mutationOutboxIndexedDB.ts:172 retains only on "pending"), reached through
// the primary start entry point rather than the queue path.
func TestClientMutation_StartReplayStaysPendingWhileClaimed(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	_, claimed := acceptAndClaimStart(t, sess, params)
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimClientMutationStart claimed = %#v, want %q", claimed, params.ClientMutationID)
	}

	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay claimed start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("claimed start replay receipt = %#v, want replayed/pending", replayed.Receipt)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("claimed start pending projection = %q, want pending", got)
	}
}

func TestClientMutation_StartClaimedWithTranscriptRestoresRunnableWithoutDuplicateAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-incorporated-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume after append"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	turn := schema.NewTurn(schema.TurnUserInput, admission.BuildUserInputMessage(claimed.Text, claimed.Images, nil))
	turn.ClientMutationID = claimed.ClientMutationID
	turn.StableTurnID = claimed.StableTurnID
	if err := sess.appendTurnAfterTranscriptWrite(
		turn,
		func() error { return sess.appendClientMutationTranscriptLocked(turn) },
		func() { sess.history = append(sess.history, turn) },
	); err != nil {
		t.Fatalf("append claimed start: %v", err)
	}
	if err := sess.markClaimedUserTranscriptIncorporated(claimed.ClientMutationID); err != nil {
		t.Fatalf("mark claimed start incorporated: %v", err)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok ||
		pending.Method != mutationstore.MethodStart ||
		pending.ExecutionState != "incorporated" ||
		pending.TurnID != started.Turn.ID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored incorporated start = %#v, ok=%v", pending, ok)
	}
	if snapshot.Journal[params.ClientMutationID].OperationState == mutationstore.OperationTerminal {
		t.Fatal("restored incorporated start was terminalized as steering")
	}
	if len(snapshot.SteeringOrder) != 0 || len(restored.SteeringQueueSnapshot()) != 0 {
		t.Fatalf("restored start entered steering projection: order=%v queue=%v",
			snapshot.SteeringOrder, restored.SteeringQueueSnapshot())
	}
	reclaimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim incorporated start: claimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}
	if reclaimed.ClientMutationID != params.ClientMutationID ||
		reclaimed.StableTurnID != started.Turn.ID {
		t.Fatalf("incorporated recovery claim = %#v", reclaimed)
	}
	// The reclaim above resumes a start whose transcript item was already
	// durably written before the crash (asserted above: ExecutionState
	// "incorporated"). Reclaiming it must not downgrade that already-visible
	// state back to pending -- only a fresh accepted->claimed transition
	// earns a pending write.
	afterReclaim := restored.clientMutations.Snapshot()
	if got := afterReclaim.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated start reclaim record projection = %q, want reflected", got)
	}
	if got := afterReclaim.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated start reclaim pending projection = %q, want reflected", got)
	}
	before := countClientMutationTranscriptTurns(t, restored, params.ClientMutationID)
	if err := restored.acceptUserInput(
		withQueuedClientMutation(context.Background(), reclaimed),
		reclaimed.Text,
		reclaimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("resume incorporated start: %v", err)
	}
	after := countClientMutationTranscriptTurns(t, restored, params.ClientMutationID)
	if after != before {
		t.Fatalf("incorporated recovery appended duplicate transcript item: before=%d after=%d", before, after)
	}
}

func TestClientMutation_IncorporationFailureWritesOneFailedIdentityBearingUserItem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-incorporation-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "preserve failed start"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	injected := errors.New("deterministic pre-append failure")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return injected }

	err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("acceptUserInput error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "failed" ||
		record.ProjectionState != appwire.MutationProjectionReflected ||
		len(record.Payload) != 0 {
		t.Fatalf("failed mutation record = %#v", record)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("failed mutation remained runnable")
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("active turn after deterministic failure = %q", snapshot.ActiveTurnID)
	}
	var liveUser, liveFailure int
	for {
		select {
		case event := <-sess.Events():
			switch event.Kind {
			case events.EventUserInput:
				data, _ := event.Data.(events.UserInputData)
				if data.ClientMutationID == params.ClientMutationID && data.StableTurnID == started.Turn.ID {
					liveUser++
				}
			case events.EventError:
				liveFailure++
			}
		default:
			if liveUser != 1 || liveFailure != 1 {
				t.Fatalf("live failed projection: user=%d error=%d, want 1 each", liveUser, liveFailure)
			}
			goto eventsDrained
		}
	}
eventsDrained:
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	var userTurns, failureTurns int
	for _, turn := range restored.history {
		if turn.ClientMutationID != params.ClientMutationID {
			continue
		}
		if turn.StableTurnID != started.Turn.ID {
			t.Fatalf("failed transcript stable turn = %q, want %q", turn.StableTurnID, started.Turn.ID)
		}
		switch turn.Kind {
		case schema.TurnUserInput:
			userTurns++
		case schema.TurnFailure:
			failureTurns++
			if turn.Error == nil || turn.Error.Message == "" {
				t.Fatalf("failure turn has no diagnostic: %#v", turn)
			}
		}
	}
	if userTurns != 1 || failureTurns != 1 {
		t.Fatalf("failed transcript items: user=%d failure=%d, want 1 each", userTurns, failureTurns)
	}
	replayed, err := restored.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay failed start receipt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != started.Turn.ID {
		t.Fatalf("failed start replay = %#v", replayed)
	}
}

func TestClientMutation_StartTranscriptIOFailureRemainsRunnable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-transcript-io-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry durable append"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	injected := errors.New("transcript storage unavailable")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error { return injected }
	err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("acceptUserInput error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" || pending.TurnID != started.Turn.ID {
		t.Fatalf("start after transcript I/O failure = %#v", pending)
	}
	if _, ok := snapshot.BudgetReservations[params.ClientMutationID]; !ok {
		t.Fatal("transcript I/O failure lost start budget reservation")
	}
	if snapshot.Journal[params.ClientMutationID].OperationState != mutationstore.OperationApplied {
		t.Fatalf("transcript I/O failure terminalized start: %#v", snapshot.Journal[params.ClientMutationID])
	}
}

func TestClientMutation_StartTranscriptIOFailureProcessPathRemainsRunnable(t *testing.T) {
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("must not run") }))
	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: afero.NewMemMapFs()}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-process-transcript-io-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry whole process path"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	injected := errors.New("transcript storage unavailable")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error { return injected }
	_, err = sess.processInputKindWithProvenance(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		EntryUserInput,
		nil,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("process claimed start error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" || pending.TurnID != started.Turn.ID {
		t.Fatalf("start after process-level transcript I/O failure = %#v", pending)
	}
	if snapshot.Journal[params.ClientMutationID].OperationState != mutationstore.OperationApplied {
		t.Fatalf("process-level transcript I/O failure terminalized start: %#v", snapshot.Journal[params.ClientMutationID])
	}
}

func TestClientMutation_StartLifecycleTerminalizesAfterRunnerCompletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess, err := NewSession(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: afero.NewMemMapFs()}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-runner-terminal",
		Input:            []appwire.InputItem{{Type: "text", Text: "finish this start"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	ctx := withQueuedClientMutation(context.Background(), claimed)
	if _, err := sess.processInputKindWithProvenance(
		ctx,
		claimed.Text,
		claimed.Images,
		EntryUserInput,
		nil,
	); err != nil {
		t.Fatalf("process claimed start: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "terminal" ||
		len(record.Payload) != 0 {
		t.Fatalf("completed start record = %#v", record)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("active turn after completion = %q", snapshot.ActiveTurnID)
	}
	if _, pending := snapshot.PendingExecutions[params.ClientMutationID]; pending {
		t.Fatal("completed start remained pending")
	}
	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay completed start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != started.Turn.ID {
		t.Fatalf("completed start replay = %#v", replayed)
	}
}

// crashStartIncorporationAtBoundary claims a start, injects a pre-append
// failure, and crashes the session at the named failure-recovery boundary.
func crashStartIncorporationAtBoundary(t *testing.T, boundary, mutationID, text string) (string, string, appwire.TurnStartParams, appwire.TurnStartResponse, *Session) {
	t.Helper()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash at " + boundary)
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(got string) error {
		if got == boundary {
			return crash
		}
		return nil
	}
	err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, failure) || !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput error = %v, want failure and crash", err)
	}
	return dir, id, params, started, sess
}

func TestClientMutation_IncorporationFailureCrashBoundariesRecoverWithoutDuplicates(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"after_user", "after_failure"} {
		t.Run(boundary, func(t *testing.T) {
			dir, _, params, started, sess := crashStartIncorporationAtBoundary(
				t, boundary, "start-failure-crash-"+boundary, "recover failed start")
			record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
			if record.ExecutionState != "failureRecording" || record.Failure == nil {
				t.Fatalf("crash did not retain failure intent: %#v", record)
			}
			restored := closeAndRestorePersistedSession(t, sess, dir)
			defer restored.Close()
			var userTurns, failureTurns int
			for _, turn := range restored.history {
				if turn.ClientMutationID != params.ClientMutationID {
					continue
				}
				if turn.StableTurnID != started.Turn.ID {
					t.Fatalf("recovered stable turn = %q, want %q", turn.StableTurnID, started.Turn.ID)
				}
				switch turn.Kind {
				case schema.TurnUserInput:
					userTurns++
				case schema.TurnFailure:
					failureTurns++
				}
			}
			if userTurns != 1 || failureTurns != 1 {
				t.Fatalf("recovered failed transcript items: user=%d failure=%d", userTurns, failureTurns)
			}
			recovered := restored.clientMutations.Snapshot()
			if recovered.Journal[params.ClientMutationID].ExecutionState != "failed" {
				t.Fatalf("recovered failure record = %#v", recovered.Journal[params.ClientMutationID])
			}
			if _, pending := recovered.PendingExecutions[params.ClientMutationID]; pending {
				t.Fatal("recovered failure remained pending")
			}
		})
	}
}

// TestRestoreSession_RestoredTranscriptIncludesClientMutationFailureRecovery
// pins restore-tail transcript visibility across the failure-recovery append:
// the entries restore hands to rearmRootDelegateAttentionFromTranscript and the
// TranscriptEntries count on SessionStart must match what transcriptview.ReadTranscriptFull
// sees in the same file, rather than keeping the pre-recovery list.
func TestRestoreSession_RestoredTranscriptIncludesClientMutationFailureRecovery(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"after_user", "after_failure"} {
		t.Run(boundary, func(t *testing.T) {
			dir, id, params, started, sess := crashStartIncorporationAtBoundary(
				t, boundary, "start-failure-recovery-visibility-"+boundary, "recover failed start for the retained list")
			sess.Close()

			var entries []transcript.Entry
			restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{
				testOnly: testConfig{
					delegateAttentionFoldEntries: func(got *transcript.Entries) (attentionfold.Fold, error) {
						entries = got.Retained()
						return attentionfold.FromEntries(entries)
					},
				},
			})
			var sessionStartEntries int
			var gotSessionStart bool
			drained := make(chan struct{})
			restored.ConsumeEventsLossless(func(ev events.SessionEvent) {
				if ev.Kind == events.EventSessionStart {
					if data, ok := ev.Data.(events.SessionStartData); ok {
						sessionStartEntries = data.TranscriptEntries
						gotSessionStart = true
					}
				}
			}, func() { close(drained) })
			restored.Close()
			<-drained
			if entries == nil {
				t.Fatal("restore handed over no transcript entries")
			}
			path := transcriptPath(restored.stateDir, restored.id)
			onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
			if err != nil {
				t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
			}
			if len(entries) != len(onDisk.Entries) {
				t.Fatalf("retained entries = %d, on-disk entries = %d; the recovery append must be visible to the retained list", len(entries), len(onDisk.Entries))
			}
			if !gotSessionStart || sessionStartEntries != len(onDisk.Entries) {
				t.Fatalf("SessionStart TranscriptEntries = %d (seen=%t), want %d", sessionStartEntries, gotSessionStart, len(onDisk.Entries))
			}
			// Same count and same last turn: the retained list ends where the
			// file ends, so serve's projection fence cannot lag the file. The
			// last turn compared is the last model-history one: the recovered
			// failure's execution ends with a transcript-only completion.
			lastHistory := func(entries []transcript.Entry) transcript.Entry {
				for _, entry := range slices.Backward(entries) {
					if !entry.Turn.Kind.TranscriptOnly() {
						return entry
					}
				}
				return transcript.Entry{}
			}
			lastRetained, lastOnDisk := lastHistory(entries), lastHistory(onDisk.Entries)
			if lastRetained.Turn.StableTurnID != lastOnDisk.Turn.StableTurnID ||
				lastRetained.Turn.Kind != lastOnDisk.Turn.Kind ||
				lastRetained.Turn.ClientMutationID != lastOnDisk.Turn.ClientMutationID {
				t.Fatalf("last retained turn = %#v, want the on-disk last turn %#v", lastRetained.Turn, lastOnDisk.Turn)
			}
			if lastOnDisk.Turn.ClientMutationID != params.ClientMutationID {
				t.Fatalf("on-disk last turn mutation = %q, want the recovered failure %q", lastOnDisk.Turn.ClientMutationID, params.ClientMutationID)
			}
			if lastOnDisk.Turn.StableTurnID != started.Turn.ID {
				t.Fatalf("on-disk last stable turn = %q, want %q", lastOnDisk.Turn.StableTurnID, started.Turn.ID)
			}
		})
	}
}

func TestRecoverClientMutationFailuresNil(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.recoverClientMutationFailures(true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestRecoverClientMutationFailuresNilStore(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.recoverClientMutationFailures(true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}
