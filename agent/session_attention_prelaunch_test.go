package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// newStrandedStopFixture builds a running delegate generation that is
// recovery-required with no runner, plus update deliveries whose process-local
// admissions the stop tracks. The deliveries are owned by dlg_owner, which the
// fixture leaves without a resident runtime (unreachable) or gives a stub
// runtime, so a test can choose whether replay could re-plan the receipts.
type strandedStopOptions struct {
	updates             int
	retryable           bool
	inline              bool
	callerCommitted     bool
	ownerReachable      bool
	pendingInlineCommit bool
	otherPending        bool
	otherWaiter         bool
	outsidePending      bool
	staleReceipt        bool
	topLevel            bool
	realRoot            bool
}

type strandedStopFixture struct {
	controller  *delegateTreeController
	storePath   string
	stop        delegateStopResult
	deliveries  []delegateDeliveryToken
	notifies    *int32
	root        *Session
	otherWaiter *delegateInlineWaiter
}

func newStrandedStopFixture(t *testing.T, opts strandedStopOptions) *strandedStopFixture {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, 2, 2)
	fixture := &strandedStopFixture{controller: c, storePath: path}
	ownerID := "dlg_owner"
	parentID := ownerID
	actor := delegateActor{lease: &delegateLease{delegateID: ownerID, generation: 1}}
	if opts.topLevel {
		ownerID = ""
		parentID = ""
		actor = rootDelegateActor(c.rootSessionID)
	} else {
		seedDelegateControllerRunning(t, c, "dlg_owner", "")
	}
	seedDelegateControllerRunning(t, c, "dlg_target", parentID)
	if opts.otherPending {
		seedDelegateControllerIdle(t, c, "dlg_other", parentID)
		seedDelegateControllerDelivery(t, c, "dlg_other")
		if opts.otherWaiter {
			waiter := &delegateInlineWaiter{resolution: make(chan delegateInlineResolution, 1)}
			c.mu.Lock()
			c.live["dlg_other"] = &delegateLiveState{waiters: map[uint64]*delegateInlineWaiter{1: waiter}}
			c.mu.Unlock()
			fixture.otherWaiter = waiter
		}
	}
	if opts.outsidePending {
		// A sibling of the stop target, owned by the root and therefore outside
		// the subtree: its pending delivery is retryable work the close drain must
		// leave alone rather than replay.
		seedDelegateControllerIdle(t, c, "dlg_outside", "")
		seedDelegateControllerDelivery(t, c, "dlg_outside")
	}
	owner := &Session{id: "owner-runtime", delegateController: c}
	if opts.ownerReachable {
		count := new(int32)
		fixture.notifies = count
		owner.notifyFunc = func() { atomic.AddInt32(count, 1) }
	}
	if opts.realRoot {
		writer, err := transcript.NewWriter(transcriptPath(c.stateDir, c.rootSessionID), transcript.Header{SessionID: c.rootSessionID})
		if err != nil {
			t.Fatalf("create root transcript: %v", err)
		}
		t.Cleanup(func() { _ = writer.Close() })
		root := &Session{id: c.rootSessionID, stateDir: c.stateDir, state: SessionIdle, delegateController: c}
		root.attachTranscript(writer, nil)
		fixture.root = root
		c.mu.Lock()
		c.rootRuntime = root
		c.mu.Unlock()
	}
	c.mu.Lock()
	if !opts.topLevel && opts.ownerReachable {
		c.live["dlg_owner"].runtime = owner
	}
	c.live["dlg_target"].recoveryRequired = true
	c.live["dlg_target"].finalizationRecoveryRequired = true
	c.live["dlg_target"].recoveryRunnerPending = false
	deliveryIDs := make([]string, 0, opts.updates)
	for i := range opts.updates {
		appended, err := c.appendLocked(delegatestore.Event{
			Kind:       delegatestore.EventDelegateUpdatePosted,
			TS:         c.now(),
			DelegateID: "dlg_target",
			UpdatePosted: &delegatestore.UpdatePosted{
				Generation: 1,
				Message:    fmt.Sprintf("stranded update %d", i),
			},
		})
		if err != nil {
			c.mu.Unlock()
			t.Fatalf("append pending update %d: %v", i, err)
		}
		deliveryIDs = append(deliveryIDs, delegatestore.UpdateDeliveryID("dlg_target", appended[0].Seq))
	}
	deliveries := make([]delegateDeliveryToken, 0, len(deliveryIDs))
	for i, deliveryID := range deliveryIDs {
		if opts.staleReceipt {
			deliveryID = fmt.Sprintf("dlg_target/update/%d", 999+i)
		}
		c.nextToken++
		token := delegateDeliveryToken{processID: c.nextToken, deliveryID: deliveryID}
		c.deliveries[token.processID] = &delegateDeliveryAdmission{
			token:           token,
			delegateID:      "dlg_target",
			ownerID:         ownerID,
			claim:           delegateDeliveryClaimToken{processID: token.processID, deliveryID: deliveryID},
			retryable:       opts.retryable,
			inline:          opts.inline,
			callerCommitted: opts.callerCommitted,
		}
		deliveries = append(deliveries, token)
	}
	c.mu.Unlock()

	if opts.pendingInlineCommit {
		ownerSession := owner
		if opts.topLevel {
			ownerSession = fixture.root
		}
		if ownerSession != nil {
			for _, token := range deliveries {
				ownerSession.queueDelegateDeliveryCommit("test-inline-call", &delegateToolResultCommit{
					controller: c,
					token:      token,
					deliveryID: token.deliveryID,
				})
			}
		}
	}

	// A nested target's parent owns the stop. Leaving dlg_owner's runtime nil
	// keeps its deliveries unreachable while its live binding still authorizes
	// the stop; a top-level target is authorized by the root actor.
	stop, cancelPlan, _, err := c.StopSubtree(actor, "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	c.mu.Lock()
	tracked := 0
	if c.stop != nil {
		tracked = len(c.stop.deliveries)
	}
	c.mu.Unlock()
	if tracked != len(deliveries) {
		t.Fatalf("stop tracks %d delivery admissions, want %d", tracked, len(deliveries))
	}
	fixture.stop = stop
	fixture.deliveries = deliveries
	return fixture
}

