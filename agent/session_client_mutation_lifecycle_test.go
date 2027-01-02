package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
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

func TestClientMutation_InterruptWaitReleasesSerializerAndRunnerTerminalizesFence(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-for-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt this"}},
	}
	started := startIncorporatedInterruptTurn(t, sess, params)
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-barrier",
	}
	cancelSignaled := make(chan struct{})
	serializerReleased := make(chan bool, 1)
	releaseWait := make(chan struct{})
	responseCh := make(chan appwire.TurnInterruptResponse, 1)
	errCh := make(chan error, 1)
	go func() {
		response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			serializerReleased <- sess.clientMutations.SerializerFreeForTest()
			close(cancelSignaled)
			<-releaseWait
		})
		responseCh <- response
		errCh <- err
	}()
	<-cancelSignaled

	if !<-serializerReleased {
		t.Fatal("interrupt cancellation/wait callback ran while serializer was held")
	}
	retryResponseCh := make(chan appwire.TurnInterruptResponse, 1)
	retryErrCh := make(chan error, 1)
	unexpectedRetryCancel := make(chan struct{}, 1)
	retryJoined := make(chan struct{})
	sess.clientMutationInterruptJoined = func() { close(retryJoined) }
	go func() {
		response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			unexpectedRetryCancel <- struct{}{}
		})
		retryResponseCh <- response
		retryErrCh <- err
	}()
	<-retryJoined
	queuedDuringFence := appwire.TurnQueueParams{
		ClientMutationID: "queue-during-interrupt-fence",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not pass fence"}},
	}
	if _, err := sess.AcceptClientMutationQueue(queuedDuringFence); err == nil {
		t.Fatal("queue mutation passed an active interrupt fence")
	}
	if err := sess.completeClientMutationInterruptedTurn(params.ClientMutationID); err != nil {
		t.Fatalf("runner terminal transition: %v", err)
	}
	terminalWhileWaiting := sess.clientMutations.Snapshot()
	if terminalWhileWaiting.InterruptFence != nil ||
		terminalWhileWaiting.ActiveTurnID != "" ||
		terminalWhileWaiting.Journal[params.ClientMutationID].ExecutionState != "interrupted" ||
		terminalWhileWaiting.Journal[interrupt.ClientMutationID].OperationState != mutationstore.OperationTerminal {
		t.Fatalf("runner did not atomically terminalize interrupt while RPC waited: %#v", terminalWhileWaiting)
	}
	close(releaseWait)
	if err := <-errCh; err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	response := <-responseCh
	if response.Receipt.Disposition != appwire.MutationDispositionApplied ||
		response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("interrupt response = %#v", response)
	}
	if err := <-retryErrCh; err != nil {
		t.Fatalf("same-ID joined retry: %v", err)
	}
	retryResponse := <-retryResponseCh
	if retryResponse.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		retryResponse.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("same-ID joined retry = %#v", retryResponse)
	}
	select {
	case <-unexpectedRetryCancel:
		t.Fatal("same-ID joined retry signaled cancellation again")
	default:
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.InterruptFence != nil || snapshot.ActiveTurnID != "" {
		t.Fatalf("terminal interrupt state: fence=%#v active=%q", snapshot.InterruptFence, snapshot.ActiveTurnID)
	}
	if snapshot.Journal[params.ClientMutationID].ExecutionState != "interrupted" {
		t.Fatalf("target record = %#v", snapshot.Journal[params.ClientMutationID])
	}
	interruptRecord := snapshot.Journal[interrupt.ClientMutationID]
	if interruptRecord.OperationState != mutationstore.OperationTerminal ||
		interruptRecord.ExecutionState != "interrupted" {
		t.Fatalf("interrupt record = %#v", interruptRecord)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("incompatible queue mutation crossed interrupt fence: %#v", snapshot.InputQueue)
	}
	if sess.clientMutations.InterruptCallbackCompleted(interrupt.ClientMutationID) {
		t.Fatal("runner-terminalized interrupt retained its callback completion marker")
	}
	replayed, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		t.Fatal("replayed interrupt signaled cancellation again")
	})
	if err != nil {
		t.Fatalf("replay interrupt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("replayed interrupt = %#v", replayed)
	}
}

func TestClientMutation_InterruptCrashAfterFenceRecoversTerminalReceipt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-interrupt-crash",
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt across restart"}},
	}
	started := startIncorporatedInterruptTurn(t, sess, start)
	injected := errors.New("crash after interrupt fence")
	sess.clientMutations.Faults.AfterReservation = func() error { return injected }
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-crash-after-fence",
	}
	canceled := false
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		canceled = true
	}); !errors.Is(err, injected) {
		t.Fatalf("InterruptClientMutation error = %v, want %v", err, injected)
	}
	if canceled {
		t.Fatal("interrupt signaled cancellation after simulated handler crash")
	}
	fenced := sess.clientMutations.Snapshot()
	if fenced.InterruptFence == nil ||
		fenced.InterruptFence.ClientMutationID != interrupt.ClientMutationID ||
		fenced.Journal[interrupt.ClientMutationID].OperationState != mutationstore.OperationInFlight {
		t.Fatalf("durable crash fence = %#v", fenced)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	recovered := restored.clientMutations.Snapshot()
	if recovered.InterruptFence != nil || recovered.ActiveTurnID != "" {
		t.Fatalf("recovered interrupt fence=%#v active=%q", recovered.InterruptFence, recovered.ActiveTurnID)
	}
	if recovered.Journal[start.ClientMutationID].ExecutionState != "interrupted" {
		t.Fatalf("recovered target = %#v", recovered.Journal[start.ClientMutationID])
	}
	interruptRecord := recovered.Journal[interrupt.ClientMutationID]
	if interruptRecord.OperationState != mutationstore.OperationTerminal ||
		interruptRecord.ExecutionState != "interrupted" {
		t.Fatalf("recovered interrupt = %#v", interruptRecord)
	}
	replayed, err := restored.InterruptClientMutation(context.Background(), interrupt, func() {
		t.Fatal("recovered interrupt replay signaled cancellation")
	})
	if err != nil {
		t.Fatalf("replay recovered interrupt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("recovered interrupt replay = %#v", replayed)
	}
}

func TestClientMutation_InterruptReservationFaultSameProcessRetryTakesOverAndCancels(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-interrupt-takeover",
		Input:            []appwire.InputItem{{Type: "text", Text: "cancel on takeover"}},
	}
	started := startIncorporatedInterruptTurn(t, sess, start)
	injected := errors.New("reservation owner lost")
	faulted := false
	sess.clientMutations.Faults.AfterReservation = func() error {
		if !faulted {
			faulted = true
			return injected
		}
		return nil
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-same-process-takeover",
	}
	cancelCalls := 0
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	}); !errors.Is(err, injected) {
		t.Fatalf("first interrupt error = %v, want %v", err, injected)
	}
	if cancelCalls != 0 {
		t.Fatalf("failed reservation owner canceled %d times, want 0", cancelCalls)
	}

	response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
		if err := sess.completeClientMutationInterruptedTurn(start.ClientMutationID); err != nil {
			t.Errorf("runner terminal transition: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("same-process interrupt takeover: %v", err)
	}
	if cancelCalls != 1 {
		t.Fatalf("same-process takeover cancellation calls = %d, want 1", cancelCalls)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied ||
		response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("same-process takeover response = %#v", response)
	}
	record := sess.clientMutations.Snapshot().Journal[interrupt.ClientMutationID]
	if record.AttemptGeneration != 2 ||
		record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("same-process takeover record = %#v", record)
	}
}

