package agent

import (
	"encoding/json"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
)

// In-memory history never holds transcript-only entries (resume and every
// writer keep them out). These are the three switches that would send a
// stray one to the model, so each must pass over one exactly as if it were
// not there.

func TestOrphanRepairPassesOverTranscriptOnlyEntries(t *testing.T) {
	plain := transcriptOnlyFixtureTurns()
	_, plainRepairs, plainAt := repairOrphanedToolResultsIndexed(plain)
	repaired, repairs, _ := repairOrphanedToolResultsIndexed(schematest.InterleaveTranscriptOnly(plain))
	if repairs != plainRepairs || len(plainAt) != 1 {
		t.Fatalf("repairs = %d, plain %d (plain insertions %v)", repairs, plainRepairs, plainAt)
	}
	var kept []schema.Turn
	for _, turn := range repaired {
		if !turn.Kind.TranscriptOnly() {
			kept = append(kept, turn)
		}
	}
	plainRepaired, _, _ := repairOrphanedToolResultsIndexed(plain)
	if len(kept) != len(plainRepaired) {
		t.Fatalf("repaired history has %d model turns, plain %d", len(kept), len(plainRepaired))
	}
	for i := range kept {
		if kept[i].Kind != plainRepaired[i].Kind || !reflect.DeepEqual(kept[i].Message, plainRepaired[i].Message) {
			t.Fatalf("turn %d = %s %+v, plain %s %+v", i, kept[i].Kind, kept[i].Message, plainRepaired[i].Kind, plainRepaired[i].Message)
		}
	}
}

func TestExpandHistoryPassesOverTranscriptOnlyEntries(t *testing.T) {
	plain, _, _ := repairOrphanedToolResultsIndexed(transcriptOnlyFixtureTurns())
	want := replay.Expand(plain, replay.Scope{})
	if got := replay.Expand(schematest.InterleaveTranscriptOnly(plain), replay.Scope{}); !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("wire messages differ:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}
