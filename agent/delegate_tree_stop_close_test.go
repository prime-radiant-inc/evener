package agent

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

func TestDelegateControllerCloseDrainProgressCoversBothWaitOrders(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*testing.T) (*delegateTreeController, *delegateStopState, func(), func())
	}{
		{
			name: "generation finish",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newDelegateControllerTestHarness(t, 2, 1)
				seedDelegateControllerIdle(t, c, "dlg_target", "")
				seedDelegateControllerRunning(t, c, "dlg_first", "dlg_target")
				seedDelegateControllerRunning(t, c, "dlg_second", "dlg_target")
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				finish := func(id string) func() {
					return func() {
						_, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{
							outcome:     delegatestore.OutcomeCompleted,
							disposition: delegatestore.DispositionCompletedNoAction,
						})
						if err != nil {
							t.Fatalf("FinishGeneration(%s): %v", id, err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, finish("dlg_first"), finish("dlg_second")
			},
		},
		{
			name: "start release",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newDelegateControllerTestHarness(t, 3, 1)
				seedDelegateControllerRunning(t, c, "dlg_target", "")
				seedDelegateControllerIdle(t, c, "dlg_first", "dlg_target")
				seedDelegateControllerIdle(t, c, "dlg_second", "dlg_target")
				lease := delegateLease{delegateID: "dlg_target", generation: 1}
				actor := delegateActor{lease: &lease}
				first, err := c.ReserveStart(actor, "dlg_first")
				if err != nil {
					t.Fatalf("ReserveStart(first): %v", err)
				}
				second, err := c.ReserveStart(actor, "dlg_second")
				if err != nil {
					t.Fatalf("ReserveStart(second): %v", err)
				}
				if _, err := c.FinishGeneration(lease, delegateFinish{
					outcome: delegatestore.OutcomeFailed,
					reason:  "test parent setup",
				}); err != nil {
					t.Fatalf("FinishGeneration(parent): %v", err)
				}
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				abort := func(reservation *delegateStartReservation) func() {
					return func() {
						if err := c.AbortStart(reservation); err != nil {
							t.Fatalf("AbortStart: %v", err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, abort(first), abort(second)
			},
		},
		{
			name: "shell finish",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newControllerWithRunningDelegate(t, "dlg_target")
				lease := delegateLease{delegateID: "dlg_target", generation: 1}
				first, err := c.BeginShellWork(lease)
				if err != nil {
					t.Fatalf("BeginShellWork(first): %v", err)
				}
				second, err := c.BeginShellWork(lease)
				if err != nil {
					t.Fatalf("BeginShellWork(second): %v", err)
				}
				if cancelNow, err := c.CommitShellWork(first, "job-first", func() {}); err != nil || cancelNow {
					t.Fatalf("CommitShellWork(first) = cancel:%t err:%v", cancelNow, err)
				}
				if cancelNow, err := c.CommitShellWork(second, "job-second", func() {}); err != nil || cancelNow {
					t.Fatalf("CommitShellWork(second) = cancel:%t err:%v", cancelNow, err)
				}
				if _, err := c.FinishGeneration(lease, delegateFinish{
					outcome: delegatestore.OutcomeFailed,
					reason:  "test parent setup",
				}); err != nil {
					t.Fatalf("FinishGeneration(parent): %v", err)
				}
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				finish := func(token delegateWorkToken, jobID string) func() {
					return func() {
						if _, err := c.ReportShellFinished(token, jobID); err != nil {
							t.Fatalf("ReportShellFinished(%s): %v", jobID, err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, finish(first, "job-first"), finish(second, "job-second")
			},
		},
		{
			name: "delivery completion",
			setup: func(t *testing.T) (*delegateTreeController, *delegateStopState, func(), func()) {
				c, _ := newControllerWithIdleDelegate(t, "dlg_target")
				seedDelegateControllerIdle(t, c, "dlg_first", "dlg_target")
				seedDelegateControllerIdle(t, c, "dlg_second", "dlg_target")
				c.mu.Lock()
				c.live["dlg_target"] = &delegateLiveState{runtime: &Session{}}
				c.mu.Unlock()
				seedDelegateControllerDelivery(t, c, "dlg_first")
				seedDelegateControllerDelivery(t, c, "dlg_second")
				plans := c.ReplayDeliveries()
				if len(plans) != 2 {
					t.Fatalf("ReplayDeliveries count = %d, want 2", len(plans))
				}
				first, admitted, err := c.BeginDelivery(plans[0])
				if err != nil || !admitted {
					t.Fatalf("BeginDelivery(first) = admitted:%t err:%v", admitted, err)
				}
				second, admitted, err := c.BeginDelivery(plans[1])
				if err != nil || !admitted {
					t.Fatalf("BeginDelivery(second) = admitted:%t err:%v", admitted, err)
				}
				result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
				if err != nil {
					t.Fatalf("StopSubtree: %v", err)
				}
				complete := func(token delegateDeliveryToken) func() {
					return func() {
						if _, err := c.CompleteDelivery(token, false); err != nil {
							t.Fatalf("CompleteDelivery: %v", err)
						}
					}
				}
				stop := c.stopForResult(result)
				return c, stop, complete(first), complete(second)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, stop, mutateBeforeWait, mutateAfterWait := test.setup(t)
			mutateBeforeWait()
			ctx := newDelegateStopWaitBarrierContext()
			result := make(chan error, 1)
			go func() { result <- c.drainStopForClose(ctx, stop) }()
			<-ctx.entered
			mutateAfterWait()
			ctx.cancel()
			if err := <-result; err != nil {
				t.Fatalf("drainStopForClose after exact progress = %v", err)
			}
			select {
			case <-stop.done:
			default:
				t.Fatal("stop did not complete after both exact drain orders")
			}
		})
	}
}

// An admitted attention start whose drive never commits or aborts must not
// spend the whole close cascade budget before the stop is even admitted. The
// pre-admission wait takes the stop-join half, leaving the bounded joins and
// teardown that follow the stop a budget of their own (issue #5957).
func TestDelegateCloseStopAdmissionWaitUsesStopJoinBudget(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	const targetID = "dlg_close_admission"
	seedDelegateControllerIdle(t, c, targetID, "")

	blocker := make(chan struct{})
	c.mu.Lock()
	c.reservations[1] = &delegateStartRecord{
		token:      1,
		delegateID: targetID,
		trigger:    delegatestore.TriggerAttention,
		done:       blocker,
	}
	c.mu.Unlock()
	defer close(blocker)

	// Mint the cascade context the way Session.Close does, rather than
	// hand-building its private budget value, so the test follows the
	// production mint if that changes.
	shortenCloseCascadeBudget(t, time.Second)
	cascade, cancel := ensureCloseBudget(context.Background())
	defer cancel()
	cascadeDeadline, ok := cascade.Deadline()
	if !ok {
		t.Fatal("ensureCloseBudget minted no deadline: the cascade budget is gone")
	}

	type observation struct {
		stopDeadline    time.Time
		cascadeDeadline time.Time
		budget          time.Duration
	}
	observed := make(chan observation, 1)
	previous := ObserveCloseStopJoinBudget
	ObserveCloseStopJoinBudget = func(stopDeadline, cascadeDeadline time.Time, budget time.Duration) {
		select {
		case observed <- observation{stopDeadline: stopDeadline, cascadeDeadline: cascadeDeadline, budget: budget}:
		default:
		}
	}
	t.Cleanup(func() { ObserveCloseStopJoinBudget = previous })

	_, _, _, err := c.stopSubtreeForClose(cascade, targetID)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close stop admission wait = %v, want the stop-join deadline", err)
	}
	select {
	case got := <-observed:
		budget := laneClosePassBudget()
		if got.budget != budget {
			t.Fatalf("observed cascade budget = %v, want %v", got.budget, budget)
		}
		if got.cascadeDeadline != cascadeDeadline {
			t.Fatalf("observed cascade deadline = %v, want the minted %v", got.cascadeDeadline, cascadeDeadline)
		}
		// As in TestCloseStopJoin_HopelessStopLeavesHalfBudget, the two
		// deadlines are minted back to back; 250ms absorbs scheduling skew
		// while still rejecting a full-budget wait (which would reserve 0).
		want := budget / 2
		reserved := got.cascadeDeadline.Sub(got.stopDeadline)
		if delta := reserved - want; delta < -250*time.Millisecond || delta > 250*time.Millisecond {
			t.Fatalf("stop admission reserves %s of a %s cascade budget; want %s within 250ms", reserved, budget, want)
		}
	default:
		t.Fatal("close stop admission waited on the full cascade context")
	}
}

func TestDelegateControllerCloseRetriesFailedStopDriver(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started, _ := commitAttachedDelegateControllerStart(t, c, "dlg_target")
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store before input failure: %v", err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return errors.New("input persistence failed") }); err == nil {
		t.Fatal("AdmitStartInput double failure returned nil")
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store for stop request: %v", err)
	}
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	stop := c.stopForResult(result)
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close store before driver recovery append: %v", err)
	}
	driver := &delegateStopDriver{done: make(chan struct{}), err: errors.New("recovery append failed")}
	close(driver.done)
	c.mu.Lock()
	stop.driver = driver
	c.stopDriver = driver
	c.mu.Unlock()
	retryStore, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store for close retry: %v", err)
	}
	t.Cleanup(func() { _ = retryStore.Close() })
	c.mu.Lock()
	c.store = retryStore
	c.mu.Unlock()

	if err := c.joinOrDrainStopForClose(context.Background(), stop); err != nil {
		t.Fatalf("joinOrDrainStopForClose did not retry failed driver: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("close retry did not complete the same pending stop")
	}
	if joined, err := c.joinStopReconcileDriver(context.Background()); !joined || err != nil {
		t.Fatalf("recovered driver remained a failed close result: joined=%t err=%v", joined, err)
	}
}

func TestDelegateControllerResumabilityAppendFailureMutatesNothing(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	before := cloneDelegateControllerState(t, c.durable)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	plans, err := c.CloseResumability(rootDelegateActor("root-session"), "dlg_target", "retired")
	if err == nil {
		t.Fatal("CloseResumability succeeded after store close")
	}
	if len(plans.updates) != 0 || !reflect.DeepEqual(c.durable, before) {
		t.Fatalf("failed resumability closure mutated state plans=%#v durable=%#v", plans, c.durable)
	}
}

func TestDelegateControllerRootCloseJoinsPendingStopWithoutSecondIdentity(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("Close did not join pending stop")
	}
	events, err := c.store.Load()
	if err == nil {
		t.Fatal("Load after Close succeeded, want closed store")
	}
	_ = events
	raw := readDelegateControllerFile(t, filepath.Join(c.stateDir, "delegate-events.jsonl"))
	if got := bytes.Count(raw, []byte(`"delegate_subtree_stop_requested"`)); got != 1 {
		t.Fatalf("stop request count = %d, want 1\n%s", got, raw)
	}
}

// TestDelegateControllerCloseWakesParkedStopReconcileDriver pins #1538: the
// process-only stop reconcile driver that StopSubtreeAndDrive launches must be
// woken when the controller closes, even when the bounded close join cannot
// wait for a stop that never completes. Before the fix the driver drained on
// context.Background() and nothing signalled it when closing was set, so a stop
// parked on delegate progress stayed parked for the life of the process once the
// store was closed.
func TestDelegateControllerCloseWakesParkedStopReconcileDriver(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.rootRuntime = &Session{delegateController: c}
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	// An attached, active generation keeps stop.active non-empty, so Reconcile
	// can never complete the stop and the driver parks on stop progress.
	commitAttachedDelegateControllerStart(t, c, "dlg_target")
	// Await the driver's own park signal rather than a wall-clock guess: a
	// driver that never parked would let the assertion below pass vacuously.
	savedWait := observeDelegateStopWait.Load()
	parked := make(chan struct{})
	var parkedOnce sync.Once
	hook := func() { parkedOnce.Do(func() { close(parked) }) }
	observeDelegateStopWait.Store(&hook)
	t.Cleanup(func() { observeDelegateStopWait.Store(savedWait) })
	_, cancelPlan, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver == nil {
		t.Fatal("StopSubtreeAndDrive started no reconcile driver")
	}
	select {
	case <-parked:
	case <-time.After(5 * time.Second):
		t.Fatal("stop reconcile driver never parked on stop progress")
	}

	// An already-expired close budget is the production shape where the bounded
	// join cannot wait for the pending stop: close gives up on the join and, once
	// the store is closed, no further progress can ever arrive for the driver.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := c.closeRuntimeTree(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("closeRuntimeTree error = %v, want the bounded join's context.DeadlineExceeded", err)
	}

	select {
	case <-driver.done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop reconcile driver was orphaned by close: driver.done never closed")
	}
}

// TestDelegateStopDrainObservesCancellationAtBusyBoundaries pins the abandon
// coverage of the driver drain's non-waiting branches: when a stop can never
// reconcile -- the requirements have gone stale, or Reconcile rejects the
// evidence as busy every pass -- an abandoned driver (driver.ctx cancelled by a
// close join timeout) must still exit rather than spin forever.
func TestDelegateStopDrainObservesCancellationAtBusyBoundaries(t *testing.T) {
	t.Run("reconcile-busy", func(t *testing.T) {
		c, _ := newControllerWithIdleDelegate(t, "dlg_target")
		stop := &delegateStopState{
			requestSeq: 42,
			targetID:   "dlg_target",
			// An empty member the durable state cannot cover makes
			// delegateStopReconcileEvidenceMatchesState reject every pass as
			// busy, so the loop can only leave by observing cancellation.
			members:  map[string]struct{}{"dlg_target": {}, "dlg_ghost": {}},
			done:     make(chan struct{}),
			progress: make(chan struct{}, 1),
		}
		c.mu.Lock()
		c.stop = stop
		c.mu.Unlock()
		t.Cleanup(func() {
			c.mu.Lock()
			if c.stop == stop {
				c.stop = nil
			}
			c.mu.Unlock()
		})
		requireDrainStopsUnderCancellation(t, c, stop)
	})

	t.Run("stale-requirements", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		// c.stop is nil, so this stop is never the current one and every pass
		// takes the stale-requirements branch.
		foreign := &delegateStopState{done: make(chan struct{}), progress: make(chan struct{}, 1)}
		requireDrainStopsUnderCancellation(t, c, foreign)
	})
}

// requireDrainStopsUnderCancellation runs the driver's drain on an
// already-cancelled context and fails unless it returns the cancellation error
// instead of spinning on a busy branch. The driver's drain passes its own
// context's Done channel as the abandon signal, exactly as runStopReconcileDriver
// does.
func requireDrainStopsUnderCancellation(t *testing.T, c *delegateTreeController, stop *delegateStopState) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- c.drainStopAbandonable(ctx, stop, nil, ctx.Done(), false) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("drainStop error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("drainStop spun on a busy boundary after its context was cancelled")
	}
}

