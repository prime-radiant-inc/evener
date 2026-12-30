package branch_test

import (
	"context"
	"os"
	"runtime"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
)

func TestForkSession_ChildLineagePreservedAcrossMetaRewrite(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	childID, err := agent.ForkSession(stateDir, parentID, 3, "second task, table-driven", "before TDD")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	rewritten := restoreBranch(t, stateDir, loadMeta(t, stateDir, childID)).Meta()
	if rewritten.ParentSessionID != parentID {
		t.Errorf("rewritten ParentSessionID: got %q, want %q", rewritten.ParentSessionID, parentID)
	}
	if rewritten.DivergenceTurn != 3 {
		t.Errorf("rewritten DivergenceTurn: got %d, want 3", rewritten.DivergenceTurn)
	}
	if rewritten.IsSubagent {
		t.Error("rewritten IsSubagent: got true, want false for fork child")
	}
}

func TestForkSession_ParentForkLabelPreservedAcrossMetaRewrite(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)
	if _, err := agent.ForkSession(stateDir, parentID, 3, "second task, table-driven", "before TDD"); err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	rewritten := restoreBranch(t, stateDir, loadMeta(t, stateDir, parentID)).Meta()
	if rewritten.ForkLabel != "before TDD" {
		t.Errorf("rewritten ForkLabel: got %q, want %q", rewritten.ForkLabel, "before TDD")
	}
}

// TestAsideSession_ChildRestoresAsSideThread proves the aside child is a
// resumable session whose lineage survives the restore+meta-rewrite cycle,
// i.e. it stays addressable as a child of the main session in the tree.
func TestAsideSession_ChildRestoresAsSideThread(t *testing.T) {
	t.Parallel()
	// The fixture parent runs --sandbox workspace-write; restoring the child
	// enforces it, which requires a real sandbox backend (bubblewrap on
	// Linux). CI runners without one refuse fail-closed — skip there, the
	// config-inheritance assertion itself is host-independent and covered by
	// TestAsideSession_CopiesFullTranscriptAtTip.
	if !sandbox.Prober(sandbox.RealProber{}).Probe().BwrapCapable && runtime.GOOS == "linux" {
		sandboxtest.SkipWithoutBwrap(t, "no sandbox backend on this host (bubblewrap unavailable)")
	}
	stateDir, parentID := buildAsideParentSession(t)

	childID, err := agent.AsideSession(stateDir, parentID)
	if err != nil {
		t.Fatalf("AsideSession: %v", err)
	}
	rewritten := restoreBranch(t, stateDir, loadMeta(t, stateDir, childID)).Meta()
	if rewritten.ParentSessionID != parentID {
		t.Errorf("rewritten ParentSessionID: got %q, want %q", rewritten.ParentSessionID, parentID)
	}
	if rewritten.DivergenceTurn != 5 {
		t.Errorf("rewritten DivergenceTurn: got %d, want 5", rewritten.DivergenceTurn)
	}
	if rewritten.Config.Sandbox != "workspace-write" {
		t.Errorf("rewritten sandbox mode: got %q, want inherited %q", rewritten.Config.Sandbox, "workspace-write")
	}
}

// A fork child copies turns named turn_m1..turn_m<N>; its own client turns
// must be named above them, or a new turn would reuse a copied turn's ID.
func TestAForkChildNamesItsTurnsAboveTheOnesItCopies(t *testing.T) {
	stateDir := t.TempDir()
	parent := newParent(t, agent.SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1})
	var names []string
	for _, id := range []string{"first", "second"} {
		names = append(names, startClientTurn(t, parent, id, appwire.InputItem{Type: "text", Text: id}))
	}
	if names[1] != "turn_m2" {
		t.Fatalf("parent turns = %v", names)
	}
	if _, err := parent.ProcessInput(context.Background(), "after", nil); err != nil {
		t.Fatal(err)
	}
	divergence := userInputPosition(t, storedTranscript(t, stateDir, parent.ID()).Entries, "after")
	childID, err := agent.ForkSession(stateDir, parent.ID(), divergence, "edited", "")
	if err != nil {
		t.Fatal(err)
	}
	parent.Close()
	child := restoreBranch(t, stateDir, loadMeta(t, stateDir, childID))
	if got := startClientTurn(t, child, "in the child", appwire.InputItem{Type: "text", Text: "in the child"}); got != "turn_m3" {
		t.Fatalf("the child's first client turn is %q, want turn_m3", got)
	}
}

func TestForkCopiesKeepTheParentsIdentity(t *testing.T) {
	stateDir := t.TempDir()
	s := newParent(t, agent.SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1})
	if _, err := s.ProcessInput(context.Background(), "first", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProcessInput(context.Background(), "second", nil); err != nil {
		t.Fatal(err)
	}
	parent := storedTranscript(t, stateDir, s.ID()).Entries
	divergence := userInputPosition(t, parent, "second")
	childID, err := agent.ForkSession(stateDir, s.ID(), divergence, "edited second", "")
	if err != nil {
		t.Fatal(err)
	}
	child := storedTranscript(t, stateDir, childID).Entries
	for i := range divergence - 1 {
		if child[i].Turn.TurnID != parent[i].Turn.TurnID || child[i].Turn.TurnKind != parent[i].Turn.TurnKind || child[i].Turn.Format != parent[i].Turn.Format {
			t.Fatalf("copied entry %d identity = (%q, %q), parent (%q, %q)", i, child[i].Turn.TurnID, child[i].Turn.TurnKind, parent[i].Turn.TurnID, parent[i].Turn.TurnKind)
		}
	}
	edited := child[len(child)-1].Turn
	if edited.Message.Text() != "edited second" || edited.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("edited entry = %+v", edited)
	}
	if _, err := os.Stat(s.TranscriptPath()); err != nil {
		t.Fatal(err)
	}
}
