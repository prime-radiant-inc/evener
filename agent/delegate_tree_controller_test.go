package agent

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision"
)

// TestOpenDelegateTreeController_NilStore covers the nil-store validation
// (lines 189-190).
func TestOpenDelegateTreeController_NilStore(t *testing.T) {
	t.Parallel()
	_, err := openDelegateTreeController(delegateTreeControllerConfig{
		rootSessionID: "root",
		now:           func() time.Time { return testTime },
	})
	if err == nil {
		t.Fatal("expected error for nil store")
	}
}

// TestOpenDelegateTreeController_EmptyRootSessionID covers the empty-root
// validation (lines 192-193).
func TestOpenDelegateTreeController_EmptyRootSessionID(t *testing.T) {
	dir := t.TempDir()
	store, err := delegatestore.Open(dir + "/delegates.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	_, err = openDelegateTreeController(delegateTreeControllerConfig{
		store: store,
		now:   func() time.Time { return testTime },
	})
	if err == nil {
		t.Fatal("expected error for empty root session ID")
	}
}

// TestOpenDelegateTreeController_Defaults covers the default-value paths
// (lines 195-211): nil now, turnLimit <= 0, driveLimit <= 0, maxRetainedTerminal <= 0,
// nil newDelegateID, nil attentionOpen.
func TestOpenDelegateTreeController_Defaults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store, err := delegatestore.Open(dir + "/delegates.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root",
		stateDir:      dir,
		worktreeRoot:  dir + "/wt",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.turnLimit <= 0 {
		t.Fatal("expected default turnLimit > 0")
	}
	if c.driveLimit <= 0 {
		t.Fatal("expected default driveLimit > 0")
	}
	if c.maxRetainedTerminal <= 0 {
		t.Fatal("expected default maxRetainedTerminal > 0")
	}
	if c.newDelegateID == nil {
		t.Fatal("expected non-nil newDelegateID")
	}
	if c.attentionOpen == nil {
		t.Fatal("expected non-nil attentionOpen")
	}
}

func TestDelegateControllerDirectOwnerAuthorization(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_direct", "")
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.authorizeMutationLocked(rootDelegateActor("root-session"), "dlg_direct"); err != nil {
		t.Fatalf("root direct-owner authorization: %v", err)
	}

	parent := delegateActor{lease: &delegateLease{delegateID: "dlg_parent", generation: 1}}
	if err := c.authorizeMutationLocked(parent, "dlg_child"); err != nil {
		t.Fatalf("delegate direct-owner authorization: %v", err)
	}
}

func TestDelegateControllerRejectsSiblingAndVisibleDescendantMutation(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 2)
	seedDelegateControllerRunning(t, c, "dlg_left", "")
	seedDelegateControllerRunning(t, c, "dlg_right", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_left")
	seedDelegateControllerIdle(t, c, "dlg_grandchild", "dlg_child")
	c.mu.Lock()
	defer c.mu.Unlock()

	left := delegateActor{lease: &delegateLease{delegateID: "dlg_left", generation: 1}}
	if err := c.authorizeMutationLocked(left, "dlg_right"); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("sibling authorization error = %v, want not controllable", err)
	}
	if err := c.authorizeMutationLocked(left, "dlg_grandchild"); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("visible descendant authorization error = %v, want not controllable", err)
	}
}

func TestDelegateControllerRejectsStaleActorLease(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerRunning(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_parent")
	c.mu.Lock()
	defer c.mu.Unlock()

	stale := delegateActor{lease: &delegateLease{delegateID: "dlg_parent", generation: 2}}
	if err := c.authorizeMutationLocked(stale, "dlg_child"); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale actor authorization error = %v, want stale lease", err)
	}
}

// TestAuthorizeMutationLocked_NonexistentDelegate covers the error path
// for a delegate that doesn't exist in durable.
func TestAuthorizeMutationLocked_NonexistentDelegate(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	err := c.authorizeMutationLocked(rootDelegateActor("root-session"), "nonexistent")
	if !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("err = %v, want errDelegateNotControllable", err)
	}
}

// TestAuthorizeMutationLocked_WrongOwner covers the error path for a
// delegate owned by a different session.
func TestAuthorizeMutationLocked_WrongOwner(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	// Use an actor from a different session.
	err := c.authorizeMutationLocked(delegateActor{rootSessionID: "wrong-session"}, "dlg_target")
	if !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("err = %v, want errDelegateNotControllable", err)
	}
}

