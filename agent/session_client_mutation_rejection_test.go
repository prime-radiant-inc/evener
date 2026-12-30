package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

// TestClientMutation_QueueRejectionIsRecordedDurably pins what a refused queue
// must do regardless of WHICH precondition refused it: record the rejection in
// the journal, leave the queue untouched, and replay the same rejection rather
// than applying on the second attempt.
func TestClientMutation_QueueRejectionIsRecordedDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-stale",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}

	_, firstErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, firstErr)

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

// TestClientMutation_RejectionCarriesJournaledRejectionCause pins the
// round-14 positive stamp: a journaled rejection is the ONLY refusal a client
// may treat as certain for the wire, so the choke point that creates it -
// mutationstore.Reject, inside the same snapshot save that journals the
// record - stamps Cause journaledRejection into the rejection's data. Both
// the in-band response and a journal replay of the record carry the stamp,
// because both rebuild from record.Rejection.
func TestClientMutation_RejectionCarriesJournaledRejectionCause(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-stamped",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}

	_, firstErr := sess.AcceptClientMutationQueue(params)
	wireErr := assertClientMutationConflict(t, firstErr)
	data, ok := appwire.ErrorDataOf(wireErr.Data)
	if !ok {
		t.Fatal("in-band rejection carries no readable error data")
	}
	if data.Cause != "journaledRejection" {
		t.Fatalf("in-band cause = %q, want journaledRejection", data.Cause)
	}

	snapshot := sess.clientMutations.Snapshot()
	record, ok := snapshot.Journal[params.ClientMutationID]
	if !ok {
		t.Fatal("rejection was not recorded durably")
	}
	if record.OperationState != mutationstore.OperationRejected {
		t.Fatalf("operation state = %q, want rejected", record.OperationState)
	}
	journalData, ok := appwire.ErrorDataOf(record.Rejection.Data)
	if !ok {
		t.Fatal("journaled rejection carries no readable error data")
	}
	if journalData.Cause != "journaledRejection" {
		t.Fatalf("journal cause = %q, want journaledRejection", journalData.Cause)
	}

	// The replay returns the STORED rejection - stamp included.
	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	replayWire := assertClientMutationConflict(t, replayErr)
	replayData, ok := appwire.ErrorDataOf(replayWire.Data)
	if !ok {
		t.Fatal("replayed rejection carries no readable error data")
	}
	if replayData.Cause != "journaledRejection" {
		t.Fatalf("replay cause = %q, want journaledRejection", replayData.Cause)
	}
}

// TestClientMutation_PreUpgradeRejectionReplayCarriesTheStamp pins the
// round-15 migration corner: a rejection PERSISTED by pre-upgrade code
// carries Rejection.Data without the cause, executeAtomic's replay switch
// returns the recorded record without calling mutationstore.Reject, and the
// render path must not trust the persisted bytes - it KNOWS it renders a
// journal-held rejection, so the stamp is set at render, covering pre-upgrade
// and restored records by construction. RED pre-fix: the replay rendered
// verbatim with no cause, and the flipped dispatcher would classify the wire
// delivery-uncertain - an unchanged resend inheriting the rejected id would
// replay the same recorded rejection forever, wedged even after the original
// conflict cleared.
func TestClientMutation_PreUpgradeRejectionReplayCarriesTheStamp(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-preupgrade",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}

	// Create the journaled rejection through the real pipeline, then strip
	// the persisted record's cause: the pre-upgrade on-disk shape.
	_, firstErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, firstErr)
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

// The stamp must not ride on absence: an error that already carries a cause
// (the producer set of refusal arms grows with main) is overwritten, or a
// stale cause would reclassify a journaled rejection on the client.
func TestClientMutation_RejectionCauseOverwritesInheritedCause(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "mutation-overwrite"}
	mutationstore.Reject(record, appwire.WireError{
		Code:    appwire.CodeConflict,
		Message: "refused",
		Data:    appwire.ErrorData{Cause: "someInheritedCause"},
	})
	data, ok := appwire.ErrorDataOf(record.Rejection.Data)
	if !ok {
		t.Fatal("rejection carries no readable error data")
	}
	if data.Cause != "journaledRejection" {
		t.Fatalf("cause = %q, want journaledRejection (the inherited cause must be overwritten)", data.Cause)
	}
}

func TestClientMutation_QueueRejectedImagePayloadIsCompactedAndReplayable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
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

func TestRejectClientMutationWithWireError(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_1"}
	wireErr := appwire.Conflict("some conflict")
	mutationstore.Reject(record, wireErr)
	if record.OperationState != mutationstore.OperationRejected {
		t.Fatalf("operationState = %v", record.OperationState)
	}
	if record.ExecutionState != "rejected" {
		t.Fatalf("executionState = %q", record.ExecutionState)
	}
	if record.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("projectionState = %v", record.ProjectionState)
	}
	if record.Rejection == nil {
		t.Fatalf("expected rejection to be set")
	}
	if record.Rejection.Message != wireErr.Message {
		t.Fatalf("rejection message = %q", record.Rejection.Message)
	}
	if record.Payload != nil {
		t.Fatalf("expected payload to be nil")
	}
}