func TestClientMutation_InterruptAcceptedStartFallbackTerminalizesTargetAtomically(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-accepted-before-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "never run this accepted start"}},
	}
	started, err := sess.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-accepted-start",
	}
	cancelCalls := 0
	response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	})
	if err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	if cancelCalls != 1 {
		t.Fatalf("accepted-start cancellation calls = %d, want 1", cancelCalls)
	}
	if response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("interrupt receipt turn = %q, want %q", response.Receipt.TurnID, started.Turn.ID)
	}

	snapshot := sess.clientMutations.Snapshot()
	target := snapshot.Journal[start.ClientMutationID]
	receipt := snapshot.Journal[interrupt.ClientMutationID]
	if target.OperationState != mutationstore.OperationTerminal ||
		target.ExecutionState != "interrupted" ||
		len(target.Payload) != 0 {
		t.Fatalf("accepted interrupt target = %#v, want compact interrupted terminal", target)
	}
	if receipt.OperationState != mutationstore.OperationTerminal ||
		receipt.ExecutionState != "interrupted" {
		t.Fatalf("accepted interrupt receipt = %#v", receipt)
	}
	if _, pending := snapshot.PendingExecutions[start.ClientMutationID]; pending {
		t.Fatal("successfully interrupted accepted start remained pending")
	}
	if _, reserved := snapshot.BudgetReservations[start.ClientMutationID]; reserved {
		t.Fatal("successfully interrupted accepted start retained its turn budget")
	}
	if snapshot.ActiveTurnID != "" || snapshot.InterruptFence != nil {
		t.Fatalf("accepted interrupt terminal state: active=%q fence=%#v",
			snapshot.ActiveTurnID, snapshot.InterruptFence)
	}
	if sess.clientMutations.InterruptCallbackCompleted(interrupt.ClientMutationID) {
		t.Fatal("accepted interrupt retained its callback completion marker")
	}
	if claimed, ok, err := sess.claimClientMutationStart(); err != nil || ok {
		t.Fatalf("interrupted accepted start remained claimable: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
}

func TestClientMutation_InterruptPostSignalEffectFailureDirectRetryDoesNotCancelTwice(t *testing.T) {
	t.Parallel()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-post-signal-direct",
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt after signal direct"}},
	}
	sess := newQueuePersistTestSession(t, t.TempDir())
	started := startIncorporatedInterruptTurn(t, sess, start)
	defer sess.Close()
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-post-signal-direct",
	}
	injected := errors.New("interrupt terminal effect write failed")
	faulted := false
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		if !faulted {
			faulted = true
			return injected
		}
		return nil
	}
	cancelCalls := 0
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	}); !errors.Is(err, injected) {
		t.Fatalf("first interrupt error = %v, want %v", err, injected)
	}
	if cancelCalls != 1 {
		t.Fatalf("first interrupt cancellation calls = %d, want 1", cancelCalls)
	}
	fenced := sess.clientMutations.Snapshot()
	if fenced.InterruptFence == nil ||
		fenced.Journal[interrupt.ClientMutationID].OperationState != mutationstore.OperationInFlight ||
		fenced.PendingExecutions[start.ClientMutationID].ExecutionState != "incorporated" {
		t.Fatalf("post-signal failed effect state = %#v", fenced)
	}
	if !sess.clientMutations.InterruptCallbackCompleted(interrupt.ClientMutationID) {
		t.Fatal("post-signal failed effect lost its callback completion marker")
	}

	response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
		cancelCalls++
	})
	if err != nil {
		t.Fatalf("direct post-signal takeover: %v", err)
	}
	if cancelCalls != 1 {
		t.Fatalf("direct post-signal takeover cancellation calls = %d, want 1", cancelCalls)
	}
	if response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("direct takeover receipt = %#v", response)
	}
	assertAtomicInterruptedMutation(t, sess, start.ClientMutationID, interrupt.ClientMutationID)
}

func TestClientMutation_InterruptPostSignalEffectFailureJoinedRetryDoesNotCancelTwice(t *testing.T) {
	t.Parallel()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-before-post-signal-joined",
		Input:            []appwire.InputItem{{Type: "text", Text: "interrupt after signal joined"}},
	}
	sess := newQueuePersistTestSession(t, t.TempDir())
	started := startIncorporatedInterruptTurn(t, sess, start)
	defer sess.Close()
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-post-signal-joined",
	}
	injected := errors.New("joined interrupt terminal effect write failed")
	faulted := false
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		if !faulted {
			faulted = true
			return injected
		}
		return nil
	}
	var cancelCalls atomic.Int32
	cancelReturned := make(chan struct{})
	releaseOwnerWait := make(chan struct{})
	ownerErr := make(chan error, 1)
	ownerReturned := make(chan struct{})
	retryJoined := make(chan struct{})
	// The owner's failed update releases its lease, so the joined retry can
	// take over and finalize the interrupt before the owner reads the journal
	// back. An owner that finds its interrupt durably terminal reports it
	// applied, so the owner's own write error is only observable when the
	// retry takes over after the owner has returned. Hold the retry until then.
	sess.clientMutationInterruptJoined = func() {
		close(retryJoined)
		<-ownerReturned
	}
	go func() {
		_, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			cancelCalls.Add(1)
			close(cancelReturned)
			<-releaseOwnerWait
		})
		ownerErr <- err
		close(ownerReturned)
	}()
	<-cancelReturned

	retryResponse := make(chan appwire.TurnInterruptResponse, 1)
	retryErr := make(chan error, 1)
	go func() {
		response, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {
			cancelCalls.Add(1)
		})
		retryResponse <- response
		retryErr <- err
	}()
	<-retryJoined
	close(releaseOwnerWait)
	if err := <-ownerErr; !errors.Is(err, injected) {
		t.Fatalf("owner interrupt error = %v, want %v", err, injected)
	}
	if err := <-retryErr; err != nil {
		t.Fatalf("joined post-signal takeover: %v", err)
	}
	response := <-retryResponse
	if response.Receipt.TurnID != started.Turn.ID {
		t.Fatalf("joined takeover receipt = %#v", response)
	}
	if got := cancelCalls.Load(); got != 1 {
		t.Fatalf("joined post-signal takeover cancellation calls = %d, want 1", got)
	}
	assertAtomicInterruptedMutation(t, sess, start.ClientMutationID, interrupt.ClientMutationID)
}

// startIncorporatedInterruptTurn accepts, claims and incorporates one durable
// start so a test can interrupt a running turn.
func startIncorporatedInterruptTurn(t *testing.T, sess *Session, start appwire.TurnStartParams) appwire.TurnStartResponse {
	t.Helper()
	started, err := sess.AcceptClientMutationStart(start)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("incorporate start: %v", err)
	}
	return started
}

