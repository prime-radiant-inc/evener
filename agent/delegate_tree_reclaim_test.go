package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/llm"
)

// ---------------------------------------------------------------------------
// ClaimRuntimeReclamation: guards, selection, and fencing
// ---------------------------------------------------------------------------

// TestClaimRuntimeReclamation_NilController covers the nil-controller guard
// (lines 38-39).
func TestClaimRuntimeReclamation_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	_, err := c.ClaimRuntimeReclamation(1)
	if err == nil {
		t.Fatal("expected error for nil controller")
	}
}

// TestClaimRuntimeReclamation_ZeroRequired covers the required<=0 path
// (lines 41-42).
func TestClaimRuntimeReclamation_ZeroRequired(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	claim, err := c.ClaimRuntimeReclamation(0)
	if err != nil || claim != nil {
		t.Fatalf("expected nil claim, nil error for required=0, got claim=%v err=%v", claim, err)
	}
	claim, err = c.ClaimRuntimeReclamation(-1)
	if err != nil || claim != nil {
		t.Fatalf("expected nil claim, nil error for required<0, got claim=%v err=%v", claim, err)
	}
}

// TestClaimRuntimeReclamation_Closing covers the closing path (lines 46-47).
func TestClaimRuntimeReclamation_Closing(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	c.closing = true
	c.mu.Unlock()
	_, err := c.ClaimRuntimeReclamation(1)
	if err == nil {
		t.Fatal("expected error for closing controller")
	}
}

// TestClaimRuntimeReclamation_NoResident covers the needed<=0 path
// (lines 56-58) where there are no resident terminal runtimes to reclaim.
func TestClaimRuntimeReclamation_NoResident(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if claim != nil {
		t.Fatal("expected nil claim when no resident terminal runtimes")
	}
}

func TestDelegateRuntimeReclaim_UsesPublicMaxRetainedTerminalDefault2048(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	if got := c.maxRetainedTerminal; got != defaultMaxRetainedTerminal {
		t.Fatalf("controller max_retained_terminal = %d, want public default %d", got, defaultMaxRetainedTerminal)
	}
}

func TestDelegateRuntimeReclaim_ClaimsOnlyQuiescentTerminalSubtrees(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	eligible := seedDelegateReclaimRuntime(t, c, "dlg_eligible", "", time.Unix(10, 0).UTC(), false, false)
	blocked := seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerRunning(t, c, "dlg_running_child", "dlg_blocked")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_eligible"}) {
		t.Fatalf("claimed runtimes = %#v, want only quiescent dlg_eligible", claim)
	}
	if got := claim.entries[0].runtime; got != eligible {
		t.Fatalf("claimed runtime = %p, want exact eligible runtime %p", got, eligible)
	}
	if got := c.live["dlg_blocked"].runtime; got != blocked {
		t.Fatalf("blocked subtree runtime changed during claim: got %p want %p", got, blocked)
	}
}

func TestDelegateRuntimeReclaim_RefusesSubtreeUnderLaneHandoff(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	seedDelegateReclaimRuntime(t, c, "dlg_fenced", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", time.Unix(9, 0).UTC(), false, false)
	if admission := c.beginSubtreeLaneHandoff("dlg_fenced"); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired", admission)
	}
	defer c.endSubtreeLaneHandoff("dlg_fenced")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil {
		t.Fatal("capacity reclamation claimed nothing with one free candidate")
	}
	defer func() { _ = c.AbortRuntimeReclamation(claim) }()
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, []string{"dlg_free"}) {
		t.Fatalf("claimed runtimes = %v, want only the unfenced dlg_free", got)
	}
}

// TestSubtreeLaneHandoffAllowsReclaimingClose covers the other side: while a
// reclamation claim is held, a session close racing it must still acquire the
// handoff for its own child lanes. Independent handoffs are refused later by
// the quiescence snapshot, which still sees the claim as active.
func TestSubtreeLaneHandoffAllowsReclaimingClose(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	seedDelegateReclaimRuntime(t, c, "dlg_coordinator", "", time.Unix(10, 0).UTC(), false, false)
	c.mu.Lock()
	c.reclaiming["dlg_coordinator"] = 1
	active := c.runtimeReclamationIntersectsProcessWorkLocked(c.subtreeMembersLocked("dlg_coordinator"))
	c.mu.Unlock()
	if !active {
		t.Fatal("reclaiming subtree does not read as active")
	}
	if admission := c.beginSubtreeLaneHandoff("dlg_coordinator"); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired for the reclaiming close", admission)
	}
	c.endSubtreeLaneHandoff("dlg_coordinator")
	c.mu.Lock()
	delete(c.reclaiming, "dlg_coordinator")
	c.mu.Unlock()
}

// TestDelegateRuntimeReclaim_SubtreeWithANeverRunMemberIsRefused pins the
// other half of claimableRuntimeSubtreeLocked's terminal check. A member that
// was created but has never run sits in PhaseIdle, so the phase clause alone
// would accept it; only the "no outcome yet" half of the check refuses it,
// and that refusal must still bail the whole subtree, the same as a running
// child does above.
func TestDelegateRuntimeReclaim_SubtreeWithANeverRunMemberIsRefused(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	eligible := seedDelegateReclaimRuntime(t, c, "dlg_eligible", "", time.Unix(10, 0).UTC(), false, false)
	blocked := seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerIdle(t, c, "dlg_never_run", "dlg_blocked")

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_eligible"}) {
		t.Fatalf("claimed runtimes = %#v, want only quiescent dlg_eligible", claim)
	}
	if got := claim.entries[0].runtime; got != eligible {
		t.Fatalf("claimed runtime = %p, want exact eligible runtime %p", got, eligible)
	}
	if got := c.live["dlg_blocked"].runtime; got != blocked {
		t.Fatalf("blocked subtree runtime changed during claim: got %p want %p", got, blocked)
	}
}

