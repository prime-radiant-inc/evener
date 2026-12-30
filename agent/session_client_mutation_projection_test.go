package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestClientMutationStatusEmptyIsNonNil pins the wire shape a reconnecting
// client settles against: a target that knows none of the named mutations
// answers with an empty receipts array, which serializes as [] and never null.
func TestClientMutationStatusEmptyIsNonNil(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{"unknown ids", []string{"cm-never-journaled"}},
		{"no ids", nil},
	} {
		live := s.ClientMutationStatus(tc.ids)
		if live == nil {
			t.Fatalf("%s: ClientMutationStatus returned nil receipts", tc.name)
		}
		if len(live) != 0 {
			t.Fatalf("%s: ClientMutationStatus = %+v, want no receipts", tc.name, live)
		}
		encoded, err := json.Marshal(appwire.MutationStatusResponse{Receipts: live})
		if err != nil {
			t.Fatalf("%s: marshal status response: %v", tc.name, err)
		}
		if got, want := string(encoded), `{"receipts":[]}`; got != want {
			t.Fatalf("%s: status response = %s, want %s", tc.name, got, want)
		}
	}

	// An absent journal store answers the same way as one that never saw the id.
	durable, err := ReadPersistedClientMutationStatus(t.TempDir(), s.ID(), []string{"cm-never-journaled"})
	if err != nil {
		t.Fatalf("ReadPersistedClientMutationStatus: %v", err)
	}
	if durable == nil {
		t.Fatal("ReadPersistedClientMutationStatus returned nil receipts for an absent journal")
	}
	if len(durable) != 0 {
		t.Fatalf("ReadPersistedClientMutationStatus = %+v, want no receipts", durable)
	}
	encoded, err := json.Marshal(appwire.MutationStatusResponse{Receipts: durable})
	if err != nil {
		t.Fatalf("marshal persisted status response: %v", err)
	}
	if got, want := string(encoded), `{"receipts":[]}`; got != want {
		t.Fatalf("persisted status response = %s, want %s", got, want)
	}
}

// TestClientMutationProjectionCarriesFileCounts pins the read projection a
// reconnecting client uses: FileCounts is nil while every entry has none, and
// FIFO-aligned with Preview once one entry carries a file.
func TestClientMutationProjectionCarriesFileCounts(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-projection-text",
		Input:            []appwire.InputItem{{Type: "text", Text: "no files here"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue(text): %v", err)
	}
	queue, _ := s.ClientMutationProjection()
	if queue.FileCounts != nil {
		t.Fatalf("FileCounts = %v for an all-text queue, want nil", queue.FileCounts)
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-projection-file",
		Input:            fileInputMutation("with a file", "projection.csv", []byte("projected"), "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue(file): %v", err)
	}
	queue, _ = s.ClientMutationProjection()
	if !reflect.DeepEqual(queue.FileCounts, []int{0, 1}) {
		t.Fatalf("FileCounts = %v, want [0 1] aligned with Preview %v", queue.FileCounts, queue.Preview)
	}
}

// TestClientMutationQueuedFileProjectionCarriesStagedSize pins the pending
// projection a second client reads: the queued file item states the size the
// daemon staged, because the client's own wire input drops size as local
// outbox identity.
func TestClientMutationQueuedFileProjectionCarriesStagedSize(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("a,b\n1,2\n")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-size",
		Input:            fileInputMutation("size me", "sized.csv", data, "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	item := projectedPendingFiles(t, s, "cm-file-size", "sized.csv")["sized.csv"]
	if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
		t.Fatalf("pending file item size = %q, want %q (%+v)", got, want, item)
	}
}

// TestClientMutationFileProjectionCarriesAttachmentReferenceAndHash pins the
// queued and promoted projections a second client reads: each projected
// {type:"file"} item carries the staged upload's path and content hash beside
// its marker and size, so that client can fetch the bytes on demand.
func TestClientMutationFileProjectionCarriesAttachmentReferenceAndHash(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("a,b\n1,2\n")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-identity",
		Input:            fileInputMutation("review (attached file 2: review.csv)", "review.csv", data, "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	wantPath := s.clientMutations.Snapshot().Journal["cm-file-identity"].Files[0].Path
	if wantPath == "" {
		t.Fatal("staged file has no materialized path")
	}
	assertProjected := func(t *testing.T, item appwire.InputItem) {
		t.Helper()
		if item.Path != wantPath {
			t.Errorf("projected file path = %q, want %q (%+v)", item.Path, wantPath, item)
		}
		if got, want := item.Metadata["sha"], sha256Hex(data); got != want {
			t.Errorf("projected file sha = %q, want %q (%+v)", got, want, item)
		}
		if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
			t.Errorf("projected file size = %q, want %q (%+v)", got, want, item)
		}
		if len(item.Data) != 0 {
			t.Errorf("projected file carries inline bytes: %+v", item)
		}
	}

	queued := projectedPendingFiles(t, s, "cm-file-identity", "review.csv")["review.csv"]
	assertProjected(t, queued)

	entryID := s.clientMutations.Snapshot().InputQueue[0].ID
	if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "cm-file-identity-promoted",
		Index:            0,
		ExpectedEntryID:  entryID,
	}); err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
	}
	promoted := projectedPendingFiles(t, s, "cm-file-identity-promoted", "review.csv")["review.csv"]
	assertProjected(t, promoted)
}

