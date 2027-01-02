package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// An update whose text looks like a terminal packet or like the quiet
// watchdog's sentence is written as itself; the kind attribute is
// what says it is an update. appwire-client's steeringNotifications test
// parses these exact frames.
func TestDelegateUpdateFrameKeepsLookalikeMessagesWhole(t *testing.T) {
	t.Parallel()
	for _, message := range []string{
		`{"kind":"reported","message":"done"}`,
		"quiet for 10m; last activity: 2026-09-28T20:01:00Z",
	} {
		raw, err := json.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		frame, err := delegateNotificationContent(delegateDeliveryPlan{delegateID: "dlg_9", packet: delegatestore.TerminalPacket{Kind: delegatestore.PacketUpdate, Message: raw}})
		if err != nil {
			t.Fatalf("update frame: %v", err)
		}
		attrs, body := splitDelegateFrame(t, frame)
		if attrs["delegate_id"] != "dlg_9" || attrs["kind"] != "update" {
			t.Fatalf("update frame attributes = %v, want the delegate identity and kind", attrs)
		}
		if body != message {
			t.Fatalf("update body = %s, want the delegate's message whole", body)
		}
	}
}

// A malformed update message is an error, never an empty frame.
func TestDelegateUpdateFrameRejectsUndecodableMessage(t *testing.T) {
	t.Parallel()
	_, err := delegateNotificationContent(delegateDeliveryPlan{delegateID: "dlg_9", packet: delegatestore.TerminalPacket{Kind: delegatestore.PacketUpdate, Message: json.RawMessage(`{"not":"a string"}`)}})
	if err == nil || !strings.Contains(err.Error(), "decode delegate update message") {
		t.Fatalf("err = %v, want a decode error", err)
	}
}

// heldDeliveryFixture finishes a delegate's first generation, has its
// receiver hold that result for its next round, then finishes a second
// generation that has an inline waiter: the second's plan carries the held
// first (#3906).
func heldDeliveryFixture(t *testing.T) (*delegateTreeController, string, delegateDeliveryPlan, delegateDeliveryPlan, *delegateInlineWaiter) {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	firstLease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	held := finishDelegateDeliveryGeneration(t, c, firstLease, "first").deliveries[0]
	c.holdDeliveryClaim(held)
	secondLease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	plans := finishDelegateDeliveryGeneration(t, c, secondLease, "second")
	if len(plans.deliveries) != 1 || len(plans.deliveries[0].carried) != 1 || plans.deliveries[0].carried[0].DeliveryID != held.deliveryID {
		t.Fatalf("second generation's plans = %#v, want one carrying the held first", plans.deliveries)
	}
	return c, path, held, plans.deliveries[0], waiter
}

func waitedResolution(t *testing.T, waiter *delegateInlineWaiter) delegateInlineResolution {
	t.Helper()
	select {
	case resolution := <-waiter.resolution:
		return resolution
	default:
		t.Fatal("the inline waiter was not resolved")
		return delegateInlineResolution{}
	}
}

func pendingDeliveryIDs(c *delegateTreeController, delegateID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, pending := range c.durable[delegateID].PendingDeliveries {
		ids = append(ids, pending.DeliveryID)
	}
	return ids
}

// A carrying plan that isn't admitted gives the held result back to the plan
// its receiver holds, which then delivers it as before.
func TestHeldDeliveryReturnsToItsPlanWhenTheCarrierIsRefused(t *testing.T) {
	c, _, held, carrying, waiter := heldDeliveryFixture(t)
	forged := carrying
	forged.packet = delegatetree.CloneTerminalPacket(carrying.packet)
	forged.packet.Message = []byte(`"forged"`)
	if _, err := deliverDelegatePacket(forged, nil); err != nil {
		t.Fatalf("refused carrier: %v", err)
	}
	if resolution := waitedResolution(t, waiter); !resolution.fallback {
		t.Fatalf("refused carrier resolved its waiter with %#v, want the fallback", resolution)
	}
	token, admitted, err := c.BeginDelivery(held)
	if err != nil || !admitted {
		t.Fatalf("the held plan after a refused carrier: admitted=%t err=%v", admitted, err)
	}
	// Once the held result is acknowledged, the second is planned: the refused
	// carrier left no claim on it behind.
	plans, err := c.CompleteDelivery(token, true)
	if err != nil {
		t.Fatalf("acknowledge the held result: %v", err)
	}
	if len(plans.deliveries) != 1 || plans.deliveries[0].deliveryID != carrying.deliveryID {
		t.Fatalf("plans after the held result's ack = %#v, want the second delivery planned", plans.deliveries)
	}
}

// A carrying plan refused because the delegate's results are being stopped
// drops the held result's claim instead of handing it back, as a stop does.
func TestHeldDeliveryClaimDropsWhenTheCarrierIsRefusedByAStop(t *testing.T) {
	c, _, _, carrying, _ := heldDeliveryFixture(t)
	c.mu.Lock()
	c.durable["dlg_target"].PendingStopSeq = 1
	c.mu.Unlock()
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("refused carrier: %v", err)
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("%d claims left after a refusal by a pending stop, want none", claims)
	}
}

// A reply that carried a held result but whose tool round was abandoned gives
// the held result back to the plan its receiver holds.
func TestHeldDeliveryReturnsToItsPlanWhenTheReplyIsAbandoned(t *testing.T) {
	c, _, held, carrying, waiter := heldDeliveryFixture(t)
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	if len(resolution.earlier) != 1 || resolution.commit == nil {
		t.Fatalf("resolution = %#v, want the held result and the reply's own", resolution)
	}
	if _, admitted, _ := c.BeginDelivery(held); admitted {
		t.Fatal("the held plan was admitted while the reply carried its result")
	}
	for _, commit := range []*delegateToolResultCommit{resolution.earlier[0].commit, resolution.commit} {
		if _, err := commit.Complete(false); err != nil {
			t.Fatalf("abandon: %v", err)
		}
	}
	if _, admitted, err := c.BeginDelivery(held); err != nil || !admitted {
		t.Fatalf("the held plan after the reply was abandoned: admitted=%t err=%v", admitted, err)
	}
}

// When acknowledging the held result fails, the reply's own result is retried
// inline behind it, never re-delivered as a notification: both are already in
// the reply.
func TestHeldDeliveryAckFailureRetriesBothInline(t *testing.T) {
	c, path, _, carrying, waiter := heldDeliveryFixture(t)
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	plans, err := completeDelegateDeliveryCommits([]*delegateToolResultCommit{resolution.earlier[0].commit, resolution.commit})
	if err == nil || len(plans) != 0 {
		t.Fatalf("acknowledging after store close: plans=%#v err=%v, want a failure and no plans", plans, err)
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	retryEveryDeliveryInline(t, c)
}

// retryEveryDeliveryInline replays c's deliveries after a failed
// acknowledgement and requires every one to be an inline retry that is
// acknowledged, leaving nothing to deliver as a notification.
func retryEveryDeliveryInline(t *testing.T, c *delegateTreeController) {
	t.Helper()
	queue := c.ReplayDeliveries()
	for len(queue) != 0 {
		plan := queue[0]
		queue = queue[1:]
		c.mu.Lock()
		receipt := c.deliveryReceiptLocked(plan.deliveryID)
		c.mu.Unlock()
		if plan.waiter != nil || receipt == nil || !receipt.inline {
			t.Fatalf("replayed plan %q is not an inline retry: %#v", plan.deliveryID, plan)
		}
		next, err := deliverDelegatePacket(plan, nil)
		if err != nil {
			t.Fatalf("retry %q: %v", plan.deliveryID, err)
		}
		queue = append(queue, next.deliveries...)
	}
	if ids := pendingDeliveryIDs(c, "dlg_target"); len(ids) != 0 {
		t.Fatalf("pending deliveries after the retries = %v, want all acknowledged", ids)
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("%d claims left after the retries, want none: nothing is re-delivered as a notification", claims)
	}
}

// A stop covering the owner takes the held result with the rest of the
// owner's deliveries. When the owner's tool round is then cancelled and its
// reply abandoned, the held result's claim must not come back: nothing could
// ever admit it, and it would block the owner's next start, its reclamation
// and retirement for good.
func TestHeldDeliveryStaysWithAStopThatCoversItsOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 2)
	seedDelegateControllerRunning(t, c, "dlg_owner", "")
	seedDelegateControllerIdle(t, c, "dlg_target", "dlg_owner")
	c.mu.Lock()
	c.live["dlg_owner"].runtime = &Session{}
	c.mu.Unlock()
	ownerLease := delegateLease{delegateID: "dlg_owner", generation: 1}
	actor := delegateActor{rootSessionID: "root-session", lease: &ownerLease}
	start := func(withWaiter bool) (delegateLease, *delegateInlineWaiter) {
		t.Helper()
		reservation, err := c.ReserveStart(actor, "dlg_target")
		if err != nil {
			t.Fatalf("ReserveStart: %v", err)
		}
		var waiter *delegateInlineWaiter
		if withWaiter {
			if waiter, err = c.RegisterInlineWaiter(reservation); err != nil {
				t.Fatalf("RegisterInlineWaiter: %v", err)
			}
		}
		started, err := c.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		return started.lease, waiter
	}
	firstLease, _ := start(false)
	held := finishDelegateDeliveryGeneration(t, c, firstLease, "first").deliveries[0]
	c.holdDeliveryClaim(held)
	secondLease, waiter := start(true)
	plans := finishDelegateDeliveryGeneration(t, c, secondLease, "second")
	if len(plans.deliveries) != 1 || len(plans.deliveries[0].carried) != 1 {
		t.Fatalf("second generation's plans = %#v, want one carrying the held first", plans.deliveries)
	}
	if _, err := deliverDelegatePacket(plans.deliveries[0], nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	stop, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_owner")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	for _, commit := range []*delegateToolResultCommit{resolution.earlier[0].commit, resolution.commit} {
		if _, err := commit.Complete(false); err != nil {
			t.Fatalf("abandon: %v", err)
		}
	}
	if _, err := c.FinishGeneration(ownerLease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration owner: %v", err)
	}
	for range 4 {
		if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}
	select {
	case <-stop.done:
	default:
		t.Fatal("the stop did not complete")
	}
	if _, admitted, _ := c.BeginDelivery(held); admitted {
		t.Fatal("the held plan was admitted after the stop took its delivery")
	}
	// The owner's own result to the root is planned as usual; only the
	// target's held delivery must leave no claim behind.
	c.mu.Lock()
	targetClaims := 0
	for _, claim := range c.deliveryClaims {
		if claim.delegateID == "dlg_target" {
			targetClaims++
		}
	}
	work := c.hasDeliveryWorkForOwnerLocked("dlg_owner")
	c.mu.Unlock()
	if targetClaims != 0 || work {
		t.Fatalf("after the stop: %d target claims left, owner delivery work=%t, want none", targetClaims, work)
	}
}

