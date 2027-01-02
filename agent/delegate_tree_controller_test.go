package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"golang.org/x/tools/go/packages"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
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
	if _, err := c.ReserveStart(rootDelegateActor("root-session"), "dlg_second"); !errors.Is(err, errTreeAtCapacity) {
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

func TestDelegateControllerProductionIntegrationMatchesInventory(t *testing.T) {
	t.Parallel()
	loaded, err := packages.Load(&packages.Config{Mode: packages.LoadSyntax, Dir: "."}, ".")
	if err != nil {
		t.Fatalf("load agent package: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("loaded agent packages = %d, want 1", len(loaded))
	}
	pkg := loaded[0]
	if len(pkg.Errors) != 0 {
		t.Fatalf("load agent package: %s", pkg.Errors[0])
	}
	production, err := delegateControllerProductionFiles(".")
	if err != nil {
		t.Fatalf("enumerate production files: %v", err)
	}
	loadedFiles := make([]string, 0, len(pkg.Syntax))
	for _, file := range pkg.Syntax {
		loadedFiles = append(loadedFiles, filepath.Base(pkg.Fset.Position(file.Package).Filename))
	}
	if omitted := delegateControllerOmittedProductionFiles(production, loadedFiles); len(omitted) != 0 {
		t.Fatalf("packages.Load omitted top-level production files: %v", omitted)
	}

	var violations []delegateControllerDormancyViolation
	for _, file := range pkg.Syntax {
		violations = append(violations, delegateControllerDormancyViolations(pkg.Fset, file, pkg.TypesInfo, pkg.Types)...)
	}
	for _, inventoryError := range delegateControllerDormancyInventoryErrors(violations, delegateControllerDormancyExpectedInventory) {
		t.Error(inventoryError)
	}
}

func TestDelegateControllerDormancyGuardRejectsConstructionAndAliases(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		source string
		symbol string
	}{
		{name: "constructor call", source: `package agent; func probe() { _, _ = openDelegateTreeController(delegateTreeControllerConfig{}) }`, symbol: "openDelegateTreeController"},
		{name: "constructor alias", source: `package agent; func probe() { constructor := openDelegateTreeController; _ = constructor }`, symbol: "openDelegateTreeController"},
		{name: "delivery call", source: `package agent; func probe() { deliverDelegatePacket() }`, symbol: "deliverDelegatePacket"},
		{name: "controller composite", source: `package agent; func probe() { _ = delegateTreeController{} }`, symbol: "delegateTreeController"},
		{name: "controller pointer composite", source: `package agent; func probe() { _ = &delegateTreeController{} }`, symbol: "delegateTreeController"},
		{name: "controller new", source: `package agent; func probe() { _ = new(delegateTreeController) }`, symbol: "delegateTreeController"},
		{name: "controller alias composite", source: `package agent; type active = delegateTreeController; func probe() { _ = active{} }`, symbol: "delegateTreeController"},
		{name: "controller alias new", source: `package agent; type active = delegateTreeController; func probe() { _ = new(active) }`, symbol: "delegateTreeController"},
		{name: "lifecycle call", source: `package agent; func probe(controller *delegateTreeController, reservation *delegateStartReservation) { _, _ = controller.CommitStart(reservation) }`, symbol: "CommitStart"},
		{name: "reconcile requirements call", source: `package agent; func probe(controller *delegateTreeController) { _ = controller.ReconcileRequirements() }`, symbol: "ReconcileRequirements"},
		{name: "stop reconcile requirements call", source: `package agent; func probe(controller *delegateTreeController, stop *delegateStopState) { _, _ = controller.stopReconcileRequirements(stop) }`, symbol: "stopReconcileRequirements"},
		{name: "bound lifecycle alias", source: `package agent; func probe(controller *delegateTreeController) { commit := controller.CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "lifecycle method expression", source: `package agent; func probe() { commit := (*delegateTreeController).CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "bound lifecycle reference through type alias", source: `package agent; type active = delegateTreeController; func probe(controller *active) { commit := controller.CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "lifecycle method expression through type alias", source: `package agent; type active = delegateTreeController; func probe() { commit := (*active).CommitStart; _ = commit }`, symbol: "CommitStart"},
		{name: "snapshot helper call", source: `package agent; func probe(controller *delegateTreeController) { controller.captureDelegateSnapshotLocked("id") }`, symbol: "captureDelegateSnapshotLocked"},
		{name: "bound snapshot helper alias", source: `package agent; func probe(controller *delegateTreeController) { capture := controller.captureDelegateSnapshotLocked; _ = capture }`, symbol: "captureDelegateSnapshotLocked"},
		{name: "snapshot helper method expression through type alias", source: `package agent; type active = delegateTreeController; func probe() { capture := (*active).captureDelegateSnapshotLocked; _ = capture }`, symbol: "captureDelegateSnapshotLocked"},
		{name: "session steering call", source: `package agent; func probe(session *Session) { session.appendDelegateSteeringDurably("steer", "turn_id") }`, symbol: "appendDelegateSteeringDurably"},
		{name: "bound session steering alias", source: `package agent; func probe(session *Session) { appendSteer := session.appendDelegateSteeringDurably; _ = appendSteer }`, symbol: "appendDelegateSteeringDurably"},
		{name: "session steering method expression", source: `package agent; func probe() { appendSteer := (*Session).appendDelegateSteeringDurably; _ = appendSteer }`, symbol: "appendDelegateSteeringDurably"},
		{name: "session steering method expression through type alias", source: `package agent; type child = Session; func probe() { appendSteer := (*child).appendDelegateSteeringDurably; _ = appendSteer }`, symbol: "appendDelegateSteeringDurably"},
		{name: "session attention call", source: `package agent; func probe(session *Session) { session.resolveAttentionDurably(nil, "") }`, symbol: "resolveAttentionDurably"},
		{name: "bound session attention alias", source: `package agent; func probe(session *Session) { resolve := session.resolveAttentionDurably; _ = resolve }`, symbol: "resolveAttentionDurably"},
		{name: "session attention method expression", source: `package agent; func probe() { resolve := (*Session).resolveAttentionDurably; _ = resolve }`, symbol: "resolveAttentionDurably"},
		{name: "session attention method expression through type alias", source: `package agent; type child = Session; func probe() { resolve := (*child).resolveAttentionDurably; _ = resolve }`, symbol: "resolveAttentionDurably"},
		{name: "delivery commit call", source: `package agent; func probe(commit *delegateToolResultCommit) { commit.Complete(true) }`, symbol: "Complete"},
		{name: "bound delivery commit alias", source: `package agent; func probe(commit *delegateToolResultCommit) { complete := commit.Complete; _ = complete }`, symbol: "Complete"},
		{name: "delivery commit method expression", source: `package agent; func probe() { complete := (*delegateToolResultCommit).Complete; _ = complete }`, symbol: "Complete"},
		{name: "delivery commit method expression through type alias", source: `package agent; type deliveryCommit = delegateToolResultCommit; func probe() { complete := (*deliveryCommit).Complete; _ = complete }`, symbol: "Complete"},
		{name: "unrelated lifecycle call", source: `package agent; type unrelated struct{}; func (*unrelated) CommitStart() {}; func probe(other *unrelated) { other.CommitStart() }`},
		{name: "unrelated bound lifecycle reference", source: `package agent; type unrelated struct{}; func (*unrelated) CommitStart() {}; func probe(other *unrelated) { commit := other.CommitStart; _ = commit }`},
		{name: "unrelated lifecycle method expression", source: `package agent; type unrelated struct{}; func (*unrelated) CommitStart() {}; func probe() { commit := (*unrelated).CommitStart; _ = commit }`},
		{name: "unrelated session steering call", source: `package agent; type unrelated struct{}; func (*unrelated) appendDelegateSteeringDurably(string) {}; func probe(other *unrelated) { other.appendDelegateSteeringDurably("steer") }`},
		{name: "unrelated session steering method expression", source: `package agent; type unrelated struct{}; func (*unrelated) appendDelegateSteeringDurably(string) {}; func probe() { appendSteer := (*unrelated).appendDelegateSteeringDurably; _ = appendSteer }`},
		{name: "unrelated delivery commit call", source: `package agent; type unrelated struct{}; func (*unrelated) Complete(bool) {}; func probe(other *unrelated) { other.Complete(true) }`},
		{name: "unrelated delivery commit method expression", source: `package agent; type unrelated struct{}; func (*unrelated) Complete(bool) {}; func probe() { complete := (*unrelated).Complete; _ = complete }`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			files, file, info, pkg := typeCheckDelegateControllerDormancyFixture(t, test.name+".go", test.source)
			violations := delegateControllerDormancyViolations(files, file, info, pkg)
			if test.symbol == "" {
				if len(violations) != 0 {
					t.Fatalf("violations = %#v, want unrelated lifecycle method ignored", violations)
				}
				return
			}
			if len(violations) != 1 || violations[0].symbol != test.symbol {
				t.Fatalf("violations = %#v, want one semantic reference to %s", violations, test.symbol)
			}
		})
	}
}

func TestDelegateControllerDormancyGuardRejectsOmittedProductionFile(t *testing.T) {
	t.Parallel()
	production := []string{"active.go", "inactive_windows.go"}
	loaded := []string{"active.go"}
	if got, want := delegateControllerOmittedProductionFiles(production, loaded), []string{"inactive_windows.go"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("omitted production files = %#v, want %#v", got, want)
	}
}

func TestDelegateControllerDormancyGuardRejectsExtraSameFunctionReference(t *testing.T) {
	t.Parallel()
	files, file, info, pkg := typeCheckDelegateControllerDormancyFixture(t, "delegate_tree_steer.go", `package agent
func probe(session *Session) {
	session.appendDelegateSteeringDurably("first", "turn_first")
	session.appendDelegateSteeringDurably("second", "turn_second")
}`)
	violations := delegateControllerDormancyViolations(files, file, info, pkg)
	expected := map[delegateControllerDormancyInventoryKey]int{
		{filename: "delegate_tree_steer.go", function: "probe", kind: "session steering method", symbol: "appendDelegateSteeringDurably"}: 1,
	}
	if errors := delegateControllerDormancyInventoryErrors(violations, expected); len(errors) == 0 {
		t.Fatalf("extra same-function reference was accepted: violations=%#v", violations)
	}
}

var delegateControllerLifecycleMethods = map[string]bool{
	"ReserveCreate":                       true,
	"ReserveStart":                        true,
	"ReserveAttention":                    true,
	"RegisterInlineWaiter":                true,
	"waitForDelegateInline":               true,
	"AbortStart":                          true,
	"CommitStart":                         true,
	"AttachRuntime":                       true,
	"beginIdleRuntimeInstallation":        true,
	"BeginStartInput":                     true,
	"CompleteStartInput":                  true,
	"FailCommittedStart":                  true,
	"FailCommittedRestart":                true,
	"Steer":                               true,
	"PostUpdate":                          true,
	"BeginSteerPersistence":               true,
	"CompleteSteerPersistence":            true,
	"AbortSteerPersistence":               true,
	"BeginModelRequest":                   true,
	"CompleteModelRequest":                true,
	"AbortModelRequest":                   true,
	"BeginTool":                           true,
	"BeginRunFinalization":                true,
	"CompleteSettlement":                  true,
	"AttentionResolutionsForFinalization": true,
	"RequireFinalizationRecovery":         true,
	"ReportFinalizationQuiesced":          true,
	"FinishGeneration":                    true,
	"BeginDelivery":                       true,
	"CompleteDelivery":                    true,
	"ReplayDeliveries":                    true,
	"BeginShellWork":                      true,
	"CommitShellWork":                     true,
	"AbortShellWork":                      true,
	"ReportShellFinished":                 true,
	"StopSubtree":                         true,
	"CloseResumability":                   true,
	"Close":                               true,
	"ReconcileRequirements":               true,
	"stopReconcileRequirements":           true,
	"Reconcile":                           true,
	"ReportAttentionResolved":             true,
	"ReportAttentionConsumed":             true,
	"ReportAttentionStabilized":           true,
	"captureDelegateSnapshotLocked":       true,
	"Snapshot":                            true,
}

var delegateControllerDormancyExpectedInventory = map[delegateControllerDormancyInventoryKey]int{
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "ReserveCreate"}:                                                          1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "RegisterInlineWaiter"}:                                                   1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "AbortStart"}:                                                             2,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "CommitStart"}:                                                            1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "AttachRuntime"}:                                                          1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "BeginStartInput"}:                                                        1,
	{filename: "delegate_create.go", function: "(delegateRuntime).create", kind: "lifecycle method", symbol: "CompleteStartInput"}:                                                     2,
	{filename: "delegate_create.go", function: "(delegateRuntime).failCommittedStart", kind: "lifecycle method", symbol: "FailCommittedStart"}:                                         1,
	{filename: "delegate_create.go", function: "(delegateRuntime).failAdoptedStart", kind: "lifecycle method", symbol: "FailCommittedStart"}:                                           1,
	{filename: "delegate_send.go", function: "(delegateRuntime).failStableSendStartAfterDispatch", kind: "lifecycle method", symbol: "FailCommittedRestart"}:                           1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "Steer"}:                                                                      1,
	{filename: "delegate_send.go", function: "(*Session).reserveStartAfterFinalization", kind: "lifecycle method", symbol: "ReserveStart"}:                                             2,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "RegisterInlineWaiter"}:                                                       1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "AbortStart"}:                                                                 1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "CommitStart"}:                                                                1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "AttachRuntime"}:                                                              2,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "BeginStartInput"}:                                                            1,
	{filename: "delegate_send.go", function: "(delegateRuntime).send", kind: "lifecycle method", symbol: "CompleteStartInput"}:                                                         2,
	{filename: "delegate_send.go", function: "(delegateRuntime).waitInline", kind: "lifecycle method", symbol: "waitForDelegateInline"}:                                                1,
	{filename: "delegate_send.go", function: "(*sessionCodeAgentHost).Wait", kind: "lifecycle method", symbol: "waitForDelegateInline"}:                                                1,
	{filename: "delegate_send.go", function: "(*sessionCodeAgentHost).Wait", kind: "delivery commit method", symbol: "Complete"}:                                                       1,
	{filename: "delegate_send.go", function: "abortResolutionCommits", kind: "delivery commit method", symbol: "Complete"}:                                                             2,
	{filename: "delegate_tree_attention.go", function: "(*Session).driveDelegateAttention", kind: "lifecycle method", symbol: "ReserveAttention"}:                                      1,
	{filename: "delegate_tree_attention.go", function: "(*Session).driveDelegateAttention", kind: "lifecycle method", symbol: "CommitStart"}:                                           1,
	{filename: "delegate_tree_attention.go", function: "(*Session).driveDelegateAttention", kind: "lifecycle method", symbol: "AbortStart"}:                                            1,
	{filename: "delegate_tree_attention.go", function: "(*Session).reconstructDelegateAttentionRuntime", kind: "lifecycle method", symbol: "beginIdleRuntimeInstallation"}:             1,
	{filename: "delegate_tree_attention.go", function: "(*Session).reconstructDelegateAttentionRuntime", kind: "lifecycle method", symbol: "AttachRuntime"}:                            1,
	{filename: "delegate_tree_restore.go", function: "(*Session).admitOwedDelegateAttentionStart", kind: "lifecycle method", symbol: "CommitStart"}:                                    1,
	{filename: "delegate_tree_restore.go", function: "(*Session).failOwedDelegateAttentionStart", kind: "lifecycle method", symbol: "FailCommittedRestart"}:                            1,
	{filename: "delegate_tree_restore.go", function: "(*Session).bootstrapDelegateResources", kind: "dormant function", symbol: "openDelegateTreeController"}:                          1,
	{filename: "delegate_tree_restore.go", function: "reconcileDelegateResourcesForBootstrap", kind: "lifecycle method", symbol: "ReconcileRequirements"}:                              1,
	{filename: "delegate_tree_restore.go", function: "reconcileDelegateResourcesForBootstrap", kind: "lifecycle method", symbol: "Reconcile"}:                                          1,
	{filename: "session_tools.go", function: "(*Session).postDelegateUpdate", kind: "lifecycle method", symbol: "PostUpdate"}:                                                          1,
	{filename: "delegate_tree_restore.go", function: "(*Session).bootstrapDelegateResources", kind: "lifecycle method", symbol: "ReplayDeliveries"}:                                    1,
	{filename: "delegate_tree_controller.go", function: "openDelegateTreeController", kind: "composite literal", symbol: "delegateTreeController"}:                                     1,
	{filename: "delegate_tree_start.go", function: "(*delegateTreeController).Steer", kind: "session steering method", symbol: "appendDelegateSteeringDurably"}:                        1,
	{filename: "delegate_tree_start.go", function: "(*delegateTreeController).Steer", kind: "lifecycle method", symbol: "BeginSteerPersistence"}:                                       1,
	{filename: "delegate_tree_start.go", function: "(*delegateTreeController).Steer", kind: "lifecycle method", symbol: "CompleteSteerPersistence"}:                                    1,
	{filename: "delegate_tree_start.go", function: "(*delegateTreeController).Steer", kind: "lifecycle method", symbol: "AbortSteerPersistence"}:                                       1,
	{filename: "session_model_call.go", function: "(*Session).prepareModelRequestWithError", kind: "lifecycle method", symbol: "BeginModelRequest"}:                                    1,
	{filename: "session_model_call.go", function: "(*Session).prepareModelRequestWithError", kind: "lifecycle method", symbol: "CompleteModelRequest"}:                                 1,
	{filename: "session_model_call.go", function: "(*Session).prepareModelRequestWithError", kind: "lifecycle method", symbol: "AbortModelRequest"}:                                    2,
	{filename: "session_tool_registry.go", function: "delegateSendTool", kind: "delivery commit method", symbol: "Complete"}:                                                           1,
	{filename: "session_tools.go", function: "abortDelegateToolCallDeliveryCommits", kind: "delivery commit method", symbol: "Complete"}:                                               1,
	{filename: "session_tools.go", function: "(*Session).abortDelegateDeliveryCommits", kind: "delivery commit method", symbol: "Complete"}:                                            1,
	{filename: "session_tools.go", function: "(*Session).abortQueuedDelegateDeliveryCommitsFor", kind: "delivery commit method", symbol: "Complete"}:                                   1,
	{filename: "session_tools.go", function: "(*Session).queueDelegateDeliveryCommit", kind: "delivery commit method", symbol: "Complete"}:                                             1,
	{filename: "session_tools.go", function: "(*Session).admitToolExecution", kind: "lifecycle method", symbol: "BeginTool"}:                                                           1,
	{filename: "subagents.go", function: "(*subagent).settleRunBeforeFinalize", kind: "lifecycle method", symbol: "BeginRunFinalization"}:                                              1,
	{filename: "subagents.go", function: "(*subagent).settleRunBeforeFinalize", kind: "lifecycle method", symbol: "CompleteSettlement"}:                                                1,
	{filename: "subagents.go", function: "(*subagent).settleRunBeforeFinalize", kind: "lifecycle method", symbol: "AttentionResolutionsForFinalization"}:                               1,
	{filename: "subagents.go", function: "(*subagent).settleRun", kind: "lifecycle method", symbol: "FinishGeneration"}:                                                                1,
	{filename: "delegate_send.go", function: "(*Session).releaseFinishedGeneration", kind: "lifecycle method", symbol: "ReportFinalizationQuiesced"}:                                   1,
	{filename: "delegate_delivery.go", function: "prepareColdDelegateDeliveryReplay", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                       1,
	{filename: "delegate_delivery.go", function: "deliverColdDelegatePacket", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                               2,
	{filename: "delegate_delivery.go", function: "(*Session).deliverDelegatedPlan", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                         1,
	{filename: "delegate_delivery.go", function: "(*Session).executeDelegateMutationPlans", kind: "lifecycle method", symbol: "RequireFinalizationRecovery"}:                           1,
	{filename: "delegate_delivery.go", function: "(*Session).requeueReplayableDelegateDeliveries", kind: "lifecycle method", symbol: "ReplayDeliveries"}:                               1,
	{filename: "delegate_delivery.go", function: "(*Session).acceptDelegateDeliveryPlan", kind: "dormant function", symbol: "deliverDelegatePacket"}:                                   1,
	{filename: "delegate_delivery.go", function: "(*Session).flushPendingDelegateDeliveries", kind: "dormant function", symbol: "deliverDelegatePacket"}:                               1,
	{filename: "delegate_delivery.go", function: "deliverDelegatePacket", kind: "lifecycle method", symbol: "BeginDelivery"}:                                                           1,
	{filename: "delegate_delivery.go", function: "deliverDelegatePacket", kind: "lifecycle method", symbol: "CompleteDelivery"}:                                                        6,
	{filename: "delegate_delivery.go", function: "(*delegateToolResultCommit).Complete", kind: "lifecycle method", symbol: "CompleteDelivery"}:                                         1,
	{filename: "delegate_delivery.go", function: "completeDelegateDeliveryCommits", kind: "delivery commit method", symbol: "Complete"}:                                                1,
	{filename: "delegate_tree_restore.go", function: "(*delegateTreeController).executeDelegateAttentionCleanup", kind: "lifecycle method", symbol: "ReportAttentionResolved"}:         1,
	{filename: "delegate_tree_restore.go", function: "(*delegateTreeController).executeDelegateAttentionCleanup", kind: "lifecycle method", symbol: "ReportAttentionConsumed"}:         1,
	{filename: "delegate_tree_restore.go", function: "(*delegateTreeController).executeDelegateAttentionCleanup", kind: "lifecycle method", symbol: "ReportAttentionStabilized"}:       1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).shellAdmission", kind: "lifecycle method", symbol: "BeginShellWork"}:                                1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).shellAdmission", kind: "lifecycle method", symbol: "CommitShellWork"}:                               1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).shellAdmission", kind: "lifecycle method", symbol: "AbortShellWork"}:                                1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).shellAdmission", kind: "lifecycle method", symbol: "ReportShellFinished"}:                           1,
	{filename: "session_activity.go", function: "loadLiveActivityBase", kind: "lifecycle method", symbol: "Snapshot"}:                                                                  1,
	{filename: "session_attention.go", function: "(*Session).resolveAttentionDurably", kind: "session attention method", symbol: "resolveAttentionDurablyForGeneration"}:               1,
	{filename: "session_attention.go", function: "(*Session).finishRootDelegateAttentionTurn", kind: "session attention method", symbol: "resolveAttentionDurably"}:                    1,
	{filename: "session_events.go", function: "(*Session).SetDescendantEventFunc", kind: "lifecycle method", symbol: "Snapshot"}:                                                       1,
	{filename: "session_tools_jobs.go", function: "delegateRowsForSession", kind: "lifecycle method", symbol: "Snapshot"}:                                                              1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).capturedPlanLocked", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}:             1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).captureDelegateSnapshotsLocked", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}: 1,
	{filename: "delegate_tree_controller.go", function: "(*delegateTreeController).sessionSubtreeStatuses", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}:         1,
	{filename: "jobs.go", function: "(*Session).StopOwnedDelegateForManager", kind: "lifecycle method", symbol: "captureDelegateSnapshotLocked"}:                                       1,
	{filename: "delegate_tree_stop.go", function: "(*delegateTreeController).drainStopAbandonable", kind: "lifecycle method", symbol: "stopReconcileRequirements"}:                     1,
	{filename: "delegate_tree_stop.go", function: "(*delegateTreeController).drainStopAbandonable", kind: "lifecycle method", symbol: "Reconcile"}:                                     1,
}

type delegateControllerDormancyViolation struct {
	function string
	kind     string
	symbol   string
	position token.Position
}

type delegateControllerDormancyInventoryKey struct {
	filename string
	function string
	kind     string
	symbol   string
}

func delegateControllerOmittedProductionFiles(production, loaded []string) []string {
	loadedSet := make(map[string]bool, len(loaded))
	for _, filename := range loaded {
		loadedSet[filename] = true
	}
	omitted := make([]string, 0)
	for _, filename := range production {
		if !loadedSet[filename] {
			omitted = append(omitted, filename)
		}
	}
	slices.Sort(omitted)
	return omitted
}

func delegateControllerDormancyInventoryErrors(violations []delegateControllerDormancyViolation, expected map[delegateControllerDormancyInventoryKey]int) []string {
	actual := make(map[delegateControllerDormancyInventoryKey]int)
	positions := make(map[delegateControllerDormancyInventoryKey][]token.Position)
	for _, violation := range violations {
		key := delegateControllerDormancyInventoryKey{
			filename: filepath.Base(violation.position.Filename),
			function: violation.function,
			kind:     violation.kind,
			symbol:   violation.symbol,
		}
		actual[key]++
		positions[key] = append(positions[key], violation.position)
	}
	keys := make(map[delegateControllerDormancyInventoryKey]bool, len(actual)+len(expected))
	for key := range actual {
		keys[key] = true
	}
	for key := range expected {
		keys[key] = true
	}
	ordered := make([]delegateControllerDormancyInventoryKey, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	sort.Slice(ordered, func(i, j int) bool {
		left, right := ordered[i], ordered[j]
		return fmt.Sprintf("%s\x00%s\x00%s\x00%s", left.filename, left.function, left.kind, left.symbol) <
			fmt.Sprintf("%s\x00%s\x00%s\x00%s", right.filename, right.function, right.kind, right.symbol)
	})
	var inventoryErrors []string
	for _, key := range ordered {
		if actual[key] == expected[key] {
			continue
		}
		inventoryErrors = append(inventoryErrors, fmt.Sprintf(
			"dormant delegate reference inventory %s %s %s %s count=%d want=%d positions=%v",
			key.filename, key.function, key.kind, key.symbol, actual[key], expected[key], positions[key],
		))
	}
	return inventoryErrors
}

func delegateControllerProductionFiles(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	production := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		production = append(production, name)
	}
	slices.Sort(production)
	return production, nil
}

func delegateControllerDormancyViolations(files *token.FileSet, file *ast.File, info *types.Info, pkg *types.Package) []delegateControllerDormancyViolation {
	controller := types.Unalias(pkg.Scope().Lookup("delegateTreeController").Type())
	session := types.Unalias(pkg.Scope().Lookup("Session").Type())
	deliveryCommit := types.Unalias(pkg.Scope().Lookup("delegateToolResultCommit").Type())
	constructor := pkg.Scope().Lookup("openDelegateTreeController")
	delivery := pkg.Scope().Lookup("deliverDelegatePacket")
	var violations []delegateControllerDormancyViolation
	appendViolation := func(position token.Pos, kind, symbol string) {
		violations = append(violations, delegateControllerDormancyViolation{
			function: delegateControllerEnclosingFunction(file, position, info),
			kind:     kind,
			symbol:   symbol,
			position: files.Position(position),
		})
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.Ident:
			if object := info.Uses[typed]; object == constructor || object == delivery {
				appendViolation(typed.Pos(), "dormant function", typed.Name)
			}
		case *ast.SelectorExpr:
			selection := info.Selections[typed]
			switch {
			case selection != nil && delegateControllerLifecycleMethods[typed.Sel.Name] && delegateControllerMethodHasReceiver(selection.Obj(), controller):
				appendViolation(typed.Pos(), "lifecycle method", typed.Sel.Name)
			case selection != nil && typed.Sel.Name == "appendDelegateSteeringDurably" && delegateControllerMethodHasReceiver(selection.Obj(), session):
				appendViolation(typed.Pos(), "session steering method", typed.Sel.Name)
			case selection != nil && (typed.Sel.Name == "resolveAttentionDurably" || typed.Sel.Name == "resolveAttentionDurablyForGeneration") && delegateControllerMethodHasReceiver(selection.Obj(), session):
				appendViolation(typed.Pos(), "session attention method", typed.Sel.Name)
			case selection != nil && typed.Sel.Name == "Complete" && delegateControllerMethodHasReceiver(selection.Obj(), deliveryCommit):
				appendViolation(typed.Pos(), "delivery commit method", typed.Sel.Name)
			}
		case *ast.CompositeLit:
			if isDelegateControllerType(info.TypeOf(typed), controller) {
				appendViolation(typed.Pos(), "composite literal", "delegateTreeController")
			}
		case *ast.CallExpr:
			identifier, isIdentifier := typed.Fun.(*ast.Ident)
			builtin, isBuiltin := info.Uses[identifier].(*types.Builtin)
			if isIdentifier && isBuiltin && builtin.Name() == "new" && len(typed.Args) == 1 && isDelegateControllerType(info.TypeOf(typed.Args[0]), controller) {
				appendViolation(typed.Pos(), "new expression", "delegateTreeController")
			}
		}
		return true
	})
	return violations
}

func delegateControllerEnclosingFunction(file *ast.File, position token.Pos, info *types.Info) string {
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || position < function.Pos() || position > function.End() {
			continue
		}
		object, ok := info.Defs[function.Name].(*types.Func)
		if !ok {
			return function.Name.Name
		}
		signature, ok := object.Type().(*types.Signature)
		if !ok || signature.Recv() == nil {
			return object.Name()
		}
		receiver := types.Unalias(signature.Recv().Type())
		pointer := false
		if typed, ok := receiver.(*types.Pointer); ok {
			pointer = true
			receiver = types.Unalias(typed.Elem())
		}
		named, ok := receiver.(*types.Named)
		if !ok {
			return object.FullName()
		}
		if pointer {
			return "(*" + named.Obj().Name() + ")." + object.Name()
		}
		return "(" + named.Obj().Name() + ")." + object.Name()
	}
	return "<package>"
}

func delegateControllerMethodHasReceiver(object types.Object, controller types.Type) bool {
	method, ok := object.(*types.Func)
	if !ok {
		return false
	}
	signature, ok := method.Type().(*types.Signature)
	return ok && signature.Recv() != nil && isDelegateControllerType(signature.Recv().Type(), controller)
}

func isDelegateControllerType(candidate, controller types.Type) bool {
	if candidate == nil || controller == nil {
		return false
	}
	candidate = types.Unalias(candidate)
	if pointer, ok := candidate.(*types.Pointer); ok {
		candidate = types.Unalias(pointer.Elem())
	}
	return types.Identical(candidate, controller)
}

func typeCheckDelegateControllerDormancyFixture(t *testing.T, filename, source string) (*token.FileSet, *ast.File, *types.Info, *types.Package) {
	t.Helper()
	files := token.NewFileSet()
	prelude, err := parser.ParseFile(files, "delegate_controller_prelude.go", `package agent
type delegateTreeController struct{}
type delegateTreeControllerConfig struct{}
type delegateStartReservation struct{}
type delegateStartCommit struct{}
type delegateStopState struct{}
type delegateReconcileRequirements struct{}
type Session struct{}
type delegateToolResultCommit struct{}
func openDelegateTreeController(delegateTreeControllerConfig) (*delegateTreeController, error) { return nil, nil }
func deliverDelegatePacket() {}
func (*delegateTreeController) CommitStart(*delegateStartReservation) (delegateStartCommit, error) { return delegateStartCommit{}, nil }
func (*delegateTreeController) captureDelegateSnapshotLocked(string) {}
func (*delegateTreeController) ReconcileRequirements() delegateReconcileRequirements { return delegateReconcileRequirements{} }
func (*delegateTreeController) stopReconcileRequirements(*delegateStopState) (delegateReconcileRequirements, bool) { return delegateReconcileRequirements{}, true }
func (*Session) appendDelegateSteeringDurably(string, string) {}
func (*Session) resolveAttentionDurably([]string, string) {}
func (*delegateToolResultCommit) Complete(bool) {}
`, 0)
	if err != nil {
		t.Fatalf("parse fixture prelude: %v", err)
	}
	file, err := parser.ParseFile(files, filename, source, 0)
	if err != nil {
		t.Fatalf("parse source: %v", err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	pkg, err := (&types.Config{}).Check("primeradiant.com/evener/agent/dormancyfixture", files, []*ast.File{prelude, file}, info)
	if err != nil {
		t.Fatalf("type-check source: %v", err)
	}
	return files, file, info, pkg
}

// assertChildrenIndexMatchesDurable fails unless the controller's maintained
// children index equals a fresh derivation from its durable state: the index
// is a pure function of the journal, so any divergence is a maintenance gap.
func assertChildrenIndexMatchesDurable(t *testing.T, c *delegateTreeController) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	want := deriveDelegateChildrenIndex(c.durable)
	if !reflect.DeepEqual(c.delegateChildren, want) {
		t.Fatalf("children index diverged from the durable state:\n got %v\nwant %v", c.delegateChildren, want)
	}
}

// TestDelegateChildrenIndex_TracksDurableMutations drives the controller's
// real mutation paths and asserts the children index never diverges from the
// durable state: creation inserts edges, and no other event kind may
// disturb them.
func TestDelegateChildrenIndex_TracksDurableMutations(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	assertChildrenIndexMatchesDurable(t, c)

	seedDelegateControllerIdle(t, c, "dlg_root", "")
	assertChildrenIndexMatchesDurable(t, c)
	seedDelegateControllerRunning(t, c, "dlg_mid", "dlg_root")
	assertChildrenIndexMatchesDurable(t, c)
	seedDelegateReclaimRuntime(t, c, "dlg_leaf", "dlg_mid", time.Unix(10, 0).UTC(), true, true)
	assertChildrenIndexMatchesDurable(t, c)
	seedDelegateReclaimRuntime(t, c, "dlg_leaf2", "dlg_mid", time.Unix(20, 0).UTC(), false, false)
	assertChildrenIndexMatchesDurable(t, c)
	seedDelegateControllerRunning(t, c, "dlg_root2", "")
	assertChildrenIndexMatchesDurable(t, c)

	// A resumability close appends a different event kind; the index must be
	// untouched but still consistent.
	if _, err := c.CloseResumability(rootDelegateActor("root-session"), "dlg_root", "index-consistency"); err != nil {
		t.Fatalf("CloseResumability: %v", err)
	}
	assertChildrenIndexMatchesDurable(t, c)
}

// fixedPointSubtreeMembers is the pre-index membership algorithm, kept as the
// reference the children-index walk must agree with: one full durable scan
// per tree level until the member set stops growing.
func fixedPointSubtreeMembers(c *delegateTreeController, targetID string) map[string]struct{} {
	members := map[string]struct{}{targetID: {}}
	changed := true
	for changed {
		changed = false
		for id, aggregate := range c.durable {
			if aggregate == nil {
				continue
			}
			if _, included := members[id]; included {
				continue
			}
			if _, parentIncluded := members[aggregate.Descriptor.ParentDelegateID]; parentIncluded {
				members[id] = struct{}{}
				changed = true
			}
		}
	}
	return members
}

func assertSubtreeMembersMatchReference(t *testing.T, c *delegateTreeController, targetID string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	want := fixedPointSubtreeMembers(c, targetID)
	got := c.subtreeMembersLocked(targetID)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("subtreeMembers(%s) = %v, want the fixed-point closure %v", targetID, got, want)
	}
}

// TestDelegateChildrenIndex_SubtreeMembersAgreeWithFixedPoint pins the
// index-driven membership walk against the scan-based reference across the
// seeded tree shapes: fan-out, chains, and a running delegate mid-tree.
func TestDelegateChildrenIndex_SubtreeMembersAgreeWithFixedPoint(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	seedDelegateControllerRunning(t, c, "dlg_root", "")
	endedAt := time.Unix(10, 0).UTC()
	seedDelegateReclaimRuntime(t, c, "dlg_fan0", "dlg_root", endedAt, true, true)
	seedDelegateReclaimRuntime(t, c, "dlg_fan1", "dlg_root", endedAt, true, true)
	seedDelegateReclaimRuntime(t, c, "dlg_link0", "dlg_root", endedAt, true, true)
	seedDelegateReclaimRuntime(t, c, "dlg_link1", "dlg_link0", endedAt, true, true)
	seedDelegateReclaimRuntime(t, c, "dlg_link2", "dlg_link1", endedAt, true, true)
	seedDelegateControllerRunning(t, c, "dlg_mid", "dlg_root")
	seedDelegateReclaimRuntime(t, c, "dlg_leaf", "dlg_mid", endedAt, true, true)
	for _, target := range []string{"dlg_root", "dlg_fan0", "dlg_fan1", "dlg_link0", "dlg_link1", "dlg_link2", "dlg_mid", "dlg_leaf"} {
		assertSubtreeMembersMatchReference(t, c, target)
	}
}

// TestDelegateChildrenIndex_HandlesCorruptJournals covers the state only a
// cold restore of a corrupt journal can build: a parent loop and a nil
// record. The constructor's derive is the only production path that sees
// such a durable state, and membership must stay cycle-safe and agree with
// the reference on it.
func TestDelegateChildrenIndex_HandlesCorruptJournals(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.mu.Lock()
	c.durable = delegatestore.State{
		"dlg_a":    {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_b"}},
		"dlg_b":    {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_a"}},
		"dlg_c":    {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_a"}},
		"dlg_nil":  nil,
		"dlg_root": {Descriptor: delegatestore.Descriptor{}},
	}
	c.delegateChildren = deriveDelegateChildrenIndex(c.durable)
	c.mu.Unlock()
	for _, target := range []string{"dlg_a", "dlg_b", "dlg_c", "dlg_nil", "dlg_root"} {
		assertSubtreeMembersMatchReference(t, c, target)
	}
	// Root-level delegates contribute no edge even when their records exist.
	c.mu.Lock()
	if _, rooted := c.delegateChildren[""]; rooted {
		c.mu.Unlock()
		t.Fatalf("children index keyed a root edge: %v", c.delegateChildren[""])
	}
	c.mu.Unlock()
}

// ---------------------------------------------------------------------------
// delegateDepthLocked
// ---------------------------------------------------------------------------

func TestDelegateDepthLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{durable: map[string]*delegatestore.Aggregate{}}
	if c.delegateDepthLocked("dlg_missing") != 0 {
		t.Fatalf("expected 0 for missing delegate")
	}
}

func TestDelegateDepthLockedRoot(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
		},
	}
	if c.delegateDepthLocked("dlg_1") != 1 {
		t.Fatalf("expected 1 for root delegate")
	}
}

func TestDelegateDepthLockedNested(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
			"dlg_2": {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_1"}},
			"dlg_3": {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_2"}},
		},
	}
	if c.delegateDepthLocked("dlg_3") != 3 {
		t.Fatalf("expected 3 for depth-3 delegate")
	}
}

func TestDelegateDepthLockedNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": nil,
		},
	}
	if c.delegateDepthLocked("dlg_1") != 0 {
		t.Fatalf("expected 0 for nil aggregate")
	}
}

// TestDelegateDepthLocked covers delegateDepthLocked for nested and
// non-existent delegates.
func TestDelegateDepthLocked(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	// Root delegate has depth 1.
	if got := c.delegateDepthLocked("dlg_target"); got != 1 {
		t.Fatalf("delegateDepthLocked(root) = %d, want 1", got)
	}
	// Non-existent delegate has depth 0.
	if got := c.delegateDepthLocked("nonexistent"); got != 0 {
		t.Fatalf("delegateDepthLocked(nonexistent) = %d, want 0", got)
	}
}

// ---------------------------------------------------------------------------
// subtreeMembersLocked
// ---------------------------------------------------------------------------

func TestSubtreeMembersLockedSingle(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{},
	}
	members := c.subtreeMembersLocked("dlg_1")
	if len(members) != 1 || members["dlg_1"] != struct{}{} {
		t.Fatalf("expected just target, got %v", members)
	}
}

func TestSubtreeMembersLockedWithChildren(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
			"dlg_2": {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_1"}},
			"dlg_3": {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_1"}},
			"dlg_4": {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_2"}},
		},
	}
	// Hand-seeded durable state must derive its children index the way the
	// constructor does for a folded journal.
	c.delegateChildren = deriveDelegateChildrenIndex(c.durable)
	members := c.subtreeMembersLocked("dlg_1")
	if len(members) != 4 {
		t.Fatalf("expected 4 members, got %d: %v", len(members), members)
	}
}

func TestSubtreeMembersLockedNilAggregates(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1":   {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
			"dlg_nil": nil,
		},
	}
	// Hand-seeded durable state must derive its children index the way the
	// constructor does for a folded journal.
	c.delegateChildren = deriveDelegateChildrenIndex(c.durable)
	members := c.subtreeMembersLocked("dlg_1")
	if len(members) != 1 {
		t.Fatalf("expected 1 member, got %d", len(members))
	}
}

// ---------------------------------------------------------------------------
// memberIDsLeafFirstLocked
// ---------------------------------------------------------------------------

func TestMemberIDsLeafFirstLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{durable: map[string]*delegatestore.Aggregate{}}
	ids := c.memberIDsLeafFirstLocked(map[string]struct{}{})
	if len(ids) != 0 {
		t.Fatalf("expected 0 ids")
	}
}

func TestMemberIDsLeafFirstLockedSorted(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
			"dlg_2": {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_1"}},
		},
	}
	ids := c.memberIDsLeafFirstLocked(map[string]struct{}{"dlg_1": {}, "dlg_2": {}})
	if len(ids) != 2 {
		t.Fatalf("expected 2 ids, got %d", len(ids))
	}
	// dlg_2 (depth 2) should come before dlg_1 (depth 1)
	if ids[0] != "dlg_2" {
		t.Fatalf("expected dlg_2 first (deeper), got %q", ids[0])
	}
}

// TestBeginShellWork_Closing covers the closing=true path (lines 22-23).
func TestBeginShellWork_Closing(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	_, err := c.BeginShellWork(delegateLease{delegateID: "dlg_target", generation: 1})
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy, got %v", err)
	}
}

// TestBeginShellWork_StaleLease covers the admitLeaseLocked error path
// (lines 25-26) when the lease doesn't match a running delegate.
func TestBeginShellWork_StaleLease(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	// Use wrong generation.
	_, err := c.BeginShellWork(delegateLease{delegateID: "dlg_target", generation: 99})
	if err == nil {
		t.Fatal("expected error for stale lease")
	}
}

func newControllerWithShellWork(t *testing.T) (*delegateTreeController, delegateWorkToken) {
	t.Helper()
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	token, err := c.BeginShellWork(lease)
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	return c, token
}

func TestDelegateControllerShellReceiptHoldsStopOpen(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile with receipt: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed while a shell receipt was pending")
	default:
	}
	if err := c.AbortShellWork(token); err != nil {
		t.Fatalf("AbortShellWork: %v", err)
	}
}

// TestCommitShellWork_StaleLease_NilWork covers the stale-lease path when
// the work token doesn't exist (lines 38-40).
func TestCommitShellWork_StaleLease_NilWork(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	// Token doesn't exist.
	_, err := c.CommitShellWork(delegateWorkToken{processID: 999}, "job1", func() {})
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease, got %v", err)
	}
}

// TestCommitShellWork_StaleLease_EmptyJobID covers the stale-lease path when
// the shellJobID is empty (lines 38-40).
func TestCommitShellWork_StaleLease_EmptyJobID(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	_, err := c.CommitShellWork(token, "", func() {})
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for empty jobID, got %v", err)
	}
}

// TestCommitShellWork_StaleLease_NilCancel covers the stale-lease path when
// cancel is nil (lines 38-40).
func TestCommitShellWork_StaleLease_NilCancel(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	_, err := c.CommitShellWork(token, "job1", nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for nil cancel, got %v", err)
	}
}

// TestCommitShellWork_ClosingNotStopCovered covers the closing path where
// closing=true but the delegate is not covered by any stop (lines 42-49).
func TestCommitShellWork_ClosingNotStopCovered(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	cancelNow, err := c.CommitShellWork(token, "job1", func() {})
	if err != nil {
		t.Fatalf("CommitShellWork: %v", err)
	}
	if !cancelNow {
		t.Fatal("expected cancelNow=true when closing")
	}
}

// TestCommitShellWork_AlreadyCommitted covers the double-commit path
// (lines 38-40).
func TestCommitShellWork_AlreadyCommitted(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	cancel := context.CancelFunc(func() {})
	if _, err := c.CommitShellWork(token, "job1", cancel); err != nil {
		t.Fatalf("first CommitShellWork: %v", err)
	}
	_, err := c.CommitShellWork(token, "job1", cancel)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease for double commit, got %v", err)
	}
}

func TestDelegateControllerCommitShellWorkAfterStopCancelsImmediately(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	cancelled := false
	cancelNow, err := c.CommitShellWork(token, "job-shell", func() { cancelled = true })
	if err != nil {
		t.Fatalf("CommitShellWork: %v", err)
	}
	if !cancelNow {
		t.Fatal("CommitShellWork after stop did not request immediate cancellation")
	}
	if cancelled {
		t.Fatal("CommitShellWork invoked process cancellation while holding controller ownership")
	}
	if _, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if _, err := c.ReportShellFinished(token, "job-other"); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("wrong shell finish error = %v, want stale lease", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile before exact shell finish: %v", err)
	}
	select {
	case <-result.done:
		t.Fatal("stop completed before exact shell finish")
	default:
	}
	if _, err := c.ReportShellFinished(token, "job-shell"); err != nil {
		t.Fatalf("ReportShellFinished exact: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after exact shell finish: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after exact shell finish")
	}
}

func TestDelegateControllerShellFinishRequiresTokenAndJobID(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	if cancelNow, err := c.CommitShellWork(token, "job-shell", context.CancelFunc(func() {})); err != nil || cancelNow {
		t.Fatalf("CommitShellWork = cancel:%t err:%v", cancelNow, err)
	}
	for name, forged := range map[string]struct {
		token delegateWorkToken
		jobID string
	}{
		"token": {token: delegateWorkToken{processID: token.processID + 1}, jobID: "job-shell"},
		"job":   {token: token, jobID: "job-other"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := c.ReportShellFinished(forged.token, forged.jobID); !errors.Is(err, errDelegateStaleLease) {
				t.Fatalf("ReportShellFinished error = %v, want stale lease", err)
			}
		})
	}
	if _, err := c.ReportShellFinished(token, "job-shell"); err != nil {
		t.Fatalf("ReportShellFinished exact: %v", err)
	}
}

func TestDelegateControllerUnrelatedShellCommitDoesNotJoinStop(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_stopping", "")
	seedDelegateControllerRunning(t, c, "dlg_running", "")
	token, err := c.BeginShellWork(delegateLease{delegateID: "dlg_running", generation: 1})
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_stopping")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	if cancelNow, err := c.CommitShellWork(token, "job-unrelated", func() {}); err != nil || cancelNow {
		t.Fatalf("CommitShellWork outside stop = cancel:%t err:%v", cancelNow, err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("unrelated shell work blocked stop completion")
	}
}

func TestDelegateControllerClosingShellOutsideCurrentStopJoinsLaterRoot(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_stopping", "")
	seedDelegateControllerRunning(t, c, "dlg_running", "")
	token, err := c.BeginShellWork(delegateLease{delegateID: "dlg_running", generation: 1})
	if err != nil {
		t.Fatalf("BeginShellWork: %v", err)
	}
	seedDelegateControllerDelivery(t, c, "dlg_stopping")
	deliveryPlan := c.ReplayDeliveries()[0]
	deliveryToken, admitted, err := c.BeginDelivery(deliveryPlan)
	if err != nil || !admitted {
		t.Fatalf("BeginDelivery = admitted:%t err:%v", admitted, err)
	}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_stopping"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}

	cancelCount := 0
	var cancellationErr error
	lease := delegateLease{delegateID: "dlg_running", generation: 1}
	shellCancel := func() {
		cancelCount++
		if cancelCount != 2 {
			return
		}
		_, reportErr := c.ReportShellFinished(token, "job-later-root")
		cancellationErr = errors.Join(cancellationErr, reportErr)
	}
	finishRan := false
	c.live["dlg_running"].binding.cancel = func() {
		if finishRan {
			return
		}
		finishRan = true
		_, finishErr := c.FinishGeneration(lease, delegateFinish{})
		cancellationErr = errors.Join(cancellationErr, finishErr)
	}
	ctx := newDelegateStopWaitBarrierContext()
	closeResult := make(chan error, 1)
	go func() { closeResult <- c.Close(ctx) }()
	<-ctx.entered
	cancelNow, err := c.CommitShellWork(token, "job-later-root", shellCancel)
	if err != nil || !cancelNow {
		t.Fatalf("CommitShellWork while closing = cancel:%t err:%v", cancelNow, err)
	}
	shellCancel()
	if _, err := c.CompleteDelivery(deliveryToken, false); err != nil {
		t.Fatalf("CompleteDelivery current stop: %v", err)
	}
	ctx.cancel()
	if err := <-closeResult; err != nil {
		t.Fatalf("Close before later root cancellation = %v", err)
	}
	if cancellationErr != nil {
		t.Fatalf("later root cleanup: %v", cancellationErr)
	}
	if cancelCount != 2 || !finishRan || len(c.work) != 0 {
		t.Fatalf("later root drain cancelCount=%d finish=%t work=%#v", cancelCount, finishRan, c.work)
	}
}

// TestAbortShellWork_NotFound covers the stale-lease path in AbortShellWork
// (lines 65-67) when the work token doesn't exist.
func TestAbortShellWork_NotFound(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	err := c.AbortShellWork(delegateWorkToken{processID: 999})
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease, got %v", err)
	}
}

// TestAbortShellWork_AlreadyCommitted covers the committed path in
// AbortShellWork (lines 65-67).
func TestAbortShellWork_AlreadyCommitted(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	if _, err := c.CommitShellWork(token, "job1", func() {}); err != nil {
		t.Fatalf("CommitShellWork: %v", err)
	}
	err := c.AbortShellWork(token)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected errDelegateStaleLease, got %v", err)
	}
}

func TestDelegateControllerAbortShellReceiptReleasesOnce(t *testing.T) {
	c, token := newControllerWithShellWork(t)
	if err := c.AbortShellWork(token); err != nil {
		t.Fatalf("AbortShellWork: %v", err)
	}
	if err := c.AbortShellWork(token); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("second AbortShellWork error = %v, want stale lease", err)
	}
}

func TestDelegateWatch_RunFinishPreservesOrdinaryHead(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	onSessionEventKD(f.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "last"})
	head := f.requireOnePending(t).state
	lease := leaseForRun(head.SourceDelegateID, head.SourceDelegateGeneration)
	if _, err := f.controller.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatal(err)
	}
	for cfg := range f.sourceJM.watches.Values() {
		t.Fatalf("still matching %s", cfg.watchID)
	}
	if got := f.requireOnePending(t).state; got.DeliveryID != head.DeliveryID || got.UpdateSeq != head.UpdateSeq || got.EndNotice {
		t.Fatalf("changed head: %+v", got)
	}
	if err := f.sourceJM.closeRuntimeState(context.Background()); err != nil {
		t.Fatal(err)
	}
	journal, err := f.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if jobstore.FoldWatches(journal)[head.Key.WatchID].Active || len(jobstore.FoldWatchSends(journal).Pending) != 1 {
		t.Fatal("registration or delivery changed across durable handoff")
	}
}

func TestDelegateWatch_StopSilentSource(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"silent", "dropped"} {
		t.Run(name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			c, jm := f.controller, f.sourceJM
			cfg := f.onlyWatchConfig(t)
			var high uint64
			if name == "dropped" {
				onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "unavailable"})
				head := f.requireOnePending(t).state
				if err := jm.dropWatchSend(head, cfg, "receiver unavailable"); err != nil {
					t.Fatal(err)
				}
				if countExactWatchSendEvents(loadJobStoreEvents(t, jm), jobstore.EventWatchSendDropped, head) != 1 {
					t.Fatal("missing drop")
				}
				high = head.UpdateSeq
			}
			if _, _, _, err := c.StopSubtree(rootDelegateActor(f.root.ID()), cfg.sourceDelegateID); err != nil {
				t.Fatal(err)
			}
			plans, err := c.FinishGeneration(leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration), delegateFinish{})
			if err != nil {
				t.Fatal(err)
			}
			if len(jobstore.FoldWatchSends(loadJobStoreEvents(t, jm)).Pending) != 0 {
				t.Fatal("issued notice before stop completed")
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := c.drainStop(ctx, c.stop, f.root); err != nil {
				t.Fatal(err)
			}
			ids := drainWatchRunAttention(t, f, plans, 0)
			finish := latestDelegateControllerRunFinished(t, c, cfg.sourceDelegateID)
			sends := storedWatchSendEvents(t, jm, jobstore.EventWatchSendDelivered)
			if len(sends) != 1 || len(ids) != 2 || ids[0] != delegateAttentionID(finish.DeliveryID) {
				t.Fatalf("deliveries = %d, attention = %v, finish = %+v", len(sends), ids, finish)
			}
			notice := sends[0].WatchSend
			if !notice.EndNotice || notice.Key.WatchGeneration != cfg.generation || notice.UpdateSeq <= high || ids[1] != watch.StableAttentionID(*notice) {
				t.Fatalf("notice after cursor %d: %+v", high, notice)
			}
		})
	}
}

func TestDelegateWatch_FollowUpPreservesCoalescedHead(t *testing.T) {
	t.Parallel()
	fs := newAttentionSyncBarrierFS()
	f := newStableWatchRuntimeFixture(t, fs)
	old, head, _ := seedSupersededStableWatchAckFailure(t, f, fs)
	lease := leaseForRun(head.SourceDelegateID, head.SourceDelegateGeneration)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil {
		t.Fatal(err)
	}
	reportFinalizeTailDone(t, f.controller, lease, f.source)
	if _, _, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil {
		t.Fatal(err)
	}
	next := startHarnessDelegateGeneration(t, f.controller, rootDelegateActor(f.root.ID()), lease.delegateID, f.source)
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": lease.delegateID, "events": []any{"communicate"},
	}, 4096); err != nil {
		t.Fatal(err)
	}
	cfg := f.onlyWatchConfig(t)
	if cfg.sourceGeneration != next.generation || cfg.generation == old.Key.WatchGeneration || len(cfg.pending) != 0 {
		t.Fatalf("successor watch: %+v", cfg)
	}
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "clear", "watch_id": cfg.watchID,
	}, 4096); err != nil {
		t.Fatal(err)
	}
	if got := f.requireOnePending(t).state; got.Key != head.Key || got.UpdateSeq != head.UpdateSeq {
		t.Fatalf("successor clear changed the old head: %+v", got)
	}
	for range 2 {
		if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	log := loadJobStoreEvents(t, f.sourceJM)
	for _, frame := range []jobstore.WatchSendState{old, head} {
		if countExactWatchSendEvents(log, jobstore.EventWatchSendDelivered, frame) != 1 || countAttentionEntries(t, f.rootTranscriptPath, watch.StableAttentionID(frame)) != 1 {
			t.Fatalf("missing or repeated cursor %d: %+v", frame.UpdateSeq, log)
		}
	}
	if len(jobstore.FoldWatchSends(log).Pending) != 0 || len(f.controller.watchRunEnds) != 0 || len(stableWatchDeliveryReceiptIDs(f.controller)) != 0 {
		t.Fatal("old run still owns delivery after both acknowledgements")
	}
}

func TestDelegateWatch_RunFinishEndsSilentRegistration(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	lease := delegateLease{delegateID: cfg.sourceDelegateID, generation: cfg.sourceGeneration}
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plans.deliveries) != 1 {
		t.Fatalf("ordinary result plans = %d", len(plans.deliveries))
	}
	journal, err := f.sourceJM.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	w := jobstore.FoldWatches(journal)[cfg.watchID]
	if w == nil || w.Active || w.Generation != cfg.generation || w.EndReason != "auto_removed_terminal" {
		t.Fatalf("registration after finish = %+v", w)
	}
	sends := jobstore.FoldWatchSends(journal)
	if len(sends.Pending) != 1 {
		t.Fatalf("pending before ordinary result = %+v", sends.Pending)
	}
	for key, send := range sends.Pending {
		if !send.EndNotice || key.WatchID != w.WatchID || key.WatchGeneration != w.Generation ||
			send.SourceDelegateID != lease.delegateID || send.SourceDelegateGeneration != lease.generation ||
			send.ReceiverSessionID != f.root.ID() || send.ReceiverDelegateID != "" {
			t.Fatalf("end notice = %+v", send)
		}
	}
	notice := f.requireOnePending(t).state
	f.root.state = SessionProcessing
	if _, deferred, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil || !deferred {
		t.Fatalf("deferred = %t, err = %v", deferred, err)
	}
	if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := countAttentionEntries(t, f.rootTranscriptPath, watch.StableAttentionID(notice)); got != 0 {
		t.Fatalf("notice preceded result: %d entries", got)
	}
	if err := f.sourceJM.closeRuntimeState(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := f.sourceJM.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	f.root.state = SessionIdle
	if err := f.root.flushPendingDelegateDeliveries(); err != nil {
		t.Fatal(err)
	}
	retirement := retirementEvidenceController(t, f.root)
	assertRetirementEvidenceBlocked(t, retirement, "delegate")
	for range 2 {
		if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
	if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(notice) {
		t.Fatalf("receiver attention after source exit = %+v", entries)
	}
}

func (f *stableWatchRuntimeFixture) bootstrapTwice(t *testing.T) {
	t.Helper()
	seedBootstrapControllerJournal(t, f)
	if err := f.root.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	if f.source.State() != SessionClosed {
		if err := f.sourceJM.closeStoreOnly(); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		root := &Session{id: f.root.ID(), stateDir: f.controller.stateDir, state: SessionIdle}
		if err := root.bootstrapDelegateResources(); err != nil {
			t.Fatal(err)
		}
		if err := root.delegateController.store.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDelegateWatch_RunFinishRepairAfterRuntimeLoss(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeFixture(t, nil)
	cfg := f.onlyWatchConfig(t)
	f.bootstrapTwice(t)
	if err := f.controller.withDelegateWatchSource(cfg.sourceDelegateID, func(jm *jobManager) error {
		journal, err := jm.store.LoadEvents()
		if err != nil {
			return err
		}
		w := jobstore.FoldWatches(journal)[cfg.watchID]
		if w == nil || w.Active || w.EndReason != "auto_removed_terminal" {
			t.Fatalf("registration after restart = %+v", w)
		}
		var notices int
		for _, event := range journal {
			if event.Kind == jobstore.EventWatchSendPending && event.WatchSend.EndNotice && event.WatchSend.Key.WatchID == cfg.watchID {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("notices after repeated bootstrap = %d", notices)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestDelegateWatch_HistoricalRunsEndSilently(t *testing.T) {
	t.Parallel()
	f := newStableWatchRuntimeBase(t, nil)
	lease := leaseForRun("dlg_source", 1)
	plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil {
		t.Fatal(err)
	}
	jm := f.sourceJM
	args := requireDelegateWatchArgs(t)
	args.Target, args.SourceDelegateID, args.SourceGeneration = watch.Caller, lease.delegateID, lease.generation
	args.ReceiverSessionID, args.StableReceiver = f.root.ID(), true
	var rows []jobstore.Event
	for i := range 12 {
		cfg, err := newWatchConfig(args, jm.now(), "")
		if err != nil {
			t.Fatal(err)
		}
		reg := watchRegisteredEvent(jm, cfg)
		reg.Watch.NotifyOnRunEnd = false
		rows = append(rows, reg)
		if i < 7 {
			d := jm.watchSendSnapshot(cfg, watch.Caller, "match", events.SessionEvent{SessionID: jm.sessionID})
			state := jm.snapshotWatchSendFrame(d).pendingState(reg.Watch.SendTo)
			rows = append(rows, jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: jm.now(), WatchSend: &state},
				jobstore.Event{Kind: jobstore.EventWatchSendDelivered, TS: jm.now(), WatchSend: &state})
		}
	}
	if err := jm.store.AppendBatch(rows); err != nil {
		t.Fatal(err)
	}
	f.bootstrapTwice(t)
	log := loadJobStoreEvents(t, jm)
	registrations, sends := jobstore.FoldWatches(log), jobstore.FoldWatchSends(log)
	var silent int
	for _, w := range registrations {
		unmatched, issued, _ := sends.RunEnd(w)
		if w.Active || w.EndReason != "auto_removed_terminal" || issued {
			t.Fatalf("historical registration = %+v, issued = %v", w, issued)
		}
		if unmatched {
			silent++
		}
	}
	if len(registrations) != 12 || silent != 5 || len(sends.Pending) != 0 || len(log) != len(rows)+12 {
		t.Fatalf("watches=%d silent=%d pending=%d added=%d", len(registrations), silent, len(sends.Pending), len(log)-len(rows))
	}
	if entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath); len(entries) != 1 || entries[0].Turn.AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) {
		t.Fatalf("unexpected historical wake: %+v", entries)
	}
}

func TestDelegateWatch_RetryHandoffAfterResult(t *testing.T) {
	t.Parallel()
	for _, cut := range []struct {
		name      string
		kind      jobstore.EventKind
		committed bool
		shutdown  bool
	}{
		{name: "pending refused", kind: jobstore.EventWatchSendPending},
		{name: "shutdown before retry", kind: jobstore.EventWatchSendPending, shutdown: true},
		{name: "pending uncertain", kind: jobstore.EventWatchSendPending, committed: true},
		{name: "clear refused", kind: jobstore.EventWatchCleared},
		{name: "clear uncertain", kind: jobstore.EventWatchCleared, committed: true},
	} {
		t.Run(cut.name, func(t *testing.T) {
			f := newStableWatchRuntimeFixture(t, nil)
			clk := agenttest.NewFakeClock()
			f.root.clock = clk
			jm, cfg := f.sourceJM, f.onlyWatchConfig(t)
			appendOne, appendMany := jm.appendEvent, jm.appendEvents
			jm.appendEvents = func(batch []jobstore.Event) error {
				if batch[0].Kind != cut.kind {
					return appendMany(batch)
				}
				if !cut.committed {
					return syscall.ENOSPC
				}
				if err := appendMany(batch); err != nil {
					return err
				}
				return syscall.EIO
			}
			jm.appendEvent = func(e jobstore.Event) error {
				return jm.appendEvents([]jobstore.Event{e})
			}
			lease := leaseForRun(cfg.sourceDelegateID, cfg.sourceGeneration)
			plans, err := f.controller.FinishGeneration(lease, delegateFinish{})
			if err != nil {
				t.Fatal(err)
			}
			jm.appendEvent, jm.appendEvents = appendOne, appendMany
			f.controller.mu.Lock()
			handingOff := f.controller.handingOffWatchesLocked(cfg.sourceDelegateID)
			f.controller.mu.Unlock()
			if !handingOff || f.controller.watchRunWakeOwed(f.root) {
				t.Fatal("handoff was lost or retried before backoff")
			}
			if _, _, err := f.root.acceptDelegateDeliveryPlan(plans.deliveries[0]); err != nil {
				t.Fatal(err)
			}
			if cut.shutdown {
				f.source.cfg.ToolsOnly = true
				f.source.subagents = newSubagentManager(nil)
				f.source.stream = newEventStream(1)
				reportFinalizeTailDone(t, f.controller, lease, f.source)
				if err := f.controller.Close(t.Context()); err != nil {
					t.Fatal(err)
				}
				f.bootstrapTwice(t)
			} else {
				clk.Advance(backoff.InitialDelay)
				clk.Drain()
				for range 3 {
					if err := f.root.drainPendingWatchSends(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if receipts := stableWatchDeliveryReceiptIDs(f.controller); len(f.controller.watchRunEnds) != 0 || len(receipts) != 0 {
					t.Fatalf("handoffs=%d receipts=%v", len(f.controller.watchRunEnds), receipts)
				}
			}
			log := loadJobStoreEvents(t, jm)
			entries := readAttentionTranscriptEntries(t, f.rootTranscriptPath)
			if len(log) != 4 || log[1].Kind != jobstore.EventWatchSendPending || !log[1].WatchSend.EndNotice || log[2].Kind != jobstore.EventWatchCleared || !exactWatchSendEvent(log[3], jobstore.EventWatchSendDelivered, *log[1].WatchSend) {
				t.Fatalf("handoff after %s: events=%d attention=%d watch=%+v", cut.name, len(log), len(entries), jobstore.FoldWatches(log)[cfg.watchID])
			}
			if len(entries) != 2 || entries[0].Turn.AttentionID != delegateAttentionID(plans.deliveries[0].deliveryID) || entries[1].Turn.AttentionID != watch.StableAttentionID(*log[1].WatchSend) {
				t.Fatalf("receiver attention after %s = %+v", cut.name, entries)
			}
		})
	}
}

func TestDelegateControllerFinishGenerationUsesCanonicalAtomicTerminalBatch(t *testing.T) {
	c, path := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitDelegateControllerStart(t, c, "dlg_target")
	if _, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "construction_failed"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	raw := readDelegateControllerFile(t, path)
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'})
	if len(lines) != 4 || !bytes.Contains(lines[3], []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(lines[3], []byte(`"delegate_run_finished"`)) {
		t.Fatalf("finish batch is not canonical terminal+finish:\n%s", raw)
	}
}

func TestDelegateControllerFinishGenerationEscapesArbitraryReasonAsJSON(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	started := commitDelegateControllerStart(t, c, "dlg_target")
	reason := "construction failed: \x01"
	plan, err := c.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: reason})
	if err != nil {
		t.Fatalf("FinishGeneration arbitrary reason: %v", err)
	}
	if got := plan.updates[0].rows[0].lastOutcome; got == nil || got.Reason != reason {
		t.Fatalf("last outcome = %#v, want exact reason %q", got, reason)
	}
}

func TestDelegateControllerNormalSettlementDefersEarlierSteer(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "earlier"); err != nil {
		t.Fatalf("Steer: %v", err)
	}

	continueRun, plans, err := c.prepareSettlementForTest(lease, nil)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if !continueRun || len(plans.updates) != 0 || c.durable["dlg_target"].Phase != delegatestore.PhaseRunning || c.durable["dlg_target"].PreparedTerminal != nil {
		t.Fatalf("settlement with earlier steer = continue:%t plans:%#v aggregate:%#v", continueRun, plans, c.durable["dlg_target"])
	}
}

func TestDelegateControllerCommunicateSettlementDefersEarlierSteer(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "earlier"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	packet := delegateControllerReportedPacket("must defer")

	continueRun, plans, err := c.prepareSettlementForTest(lease, &packet)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if !continueRun || len(plans.updates) != 0 || c.durable["dlg_target"].PreparedTerminal != nil {
		t.Fatalf("communicate settlement with earlier steer = continue:%t plans:%#v aggregate:%#v", continueRun, plans, c.durable["dlg_target"])
	}
}

func TestDelegateControllerSettlementClaimFencesNewWorkUntilPreparation(t *testing.T) {
	c, _ := newControllerWithSteerRuntime(t)
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	claim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	if claim == nil || continueRun {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t, want claim", claim, continueRun)
	}
	aggregate := c.durable[lease.delegateID]
	if aggregate.Phase != delegatestore.PhaseRunning || aggregate.PreparedTerminal != nil {
		t.Fatalf("claimed settlement changed durable state: %#v", aggregate)
	}
	if _, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginSteerPersistence after settlement claim error = %v, want target busy", err)
	}
	if _, err := c.BeginModelRequest(lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest after settlement claim error = %v, want target busy", err)
	}
	packet := delegateControllerReportedPacket("sampled after cleanup")
	plans, err := c.CompleteSettlement(claim, &packet)
	if err != nil {
		t.Fatalf("CompleteSettlement: %v", err)
	}
	aggregate = c.durable[lease.delegateID]
	if len(plans.updates) != 1 || aggregate.Phase != delegatestore.PhaseSettling || !reflect.DeepEqual(aggregate.PreparedTerminal, &packet) {
		t.Fatalf("completed settlement = plans:%#v aggregate:%#v", plans, aggregate)
	}
}

func TestDelegateControllerNormalSettlementPreparesMissingTerminal(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}

	continueRun, plans, err := c.prepareSettlementForTest(lease, nil)
	if err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if continueRun || len(plans.updates) != 1 || aggregate.Phase != delegatestore.PhaseSettling || aggregate.PreparedTerminal == nil || aggregate.PreparedTerminal.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("missing-terminal settlement = continue:%t plans:%#v aggregate:%#v", continueRun, plans, aggregate)
	}
	if got := string(aggregate.PreparedTerminal.Message); got != `"delegate completed without an accepted communicate result"` {
		t.Fatalf("missing-terminal message = %s", got)
	}
}

func TestDelegateControllerSettlingReportedPacketOverridesLaterRuntimeError(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	wantPacket := delegateControllerReportedPacket("accepted before runtime error")
	if _, _, err := c.prepareSettlementForTest(lease, &wantPacket); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	endedAt := time.Unix(250, 0).UTC()
	misleadingPacket := delegatetree.TerminalErrorPacket("late runtime error")
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome:     delegatestore.OutcomeFailed,
		disposition: delegatestore.DispositionTerminalError,
		reason:      "late_runtime_error",
		packet:      &misleadingPacket,
		endedAt:     endedAt,
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted || aggregate.LatestOutcome.Reason != "" || !aggregate.LatestOutcome.EndedAt.Equal(endedAt) {
		t.Fatalf("reported prepared outcome = %#v, want completed at supplied end time", aggregate.LatestOutcome)
	}
	if len(plans.deliveries) != 1 || len(aggregate.PendingDeliveries) != 1 || !reflect.DeepEqual(aggregate.PendingDeliveries[0].Packet, wantPacket) {
		t.Fatalf("reported prepared delivery plans=%#v pending=%#v", plans, aggregate.PendingDeliveries)
	}
	if finish := latestDelegateControllerRunFinished(t, c, "dlg_target"); finish.Disposition != delegatestore.DispositionReported {
		t.Fatalf("reported prepared disposition = %q", finish.Disposition)
	}
}

func TestDelegateControllerSettlingMissingPacketOverridesMisleadingFinish(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	endedAt := time.Unix(251, 0).UTC()
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionReported,
		reason:      "misleading_success",
		packet:      &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"ignore me"`)},
		endedAt:     endedAt,
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "missing_terminal" || !aggregate.LatestOutcome.EndedAt.Equal(endedAt) {
		t.Fatalf("missing prepared outcome = %#v", aggregate.LatestOutcome)
	}
	if len(plans.deliveries) != 1 || len(aggregate.PendingDeliveries) != 1 || !delegatetree.IsMissingTerminalPacket(aggregate.PendingDeliveries[0].Packet) {
		t.Fatalf("missing prepared delivery plans=%#v pending=%#v", plans, aggregate.PendingDeliveries)
	}
	if finish := latestDelegateControllerRunFinished(t, c, "dlg_target"); finish.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("missing prepared disposition = %q", finish.Disposition)
	}
}

func TestDelegateControllerFatalFinishPreparesAndFinishesAtomically(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	before := bytes.Count(readDelegateControllerFile(t, path), []byte{'\n'})

	plans, err := c.FinishGeneration(delegateLease{delegateID: "dlg_target", generation: 1}, delegateFinish{
		outcome: delegatestore.OutcomeFailed,
		reason:  "provider_failed",
	})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	raw := readDelegateControllerFile(t, path)
	after := bytes.Count(raw, []byte{'\n'})
	if after != before+1 || !bytes.Contains(raw, []byte(`"delegate_terminal_prepared"`)) || !bytes.Contains(raw, []byte(`"delegate_run_finished"`)) {
		t.Fatalf("fatal finish was not one prepare+finish batch:\n%s", raw)
	}
	if len(plans.updates) != 1 || len(plans.deliveries) != 1 {
		t.Fatalf("fatal finish plans = %#v", plans)
	}
}

func TestDelegateControllerTerminalPreparedAppendFailureKeepsRunning(t *testing.T) {
	c, path := newControllerWithRunningDelegate(t, "dlg_target")
	attachDelegateSteerRuntime(t, c, "dlg_target", afero.NewMemMapFs())
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	claim, continueRun, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, nil)
	if err != nil || continueRun || claim == nil {
		t.Fatalf("BeginRunFinalization = claim:%#v continue:%t err:%v", claim, continueRun, err)
	}
	before := readDelegateControllerFile(t, path)
	if err := c.store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	plans, err := c.CompleteSettlement(claim, nil)
	if err == nil {
		t.Fatal("CompleteSettlement succeeded after store close")
	}
	aggregate := c.durable["dlg_target"]
	if len(plans.updates) != 0 || aggregate.Phase != delegatestore.PhaseRunning || aggregate.PreparedTerminal != nil {
		t.Fatalf("failed settlement mutated state = plans:%#v aggregate:%#v", plans, aggregate)
	}
	if got := readDelegateControllerFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("failed settlement changed bytes:\n got %q\nwant %q", got, before)
	}
	c.mu.Lock()
	claimRetained := c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if !claimRetained {
		t.Fatal("failed settlement released its admission fence")
	}
	if _, err := c.BeginSteerPersistence(rootDelegateActor("root-session"), lease.delegateID); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginSteerPersistence after failed settlement error = %v, want target busy", err)
	}
	if _, err := c.BeginModelRequest(lease); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("BeginModelRequest after failed settlement error = %v, want target busy", err)
	}

	reopened, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	c.mu.Lock()
	c.store = reopened
	c.mu.Unlock()
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree after failed settlement: %v", err)
	}
	c.mu.Lock()
	runtime := c.live[lease.delegateID].binding.Runtime()
	c.mu.Unlock()
	reportFinalizeTailDone(t, c, lease, runtime)
	c.mu.Lock()
	claimRetained = c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if !claimRetained {
		t.Fatal("durable stop released failed settlement claim before recovery fsync")
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile failed settlement: %v", err)
	}
	c.mu.Lock()
	claimRetained = c.hasSettlementClaimLocked(lease)
	c.mu.Unlock()
	if claimRetained {
		t.Fatal("successful stopped finish retained failed settlement claim")
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile stop completion: %v", err)
	}
	select {
	case <-result.done:
	default:
		t.Fatal("stop remained pending after failed settlement recovery")
	}
}