func (f *strandedStopFixture) drain(t *testing.T, timeout time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return f.controller.drainStop(ctx, f.controller.stopForResult(f.stop), f.root)
}

// drainUntilParked runs a real drain and cancels it once it is parked on stop
// progress, so a test can assert the drain is waiting without a wall-clock
// sleep.
func (f *strandedStopFixture) drainUntilParked(t *testing.T) error {
	t.Helper()
	parked := make(chan struct{})
	var once sync.Once
	hook := func() { once.Do(func() { close(parked) }) }
	savedWait := observeDelegateStopWait.Load()
	observeDelegateStopWait.Store(&hook)
	defer observeDelegateStopWait.Store(savedWait)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.controller.drainStop(ctx, f.controller.stopForResult(f.stop), f.root) }()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("drain returned before parking: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not park")
	}
	cancel()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not return after cancel")
		return nil
	}
}

func (f *strandedStopFixture) acknowledged(t *testing.T) map[string]bool {
	t.Helper()
	events, err := delegatestore.ReadEvents(f.storePath)
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	acknowledged := make(map[string]bool)
	for _, event := range events {
		if event.Kind == delegatestore.EventDelegateDeliveryAcknowledged && event.DeliveryAcknowledged != nil {
			acknowledged[event.DeliveryAcknowledged.DeliveryID] = true
		}
	}
	return acknowledged
}

func pendingDelivery(aggregate *delegatestore.Aggregate, deliveryID string) bool {
	for _, pending := range aggregate.PendingDeliveries {
		if pending.DeliveryID == deliveryID {
			return true
		}
	}
	return false
}

// delegateEventsAcknowledgeDelivery reports whether events include the durable
// acknowledgment for deliveryID.
func delegateEventsAcknowledgeDelivery(events []delegatestore.Event, deliveryID string) bool {
	return slices.ContainsFunc(events, func(event delegatestore.Event) bool {
		return event.Kind == delegatestore.EventDelegateDeliveryAcknowledged &&
			event.DeliveryAcknowledged != nil &&
			event.DeliveryAcknowledged.DeliveryID == deliveryID
	})
}

// requireNoRetryArmed fails when the stop armed a delivery-ack retry.
func (f *strandedStopFixture) requireNoRetryArmed(t *testing.T) {
	t.Helper()
	f.controller.mu.Lock()
	stop := f.controller.stop
	f.controller.mu.Unlock()
	if stop == nil {
		t.Fatal("stop state was cleared before the permanent acknowledgment failure")
	}
	if stop.retryArmed {
		t.Fatal("permanent acknowledgment failure armed a retry")
	}
}

func drainSessionWarnings(s *Session) []events.WarningData {
	var warnings []events.WarningData
	for {
		select {
		case event := <-s.Events():
			if warning, ok := event.Data.(events.WarningData); ok && event.Kind == events.EventWarning {
				warnings = append(warnings, warning)
			}
		default:
			return warnings
		}
	}
}

// A prelaunch generation with the recovery latch set has no runner to wait for:
// the stop's recovery reconcile finishes it directly.
func TestDelegateAttention_PrelaunchRecoveryDoesNotWaitForUnlaunchedRunner(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{})
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch recovery waited for an unlaunched runner: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch recovery stop did not complete")
	}
	f.controller.mu.Lock()
	aggregate := f.controller.durable["dlg_target"]
	live := f.controller.live["dlg_target"]
	f.controller.mu.Unlock()
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || aggregate.CurrentRunOpen {
		t.Fatalf("prelaunch recovery aggregate = %#v, want the unlaunched generation closed", aggregate)
	}
	if live == nil || live.binding != nil || live.recoveryRequired || live.finalizationRecoveryRequired {
		t.Fatalf("prelaunch recovery live = %#v, want the generation released", live)
	}
}

// A retryable admission whose owner has no usable runtime cannot be re-planned
// by replay, so the stop's own acknowledgment retry is the only resolver. The
// test asserts the durable acknowledgment event, not merely that the pending
// delivery vanished.
func TestDelegateAttention_PrelaunchStopRetriesStrandedDeliveryAck(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true})
	if plans := f.controller.ReplayDeliveries(); len(plans) != 0 {
		t.Fatalf("owner replay planned %d delivery parcel(s) for an unreachable owner; the stop retry must be the only resolver", len(plans))
	}
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for the stranded delivery acknowledgment: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete")
	}
	c := f.controller
	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle {
		t.Fatalf("stopped aggregate = %#v, want the generation closed", aggregate)
	}
	if pendingDelivery(aggregate, f.deliveries[0].deliveryID) {
		t.Fatalf("stopped aggregate still queues the update delivery %q: %#v", f.deliveries[0].deliveryID, aggregate.PendingDeliveries)
	}
	if receipts != 0 {
		t.Fatalf("delivery admissions after the stop = %d, want 0", receipts)
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("delivery %q has no durable acknowledgment event", f.deliveries[0].deliveryID)
	}
}

