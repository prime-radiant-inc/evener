package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision"
)

// Once the inline receipt is gone, no later pass can rediscover its warning.
// The pass must return it even if a subsequent acknowledgment fails.
func TestStopPassKeepsALostResultWarningAcrossAPermanentAckFailure(t *testing.T) {
	// dlg_target carries the unreachable inline receipt that yields the warning.
	// dlg_other carries the retryable receipt whose acknowledgment fails
	// permanently. They are separate delegates because an acknowledgment is only
	// attempted for a delegate's HEAD pending delivery, so two receipts on one
	// delegate could never let the second reach the store.
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, inline: true, otherPending: true})
	c := f.controller

	var failedID string
	c.mu.Lock()
	other := c.durable["dlg_other"]
	if other == nil || len(other.PendingDeliveries) == 0 {
		c.mu.Unlock()
		t.Fatal("fixture seeded no pending delivery for dlg_other")
	}
	c.nextToken++
	token := delegateDeliveryToken{processID: c.nextToken, deliveryID: other.PendingDeliveries[0].DeliveryID}
	failedID = token.deliveryID
	c.deliveries[token.processID] = &delegateDeliveryAdmission{
		token:           token,
		delegateID:      "dlg_other",
		callerCommitted: true,
		claim:           delegateDeliveryClaimToken(token),
		retryable:       true,
	}
	c.stop.deliveries[token] = struct{}{}
	c.mu.Unlock()

	permanent := fmt.Errorf("test: store closed: %w", delegatestore.ErrStoreClosed)
	var faultFired bool
	c.appendFault = func(appended []delegatestore.Event) error {
		if delegateEventsAcknowledgeDelivery(appended, failedID) {
			faultFired = true
			return permanent
		}
		return nil
	}

	c.mu.Lock()
	plans, _, err := c.acknowledgeRetryableStopDeliveriesLocked(c.stop)
	c.mu.Unlock()

	// The premise: the permanent failure really did short-circuit the pass, so
	// the assertion below is about the early return and nothing else.
	if !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("acknowledge error = %v, want the permanent closed-store error", err)
	}
	if !faultFired {
		t.Fatal("the injected acknowledgment fault never fired: the pass did not reach the " +
			"permanent-failure branch, so this test exercised a different path than the one it names")
	}

	lost := 0
	for _, warning := range plans.warnings {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost && warning.DelegateID == "dlg_target" {
			lost++
		}
	}
	if lost != 1 {
		t.Fatalf("lost-result warnings on the plans returned alongside the permanent error = %d, want 1: "+
			"a warning this pass already proved is gone from the store, so discarding it here means "+
			"no later pass can report it", lost)
	}
}