func TestDelegateControllerStopOverridesPreparedNormalPacket(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("normal")
	if _, _, err := c.prepareSettlementForTest(lease, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")

	plans, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseStopping || aggregate.PendingStopSeq != requestSeq || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeStopped || !reflect.DeepEqual(aggregate.PreparedTerminal, &packet) {
		t.Fatalf("stop-selected finish aggregate = %#v", aggregate)
	}
	if len(plans.deliveries) != 0 || len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("stop-selected delivery state plans=%#v aggregate=%#v", plans, aggregate)
	}
}

func TestDelegateControllerStoppedFinishRemainsStoppingWithDiagnostic(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("diagnostic")
	if _, _, err := c.prepareSettlementForTest(lease, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	appendDelegateControllerStopRequest(t, c, "dlg_target")
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseStopping || aggregate.CurrentRunOpen || !reflect.DeepEqual(aggregate.PreparedTerminal, &packet) {
		t.Fatalf("stopped finish discarded diagnostic or left stopping: %#v", aggregate)
	}
}

func TestDelegateControllerStopCompletedClearsPreparedDiagnostic(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	packet := delegateControllerReportedPacket("diagnostic")
	if _, _, err := c.prepareSettlementForTest(lease, &packet); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	requestSeq := appendDelegateControllerStopRequest(t, c, "dlg_target")
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCancelled, reason: "cancelled"}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID: "dlg_target",
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{
			RequestSeq: requestSeq,
		},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append stop completion: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.Phase != delegatestore.PhaseIdle || aggregate.PreparedTerminal != nil || aggregate.PendingStopSeq != 0 {
		t.Fatalf("stop-completed aggregate = %#v", aggregate)
	}
}

