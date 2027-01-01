package turn

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestTurnBudgetWarningSelection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		maxTurns int
		turns    int
		child    bool
		wantOK   bool
		wantText string
	}{
		{"unlimited budget never warns", 0, 8, false, false, ""},
		{"negative budget never warns", -1, 8, true, false, ""},
		{"six turns remaining waits", 7, 1, false, false, ""},
		{"five turns remaining warns root", 7, 2, false, true, rootTurnBudgetWarning},
		{"five turns remaining warns child", 7, 2, true, true, childTurnBudgetWarning},
		{"zero turns remaining warns root", 5, 5, false, true, rootTurnBudgetWarning},
		{"past the limit still warns child", 5, 6, true, true, childTurnBudgetWarning},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text, ok := TurnBudgetWarning(tc.maxTurns, tc.turns, tc.child)
			if ok != tc.wantOK || text != tc.wantText {
				t.Fatalf(
					"TurnBudgetWarning(%d, %d, %t) = %q, %t; want %q, %t",
					tc.maxTurns, tc.turns, tc.child, text, ok, tc.wantText, tc.wantOK,
				)
			}
			if !tc.wantOK {
				return
			}
			other := rootTurnBudgetWarning
			if !tc.child {
				other = childTurnBudgetWarning
			}
			if text == other {
				t.Fatalf("TurnBudgetWarning(%d, %d, %t) selected the other role's warning", tc.maxTurns, tc.turns, tc.child)
			}
		})
	}
}

func TestTurnBudgetWarningInHistory(t *testing.T) {
	t.Parallel()
	steering := func(text string) schema.Turn {
		return schema.Turn{Kind: schema.TurnSteering, Message: llm.User(text)}
	}
	tests := []struct {
		name    string
		history []schema.Turn
		want    bool
	}{
		{"empty history", nil, false},
		{"unrelated steering", []schema.Turn{steering("continue the task")}, false},
		{"root warning steering", []schema.Turn{steering(rootTurnBudgetWarning)}, true},
		{"child warning steering", []schema.Turn{steering(childTurnBudgetWarning)}, true},
		{
			"warning text outside steering",
			[]schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User(rootTurnBudgetWarning)}},
			false,
		},
		{
			"warning among other steering",
			[]schema.Turn{steering("continue the task"), steering(childTurnBudgetWarning)},
			true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := TurnBudgetWarningInHistory(tc.history); got != tc.want {
				t.Fatalf("TurnBudgetWarningInHistory(%+v) = %t, want %t", tc.history, got, tc.want)
			}
		})
	}
}