// TestAuthorizeMutationLocked_WithLease covers the path where the actor
// has a lease (nested delegate). The actor's lease must be for the parent
// and the target must be the child.
func TestAuthorizeMutationLocked_WithLease(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_parent")
	seedDelegateControllerRunning(t, c, "dlg_child", "dlg_parent")
	c.mu.Lock()
	defer c.mu.Unlock()
	lease := delegateLease{delegateID: "dlg_parent", generation: 1}
	actor := delegateActor{rootSessionID: "root-session", lease: &lease}
	err := c.authorizeMutationLocked(actor, "dlg_child")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// leaseAdmissionFixture is a controller holding one running delegate whose lease
// is current, bound to a ready runtime, and admissible.
func leaseAdmissionFixture() (*delegateTreeController, delegateLease) {
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	return &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: true, Resumable: true, Phase: delegatestore.PhaseRunning},
		},
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: readyDelegateBinding(lease, nil)},
		},
		reclaiming: map[string]uint64{},
	}, lease
}

// A lease is exact only while its generation is the open one and the live
// binding was made for that same lease. Each row breaks one of those facts.
func TestExactLeaseLocked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		spoil func(*delegateTreeController)
	}{
		{"unknown delegate", func(c *delegateTreeController) { delete(c.durable, "dlg_1") }},
		{"later generation", func(c *delegateTreeController) { c.durable["dlg_1"].Generation = 2 }},
		{"run already closed", func(c *delegateTreeController) { c.durable["dlg_1"].CurrentRunOpen = false }},
		{"no live state", func(c *delegateTreeController) { delete(c.live, "dlg_1") }},
		{"no binding", func(c *delegateTreeController) { c.live["dlg_1"].binding = nil }},
		{"binding of another lease", func(c *delegateTreeController) {
			c.live["dlg_1"].binding = readyDelegateBinding(delegateLease{delegateID: "dlg_1", generation: 2}, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, lease := leaseAdmissionFixture()
			if aggregate, live, err := c.exactLeaseLocked(lease); err != nil || aggregate != c.durable["dlg_1"] || live != c.live["dlg_1"] {
				t.Fatalf("current lease = (%p, %p, %v), want the delegate's own state", aggregate, live, err)
			}
			tc.spoil(c)
			if _, _, err := c.exactLeaseLocked(lease); !errors.Is(err, errDelegateStaleLease) {
				t.Fatalf("err = %v, want errDelegateStaleLease", err)
			}
		})
	}
}

// An exact lease is still refused while anything fences new work on the
// delegate. Each row raises one fence on an otherwise admissible lease.
func TestAdmitLeaseLocked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fence func(*delegateTreeController)
	}{
		{"controller closing", func(c *delegateTreeController) { c.closing = true }},
		{"runtime being reclaimed", func(c *delegateTreeController) { c.reclaiming["dlg_1"] = 1 }},
		{"recovery required", func(c *delegateTreeController) { c.live["dlg_1"].recoveryRequired = true }},
		{"stop pending", func(c *delegateTreeController) { c.durable["dlg_1"].PendingStopSeq = 1 }},
		{"no longer resumable", func(c *delegateTreeController) { c.durable["dlg_1"].Resumable = false }},
		{"runtime not ready", func(c *delegateTreeController) { c.live["dlg_1"].binding.RevokeReady() }},
		{"ancestor stopping", func(c *delegateTreeController) {
			c.durable["dlg_1"].Descriptor.ParentDelegateID = "dlg_parent"
			c.durable["dlg_parent"] = &delegatestore.Aggregate{Resumable: true, PendingStopSeq: 1}
		}},
		{"another phase", func(c *delegateTreeController) { c.durable["dlg_1"].Phase = delegatestore.PhaseStopping }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, lease := leaseAdmissionFixture()
			if _, _, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning); err != nil {
				t.Fatalf("unfenced lease refused: %v", err)
			}
			tc.fence(c)
			if _, _, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("err = %v, want errDelegateTargetBusy", err)
			}
		})
	}
}

// TestDelegateActorDescribe covers the describe method on delegateActor.
func TestDelegateActorDescribe(t *testing.T) {
	t.Parallel()
	t.Run("with lease", func(t *testing.T) {
		lease := delegateLease{delegateID: "dlg_1", generation: 1}
		a := delegateActor{lease: &lease}
		if got := a.describe(); got != "delegate dlg_1" {
			t.Fatalf("expected 'delegate dlg_1', got %q", got)
		}
	})
	t.Run("with root session", func(t *testing.T) {
		a := delegateActor{rootSessionID: "root-sess"}
		if got := a.describe(); got != "root session root-sess" {
			t.Fatalf("expected 'root session root-sess', got %q", got)
		}
	})
	t.Run("empty", func(t *testing.T) {
		a := delegateActor{}
		if got := a.describe(); got != "" {
			t.Fatalf("expected empty, got %q", got)
		}
	})
}