func TestDelegateControllerFinishNoActionRequiresExactEligibleClaim(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
	fallback := delegateFinishFromRun(delegateTerminalRunInputs{result: "bare attention response"})
	prepared, err := c.prepareNoAction(claim, fallback)
	if err != nil {
		t.Fatalf("prepareNoAction: %v", err)
	}
	if !prepared {
		t.Fatal("prepareNoAction rejected exact eligible claim")
	}
	plans, err := c.FinishNoAction(claim, "")
	if err != nil {
		t.Fatalf("FinishNoAction: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	finished := latestDelegateControllerRunFinished(t, c, "dlg_target")
	if len(plans.deliveries) != 0 || len(aggregate.PendingDeliveries) != 0 || aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted ||
		finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" || finished.Packet != nil {
		t.Fatalf("completed-no-action leaked publicly: plans=%#v aggregate=%#v", plans, aggregate)
	}
	c.mu.Lock()
	_, claimLive := c.settlementClaims[claim.token]
	live := c.live["dlg_target"]
	drives := c.drivesInUse
	c.mu.Unlock()
	if claimLive || (live != nil && live.binding != nil) || drives != 0 {
		t.Fatalf("no-action finish retained authority/capacity: claim=%t live=%#v drives=%d", claimLive, live, drives)
	}
}

func TestDelegateControllerFinishNoActionRejectsMissingStaleMismatchedAndUnreadyClaims(t *testing.T) {
	t.Run("missing preparation", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction without preparation error = %v, want busy", err)
		}
	})

	t.Run("stale and mismatched", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || !prepared {
			t.Fatalf("prepareNoAction = %t, %v", prepared, err)
		}
		if _, err := c.FinishNoAction(nil, ""); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("FinishNoAction(nil) error = %v, want stale lease", err)
		}
		forged := *claim
		forged.lease.generation++
		if _, err := c.FinishNoAction(&forged, ""); !errors.Is(err, errDelegateStaleLease) {
			t.Fatalf("FinishNoAction(mismatched) error = %v, want stale lease", err)
		}
	})

	t.Run("unready", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || !prepared {
			t.Fatalf("prepareNoAction = %t, %v", prepared, err)
		}
		claim.ready = make(chan struct{})
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(unready) error = %v, want busy", err)
		}
	})
}