func assertAtomicInterruptedMutation(t *testing.T, sess *Session, targetID, interruptID string) {
	t.Helper()
	snapshot := sess.clientMutations.Snapshot()
	target := snapshot.Journal[targetID]
	receipt := snapshot.Journal[interruptID]
	if target.OperationState != mutationstore.OperationTerminal ||
		target.ExecutionState != "interrupted" ||
		receipt.OperationState != mutationstore.OperationTerminal ||
		receipt.ExecutionState != "interrupted" ||
		snapshot.InterruptFence != nil ||
		snapshot.ActiveTurnID != "" {
		t.Fatalf("atomic interrupted snapshot: target=%#v receipt=%#v fence=%#v active=%q",
			target, receipt, snapshot.InterruptFence, snapshot.ActiveTurnID)
	}
	if _, pending := snapshot.PendingExecutions[targetID]; pending {
		t.Fatal("atomically interrupted target remained pending")
	}
	if sess.clientMutations.InterruptCallbackCompleted(interruptID) {
		t.Fatal("terminal interrupt retained its callback completion marker")
	}
}

// TestWithQueuedInputDrainOnInterrupt covers WithQueuedInputDrainOnInterrupt
// and WithQueuedInputDrainOnInterruptHandler.
func TestWithQueuedInputDrainOnInterrupt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootCtx := context.Background()
	// Basic drain context.
	drained := WithQueuedInputDrainOnInterrupt(ctx, rootCtx)
	cfg, ok := drained.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok {
		t.Fatal("drain config not found in context")
	}
	if cfg.rootCtx == nil {
		t.Fatal("rootCtx should not be nil")
	}
	// With nil rootCtx -> defaults to context.Background().
	drained = WithQueuedInputDrainOnInterrupt(ctx, nil)
	cfg, ok = drained.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if !ok {
		t.Fatal("drain config not found")
	}
	if cfg.rootCtx == nil {
		t.Fatal("nil rootCtx should default to Background")
	}
	// With a custom nextCtx handler.
	called := false
	nextCtx := func(ctx context.Context) (context.Context, context.CancelFunc) {
		called = true
		return ctx, func() {}
	}
	drained = WithQueuedInputDrainOnInterruptHandler(ctx, rootCtx, nextCtx)
	cfg, _ = drained.Value(queuedInputDrainContextKey{}).(queuedInputDrainConfig)
	if cfg.nextCtx == nil {
		t.Fatal("nextCtx handler should be stored")
	}
	// Call the handler to verify it's the one we passed.
	_, cancel := cfg.nextCtx(ctx)
	defer cancel()
	if !called {
		t.Fatal("nextCtx handler should have been called")
	}
}

// The default queued-input drain configuration is accepted for a cancelled turn
// and builds a usable next-turn context.
func TestQueuedInputDrainOnInterruptDefaultsToADrainContext(t *testing.T) {
	t.Parallel()
	ctx := WithQueuedInputDrainOnInterrupt(context.Background(), nil)
	cfg, ok := interruptDrainConfig(ctx, context.Canceled)
	if !ok {
		t.Fatal("default queued-input drain config was rejected")
	}
	if got := cfg.nextTurnContext(); got == nil {
		t.Fatal("default queued-input drain context was nil")
	}
}

// acceptTextSteer submits a text steer through the durable client mutation
// path and returns its params and acceptance response.
func acceptTextSteer(t *testing.T, sess *Session, id, text string) (appwire.TurnSteerParams, appwire.TurnSteerResponse) {
	t.Helper()
	params := appwire.TurnSteerParams{
		ClientMutationID: id,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}
	response, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	return params, response
}

// claimSteeringHead claims the next steering message and fails when none is
// queued.
func claimSteeringHead(t *testing.T, sess *Session) steeringMessage {
	t.Helper()
	msg, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	return msg
}

func TestClientMutation_SteerPublicPathUsesDurableAuthority(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	markProcessing(sess)

	sess.SteerFromUser("durable steer")

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method != "turn/steer" || len(pending.Input) != 1 || pending.Input[0].Text != "durable steer" {
			t.Fatalf("pending steering = %#v", pending)
		}
	}
}

// TestClientMutation_SteerStaysAcceptedUntilDurableAppend: popping a steer
// writes nothing durable; the store keeps it accepted (and the projection
// shows it pending) until its transcript append lands, and in between it is
// out of the in-memory queue.
func TestClientMutation_SteerStaysAcceptedUntilDurableAppend(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params, response := acceptTextSteer(t, sess, "steer-claim", "look here")
	if pending, ok := projectedClientMutation(sess, params.ClientMutationID); !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("accepted steering projection = %#v, ok=%v", pending, ok)
	}
	msg := claimSteeringHead(t, sess)
	popped := sess.clientMutations.Snapshot()
	if popped.PendingExecutions[params.ClientMutationID].ExecutionState != "accepted" {
		t.Fatalf("a popped steer is not accepted in the store: %#v", popped.PendingExecutions[params.ClientMutationID])
	}
	if pending, ok := projectedClientMutation(sess, params.ClientMutationID); !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("popped steering projection = %#v, ok=%v", pending, ok)
	}
	if sess.hasPendingUserSteering() {
		t.Fatal("a popped steer is still in the in-memory queue")
	}
	if msg.StableTurnID != response.Receipt.TurnID {
		t.Fatalf("steering stable turn = %q, receipt = %q", msg.StableTurnID, response.Receipt.TurnID)
	}

	sess.consumeSteeringMessage(msg)
	incorporated := sess.clientMutations.Snapshot()
	if _, ok := incorporated.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("incorporated steering remained pending")
	}
	record := incorporated.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "incorporated" {
		t.Fatalf("steering terminal record = (%q,%q)", record.OperationState, record.ExecutionState)
	}
	last := sess.history[len(sess.history)-1]
	if last.ClientMutationID != params.ClientMutationID || last.StableTurnID != response.Receipt.TurnID {
		t.Fatalf("steering transcript identity = (%q,%q)", last.ClientMutationID, last.StableTurnID)
	}
}

func TestClientMutation_SteerAppendFailureReturnsSameIdentityRunnable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params, response := acceptTextSteer(t, sess, "steer-append-failure", "retry steer")
	msg := claimSteeringHead(t, sess)
	sess.reflectDurableClientSteering()
	if got := sess.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("claimed steering was reprojected before append outcome: %#v", got)
	}
	sess.clientMutationTranscriptAppend = func(schema.Turn) error {
		return errors.New("injected transcript append failure")
	}
	sess.consumeSteeringMessage(msg)

	snapshot := sess.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "accepted" || pending.TurnID != response.Receipt.TurnID {
		t.Fatalf("runnable steering = %#v, ok=%v", pending, ok)
	}
	steering := sess.SteeringQueueSnapshot()
	if len(steering) != 1 || steering[0].Text != "retry steer" {
		t.Fatalf("runtime steering after append failure = %#v", steering)
	}
}

