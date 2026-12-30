package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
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

// ---------------------------------------------------------------------------
// exactUnacknowledgedStableWatchSends
// ---------------------------------------------------------------------------

func TestExactUnacknowledgedStableWatchSendsEmpty(t *testing.T) {
	t.Parallel()
	result := exactUnacknowledgedStableWatchSends(nil)
	if len(result) != 0 {
		t.Fatalf("expected 0 results, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsNoStableReceiver(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: false,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for non-stable receiver, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsPendingOnly(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 1 {
		t.Fatalf("expected 1 result, got %d", len(result))
	}
	if result[0].DeliveryID != "del_1" {
		t.Fatalf("deliveryID = %q", result[0].DeliveryID)
	}
}

func TestExactUnacknowledgedStableWatchSendsDelivered(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendDelivered,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for delivered, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsDropped(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendDropped,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID: "del_1",
				UpdateSeq:  1,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for dropped, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsEvicted(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendEvicted,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID: "del_1",
				UpdateSeq:  1,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for evicted, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsMultiplePending(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_2",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "del_1",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 2 {
		t.Fatalf("expected 2 results, got %d", len(result))
	}
	// Results should be sorted by deliveryID
	if result[0].DeliveryID != "del_1" {
		t.Fatalf("expected del_1 first, got %q", result[0].DeliveryID)
	}
}

func TestExactUnacknowledgedStableWatchSendsSkipEmptyDeliveryID(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{
			Kind: jobstore.EventWatchSendPending,
			WatchSend: &jobstore.WatchSendState{
				DeliveryID:     "",
				UpdateSeq:      1,
				StableReceiver: true,
			},
		},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for empty delivery ID, got %d", len(result))
	}
}

func TestExactUnacknowledgedStableWatchSendsNilWatchSend(t *testing.T) {
	t.Parallel()
	events := []jobstore.Event{
		{Kind: jobstore.EventWatchSendPending, WatchSend: nil},
	}
	result := exactUnacknowledgedStableWatchSends(events)
	if len(result) != 0 {
		t.Fatalf("expected 0 results for nil WatchSend, got %d", len(result))
	}
}

// TestStableWatchBootstrapSnapshot covers the snapshot function (lines 342-374).
func TestStableWatchBootstrapSnapshot(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	snapshot := c.stableWatchBootstrapSnapshot()
	if snapshot.stateDir == "" {
		t.Fatal("expected non-empty stateDir")
	}
	if len(snapshot.storePaths) == 0 {
		t.Fatal("expected at least one store path")
	}
	// Should include root session and the delegate.
	if _, ok := snapshot.receiverByID[""]; !ok {
		t.Fatal("expected root receiver")
	}
	if _, ok := snapshot.receiverByID["dlg_target"]; !ok {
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
	if _, ok := snapshot.receiverByID["dlg_nil"]; ok {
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
	if err := repairStableWatchDeliveriesForBootstrap(nil); err.Error() != "stable watch bootstrap controller is nil" {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}

// TestRepairStableWatchDeliveriesForBootstrap_NoStoreFile covers the
// not-exist skip path (lines 326-328).
func TestRepairStableWatchDeliveriesForBootstrap_NoStoreFile(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	// No jobs.jsonl exists for any delegate — all are skipped.
	if err := repairStableWatchDeliveriesForBootstrap(c); err != nil {
		t.Fatalf("expected nil when no store files exist, got %v", err)
	}
}

// TestRepairStableWatchDeliveriesForBootstrap_DirectoryStoreFile covers the
// not-a-regular-file error path (lines 332-334).
func TestRepairStableWatchDeliveriesForBootstrap_DirectoryStoreFile(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	storePath := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	if err := os.MkdirAll(storePath, 0o755); err != nil {
		t.Fatalf("mkdir store path: %v", err)
	}
	err := repairStableWatchDeliveriesForBootstrap(c)
	if err == nil {
		t.Fatal("expected error for directory store file")
	}
}

// TestRepairStableWatchDeliveriesForBootstrap_ValidStoreFile covers the valid
// empty store path (lines 335-339).
func TestRepairStableWatchDeliveriesForBootstrap_ValidStoreFile(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	storePath := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(storePath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(storePath, []byte{}, 0o644); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	// Should succeed (empty store, nothing to repair).
	if err := repairStableWatchDeliveriesForBootstrap(c); err != nil {
		t.Fatalf("expected nil for empty valid store, got %v", err)
	}
}

// TestRepairStableWatchDeliveriesForBootstrap_NilController covers the nil-controller
// guard (lines 320-321).
func TestRepairStableWatchDeliveriesForBootstrap_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := repairStableWatchDeliveriesForBootstrap(c)
	if err == nil || !contains(err.Error(), "controller is nil") {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}
