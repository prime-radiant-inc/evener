package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
)

// A command whose effect the disk refused holds no queued message any longer:
// its sender may never repeat it. A repeat still finds the message.
func TestCommandWithoutEffectLetsGoOfItsQueuedMessages(t *testing.T) {
	queued := func(id string) clientMutationQueueEntry {
		return clientMutationQueueEntry{ID: id, ClientMutationID: "send-" + id, Input: []appwire.InputItem{{Type: "text", Text: id}}}
	}
	store, err := newClientMutationStore(t.TempDir(), "session")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.mutate(func(snapshot *clientMutationSnapshot) error {
		snapshot.InputQueue = []clientMutationQueueEntry{queued("a"), queued("b")}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	request, err := newClientMutationRequest(clientMutationMethodCancel, "take-back", map[string]string{"entry": "a"})
	if err != nil {
		t.Fatal(err)
	}
	hold := func(_ *clientMutationSnapshot, record *clientMutationRecord) error {
		record.StableQueueEntryIDs = []string{"a"}
		return nil
	}
	var heldAtEffect []bool
	take := func(snapshot *clientMutationSnapshot, record *clientMutationRecord) error {
		heldAtEffect = append(heldAtEffect, clientMutationQueueEntryReserved(snapshot, "a"))
		snapshot.InputQueue = snapshot.InputQueue[1:]
		record.OperationState = clientMutationOperationApplied
		return nil
	}
	refused := errors.New("the disk refused")
	store.faults.BeforeEffectSnapshotRename = func() error { return refused }
	if _, err := store.executeAtomic(request, hold, take); !errors.Is(err, refused) {
		t.Fatalf("error = %v, want the refusal", err)
	}
	after := store.snapshot()
	if len(after.InputQueue) != 2 {
		t.Fatalf("%d messages wait, want both", len(after.InputQueue))
	}
	if clientMutationQueueEntryReserved(&after, "a") {
		t.Error("the message is held by a command that nobody carries out")
	}

	store.faults.BeforeEffectSnapshotRename = nil
	if _, err := store.executeAtomic(request, hold, take); err != nil {
		t.Fatal(err)
	}
	if after = store.snapshot(); len(after.InputQueue) != 1 || after.InputQueue[0].ID != "b" {
		t.Errorf("after the repeat %v waits, want only b", after.InputQueue)
	}
	for i, held := range heldAtEffect {
		if !held {
			t.Errorf("attempt %d did not hold the message while it took it", i+1)
		}
	}
}
