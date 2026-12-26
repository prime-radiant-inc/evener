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

// TestFileProjectionReproducesLiveLogicalTurnKeys is the differential oracle
// for F3: the file projection of a persisted logical turn must yield the same
// turn id, entry ordinal, and item ordinals the live snapshot would have
// allocated for the same items.
//
// Live allocation (appTurnSnapshot semantics, reproduced from the projector's
// notification stream): each logical turn consumes one entry ordinal; items
// are numbered 0..n-1 in arrival order. With no prelude, turn 1 opens at entry
// ordinal 0 (user item 0, assistant item 1); turn 2 opens at entry ordinal 1
// (user item 0, merged tool item 1, final assistant item 2).
func TestFileProjectionReproducesLiveLogicalTurnKeys(t *testing.T) {
	path := writeEntries(t, logicalTurnFixture()...)

	turns := requireItemTurnsFromFile(t, path, testMaxLineBytes, sequentialTestProjector())

	// The persisted projection must group both logical turns under their
	// reserved openers' ids, not fall back to per-entry turn ids.
	gotIDs := turnIDs(turns)
	wantIDs := []string{"turn_m1", "turn_m2"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("file projection turn ids = %v, want the logical turns' ids %v", gotIDs, wantIDs)
	}

	if len(turns) != 2 {
		t.Fatalf("file projection produced %d turns, want 2 logical turns", len(turns))
	}

	// Turn 1: user at (0,0), assistant at (0,1).
	first := keysFor(turns[0])
	wantFirst := []string{itemKey("turn_m1", 0, 0), itemKey("turn_m1", 0, 1)}
	if !reflect.DeepEqual(first, wantFirst) {
		t.Fatalf("turn_m1 keys = %v, want %v", first, wantFirst)
	}

	// Turn 2: user at (1,0); the tool call and its result must merge into ONE
	// item at (1,1); the closing assistant message at (1,2).
	second := keysFor(turns[1])
	wantSecond := []string{itemKey("turn_m2", 1, 0), itemKey("turn_m2", 1, 1), itemKey("turn_m2", 1, 2)}
	if !reflect.DeepEqual(second, wantSecond) {
		t.Fatalf("turn_m2 keys = %v, want %v (tool call and result share one item)", second, wantSecond)
	}
}

// TestFileProjectionReproducesLiveLogicalTurnKeysWithoutStableIDs covers the
// daemon-minted namespace: a logical turn whose opener carries no StableTurnID
// still groups, and its turn id stays the opener's fallback id
// (turn_<opening entry index>), matching persistedTurnID's fallback rule.
func TestFileProjectionReproducesLiveLogicalTurnKeysWithoutStableIDs(t *testing.T) {
	path := writeEntries(t,
		userEntry(1, "first question"),
		assistantTextEntry(2, "first answer"),
		userEntry(3, "second question"),
		assistantTextEntry(4, "second answer"),
	)

	turns := requireItemTurnsFromFile(t, path, testMaxLineBytes, sequentialTestProjector())

	gotIDs := turnIDs(turns)
	wantIDs := []string{"turn_1", "turn_3"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("file projection turn ids = %v, want openers' fallback ids %v", gotIDs, wantIDs)
	}

	// One entry ordinal per logical turn: turn_1 at 0, turn_3 at 1.
	first := keysFor(turns[0])
	wantFirst := []string{itemKey("turn_1", 0, 0), itemKey("turn_1", 0, 1)}
	if !reflect.DeepEqual(first, wantFirst) {
		t.Fatalf("turn_1 keys = %v, want %v", first, wantFirst)
	}
	second := keysFor(turns[1])
	wantSecond := []string{itemKey("turn_3", 1, 0), itemKey("turn_3", 1, 1)}
	if !reflect.DeepEqual(second, wantSecond) {
		t.Fatalf("turn_3 keys = %v, want %v", second, wantSecond)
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
