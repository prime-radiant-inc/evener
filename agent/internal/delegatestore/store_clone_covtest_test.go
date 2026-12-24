package delegatestore

import (
	"path/filepath"
	"strings"
	"testing"
)

// A state holding a nil aggregate is rejected before anything is written.
func TestAppendBatchRejectsNilAggregate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Pass a state with a nil aggregate, which AppendBatch must reject.
	state := State{
		"dlg_nil": nil,
	}
	_, _, err = store.AppendBatch(state, []Event{createdEvent("dlg_test", "")})
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "aggregate is nil") {
		t.Errorf("expected nil-aggregate error, got: %v", err)
	}
}
