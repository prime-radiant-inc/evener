package agent

import (
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

func TestDelegateWatch_SendDuringHandoffRetry(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	clk := agenttest.NewFakeClock()
	f.root.clock = clk
	failAppendN(f.sourceJM, jobstore.EventWatchSendPending, 1)
	lease := leaseForRun("dlg_source", 1)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil || len(plans.deliveries) != 1 {
		t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
	}
	reportFinalizeTailDone(t, f.controller, lease, f.source)
	// The root can't drain its own notifications until this send returns.
	updateSessionTestConfig(f.root, func(cfg *testConfig) {
		cfg.delegateSendAwaitingFinalization = func() {
			clk.Advance(backoff.InitialDelay)
			clk.Drain()
			clk.Advance(delegateFinalizationWaitCeiling)
			clk.Drain()
		}
	})
	reservation, err := f.root.reserveStartAfterFinalization(t.Context(), rootDelegateActor(f.root.ID()), lease.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.controller.AbortStart(reservation); err != nil {
		t.Fatal(err)
	}
	log := loadJobStoreEvents(t, f.sourceJM)
	if len(log) != 3 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice || log[2].Kind != jobstore.EventWatchCleared {
		t.Fatalf("journal at admission = %+v", log)
	}
	if entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath); len(entries) != 0 {
		t.Fatalf("premature attention = %+v", entries)
	}
	plan := plans.deliveries[0]
	if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
		t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
	if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plan.deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(*log[1].WatchSend) {
		t.Fatalf("attention after drain = %+v", entries)
	}
}

func TestDelegateWatch_RunEndMissingReceiverTranscript(t *testing.T) {
	t.Parallel()
	for _, cut := range []string{"outcome", "pending"} {
		t.Run(cut, func(t *testing.T) {
			f := newStableWatchRuntimeBase(t, nil)
			f.root.clock = agenttest.NewFakeClock()
			c := f.controller
			created := delegateControllerCreatedEvent("dlg_receiver", "dlg_source")
			desc := &created.Created.Descriptor
			desc.ResolvedModel, desc.ResolvedProfileID = "test-model", "test-profile"
			writeRawSessionMeta(t, schema.SessionMetaPath(c.stateDir, desc.ChildSessionID), schema.SessionMeta{ID: desc.ChildSessionID})
			c.mu.Lock()
			_, err := c.appendLocked(created)
			c.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			receiver := &Session{id: desc.ChildSessionID, owningDelegateID: created.DelegateID, delegateController: c}
			lease := leaseForRun("dlg_source", 1)
			binding := delegateWatchSourceBinding{runtime: f.source, lease: &lease}
			if _, err := receiver.configureStableWatchOnSource("parent", binding, requireDelegateWatchArgs(t)); err != nil {
				t.Fatal(err)
			}
			if cut == "outcome" {
				failAppendN(f.sourceJM, jobstore.EventWatchSendPending, 1)
			}
			plans, err := c.FinishGeneration(lease, delegateFinish{})
			if err != nil || len(plans.deliveries) != 1 {
				t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
			}
			plan := plans.deliveries[0]
			if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
				t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
			}
			f.bootstrapTwice(t)
			entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
			if len(entries) != 1 || entries[0].Turn.AttentionID != delegateAttentionID(plan.deliveryID) {
				t.Fatalf("root attention = %+v", entries)
			}
			log := loadJobStoreEvents(t, f.sourceJM)
			if len(log) != 4 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice ||
				log[1].WatchSend.ReceiverSessionID != receiver.ID() || !exactWatchSendEvent(log[3], jobstore.EventWatchSendDropped, *log[1].WatchSend) ||
				log[3].WatchSend.DiagnosticReason == "" || len(jobstore.FoldWatchSends(log).Pending) != 0 {
				t.Fatalf("missing receiver settlement = %+v", log)
			}
		})
	}
}

