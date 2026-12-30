package agent

import (
	"encoding/json"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript/transcripttest"
)

func TestExpandHistoryPassesOverTranscriptOnlyEntries(t *testing.T) {
	plain := ResumeHistory(transcripttest.Entries(schematest.TurnsWithOrphanedCall()))
	want := replay.Expand(plain, replay.Scope{})
	if got := replay.Expand(schematest.InterleaveTranscriptOnly(plain), replay.Scope{}); !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Fatalf("wire messages differ:\n got %s\nwant %s", gotJSON, wantJSON)
	}
}
