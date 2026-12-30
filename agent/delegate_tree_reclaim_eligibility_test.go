package agent

import (
	"maps"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/children"
)

// ---------------------------------------------------------------------------
// delegateIDInSet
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

// ---------------------------------------------------------------------------
// reclamationCoversLocked
// ---------------------------------------------------------------------------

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

// ---------------------------------------------------------------------------
// isResidentTerminalRuntimeLocked
// ---------------------------------------------------------------------------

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
	agg := &delegatestore.Aggregate{CurrentRunOpen: true, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseIdle}
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for CurrentRunOpen")
	}
}

func TestIsResidentTerminalRuntimeLockedNoOutcome(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: nil, Phase: delegatestore.PhaseIdle}
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for nil LatestOutcome")
	}
}

func TestIsResidentTerminalRuntimeLockedWrongPhase(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseRunning}
	if c.isResidentTerminalRuntimeLocked("dlg_1", agg) {
		t.Fatalf("expected false for running phase")
	}
}

func TestIsResidentTerminalRuntimeLockedNoLive(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{live: map[string]*delegateLiveState{}}
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseIdle}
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
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseIdle}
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
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseIdle}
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
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseIdle}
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
	agg := &delegatestore.Aggregate{CurrentRunOpen: false, LatestOutcome: &delegatestore.Outcome{}, Phase: delegatestore.PhaseClosed}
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

// ---------------------------------------------------------------------------
// runtimeReclamationIntersectsProcessWorkLocked
// ---------------------------------------------------------------------------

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
// reclaimDelegateRuntimeCapacity nil session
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

// ---------------------------------------------------------------------------
// releaseRuntimeReclamationLocked
// ---------------------------------------------------------------------------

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