func TestClientMutation_SteeringClaimRestoreDoesNotConsumeTurnBudget(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params, _ := acceptTextSteer(t, sess, "steer-claimed-budget-restore", "restore steering")
	claimSteeringHead(t, sess)
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.AcceptedTurns = 3
		return nil
	}); err != nil {
		t.Fatalf("seed accepted turns: %v", err)
	}

	sess.restoreDurableClientMutationQueues()
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" {
		t.Fatalf("restored steering = %#v", pending)
	}
	if snapshot.AcceptedTurns != 3 {
		t.Fatalf("accepted turns after steering restore = %d, want 3", snapshot.AcceptedTurns)
	}
	if _, reserved := snapshot.BudgetReservations[params.ClientMutationID]; reserved {
		t.Fatal("restored steering acquired a user-turn budget reservation")
	}
}

func TestClientMutation_CommunicateEndTurnDefersClientSteering(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	clientImage := appwire.InputItem{
		Type:      "image",
		MediaType: "image/png",
		Data:      []byte("client-image"),
		Name:      "client.png",
	}
	params := appwire.TurnSteerParams{
		ClientMutationID: "communicate-steer",
		Input: []appwire.InputItem{
			{Type: "text", Text: "client update"},
			clientImage,
		},
	}
	_, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	daemonImage := ImageAttachment{MediaType: "image/png", Data: []byte("daemon-image"), Name: "daemon.png"}
	if ok, err := sess.trySteerWithImages("daemon reminder", []ImageAttachment{daemonImage}); err != nil || !ok {
		t.Fatal("queue daemon steering")
	}

	communicate := sess.reg.Get(sess.resultToolName())
	if communicate == nil {
		t.Fatal("production communicate tool is not registered")
	}
	raw, err := communicate.Exec(context.Background(), nil, map[string]any{
		"content": "done",
		"next":    "send_and_end_turn",
	})
	if err != nil {
		t.Fatalf("communicate(end_turn): %v", err)
	}
	var result struct {
		Inbox []string `json:"inbox"`
	}
	if err := json.Unmarshal([]byte(raw.(tool.StateResult).Output), &result); err != nil {
		t.Fatalf("decode communicate result: %v", err)
	}
	// The client entry is first, so preserving queue order means the terminal
	// communicate drain cannot skip it to expose the daemon entry behind it.
	// Both entries remain pending for the next carrier/ordinary steering turn.
	if got, want := result.Inbox, []string{}; !slices.Equal(got, want) {
		t.Fatalf("communicate inbox = %#v, want %#v", got, want)
	}

	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied ||
		record.ExecutionState != "accepted" {
		t.Fatalf("deferred steering record = (%q,%q), want applied/accepted",
			record.OperationState, record.ExecutionState)
	}
	if pending, ok := snapshot.PendingExecutions[params.ClientMutationID]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("deferred steering pending execution = %#v, want accepted", pending)
	}
	if len(snapshot.SteeringOrder) != 1 {
		t.Fatalf("deferred steering order = %#v, want one client entry", snapshot.SteeringOrder)
	}

	steering := sess.SteeringQueueSnapshot()
	if len(steering) != 2 ||
		steering[0].Text != "client update" || len(steering[0].Images) != 1 ||
		steering[1].Text != "daemon reminder" || len(steering[1].Images) != 1 {
		t.Fatalf("post-communicate steering = %#v, want client then daemon entries with images", steering)
	}
	for _, turn := range sess.history {
		if turn.ClientMutationID == params.ClientMutationID {
			t.Fatalf("deferred client steering was incorporated into history: %#v", turn)
		}
	}
}

func TestClientMutation_SteeringProducerReplayStaysReflectedAfterTranscriptIncorporation(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"steer", "drain", "promote"} {
		t.Run(operation, func(t *testing.T) {
			sess := newTestSession(t)
			mutationID := operation + "-incorporated-reflection"
			var replay func() (appwire.MutationReceipt, error)

			switch operation {
			case "steer":
				params, _ := acceptTextSteer(t, sess, mutationID, "steer text")
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationSteer(params)
					return response.Receipt, err
				}
			case "drain":
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "drain-source",
					Input:            []appwire.InputItem{{Type: "text", Text: "drain text"}},
				}); err != nil {
					t.Fatalf("queue drain source: %v", err)
				}
				params := appwire.TurnDrainAsSteerParams{
					ClientMutationID:      mutationID,
					ExpectedQueueRevision: sess.clientMutations.Snapshot().QueueRevision,
				}
				if _, err := sess.AcceptClientMutationDrainAsSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationDrainAsSteer(params)
					return response.Receipt, err
				}
			case "promote":
				queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "promote-source",
					Input:            []appwire.InputItem{{Type: "text", Text: "promote text"}},
				})
				if err != nil {
					t.Fatalf("queue promote source: %v", err)
				}
				params := appwire.TurnPromoteQueuedAsSteerParams{
					Index:            0,
					ClientMutationID: mutationID,
					ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
				}
				if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
					return response.Receipt, err
				}
			}

			msg := claimSteeringHead(t, sess)
			if msg.ClientMutationID != mutationID {
				t.Fatalf("claimed steering = %#v, want %q", msg, mutationID)
			}
			if sess.consumeSteeringMessage(msg) == steeringAppendFailed {
				t.Fatal("consumeSteeringMessage did not durably incorporate steering")
			}

			receipt, err := replay()
			if err != nil {
				t.Fatalf("replay incorporated %s mutation: %v", operation, err)
			}
			if receipt.Disposition != appwire.MutationDispositionReplayed ||
				receipt.ProjectionState != appwire.MutationProjectionReflected {
				t.Fatalf("incorporated %s replay receipt = %#v, want replayed/reflected", operation, receipt)
			}
			record := sess.clientMutations.Snapshot().Journal[mutationID]
			if record.OperationState != mutationstore.OperationTerminal ||
				record.ExecutionState != "incorporated" ||
				record.ProjectionState != appwire.MutationProjectionReflected ||
				len(record.Payload) != 0 {
				t.Fatalf("incorporated %s record = %#v, want compact terminal reflected tombstone", operation, record)
			}
		})
	}
}

func TestClientSteeringFromSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("with accepted steering", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder: []string{"cm_1", "cm_2"},
			PendingExecutions: map[string]appwire.PendingMutation{
				"cm_1": {
					Method:         mutationstore.MethodSteer,
					ExecutionState: "accepted",
					TurnID:         "turn_1",
					Input:          []appwire.InputItem{{Type: "text", Text: "steer1"}},
				},
				"cm_2": {
					Method:         mutationstore.MethodSteer,
					ExecutionState: "incorporated",
					TurnID:         "turn_2",
					Input:          []appwire.InputItem{{Type: "text", Text: "steer2"}},
				},
			},
		}
		steering := clientSteeringFromSnapshot(*snap)
		if len(steering) != 1 {
			t.Fatalf("expected 1 steering message, got %d", len(steering))
		}
		if steering[0].Text != "steer1" {
			t.Fatalf("text = %q", steering[0].Text)
		}
		if steering[0].ClientMutationID != "cm_1" {
			t.Fatalf("cmID = %q", steering[0].ClientMutationID)
		}
		if steering[0].StableTurnID != "turn_1" {
			t.Fatalf("turnID = %q", steering[0].StableTurnID)
		}
		if steering[0].Source != events.SteeringSourceUser {
			t.Fatalf("source = %q", steering[0].Source)
		}
	})
	t.Run("empty", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder:     []string{},
			PendingExecutions: map[string]appwire.PendingMutation{},
		}
		steering := clientSteeringFromSnapshot(*snap)
		if len(steering) != 0 {
			t.Fatalf("expected 0 steering messages")
		}
	})
	t.Run("non-existent pending", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder:     []string{"cm_1"},
			PendingExecutions: map[string]appwire.PendingMutation{},
		}
		steering := clientSteeringFromSnapshot(*snap)
		if len(steering) != 0 {
			t.Fatalf("expected 0 steering messages for non-existent pending")
		}
	})
}