func TestDelegateWatch_RunEndJournalCuts(t *testing.T) {
	t.Parallel()
	for _, cut := range []struct {
		name      string
		fail      jobstore.EventKind
		rows      int
		published bool
	}{
		{"outcome", jobstore.EventWatchSendPending, 1, false},
		{"pending", jobstore.EventWatchCleared, 2, false},
		{"clear", "", 3, false},
		{"receiver_sync", jobstore.EventWatchSendDelivered, 3, true},
		{"ack", "", 4, true},
	} {
		t.Run(cut.name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			f.root.clock = agenttest.NewFakeClock() // Hold retries at the cut.
			cfg := f.onlyWatchConfig(t)
			key := jobstore.WatchSendKey{
				VisibleSessionID: f.source.ID(), WatchID: cfg.watchID, WatchGeneration: cfg.generation,
				WatchTarget: "self", ResolvedWatchedIdentity: cfg.sourceDelegateID, ResolvedSendTo: cfg.send.To,
			}
			if cut.fail == jobstore.EventWatchCleared {
				failWatchClearedAppends(f.sourceJM, errors.New("interrupt clear"))
			} else if cut.fail != "" {
				failAppendN(f.sourceJM, cut.fail, 1)
			}
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
			if err != nil || len(plans.deliveries) != 1 {
				t.Fatalf("finish: %d deliveries, err = %v", len(plans.deliveries), err)
			}
			plan := plans.deliveries[0]
			if !cut.published {
				f.root.state = SessionProcessing
			}
			if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred == cut.published {
				t.Fatalf("accept: deferred = %t, err = %v", deferred, err)
			}
			if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := f.root.closeAttachedTranscript(); err != nil {
				t.Fatal(err)
			}
			crashJobManager(t, f.sourceJM)
			crashJobManager(t, f.rootJM)
			seedBootstrapControllerJournal(t, f)

			matchesNotice := func(send *jobstore.WatchSendState) bool {
				return send != nil && send.Key == key && send.EndNotice && send.StableReceiver &&
					send.SourceDelegateID == lease.delegateID && send.SourceDelegateGeneration == lease.generation &&
					send.ReceiverSessionID == f.root.ID() && send.ReceiverDelegateID == ""
			}
			var notice jobstore.WatchSendState
			check := func(rows int, published bool) {
				t.Helper()
				journal := loadJobStoreEvents(t, f.sourceJM)
				if len(journal) != rows || journal[0].Kind != jobstore.EventWatchRegistered {
					t.Fatalf("want %d source rows, got %+v", rows, journal)
				}
				if rows >= 2 {
					pending := journal[1].WatchSend
					if journal[1].Kind != jobstore.EventWatchSendPending || !matchesNotice(pending) || pending.DeliveryID == "" || pending.UpdateSeq != 1 {
						t.Fatalf("pending = %+v, want key %+v", pending, key)
					}
					if notice.DeliveryID != "" && pending.DeliveryID != notice.DeliveryID {
						t.Fatalf("replaced %s with %s", notice.DeliveryID, pending.DeliveryID)
					}
					notice = *pending
				}
				if rows >= 3 {
					cleared := journal[2]
					if cleared.Kind != jobstore.EventWatchCleared || cleared.WatchID != cfg.watchID || cleared.Watch == nil ||
						cleared.Watch.Generation != cfg.generation || cleared.Watch.EndReason != "auto_removed_terminal" {
						t.Fatalf("clear = %+v", cleared)
					}
				}
				if rows == 4 && (!exactWatchSendEvent(journal[3], jobstore.EventWatchSendDelivered, notice) ||
					!matchesNotice(journal[3].WatchSend) || len(jobstore.FoldWatchSends(journal).Pending) != 0) {
					t.Fatalf("settlement = %+v, want %+v", journal[3].WatchSend, notice)
				}
				var got, want []string
				for _, entry := range readAttentionTranscriptEntries(t, f.rootTranscriptPath) {
					got = append(got, entry.Turn.AttentionID)
				}
				if published {
					want = []string{delegateAttentionID(plan.deliveryID), watch.StableAttentionID(notice)}
				}
				if !slices.Equal(got, want) {
					t.Fatalf("receiver attention = %q, want %q", got, want)
				}
			}
			check(cut.rows, cut.published)
			for range 2 {
				root := &Session{id: f.root.ID(), stateDir: f.controller.stateDir, state: SessionIdle}
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatal(err)
				}
				writer, entries, err := transcript.OpenWriterForSession(f.rootTranscriptPath, root.ID())
				if err != nil {
					t.Fatal(err)
				}
				root.attachTranscript(writer, transcript.EntriesOf(entries))
				if err := root.flushPendingDelegateDeliveries(); err != nil {
					t.Fatal(err)
				}
				if err := root.drainPendingWatchSends(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := len(root.delegateController.watchRunEnds); got != 0 {
					t.Errorf("retained %d watch run owners after drain", got)
				}
				if err := root.closeAttachedTranscript(); err != nil {
					t.Fatal(err)
				}
				if err := root.delegateController.store.Close(); err != nil {
					t.Fatal(err)
				}
				check(4, true)
			}
		})
	}
}