// A failed stop can skip child joins. Worktree disposal and the warning retry
// that follows still need the cascade budget.
func TestFailedDelegateStopKeepsTheCascadeBudgetForTheWarningRetry(t *testing.T) {
	// Short enough to keep the test fast, long enough that the retry below still
	// has time after the stop's own half is spent.
	shortenCloseCascadeBudget(t, 600*time.Millisecond)

	// A controller with a stop that can never complete: a committed, attached
	// generation keeps the stop's member set non-empty, so the bounded join parks
	// and gives up.
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	controller.rootRuntime = &Session{delegateController: controller}
	seedDelegateControllerIdle(t, controller, "dlg_target", "")
	commitAttachedDelegateControllerStart(t, controller, "dlg_target")
	_, cancelPlan, _, err := controller.StopSubtreeAndDrive(
		context.Background(), rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	s := newQueuePersistTestSession(t, t.TempDir())
	s.delegateController = controller
	s.ownsDelegateController = true

	// The warning the drain already discovered and could not publish in its own
	// window. This is what the retry exists to deliver. It carries the typed
	// identity a lost-result warning carries in production, which is what the
	// assertion below reads: the message text is prose and says nothing about
	// which warning was republished.
	const retained = "a lost delegate result the close must not discard"
	s.retainUndeliveredCloseWarning(events.WarningData{
		Message:    retained,
		Source:     "delegate",
		Code:       events.WarningCodeDelegateDeliveryResultLost,
		DelegateID: "dlg_target",
	})

	var retryBudgets []bool
	ObserveCloseDrainRetryBudget = func(live bool) { retryBudgets = append(retryBudgets, live) }
	defer func() { ObserveCloseDrainRetryBudget = nil }()

	s.closeTerminal(context.Background(), closeOptions{})

	// The retry ran, and on a LIVE budget. This is the exact signal a whole-cascade
	// cancellation changes, and it cannot be satisfied by a send that happened to
	// find room in the buffer.
	if len(retryBudgets) == 0 {
		t.Fatal("the post-disposal warning retry never ran with a warning retained: this test says " +
			"nothing about the budget it would have received")
	}
	for i, live := range retryBudgets {
		if !live {
			t.Fatalf("retry %d of %d ran on a cancelled budget: a failed delegate stop cancelled the "+
				"whole close cascade, so the warning retry has nothing to spend and a warning whose "+
				"receipt is already gone from the store is discarded", i+1, len(retryBudgets))
		}
	}
	// The warning survived the failed stop and the disposal that followed.
	if held := s.closeDrainWarnings.Load(); held != nil && len(*held) != 0 {
		t.Fatalf("the close retained %d warning(s) after the post-disposal retry: the retry never ran "+
			"on a live budget, so a warning whose receipt is already gone from the store was discarded",
			len(*held))
	}
	// And it was published, not merely dequeued: the retry swaps the pending
	// warnings out before sending, so "not retained" alone would also be true of a
	// retry that dropped it.
	found := false
	for len(s.Events()) > 0 {
		ev := <-s.Events()
		warning, ok := warningData(ev.Data)
		if ok && warning.Code == events.WarningCodeDelegateDeliveryResultLost && warning.DelegateID == "dlg_target" {
			found = true
		}
	}
	if !found {
		t.Fatal("the retained lost-result warning never reached the stream: a failed delegate stop " +
			"cancelled the cascade budget the retry spends, so the warning the whole change exists to " +
			"preserve was dropped")
	}
}

// The closing root can still publish warnings but refuses new turns. The drain
// reports the abandoned inline result and releases its claim on a retryable
// delivery outside the subtree so later reconciliation can replay it.
func TestDelegateCloseDrainReportsLostInlineResult(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, inline: true, realRoot: true, outsidePending: true})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.controller.drainStopForClose(tripwireCtx(t), f.controller.stopForResult(f.stop)); err != nil {
		t.Fatalf("close-driven drain with a lost inline commit = %v, want the abandoned receipt to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("the close-driven drain did not complete the stop after abandoning the inline receipt")
	}
	f.controller.mu.Lock()
	receipts := len(f.controller.deliveries)
	f.controller.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after the drain abandoned the inline receipt = %d, want 0", receipts)
	}
	stored, err := delegatestore.ReadEvents(f.storePath)
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	// The result was lost, not delivered: the drain must not leave a durable
	// acknowledgment behind for the abandoned delivery.
	if delegateEventsAcknowledgeDelivery(stored, f.deliveries[0].deliveryID) {
		t.Fatalf("the drain acknowledged the abandoned inline delivery %q", f.deliveries[0].deliveryID)
	}
	reported := 0
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost && warning.DelegateID == "dlg_target" {
			reported++
		}
	}
	if reported != 1 {
		t.Fatalf("lost-result warnings recorded on the closing root = %d, want exactly 1", reported)
	}
	// The delivery outside the subtree was planned and then withheld. Its
	// acknowledgment is the durable trace of a replay, so it must be absent: the
	// delivery belongs to a delegate this stop never covered, and its own
	// reconciliation still has to deliver it.
	sibling := delegateDeliveryID("dlg_outside", 1)
	if f.acknowledged(t)[sibling] {
		t.Fatalf("the close-driven drain acknowledged delivery %q outside its subtree: a close drain must "+
			"withhold a settled delivery plan and give its claim back, not replay it against a session "+
			"that is refusing turns", sibling)
	}
	f.controller.mu.Lock()
	pending := pendingDelivery(f.controller.durable["dlg_outside"], sibling)
	claimed := f.controller.deliveryClaims[sibling] != nil
	f.controller.mu.Unlock()
	if !pending || claimed {
		t.Fatalf("the sibling delivery %q is pending=%t claimed=%t after the drain, want pending and "+
			"unclaimed: a withheld plan's claim must be given back so a later reconciliation can deliver it",
			sibling, pending, claimed)
	}
}

