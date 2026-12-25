package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"primeradiant.com/evener/appwire"
)

// validPersistRecord builds an in-flight journal record that
// validateClientMutationSnapshot accepts.
func validPersistRecord(id string) clientMutationRecord {
	payload := json.RawMessage(`{"ok":true}`)
	sum := sha256.Sum256(payload)
	return clientMutationRecord{
		ClientMutationID:  id,
		Method:            "turn/start",
		Payload:           payload,
		PayloadHash:       hex.EncodeToString(sum[:]),
		OperationState:    clientMutationOperationInFlight,
		ExecutionState:    "pending",
		ProjectionState:   appwire.MutationProjectionPending,
		AttemptGeneration: 1,
	}
}

func validPersistSnapshot(sessionID string) clientMutationSnapshot {
	return clientMutationSnapshot{
		Version:            clientMutationSnapshotVersion,
		SessionID:          sessionID,
		Journal:            map[string]clientMutationRecord{"mutation-1": validPersistRecord("mutation-1")},
		BudgetReservations: make(map[string]clientMutationBudgetReservation),
		PendingExecutions:  make(clientMutationPendingExecutions),
	}
}

// TestValidateClientMutationSnapshot_Accepts holds one snapshot with a record in
// every settled state beside the evidence each optional section may carry. Every
// refusal below differs from an accepted snapshot in the one field it names.
func TestValidateClientMutationSnapshot_Accepts(t *testing.T) {
	t.Parallel()
	s := validPersistSnapshot("session-1")
	for id, state := range map[string]clientMutationOperationState{
		"applied":  clientMutationOperationApplied,
		"terminal": clientMutationOperationTerminal,
		"rejected": clientMutationOperationRejected,
	} {
		rec := validPersistRecord(id)
		// A settled record sheds its payload and is recognized by the hash alone.
		rec.Payload = nil
		rec.OperationState = state
		if state == clientMutationOperationRejected {
			rec.Rejection = &clientMutationRejection{Code: 1, Message: "rejected"}
		}
		s.Journal[id] = rec
	}
	for _, state := range []appwire.MutationProjectionState{appwire.MutationProjectionReflected, appwire.MutationProjectionRemoved} {
		rec := validPersistRecord(string(state))
		rec.ProjectionState = state
		s.Journal[string(state)] = rec
	}
	prepared := validPersistRecord("prepared")
	prepared.CommandPreparations = []selectedCommandPreparation{
		{Name: "first", State: "completed", Body: "expanded"},
		{Name: "second", State: "in_progress"},
		{Name: "third", State: "uncertain"},
	}
	s.Journal["prepared"] = prepared
	s.PendingExecutions["mutation-1"] = appwire.PendingMutation{ClientMutationID: "mutation-1"}
	s.DaemonSteering = []headlessDaemonSteering{
		{ID: "steer-1", TurnID: "turn-1", Text: "one"},
		{ID: "steer-2", TurnID: "turn-1", Text: "two"},
	}
	s.RecoveryOutcomes = []HeadlessRecoveredOutcome{{TurnID: "turn-1", Status: "interrupted"}}
	if err := validateClientMutationSnapshot(s, "session-1"); err != nil {
		t.Fatalf("valid snapshot refused: %v", err)
	}
}