func TestRestoredManagerSteeringKeepsAuthor(t *testing.T) {
	t.Parallel()
	// A Manager-authored steer is pending when the process restarts. The
	// pending-execution codec must round-trip its author, and the restored
	// steering delivery must carry it: an actor-less restore would deliver the
	// Manager's message as unattributed input.
	manager := appwire.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	pending := mutationstore.PendingExecutions{
		"cm_steer": {
			Actor:            manager,
			ClientMutationID: "cm_steer",
			Method:           mutationstore.MethodSteer,
			ExecutionState:   "accepted",
			TurnID:           "turn_1",
			Input:            []appwire.InputItem{{Type: "text", Text: "manager steer"}},
		},
	}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	var restored mutationstore.PendingExecutions
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	snap := &mutationstore.Snapshot{
		SteeringOrder:     []string{"cm_steer"},
		PendingExecutions: restored,
	}
	steering := clientSteeringFromSnapshot(*snap)
	if len(steering) != 1 {
		t.Fatalf("expected 1 steering message, got %d", len(steering))
	}
	if got, want := steering[0].Actor, (schema.SessionActor{Kind: manager.Kind, ManagerRef: manager.ManagerRef}); got != want {
		t.Fatalf("restored steering actor = %#v, want %#v", got, want)
	}
}

// Steer never creates a queue entry. Queue and steer share the journal
// record, so it carries the preconditions needed across a restart.
// See docs/internals/managers.md#question-fences.
func TestClientMutationSteerCarriesThroughTheJournalRecordNotTheQueueEntry(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)

	// A steer writes a journal record without adding a queue entry.
	acceptTextSteer(t, sess, "mutation-steer-carry", "steered note")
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
	if _, ok := reflect.TypeFor[mutationstore.Record]().FieldByName("Preconditions"); !ok {
		t.Fatal("mutationstore.Record lost its Preconditions field — the pair's landing zone moved")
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

func openMemHeadlessStoreForTest(t *testing.T, fs afero.Fs, stateDir string) *HeadlessClientMutationStore {
	t.Helper()
	store, err := mutationstore.New(fs, stateDir, headlessSessionID, mutationstore.Faults{})
	if err != nil {
		t.Fatalf("mutationstore.New: %v", err)
	}
	return &HeadlessClientMutationStore{headlessStore: admission.NewHeadlessStoreFrom(store, HeadlessClientMutationConfig{})}
}

func newMemHeadlessStoreForTest(t *testing.T) (*HeadlessClientMutationStore, afero.Fs, string) {
	t.Helper()
	fs := afero.NewMemMapFs()
	stateDir := "/state"
	return openMemHeadlessStoreForTest(t, fs, stateDir), fs, stateDir
}

// seedSettledForTest settles one real save, then copies its saved record under
// count more ids in a single write.
func seedSettledForTest(t *testing.T, store *HeadlessClientMutationStore, count int) []string {
	t.Helper()
	if _, err := store.SetHumanNote("seed", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	ids := make([]string, count)
	if err := store.Store().Mutate(func(snapshot *mutationstore.Snapshot) error {
		record := snapshot.Journal["seed"]
		delete(snapshot.Journal, "seed")
		for i := range ids {
			ids[i] = fmt.Sprintf("save-%05d", i)
			record.ClientMutationID = ids[i]
			snapshot.Journal[ids[i]] = record
		}
		return nil
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	return ids
}

// rewriteJournalForTest edits the saved records and reopens the store, the way
// a daemon restarted later finds them.
func rewriteJournalForTest(t *testing.T, fs afero.Fs, stateDir string, edit func(*mutationstore.Record)) *HeadlessClientMutationStore {
	t.Helper()
	store := openMemHeadlessStoreForTest(t, fs, stateDir)
	if err := store.Store().Mutate(func(snapshot *mutationstore.Snapshot) error {
		for id, record := range snapshot.Journal {
			edit(&record)
			snapshot.Journal[id] = record
		}
		return nil
	}); err != nil {
		t.Fatalf("rewrite snapshot: %v", err)
	}
	return openMemHeadlessStoreForTest(t, fs, stateDir)
}

func readJournalForTest(t *testing.T, fs afero.Fs, path string) []byte {
	t.Helper()
	raw, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	return raw
}

func countRetained(store *HeadlessClientMutationStore, ids []string) int {
	return len(store.MutationStatus(ids))
}

// Every settled receipt is kept for the life of the session so late outbox
// retries never duplicate work and absence from the journal always proves a
// request never arrived, without writing settled_at fields that older binaries
// would reject.
func TestClientMutationJournalKeepsAllSettledReceiptsWithoutWritingSettledAt(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)

	if _, err := store.SetHumanNote("live", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	ids := seedSettledForTest(t, store, 1050)
	if _, err := store.SetHumanNote("fresh", "the note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}

	if got := countRetained(store, ids); got != len(ids) {
		t.Fatalf("%d of %d settled records retained, want all", got, len(ids))
	}
	raw := readJournalForTest(t, fs, mutationstore.FilePath(stateDir, headlessSessionID))
	if bytes.Contains(raw, []byte(`"settled_at"`)) {
		t.Fatal("persisted journal wrote settled_at, breaking older DisallowUnknownFields readers")
	}

	replay, err := store.SetHumanNote(ids[0], "the note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry of earliest settled mutation = %+v, %v, want its receipt replayed", replay.Receipt, err)
	}
}

// Snapshots written while settlement timestamps were persisted still decode
// strictly without rewriting settled_at, while unexpected fields stay rejected.
func TestClientMutationSnapshotReadsSettledAtAndStillRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	if _, err := store.SetHumanNote("first", "the note"); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	if _, err := store.SetHumanNote("settled", "the note"); err != nil {
		t.Fatalf("settled SetHumanNote: %v", err)
	}

	path := mutationstore.FilePath(stateDir, headlessSessionID)
	raw := readJournalForTest(t, fs, path)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal raw journal: %v", err)
	}
	journal := doc["journal"].(map[string]any)
	settledRec := journal["settled"].(map[string]any)
	settledRec["settled_at"] = "2026-12-25T01:19:37Z"
	mutated, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal mutated journal: %v", err)
	}
	if err := afero.WriteFile(fs, path, mutated, 0o600); err != nil {
		t.Fatalf("write mutated journal: %v", err)
	}

	reopenedHeadless := openMemHeadlessStoreForTest(t, fs, stateDir)
	if _, err := reopenedHeadless.SetHumanNote("next", "updated"); err != nil {
		t.Fatalf("fresh SetHumanNote after reopening journal with settled_at: %v", err)
	}
	rewritten := readJournalForTest(t, fs, path)
	if bytes.Contains(rewritten, []byte(`"settled_at"`)) {
		t.Fatal("rewritten journal still contains settled_at after committing a fresh mutation")
	}
	replay, err := reopenedHeadless.SetHumanNote("settled", "the note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry after rewriting legacy journal = %+v, %v, want replayed", replay.Receipt, err)
	}

	settledRec["future_record_field"] = true
	withUnknown, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal unknown-field journal: %v", err)
	}
	if err := afero.WriteFile(fs, path, withUnknown, 0o600); err != nil {
		t.Fatalf("write unknown-field journal: %v", err)
	}
	if _, err := mutationstore.Load(fs, stateDir, headlessSessionID); err == nil {
		t.Fatal("strict decoder accepted unknown record field")
	}
}