func TestDelegateControllerFinishNoActionRejectsReportRequiredTerminalAndPreparedState(t *testing.T) {
	t.Run("non-nil run error", func(t *testing.T) {
		for name, runErr := range map[string]error{
			"cancellation": context.Canceled,
			"failure":      errors.New("run failed"),
		} {
			t.Run(name, func(t *testing.T) {
				c, _ := newDelegateControllerTestHarness(t, 1, 1)
				claim := eligibleDelegateNoActionClaimForRun(t, c, "dlg_target", runErr)
				fallback := delegateFinishFromRun(delegateTerminalRunInputs{result: "error fallback", runErr: runErr})
				if prepared, err := c.prepareNoAction(claim, fallback); err != nil || prepared {
					t.Fatalf("prepareNoAction(non-nil run error) = %t, %v, want false/nil", prepared, err)
				}
			})
		}
	})

	t.Run("report required", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		claim, continued, err := c.BeginRunFinalization(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary, nil)
		if err != nil || continued {
			t.Fatalf("BeginRunFinalization = claim:%#v continued:%t err:%v", claim, continued, err)
		}
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || prepared {
			t.Fatalf("prepareNoAction(report required) = %t, %v, want false/nil", prepared, err)
		}
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(report required) error = %v, want busy", err)
		}
	})

	t.Run("terminal claim", func(t *testing.T) {
		c, _ := newControllerWithRunningDelegate(t, "dlg_target")
		lease := delegateLease{delegateID: "dlg_target", generation: 1}
		claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementTerminal, nil)
		if err != nil || continued {
			t.Fatalf("BeginRunFinalization(terminal) = claim:%#v continued:%t err:%v", claim, continued, err)
		}
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || prepared {
			t.Fatalf("prepareNoAction(terminal) = %t, %v, want false/nil", prepared, err)
		}
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(terminal) error = %v, want busy", err)
		}
	})

	t.Run("prepared terminal", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
		c.mu.Lock()
		_, appendErr := c.appendLocked(delegatestore.Event{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: "dlg_target",
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     delegatetree.MissingTerminalPacket(),
			},
		})
		c.mu.Unlock()
		if appendErr != nil {
			t.Fatalf("append prepared terminal: %v", appendErr)
		}
		if prepared, err := c.prepareNoAction(claim, delegateFinish{}); err != nil || prepared {
			t.Fatalf("prepareNoAction(prepared terminal) = %t, %v, want false/nil", prepared, err)
		}
		if _, err := c.FinishNoAction(claim, ""); !errors.Is(err, errDelegateTargetBusy) {
			t.Fatalf("FinishNoAction(prepared terminal) error = %v, want busy", err)
		}
	})
}

