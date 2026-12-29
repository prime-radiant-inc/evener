package transcriptview

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// recordHydrationLine writes one turn to a real transcript under a temp state
// directory and returns the range its written line occupies. The written copy
// carries the entry model and placement identity a session write stamps, which
// a resident turn does not hold.
func recordHydrationLine(t *testing.T, turn schema.Turn) (root, path string, entry schema.Turn, stored schema.TurnStored) {
	t.Helper()
	const id = "sess-hydration"
	root = t.TempDir()
	path = schema.SessionTranscriptPath(root, id)
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: id})
	if err != nil {
		t.Fatalf("new transcript writer: %v", err)
	}
	written := turn
	written.Model = "entry-model"
	rec, err := w.Record(written, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceDelivery})
	if err != nil {
		_ = w.Close()
		t.Fatalf("record transcript turn: %v", err)
	}
	if !rec.Recorded {
		_ = w.Close()
		t.Fatal("transcript turn was not recorded")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript writer: %v", err)
	}
	return root, path, rec.Turn, schema.TurnStored{Offset: rec.Offset, Length: rec.Length}
}

func hydrationToolTurn() schema.Turn {
	turn := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role:       llm.RoleTool,
		ToolCallID: "call-1",
		Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "visible prose"},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "call-1",
				Name:       "shell",
				Content:    "tool output bytes",
				IsError:    true,
				DurationMS: 12,
				ToolState:  json.RawMessage(`{"k":1}`),
			}},
		},
	})
	turn.Model = "resident-model"
	turn.TurnID = "resident-turn"
	turn.StableTurnID = "stable-1"
	return turn
}

// stubResident drops the payload sub-values of resident while keeping a fresh
// content slice and tool-result struct, as the session's sweep does.
func stubResident(resident schema.Turn) schema.Turn {
	stub := resident
	content := make([]llm.ContentPart, len(resident.Message.Content))
	for i, part := range resident.Message.Content {
		stubPart := part
		switch part.Kind {
		case llm.ContentText:
			stubPart.Text = ""
		case llm.ContentToolResult:
			if part.ToolResult != nil {
				result := *part.ToolResult
				result.Content = nil
				result.ToolState = nil
				stubPart.ToolResult = &result
			}
		}
		content[i] = stubPart
	}
	stub.Message.Content = content
	stub.BodyStub = &schema.TurnBodyStub{Parts: llm.TokenParts{Chars: 42}}
	return stub
}

func hydrationMemoCount(h *Hydration) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.content)
}

func assertHydratedMatchesResident(t *testing.T, got, want schema.Turn) {
	t.Helper()
	if got.BodyStub != nil {
		t.Fatal("hydrated turn still carries its body stub")
	}
	if got.Stored == nil || want.Stored == nil || *got.Stored != *want.Stored {
		t.Fatalf("hydrated Stored = %v, want %v", got.Stored, want.Stored)
	}
	if got.TurnID != want.TurnID || got.Model != want.Model || !got.Timestamp.Equal(want.Timestamp) {
		t.Fatalf("hydrated identity = (%q, %q, %s), want resident (%q, %q, %s)",
			got.TurnID, got.Model, got.Timestamp, want.TurnID, want.Model, want.Timestamp)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("hydrated turn differs from the resident turn:\ngot  %#v\nwant %#v", got, want)
	}
}