func TestDelegateRuntimeReclaim_PrefersClosedThenAcknowledgedThenOldestThenID(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 16, 4)
	c.maxRetainedTerminal = 5
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_c", "", time.Unix(30, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_acknowledged", "", time.Unix(40, 0).UTC(), true, false)
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_b", "", time.Unix(20, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_closed", "", time.Unix(50, 0).UTC(), false, true)
	seedDelegateReclaimRuntime(t, c, "dlg_unacked_a", "", time.Unix(20, 0).UTC(), false, false)

	claim, err := c.ClaimRuntimeReclamation(5)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	want := []string{"dlg_closed", "dlg_acknowledged", "dlg_unacked_a", "dlg_unacked_b", "dlg_unacked_c"}
	if got := reclamationRootIDs(claim); !reflect.DeepEqual(got, want) {
		t.Fatalf("reclamation preference = %v, want %v", got, want)
	}
}

// TestDelegateRuntimeReclaim_CarriedSteerDoesNotPinASettledSubtree pins the
// difference between the two kinds of pending steering admission.
//
// An ordinary admission means a live generation still owes work, and a subtree
// holding one is not quiescent. An admission carried across a covering stop
// means something quite different: its generation is over, and it is a parcel
// held for a successor that in the normal case never runs -- stopping a delegate
// is usually terminal, and once resumability is closed a successor is
// impossible. Treating that parcel as pending work pins the runtime, and
// because claimableRuntimeSubtreeLocked bails for the whole subtree on one
// member, it pins every sibling too. Each stopped-and-forgotten delegate would
// then burn a maxRetainedTerminal slot for the life of the process.
func TestDelegateRuntimeReclaim_CarriedSteerDoesNotPinASettledSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	settled := seedDelegateReclaimRuntime(t, c, "dlg_settled", "", time.Unix(10, 0).UTC(), false, false)

	// Exactly what CompleteSteerPersistence records on the stop-fenced path.
	c.mu.Lock()
	c.live["dlg_settled"].pendingSteers = []delegateSteeringAdmission{{
		entryID:                 "ent_carried",
		carriesAcrossGeneration: true,
	}}
	c.mu.Unlock()

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation with a carried steer held: %v", err)
	}
	if claim == nil || !reflect.DeepEqual(reclamationDelegateIDs(claim), []string{"dlg_settled"}) {
		t.Fatalf("claimed runtimes = %#v, want dlg_settled reclaimable despite the carried admission", claim)
	}
	if got := claim.entries[0].runtime; got != settled {
		t.Fatalf("claimed runtime = %p, want the settled runtime %p", got, settled)
	}
}

// An ORDINARY pending admission still pins its subtree: that one is a live
// generation's unfinished work, and reclaiming its runtime would drop it.
func TestDelegateRuntimeReclaim_OrdinaryPendingSteerStillPinsTheSubtree(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_busy", "", time.Unix(10, 0).UTC(), false, false)

	c.mu.Lock()
	c.live["dlg_busy"].pendingSteers = []delegateSteeringAdmission{{entryID: "ent_live"}}
	c.mu.Unlock()

	if _, err := c.ClaimRuntimeReclamation(1); err == nil {
		t.Fatal("a subtree owing live steering work was reclaimed")
	}
}

// ---------------------------------------------------------------------------
// Claim eligibility predicates
// ---------------------------------------------------------------------------

func TestDelegateIDInSetEmptyID(t *testing.T) {
	t.Parallel()
	if delegateIDInSet("", map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected false for empty ID")
	}
}

func TestDelegateIDInSetFound(t *testing.T) {
	t.Parallel()
	if !delegateIDInSet("dlg_1", map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected true for found ID")
	}
}

func TestDelegateIDInSetNotFound(t *testing.T) {
	t.Parallel()
	if delegateIDInSet("dlg_2", map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected false for not found")
	}
}

func TestDelegateIDInSetEmptyMap(t *testing.T) {
	t.Parallel()
	if delegateIDInSet("dlg_1", map[string]struct{}{}) {
		t.Fatalf("expected false for empty map")
	}
}

func TestReclamationCoversLockedEmptyID(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{reclaiming: map[string]uint64{}}
	if c.reclamationCoversLocked("") {
		t.Fatalf("expected false for empty ID")
	}
}

func TestReclamationCoversLockedDirect(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclaiming: map[string]uint64{"dlg_1": 1},
	}
	if !c.reclamationCoversLocked("dlg_1") {
		t.Fatalf("expected true for directly reclaimed")
	}
}

func TestReclamationCoversLockedAncestor(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclaiming: map[string]uint64{"dlg_parent": 1},
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1":      {Descriptor: delegatestore.Descriptor{ParentDelegateID: "dlg_parent"}},
			"dlg_parent": {},
		},
	}
	if !c.reclamationCoversLocked("dlg_1") {
		t.Fatalf("expected true for ancestor reclaimed")
	}
}

func TestReclamationCoversLockedNotCovered(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclaiming: map[string]uint64{"dlg_other": 1},
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Descriptor: delegatestore.Descriptor{ParentDelegateID: ""}},
		},
	}
	if c.reclamationCoversLocked("dlg_1") {
		t.Fatalf("expected false for not covered")
	}
}

func TestReclamationCoversLockedNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclaiming: map[string]uint64{},
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": nil,
		},
	}
	if c.reclamationCoversLocked("dlg_1") {
		t.Fatalf("expected false for nil aggregate")
	}
}

// terminalIdleAggregate returns the baseline durable aggregate the
// resident-terminal eligibility cases share; each case mutates the one clause
// it pins.
func terminalIdleAggregate() *delegatestore.Aggregate {
	return &delegatestore.Aggregate{
		CurrentRunOpen: false,
		LatestOutcome:  &delegatestore.Outcome{},
		Phase:          delegatestore.PhaseIdle,
	}
}

func TestIsResidentTerminalRuntimeLockedNilAggregate(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	if c.isResidentTerminalRuntimeLocked("dlg_1", nil) {
		t.Fatalf("expected false for nil aggregate")
	}
}

func TestIsResidentTerminalRuntimeLockedCurrentRunOpen(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := terminalIdleAggregate()
	agg.CurrentRunOpen = true
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for CurrentRunOpen")
	}
}

