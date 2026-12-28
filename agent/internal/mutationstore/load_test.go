package mutationstore

import (
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

// TestLoadClearsARunningTurnNoPendingExecutionOwns is the crash guard: an
// ungraceful exit mid-turn must not brick every future turn. Without it a
// record-less ActiveTurnID survives restart with nothing left that can clear
// it, and everything that needs the slot waits forever.
func TestLoadClearsARunningTurnNoPendingExecutionOwns(t *testing.T) {
	t.Parallel()
	const sessionID = "sess-crash"
	dir := t.TempDir()
	fs := afero.NewMemMapFs()

	seeded := NewEmptySnapshot(sessionID)
	seeded.NextTurnSequence = 7
	seeded.ActiveTurnID = appwire.ClientMutationTurnID(7)
	if _, err := saveClientMutationSnapshotFS(fs, dir, sessionID, seeded, writeEffect, Faults{}); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	loaded, err := Load(fs, dir, sessionID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.ActiveTurnID != "" {
		t.Fatalf("ActiveTurnID survived a restart as %q; a running turn is not durable state", loaded.ActiveTurnID)
	}
	if loaded.NextTurnSequence != 7 {
		t.Fatalf("NextTurnSequence = %d, want 7 — the counter must stay monotonic", loaded.NextTurnSequence)
	}
}

// TestLoadKeepsARunningTurnAPendingExecutionOwns is the other half: an id a
// pending execution still names is a turn/start the restore path reclaims and
// re-runs, so clearing it would lose the client's compare-and-commit target.
func TestLoadKeepsARunningTurnAPendingExecutionOwns(t *testing.T) {
	t.Parallel()
	const sessionID = "sess-owned"
	dir := t.TempDir()
	fs := afero.NewMemMapFs()

	turnID := appwire.ClientMutationTurnID(3)
	seeded := NewEmptySnapshot(sessionID)
	seeded.NextTurnSequence = 3
	seeded.ActiveTurnID = turnID
	seeded.PendingExecutions["cm-owner"] = appwire.PendingMutation{
		ClientMutationID: "cm-owner",
		Method:           MethodStart,
		ExecutionState:   "accepted",
		TurnID:           turnID,
		ProjectionState:  appwire.MutationProjectionPending,
	}
	if _, err := saveClientMutationSnapshotFS(fs, dir, sessionID, seeded, writeEffect, Faults{}); err != nil {
		t.Fatalf("seed snapshot: %v", err)
	}

	loaded, err := Load(fs, dir, sessionID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if loaded.ActiveTurnID != turnID {
		t.Fatalf("ActiveTurnID = %q, want the pending execution's %q preserved", loaded.ActiveTurnID, turnID)
	}
}

// TestLoadReleasesASlotOnlyAUserTurnOwns is the load-time slot sweep
// (forgetRunningTurnNoOneOwns): a pending turn/start or turn/queue naming the
// active turn keeps it -- restore re-runs that turn by its id -- and any other
// name is an orphan, a steering carrier's claim included (#1342).
func TestLoadReleasesASlotOnlyAUserTurnOwns(t *testing.T) {
	t.Parallel()
	const turn = "turn_m7"
	build := func(method string) Snapshot {
		s := NewEmptySnapshot("s1")
		s.ActiveTurnID = turn
		if method != "" {
			s.PendingExecutions["cm"] = appwire.PendingMutation{ClientMutationID: "cm", Method: method, TurnID: turn, ExecutionState: "accepted"}
			if method == MethodSteer {
				s.SteeringOrder = []string{"cm"}
			}
		}
		return s
	}
	cases := []struct {
		name     string
		method   string
		wantKept bool
	}{
		{"no pending execution names it: released", "", false},
		{"a pending turn/start names it: kept for restore to re-run", MethodStart, true},
		{"a pending turn/queue names it: kept", MethodQueue, true},
		{"a pending steer names it (a carrier claim the process died under): released", MethodSteer, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := build(tc.method)
			forgetRunningTurnNoOneOwns(&snapshot)
			if kept := snapshot.ActiveTurnID == turn; kept != tc.wantKept {
				t.Fatalf("ActiveTurnID=%q, want kept=%v", snapshot.ActiveTurnID, tc.wantKept)
			}
		})
	}
}
