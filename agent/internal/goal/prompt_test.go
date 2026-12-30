package goal

import (
	"strings"
	"testing"
	"time"
)

func TestRenderPrompt(t *testing.T) {
	out := Render("fix <bug> & ship")

	// The objective must be XML-escaped *inside* the <objective>...</objective> tags.
	if !strings.Contains(out, "<objective>fix &lt;bug&gt; &amp; ship</objective>") {
		t.Fatal("objective must be XML-escaped inside <objective>...</objective> tags")
	}

	// Structural headings and tool tokens must be present without pinning
	// human-readable prose wording.
	sections := []string{
		"How this loop ends:",
		"Continuation behavior:",
		"Work from evidence:",
		"Progress visibility:",
		"Fidelity:",
		"Completion audit:",
		"update_goal",
	}
	for _, s := range sections {
		if !strings.Contains(out, s) {
			t.Fatalf("prompt missing structural token %q", s)
		}
	}

	// Completion audit must appear exactly once (not duplicated).
	if count := strings.Count(out, "Completion audit:"); count != 1 {
		t.Fatalf("expected 'Completion audit:' exactly once, got %d", count)
	}

	// The <objective> placeholder must be replaced (no literal {{objective}}).
	if strings.Contains(out, "{{objective}}") {
		t.Fatal("rendered prompt still contains unreplaced {{objective}} placeholder")
	}
}

// TestGoalCompactionSteering covers the helper directly: it returns the rendered
// objective for an active goal, and nil for no-goal and terminal-goal states.
func TestGoalCompactionSteering(t *testing.T) {
	t.Parallel()
	store := NewStore()

	if msgs := store.CompactionSteering(); msgs != nil {
		t.Fatalf("no goal: want nil, got %v", msgs)
	}

	store.Set("STEERMARKER objective", time.Now())
	msgs := store.CompactionSteering()
	if len(msgs) != 1 || msgs[0] != Render("STEERMARKER objective") {
		t.Fatalf("active goal: want one rendered-objective message, got %v", msgs)
	}

	if !store.SetTerminal(StatusBlocked, "stuck", time.Now()) {
		t.Fatal("precondition: SetTerminal(blocked) should succeed")
	}
	if msgs := store.CompactionSteering(); msgs != nil {
		t.Fatalf("terminal goal: want nil, got %v", msgs)
	}
}

// Only an active goal continues: with no goal or a blocked one, no
// continuation is offered, and an active goal's continuation carries its
// objective.
func TestCurrentGoalContinuationNeedsAnActiveGoal(t *testing.T) {
	t.Parallel()
	store := NewStore()
	if _, ok := store.CurrentContinuation(); ok {
		t.Fatal("a session with no goal offered a continuation")
	}
	store.Set("ship the release", time.Unix(1, 0))
	text, ok := store.CurrentContinuation()
	if !ok || !strings.Contains(text, "ship the release") {
		t.Fatalf("continuation = %q, %v, want one that carries the objective", text, ok)
	}
	store.SetTerminal(StatusBlocked, "stopped", time.Unix(2, 0))
	if _, ok := store.CurrentContinuation(); ok {
		t.Fatal("a blocked goal offered a continuation")
	}
}