func TestIsResidentTerminalRuntimeLockedNoOutcome(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := terminalIdleAggregate()
	agg.LatestOutcome = nil
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for nil LatestOutcome")
	}
}

func TestIsResidentTerminalRuntimeLockedWrongPhase(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := terminalIdleAggregate()
	agg.Phase = delegatestore.PhaseRunning
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for running phase")
	}
}

func TestIsResidentTerminalRuntimeLockedNoLive(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{live: map[string]*delegateLiveState{}}
	agg := terminalIdleAggregate()
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for no live state")
	}
}

func TestIsResidentTerminalRuntimeLockedWithBinding(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: &delegateRuntimeBinding{}, runtime: &Session{}},
		},
	}
	agg := terminalIdleAggregate()
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for live with binding")
	}
}

func TestIsResidentTerminalRuntimeLockedNoRuntime(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: nil, runtime: nil},
		},
	}
	agg := terminalIdleAggregate()
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for no runtime")
	}
}

func TestIsResidentTerminalRuntimeLockedEligible(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: nil, runtime: &Session{}},
		},
	}
	agg := terminalIdleAggregate()
	if !c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected true for eligible terminal runtime")
	}
}

func TestIsResidentTerminalRuntimeLockedClosedPhase(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: nil, runtime: &Session{}},
		},
	}
	agg := terminalIdleAggregate()
	agg.Phase = delegatestore.PhaseClosed
	if !c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected true for closed phase")
	}
}

// TestIsResidentTerminalRuntimeLocked covers the helper function.
func TestIsResidentTerminalRuntimeLocked(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	// Running delegate with no live runtime: not resident terminal.
	agg := c.durable["dlg_target"]
	if c.isResidentTerminalRuntimeLocked("dlg_target", agg) {
		t.Fatal("expected false for running delegate without terminal state")
	}
	// Nonexistent delegate: not resident terminal.
	if c.isResidentTerminalRuntimeLocked("nonexistent", nil) {
		t.Fatal("expected false for nonexistent delegate")
	}
}

