package apptranscript

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/llm"
)

// itemKey builds the canonical transcript key the way production does, so the
// assertions spell out the turn id and ordinals while still pinning the exact
// wire key format.
func itemKey(turnID string, entry uint64, item uint32) string {
	return appitempaging.TranscriptItemKey(turnID, appwire.ThreadItemPosition{Entry: entry, Item: item})
}

// The logical-turn grouping contract: one live turn spans several transcript
// entries (a user input followed by assistant, tool-call, and tool-result
// entries), and the live snapshot allocates that turn ONE entry ordinal and
// items numbered across the whole turn. The file projection must reproduce
// those keys, or a live-rendered item vanishes on reload and the frontend --
// which reconciles by transcriptKey -- duplicates it (design: "Transcript key:
// stable item identity reproduced by live event projection and later file
// projection").
//
// The fixtures mirror what a session actually persists for logical turns
// opened by client-mutation user inputs (StableTurnID set on the user entry
// only): entries 1..2 for the first turn and 3..6 for the second, so the
// ordinal drift compounds exactly the way the second probe observed
// (entries-per-turn minus one per turn).

func logicalTurnFixture() []transcript.Entry {
	return []transcript.Entry{
		// Logical turn 1: reserved user input + assistant continuation.
		reservedUserEntry(1, "first question", "turn_m1"),
		assistantTextEntry(2, "first answer"),
		// Logical turn 2: reserved user input + tool call + result + assistant.
		reservedUserEntry(3, "second question", "turn_m2"),
		assistantToolCallEntry(4, "call_a", "read_file", `{"path":"a"}`),
		toolResultEntry(5, "call_a", "read_file", "line 1"),
		assistantTextEntry(6, "second answer"),
	}
}

// TestItemReadersGroupContinuationEntries pins the item-only projection
// contract in both file and already-decoded entry forms.
func TestItemReadersGroupContinuationEntries(t *testing.T) {
	entries := []transcript.Entry{
		userEntry(1, "question"),
		assistantTextEntry(2, "answer"),
	}
	path := writeEntries(t, entries...)

	fromFile := requireItemTurnsFromFile(t, path, testMaxLineBytes, sequentialTestProjector())
	fromEntries, err := itemTurnsFromEntries(transcript.Header{}, entries, sequentialTestProjector())
	if err != nil {
		t.Fatalf("itemTurnsFromEntries: %v", err)
	}
	for _, read := range []struct {
		name  string
		turns []appwire.Turn
	}{
		{name: "file", turns: fromFile},
		{name: "entries", turns: fromEntries},
	} {
		if got, want := turnIDs(read.turns), []string{"turn_1"}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s item turn ids = %v, want one logical turn %v", read.name, got, want)
		}
	}
}

func TestItemReadersHonorSteeringOwner(t *testing.T) {
	for name, owner := range map[string]string{"active": "turn_m10", "carrier": "turn_m11"} {
		entries := []transcript.Entry{
			{Kind: "entry", Seq: 1, Turn: schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("first"), StableTurnID: "turn_m10"}},
			{Kind: "entry", Seq: 2, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("answer")}},
			{Kind: "entry", Seq: 3, Turn: schema.Turn{Kind: schema.TurnSteering, Message: llm.User("steer"), StableTurnID: "mutation_m11", OwningTurnID: owner}},
			{Kind: "entry", Seq: 4, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("followup")}},
		}
		path := writeEntries(t, entries...)
		full := requireItemTurnsFromFile(t, path, testMaxLineBytes, sequentialTestProjector())
		wantIDs := []string{"turn_m10"}
		if name == "carrier" {
			wantIDs = []string{"turn_m10", owner}
		}
		if got := turnIDs(full); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("%s full IDs = %v, want %v", name, got, wantIDs)
		}
	}
}

func TestItemReadersStampInterruptedSteeringOnGroupedTurn(t *testing.T) {
	for _, failed := range []bool{false, true} {
		name := "interrupted"
		want := appwire.TurnStatusInterrupted
		if failed {
			name, want = "failed after interruption", appwire.TurnStatusFailed
		}
		t.Run(name, func(t *testing.T) {
			entries := []transcript.Entry{
				{Kind: "entry", Seq: 1, Turn: schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("input"), StableTurnID: "turn_m2"}},
				{Kind: "entry", Seq: 2, Turn: schema.Turn{Kind: schema.TurnSteering, Message: llm.User("interrupted"), SteeringKind: events.SteeringKindInterrupted}},
			}
			if failed {
				entries = append(entries, transcript.Entry{Kind: "entry", Seq: 3, Turn: schema.Turn{Kind: schema.TurnFailure, Error: &schema.TurnFailureInfo{Message: "provider failed"}}})
			}
			path := writeEntries(t, entries...)
			names := NewToolCallRegistry()
			full := requireItemTurnsFromFile(t, path, testMaxLineBytes, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
				items, _ := ProjectTurnParts(turnID, turnIndex, turn, names, nil, nil)
				return items
			})
			if len(full) != 1 || full[0].Status != want {
				t.Fatalf("turns = %+v, want one %s turn", full, want)
			}
			found := false
			for _, item := range full[0].Items {
				if item.SteeringKind == events.SteeringKindInterrupted {
					found = true
				}
			}
			if !found {
				t.Fatalf("lost interrupted steering item")
			}
		})
	}
}