// Several retryable admissions under one owner are acknowledged as one batch:
// each touched delegate is snapshotted once and its receiver woken once, not
// once per receipt.
func TestDelegateAttention_PrelaunchStopBatchesRetryAcknowledgments(t *testing.T) {
	const receipts = 3
	f := newStrandedStopFixture(t, strandedStopOptions{updates: receipts, retryable: true, ownerReachable: true})
	c := f.controller
	c.mu.Lock()
	plans, wakes, err := c.acknowledgeRetryableStopDeliveriesLocked(c.stop)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("acknowledge retryable stop deliveries: %v", err)
	}
	acknowledged := f.acknowledged(t)
	for _, delivery := range f.deliveries {
		if !acknowledged[delivery.deliveryID] {
			t.Fatalf("delivery %q has no durable acknowledgment", delivery.deliveryID)
		}
	}
	snapshots := make(map[string]int)
	for _, plan := range plans.updates {
		for _, row := range plan.rows {
			snapshots[row.id]++
		}
	}
	for id, count := range snapshots {
		if count != 1 {
			t.Fatalf("delegate %q snapshotted %d times, want once", id, count)
		}
	}
	if len(snapshots) > 2 {
		t.Fatalf("snapshotted %v, want only the owner and target", snapshots)
	}
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d, want one for the owner receiver", len(wakes))
	}
	if err := c.wakeDeliveryReceiverAt(wakes[0].receiver, wakes[0].attentionIDs); err != nil {
		t.Fatalf("wake grouped receiver: %v", err)
	}
	if got := atomic.LoadInt32(f.notifies); got != 1 {
		t.Fatalf("owner notify count = %d, want 1 for the batch", got)
	}
}

// The root receiver is armed once for every attention ID the batch
// acknowledged, not once per receipt.
func TestDelegateAttention_PrelaunchStopBatchesRootWakeIDs(t *testing.T) {
	const receipts = 3
	f := newStrandedStopFixture(t, strandedStopOptions{updates: receipts, retryable: true, topLevel: true, realRoot: true})
	for _, delivery := range f.deliveries {
		attentionID := delegateAttentionID(delivery.deliveryID)
		content := `<delegate-notification delegate_id="dlg_target">report</delegate-notification>`
		if appended, err := f.root.appendDelegateNotificationDurably(attentionID, content); err != nil || !appended {
			t.Fatalf("append root attention %q = (%t, %v), want true", attentionID, appended, err)
		}
	}
	var notifies atomic.Int32
	f.root.notifyFunc = func() { notifies.Add(1) }
	c := f.controller
	c.mu.Lock()
	_, wakes, err := c.acknowledgeRetryableStopDeliveriesLocked(c.stop)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("acknowledge retryable stop deliveries: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("wakes = %d, want one for the root receiver", len(wakes))
	}
	if len(wakes[0].attentionIDs) != receipts {
		t.Fatalf("root wake carries %d attention IDs, want %d", len(wakes[0].attentionIDs), receipts)
	}
	if err := c.wakeDeliveryReceiverAt(wakes[0].receiver, wakes[0].attentionIDs); err != nil {
		t.Fatalf("root wake: %v", err)
	}
	if got := notifies.Load(); got != 1 {
		t.Fatalf("root notify count = %d, want 1 for the batch", got)
	}
	f.root.attentionMu.Lock()
	armed := len(f.root.rootAttentionWakeIDs)
	f.root.attentionMu.Unlock()
	if armed != receipts {
		t.Fatalf("root armed %d attention IDs, want %d", armed, receipts)
	}
}

// A non-retryable admission is still in flight: the stop must keep waiting for
// its executor rather than acknowledging it itself.
func TestDelegateAttention_PrelaunchStopWaitsForInFlightDelivery(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1})
	if err := f.drainUntilParked(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with an in-flight delivery = %v, want the drain to keep waiting", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed with an in-flight delivery")
	}
	c := f.controller
	c.mu.Lock()
	receipt := c.deliveries[1]
	aggregate := c.durable["dlg_target"]
	c.mu.Unlock()
	if receipt == nil || receipt.retryable {
		t.Fatalf("in-flight receipt = %#v, want the non-retryable admission preserved", receipt)
	}
	if aggregate == nil || aggregate.CurrentRunOpen {
		t.Fatalf("aggregate = %#v, want the recovery generation settled while the stop waits", aggregate)
	}
	if f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatal("an in-flight delivery was acknowledged without its executor")
	}
}

// A retryable inline admission belongs to the tool reply carrying its commit;
// the stop must leave it to that reply.
func TestDelegateAttention_PrelaunchStopLeavesInlineDeliveryToReply(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, inline: true, ownerReachable: true, pendingInlineCommit: true})
	if err := f.drainUntilParked(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with an inline delivery = %v, want the drain to keep waiting for the tool reply", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed and acknowledged an inline delivery on its own")
	}
	c := f.controller
	c.mu.Lock()
	receipt := c.deliveries[1]
	c.mu.Unlock()
	if receipt == nil || !receipt.retryable || !receipt.inline {
		t.Fatalf("inline receipt = %#v, want it left retryable for its tool reply", receipt)
	}
	if f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatal("the stop acknowledged an inline delivery")
	}
}

// A commit taken into a live tool round still owns its inline receipt. The
// stop must wait for that round, not abandon the delivery as lost; when the
// round completes, the acknowledgment lands and the stop finishes.
func TestDelegateAttention_PrelaunchStopWaitsForTakenInlineCommit(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, inline: true, ownerReachable: true, pendingInlineCommit: true, realRoot: true,
	})
	c := f.controller
	c.mu.Lock()
	owner := c.live["dlg_owner"].runtime
	c.mu.Unlock()
	if owner == nil {
		t.Fatal("fixture owner runtime is missing")
	}
	commits := owner.takeDelegateDeliveryCommits([]llm.ToolCallData{{ID: "test-inline-call"}})
	if len(commits) != 1 {
		t.Fatalf("taken inline commits = %d, want 1", len(commits))
	}
	if err := f.drainUntilParked(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("stop with a taken inline commit = %v, want the drain to keep waiting", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed while its inline commit was still in the tool round")
	}
	if _, err := commits[0].commit.Complete(true); err != nil {
		t.Fatalf("complete the taken inline commit: %v", err)
	}
	if err := f.controller.drainStop(context.Background(), f.controller.stopForResult(f.stop), nil); err != nil {
		t.Fatalf("stop after the taken inline commit was acknowledged = %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after the taken inline commit was acknowledged")
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("taken inline delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
}

// An inline receipt whose owner can no longer answer it -- the owning session
// is gone and no tool reply remains -- cannot be completed. The stop abandons
// it and records the lost result, so the stop can finish instead of waiting
// forever.
func TestDelegateAttention_PrelaunchStopAbandonsInlineReceiptWithLostCommit(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, inline: true, realRoot: true})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("stop with a lost inline commit = %v, want the abandoned receipt to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after abandoning the inline receipt")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after abandoning the inline receipt = %d, want 0", receipts)
	}
	stored, err := delegatestore.ReadEvents(f.storePath)
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	stopCompleted := false
	for _, event := range stored {
		if event.Kind == delegatestore.EventDelegateSubtreeStopCompleted {
			stopCompleted = true
		}
		if event.Kind == delegatestore.EventDelegateDeliveryAcknowledged && event.DeliveryAcknowledged != nil &&
			event.DeliveryAcknowledged.DeliveryID == f.deliveries[0].deliveryID && !stopCompleted {
			t.Fatalf("the inline receipt %q was acknowledged before the stop completed", f.deliveries[0].deliveryID)
		}
	}
	found := false
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost && warning.DelegateID == "dlg_target" {
			found = true
		}
	}
	if !found {
		t.Fatal("the abandoned inline receipt produced no lost-result warning")
	}
}

