package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/children"
)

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

	continueSteering, suppress, joinedErr := sub.supervisionBoundary(lease, delegateSettlementOrdinary, nil)
	if continueSteering || suppress || joinedErr != nil {
		t.Fatalf("running boundary = continue:%t suppress:%t err:%v, want proceed", continueSteering, suppress, joinedErr)
	}
	c.mu.Lock()
	c.live["dlg_target"].pendingSteers = []delegateSteeringAdmission{{entryID: "steer"}}
	c.mu.Unlock()
	continueSteering, suppress, joinedErr = sub.supervisionBoundary(lease, delegateSettlementOrdinary, nil)
	if !continueSteering || suppress || joinedErr != nil {
		t.Fatalf("ordinary pending steer = continue:%t suppress:%t err:%v, want continue", continueSteering, suppress, joinedErr)
	}
	continueSteering, suppress, joinedErr = sub.supervisionBoundary(lease, delegateSettlementTerminal, nil)
	if continueSteering || suppress || joinedErr != nil {
		t.Fatalf("terminal pending steer = continue:%t suppress:%t err:%v, want proceed", continueSteering, suppress, joinedErr)
	}

	closingLease := delegateLease{delegateID: "dlg_closing", generation: 1}
	closing, _ := newControllerWithRunningDelegate(t, "dlg_closing")
	closing.mu.Lock()
	closing.closing = true
	closing.mu.Unlock()
	continueSteering, suppress, joinedErr = (&subagent{sess: &Session{delegateController: closing}}).supervisionBoundary(closingLease, delegateSettlementOrdinary, nil)
	if continueSteering || !suppress || joinedErr != nil {
		t.Fatalf("closing boundary = continue:%t suppress:%t err:%v, want suppress", continueSteering, suppress, joinedErr)
	}

	busyLease := delegateLease{delegateID: "dlg_busy", generation: 1}
	busy, _ := newControllerWithRunningDelegate(t, "dlg_busy")
	setDelegatePhase(busy, "dlg_busy", delegatestore.PhaseSettling)
	continueSteering, suppress, joinedErr = (&subagent{sess: &Session{delegateController: busy}}).supervisionBoundary(busyLease, delegateSettlementOrdinary, runErr)
	if continueSteering || !suppress || joinedErr != runErr {
		t.Fatalf("busy boundary = continue:%t suppress:%t err:%v, want original run error with suppression", continueSteering, suppress, joinedErr)
	}

	continueSteering, suppress, joinedErr = sub.supervisionBoundary(delegateLease{delegateID: "dlg_missing", generation: 1}, delegateSettlementOrdinary, runErr)
	if continueSteering || !suppress || !errors.Is(joinedErr, errDelegateStaleLease) || !errors.Is(joinedErr, runErr) {
		t.Fatalf("stale boundary = continue:%t suppress:%t err:%v, want suppression and joined stale failure", continueSteering, suppress, joinedErr)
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

// ---------------------------------------------------------------------------
// finalizationReadyForLeaseLocked
// ---------------------------------------------------------------------------

func TestFinalizationReadyForLeaseLocked_QuietClaimActive(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	live := &delegateLiveState{quietClaim: &delegateQuietAttentionClaim{}}
	if err := c.finalizationReadyForLeaseLocked(delegateLease{delegateID: "dlg_1"}, live); !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("expected target busy, got %v", err)
	}
}

func TestFinalizationReadyForLeaseLocked_NoClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{},
	}
	if err := c.finalizationReadyForLeaseLocked(delegateLease{delegateID: "dlg_1"}, &delegateLiveState{}); err != nil {
		t.Fatalf("expected nil for no claim, got %v", err)
	}
}

func TestFinalizationReadyForLeaseLocked_WithClaim(t *testing.T) {
	t.Parallel()
	c, claim := readySettlementFixture()
	if err := c.finalizationReadyForLeaseLocked(claim.lease, c.live["dlg_1"]); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// TestHasSettlementClaimLocked covers the hasSettlementClaimLocked method.
func TestHasSettlementClaimLocked(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_target", generation: 1}) {
		t.Fatal("expected false with no settlement claim")
	}
}

// TestHasSteeringClaimLocked covers the hasSteeringClaimLocked method.
func TestHasSteeringClaimLocked(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_target", generation: 1}) {
		t.Fatal("expected false with no steering claim")
	}
}

// ---------------------------------------------------------------------------
// hasSettlementClaimLocked
// ---------------------------------------------------------------------------

func TestHasSettlementClaimLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{settlementClaims: map[uint64]*delegateSettlementClaim{}}
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for empty claims")
	}
}

func TestHasSettlementClaimLockedFound(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: lease},
		},
	}
	if !c.hasSettlementClaimLocked(lease) {
		t.Fatalf("expected true for found claim")
	}
}

func TestHasSettlementClaimLockedDifferentGeneration(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: delegateLease{delegateID: "dlg_1", generation: 1}},
		},
	}
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_1", generation: 2}) {
		t.Fatalf("expected false for different generation")
	}
}

func TestHasSettlementClaimLockedNilClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: nil},
	}
	if c.hasSettlementClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for nil claim")
	}
}

// ---------------------------------------------------------------------------
// hasSteeringClaimLocked
// ---------------------------------------------------------------------------

func TestHasSteeringClaimLockedEmpty(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{steeringClaims: map[uint64]*delegateSteeringClaim{}}
	if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for empty claims")
	}
}

func TestHasSteeringClaimLockedFound(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		steeringClaims: map[uint64]*delegateSteeringClaim{
			1: {lease: lease},
		},
	}
	if !c.hasSteeringClaimLocked(lease) {
		t.Fatalf("expected true for found claim")
	}
}

func TestHasSteeringClaimLockedNilClaim(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		steeringClaims: map[uint64]*delegateSteeringClaim{1: nil},
	}
	if c.hasSteeringClaimLocked(delegateLease{delegateID: "dlg_1", generation: 1}) {
		t.Fatalf("expected false for nil claim")
	}
}

// ---------------------------------------------------------------------------
// releaseSettlementClaimLocked
// ---------------------------------------------------------------------------

func TestReleaseSettlementClaimLocked(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: {}},
	}
	c.releaseSettlementClaimLocked(1)
	if _, exists := c.settlementClaims[1]; exists {
		t.Fatalf("expected claim to be deleted")
	}
}

func TestReleaseSettlementClaimLockedWithStop(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{1: {}},
		stop:             &delegateStopState{settlementClaims: map[uint64]struct{}{1: {}}},
	}
	c.releaseSettlementClaimLocked(1)
	if _, exists := c.stop.settlementClaims[1]; exists {
		t.Fatalf("expected claim to be deleted from stop")
	}
}

func TestReleaseSettlementClaimLockedNonExistent(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{},
	}
	c.releaseSettlementClaimLocked(999) // should be a no-op
}

// ---------------------------------------------------------------------------
// releaseSettlementClaimsForLeaseLocked
// ---------------------------------------------------------------------------

func TestReleaseSettlementClaimsForLeaseLocked(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	c := &delegateTreeController{
		settlementClaims: map[uint64]*delegateSettlementClaim{
			1: {lease: lease},
			2: {lease: delegateLease{delegateID: "dlg_2", generation: 1}},
		},
	}
	c.releaseSettlementClaimsForLeaseLocked(lease)
	if _, exists := c.settlementClaims[1]; exists {
		t.Fatalf("expected claim 1 to be deleted")
	}
	if _, exists := c.settlementClaims[2]; !exists {
		t.Fatalf("expected claim 2 to remain")
	}
}