// TestAdmitLeaseLocked_NilDurable covers the nil-durable path in
// admitLeaseLocked.
func TestAdmitLeaseLocked_NilDurable(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _, err := c.admitLeaseLocked(delegateLease{delegateID: "nonexistent", generation: 1}, delegatestore.PhaseRunning)
	if err == nil {
		t.Fatal("expected error for nonexistent delegate")
	}
}

// ---------------------------------------------------------------------------
// delegateCapacityKind constants
// ---------------------------------------------------------------------------

func TestDelegateCapacityKind(t *testing.T) {
	t.Parallel()
	if delegateTurnCapacity != 0 {
		t.Fatalf("delegateTurnCapacity = %d, want 0", delegateTurnCapacity)
	}
	if delegateDriveCapacity != 1 {
		t.Fatalf("delegateDriveCapacity = %d, want 1", delegateDriveCapacity)
	}
}

func TestDelegateControllerReservationHoldsCapacity(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_first")
	seedDelegateControllerIdle(t, c, "dlg_second", "")

	first, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_first")
	if err != nil {
		t.Fatalf("ReserveStart first: %v", err)
	}
	if got := c.durable["dlg_first"].Generation; got != 0 {
		t.Fatalf("durable generation while reserved = %d, want 0", got)
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_second"); !errors.Is(err, supervision.ErrTreeAtCapacity) {
		t.Fatalf("ReserveStart at capacity error = %v, want capacity", err)
	}
	if turns, drives := c.capacityInUse(); turns != 1 || drives != 0 {
		t.Fatalf("capacity in use = (%d, %d), want (1, 0)", turns, drives)
	}
	if err := c.AbortStart(first); err != nil {
		t.Fatalf("AbortStart: %v", err)
	}
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_second"); err != nil {
		t.Fatalf("ReserveStart after abort: %v", err)
	}
}

func TestDelegateControllerConcurrentIdleReservationsChooseOne(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			_, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)

	var succeeded, busy int
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, errDelegateTargetBusy):
			busy++
		default:
			t.Fatalf("ReserveStart concurrent error = %v", err)
		}
	}
	if succeeded != 1 || busy != 1 {
		t.Fatalf("concurrent results success=%d busy=%d, want 1 and 1", succeeded, busy)
	}
	if turns, _ := c.capacityInUse(); turns != 1 {
		t.Fatalf("turn capacity = %d, want 1", turns)
	}
}

// ---------------------------------------------------------------------------
// reserveCapacityLocked / releaseCapacityLocked
// ---------------------------------------------------------------------------

func TestReserveAndReleaseCapacityLocked(t *testing.T) {
	t.Parallel()
	t.Run("turn capacity unlimited", func(t *testing.T) {
		c := &delegateTreeController{}
		if !c.reserveCapacityLocked(delegateTurnCapacity) {
			t.Fatalf("expected reserve to succeed")
		}
		if !c.reserveCapacityLocked(delegateTurnCapacity) {
			t.Fatalf("expected second reserve to succeed (unlimited)")
		}
		if c.turnsInUse != 2 {
			t.Fatalf("turnsInUse = %d, want 2", c.turnsInUse)
		}
		c.releaseCapacityLocked(delegateTurnCapacity)
		if c.turnsInUse != 1 {
			t.Fatalf("turnsInUse = %d, want 1", c.turnsInUse)
		}
	})
	t.Run("turn capacity limited", func(t *testing.T) {
		c := &delegateTreeController{turnLimit: 2}
		if !c.reserveCapacityLocked(delegateTurnCapacity) {
			t.Fatalf("expected first reserve to succeed")
		}
		if !c.reserveCapacityLocked(delegateTurnCapacity) {
			t.Fatalf("expected second reserve to succeed")
		}
		if c.reserveCapacityLocked(delegateTurnCapacity) {
			t.Fatalf("expected third reserve to fail (at limit)")
		}
		c.releaseCapacityLocked(delegateTurnCapacity)
		if !c.reserveCapacityLocked(delegateTurnCapacity) {
			t.Fatalf("expected reserve to succeed after release")
		}
	})
	t.Run("drive capacity unlimited", func(t *testing.T) {
		c := &delegateTreeController{}
		if !c.reserveCapacityLocked(delegateDriveCapacity) {
			t.Fatalf("expected reserve to succeed")
		}
		if c.drivesInUse != 1 {
			t.Fatalf("drivesInUse = %d, want 1", c.drivesInUse)
		}
		c.releaseCapacityLocked(delegateDriveCapacity)
		if c.drivesInUse != 0 {
			t.Fatalf("drivesInUse = %d, want 0", c.drivesInUse)
		}
	})
	t.Run("drive capacity limited", func(t *testing.T) {
		c := &delegateTreeController{driveLimit: 1}
		if !c.reserveCapacityLocked(delegateDriveCapacity) {
			t.Fatalf("expected first reserve to succeed")
		}
		if c.reserveCapacityLocked(delegateDriveCapacity) {
			t.Fatalf("expected second reserve to fail (at limit)")
		}
		c.releaseCapacityLocked(delegateDriveCapacity)
		if !c.reserveCapacityLocked(delegateDriveCapacity) {
			t.Fatalf("expected reserve to succeed after release")
		}
	})
	t.Run("release below zero guarded", func(t *testing.T) {
		c := &delegateTreeController{}
		c.releaseCapacityLocked(delegateTurnCapacity)
		if c.turnsInUse != 0 {
			t.Fatalf("turnsInUse = %d, want 0 (guarded)", c.turnsInUse)
		}
		c.releaseCapacityLocked(delegateDriveCapacity)
		if c.drivesInUse != 0 {
			t.Fatalf("drivesInUse = %d, want 0 (guarded)", c.drivesInUse)
		}
	})
}