func TestDelegateControllerFinishNoActionStopUsesRetainedFallback(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
	startedAt := time.Date(2026, 8, 29, 1, 2, 3, 0, time.UTC)
	endedAt := startedAt.Add(4 * time.Minute)
	activityAt := startedAt.Add(3 * time.Minute)
	fallback := delegateFinishFromRun(delegateTerminalRunInputs{
		result:           "retained fallback",
		descriptor:       delegatestore.Descriptor{Task: "inspect task", Description: "inspect description"},
		startedAt:        startedAt,
		endedAt:          endedAt,
		latestActivityAt: activityAt,
		usage:            schema.CumulativeUsage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 3, TotalTokens: 21},
		worktree:         &delegateWorktreeReport{Path: "/tmp/worktree", Branch: "task-3", HeadSHA: "deadbeef", Ahead: 2, Dirty: true},
		scratchPath:      "/tmp/scratch",
	})
	fallback.packet.Warnings = []string{"retained warning"}
	if prepared, err := c.prepareNoAction(claim, fallback); err != nil || !prepared {
		t.Fatalf("prepareNoAction = %t, %v", prepared, err)
	}
	// The stopping finish must use the controller-retained clone, not this caller value.
	fallback.packet.Warnings[0] = "mutated warning"
	fallback.packet.Metadata[0] = 'X'
	appendDelegateControllerStopRequest(t, c, "dlg_target")

	plans, err := c.FinishNoAction(claim, "")
	if err != nil {
		t.Fatalf("FinishNoAction under stop: %v", err)
	}
	finished := latestDelegateControllerRunFinished(t, c, "dlg_target")
	if finished.Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("stopped outcome = %q, want %q", finished.Outcome.Status, delegatestore.OutcomeStopped)
	}
	if finished.Outcome.Reason != "stopped_by_parent" {
		t.Fatalf("stopped reason = %q, want stopped_by_parent", finished.Outcome.Reason)
	}
	if finished.Disposition != delegatestore.DispositionTerminalError {
		t.Fatalf("stopped disposition = %q, want %q", finished.Disposition, delegatestore.DispositionTerminalError)
	}
	if finished.DeliveryID == "" {
		t.Fatal("stopped delivery ID is empty")
	}
	if len(plans.deliveries) != 0 {
		t.Fatalf("stopped delivery plans = %#v, want none for covered owner", plans.deliveries)
	}
	if finished.Packet == nil {
		t.Fatal("stopped packet is nil")
	}
	if finished.Packet.Kind != delegatestore.PacketTerminalError {
		t.Fatalf("stopped packet kind = %q, want %q", finished.Packet.Kind, delegatestore.PacketTerminalError)
	}
	var metadata delegateTerminalPacketMetadata
	if err := json.Unmarshal(finished.Packet.Metadata, &metadata); err != nil {
		t.Fatalf("decode retained fallback metadata: %v", err)
	}
	if metadata.Task != "inspect task" {
		t.Fatalf("retained task = %q, want inspect task", metadata.Task)
	}
	if metadata.Worktree == nil {
		t.Fatal("retained worktree is nil")
	}
	if metadata.Worktree.Path != "/tmp/worktree" {
		t.Fatalf("retained worktree path = %q, want /tmp/worktree", metadata.Worktree.Path)
	}
	if metadata.Worktree.Branch != "task-3" {
		t.Fatalf("retained worktree branch = %q, want task-3", metadata.Worktree.Branch)
	}
	if metadata.Worktree.HeadSHA != "deadbeef" {
		t.Fatalf("retained worktree head = %q, want deadbeef", metadata.Worktree.HeadSHA)
	}
	if metadata.Worktree.Ahead != 2 {
		t.Fatalf("retained worktree ahead = %d, want 2", metadata.Worktree.Ahead)
	}
	if !metadata.Worktree.Dirty {
		t.Fatal("retained worktree dirty = false, want true")
	}
	if metadata.ScratchPath != "/tmp/scratch" {
		t.Fatalf("retained scratch path = %q, want /tmp/scratch", metadata.ScratchPath)
	}
	if metadata.CumulativeUsage == nil {
		t.Fatal("retained cumulative usage is nil")
	}
	if metadata.CumulativeUsage.InputTokens != 11 {
		t.Fatalf("retained input tokens = %d, want 11", metadata.CumulativeUsage.InputTokens)
	}
	if metadata.CumulativeUsage.OutputTokens != 7 {
		t.Fatalf("retained output tokens = %d, want 7", metadata.CumulativeUsage.OutputTokens)
	}
	if metadata.CumulativeUsage.CacheReadTokens != 3 {
		t.Fatalf("retained cache-read tokens = %d, want 3", metadata.CumulativeUsage.CacheReadTokens)
	}
	if metadata.CumulativeUsage.TotalTokens != 21 {
		t.Fatalf("retained total tokens = %d, want 21", metadata.CumulativeUsage.TotalTokens)
	}
	if metadata.RunStartedAt != startedAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained start time = %q, want %q", metadata.RunStartedAt, startedAt.Format(time.RFC3339Nano))
	}
	if metadata.RunEndedAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained end time = %q, want %q", metadata.RunEndedAt, endedAt.Format(time.RFC3339Nano))
	}
	if metadata.LatestActivityAt != activityAt.Format(time.RFC3339Nano) {
		t.Fatalf("retained latest activity = %q, want %q", metadata.LatestActivityAt, activityAt.Format(time.RFC3339Nano))
	}
	if !reflect.DeepEqual(finished.Packet.Warnings, []string{"retained warning"}) {
		t.Fatalf("retained warnings = %#v, want retained warning", finished.Packet.Warnings)
	}
}

