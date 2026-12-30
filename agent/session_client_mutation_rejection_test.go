package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func newInterruptFencedSession(t *testing.T) *Session {
	t.Helper()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	return sess
}

// TestClientMutation_QueueRejectionIsRecordedDurably pins what a refused queue
// must do regardless of WHICH precondition refused it: record the rejection in
// the journal, leave the queue untouched, and replay the same rejection rather
// than applying on the second attempt.
func TestClientMutation_QueueRejectionIsRecordedDurably(t *testing.T) {
	t.Parallel()
	sess := newInterruptFencedSession(t)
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
	sess := newInterruptFencedSession(t)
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
	sess := newInterruptFencedSession(t)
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
