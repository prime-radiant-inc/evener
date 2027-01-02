package admission

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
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

func composeUTF16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func TestCombineClientMutationInputs(t *testing.T) {
	t.Parallel()
	t.Run("entries only", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "msg1"}}},
			{Input: []appwire.InputItem{{Type: "text", Text: "msg2"}}},
		}
		result, _ := combineClientMutationInputsWithFiles(entries, nil, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 combined text item, got %d items", len(result))
		}
		if result[0].Type != "text" {
			t.Fatalf("type = %q", result[0].Type)
		}
		if result[0].Text != "msg1\n\nmsg2" {
			t.Fatalf("text = %q, want 'msg1\\n\\nmsg2'", result[0].Text)
		}
	})
	t.Run("extra only", func(t *testing.T) {
		extra := []appwire.InputItem{{Type: "text", Text: "extra msg"}}
		result, _ := combineClientMutationInputsWithFiles(nil, extra, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 item, got %d", len(result))
		}
		if result[0].Text != "extra msg" {
			t.Fatalf("text = %q", result[0].Text)
		}
	})
	t.Run("entries and extra", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "queued"}}},
		}
		extra := []appwire.InputItem{{Type: "text", Text: "steered"}}
		result, _ := combineClientMutationInputsWithFiles(entries, extra, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 combined item, got %d", len(result))
		}
		if result[0].Text != "queued\n\nsteered" {
			t.Fatalf("text = %q, want 'queued\\n\\nsteered'", result[0].Text)
		}
	})
	t.Run("with images", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{
				{Type: "text", Text: "msg"},
				{Type: "image", MediaType: "image/png", Data: []byte("img1"), Name: "a.png"},
			}},
		}
		extra := []appwire.InputItem{
			{Type: "image", MediaType: "image/jpeg", Data: []byte("img2"), Name: "b.jpg"},
		}
		result, _ := combineClientMutationInputsWithFiles(entries, extra, nil)
		// Should have 1 text + 2 images
		if len(result) != 3 {
			t.Fatalf("expected 3 items (1 text + 2 images), got %d", len(result))
		}
		if result[0].Type != "text" {
			t.Fatalf("first item should be text")
		}
		if result[1].Type != "image" || result[2].Type != "image" {
			t.Fatalf("expected images at positions 1 and 2")
		}
	})
	t.Run("whitespace-only text skipped", func(t *testing.T) {
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: "   "}}},
			{Input: []appwire.InputItem{{Type: "text", Text: "real msg"}}},
		}
		result, _ := combineClientMutationInputsWithFiles(entries, nil, nil)
		if len(result) != 1 {
			t.Fatalf("expected 1 item, got %d", len(result))
		}
		if result[0].Text != "real msg" {
			t.Fatalf("text = %q, want 'real msg'", result[0].Text)
		}
	})
	t.Run("empty all", func(t *testing.T) {
		result, files := combineClientMutationInputsWithFiles(nil, nil, nil)
		if len(result) != 0 {
			t.Fatalf("expected 0 items, got %d", len(result))
		}
		if len(files) != 0 {
			t.Fatalf("expected no files, got %d", len(files))
		}
	})
}

