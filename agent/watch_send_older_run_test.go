package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// restoreSourceRuntime gives the fixture's source the job manager that a
// rebuilt runtime opens: it reads what the source still owes from the disk and
// holds none of the receipts of the runtime before it.
func (f *stableWatchRuntimeFixture) restoreSourceRuntime(t *testing.T) {
	t.Helper()
	// A runtime leaves with its receipts settled.
	for _, pending := range f.sourceJM.pendingWatchSendDeliveries(nil) {
		f.sourceJM.releaseStableWatchReceipt(pending.state.DeliveryID)
	}
	if err := f.sourceJM.closeStoreOnly(); err != nil {
		t.Fatalf("close source job manager: %v", err)
	}
	jm, err := newJobManager(f.controller.stateDir, f.source.ID(), func(jobNotification) {})
	if err != nil {
		t.Fatalf("restore source job manager: %v", err)
	}
	jm.delegateController = f.controller
	f.sourceJM, f.source.jobManager = jm, jm
	if err := jm.noticeUnrestoredWatchEnds(); err != nil {
		t.Fatalf("notice unrestored watch ends: %v", err)
	}
}

func finishDelegateControllerRun(t *testing.T, c *delegateTreeController, id string, generation uint64) {
	t.Helper()
	if _, err := c.FinishGeneration(delegateLease{delegateID: id, generation: generation}, delegateFinish{}); err != nil {
		t.Fatalf("finish run %d of %s: %v", generation, id, err)
	}
}

func startDelegateControllerRun(t *testing.T, c *delegateTreeController, id string, generation uint64) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.appendLocked(delegateControllerRunStartedEvent(id, generation, delegatestore.TriggerOwnerInput, time.Unix(200, 0).UTC())); err != nil {
		t.Fatalf("start run %d of %s: %v", generation, id, err)
	}
}

// deliveredAttentionOrder is the attention the receiver's transcript holds, in
// the order it was written.
func deliveredAttentionOrder(t *testing.T, path string) []string {
	t.Helper()
	var ids []string
	for _, entry := range readAttentionTranscriptEntries(t, path) {
		if entry.Turn.AttentionID != "" {
			ids = append(ids, entry.Turn.AttentionID)
		}
	}
	return ids
}

func TestWatchSendOwedByAnEndedRunIsDeliveredOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// fires makes the watch speak in run 1; without it, the restored
		// runtime owes the watch's end notice instead.
		fires bool
		// nextRun starts run 2 before the source's runtime is restored.
		nextRun bool
	}{
		{name: "news, source at rest", fires: true},
		{name: "news, source in its next run", fires: true, nextRun: true},
		{name: "end notice, source at rest"},
		{name: "end notice, source in its next run", nextRun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newStableWatchRuntimeFixture(t, nil)
			if tc.fires {
				onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "from run 1"})
			}
			finishDelegateControllerRun(t, fixture.controller, "dlg_source", 1)
			if tc.nextRun {
				startDelegateControllerRun(t, fixture.controller, "dlg_source", 2)
			}
			fixture.restoreSourceRuntime(t)
			owed := fixture.requireOnePending(t).state
			if owed.EndNotice == tc.fires || owed.SourceDelegateGeneration != 1 {
				t.Fatalf("owed send = end notice %t of run %d", owed.EndNotice, owed.SourceDelegateGeneration)
			}

			// The receiver drains after each of its tool rounds, and an error
			// there fails its turn: a refusal costs it a model request each time.
			for pass := range 2 {
				if _, err := fixture.root.drainJobManagerWatchSends(context.Background(), fixture.sourceJM, fixture.source.ID()); err != nil {
					t.Fatalf("drain %d: %v", pass+1, err)
				}
			}
			if got := countAttentionEntries(t, fixture.rootTranscriptPath, stableWatchAttentionID(owed)); got != 1 {
				t.Fatalf("receiver got the owed send %d times, want once", got)
			}
			if fixture.sourceJM.hasPendingWatchSends() {
				t.Fatal("source still owes a send its receiver has")
			}
			durable, err := fixture.sourceJM.store.LoadWatchSends()
			if err != nil {
				t.Fatalf("load watch sends: %v", err)
			}
			if len(durable.Pending) != 0 {
				t.Fatalf("durable pending sends = %d, want none", len(durable.Pending))
			}
		})
	}
}

func TestWatchSendsOwedByAnEarlierRunArriveInOrder(t *testing.T) {
	t.Parallel()
	fixture := newStableWatchRuntimeBase(t, nil)
	var want []string
	for i := range 8 {
		at := time.Unix(int64(100+i), 0).UTC()
		state := jobstore.WatchSendState{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        fixture.source.ID(),
				WatchID:                 fmt.Sprintf("watch_%d", i),
				WatchTarget:             runtimeMessageAliasCaller,
				ResolvedWatchedIdentity: runtimeMessageAliasCaller,
				ResolvedSendTo:          "stable_watch_receiver",
				WatchGeneration:         fmt.Sprintf("wg_%d", i),
			},
			DeliveryID:               fmt.Sprintf("wd_%d", i),
			UpdateSeq:                1,
			Frame:                    fmt.Sprintf("news %d", i),
			ReceiverSessionID:        fixture.root.ID(),
			SourceDelegateID:         "dlg_source",
			SourceDelegateGeneration: 1,
			StableReceiver:           true,
			CreatedAt:                at,
			UpdatedAt:                at,
		}
		if err := fixture.sourceJM.store.Append(jobstore.Event{
			Kind:      jobstore.EventWatchSendPending,
			TS:        at,
			WatchSend: &state,
		}); err != nil {
			t.Fatalf("save send %d: %v", i, err)
		}
		want = append(want, stableWatchAttentionID(state))
	}
	finishDelegateControllerRun(t, fixture.controller, "dlg_source", 1)
	startDelegateControllerRun(t, fixture.controller, "dlg_source", 2)
	fixture.restoreSourceRuntime(t)

	if _, err := fixture.root.drainJobManagerWatchSends(context.Background(), fixture.sourceJM, fixture.source.ID()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if got := deliveredAttentionOrder(t, fixture.rootTranscriptPath); !slices.Equal(got, want) {
		t.Fatalf("receiver's order = %v, want %v", got, want)
	}
}

func TestReplacedRunStartsNoWatchSendAndAStopHoldsWhatItOwes(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_source", "")
	finishDelegateControllerRun(t, c, "dlg_source", 1)
	startDelegateControllerRun(t, c, "dlg_source", 2)

	for _, endNotice := range []bool{false, true} {
		if _, err := c.BeginWatchEnqueue("dlg_source", 1, "", "wd_new", 1, endNotice); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("new send of a replaced run (end notice %t) = %v, want %v", endNotice, err, errDelegateStaleLease)
		}
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_source"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.AcquireWatchDelivery("dlg_source", 1, "", "wd_owed", 1); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("owed send under a stop = %v, want %v", err, errDelegateTargetBusy)
	}
}