// A snapshot that fails any one of these checks is refused, so a corrupt journal
// is never replayed. TestClientMutationPersist_RejectsIncompleteSnapshot holds the
// missing maps, execution state and projection state.
func TestValidateClientMutationSnapshot_Refuses(t *testing.T) {
	t.Parallel()
	record := func(mutate func(*clientMutationRecord)) func(*clientMutationSnapshot) {
		return func(s *clientMutationSnapshot) {
			rec := s.Journal["mutation-1"]
			mutate(&rec)
			s.Journal["mutation-1"] = rec
		}
	}
	prepared := func(preparations ...selectedCommandPreparation) func(*clientMutationSnapshot) {
		return record(func(r *clientMutationRecord) { r.CommandPreparations = preparations })
	}
	steering := func(entries ...headlessDaemonSteering) func(*clientMutationSnapshot) {
		return func(s *clientMutationSnapshot) { s.DaemonSteering = entries }
	}
	recovered := func(outcome HeadlessRecoveredOutcome) func(*clientMutationSnapshot) {
		return func(s *clientMutationSnapshot) { s.RecoveryOutcomes = []HeadlessRecoveredOutcome{outcome} }
	}
	for _, tc := range []struct {
		name   string
		mutate func(*clientMutationSnapshot)
	}{
		{"unsupported version", func(s *clientMutationSnapshot) { s.Version = 999 }},
		{"another session's snapshot", func(s *clientMutationSnapshot) { s.SessionID = "session-other" }},
		{"journal key names another record", record(func(r *clientMutationRecord) { r.ClientMutationID = "different-id" })},
		{"empty journal key", func(s *clientMutationSnapshot) { s.Journal[""] = validPersistRecord("") }},
		{"no method", record(func(r *clientMutationRecord) { r.Method = "" })},
		{"in-flight record without its payload", record(func(r *clientMutationRecord) { r.Payload = nil })},
		{"terminal record without payload or hash", record(func(r *clientMutationRecord) {
			r.OperationState = clientMutationOperationTerminal
			r.Payload, r.PayloadHash = nil, ""
		})},
		{"rejected record without payload or hash", record(func(r *clientMutationRecord) {
			r.OperationState = clientMutationOperationRejected
			r.Rejection = &clientMutationRejection{Code: 1, Message: "no"}
			r.Payload, r.PayloadHash = nil, ""
		})},
		{"payload is not JSON", record(func(r *clientMutationRecord) {
			r.Payload = json.RawMessage(`{not json`)
			sum := sha256.Sum256(r.Payload)
			r.PayloadHash = hex.EncodeToString(sum[:])
		})},
		{"payload hash of other bytes", record(func(r *clientMutationRecord) { r.PayloadHash = "deadbeef" })},
		{"no attempt generation", record(func(r *clientMutationRecord) { r.AttemptGeneration = 0 })},
		{"unnamed command preparation", prepared(selectedCommandPreparation{State: "completed"})},
		{"command prepared twice", prepared(
			selectedCommandPreparation{Name: "build", State: "completed"},
			selectedCommandPreparation{Name: "build", State: "completed"},
		)},
		{"command body while still running", prepared(selectedCommandPreparation{Name: "build", State: "in_progress", Body: "partial"})},
		{"command body of uncertain origin", prepared(selectedCommandPreparation{Name: "build", State: "uncertain", Body: "partial"})},
		{"unknown command preparation state", prepared(selectedCommandPreparation{Name: "build", State: "bogus"})},
		{"rejection on a record that was not rejected", record(func(r *clientMutationRecord) {
			r.Rejection = &clientMutationRejection{Code: 1, Message: "no"}
		})},
		{"rejected record without its rejection", record(func(r *clientMutationRecord) {
			r.OperationState = clientMutationOperationRejected
		})},
		{"unknown operation state", record(func(r *clientMutationRecord) { r.OperationState = "bogus" })},
		{"unknown projection state", record(func(r *clientMutationRecord) { r.ProjectionState = "bogus" })},
		{"pending execution key names another mutation", func(s *clientMutationSnapshot) {
			s.PendingExecutions["pending-1"] = appwire.PendingMutation{ClientMutationID: "different-id"}
		}},
		{"empty pending execution key", func(s *clientMutationSnapshot) { s.PendingExecutions[""] = appwire.PendingMutation{} }},
		{"daemon steering without an id", steering(headlessDaemonSteering{TurnID: "turn-1", Text: "steer"})},
		{"daemon steering without a turn", steering(headlessDaemonSteering{ID: "steer-1", Text: "steer"})},
		{"daemon steering with blank text", steering(headlessDaemonSteering{ID: "steer-1", TurnID: "turn-1", Text: " \n"})},
		{"daemon steering id used twice", steering(
			headlessDaemonSteering{ID: "steer-1", TurnID: "turn-1", Text: "one"},
			headlessDaemonSteering{ID: "steer-1", TurnID: "turn-2", Text: "two"},
		)},
		{"recovery outcome without a turn", recovered(HeadlessRecoveredOutcome{Status: "interrupted"})},
		{"recovery outcome without a status", recovered(HeadlessRecoveredOutcome{TurnID: "turn-1"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := validPersistSnapshot("session-1")
			tc.mutate(&s)
			if err := validateClientMutationSnapshot(s, "session-1"); err == nil {
				t.Fatal("corrupt snapshot accepted")
			}
		})
	}
}

// TestRejectTrailingClientMutationJSON covers the trailing-data and EOF branches.
func TestRejectTrailingClientMutationJSON(t *testing.T) {
	t.Parallel()
	t.Run("eof is ok", func(t *testing.T) {
		decoder := json.NewDecoder(bytes.NewReader([]byte(`{"a":1}`)))
		var v map[string]any
		if err := decoder.Decode(&v); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if err := rejectTrailingClientMutationJSON(decoder); err != nil {
			t.Fatalf("expected nil for eof, got %v", err)
		}
	})
	t.Run("trailing value rejected", func(t *testing.T) {
		decoder := json.NewDecoder(bytes.NewReader([]byte(`{"a":1}{"b":2}`)))
		var v map[string]any
		if err := decoder.Decode(&v); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if err := rejectTrailingClientMutationJSON(decoder); err == nil {
			t.Fatal("trailing value accepted")
		}
	})
	t.Run("trailing invalid data rejected", func(t *testing.T) {
		// After a valid value, invalid trailing JSON yields a non-EOF decode error.
		decoder := json.NewDecoder(bytes.NewReader([]byte(`123 abc`)))
		var v int
		if err := decoder.Decode(&v); err != nil {
			t.Fatalf("decode first: %v", err)
		}
		err := rejectTrailingClientMutationJSON(decoder)
		if err == nil {
			t.Fatal("expected error for trailing invalid data")
		}
		// io.ErrUnexpectedEOF or similar should be wrapped, not nil.
		if errors.Is(err, io.EOF) {
			t.Fatalf("expected non-EOF error, got %v", err)
		}
	})
}

// TestClientMutationRejectionUnmarshalJSON covers the rejection unmarshal paths.
func TestClientMutationRejectionUnmarshalJSON(t *testing.T) {
	t.Parallel()
	t.Run("valid", func(t *testing.T) {
		data := `{"code":42,"message":"no","data":{"evener_error_info":"invalidParams","client_mutation_id":"m1","mutation_outcome":"notAccepted","retry_disposition":"automatic","cause":"because"}}`
		var r clientMutationRejection
		if err := json.Unmarshal([]byte(data), &r); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if r.Code != 42 || r.Message != "no" || r.Data.ClientMutationID != "m1" {
			t.Fatalf("unmarshaled rejection = %#v", r)
		}
	})
	t.Run("unknown field rejected", func(t *testing.T) {
		data := `{"code":1,"message":"no","data":{},"unknown":1}`
		var r clientMutationRejection
		if err := json.Unmarshal([]byte(data), &r); err == nil {
			t.Fatal("expected error for unknown field")
		}
	})
	t.Run("trailing data rejected", func(t *testing.T) {
		data := `{"code":1,"message":"no","data":{}}{}`
		var r clientMutationRejection
		if err := json.Unmarshal([]byte(data), &r); err == nil {
			t.Fatal("expected error for trailing data")
		}
	})
	t.Run("invalid json rejected", func(t *testing.T) {
		var r clientMutationRejection
		if err := json.Unmarshal([]byte(`{not json`), &r); err == nil {
			t.Fatal("expected error for invalid json")
		}
	})
}

// TestClientMutationRejectionMarshalJSON covers the rejection marshal path.
func TestClientMutationRejectionMarshalJSON(t *testing.T) {
	t.Parallel()
	r := clientMutationRejection{
		Code:    7,
		Message: "denied",
		Data: appwire.ErrorData{
			ClientMutationID: "m1",
			Cause:            "test",
		},
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !contains(string(data), `"code":7`) || !contains(string(data), `"message":"denied"`) {
		t.Fatalf("unexpected json: %s", data)
	}
	// Round-trip.
	var r2 clientMutationRejection
	if err := json.Unmarshal(data, &r2); err != nil {
		t.Fatalf("unmarshal round-trip: %v", err)
	}
	if r2.Code != r.Code || r2.Message != r.Message || r2.Data.ClientMutationID != r.Data.ClientMutationID {
		t.Fatalf("round-trip mismatch: %#v vs %#v", r2, r)
	}
}

// TestClientMutationPendingExecutionsMarshalJSON covers the nil and non-nil marshal paths.
func TestClientMutationPendingExecutionsMarshalJSON(t *testing.T) {
	t.Parallel()
	t.Run("nil marshals to null", func(t *testing.T) {
		var pending clientMutationPendingExecutions
		data, err := json.Marshal(pending)
		if err != nil {
			t.Fatalf("marshal nil: %v", err)
		}
		if string(data) != "null" {
			t.Fatalf("expected null, got %s", data)
		}
	})
	t.Run("non-nil marshals map", func(t *testing.T) {
		pending := clientMutationPendingExecutions{
			"m1": appwire.PendingMutation{
				ClientMutationID: "m1",
				Method:           "turn/start",
				ExecutionState:   "pending",
				ProjectionState:  appwire.MutationProjectionPending,
			},
		}
		data, err := json.Marshal(pending)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !contains(string(data), `"client_mutation_id":"m1"`) {
			t.Fatalf("expected m1 in json: %s", data)
		}
	})
}

// TestClientMutationPendingExecutionsUnmarshalJSON covers the unmarshal paths.
func TestClientMutationPendingExecutionsUnmarshalJSON(t *testing.T) {
	t.Parallel()
	t.Run("null yields nil", func(t *testing.T) {
		var pending clientMutationPendingExecutions
		if err := json.Unmarshal([]byte(`null`), &pending); err != nil {
			t.Fatalf("unmarshal null: %v", err)
		}
		if pending != nil {
			t.Fatalf("expected nil, got %#v", pending)
		}
	})
	t.Run("valid map", func(t *testing.T) {
		data := `{"m1":{"client_mutation_id":"m1","method":"turn/start","execution_state":"pending","projection_state":"pending"}}`
		var pending clientMutationPendingExecutions
		if err := json.Unmarshal([]byte(data), &pending); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(pending) != 1 || pending["m1"].Method != "turn/start" {
			t.Fatalf("unexpected pending: %#v", pending)
		}
	})
	t.Run("invalid json rejected", func(t *testing.T) {
		var pending clientMutationPendingExecutions
		if err := json.Unmarshal([]byte(`{not json`), &pending); err == nil {
			t.Fatal("expected error for invalid json")
		}
	})
	t.Run("entry unknown field rejected", func(t *testing.T) {
		data := `{"m1":{"client_mutation_id":"m1","method":"turn/start","execution_state":"pending","projection_state":"pending","unknown":1}}`
		var pending clientMutationPendingExecutions
		if err := json.Unmarshal([]byte(data), &pending); err == nil {
			t.Fatal("expected error for unknown field in entry")
		}
	})
	t.Run("entry invalid json rejected", func(t *testing.T) {
		data := `{"m1":{not json}`
		var pending clientMutationPendingExecutions
		if err := json.Unmarshal([]byte(data), &pending); err == nil {
			t.Fatal("expected error for invalid entry json")
		}
	})
}

// TestForgetRunningTurnNoOneOwns covers the forgetRunningTurnNoOneOwns helper.
func TestForgetRunningTurnNoOneOwns(t *testing.T) {
	t.Parallel()
	t.Run("empty active turn is noop", func(t *testing.T) {
		s := newEmptyClientMutationSnapshot("s1")
		forgetRunningTurnNoOneOwns(&s)
		if s.ActiveTurnID != "" {
			t.Fatalf("expected empty active turn")
		}
	})
	t.Run("owned turn is kept", func(t *testing.T) {
		s := newEmptyClientMutationSnapshot("s1")
		s.ActiveTurnID = "turn-1"
		s.PendingExecutions["m1"] = appwire.PendingMutation{
			ClientMutationID: "m1",
			TurnID:           "turn-1",
			Method:           "turn/start",
			ExecutionState:   "pending",
			ProjectionState:  appwire.MutationProjectionPending,
		}
		forgetRunningTurnNoOneOwns(&s)
		if s.ActiveTurnID != "turn-1" {
			t.Fatalf("expected owned turn kept, got %q", s.ActiveTurnID)
		}
	})
	t.Run("unowned turn is dropped", func(t *testing.T) {
		s := newEmptyClientMutationSnapshot("s1")
		s.ActiveTurnID = "turn-1"
		s.PendingExecutions["m1"] = appwire.PendingMutation{
			ClientMutationID: "m1",
			TurnID:           "turn-other",
			Method:           "turn/start",
			ExecutionState:   "pending",
			ProjectionState:  appwire.MutationProjectionPending,
		}
		forgetRunningTurnNoOneOwns(&s)
		if s.ActiveTurnID != "" {
			t.Fatalf("expected unowned turn dropped, got %q", s.ActiveTurnID)
		}
	})
}

// TestClientMutationFilePath covers the path constructor.
func TestClientMutationFilePath(t *testing.T) {
	t.Parallel()
	got := clientMutationFilePath("/state", "sess-1")
	want := "/state/mutations/sess-1.json"
	if got != want {
		t.Fatalf("clientMutationFilePath = %q, want %q", got, want)
	}
}
