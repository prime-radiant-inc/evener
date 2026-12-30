package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// Both equal resaves and rewrites must preserve an explicit empty result.
func TestHumanNoteRecordedResultSurvivesNewerWrites(t *testing.T) {
	t.Parallel()
	for _, original := range []string{"A", ""} {
		for _, rewrite := range []bool{false, true} {
			t.Run(original+map[bool]string{false: "/noop", true: "/rewrite"}[rewrite], func(t *testing.T) {
				s := newDurableHumanNoteSession(t)
				if _, err := s.SetHumanNote("seed", "seed"); err != nil {
					t.Fatal(err)
				}
				saveHumanNoteWithLostResponse(t, s, "original", original)
				reloadHumanNoteStore(t, s)
				if rewrite {
					if _, err := s.SetHumanNote("intervening", "X"); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := s.SetHumanNote("fresh", original); err != nil {
					t.Fatal(err)
				}
				if _, err := s.SetHumanNote("latest", "D"); err != nil {
					t.Fatal(err)
				}
				reloadHumanNoteStore(t, s)
				before := len(s.clientMutations.Snapshot().SteeringOrder)
				// Clear prior notifications before asserting replay emits nothing.
				for len(s.Events()) > 0 {
					<-s.Events()
				}
				replay, err := s.SetHumanNote("original", original)
				if err != nil {
					t.Fatal(err)
				}
				if replay.Note != original || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
					t.Fatalf("replay = %+v", replay)
				}
				if note, _ := s.notesSnapshot(); note != "D" {
					t.Fatalf("retry reverted note to %q", note)
				}
				if len(s.clientMutations.Snapshot().SteeringOrder) != before {
					t.Fatal("retry duplicated notification")
				}
				select {
				case ev := <-s.Events():
					if ev.Kind == events.EventNotesUpdated {
						t.Fatal("replay emitted update")
					}
				default:
				}
			})
		}
	}
}

func TestHumanNoteFailedRewritePreservesEarlierRecordedResult(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("latest", "X"); err != nil {
		t.Fatal(err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("failed rewrite") }
	if _, err := s.SetHumanNote("rewrite", "A"); err == nil {
		t.Fatal("missing fault")
	}
	reloadHumanNoteStore(t, s)
	replay, err := s.SetHumanNote("first", "A")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Note != "A" {
		t.Fatalf("recorded response = %+v", replay)
	}
	if note, _ := s.notesSnapshot(); note != "X" {
		t.Fatalf("failed rewrite/retry changed note to %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 2 {
		t.Fatal("failed rewrite or replay queued notification")
	}
}

// The original mutation owns the note and its notification after the atomic rename.
func TestHumanNoteLostResponseSameValueSaveDoesNotAdopt(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "first", "sentinel")
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("second", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Note != "sentinel" || response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	reloadHumanNoteStore(t, s)
	if _, err := s.SetHumanNote("third", "sentinel"); err != nil {
		t.Fatal(err)
	}
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 1 || len(snapshot.SteeringOrder) != 1 || snapshot.SteeringOrder[0] != "first" {
		t.Fatalf("duplicate notification: %+v", snapshot.SteeringOrder)
	}
	if snapshot.Journal["first"].SteeringKind != events.SteeringKindHumanNote {
		t.Fatal("lost typed notification")
	}
}

func TestHumanNoteNoOpFailureDoesNotSpendNotification(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "sentinel"); err != nil {
		t.Fatal(err)
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("noop rename failure") }
	if _, err := s.SetHumanNote("second", "sentinel"); err == nil {
		t.Fatal("missing fault")
	}
	reloadHumanNoteStore(t, s)
	if _, err := s.SetHumanNote("second", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("notification ownership changed: %v", got)
	}
}

func TestHumanNoteNoOpUnderFencePreservesAcceptedNotification(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	response, err := s.SetHumanNote("second", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	if _, err := s.SetHumanNote("third", "different"); !isHumanNoteConflict(err) {
		t.Fatalf("changed save = %v", err)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("fence changed accepted work: %v", got)
	}
}

func TestHumanNoteAtomicNoOpHeldAndConsumedReceipt(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatal(err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.SteeringHeld = true; return nil }); err != nil {
		t.Fatal(err)
	}
	first, err := s.SetHumanNote("save", " sentinel ")
	if err != nil {
		t.Fatal(err)
	}
	same, err := s.SetHumanNote("same", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if first.Note != "sentinel" || first.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("accepted = %+v", first)
	}
	if same.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", same)
	}
	snapshot := s.clientMutations.Snapshot()
	if !snapshot.SteeringHeld || len(snapshot.SteeringOrder) != 1 || len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("held noop state = %+v", snapshot)
	}
	if _, err := s.SetHumanNote("save", " sentinel "); err != nil {
		t.Fatal(err)
	}
	if !s.clientMutations.Committed().SteeringHeld {
		t.Fatal("replay unparked steering")
	}
	if turnID, ok := s.claimSteeringCarrierTurn(); ok {
		t.Fatalf("held notification claimed carrier %q", turnID)
	}
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("different raw payload reused ID")
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.SteeringHeld = false; return nil }); err != nil {
		t.Fatal(err)
	}
	drained := s.drainSteering()
	if len(drained) != 1 || drained[0].Kind != events.SteeringKindHumanNote || drained[0].ClientMutationID != "save" {
		t.Fatalf("drained = %+v", drained)
	}
	if s.consumeSteeringMessage(drained[0]) == steeringAppendFailed {
		t.Fatal("steering consumption failed")
	}
	replay, err := s.SetHumanNote("save", " sentinel ")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Receipt.ProjectionState != appwire.MutationProjectionReflected || len(s.clientMutations.Snapshot().PendingExecutions) != 0 {
		t.Fatalf("consumed receipt = %+v", replay)
	}
}