// A retryable inline receipt's result is already in the caller's tool round;
// only its store acknowledgment failed. The stop retries that acknowledgment
// rather than reporting a lost result or replaying the pending delivery.
func TestDelegateAttention_PrelaunchStopRetriesInlineAcknowledgment(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, inline: true, topLevel: true, realRoot: true})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("stop with a retryable inline delivery = %v, want the retried acknowledgment to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after retrying the inline acknowledgment")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after retrying the inline acknowledgment = %d, want 0", receipts)
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("retryable inline delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost {
			t.Fatalf("retryable inline delivery produced a lost-result warning: %#v", warning)
		}
	}
}

// A caller-committed inline receipt already persisted its result in the
// caller's tool round. Its store acknowledgment is still owed, so the stop
// retries it like any other receipt instead of reporting a lost result.
func TestDelegateAttention_PrelaunchStopAcknowledgesCallerCommittedInlineDelivery(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, retryable: true, inline: true, callerCommitted: true, topLevel: true, realRoot: true,
	})
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("stop with a caller-committed inline delivery = %v, want the retried acknowledgment to settle the stop", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop did not complete after retrying the caller-committed inline receipt")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after acknowledging the caller-committed inline receipt = %d, want 0", receipts)
	}
	if !f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("caller-committed inline delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	for _, warning := range drainSessionWarnings(f.root) {
		if warning.Code == events.WarningCodeDelegateDeliveryResultLost {
			t.Fatalf("caller-committed inline delivery produced a lost-result warning: %#v", warning)
		}
	}
}

// The retried acknowledgment must wake the owner exactly as a normal delivery
// commit does.
func TestDelegateAttention_PrelaunchStopWakesRetriedDeliveryOwner(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, ownerReachable: true})
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for the stranded delivery acknowledgment: %v", err)
	}
	if got := atomic.LoadInt32(f.notifies); got != 1 {
		t.Fatalf("owner wake count = %d, want 1 after the retried acknowledgment", got)
	}
	attentionID := delegateAttentionID(f.deliveries[0].deliveryID)
	f.controller.mu.Lock()
	_, noted := f.controller.delegateAttentionWakeIDsLocked("dlg_owner")[attentionID]
	f.controller.mu.Unlock()
	if !noted {
		t.Fatalf("owner attention %q was not recorded for the retried acknowledgment", attentionID)
	}
}

// A tracked receipt whose pending head moved on is dropped, not retried
// forever, and it must not fabricate an acknowledgment.
func TestDelegateAttention_PrelaunchStopDropsStaleDeliveryReceipt(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, staleReceipt: true})
	if err := f.drain(t, 2*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for a stale delivery receipt: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete with a stale receipt")
	}
	c := f.controller
	c.mu.Lock()
	receipts := len(c.deliveries)
	c.mu.Unlock()
	if receipts != 0 {
		t.Fatalf("delivery admissions after the stale receipt = %d, want 0", receipts)
	}
	if f.acknowledged(t)[f.deliveries[0].deliveryID] {
		t.Fatalf("stale receipt %q produced an acknowledgment", f.deliveries[0].deliveryID)
	}
}

// A transient acknowledgment append failure must park the stop drain and retry
// once the append succeeds, without orphaning the earlier retry's claim or the
// inline waiter that claim took from the replay plan.
func TestDelegateAttention_PrelaunchStopRetriesAfterTransientAckFailure(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 2, retryable: true, topLevel: true, realRoot: true, otherPending: true, otherWaiter: true,
	})
	c := f.controller
	var failed atomic.Bool
	fault := func(events []delegatestore.Event) error {
		if !delegateEventsAcknowledgeDelivery(events, f.deliveries[1].deliveryID) {
			return nil
		}
		failed.Store(true)
		return errors.New("test: transient acknowledgment append failure")
	}
	c.appendFault = fault
	parked := make(chan struct{})
	var parkOnce sync.Once
	waitHook := func() {
		if failed.Load() {
			parkOnce.Do(func() { close(parked) })
		}
	}
	savedWait := observeDelegateStopWait.Load()
	observeDelegateStopWait.Store(&waitHook)
	defer observeDelegateStopWait.Store(savedWait)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.drainStop(ctx, c.stopForResult(f.stop), f.root) }()
	select {
	case <-parked:
	case err := <-done:
		t.Fatalf("drain exited on the transient acknowledgment failure: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not park after the transient acknowledgment failure")
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	first := c.deliveries[f.deliveries[0].processID]
	second := c.deliveries[f.deliveries[1].processID]
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("transient acknowledgment failure orphaned %d delivery claim(s)", claims)
	}
	if first != nil {
		t.Fatal("the first acknowledgment did not land")
	}
	if second == nil || !second.retryable {
		t.Fatalf("second receipt = %#v, want it left retryable", second)
	}
	if f.otherWaiter == nil {
		t.Fatal("fixture did not register the replay waiter")
	}
	var resolution delegateInlineResolution
	awaitWithin(t, 2*time.Second, "dropped replay waiter resolution", func() {
		resolution = <-f.otherWaiter.resolution
	})
	if !resolution.fallback {
		t.Fatalf("dropped replay waiter resolution = %#v, want the fallback", resolution)
	}
	c.mu.Lock()
	c.appendFault = nil
	c.mu.Unlock()
	var drainErr error
	awaitWithin(t, 5*time.Second, "prelaunch stop finishing after the append recovered", func() {
		drainErr = <-done
	})
	if drainErr != nil {
		t.Fatalf("prelaunch stop did not finish after the append recovered: %v", drainErr)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete after the retry")
	}
	acknowledged := f.acknowledged(t)
	for _, token := range f.deliveries {
		if !acknowledged[token.deliveryID] {
			t.Fatalf("delivery %q has no durable acknowledgment after the retry", token.deliveryID)
		}
	}
	if !acknowledged[delegatetree.DeliveryID("dlg_other", 1)] {
		t.Fatalf("replayed delivery %q has no durable acknowledgment", delegatetree.DeliveryID("dlg_other", 1))
	}
}

