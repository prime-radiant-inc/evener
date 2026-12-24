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

// Closing a session completes one stop per root delegate. Each completion must
// reach only the delegates that stop covered and the deliveries they own, or
// closing and every later replay cost the square of the delegate count.
func TestStopCompletionCopiesOnlyTheDelegatesItSettles(t *testing.T) {
	before := applyEvents(t,
		createdEvent("dlg_bystander", ""),
		startedEvent("dlg_bystander", 1, TriggerInitial),
		preparedEvent("dlg_bystander", 1, reportedPacket("kept")),
		finishedEvent("dlg_bystander", 1, OutcomeCompleted, DispositionReported, "dlg_bystander/delivery/1", nil),
		createdEvent("dlg_stopped", ""),
		stopRequestedEvent("dlg_stopped"),
	)
	// A delivery can outlive its delegate's place in the stopped subtree.
	owned := before["dlg_bystander"].PendingDeliveries[0]
	owned.DeliveryID, owned.OwnerDelegateID = "dlg_holder/delivery/1", "dlg_stopped"
	holder := cloneAggregate(before["dlg_bystander"])
	holder.PendingDeliveries = append(holder.PendingDeliveries, owned)
	before["dlg_holder"] = holder

	after, err := shareState(before)
	if err != nil {
		t.Fatal(err)
	}
	completed := Event{Kind: EventDelegateSubtreeStopCompleted, DelegateID: "dlg_stopped", SubtreeStopCompleted: &SubtreeStopCompleted{RequestSeq: before["dlg_stopped"].PendingStopSeq}}
	if err := Apply(after, completed); err != nil {
		t.Fatal(err)
	}

	if after["dlg_bystander"] != before["dlg_bystander"] {
		t.Error("the completion copied a delegate the stop does not reach")
	}
	if got := after["dlg_bystander"].PendingDeliveries; len(got) != 1 {
		t.Errorf("bystander deliveries = %+v, want its own kept", got)
	}
	if after["dlg_stopped"].PendingStopSeq != 0 || before["dlg_stopped"].PendingStopSeq == 0 {
		t.Error("the stop was not settled in the new state alone")
	}
	if got := after["dlg_holder"].PendingDeliveries; len(got) != 1 || got[0].OwnerDelegateID == "dlg_stopped" || len(holder.PendingDeliveries) != 2 {
		t.Errorf("holder deliveries = %+v, want the stopped owner's gone from the new state alone", got)
	}
}