// A delivery whose flush fails is requeued on the session that will deliver
// it. When that session is the plan's own receiver and still mid-turn, the
// requeue must hold the claim exactly as acceptDelegateDeliveryPlan's deferred
// branch does: the owner's next inline wait to the same child carries only a
// held head, and without the hold the reply strands the wait until its ceiling
// (#3906).
func TestDelegateRequeueWhileReceiverProcessingHoldsTheHead(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	// A processing receiver with no transcript writer: the first delivery
	// fails its durable append, so the flush requeues it while the receiver is
	// still mid-turn.
	root := &Session{id: "root-session", stateDir: c.stateDir, delegateController: c, state: SessionProcessing}
	c.rootRuntime = root

	firstLease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	first := finishDelegateDeliveryGeneration(t, c, firstLease, "first").deliveries
	if len(first) != 1 {
		t.Fatalf("first generation's plans = %#v, want one report", first)
	}
	root.enqueueDelegateDelivery(first[0])
	if err := root.flushPendingDelegateDeliveries(); err == nil {
		t.Fatal("the flush delivered a report with no transcript writer")
	}
	if !root.hasPendingDelegateDeliveries() {
		t.Fatal("the failed delivery was not requeued on its mid-turn receiver")
	}

	// The owner now sends to the same child with an inline wait in that turn:
	// the reply must carry the requeued report instead of leaving the wait to
	// run to its ceiling.
	secondLease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	plans := finishDelegateDeliveryGeneration(t, c, secondLease, "second")
	if len(plans.deliveries) != 1 || len(plans.deliveries[0].carried) != 1 {
		t.Fatalf("second generation's plans = %#v, want one carrying the requeued head", plans.deliveries)
	}
	if _, err := deliverDelegatePacket(plans.deliveries[0], nil); err != nil {
		t.Fatalf("deliver the reply: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	if resolution.fallback || resolution.commit == nil || len(resolution.earlier) != 1 {
		t.Fatalf("resolution = %#v, want the requeued report carried ahead of the reply", resolution)
	}
}

// twoHeldDeliveriesFixture finishes a delegate's first generation and has its
// receiver hold that result, then finishes a second generation, which queues
// unplanned behind the held head, then a third with an inline waiter: the
// third's plan carries both earlier results, oldest first (#3951).
func twoHeldDeliveriesFixture(t *testing.T) (*delegateTreeController, string, delegateDeliveryPlan, delegateDeliveryPlan, *delegateInlineWaiter) {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, 4, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	firstLease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	held := finishDelegateDeliveryGeneration(t, c, firstLease, "first").deliveries[0]
	c.holdDeliveryClaim(held)
	secondLease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	if plans := finishDelegateDeliveryGeneration(t, c, secondLease, "second"); len(plans.deliveries) != 0 {
		t.Fatalf("second generation's plans = %#v, want none behind the held head", plans.deliveries)
	}
	thirdLease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	plans := finishDelegateDeliveryGeneration(t, c, thirdLease, "third")
	if len(plans.deliveries) != 1 {
		t.Fatalf("third generation's plans = %#v, want one carrying both earlier results", plans.deliveries)
	}
	carrying := plans.deliveries[0]
	pending := pendingDeliveryIDs(c, "dlg_target")
	if len(carrying.carried) != 2 || carrying.carried[0].DeliveryID != pending[0] || carrying.carried[1].DeliveryID != pending[1] || carrying.deliveryID != pending[2] {
		t.Fatalf("carrying plan carries %#v for %q, want %v in order", carrying.carried, carrying.deliveryID, pending)
	}
	return c, path, held, carrying, waiter
}

// A wait whose result queues behind a held result and another earlier one
// answers with all three, oldest first, and acknowledging them in order
// leaves nothing to deliver as a notification.
func TestDelegateSendWaitCarriesEveryEarlierResultQueuedAheadOfIt(t *testing.T) {
	c, _, _, carrying, waiter := twoHeldDeliveriesFixture(t)
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	if resolution.fallback || resolution.commit == nil || len(resolution.earlier) != 2 {
		t.Fatalf("resolution = %#v, want two earlier results and the reply's own", resolution)
	}
	for i, want := range []string{"first", "second"} {
		if got := string(resolution.earlier[i].packet.Message); !strings.Contains(got, want) {
			t.Fatalf("earlier result %d = %s, want %q", i, got, want)
		}
	}
	commits := []*delegateToolResultCommit{resolution.earlier[0].commit, resolution.earlier[1].commit, resolution.commit}
	if _, err := completeDelegateDeliveryCommits(commits); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if ids := pendingDeliveryIDs(c, "dlg_target"); len(ids) != 0 {
		t.Fatalf("pending deliveries = %v, want all three acknowledged", ids)
	}
	c.mu.Lock()
	claims, receipts := len(c.deliveryClaims), len(c.deliveries)
	c.mu.Unlock()
	if claims != 0 || receipts != 0 {
		t.Fatalf("%d claims and %d receipts left, want none", claims, receipts)
	}
}

// An abandoned reply that carried two earlier results gives the held head
// back to its plan; once that is acknowledged, the others are planned in
// order as notifications.
func TestAbandonedReplyWithTwoEarlierResultsDeliversThemInOrder(t *testing.T) {
	c, _, held, carrying, waiter := twoHeldDeliveriesFixture(t)
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	for _, commit := range []*delegateToolResultCommit{resolution.earlier[0].commit, resolution.earlier[1].commit, resolution.commit} {
		if _, err := commit.Complete(false); err != nil {
			t.Fatalf("abandon: %v", err)
		}
	}
	token, admitted, err := c.BeginDelivery(held)
	if err != nil || !admitted {
		t.Fatalf("the held plan after the reply was abandoned: admitted=%t err=%v", admitted, err)
	}
	plans, err := c.CompleteDelivery(token, true)
	if err != nil {
		t.Fatalf("acknowledge the held result: %v", err)
	}
	for _, want := range []string{carrying.carried[1].DeliveryID, carrying.deliveryID} {
		if len(plans.deliveries) != 1 || plans.deliveries[0].deliveryID != want {
			t.Fatalf("plans = %#v, want %q planned next", plans.deliveries, want)
		}
		if plans, err = deliverDelegatePacket(plans.deliveries[0], committedCallerDeliveryReceiver{}); err != nil {
			t.Fatalf("deliver %q: %v", want, err)
		}
	}
	if ids := pendingDeliveryIDs(c, "dlg_target"); len(ids) != 0 {
		t.Fatalf("pending deliveries = %v, want all delivered", ids)
	}
}

// A result behind the head that a reply has already taken is never carried
// again: while an abandoned reply has handed the head back but still holds
// the others, a new waiter's result is not planned over them.
func TestNewWaiterDoesNotCarryResultsAnotherReplyStillHolds(t *testing.T) {
	c, _, _, carrying, waiter := twoHeldDeliveriesFixture(t)
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	if _, err := resolution.earlier[0].commit.Complete(false); err != nil {
		t.Fatalf("abandon the head: %v", err)
	}
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	if plans := finishDelegateDeliveryGeneration(t, c, lease, "fourth"); len(plans.deliveries) != 0 {
		t.Fatalf("fourth generation's plans = %#v, want none while the second is still in a reply", plans.deliveries)
	}
}

// When acknowledging a reply's second earlier result fails after the first
// succeeded, it and the reply's own result are retried inline in order.
func TestSecondEarlierResultAckFailureRetriesTheRestInline(t *testing.T) {
	c, path, _, carrying, waiter := twoHeldDeliveriesFixture(t)
	if _, err := deliverDelegatePacket(carrying, nil); err != nil {
		t.Fatalf("carrier: %v", err)
	}
	resolution := waitedResolution(t, waiter)
	plans, err := completeDelegateDeliveryCommits([]*delegateToolResultCommit{resolution.earlier[0].commit})
	if err != nil || len(plans) != 1 || len(plans[0].deliveries) != 0 {
		t.Fatalf("acknowledging the first: plans=%#v err=%v, want nothing planned while the rest are in the reply", plans, err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := completeDelegateDeliveryCommits([]*delegateToolResultCommit{resolution.earlier[1].commit, resolution.commit}); err == nil {
		t.Fatal("acknowledging after store close succeeded, want a failure")
	}
	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	retryEveryDeliveryInline(t, c)
}

func assertDelegateReportMessage(t *testing.T, finish delegateFinish, want string, output any) {
	t.Helper()
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil {
		t.Fatal(err)
	}
	if message != want {
		t.Errorf("packet message = %q, want accepted report %q", message, want)
	}
	if output == nil {
		if len(finish.packet.StructuredResult) != 0 {
			t.Errorf("unexpected structured result: %s", finish.packet.StructuredResult)
		}
		return
	}
	var got, expected any
	if err := json.Unmarshal(finish.packet.StructuredResult, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(mustMarshalJSON(t, output), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("structured result = %#v, want %#v", got, expected)
	}
}

func TestDelegateReportMessageSurvivesDeliveryRecovery(t *testing.T) {
	const report = "Importer findings\nparser.go:42 rejects missing seconds\nExporter unchecked"
	output := communicateDefaultEnvelope("Parser summary", map[string]any{"line": 42})
	output["artifacts"] = []string{"parser.go"}
	for _, inline := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner after reopen", true: "synchronous"}[inline], func(t *testing.T) {
			c, path := newDelegateControllerTestHarness(t, 1, 1)
			seedDelegateControllerIdle(t, c, "dlg_target", "")
			lease, waiter := startDelegateDeliveryGeneration(t, c, "dlg_target", inline)
			sess := newCompetingCommunicateSession(t, nil)
			execCommunicateCall(t, sess, "report", communicateArgsFor(nil, report, output))
			reply, _ := sess.communicatedReply()
			finish := buildDelegateFinish(sess, reply, nil)
			plans, err := c.FinishGeneration(lease, finish)
			if err != nil {
				t.Fatal(err)
			}
			if !inline {
				c = reopenDelegateController(t, c, path)
				plans.deliveries = c.ReplayDeliveries()
			}
			pending := c.durable["dlg_target"].PendingDeliveries
			if c.durable["dlg_target"].Generation != 1 || len(pending) != 1 || pending[0].Generation != 1 || pending[0].DeliveryID != "dlg_target/delivery/1" {
				t.Fatalf("generation or delivery changed: %#v", c.durable["dlg_target"])
			}
			if len(plans.deliveries) != 1 || plans.deliveries[0].deliveryID != pending[0].DeliveryID || plans.deliveries[0].delegateID != "dlg_target" {
				t.Fatalf("delivery plans = %#v", plans.deliveries)
			}
			plan := plans.deliveries[0]
			assertDelegateReportMessage(t, delegateFinish{packet: &pending[0].Packet}, report, output)
			ownerPath := transcriptPath(c.stateDir, "root-session")
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
			receiver := coldDelegateDeliveryReceiver{stateDir: c.stateDir, transcriptRef: "local:root-session", now: c.now}
			if _, err := deliverDelegatePacket(plan, receiver); err != nil {
				t.Fatal(err)
			}
			if inline {
				resolution := <-waiter.resolution
				if resolution.packet == nil || resolution.commit == nil || resolution.fallback {
					t.Fatalf("inline resolution = %#v", resolution)
				}
				assertDelegateReportMessage(t, delegateFinish{packet: resolution.packet}, report, output)
				var result sendMessageResult
				completeDelegateSendResult(&result, *resolution.packet)
				if result.Output != report || result.Action != "completed" {
					t.Fatalf("inline result = %#v", result)
				}
				var gotOutput, wantOutput any
				if err := json.Unmarshal(mustMarshalJSON(t, result.StructuredResult), &gotOutput); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(mustMarshalJSON(t, output), &wantOutput); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotOutput, wantOutput) {
					t.Fatalf("inline structured result = %#v, want %#v", gotOutput, wantOutput)
				}
				if _, err := resolution.commit.Complete(true); err != nil {
					t.Fatal(err)
				}
			}
			// An acknowledged plan must not append another report, even after restart.
			if _, err := deliverDelegatePacket(plan, receiver); err != nil {
				t.Fatal(err)
			}
			c = reopenDelegateController(t, c, path)
			if len(c.ReplayDeliveries()) != 0 || c.durable["dlg_target"].Generation != 1 || countDelegateRunFinished(t, c, "dlg_target") != 1 {
				t.Fatal("acknowledged generation replayed or changed")
			}
			owner, entries, err := transcript.OpenWriterForSession(ownerPath, "root-session")
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			wantEntries := 1
			if inline {
				wantEntries = 0
			}
			if len(entries) != wantEntries {
				t.Fatalf("owner transcript entries = %d, want %d", len(entries), wantEntries)
			}
			fold, err := attentionfold.Read(ownerPath, "root-session")
			if err != nil {
				t.Fatal(err)
			}
			if inline {
				if len(fold.Content) != 0 {
					t.Fatalf("inline delivery also notified owner: %#v", fold.Content)
				}
				return
			}
			if len(fold.Content) != 1 {
				t.Fatalf("owner report count = %d", len(fold.Content))
			}
			content := fold.Content[delegateAttentionID("dlg_target/delivery/1")].Text()
			_, body, ok := strings.Cut(content, ">")
			if !ok {
				t.Fatal("notification has no body")
			}
			body, ok = strings.CutSuffix(body, "</delegate-notification>")
			if !ok {
				t.Fatal("notification has no closing tag")
			}
			var delivered delegatestore.TerminalPacket
			if err := json.Unmarshal([]byte(body), &delivered); err != nil {
				t.Fatal(err)
			}
			assertDelegateReportMessage(t, delegateFinish{packet: &delivered}, report, output)
		})
	}
}

func TestDelegateReportMessagePreservesAcceptedCommunicate(t *testing.T) {
	const report = "Importer rejects missing seconds.\nparser.go:42 requires seconds.\nExporter remains unchecked."
	output := map[string]any{"message": "Parser findings", "data": map[string]any{"line": 42}, "artifacts": []string{"parser.go"}}
	for _, method := range []bool{false, true} {
		t.Run(map[bool]string{false: "function", true: "method"}[method], func(t *testing.T) {
			sess := newCompetingCommunicateSession(t, nil)
			execCommunicateCall(t, sess, "winner", communicateArgsFor(nil, "  "+report+"  ", output))
			loser := execCommunicateCall(t, sess, "loser", communicateArgsFor(nil, "Losing report", communicateDefaultEnvelope("Losing summary", map[string]any{"lost": true})))
			if loser["accepted"] != false {
				t.Fatalf("loser accepted: %#v", loser)
			}
			reply, accepted := sess.communicatedReply()
			if !accepted {
				t.Fatal("report not accepted")
			}
			var finish delegateFinish
			if method {
				finish = (&subagent{sess: sess}).buildDelegateFinish(reply, nil, nil)
			} else {
				finish = buildDelegateFinish(sess, reply, nil)
			}
			assertDelegateReportMessage(t, finish, report, output)
			if finish.outcome != delegatestore.OutcomeCompleted {
				t.Fatalf("outcome = %s", finish.outcome)
			}
		})
	}
}

func TestDelegateReportMessageShapes(t *testing.T) {
	for _, tc := range []struct {
		name, message, want string
		schema              map[string]any
		output              any
		present, valid      bool
	}{
		{name: "message only", message: "Human only", want: "Human only", output: communicateDefaultEnvelope("", nil)},
		{name: "fallback", want: "Fallback summary", output: communicateDefaultEnvelope("Fallback summary", nil), present: true, valid: true},
		{name: "custom message", message: "Human custom", want: "Human custom", schema: map[string]any{"type": "object"}, output: map[string]any{"message": "Machine custom", "count": 2}, present: true, valid: true},
		{name: "null", message: "Human null", want: "Human null", schema: map[string]any{"type": "null"}, output: json.RawMessage(`null`), present: true, valid: true},
		{name: "invalid", message: "Human invalid", want: "Human invalid", schema: map[string]any{"type": "object", "required": []string{"required_key"}}, output: map[string]any{"message": "Machine invalid"}, present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handlerSchema := tc.schema
			if tc.name == "invalid" {
				// Admit the object through the real handler, then exercise the
				// completion boundary's stricter descriptor validation separately.
				handlerSchema = map[string]any{"type": "object"}
			}
			sess := newCompetingCommunicateSession(t, handlerSchema)
			execCommunicateCall(t, sess, "shape", communicateArgsFor(tc.schema, tc.message, tc.output))
			descriptor := delegatestore.Descriptor{}
			if tc.schema != nil {
				descriptor.ResultSchema = mustMarshalJSON(t, tc.schema)
			}
			reply, _ := sess.communicatedReply()
			finish := (&subagent{sess: sess, stableDescriptor: &descriptor}).buildDelegateFinish(reply, nil, nil)
			var expected any
			if tc.present {
				expected = tc.output
			}
			assertDelegateReportMessage(t, finish, tc.want, expected)
			packet := finish.packet
			if !tc.present {
				if packet.StructuredResultValid != nil || packet.StructuredResultSource != "" || packet.StructuredResultReason != "" {
					t.Fatalf("unexpected structured metadata: %#v", packet)
				}
			} else {
				source := delegatestore.StructuredResultSourceDefaultEnvelope
				if tc.schema != nil {
					source = delegatestore.StructuredResultSourceSchema
				}
				if packet.StructuredResultSource != source || packet.StructuredResultValid == nil || *packet.StructuredResultValid != tc.valid {
					t.Fatalf("structured metadata: %#v", packet)
				}
				reason := ""
				if !tc.valid {
					reason = "schema_validation_failed"
				}
				if packet.StructuredResultReason != reason {
					t.Fatalf("reason = %q, want %q", packet.StructuredResultReason, reason)
				}
			}
		})
	}
}

func TestDelegateReportMessageNonReportOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		outcome delegatestore.OutcomeStatus
	}{
		{"error", errors.New("run failure"), delegatestore.OutcomeFailed},
		{"cancel", context.Canceled, delegatestore.OutcomeCancelled},
		{"exhaustion", &budgetExhaustionError{Budget: exhaustedBudgetTurns, Limit: 3}, delegatestore.OutcomeExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newCompetingCommunicateSession(t, nil)
			execCommunicateCall(t, sess, "report", communicateArgsFor(nil, "Earlier human report", communicateDefaultEnvelope("Earlier summary", nil)))
			for _, finish := range []delegateFinish{buildDelegateFinish(sess, "Run diagnostic", tc.err), (&subagent{sess: sess}).buildDelegateFinish("Run diagnostic", tc.err, nil)} {
				assertDelegateReportMessage(t, finish, "Run diagnostic", nil)
				if finish.outcome != tc.outcome {
					t.Fatalf("outcome = %s, want %s", finish.outcome, tc.outcome)
				}
			}
		})
	}
	assertDelegateReportMessage(t, buildDelegateFinish(nil, "No session diagnostic", nil), "No session diagnostic", nil)
	inputs := delegateTerminalRunInputs{result: "Existing evidence", communicated: true, structuredResult: "value", structuredResultPresent: true}
	before := inputs
	inputs.captureCommunicateReport(nil)
	if !reflect.DeepEqual(inputs, before) {
		t.Fatal("nil session changed run evidence")
	}
}

func TestDelegateReportMessageReusedRuntime(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	output := communicateDefaultEnvelope("First summary", map[string]any{"generation": 1})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return communicateWithStructured("First human report", output) },
	})
	// Exhaust the input and its one delegate nudge's bare-text retries without
	// reporting, then fail the following generation at the provider boundary.
	for range 2 * (turn.MaxBareTextRetries + 1) {
		fixture.adapter.appendSteps(func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("Unreported generation")}
		})
	}
	providerErr := llm.ErrorFromHTTPStatus("openai", 401, "fixture failure", nil, nil)
	fixture.client.Register(&failingRequestAdapter{fakeAdapter: fixture.adapter, failAt: fixture.adapter.scriptLen(), err: providerErr})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	runtime := sub.sess
	reply, _ := runtime.communicatedReply()
	assertDelegateReportMessage(t, sub.buildDelegateFinish(reply, nil, nil), "First human report", output)
	for index, input := range []string{"Next generation without report", "Next generation with provider error"} {
		sendAndAcknowledge(t, root, fixture.delegateID, input)
		waitForStableSupervisionRun(t, root, fixture.childID)
		current := root.subagents.get(fixture.childID)
		if current.sess != runtime {
			t.Fatal("runtime was not reused")
		}
		if runtime.communicated() {
			t.Fatal("new generation inherited a report")
		}
		current.mu.Lock()
		result, runErr := current.result, current.err
		current.mu.Unlock()
		wantErr := errBareTextWithoutResultTool
		if index == 1 {
			wantErr = providerErr
		}
		if !errors.Is(runErr, wantErr) {
			t.Fatalf("generation %d error = %v, want %v", index+2, runErr, wantErr)
		}
		finish := current.buildDelegateFinish(result, runErr, nil)
		if finish.outcome != delegatestore.OutcomeFailed {
			t.Fatalf("outcome = %s, want failed", finish.outcome)
		}
		if string(finish.packet.Message) == `"First human report"` || len(finish.packet.StructuredResult) != 0 {
			t.Fatalf("inherited packet: %#v", finish.packet)
		}
	}
}

