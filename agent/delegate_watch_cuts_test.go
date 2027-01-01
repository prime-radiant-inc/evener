package agent

import (
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/transcript"
)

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
					clear := journal[2]
					if clear.Kind != jobstore.EventWatchCleared || clear.WatchID != cfg.watchID || clear.Watch == nil ||
						clear.Watch.Generation != cfg.generation || clear.Watch.EndReason != "auto_removed_terminal" {
						t.Fatalf("clear = %+v", clear)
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