// A closed store makes the stop's acknowledgment retry permanent: production
// never swaps c.store, so the drain must return the error rather than poll the
// same failure until its context expires.
func TestDelegateAttention_PrelaunchStopReturnsClosedStoreAckError(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 2, retryable: true, topLevel: true, realRoot: true})
	c := f.controller
	var closeOnce sync.Once
	c.appendFault = func(events []delegatestore.Event) error {
		if delegateEventsAcknowledgeDelivery(events, f.deliveries[1].deliveryID) {
			closeOnce.Do(func() {
				if err := c.store.Close(); err != nil {
					t.Errorf("close delegate store before the second acknowledgment: %v", err)
				}
			})
		}
		return nil
	}
	err := f.drain(t, 2*time.Second)
	if !errors.Is(err, delegatestore.ErrStoreClosed) {
		t.Fatalf("stop drain error = %v, want the permanent closed-store error", err)
	}
	if supervision.ChannelClosed(f.stop.done) {
		t.Fatal("stop completed despite the permanent acknowledgment failure")
	}
	f.requireNoRetryArmed(t)
	c.mu.Lock()
	second := c.deliveries[f.deliveries[1].processID]
	c.mu.Unlock()
	if second == nil || !second.retryable {
		t.Fatalf("second receipt = %#v, want it left retryable", second)
	}
}

// Every failed acknowledgment attempt gives back the progress token it queued
// before parking, even when an earlier failure already armed the retry timer.
// A token left queued would spin the drain through a full reconcile until the
// armed timer fired.
func TestDelegateAttention_RearmDrainsProgressWhenRetryAlreadyArmed(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	stop := &delegateStopState{progress: make(chan struct{}, 1), retryArmed: true}
	stop.progress <- struct{}{}
	c.rearmStopDeliveryRetryLocked(stop)
	select {
	case <-stop.progress:
		t.Fatal("rearm left the failed attempt's progress token queued")
	default:
	}
}

// A wake failure is best effort: it must not drop the reconcile batch's plans,
// so the stop still completes and the replayed delivery is acknowledged. Only
// the batch's own post-ack wake fails here; the replayed delivery's wake must
// reach the root normally.
func TestDelegateAttention_PrelaunchStopSurvivesDeliveryWakeFailure(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true,
	})
	if f.root == nil {
		t.Fatal("fixture did not create the root runtime")
	}
	f.root.stream.queue = make(chan events.SessionEvent, 4)
	var armCalls atomic.Int32
	updateSessionTestConfig(f.root, func(cfg *testConfig) {
		cfg.delegateAttentionArmFault = func() error {
			if armCalls.Add(1) == 1 {
				return errors.New("test: root arm refused")
			}
			return nil
		}
	})
	if err := f.drain(t, 3*time.Second); err != nil {
		t.Fatalf("prelaunch stop did not survive the delivery wake failure: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete after the wake failure")
	}
	acknowledged := f.acknowledged(t)
	if !acknowledged[f.deliveries[0].deliveryID] {
		t.Fatalf("delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	if !acknowledged[delegatetree.DeliveryID("dlg_other", 1)] {
		t.Fatalf("replayed delivery %q has no durable acknowledgment", delegatetree.DeliveryID("dlg_other", 1))
	}
	if len(drainSessionWarnings(f.root)) == 0 {
		t.Fatal("wake failure produced no warning on the root")
	}
}

// A real root executes the retry's plans: the replayed delivery is written and
// acknowledged, not merely planned.
func TestDelegateAttention_PrelaunchStopExecutesRetryPlans(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{
		updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true,
	})
	if err := f.drain(t, 3*time.Second); err != nil {
		t.Fatalf("prelaunch stop waited for the stranded delivery acknowledgment: %v", err)
	}
	if !supervision.ChannelClosed(f.stop.done) {
		t.Fatal("prelaunch stop did not complete")
	}
	acknowledged := f.acknowledged(t)
	if !acknowledged[f.deliveries[0].deliveryID] {
		t.Fatalf("delivery %q has no durable acknowledgment", f.deliveries[0].deliveryID)
	}
	if !acknowledged[delegatetree.DeliveryID("dlg_other", 1)] {
		t.Fatalf("replayed delivery %q has no durable acknowledgment", delegatetree.DeliveryID("dlg_other", 1))
	}
	f.controller.mu.Lock()
	pending := len(f.controller.durable["dlg_other"].PendingDeliveries)
	f.controller.mu.Unlock()
	if pending != 0 {
		t.Fatalf("replayed delivery still pending after the stop: %d", pending)
	}
}