// A parent may bind a child to its next run while a turn of the child's last run
// still reports, plans requests or saves its config. Nothing orders the two, so
// under the race detector each pair fails if they share an unguarded field.
func TestDelegateReportBindingMayChangeDuringAChildTurn(t *testing.T) {
	// Not parallel: the detector blames a race on whichever tests are running.
	for name, turn := range map[string]func(*Session){
		"activity report":    func(s *Session) { s.noteParentJobActivity(jobPhaseToolRunning) },
		"intent report":      func(s *Session) { s.noteParentJobIntent("reading files") },
		"human partner test": func(s *Session) { s.isInteractiveRoot(); s.hasHumanPartnerToAsk() },
		"continuation plan":  func(s *Session) { model.SelectContinuationAnchor(s.configSnapshot().SystemPromptAsUser, nil) },
		"config snapshot":    func(s *Session) { _ = s.cfg.toSnapshot() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWedgedDelegateFixture(t, "dlg_rebound")
			bind := func() { bindDelegateActivityToOwner(f.child, f.root.delegateController, f.lease, f.root) }
			bind()
			start := make(chan struct{})
			var both sync.WaitGroup
			both.Go(func() { <-start; turn(f.child) })
			both.Go(func() { <-start; bind() })
			close(start)
			both.Wait()
		})
	}
}

// A report whose binding was read just before the child was bound to its next run
// still names the old run, so it cannot change what the new run shows. Not
// parallel: the fixture shortens the close budget of the whole process.
func TestDelegateReportFromAnEarlierBindingLeavesTheNewRunAlone(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_rebound")
	c := f.root.delegateController
	bindDelegateActivityToOwner(f.child, c, f.lease, f.root)
	f.child.noteParentJobIntent("first run")
	c.mu.Lock()
	if got := c.durable[f.delegateID].LatestIntent; got != "first run" {
		c.mu.Unlock()
		t.Fatalf("intent while the run is current = %q, want the reported one", got)
	}
	next := delegateLease{delegateID: f.delegateID, generation: f.lease.generation + 1}
	aggregate, live := c.durable[f.delegateID], c.live[f.delegateID]
	aggregate.Generation, aggregate.Phase = next.generation, delegatestore.PhaseRunning
	live.binding = readyDelegateBinding(next, f.child)
	c.mu.Unlock()

	f.child.noteParentJobIntent("late from the first run")
	c.mu.Lock()
	got := c.durable[f.delegateID].LatestIntent
	c.mu.Unlock()
	if got != "first run" {
		t.Fatalf("intent after a late report = %q, want it unchanged", got)
	}
	bindDelegateActivityToOwner(f.child, c, next, f.root)
	f.child.noteParentJobIntent("second run")
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.durable[f.delegateID].LatestIntent; got != "second run" {
		t.Fatalf("intent after the new binding = %q, want the new run's report", got)
	}
}

const (
	delegateReportWholeTestMaxChars = 50_000
	delegateReportWithinBudgetChars = 49_400
	delegateReportOverBudgetChars   = 50_400
	reportHeadMarker                = "REPORT_HEAD_MARKER_UNIQUE"
	reportTailMarker                = "REPORT_TAIL_MARKER_UNIQUE"
)

var retainedArtifactRefPattern = regexp.MustCompile(`artifact:[0-9a-f]{32}`)

// reportWithMarkers builds a report of exactly size characters with unique
// head and tail sentinels, so a delivery test can tell a whole report from a
// cut one without reading product copy.
func reportWithMarkers(size int) string {
	fill := size - len(reportHeadMarker) - len(reportTailMarker) - 1
	if fill < 0 {
		panic("report size too small")
	}
	return reportHeadMarker + strings.Repeat("r", fill) + "\n" + reportTailMarker
}

// runLargeDelegateReportDelivery drives the report's real delivery path: a root
// starts a background delegate with the real delegate tool, then sends it a
// second message with a positive wait through the real delegate_send tool. The
// first generation's small report is released only after the send has begun
// waiting, so it is held for the parent's turn and carried ahead of the report.
func runLargeDelegateReportDelivery(t *testing.T, report string) (*Session, string) {
	t.Helper()
	releaseFirstReport := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirstReport) }) }
	t.Cleanup(release)

	adapter := newMessagingAdapter("Do the first part.")
	adapter.script("root",
		func(llm.Request) llm.Response { return delegateToolResponse("create", "Do the first part.") },
		func(req llm.Request) llm.Response {
			id := deferredHeadDelegateID.FindString(deferredHeadToolResults(req.Messages))
			return delegateSendResponse("send", id, "Do the second part.", 60_000)
		})
	adapter.script("Do the first part.",
		func(llm.Request) llm.Response {
			<-releaseFirstReport
			return agenttest.ToolCallResponse(communicateCall("child_first", "first generation report"))
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("child_second", report))
		})

	var sess *Session
	firstReportDeferred := make(chan struct{})
	var deferredOnce sync.Once
	sess = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
		cfg.testOnly.delegateDeliveryClassified = func(s *Session, deferred bool) {
			if s == sess && deferred {
				deferredOnce.Do(func() { close(firstReportDeferred) })
			}
		}
		cfg.testOnly.delegateSendBeforePositiveWaitAdmission = func() {
			release()
			select {
			case <-firstReportDeferred:
			case <-time.After(10 * time.Second):
			}
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.requestsFor("root")
	if len(requests) == 0 {
		t.Fatal("the parent made no model requests")
	}
	sendResult := lastToolResultText(requests[len(requests)-1].Messages)
	if sendResult == "" {
		t.Fatal("the parent never received the delegate_send reply")
	}
	return sess, sendResult
}

// The report's real delivery path is the delegate_send tool result. A report
// whose complete formatted result fits the documented budget must arrive
// whole: both sentinels present, no retained-artifact capability, and the
// earlier report still ahead of it.
func TestDelegateReportArrivesWholeWithinDeliveryBudget(t *testing.T) {
	t.Parallel()
	report := reportWithMarkers(delegateReportWithinBudgetChars)
	_, sendResult := runLargeDelegateReportDelivery(t, report)
	if delivered := utf8.RuneCountInString(sendResult); delivered > delegateReportWholeTestMaxChars {
		t.Fatalf("fixture delivery is %d characters, over the %d budget; resize the report so this case proves a within-budget delivery", delivered, delegateReportWholeTestMaxChars)
	}
	for _, marker := range []string{reportHeadMarker, reportTailMarker} {
		if !strings.Contains(sendResult, marker) {
			t.Fatalf("delegate_send result lost %s (delivered %d characters)", marker, len(sendResult))
		}
	}
	if ref := retainedArtifactRefPattern.FindString(sendResult); ref != "" {
		t.Fatalf("within-budget report was cut and retained at %s", ref)
	}
	earlierAt := strings.Index(sendResult, "first generation report")
	reportAt := strings.Index(sendResult, report)
	if earlierAt < 0 || reportAt < 0 || earlierAt > reportAt {
		t.Fatalf("delegate_send result did not carry the earlier report ahead of the report (earlier=%d report=%d)", earlierAt, reportAt)
	}
	if !strings.Contains(sendResult, report) {
		t.Fatalf("delegate_send result did not carry the report exactly")
	}
}

// Past the budget, the retained-artifact route must stay recoverable: the
// delivered text is the truncated tail of the complete reply, the artifact
// holds the complete reply, and the lost head and earlier report are findable
// through the real read_transcript search.
func TestDelegateReportPastDeliveryBudgetCarriesRetainedArtifact(t *testing.T) {
	t.Parallel()
	report := reportWithMarkers(delegateReportOverBudgetChars)
	root, sendResult := runLargeDelegateReportDelivery(t, report)
	ref := retainedArtifactRefPattern.FindString(sendResult)
	if ref == "" {
		t.Fatalf("over-budget report carried no retained-artifact capability:\n%.400s", sendResult)
	}
	if strings.Contains(sendResult, reportHeadMarker) {
		t.Fatalf("fixture delivered the report head, so this case did not exercise the cut")
	}
	if !strings.Contains(sendResult, reportTailMarker) {
		t.Fatalf("truncated result lost the report tail; the existing TruncTail shape did not hold")
	}
	complete := retainedArtifactText(t, root, ref)
	if kept := retainedSuffixLength(complete, sendResult); kept != delegateReportWholeTestMaxChars {
		t.Fatalf("truncation kept %d characters, want the documented %d", kept, delegateReportWholeTestMaxChars)
	}
	requireArtifactSearch(t, root, ref, reportHeadMarker)
	requireArtifactSearch(t, root, ref, "first generation report")
}

// retainedArtifactText reads the complete formatted reply the retained-artifact
// capability holds.
func retainedArtifactText(t *testing.T, root *Session, ref string) string {
	t.Helper()
	file, err := root.artifactStore.Open(ref)
	if err != nil {
		t.Fatalf("open retained artifact: %v", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read retained artifact: %v", err)
	}
	return string(data)
}

// retainedSuffixLength returns the longest suffix of complete that appears in
// delivered. With TruncTail that is exactly the delivered character budget.
func retainedSuffixLength(complete, delivered string) int {
	runes := []rune(complete)
	low, high, best := 1, len(runes), 0
	for low <= high {
		mid := (low + high) / 2
		if strings.Contains(delivered, string(runes[len(runes)-mid:])) {
			best = mid
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best
}

// requireArtifactSearch proves pattern survives in the retained artifact, so
// the delivered result's lost text is recoverable through the real
// read_transcript route.
func requireArtifactSearch(t *testing.T, root *Session, ref, pattern string) {
	t.Helper()
	var search retainedoutput.SearchEnvelope
	readBoundTranscript(t, root.transcriptSources(), map[string]any{
		"transcript_ref": ref,
		"output_match":   pattern,
	}, &search)
	if len(search.Matches) != 1 || !search.SearchComplete {
		t.Fatalf("artifact search %q = %#v, want one match and a complete search", pattern, search)
	}
}

func TestFormatDelegateSendDeduplicatesActionStatus(t *testing.T) {
	t.Parallel()
	// Case 1: Action == Status ("completed" == "completed")
	out := delegateSendResult{
		DelegateID: "dlg_dedup_1",
		Action:     "completed",
		Status:     "completed",
	}
	formatted := formatDelegateSend(out)
	if !strings.Contains(formatted, "[delegate_id dlg_dedup_1 · completed]") {
		t.Errorf("formatted footer = %q, want '[delegate_id dlg_dedup_1 · completed]'", formatted)
	}
	if strings.Contains(formatted, "completed · completed") {
		t.Errorf("formatted footer stutters: %q", formatted)
	}

	// Case 2: Action != Status ("delivered" != "completed")
	outDiff := delegateSendResult{
		DelegateID: "dlg_dedup_2",
		Action:     "delivered",
		Status:     "completed",
	}
	formattedDiff := formatDelegateSend(outDiff)
	if !strings.Contains(formattedDiff, "[delegate_id dlg_dedup_2 · delivered · completed]") {
		t.Errorf("formatted footer = %q, want '[delegate_id dlg_dedup_2 · delivered · completed]'", formattedDiff)
	}
}

// A failed run's error text is bounded without splitting a character: a
// byte cut at the limit could leave half a rune, which the journal and the
// wire would then carry as invalid UTF-8.
func TestBoundedFinishTextKeepsWholeRunes(t *testing.T) {
	t.Parallel()
	// "€" is three bytes, so the limit lands mid-rune and the cut must walk back.
	long := strings.Repeat("€", delegateFinishReasonLimit)
	got := boundedFinishText("  " + long + "  ")
	if !utf8.ValidString(got) || len(got) > delegateFinishReasonLimit || got == "" {
		t.Fatalf("bounded text: %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
	if boundedFinishText("  provider returned 500 \n") != "provider returned 500" {
		t.Fatalf("short text should come back trimmed")
	}
}

// The run error's first line is the failed outcome's error, and the packet
// metadata carries it, so crash replay (delegatePreparedFinish) restores it.
func TestFailedRunCarriesItsErrorThroughReplay(t *testing.T) {
	t.Parallel()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500\nretry-after: 30")})
	if finish.outcome != delegatestore.OutcomeFailed || finish.errorText != "provider returned 500" {
		t.Fatalf("finish outcome=%q error=%q", finish.outcome, finish.errorText)
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(finish.packet.Metadata, &metadata); err != nil || metadata.Error != "provider returned 500" {
		t.Fatalf("metadata error=%q (%v)", metadata.Error, err)
	}
	if replayed := delegateFinishFromCore(delegatetree.PreparedFinish(*finish.packet)); replayed.errorText != "provider returned 500" {
		t.Fatalf("replayed error=%q", replayed.errorText)
	}
	// A leading newline is not an empty first line.
	if leading := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("\n  provider returned 500\nmore")}); leading.errorText != "provider returned 500" {
		t.Fatalf("leading-newline error=%q", leading.errorText)
	}
	reported := delegateFinishFromRun(delegateTerminalRunInputs{result: "done", communicated: true})
	if reported.errorText != "" {
		t.Fatalf("a reported run has no error, got %q", reported.errorText)
	}
}

// The controller stamps a failed finish's error on the RunFinished event it
// appends, as it stamps an exhausted one's budget.
func TestFinishEventsCarryAFailedRunsError(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	finish := delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "failed", errorText: "provider returned 500"}
	events := delegateFinishMetadataEvents(
		[]delegatestore.Event{delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), finish.outcome, delegatestore.DispositionTerminalError, finish.reason, time.Time{}, "", nil)},
		lease, finish, finish.outcome, finish.reason,
	)
	if got := events[0].RunFinished.Outcome.Error; got != "provider returned 500" {
		t.Fatalf("finish event error=%q", got)
	}
	stopped := delegateFinishMetadataEvents(
		[]delegatestore.Event{delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), delegatestore.OutcomeCancelled, delegatestore.DispositionTerminalError, "cancelled", time.Time{}, "", nil)},
		lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, errorText: "context canceled"}, delegatestore.OutcomeCancelled, "cancelled",
	)
	if got := stopped[0].RunFinished.Outcome.Error; got != "" {
		t.Fatalf("a cancelled finish carries no error, got %q", got)
	}
}

