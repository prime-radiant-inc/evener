package replay

import (
	"slices"

	"primeradiant.com/evener/agent/schema"
)

// LatestContextBoundaryIndex returns the index of the most recent checkpoint or
// summary turn in history, or -1 when history holds none.
func LatestContextBoundaryIndex(history []schema.Turn) int {
	for i := range slices.Backward(history) {
		switch history[i].Kind {
		case schema.TurnCheckpoint, schema.TurnSummary:
			return i
		}
	}
	return -1
}
