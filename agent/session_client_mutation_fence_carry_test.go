package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// Steer never creates a queue entry. Queue and steer share the journal
// record, so it carries the preconditions needed across a restart.
// See docs/internals/managers.md#question-fences.
func TestClientMutationSteerCarriesThroughTheJournalRecordNotTheQueueEntry(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)

	// A steer writes a journal record without adding a queue entry.
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "mutation-steer-carry",
		Input:            []appwire.InputItem{{Type: "text", Text: "steered note"}},
	}); err != nil {
		t.Fatalf("accept steer: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	steerRecord, ok := snapshot.Journal["mutation-steer-carry"]
	if !ok || steerRecord.Method != mutationstore.MethodSteer {
		t.Fatalf("steer journal record = %+v, want a durable steer record", steerRecord)
	}
	if len(steerRecord.Payload) == 0 {
		t.Fatal("steer journal record carries no payload")
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("steer created queue entries: %+v — the queue entry is not the steer's carrier", snapshot.InputQueue)
	}

	// Queue also appends an entry keyed by the same mutation ID.
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mutation-queue-carry",
		Input:            []appwire.InputItem{{Type: "text", Text: "queued input"}},
	}); err != nil {
		t.Fatalf("accept queue: %v", err)
	}
	snapshot = sess.clientMutations.Snapshot()
	queueRecord, ok := snapshot.Journal["mutation-queue-carry"]
	if !ok || queueRecord.Method != mutationstore.MethodQueue {
		t.Fatalf("queue journal record = %+v, want a durable queue record", queueRecord)
	}
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != "mutation-queue-carry" {
		t.Fatalf("queue entries = %+v, want the accepted queue entry", snapshot.InputQueue)
	}

	// Only the journal record carries preconditions.
	if _, ok := reflect.TypeFor[clientMutationRecord]().FieldByName("Preconditions"); !ok {
		t.Fatal("clientMutationRecord lost its Preconditions field — the pair's landing zone moved")
	}
	if _, ok := reflect.TypeFor[mutationstore.QueueEntry]().FieldByName("Preconditions"); ok {
		t.Fatal("mutationstore.QueueEntry gained a Preconditions field — re-evaluate the carry: the steer record must carry the pair too")
	}
	// And the wire shapes agree: the record serializes its preconditions, the
	// queue entry has no field for one.
	rev := uint64(3)
	record, err := json.Marshal(mutationstore.Record{Preconditions: mutationstore.Preconditions{ExpectedQueueRevision: &rev}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(record), "preconditions") {
		t.Fatalf("journal record does not serialize preconditions: %s", record)
	}
	entry, err := json.Marshal(mutationstore.QueueEntry{ID: "queue_1", ClientMutationID: "mutation-queue-carry"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(entry), "preconditions") {
		t.Fatalf("queue entry serializes preconditions: %s", entry)
	}

	// The journal record is also the crash-restart carrier: a fresh store over
	// the same state directory replays the steer from it.
	reopened, err := newClientMutationStore(sess.stateDir, sess.ID())
	if err != nil {
		t.Fatalf("reopen client mutation store: %v", err)
	}
	resnapshot := reopened.Snapshot()
	if _, ok := resnapshot.Journal["mutation-steer-carry"]; !ok {
		t.Fatal("reopened store lost the steer journal record — the steer has no other durable carry")
	}
}
