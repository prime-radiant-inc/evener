package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// addDrainChild registers a live direct child session under root.
func addDrainChild(t *testing.T, root *Session) *Session {
	t.Helper()
	child := newSession(t)
	root.subagents.mu.Lock()
	root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child})
	root.subagents.mu.Unlock()
	return child
}

// stopGateChild records that root's delegate for child was stopped by its
// parent, which is what makes the drain treat child as stop-gated.
func stopGateChild(t *testing.T, root, child *Session) {
	t.Helper()
	const delegateID = "dlg_drain_stop_gate"
	started := agenttest.ClockStart().Add(-time.Second)
	descriptor := stableToolDescriptor(root, delegateID, "")
	descriptor.ChildSessionID = child.ID()
	lease := delegateLease{delegateID: delegateID, generation: 1}
	packet := delegateStoppedTerminalPacket()
	root.delegateController.mu.Lock()
	defer root.delegateController.mu.Unlock()
	if _, err := root.delegateController.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: delegateID, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent(delegateID, lease.generation, delegatestore.TriggerInitial, started),
		delegatestore.Event{Kind: delegatestore.EventDelegateSubtreeStopRequested, DelegateID: delegateID, SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: delegateID}},
		delegateRunFinishedEvent(lease, delegatestore.OutcomeStopped, delegatestore.DispositionTerminalError, "stopped_by_parent", agenttest.ClockStart(), delegateDeliveryID(delegateID, lease.generation), &packet),
	); err != nil {
		t.Fatal(err)
	}
}

// neverProcess fails the test if the drain runs a notification turn.
func neverProcess(t *testing.T) func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
	return func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		t.Error("drain ran a notification turn")
		return "", nil
	}
}

// Notifying the drain twice before it looks leaves a single queued wake, and a
// notify after it was consumed queues a new one.
func TestDrainWakeCoalescesNotifications(t *testing.T) {
	t.Parallel()
	wake, notify := newDrainWake()
	notify()
	notify()
	if !takeDrainWake(wake) {
		t.Fatal("notify queued no wake")
	}
	if takeDrainWake(wake) {
		t.Fatal("two notifies queued two wakes")
	}
	notify()
	if !takeDrainWake(wake) {
		t.Fatal("notify after the wake was consumed queued no wake")
	}
}

// waitDrainWake says which rail released it, so the drain can carry a consumed
// wake forward, and surfaces cancellation.
func TestWaitDrainWakeReportsWhatReleasedTheWait(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	queuedWake := func() chan struct{} {
		wake := make(chan struct{}, 1)
		wake <- struct{}{}
		return wake
	}
	queuedRecheck := func() chan time.Time {
		recheck := make(chan time.Time, 1)
		recheck <- agenttest.ClockStart()
		return recheck
	}
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		wake      chan struct{}
		recheck   chan time.Time
		wantWoke  bool
		wantError error
	}{
		{name: "wake", ctx: context.Background(), wake: queuedWake(), recheck: make(chan time.Time), wantWoke: true},
		{name: "recheck", ctx: context.Background(), wake: make(chan struct{}), recheck: queuedRecheck()},
		{name: "cancelled", ctx: cancelled, wake: make(chan struct{}), recheck: make(chan time.Time), wantError: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			woke, err := waitDrainWake(tc.ctx, tc.wake, tc.recheck)
			if woke != tc.wantWoke || !errors.Is(err, tc.wantError) {
				t.Fatalf("waitDrainWake = (%v, %v), want (%v, %v)", woke, err, tc.wantWoke, tc.wantError)
			}
		})
	}
}

// A child whose job store cannot be read is reported as an error, not as
// having no outstanding work.
func TestDrainTreeHasOutstandingWorkReturnsChildStoreFault(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := addDrainChild(t, root)
	if err := child.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	outstanding, err := root.treeHasOutstandingWork()
	if outstanding || !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("treeHasOutstandingWork = (%v, %v), want (false, ErrStoreClosed)", outstanding, err)
	}
}