// TestResidentDelegateRuntime covers the residentDelegateRuntime method.
func TestResidentDelegateRuntime(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	// No live runtime attached: returns nil.
	if got := c.residentDelegateRuntime("dlg_target"); got != nil {
		t.Fatalf("expected nil for delegate without runtime, got %v", got)
	}
	// Nonexistent: returns nil.
	if got := c.residentDelegateRuntime("nonexistent"); got != nil {
		t.Fatalf("expected nil for nonexistent delegate, got %v", got)
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLockedNoStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclaiming:   map[string]uint64{},
		reservations: map[uint64]*delegateStartRecord{},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected false with no process work")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLockedWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop:       &delegateStopState{members: map[string]struct{}{"dlg_1": {}}},
		reclaiming: map[string]uint64{},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected true with stop covering member")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLockedWithReclaiming(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclaiming: map[string]uint64{"dlg_1": 1},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatalf("expected true with reclaiming member")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_SteeringClaims covers the
// steeringClaims branch (lines 274-278).
func TestRuntimeReclamationIntersectsProcessWorkLocked_SteeringClaims(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		steeringClaims: map[uint64]*delegateSteeringClaim{
			1: {delegateID: "dlg_1"},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for steeringClaims match")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_SteeringClaimsNil covers the
// nil-claim skip within the steeringClaims loop.
func TestRuntimeReclamationIntersectsProcessWorkLocked_SteeringClaimsNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		steeringClaims: map[uint64]*delegateSteeringClaim{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil steeringClaim")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_ModelClaims covers the
// modelClaims branch (lines 279-283).
func TestRuntimeReclamationIntersectsProcessWorkLocked_ModelClaims(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		modelClaims: map[uint64]*delegateModelRequestClaim{
			1: {lease: delegateLease{delegateID: "dlg_1"}},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for modelClaims match")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_ModelClaimsNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		modelClaims: map[uint64]*delegateModelRequestClaim{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil modelClaim")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_SettlementClaims covers the
// settlementClaims branch (lines 284-288).
func TestRuntimeReclamationIntersectsProcessWorkLocked_SettlementClaims(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: delegateLease{delegateID: "dlg_1"}},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for settlementClaims match")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_SettlementClaimsNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil settlementClaim")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_Work covers the work
// branch (lines 289-293).
func TestRuntimeReclamationIntersectsProcessWorkLocked_Work(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		work: map[uint64]*delegateShellWork{
			1: {owner: delegateLease{delegateID: "dlg_1"}},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for work match")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_WorkNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		work: map[uint64]*delegateShellWork{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil work")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_Deliveries covers the
// deliveries branch (lines 294-298), testing both delegateID and ownerID.
func TestRuntimeReclamationIntersectsProcessWorkLocked_Deliveries(t *testing.T) {
	t.Parallel()
	t.Run("delegateID match", func(t *testing.T) {
		c := &delegateTreeController{
			deliveries: map[uint64]*delegateDeliveryAdmission{
				1: {delegateID: "dlg_1"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected true for deliveries delegateID match")
		}
	})
	t.Run("ownerID match", func(t *testing.T) {
		c := &delegateTreeController{
			deliveries: map[uint64]*delegateDeliveryAdmission{
				1: {ownerID: "dlg_parent"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_parent": {}}) {
			t.Fatal("expected true for deliveries ownerID match")
		}
	})
	t.Run("nil receipt", func(t *testing.T) {
		c := &delegateTreeController{
			deliveries: map[uint64]*delegateDeliveryAdmission{
				1: nil,
			},
		}
		if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected false for nil delivery receipt")
		}
	})
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_DeliveryClaims covers the
// deliveryClaims branch (lines 299-303), testing both delegateID and ownerID.
func TestRuntimeReclamationIntersectsProcessWorkLocked_DeliveryClaims(t *testing.T) {
	t.Parallel()
	t.Run("delegateID match", func(t *testing.T) {
		c := &delegateTreeController{
			deliveryClaims: map[string]*delegateDeliveryClaim{
				"claim-1": {delegateID: "dlg_1"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected true for deliveryClaims delegateID match")
		}
	})
	t.Run("ownerID match", func(t *testing.T) {
		c := &delegateTreeController{
			deliveryClaims: map[string]*delegateDeliveryClaim{
				"claim-1": {ownerID: "dlg_parent"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_parent": {}}) {
			t.Fatal("expected true for deliveryClaims ownerID match")
		}
	})
	t.Run("nil claim", func(t *testing.T) {
		c := &delegateTreeController{
			deliveryClaims: map[string]*delegateDeliveryClaim{
				"claim-1": nil,
			},
		}
		if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected false for nil delivery claim")
		}
	})
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_QuietClaims covers the
// quietClaims branch (lines 304-308).
func TestRuntimeReclamationIntersectsProcessWorkLocked_QuietClaims(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		quietClaims: map[uint64]*delegateQuietAttentionClaim{
			1: {lease: delegateLease{delegateID: "dlg_1"}},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for quietClaims match")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_QuietClaimsNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		quietClaims: map[uint64]*delegateQuietAttentionClaim{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil quietClaim")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_WatchEnqueues covers the
// watchEnqueues branch (lines 309-313), testing both source and receiver.
func TestRuntimeReclamationIntersectsProcessWorkLocked_WatchEnqueues(t *testing.T) {
	t.Parallel()
	t.Run("source match", func(t *testing.T) {
		c := &delegateTreeController{
			watchEnqueues: map[uint64]*delegateWatchReceipt{
				1: {sourceDelegateID: "dlg_1"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected true for watchEnqueues source match")
		}
	})
	t.Run("receiver match", func(t *testing.T) {
		c := &delegateTreeController{
			watchEnqueues: map[uint64]*delegateWatchReceipt{
				1: {receiverDelegateID: "dlg_1"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected true for watchEnqueues receiver match")
		}
	})
	t.Run("nil receipt", func(t *testing.T) {
		c := &delegateTreeController{
			watchEnqueues: map[uint64]*delegateWatchReceipt{
				1: nil,
			},
		}
		if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected false for nil watch enqueue receipt")
		}
	})
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_WatchDeliveries covers the
// watchDeliveries branch (lines 314-318).
func TestRuntimeReclamationIntersectsProcessWorkLocked_WatchDeliveries(t *testing.T) {
	t.Parallel()
	t.Run("source match", func(t *testing.T) {
		c := &delegateTreeController{
			watchDeliveries: map[uint64]*delegateWatchReceipt{
				1: {sourceDelegateID: "dlg_1"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected true for watchDeliveries source match")
		}
	})
	t.Run("receiver match", func(t *testing.T) {
		c := &delegateTreeController{
			watchDeliveries: map[uint64]*delegateWatchReceipt{
				1: {receiverDelegateID: "dlg_1"},
			},
		}
		if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected true for watchDeliveries receiver match")
		}
	})
	t.Run("nil receipt", func(t *testing.T) {
		c := &delegateTreeController{
			watchDeliveries: map[uint64]*delegateWatchReceipt{
				1: nil,
			},
		}
		if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
			t.Fatal("expected false for nil watch delivery receipt")
		}
	})
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_ReconcileOrder covers the
// reconcileOrder branch (lines 319-323).
func TestRuntimeReclamationIntersectsProcessWorkLocked_ReconcileOrder(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reconcileOrder: []delegateLease{
			{delegateID: "dlg_other"},
			{delegateID: "dlg_1"},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for reconcileOrder match")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_Reservations covers the
// reservations branch (lines 264-268).
func TestRuntimeReclamationIntersectsProcessWorkLocked_Reservations(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: {delegateID: "dlg_1"},
		},
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for reservations match")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_ReservationsNil(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reservations: map[uint64]*delegateStartRecord{
			1: nil,
		},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for nil reservation")
	}
}

func TestRuntimeReclamationIntersectsProcessWorkLocked_InputClaims(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	binding := children.Bind(delegateLease{delegateID: "dlg_1", generation: 1}, &Session{}, false)
	if !binding.ClaimInput(&c.inputClaims, 1) {
		t.Fatal("could not claim start input")
	}
	if !c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected true for inputClaims match")
	}
}

// TestRuntimeReclamationIntersectsProcessWorkLocked_StopNoMatch covers the
// stop branch with non-matching members.
func TestRuntimeReclamationIntersectsProcessWorkLocked_StopNoMatch(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		stop: &delegateStopState{members: map[string]struct{}{"dlg_other": {}}},
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(map[string]struct{}{"dlg_1": {}}) {
		t.Fatal("expected false for non-matching stop")
	}
}

// ---------------------------------------------------------------------------
// CompleteRuntimeReclamation, AbortRuntimeReclamation, and claim release
// ---------------------------------------------------------------------------

func TestDelegateRuntimeReclaim_ClearsOnlyExactResidentPointers(t *testing.T) {
	t.Run("exact pointer clears", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		c.maxRetainedTerminal = 1
		runtime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": runtime}); err != nil {
			t.Fatalf("CompleteRuntimeReclamation: %v", err)
		}
		c.mu.Lock()
		got := c.live["dlg_target"].runtime
		c.mu.Unlock()
		if got != nil {
			t.Fatalf("completion retained exact closed runtime %p", got)
		}
	})

	t.Run("replacement pointer survives", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 4, 2)
		c.maxRetainedTerminal = 1
		oldRuntime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			t.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		replacement := &Session{id: "replacement"}
		c.mu.Lock()
		c.live["dlg_target"].runtime = replacement
		c.mu.Unlock()
		if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": oldRuntime}); err != nil {
			t.Fatalf("CompleteRuntimeReclamation: %v", err)
		}
		c.mu.Lock()
		got := c.live["dlg_target"].runtime
		c.mu.Unlock()
		if got != replacement {
			t.Fatalf("completion cleared replacement runtime: got %p want %p", got, replacement)
		}
	})
}

func TestDelegateRuntimeReclaim_NoTimerUnloadEventOrStableDataDeletion(t *testing.T) {
	c, path := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 1
	runtime := seedDelegateReclaimRuntime(t, c, "dlg_target", "", time.Unix(10, 0).UTC(), false, false)
	before := readDelegateControllerFile(t, path)
	beforeAggregate := cloneDelegateControllerState(t, c.durable)["dlg_target"]

	for range 3 {
		if got := c.Snapshot().rows[0].id; got != "dlg_target" {
			t.Fatalf("idle observation changed stable identity to %q", got)
		}
	}
	c.mu.Lock()
	stillResident := c.live["dlg_target"].runtime
	c.mu.Unlock()
	if stillResident != runtime {
		t.Fatalf("idle observation reclaimed runtime without admission: got %p want %p", stillResident, runtime)
	}
	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation: %v", err)
	}
	if err := c.CompleteRuntimeReclamation(claim, map[string]*Session{"dlg_target": runtime}); err != nil {
		t.Fatalf("CompleteRuntimeReclamation: %v", err)
	}
	after := readDelegateControllerFile(t, path)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("process-only reclamation appended a durable event:\n before %q\n after  %q", before, after)
	}
	afterAggregate := c.durable["dlg_target"]
	if !reflect.DeepEqual(beforeAggregate, afterAggregate) {
		t.Fatalf("reclamation changed stable aggregate:\n before %#v\n after  %#v", beforeAggregate, afterAggregate)
	}
}

// Whether a runtime reclamation completes or aborts, the durable delegate
// history is unchanged by it, a later stop and reconcile keep both delegates,
// and a restart restores exactly that durable state with no process-only
// reclamation bookkeeping.
func TestReclamationCompletedOrAbortedLeavesDurableHistoryAcrossStopAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		complete bool
	}{
		{"complete", true},
		{"abort", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			controller, path := newDelegateControllerTestHarness(t, 4, 2)
			controller.maxRetainedTerminal = 2
			seedDelegateReclaimRuntime(t, controller, "dlg_closed", "", time.Unix(10, 0).UTC(), true, true)
			seedDelegateReclaimRuntime(t, controller, "dlg_idle", "", time.Unix(20, 0).UTC(), true, false)
			seeded, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal seeded state: %v", err)
			}

			claim, err := controller.ClaimRuntimeReclamation(1)
			if err != nil {
				t.Fatalf("ClaimRuntimeReclamation: %v", err)
			}
			if tc.complete {
				closed := make(map[string]*Session, len(claim.entries))
				for _, entry := range claim.entries {
					closed[entry.delegateID] = entry.runtime
				}
				if err := controller.CompleteRuntimeReclamation(claim, closed); err != nil {
					t.Fatalf("CompleteRuntimeReclamation: %v", err)
				}
			} else if err := controller.AbortRuntimeReclamation(claim); err != nil {
				t.Fatalf("AbortRuntimeReclamation: %v", err)
			}
			afterReclaim, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal post-reclamation state: %v", err)
			}
			if !bytes.Equal(seeded, afterReclaim) {
				t.Fatalf("reclamation changed durable state:\n seeded=%s\n after=%s", seeded, afterReclaim)
			}

			if _, _, _, err := controller.StopSubtree(rootDelegateActor("root-session"), "dlg_idle"); err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			if _, err := controller.Reconcile(emptyDelegateReconcileEvidence(controller)); err != nil {
				t.Fatalf("Reconcile: %v", err)
			}
			before, err := json.Marshal(controller.durable)
			if err != nil {
				t.Fatalf("marshal pre-restart state: %v", err)
			}
			restarted := reopenDelegateController(t, controller, path)
			after, err := json.Marshal(restarted.durable)
			if err != nil {
				t.Fatalf("marshal restarted state: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("restart changed durable state:\n before=%s\n after=%s", before, after)
			}
			if len(restarted.live) != 0 || len(restarted.reclamations) != 0 || len(restarted.reclaiming) != 0 {
				t.Fatalf("restart retained process-only reclamation state: live=%#v claims=%#v reclaiming=%#v", restarted.live, restarted.reclamations, restarted.reclaiming)
			}
			if len(restarted.durable) != 2 {
				t.Fatalf("reclamation deleted stable history: %#v", restarted.durable)
			}
		})
	}
}

func TestReleaseRuntimeReclamationLocked(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		reclamations: map[uint64]*delegateRuntimeReclamationClaim{
			1: {
				token: 1,
				entries: []delegateRuntimeReclamationEntry{
					{delegateID: "dlg_1"},
					{delegateID: "dlg_2"},
				},
			},
		},
		reclaiming: map[string]uint64{
			"dlg_1": 1,
			"dlg_2": 2, // already fenced again by a later claim
		},
	}
	claim := c.reclamations[1]
	c.releaseRuntimeReclamationLocked(claim)
	if _, exists := c.reclamations[1]; exists {
		t.Fatalf("expected claim to be deleted")
	}
	if want := map[string]uint64{"dlg_2": 2}; !maps.Equal(c.reclaiming, want) {
		t.Fatalf("reclaiming = %v, want only the later claim's fence %v", c.reclaiming, want)
	}
}

// ---------------------------------------------------------------------------
// reclaimDelegateRuntimeCapacity: residency-only capacity reclamation
// ---------------------------------------------------------------------------

func TestReclaimDelegateRuntimeCapacityNil(t *testing.T) {
	t.Parallel()
	var s *Session
	err := s.reclaimDelegateRuntimeCapacity(1)
	if err == nil {
		t.Fatalf("expected error for nil session")
	}
}

func TestReclaimDelegateRuntimeCapacityNilController(t *testing.T) {
	t.Parallel()
	s := &Session{}
	err := s.reclaimDelegateRuntimeCapacity(1)
	if err == nil {
		t.Fatalf("expected error for nil controller")
	}
}

func TestDelegateRuntimeReclaim_InsufficientCapacityFailsBeforeIDMintOrConstruction(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_blocked", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateControllerRunning(t, c, "dlg_running_child", "dlg_blocked")
	minted := 0
	c.newDelegateID = func() string {
		minted++
		return "dlg_unexpected"
	}
	root := &Session{delegateController: c}
	c.rootRuntime = root
	constructed := 0
	root.cfg.testOnly.delegateRuntimeReclaimClose = func(*Session) { constructed++ }

	if err := root.reclaimDelegateRuntimeCapacity(1); err == nil || !strings.Contains(err.Error(), "retained delegate limit reached") {
		t.Fatalf("reclamation error = %v, want retained-limit refusal", err)
	}
	if minted != 0 || constructed != 0 {
		t.Fatalf("refused admission minted %d IDs and closed/constructed %d runtimes, want zero side effects", minted, constructed)
	}
}

func TestDelegateRuntimeReclaim_ReleasesPostorderAfterUnlock(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 2
	parent := seedDelegateReclaimRuntime(t, c, "dlg_parent", "", time.Unix(10, 0).UTC(), false, false)
	child := seedDelegateReclaimRuntime(t, c, "dlg_child", "dlg_parent", time.Unix(20, 0).UTC(), false, false)
	root := &Session{delegateController: c}
	c.rootRuntime = root
	byRuntime := map[*Session]string{parent: "dlg_parent", child: "dlg_child"}
	var closed []string
	root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) {
		if !c.mu.TryLock() {
			t.Fatal("runtime close ran while the delegate controller mutex was held")
		}
		c.mu.Unlock()
		closed = append(closed, byRuntime[runtime])
	}

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}
	if !reflect.DeepEqual(closed, []string{"dlg_child", "dlg_parent"}) {
		t.Fatalf("close order = %v, want postorder [dlg_child dlg_parent]", closed)
	}
}

func TestDelegateRuntimeReclaim_CreateAndColdRestoreTriggerReclamation(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.delegateController.maxRetainedTerminal = 1
		resident := seedDelegateReclaimRuntime(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false)
		var closed []*Session
		root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) { closed = append(closed, runtime) }
		wantErr := errors.New("stop after reclamation before child construction")
		root.cfg.testOnly.subagentPrepareFault = func(point string) error {
			if point == "new_session" {
				return wantErr
			}
			return nil
		}

		result := root.createDelegate(context.Background(), delegateArgs{Task: "admission reclaims first"})
		if !errors.Is(result.Err, wantErr) {
			t.Fatalf("createDelegate error = %v, want post-reclamation construction fault", result.Err)
		}
		if !reflect.DeepEqual(closed, []*Session{resident}) {
			t.Fatalf("create reclamation closed = %v, want exact old runtime %p", closed, resident)
		}
	})

	t.Run("cold_restore", func(t *testing.T) {
		root, _, _ := newDelegateResourceBootstrapSession(t)
		root.delegateController.maxRetainedTerminal = 1
		resident := seedDelegateReclaimRuntime(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false)
		root.delegateController.mu.Lock()
		target := delegateControllerCreatedEvent("dlg_restore", "")
		target.Created.Descriptor.OwnerSessionID = root.ID()
		_, err := root.delegateController.appendLocked(target)
		root.delegateController.mu.Unlock()
		if err != nil {
			t.Fatalf("seed restore target: %v", err)
		}
		reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.ID()), "dlg_restore")
		if err != nil {
			t.Fatalf("ReserveStart: %v", err)
		}
		started, err := root.delegateController.CommitStart(reservation)
		if err != nil {
			t.Fatalf("CommitStart: %v", err)
		}
		var closed []*Session
		root.cfg.testOnly.delegateRuntimeReclaimClose = func(runtime *Session) { closed = append(closed, runtime) }
		if _, _, err := (delegateRuntime{owner: root}).restoreIdle(started); err == nil {
			t.Fatal("restoreIdle unexpectedly found missing committed session metadata")
		}
		if !reflect.DeepEqual(closed, []*Session{resident}) {
			t.Fatalf("cold restore reclamation closed = %v, want exact old runtime %p", closed, resident)
		}
		_, _ = root.delegateController.FinishGeneration(started.lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "test_cleanup"})
	})
}