// A failed run's reason is a code that says which failure it was (#3327): a
// run that errored is run_error, and one that ended without reporting,
// with no error, is ended_without_report. Neither says the bare "failed",
// which the outcome already says.
func TestFailedRunReasonNamesTheFailure(t *testing.T) {
	t.Parallel()
	errored := delegateFinishFromRun(delegateTerminalRunInputs{runErr: errors.New("provider returned 500")})
	if errored.outcome != delegatestore.OutcomeFailed || errored.reason != "run_error" {
		t.Fatalf("errored run outcome=%q reason=%q, want failed/run_error", errored.outcome, errored.reason)
	}
	silent := delegateFinishFromRun(delegateTerminalRunInputs{result: "I looked around."})
	if silent.outcome != delegatestore.OutcomeFailed || silent.reason != "ended_without_report" || silent.errorText != "" {
		t.Fatalf("silent run outcome=%q reason=%q error=%q, want failed/ended_without_report and no error", silent.outcome, silent.reason, silent.errorText)
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(errored.packet.Metadata, &metadata); err != nil || metadata.Reason != "run_error" {
		t.Fatalf("metadata reason=%q (%v), want run_error", metadata.Reason, err)
	}
	if silentMap := decodeDelegatePacketMetadata(t, *silent.packet); silentMap["silent_failure"] != nil {
		t.Fatalf("silent finish without run evidence gained silent_failure metadata: %v", silentMap)
	}
}

// A delegate that stops a second time without calling communicate after its
// one runtime reminder settles failed/ended_without_report with an empty
// error. Its terminal record must carry the final provider attempt's evidence
// and the reminder delivery so the stop is diagnosable without API logging.
func TestDelegateSilentSecondStopRecordsProviderEvidence(t *testing.T) {
	t.Parallel()
	toolRound := func(t *testing.T, sess *Session, callID string, inputTokens int) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			sub := sess.getSub(req.SessionID)
			if sub == nil || sub.sess == nil {
				t.Errorf("request for unknown child session %q", req.SessionID)
				return agenttest.EmptyResponse()
			}
			// A non-terminal watch tick with no live timer ends the input turn
			// after its tool result, and the notification turn it wakes stands
			// down without a model call.
			sub.sess.enqueueJobNotification(delivery.JobNotification{
				Kind:    delivery.JobNotificationKindWatch,
				JobID:   "silent-watch",
				WatchID: "stale-timer",
				Status:  delivery.JobNotificationEventWatch,
			})
			resp := agenttest.ToolCallResponse(llm.ToolCallData{
				ID: callID, Name: "job_list", Arguments: json.RawMessage(`{}`), Type: "function",
			})
			resp.Finish = llm.FinishReason{Reason: llm.FinishReasonToolCalls}
			resp.Usage = llm.Usage{InputTokens: inputTokens, OutputTokens: 7, TotalTokens: inputTokens + 7}
			return resp
		}
	}

	t.Run("silent second stop", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(sess *Session) []func(llm.Request) llm.Response {
			return []func(llm.Request) llm.Response{
				toolRound(t, sess, "list-1", 11),
				toolRound(t, sess, "list-2", 23),
			}
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 2 {
			t.Fatalf("provider requests = %d, want one per stop without extra model calls", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 1 {
			t.Fatalf("delegate reminder turns = %d, want exactly one", nudges)
		}
		aggregate := foldedDelegateAggregate(t, sess, result.DelegateID)
		evidence := silentFailureEvidenceFor(t, aggregate)
		if evidence.usage["input_tokens"] != float64(23) || evidence.usage["output_tokens"] != float64(7) || evidence.usage["total_tokens"] != float64(30) {
			t.Fatalf("last_model_attempt attempt_usage = %v, want the final response's 23/7/30, not cumulative usage", evidence.usage)
		}
		cumulative, ok := evidence.metadata["cumulative_usage"].(map[string]any)
		if !ok || cumulative["input_tokens"] == evidence.usage["input_tokens"] {
			t.Fatalf("cumulative_usage = %v, want a run total distinct from the final attempt's usage", cumulative)
		}
		if evidence.silent["reminder_delivered"] != true {
			t.Fatalf("silent_failure reminder_delivered = %v, want true", evidence.silent["reminder_delivered"])
		}
		prior, ok := evidence.silent["prior_turn_hit_empty_retry_limit"]
		if !ok || prior != false {
			t.Fatalf("silent_failure prior_turn_hit_empty_retry_limit = %v (present=%t), want false", prior, ok)
		}
	})

	t.Run("prior empty exhaustion stays distinct and next generation has fresh evidence", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(sess *Session) []func(llm.Request) llm.Response {
			steps := make([]func(llm.Request) llm.Response, 0, 7)
			for range 4 {
				steps = append(steps, func(llm.Request) llm.Response { return agenttest.EmptyResponse() })
			}
			return append(steps,
				toolRound(t, sess, "list-after-empty", 29),
				toolRound(t, sess, "second-gen-1", 31),
				toolRound(t, sess, "second-gen-2", 37),
			)
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 5 {
			t.Fatalf("first generation provider requests = %d, want four empty attempts and one recovery tool round", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 1 {
			t.Fatalf("first generation delegate reminder turns = %d, want exactly one", nudges)
		}
		first := foldedDelegateAggregate(t, sess, result.DelegateID)
		firstEvidence := silentFailureEvidenceFor(t, first)
		if got := firstEvidence.usage["input_tokens"]; got != float64(29) {
			t.Fatalf("first last_model_attempt input tokens = %v, want 29 from the final recovery response", got)
		}
		if firstEvidence.silent["prior_turn_hit_empty_retry_limit"] != true {
			t.Fatalf("first prior_turn_hit_empty_retry_limit = %v, want true for the masked pre-reminder retry limit", firstEvidence.silent["prior_turn_hit_empty_retry_limit"])
		}
		if firstEvidence.silent["reminder_delivered"] != true {
			t.Fatalf("first reminder_delivered = %v, want true", firstEvidence.silent["reminder_delivered"])
		}

		outcome := (delegateRuntime{owner: sess}).send(context.Background(), result.DelegateID, "inspect again", 60_000)
		if outcome.result.Err != nil {
			t.Fatalf("second generation send: %v", outcome.result.Err)
		}
		abortUnpersistedDelegateOutcome(t, outcome)
		if got := len(adapter.Requests()); got != 7 {
			t.Fatalf("provider requests after second generation = %d, want the first generation's 5 plus two tool rounds", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 2 {
			t.Fatalf("delegate reminder turns after second generation = %d, want one per silent generation", nudges)
		}
		second := foldedDelegateAggregate(t, sess, result.DelegateID)
		secondEvidence := silentFailureEvidenceFor(t, second)
		if secondEvidence.usage["input_tokens"] != float64(37) || secondEvidence.usage["output_tokens"] != float64(7) || secondEvidence.usage["total_tokens"] != float64(44) {
			t.Fatalf("second last_model_attempt attempt_usage = %v, want only the second generation's final 37/7/44", secondEvidence.usage)
		}
		if secondEvidence.silent["prior_turn_hit_empty_retry_limit"] != false {
			t.Fatalf("second prior_turn_hit_empty_retry_limit = %v, want false without stale first-generation evidence", secondEvidence.silent["prior_turn_hit_empty_retry_limit"])
		}
		if secondEvidence.silent["reminder_delivered"] != true {
			t.Fatalf("second reminder_delivered = %v, want true", secondEvidence.silent["reminder_delivered"])
		}
	})

	t.Run("successful report carries no silent-failure evidence", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(*Session) []func(llm.Request) llm.Response {
			return []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return agenttest.FinalResponse("reported") },
			}
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 1 {
			t.Fatalf("provider requests = %d, want 1", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 0 {
			t.Fatalf("delegate reminder turns = %d, want 0", nudges)
		}
		aggregate := delegateAggregateSnapshot(t, sess.delegateController, result.DelegateID)
		if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted {
			t.Fatalf("reported outcome = %#v, want completed", aggregate.LatestOutcome)
		}
		if aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketReported {
			t.Fatalf("reported packet = %#v, want reported", aggregate.LatestPacket)
		}
		if metadata := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket); metadata["silent_failure"] != nil {
			t.Fatalf("successful report gained silent_failure metadata: %v", metadata)
		}
	})

	t.Run("empty exhaustion still ends run_error", func(t *testing.T) {
		sess, adapter := newScriptedDelegateSession(t, func(*Session) []func(llm.Request) llm.Response {
			steps := make([]func(llm.Request) llm.Response, 0, 8)
			for range 8 {
				steps = append(steps, func(llm.Request) llm.Response { return agenttest.EmptyResponse() })
			}
			return steps
		})
		result := spawnRuntimeDelegate(t, sess, delegateArgs{Task: "inspect the workspace"})
		waitForRuntimeSubagent(t, sess, result.ChildSessionID)
		if got := len(adapter.Requests()); got != 8 {
			t.Fatalf("provider requests = %d, want two exhausted empty-response turns", got)
		}
		if nudges := delegateNudgeTurns(t, sess, result.ChildSessionID); nudges != 1 {
			t.Fatalf("delegate reminder turns = %d, want exactly one", nudges)
		}
		aggregate := delegateAggregateSnapshot(t, sess.delegateController, result.DelegateID)
		if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed ||
			aggregate.LatestOutcome.Reason != "run_error" || aggregate.LatestOutcome.Error == "" {
			t.Fatalf("empty exhaustion outcome = %#v, want failed/run_error with its error preserved", aggregate.LatestOutcome)
		}
		if aggregate.LatestPacket == nil {
			t.Fatal("empty exhaustion terminal packet missing")
		}
		if metadata := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket); metadata["silent_failure"] != nil {
			t.Fatalf("empty exhaustion gained silent_failure metadata: %v", metadata)
		}
	})
}

func newScriptedDelegateSession(t *testing.T, steps func(*Session) []func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	adapter := newFakeAdapter("openai")
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.3-codex")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	drainEvents(sess)
	t.Cleanup(sess.Close)
	adapter.setSteps(steps(sess))
	return sess, adapter
}

func delegateNudgeTurns(t *testing.T, sess *Session, childSessionID string) int {
	t.Helper()
	sub := sess.getSub(childSessionID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("child session %q unavailable", childSessionID)
	}
	sub.sess.mu.Lock()
	nudges := 0
	for _, turn := range sub.sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindDelegateNudge {
			nudges++
		}
	}
	sub.sess.mu.Unlock()
	return nudges
}

func foldedDelegateAggregate(t *testing.T, sess *Session, delegateID string) delegatestore.Aggregate {
	t.Helper()
	events, err := delegatestore.ReadEvents(schema.SessionDelegateJournalPath(sess.stateDir, sess.ID()))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	folded, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	aggregate, ok := folded[delegateID]
	if !ok || aggregate == nil {
		t.Fatalf("delegate %q missing from folded journal", delegateID)
	}
	return *aggregate
}

type silentFailureEvidence struct {
	metadata map[string]any
	silent   map[string]any
	usage    map[string]any
}

func silentFailureEvidenceFor(t *testing.T, aggregate delegatestore.Aggregate) silentFailureEvidence {
	t.Helper()
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed ||
		aggregate.LatestOutcome.Reason != "ended_without_report" || aggregate.LatestOutcome.Error != "" {
		t.Fatalf("silent outcome = %#v, want failed/ended_without_report with empty error", aggregate.LatestOutcome)
	}
	if aggregate.LatestPacket == nil || aggregate.LatestPacket.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("silent packet = %#v, want terminal error", aggregate.LatestPacket)
	}
	metadata := decodeDelegatePacketMetadata(t, *aggregate.LatestPacket)
	silent, ok := metadata["silent_failure"].(map[string]any)
	if !ok {
		t.Fatalf("terminal metadata missing silent_failure evidence: %v", metadata)
	}
	attempt, ok := silent["last_model_attempt"].(map[string]any)
	if !ok {
		t.Fatalf("silent_failure missing last_model_attempt: %v", silent)
	}
	if attempt["finish_reason"] != llm.FinishReasonToolCalls || attempt["empty_content"] != false {
		t.Fatalf("last_model_attempt = %v, want non-empty tool_calls attempt", attempt)
	}
	usage, ok := attempt["attempt_usage"].(map[string]any)
	if !ok {
		t.Fatalf("last_model_attempt missing attempt_usage: %v", attempt)
	}
	return silentFailureEvidence{metadata: metadata, silent: silent, usage: usage}
}

// TestCovToolBatchPanicError_Error covers toolBatchPanicError with an error value.
func TestCovToolBatchPanicError_Error(t *testing.T) {
	t.Parallel()
	err := context.DeadlineExceeded
	got := toolBatchPanicError(err)
	if !errors.Is(got, err) {
		t.Fatalf("expected same error, got %v", got)
	}
}

// TestCovToolBatchPanicError_NonError covers toolBatchPanicError with a non-error
// value — it should re-panic.
func TestCovToolBatchPanicError_NonError(t *testing.T) {
	t.Parallel()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic for non-error value")
		}
		if s, ok := r.(string); !ok || s != "boom" {
			t.Fatalf("expected 'boom' panic, got %v", r)
		}
	}()
	toolBatchPanicError("boom")
}

// TestCovDelegateFinish_NilSession covers buildDelegateFinish with nil session.
func TestCovDelegateFinish_NilSession(t *testing.T) {
	t.Parallel()
	finish := buildDelegateFinish(nil, "result", nil)
	if finish.outcome != delegatestore.OutcomeFailed || finish.disposition != delegatestore.DispositionTerminalError || finish.reason != "ended_without_report" {
		t.Fatalf("unreported finish = outcome:%q disposition:%q reason:%q", finish.outcome, finish.disposition, finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("unreported packet = %+v, want terminal error", finish.packet)
	}
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil || message != "result" {
		t.Fatalf("unreported packet message = %q, err=%v, want result", message, err)
	}

	const report = "accepted human report"
	const reply = "generic reported result"
	sess := &Session{}
	if !sess.acceptCommunicateTerminal(context.Background(), report, reply, "", nil) {
		t.Fatal("terminal report was not accepted")
	}
	reported := buildDelegateFinish(sess, reply, nil)
	if reported.outcome != delegatestore.OutcomeCompleted || reported.disposition != delegatestore.DispositionReported || reported.reason != "" {
		t.Fatalf("reported finish = outcome:%q disposition:%q reason:%q", reported.outcome, reported.disposition, reported.reason)
	}
	if reported.packet == nil || reported.packet.Kind != delegatestore.PacketReported {
		t.Fatalf("reported packet = %+v, want reported", reported.packet)
	}
	if err := json.Unmarshal(reported.packet.Message, &message); err != nil || message != report {
		t.Fatalf("reported packet message = %q, err=%v, want %q", message, err, report)
	}
}

// TestCovDelegateFinish_WithError covers buildDelegateFinish with error
func TestCovDelegateFinish_WithError(t *testing.T) {
	t.Parallel()
	finish := buildDelegateFinish(&Session{comm: communicateResult{phase: commBoundarySettled}}, "", context.DeadlineExceeded)
	if finish.outcome != delegatestore.OutcomeFailed || finish.disposition != delegatestore.DispositionTerminalError || finish.reason != "run_error" {
		t.Fatalf("error finish = outcome:%q disposition:%q reason:%q", finish.outcome, finish.disposition, finish.reason)
	}
	if finish.packet == nil || finish.packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("error packet = %+v, want terminal error", finish.packet)
	}
	var message string
	if err := json.Unmarshal(finish.packet.Message, &message); err != nil || message != context.DeadlineExceeded.Error() {
		t.Fatalf("error packet message = %q, err=%v, want %q", message, err, context.DeadlineExceeded)
	}
}

// Only an explicit opt-in may send the parent's conversation to a delegate.
// Completed tool exchanges must survive, while the in-flight spawn must not.
func TestDelegateForkContext_OptInHistory(t *testing.T) {
	t.Parallel()
	for _, option := range []any{nil, false, true} {
		name := "default"
		if option != nil {
			name = map[bool]string{false: "clean", true: "fork"}[option.(bool)]
		}
		t.Run(name, func(t *testing.T) {
			root, client, _ := newDelegateResourceBootstrapSession(t)
			adapter := newTask6FrozenDescriptorAdapter()
			client.Register(adapter)
			t.Cleanup(adapter.releaseRun)
			root.appendTurn(schema.TurnUserInput, llm.User("parent-context-sentinel"))
			root.appendTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("image-sentinel"), MediaType: "image/png"}}}})
			completed := schema.NewTurn(schema.TurnAssistant, forkContextToolCall("completed", "read_file"))
			completed.ResponseID = "parent-response-anchor"
			completed.ResponseFinishReason = llm.FinishReasonToolCalls
			completed.Usage = llm.Usage{TotalTokens: 999}
			root.recordTurn(completed, completed)
			root.appendTurn(schema.TurnTool, llm.ToolResult("completed", "parent-result-sentinel", true))
			root.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
			recordDrainedSteering(t, root, root.drainSteeringForCommunicate())
			root.appendTurn(schema.TurnUserInput, llm.User("current-input-sentinel"))
			root.appendTurn(schema.TurnAssistant, forkContextToolCall("pending-spawn", "delegate"))
			// A model setting can change while a tool is still executing.
			root.appendTurn(schema.TurnModelSwitch, llm.System("model-marker-sentinel"))

			params := map[string]any{"prompt": "child-assignment-sentinel", "delegation_allowance": float64(0)}
			if option != nil {
				params["fork_context"] = option
			}
			args, err := decodeDelegateArgs(params)
			if err != nil {
				t.Fatal(err)
			}
			result := root.createDelegate(context.Background(), args)
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			request := testwait.Receive(t, "the child's first request", adapter.entered)
			wantHistory := option == true
			for _, marker := range []string{"parent-context-sentinel", "current-input-sentinel"} {
				if got := requestContainsText(request, marker); got != wantHistory {
					t.Errorf("inherited %s = %v, want %v", marker, got, wantHistory)
				}
			}
			if !requestContainsText(request, "child-assignment-sentinel") {
				t.Error("child assignment missing")
			}
			foundToolResult := false
			foundImage := false
			for _, message := range request.Messages {
				for _, part := range message.Content {
					if part.Image != nil && string(part.Image.Data) == "image-sentinel" {
						foundImage = true
					}
					if part.ToolResult != nil && part.ToolResult.ToolCallID == "completed" && part.ToolResult.Content == "parent-result-sentinel" {
						foundToolResult = true
					}
					if part.ToolCall != nil && part.ToolCall.ID == "pending-spawn" {
						t.Error("unfinished spawn call reached the child")
					}
				}
			}
			if foundToolResult != wantHistory {
				t.Errorf("inherited completed tool result = %v, want %v", foundToolResult, wantHistory)
			}
			if foundImage != wantHistory {
				t.Errorf("inherited image = %v, want %v", foundImage, wantHistory)
			}
			child := root.getSub(result.ChildSessionID).sess
			inherited := len(requestNoticeSchemas(request, "read_transcript"))
			child.steerToolRoundSchemaDisclosures(toolRoundDisclosures{needReadTranscript: true})
			fresh := 0
			for _, notice := range child.SteeringQueueSnapshot() {
				fresh += len(schemaItemsInText(notice.Text, "read_transcript"))
			}
			if (inherited == 1) != wantHistory || inherited+fresh != 1 {
				t.Errorf("fork_context=%v: inherited %d definitions, queued %d", option, inherited, fresh)
			}
			meta := child.Meta()
			if !meta.IsSubagent || meta.OriginalPrompt != "child-assignment-sentinel" || meta.CumulativeUsage.TotalTokens != 0 {
				t.Errorf("child identity or accounting inherited: %+v", meta)
			}
			if child.reg.Get("ask_user") != nil || child.reg.Get("delegate") != nil {
				t.Error("leaf child gained parent tools")
			}
			if failures, measured := child.FailedToolCallsSnapshot(); !measured || failures != 0 {
				t.Errorf("child charged for parent's tool failure: %d, measured=%v", failures, measured)
			}
			data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, child.id), "")
			if err != nil {
				t.Fatal(err)
			}
			foundInheritedFinishReason := false
			for _, entry := range data.Entries {
				if entry.Turn.ResponseID == "parent-response-anchor" {
					t.Error("parent continuation anchor copied into child")
				}
				if entry.Turn.ResponseFinishReason == llm.FinishReasonToolCalls {
					foundInheritedFinishReason = true
				}
			}
			if foundInheritedFinishReason != wantHistory {
				t.Errorf("fork_context=%v inherited finish reason = %v, want %v", option, foundInheritedFinishReason, wantHistory)
			}
		})
	}
}