// The drain neither returns quiescent nor spins when its own job store cannot
// be read: it ends with the store's error, with or without the real kick.
func TestDrainJobTreeReturnsStoreFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drain func(*testing.T, *Session) (string, error)
	}{
		{name: "outstanding_scan", drain: func(t *testing.T, s *Session) (string, error) {
			return s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, neverProcess(t))
		}},
		{name: "default_kick", drain: func(_ *testing.T, s *Session) (string, error) {
			return s.drainJobTreeWith(context.Background(), make(chan time.Time), s.kickDriveTree, s.ProcessInputKind)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if err := s.jobManager.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			result, err := tc.drain(t, s)
			if result != "" || !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("drain = (%q, %v), want (empty, ErrStoreClosed)", result, err)
			}
		})
	}
}

// A kick failure ends the drain with that failure before any notification turn.
func TestDrainJobTreeReturnsKickFault(t *testing.T) {
	t.Parallel()
	want := errors.New("kick fault")
	s := newSession(t)
	result, err := s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return want }, neverProcess(t))
	if result != "" || !errors.Is(err, want) {
		t.Fatalf("drain = (%q, %v), want (empty, the kick fault)", result, err)
	}
}

// A failed notification turn ends the drain with that failure.
func TestDrainJobTreeReturnsNotificationTurnFault(t *testing.T) {
	t.Parallel()
	want := errors.New("turn fault")
	s := newSession(t)
	s.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch})
	turns := 0
	result, err := s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil },
		func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
			turns++
			return "", want
		})
	if result != "" || !errors.Is(err, want) || turns != 1 {
		t.Fatalf("drain = (%q, %v) after %d turns, want (empty, the turn fault) after 1", result, err, turns)
	}
}

// The kick reaches this session and every live child, and a failure at either
// level is returned.
func TestDrainKickDriveTreeVisitsEveryLevelAndReturnsItsFaults(t *testing.T) {
	t.Parallel()
	want := errors.New("kick fault")
	root := newSession(t)
	child := addDrainChild(t, root)

	var visited []*Session
	if err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
		visited = append(visited, s)
		return nil
	}); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(visited) != 2 || visited[0] != root || visited[1] != child {
		t.Fatalf("kicked sessions = %v, want root then child", visited)
	}

	for name, failing := range map[string]*Session{"root": root, "child": child} {
		err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
			if s == failing {
				return want
			}
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("%s kick fault = %v, want the fault", name, err)
		}
	}
}

// A child its parent stopped is never driven and never holds the drain open,
// even while it has attention queued.
func TestDrainStopGatedChildIsNeitherKickedNorOutstanding(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := addDrainChild(t, root)
	stopGateChild(t, root, child)
	child.enqueueJobNotification(delivery.JobNotification{JobID: "gated-attention"})

	if err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
		if s == child {
			t.Error("kick drove the stop-gated child")
		}
		return nil
	}); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if outstanding, err := root.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("treeHasOutstandingWork = (%v, %v), want (false, nil)", outstanding, err)
	}
	if live, err := root.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("subtreeHasLiveComponent = (%v, %v), want (false, nil)", live, err)
	}
}

// A session that is being retired refuses the kick's delivery flush, and that
// refusal ends the kick before anything is driven.
func TestDrainKickReturnsRetirementRefusalWithoutDriving(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	retirement, err := NewRetirementController(0, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	retirement.mu.Lock()
	retirement.phase = "retiring"
	retirement.mu.Unlock()
	root.retirementController.Store(retirement)

	driven := false
	err = root.kickDriveTreeWith(context.Background(), func(*Session, context.Context) error {
		driven = true
		return nil
	})
	if !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("kick = %v, want ErrRetirementUnavailable", err)
	}
	if driven {
		t.Fatal("kick drove the session after its flush was refused")
	}
}
