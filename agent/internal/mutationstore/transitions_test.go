package mutationstore

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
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

func TestSettlePendingTurnRecord(t *testing.T) {
	t.Parallel()
	t.Run("clears the active turn it settles", func(t *testing.T) {
		t.Parallel()
		const id, turnID = "cm_settle", "turn_settle"
		snapshot := Snapshot{
			Journal: map[string]Record{
				id: {
					ClientMutationID: id,
					Method:           MethodStart,
					StableTurnID:     turnID,
					OperationState:   OperationInFlight,
					ExecutionState:   "accepted",
					ProjectionState:  appwire.MutationProjectionPending,
					Payload:          json.RawMessage(`{"input":"kept"}`),
					Result:           json.RawMessage(`{"result":"kept"}`),
				},
				"cm_other": {
					ClientMutationID: "cm_other",
					Method:           MethodQueue,
					OperationState:   OperationInFlight,
					ExecutionState:   "accepted",
					ProjectionState:  appwire.MutationProjectionPending,
				},
			},
			PendingExecutions: PendingExecutions{
				id:         {TurnID: turnID, Method: MethodStart, ExecutionState: "incorporated"},
				"cm_other": {TurnID: "turn_other", Method: MethodQueue, ExecutionState: "accepted"},
			},
			BudgetReservations: map[string]BudgetReservation{
				id:         {TurnID: turnID, Slots: 1},
				"cm_other": {TurnID: "turn_other", Slots: 1},
			},
			ActiveTurnID: turnID,
		}
		SettlePendingTurnRecord(&snapshot, id, snapshot.PendingExecutions[id], "terminal")
		record := snapshot.Journal[id]
		if record.OperationState != OperationTerminal || record.ExecutionState != "terminal" ||
			record.ProjectionState != appwire.MutationProjectionReflected || record.Payload != nil {
			t.Fatalf("settled record = %+v, want terminal reflected record without payload", record)
		}
		if record.StableTurnID != turnID || string(record.Result) != `{"result":"kept"}` {
			t.Fatalf("settled record lost unrelated fields: %+v", record)
		}
		if _, ok := snapshot.PendingExecutions[id]; ok {
			t.Fatal("settled execution stayed pending")
		}
		if _, ok := snapshot.BudgetReservations[id]; ok {
			t.Fatal("settled execution kept its budget reservation")
		}
		if snapshot.ActiveTurnID != "" {
			t.Fatalf("active turn = %q, want cleared", snapshot.ActiveTurnID)
		}
		if _, ok := snapshot.PendingExecutions["cm_other"]; !ok {
			t.Fatal("another pending execution was removed")
		}
		if _, ok := snapshot.BudgetReservations["cm_other"]; !ok {
			t.Fatal("another budget reservation was removed")
		}
		if snapshot.Journal["cm_other"].OperationState != OperationInFlight {
			t.Fatal("another journal record was changed")
		}
	})
	t.Run("keeps an active turn it does not settle", func(t *testing.T) {
		t.Parallel()
		const id, turnID = "cm_settle", "turn_settle"
		snapshot := Snapshot{
			Journal: map[string]Record{
				id: {ClientMutationID: id, Method: MethodQueue, StableTurnID: turnID},
			},
			PendingExecutions: PendingExecutions{
				id: {TurnID: turnID, Method: MethodQueue, ExecutionState: "incorporated"},
			},
			BudgetReservations: map[string]BudgetReservation{},
			ActiveTurnID:       "turn_active",
		}
		SettlePendingTurnRecord(&snapshot, id, snapshot.PendingExecutions[id], "interrupted")
		if snapshot.ActiveTurnID != "turn_active" {
			t.Fatalf("active turn = %q, want the unrelated active turn kept", snapshot.ActiveTurnID)
		}
		if snapshot.Journal[id].ExecutionState != "interrupted" {
			t.Fatalf("execution state = %q, want interrupted", snapshot.Journal[id].ExecutionState)
		}
	})
	t.Run("settles a missing journal entry through the owner", func(t *testing.T) {
		t.Parallel()
		const id, turnID = "cm_missing", "turn_missing"
		snapshot := Snapshot{
			Journal: map[string]Record{},
			PendingExecutions: PendingExecutions{
				id: {TurnID: turnID, Method: MethodStart, ExecutionState: "incorporated"},
			},
			BudgetReservations: map[string]BudgetReservation{
				id: {TurnID: turnID, Slots: 1},
			},
			ActiveTurnID: turnID,
		}
		SettlePendingTurnRecord(&snapshot, id, snapshot.PendingExecutions[id], "uncertain")
		record := snapshot.Journal[id]
		if record.OperationState != OperationTerminal || record.ExecutionState != "uncertain" ||
			record.ProjectionState != appwire.MutationProjectionReflected || record.Payload != nil {
			t.Fatalf("settled missing record = %+v, want terminal uncertain reflected record", record)
		}
		if len(snapshot.PendingExecutions) != 0 || len(snapshot.BudgetReservations) != 0 || snapshot.ActiveTurnID != "" {
			t.Fatalf("settled missing entry left pending=%+v budget=%+v active=%q",
				snapshot.PendingExecutions, snapshot.BudgetReservations, snapshot.ActiveTurnID)
		}
	})
}