// TestClientMutationClaimedFileProjectionCarriesStagedSize covers the
// in-flight arm: a claimed queued turn keeps the client's own sizeless input
// echo, so its size comes from the durable descriptor rather than the queue
// entry's input.
func TestClientMutationClaimedFileProjectionCarriesStagedSize(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("claimed bytes")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-claimed",
		Input:            fileInputMutation("claim me", "claimed.csv", data, "5"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if claimed := s.popQueueHead(); claimed.ClientMutationID != "cm-file-claimed" {
		t.Fatalf("popQueueHead claimed = %#v", claimed)
	}
	item := projectedPendingFiles(t, s, "cm-file-claimed", "claimed.csv")["claimed.csv"]
	if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
		t.Fatalf("claimed pending file item size = %q, want %q (%+v)", got, want, item)
	}
}

// TestClientMutationProjectionPairsFileSizesWithTheirItems pins that a
// projection with several files attributes each size to its own attachment.
func TestClientMutationProjectionPairsFileSizesWithTheirItems(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	first := []byte("first,1\nsecond,2\n")
	second := []byte("x,y\n")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-pairing",
		Input: []appwire.InputItem{
			{Type: "text", Text: "compare (attached file 1: first.csv) and (attached file 2: second.csv)"},
			{Type: "file", Name: "first.csv", MediaType: "text/csv", Data: first, Metadata: map[string]string{"marker": "1"}},
			{Type: "file", Name: "second.csv", MediaType: "text/csv", Data: second, Metadata: map[string]string{"marker": "2"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	files := projectedPendingFiles(t, s, "cm-file-pairing", "first.csv", "second.csv")
	for name, data := range map[string][]byte{"first.csv": first, "second.csv": second} {
		item := files[name]
		if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
			t.Errorf("%s pending file size = %q, want %q (%+v)", name, got, want, item)
		}
	}
}

// TestClientMutationReceiptsSkipsInFlightAndRejected pins which journal states
// settle a reconnecting client. An in-flight mutation may still be settled by
// its retry, and a rejected one was never accepted; a client that never saw its
// acceptance receipt must retry rather than believe it landed. Applied and
// terminal records are settled and reported.
func TestClientMutationReceiptsSkipsInFlightAndRejected(t *testing.T) {
	t.Parallel()
	snapshot := mutationstore.Snapshot{Journal: map[string]mutationstore.Record{
		"cm-in-flight": {
			ClientMutationID: "cm-in-flight",
			OperationState:   mutationstore.OperationInFlight,
		},
		"cm-rejected": {
			ClientMutationID: "cm-rejected",
			OperationState:   mutationstore.OperationRejected,
			Rejection:        &mutationstore.Rejection{Code: 400},
		},
		"cm-applied": {
			ClientMutationID: "cm-applied",
			OperationState:   mutationstore.OperationApplied,
			StableTurnID:     "turn-applied",
			ProjectionState:  appwire.MutationProjectionPending,
		},
		"cm-terminal": {
			ClientMutationID: "cm-terminal",
			OperationState:   mutationstore.OperationTerminal,
			StableTurnID:     "turn-terminal",
			ProjectionState:  appwire.MutationProjectionRemoved,
		},
	}}
	receipts := clientMutationReceipts("sess", snapshot, []string{
		"cm-in-flight", "cm-rejected", "cm-applied", "cm-terminal",
	})
	if len(receipts) != 2 {
		t.Fatalf("clientMutationReceipts = %+v, want only the applied and terminal records", receipts)
	}
	if receipts[0].ClientMutationID != "cm-applied" || receipts[0].TurnID != "turn-applied" {
		t.Fatalf("first receipt = %+v, want the applied record", receipts[0])
	}
	if receipts[1].ClientMutationID != "cm-terminal" || receipts[1].TurnID != "turn-terminal" {
		t.Fatalf("second receipt = %+v, want the terminal record", receipts[1])
	}
}

func TestQueueResponseFromRecord(t *testing.T) {
	t.Parallel()
	t.Run("with result", func(t *testing.T) {
		resultJSON := `{"receipt":{"client_mutation_id":"cm_1"}}`
		record := mutationstore.Record{
			ClientMutationID:    "cm_1",
			StableQueueEntryIDs: []string{"queue_1"},
			Result:              json.RawMessage(resultJSON),
			ProjectionState:     appwire.MutationProjectionPending,
		}
		resp, err := queueResponseFromRecord("thread_1", record, appwire.MutationDispositionReplayed)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Receipt.ClientMutationID != "cm_1" {
			t.Fatalf("cmID = %q", resp.Receipt.ClientMutationID)
		}
		if resp.Receipt.Disposition != appwire.MutationDispositionReplayed {
			t.Fatalf("disposition = %v", resp.Receipt.Disposition)
		}
		if resp.Receipt.ThreadID != "thread_1" {
			t.Fatalf("threadID = %q", resp.Receipt.ThreadID)
		}
		if len(resp.Receipt.QueueEntryIDs) != 1 || resp.Receipt.QueueEntryIDs[0] != "queue_1" {
			t.Fatalf("queueEntryIDs = %v", resp.Receipt.QueueEntryIDs)
		}
		if resp.Receipt.ProjectionState != appwire.MutationProjectionPending {
			t.Fatalf("projectionState = %v", resp.Receipt.ProjectionState)
		}
	})
	t.Run("empty result", func(t *testing.T) {
		record := mutationstore.Record{ClientMutationID: "cm_2"}
		resp, err := queueResponseFromRecord("t", record, appwire.MutationDispositionApplied)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.Receipt.ClientMutationID != "cm_2" {
			t.Fatalf("cmID = %q", resp.Receipt.ClientMutationID)
		}
	})
	t.Run("invalid result json", func(t *testing.T) {
		record := mutationstore.Record{Result: json.RawMessage(`invalid`)}
		_, err := queueResponseFromRecord("t", record, appwire.MutationDispositionApplied)
		if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

func TestClientMutationProjectionNilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != 0 {
		t.Fatalf("expected depth 0, got %d", queue.Depth)
	}
	if pending != nil {
		t.Fatalf("expected nil pending")
	}
}

func TestClientMutationProjectionNilStore(t *testing.T) {
	t.Parallel()
	s := &Session{}
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != 0 {
		t.Fatalf("expected depth 0, got %d", queue.Depth)
	}
	if pending != nil {
		t.Fatalf("expected nil pending")
	}
}

// clientMutationProjectionCase drives one mutation method to acceptance and
// reports the receipt it produced.
type clientMutationProjectionCase struct {
	method string
	want   appwire.MutationProjectionState
	accept func(t *testing.T, sess *Session) appwire.MutationReceipt
	// projected is false for the two terminal methods. Interrupt and cancel
	// describe an effect that is already complete, so neither leaves a pending
	// entry for ClientMutationProjection to report.
	projected bool
}

func clientMutationProjectionCases() []clientMutationProjectionCase {
	const activeTurn = "turn_1"
	text := []appwire.InputItem{{Type: "text", Text: "projection state under test"}}

	// queueOne parks one entry so promote and cancel have something to act on,
	// under an ID distinct from the mutation whose receipt is asserted.
	queueOne := func(t *testing.T, sess *Session, id string) {
		t.Helper()
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: id,
			Input:            text,
		}); err != nil {
			t.Fatalf("seed queue entry: %v", err)
		}
	}

	return []clientMutationProjectionCase{
		{
			method: "start", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				resp, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
					ClientMutationID: "subject", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "steer", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				resp, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
					ClientMutationID: "subject", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "queue", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				resp, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "subject", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationQueue: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "drain", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				resp, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "subject",
					ExpectedQueueRevision: 0,
					Input:                 text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "promote", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				queueOne(t, sess, "queued-for-promote")
				resp, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
					ClientMutationID: "subject", Index: 0,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "interrupt", want: appwire.MutationProjectionReflected, projected: false,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				// Started for its side effect: an interrupt needs a turn running.
				_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
					ClientMutationID: "start-before-interrupt", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				resp, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
					ClientMutationID: "subject",
				}, func() {})
				if err != nil {
					t.Fatalf("InterruptClientMutation: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "cancel", want: appwire.MutationProjectionRemoved, projected: false,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				queueOne(t, sess, "queued-for-cancel")
				resp, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					ClientMutationID: "subject", Index: 0,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
				}
				return resp.Receipt
			},
		},
	}
}