// A settled record no longer carries the request payload: nothing reads it
// once the mutation settled, and a retry is still recognised by its hash.
func TestClientMutationJournalDropsPayloadOnceSettled(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	note := strings.Repeat("a long shared note line\n", 2000)
	if _, err := store.SetHumanNote("first", note); err != nil {
		t.Fatalf("first SetHumanNote: %v", err)
	}
	if _, err := store.SetHumanNote("again", note); err != nil {
		t.Fatalf("repeat SetHumanNote: %v", err)
	}

	snapshot, err := mutationstore.Load(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if record := snapshot.Journal["again"]; len(record.Payload) != 0 || record.PayloadHash == "" {
		t.Fatalf("settled record payload=%d bytes hash=%q, want payload dropped and hash kept", len(record.Payload), record.PayloadHash)
	}
	if record := snapshot.Journal["first"]; len(record.Payload) == 0 {
		t.Fatal("record pending steering still names lost its payload")
	}
	if _, err := store.SetHumanNote("again", "a different note"); err == nil {
		t.Fatal("reusing a settled id with a different payload was accepted")
	}
}

// A client that lost the reply to a queue cancellation recovers the user's
// words by retrying it, even after the cancellation settled and the daemon
// restarted.
func TestClientMutationJournalReplaysCanceledTextOnceSettled(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	text := strings.Repeat("words the user typed\n", 2000)
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queued",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput(text),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatalf("AcceptTurnQueue: %v", err)
	}
	queue, _ := store.QueueProjection()
	cancel := appwire.TurnCancelQueuedParams{
		ClientMutationID:   "cancel",
		ExpectedInstanceID: headlessSessionID,
		ExpectedEntryID:    queue.IDs[0],
	}
	if _, err := store.AcceptTurnCancelQueued(cancel); err != nil {
		t.Fatalf("AcceptTurnCancelQueued: %v", err)
	}
	if _, err := store.SetHumanNote("later", "a later write"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ok := store.Store().Committed().Journal["cancel"]; !ok {
		t.Fatal("cancel record missing from journal")
	}

	store = rewriteJournalForTest(t, fs, stateDir, func(*mutationstore.Record) {})
	replay, err := store.AcceptTurnCancelQueued(cancel)
	if err != nil {
		t.Fatalf("retry AcceptTurnCancelQueued: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.RemovedText != text {
		t.Fatalf("retry disposition=%q with %d bytes of text, want a replay carrying all %d", replay.Receipt.Disposition, len(replay.RemovedText), len(text))
	}
}

// Session mutations accept caller-chosen mutation IDs beyond 128 bytes without
// imposing an arbitrary length cap.
func TestClientMutationJournalAcceptsLongClientMutationIDs(t *testing.T) {
	t.Parallel()
	store, fs, stateDir := newMemHeadlessStoreForTest(t)
	longID := strings.Repeat("m", 256)
	if _, err := store.SetHumanNote(longID, "note"); err != nil {
		t.Fatalf("256-byte id refused: %v", err)
	}
	replay, err := store.SetHumanNote(longID, "note")
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("256-byte id replay = %+v, %v, want replayed", replay.Receipt, err)
	}
	snapshot, err := mutationstore.Load(fs, stateDir, headlessSessionID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	if _, ok := snapshot.Journal[longID]; !ok {
		t.Fatal("256-byte id missing from persisted journal")
	}
}

// Readers that need the active turn, the pending work, the queue or the
// published provenance cost the same however much settled history the journal
// holds.
//
// Not parallel: testing.AllocsPerRun counts every allocation in the process.
func TestClientMutationReadersDoNotCopySettledHistory(t *testing.T) {
	const settled, budget = 2000, 200
	store, _, _ := newMemHeadlessStoreForTest(t)
	seedSettledForTest(t, store, settled)
	s := &Session{id: headlessSessionID, clientMutations: store.Store()}
	s.ConversationProvenance()

	for name, read := range map[string]func(){
		"active turn owner":     func() { s.activeTurnOwner() },
		"running turn name":     func() { s.runningTurnNameHasOwner() },
		"pending turns":         func() { s.turnsPendingWork() },
		"claimed queue entries": func() { s.claimedQueuedRecordedInTranscript() },
		"recovered start":       func() { s.recoveredStartTurnID() },
		"queue projection":      func() { s.ClientMutationProjectionSnapshot() },
		"headless projection":   func() { store.QueueProjectionSnapshot() },
		"steering reflection":   func() { s.reflectDurableClientSteering() },
		"unchanged provenance":  func() { s.ConversationProvenance() },
	} {
		if allocs := testing.AllocsPerRun(5, read); allocs > budget {
			t.Errorf("%s allocates %v times over %d settled records, budget %d", name, allocs, settled, budget)
		}
	}
}

// newMetadataBackedStore returns a store whose metadata updates apply to the
// returned value.
func newMetadataBackedStore(t *testing.T) (*HeadlessClientMutationStore, string, *schema.SessionMeta) {
	t.Helper()
	var persisted schema.SessionMeta
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	return store, stateDir, &persisted
}

func testSessionURLs() []schema.SessionURL {
	return []schema.SessionURL{
		{ID: "u1", URL: "https://example.test/a"},
		{ID: "u2", URL: "https://example.test/b"},
	}
}

// newURLRemovalStore backs a headless store with two persisted URLs so removal
// and retry journeys project onto the same authoritative list.
func newURLRemovalStore(t *testing.T) (*HeadlessClientMutationStore, string, *schema.SessionMeta) {
	t.Helper()
	store, stateDir, persisted := newMetadataBackedStore(t)
	persisted.SessionURLs = testSessionURLs()
	return store, stateDir, persisted
}

// A human-note save on a headless store arms the same pending steering a
// native note change does; the receipt stays pending until the worker consumes
// it at a turn boundary.
func TestHeadlessClientMutationNoteArmsSteering(t *testing.T) {
	t.Parallel()
	store, stateDir, _ := newMetadataBackedStore(t)

	response, err := store.SetHumanNote("save", " sentinel ")
	if err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if response.Note != "sentinel" || response.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("response = %+v, want a pending canonical note", response)
	}
	canonical, present, err := ReadCanonicalHumanNote(stateDir, headlessSessionID)
	if err != nil || !present || canonical != "sentinel" {
		t.Fatalf("ReadCanonicalHumanNote = %q present=%t err=%v, want %q", canonical, present, err, "sentinel")
	}

	snapshot := loadHeadlessSnapshot(t, stateDir)
	if len(snapshot.PendingExecutions) != 1 || len(snapshot.SteeringOrder) != 1 || snapshot.SteeringOrder[0] != "save" {
		t.Fatalf("headless note steering: pending=%+v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	record := snapshot.Journal["save"]
	if record.OperationState != mutationstore.OperationApplied || record.ProjectionState != appwire.MutationProjectionPending || record.SteeringKind != events.SteeringKindHumanNote {
		t.Fatalf("journal record = %+v, want an applied pending note with steering kind", record)
	}

	receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"save"})
	if err != nil || len(receipts) != 1 || receipts[0].ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("persisted receipts = %+v, err=%v", receipts, err)
	}
}

