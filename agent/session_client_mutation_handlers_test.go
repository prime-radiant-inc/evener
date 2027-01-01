package agent

import (
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// clientMutationHandlerCase drives one retry-safe input handler through the
// shared accept contract: fence refusal, replay, and invalid input.
type clientMutationHandlerCase struct {
	name string
	// seed sets up the active turn or queued entry required by the handler.
	seed func(t *testing.T, sess *Session)
	// call invokes the handler with a stable id and returns its receipt.
	call func(sess *Session, id string) (appwire.MutationReceipt, error)
	// callInvalid invokes the handler with an input item the daemon boundary
	// refuses; nil for handlers that take no input.
	callInvalid func(sess *Session, id string) error
	// fenceExempt marks a handler that stays available under a pending
	// interrupt.
	fenceExempt bool
}

func (tc clientMutationHandlerCase) newSession(t *testing.T) *Session {
	t.Helper()
	sess := newTestSession(t)
	if tc.seed != nil {
		tc.seed(t, sess)
	}
	return sess
}

func seedQueuedEntry(t *testing.T, sess *Session) {
	t.Helper()
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "seed",
		Input:            []appwire.InputItem{{Type: "text", Text: "seed"}},
	}); err != nil {
		t.Fatalf("seed queue: %v", err)
	}
}

func clientMutationHandlerCases() []clientMutationHandlerCase {
	text := []appwire.InputItem{{Type: "text", Text: "hello"}}
	bad := []appwire.InputItem{{Text: "no type"}}
	return []clientMutationHandlerCase{
		{
			name: "queue",
			seed: func(t *testing.T, sess *Session) { setTestClientMutationActiveTurn(t, sess, "turn-1") },
			call: func(sess *Session, id string) (appwire.MutationReceipt, error) {
				r, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: text})
				return r.Receipt, err
			},
			callInvalid: func(sess *Session, id string) error {
				_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id, Input: bad})
				return err
			},
		},
		{
			name: "steer",
			call: func(sess *Session, id string) (appwire.MutationReceipt, error) {
				r, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: text})
				return r.Receipt, err
			},
			callInvalid: func(sess *Session, id string) error {
				_, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: bad})
				return err
			},
		},
		{
			name: "drain",
			seed: seedQueuedEntry,
			call: func(sess *Session, id string) (appwire.MutationReceipt, error) {
				r, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: id, ExpectedQueueRevision: 1})
				return r.Receipt, err
			},
			callInvalid: func(sess *Session, id string) error {
				_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: id, ExpectedQueueRevision: 1, Input: bad})
				return err
			},
		},
		{
			name: "promote",
			seed: seedQueuedEntry,
			call: func(sess *Session, id string) (appwire.MutationReceipt, error) {
				r, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: id, Index: 0})
				return r.Receipt, err
			},
		},
		{
			name: "cancel",
			seed: seedQueuedEntry,
			call: func(sess *Session, id string) (appwire.MutationReceipt, error) {
				r, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: id, Index: 0})
				return r.Receipt, err
			},
			fenceExempt: true,
		},
		{
			name: "start",
			call: func(sess *Session, id string) (appwire.MutationReceipt, error) {
				r, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: text})
				return r.Receipt, err
			},
			callInvalid: func(sess *Session, id string) error {
				_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: bad})
				return err
			},
		},
	}
}

func TestClientMutationHandlers_ReplayReturnsTheOriginalReceiptWithoutRepeatingTheEffect(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationHandlerCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := tc.newSession(t)

			first, err := tc.call(sess, "m-replay")
			if err != nil {
				t.Fatalf("first call: %v", err)
			}
			afterFirst := sess.clientMutations.Snapshot()
			replayed, err := tc.call(sess, "m-replay")
			if err != nil {
				t.Fatalf("replayed call: %v", err)
			}
			if first.Disposition != appwire.MutationDispositionApplied {
				t.Fatalf("first disposition = %q, want applied", first.Disposition)
			}
			if replayed.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("replay disposition = %q, want replayed", replayed.Disposition)
			}
			if replayed.TurnID != first.TurnID || !reflect.DeepEqual(replayed.QueueEntryIDs, first.QueueEntryIDs) {
				t.Fatalf("replay receipt %+v does not carry the original identity %+v", replayed, first)
			}
			afterReplay := sess.clientMutations.Snapshot()
			if afterReplay.QueueRevision != afterFirst.QueueRevision || len(afterReplay.InputQueue) != len(afterFirst.InputQueue) {
				t.Fatalf("replay repeated the effect: revision %d -> %d", afterFirst.QueueRevision, afterReplay.QueueRevision)
			}
		})
	}
}