// The shared wake helper covers the root arm, the cold notifier, and the
// typed-nil root runtime.
func TestDelegateAttention_WakeDeliveryReceiverBranches(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	var notified atomic.Int32
	root := &Session{id: c.rootSessionID, stateDir: c.stateDir, delegateController: c}
	root.notifyFunc = func() { notified.Add(1) }
	c.mu.Lock()
	c.rootRuntime = root
	c.mu.Unlock()
	if err := c.wakeDeliveryReceiverAt(root, []string{"delegate:missing"}); err != nil {
		t.Fatalf("root receiver wake: %v", err)
	}
	if err := c.wakeDeliveryReceiverAt(coldDelegateDeliveryReceiver{}, []string{"delegate:missing"}); err != nil {
		t.Fatalf("cold receiver wake: %v", err)
	}
	if got := notified.Load(); got != 1 {
		t.Fatalf("root wake count = %d, want 1 from the cold receiver", got)
	}
	var typedNil *Session
	if err := c.wakeDeliveryReceiverAt(typedNil, []string{"delegate:missing"}); err != nil {
		t.Fatalf("typed-nil root wake: %v", err)
	}
}

// A wake failure is best effort: it is logged, and it must not be returned as
// the reconciliation's error because that would drop the ack's plans.
func TestDelegateAttention_ReportsDeliveryWakeErrors(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: c.rootSessionID, stateDir: c.stateDir, delegateController: c, stream: newEventStream(1)}
	c.rootRuntime = root
	c.reportDelegateWakeError(errors.New("wake failed"))
	event := <-root.Events()
	warning, ok := event.Data.(events.WarningData)
	if event.Kind != events.EventWarning || !ok || warning.Message == "" {
		t.Fatalf("wake failure event = %#v, want a warning", event)
	}
}

// A failed stop-tracked acknowledgment must wake a parked drain to retry it.
func TestDelegateAttention_FailedStopDeliveryAckSignalsStopProgress(t *testing.T) {
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true})
	c := f.controller
	c.mu.Lock()
	select {
	case <-c.stop.progress:
	default:
	}
	if err := c.store.Close(); err != nil {
		c.mu.Unlock()
		t.Fatalf("close delegate store: %v", err)
	}
	if _, err := c.completeDeliveryLocked(f.deliveries[0], true); err == nil {
		c.mu.Unlock()
		t.Fatal("acknowledgment after the store close succeeded")
	}
	select {
	case <-c.stop.progress:
	default:
		c.mu.Unlock()
		t.Fatal("failed stop delivery acknowledgment did not signal stop progress")
	}
	c.mu.Unlock()
}

// replaceChildTranscriptWithFS swaps a restored child's transcript writer for
// one on fs, so a send test can inject a sync fault in the start-input path.
func replaceChildTranscriptWithFS(t *testing.T, fs afero.Fs) func(*Session) {
	t.Helper()
	return func(child *Session) {
		t.Helper()
		child.mu.Lock()
		oldWriter := child.transcript
		child.mu.Unlock()
		if err := oldWriter.Close(); err != nil {
			t.Fatalf("close restored child transcript: %v", err)
		}
		writer, entries, err := transcript.OpenWriterForSessionWithFS(fs, transcriptPath(child.stateDir, child.id), child.id)
		if err != nil {
			t.Fatalf("replace child transcript: %v", err)
		}
		child.attachTranscript(writer, transcript.EntriesOf(entries))
	}
}

// A send that fails before launchSubagentRun owns no runner, so the failed send
// itself must not reach the provider. Releasing its committed start re-drives
// the child, and that re-drive can launch a notification or attention turn
// which calls the provider on its own goroutine. The total request count after
// the send therefore does not witness the failed send: sample the count at the
// rollback boundary, after every failed-send step and before the rollback
// releases the claim and re-drives the child, and require zero there. The
// re-drive's own notification turn reaches the provider after that sample, and
// the failed send's input never appears in a request, so the test also proves
// it distinguishes the two.
//
// Regression for the provider-count arm of #4844.
func TestDelegateAttention_PrelaunchFailedSendDoesNotReachProvider(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	fs := newAttentionFailNextSyncFS()
	var atRollback int
	var redrivenChild string
	root.cfg.testOnly.delegateSendRollbackBeforeRedrive = func(childSessionID string) {
		atRollback = len(fixture.adapter.Requests())
		redrivenChild = childSessionID
	}
	replaceTranscript := replaceChildTranscriptWithFS(t, fs)
	root.delegateRestoreBeforeSideEffects = func(child *Session) {
		replaceTranscript(child)
		child.cfg.testOnly.delegateInitialInputAppend = func(*Session) {
			// Fail the input write's own fsync, before launchSubagentRun. The
			// failure batch that closes the generation appends to the store,
			// which stays open.
			fs.failNextSync()
		}
	}

	const input = "start successor"
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, input, 0)
	if outcome.result.Err == nil || !errors.Is(outcome.result.Err, errInjectedAttentionFailNextSync) {
		t.Fatalf("prelaunch send = %#v, want the injected input-write failure", outcome.result)
	}
	if redrivenChild != fixture.childID {
		t.Fatalf("failed send re-drove child %q, want %q", redrivenChild, fixture.childID)
	}
	if atRollback != 0 {
		t.Fatalf("prelaunch failed send reached provider %d times before its re-drive", atRollback)
	}
	root.sendersWG.Wait()
	requests := fixture.adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("re-driven notification turn reached provider 0 times; the test cannot distinguish the failed send from the notification turn")
	}
	for _, request := range requests {
		for _, message := range request.Messages {
			if strings.Contains(message.Text(), input) {
				t.Fatalf("failed send's input reached the provider: %q", message.Text())
			}
		}
	}
}