// Saving the same canonical note again changes nothing to project, so the
// receipt is removed and adds no steering.
func TestHeadlessClientMutationUnchangedNoteIsRemoved(t *testing.T) {
	t.Parallel()
	store, stateDir, _ := newMetadataBackedStore(t)

	first, err := store.SetHumanNote("save", "sentinel")
	if err != nil || first.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("first save = %+v, err=%v, want pending", first, err)
	}
	same, err := store.SetHumanNote("same", " sentinel ")
	if err != nil {
		t.Fatalf("unchanged save: %v", err)
	}
	if same.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("unchanged receipt = %+v, want removed", same.Receipt)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	if len(snapshot.PendingExecutions) != 1 || len(snapshot.SteeringOrder) != 1 {
		t.Fatalf("unchanged save changed steering: pending=%+v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	if record := snapshot.Journal["same"]; record.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("unchanged journal record = %+v, want removed", record)
	}
}

// TestHeadlessClientMutationNoteReplayKeepsNewerNote pins that a stale retry
// of an older note mutation after a newer one committed replays the older
// receipt without reverting the canonical journal note.
func TestHeadlessClientMutationNoteReplayKeepsNewerNote(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	if _, err := store.SetHumanNote("older", "first note"); err != nil {
		t.Fatalf("older SetHumanNote: %v", err)
	}
	if _, err := store.SetHumanNote("newer", "second note"); err != nil {
		t.Fatalf("newer SetHumanNote: %v", err)
	}

	if _, err := store.SetHumanNote("older", "first note"); err != nil {
		t.Fatalf("stale replay: %v", err)
	}
	canonical, present, err := ReadCanonicalHumanNote(stateDir, headlessSessionID)
	if err != nil || !present || canonical != "second note" {
		t.Fatalf("canonical human note after stale replay = %q present=%t err=%v, want the newer committed note kept", canonical, present, err)
	}
}

// TestHeadlessClientMutationURLRemoveReplayKeepsReAddedEntry pins that a
// replayed urls/remove never re-runs its persisted effect: the journal holds
// no URL-list authority to distinguish a crash window from a later re-add of
// the same entry, so a blind re-run would destroy the re-added work.
func TestHeadlessClientMutationURLRemoveReplayKeepsReAddedEntry(t *testing.T) {
	t.Parallel()
	store, _, persisted := newMetadataBackedStore(t)
	persisted.SessionURLs = []schema.SessionURL{{ID: "u1", URL: "https://example.test/a"}}
	if _, err := store.RemoveSessionURL("urls-stale", "u1"); err != nil {
		t.Fatalf("first RemoveSessionURL: %v", err)
	}
	// The entry is back: a later add re-created what the removal took.
	persisted.SessionURLs = []schema.SessionURL{{ID: "u1", URL: "https://example.test/a"}}

	removed, err := store.RemoveSessionURL("urls-stale", "u1")
	if err != nil || !removed {
		t.Fatalf("replayed RemoveSessionURL = %t, %v, want the replayed removal receipt", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u1" {
		t.Fatalf("persisted urls after replay = %+v, want the re-added entry kept", persisted.SessionURLs)
	}
}

// The metadata projection gates the reflected receipt for urls/remove: when
// the removal write fails, the reservation stays in flight (never reflected),
// the URL list stays untouched, and a retry completes the removal.
func TestHeadlessClientMutationPersistenceFailureLeavesURLRemoveInFlight(t *testing.T) {
	t.Parallel()
	injected := errors.New("metadata save failed")
	failWrite := true
	var persisted schema.SessionMeta
	persisted.SessionURLs = testSessionURLs()
	seamCalls := 0
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			seamCalls++
			// Call 1 is the prepare read (leaves list unchanged); call 2 is the
			// actual removal write.
			if failWrite && seamCalls == 2 {
				return injected
			}
			mutate(&persisted)
			return nil
		},
	})

	if removed, err := store.RemoveSessionURL("rm-fail", "u1"); err == nil || removed {
		t.Fatalf("RemoveSessionURL accepted a metadata persistence failure: removed=%t err=%v", removed, err)
	} else {
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("RemoveSessionURL error = %v, want a structured mutation error", err)
		}
		info, ok := wire.Data.(appwire.ErrorData)
		if !ok || info.Cause != "persistenceUnavailable" {
			t.Fatalf("RemoveSessionURL error data = %+v, want persistenceUnavailable", wire.Data)
		}
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	record, ok := snapshot.Journal["rm-fail"]
	if !ok || record.OperationState != mutationstore.OperationInFlight || record.ProjectionState == appwire.MutationProjectionReflected {
		t.Fatalf("journal record after metadata write failure = %+v (ok=%t), want in_flight and not reflected", record, ok)
	}
	if len(persisted.SessionURLs) != 2 {
		t.Fatalf("metadata URLs after failed write = %+v, want untouched", persisted.SessionURLs)
	}

	failWrite = false
	removed, err := store.RemoveSessionURL("rm-fail", "u1")
	if err != nil || !removed {
		t.Fatalf("retry after metadata failure = %t, %v, want removed", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("retry metadata URLs = %+v, want only u2", persisted.SessionURLs)
	}
	receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"rm-fail"})
	if err != nil || len(receipts) != 1 || receipts[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("receipts after retry = %+v, err=%v, want reflected", receipts, err)
	}
}

// urls/remove journals a reflected receipt and projects the removal into
// metadata in the same commit; an unknown entry id is a typed refusal that
// journals nothing.
func TestHeadlessClientMutationURLRemoveIsReflectedWithoutSteering(t *testing.T) {
	t.Parallel()
	store, stateDir, persisted := newURLRemovalStore(t)

	removed, err := store.RemoveSessionURL("urls-rm", "u1")
	if err != nil || !removed {
		t.Fatalf("RemoveSessionURL = %t, %v, want removed", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("persisted urls = %+v, want only u2", persisted.SessionURLs)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	if len(snapshot.PendingExecutions) != 0 || len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("urls removal armed steering: pending=%+v order=%v", snapshot.PendingExecutions, snapshot.SteeringOrder)
	}
	if record := snapshot.Journal["urls-rm"]; record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("urls receipt = %+v, want reflected", record)
	}

	if _, err := store.RemoveSessionURL("urls-missing", "nope"); err == nil {
		t.Fatal("unknown URL id was accepted")
	} else {
		requireWireCode(t, err, appwire.CodeInvalidParams)
	}
	snapshot = loadHeadlessSnapshot(t, stateDir)
	if _, ok := snapshot.Journal["urls-missing"]; ok {
		t.Fatalf("unknown URL id left a journal record: %+v", snapshot.Journal["urls-missing"])
	}
}