func TestCapacityReclaim_IsResidencyOnly(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 1

	runtime := newQueuePersistTestSession(t, t.TempDir())
	seedDelegateReclaimRuntimeSession(t, c, "dlg_old", "", time.Unix(5, 0).UTC(), false, false, runtime)

	root := newQueuePersistTestSession(t, t.TempDir())
	root.delegateController = c
	c.rootRuntime = root

	marker := installSessionEndMarkerHook(t, runtime)

	collected := make(chan []events.SessionEvent, 1)
	go func() {
		var kinds []events.SessionEvent
		for ev := range runtime.Events() {
			kinds = append(kinds, ev)
		}
		collected <- kinds
	}()

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}

	// The resident runtime is unloaded from memory: the exact live pointer is
	// cleared and the claim is settled.
	c.mu.Lock()
	live := c.live["dlg_old"]
	fenced := c.reclaiming["dlg_old"] != 0
	aggregate := c.durable["dlg_old"]
	c.mu.Unlock()
	if live != nil && live.runtime != nil {
		t.Fatalf("capacity reclamation left the resident runtime published: %p", live.runtime)
	}
	if fenced {
		t.Fatal("capacity reclamation left its claim fence installed")
	}

	// Durable delegate state survives as idle and resumable.
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable {
		t.Fatalf("reclaimed delegate durable state = %+v, want idle and resumable", aggregate)
	}

	// No terminal effects: no session_closed boundary, no SessionEnd hook, and
	// the session is not closed.
	kinds := <-collected
	if n := countKind(kinds, events.EventSessionEnd); n != 0 {
		t.Fatalf("residency-only reclamation emitted %d session end event(s): %v", n, kinds)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("residency-only reclamation ran the SessionEnd hook")
	}
	if got := runtime.State(); got == SessionClosed {
		t.Fatal("residency-only reclamation closed the session")
	}
	// The teardown pass is spent, proving the release really ran rather than
	// being skipped.
	if err := runtime.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Fatalf("runtime teardown after reclamation = %v, want errRetirementTeardownSpent", err)
	}
}