func TestClientMutationHandlers_PendingInterruptRefusesExceptCancel(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationHandlerCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := tc.newSession(t)
			armTestInterruptFence(t, sess, "stop")
			before := sess.clientMutations.Snapshot()

			receipt, err := tc.call(sess, "m-fenced")
			if tc.fenceExempt {
				if err != nil {
					t.Fatalf("call under a pending interrupt: %v", err)
				}
				if receipt.Disposition != appwire.MutationDispositionApplied {
					t.Fatalf("disposition = %q, want applied", receipt.Disposition)
				}
				return
			}
			assertClientMutationConflict(t, err)
			after := sess.clientMutations.Snapshot()
			if after.QueueRevision != before.QueueRevision || len(after.InputQueue) != len(before.InputQueue) {
				t.Fatalf("a refused call changed the queue: revision %d -> %d", before.QueueRevision, after.QueueRevision)
			}

			// The refusal is the journaled answer for this id: the same retry
			// replays it even after the fence clears.
			disarmTestInterruptFence(t, sess)
			_, err = tc.call(sess, "m-fenced")
			assertClientMutationConflict(t, err)
		})
	}
}

func TestClientMutationHandlers_InvalidInputIsRefusedBeforeAnythingIsJournaled(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationHandlerCases() {
		if tc.callInvalid == nil {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := tc.newSession(t)
			before := sess.clientMutations.Snapshot()

			err := tc.callInvalid(sess, "m-invalid")
			requireWireCode(t, err, appwire.CodeInvalidParams)
			if _, journaled := sess.clientMutations.Snapshot().Journal["m-invalid"]; journaled {
				t.Fatal("an input the daemon boundary refuses was journaled")
			}
			if after := sess.clientMutations.Snapshot(); after.QueueRevision != before.QueueRevision {
				t.Fatalf("queue revision %d -> %d", before.QueueRevision, after.QueueRevision)
			}
		})
	}
}

func TestClientMutationHandlers_EmptyInputIsAJournaledRejection(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	sess.cfg.MaxTurns = 1
	if err := sess.clientMutations.Mutate(func(snap *mutationstore.Snapshot) error {
		snap.AcceptedTurns = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func(id string) error{
		"queue": func(id string) error {
			_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: id})
			return err
		},
		"steer": func(id string) error {
			_, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id})
			return err
		},
		"start": func(id string) error {
			_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id})
			return err
		},
	} {
		id := "m-empty-" + name
		requireWireCode(t, call(id), appwire.CodeInvalidParams)
		record, journaled := sess.clientMutations.Snapshot().Journal[id]
		if !journaled || record.OperationState != mutationstore.OperationRejected {
			t.Fatalf("%s: record = %+v (journaled %v), want a journaled rejection", name, record, journaled)
		}
		requireWireCode(t, call(id), appwire.CodeInvalidParams)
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

func newInterruptFencedSession(t *testing.T) *Session {
	t.Helper()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	return sess
}

func rejectFencedQueue(t *testing.T, id string) (*Session, appwire.TurnQueueParams, appwire.WireError) {
	t.Helper()
	sess := newInterruptFencedSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: id,
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}
	_, err := sess.AcceptClientMutationQueue(params)
	return sess, params, assertClientMutationConflict(t, err)
}

