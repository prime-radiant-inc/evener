package agent

import (
	"testing"
)

// TestTrySetDisposeGate covers trySetDisposeGate:
// returns false when running or driving, true and sets gate when quiescent.
func TestTrySetDisposeGate(t *testing.T) {
	t.Parallel()
	sub := &subagent{id: "sub_1"}
	// Quiescent subagent -> gate set, returns true.
	if !sub.trySetDisposeGate() {
		t.Fatal("quiescent subagent should set gate")
	}
	if !sub.disposeGated {
		t.Fatal("disposeGated should be true after trySetDisposeGate")
	}
	// Running subagent -> gate refused.
	sub2 := &subagent{id: "sub_2", running: true}
	if sub2.trySetDisposeGate() {
		t.Fatal("running subagent should not set gate")
	}
	if sub2.disposeGated {
		t.Fatal("disposeGated should not be set on running subagent")
	}
	// Driving subagent -> gate refused.
	sub3 := &subagent{id: "sub_3", driving: true}
	if sub3.trySetDisposeGate() {
		t.Fatal("driving subagent should not set gate")
	}
}

// TestClearDisposeGate covers clearDisposeGate:
// reverses the dispose gate set by trySetDisposeGate.
func TestClearDisposeGate(t *testing.T) {
	t.Parallel()
	sub := &subagent{id: "sub_1", disposeGated: true}
	sub.clearDisposeGate()
	if sub.disposeGated {
		t.Fatal("disposeGated should be false after clearDisposeGate")
	}
	// Clearing an already-cleared gate is a no-op.
	sub.clearDisposeGate()
	if sub.disposeGated {
		t.Fatal("disposeGated should still be false")
	}
}

// A nil session and one with no parent report nothing, and a bound one reports
// the phase it was given.
func TestNoteParentJobActivity(t *testing.T) {
	t.Parallel()
	var s *Session
	s.noteParentJobActivity("phase") // must not panic
	bound := newTestSession(t)
	bound.noteParentJobActivity("before any binding") // must not panic

	var got []string
	bound.parentReports.Store(&parentReportBinding{
		activity: func(phase string) { got = append(got, phase) },
		intent:   func(string) { t.Error("a phase reached the intent channel") },
	})
	bound.noteParentJobActivity("running")
	if len(got) != 1 || got[0] != "running" {
		t.Fatalf("reported phases = %q, want the given one", got)
	}
}

// TestMarkSalvagedTurnPersistedAndHasSalvageFromFinalRound covers
// markSalvagedTurnPersisted and hasSalvageFromFinalRound.
func TestMarkSalvagedTurnPersistedAndHasSalvageFromFinalRound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// Fresh session: no salvage.
	if s.hasSalvageFromFinalRound() {
		t.Fatal("fresh session should not have salvage")
	}
	// Simulate a salvage in round 1.
	s.mu.Lock()
	s.totalRounds = 1
	s.mu.Unlock()
	s.markSalvagedTurnPersisted()
	if !s.hasSalvageFromFinalRound() {
		t.Fatal("should have salvage from final round after marking in current round")
	}
	// Advance to round 2: salvage is stale.
	s.mu.Lock()
	s.totalRounds = 2
	s.mu.Unlock()
	if s.hasSalvageFromFinalRound() {
		t.Fatal("should not have salvage from final round after advancing rounds")
	}
}
