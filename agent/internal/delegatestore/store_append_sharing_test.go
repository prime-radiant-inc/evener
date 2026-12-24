package delegatestore

import (
	"path/filepath"
	"testing"
)

// An append reaches only the delegates its events name, so the accepted state
// shares every other aggregate with the supplied one instead of copying a tree
// of delegates and their terminal packets for each event. The delegates an
// event does reach are copied: the supplied state still describes the journal
// before the append.
func TestStoreAppendCopiesOnlyTheDelegatesItTouches(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "delegates.jsonl"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	_, before, err := store.AppendBatch(State{}, []Event{createdEvent("dlg_touched", ""), createdEvent("dlg_untouched", "")})
	if err != nil {
		t.Fatalf("AppendBatch created: %v", err)
	}

	_, after, err := store.Append(before, startedEvent("dlg_touched", 1, TriggerInitial))
	if err != nil {
		t.Fatalf("Append started: %v", err)
	}

	if after["dlg_untouched"] != before["dlg_untouched"] {
		t.Error("the append copied a delegate its event does not reach")
	}
	if after["dlg_touched"] == before["dlg_touched"] || before["dlg_touched"].CurrentRunOpen || !after["dlg_touched"].CurrentRunOpen {
		t.Errorf("supplied run open = %v, accepted run open = %v; want the supplied state left at its own point in the journal",
			before["dlg_touched"].CurrentRunOpen, after["dlg_touched"].CurrentRunOpen)
	}
	delete(after, "dlg_untouched")
	if before["dlg_untouched"] == nil {
		t.Error("removing a delegate from the accepted state removed it from the supplied state")
	}
}