func TestCapacityReclaim_KeepsDelegateResumable(t *testing.T) {
	t.Parallel()
	root, tree, _ := newRetirementDelegateController(t)
	defer root.Close()
	d := retirementIdleDelegate(t, root)
	original := tree.residentDelegateRuntime(d.DelegateID)
	if original == nil {
		t.Fatal("fixture: delegate has no resident runtime")
	}

	tree.maxRetainedTerminal = 1
	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}
	if got := tree.residentDelegateRuntime(d.DelegateID); got != nil {
		t.Fatalf("capacity reclamation kept runtime %p resident", got)
	}
	if got := root.subagents.get(d.ChildSessionID); got != nil {
		t.Fatal("capacity reclamation left the released runtime in the root manager")
	}

	root.client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.FinalResponse("resumed-after-reclaim")
	}))
	outcome := (delegateRuntime{owner: root}).send(context.Background(), d.DelegateID, "followup-after-reclaim", 0)
	if outcome.result.Err != nil {
		t.Fatalf("delegate_send after capacity reclamation: %v", outcome.result.Err)
	}
	restored := tree.residentDelegateRuntime(d.DelegateID)
	if restored == nil || restored == original {
		t.Fatalf("delegate_send runtime = %p, want a fresh cold-restored runtime distinct from %p", restored, original)
	}
}

