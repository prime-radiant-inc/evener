//go:build evenerfuzz

package goal

import (
	"html"
	"strings"
	"testing"
	"time"
)

// FuzzGoalLifecycleProgram drives the complete in-memory goal lifecycle,
// including automatic no-progress blocking, exactly-once terminal reporting,
// clearing, and continuation prompt rendering.
func FuzzGoalLifecycleProgram(f *testing.F) {
	f.Add("finish <task>", "stalled")
	f.Add("", "")

	f.Fuzz(func(t *testing.T, objective, reason string) {
		start := time.Unix(1_700_000_000, 0).UTC()
		store := NewStore()
		assertFuzzGoalAbsent(t, store, "new")
		if store.SetTerminal(StatusComplete, reason, start) {
			t.Fatal("SetTerminal succeeded without a goal")
		}
		if _, active := store.RecordContinuation(false, start); active {
			t.Fatal("RecordContinuation stayed active without a goal")
		}
		if _, reported := store.TakeTerminalReport(); reported {
			t.Fatal("TakeTerminalReport reported without a goal")
		}

		store.Set(objective, start)
		if _, reported := store.TakeTerminalReport(); reported {
			t.Fatal("active goal emitted a terminal report")
		}
		if snap, active := store.RecordContinuation(true, start.Add(time.Second)); !active || snap.Status != StatusActive || snap.NoProgressStreak != 0 || snap.Iterations != 1 {
			t.Fatalf("progress continuation = %+v active=%v", snap, active)
		}
		persisted, ok := store.PersistState()
		if !ok {
			t.Fatal("active goal did not persist")
		}
		restored := NewStore()
		restored.RestoreState(persisted)
		if snap, ok := restored.Snapshot(); !ok || snap.Objective != objective || snap.Status != StatusActive || snap.Iterations != 1 || snap.NoProgressStreak != 0 {
			t.Fatalf("restored active snapshot = %+v ok=%v", snap, ok)
		}

		neverProgressed := NewStore()
		neverProgressed.Set(objective, start)
		if snap, active := neverProgressed.RecordContinuation(false, start.Add(time.Second)); !active || snap.NoProgressStreak != 1 {
			t.Fatalf("never-progress continuation = %+v active=%v", snap, active)
		}
		for i := range ProgressCheckNonMutatingTurns - 1 {
			snap, active := store.RecordContinuation(false, start.Add(time.Duration(i+2)*time.Second))
			if !active || snap.Status != StatusActive {
				t.Fatalf("non-mutating turn %d unexpectedly blocked without assessment: %+v active=%v", i, snap, active)
			}
		}
		if _, due := store.WillEvaluateAfterContinuation(false, false); !due {
			t.Fatal("expected WillEvaluateAfterContinuation after ProgressCheckNonMutatingTurns")
		}
		store.RecordContinuation(false, start.Add(5*time.Second))
		if snap, outcome := store.ApplyProgressAssessment(ProgressVerdict{Status: ProgressStalled, Evidence: "first stall", NextStep: "pivot"}, start.Add(6*time.Second)); outcome != OutcomeIntervene || snap.Status != StatusActive {
			t.Fatalf("first stall = (%+v, %v), want active/OutcomeIntervene", snap, outcome)
		}
		if snap, outcome := store.ApplyProgressAssessment(ProgressVerdict{Status: ProgressStalled, Evidence: "persistent impediment"}, start.Add(7*time.Second)); outcome != OutcomeBlocked || snap.Status != StatusBlocked || snap.StopReason != "persistent impediment" {
			t.Fatalf("second stall = (%+v, %v), want blocked/OutcomeBlocked", snap, outcome)
		}
		if snap, active := store.RecordContinuation(true, start.Add(10*time.Second)); active || snap.Status != StatusBlocked {
			t.Fatalf("terminal continuation changed state: %+v active=%v", snap, active)
		}
		if store.SetTerminal(StatusComplete, reason, start.Add(11*time.Second)) {
			t.Fatal("SetTerminal replaced an auto-blocked goal")
		}
		terminal, reported := store.TakeTerminalReport()
		if !reported || terminal.Status != StatusBlocked || terminal.StopReason != "persistent impediment" {
			t.Fatalf("terminal report = %+v reported=%v", terminal, reported)
		}
		if _, reported := store.TakeTerminalReport(); reported {
			t.Fatal("terminal report emitted twice")
		}

		store.Clear()
		assertFuzzGoalAbsent(t, store, "cleared")

		completed := NewStore()
		completed.Set(objective, start)
		if !completed.SetTerminal(StatusComplete, reason, start.Add(time.Second)) {
			t.Fatal("SetTerminal did not complete an active goal")
		}
		if snap, reported := completed.TakeTerminalReport(); !reported || snap.Status != StatusComplete || snap.StopReason != reason {
			t.Fatalf("complete report = %+v reported=%v", snap, reported)
		}

		prompt := Render(objective)
		wantObjective := "<objective>" + html.EscapeString(objective) + "</objective>"
		if !strings.Contains(prompt, wantObjective) || strings.Contains(prompt, "{{objective}}") {
			t.Fatalf("Render(%q) did not safely substitute objective", objective)
		}
	})
}

func assertFuzzGoalAbsent(t *testing.T, store *Store, phase string) {
	t.Helper()
	if snap, ok := store.Snapshot(); ok || snap != (Snapshot{}) {
		t.Fatalf("%s Snapshot = %+v ok=%v, want no goal", phase, snap, ok)
	}
	if ps, ok := store.PersistState(); ok || ps != (PersistedState{}) {
		t.Fatalf("%s PersistState returned goal data: %+v", phase, ps)
	}
}
