package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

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
	sess.queueEventsMu.Lock()
	sess.publishedQueueRevision = 2
	sess.mu.Lock()
	sess.inbox.ReflectClientInput([]queuedInput{{ID: "newer", Text: "newer projection"}})
	sess.mu.Unlock()
	sess.queueEventsMu.Unlock()

	sess.reflectDurableInputQueue()
	if got := sess.QueueTexts(); len(got) != 1 || got[0] != "newer projection" {
		t.Fatalf("older revision clobbered newer projection: %#v", got)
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
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	revision := sess.clientMutations.Snapshot().QueueRevision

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

// TestClientMutation_DrainEmitsConsumedClientMutationIDs (issue #1704) verifies
// the drain's own QueueChanged push names the client mutation ids it consumed,
// so a client can settle those optimistic records by positive evidence instead
// of inferring consumption from sequence order.
func TestClientMutation_DrainEmitsConsumedClientMutationIDs(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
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

	evs, stop := captureEvents(sess)
	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-consumed",
		ExpectedQueueRevision: snapshot.QueueRevision,
	})
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}

	var latest *events.QueueChangedData
	for _, ev := range *evs {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatal("no QueueChanged event observed for the drain")
	}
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
	params := appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-replay-consumed",
		ExpectedQueueRevision: snapshot.QueueRevision,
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
	var latest *events.QueueChangedData
	for _, ev := range *evs {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatal("no QueueChanged event observed for the cancellation")
	}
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
	var latest *events.QueueChangedData
	for _, ev := range *evs {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatal("no QueueChanged event observed for the promotion")
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(latest.ConsumedClientMutationIDs, want) {
		t.Fatalf("push ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, want)
	}
}

func TestClientMutation_PromoteRejectsShiftedEntryDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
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
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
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
	id := sess.ID()
	if err := sess.Enqueue(context.Background(), "accepted"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	preRestartRevision := sess.clientMutations.Snapshot().QueueRevision
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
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
	id := sess.ID()
	before := sess.clientMutations.Snapshot().QueueRevision
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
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

func TestClientMutationQueueConstants(t *testing.T) {
	t.Parallel()
	if mutationstore.MethodQueue != "turn/queue" {
		t.Fatalf("mutationstore.MethodQueue = %q", mutationstore.MethodQueue)
	}
	if mutationstore.MethodSteer != "turn/steer" {
		t.Fatalf("mutationstore.MethodSteer = %q", mutationstore.MethodSteer)
	}
	if mutationstore.MethodDrain != "turn/drainAsSteer" {
		t.Fatalf("mutationstore.MethodDrain = %q", mutationstore.MethodDrain)
	}
	if mutationstore.MethodPromote != "turn/promoteQueuedAsSteer" {
		t.Fatalf("mutationstore.MethodPromote = %q", mutationstore.MethodPromote)
	}
	if mutationstore.MethodCancel != "turn/cancelQueued" {
		t.Fatalf("mutationstore.MethodCancel = %q", mutationstore.MethodCancel)
	}
}

func TestClientMutationQueueEntryIndex(t *testing.T) {
	t.Parallel()
	entries := []mutationstore.QueueEntry{
		{ID: "q_1"},
		{ID: "q_2"},
		{ID: "q_3"},
	}
	t.Run("found", func(t *testing.T) {
		if i := mutationstore.QueueEntryIndex(entries, "q_2"); i != 1 {
			t.Fatalf("index = %d, want 1", i)
		}
	})
	t.Run("not found", func(t *testing.T) {
		if i := mutationstore.QueueEntryIndex(entries, "q_999"); i != -1 {
			t.Fatalf("index = %d, want -1", i)
		}
	})
	t.Run("empty queue", func(t *testing.T) {
		if i := mutationstore.QueueEntryIndex(nil, "q_1"); i != -1 {
			t.Fatalf("index = %d, want -1", i)
		}
	})
}

func TestClientMutationQueueEntryReserved(t *testing.T) {
	t.Parallel()
	t.Run("not reserved", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			Journal: map[string]mutationstore.Record{},
		}
		if mutationstore.QueueEntryReserved(snap, "q_1") {
			t.Fatalf("expected not reserved")
		}
	})
	for _, tc := range []struct {
		name     string
		state    mutationstore.OperationState
		reserved bool
	}{
		{"reserved by inFlight record", mutationstore.OperationInFlight, true},
		{"not reserved by applied record", mutationstore.OperationApplied, false},
		{"not reserved by terminal record", mutationstore.OperationTerminal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &mutationstore.Snapshot{
				Journal: map[string]mutationstore.Record{
					"cm_1": {OperationState: tc.state, StableQueueEntryIDs: []string{"q_1"}},
				},
			}
			if got := mutationstore.QueueEntryReserved(snap, "q_1"); got != tc.reserved {
				t.Fatalf("reserved with state %s = %t, want %t", tc.state, got, tc.reserved)
			}
		})
	}
}

func TestRemoveQueuedMutationSource(t *testing.T) {
	t.Parallel()
	t.Run("existing record", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			BudgetReservations: map[string]mutationstore.BudgetReservation{
				"cm_1": {Slots: 1},
			},
			Journal: map[string]mutationstore.Record{
				"cm_1": {OperationState: mutationstore.OperationApplied},
			},
		}
		entry := mutationstore.QueueEntry{ClientMutationID: "cm_1"}
		mutationstore.RemoveQueueSource(snap, entry, "transformed")
		if _, exists := snap.BudgetReservations["cm_1"]; exists {
			t.Fatalf("expected reservation to be deleted")
		}
		record, ok := snap.Journal["cm_1"]
		if !ok {
			t.Fatalf("expected record to still exist")
		}
		if record.OperationState != mutationstore.OperationTerminal {
			t.Fatalf("expected terminal, got %v", record.OperationState)
		}
		if record.ExecutionState != "transformed" {
			t.Fatalf("executionState = %q", record.ExecutionState)
		}
		if record.ProjectionState != appwire.MutationProjectionRemoved {
			t.Fatalf("projectionState = %v", record.ProjectionState)
		}
		if record.Payload != nil {
			t.Fatalf("expected payload to be nil")
		}
	})
	t.Run("non-existing record", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			BudgetReservations: map[string]mutationstore.BudgetReservation{},
			Journal:            map[string]mutationstore.Record{},
		}
		entry := mutationstore.QueueEntry{ClientMutationID: "cm_nonexistent"}
		mutationstore.RemoveQueueSource(snap, entry, "canceled")
		// Should just delete the (non-existent) reservation and return
		if len(snap.BudgetReservations) != 0 {
			t.Fatalf("expected empty reservations")
		}
		if len(snap.Journal) != 0 {
			t.Fatalf("expected empty journal")
		}
	})
}