func TestCombineClientMutationInputsRenumbersCollidingAttachmentMarkers(t *testing.T) {
	t.Parallel()
	t.Run("images", func(t *testing.T) {
		t.Parallel()
		firstText := "See (attached image 9: a.png)"
		secondText := "Also (attached image 9: b.png) /go"
		firstImage := appwire.InputItem{Type: "image", MediaType: "image/png", Data: []byte("a"), Name: "a.png", Metadata: map[string]string{"marker": "9", "source": "client"}}
		secondImage := appwire.InputItem{Type: "image", MediaType: "image/jpeg", Data: []byte("b"), Name: "b.png", Metadata: map[string]string{"marker": "9"}}
		goOffset := composeUTF16Len("Also (attached image 9: b.png) ")
		entries := []mutationstore.QueueEntry{
			{Input: []appwire.InputItem{{Type: "text", Text: firstText}, firstImage}},
			{
				Files: []schema.AttachedFile{{Name: "notes.txt", MediaType: "text/plain", Marker: 2}},
				Input: []appwire.InputItem{
					{Type: "text", Text: secondText, Mentions: []appwire.InputMention{{Kind: "command", Name: "go", Offset: goOffset}}},
					secondImage,
					{Type: "skill", Name: "probe"},
					{Type: "command", Name: "go"},
				},
			},
		}
		result, combinedFiles := combineClientMutationInputsWithFiles(entries, nil, nil)
		wantText := "See (attached image 9: a.png)\n\nAlso (attached image 10: b.png) /go"
		if len(result) != 6 {
			t.Fatalf("result = %+v, want 6 items", result)
		}
		if result[0].Type != "text" || result[0].Text != wantText {
			t.Fatalf("combined text = %q, want %q", result[0].Text, wantText)
		}
		if result[1].Type != "image" || result[1].Name != "a.png" || result[1].Metadata["marker"] != "9" || len(result[1].Metadata) != 1 {
			t.Errorf("first image = %+v, want marker-only metadata", result[1])
		}
		if result[2].Type != "image" || result[2].Name != "b.png" || result[2].Metadata["marker"] != "10" {
			t.Errorf("second image = %+v, want renumbered marker 10", result[2])
		}
		if result[3].Type != "skill" || result[3].Name != "probe" {
			t.Errorf("skill item = %+v", result[3])
		}
		if result[4].Type != "command" || result[4].Name != "go" {
			t.Errorf("command item = %+v", result[4])
		}
		if result[5].Type != "file" || result[5].Name != "notes.txt" || result[5].Metadata["marker"] != "2" {
			t.Errorf("file item = %+v", result[5])
		}
		if len(combinedFiles) != 1 || combinedFiles[0].Marker != 2 {
			t.Fatalf("combined files = %+v, want notes.txt with marker 2", combinedFiles)
		}
		mentions := result[0].Mentions
		if len(mentions) != 1 {
			t.Fatalf("mentions = %+v, want 1", mentions)
		}
		u16 := utf16.Encode([]rune(wantText))
		m := mentions[0]
		if m.Offset+3 > len(u16) || string(utf16.Decode(u16[m.Offset:m.Offset+3])) != "/go" {
			t.Errorf("mention offset %d does not point at /go in %q", m.Offset, wantText)
		}
		if want := composeUTF16Len(firstText) + 2 + goOffset + 1; m.Offset != want {
			t.Errorf("mention offset = %d, want %d", m.Offset, want)
		}
	})
}

func TestCombineClientMutationInputsMaxIntMarkerCollision(t *testing.T) {
	t.Parallel()
	maxInt := int(math.MaxInt)
	marker := strconv.Itoa(maxInt)
	overflowed := strconv.Itoa(maxInt + 1)
	entries := []mutationstore.QueueEntry{
		{Input: []appwire.InputItem{
			{Type: "text", Text: "first"},
			{Type: "image", MediaType: "image/png", Data: []byte("first"), Name: "a.png", Metadata: map[string]string{"marker": marker}},
		}},
		{Input: []appwire.InputItem{
			{Type: "text", Text: "second (attached image " + marker + ": b.png)"},
			{Type: "image", MediaType: "image/png", Data: []byte("second"), Name: "b.png", Metadata: map[string]string{"marker": marker}},
		}},
	}
	result, _ := combineClientMutationInputsWithFiles(entries, nil, nil)
	if len(result) != 3 {
		t.Fatalf("result = %+v, want one text item and two images", result)
	}
	if got := result[1].Metadata["marker"]; got != marker {
		t.Fatalf("first image marker = %q, want %q", got, marker)
	}
	if got, ok := result[2].Metadata["marker"]; ok {
		t.Fatalf("second image marker metadata = %q, want none for a non-positive allocated marker", got)
	}
	wantText := "first\n\nsecond (attached image " + overflowed + ": b.png)"
	if result[0].Text != wantText {
		t.Fatalf("combined text = %q, want %q", result[0].Text, wantText)
	}
}

