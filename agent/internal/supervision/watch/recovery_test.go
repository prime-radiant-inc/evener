package watch

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestBootstrapSnapshotRepairDelayedReceipt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	const sessionID = "receiver"
	old := jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{WatchID: "w"}, DeliveryID: "send", UpdateSeq: 1,
		StableReceiver: true, ReceiverSessionID: sessionID, Frame: "first",
	}
	current := old
	const body = "second"
	current.UpdateSeq, current.Frame = 2, body+"\n delivery_id: send"
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = store.AppendBatch([]jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, WatchSend: &old},
		{Kind: jobstore.EventWatchSendPending, WatchSend: &current},
	})
	if err := errors.Join(err, store.Close()); err != nil {
		t.Fatal(err)
	}
	assertDelivered := func(want ...uint64) {
		t.Helper()
		events, err := jobstore.ReadEvents(path)
		if err != nil {
			t.Fatal(err)
		}
		var got []uint64
		for _, event := range events {
			if event.Kind == jobstore.EventWatchSendDelivered {
				if event.WatchSend.DeliveryID != old.DeliveryID {
					t.Fatalf("unexpected identity: %+v", event.WatchSend)
				}
				got = append(got, event.WatchSend.UpdateSeq)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("delivered updates = %v, want %v", got, want)
		}
	}
	snapshot := BootstrapSnapshot{StateDir: dir, StorePaths: []string{path}}
	if err := snapshot.Repair(); err == nil {
		t.Fatal("missing receiver accepted")
	}
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: "other"})
	snapshot.ReceiverByID = map[string]ReceiverSnapshot{"": {SessionID: sessionID, TranscriptRef: "local:other"}}
	if err := snapshot.Repair(); err == nil {
		t.Fatal("mismatched transcript accepted")
	}
	assertDelivered()

	// The old frame must not be resent just because its source lacks an ack.
	transcripttest.SeedTranscript(t, dir, schema.SessionMeta{ID: sessionID})
	snapshot.ReceiverByID[""] = ReceiverSnapshot{SessionID: sessionID, TranscriptRef: "local:" + sessionID}
	if err := snapshot.Repair(); err != nil {
		t.Fatal(err)
	}
	assertDelivered(2)
	// The older receipt becomes visible after the newer cursor settled.
	transcriptPath := schema.SessionTranscriptPath(dir, sessionID)
	writer, _, err := transcript.OpenWriterForSession(transcriptPath, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	receipt := schema.NewTurn(schema.TurnSteering, llm.User(old.Frame))
	receipt.AttentionID = "watch:send:1"
	transcripttest.RecordTurns(t, writer, []schema.Turn{receipt})
	// Force the actual source append to fail while encoding the timestamp.
	snapshot.Now = func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }
	var marshalErr *json.MarshalerError
	if err := snapshot.Repair(); !errors.As(err, &marshalErr) {
		t.Fatalf("acknowledgement error = %v", err)
	}
	assertDelivered(2)
	snapshot.Now = nil
	for range 2 {
		if err := snapshot.Repair(); err != nil {
			t.Fatal(err)
		}
		assertDelivered(2, 1)
		fold, err := attentionfold.Read(transcriptPath, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(fold.PendingIDs(), []string{"watch:send:2", "watch:send:1"}) || fold.Content["watch:send:2"].Text() != body {
			t.Fatalf("repaired notices = %+v", fold.Content)
		}
	}
}

func TestRepairStableWatchDeliveriesForBootstrap_NoStoreFile(t *testing.T) {
	t.Parallel()
	snapshot := BootstrapSnapshot{StorePaths: []string{filepath.Join(t.TempDir(), "jobs.jsonl")}}
	if err := snapshot.Repair(); err != nil {
		t.Fatal(err)
	}
}

func TestRepairStableWatchDeliveriesForBootstrap_DirectoryStoreFile(t *testing.T) {
	t.Parallel()
	snapshot := BootstrapSnapshot{StorePaths: []string{t.TempDir()}}
	if err := snapshot.Repair(); err == nil {
		t.Fatal("expected error for directory store file")
	}
}

func TestRepairStableWatchDeliveriesForBootstrap_ValidStoreFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	snapshot := BootstrapSnapshot{StorePaths: []string{path}}
	if err := snapshot.Repair(); err != nil {
		t.Fatal(err)
	}
}

func TestExactUnacknowledgedStableWatchSendsEmpty(t *testing.T) {
	t.Parallel()
	result := exactUnacknowledgedStableWatchSends(nil)
	if len(result) != 0 {
		t.Fatalf("expected 0 results, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsNoStableReceiver(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: false,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for non-stable receiver, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsPendingOnly(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 1 {
		t.Fatalf("expected 1 result, got %d", len(result))
	}
	if result[0].DeliveryID != "del_1" {
		t.Fatalf("deliveryID = %q", result[0].DeliveryID)
	}
}

func TestExactUnacknowledgedStableWatchSendsDelivered(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendDelivered,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for delivered, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsDropped(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendDropped,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID: "del_1",
				UpdateSeq:  1,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for dropped, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsEvicted(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendEvicted,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID: "del_1",
				UpdateSeq:  1,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for evicted, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsMultiplePending(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_2",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 2 {
		t.Fatalf("expected 2 results, got %d", len(result))
	}
	// Results should be sorted by deliveryID
	if result[0].DeliveryID != "del_1" {
		t.Fatalf("expected del_1 first, got %q", result[0].DeliveryID)
	}
}

func TestExactUnacknowledgedStableWatchSendsSkipEmptyDeliveryID(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for empty delivery ID, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsNilWatchSend(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, WatchSend: nil},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for nil WatchSend, got %d", len(result))
	}
}