// TestCapacityReclaimKeepsChildLaneLocked covers the residency-only contract on
// a real isolation lane: capacity reclamation releases the runtime without
// touching the delegate's lane. The lane stays registered and locked with its
// dirty contents intact, because the delegate it belongs to is still resumable
// and its next cold restore runs in that lane.
func TestCapacityReclaimKeepsChildLaneLocked(t *testing.T) {
	r := newWorktreeRepo(t)
	childID, lanePath, _ := r.seedIsolationLane(t)
	const parentID = "dlg_parent_reclaim"
	parentSess := newSession(t)
	childSess := newSession(t)
	c := r.s.delegateController
	parentSess.delegateController = c
	parentSess.owningDelegateID = parentID
	childSess.delegateController = c

	c.mu.Lock()
	childAggregate := c.durable[childID]
	if childAggregate == nil {
		c.mu.Unlock()
		t.Fatalf("child aggregate %s is missing", childID)
	}
	childAggregate.Descriptor.ParentDelegateID = parentID
	childAggregate.Phase = delegatestore.PhaseIdle
	if c.delegateChildren[parentID] == nil {
		c.delegateChildren[parentID] = make(map[string]struct{})
	}
	c.delegateChildren[parentID][childID] = struct{}{}
	childLive := c.live[childID]
	childLive.binding = nil
	childLive.runtime = childSess
	c.mu.Unlock()
	if err := os.WriteFile(filepath.Join(lanePath, "keep-me.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("dirty child lane: %v", err)
	}
	seedDelegateReclaimRuntimeSession(t, c, parentID, "", time.Unix(20, 0).UTC(), false, false, parentSess)
	c.maxRetainedTerminal = 1

	if registered, locked, reason := r.laneLocked(t, lanePath); !registered || !locked {
		t.Fatalf("fixture: child lane registered=%t locked=%t (%q) before reclamation", registered, locked, reason)
	}
	if err := r.s.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaim capacity: %v", err)
	}
	if registered, locked, reason := r.laneLocked(t, lanePath); !registered || !locked {
		t.Fatalf("residency-only reclamation deregistered or unlocked the kept child lane (registered=%t locked=%t, %q)", registered, locked, reason)
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("dirty child lane was removed instead of kept: %v", err)
	}
	if aggregate := delegateAggregateSnapshot(t, c, childID); !aggregate.Resumable {
		t.Fatalf("child delegate lost resumability across reclamation: %+v", aggregate)
	}
}