// TestHydrateTurnRestoresTheRecordedLine proves the owner's memo lifetime and
// restoration contract against a real stored line: a cold read does not retain
// payloads, a warm read reuses them until Reset, the resident turn keeps its
// own identity, and a rewritten hydrated copy cannot reach the memo.
func TestHydrateTurnRestoresTheRecordedLine(t *testing.T) {
	t.Parallel()
	full := hydrationToolTurn()
	root, path, entry, stored := recordHydrationLine(t, full)
	resident := full
	resident.Stored = &stored
	stub := stubResident(resident)
	if entry.TurnID == "" || entry.TurnID == resident.TurnID || entry.Model == resident.Model {
		t.Fatalf("written entry identity = (%q, %q), want a placement identity and entry model distinct from resident (%q, %q)",
			entry.TurnID, entry.Model, resident.TurnID, resident.Model)
	}
	var h Hydration

	cold, err := h.HydrateTurn(context.Background(), path, root, stub, false)
	if err != nil {
		t.Fatalf("cold hydrate turn: %v", err)
	}
	assertHydratedMatchesResident(t, cold, resident)
	if got := hydrationMemoCount(&h); got != 0 {
		t.Fatalf("cold read retained %d decoded lines, want 0", got)
	}
	if stub.BodyStub == nil || stub.Message.Content[0].Text != "" || stub.Message.Content[1].ToolResult.Content != nil || stub.Message.Content[1].ToolResult.ToolState != nil {
		t.Fatal("hydration mutated the source stub")
	}

	warm, err := h.HydrateTurn(context.Background(), path, root, stub, true)
	if err != nil {
		t.Fatalf("warm hydrate turn: %v", err)
	}
	assertHydratedMatchesResident(t, warm, resident)
	if got := hydrationMemoCount(&h); got != 1 {
		t.Fatalf("warm read retained %d decoded lines, want 1", got)
	}

	away := path + ".away"
	if err := os.Rename(path, away); err != nil {
		t.Fatalf("move transcript away: %v", err)
	}
	reused, err := h.HydrateTurn(context.Background(), path, root, stub, true)
	if err != nil {
		t.Fatalf("warm memo did not serve hydration without the transcript: %v", err)
	}
	assertHydratedMatchesResident(t, reused, resident)

	reused.Message.Content[0].Text = "mutated prose"
	reused.Message.Content[1].ToolResult.Content = "mutated output"
	reused.Message.Content[1].ToolResult.ToolState = json.RawMessage(`{"mutated":true}`)
	isolated, err := h.HydrateTurn(context.Background(), path, root, stub, true)
	if err != nil {
		t.Fatalf("rehydrate after mutating a copy: %v", err)
	}
	assertHydratedMatchesResident(t, isolated, resident)

	h.Reset()
	if got := hydrationMemoCount(&h); got != 0 {
		t.Fatalf("Reset left %d decoded lines resident, want 0", got)
	}
	if _, err := h.HydrateTurn(context.Background(), path, root, stub, true); err == nil {
		t.Fatal("Reset left decoded payloads in the memo: hydration answered without the transcript")
	}
	if err := os.Rename(away, path); err != nil {
		t.Fatalf("restore transcript: %v", err)
	}
	afterReset, err := h.HydrateTurn(context.Background(), path, root, stub, true)
	if err != nil {
		t.Fatalf("hydrate after Reset: %v", err)
	}
	assertHydratedMatchesResident(t, afterReset, resident)
}

// TestHydrate_RefusesATurnWithNoStored pins the licence rule: a turn with no
// recorded range is never read.
func TestHydrate_RefusesATurnWithNoStored(t *testing.T) {
	t.Parallel()
	var h Hydration
	stub := schema.NewTurn(schema.TurnAssistant, llm.Assistant(""))
	stub.BodyStub = &schema.TurnBodyStub{Parts: llm.TokenParts{Chars: 1}}
	for _, retain := range []bool{false, true} {
		if _, err := h.HydrateTurn(context.Background(), "", "", stub, retain); !errors.Is(err, errNoStoredBytes) {
			t.Fatalf("HydrateTurn(retain=%v) error = %v, want errNoStoredBytes", retain, err)
		}
	}
}

