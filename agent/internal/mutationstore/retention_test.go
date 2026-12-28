package mutationstore

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/spf13/afero"
)

// A mutation refused while it is being prepared settles in its first write, so
// that write compacts its payload and prepared command output too.
func TestClientMutationJournalRetainsOnMutationsRefusedWhilePreparing(t *testing.T) {
	t.Parallel()
	store, err := New(afero.NewMemMapFs(), "/state", "session-1", Faults{})
	if err != nil {
		t.Fatalf("new mutation store: %v", err)
	}
	reject := func(_ *Snapshot, record *Record) error {
		record.CommandPreparations = []CommandPreparation{{Name: "review", State: "completed", Body: "prepared"}}
		record.OperationState = OperationRejected
		record.Rejection = &Rejection{Code: 1, Message: "refused"}
		return nil
	}
	for name, run := range map[string]func(Request) error{
		"atomic": func(request Request) error {
			_, err := store.ExecuteAtomic(request, reject, nil)
			return err
		},
		"reserve": func(request Request) error {
			_, err := store.ReservePrepared(request, reject)
			return err
		},
	} {
		payload := []byte(`{"text":"hello"}`)
		sum := sha256.Sum256(payload)
		if err := run(Request{ClientMutationID: name, Method: MethodStart, Payload: payload, PayloadHash: hex.EncodeToString(sum[:])}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if owners := len(store.owners); owners != 0 {
			t.Fatalf("%s: owners = %d, want 0", name, owners)
		}
		record, ok := store.Committed().Journal[name]
		if !ok || len(record.Payload) != 0 || len(record.CommandPreparations) != 0 {
			t.Errorf("%s: refused record = %+v, want it settled without its payload or prepared commands", name, record)
		}
	}
}