func TestSettlePendingTurnFromCompletion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    schema.TurnCompletionStatus
		uncertain bool
		want      string
	}{
		{"completed", schema.TurnCompleted, false, "terminal"},
		{"completed uncertain", schema.TurnCompleted, true, "terminal"},
		{"failed", schema.TurnFailed, false, "failed"},
		{"failed uncertain", schema.TurnFailed, true, "failed"},
		{"interrupted", schema.TurnInterrupted, false, "interrupted"},
		{"interrupted uncertain", schema.TurnInterrupted, true, "uncertain"},
		{"unknown status", schema.TurnCompletionStatus("other"), false, "uncertain"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const id, turnID = "cm_completion", "turn_completion"
			snapshot := Snapshot{
				Journal: map[string]Record{
					id: {
						ClientMutationID: id,
						Method:           MethodStart,
						StableTurnID:     turnID,
						OperationState:   OperationInFlight,
						ExecutionState:   "accepted",
						ProjectionState:  appwire.MutationProjectionPending,
						Payload:          json.RawMessage(`{"input":"cleared"}`),
					},
				},
				PendingExecutions: PendingExecutions{
					id: {TurnID: turnID, Method: MethodStart, ExecutionState: "incorporated"},
				},
				BudgetReservations: map[string]BudgetReservation{
					id: {TurnID: turnID, Slots: 1},
				},
				ActiveTurnID: turnID,
			}
			SettlePendingTurnFromCompletion(&snapshot, id, snapshot.PendingExecutions[id], tc.status, tc.uncertain)
			record := snapshot.Journal[id]
			if record.OperationState != OperationTerminal || record.ExecutionState != tc.want ||
				record.ProjectionState != appwire.MutationProjectionReflected || record.Payload != nil {
				t.Fatalf("settled record = %+v, want state %q reflected without payload", record, tc.want)
			}
			if _, ok := snapshot.PendingExecutions[id]; ok {
				t.Fatal("settled execution stayed pending")
			}
			if _, ok := snapshot.BudgetReservations[id]; ok {
				t.Fatal("settled execution kept its budget reservation")
			}
			if snapshot.ActiveTurnID != "" {
				t.Fatalf("active turn = %q, want cleared", snapshot.ActiveTurnID)
			}
		})
	}
}

func TestAcknowledgeRecoveryOutcome(t *testing.T) {
	t.Parallel()
	const turnID, mutationID = "turn_ack", "cm_ack"
	snapshot := Snapshot{
		QueueRevision: 9,
		Journal: map[string]Record{
			"cm_kept": {ClientMutationID: "cm_kept", OperationState: OperationApplied},
		},
		RecoveryOutcomes: []RecoveredOutcome{
			{TurnID: turnID, ClientMutationID: mutationID, Status: "uncertain", Reason: "first", WriteUserText: "text"},
			{TurnID: turnID, ClientMutationID: "cm_other", Status: "interrupted"},
			{TurnID: "turn_other", ClientMutationID: mutationID, Status: "failed"},
			{TurnID: turnID, ClientMutationID: mutationID, Status: "interrupted"},
		},
	}
	AcknowledgeRecoveryOutcome(&snapshot, RecoveredOutcome{TurnID: turnID, ClientMutationID: mutationID})
	want := []RecoveredOutcome{
		{TurnID: turnID, ClientMutationID: "cm_other", Status: "interrupted"},
		{TurnID: "turn_other", ClientMutationID: mutationID, Status: "failed"},
	}
	if !slices.Equal(snapshot.RecoveryOutcomes, want) {
		t.Fatalf("recovery outcomes = %+v, want %+v", snapshot.RecoveryOutcomes, want)
	}
	if snapshot.QueueRevision != 9 || snapshot.Journal["cm_kept"].OperationState != OperationApplied {
		t.Fatal("acknowledging an outcome changed unrelated snapshot state")
	}
	// A retried acknowledgement finds nothing more to drop and leaves the
	// remaining outcomes in place.
	AcknowledgeRecoveryOutcome(&snapshot, RecoveredOutcome{TurnID: turnID, ClientMutationID: mutationID})
	if !slices.Equal(snapshot.RecoveryOutcomes, want) {
		t.Fatalf("retried acknowledgement changed outcomes to %+v", snapshot.RecoveryOutcomes)
	}
	AcknowledgeRecoveryOutcome(&snapshot, RecoveredOutcome{TurnID: "turn_missing", ClientMutationID: "cm_missing"})
	if !slices.Equal(snapshot.RecoveryOutcomes, want) {
		t.Fatalf("unknown acknowledgement changed outcomes to %+v", snapshot.RecoveryOutcomes)
	}
	AcknowledgeRecoveryOutcome(&snapshot, want[0])
	AcknowledgeRecoveryOutcome(&snapshot, want[1])
	if len(snapshot.RecoveryOutcomes) != 0 {
		t.Fatalf("acknowledged every outcome, still have %+v", snapshot.RecoveryOutcomes)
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
