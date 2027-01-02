package agent

import (
	"context"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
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

func TestDelegateWatch_StopSilentSource(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"silent", "dropped"} {
		t.Run(name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			c, jm := f.controller, f.sourceJM
			cfg := f.onlyWatchConfig(t)
			var high uint64
			if name == "dropped" {
				onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "unavailable"})
				head := f.requireOnePending(t).state
				if err := jm.dropWatchSend(head, cfg, "receiver unavailable"); err != nil {
					t.Fatal(err)
				}
				if countExactWatchSendEvents(loadJobStoreEvents(t, jm), jobstore.EventWatchSendDropped, head) != 1 {
					t.Fatal("missing drop")
				}
				high = head.UpdateSeq
			}
			if _, _, _, err := c.StopSubtree(rootDelegateActor(f.root.ID()), cfg.sourceDelegateID); err != nil {
				t.Fatal(err)
			}
			plans, err := c.FinishGeneration(leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration), delegateFinish{})
			if err != nil {
				t.Fatal(err)
			}
			if len(jobstore.FoldWatchSends(loadJobStoreEvents(t, jm)).Pending) != 0 {
				t.Fatal("issued notice before stop completed")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := c.drainStop(ctx, c.stop, f.root); err != nil {
				t.Fatal(err)
			}
			ids := drainWatchRunAttention(t, f, plans, 0)
			finish := latestDelegateControllerRunFinished(t, c, cfg.sourceDelegateID)
			sends := storedWatchSendEvents(t, jm, jobstore.EventWatchSendDelivered)
			if len(sends) != 1 || len(ids) != 2 || ids[0] != delegateAttentionID(finish.DeliveryID) {
				t.Fatalf("deliveries = %d, attention = %v, finish = %+v", len(sends), ids, finish)
			}
			notice := sends[0].WatchSend
			if !notice.EndNotice || notice.Key.WatchGeneration != cfg.generation || notice.UpdateSeq <= high || ids[1] != watch.StableAttentionID(*notice) {
				t.Fatalf("notice after cursor %d: %+v", high, notice)
			}
		})
	}
}

