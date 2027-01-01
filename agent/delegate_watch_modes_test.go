package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/internal/testwait"
)

func TestDelegateWatch_FinishModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		disposition delegatestore.RunDisposition
		emit        bool
		every       int
		wantNotice  bool
	}{
		{"reported/frame", delegatestore.DispositionReported, true, 1, false},
		{"reported/silent", delegatestore.DispositionReported, false, 1, true},
		{"reported/suppressed", delegatestore.DispositionReported, true, 2, true},
		{"failed/frame", delegatestore.DispositionTerminalError, true, 1, false},
		{"failed/silent", delegatestore.DispositionTerminalError, false, 1, true},
		{"quiet/frame", delegatestore.DispositionCompletedNoAction, true, 1, false},
		{"quiet/silent", delegatestore.DispositionCompletedNoAction, false, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *stableWatchRuntimeFixture
			if tc.disposition == delegatestore.DispositionCompletedNoAction {
				c, path := newControllerWithIdleDelegate(t, "dlg_source")
				startDelegateAttentionEvidenceGeneration(t, c, "dlg_source")
				f = bindStableWatchRuntime(t, nil, c, path)
			} else {
				f = newStableWatchRuntimeBase(t, nil)
			}
			_, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
				"operation": "create", "source": "dlg_source", "events": []any{"assistant.tool"}, "every": tc.every,
			}, 4096)
			if err != nil {
				t.Fatal(err)
			}
			cfg := f.onlyWatchConfig(t)
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			if tc.emit {
				onSessionEventKD(f.sourceJM, events.EventToolCallEnd, events.ToolCallEndData{ToolName: "read_file"})
				if _, err := f.sourceJM.drainWatchSends(""); err != nil {
					t.Fatal(err)
				}
			}

			var plans delegateMutationPlans
			switch tc.disposition {
			case delegatestore.DispositionReported:
				packet := delegateControllerReportedPacket("result")
				if continued, _, err := f.controller.prepareSettlementForTest(lease, &packet); err != nil || continued {
					t.Fatalf("prepare reported result: continued=%t err=%v", continued, err)
				}
				plans, err = f.controller.FinishGeneration(lease, delegateFinish{})
			case delegatestore.DispositionTerminalError:
				plans, err = f.controller.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "provider_failed"})
			case delegatestore.DispositionCompletedNoAction:
				plans, err = finishQuietWatchRun(t, f.controller, lease)
			}
			if err != nil {
				t.Fatal(err)
			}
			finish := latestDelegateControllerRunFinished(t, f.controller, lease.delegateID)
			if finish.Disposition != tc.disposition {
				t.Fatalf("disposition = %s, want %s", finish.Disposition, tc.disposition)
			}
			var want []string
			if tc.disposition != delegatestore.DispositionCompletedNoAction {
				want = append(want, delegateAttentionID(finish.DeliveryID))
			}
			got := drainWatchRunAttention(t, f, plans, len(want))
			clears := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchCleared)
			if len(clears) != 1 || clears[0].WatchID != cfg.watchID || clears[0].Watch.Generation != cfg.generation {
				t.Fatalf("watch clears = %+v", clears)
			}
			sends := storedWatchSendEvents(t, f.sourceJM, jobstore.EventWatchSendDelivered)
			if len(sends) != 1 {
				t.Fatalf("watch deliveries = %d, want 1", len(sends))
			}
			send := sends[0].WatchSend
			if send.EndNotice != tc.wantNotice || send.Key.WatchID != cfg.watchID || send.Key.WatchGeneration != cfg.generation {
				t.Fatalf("unexpected delivery: %+v", send)
			}
			id := watch.StableAttentionID(*send)
			if tc.wantNotice {
				want = append(want, id)
			} else {
				want = append([]string{id}, want...)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("receiver attention = %v, want %v", got, want)
			}
		})
	}
}

func finishQuietWatchRun(t *testing.T, c *delegateTreeController, lease delegateLease) (delegateMutationPlans, error) {
	t.Helper()
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || !recorded {
		t.Fatalf("record no action: recorded=%t err=%v", recorded, err)
	}
	claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continued {
		t.Fatalf("begin finalization: continued=%t err=%v", continued, err)
	}
	testwait.Receive(t, "quiet finalization", claim.ready)
	if prepared, err := c.prepareNoAction(claim, delegateFinishFromRun(delegateTerminalRunInputs{})); err != nil || !prepared {
		t.Fatalf("prepare no action: prepared=%t err=%v", prepared, err)
	}
	return c.FinishNoAction(claim, "")
}

func TestDelegateWatch_FinishFailedStartOnlyReportsFailure(t *testing.T) {
	t.Parallel()
	c, path := newControllerWithIdleDelegate(t, "dlg_source")
	started := commitDelegateControllerStart(t, c, "dlg_source")
	f := bindStableWatchRuntime(t, nil, c, path)
	// A committed start cannot promise an end notice before it becomes ready.
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": "dlg_source", "events": []any{"assistant.tool"},
	}, 4096); err == nil {
		t.Fatal("watch accepted before input admission")
	}
	plans, _, err := c.FailCommittedStart(started.lease, delegateFinish{}, "construction_failed", nil)
	if err != nil {
		t.Fatal(err)
	}
	finish := latestDelegateControllerRunFinished(t, c, started.lease.delegateID)
	got := drainWatchRunAttention(t, f, plans, 1)
	if finish.Outcome.Status != delegatestore.OutcomeFailed || !slices.Equal(got, []string{delegateAttentionID(finish.DeliveryID)}) {
		t.Fatalf("outcome = %s, receiver attention = %v", finish.Outcome.Status, got)
	}
}

func drainWatchRunAttention(t *testing.T, f *stableWatchRuntimeFixture, plans delegateMutationPlans, wantPackets int) []string {
	t.Helper()
	if len(plans.deliveries) != wantPackets {
		t.Fatalf("ordinary packets = %d, want %d", len(plans.deliveries), wantPackets)
	}
	for _, plan := range plans.deliveries {
		if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plan); err != nil || deferred {
			t.Fatalf("deliver packet: deferred=%t err=%v", deferred, err)
		}
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range readAttentionTranscriptEntries(t, f.rootTranscriptPath) {
		ids = append(ids, e.Turn.AttentionID)
	}
	return ids
}