func TestRejectClientMutationWithNonWireError(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_2"}
	// A plain error (not a WireError) should be wrapped as Conflict
	cause := errors.New("plain error")
	mutationstore.Reject(record, cause)
	if record.Rejection == nil {
		t.Fatalf("expected rejection")
	}
	if record.Rejection.Message != cause.Error() {
		t.Fatalf("rejection message = %q", record.Rejection.Message)
	}
}

// A refusal whose data wraps the standard data still records the mark, and
// keeps its category: the rejection stores the ErrorData the wrapper embeds.
// Round-14 disclosed rewrite: every journaled rejection positively carries
// the journaledRejection cause (the stamp the client's certainty split reads),
// so the want gains it - the old assertion pinned the pre-stamp premise that
// a rejection's data carries no cause.
func TestRejectClientMutationKeepsTheMarkOfWrappedData(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_wrapped"}
	mutationstore.Reject(record, appwire.InvalidHostField("hostname", "hostname is taken"))
	want := appwire.ErrorData{
		EvenerErrorInfo:  appwire.ErrorInvalidHostField,
		ClientMutationID: "cm_wrapped",
		MutationOutcome:  appwire.MutationOutcomeNotAccepted,
		RetryDisposition: appwire.RetryDispositionNone,
		Cause:            appwire.JournaledRejectionCause,
	}
	if record.Rejection == nil || record.Rejection.Data != want {
		t.Fatalf("rejection = %+v, want data %+v", record.Rejection, want)
	}
}

func TestRejectClientMutationDataHasClientMutationID(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_3"}
	mutationstore.Reject(record, appwire.InvalidParams("bad params"))
	if record.Rejection.Data.ClientMutationID != "cm_3" {
		t.Fatalf("expected ClientMutationID in rejection data, got %q", record.Rejection.Data.ClientMutationID)
	}
	if record.Rejection.Data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("expected MutationOutcomeNotAccepted, got %v", record.Rejection.Data.MutationOutcome)
	}
	if record.Rejection.Data.RetryDisposition != appwire.RetryDispositionNone {
		t.Fatalf("expected RetryDispositionNone, got %v", record.Rejection.Data.RetryDisposition)
	}
}

func TestClientMutationRejectionError(t *testing.T) {
	t.Parallel()
	t.Run("with rejection", func(t *testing.T) {
		record := mutationstore.Record{
			Rejection: &mutationstore.Rejection{
				Code:    409,
				Message: "conflict occurred",
				Data:    appwire.ErrorData{ClientMutationID: "cm_1"},
			},
		}
		err := mutationstore.RejectionError(record)
		wireErr := requireWireCode(t, err, record.Rejection.Code)
		if wireErr.Message != record.Rejection.Message {
			t.Fatalf("message = %q", wireErr.Message)
		}
	})
	t.Run("nil rejection", func(t *testing.T) {
		record := mutationstore.Record{}
		err := mutationstore.RejectionError(record)
		requireWireCode(t, err, appwire.CodeInternalError)
	})
}

func TestRejectClientMutationPreservesCode(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_1"}
	wireErr := appwire.Conflict("test")
	mutationstore.Reject(record, wireErr)
	if record.Rejection.Code != wireErr.Code {
		t.Fatalf("code = %d, want %d", record.Rejection.Code, wireErr.Code)
	}
}

func TestRejectClientMutationWithInvalidParams(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "cm_invalid"}
	mutationstore.Reject(record, appwire.InvalidParams("bad input"))
	if record.Rejection == nil {
		t.Fatalf("expected rejection")
	}
	// InvalidParams has a specific code
	if record.Rejection.Code != appwire.CodeInvalidParams {
		t.Fatalf("code = %d, want %d", record.Rejection.Code, appwire.CodeInvalidParams)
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
	if resultErr == nil {
		t.Fatal("generic error should return error")
	}
	// Verify the internal error is a WireError with CodeInternalError.
	we, ok := errors.AsType[appwire.WireError](resultErr)
	if !ok {
		t.Fatal("generic error should be a WireError")
	}
	if we.Code != appwire.CodeInternalError {
		t.Fatalf("code = %v, want %v", we.Code, appwire.CodeInternalError)
	}
	// The Data field should carry the client mutation ID.
	data, ok := we.Data.(appwire.ErrorData)
	if !ok {
		t.Fatal("data should be ErrorData")
	}
	if data.ClientMutationID != "id_1" {
		t.Fatalf("client mutation ID = %q, want id_1", data.ClientMutationID)
	}
}