func TestDelegateWatch_FollowUpPreservesCoalescedHead(t *testing.T) {
	t.Parallel()
	fs := newAttentionSyncBarrierFS()
	f := newStableWatchRuntimeFixture(t, fs)
	old, head, _ := seedSupersededStableWatchAckFailure(t, f, fs)
	lease := leaseForRun(head.SourceDelegateID, head.SourceDelegateGeneration)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil {
		t.Fatal(err)
	}
	reportFinalizeTailDone(t, f.controller, lease, f.source)
	if _, _, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil {
		t.Fatal(err)
	}
	next := startHarnessDelegateGeneration(t, f.controller, rootDelegateActor(f.root.ID()), lease.delegateID, f.source)
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": lease.delegateID, "events": []any{"communicate"},
	}, 4096); err != nil {
		t.Fatal(err)
	}
	cfg := f.onlyWatchConfig(t)
	if cfg.sourceGeneration != next.generation || cfg.generation == old.Key.WatchGeneration || len(cfg.pending) != 0 {
		t.Fatalf("successor watch: %+v", cfg)
	}
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "clear", "watch_id": cfg.watchID,
	}, 4096); err != nil {
		t.Fatal(err)
	}
	if got := f.requireOnePending(t).state; got.Key != head.Key || got.UpdateSeq != head.UpdateSeq {
		t.Fatalf("successor clear changed the old head: %+v", got)
	}
	for range 2 {
		if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	log := loadJobStoreEvents(t, f.sourceJM)
	for _, frame := range []jobstore.WatchSendState{old, head} {
		if countExactWatchSendEvents(log, jobstore.EventWatchSendDelivered, frame) != 1 || countAttentionEntries(t, f.rootTranscriptPath, watch.StableAttentionID(frame)) != 1 {
			t.Fatalf("missing or repeated cursor %d: %+v", frame.UpdateSeq, log)
		}
	}
	if len(jobstore.FoldWatchSends(log).Pending) != 0 || len(f.controller.watchRunEnds) != 0 || len(stableWatchDeliveryReceiptIDs(f.controller)) != 0 {
		t.Fatal("old run still owns delivery after both acknowledgements")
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

func (f *stableWatchRuntimeFixture) bootstrapTwice(t *testing.T) {
	t.Helper()
	seedBootstrapControllerJournal(t, f)
	if err := f.root.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	if f.source.State() != SessionClosed {
		if err := f.sourceJM.closeStoreOnly(); err != nil {
			t.Fatal(err)
		}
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
}

func TestDelegateWatch_RunFinishRepairAfterRuntimeLoss(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	f.bootstrapTwice(t)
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

func TestDelegateWatch_HistoricalRunsEndSilently(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeBase(t, nil)
	lease := leaseForRun("dlg_source", 1)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil {
		t.Fatal(err)
	}
	jm := f.sourceJM
	args := requireDelegateWatchArgs(t)
	args.Target, args.SourceDelegateID, args.SourceGeneration = watch.Caller, lease.delegateID, lease.generation
	args.ReceiverSessionID, args.StableReceiver = f.root.ID(), true
	var rows []jobstore.Event
	for i := range 12 {
		cfg, err := newWatchConfig(args, jm.now(), "")
		if err != nil {
			t.Fatal(err)
		}
		reg := watchRegisteredEvent(jm, cfg)
		reg.Watch.NotifyOnRunEnd = false
		rows = append(rows, reg)
		if i < 7 {
			d := jm.watchSendSnapshot(cfg, watch.Caller, "match", events.SessionEvent{SessionID: jm.sessionID})
			state := jm.snapshotWatchSendFrame(d).pendingState(reg.Watch.SendTo)
			rows = append(rows, jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: jm.now(), WatchSend: &state},
				jobstore.Event{Kind: jobstore.EventWatchSendDelivered, TS: jm.now(), WatchSend: &state})
		}
	}
	if err := jm.store.AppendBatch(rows); err != nil {
		t.Fatal(err)
	}
	f.bootstrapTwice(t)
	log := loadJobStoreEvents(t, jm)
	registrations, sends := jobstore.FoldWatches(log), jobstore.FoldWatchSends(log)
	var silent int
	for _, w := range registrations {
		unmatched, issued, _ := sends.RunEnd(w)
		if w.Active || w.EndReason != "auto_removed_terminal" || issued {
			t.Fatalf("historical registration = %+v, issued = %v", w, issued)
		}
		if unmatched {
			silent++
		}
	}
	if len(registrations) != 12 || silent != 5 || len(sends.Pending) != 0 || len(log) != len(rows)+12 {
		t.Fatalf("watches=%d silent=%d pending=%d added=%d", len(registrations), silent, len(sends.Pending), len(log)-len(rows))
	}
	if entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath); len(entries) != 1 || entries[0].Turn.AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) {
		t.Fatalf("unexpected historical wake: %+v", entries)
	}
}

func TestDelegateWatch_RetryHandoffAfterResult(t *testing.T) {
	t.Parallel()
	for _, cut := range []struct {
		name      string
		kind      jobstore.EventKind
		committed bool
		shutdown  bool
	}{
		{name: "pending refused", kind: jobstore.EventWatchSendPending},
		{name: "shutdown before retry", kind: jobstore.EventWatchSendPending, shutdown: true},
		{name: "pending uncertain", kind: jobstore.EventWatchSendPending, committed: true},
		{name: "clear refused", kind: jobstore.EventWatchCleared},
		{name: "clear uncertain", kind: jobstore.EventWatchCleared, committed: true},
	} {
		t.Run(cut.name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			clk := agenttest.NewFakeClock()
			f.root.clock = clk
			jm, cfg := f.sourceJM, f.onlyWatchConfig(t)
			appendOne, appendMany := jm.appendEvent, jm.appendEvents
			jm.appendEvents = func(batch []jobstore.Event) error {
				if batch[0].Kind != cut.kind {
					return appendMany(batch)
				}
				if !cut.committed {
					return syscall.ENOSPC
				}
				if err := appendMany(batch); err != nil {
					return err
				}
				return syscall.EIO
			}
			jm.appendEvent = func(e jobstore.Event) error {
				return jm.appendEvents([]jobstore.Event{e})
			}
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
			if err != nil {
				t.Fatal(err)
			}
			jm.appendEvent, jm.appendEvents = appendOne, appendMany
			f.controller.mu.Lock()
			handingOff := f.controller.handingOffWatchesLocked(cfg.sourceDelegateID)
			f.controller.mu.Unlock()
			if !handingOff || f.controller.watchRunWakeOwed(f.root) {
				t.Fatal("handoff was lost or retried before backoff")
			}
			if _, _, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil {
				t.Fatal(err)
			}
			if cut.shutdown {
				f.source.cfg.ToolsOnly = true
				f.source.subagents = newSubagentManager(nil)
				f.source.stream = newEventStream(1)
				reportFinalizeTailDone(t, f.controller, lease, f.source)
				if err := f.controller.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
				f.bootstrapTwice(t)
			} else {
				clk.Advance(backoff.InitialDelay)
				clk.Drain()
				for range 3 {
					if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if receipts := stableWatchDeliveryReceiptIDs(f.controller); len(f.controller.watchRunEnds) != 0 || len(receipts) != 0 {
					t.Fatalf("handoffs=%d receipts=%v", len(f.controller.watchRunEnds), receipts)
				}
			}
			log := loadJobStoreEvents(t, jm)
			entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
			if len(log) != 4 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice || log[2].Kind != jobstore.EventWatchCleared || !exactWatchSendEvent(log[3], jobstore.EventWatchSendDelivered, *log[1].WatchSend) {
				t.Fatalf("handoff after %s: events=%d attention=%d watch=%+v", cut.name, len(log), len(entries), jobstore.FoldWatches(log)[cfg.watchID])
			}
			if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(*log[1].WatchSend) {
				t.Fatalf("receiver attention after %s = %+v", cut.name, entries)
			}
		})
	}
}
