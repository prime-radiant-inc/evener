package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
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
	if err := f.sourceJM.closeRuntimeState(context.Background()); err != nil {
		t.Fatal(err)
	}
	journal, err := f.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if jobstore.FoldWatches(journal)[head.Key.WatchID].Active || len(jobstore.FoldWatchSends(journal).Pending) != 1 {
		t.Fatal("registration or delivery changed across durable handoff")
	}
}

func TestDelegateWatch_RunFinishEndsSilentRegistration(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	lease := delegateLease{delegateID: cfg.sourceDelegateID, generation: cfg.sourceGeneration}
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plans.deliveries) != 1 {
		t.Fatalf("ordinary result plans = %d", len(plans.deliveries))
	}
	journal, err := f.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	w := jobstore.FoldWatches(journal)[cfg.watchID]
	if w == nil || w.Active || w.Generation != cfg.generation || w.EndReason != "auto_removed_terminal" {
		t.Fatalf("registration after finish = %+v", w)
	}
	sends := jobstore.FoldWatchSends(journal)
	if len(sends.Pending) != 1 {
		t.Fatalf("pending before ordinary result = %+v", sends.Pending)
	}
	for key, send := range sends.Pending {
		if !send.EndNotice || key.WatchID != w.WatchID || key.WatchGeneration != w.Generation ||
			send.SourceDelegateID != lease.delegateID || send.SourceDelegateGeneration != lease.generation ||
			send.ReceiverSessionID != f.root.ID() || send.ReceiverDelegateID != "" {
			t.Fatalf("end notice = %+v", send)
		}
	}
	notice := f.requireOnePending(t).state
	f.root.state = SessionProcessing
	if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil || !deferred {
		t.Fatalf("deferred = %t, err = %v", deferred, err)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := countAttentionEntries(t, f.rootTranscriptPath, watch.StableAttentionID(notice)); got != 0 {
		t.Fatalf("notice preceded result: %d entries", got)
	}
	if err := f.sourceJM.closeRuntimeState(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.sourceJM.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	f.root.state = SessionIdle
	if err := f.root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatal(err)
	}
	retirement := retirementEvidenceController(t, f.root)
	assertRetirementEvidenceBlocked(t, retirement, "delegate")
	for range 2 {
		if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
	if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(notice) {
		t.Fatalf("receiver attention after source exit = %+v", entries)
	}
}

func TestDelegateWatch_RunFinishRepairAfterRuntimeLoss(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	seedBootstrapControllerJournal(t, f)
	if err := f.root.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	if err := f.sourceJM.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		root := &Session{id: f.root.ID(), stateDir: f.controller.stateDir, state: SessionIdle}
		if err := root.bootstrapDelegateResources(); err != nil {
			t.Fatal(err)
		}
		if err := root.delegateController.store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.controller.withDelegateWatchSource(cfg.sourceDelegateID, func(jm *jobManager) error {
		journal, err := jm.store.LoadEvents()
		if err != nil {
			return err
		}
		w := jobstore.FoldWatches(journal)[cfg.watchID]
		if w == nil || w.Active || w.EndReason != "auto_removed_terminal" {
			t.Fatalf("registration after restart = %+v", w)
		}
		var notices int
		for _, event := range journal {
			if event.Kind == jobstore.EventWatchSendPending && event.WatchSend.EndNotice && event.WatchSend.Key.WatchID == cfg.watchID {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("notices after repeated bootstrap = %d", notices)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