// Once the start is committed and its input durable, an ack-only delivery
// failure is requeued and warned about instead of failing the start or latching
// finalization recovery. The stop repair stays the backstop for durable states.
func TestDelegateAttention_StartDeliveryReplayFailureDoesNotFailCommittedStart(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	c := root.delegateController
	seedDelegateControllerIdle(t, c, "dlg_nested_source", fixture.delegateID)
	seedDelegateControllerDelivery(t, c, "dlg_nested_source")
	fs := newAttentionFailNextSyncFS()
	replaceTranscript := replaceChildTranscriptWithFS(t, fs)
	root.delegateRestoreBeforeSideEffects = func(child *Session) {
		replaceTranscript(child)
		child.cfg.testOnly.delegateInitialInputAppend = func(*Session) {
			// The input write and the notification write land; closing the store
			// on the notification's sync leaves only the acknowledgment append to
			// fail.
			fs.succeedSyncAfter(1, func() {
				if err := c.store.Close(); err != nil {
					t.Errorf("close delegate store at delivery acknowledgment: %v", err)
				}
			})
		}
	}

	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "start successor", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("committed start with an ack-only delivery failure = %#v, want the start to continue", outcome.result)
	}
	warnings := drainSessionWarnings(root)
	foundWarning := false
	for _, warning := range warnings {
		if warning.Code == events.WarningCodeDelegateStartDeliveryReplay {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("committed start warnings = %#v, want code %q", warnings, events.WarningCodeDelegateStartDeliveryReplay)
	}
	reopened, err := delegatestore.Open(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("reopen delegate store: %v", err)
	}
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	stop, cancelPlan, _, err := c.StopSubtree(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree after the committed start: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.drainStop(ctx, c.stopForResult(stop), root); err != nil {
		t.Fatalf("stop after the committed start: %v", err)
	}
	if !supervision.ChannelClosed(stop.done) {
		t.Fatal("stop after the committed start did not complete")
	}
	stored, err := delegatestore.ReadEvents(delegateResourceStorePath(fixture.stateDir, fixture.meta.ID))
	if err != nil {
		t.Fatalf("read delegate events: %v", err)
	}
	wantDelivery := delegatetree.DeliveryID("dlg_nested_source", 1)
	acknowledged := false
	for _, event := range stored {
		if event.Kind == delegatestore.EventDelegateDeliveryAcknowledged && event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == wantDelivery {
			acknowledged = true
		}
	}
	if !acknowledged {
		t.Fatalf("delivery %q has no durable acknowledgment after the stop", wantDelivery)
	}
}

func TestDelegateAttention_ReachableColdOwnerRetainsAttentionAfterRestoreFailure(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 2, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_owner", "", true)
	const attentionID = "delegate:reachable-owner"
	ownerPath := transcriptPath(c.stateDir, "child-dlg_owner")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_owner", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	metaPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_owner.meta.json")
	fresh := newAttentionRepairRoot(c.stateDir, nil)
	fresh.cfg.testOnly.delegateRestoreReadFile = func(path string) ([]byte, error) {
		if path == metaPath {
			return nil, &os.PathError{Op: "read", Path: path, Err: syscall.EIO}
		}
		return os.ReadFile(path)
	}
	if err := fresh.bootstrapDelegateResources(); err == nil {
		t.Fatal("bootstrap accepted a transient cold-owner restore inspection failure")
	}
	ownerFold, err := attentionfold.Read(ownerPath, "child-dlg_owner")
	if err != nil {
		t.Fatalf("read reachable owner attention: %v", err)
	}
	if pending := ownerFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("reachable cold owner attention after transient failure = %#v, want retained", pending)
	}
	rootFold, err := attentionfold.Read(transcriptPath(c.stateDir, "root-session"), "root-session")
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if _, escalated := rootFold.Content[attentionID]; escalated {
		t.Fatal("transient cold-owner restore failure escalated attention to root")
	}
}

func TestDelegateAttention_UnreachableOwnerTransfersToNearestReachableAncestor(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", false)
	const attentionID = "delegate:unreachable-child"
	parentPath := transcriptPath(c.stateDir, "child-dlg_parent")
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap unreachable attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	parentFold, err := attentionfold.Read(parentPath, "child-dlg_parent")
	if err != nil {
		t.Fatalf("read ancestor attention: %v", err)
	}
	if pending := parentFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) || parentFold.Content[attentionID].Text() != "attention" {
		t.Fatalf("nearest ancestor attention = pending:%#v content:%#v", pending, parentFold.Content[attentionID])
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read child attention: %v", err)
	}
	if _, resolved := childFold.Resolutions[attentionID]; resolved {
		t.Fatalf("unreachable child transcript resolution = %q, want the journal to own it", childFold.Resolutions[attentionID])
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("unreachable child attention %q was not resolved in the journal after the transfer", attentionID)
	}
	rootFold, err := attentionfold.Read(transcriptPath(c.stateDir, "root-session"), "root-session")
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if _, present := rootFold.Content[attentionID]; present {
		t.Fatal("attention skipped the nearest reachable delegate ancestor")
	}
}

