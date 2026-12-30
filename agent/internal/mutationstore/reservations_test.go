package mutationstore

import (
	"errors"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/appwire"
)

func TestClientMutationQueueConstants(t *testing.T) {
	t.Parallel()
	if MethodQueue != "turn/queue" {
		t.Fatalf("MethodQueue = %q", MethodQueue)
	}
	if MethodSteer != "turn/steer" {
		t.Fatalf("MethodSteer = %q", MethodSteer)
	}
	if MethodDrain != "turn/drainAsSteer" {
		t.Fatalf("MethodDrain = %q", MethodDrain)
	}
	if MethodPromote != "turn/promoteQueuedAsSteer" {
		t.Fatalf("MethodPromote = %q", MethodPromote)
	}
	if MethodCancel != "turn/cancelQueued" {
		t.Fatalf("MethodCancel = %q", MethodCancel)
	}
}

func TestClientMutationQueueEntryIndex(t *testing.T) {
	t.Parallel()
	entries := []QueueEntry{
		{ID: "q_1"},
		{ID: "q_2"},
		{ID: "q_3"},
	}
	t.Run("found", func(t *testing.T) {
		if i := QueueEntryIndex(entries, "q_2"); i != 1 {
			t.Fatalf("index = %d, want 1", i)
		}
	})
	t.Run("not found", func(t *testing.T) {
		if i := QueueEntryIndex(entries, "q_999"); i != -1 {
			t.Fatalf("index = %d, want -1", i)
		}
	})
	t.Run("empty queue", func(t *testing.T) {
		if i := QueueEntryIndex(nil, "q_1"); i != -1 {
			t.Fatalf("index = %d, want -1", i)
		}
	})
}

func TestClientMutationQueueEntryReserved(t *testing.T) {
	t.Parallel()
	t.Run("not reserved", func(t *testing.T) {
		snap := &Snapshot{
			Journal: map[string]Record{},
		}
		if QueueEntryReserved(snap, "q_1") {
			t.Fatalf("expected not reserved")
		}
	})
	for _, tc := range []struct {
		name     string
		state    OperationState
		reserved bool
	}{
		{"reserved by inFlight record", OperationInFlight, true},
		{"not reserved by applied record", OperationApplied, false},
		{"not reserved by terminal record", OperationTerminal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &Snapshot{
				Journal: map[string]Record{
					"cm_1": {OperationState: tc.state, StableQueueEntryIDs: []string{"q_1"}},
				},
			}
			if got := QueueEntryReserved(snap, "q_1"); got != tc.reserved {
				t.Fatalf("reserved with state %s = %t, want %t", tc.state, got, tc.reserved)
			}
		})
	}
}

func TestRemoveQueuedMutationSource(t *testing.T) {
	t.Parallel()
	t.Run("existing record", func(t *testing.T) {
		snap := &Snapshot{
			BudgetReservations: map[string]BudgetReservation{
				"cm_1": {Slots: 1},
			},
			Journal: map[string]Record{
				"cm_1": {OperationState: OperationApplied},
			},
		}
		entry := QueueEntry{ClientMutationID: "cm_1"}
		RemoveQueueSource(snap, entry, "transformed")
		if _, exists := snap.BudgetReservations["cm_1"]; exists {
			t.Fatalf("expected reservation to be deleted")
		}
		record, ok := snap.Journal["cm_1"]
		if !ok {
			t.Fatalf("expected record to still exist")
		}
		if record.OperationState != OperationTerminal {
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
		snap := &Snapshot{
			BudgetReservations: map[string]BudgetReservation{},
			Journal:            map[string]Record{},
		}
		entry := QueueEntry{ClientMutationID: "cm_nonexistent"}
		RemoveQueueSource(snap, entry, "canceled")
		// Should just delete the (non-existent) reservation and return
		if len(snap.BudgetReservations) != 0 {
			t.Fatalf("expected empty reservations")
		}
		if len(snap.Journal) != 0 {
			t.Fatalf("expected empty journal")
		}
	})
}

// A command whose effect the disk refused holds no queued message any longer,
// because its sender may never repeat it. A cancellation removes its message all
// the same: a restart would carry it out too.
func TestCommandWithoutSavedEffectHoldsNoQueuedMessage(t *testing.T) {
	refused := errors.New("the disk refused")
	for method, want := range map[string]struct {
		err   error
		waits []string
	}{
		MethodCancel:  {err: nil, waits: []string{"b"}},
		MethodDrain:   {err: refused, waits: []string{"a", "b"}},
		MethodPromote: {err: refused, waits: []string{"a", "b"}},
	} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			store, err := New(afero.NewOsFs(), dir, "session", Faults{})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Mutate(func(snapshot *Snapshot) error {
				for _, id := range []string{"a", "b"} {
					snapshot.InputQueue = append(snapshot.InputQueue, QueueEntry{
						ID: id, ClientMutationID: "send-" + id, Input: []appwire.InputItem{{Type: "text", Text: id}},
					})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			request, err := NewRequest(method, "command", map[string]string{"entry": "a"})
			if err != nil {
				t.Fatal(err)
			}
			hold := func(_ *Snapshot, record *Record) error {
				record.StableQueueEntryIDs = []string{"a"}
				return nil
			}
			var response appwire.TurnCancelQueuedResponse
			effect := func(snapshot *Snapshot, record *Record) error {
				return ApplyCancelQueued("session", snapshot, record, &response, nil)
			}
			check := func(when string, snapshot Snapshot, waits []string) {
				t.Helper()
				var got []string
				for _, entry := range snapshot.InputQueue {
					got = append(got, entry.ID)
					if QueueEntryReserved(&snapshot, entry.ID) {
						t.Errorf("%s: %s is held by a command that nobody carries out", when, entry.ID)
					}
				}
				if len(got) != len(waits) || got[0] != waits[0] {
					t.Errorf("%s: %v waits, want %v", when, got, waits)
				}
			}

			store.Faults.BeforeEffectSnapshotRename = func() error { return refused }
			if _, err := store.ExecuteAtomic(request, hold, effect); !errors.Is(err, want.err) {
				t.Fatalf("error = %v, want %v", err, want.err)
			}
			check("after the refusal", store.Snapshot(), want.waits)
			restarted, err := New(afero.NewOsFs(), dir, "session", Faults{})
			if err != nil {
				t.Fatal(err)
			}
			check("after a restart", restarted.Snapshot(), want.waits)

			store.Faults.BeforeEffectSnapshotRename = nil
			if err := store.SaveUnsaved(); err != nil {
				t.Fatal(err)
			}
			if store.OwesSave() {
				t.Error("the store still owes the disk a save")
			}
			if _, err := store.ExecuteAtomic(request, hold, effect); err != nil {
				t.Fatal(err)
			}
			check("after the repeat", store.Snapshot(), []string{"b"})
		})
	}
}