// TestClientMutation_InitialReceiptProjectionState pins the projection state a
// mutation reports at acceptance, before any transcript incorporation. Accepted
// input is durable but not yet visible in authoritative state, so it must read
// `pending`; a client that saw `reflected` here would drop its optimistic copy
// while nothing had replaced it. Only interrupt and cancel describe an effect
// the authoritative state already carries.
func TestClientMutation_InitialReceiptProjectionState(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationProjectionCases() {
		t.Run(tc.method, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()

			receipt := tc.accept(t, sess)
			if receipt.ProjectionState != tc.want {
				t.Fatalf("%s receipt projection state = %q, want %q", tc.method, receipt.ProjectionState, tc.want)
			}
			mutation, found := projectedClientMutation(sess, "subject")
			if !tc.projected {
				// Assert the absence rather than skipping: a terminal method
				// that started leaving a pending entry would otherwise go
				// unnoticed here.
				if found {
					t.Fatalf("%s is terminal at acceptance but left a pending projection entry: %+v", tc.method, mutation)
				}
				return
			}
			if !found {
				t.Fatalf("%s left no pending projection entry for the accepted mutation", tc.method)
			}
			if mutation.ProjectionState != tc.want {
				t.Fatalf("%s projected state = %q, want %q", tc.method, mutation.ProjectionState, tc.want)
			}
		})
	}
}

