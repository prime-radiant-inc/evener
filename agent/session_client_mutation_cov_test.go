package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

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

// TestSessionIsQuiesced covers sessionIsQuiesced.
func TestSessionIsQuiesced(t *testing.T) {
	t.Parallel()
	// Not running and no claimed turn -> quiesced.
	if !sessionIsQuiesced(false, "") {
		t.Fatal("not running with no turn should be quiesced")
	}
	// Running -> not quiesced.
	if sessionIsQuiesced(true, "") {
		t.Fatal("running should not be quiesced")
	}
	// Not running but has claimed turn -> not quiesced.
	if sessionIsQuiesced(false, "turn_1") {
		t.Fatal("has claimed turn should not be quiesced")
	}
	// Running with claimed turn -> not quiesced.
	if sessionIsQuiesced(true, "turn_1") {
		t.Fatal("running with turn should not be quiesced")
	}
	// Whitespace-only turn ID counts as empty.
	if !sessionIsQuiesced(false, "  ") {
		t.Fatal("whitespace-only turn ID should count as quiesced")
	}
}