// TestCapacityReclaim_RefusesSharedTaskStoreOwner: residency-only release keeps
// every member resumable, so a subtree owning a shared task store must be
// refused exactly as the idle release refuses it. The owner stays resident and
// admission fails loudly instead of stranding the resolver's next restore.
func TestCapacityReclaim_RefusesSharedTaskStoreOwner(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	c.maxRetainedTerminal = 1
	seedDelegateReclaimRuntime(t, c, "dlg_owner", "", time.Unix(10, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_child", "dlg_owner", time.Unix(5, 0).UTC(), false, false)
	c.mu.Lock()
	c.durable["dlg_child"].Descriptor.SharedTaskStoreOwnerSessionID = c.durable["dlg_owner"].Descriptor.ChildSessionID
	c.mu.Unlock()

	if _, err := c.ClaimRuntimeReclamation(1); err == nil {
		t.Fatal("capacity reclamation claimed a subtree owning a shared task store")
	}
	c.mu.Lock()
	ownerRuntime := c.live["dlg_owner"].runtime
	c.mu.Unlock()
	if ownerRuntime == nil {
		t.Fatal("refused claim released the shared task store owner's runtime")
	}
}

// TestDelegateAttentionRestoreHold_ExcludedFromReclamationCapacity pins the
// held check inside isResidentTerminalRuntimeLocked on the capacity path: a
// held delegate must be excluded from BOTH the resident count and the claim's
// candidates. If it were counted but not claimable, needed would demand one
// more slot than the claimable candidates cover, and the admission would fail
// with a capacity refusal produced solely by the held entry — spurious,
// because the one free candidate satisfies the truthful requirement exactly.
func TestDelegateAttentionRestoreHold_ExcludedFromReclamationCapacity(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 2)
	c.maxRetainedTerminal = 2
	held := seedDelegateReclaimRuntime(t, c, "dlg_held", "", time.Unix(5, 0).UTC(), false, false)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", time.Unix(10, 0).UTC(), false, false)
	c.mu.Lock()
	c.holdAttentionRestoreLocked("dlg_held")
	c.mu.Unlock()
	defer c.releaseAttentionRestoreHold("dlg_held")

	// required == maxRetainedTerminal is the boundary: the truthful resident
	// count — dlg_free alone — requires exactly the one claimable slot, so the
	// claim must succeed; counting the held delegate too would demand two and
	// refuse where one free candidate already covers the need.
	claim, err := c.ClaimRuntimeReclamation(2)
	if err != nil {
		t.Fatalf("ClaimRuntimeReclamation with a held resident: %v", err)
	}
	if claim == nil {
		t.Fatal("ClaimRuntimeReclamation declined with a held resident; the held delegate must not inflate the capacity requirement")
	}
	if got := reclamationDelegateIDs(claim); !reflect.DeepEqual(got, []string{"dlg_free"}) {
		t.Fatalf("claimed runtimes = %v, want exactly dlg_free; a held delegate is neither capacity nor a candidate", got)
	}
	c.mu.Lock()
	heldRuntime := c.live["dlg_held"].runtime
	_, heldFenced := c.reclaiming["dlg_held"]
	c.mu.Unlock()
	if heldRuntime != held {
		t.Fatalf("held delegate's runtime was claimed or cleared: got %p, want %p", heldRuntime, held)
	}
	if heldFenced {
		t.Fatal("claim fenced the held delegate's runtime; a held delegate must not be claimed")
	}
	_ = c.AbortRuntimeReclamation(claim)
}

// FU2's measure-first deliverable: the delegate-tree controller's claim scans
// walk c.durable repeatedly per claim (subtreeMembersLocked re-scans every
// durable record once per tree level, memberIDsLeafFirstLocked compares by
// walking parent chains, and the shared-task-store check scans the durable
// set again), all under c.mu. Whether that cost justifies maintained
// indexes depends on what a claim actually costs at realistic worst-case
// trees, so these benchmarks measure the two claim entry points at the
// retained-terminal cap:
//
//   - ClaimRuntimeReclamation, the spawn-admission path: one claim per
//     delegate spawn once the retained cap is saturated.
//   - ClaimIdleRuntimeRelease, the per-finalize grace path: one claim per
//     delegate that finishes with retained scratch.
//
// Shapes: "flat" (every terminal a depth-1 child of the live root — the
// fan-out shape), "chain" (each terminal parented to the previous one —
// the fixed-point worst case; measured at 512 and 128 for the depth curve),
// and "mixed" (running mid-roots with terminal children — the realistic
// restored-children fanout). The live root and mids are never claimable;
// only the terminal leaves enter the candidates loop.
//
// Each iteration claims and then aborts: abort restores residency, so every
// iteration performs the full scan over the same tree.

func benchSeedReclaimTree(b *testing.B, shape string, count int) *delegateTreeController {
	b.Helper()
	c, _ := newDelegateControllerTestHarness(b, 8, 4)
	seedDelegateControllerRunning(b, c, "dlg_root", "")
	endedAt := time.Unix(10, 0).UTC()
	switch shape {
	case "flat":
		for i := range count {
			seedDelegateReclaimRuntime(b, c, fmt.Sprintf("dlg_t%05d", i), "dlg_root", endedAt, true, true)
		}
	case "chain":
		parent := "dlg_root"
		for i := range count {
			id := fmt.Sprintf("dlg_t%05d", i)
			seedDelegateReclaimRuntime(b, c, id, parent, endedAt, true, true)
			parent = id
		}
	case "mixed":
		mids := count / 32
		for m := range mids {
			mid := fmt.Sprintf("dlg_mid%04d", m)
			seedDelegateControllerRunning(b, c, mid, "dlg_root")
			for i := range 32 {
				seedDelegateReclaimRuntime(b, c, fmt.Sprintf("dlg_t%05d", m*32+i), mid, endedAt, true, true)
			}
		}
	default:
		b.Fatalf("unknown benchmark tree shape %q", shape)
	}
	// One slot short of the resident count, so an admission claim for one
	// more delegate must free two entries and the candidates loop always runs.
	c.maxRetainedTerminal = count - 1
	return c
}

func benchClaimRuntimeReclamation(b *testing.B, shape string, count int) {
	c := benchSeedReclaimTree(b, shape, count)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		claim, err := c.ClaimRuntimeReclamation(1)
		if err != nil {
			b.Fatalf("ClaimRuntimeReclamation: %v", err)
		}
		if claim == nil {
			b.Fatalf("ClaimRuntimeReclamation returned no claim at a saturated cap")
		}
		if err := c.AbortRuntimeReclamation(claim); err != nil {
			b.Fatalf("AbortRuntimeReclamation: %v", err)
		}
	}
}

func benchClaimIdleRuntimeRelease(b *testing.B, shape string, count int, target string) {
	c := benchSeedReclaimTree(b, shape, count)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		claim, _, err := c.ClaimIdleRuntimeRelease(target)
		if err != nil {
			b.Fatalf("ClaimIdleRuntimeRelease(%s): %v", target, err)
		}
		if claim == nil {
			b.Fatalf("ClaimIdleRuntimeRelease(%s) returned no claim", target)
		}
		if err := c.AbortRuntimeReclamation(claim); err != nil {
			b.Fatalf("AbortRuntimeReclamation: %v", err)
		}
	}
}

func BenchmarkClaimRuntimeReclamationFlat2048(b *testing.B) {
	benchClaimRuntimeReclamation(b, "flat", 2048)
}

func BenchmarkClaimRuntimeReclamationMixed2048(b *testing.B) {
	benchClaimRuntimeReclamation(b, "mixed", 2048)
}

func BenchmarkClaimRuntimeReclamationChain128(b *testing.B) {
	benchClaimRuntimeReclamation(b, "chain", 128)
}

func BenchmarkClaimRuntimeReclamationChain512(b *testing.B) {
	benchClaimRuntimeReclamation(b, "chain", 512)
}

func BenchmarkClaimIdleRuntimeReleaseFlat2048(b *testing.B) {
	benchClaimIdleRuntimeRelease(b, "flat", 2048, "dlg_t00000")
}

func BenchmarkClaimIdleRuntimeReleaseChain512Leaf(b *testing.B) {
	benchClaimIdleRuntimeRelease(b, "chain", 512, fmt.Sprintf("dlg_t%05d", 511))
}

func BenchmarkClaimIdleRuntimeReleaseChain512Head(b *testing.B) {
	benchClaimIdleRuntimeRelease(b, "chain", 512, "dlg_t00000")
}
