package doctor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
)

// The archived merge red writes the snapshot a headless ACP human-note
// mutation leaves behind. evener doctor is a diagnosis of record for the same
// store, so its mirror must decode that exact shape: a reflected journal
// record and no pending steering. This pins the doctor's view of the fixture
// the hub merge test feeds it.
func TestMutationsReadsReflectedHumanNoteSnapshot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)

	payload := fmt.Sprintf(`{"Note":%q}`, "merged note")
	sum := sha256.Sum256([]byte(payload))
	store := fmt.Sprintf(`{
  "version": 1,
  "session_id": %q,
  "human_note": "merged note",
  "accepted_turns": 0,
  "journal": {
    "cm_note_merged": {
      "client_mutation_id": "cm_note_merged",
      "method": "notes/human/set",
      "payload": %s,
      "payload_hash": %q,
      "operation_state": "applied",
      "execution_state": "accepted",
      "projection_state": "reflected",
      "attempt_generation": 1
    }
  },
  "input_queue": [],
  "queue_revision": 0,
  "next_turn_sequence": 0,
  "next_queue_entry_sequence": 0,
  "budget_reservations": {},
  "pending_executions": {}
}`, sidA, payload, hex.EncodeToString(sum[:]))
	writeFile(t, filepath.Join(bucket, "mutations", sidA+".json"), store)

	report, err := Mutations(base, sidA)
	if err != nil {
		t.Fatalf("evener doctor cannot decode the archived merge fixture: %v", err)
	}
	if !report.Present {
		t.Fatal("Present = false for a snapshot on disk")
	}
	if len(report.Journal) != 1 {
		t.Fatalf("journal = %d records, want 1: %+v", len(report.Journal), report.Journal)
	}
	record := report.Journal[0]
	if record.ClientMutationID != "cm_note_merged" || record.Method != "notes/human/set" {
		t.Fatalf("journal record = %+v, want the reflected human-note mutation", record)
	}
	if record.OperationState != "applied" || record.ExecutionState != "accepted" {
		t.Fatalf("journal record states = %q/%q, want applied/accepted", record.OperationState, record.ExecutionState)
	}
	if record.ProjectionState != "reflected" {
		t.Fatalf("journal projection = %q, want the reflected surface receipt", record.ProjectionState)
	}
	// No PendingSteering means no pending execution row either: the receipt is
	// terminal in the same commit that reflected it.
	if len(report.PendingExecutions) != 0 {
		t.Fatalf("pending executions = %+v, want none", report.PendingExecutions)
	}
}
