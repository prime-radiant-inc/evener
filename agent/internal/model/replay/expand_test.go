package replay

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Compaction checkpoints and summaries are user-role messages the model sees
// in place, in order; the harness context before them is unchanged.
func TestExpandHistoryKeepsCompactionTurnsInOrder(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")),
		schema.NewTurn(schema.TurnSummary, llm.User("summary")),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	got := Expand(turns, Scope{})
	if len(got) != 3 || got[0].Text() != "checkpoint" || got[1].Text() != "summary" || got[2].Text() != "next" {
		t.Fatalf("expanded history = %#v, want checkpoint, summary, next in order", got)
	}
}