func TestPendingFileInputMetadataPairsDurableAttachments(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{
		{Type: "text", Text: "hi"},
		{Type: "file", Name: "first.csv", Metadata: map[string]string{"marker": "1"}},
		{Type: "file", Name: "second.csv"},
		{Type: "file", Name: "third.csv"},
	}
	files := []schema.AttachedFile{
		{Name: "first.csv", Size: 12, SHA: "sha-1", Path: "/uploads/first.csv", Marker: 1},
		{Name: "second.csv", Size: 0},
	}
	PendingFileInputMetadata(input, files)
	if input[0].Type != "text" || input[0].Text != "hi" || input[0].Path != "" || input[0].Metadata != nil {
		t.Errorf("non-file item changed: %+v", input[0])
	}
	if input[1].Path != "/uploads/first.csv" {
		t.Errorf("first file path = %q, want /uploads/first.csv", input[1].Path)
	}
	wantFirstMeta := map[string]string{"marker": "1", "size": "12", "sha": "sha-1"}
	if !reflect.DeepEqual(input[1].Metadata, wantFirstMeta) {
		t.Errorf("first file metadata = %+v, want %+v", input[1].Metadata, wantFirstMeta)
	}
	if input[2].Path != "" {
		t.Errorf("second file path = %q, want empty when the durable attachment has no path", input[2].Path)
	}
	wantSecondMeta := map[string]string{"size": "0"}
	if !reflect.DeepEqual(input[2].Metadata, wantSecondMeta) {
		t.Errorf("second file metadata = %+v, want %+v", input[2].Metadata, wantSecondMeta)
	}
	if input[3].Path != "" || input[3].Metadata != nil {
		t.Errorf("file item past the durable attachments changed: %+v", input[3])
	}
}

func TestClientMutationFileInputItemsDescribesAttachments(t *testing.T) {
	t.Parallel()
	if items := ClientMutationFileInputItems(nil); items != nil {
		t.Fatalf("no files = %+v, want nil", items)
	}
	items := ClientMutationFileInputItems([]schema.AttachedFile{
		{Name: "plain.txt", MediaType: "text/plain", Path: "/uploads/plain.txt", SHA: "sha", Size: 9},
		{Name: "pic.png", MediaType: "image/png", Marker: 5, Path: "/uploads/pic.png", SHA: "sha2", Size: 8},
	})
	want := []appwire.InputItem{
		{Type: "file", Name: "plain.txt", MediaType: "text/plain"},
		{Type: "file", Name: "pic.png", MediaType: "image/png", Metadata: map[string]string{"marker": "5"}},
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("file items = %+v, want %+v", items, want)
	}
	for i, tc := range []struct {
		metadata map[string]string
		want     int
	}{
		{map[string]string{"marker": "7"}, 7},
		{nil, 0},
	} {
		if got := AttachmentMarker(tc.metadata); got != tc.want {
			t.Errorf("case %d: AttachmentMarker(%+v) = %d, want %d", i, tc.metadata, got, tc.want)
		}
	}
}

