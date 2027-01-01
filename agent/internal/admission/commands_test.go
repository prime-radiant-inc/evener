package admission

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestReservedClientMutationTurns(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		snap := &mutationstore.Snapshot{}
		if n := ReservedTurns(snap); n != 0 {
			t.Fatalf("expected 0, got %d", n)
		}
	})
	t.Run("with reservations", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			BudgetReservations: map[string]mutationstore.BudgetReservation{
				"cm_1": {Slots: 2},
				"cm_2": {Slots: 3},
			},
		}
		if n := ReservedTurns(snap); n != 5 {
			t.Fatalf("expected 5, got %d", n)
		}
	})
}

func TestClaimQueueHeadActivatesOnlyWhenStartingATurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		activate bool
		wantID   string
	}{
		{"dequeue", false, ""},
		{"start", true, appwire.ClientMutationTurnID(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &mutationstore.Snapshot{
				InputQueue:        []mutationstore.QueueEntry{{ClientMutationID: "queued"}},
				Journal:           map[string]mutationstore.Record{"queued": {ClientMutationID: "queued"}},
				PendingExecutions: make(map[string]appwire.PendingMutation),
			}
			_, record, ok := ClaimQueueHead(snap, tc.activate)
			if !ok || record.StableTurnID != tc.wantID || snap.ActiveTurnID != tc.wantID {
				t.Fatalf("claimed=%v stable=%q active=%q, want %q", ok, record.StableTurnID, snap.ActiveTurnID, tc.wantID)
			}
		})
	}
}

func TestClientMutationQueueIDs(t *testing.T) {
	t.Parallel()
	t.Run("empty", func(t *testing.T) {
		ids := queueIDs(nil)
		if len(ids) != 0 {
			t.Fatalf("expected 0 ids")
		}
	})
	t.Run("with entries", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{ID: "q_1"},
			{ID: "q_2"},
			{ID: "q_3"},
		}
		ids := queueIDs(entries)
		if len(ids) != 3 {
			t.Fatalf("expected 3 ids, got %d", len(ids))
		}
		if ids[0] != "q_1" || ids[1] != "q_2" || ids[2] != "q_3" {
			t.Fatalf("ids = %v", ids)
		}
	})
}

func TestTakeClientMutationQueueEntries(t *testing.T) {
	t.Parallel()
	queue := []mutationstore.QueueEntry{
		{ID: "q_1"},
		{ID: "q_2"},
		{ID: "q_3"},
	}
	ids := func(entries []mutationstore.QueueEntry) []string {
		out := []string{}
		for _, entry := range entries {
			out = append(out, entry.ID)
		}
		return out
	}
	for name, tc := range map[string]struct {
		queue               []mutationstore.QueueEntry
		take                []string
		selected, remaining []string
	}{
		"all":              {queue, []string{"q_1", "q_2", "q_3"}, []string{"q_1", "q_2", "q_3"}, []string{}},
		"some":             {queue, []string{"q_3", "q_1"}, []string{"q_1", "q_3"}, []string{"q_2"}},
		"one that is gone": {queue, []string{"q_1", "q_999"}, []string{"q_1"}, []string{"q_2", "q_3"}},
		"none":             {queue, nil, []string{}, []string{"q_1", "q_2", "q_3"}},
		"an empty queue":   {nil, []string{"q_1"}, []string{}, []string{}},
	} {
		t.Run(name, func(t *testing.T) {
			selected, remaining := takeQueueEntries(tc.queue, tc.take)
			if got := ids(selected); !slices.Equal(got, tc.selected) {
				t.Errorf("selected = %q, want %q", got, tc.selected)
			}
			if got := ids(remaining); !slices.Equal(got, tc.remaining) {
				t.Errorf("remaining = %q, want %q", got, tc.remaining)
			}
		})
	}
}

func TestReserveClientMutationTurnID(t *testing.T) {
	t.Parallel()
	snap := &mutationstore.Snapshot{NextTurnSequence: 5}
	record := &mutationstore.Record{ClientMutationID: "cm_1"}
	ReserveTurnID(snap, record)
	if snap.NextTurnSequence != 6 {
		t.Fatalf("NextTurnSequence = %d, want 6", snap.NextTurnSequence)
	}
	if record.StableTurnID == "" {
		t.Fatalf("expected StableTurnID to be set")
	}
}

func TestAddPendingSteering(t *testing.T) {
	t.Parallel()
	snap := &mutationstore.Snapshot{
		PendingExecutions: map[string]appwire.PendingMutation{},
	}
	record := &mutationstore.Record{
		ClientMutationID: "cm_1",
		Method:           mutationstore.MethodSteer,
		StableTurnID:     "turn_1",
	}
	input := []appwire.InputItem{{Type: "text", Text: "steer msg"}}
	AddPendingSteering(snap, record, input)
	pending, ok := snap.PendingExecutions["cm_1"]
	if !ok {
		t.Fatalf("expected pending execution to be added")
	}
	if pending.Method != mutationstore.MethodSteer {
		t.Fatalf("method = %q", pending.Method)
	}
	if pending.ExecutionState != "accepted" {
		t.Fatalf("executionState = %q", pending.ExecutionState)
	}
	if pending.TurnID != "turn_1" {
		t.Fatalf("turnID = %q", pending.TurnID)
	}
	if len(pending.Input) != 1 || pending.Input[0].Text != "steer msg" {
		t.Fatalf("input = %v", pending.Input)
	}
	if len(snap.SteeringOrder) != 1 || snap.SteeringOrder[0] != "cm_1" {
		t.Fatalf("steeringOrder = %v", snap.SteeringOrder)
	}
}