// An ordinary stop fires the notification even when its best-effort send
// drops the warning. The close-time retry has nothing to redispatch.
func TestOrdinaryStopDrainDispatchesTheLostResultHookOnce(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, inline: true, realRoot: true})
	if f.root == nil {
		t.Fatal("fixture produced no root: the drain publishes through it")
	}

	runner, dispatchCount := newCountingNotificationHook(t)
	f.root.hookRunner = runner
	// The fixture's root is a bare Session; a dispatched hook needs the
	// environment it reports to its command.
	f.root.env = execenv.NewLocalExecutionEnvironment(t.TempDir())

	// The best-effort buffer is FULL, which is the condition that used to drop
	// the notification: the event cannot land, and the hook must fire anyway.
	f.root.stream.queue = make(chan events.SessionEvent, 1)
	f.root.stream.queue <- events.New(events.HookStartData{Event: "occupies the only slot"})

	// The ordinary stop driver, not the close drain.
	if err := f.controller.drainStopAbandonable(tripwireCtx(t), f.controller.stopForResult(f.stop), f.root, nil, false); err != nil {
		t.Fatalf("ordinary stop drain with a lost inline commit = %v", err)
	}

	// The close-time retry must not be the thing that delivers it.
	f.root.retryCloseDrainWarnings(tripwireCtx(t))

	if got := dispatchCount(); got != 1 {
		t.Fatalf("the lost-result warning dispatched its Notification hook %d time(s), want exactly 1: "+
			"a full buffer must not drop the notification, and a retry must not duplicate it", got)
	}
}

// The incomplete-close warning that follows a failed delegate-tree stop must not
// spend the budget the worktree removals need.
//
// The warning comes AFTER the drain, so the drain may already have taken the last
// slot in a full authoritative stream with a lost-result warning. Publishing the
// close failure on the ordinary path then parks on the whole cascade, and the
// collectible lanes that would have been removed arrive at their turn with nothing
// left. The failure is still news, so it is not dropped: the first attempt is
// bounded at the cascade's shared publication cutoff and an undelivered warning is
// retained for the post-removal retry.
func TestIncompleteCloseWarningBeforeDisposalRunsOnTheCascadeCutoff(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s

	// The stream is NOT filled here, deliberately. This test asserts WHICH bound
	// the warning is published on, not that the send parks: a full stream makes
	// the unbounded mutant hang instead of failing, and a timeout is not a red.
	// The parking consequence is pinned separately by
	// TestCloseSubtreeDrainsShareOnePublicationCutoff and the drain's own bound
	// tests.
	root.stream.queue = make(chan events.SessionEvent, 8)
	root.stream.authoritativeConsumer = true
	t.Cleanup(func() { root.stream.authoritativeConsumer = false })

	restoreBudget := SetLaneClosePassBudget(closeDrainCascadeBudget)
	defer restoreBudget()
	cascade, cancelCascade := ensureCloseBudget(t.Context())
	defer cancelCascade()
	minted, ok := cascade.Value(closeCascadePublicationKey{}).(time.Time)
	if !ok {
		t.Fatal("ensureCloseBudget minted no publication cutoff: nothing bounds a close publication")
	}

	var saw []time.Time
	ObserveCloseDrainPublication = func(bound context.Context) {
		if deadline, ok := bound.Deadline(); ok {
			saw = append(saw, deadline)
		}
	}
	defer func() { ObserveCloseDrainPublication = nil }()

	// Drive the PRODUCTION branch, not the helper: the finding is that the call
	// site publishes an unbounded warning before disposal, and a test that calls
	// the helper directly would pass with that call site reverted.
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	root.delegateController = c
	root.ownsDelegateController = true
	// A real subtree to stop, so the close reaches a durable append at all: an
	// empty tree never writes and the fault below would never fire.
	//
	// IDLE, not running. A running delegate carries an active generation whose
	// cancel function is a no-op, so its stop can never settle: the drain parks
	// until the stop's half of the cascade expires and returns a deadline error,
	// and the close then publishes the warning for THAT failure. The injected
	// stop-completion append fault below would never be reached, and the test
	// would pass while exercising a different branch than the one it names.
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	var faultFired atomic.Bool
	c.mu.Lock()
	c.appendFault = func(appended []delegatestore.Event) error {
		for _, event := range appended {
			if event.Kind == delegatestore.EventDelegateSubtreeStopCompleted {
				faultFired.Store(true)
				return errors.New("journal unavailable")
			}
		}
		return nil
	}
	c.mu.Unlock()
	root.closeDelegateRuntimeTree(cascade)

	// Assert the PREMISE before the conclusion. Without this, a fixture whose stop
	// never reaches the append passes the cutoff assertion while proving nothing
	// about the failure path it was built for.
	if !faultFired.Load() {
		t.Fatal("the injected stop-completion append fault never fired: the subtree's stop did not " +
			"reach its durable append, so this test exercised a different failure than the one it names")
	}

	if len(saw) != 1 {
		t.Fatalf("the pre-disposal close warning published through %d bounded send(s), want 1: "+
			"a warning that bypasses the bounded publisher is the one that spends the removals' budget", len(saw))
	}
	if !saw[0].Equal(minted) {
		t.Fatalf("the pre-disposal close warning published on %s, want the cascade's shared cutoff %s: "+
			"any later deadline is budget the worktree removals no longer have", saw[0], minted)
	}
}
