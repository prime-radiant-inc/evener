package agent

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestDelegateWatch_RunFinishPreservesOrdinaryHead(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(f.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "last"})
	head := f.requireOnePending(t).state
	lease := leaseForRun(head.SourceDelegateID, head.SourceDelegateGeneration)
	if _, err := f.controller.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatal(err)
	}
	for cfg := range f.sourceJM.watches.Values() {
		t.Fatalf("still matching %s", cfg.watchID)
	}
	if got := f.requireOnePending(t).state; got.DeliveryID != head.DeliveryID || got.UpdateSeq != head.UpdateSeq || got.EndNotice {
		t.Fatalf("changed head: %+v", got)
	}
	journal, err := f.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if jobstore.FoldWatches(journal)[head.Key.WatchID].Active || len(jobstore.FoldWatchSends(journal).Pending) != 1 {
		t.Fatal("registration or delivery changed across durable handoff")
	}
}
