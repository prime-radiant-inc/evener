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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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

func TestAcceptedClientMutationProjection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		want   appwire.MutationProjectionState
	}{
		{mutationstore.MethodStart, appwire.MutationProjectionPending},
		{mutationstore.MethodSteer, appwire.MutationProjectionPending},
		{mutationstore.MethodQueue, appwire.MutationProjectionPending},
		{mutationstore.MethodDrain, appwire.MutationProjectionPending},
		{mutationstore.MethodPromote, appwire.MutationProjectionPending},
		{mutationstore.MethodInterrupt, appwire.MutationProjectionReflected},
		{mutationstore.MethodCancel, appwire.MutationProjectionRemoved},
		{"unknown_method", appwire.MutationProjectionPending},
		{"", appwire.MutationProjectionPending},
	}
	for _, tc := range tests {
		got := mutationstore.AcceptedProjection(tc.method)
		if got != tc.want {
			t.Errorf("mutationstore.AcceptedProjection(%q) = %v, want %v", tc.method, got, tc.want)
		}
	}
}

func TestMutationReceipt(t *testing.T) {
	t.Parallel()
	record := mutationstore.Record{
		ClientMutationID:    "cm_123",
		StableTurnID:        "turn_456",
		StableQueueEntryIDs: []string{"queue_1", "queue_2"},
	}
	receipt := mutationstore.Receipt("thread_abc", record, appwire.MutationDispositionApplied, appwire.MutationProjectionPending)
	if receipt.ClientMutationID != "cm_123" {
		t.Fatalf("cmID = %q", receipt.ClientMutationID)
	}
	if receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("disposition = %v", receipt.Disposition)
	}
	if receipt.ThreadID != "thread_abc" {
		t.Fatalf("threadID = %q", receipt.ThreadID)
	}
	if receipt.TurnID != "turn_456" {
		t.Fatalf("turnID = %q", receipt.TurnID)
	}
	if len(receipt.QueueEntryIDs) != 2 || receipt.QueueEntryIDs[0] != "queue_1" {
		t.Fatalf("queueEntryIDs = %v", receipt.QueueEntryIDs)
	}
	if receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("projectionState = %v", receipt.ProjectionState)
	}
}

func TestMutationReceiptEmpty(t *testing.T) {
	t.Parallel()
	receipt := mutationstore.Receipt("t", mutationstore.Record{}, appwire.MutationDispositionReplayed, appwire.MutationProjectionReflected)
	if receipt.ClientMutationID != "" || receipt.TurnID != "" {
		t.Fatalf("expected empty fields")
	}
	if len(receipt.QueueEntryIDs) != 0 {
		t.Fatalf("expected empty queue entry IDs")
	}
}

func TestApplyClientMutationRecord(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_1"}
	result := json.RawMessage(`{"key":"val"}`)
	mutationstore.ApplyRecord(record, result, appwire.MutationProjectionPending)
	if record.OperationState != mutationstore.OperationApplied {
		t.Fatalf("operationState = %v", record.OperationState)
	}
	if record.ExecutionState != "accepted" {
		t.Fatalf("executionState = %q", record.ExecutionState)
	}
	if record.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("projectionState = %v", record.ProjectionState)
	}
	if string(record.Result) != `{"key":"val"}` {
		t.Fatalf("result = %q", string(record.Result))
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

func TestReplayClientMutationResult(t *testing.T) {
	t.Parallel()
	t.Run("valid result", func(t *testing.T) {
		record := mutationstore.Record{Result: json.RawMessage(`{"key":"val"}`)}
		var dest map[string]any
		err := mutationstore.ReplayResult(record, &dest)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dest["key"] != "val" {
			t.Fatalf("dest = %v", dest)
		}
	})
	t.Run("empty result", func(t *testing.T) {
		record := mutationstore.Record{}
		var dest map[string]any
		err := mutationstore.ReplayResult(record, &dest)
		requireWireCode(t, err, appwire.CodeInternalError)
	})
	t.Run("invalid json", func(t *testing.T) {
		record := mutationstore.Record{Result: json.RawMessage(`invalid`)}
		var dest map[string]any
		err := mutationstore.ReplayResult(record, &dest)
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
			_, pending := sess.ClientMutationProjection()
			var found *appwire.PendingMutation
			for i := range pending {
				if pending[i].ClientMutationID == "subject" {
					found = &pending[i]
					break
				}
			}
			if !tc.projected {
				// Assert the absence rather than skipping: a terminal method
				// that started leaving a pending entry would otherwise go
				// unnoticed here.
				if found != nil {
					t.Fatalf("%s is terminal at acceptance but left a pending projection entry: %+v", tc.method, *found)
				}
				return
			}
			if found == nil {
				t.Fatalf("%s left no pending projection entry for the accepted mutation: %#v", tc.method, pending)
			}
			if found.ProjectionState != tc.want {
				t.Fatalf("%s projected state = %q, want %q", tc.method, found.ProjectionState, tc.want)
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

// Retries replay the result recorded at admission, before the queued input
// runs. A question fence must therefore reject a mismatch at admission.
// See docs/internals/managers.md#question-fences.
func TestClientMutationQueueReceiptIsTerminalAppliedEvidence(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-late-rejection",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	}

	// Acceptance: applied, immediately, while the input has not run.
	first, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("accept queue: %v", err)
	}
	if first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("first disposition = %q, want applied", first.Receipt.Disposition)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("queue depth after acceptance = %d, want 1 (the input has not run)", len(snapshot.InputQueue))
	}
	record := snapshot.Journal[params.ClientMutationID]
	if record.Rejection != nil {
		t.Fatalf("accepted record carries a rejection: %+v", record.Rejection)
	}
	if len(record.Result) == 0 {
		t.Fatal("accepted record carries no durable result — the replay path decodes this byte string")
	}

	// Every later retry replays the applied result: the caller holding success
	// can never learn a consumption-time outcome, because the record answers
	// with the acceptance-time receipt forever.
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay queue: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replayed disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	if replayed.Receipt.TurnID != first.Receipt.TurnID || len(replayed.Receipt.QueueEntryIDs) != len(first.Receipt.QueueEntryIDs) {
		t.Fatalf("replay did not decode the recorded applied result: first=%+v replayed=%+v", first.Receipt, replayed.Receipt)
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
