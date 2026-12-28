package mutationstore

import (
	"bytes"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/appwire"
)

func FuzzMutationSnapshotDecode(f *testing.F) {
	const id = "session-1"
	live := validPersistSnapshot(id)
	live.PendingExecutions["mutation-1"] = appwire.PendingMutation{ClientMutationID: "mutation-1", Method: MethodStart}
	for _, seed := range []Snapshot{NewEmptySnapshot(id), live} {
		data, err := json.Marshal(seed)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Add([]byte(`{} {}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		snapshot, err := Decode(data, id)
		if err != nil {
			return
		}
		if _, err := Decode(data, "session-2"); err == nil {
			t.Fatal("journal accepted for a different session")
		}
		// Decode retires legacy settlement timestamps, so compare the first
		// canonical write with the next write after a restart.
		first, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := Decode(first, id)
		if err != nil {
			t.Fatalf("cannot restore encoded snapshot: %v", err)
		}
		if _, err := Decode(append(first, '{', '}'), id); err == nil {
			t.Fatal("journal accepted a second JSON value")
		}
		second, err := json.Marshal(restored)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, second) {
			t.Fatal("journal changed after a second decode and write")
		}
	})
}