// ---------------------------------------------------------------------------
// hasAttentionStartReservationLocked
// ---------------------------------------------------------------------------

func TestHasAttentionStartReservationLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{reservations: map[uint64]*delegateStartRecord{}}
	if c.hasAttentionStartReservationLocked("dlg_1") {
		t.Fatalf("expected false with no reservations")
	}
}

func TestHasAttentionStartReservationLockedWithMatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_1", trigger: delegatestore.TriggerAttention},
		},
	}
	if !c.hasAttentionStartReservationLocked("dlg_1") {
		t.Fatalf("expected true with matching attention reservation")
	}
}

func TestHasAttentionStartReservationLockedWrongTrigger(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_1", trigger: delegatestore.TriggerOwnerInput},
		},
	}
	if c.hasAttentionStartReservationLocked("dlg_1") {
		t.Fatalf("expected false for non-attention trigger")
	}
}

func TestHasAttentionStartReservationLockedWrongID(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_other", trigger: delegatestore.TriggerAttention},
		},
	}
	if c.hasAttentionStartReservationLocked("dlg_1") {
		t.Fatalf("expected false for different delegate ID")
	}
}

// ---------------------------------------------------------------------------
// reservationRecordLocked
// ---------------------------------------------------------------------------

func TestReservationRecordLockedNilReservation(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	_, err := c.reservationRecordLocked(nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy for nil reservation, got %v", err)
	}
}

func TestReservationRecordLockedNotFound(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{},
	}
	reservation := &delegateStartReservation{delegateID: "dlg_1"}
	_, err := c.reservationRecordLocked(reservation)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy for not found, got %v", err)
	}
}

func TestReservationRecordLockedFound(t *testing.T) {
	t.Parallel()
	reservation := &delegateStartReservation{delegateID: "dlg_1"}
	record := &delegateStartRecord{
		receipt:    reservation,
		delegateID: "dlg_1",
		token:      42,
	}
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{42: record},
	}
	found, err := c.reservationRecordLocked(reservation)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if found.delegateID != "dlg_1" {
		t.Fatalf("delegateID = %q", found.delegateID)
	}
}

func TestDelegateControllerAppendFailureLeavesDurableAndLiveStateUnchanged(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	beforeBytes := readDelegateControllerFile(t, path)
	beforeDurable := cloneDelegateControllerState(t, c.durable)
	beforeLive := cloneDelegateControllerLive(c.live)

	if err := c.store.Close(); err != nil {
		t.Fatalf("Close store: %v", err)
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegateControllerRunStartedEvent("dlg_target", 1, delegatestore.TriggerOwnerInput, time.Unix(20, 0)))
	c.mu.Unlock()
	if err == nil {
		t.Fatal("appendLocked after close succeeded, want failure")
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("store bytes changed after append failure:\n got %q\nwant %q", got, beforeBytes)
	}
	if !reflect.DeepEqual(c.durable, beforeDurable) {
		t.Fatalf("durable state changed after append failure:\n got %#v\nwant %#v", c.durable, beforeDurable)
	}
	if !reflect.DeepEqual(c.live, beforeLive) {
		t.Fatalf("live state changed after append failure:\n got %#v\nwant %#v", c.live, beforeLive)
	}
}

