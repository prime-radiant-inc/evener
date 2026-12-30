package admission

import (
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
)

func peerStore(t *testing.T) *mutationstore.Store {
	t.Helper()
	store, err := mutationstore.New(afero.NewOsFs(), t.TempDir(), "02wMz5TxvEMoJEDTDGOTil", mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func requirePeerRefusal(t *testing.T, store *mutationstore.Store, message PeerMessage, want appwire.ErrorInfo) {
	t.Helper()
	before := len(store.Snapshot().Journal)
	_, err := AcceptPeerMessage(store, message, PeerReceiverState{})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("accept error = %v, want conflict", err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.EvenerErrorInfo != want || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.ClientMutationID != message.ID {
		t.Fatalf("refusal data = %+v", wire.Data)
	}
	journal := store.Snapshot().Journal
	if _, reserved := journal[message.ID]; reserved || len(journal) != before {
		t.Fatal("a refused message left a journal record, which blocks retirement")
	}
}

func TestPeerMessageDuringStopIsAConflict(t *testing.T) {
	t.Parallel()
	store := peerStore(t)
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	message := PeerMessage{ID: "m1", PeerMessagePayload: mutationstore.PeerMessagePayload{FromRef: "local:sender", Text: "hello"}}
	requirePeerRefusal(t, store, message, appwire.ErrorConflict)
}

func TestPeerMessageBacklogIsBounded(t *testing.T) {
	t.Parallel()
	store := peerStore(t)
	message := PeerMessage{PeerMessagePayload: mutationstore.PeerMessagePayload{FromRef: "local:sender", Text: "hello"}}
	for i := range maxUnreadPeerMessages {
		message.ID = fmt.Sprintf("m%d", i)
		if delivery, err := AcceptPeerMessage(store, message, PeerReceiverState{Working: true}); err != nil || delivery != appwire.SessionMessageNextStep {
			t.Fatalf("accept %s while working = %q, %v", message.ID, delivery, err)
		}
	}
	if replay, err := AcceptPeerMessage(store, message, PeerReceiverState{}); err != nil || replay != appwire.SessionMessageNextStep {
		t.Fatalf("retry at capacity = %q, %v", replay, err)
	}
	message.ID = "one-too-many"
	requirePeerRefusal(t, store, message, appwire.ErrorTargetBusy)
}

func TestPeerMessageRejectsMissingIDAndIgnoresInvalidLineage(t *testing.T) {
	t.Parallel()
	store := peerStore(t)
	_, err := AcceptPeerMessage(store, PeerMessage{}, PeerReceiverState{})
	if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeInvalidParams || len(store.Snapshot().Journal) != 0 {
		t.Fatalf("missing ID: %v, journal = %+v", err, store.Snapshot().Journal)
	}
	message := PeerMessage{ID: "m1", PeerMessagePayload: mutationstore.PeerMessagePayload{
		FromRef: "local:sender", Text: "hello", Provenance: provenance.WithSessionMessage(nil, "local:sender", "m1"),
	}}
	if _, err := AcceptPeerMessage(store, message, PeerReceiverState{}); err != nil {
		t.Fatal(err)
	}
	record := store.Snapshot().Journal[message.ID]
	record.Method = mutationstore.MethodSteer
	if PeerMessageProvenance(record) != nil {
		t.Fatal("non-peer record supplied message lineage")
	}
	record.Method = mutationstore.MethodSessionMessage
	record.Payload = []byte("{")
	if PeerMessageProvenance(record) != nil {
		t.Fatal("invalid payload supplied message lineage")
	}
}
