package schema

import "testing"

func TestOnlySummariesAndCheckpointsAreCompactions(t *testing.T) {
	t.Parallel()
	for kind, want := range map[TurnKind]bool{
		TurnSummary:     true,
		TurnCheckpoint:  true,
		TurnUserInput:   false,
		TurnAssistant:   false,
		TurnToolResults: false,
		TurnSteering:    false,
	} {
		if got := kind.IsCompaction(); got != want {
			t.Errorf("%s.IsCompaction() = %v, want %v", kind, got, want)
		}
	}
}