func TestUserInputFilesFromAttachments(t *testing.T) {
	t.Parallel()
	if got := UserInputFilesFromAttachments(nil); got != nil {
		t.Fatalf("no files = %+v, want nil", got)
	}
	got := UserInputFilesFromAttachments([]schema.AttachedFile{
		{Name: "a.csv", MediaType: "text/csv", Size: 12, SHA: "sha", Path: "/uploads/a.csv", Marker: 2},
	})
	want := []events.UserInputFile{
		{Name: "a.csv", MediaType: "text/csv", Size: 12, SHA: "sha", Path: "/uploads/a.csv", Marker: 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("user input files = %+v, want %+v", got, want)
	}
}

func requireOrder(t *testing.T, text string, tokens ...string) {
	t.Helper()
	at := 0
	for _, token := range tokens {
		next := strings.Index(text[at:], token)
		if next < 0 {
			t.Fatalf("text %q lacks %q after offset %d", text, token, at)
		}
		at += next + len(token)
	}
}

// TestBuildUserInputMessageFlagsPersistedAttachmentNote: the stored-path
// note appended to an image-bearing input is session machinery, while the
// user's prose and the image itself are not.
func TestBuildUserInputMessageFlagsPersistedAttachmentNote(t *testing.T) {
	t.Parallel()
	images := []InputImage{{
		MediaType: "image/png",
		Data:      []byte{0x89, 0x50, 0x4e, 0x47},
		Name:      "shot.png",
		Path:      "/state/sessions/s1/attachments/abcdef0123456789-shot.png",
	}}
	msg := BuildUserInputMessage("what is in this picture?", images, nil)
	if len(msg.Content) != 3 {
		t.Fatalf("parts=%+v, want prose, image, note", msg.Content)
	}
	if msg.Content[0].Machinery {
		t.Fatal("user prose must not carry the machinery flag")
	}
	if msg.Content[2].Kind != llm.ContentText || !strings.Contains(msg.Content[2].Text, "shot.png") {
		t.Fatalf("note part=%+v, want the stored-path notification", msg.Content[2])
	}
	if !msg.Content[2].Machinery {
		t.Fatalf("stored-path note part must be flagged as machinery: %+v", msg.Content[2])
	}
}

func TestBuildSelectedUserInputMessageSelectionMarker(t *testing.T) {
	t.Parallel()
	msg := BuildSelectedUserInputMessage("", nil, nil, []string{"scope:beta", "scope:alpha"})
	if len(msg.Content) != 1 || msg.Content[0].Kind != llm.ContentText {
		t.Fatalf("selection-only content = %+v, want one text part", msg.Content)
	}
	requireOrder(t, msg.Text(), "scope:beta", "scope:alpha")

	withProse := BuildSelectedUserInputMessage("PLAIN_PROSE_719", nil, nil, []string{"scope:beta"})
	if len(withProse.Content) != 1 || withProse.Content[0].Text != "PLAIN_PROSE_719" {
		t.Fatalf("prose content = %+v, want the unchanged prose", withProse.Content)
	}
	withoutSelection := BuildSelectedUserInputMessage("PLAIN_PROSE_719", nil, nil, nil)
	if len(withoutSelection.Content) != 1 || withoutSelection.Content[0].Text != "PLAIN_PROSE_719" {
		t.Fatalf("selection-free content = %+v, want the unchanged prose", withoutSelection.Content)
	}
}

func TestBuildUserInputTurnSelectionPreservesOrderAndRecordIdentity(t *testing.T) {
	t.Parallel()
	t.Run("skill selection only", func(t *testing.T) {
		t.Parallel()
		const input = ""
		skillInput := &schema.SkillInputRecord{
			OriginalText:  input,
			Names:         []string{"scope:beta", "scope:alpha", "scope:beta"},
			AtomicGroupID: "group-719",
		}
		turn := BuildUserInputTurn(input, nil, nil, skillInput, nil, nil)
		if turn.Kind != schema.TurnUserInput {
			t.Fatalf("kind = %q, want user input", turn.Kind)
		}
		if turn.SkillState == nil || turn.SkillState.Input != skillInput {
			t.Fatalf("skill state = %+v, want the exact selection record", turn.SkillState)
		}
		if turn.CommandInput != nil {
			t.Fatalf("command input = %+v, want none", turn.CommandInput)
		}
		if len(turn.Message.Content) == 0 {
			t.Fatal("selection-only input produced no content part")
		}
		requireOrder(t, turn.Message.Text(), skillInput.Names...)
	})
	t.Run("prose with command selection", func(t *testing.T) {
		t.Parallel()
		commandInput := &schema.CommandInputRecord{OriginalText: "PROSE_COMMAND_719", Names: []string{"pkg:first"}}
		turn := BuildUserInputTurn(commandInput.OriginalText, nil, nil, nil, commandInput, nil)
		if turn.CommandInput != commandInput {
			t.Fatalf("command input = %+v, want the exact selection record", turn.CommandInput)
		}
		if turn.SkillState != nil {
			t.Fatalf("skill state = %+v, want none", turn.SkillState)
		}
		if len(turn.Message.Content) != 1 || turn.Message.Content[0].Text != commandInput.OriginalText {
			t.Fatalf("content = %+v, want the unchanged prose", turn.Message.Content)
		}
	})
	t.Run("skill marker precedes command bodies", func(t *testing.T) {
		t.Parallel()
		skillInput := &schema.SkillInputRecord{Names: []string{"probe"}}
		commandInput := &schema.CommandInputRecord{Names: []string{"pkg:probe"}}
		turn := BuildUserInputTurn("", nil, nil, skillInput, commandInput, []string{"BODY_PAIR_719"})
		if turn.SkillState == nil || turn.SkillState.Input != skillInput {
			t.Fatalf("skill state = %+v, want the exact selection record", turn.SkillState)
		}
		if turn.CommandInput != commandInput {
			t.Fatalf("command input = %+v, want the exact selection record", turn.CommandInput)
		}
		if len(turn.Message.Content) != 2 {
			t.Fatalf("content parts = %+v, want the skill marker and one command body", turn.Message.Content)
		}
		requireOrder(t, turn.Message.Text(), "probe", "BODY_PAIR_719")
	})
}

func TestBuildUserInputTurnPreservesImagesAndFilesOrder(t *testing.T) {
	t.Parallel()
	images := []InputImage{
		{MediaType: "image/png", Data: []byte("IMG_FIRST_719"), Name: "first.png", Marker: 1, Path: "/uploads/first.png"},
		{MediaType: "image/jpeg", Data: []byte("IMG_SECOND_719"), Name: "second.jpg", Marker: 2, Path: "/uploads/second.jpg"},
	}
	files := []schema.AttachedFile{
		{Name: "notes.csv", MediaType: "text/csv", Size: 12, Marker: 3, Path: "/uploads/notes.csv"},
	}
	turn := BuildUserInputTurn("SEE_ATTACHMENTS_719", images, files, nil, nil, nil)
	if len(turn.Message.Content) != 4 {
		t.Fatalf("content parts = %+v, want prose, two images and the attachment note", turn.Message.Content)
	}
	if turn.Message.Content[0].Text != "SEE_ATTACHMENTS_719" {
		t.Fatalf("first part = %q, want the user prose", turn.Message.Content[0].Text)
	}
	for i, image := range images {
		part := turn.Message.Content[i+1]
		if part.Kind != llm.ContentImage || part.Image == nil || part.Image.MediaType != image.MediaType {
			t.Fatalf("image part %d = %+v, want %q", i, part, image.MediaType)
		}
		if !slices.Equal(part.Image.Data, image.Data) {
			t.Fatalf("image part %d data = %q, want %q", i, part.Image.Data, image.Data)
		}
		if &part.Image.Data[0] != &image.Data[0] {
			t.Fatalf("image part %d copied the bytes instead of sharing the input storage", i)
		}
	}
	note := turn.Message.Content[3]
	if note.Kind != llm.ContentText || !note.Machinery {
		t.Fatalf("attachment note part = %+v, want flagged machinery text", note)
	}
	requireOrder(t, note.Text, "first.png", "second.jpg", "notes.csv")
	for _, path := range []string{"/uploads/first.png", "/uploads/second.jpg", "/uploads/notes.csv"} {
		if !strings.Contains(note.Text, path) {
			t.Fatalf("attachment note = %q lacks path %q", note.Text, path)
		}
	}
}

func TestValidateScratchAttachments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regular := filepath.Join(dir, "upload.txt")
	if err := os.WriteFile(regular, []byte("bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "gone.txt")
	if err := ValidateScratchAttachments(nil); err != nil {
		t.Fatalf("no attachments: %v", err)
	}
	if err := ValidateScratchAttachments([]schema.AttachedFile{{Name: "upload.txt", Path: regular}}); err != nil {
		t.Fatalf("regular upload: %v", err)
	}

	err := ValidateScratchAttachments([]schema.AttachedFile{{Name: "gone.txt", Path: missing}})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing upload error = %v, want a not-exist error", err)
	}
	err = ValidateScratchAttachments([]schema.AttachedFile{{Name: "directory", Path: dir}})
	if err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory upload error = %v, want a non-regular refusal", err)
	}
	err = ValidateScratchAttachments([]schema.AttachedFile{{Name: "gone.txt", Path: missing}, {Name: "directory", Path: dir}})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing-first order error = %v, want the first attachment reported", err)
	}
	err = ValidateScratchAttachments([]schema.AttachedFile{{Name: "directory", Path: dir}, {Name: "gone.txt", Path: missing}})
	if err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory-first order error = %v, want the first attachment reported", err)
	}
}