func TestDelegateForkContext_DescendantsStartClean(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.appendTurn(schema.TurnUserInput, llm.User("ancestor-context-sentinel"))
	grandchild := newTask6FrozenDescriptorAdapter()
	t.Cleanup(grandchild.releaseRun)
	var constructed atomic.Int32
	root.cfg.testOnly.childClientFactory = func() *llm.Client {
		client := llm.NewClient()
		if constructed.Add(1) == 1 {
			client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
				message := forkContextToolCall("nested-spawn", "delegate")
				message.Content[0].ToolCall.Arguments = []byte(`{"prompt":"grandchild-unit-sentinel","delegation_allowance":0}`)
				return llm.Response{Message: message}
			}, func(llm.Request) llm.Response { return agenttest.FinalResponse("child finished") }))
		} else {
			client.Register(grandchild)
		}
		return client
	}
	result := root.createDelegate(context.Background(), delegateArgs{Task: "middle-assignment-sentinel", ForkContext: true, DelegationAllowance: new(1)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	req := testwait.Receive(t, "the grandchild's first request", grandchild.entered)
	if requestContainsText(req, "ancestor-context-sentinel") || requestContainsText(req, "middle-assignment-sentinel") || !requestContainsText(req, "grandchild-unit-sentinel") {
		t.Fatal("grandchild inherited context without opting in")
	}
}

func removeClosedFixtureTranscript(t *testing.T, stateDir, id string) string {
	t.Helper()
	path := transcriptPath(stateDir, id)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDelegateForkContext_RejectsMismatchedSourceTranscript(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	if err := root.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(removeClosedFixtureTranscript(t, root.stateDir, root.id), transcript.Header{SessionID: identifier.MustNewSessionID()})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := root.snapshotDelegateContextWithWorkspace(); err == nil {
		t.Fatal("fork accepted another session's transcript")
	}
}

// A cold delegate resumes from its own saved snapshot, even after its parent
// has continued. Parent compaction controls the working context but must not
// erase the earlier conversation from the child's transcript.
func TestDelegateForkContext_ColdResumePreservesSnapshot(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	root.appendTurn(schema.TurnUserInput, llm.User("archived-parent-sentinel"))
	root.appendTurn(schema.TurnCheckpoint, llm.User("parent-summary-sentinel"))
	root.appendTurn(schema.TurnUserInput, llm.User("recent-parent-sentinel"))
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("child-result-sentinel") })
	client.Register(adapter)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "child-unit-sentinel", ForkContext: true, DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	sub := root.getSub(result.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	testwait.Receive(t, "the child to complete", done)
	root.delegateController.mu.Lock()
	root.delegateController.maxRetainedTerminal = 1
	root.delegateController.mu.Unlock()
	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatal(err)
	}
	if root.getSub(result.ChildSessionID) != nil {
		t.Fatal("child runtime was not reclaimed")
	}
	root.appendTurn(schema.TurnUserInput, llm.User("after-fork-sentinel"))
	resumedAdapter := newTask6FrozenDescriptorAdapter()
	client.Register(resumedAdapter)
	t.Cleanup(resumedAdapter.releaseRun)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), result.DelegateID, "followup-sentinel", 0)
	if outcome.result.Err != nil {
		t.Fatal(outcome.result.Err)
	}
	req := testwait.Receive(t, "the resumed child's first request", resumedAdapter.entered)
	for _, marker := range []string{"parent-summary-sentinel", "recent-parent-sentinel", "child-unit-sentinel", "followup-sentinel"} {
		if !requestContainsText(req, marker) {
			t.Errorf("missing resumed context %s", marker)
		}
	}
	for _, marker := range []string{"archived-parent-sentinel", "after-fork-sentinel"} {
		if requestContainsText(req, marker) {
			t.Errorf("unexpected context %s", marker)
		}
	}
	child := root.getSub(result.ChildSessionID).sess
	meta := child.Meta()
	if !meta.IsSubagent || meta.DivergenceTurn == 0 || meta.OriginalPrompt != "child-unit-sentinel" || child.reg.Get("ask_user") != nil {
		t.Fatalf("restored delegate lost identity or gained permissions: %+v", meta)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, child.id), "")
	if err != nil {
		t.Fatal(err)
	}
	foundArchive := false
	for _, entry := range data.Entries {
		if entry.Turn.Message.Text() == "archived-parent-sentinel" {
			foundArchive = true
		}
	}
	if !foundArchive {
		t.Fatal("fork discarded the parent's archived conversation")
	}
}

func TestDelegateForkContext_RejectsDifferentModelBeforeCreation(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	result := root.createDelegate(context.Background(), delegateArgs{Task: "unit", ForkContext: true, Model: "gpt-5.5"})
	if result.Err == nil || !strings.Contains(result.Err.Error(), "fork_context") || result.DelegateID != "" {
		t.Fatalf("different-model fork = %+v", result)
	}
}

// A direct resume has no live parent spawn config. It must still identify the
// delegate by its assignment rather than the first inherited user message.
func TestDelegateForkContext_DirectResumeKeepsAssignment(t *testing.T) {
	t.Parallel()
	meta, client, profile, stateDir, workspace, _ := closedDelegateResourceBootstrapFixture(t)
	meta.IsSubagent = true
	meta.ParentSessionID = identifier.MustNewSessionID()
	meta.DivergenceTurn = 2
	meta.OriginalPrompt = "assigned-unit-sentinel"
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(removeClosedFixtureTranscript(t, stateDir, meta.ID), transcript.Header{SessionID: meta.ID, ParentSessionID: meta.ParentSessionID, Task: meta.OriginalPrompt})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"parent-request-sentinel", "assigned-unit-sentinel"} {
		if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(input)), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := restoreDelegateResourceBootstrapSession(client, profile, workspace, meta, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got := restored.Meta(); !got.IsSubagent || got.OriginalPrompt != "assigned-unit-sentinel" {
		t.Fatalf("directly resumed delegate identity = %+v", got)
	}
}

func TestDelegateForkContext_SchemaOffersOptionalBoolean(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	definition := root.delegateToolDefinition()
	property, ok := definition.Parameters["properties"].(map[string]any)["fork_context"].(map[string]any)
	if !ok || property["type"] != "boolean" || property["default"] != false {
		t.Fatalf("fork_context schema = %#v", property)
	}
	for _, required := range definition.Parameters["required"].([]string) {
		if required == "fork_context" {
			t.Fatal("clean-session callers must not need to supply fork_context")
		}
	}
}

func TestDelegateForkContext_RejectsMalformedOption(t *testing.T) {
	t.Parallel()
	for _, option := range []any{"true", 1, nil, []any{true}} {
		if _, err := decodeDelegateArgs(map[string]any{"prompt": "unit", "fork_context": option}); err == nil {
			t.Errorf("accepted fork_context=%#v", option)
		}
	}
}

func forkContextToolCall(id, name string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: []byte(`{}`), Type: "function"},
	}}}
}

func TestAdvertiseArtifactsDir_OnlyWhenPresent(t *testing.T) {
	t.Parallel()
	if got := advertiseArtifactsDir(""); got != "" {
		t.Fatalf("advertiseArtifactsDir(\"\") = %q, want empty", got)
	}
	if got := advertiseArtifactsDir(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Fatalf("advertiseArtifactsDir(missing) = %q, want empty", got)
	}
	dir := t.TempDir()
	if got := advertiseArtifactsDir(dir); got != dir {
		t.Fatalf("advertiseArtifactsDir(existing) = %q, want %q", got, dir)
	}
	file := filepath.Join(t.TempDir(), "regular")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if got := advertiseArtifactsDir(file); got != "" {
		t.Fatalf("advertiseArtifactsDir(regular file) = %q, want empty", got)
	}
}

// TestCreateDelegate_CreationResultNamesArtifactsDir pins the issue's core
// contract: every delegation gets its own durable artifacts directory at
// creation, the delegate tool's creation result names it, a report written
// there is readable, and the existing session-artifact disposal removes it.
func TestCreateDelegate_CreationResultNamesArtifactsDir(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)

	out, err := delegateCreateTool(context.Background(), root, map[string]any{
		"prompt":               "write your report into your artifacts directory",
		"delegation_allowance": 0,
	}, 30000)
	if err != nil {
		t.Fatalf("delegateCreateTool: %v", err)
	}
	var result delegateCreateResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("unmarshal create result: %v\n%s", err, out)
	}
	if result.ChildSessionID == "" {
		t.Fatalf("create result has no child session id: %s", out)
	}
	want, err := delegatestore.ArtifactsDir(root.stateDir, result.ChildSessionID)
	if err != nil {
		t.Fatalf("delegatestore.ArtifactsDir: %v", err)
	}
	if result.ArtifactsDir != want {
		t.Fatalf("creation result artifacts_dir = %q, want %q", result.ArtifactsDir, want)
	}
	// It must sit under the delegation's own state, not a shared scratch base.
	if !strings.HasPrefix(result.ArtifactsDir, filepath.Join(root.stateDir, schema.SessionsSubdir, result.ChildSessionID)+string(filepath.Separator)) {
		t.Fatalf("artifacts dir %q is not under the delegation's session state", result.ArtifactsDir)
	}
	if info, err := os.Stat(result.ArtifactsDir); err != nil || !info.IsDir() {
		t.Fatalf("artifacts dir was not created: err=%v", err)
	}

	// A report the delegate writes into its own dir is readable by the
	// controller, then absent after the delegation's state is disposed.
	report := filepath.Join(result.ArtifactsDir, "report.md")
	if err := os.WriteFile(report, []byte("findings"), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}
	if got, err := os.ReadFile(report); err != nil || string(got) != "findings" {
		t.Fatalf("read report = %q err=%v, want findings", got, err)
	}

	root.Close()
	if err := delegatestore.RemoveArtifactsDir(root.stateDir, result.ChildSessionID); err != nil {
		t.Fatalf("delegatestore.RemoveArtifactsDir: %v", err)
	}
	if _, err := os.Stat(result.ArtifactsDir); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir survived session-artifact disposal: err=%v", err)
	}
}