func TestDelegateControllerFinishNoActionAppendFailureRetainsRecoveryState(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim := eligibleDelegateNoActionClaim(t, c, "dlg_target")
	if prepared, err := c.prepareNoAction(claim, delegateFinishFromRun(delegateTerminalRunInputs{result: "fallback"})); err != nil || !prepared {
		t.Fatalf("prepareNoAction = %t, %v", prepared, err)
	}
	if err := c.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if _, err := c.FinishNoAction(claim, ""); err == nil {
		t.Fatal("FinishNoAction succeeded after store close")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live["dlg_target"]
	if c.settlementClaims[claim.token] != claim || live == nil || live.binding == nil || live.binding.evidence == nil || live.binding.evidence.Fallback() == nil ||
		!live.recoveryRequired || !live.finalizationRecoveryRequired || !live.recoveryRunnerPending || c.drivesInUse != 1 || !c.durable["dlg_target"].CurrentRunOpen {
		t.Fatalf("append failure recovery state = claim:%#v live:%#v drives:%d aggregate:%#v", c.settlementClaims[claim.token], live, c.drivesInUse, c.durable["dlg_target"])
	}
}

func TestDelegateControllerFinishGenerationCannotForgeNoAction(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	plans, err := c.FinishGeneration(lease, delegateFinish{
		outcome:     delegatestore.OutcomeCompleted,
		disposition: delegatestore.DispositionCompletedNoAction,
	})
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("FinishGeneration forged no-action error = %v, want busy", err)
	}
	if len(plans.deliveries) != 0 || !c.durable["dlg_target"].CurrentRunOpen || c.live["dlg_target"].binding == nil {
		t.Fatalf("forged no-action mutated controller: plans=%#v aggregate=%#v live=%#v", plans, c.durable["dlg_target"], c.live["dlg_target"])
	}
}