// TestClientMutation_ReservedTurnIDsCannotNameATranscriptEntry (kata rk09)
// pins the property that keeps a reserved user-turn id out of somebody else's
// turn: it must not be an id the transcript's own entry-index numbering can
// produce.
//
// internal/apptranscript numbers a persisted turn by its ENTRY INDEX
// ("turn_<index>"), and a session accumulates entries several times faster
// than it accumulates client mutations — one user reply is one mutation but
// three to five entries (the input, each model round, tool results). So a
// reservation minted off the mutation counter always names a LOW number, and
// once a restart reseeds the served snapshot from the transcript every low
// number is already taken by an unrelated early entry. The reply's turn then
// merges into that entry's turn, taking the whole agent response with it.
//
// Fencing this counter the way internal/appprojector fences its own
// (SeedPersistedTurns, kata eptj) does not work here: the entry index
// outgrows the mutation counter, so a fenced reservation falls behind and
// collides again within a few turns. The two namespaces have to be disjoint
// by construction.
func TestClientMutation_ReservedTurnIDsCannotNameATranscriptEntry(t *testing.T) {
	t.Parallel()
	// A long session: far more persisted entries than client mutations, which
	// is the ordinary shape (and the one the collision needs).
	const transcriptEntries = 500
	entryForID := map[string]int{}
	for entryIndex := 1; entryIndex <= transcriptEntries; entryIndex++ {
		entryForID[fmt.Sprintf("turn_%d", entryIndex)] = entryIndex
	}

	snapshot := &mutationstore.Snapshot{}
	for range 100 {
		record := &mutationstore.Record{}
		ReserveTurnID(snapshot, record)
		if entryIndex, collides := entryForID[record.StableTurnID]; collides {
			t.Fatalf("reservation %d minted turn id %q, which transcript entry %d already carries — the reply merges into that entry's turn after any restart",
				snapshot.NextTurnSequence, record.StableTurnID, entryIndex)
		}
		if record.StableTurnID == appwire.SystemPreludeTurnID {
			t.Fatalf("reservation %d minted the synthetic prelude id %q", snapshot.NextTurnSequence, record.StableTurnID)
		}
	}
}

func TestAskFenceCaptureUnionUsesCompositeAndLegacyMaximum(t *testing.T) {
	t.Parallel()
	q1 := appwire.PendingAskCall{TurnID: "same-turn", CallID: "one"}
	q2 := appwire.PendingAskCall{TurnID: "same-turn", CallID: "two"}
	snapshot := mutationstore.Snapshot{Journal: map[string]mutationstore.Record{
		"a": {Preconditions: mutationstore.Preconditions{AskCaptures: []mutationstore.AskCapture{{BootGeneration: "1", Revision: 4, Resolution: schema.AskResolution{Calls: []appwire.PendingAskCall{q1}, LegacyCount: 3}}}}},
		"b": {Preconditions: mutationstore.Preconditions{AskCaptures: []mutationstore.AskCapture{{BootGeneration: "2", Revision: 1, Resolution: schema.AskResolution{Calls: []appwire.PendingAskCall{q1, q2}, LegacyCount: 2}}}}},
	}}
	var record mutationstore.Record
	carryAskCaptures(&snapshot, &record, []mutationstore.QueueEntry{{ClientMutationID: "a"}, {ClientMutationID: "b"}}, false)
	resolution := record.Preconditions.AskResolution()
	if resolution == nil || resolution.LegacyCount != 3 || !reflect.DeepEqual(resolution.Calls, []appwire.PendingAskCall{q1, q2}) {
		t.Fatalf("union=%+v", resolution)
	}
	record.Preconditions.AskCaptures[0].Resolution.Calls[0].CallID = "copy-mutated"
	if snapshot.Journal["a"].Preconditions.AskCaptures[0].Resolution.Calls[0] != q1 {
		t.Fatal("transformation aliases source capture")
	}
}

