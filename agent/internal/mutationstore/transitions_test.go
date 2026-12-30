package mutationstore

import (
	"encoding/json"
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestAcceptedClientMutationProjection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		method string
		want   appwire.MutationProjectionState
	}{
		{MethodStart, appwire.MutationProjectionPending},
		{MethodSteer, appwire.MutationProjectionPending},
		{MethodQueue, appwire.MutationProjectionPending},
		{MethodDrain, appwire.MutationProjectionPending},
		{MethodPromote, appwire.MutationProjectionPending},
		{MethodInterrupt, appwire.MutationProjectionReflected},
		{MethodCancel, appwire.MutationProjectionRemoved},
		{"unknown_method", appwire.MutationProjectionPending},
		{"", appwire.MutationProjectionPending},
	}
	for _, tc := range tests {
		got := AcceptedProjection(tc.method)
		if got != tc.want {
			t.Errorf("AcceptedProjection(%q) = %v, want %v", tc.method, got, tc.want)
		}
	}
}

func TestMutationReceipt(t *testing.T) {
	t.Parallel()
	record := Record{
		ClientMutationID:    "cm_123",
		StableTurnID:        "turn_456",
		StableQueueEntryIDs: []string{"queue_1", "queue_2"},
	}
	receipt := Receipt("thread_abc", record, appwire.MutationDispositionApplied, appwire.MutationProjectionPending)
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
	receipt := Receipt("t", Record{}, appwire.MutationDispositionReplayed, appwire.MutationProjectionReflected)
	if receipt.ClientMutationID != "" || receipt.TurnID != "" {
		t.Fatalf("expected empty fields")
	}
	if len(receipt.QueueEntryIDs) != 0 {
		t.Fatalf("expected empty queue entry IDs")
	}
}

func TestApplyClientMutationRecord(t *testing.T) {
	t.Parallel()
	record := &Record{ClientMutationID: "cm_1"}
	result := json.RawMessage(`{"key":"val"}`)
	ApplyRecord(record, result, appwire.MutationProjectionPending)
	if record.OperationState != OperationApplied {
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

func TestReplayClientMutationResult(t *testing.T) {
	t.Parallel()
	t.Run("valid result", func(t *testing.T) {
		record := Record{Result: json.RawMessage(`{"key":"val"}`)}
		var dest map[string]any
		err := ReplayResult(record, &dest)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dest["key"] != "val" {
			t.Fatalf("dest = %v", dest)
		}
	})
	t.Run("empty result", func(t *testing.T) {
		record := Record{}
		var dest map[string]any
		err := ReplayResult(record, &dest)
		requireWireCode(t, err, appwire.CodeInternalError)
	})
	t.Run("invalid json", func(t *testing.T) {
		record := Record{Result: json.RawMessage(`invalid`)}
		var dest map[string]any
		err := ReplayResult(record, &dest)
		if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

// The stamp must not ride on absence: an error that already carries a cause
// (the producer set of refusal arms grows with main) is overwritten, or a
// stale cause would reclassify a journaled rejection on the client.
func TestClientMutation_RejectionCauseOverwritesInheritedCause(t *testing.T) {
	t.Parallel()
	record := &Record{ClientMutationID: "mutation-overwrite"}
	Reject(record, appwire.WireError{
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

func TestRejectClientMutationWithWireError(t *testing.T) {
	t.Parallel()
	record := &Record{ClientMutationID: "cm_1"}
	wireErr := appwire.Conflict("some conflict")
	Reject(record, wireErr)
	if record.OperationState != OperationRejected {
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
	record := &Record{ClientMutationID: "cm_2"}
	// A plain error (not a WireError) should be wrapped as Conflict
	cause := errors.New("plain error")
	Reject(record, cause)
	if record.Rejection == nil {
		t.Fatalf("expected rejection")
	}
	if record.Rejection.Message != cause.Error() {
		t.Fatalf("rejection message = %q", record.Rejection.Message)
	}
}

// A refusal whose data wraps the standard data still records the mark, and
// keeps its category: the rejection stores the ErrorData the wrapper embeds.
func TestRejectClientMutationKeepsTheMarkOfWrappedData(t *testing.T) {
	t.Parallel()
	record := &Record{ClientMutationID: "cm_wrapped"}
	Reject(record, appwire.InvalidHostField("hostname", "hostname is taken"))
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
	record := &Record{ClientMutationID: "cm_3"}
	Reject(record, appwire.InvalidParams("bad params"))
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
		record := Record{
			Rejection: &Rejection{
				Code:    409,
				Message: "conflict occurred",
				Data:    appwire.ErrorData{ClientMutationID: "cm_1"},
			},
		}
		err := RejectionError(record)
		wireErr := requireWireCode(t, err, record.Rejection.Code)
		if wireErr.Message != record.Rejection.Message {
			t.Fatalf("message = %q", wireErr.Message)
		}
	})
	t.Run("nil rejection", func(t *testing.T) {
		record := Record{}
		err := RejectionError(record)
		requireWireCode(t, err, appwire.CodeInternalError)
	})
}

func TestRejectClientMutationPreservesCode(t *testing.T) {
	t.Parallel()
	record := &Record{ClientMutationID: "cm_1"}
	wireErr := appwire.Conflict("test")
	Reject(record, wireErr)
	if record.Rejection.Code != wireErr.Code {
		t.Fatalf("code = %d, want %d", record.Rejection.Code, wireErr.Code)
	}
}

func TestRejectClientMutationWithInvalidParams(t *testing.T) {
	t.Parallel()
	record := &Record{ClientMutationID: "cm_invalid"}
	Reject(record, appwire.InvalidParams("bad input"))
	if record.Rejection == nil {
		t.Fatalf("expected rejection")
	}
	// InvalidParams has a specific code
	if record.Rejection.Code != appwire.CodeInvalidParams {
		t.Fatalf("code = %d, want %d", record.Rejection.Code, appwire.CodeInvalidParams)
	}
}

func requireWireCode(t *testing.T, err error, code int) appwire.WireError {
	t.Helper()
	wireErr, ok := errors.AsType[appwire.WireError](err)
	if !ok || wireErr.Code != code {
		t.Fatalf("err = %T (%v), want WireError code %d", err, err, code)
	}
	return wireErr
}