func TestDelegateControllerRejectedBatchLeavesBytesSequenceAndFoldUnchanged(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	beforeBytes := readDelegateControllerFile(t, path)
	beforeDurable := cloneDelegateControllerState(t, c.durable)

	c.mu.Lock()
	_, err := c.appendLocked(delegateControllerRunStartedEvent("dlg_target", 2, delegatestore.TriggerOwnerInput, time.Unix(20, 0)))
	c.mu.Unlock()
	if err == nil {
		t.Fatal("appendLocked invalid generation succeeded")
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, beforeBytes) {
		t.Fatalf("store bytes changed after rejected batch:\n got %q\nwant %q", got, beforeBytes)
	}
	if !reflect.DeepEqual(c.durable, beforeDurable) {
		t.Fatalf("durable fold changed after rejected batch:\n got %#v\nwant %#v", c.durable, beforeDurable)
	}
	c.mu.Lock()
	appended, err := c.appendLocked(delegateControllerRunStartedEvent("dlg_target", 1, delegatestore.TriggerOwnerInput, time.Unix(21, 0)))
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("appendLocked valid event after rejection: %v", err)
	}
	if got := appended[0].Seq; got != 2 {
		t.Fatalf("sequence after rejected batch = %d, want 2", got)
	}
}

// TestSnapshot covers the Snapshot method returns rows.
func TestSnapshot(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	snap := c.Snapshot()
	if len(snap.rows) == 0 {
		t.Fatal("expected non-empty snapshot")
	}
}

// TestDelegateOwnerRuntime covers the delegateOwnerRuntime method.
func TestDelegateOwnerRuntime(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	// Root delegate (no parent): should return rootRuntime (nil in test harness).
	owner := c.delegateOwnerRuntime(delegateLease{delegateID: "dlg_target", generation: 1})
	// rootRuntime is nil in the test harness.
	if owner != nil {
		t.Fatalf("expected nil rootRuntime, got %v", owner)
	}
}

// TestReportActivity_ZeroAt covers the at.IsZero() path (lines 88-90).
func TestReportActivity_ZeroAt(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	if err := c.ReportActivity(delegateLease{delegateID: "dlg_target", generation: 1}, time.Time{}); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.live["dlg_target"].activityAt; !got.Equal(c.now()) {
		t.Fatalf("activity recorded at %v, want the controller clock's %v", got, c.now())
	}
}

func TestDelegateControllerSnapshotReturnsOneStableRow(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_only", "")

	plan := c.Snapshot()
	if len(plan.rows) != 1 {
		t.Fatalf("snapshot rows = %d, want 1", len(plan.rows))
	}
	if row := plan.rows[0]; row.id != "dlg_only" || row.lifecycle != delegateLifecycleIdle || row.revision != 1 {
		t.Fatalf("snapshot row = %#v, want stable idle delegate at revision 1", row)
	}
}

func TestDelegateControllerMutationReturnsCapturedSnapshot(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	first := started.plan
	if _, err := c.FinishGeneration(started.lease, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "test_finished",
	}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}

	if row := first.rows[0]; row.lifecycle != delegateLifecycleRunning || row.lastOutcome != nil {
		t.Fatalf("first captured row mutated after finish: %#v", row)
	}
}

func TestDelegateControllerCapturedSnapshotsCarryMonotonicRevision(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	finished, err := c.FinishGeneration(started.lease, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "test_finished",
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}

	first, second := started.plan.rows[0], finished.updates[0].rows[0]
	if first.revision >= second.revision {
		t.Fatalf("captured revisions = %d then %d, want increasing", first.revision, second.revision)
	}
	if first.revision != 2 || second.revision != 4 {
		t.Fatalf("captured revisions = %d then %d, want 2 then 4", first.revision, second.revision)
	}
}

func cloneDelegateControllerLive(live map[string]*delegateLiveState) map[string]*delegateLiveState {
	clone := make(map[string]*delegateLiveState, len(live))
	for id, state := range live {
		value := *state
		if state.binding != nil {
			binding := *state.binding
			value.binding = &binding
		}
		value.pendingSteers = append([]delegateSteeringAdmission(nil), state.pendingSteers...)
		value.attentionIDs = append([]string(nil), state.attentionIDs...)
		if state.waiters != nil {
			value.waiters = make(map[uint64]*delegateInlineWaiter, len(state.waiters))
			maps.Copy(value.waiters, state.waiters)
		}
		clone[id] = &value
	}
	return clone
}