func TestEmptyLogicalGroupReservesOrdinalInFullAndIndexedProjections(t *testing.T) {
	path := writeEntries(t,
		transcript.Entry{Kind: "entry", Seq: 1, Turn: schema.Turn{Kind: schema.TurnCheckpoint}},
		userEntry(2, "visible"),
	)

	full := requireItemTurnsFromFile(t, path, testMaxLineBytes, sequentialTestProjector())
	if len(full) != 1 || len(full[0].Items) != 1 {
		t.Fatalf("full projection = %+v, want one visible item after the empty group", full)
	}
	wantPosition := appwire.ThreadItemPosition{Entry: 1, Item: 0}
	wantKey := "apptranscript-item-v1:turn_2:1:0"
	if got := full[0].Items[0]; got.Position == nil || *got.Position != wantPosition || got.TranscriptKey != wantKey {
		t.Fatalf("full item identity = (position %+v, key %q), want (%+v, %q)", got.Position, got.TranscriptKey, wantPosition, wantKey)
	}
}

func keysFor(turn appwire.Turn) []string {
	keys := make([]string, 0, len(turn.Items))
	for _, item := range turn.Items {
		keys = append(keys, item.TranscriptKey)
	}
	return keys
}

func TestFileProjectionLogicalTurnKeys(t *testing.T) {
	for _, tc := range []struct {
		name     string
		entries  []transcript.Entry
		wantIDs  []string
		wantKeys [][]string
	}{
		{
			name:    "stable_ids",
			entries: logicalTurnFixture(),
			wantIDs: []string{"turn_m1", "turn_m2"},
			wantKeys: [][]string{
				{itemKey("turn_m1", 0, 0), itemKey("turn_m1", 0, 1)},
				{itemKey("turn_m2", 1, 0), itemKey("turn_m2", 1, 1), itemKey("turn_m2", 1, 2)},
			},
		},
		{
			name: "without_stable_ids",
			entries: []transcript.Entry{
				userEntry(1, "first question"),
				assistantTextEntry(2, "first answer"),
				userEntry(3, "second question"),
				assistantTextEntry(4, "second answer"),
			},
			wantIDs: []string{"turn_1", "turn_3"},
			wantKeys: [][]string{
				{itemKey("turn_1", 0, 0), itemKey("turn_1", 0, 1)},
				{itemKey("turn_3", 1, 0), itemKey("turn_3", 1, 1)},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeEntries(t, tc.entries...)
			turns := requireItemTurnsFromFile(t, path, testMaxLineBytes, sequentialTestProjector())
			if got := turnIDs(turns); !reflect.DeepEqual(got, tc.wantIDs) {
				t.Fatalf("file projection turn ids = %v, want %v", got, tc.wantIDs)
			}
			if len(turns) != len(tc.wantKeys) {
				t.Fatalf("file projection produced %d turns, want %d", len(turns), len(tc.wantKeys))
			}
			for i, turn := range turns {
				if got := keysFor(turn); !reflect.DeepEqual(got, tc.wantKeys[i]) {
					t.Fatalf("turn %d keys = %v, want %v", i, got, tc.wantKeys[i])
				}
			}
		})
	}
}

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

func TestTurnGrouperPlacesEntriesLikeTheAccumulator(t *testing.T) {
	user := schema.NewTurn(schema.TurnUserInput, llm.User("u"))
	assistant := schema.NewTurn(schema.TurnAssistant, llm.Assistant("a"))
	hook := schema.NewTurn(schema.TurnHookCompleted, llm.User("h"))
	owned := schema.NewTurn(schema.TurnSteering, llm.User("s"))
	owned.OwningTurnID = "turn_1"
	ownedByOpen := schema.NewTurn(schema.TurnSteering, llm.User("s"))
	ownedByOpen.OwningTurnID = "turn_m7"
	stable := schema.NewTurn(schema.TurnUserInput, llm.User("m"))
	stable.StableTurnID = "turn_m7"

	var g TurnGrouper
	steps := []struct {
		entry   schema.Turn
		wantID  string
		wantNew bool
	}{
		{assistant, "turn_1", true}, // a stray continuation opens its own group
		{user, "turn_2", true},
		{assistant, "turn_2", false},
		{owned, "turn_1", true}, // owner is not the open turn: a new group under the owner id
		{hook, "turn_5", true},  // standalone
		{assistant, "turn_6", true},
		{stable, "turn_m7", true},
		{ownedByOpen, "turn_m7", false},
	}
	for i, step := range steps {
		id, isNew := g.Place(&step.entry, i+1)
		if id != step.wantID || isNew != step.wantNew {
			t.Fatalf("entry %d: Place = (%q, %v), want (%q, %v)", i+1, id, isNew, step.wantID, step.wantNew)
		}
	}
}