// TestDisposeUnadoptedSubagentSession_RemovesArtifactsDir pins that a delegate
// disposed before adoption takes its artifacts with it, via the existing
// unadopted-child disposal path.
func TestDisposeUnadoptedSubagentSession_RemovesArtifactsDir(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	_, _, _, prepared := prepareCommittedUnadoptedDelegate(t, root, "disposed before adoption")

	childID := prepared.sub.sess.id
	dir, err := delegatestore.EnsureArtifactsDir(root.stateDir, childID)
	if err != nil {
		t.Fatalf("delegatestore.EnsureArtifactsDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("findings"), 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}

	disposeUnadoptedSubagentSession(prepared.sub.sess)

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir survived unadopted-child disposal: err=%v", err)
	}
}

// TestMarshalDelegateCreateResult_KeepsArtifactsDirWithinBound pins the
// bounded-result contract: artifacts_dir is the delegation's routing path, so
// the marshaler drops every supplementary field before it and keeps the path
// whenever the core can still fit.
func TestMarshalDelegateCreateResult_KeepsArtifactsDirWithinBound(t *testing.T) {
	t.Parallel()
	in := delegateCreateResult{
		DelegateID:     "dlg_bounded",
		ChildSessionID: "sess_child",
		Type:           "delegate",
		Status:         "failed",
		TranscriptRef:  "local:sess_child",
		ArtifactsDir:   "/state/sessions/sess_child/artifacts",
		StartError:     strings.Repeat("oversized post-commit diagnostic ", 200),
		Warnings:       []string{strings.Repeat("w", 600)},
		Model:          "openai/gpt-5.2",
	}
	out, err := marshalDelegateCreateResult(in, jobToolResultMinJSONChars)
	if err != nil {
		t.Fatalf("marshalDelegateCreateResult: %v", err)
	}
	if got := utf8.RuneCount([]byte(out)); got > jobToolResultMinJSONChars {
		t.Fatalf("bounded result length = %d, want <= %d", got, jobToolResultMinJSONChars)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &fields); err != nil {
		t.Fatalf("decode bounded result %q: %v", out, err)
	}
	if _, ok := fields["artifacts_dir"]; !ok {
		t.Fatalf("bounded result dropped artifacts_dir: %s", out)
	}
	if _, ok := fields["error"]; ok {
		t.Fatalf("bounded result retained oversized error diagnostic: %s", out)
	}
}

// TestMarshalDelegateCreateResult_DropsOptionalFieldsInOrder pins the order a
// result too long for its bound sheds optional fields: diagnostics first, the
// delegate's identity never. Each bound fits the result exactly once the first
// n fields are gone, so dropping another field, or dropping them in another
// order, returns a different result.
func TestMarshalDelegateCreateResult_DropsOptionalFieldsInOrder(t *testing.T) {
	t.Parallel()
	out := delegateCreateResult{
		DelegateID:     "dlg_123",
		ChildSessionID: "sess_123",
		Type:           "general",
		Status:         "created",
		Model:          strings.Repeat("m", 100),
		Sandbox:        &delegateSandboxReport{Mode: strings.Repeat("s", 100)},
		Worktree:       &delegateWorktreeReport{Branch: strings.Repeat("w", 100)},
		Warnings:       []string{strings.Repeat("z", 100)},
		StartError:     strings.Repeat("e", 100),
		ArtifactsDir:   strings.Repeat("a", 100),
	}
	const unbounded = 10000
	remaining := out
	for _, step := range []struct {
		name string
		drop func(*delegateCreateResult)
	}{
		{"nothing", func(*delegateCreateResult) {}},
		{"start error", func(r *delegateCreateResult) { r.StartError = "" }},
		{"warnings", func(r *delegateCreateResult) { r.Warnings = nil }},
		{"worktree", func(r *delegateCreateResult) { r.Worktree = nil }},
		{"artifacts dir", func(r *delegateCreateResult) { r.ArtifactsDir = "" }},
		{"model", func(r *delegateCreateResult) { r.Model = "" }},
		{"sandbox", func(r *delegateCreateResult) { r.Sandbox = nil }},
	} {
		step.drop(&remaining)
		want, err := marshalDelegateCreateResult(remaining, unbounded)
		if err != nil {
			t.Fatalf("%s: marshal expected result: %v", step.name, err)
		}
		got, err := marshalDelegateCreateResult(out, len(want))
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got != want {
			t.Fatalf("bound %d, after dropping %s:\n got %s\nwant %s", len(want), step.name, got, want)
		}
	}
}

// TestCreateDelegate_ConstructFailureRemovesArtifactsDir pins the leak fix: a
// start that dies during construction (before a child run exists to dispose)
// must take the just-created artifacts directory with it.
func TestCreateDelegate_ConstructFailureRemovesArtifactsDir(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.cfg.testOnly.subagentPrepareFault = func(point string) error {
		if point == "new_session" {
			return errors.New("injected construct failure")
		}
		return nil
	}
	result := root.createDelegate(context.Background(), delegateArgs{
		Task:                "fail during construction",
		DelegationAllowance: new(0),
	})
	if result.Err == nil {
		t.Fatalf("createDelegate err = nil, want construct failure")
	}
	if result.ChildSessionID == "" {
		t.Fatalf("construct failure returned no child session id: %#v", result)
	}
	if result.ArtifactsDir != "" {
		t.Fatalf("construct failure advertised a removed artifacts dir: %q", result.ArtifactsDir)
	}
	dir, err := delegatestore.ArtifactsDir(root.stateDir, result.ChildSessionID)
	if err != nil {
		t.Fatalf("delegatestore.ArtifactsDir: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("artifacts dir leaked after construct failure: err=%v", err)
	}
	sessionDir, err := schema.SessionDir(root.stateDir, result.ChildSessionID)
	if err != nil {
		t.Fatalf("schema.SessionDir: %v", err)
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Fatalf("empty session dir residue after construct failure: err=%v", err)
	}
}

// The delegate brief parameter is `prompt`; `task_list` seeds the delegate's
// task list. Both decode from the raw tool args.
func TestDecodeDelegateArgs_PromptAndTaskList(t *testing.T) {
	t.Parallel()
	a, err := decodeDelegateArgs(map[string]any{
		"prompt": "do work",
		"task_list": []any{
			map[string]any{"title": "inspect", "prompt": "read the spec"},
			map[string]any{"title": "verify", "prompt": "run the check", "reasoning_effort": "low", "type": "verify"},
		},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if a.Task != "do work" {
		t.Fatalf("prompt decoded as %q", a.Task)
	}
	want := []taskpkg.TaskTemplate{
		{Title: "inspect", Prompt: "read the spec"},
		{Title: "verify", Prompt: "run the check", ReasoningEffort: "low", Type: "verify"},
	}
	if len(a.TaskList) != len(want) {
		t.Fatalf("task_list = %+v, want %+v", a.TaskList, want)
	}
	for i := range want {
		if a.TaskList[i] != want[i] {
			t.Errorf("task_list[%d] = %+v, want %+v", i, a.TaskList[i], want[i])
		}
	}
}

// A delegate's seeded task_list accepts every effort form the task_list tool
// accepts, through real dispatch: aliases and "inherit" survive schema
// validation and land in the descriptor canonically.
func TestCreateDelegate_TaskListEffortVocabulary(t *testing.T) {
	t.Parallel()
	cases := []struct{ requested, want string }{
		{"max", "max"},
		{"MAX", "max"},
		{"xhigh", "xhigh"},
		{"minimal", "minimal"},
		{"off", llm.ReasoningEffortNone},
		{"inherit", ""},
	}
	for _, tc := range cases {
		t.Run(tc.requested, func(t *testing.T) {
			t.Parallel()
			root, _, _ := newDelegateResourceBootstrapSession(t)
			call := executeDelegateTool(context.Background(), root, "task-effort-"+tc.requested, "delegate", map[string]any{
				"prompt": "brief",
				"task_list": []any{
					map[string]any{"title": "step", "prompt": "do it", "reasoning_effort": tc.requested},
				},
			})
			if call.IsError {
				t.Fatalf("registered delegate rejected task_list effort %q: %s", tc.requested, call.Output)
			}
			var result map[string]any
			if err := json.Unmarshal(toolResultJSON(call), &result); err != nil {
				t.Fatalf("decode registered delegate output %q: %v", call.Output, err)
			}
			delegateID, _ := result["delegate_id"].(string)
			aggregate := delegateAggregateSnapshot(t, root.delegateController, delegateID)
			if len(aggregate.Descriptor.TaskTemplates) != 1 {
				t.Fatalf("task templates = %+v, want one", aggregate.Descriptor.TaskTemplates)
			}
			if got := aggregate.Descriptor.TaskTemplates[0].ReasoningEffort; got != tc.want {
				t.Fatalf("seeded task effort = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDecodeDelegateArgs_TaskListRejectsMalformed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"not an array", map[string]any{"prompt": "p", "task_list": "step one"}, "task_list must be an array"},
		{"item not an object", map[string]any{"prompt": "p", "task_list": []any{"step one"}}, "task_list[0] must be an object"},
		{"missing prompt", map[string]any{"prompt": "p", "task_list": []any{map[string]any{"title": "inspect"}}}, "task_list[0].prompt is required"},
		{"missing title", map[string]any{"prompt": "p", "task_list": []any{map[string]any{"prompt": "read"}}}, "task_list[0].title is required"},
		{"bad reasoning_effort", map[string]any{"prompt": "p", "task_list": []any{map[string]any{"title": "t", "prompt": "read", "reasoning_effort": "ultra"}}}, "task_list[0].reasoning_effort"},
		{"bad type", map[string]any{"prompt": "p", "task_list": []any{map[string]any{"title": "t", "prompt": "read", "type": "bogus"}}}, "task_list[0].type must be one of research, implement, verify, fix"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeDelegateArgs(tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestDecodeDelegateArgs_TaskListAcceptsDescriptionAndDependsOn pins issue #6189:
// delegate task_list items accept "description" as an alias for "title" and
// tolerate "depends_on".
func TestDecodeDelegateArgs_TaskListAcceptsDescriptionAndDependsOn(t *testing.T) {
	t.Parallel()
	a, err := decodeDelegateArgs(map[string]any{
		"prompt": "brief",
		"task_list": []any{
			map[string]any{"description": "inspect code", "prompt": "read it", "depends_on": []any{1}},
		},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(a.TaskList) != 1 {
		t.Fatalf("expected 1 task template, got %d", len(a.TaskList))
	}
	if a.TaskList[0].Title != "inspect code" {
		t.Fatalf("title = %q, want %q", a.TaskList[0].Title, "inspect code")
	}
}

func TestNormalizeDelegateArgs_TaskListDescriptionAndDependsOn(t *testing.T) {
	t.Parallel()
	normalized, err := normalizeDelegateArgs(map[string]any{
		"prompt": "brief",
		"task_list": []any{
			map[string]any{"description": "inspect code", "prompt": "read it", "depends_on": []any{1}},
		},
	})
	if err != nil {
		t.Fatalf("normalizeDelegateArgs: %v", err)
	}
	tasks, ok := normalized["task_list"].([]any)
	if !ok || len(tasks) != 1 {
		t.Fatalf("normalized task_list = %#v", normalized["task_list"])
	}
	taskMap, ok := tasks[0].(map[string]any)
	if !ok {
		t.Fatalf("task item = %#v", tasks[0])
	}
	if taskMap["title"] != "inspect code" {
		t.Fatalf("title = %q, want %q", taskMap["title"], "inspect code")
	}
	if _, hasDesc := taskMap["description"]; hasDesc {
		t.Errorf("description should be deleted after aliasing to title: %#v", taskMap)
	}
	if _, hasDeps := taskMap["depends_on"]; hasDeps {
		t.Errorf("depends_on should be stripped from delegate task_list item: %#v", taskMap)
	}
}

func TestDecodeDelegateArgs_TaskListWhitespaceTitleWithDescription(t *testing.T) {
	t.Parallel()
	a, err := decodeDelegateArgs(map[string]any{
		"prompt": "brief",
		"task_list": []any{
			map[string]any{"title": "   ", "description": "inspect", "prompt": "p"},
		},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(a.TaskList) != 1 || a.TaskList[0].Title != "inspect" {
		t.Fatalf("TaskList = %+v, want Title=inspect", a.TaskList)
	}
}

// The parent's task_list is frozen into the delegate descriptor at creation,
// so launch and every later resume seed the child's task list from it.
func TestCreateDelegate_TaskListFreezesIntoDescriptor(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	parent := []taskpkg.TaskTemplate{
		{Title: "inspect", Prompt: "read the spec"},
		{Title: "verify", Prompt: "run the check", Type: "verify"},
	}
	result := root.createDelegate(context.Background(), delegateArgs{Task: "brief", TaskList: parent})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	root.delegateController.mu.Lock()
	aggregate := root.delegateController.durable[result.DelegateID]
	root.delegateController.mu.Unlock()
	if aggregate == nil {
		t.Fatal("no durable aggregate for the created delegate")
	}
	got := aggregate.Descriptor.TaskTemplates
	if len(got) != 2 || got[0].Title != "inspect" || got[1].Title != "verify" || got[1].Type != "verify" {
		t.Fatalf("descriptor task templates = %+v, want the parent's two tasks", got)
	}
	// The scripted child can finish and release its live binding before the
	// test reads it, so read the seeded store through the child session, which
	// is retained until the runtime is reclaimed.
	sub := root.getSub(result.ChildSessionID)
	if sub == nil {
		t.Fatal("no retained child session for the created delegate")
	}
	tasks := sub.sess.getOrCreateTaskStore().View()
	if len(tasks) != 2 || tasks[0].Description != "inspect" || tasks[1].Description != "verify" {
		t.Fatalf("child task list = %+v, want the parent's two tasks", tasks)
	}
	if tasks[0].Status != taskpkg.TaskInProgress || tasks[1].Status != taskpkg.TaskOpen {
		t.Errorf("child task statuses = %q,%q, want in_progress then open", tasks[0].Status, tasks[1].Status)
	}
}

// An empty brief is an error at decode time: a delegate started without input
// sits idle, which hangs whoever waits on it.
func TestDecodeDelegateArgs_RejectsEmptyPrompt(t *testing.T) {
	t.Parallel()
	for _, args := range []map[string]any{{}, {"prompt": "   "}, {"task": "old key"}} {
		_, err := decodeDelegateArgs(args)
		if err == nil || !strings.Contains(err.Error(), "invalid_request: prompt is required") {
			t.Errorf("decode(%v) err = %v, want prompt-required invalid_request", args, err)
		}
	}
}

// The subagent role carries the delegate and job-control tools so that the
// parent's delegation_allowance decides whether it may delegate: granted, the
// child registers delegate; not granted, it stays a leaf.
func TestBuiltinAgents_SubagentCarriesDelegationTools(t *testing.T) {
	t.Parallel()
	agents, err := builtinAgents()
	if err != nil {
		t.Fatalf("builtinAgents: %v", err)
	}
	have := map[string]bool{}
	for _, tool := range agents["subagent"].Tools {
		have[tool] = true
	}
	for _, want := range []string{"delegate", "delegate_send", "job_status", "job_stop", "job_list", "read_transcript"} {
		if !have[want] {
			t.Errorf("subagent role missing tool %q", want)
		}
	}
}

// A delegate that shares its parent's task store cannot be seeded with its
// own task_list: PopulateFromTemplates is a no-op on a non-empty store, so the
// items would vanish silently. Refuse at creation instead.
func TestCreateDelegate_TaskListRejectedWhenSharingTaskStore(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.cfg.ShareTasksWithChildren = true
	result := root.createDelegate(context.Background(), delegateArgs{Task: "brief", TaskList: []taskpkg.TaskTemplate{{Title: "inspect", Prompt: "read the spec"}}})
	if result.Err == nil || !strings.Contains(result.Err.Error(), "invalid_request") || !strings.Contains(result.Err.Error(), "task_list") {
		t.Fatalf("createDelegate with task_list on a shared store: err = %v, want invalid_request naming task_list", result.Err)
	}
	if plain := root.createDelegate(context.Background(), delegateArgs{Task: "brief"}); plain.Err != nil {
		t.Fatalf("createDelegate without task_list on a shared store: %v", plain.Err)
	}
}

// A seeded task that names inherit runs at the delegate's own effort, which is
// how the "inherit" enum value the schema advertises reaches the handler.
func TestCreateDelegate_TaskListInheritUsesDelegateEffort(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	call := executeDelegateTool(context.Background(), root, "task-inherit", "delegate", map[string]any{
		"prompt":           "brief",
		"reasoning_effort": "max",
		"task_list": []any{
			map[string]any{"title": "step", "prompt": "do it", "reasoning_effort": "inherit"},
		},
	})
	if call.IsError {
		t.Fatalf("registered delegate rejected inherit: %s", call.Output)
	}
	var result map[string]any
	if err := json.Unmarshal(toolResultJSON(call), &result); err != nil {
		t.Fatalf("decode registered delegate output %q: %v", call.Output, err)
	}
	aggregate := delegateAggregateSnapshot(t, root.delegateController, result["delegate_id"].(string))
	if got := aggregate.Descriptor.TaskTemplates[0].ReasoningEffort; got != "" {
		t.Fatalf("seeded inherit task effort = %q, want no override", got)
	}
	if got := aggregate.Descriptor.Config.ReasoningEffort; got != "max" {
		t.Fatalf("delegate effort = %q, want the spawn's max", got)
	}
}

// Only a delegate with a worktree of its own is told to clear it out before
// reporting: anywhere else those instructions would reach a checkout other
// people are using.

// scriptedChildren gives every child a scripted model. A child told to
// delegate does so once, then reports.
func scriptedChildren(t *testing.T, s *Session) {
	t.Helper()
	s.cfg.testOnly.childClientFactory = func() *llm.Client {
		client := llm.NewClient()
		client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(req llm.Request) llm.Response {
			if requestContainsText(req, delegateOnceTask) && toolResultTextForCall(req, "nest") == "" {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "nest", Name: "delegate", Arguments: []byte(`{"prompt":"share the lane"}`), Type: "function"})
			}
			return communicateWithDefaultOutput("done")
		}})
		registerTestSessionNamer(client)
		return client
	}
}

const delegateOnceTask = "coordinate one helper"

func spawnFinishedDelegate(t *testing.T, parent *Session, args delegateArgs) (string, *subagent) {
	t.Helper()
	created := parent.createDelegate(context.Background(), args)
	if created.Err != nil {
		t.Fatalf("create delegate: %v", created.Err)
	}
	child := parent.subagents.get(created.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("child session %q is missing", created.ChildSessionID)
	}
	waitSubagentRun(t, child)
	return created.DelegateID, child
}

func suppliedWorktree(s *Session) bool {
	data, _ := s.buildPromptData(s.env)
	return data.SuppliedWorktree
}

func TestSuppliedWorktreePrompt_OnlyForADelegatesOwnWorktree(t *testing.T) {
	t.Parallel()
	repo := newRetirementWorktreeRepo(t)
	scriptedChildren(t, repo.s)

	_, shared := spawnFinishedDelegate(t, repo.s, delegateArgs{Task: "write in the shared checkout"})
	_, reader := spawnFinishedDelegate(t, repo.s, delegateArgs{Task: "look around", AgentType: "explorer"})
	allowance := 1
	_, coordinator := spawnFinishedDelegate(t, repo.s, delegateArgs{Task: delegateOnceTask, Isolation: "worktree", DelegationAllowance: &allowance})
	helpers := coordinator.sess.subagents.directSubagents()
	if len(helpers) != 1 {
		t.Fatalf("coordinator has %d helpers, want 1", len(helpers))
	}
	nested := helpers[0]
	waitSubagentRun(t, nested)

	for _, tc := range []struct {
		name string
		sess *Session
		want bool
	}{
		{name: "root", sess: repo.s},
		{name: "shared checkout", sess: shared.sess},
		{name: "read only", sess: reader.sess},
		{name: "isolated", sess: coordinator.sess, want: true},
		{name: "sharing an isolated delegate's lane", sess: nested.sess},
	} {
		if got := suppliedWorktree(tc.sess); got != tc.want {
			t.Errorf("%s: SuppliedWorktree = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestSuppliedWorktreePrompt_OutsideGit(t *testing.T) {
	t.Parallel()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = t.TempDir()
	root := newSession(t, withConfig(cfg))
	scriptedChildren(t, root)
	_, child := spawnFinishedDelegate(t, root, delegateArgs{Task: "work without git"})
	if suppliedWorktree(child.sess) {
		t.Error("a delegate outside git was told it has a supplied worktree")
	}
}

func TestSuppliedWorktreePrompt_SurvivesColdRestore(t *testing.T) {
	t.Parallel()
	repo := newRetirementWorktreeRepo(t)
	root := repo.s
	scriptedChildren(t, root)
	id, child := spawnFinishedDelegate(t, root, delegateArgs{Task: "isolated work", Isolation: "worktree"})

	// Drop the resident child so the next run rebuilds it from the descriptor.
	teardownChildSession(context.Background(), child.sess)
	root.subagents.removeSession(child.sess.id, child.sess)
	root.delegateController.detachReleasedLaneRuntime(id, child.sess)

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), id)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	settleRestartBeforeClose(t, root, started.lease)
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil || !restored {
		t.Fatalf("restoreIdle: restored=%t err=%v", restored, err)
	}
	t.Cleanup(sub.sess.discardRestoredCandidate)
	if !suppliedWorktree(sub.sess) {
		t.Error("the restored delegate lost its supplied worktree")
	}
}

// The template gates on the field.
func TestSuppliedWorktreePrompt_FieldChangesThePrompt(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	data, _ := s.buildPromptData(s.env)
	data.IsSubagent = true
	render := func(supplied bool) string {
		data.SuppliedWorktree = supplied
		out, err := executeSystemPromptTemplate(data)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if render(true) == render(false) {
		t.Error("SuppliedWorktree does not change the prompt")
	}
}

// #4261: a leased delegate round projects its request from the delegate
// controller's own history snapshot, which is taken AFTER the round's
// historyTurns snapshot and can already hold turns appended in between.
// rebuildForAppendedSkillTurns measures the turns to append against the round
// snapshot, so when a skill delivery turn is appended in that same round, a
// turn that landed between the two snapshots is already in the projected
// history and is projected a second time. The request must carry it once.
func TestDelegateSkillAppendProjectsBetweenSnapshotsTurnOnce(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	const marker = "between-snapshots marker for issue 4261"
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm") },
		func(req llm.Request) llm.Response {
			if got := strings.Count(requestText(req), marker); got != 1 {
				t.Errorf("the request presented the turn that landed between the round and delegate snapshots %d times, want 1 (double projection)", got)
			}
			return agenttest.FinalResponse("merged")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// One pending skill delivery obligation whose recorded identity is
	// incomplete. prepareSkillDelivery's failure path appends a typed
	// notification turn for it in the next round and sets appendedNotifications,
	// so the request rebuilds through rebuildForAppendedSkillTurns.
	sub.sess.mu.Lock()
	sub.sess.skills.Lifecycle().Obligations = append(sub.sess.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-4261",
		Route:        "model_tool",
	})
	sub.sess.skills.Lifecycle().Revision++
	sub.sess.mu.Unlock()

	// A turn lands after the round's history snapshot and before the delegate
	// controller's own snapshot, so the delegate snapshot is strictly longer
	// than the round snapshot and carries a turn the round snapshot does not.
	var landOnce sync.Once
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			landOnce.Do(func() {
				if _, err := sub.sess.appendDelegateNotificationDurably("attention:4261", marker); err != nil {
					t.Errorf("append the between-snapshots turn: %v", err)
				}
			})
		}
	})

	sendAndAcknowledge(t, root, fixture.delegateID, "FOLLOW-UP: merge it")
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Positive control: the send round must have built exactly one request, so
	// the projection assertion above actually ran. Without it the test would
	// pass vacuously if the round never reached the adapter step.
	if got := supervisionRequestCount(fixture.adapter); got != 2 {
		t.Fatalf("provider requests = %d, want 2 (the send round's asserting request never ran)", got)
	}
}

// #7205: a parent steer that lands after the leased round completed its
// controller model-request claim is not in the round's bound claim, so
// CompleteModelRequest never filters it. The skill rebuild re-reads the
// resident history and appends the steer to both the rebuilt request and the
// round's fallback source, presenting it in a round bound before it arrived
// and again when the next request binds it. The rebuilt tail must obey the
// same late-steer predicate.
func TestDelegateRebuildWithholdsSteerAppendedAfterSnapshot(t *testing.T) {
	runtime := newSession(t, withStateDir(t.TempDir()))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	// One pending delivery obligation whose skill this session cannot follow
	// appends a typed failure notification and sets appendedNotifications, so
	// the round rebuilds through rebuildForAppendedSkillTurns.
	runtime.mu.Lock()
	runtime.skills.Lifecycle().Obligations = append(runtime.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-7205",
		Identity:     schema.SkillContentIdentity{Name: skill.GardeningMemorySkillName},
		Route:        "model_tool",
	})
	runtime.skills.Lifecycle().Revision++
	runtime.mu.Unlock()

	const marker = "steer appended after the snapshot (7205)"
	var once sync.Once
	updateSessionTestConfig(runtime, func(cfg *testConfig) {
		cfg.afterDelegateModelSnapshot = func() {
			once.Do(func() {
				if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, marker); err != nil {
					t.Errorf("late steer: %v", err)
				}
			})
		}
	})

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if got := countMessageText(history, parentMessageAttribution+marker); got != 0 {
		t.Fatalf("the rebuilt request presented a steer appended after the snapshot %d times, want 0: %#v", got, history)
	}
	source := prepared.fallbackSource
	fallbackHistory := runtime.requestMessages(prepared.systemPrompt, replay.Expand(source.turns, source.scope))
	if got := countMessageText(fallbackHistory, parentMessageAttribution+marker); got != 0 {
		t.Fatalf("the fallback source presented a steer appended after the snapshot %d times, want 0", got)
	}
	// Positive control by outcome identity, not wording: the rebuild ran and
	// carried the failed skill-delivery outcome it appended.
	carriedOutcome := false
	for _, turn := range source.turns {
		if turn.SkillState == nil {
			continue
		}
		for _, outcome := range turn.SkillState.Outcomes {
			if outcome.InvocationID == "inv-7205" && outcome.Status == "failed" {
				carriedOutcome = true
			}
		}
	}
	if !carriedOutcome {
		t.Fatalf("the rebuilt fallback source carries no failed outcome for inv-7205: the rebuild never ran, so this proof is vacuous")
	}
	// The steer is still owed: the next request binds it and presents it once.
	prepared, err = runtime.prepareModelRequestWithError(ctx, 2, &timings)
	next := prepared.history
	if err != nil {
		t.Fatalf("prepare second delegate model request: %v", err)
	}
	if got := countMessageText(next, parentMessageAttribution+marker); got != 1 {
		t.Fatalf("the next request presented the steer %d times, want 1", got)
	}
}

// #7205: the rebuilt tail's planning copy is priced for the full-history
// estimate, so it must obey the same late-steer predicate as the request. A
// withheld steer that survives only into the estimate can still refuse a
// request whose messages fit the window.
func TestDelegateRebuildEstimatesWithoutWithheldSteer(t *testing.T) {
	runtime := newSession(t, withStateDir(t.TempDir()))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	runtime.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(runtime)
	c.mu.Unlock()

	runtime.mu.Lock()
	runtime.skills.Lifecycle().Obligations = append(runtime.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-7205-estimate",
		Identity:     schema.SkillContentIdentity{Name: skill.GardeningMemorySkillName},
		Route:        "model_tool",
	})
	runtime.skills.Lifecycle().Revision++
	runtime.mu.Unlock()

	// A grounded measured baseline makes the manager's estimate ride the
	// request instead of being skipped as unmeasured.
	runtime.contextMgr.RecordInputTokens(1, 0, "")

	marker := strings.Repeat("x", 600_000)
	var once sync.Once
	updateSessionTestConfig(runtime, func(cfg *testConfig) {
		cfg.afterDelegateModelSnapshot = func() {
			once.Do(func() {
				if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), lease.delegateID, marker); err != nil {
					t.Errorf("late steer: %v", err)
				}
			})
		}
	})

	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	var timings events.RoundTimings
	prepared, err := runtime.prepareModelRequestWithError(ctx, 1, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepare delegate model request: %v", err)
	}
	if req.FullHistoryInputTokensEstimate >= len(marker)/4 {
		t.Fatalf("the withheld steer priced the rebuilt request's full-history estimate at %d tokens, want below %d: the estimate priced a turn the request does not present", req.FullHistoryInputTokensEstimate, len(marker)/4)
	}
}

func TestProcessInputRetryDiscardsFailedPreviewAndCommitsFinalOnce(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		if attempts.Add(1) == 1 {
			call := communicateCall("failed-call", "failed preview")
			sendCommunicatePreview(st, call)
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: llm.NewStreamError("openai", "retry", nil)})
			return
		}
		call := communicateCall("final-call", "final answer")
		sendCommunicatePreview(st, call)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	policy := llm.RetryPolicy{MaxRetries: 1}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-test")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		LLMRetryPolicy: &policy,
		LLMSleep:       func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := startPreviewEventRecorder(sess)
	out, callErr := sess.ProcessInput(context.Background(), "run", nil)
	evs := recorder.stop(sess)
	if callErr != nil {
		t.Fatalf("ProcessInput: %v", callErr)
	}
	if out != "final answer" {
		t.Fatalf("ProcessInput output=%q want=%q", out, "final answer")
	}

	lifecycle := inspectPreviewLifecycle(evs)
	if lifecycle.maxActive != 1 {
		t.Fatalf("maximum active previews=%d want=1; events=%v", lifecycle.maxActive, evs)
	}
	if !maps.Equal(lifecycle.resets, map[string]int{"failed-call": 1, "final-call": 1}) {
		t.Fatalf("preview reset counts=%v; events=%v", lifecycle.resets, evs)
	}
	for _, ev := range evs {
		if ev.Kind == events.EventCommunicatePreviewReset && ev.Data.(events.CommunicatePreviewResetData).Quiet {
			t.Fatalf("stream-error/retry reset had Quiet=true: %+v", ev.Data)
		}
	}
	if len(lifecycle.active) != 0 {
		t.Fatalf("active previews after completion=%v; events=%v", lifecycle.active, evs)
	}
	var completed []events.CommunicateData
	for _, ev := range evs {
		if ev.Kind == events.EventCommunicate {
			completed = append(completed, ev.Data.(events.CommunicateData))
		}
	}
	if len(completed) != 1 || completed[0].CallID != "final-call" || completed[0].Message != "final answer" {
		t.Fatalf("final communicate events=%v want one matching final-call; events=%v", completed, evs)
	}
}

func TestCallModelRetryResetsReusedPreviewCallIDGeneration(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		attempt := attempts.Add(1)
		call := communicateCall("reused-call", "first generation")
		if attempt == 2 {
			call = communicateCall("reused-call", "second generation")
		}
		sendCommunicatePreview(st, call)
		if attempt == 1 {
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: llm.NewStreamError("openai", "retry", nil)})
			return
		}
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-test")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	recorder := startPreviewEventRecorder(sess)
	req := llm.Request{
		Provider: "openai",
		Model:    "gpt-test",
		Messages: []llm.Message{llm.User("run")},
	}
	resp, callErr := sess.callModel(context.Background(), llm.RetryPolicy{MaxRetries: 1}, sess.priceRoundRoute(NewOpenAIProfile("gpt-test"), req), req, &model.Group{})
	evs := recorder.stop(sess)
	if callErr != nil {
		t.Fatalf("callModel: %v", callErr)
	}
	if !slices.Equal(resp.CommunicatePreviewCallIDs, []string{"reused-call"}) {
		t.Fatalf("active preview IDs=%v want=[reused-call]", resp.CommunicatePreviewCallIDs)
	}
	lifecycle := inspectPreviewLifecycle(evs)
	if len(lifecycle.startsWhileActive) != 0 || !maps.Equal(lifecycle.active, map[string]struct{}{"reused-call": {}}) {
		t.Fatalf("overlapping starts=%v active=%v; events=%v", lifecycle.startsWhileActive, lifecycle.active, evs)
	}
	if !maps.Equal(lifecycle.resets, map[string]int{"reused-call": 1}) {
		t.Fatalf("preview reset counts=%v; events=%v", lifecycle.resets, evs)
	}
	for _, ev := range evs {
		if ev.Kind == events.EventCommunicatePreviewReset && ev.Data.(events.CommunicatePreviewResetData).Quiet {
			t.Fatalf("retry reset had Quiet=true: %+v", ev.Data)
		}
	}
}

func TestContentFilterRecoveryResetsReusedPreviewCallIDGeneration(t *testing.T) {
	t.Parallel()
	contentFilterErr := llm.ErrorFromHTTPStatus(
		"openai", 400, "content filter triggered",
		map[string]any{"error": map[string]any{"code": "invalid_prompt"}},
		nil,
	)
	if llm.Kind(contentFilterErr) != llm.KindContentFilter {
		t.Fatalf("fixture kind=%v want=%v", llm.Kind(contentFilterErr), llm.KindContentFilter)
	}

	var attempts atomic.Int32
	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		attempt := attempts.Add(1)
		call := communicateCall("reused-call", "blocked generation")
		if attempt == 2 {
			call = communicateCall("reused-call", "recovered generation")
		}
		sendCommunicatePreview(st, call)
		if attempt == 1 {
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: contentFilterErr})
			return
		}
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-test")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		LLMRetryPolicy: &policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := startPreviewEventRecorder(sess)
	ctx := tripwireCtx(t)
	out, callErr := sess.ProcessInput(ctx, "run", nil)
	evs := recorder.stop(sess)
	if callErr != nil {
		t.Fatalf("ProcessInput: %v", callErr)
	}
	if out != "recovered generation" {
		t.Fatalf("ProcessInput output=%q want=%q", out, "recovered generation")
	}
	if attempts.Load() != 2 {
		t.Fatalf("stream attempts=%d want=2", attempts.Load())
	}

	lifecycle := inspectPreviewLifecycle(evs)
	if lifecycle.maxActive != 1 || len(lifecycle.startsWhileActive) != 0 || len(lifecycle.active) != 0 {
		t.Fatalf("preview lifecycle max=%d overlapping=%v active=%v; events=%v", lifecycle.maxActive, lifecycle.startsWhileActive, lifecycle.active, evs)
	}
	if !maps.Equal(lifecycle.resets, map[string]int{"reused-call": 2}) {
		t.Fatalf("preview reset counts=%v; events=%v", lifecycle.resets, evs)
	}
}