// A urls/remove retry after a successful removal replays the journaled
// success the way the native daemon's TestRemoveSessionURLRetryReplaysSuccess
// does: the entry is gone from fresh metadata, but the outer client mutation
// ID still owns a completed removal.
func TestHeadlessClientMutationURLRemoveRetryReplaysSuccess(t *testing.T) {
	t.Parallel()
	store, stateDir, persisted := newURLRemovalStore(t)

	removed, err := store.RemoveSessionURL("urls-retry", "u1")
	if err != nil || !removed {
		t.Fatalf("first remove = %t, %v, want removed", removed, err)
	}
	current := append([]schema.SessionURL(nil), persisted.SessionURLs...)
	if len(current) != 1 || current[0].ID != "u2" {
		t.Fatalf("post-removal urls = %+v, want only u2", current)
	}

	replayed, err := store.RemoveSessionURL("urls-retry", "u1")
	if err != nil || !replayed {
		t.Fatalf("retry remove = %t, %v, want replayed success", replayed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("urls after retry = %+v, want only u2", persisted.SessionURLs)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	record := snapshot.Journal["urls-retry"]
	if record.OperationState != mutationstore.OperationApplied || record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("retry journal record = %+v, want an applied reflected removal", record)
	}
}

// A URL committed between an earlier metadata read and the removal's
// projection survives the removal. The store must project the removal onto the
// authoritative metadata inside the write rather than replacing the list with
// a snapshot read earlier.
func TestHeadlessClientMutationURLRemoveKeepsConcurrentAddition(t *testing.T) {
	t.Parallel()
	persisted := schema.SessionMeta{SessionURLs: testSessionURLs()}
	updates := 0
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			// The first update is the removal's read; the addition lands
			// between it and the removal's write.
			if updates++; updates == 1 {
				persisted.SessionURLs = append(persisted.SessionURLs, schema.SessionURL{ID: "u3", URL: "https://example.test/added-after-read"})
			}
			return nil
		},
	})
	removed, err := store.RemoveSessionURL("urls-concurrent-add", "u1")
	if err != nil || !removed {
		t.Fatalf("RemoveSessionURL = %t, %v, want removed", removed, err)
	}
	var ids []string
	for _, entry := range persisted.SessionURLs {
		ids = append(ids, entry.ID)
	}
	if len(ids) != 2 || ids[0] != "u2" || ids[1] != "u3" {
		t.Fatalf("persisted urls after removal = %v, want the removal applied to the current list without dropping %q", ids, "u3")
	}
}

// Reusing an outer client mutation ID for a different URL entry id conflicts
// on the journaled payload without touching the stored list, matching the
// native daemon's TestRemoveSessionURLReusedIDWithDifferentInputConflicts.
func TestHeadlessClientMutationURLRemoveReusedIDWithDifferentIDConflicts(t *testing.T) {
	t.Parallel()
	store, _, persisted := newURLRemovalStore(t)

	removed, err := store.RemoveSessionURL("urls-reuse", "u1")
	if err != nil || !removed {
		t.Fatalf("first remove = %t, %v, want removed", removed, err)
	}

	conflicted, err := store.RemoveSessionURL("urls-reuse", "u2")
	if conflicted || err == nil {
		t.Fatalf("reused ID with a different entry = %t, %v, want a conflict", conflicted, err)
	}
	requireWireCode(t, err, appwire.CodeInvalidRequest)
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("urls after conflict = %+v, want only u2", persisted.SessionURLs)
	}
}

// TestHeadlessClientMutationURLRemoveReflectsOnlyAfterMetadataWrite pins that
// evener/mutation/status never observes a reflected receipt before the
// metadata removal finishes: UpdateMeta runs while the reservation is still
// in_flight, and a failed metadata write leaves the reservation retryable
// without reporting reflected.
func TestHeadlessClientMutationURLRemoveReflectsOnlyAfterMetadataWrite(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	persisted.SessionURLs = testSessionURLs()
	var stateDir string
	sawDuringWrite := false
	var statusDuringWrite []appwire.MutationReceipt
	store, dir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			before := len(persisted.SessionURLs)
			mutate(&persisted)
			if len(persisted.SessionURLs) < before {
				sawDuringWrite = true
				receipts, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"urls-order"})
				if err != nil {
					return err
				}
				statusDuringWrite = receipts
			}
			return nil
		},
	})
	stateDir = dir

	removed, err := store.RemoveSessionURL("urls-order", "u1")
	if err != nil || !removed {
		t.Fatalf("RemoveSessionURL = %t, %v, want true, nil", removed, err)
	}
	if !sawDuringWrite {
		t.Fatal("UpdateMeta never ran the removal write")
	}
	for _, receipt := range statusDuringWrite {
		if receipt.ProjectionState == appwire.MutationProjectionReflected {
			t.Fatalf("mutation/status already reported reflected before metadata write finished: %+v", receipt)
		}
	}
	after, err := ReadPersistedClientMutationStatus(stateDir, headlessSessionID, []string{"urls-order"})
	if err != nil || len(after) != 1 || after[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("mutation/status after RemoveSessionURL = %+v, err=%v, want reflected", after, err)
	}
}

// TestHeadlessClientMutationURLRemoveRetryFinishesAfterReceiptWriteFailure pins
// that when the metadata removal succeeds and the final receipt write fails,
// the reservation remains in_flight (not reflected) until retried, and the retry
// accepts the already-absent entry and marks it reflected.
func TestHeadlessClientMutationURLRemoveRetryFinishesAfterReceiptWriteFailure(t *testing.T) {
	t.Parallel()
	var persisted schema.SessionMeta
	persisted.SessionURLs = testSessionURLs()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			mutate(&persisted)
			return nil
		},
	})
	failReceipt := true
	store.Store().Faults.BeforeEffectSnapshotRename = func() error {
		if failReceipt {
			return errors.New("injected receipt write failure")
		}
		return nil
	}

	if removed, err := store.RemoveSessionURL("urls-receipt-fail", "u1"); err == nil || removed {
		t.Fatalf("first RemoveSessionURL = %t, %v, want receipt write error", removed, err)
	}
	if len(persisted.SessionURLs) != 1 || persisted.SessionURLs[0].ID != "u2" {
		t.Fatalf("urls after metadata write = %+v, want u1 already removed before receipt write", persisted.SessionURLs)
	}
	snapshot := loadHeadlessSnapshot(t, stateDir)
	record := snapshot.Journal["urls-receipt-fail"]
	if record.OperationState != mutationstore.OperationInFlight {
		t.Fatalf("journal state after failed receipt write = %q, want in_flight", record.OperationState)
	}

	failReceipt = false
	removed, err := store.RemoveSessionURL("urls-receipt-fail", "u1")
	if err != nil || !removed {
		t.Fatalf("retry RemoveSessionURL = %t, %v, want true, nil", removed, err)
	}
	snapshot = loadHeadlessSnapshot(t, stateDir)
	record = snapshot.Journal["urls-receipt-fail"]
	if record.OperationState != mutationstore.OperationApplied || record.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("journal state after retry = %+v, want applied reflected", record)
	}
}
