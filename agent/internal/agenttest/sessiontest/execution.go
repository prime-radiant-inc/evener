package sessiontest

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// EntriesByTurn groups a transcript's entries by TurnID, in first-seen order.
func EntriesByTurn(entries []schema.Turn) (order []string, byTurn map[string][]schema.Turn) {
	byTurn = map[string][]schema.Turn{}
	for _, entry := range entries {
		if _, seen := byTurn[entry.TurnID]; !seen {
			order = append(order, entry.TurnID)
		}
		byTurn[entry.TurnID] = append(byTurn[entry.TurnID], entry)
	}
	return order, byTurn
}

// RequireExecution checks one execution turn's span: it opens with its
// TurnKind and ends with exactly one completion of status.
func RequireExecution(t *testing.T, span []schema.Turn, status schema.TurnCompletionStatus) {
	t.Helper()
	if len(span) < 2 {
		t.Fatalf("execution span = %d entries, want at least two", len(span))
	}
	if span[0].TurnKind != schema.TurnSpanExecution {
		t.Fatalf("execution span = %d entries, first TurnKind %q", len(span), span[0].TurnKind)
	}
	for i, entry := range span[1:] {
		if entry.TurnKind != "" {
			t.Fatalf("entry %d of the span restamps TurnKind %q", i+1, entry.TurnKind)
		}
	}
	last := span[len(span)-1]
	if last.Kind != schema.TurnCompletion || last.Completion == nil || last.Completion.Status != status {
		t.Fatalf("span ends with %s %+v, want a %s completion", last.Kind, last.Completion, status)
	}
	if last.Completion.DurationMS < 0 || last.Completion.CompletedAt.IsZero() {
		t.Fatalf("completion timing = %+v", last.Completion)
	}
	for _, entry := range span[:len(span)-1] {
		if entry.Kind == schema.TurnCompletion {
			t.Fatal("a completion before the end of the span")
		}
	}
}

// AssistantEntries selects the recorded assistant turns in transcript order.
func AssistantEntries(turns []schema.Turn) []schema.Turn {
	var out []schema.Turn
	for _, turn := range turns {
		if turn.Kind == schema.TurnAssistant {
			out = append(out, turn)
		}
	}
	return out
}

// RequireDistinctRoundIDs checks the count and identity of recorded rounds.
func RequireDistinctRoundIDs(t *testing.T, assistants []schema.Turn, want int) {
	t.Helper()
	if len(assistants) != want {
		t.Fatalf("%d assistant entries, want %d", len(assistants), want)
	}
	seen := map[string]bool{}
	for _, a := range assistants {
		if !strings.HasPrefix(a.RoundID, "r_") || seen[a.RoundID] {
			t.Fatalf("assistant round ids %q are not distinct r_ ids", a.RoundID)
		}
		seen[a.RoundID] = true
	}
}