func TestContinuationRecoveryDiscardsFailedCommunicatePreview(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{"code": "previous_response_not_found", "message": "Previous response not found"},
	}, nil)
	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		callID := "recovery-call"
		message := "recovered"
		if attempts.Add(1) == 1 {
			callID = "expired-call"
			message = "expired preview"
		}
		call := communicateCall(callID, message)
		sendCommunicatePreview(st, call)
		if call.ID == "expired-call" {
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: continuationErr})
			return
		}
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(client, NewOpenAIProfile("primary"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{LLMRetryPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	recorder := startPreviewEventRecorder(sess)
	resp, _, _, _, callErr := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	evs := recorder.stop(sess)
	if callErr != nil {
		t.Fatalf("callModelWithFallback: %v", callErr)
	}
	if !slices.Equal(resp.CommunicatePreviewCallIDs, []string{"recovery-call"}) {
		t.Fatalf("active preview IDs=%v want=[recovery-call]", resp.CommunicatePreviewCallIDs)
	}
	lifecycle := inspectPreviewLifecycle(evs)
	if lifecycle.maxActive != 1 || !maps.Equal(lifecycle.active, map[string]struct{}{"recovery-call": {}}) {
		t.Fatalf("preview lifecycle max=%d active=%v; events=%v", lifecycle.maxActive, lifecycle.active, evs)
	}
	if !maps.Equal(lifecycle.resets, map[string]int{"expired-call": 1}) {
		t.Fatalf("preview reset counts=%v; events=%v", lifecycle.resets, evs)
	}
}

func TestCallModelPanicAfterConsumeResetsTransferredPreview(t *testing.T) {
	old := sessionCallModelAfterConsumeHook
	sessionCallModelAfterConsumeHook = func() { panic("after consume") }
	t.Cleanup(func() { sessionCallModelAfterConsumeHook = old })
	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		call := communicateCall("panic-call", "preview")
		sendCommunicatePreview(st, call)
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-test")), withDir(t.TempDir()), withConfig(SessionConfig{}))
	var got []events.EventKind
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			got = append(got, ev.Kind)
		}
	}()
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		req := llm.Request{Provider: "openai", Model: "gpt-test", Messages: []llm.Message{llm.User("run")}}
		_, _ = sess.callModel(context.Background(), llm.RetryPolicy{}, sess.priceRoundRoute(NewOpenAIProfile("gpt-test"), req), req, &model.Group{})
	}()
	sess.Close()
	<-done
	if !panicked {
		t.Fatal("callModel did not panic")
	}
	reset := 0
	for _, kind := range got {
		if kind == events.EventCommunicatePreviewReset {
			reset++
		}
	}
	if reset != 1 {
		t.Fatalf("panic cleanup reset count=%d events=%v", reset, got)
	}
}