func peerStore(t *testing.T) *mutationstore.Store {
	t.Helper()
	store, err := mutationstore.New(afero.NewOsFs(), t.TempDir(), "02wMz5TxvEMoJEDTDGOTil", mutationstore.Faults{})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func requirePeerRefusal(t *testing.T, store *mutationstore.Store, message PeerMessage, want appwire.ErrorInfo) {
	t.Helper()
	before := len(store.Snapshot().Journal)
	_, err := AcceptPeerMessage(store, message, PeerReceiverState{})
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("accept error = %v, want conflict", err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.EvenerErrorInfo != want || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.ClientMutationID != message.ID {
		t.Fatalf("refusal data = %+v", wire.Data)
	}
	journal := store.Snapshot().Journal
	if _, reserved := journal[message.ID]; reserved || len(journal) != before {
		t.Fatal("a refused message left a journal record, which blocks retirement")
	}
}

func TestPeerMessageDuringStopIsAConflict(t *testing.T) {
	t.Parallel()
	store := peerStore(t)
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop-1"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	message := PeerMessage{ID: "m1", FromRef: "local:sender", Text: "hello"}
	requirePeerRefusal(t, store, message, appwire.ErrorConflict)
}

func TestPeerMessageBacklogIsBounded(t *testing.T) {
	t.Parallel()
	store := peerStore(t)
	message := PeerMessage{FromRef: "local:sender", Text: "hello"}
	for i := range maxUnreadPeerMessages {
		message.ID = fmt.Sprintf("m%d", i)
		if delivery, err := AcceptPeerMessage(store, message, PeerReceiverState{Working: true}); err != nil || delivery != appwire.SessionMessageNextStep {
			t.Fatalf("accept %s while working = %q, %v", message.ID, delivery, err)
		}
	}
	if replay, err := AcceptPeerMessage(store, message, PeerReceiverState{}); err != nil || replay != appwire.SessionMessageNextStep {
		t.Fatalf("retry at capacity = %q, %v", replay, err)
	}
	message.ID = "one-too-many"
	requirePeerRefusal(t, store, message, appwire.ErrorTargetBusy)
}

func TestPeerMessageRejectsMissingIDAndIgnoresInvalidLineage(t *testing.T) {
	t.Parallel()
	store := peerStore(t)
	_, err := AcceptPeerMessage(store, PeerMessage{}, PeerReceiverState{})
	if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeInvalidParams || len(store.Snapshot().Journal) != 0 {
		t.Fatalf("missing ID: %v, journal = %+v", err, store.Snapshot().Journal)
	}
	message := PeerMessage{ID: "m1",
		FromRef: "local:sender", Text: "hello", Provenance: provenance.WithSessionMessage(nil, "local:sender", "m1"),
	}
	if _, err := AcceptPeerMessage(store, message, PeerReceiverState{}); err != nil {
		t.Fatal(err)
	}
	record := store.Snapshot().Journal[message.ID]
	record.Method = mutationstore.MethodSteer
	if PeerMessageProvenance(record) != nil {
		t.Fatal("non-peer record supplied message lineage")
	}
	record.Method = mutationstore.MethodSessionMessage
	record.Payload = []byte("{")
	if PeerMessageProvenance(record) != nil {
		t.Fatal("invalid payload supplied message lineage")
	}
}
