package apptranscript

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// recordedProjection captures the turnID argument an EntryProjector received
// for each entry, in entry order, so a test can assert which logical-turn id
// each entry was projected under — independent of the post-hoc override in
// groupedAppTurnProjection (items[j].TurnID = group.turnID) that masks the
// argument the projector actually saw.
type recordedProjection struct {
	turnIDs      []string
	entryIndexes []int
	kinds        []schema.TurnKind
}

// recordingProjector returns an EntryProjector that records the turnID and entry
// index arguments it is invoked with for each entry, in call order, and emits no
// items (the recorded arguments are the whole point; items would only be
// overwritten after the fact by groupedAppTurnProjection anyway).
func recordingProjector(rec *recordedProjection) EntryProjector {
	return func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		rec.turnIDs = append(rec.turnIDs, turnID)
		rec.entryIndexes = append(rec.entryIndexes, turnIndex)
		rec.kinds = append(rec.kinds, turn.Kind)
		return nil
	}
}

func steeringOpenerEntries(steering schema.Turn) []transcript.Entry {
	return []transcript.Entry{
		{Kind: "entry", Seq: 1, Turn: schema.Turn{
			Kind: schema.TurnUserInput, StableTurnID: "turn_user", Message: llm.User("first"),
		}},
		{Kind: "entry", Seq: 2, Turn: schema.Turn{
			Kind: schema.TurnAssistant, StableTurnID: "turn_a1",
			Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "reply"}}},
		}},
		{Kind: "entry", Seq: 3, Turn: steering},
	}
}

func TestProjectorSeesSteeringOpenerTurnID(t *testing.T) {
	for _, tc := range []struct {
		name       string
		steering   schema.Turn
		wantTurnID string
	}{
		{
			name: "owner_opener",
			steering: schema.Turn{
				Kind: schema.TurnSteering, StableTurnID: "mutation_s1", OwningTurnID: "turn_other",
				Message: llm.User("steer to other"),
			},
			wantTurnID: "turn_other",
		},
		{
			name: "goal_opener",
			steering: schema.Turn{
				Kind: schema.TurnSteering, StableTurnID: "turn_goal",
				GoalContinuation: &schema.GoalContinuationInfo{Text: "goal notice"},
				Message:          llm.User("goal continue"),
			},
			wantTurnID: "turn_goal",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := steeringOpenerEntries(tc.steering)
			var rec recordedProjection
			if _, err := itemTurnsFromEntries(transcript.Header{}, entries, recordingProjector(&rec)); err != nil {
				t.Fatalf("itemTurnsFromEntries: %v", err)
			}
			if len(rec.turnIDs) != len(entries) {
				t.Fatalf("projector invoked %d times, want %d; turnIDs=%v", len(rec.turnIDs), len(entries), rec.turnIDs)
			}
			const steeringEntryIdx = 2 // 0-based: entries[2]
			if got := rec.turnIDs[steeringEntryIdx]; got != tc.wantTurnID {
				t.Fatalf("steering opener projected under turnID %q, want %q (the group it opens); recorded turnIDs=%v", got, tc.wantTurnID, rec.turnIDs)
			}
			if len(rec.entryIndexes) != len(entries) {
				t.Fatalf("projector received %d entry indexes, want %d: %v", len(rec.entryIndexes), len(entries), rec.entryIndexes)
			}
			for i, got := range rec.entryIndexes {
				if want := i + 1; got != want {
					t.Fatalf("projector entry %d received physical entry index %d, want %d; recorded indexes=%v", i, got, want, rec.entryIndexes)
				}
			}
		})
	}
}