func TestClientMutation_QueueRejectionIsRecordedDurably(t *testing.T) {
	t.Parallel()
	sess, params, _ := rejectFencedQueue(t, "mutation-stale")

	snapshot := sess.clientMutations.Snapshot()
	record, ok := snapshot.Journal[params.ClientMutationID]
	if !ok {
		t.Fatal("rejection was not recorded durably")
	}
	if record.OperationState != mutationstore.OperationRejected {
		t.Fatalf("operation state = %q, want rejected", record.OperationState)
	}
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 0 {
		t.Fatalf("stale rejection changed queue: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}

	// Clear the fence first: the retry must return the STORED rejection, and
	// with the precondition still live it would be refused again either way.
	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, replayErr)
	if got := sess.clientMutations.Snapshot(); len(got.InputQueue) != 0 || got.QueueRevision != 0 {
		t.Fatalf("replayed rejection changed queue: depth=%d revision=%d", len(got.InputQueue), got.QueueRevision)
	}
}

// The client can treat a refusal as certain only when it carries the journaled
// cause. Immediate delivery and replay must agree with the durable record.
func TestClientMutation_RejectionCarriesJournaledRejectionCause(t *testing.T) {
	t.Parallel()
	assertCause := func(source string, raw any) {
		t.Helper()
		data, ok := appwire.ErrorDataOf(raw)
		if !ok {
			t.Fatalf("%s rejection carries no readable error data", source)
		}
		if data.Cause != "journaledRejection" {
			t.Fatalf("%s cause = %q, want journaledRejection", source, data.Cause)
		}
	}
	sess, params, wireErr := rejectFencedQueue(t, "mutation-stamped")
	assertCause("in-band", wireErr.Data)

	snapshot := sess.clientMutations.Snapshot()
	record, ok := snapshot.Journal[params.ClientMutationID]
	if !ok {
		t.Fatal("rejection was not recorded durably")
	}
	if record.OperationState != mutationstore.OperationRejected {
		t.Fatalf("operation state = %q, want rejected", record.OperationState)
	}
	assertCause("journal", record.Rejection.Data)

	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	replayWire := assertClientMutationConflict(t, replayErr)
	assertCause("replay", replayWire.Data)
}

// Replay renders a stored rejection without calling mutationstore.Reject, so
// it must supply the cause even when an older record lacks it.
func TestClientMutation_PreUpgradeRejectionReplayCarriesTheStamp(t *testing.T) {
	t.Parallel()
	sess, params, _ := rejectFencedQueue(t, "mutation-preupgrade")

	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		record, ok := snapshot.Journal[params.ClientMutationID]
		if !ok {
			return errors.New("rejection was not recorded durably")
		}
		data, ok := appwire.ErrorDataOf(record.Rejection.Data)
		if !ok {
			return errors.New("persisted rejection carries unreadable data")
		}
		data.Cause = ""
		record.Rejection.Data = data
		snapshot.Journal[params.ClientMutationID] = record
		return nil
	}); err != nil {
		t.Fatalf("stripping the persisted cause: %v", err)
	}

	// The replay must render the stamp regardless of the persisted bytes.
	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	replayWire := assertClientMutationConflict(t, replayErr)
	replayData, ok := appwire.ErrorDataOf(replayWire.Data)
	if !ok {
		t.Fatal("replayed rejection carries no readable error data")
	}
	if replayData.Cause != appwire.JournaledRejectionCause {
		t.Fatalf("replay cause = %q, want journaledRejection (the render path must stamp pre-upgrade records)", replayData.Cause)
	}
}

func TestClientMutation_QueueRejectedImagePayloadIsCompactedAndReplayable(t *testing.T) {
	t.Parallel()
	sess := newInterruptFencedSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "rejected-image",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte("large-rejected-image-payload"),
		}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err == nil {
		t.Fatal("refused image queue unexpectedly succeeded")
	}
	record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
	if len(record.Payload) != 0 || record.PayloadHash == "" || record.Rejection == nil {
		t.Fatalf("rejected compacted record payload=%d hash=%q rejection=%#v", len(record.Payload), record.PayloadHash, record.Rejection)
	}
	disarmTestInterruptFence(t, sess)
	if _, err := sess.AcceptClientMutationQueue(params); err == nil {
		t.Fatal("identical rejected replay unexpectedly succeeded")
	}
	mismatch := params
	mismatch.Input[0].Data = []byte("different")
	if _, err := sess.AcceptClientMutationQueue(mismatch); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("rejected mismatch error = %v, want %v", err, mutationstore.ErrMismatch)
	}
}

// TestNormalizeClientMutationError covers all branches of
// NormalizeClientMutationError.
func TestNormalizeClientMutationError(t *testing.T) {
	t.Parallel()
	// nil error -> nil.
	if err := NormalizeClientMutationError("id_1", nil); err != nil {
		t.Fatalf("nil error: %v", err)
	}
	// WireError passes through.
	wireErr := appwire.InvalidParams("bad input")
	if err := NormalizeClientMutationError("id_1", wireErr); !errors.Is(err, wireErr) {
		t.Fatalf("WireError should pass through: got %v", err)
	}
	// Mismatch error -> InvalidRequest.
	if err := NormalizeClientMutationError("id_1", mutationstore.ErrMismatch); err == nil {
		t.Fatal("mismatch should return error")
	}
	// Generic error -> InternalError.
	genericErr := errors.New("disk full")
	resultErr := NormalizeClientMutationError("id_1", genericErr)
	we := requireWireCode(t, resultErr, appwire.CodeInternalError)
	// The Data field should carry the client mutation ID.
	data, ok := we.Data.(appwire.ErrorData)
	if !ok {
		t.Fatal("data should be ErrorData")
	}
	if data.ClientMutationID != "id_1" {
		t.Fatalf("client mutation ID = %q, want id_1", data.ClientMutationID)
	}
}
