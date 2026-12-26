package agent

import (
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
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
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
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
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	setDelegatePhase(c, "dlg_target", delegatestore.PhaseSettling)
	_, err := c.SupervisionBoundary(delegateLease{delegateID: "dlg_target", generation: 1}, delegateSettlementOrdinary)
	if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("err = %v, want errDelegateTargetBusy", err)
	}
}

// TestBeginFinalization_InvalidMode covers the default switch case
// (lines 109-110).
func TestBeginFinalization_InvalidMode(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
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
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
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
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	claim := &delegateSettlementClaim{token: 99999, lease: delegateLease{delegateID: "dlg_target", generation: 1}}
	_, err := c.CompleteSettlement(claim, nil)
	if !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("err = %v, want errDelegateStaleLease", err)
	}
}

// TestReportActivity_ZeroAt covers the at.IsZero() path (lines 88-90).
func TestReportActivity_ZeroAt(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	if err := c.ReportActivity(delegateLease{delegateID: "dlg_target", generation: 1}, time.Time{}); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.live["dlg_target"].activityAt; !got.Equal(c.now()) {
		t.Fatalf("activity recorded at %v, want the controller clock's %v", got, c.now())
	}
}