// TestHydrateTurnRejectsAMismatchedRecordedLine pins the validation branches:
// hydration refuses a turn it cannot restore exactly rather than returning a
// different turn.
func TestHydrateTurnRejectsAMismatchedRecordedLine(t *testing.T) {
	t.Parallel()
	full := hydrationToolTurn()
	root, path, _, stored := recordHydrationLine(t, full)
	resident := full
	resident.Stored = &stored

	cases := []struct {
		name string
		edit func(*schema.Turn)
	}{
		{"part count", func(stub *schema.Turn) {
			stub.Message.Content = append(stub.Message.Content, llm.ContentPart{Kind: llm.ContentText})
		}},
		{"part kind", func(stub *schema.Turn) {
			stub.Message.Content = append([]llm.ContentPart{}, stub.Message.Content...)
			stub.Message.Content[0].Kind = llm.ContentImage
		}},
		{"missing tool result", func(stub *schema.Turn) {
			stub.Message.Content = append([]llm.ContentPart{}, stub.Message.Content...)
			stub.Message.Content[1].ToolResult = nil
		}},
		{"tool call id", func(stub *schema.Turn) {
			stub.Message.Content = append([]llm.ContentPart{}, stub.Message.Content...)
			result := *stub.Message.Content[1].ToolResult
			result.ToolCallID = "call-other"
			stub.Message.Content[1].ToolResult = &result
		}},
		{"invalid range", func(stub *schema.Turn) {
			bad := schema.TurnStored{Offset: -1, Length: 0}
			stub.Stored = &bad
		}},
	}
	for _, tc := range cases {
		stub := stubResident(resident)
		tc.edit(&stub)
		var h Hydration
		if _, err := h.HydrateTurn(context.Background(), path, root, stub, true); err == nil {
			t.Fatalf("%s: hydration accepted a turn that does not match its recorded line", tc.name)
		}
	}

	image := schema.NewTurn(schema.TurnUserInput, llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{{
			Kind:  llm.ContentImage,
			Image: &llm.ImageData{URL: "https://example.com/chart.png", MediaType: "image/png"},
		}},
	})
	imageRoot, imagePath, _, imageStored := recordHydrationLine(t, image)
	stub := image
	stub.Stored = &imageStored
	stub.BodyStub = &schema.TurnBodyStub{Parts: llm.TokenParts{Chars: 1}}
	var h Hydration
	if _, err := h.HydrateTurn(context.Background(), imagePath, imageRoot, stub, true); err == nil {
		t.Fatal("hydration accepted a part kind that carries no dropped payload")
	}
}

// TestHydrateTurnsCapturedSliceAndBestEffort pins the captured-slice path's
// all-resident fast path, error propagation, warm reuse for cold reads, and
// best-effort semantics against real stored lines.
func TestHydrateTurnsCapturedSliceAndBestEffort(t *testing.T) {
	t.Parallel()
	full := hydrationToolTurn()
	root, path, _, stored := recordHydrationLine(t, full)
	resident := full
	resident.Stored = &stored
	stub := stubResident(resident)
	var h Hydration

	plain := []schema.Turn{resident}
	missing := filepath.Join(root, "absent.jsonl")
	got, err := h.HydrateTurns(context.Background(), missing, root, plain, true)
	if err != nil || len(got) != 1 || &got[0] != &plain[0] {
		t.Fatalf("all-resident fast path = (%v, %v), want the untouched slice", got, err)
	}

	bad := stubResident(resident)
	badStored := schema.TurnStored{Offset: -1, Length: 0}
	bad.Stored = &badStored

	captured := []schema.Turn{stub, resident}
	hydrated, err := h.HydrateTurns(context.Background(), path, root, captured, true)
	if err != nil || len(hydrated) != 2 {
		t.Fatalf("HydrateTurns captured slice = (%v, %v), want 2 hydrated turns", hydrated, err)
	}
	assertHydratedMatchesResident(t, hydrated[0], resident)
	if !reflect.DeepEqual(hydrated[1], resident) || captured[0].BodyStub == nil || captured[0].Message.Content[0].Text != "" {
		t.Fatal("captured-slice hydration changed the resident turn or the caller's stub")
	}

	if got, err := h.HydrateTurns(context.Background(), path, root, []schema.Turn{stub, bad}, true); err == nil || got != nil {
		t.Fatalf("HydrateTurns over a bad stub = (%v, %v), want (nil, error)", got, err)
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var canceledHydration Hydration
	if _, err := canceledHydration.HydrateTurn(canceled, path, root, stub, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled HydrateTurn error = %v, want context.Canceled", err)
	}

	var cold Hydration
	bestEffort := []schema.Turn{stub, bad, resident}
	result := cold.HydrateTurnsBestEffort(path, root, bestEffort)
	if len(result) != 3 || &result[0] != &bestEffort[0] {
		t.Fatal("best-effort hydration did not return the captured slice")
	}
	assertHydratedMatchesResident(t, result[0], resident)
	if result[1].BodyStub == nil {
		t.Fatal("best-effort hydration dropped an unreadable turn's stub")
	}
	if !reflect.DeepEqual(result[2], resident) {
		t.Fatalf("best-effort hydration changed a resident turn:\ngot  %#v\nwant %#v", result[2], resident)
	}
}
