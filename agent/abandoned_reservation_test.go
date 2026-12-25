package agent

import (
	"errors"
	"testing"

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
		clientMutationMethodCancel:  {err: nil, waits: []string{"b"}},
		clientMutationMethodDrain:   {err: refused, waits: []string{"a", "b"}},
		clientMutationMethodPromote: {err: refused, waits: []string{"a", "b"}},
	} {
		t.Run(method, func(t *testing.T) {
			dir := t.TempDir()
			store, err := newClientMutationStore(dir, "session")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.mutate(func(snapshot *clientMutationSnapshot) error {
				for _, id := range []string{"a", "b"} {
					snapshot.InputQueue = append(snapshot.InputQueue, clientMutationQueueEntry{
						ID: id, ClientMutationID: "send-" + id, Input: []appwire.InputItem{{Type: "text", Text: id}},
					})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			request, err := newClientMutationRequest(method, "command", map[string]string{"entry": "a"})
			if err != nil {
				t.Fatal(err)
			}
			hold := func(_ *clientMutationSnapshot, record *clientMutationRecord) error {
				record.StableQueueEntryIDs = []string{"a"}
				return nil
			}
			var response appwire.TurnCancelQueuedResponse
			effect := func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
				return applyCancelQueuedInput("session", snapshot, record, &response, nil)
			}
			check := func(when string, snapshot clientMutationSnapshot, waits []string) {
				t.Helper()
				var got []string
				for _, entry := range snapshot.InputQueue {
					got = append(got, entry.ID)
					if clientMutationQueueEntryReserved(&snapshot, entry.ID) {
						t.Errorf("%s: %s is held by a command that nobody carries out", when, entry.ID)
					}
				}
				if len(got) != len(waits) || got[0] != waits[0] {
					t.Errorf("%s: %v waits, want %v", when, got, waits)
				}
			}

			store.faults.BeforeEffectSnapshotRename = func() error { return refused }
			if _, err := store.executeAtomic(request, hold, effect); !errors.Is(err, want.err) {
				t.Fatalf("error = %v, want %v", err, want.err)
			}
			check("after the refusal", store.snapshot(), want.waits)
			restarted, err := newClientMutationStore(dir, "session")
			if err != nil {
				t.Fatal(err)
			}
			check("after a restart", restarted.snapshot(), want.waits)

			store.faults.BeforeEffectSnapshotRename = nil
			if err := store.saveUnsaved(); err != nil {
				t.Fatal(err)
			}
			if store.owesSave() {
				t.Error("the store still owes the disk a save")
			}
			if _, err := store.executeAtomic(request, hold, effect); err != nil {
				t.Fatal(err)
			}
			check("after the repeat", store.snapshot(), []string{"b"})
		})
	}
}