func TestReturnClaimedStartRestoresSlotWithoutReprojecting(t *testing.T) {
	t.Parallel()
	const id = "start"
	pending := appwire.PendingMutation{Method: mutationstore.MethodStart, ExecutionState: "claimed", TurnID: "turn_m8"}
	record := mutationstore.Record{Method: pending.Method, ExecutionState: "claimed", StableTurnID: pending.TurnID}
	snapshot := &mutationstore.Snapshot{
		ActiveTurnID: pending.TurnID, AcceptedTurns: 2, QueueRevision: 9,
		Journal:            map[string]mutationstore.Record{id: record},
		PendingExecutions:  map[string]appwire.PendingMutation{id: pending},
		BudgetReservations: map[string]mutationstore.BudgetReservation{},
	}
	ReturnClaimedStart(snapshot, id, pending, &record)
	if got := snapshot.Journal[id]; got.ExecutionState != "accepted" || got.ProjectionState != "" {
		t.Fatalf("returned record: %+v", got)
	}
	if got := snapshot.PendingExecutions[id]; got.ExecutionState != "accepted" || got.ProjectionState != "" {
		t.Fatalf("returned pending: %+v", got)
	}
	if snapshot.AcceptedTurns != 1 || snapshot.BudgetReservations[id] != (mutationstore.BudgetReservation{TurnID: pending.TurnID, Slots: 1}) || snapshot.QueueRevision != 9 || snapshot.ActiveTurnID != pending.TurnID {
		t.Fatalf("returned snapshot: %+v", snapshot)
	}
}

func TestAppendSelectedCommands(t *testing.T) {
	t.Parallel()
	const (
		firstBody  = "BODY_FIRST"
		secondBody = "BODY_SECOND"
	)
	for _, tc := range []struct {
		name    string
		message llm.Message
		input   *schema.CommandInputRecord
		bodies  []string
		want    []llm.ContentPart
	}{
		{
			name: "nil input leaves message and flags unchanged",
			message: llm.Message{
				Role:       llm.RoleUser,
				Name:       "sender",
				ToolCallID: "call-7",
				Content:    []llm.ContentPart{{Kind: llm.ContentText, Text: "original", Machinery: true, Phase: "commentary"}},
			},
			bodies: []string{firstBody},
			want:   []llm.ContentPart{{Kind: llm.ContentText, Text: "original", Machinery: true, Phase: "commentary"}},
		},
		{
			name: "bodies append in payload order after existing content",
			message: llm.Message{
				Role:       llm.RoleUser,
				Name:       "sender",
				ToolCallID: "call-7",
				Content: []llm.ContentPart{
					{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "opaque-image", Detail: "low"}, Machinery: true},
					{Kind: llm.ContentText, Text: "original", Machinery: true},
				},
			},
			input:  &schema.CommandInputRecord{OriginalText: "original", Names: []string{"alpha", "beta"}},
			bodies: []string{firstBody, "  " + secondBody + "  "},
			want: []llm.ContentPart{
				{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "opaque-image", Detail: "low"}, Machinery: true},
				{Kind: llm.ContentText, Text: "original", Machinery: true},
				{Kind: llm.ContentText, Text: "\n\n" + firstBody},
				{Kind: llm.ContentText, Text: "\n\n  " + secondBody + "  "},
			},
		},
		{
			name: "whitespace-only bodies fall back after existing content",
			message: llm.Message{
				Role: llm.RoleUser,
				Content: []llm.ContentPart{
					{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "opaque-image"}},
					{Kind: llm.ContentText, Text: " \t\n"},
				},
			},
			input:  &schema.CommandInputRecord{OriginalText: " \t\n", Names: []string{"alpha", "beta"}},
			bodies: []string{"", " \t\n"},
			want: []llm.ContentPart{
				{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "opaque-image"}},
				{Kind: llm.ContentText, Text: " \t\n"},
				{Kind: llm.ContentText, Text: "[command selection: alpha, beta]"},
			},
		},
		{
			name:    "selection-only input with nil bodies gets fallback",
			message: llm.Message{Role: llm.RoleUser},
			input:   &schema.CommandInputRecord{Names: []string{"alpha", "alpha", "beta"}},
			bodies:  nil,
			want:    []llm.ContentPart{{Kind: llm.ContentText, Text: "[command selection: alpha, alpha, beta]"}},
		},
		{
			name:    "non-whitespace body suppresses fallback for empty original text",
			message: llm.Message{Role: llm.RoleUser},
			input:   &schema.CommandInputRecord{Names: []string{"alpha", "beta"}},
			bodies:  []string{firstBody},
			want:    []llm.ContentPart{{Kind: llm.ContentText, Text: "\n\n" + firstBody}},
		},
		{
			name:    "empty names record produces empty selection marker",
			message: llm.Message{Role: llm.RoleUser},
			input:   &schema.CommandInputRecord{},
			bodies:  []string{" \t"},
			want:    []llm.ContentPart{{Kind: llm.ContentText, Text: "[command selection: ]"}},
		},
		{
			name: "non-whitespace original text without bodies keeps message",
			message: llm.Message{
				Role:    llm.RoleUser,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "  original  "}},
			},
			input:  &schema.CommandInputRecord{OriginalText: "  original  ", Names: []string{"alpha"}},
			bodies: nil,
			want:   []llm.ContentPart{{Kind: llm.ContentText, Text: "  original  "}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := AppendSelectedCommands(tc.message, tc.input, tc.bodies)
			want := tc.message
			want.Content = tc.want
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("AppendSelectedCommands = %+v, want %+v", got, want)
			}
		})
	}
}