func TestDelegateControllerRootCloseFencesAdmissionWhileReceiptDrains(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	plan := c.ReplayDeliveries()[0]
	token, admitted, err := c.BeginDelivery(plan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with outstanding receipt = %v, want canceled", err)
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target"); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("ReserveStart after close fence = %v, want busy", err)
	}
	if _, err := c.CompleteDelivery(token, false); err != nil {
		t.Fatalf("CompleteDelivery cleanup: %v", err)
	}
}

func TestDelegateControllerRootCloseDoesNotClaimRetainedDelivery(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	seedDelegateControllerDelivery(t, c, "dlg_target")
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(c.deliveryClaims) != 0 || len(c.deliveries) != 0 {
		t.Fatalf("close manufactured delivery work: claims=%#v receipts=%#v", c.deliveryClaims, c.deliveries)
	}
}

func TestDelegateControllerRootCloseInvalidatesCollectedEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	evidence := emptyDelegateReconcileEvidence(c)
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := c.Reconcile(evidence); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("pre-close evidence after close = %v, want busy", err)
	}
}

func TestDelegateControllerRootCloseReconcilesClosedRootDescendantWork(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_root", "")
	seedDelegateControllerRunning(t, c, "dlg_running", "dlg_root")
	seedDelegateControllerIdle(t, c, "dlg_delivery", "dlg_root")
	seedDelegateControllerIdle(t, c, "dlg_attention", "dlg_root")

	lease := delegateLease{delegateID: "dlg_running", generation: 1}
	workToken, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(workToken, "job-running", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	seedDelegateControllerDelivery(t, c, "dlg_delivery")
	deliveryPlans := c.ReplayDeliveries()
	if len(deliveryPlans) != 1 {
		t.Fatalf("ReplayDeliveries count = %d, want 1", len(deliveryPlans))
	}
	deliveryToken, admitted, err := c.BeginDelivery(deliveryPlans[0])
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_attention", "attention-close-closed-root")
	if _, err := c.CloseResumability(rootDelegateActor("root-session"), "dlg_root", "root retired"); err != nil {
		t.Fatalf("CloseResumability: %v", err)
	}
	if phase := c.durable["dlg_root"].Phase; phase != delegatestore.PhaseClosed {
		t.Fatalf("root phase before Close = %s, want closed", phase)
	}

	var cancellationErr error
	cancellationRan := false
	c.live["dlg_running"].binding.cancel = func() {
		if cancellationRan {
			return
		}
		cancellationRan = true
		_, finishErr := c.FinishGeneration(lease, delegateFinish{
			outcome:     delegatestore.OutcomeCompleted,
			disposition: delegatestore.DispositionCompletedNoAction,
		})
		_, shellErr := c.ReportShellFinished(workToken, "job-running")
		_, deliveryErr := c.CompleteDelivery(deliveryToken, false)
		cancellationErr = errors.Join(finishErr, shellErr, deliveryErr)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if cancellationErr != nil {
		t.Fatalf("descendant cancellation cleanup: %v", cancellationErr)
	}
	if aggregate := c.durable["dlg_running"]; aggregate.CurrentRunOpen || aggregate.PendingStopSeq != 0 {
		t.Fatalf("running descendant after Close = %#v", aggregate)
	}
	if len(c.work) != 0 || len(c.deliveries) != 0 {
		t.Fatalf("process receipts after Close: work=%#v deliveries=%#v", c.work, c.deliveries)
	}
	// Close resolves the closed root's descendant attention in delegatestore.
	// The descendant transcript keeps the rendered message and gets no marker.
	c.mu.Lock()
	_, attentionResolved := c.durable["dlg_attention"].ResolvedAttention["attention-close-closed-root"]
	pendingRows := append([]delegatestore.PendingAttention(nil), c.durable["dlg_attention"].PendingAttention...)
	c.mu.Unlock()
	if !attentionResolved || len(pendingRows) != 0 {
		t.Fatalf("attention after Close resolved=%t pending=%#v, want the journal resolution", attentionResolved, pendingRows)
	}
	raw := readDelegateControllerFile(t, filepath.Join(c.stateDir, "delegate-events.jsonl"))
	if got := bytes.Count(raw, []byte(`"delegate_subtree_stop_requested"`)); got != 1 {
		t.Fatalf("root stop request count = %d, want 1\n%s", got, raw)
	}
}