func TestCallModelWithFallbackRetainsOnlyActivePreviewIDs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		fallbackID string
		want       []string
	}{
		{name: "fallback without preview"},
		{name: "distinct fallback preview", fallbackID: "fallback-call", want: []string{"fallback-call"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var streams atomic.Int32
			client := llm.NewClient()
			client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
				if streams.Add(1) == 1 {
					call := communicateCall("primary-call", "primary")
					sendCommunicatePreview(st, call)
					st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: llm.ErrorFromHTTPStatus("openai", 403, "fallback", nil, nil)})
					return
				}
				if tc.fallbackID != "" {
					call := communicateCall(tc.fallbackID, "fallback")
					sendCommunicatePreview(st, call)
				}
				finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
			}})
			sess, err := NewSession(client, NewOpenAIProfile("gpt-primary"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{ModelFallbacks: []string{"gpt-fallback"}})
			if err != nil {
				t.Fatal(err)
			}
			recorder := startPreviewEventRecorder(sess)
			resp, _, _, _, callErr := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("gpt-primary"), llm.Request{Provider: "openai", Model: "gpt-primary", Messages: []llm.Message{llm.User("run")}}, nil, ""))
			evs := recorder.stop(sess)
			if callErr != nil {
				t.Fatalf("fallback call: %v", callErr)
			}
			if !slices.Equal(resp.CommunicatePreviewCallIDs, tc.want) {
				t.Fatalf("preview IDs=%v want=%v", resp.CommunicatePreviewCallIDs, tc.want)
			}
			lifecycle := inspectPreviewLifecycle(evs)
			if lifecycle.maxActive != 1 {
				t.Fatalf("maximum active previews=%d want=1; events=%v", lifecycle.maxActive, evs)
			}
			if !slices.Equal(sortedPreviewCallIDs(lifecycle.active), tc.want) || !maps.Equal(lifecycle.resets, map[string]int{"primary-call": 1}) {
				t.Fatalf("preview lifecycle active=%v resets=%v; events=%v", lifecycle.active, lifecycle.resets, evs)
			}
		})
	}
}

func TestCommunicatePreviewSuppressesAndResetsQuietYield(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		kind             EntryKind
		chunks           []string
		wantStarts       int
		wantResets       int
		wantComms        int
		wantResetPreEnd  bool
		wantResetPreComm bool
		wantResetQuiet   bool
	}{
		{
			name:       "next_before_message_quiet_yield_emits_no_preview",
			kind:       EntryNotification,
			chunks:     []string{`{"next":"log_quietly_and_end_turn",`, `"content":"waiting on job"}`},
			wantStarts: 0,
			wantResets: 0,
			wantComms:  0,
		},
		{
			name:       "next_and_message_opening_in_same_delta_emits_no_preview",
			kind:       EntryNotification,
			chunks:     []string{`{"next":"log_quietly_and_end_turn","content":"waiting `, `on job"}`},
			wantStarts: 0,
			wantResets: 0,
			wantComms:  0,
		},
		{
			name:            "message_before_next_quiet_yield_resets_preview_once",
			kind:            EntryNotification,
			chunks:          []string{`{"content":"waiting `, `on job",`, `"next":"log_quietly_and_end_turn"}`},
			wantStarts:      1,
			wantResets:      1,
			wantComms:       0,
			wantResetPreEnd: true,
			wantResetQuiet:  true,
		},
		{
			name:            "trailing_next_split_past_closed_message_resets_at_end",
			kind:            EntryNotification,
			chunks:          []string{`{"content":"waiting on job"`, `,"next":"log_`, `quietly_and_end_turn"}`},
			wantStarts:      1,
			wantResets:      1,
			wantComms:       0,
			wantResetPreEnd: true,
			wantResetQuiet:  true,
		},
		{
			name:       "loud_message_mentioning_log_quietly_is_not_suppressed",
			kind:       EntryUserInput,
			chunks:     []string{`{"content":"Use \"next\":\"log_quietly_and_end_turn\" when waiting",`, `"next":"send_and_end_turn"}`},
			wantStarts: 1,
			wantResets: 1,
			wantComms:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fullArgs := strings.Join(tc.chunks, "")
			client := llm.NewClient()
			client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "preview-quiet", Name: "communicate"}})
				for _, chunk := range tc.chunks {
					st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: "preview-quiet", Arguments: json.RawMessage(chunk)}})
				}
				endArgs := json.RawMessage(fullArgs)
				if tc.name == "trailing_next_split_past_closed_message_resets_at_end" {
					endArgs = nil
				}
				call := llm.ToolCallData{ID: "preview-quiet", Name: "communicate", Arguments: endArgs}
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
				finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
			}})
			sess := newSession(t, withClient(client), withDir(t.TempDir()), withStateDir(t.TempDir()))
			if tc.kind == EntryNotification {
				enqueueCompletedJobNotification(t, sess, "quiet-preview-job")
			}
			recorder := startPreviewEventRecorder(sess)
			input := "run"
			if tc.kind == EntryNotification {
				input = ""
			}
			if _, err := sess.ProcessInputKind(tripwireCtx(t), input, nil, tc.kind); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
			evs := recorder.stop(sess)

			var starts, resets, comms int
			var sawResetBeforeToolEnd, sawResetBeforeComm bool
			var resetEvents []events.CommunicatePreviewResetData
			sawToolEnd, sawComm := false, false
			for _, ev := range evs {
				switch ev.Kind {
				case events.EventCommunicatePreviewStart:
					starts++
				case events.EventCommunicatePreviewReset:
					resets++
					resetEvents = append(resetEvents, ev.Data.(events.CommunicatePreviewResetData))
					if !sawToolEnd {
						sawResetBeforeToolEnd = true
					}
					if !sawComm {
						sawResetBeforeComm = true
					}
				case events.EventToolCallEnd:
					sawToolEnd = true
				case events.EventCommunicate:
					sawComm = true
					comms++
				}
			}
			if starts != tc.wantStarts || resets != tc.wantResets || comms != tc.wantComms {
				t.Fatalf("starts=%d resets=%d comms=%d, want starts=%d resets=%d comms=%d",
					starts, resets, comms, tc.wantStarts, tc.wantResets, tc.wantComms)
			}
			if sawResetBeforeToolEnd != tc.wantResetPreEnd {
				t.Fatalf("sawResetBeforeToolEnd=%v, want %v", sawResetBeforeToolEnd, tc.wantResetPreEnd)
			}
			if tc.wantComms > 0 && sawResetBeforeComm != tc.wantResetPreComm {
				t.Fatalf("sawResetBeforeComm=%v, want %v", sawResetBeforeComm, tc.wantResetPreComm)
			}
			for _, rd := range resetEvents {
				if rd.Quiet != tc.wantResetQuiet {
					t.Fatalf("reset event Quiet=%v, want %v (event=%+v)", rd.Quiet, tc.wantResetQuiet, rd)
				}
			}
			lifecycle := inspectPreviewLifecycle(evs)
			if len(lifecycle.active) != 0 {
				t.Fatalf("dangling active previews: %v", lifecycle.active)
			}
		})
	}
}

func TestCallModelWithFallbackPanicResetsTransferredPrimaryExactlyOnce(t *testing.T) {
	var streams, hooks atomic.Int32
	client := llm.NewClient()
	client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
		if streams.Add(1) == 1 {
			call := communicateCall("primary-call", "primary")
			sendCommunicatePreview(st, call)
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: llm.ErrorFromHTTPStatus("openai", 403, "fallback", nil, nil)})
			return
		}
		call := communicateCall("fallback-call", "fallback")
		sendCommunicatePreview(st, call)
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-primary"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{ModelFallbacks: []string{"gpt-fallback"}})
	if err != nil {
		t.Fatal(err)
	}
	old := sessionCallModelAfterConsumeHook
	sessionCallModelAfterConsumeHook = func() {
		if hooks.Add(1) == 2 {
			panic("fallback transfer")
		}
	}
	t.Cleanup(func() { sessionCallModelAfterConsumeHook = old })
	collect := drainEvents(sess)
	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		_, _, _, _, _ = sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("gpt-primary"), llm.Request{Provider: "openai", Model: "gpt-primary", Messages: []llm.Message{llm.User("run")}}, nil, ""))
	}()
	sess.Close()
	got := collect()
	if !panicked {
		t.Fatal("fallback call did not panic")
	}
	resets := map[string]int{}
	for _, ev := range got {
		if ev.Kind == events.EventCommunicatePreviewReset {
			resets[ev.Data.(events.CommunicatePreviewResetData).CallID]++
		}
	}
	if !maps.Equal(resets, map[string]int{"primary-call": 1, "fallback-call": 1}) {
		t.Fatalf("exact reset counts=%v events=%v", resets, got)
	}
}

func TestCommunicatePreviewResetsWhenCallerAbortsAfterStream(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	call := communicateCall("call-1", "preview")
	client := llm.NewClient()
	client.Register(&streamingAdapter{
		name: "openai",
		streamScript: func(st *llm.ChanStream) {
			sendCommunicatePreview(st, call)
			st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
			finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
			st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
		},
	})
	sess := newSession(t, withClient(client), withDir(dir), withConfig(SessionConfig{}))
	var got []events.EventKind
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			got = append(got, ev.Kind)
		}
	}()
	ctx := context.WithValue(context.Background(), sessionLifecycleFaultsKey{}, map[string]error{
		"abort_after_model": errors.New("abort after model"),
	})
	if _, err := sess.ProcessInput(ctx, "run", nil); err == nil {
		t.Fatal("ProcessInput succeeded after injected abort_after_model")
	}
	sess.Close()
	<-done

	start, delta, reset, completed := 0, 0, 0, 0
	for _, kind := range got {
		switch kind {
		case events.EventCommunicatePreviewStart:
			start++
		case events.EventCommunicatePreviewDelta:
			delta++
		case events.EventCommunicatePreviewReset:
			reset++
		case events.EventCommunicate:
			completed++
		}
	}
	if start != 1 || delta != 1 || reset != 1 || completed != 0 {
		t.Fatalf("preview lifecycle start=%d delta=%d reset=%d communicate=%d events=%v", start, delta, reset, completed, got)
	}
}

type previewEventRecorder struct {
	collect func() []events.SessionEvent
}

func startPreviewEventRecorder(sess *Session) *previewEventRecorder {
	return &previewEventRecorder{collect: drainEvents(sess)}
}

func (r *previewEventRecorder) stop(sess *Session) []events.SessionEvent {
	sess.Close()
	return r.collect()
}

func sendCommunicatePreview(st *llm.ChanStream, call llm.ToolCallData) {
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: call.ID, Name: call.Name}})
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: call.ID, Arguments: call.Arguments}})
}

type previewLifecycle struct {
	active            map[string]struct{}
	resets            map[string]int
	startsWhileActive map[string]int
	maxActive         int
}

func inspectPreviewLifecycle(evs []events.SessionEvent) previewLifecycle {
	result := previewLifecycle{
		active:            map[string]struct{}{},
		resets:            map[string]int{},
		startsWhileActive: map[string]int{},
	}
	for _, ev := range evs {
		switch ev.Kind {
		case events.EventCommunicatePreviewStart:
			callID := ev.Data.(events.CommunicatePreviewStartData).CallID
			if _, active := result.active[callID]; active {
				result.startsWhileActive[callID]++
			}
			result.active[callID] = struct{}{}
			result.maxActive = max(result.maxActive, len(result.active))
		case events.EventCommunicatePreviewReset:
			callID := ev.Data.(events.CommunicatePreviewResetData).CallID
			result.resets[callID]++
			delete(result.active, callID)
		case events.EventCommunicate:
			delete(result.active, ev.Data.(events.CommunicateData).CallID)
		}
	}
	return result
}

func TestCommunicatePreviewWaitsForNonWhitespaceMessage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		kind       EntryKind
		chunks     []string
		wantStarts int
		wantText   string
	}{
		{
			name:       "whitespace_only_message_emits_no_preview",
			kind:       EntryNotification,
			chunks:     []string{`{"content":"   "}`},
			wantStarts: 0,
			wantText:   "",
		},
		{
			name:       "leading_whitespace_streams_full_message_once_nonwhitespace_arrives",
			kind:       EntryUserInput,
			chunks:     []string{`{"content":"  `, `hello"}`},
			wantStarts: 1,
			wantText:   "  hello",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fullArgs := strings.Join(tc.chunks, "")
			client := llm.NewClient()
			var streamAttempt atomic.Int32
			client.Register(&streamingAdapter{name: "openai", streamScript: func(st *llm.ChanStream) {
				if streamAttempt.Add(1) > 1 {
					finishCall := llm.ToolCallData{ID: "preview-ws-finish", Name: "communicate", Arguments: json.RawMessage(`{"next":"log_quietly_and_end_turn","content":"no action needed"}`)}
					sendCommunicatePreview(st, finishCall)
					st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &finishCall})
					finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
					st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
					return
				}
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "preview-ws", Name: "communicate"}})
				for _, chunk := range tc.chunks {
					st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: "preview-ws", Arguments: json.RawMessage(chunk)}})
				}
				call := llm.ToolCallData{ID: "preview-ws", Name: "communicate", Arguments: json.RawMessage(fullArgs)}
				st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
				finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
			}})
			sess := newSession(t, withClient(client), withDir(t.TempDir()), withStateDir(t.TempDir()))
			if tc.kind == EntryNotification {
				enqueueCompletedJobNotification(t, sess, "ws-job")
			}
			recorder := startPreviewEventRecorder(sess)
			input := "run"
			if tc.kind == EntryNotification {
				input = ""
			}
			if _, err := sess.ProcessInputKind(tripwireCtx(t), input, nil, tc.kind); err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
			evs := recorder.stop(sess)
			var starts int
			var streamed strings.Builder
			for _, ev := range evs {
				switch ev.Kind {
				case events.EventCommunicatePreviewStart:
					starts++
				case events.EventCommunicatePreviewDelta:
					streamed.WriteString(ev.Data.(events.CommunicatePreviewDeltaData).Delta)
				}
			}
			if starts != tc.wantStarts || streamed.String() != tc.wantText {
				t.Fatalf("starts=%d streamed=%q, want starts=%d streamed=%q", starts, streamed.String(), tc.wantStarts, tc.wantText)
			}
		})
	}
}

func communicateWithStructured(message string, output map[string]any) llm.Response {
	args, _ := json.Marshal(map[string]any{
		"content": message,
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output":  output,
	})
	return llm.Response{Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        "communicate_test_call",
				Name:      "communicate",
				Arguments: args,
				Type:      "function",
			},
		}},
	}}
}

func communicateWithDefaultOutput(message string) llm.Response {
	return communicateWithStructured(message, map[string]any{
		"message":   message,
		"data":      map[string]any{},
		"artifacts": []string{},
	})
}

func wrapCommunicateResponse(resp llm.Response) llm.Response {
	text := strings.TrimSpace(resp.Text())
	if text == "" || len(resp.ToolCalls()) > 0 {
		return resp
	}

	wrapped := resp
	wrapped.Message = resp.Message
	wrapped.Message.Content = append(append([]llm.ContentPart{}, resp.Message.Content...), llm.ContentPart{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:        "communicate_test_call",
			Name:      "communicate",
			Arguments: agenttest.CommunicateResponse(true, text).ToolCalls()[0].Arguments,
			Type:      "function",
		},
	})
	return wrapped
}
