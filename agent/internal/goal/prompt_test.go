package goal

import (
	"strings"
	"testing"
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
