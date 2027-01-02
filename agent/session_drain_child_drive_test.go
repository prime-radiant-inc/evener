package agent

import (
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/llm"
)

// A parent that hands a queued child its notification turn settles the
// forwarded copy of that notice in its own store, so the same stale pending is
// not driven again.
func TestDriveChildrenSettlesTheForwardedPendingAfterAHandoff(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("child-ack") }))
	root.subagents.mu.Lock()
	root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child})
	root.subagents.mu.Unlock()
	t.Cleanup(func() {
		root.subagents.mu.Lock()
		root.subagents.children.Remove(child.ID())
		root.subagents.mu.Unlock()
		root.sendersWG.Wait()
	})
	seedForwardedChildPending(t, root.jobManager, "job_child_tail", child.ID())
	child.enqueueJobNotification(delivery.JobNotification{JobID: "job_child_tail", Status: "completed"})

	root.driveChildrenWithUndeliveredAttention()
	if state := forwardedPendingNotifyState(t, root.jobManager, "job_child_tail"); state != jobstore.NotifyDelivered {
		t.Fatalf("forwarded pending notify state = %q, want %q after the child was handed its turn", state, jobstore.NotifyDelivered)
	}
}

// The wake-edge drive leaves alone a child the drain has abandoned after its
// stop was requested, so a notice that predates the stop does not resurrect it.
func TestWakeEdgeDriveSkipsAChildTheDrainAbandoned(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_wake_edge_stopped")
	f.requestStop(t)
	f.setSubagentRunning(false)
	seedForwardedChildPending(t, f.root.jobManager, "job_child_tail", f.child.ID())
	f.child.enqueueJobNotification(delivery.JobNotification{JobID: "job_child_tail", Status: "completed"})
	sub := f.root.getSub(f.child.ID())
	if sub == nil {
		t.Fatal("child is not tracked")
	}
	drainStartedAt := f.clk.Now()
	f.clk.Advance(DrainStallTimeout)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	f.clk.Advance(DrainStallTimeout + time.Nanosecond)
	f.root.markDrainAbandonedDelegates(f.clk.Now(), drainStartedAt)
	if !f.root.childDrainAbandoned(f.child.ID()) {
		t.Fatal("precondition: the wedged delegate must be abandoned")
	}

	f.root.driveChildIfNotStopGated(sub)
	if state := forwardedPendingNotifyState(t, f.root.jobManager, "job_child_tail"); state != jobstore.NotifyPending {
		t.Fatalf("forwarded pending notify state = %q, want %q: the wake-edge drive ran a stop-gated child", state, jobstore.NotifyPending)
	}
	if got := f.child.peekNotifications(); got != 1 {
		t.Fatalf("child queued notifications = %d, want its notice left queued", got)
	}
}

// Draining a store re-tokens a caller-targeted watch send that a restart
// restored, but only for the session that owns the store. A parent scanning a
// child's store does not queue the child's caller frames on its own rail.
func TestDrainJobManagerWatchSendsRetokensOnlyTheOwnersCallerSends(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		childSessionID string
		wantTokens     int
	}{
		{"owner drains its own store", "", 1},
		{"parent scans a child's store", "child-session", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newSession(t).jobManager
			var tokens []delivery.JobNotification
			jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
				return func(n delivery.JobNotification) { tokens = append(tokens, n) }
			}})
			appendForwardedChildCallerWatchSend(t, jm, jm.SessionID(), "job_caller_watch")
			if err := jm.TestRestoreWatchSendPending(); err != nil {
				t.Fatal(err)
			}

			if _, err := jm.DrainWatchSends(tc.childSessionID); err != nil {
				t.Fatalf("drain: %v", err)
			}
			if len(tokens) != tc.wantTokens {
				t.Fatalf("queued tokens = %d, want %d", len(tokens), tc.wantTokens)
			}
		})
	}
}
