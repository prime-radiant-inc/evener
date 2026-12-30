package mutationstore

import "testing"

// TestNewClientMutationRequest covers all branches of NewRequest.
func TestNewClientMutationRequest(t *testing.T) {
	t.Parallel()
	// Empty method -> error.
	_, err := NewRequest("", "id_1", nil)
	if err == nil {
		t.Fatal("empty method should error")
	}
	// Empty ID -> error.
	_, err = NewRequest("turn/start", "", nil)
	if err == nil {
		t.Fatal("empty ID should error")
	}
	// Valid request with nil payload.
	req, err := NewRequest("turn/start", "id_1", nil)
	if err != nil {
		t.Fatalf("valid request: %v", err)
	}
	if req.ClientMutationID != "id_1" || req.Method != "turn/start" {
		t.Fatalf("request = %+v", req)
	}
	if req.PayloadHash == "" {
		t.Fatal("payload hash should not be empty")
	}
	// Valid request with a payload.
	req, err = NewRequest("turn/steer", "id_2", map[string]any{"key": "value"})
	if err != nil {
		t.Fatalf("valid request with payload: %v", err)
	}
	if len(req.Payload) == 0 {
		t.Fatal("payload should not be empty")
	}
	// Same payload should produce same hash.
	req2, _ := NewRequest("turn/steer", "id_3", map[string]any{"key": "value"})
	if req.PayloadHash != req2.PayloadHash {
		t.Fatal("same payload should produce same hash")
	}
	// Unmarshalable payload (channel) -> error.
	_, err = NewRequest("turn/start", "id_4", make(chan int))
	if err == nil {
		t.Fatal("unmarshalable payload should error")
	}
}
