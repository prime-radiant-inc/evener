package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// A command whose effect the disk refused holds no queued message any longer,
// because its sender may never repeat it. A cancellation removes its message all
// the same: a restart would carry it out too.
func TestCommandWithoutSavedEffectHoldsNoQueuedMessage(t *testing.T) {
	refused := errors.New("the disk refused")
	for method, want := range map[string]struct {
		err   error
		waits []string
	}{
		mutationstore.MethodCancel:  {err: nil, waits: []string{"b"}},
		mutationstore.MethodDrain:   {err: refused, waits: []string{"a", "b"}},
		mutationstore.MethodPromote: {err: refused, waits: []string{"a", "b"}},
	} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			store, err := newClientMutationStore(dir, "session")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
				for _, id := range []string{"a", "b"} {
					snapshot.InputQueue = append(snapshot.InputQueue, mutationstore.QueueEntry{
						ID: id, ClientMutationID: "send-" + id, Input: []appwire.InputItem{{Type: "text", Text: id}},
					})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			request, err := mutationstore.NewRequest(method, "command", map[string]string{"entry": "a"})
			if err != nil {
				t.Fatal(err)
			}
			hold := func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
				record.StableQueueEntryIDs = []string{"a"}
				return nil
			}
			var response appwire.TurnCancelQueuedResponse
			effect := func(snapshot *mutationstore.Snapshot, record *mutationstore.Record) error {
				return mutationstore.ApplyCancelQueued("session", snapshot, record, &response, nil)
			}
			check := func(when string, snapshot mutationstore.Snapshot, waits []string) {
				t.Helper()
				var got []string
				for _, entry := range snapshot.InputQueue {
					got = append(got, entry.ID)
					if mutationstore.QueueEntryReserved(&snapshot, entry.ID) {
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
			restarted, err := newClientMutationStore(dir, "session")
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