func TestDelegateAttention_TransferFsyncsAncestorWithoutWritingSource(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", false)
	const attentionID = "delegate:ordered-transfer"
	parentPath := transcriptPath(c.stateDir, "child-dlg_parent")
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fs := newAttentionPathOrderFS()
	fresh := newAttentionRepairRoot(c.stateDir, nil)
	fresh.cfg.testOnly.delegateAttentionOpenWriter = func(path, expectedSessionID string) (*transcript.Writer, []transcript.Entry, error) {
		return transcript.OpenWriterForSessionWithFS(fs, path, expectedSessionID)
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap ordered attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	paths := fs.syncedPaths()
	parentIndex, childIndex := pathIndex(paths, parentPath), pathIndex(paths, childPath)
	if parentIndex < 0 || childIndex >= 0 {
		t.Fatalf("attention repair fsync paths = %#v, want only durable ancestor %q with the source left unwritten", paths, parentPath)
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("transferred attention %q was not resolved in the journal", attentionID)
	}
}

func TestDelegateAttention_ConsumedEntryIsNeverEscalated(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_parent", "", true)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "dlg_parent", false)
	const attentionID = "delegate:already-consumed"
	parentPath := transcriptPath(c.stateDir, "child-dlg_parent")
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_parent"})
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	appendColdAttentionResolutionMarker(t, childPath, "child-dlg_child", attentionID, attentionfold.Consumed, 0)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	fresh := newAttentionRepairRoot(c.stateDir, nil)
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("bootstrap consumed attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	parentFold, err := attentionfold.Read(parentPath, "child-dlg_parent")
	if err != nil {
		t.Fatalf("read ancestor attention: %v", err)
	}
	if _, present := parentFold.Content[attentionID]; present {
		t.Fatal("consumed child attention was escalated")
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read consumed child attention: %v", err)
	}
	if got := childFold.Resolutions[attentionID]; got != attentionfold.Consumed {
		t.Fatalf("consumed child resolution changed to %q", got)
	}
}

func TestDelegateAttention_StartupRepairUsesNoProvider(t *testing.T) {
	c, journalPath := newDelegateControllerTestHarness(t, 2, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg_child", "", false)
	const attentionID = "delegate:provider-free-transfer"
	childPath := transcriptPath(c.stateDir, "child-dlg_child")
	rootPath := transcriptPath(c.stateDir, "root-session")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", attentionID)
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	client := llm.NewClient()
	client.Register(&delegateAttentionPanicProvider{})
	fresh := newAttentionRepairRoot(c.stateDir, client)
	fresh.cfg.testOnly.sessionInitFault = func(point string) error {
		panic("startup attention repair constructed a Session at " + point)
	}
	if err := fresh.bootstrapDelegateResources(); err != nil {
		t.Fatalf("provider-free startup attention repair: %v", err)
	}
	t.Cleanup(func() { _ = fresh.closeOwnedDelegateStore() })
	rootFold, err := attentionfold.Read(rootPath, "root-session")
	if err != nil {
		t.Fatalf("read root attention: %v", err)
	}
	if pending := rootFold.PendingIDs(); !reflect.DeepEqual(pending, []string{attentionID}) {
		t.Fatalf("provider-free root transfer = %#v, want %q", pending, attentionID)
	}
	childFold, err := attentionfold.Read(childPath, "child-dlg_child")
	if err != nil {
		t.Fatalf("read child attention: %v", err)
	}
	if _, resolved := childFold.Resolutions[attentionID]; resolved {
		t.Fatalf("provider-free child transcript resolution = %q, want the journal to own it", childFold.Resolutions[attentionID])
	}
	fresh.delegateController.mu.Lock()
	_, sourceResolved := fresh.delegateController.durable["dlg_child"].ResolvedAttention[attentionID]
	fresh.delegateController.mu.Unlock()
	if !sourceResolved {
		t.Fatalf("provider-free child attention %q was not resolved in the journal", attentionID)
	}
}

func seedStableAttentionRepairDelegate(t *testing.T, c *delegateTreeController, id, parentID string, reachable bool) {
	t.Helper()
	event := delegateControllerCreatedEvent(id, parentID)
	event.Created.Descriptor.ResolvedProfileID = "openai"
	event.Created.Descriptor.ResolvedModel = "gpt-5.2"
	c.mu.Lock()
	_, err := c.appendLocked(event)
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("seed attention repair delegate %s: %v", id, err)
	}
	if !reachable {
		return
	}
	parentSessionID := "root-session"
	if parentID != "" {
		parentSessionID = "child-" + parentID
	}
	if err := schema.SaveSessionMeta(c.stateDir, schema.SessionMeta{
		ID:              "child-" + id,
		ParentSessionID: parentSessionID,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
	}); err != nil {
		t.Fatalf("save reachable delegate metadata %s: %v", id, err)
	}
}

func copyDelegateJournalForBootstrap(t *testing.T, c *delegateTreeController, sourcePath string) {
	t.Helper()
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close delegate journal: %v", err)
	}
	destination := filepath.Join(jobsDir(c.stateDir, "root-session"), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		t.Fatalf("create bootstrap delegate directory: %v", err)
	}
	if err := os.WriteFile(destination, raw, 0o644); err != nil {
		t.Fatalf("write bootstrap delegate journal: %v", err)
	}
}

func newAttentionRepairRoot(stateDir string, client *llm.Client) *Session {
	return &Session{
		id:       "root-session",
		stateDir: stateDir,
		client:   client,
		state:    SessionIdle,
		cfg: SessionConfig{
			StateDir:                   stateDir,
			MaxConcurrentDelegateTurns: 4,
		},
	}
}

type attentionPathOrderFS struct {
	afero.Fs
	mu    sync.Mutex
	paths []string
}

func newAttentionPathOrderFS() *attentionPathOrderFS {
	return &attentionPathOrderFS{Fs: afero.NewOsFs()}
}

func (fs *attentionPathOrderFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	return &attentionPathOrderFile{File: file, fs: fs, path: filepath.Clean(name)}, nil
}

func (fs *attentionPathOrderFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &attentionPathOrderFile{File: file, fs: fs, path: filepath.Clean(name)}, nil
}

func (fs *attentionPathOrderFS) syncedPaths() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.paths...)
}

type attentionPathOrderFile struct {
	afero.File
	fs   *attentionPathOrderFS
	path string
}

func (file *attentionPathOrderFile) Sync() error {
	if err := file.File.Sync(); err != nil {
		return err
	}
	file.fs.mu.Lock()
	file.fs.paths = append(file.fs.paths, file.path)
	file.fs.mu.Unlock()
	return nil
}

func pathIndex(paths []string, want string) int {
	want = filepath.Clean(want)
	for index, path := range paths {
		if filepath.Clean(path) == want {
			return index
		}
	}
	return -1
}