func commitDelegateControllerStart(t *testing.T, c *delegateTreeController, delegateID string) delegateStartCommit {
	t.Helper()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	return started
}

func eligibleDelegateNoActionClaim(t *testing.T, c *delegateTreeController, delegateID string) *delegateSettlementClaim {
	return eligibleDelegateNoActionClaimForRun(t, c, delegateID, nil)
}

func eligibleDelegateNoActionClaimForRun(t *testing.T, c *delegateTreeController, delegateID string, runErr error) *delegateSettlementClaim {
	t.Helper()
	seedDelegateControllerIdle(t, c, delegateID, "")
	lease := startDelegateAttentionEvidenceGeneration(t, c, delegateID)
	if recorded, err := c.recordAttentionNoAction(lease); err != nil || !recorded {
		t.Fatalf("recordAttentionNoAction = %t, %v", recorded, err)
	}
	claim, continued, err := c.BeginRunFinalization(lease, delegateSettlementOrdinary, runErr)
	if err != nil || continued {
		t.Fatalf("BeginRunFinalization = claim:%#v continued:%t err:%v", claim, continued, err)
	}
	<-claim.ready
	c.mu.Lock()
	c.live[delegateID].attentionIDs = nil
	c.mu.Unlock()
	return claim
}

func TestDelegateControllerOwnerInputWithoutCommunicateFailsMissingTerminal(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("BeginRunFinalization: %v", err)
	}
	plans, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	aggregate := c.durable["dlg_target"]
	if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeFailed || aggregate.LatestOutcome.Reason != "missing_terminal" || len(aggregate.PendingDeliveries) != 1 || aggregate.PendingDeliveries[0].Packet.Kind != delegatestore.PacketTerminalError || len(plans.deliveries) != 1 {
		t.Fatalf("missing-terminal finish = plans:%#v aggregate:%#v", plans, aggregate)
	}
}

func TestDelegateGenerationEvidenceInitialRequirement(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_attention", "")
	attentionLease := startDelegateAttentionEvidenceGeneration(t, c, "dlg_attention")
	attention, err := c.completionSnapshot(attentionLease)
	if err != nil {
		t.Fatalf("attention completionSnapshot: %v", err)
	}
	if attention.requirement != children.AttentionOnly || attention.outcome != children.NoOutcome || attention.terminalSeen {
		t.Fatalf("attention evidence = %#v, want attention-only, empty, terminal-unseen", attention)
	}

	seedDelegateControllerIdle(t, c, "dlg_owner", "")
	ownerLease, _ := startDelegateDeliveryGeneration(t, c, "dlg_owner", false)
	owner, err := c.completionSnapshot(ownerLease)
	if err != nil {
		t.Fatalf("owner completionSnapshot: %v", err)
	}
	if owner.requirement != children.ReportRequired || owner.outcome != children.NoOutcome || owner.terminalSeen {
		t.Fatalf("owner evidence = %#v, want report-required, empty, terminal-unseen", owner)
	}

	c.mu.Lock()
	before := c.evidenceVersion
	c.mu.Unlock()
	for range 2 {
		if err := c.escalateCompletionRequirement(attentionLease); err != nil {
			t.Fatal(err)
		}
	}
	if recorded, err := c.recordAttentionNoAction(attentionLease); err != nil || recorded {
		t.Fatalf("no-action after escalation: recorded=%t err=%v", recorded, err)
	}
	escalated, err := c.completionSnapshot(attentionLease)
	if err != nil || escalated != owner {
		t.Fatalf("escalated evidence = %#v, err=%v, want %#v", escalated, err, owner)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.evidenceVersion != before+1 {
		t.Fatalf("repeated escalation moved evidence version from %d to %d", before, c.evidenceVersion)
	}
}

func TestDelegateEntryRequiresReport(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		kind EntryKind
		want bool
	}{
		{name: "user input", kind: EntryUserInput, want: true},
		{name: "continuation", kind: EntryContinuation, want: true},
		{name: "notification", kind: EntryNotification, want: false},
		{name: "delegate attention", kind: EntryDelegateAttention, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := delegateEntryRequiresReport(tt.kind); got != tt.want {
				t.Fatalf("delegateEntryRequiresReport(%v) = %t, want %t", tt.kind, got, tt.want)
			}
		})
	}
}

