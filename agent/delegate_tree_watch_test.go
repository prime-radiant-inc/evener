package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// ---------------------------------------------------------------------------
// validateWatchReceiptLocked
// ---------------------------------------------------------------------------

func TestValidateWatchReceiptLockedClosing(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{closing: true}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "dlg_2", false); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy for closing, got %v", err)
	}
}

func TestValidateWatchReceiptLockedSourceNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	if err := c.validateWatchReceiptLocked("dlg_missing", 1, "", false); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for missing source, got %v", err)
	}
}

func TestValidateWatchReceiptLockedSourceGenerationMismatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 2},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "", false); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for generation mismatch, got %v", err)
	}
}

func TestValidateWatchReceiptLockedSourceNotRunning(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: false},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "", false); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for non-running source, got %v", err)
	}
}

func TestValidateWatchReceiptLockedTerminalSource(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: false},
		},
	}
	// terminalSource=true bypasses CurrentRunOpen check
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "", true); err != nil {
		t.Fatalf("expected no error for terminal source, got %v", err)
	}
}

func TestValidateWatchReceiptLockedReceiverNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: true},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "dlg_missing", false); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("expected errDelegateNotControllable for missing receiver, got %v", err)
	}
}

func TestValidateWatchReceiptLockedValid(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: true},
			"dlg_2": {Generation: 1},
		},
	}
	if err := c.validateWatchReceiptLocked("dlg_1", 1, "dlg_2", false); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateWatchReceiptLockedEmptySourceAndReceiver(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if err := c.validateWatchReceiptLocked("", 0, "", false); err != nil {
		t.Fatalf("expected no error for empty source and receiver, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// stopIntersectsWatchLocked
// ---------------------------------------------------------------------------

func TestStopIntersectsWatchLockedNoStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected false with no stop")
	}
}

func TestStopIntersectsWatchLockedSourceCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{
			members: map[string]struct{}{"dlg_1": {}},
		},
	}
	if !c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected true for source covered by stop")
	}
}

func TestStopIntersectsWatchLockedReceiverCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{
			members: map[string]struct{}{"dlg_2": {}},
		},
	}
	if !c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected true for receiver covered by stop")
	}
}

func TestStopIntersectsWatchLockedNeitherCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{
			members: map[string]struct{}{"dlg_other": {}},
		},
	}
	if c.stopIntersectsWatchLocked("dlg_1", "dlg_2") {
		t.Fatalf("expected false for neither covered")
	}
}

// TestAcquireWatchDelivery_NewDelivery covers the new-delivery path
// (lines 156-164) where a delivery is created from scratch.
func TestAcquireWatchDelivery_NewDelivery(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")

	receipt, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("AcquireWatchDelivery: %v", err)
	}
	if receipt == nil || receipt.deliveryID != "delivery-1" {
		t.Fatalf("unexpected receipt: %#v", receipt)
	}
	if receipt.sourceDelegateID != "dlg_source" || receipt.receiverDelegateID != "dlg_recv" {
		t.Fatalf("receipt source/receiver wrong: %#v", receipt)
	}
}

// TestAcquireWatchDelivery_Idempotent covers the idempotent return path
// (lines 145-152) where the same delivery is requested again.
func TestAcquireWatchDelivery_Idempotent(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")

	first, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("first AcquireWatchDelivery: %v", err)
	}
	second, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("second AcquireWatchDelivery: %v", err)
	}
	if first != second {
		t.Fatalf("expected idempotent return of same receipt, got %#v vs %#v", first, second)
	}
}

// TestAcquireWatchDelivery_StaleLeaseMismatch covers the stale-lease path
// (lines 147-149) where a matching deliveryID/updateSeq has different source.
func TestAcquireWatchDelivery_StaleLeaseMismatch(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")
	seedDelegateControllerRunning(t, c, "dlg_other", "")

	_, err := c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err != nil {
		t.Fatalf("first AcquireWatchDelivery: %v", err)
	}
	// Same deliveryID and updateSeq but different source — should return stale lease error.
	_, err = c.AcquireWatchDelivery("dlg_other", 1, "dlg_recv", "delivery-1", 1, false)
	if err == nil {
		t.Fatal("expected stale lease error for mismatched source")
	}
}

// TestAcquireWatchDelivery_StopIntersects covers the stop-intersection path
// (lines 153-155).
func TestAcquireWatchDelivery_StopIntersects(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_source")
	seedDelegateControllerRunning(t, c, "dlg_recv", "")

	// Start a stop that covers the source.
	_, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_source")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	_, err = c.AcquireWatchDelivery("dlg_source", 1, "dlg_recv", "delivery-1", 1, false)
	if err == nil {
		t.Fatal("expected target busy error for stop intersection")
	}
}

// TestAcquireWatchDelivery_ValidationError covers the validation error path
// (lines 142-143).
func TestAcquireWatchDelivery_ValidationError(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	// No delegates seeded — source not found.
	_, err := c.AcquireWatchDelivery("dlg_nonexistent", 1, "", "delivery-1", 1, false)
	if err == nil {
		t.Fatal("expected validation error for nonexistent source")
	}
}

// ---------------------------------------------------------------------------
// CompleteWatchDelivery
// ---------------------------------------------------------------------------

func TestCompleteWatchDeliveryNilReceipt(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if err := c.CompleteWatchDelivery(nil); err != nil {
		t.Fatalf("expected no error for nil receipt, got %v", err)
	}
}

func TestCompleteWatchDeliveryWrongController(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	receipt := &delegateWatchReceipt{controller: &delegateTreeController{}, token: 1}
	if err := c.CompleteWatchDelivery(receipt); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease, got %v", err)
	}
}

func TestCompleteWatchDeliveryNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchDeliveries: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	if err := c.CompleteWatchDelivery(receipt); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for not found, got %v", err)
	}
}

func TestCompleteWatchDeliveryFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchDeliveries: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchDeliveries[1] = receipt
	if err := c.CompleteWatchDelivery(receipt); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, exists := c.watchDeliveries[1]; exists {
		t.Fatalf("expected receipt to be deleted")
	}
}

func TestCompleteWatchDeliveryWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchDeliveries: map[uint64]*delegateWatchReceipt{},
		stop: &delegateStopState{
			watchDeliveries: map[uint64]struct{}{1: {}},
		},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchDeliveries[1] = receipt
	if err := c.CompleteWatchDelivery(receipt); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, exists := c.stop.watchDeliveries[1]; exists {
		t.Fatalf("expected receipt to be deleted from stop.watchDeliveries")
	}
}

// ---------------------------------------------------------------------------
// AbortWatchEnqueue
// ---------------------------------------------------------------------------

func TestAbortWatchEnqueueNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	c.AbortWatchEnqueue(nil) // should be a no-op
}

func TestAbortWatchEnqueueWrongController(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: &delegateTreeController{}, token: 1}
	c.AbortWatchEnqueue(receipt) // should be a no-op (wrong controller)
}

func TestAbortWatchEnqueueNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.AbortWatchEnqueue(receipt) // should be a no-op (not in map)
}

func TestAbortWatchEnqueueFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchEnqueues[1] = receipt
	c.AbortWatchEnqueue(receipt)
	if _, exists := c.watchEnqueues[1]; exists {
		t.Fatalf("expected receipt to be deleted")
	}
}

func TestAbortWatchEnqueueWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		watchEnqueues: map[uint64]*delegateWatchReceipt{},
		stop: &delegateStopState{
			watchEnqueues: map[uint64]struct{}{1: {}},
		},
	}
	receipt := &delegateWatchReceipt{controller: c, token: 1}
	c.watchEnqueues[1] = receipt
	c.AbortWatchEnqueue(receipt)
	if _, exists := c.stop.watchEnqueues[1]; exists {
		t.Fatalf("expected receipt to be deleted from stop.watchEnqueues")
	}
}

// ---------------------------------------------------------------------------
// watchSourceSessions
// ---------------------------------------------------------------------------

func TestWatchSourceSessionsEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	sessions := c.watchSourceSessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}

func TestWatchSourceSessionsWithRoot(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	sessions := c.watchSourceSessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions (rootRuntime is nil), got %d", len(sessions))
	}
}

// TestStableWatchReceiver_RootReceiver covers the root receiver path
// (lines 188-193).
func TestStableWatchReceiver_RootReceiver(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	// Root runtime is not set up in the test harness, so it should fail.
	_, err := c.stableWatchReceiver("root-session", "")
	if err == nil {
		t.Fatal("expected error for root receiver without root runtime")
	}
}

// TestStableWatchReceiver_NonRootEmptyID covers the non-root empty-id path
// (lines 188-191).
func TestStableWatchReceiver_NonRootEmptyID(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, err := c.stableWatchReceiver("other-session", "")
	if err == nil {
		t.Fatal("expected error for non-root empty receiver ID")
	}
}

// TestStableWatchReceiver_DelegateNotFound covers the delegate-not-found path
// (lines 194-197).
func TestStableWatchReceiver_DelegateNotFound(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, err := c.stableWatchReceiver("any-session", "dlg_nonexistent")
	if err == nil {
		t.Fatal("expected error for nonexistent delegate receiver")
	}
}

// TestStableWatchReceiver_SessionMismatch covers the session-mismatch path
// (lines 195-197).
func TestStableWatchReceiver_SessionMismatch(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	// The child session ID is "child-dlg_target", so a different session ID should fail.
	_, err := c.stableWatchReceiver("wrong-session", "dlg_target")
	if err == nil {
		t.Fatal("expected error for session mismatch")
	}
}

// TestStableWatchBootstrapSnapshot covers the snapshot function (lines 342-374).
func TestStableWatchBootstrapSnapshot(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	snapshot := c.stableWatchBootstrapSnapshot()
	if snapshot.StateDir == "" {
		t.Fatal("expected non-empty stateDir")
	}
	if len(snapshot.StorePaths) == 0 {
		t.Fatal("expected at least one store path")
	}
	// Should include root session and the delegate.
	if _, ok := snapshot.ReceiverByID[""]; !ok {
		t.Fatal("expected root receiver")
	}
	if _, ok := snapshot.ReceiverByID["dlg_target"]; !ok {
		t.Fatal("expected delegate receiver")
	}
}

// TestStableWatchBootstrapSnapshot_NilAggregate covers the nil-aggregate skip
// (line 352-353).
func TestStableWatchBootstrapSnapshot_NilAggregate(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.mu.Lock()
	c.durable["dlg_nil"] = nil
	c.mu.Unlock()
	snapshot := c.stableWatchBootstrapSnapshot()
	// The nil aggregate should be skipped — no receiver for it.
	if _, ok := snapshot.ReceiverByID["dlg_nil"]; ok {
		t.Fatal("expected nil aggregate to be skipped")
	}
}

// ---------------------------------------------------------------------------
// repairStableWatchDeliveriesForBootstrap nil controller
// ---------------------------------------------------------------------------

func TestRepairStableWatchDeliveriesForBootstrapNil(t *testing.T) {
	t.Parallel()
	if err := repairStableWatchDeliveriesForBootstrap(nil); err == nil {
		t.Fatalf("expected error for nil controller")
	}
}

func TestRepairStableWatchDeliveriesForBootstrap_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := repairStableWatchDeliveriesForBootstrap(c)
	if err == nil {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}