// TestClientMutation_PendingReceiptReplaysAfterRestart proves the pending state
// is durable rather than a property of the live acceptance path: a client that
// retries the same mutation ID after a daemon restart, still before
// incorporation, must be told the same thing it was told the first time.
func TestClientMutation_PendingReceiptReplaysAfterRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationProjectionCases() {
		if !tc.projected {
			continue
		}
		t.Run(tc.method, func(t *testing.T) {
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			id := sess.ID()

			first := tc.accept(t, sess)
			if first.ProjectionState != tc.want {
				t.Fatalf("%s first receipt projection state = %q, want %q", tc.method, first.ProjectionState, tc.want)
			}
			sess.Close()

			restored := restoreQueuePersistTestSession(t, dir, id)
			defer restored.Close()

			replayed := tc.accept(t, restored)
			if replayed.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("%s restart disposition = %q, want %q", tc.method, replayed.Disposition, appwire.MutationDispositionReplayed)
			}
			if replayed.ProjectionState != tc.want {
				t.Fatalf("%s replayed projection state = %q, want %q", tc.method, replayed.ProjectionState, tc.want)
			}
		})
	}
}

// TestPersistedClientMutationProjectionMatchesRestore kills a session at each
// point accepted input can be left unfinished and reads what its files still
// owe. The answer is the one the restored session gives, so a client that shows
// the waiting input before the resume sees nothing appear, vanish or double
// when the session comes back.
func TestPersistedClientMutationProjectionMatchesRestore(t *testing.T) {
	t.Parallel()
	const start, queue, steer = "cold-start", "cold-queue", "cold-steer"
	text := []appwire.InputItem{{Type: "text", Text: "unfinished"}}
	acceptStart := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: start, Input: text}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
	}
	acceptQueue := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: queue, Input: text}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
	}
	claim := func(t *testing.T, sess *Session) queuedInput {
		t.Helper()
		claimed, ok, err := sess.claimClientMutationStart()
		if err != nil || !ok {
			t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
		}
		return claimed
	}
	record := func(sess *Session, claimed queuedInput) error {
		return sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false)
	}
	// failStart lets an accepted start fail and the process die at boundary of
	// recording that failure.
	failStart := func(t *testing.T, sess *Session, boundary string) {
		t.Helper()
		acceptStart(t, sess)
		claimed := claim(t, sess)
		sess.clientMutationPreAppendFailure = func(schema.Turn) error { return errors.New("append failed") }
		sess.clientMutationFailureRecoveryFault = func(reached string) error {
			if reached == boundary {
				return errors.New("crash")
			}
			return nil
		}
		if err := record(sess, claimed); err == nil {
			t.Fatal("acceptUserInput succeeded, want the crash")
		}
	}
	// setState puts one execution back to a state an earlier write left, for a
	// crash between the transcript append and the store's own mark.
	setState := func(t *testing.T, sess *Session, id, state string) {
		t.Helper()
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			pending := snapshot.PendingExecutions[id]
			pending.ExecutionState = state
			pending.ProjectionState = appwire.MutationProjectionPending
			snapshot.PendingExecutions[id] = pending
			entry := snapshot.Journal[id]
			entry.ExecutionState = state
			entry.ProjectionState = appwire.MutationProjectionPending
			snapshot.Journal[id] = entry
			return nil
		}); err != nil {
			t.Fatalf("set %s to %s: %v", id, state, err)
		}
	}

	for _, tc := range []struct {
		name  string
		crash func(t *testing.T, sess *Session)
		want  []string
		// cutOff is the message of a turn the crash cut off: it is recorded, so
		// it does not wait, and its turn is still to be finished.
		cutOff []string
	}{
		{"nothing accepted", func(*testing.T, *Session) {}, nil, nil},
		{"accepted", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
		}, []string{queue, start}, nil},
		{"start claimed, not recorded", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			claim(t, sess)
		}, []string{start}, nil},
		{"queued message claimed, not recorded", func(t *testing.T, sess *Session) {
			acceptQueue(t, sess)
			if claimed, err := sess.popQueueHeadRefusingPoison(); err != nil || claimed.ClientMutationID != queue {
				t.Fatalf("claimed %q, err %v; want the queued message", claimed.ClientMutationID, err)
			}
		}, []string{queue}, nil},
		{"start recorded, not marked", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
			if err := record(sess, claim(t, sess)); err != nil {
				t.Fatalf("acceptUserInput: %v", err)
			}
			setState(t, sess, start, "claimed")
		}, []string{queue}, []string{start}},
		{"start recorded and marked", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			if err := record(sess, claim(t, sess)); err != nil {
				t.Fatalf("acceptUserInput: %v", err)
			}
		}, nil, []string{start}},
		{"start failed, failure not recorded", func(t *testing.T, sess *Session) {
			failStart(t, sess, "after_user")
		}, nil, []string{start}},
		{"start failed, nothing recorded", func(t *testing.T, sess *Session) {
			failStart(t, sess, "before_user")
		}, nil, []string{start}},
		{"steer not recorded", func(t *testing.T, sess *Session) {
			setTestClientMutationActiveTurn(t, sess, "turn_running")
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: steer, Input: text}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}
		}, []string{steer}, nil},
		{"Stop accepted, not finished", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
			turnID := claim(t, sess).StableTurnID
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				payload := json.RawMessage(`{"clientMutationId":"cold-stop"}`)
				hash := sha256.Sum256(payload)
				snapshot.Journal["cold-stop"] = mutationstore.Record{
					ClientMutationID:  "cold-stop",
					Method:            mutationstore.MethodInterrupt,
					OperationState:    mutationstore.OperationInFlight,
					ExecutionState:    "interruptRequested",
					ProjectionState:   appwire.MutationProjectionReflected,
					Payload:           payload,
					PayloadHash:       hex.EncodeToString(hash[:]),
					AttemptGeneration: 1,
				}
				snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "cold-stop", ExpectedTurnID: turnID}
				return nil
			}); err != nil {
				t.Fatalf("arm the interrupt fence: %v", err)
			}
		}, []string{queue}, nil},
		{"steer parked by a Stop", func(t *testing.T, sess *Session) {
			setTestClientMutationActiveTurn(t, sess, "turn_running")
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: steer, Input: text}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				snapshot.SteeringHeld = true
				return nil
			}); err != nil {
				t.Fatalf("hold the steering: %v", err)
			}
		}, []string{steer}, nil},
		{"start behind a message parked by a Stop", func(t *testing.T, sess *Session) {
			acceptQueue(t, sess)
			acceptStart(t, sess)
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				snapshot.QueueHeld = true
				return nil
			}); err != nil {
				t.Fatalf("hold the queue: %v", err)
			}
		}, []string{queue, start}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			defer sess.Close()
			if err := sess.ensureClientMutationStore(); err != nil {
				t.Fatalf("ensureClientMutationStore: %v", err)
			}
			tc.crash(t, sess)
			image := filepath.Join(t.TempDir(), "crashed")
			if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
				t.Fatalf("copy the crash image: %v", err)
			}

			coldQueue, coldPending, err := ReadPersistedClientMutationProjection(t.Context(), image, sess.ID())
			if err != nil {
				t.Fatalf("ReadPersistedClientMutationProjection: %v", err)
			}
			var got []string
			for _, pending := range coldPending {
				got = append(got, pending.ClientMutationID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("waiting input = %q, want %q", got, tc.want)
			}

			unfinished, runs, err := ReadPersistedUnfinishedInput(t.Context(), image, sess.ID())
			if err != nil {
				t.Fatalf("ReadPersistedUnfinishedInput: %v", err)
			}
			if want := slices.Sorted(slices.Values(slices.Concat(tc.want, tc.cutOff))); !slices.Equal(unfinished, want) {
				t.Errorf("unfinished input = %q, want %q", unfinished, want)
			}

			restored := restoreQueuePersistTestSession(t, image, sess.ID())
			defer restored.Close()
			if want := restored.hasRunnableClientMutationStart() || restored.hasPendingUserInputToRun(); runs != want {
				t.Errorf("unfinished input runs = %v before the resume, %v after it", runs, want)
			}
			restoredQueue, restoredPending := restored.ClientMutationProjection()
			if !reflect.DeepEqual(coldQueue, restoredQueue) {
				t.Errorf("queue before the resume = %+v\nafter it = %+v", coldQueue, restoredQueue)
			}
			if len(coldPending)+len(restoredPending) > 0 && !reflect.DeepEqual(coldPending, restoredPending) {
				t.Errorf("pending before the resume = %+v\nafter it = %+v", coldPending, restoredPending)
			}
		})
	}
}