func TestDelegateGenerationEvidenceRejectsStaleLease(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	first, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	finishDelegateDeliveryGeneration(t, c, first, "first")
	second, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	before, err := c.completionSnapshot(second)
	if err != nil {
		t.Fatalf("generation 2 completionSnapshot: %v", err)
	}

	if err := c.escalateCompletionRequirement(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale escalation error = %v, want stale lease", err)
	}
	if _, err := c.recordAttentionNoAction(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale no-action error = %v, want stale lease", err)
	}
	if err := c.recordTerminalSeen(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale terminal error = %v, want stale lease", err)
	}
	if _, err := c.completionSnapshot(first); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("stale snapshot error = %v, want stale lease", err)
	}

	after, err := c.completionSnapshot(second)
	if err != nil {
		t.Fatalf("generation 2 completionSnapshot after stale mutations: %v", err)
	}
	if after != before {
		t.Fatalf("generation 2 evidence changed after stale mutations: before=%#v after=%#v", before, after)
	}
}

func TestDelegateGenerationEvidenceClearsOnRelease(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	if err := c.recordTerminalSeen(lease); err != nil {
		t.Fatalf("record terminal: %v", err)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeCompleted}); err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	if _, err := c.completionSnapshot(lease); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("released snapshot error = %v, want stale lease", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if live := c.live[lease.delegateID]; live != nil && live.binding != nil {
		t.Fatalf("released generation retained binding: %#v", live.binding)
	}
}

func TestDelegateGenerationEvidenceSnapshotDeepClonesFallback(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	lease, _ := startDelegateDeliveryGeneration(t, c, "dlg_target", false)
	resumable := true
	valid := true
	c.mu.Lock()
	c.live[lease.delegateID].binding.evidence.RetainFallback(delegateFinish{
		outcome:             delegatestore.OutcomeExhausted,
		disposition:         delegatestore.DispositionReported,
		reason:              "original reason",
		packet:              &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"original message"`), StructuredResult: json.RawMessage(`{"original":true}`), StructuredResultValid: &valid, Warnings: []string{"original warning"}, Metadata: json.RawMessage(`{"original":true}`)},
		exhaustionBudget:    delegatestore.ExhaustionBudgetTurns,
		exhaustionLimit:     3,
		exhaustionResumable: &resumable,
	})
	c.mu.Unlock()

	snapshot, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("first completionSnapshot: %v", err)
	}
	snapshot.fallback.reason = "mutated reason"
	*snapshot.fallback.exhaustionResumable = false
	*snapshot.fallback.packet.StructuredResultValid = false
	snapshot.fallback.packet.Message[0] = 'X'
	snapshot.fallback.packet.StructuredResult[0] = 'X'
	snapshot.fallback.packet.Warnings[0] = "mutated warning"
	snapshot.fallback.packet.Metadata[0] = 'X'

	second, err := c.completionSnapshot(lease)
	if err != nil {
		t.Fatalf("second completionSnapshot: %v", err)
	}
	if second.fallback == nil || second.fallback.reason != "original reason" || second.fallback.exhaustionResumable == nil || !*second.fallback.exhaustionResumable {
		t.Fatalf("controller fallback changed through snapshot: %#v", second.fallback)
	}
	if second.fallback.packet == nil || string(second.fallback.packet.Message) != `"original message"` || string(second.fallback.packet.StructuredResult) != `{"original":true}` || second.fallback.packet.StructuredResultValid == nil || !*second.fallback.packet.StructuredResultValid || second.fallback.packet.Warnings[0] != "original warning" || string(second.fallback.packet.Metadata) != `{"original":true}` {
		t.Fatalf("controller fallback packet changed through snapshot: %#v", second.fallback.packet)
	}
}

func setDelegatePhase(c *delegateTreeController, id string, phase delegatestore.Phase) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.durable[id].Phase = phase
}

// TestSupervisionBoundary_StaleLease covers the exactLease error path
// (lines 44-46).
func TestSupervisionBoundary_StaleLease(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	lease := delegateLease{delegateID: "nonexistent", generation: 1}
	_, err := c.SupervisionBoundary(lease, delegateSettlementOrdinary)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestSupervisionBoundary_Closing covers the closing/stopping path
// (lines 48-50).
func TestSupervisionBoundary_Closing(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	boundary, err := c.SupervisionBoundary(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if boundary != delegateSupervisionSuppress {
		t.Fatalf("expected suppress for closing, got %v", boundary)
	}
}

// A run that is already settling holds a current lease but takes no supervision.
func TestSupervisionBoundary_NotRunning(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	setDelegatePhase(c, "dlg_target", delegatestore.PhaseSettling)
	_, err := c.SupervisionBoundary(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("err = %v, want errDelegateTargetBusy", err)
	}
}

// TestSubagentSupervisionBoundaryAppliesControllerPrecedence pins the run's
// boundary transition: pending steering continues an ordinary run but not a
// terminal settlement, suppression cancels, and every failure except the busy
// latch joins the run error.
func TestSubagentSupervisionBoundaryAppliesControllerPrecedence(t *testing.T) {
	t.Parallel()
	runErr := errors.New("run failure")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	sub := &subagent{sess: &Session{delegateController: c}}

	boundary, joinedErr := sub.supervisionBoundary(lease, delegateSettlementOrdinary, nil)
	if boundary != delegateSupervisionProceed || joinedErr != nil {
		t.Fatalf("running boundary = %v, %v, want proceed", boundary, joinedErr)
	}
	c.mu.Lock()
	c.live["dlg_target"].pendingSteers = []delegateSteeringAdmission{{entryID: "steer"}}
	c.mu.Unlock()
	boundary, joinedErr = sub.supervisionBoundary(lease, delegateSettlementOrdinary, nil)
	if boundary != delegateSupervisionContinue || joinedErr != nil {
		t.Fatalf("ordinary pending steer = %v, %v, want continue", boundary, joinedErr)
	}
	boundary, joinedErr = sub.supervisionBoundary(lease, delegateSettlementTerminal, nil)
	if boundary != delegateSupervisionProceed || joinedErr != nil {
		t.Fatalf("terminal pending steer = %v, %v, want proceed", boundary, joinedErr)
	}

	closingLease := delegateLease{delegateID: "dlg_closing", generation: 1}
	closing, _ := newControllerWithRunningDelegate(t, "dlg_closing")
	closing.mu.Lock()
	closing.closing = true
	closing.mu.Unlock()
	boundary, joinedErr = (&subagent{sess: &Session{delegateController: closing}}).supervisionBoundary(closingLease, delegateSettlementOrdinary, nil)
	if boundary != delegateSupervisionSuppress || joinedErr != nil {
		t.Fatalf("closing boundary = %v, %v, want suppress", boundary, joinedErr)
	}

	busyLease := delegateLease{delegateID: "dlg_busy", generation: 1}
	busy, _ := newControllerWithRunningDelegate(t, "dlg_busy")
	setDelegatePhase(busy, "dlg_busy", delegatestore.PhaseSettling)
	boundary, joinedErr = (&subagent{sess: &Session{delegateController: busy}}).supervisionBoundary(busyLease, delegateSettlementOrdinary, runErr)
	if boundary != delegateSupervisionSuppress || !reflect.ValueOf(joinedErr).Equal(reflect.ValueOf(runErr)) {
		t.Fatalf("busy boundary = %v, %v, want original run error with suppression", boundary, joinedErr)
	}

	boundary, joinedErr = sub.supervisionBoundary(delegateLease{delegateID: "dlg_missing", generation: 1}, delegateSettlementOrdinary, runErr)
	if boundary != delegateSupervisionSuppress || !errors.Is(joinedErr, errDelegateStaleLease) || !errors.Is(joinedErr, runErr) {
		t.Fatalf("stale boundary = %v, %v, want suppression and joined stale failure", boundary, joinedErr)
	}
}

// TestBeginFinalization_InvalidMode covers the default switch case
// (lines 109-110).
func TestBeginFinalization_InvalidMode(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementMode(99), nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected errDelegateTargetBusy, got %v", err)
	}
}

// TestBeginFinalization_StaleLease_Terminal covers the exactLease error path
// for terminal mode (lines 98-100).
func TestBeginFinalization_StaleLease_Terminal(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "nonexistent", generation: 1}, delegateSettlementTerminal, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestBeginFinalization_StaleLease_Ordinary covers the admitLease error path
// for ordinary mode with no stop (lines 75-82).
func TestBeginFinalization_StaleLease_Ordinary(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "nonexistent", generation: 1}, delegateSettlementOrdinary, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// A terminal finish needs a running or stopping run, and a settling one is
// neither.
func TestBeginFinalization_TerminalNotRunningOrStopping(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	setDelegatePhase(c, "dlg_target", delegatestore.PhaseSettling)
	_, _, err := c.BeginRunFinalization(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementTerminal, nil)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("err = %v, want errDelegateTargetBusy", err)
	}
}

// TestCompleteSettlement_NilClaim covers the nil-claim path.
func TestCompleteSettlement_NilClaim(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	_, err := c.CompleteSettlement(nil, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestCompleteSettlement_StaleClaim covers the stale-claim path.
func TestCompleteSettlement_StaleClaim(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	claim := &delegateSettlementClaim{token: 99999, lease: delegateLease{delegateID: "dlg_target", generation: 1}}
	_, err := c.CompleteSettlement(claim, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// ---------------------------------------------------------------------------
// attentionResolutionPlansLocked
// ---------------------------------------------------------------------------

func TestAttentionResolutionPlansLocked_NilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	plans := c.attentionResolutionPlansLocked(delegateLease{delegateID: "dlg_1"}, nil, nil)
	if plans != nil {
		t.Fatalf("expected nil for nil aggregate, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_PhaseStopping(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{Phase: delegatestore.PhaseStopping}
	lease := delegateLease{delegateID: "dlg_1"}
	plans := c.attentionResolutionPlansLocked(lease, agg, &delegateLiveState{})
	if plans != nil {
		t.Fatalf("expected nil for stopping phase, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_NotAttentionTrigger(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{Phase: delegatestore.PhaseRunning, Trigger: delegatestore.TriggerInitial}
	lease := delegateLease{delegateID: "dlg_1"}
	plans := c.attentionResolutionPlansLocked(lease, agg, &delegateLiveState{attentionIDs: []string{"att-1"}})
	if plans != nil {
		t.Fatalf("expected nil for non-attention trigger, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_NoAttentionIDs(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{Phase: delegatestore.PhaseRunning, Trigger: delegatestore.TriggerAttention}
	lease := delegateLease{delegateID: "dlg_1"}
	live := &delegateLiveState{}
	plans := c.attentionResolutionPlansLocked(lease, agg, live)
	if plans != nil {
		t.Fatalf("expected nil for no attention IDs, got %#v", plans)
	}
}

func TestAttentionResolutionPlansLocked_WithIDs(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{
		Phase:   delegatestore.PhaseRunning,
		Trigger: delegatestore.TriggerAttention,
		Descriptor: delegatestore.Descriptor{
			TranscriptRef: "local:child-sess",
		},
	}
	lease := delegateLease{delegateID: "dlg_1"}
	live := &delegateLiveState{attentionIDs: []string{"att-1", "att-2"}}
	plans := c.attentionResolutionPlansLocked(lease, agg, live)
	if len(plans) != 2 {
		t.Fatalf("expected 2 plans, got %d", len(plans))
	}
	if plans[0].attentionID != "att-1" || plans[1].attentionID != "att-2" {
		t.Fatalf("unexpected plan order: %#v", plans)
	}
	if plans[0].transcriptRef != "local:child-sess" {
		t.Fatalf("unexpected transcript ref: %q", plans[0].transcriptRef)
	}
	if plans[0].disposition != attentionfold.Consumed {
		t.Fatalf("expected consumed disposition, got %v", plans[0].disposition)
	}
}

// ---------------------------------------------------------------------------
// finalizationReadyLocked
// ---------------------------------------------------------------------------

func TestFinalizationReadyLocked_NilClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if err := c.finalizationReadyLocked(nil); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease for nil claim, got %v", err)
	}
}

func TestFinalizationReadyLocked_ClaimNotInMap(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{},
	}
	claim := &delegateSettlementClaim{token: 1}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease, got %v", err)
	}
}

func TestFinalizationReadyLocked_NotReady(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	claim := &delegateSettlementClaim{token: 1, lease: delegateLease{delegateID: "dlg_1"}, ready: ready}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: claim},
	}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected target busy, got %v", err)
	}
}

func TestFinalizationReadyLocked_NoLiveBinding(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	close(ready)
	claim := &delegateSettlementClaim{token: 1, lease: delegateLease{delegateID: "dlg_1"}, ready: ready}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: claim},
	}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease for no live binding, got %v", err)
	}
}

func readySettlementFixture() (*delegateTreeController, *delegateSettlementClaim) {
	ready := make(chan struct{})
	close(ready)
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	claim := &delegateSettlementClaim{token: 1, lease: lease, ready: ready}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: claim},
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: &delegateRuntimeBinding{Generation: children.Bind(lease, (*Session)(nil), false)}},
		},
	}
	return c, claim
}

func TestFinalizationReadyLocked_LeaseMismatch(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	c.live["dlg_1"].binding.Generation = children.Bind(delegateLease{delegateID: "dlg_1", generation: 2}, (*Session)(nil), false)
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("expected stale lease for lease mismatch, got %v", err)
	}
}

func TestFinalizationReadyLocked_QuietClaimActive(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	c.live["dlg_1"].quietClaim = &delegateQuietAttentionClaim{}
	if err := c.finalizationReadyLocked(claim); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected target busy for quiet claim, got %v", err)
	}
}

func TestFinalizationReadyLocked_Ready(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	if err := c.finalizationReadyLocked(claim); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}
