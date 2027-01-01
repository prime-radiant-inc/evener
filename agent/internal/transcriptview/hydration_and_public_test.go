package transcriptview

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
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
	reused, err := h.HydrateTurn(context.Background(), path, root, stub, false)
	if err != nil {
		t.Fatalf("non-retaining read missed a warm memo: %v", err)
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
	cases := []struct {
		name string
		edit func(*schema.Turn)
	}{
		{"part count", func(line *schema.Turn) {
			line.Message.Content = line.Message.Content[1:]
		}},
		{"part kind", func(line *schema.Turn) {
			line.Message.Content[1] = llm.ContentPart{Kind: llm.ContentText, Text: "other text"}
		}},
		{"missing tool result", func(line *schema.Turn) {
			line.Message.Content[1].ToolResult = nil
		}},
		{"tool call id", func(line *schema.Turn) {
			line.Message.Content[1].ToolResult.ToolCallID = "call-other"
		}},
	}
	for _, tc := range cases {
		line := hydrationToolTurn()
		tc.edit(&line)
		root, path, _, stored := recordHydrationLine(t, line)
		stub := stubResident(hydrationToolTurn())
		stub.Stored = &stored
		var h Hydration
		if _, err := h.HydrateTurn(context.Background(), path, root, stub, true); err == nil {
			t.Fatalf("%s: hydration accepted a turn that does not match its recorded line", tc.name)
		}
	}
}

// TestHydrateTurnsCapturedSliceAndBestEffort pins the captured-slice path's
// all-resident fast path, error propagation, and best-effort semantics against
// real stored lines.
func TestHydrateTurnsCapturedSliceAndBestEffort(t *testing.T) {
	t.Parallel()
	const id = "sess-hydration"
	root := t.TempDir()
	path := schema.SessionTranscriptPath(root, id)
	resident := hydrationToolTurn()
	last := schema.NewTurn(schema.TurnAssistant, llm.Assistant("last reply"))
	transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: id}, resident, last)
	w, _, stored, err := transcript.OpenWriterForRestore(path, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 2 {
		t.Fatalf("restored %d ranges, want 2", len(stored))
	}
	resident.Stored = &stored[0]
	last.Stored = &stored[1]
	stub := stubResident(resident)
	var h Hydration

	plain := []schema.Turn{resident}
	missing := filepath.Join(root, "absent.jsonl")
	got, err := h.HydrateTurns(context.Background(), missing, root, plain, true)
	if err != nil || len(got) != 1 || &got[0] != &plain[0] {
		t.Fatalf("all-resident fast path = (%v, %v), want the untouched slice", got, err)
	}

	bad := stubResident(last)
	intact, err := h.HydrateTurn(context.Background(), path, root, bad, false)
	if err != nil {
		t.Fatal(err)
	}
	assertHydratedMatchesResident(t, intact, last)
	if err := os.Truncate(path, last.Stored.Offset+last.Stored.Length/2); err != nil {
		t.Fatal(err)
	}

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
	if !reflect.DeepEqual(result[1], bad) {
		t.Fatal("best-effort hydration changed an unreadable turn's stub")
	}
	if !reflect.DeepEqual(result[2], resident) {
		t.Fatalf("best-effort hydration changed a resident turn:\ngot  %#v\nwant %#v", result[2], resident)
	}
}

func transcriptDataOf(t *testing.T, entries []transcript.Entry) Data {
	t.Helper()
	data := Data{Entries: entries}
	for _, entry := range entries {
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		data.EntryLines = append(data.EntryLines, line)
	}
	return data
}

// The model-facing transcript (read_session_transcript, find, raw ranges)
// shows exactly what it shows without transcript-only entries, renumbered the
// same way.
func TestPublicTranscriptOmitsTranscriptOnlyEntries(t *testing.T) {
	plainTurns := schematest.TurnsWithOrphanedCall()
	plain := transcripttest.Entries(plainTurns)
	interleaved := transcripttest.Entries(schematest.InterleaveTranscriptOnly(plainTurns))
	if got, want := PublicTranscriptEntries(interleaved), PublicTranscriptEntries(plain); !reflect.DeepEqual(got, want) {
		t.Fatalf("public entries differ:\n got %d\nwant %d", len(got), len(want))
	}
	got := publicTranscriptData(transcriptDataOf(t, interleaved))
	want := publicTranscriptData(transcriptDataOf(t, plain))
	if !reflect.DeepEqual(got.Entries, want.Entries) || !reflect.DeepEqual(got.EntryLines, want.EntryLines) {
		t.Fatal("public transcript data differs")
	}
	sampleLine := transcriptDataOf(t, interleaved[:1]).EntryLines[0]
	decoded, err := transcript.DecodeEntry(sampleLine)
	if err != nil {
		t.Fatal(err)
	}
	if _, include, err := publicTranscriptLine(sampleLine, 0, decoded.Turn); err != nil || include {
		t.Fatalf("publicTranscriptLine of a transcript-only entry: include=%v err=%v", include, err)
	}
	if _, err := transcriptExpansionJSONL(transcriptDataOf(t, interleaved), 0); err == nil {
		t.Fatal("a transcript-only entry was expandable as a public turn")
	}
}

// A compaction fold re-appends, after its markers, an entry it already wrote
// before them (schema.Turn.OriginalOrdinal). The model never sees the pair
// twice: ResumeHistory anchors on the last marker and keeps only the copy. The
// public transcript is a view of the same conversation, so it must show the
// block once too, the way the ATIF projection and the doctor's transcript read
// already do.
func TestPublicTranscriptOmitsFoldCopies(t *testing.T) {
	t.Parallel()
	const text = "one message, folded once"
	original := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	ordinal := uint64(0)
	copied := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	copied.OriginalOrdinal = &ordinal
	entries := []transcript.Entry{makeEntry(original), makeEntry(copied)}

	if got := PublicTranscriptEntries(entries); len(got) != 1 {
		t.Fatalf("public transcript shows %d entries, want exactly 1: a fold copy repeats the entry its original_ordinal names", len(got))
	}
	if got := publicTranscriptData(transcriptDataOf(t, entries)); len(got.Entries) != 1 {
		t.Fatalf("public transcript data holds %d entries, want exactly 1", len(got.Entries))
	}

	// The rendered document and the expand_turn addresses must agree. Addresses
	// count public entries, so a dropped one renumbers what follows it — the
	// behavior an already-dropped kind like TURN_COMPLETION has always had.
	// What matters here is that the surviving block renders once and stays
	// expandable at its own address.
	root := newBucket(t)
	id := "02wMz5Txv1C3Hut0M8GCeB"
	writeFindTranscript(t, root, id, time.Time{}, original, copied)
	value, err := readMarkdownPage(context.Background(), filepath.Clean(transcriptPath(root, id)), root, "", schema.SessionMeta{}, "", nil, 0, 0)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if got := strings.Count(value.(MarkdownEnvelope).Content, text); got != 1 {
		t.Fatalf("rendered transcript shows the block %d times, want exactly 1", got)
	}
	pin := 0
	page, err := readMarkdownPage(context.Background(), filepath.Clean(transcriptPath(root, id)), root, "", schema.SessionMeta{}, "", &pin, 0, 0)
	if err != nil {
		t.Fatalf("expand the surviving block: %v", err)
	}
	if got := strings.Count(page.(MarkdownEnvelope).Content, text); got != 1 {
		t.Fatalf("expanded block shows the text %d times, want exactly 1", got)
	}
}

// A line can carry the same field twice in different cases, and encoding/json
// matches field names case-insensitively: the last occurrence wins, so
// {"original_ordinal":0,"ORIGINAL_ORDINAL":null} decodes to a public turn. A
// projection that asked the raw bytes for the exact key instead would call the
// same entry a copy, and then the range it counted and the lines it emitted
// would disagree — the range omits the newest turn while the copy it should
// have dropped still renders.
func TestPublicTranscriptDecidesInclusionFromDecodedTurn(t *testing.T) {
	t.Parallel()
	const first = "the earlier message"
	const last = "the message after the fold"
	root := newBucket(t)
	id := "02wMz5Txv1C3Hut0M8GCeB"
	writeFindTranscript(t, root, id, time.Time{},
		schema.NewTurn(schema.TurnUserInput, llm.User(first)),
		schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]")),
		schema.NewTurn(schema.TurnUserInput, llm.User(last)),
	)
	path := filepath.Clean(transcriptPath(root, id))

	// Rewrite the newest entry's turn to carry both spellings: the exact key
	// says "copy", the field the decoder actually reads says "public".
	file, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(file), "\n"), "\n")
	entryLine := lines[len(lines)-1]
	var entry map[string]json.RawMessage
	if err := json.Unmarshal([]byte(entryLine), &entry); err != nil {
		t.Fatal(err)
	}
	var turn map[string]json.RawMessage
	if err := json.Unmarshal(entry["turn"], &turn); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(turn)
	if err != nil {
		t.Fatal(err)
	}
	dup := strings.TrimSuffix(string(encoded), "}") + `,"original_ordinal":0,"ORIGINAL_ORDINAL":null}`
	entry["turn"] = json.RawMessage(dup)
	rewritten, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	lines[len(lines)-1] = string(rewritten)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The strict decoder is the authority, and it reads the entry as public.
	decoded, err := transcript.DecodeEntry([]byte(lines[len(lines)-1]))
	if err != nil {
		t.Fatalf("decode rewritten entry: %v", err)
	}
	if !decoded.Turn.InPublicTranscript() {
		t.Fatalf("rewritten entry does not decode as a public turn, so this fixture cannot test the disagreement")
	}

	value, err := readMarkdownPage(context.Background(), path, root, "", schema.SessionMeta{}, "last:1", nil, 0, 0)
	if err != nil {
		t.Fatalf("markdown last:1: %v", err)
	}
	markdown := value.(MarkdownEnvelope).Content
	raw, err := readRaw(context.Background(), path, root, "", "last:1")
	if err != nil {
		t.Fatalf("jsonl last:1: %v", err)
	}
	jsonl := raw.(RawEnvelope).Content

	if !strings.Contains(markdown, last) || !strings.Contains(jsonl, last) {
		t.Fatalf("last:1 dropped the newest message in a format: markdown=%v jsonl=%v", strings.Contains(markdown, last), strings.Contains(jsonl, last))
	}
	if strings.Contains(markdown, first) || strings.Contains(jsonl, first) {
		t.Fatalf("last:1 rendered the earlier message in a format: markdown=%v jsonl=%v", strings.Contains(markdown, first), strings.Contains(jsonl, first))
	}

	// Both emitted forms must decode to the same answer the source did. Redaction
	// re-marshals the raw map and marshaling sorts keys: a source line carrying
	// original_ordinal in two cases would emit the uppercase spelling first and
	// re-decode as a fold copy, so a consumer of this JSONL would drop the turn
	// the range selected while the markdown path shows it.
	assertPublicEmitted(t, "jsonl range", jsonl, last)
	// The newest message's own address: original at 0, marker at 1, later at 2.
	pin := 2
	expanded, err := readMarkdownPage(context.Background(), path, root, "", schema.SessionMeta{}, "", &pin, 0, 0)
	if err != nil {
		t.Fatalf("expand_turn: %v", err)
	}
	expansion := expanded.(MarkdownEnvelope).Expansion
	if expansion == nil {
		t.Fatal("expand_turn returned no expansion payload")
	}
	assertPublicEmitted(t, "expand_turn", expansion.Data, last)
}

// assertPublicEmitted decodes each emitted entry line carrying the marker text
// and reports whether the public-transcript predicate keeps it. The predicate is
// the reader's own: this is the assertion that catches an emitted key
// contradicting the decision the projection made.
func assertPublicEmitted(t *testing.T, surface, content, marker string) {
	t.Helper()
	found := false
	for line := range strings.SplitSeq(strings.TrimSuffix(content, "\n"), "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		entry, err := transcript.DecodeEntry([]byte(line))
		if err != nil {
			t.Fatalf("%s: decode emitted line: %v", surface, err)
		}
		if !entry.Turn.InPublicTranscript() {
			t.Fatalf("%s: emitted line decodes as a non-public turn, so its reader drops it:\n%s", surface, line)
		}
		found = true
	}
	if !found {
		t.Fatalf("%s: emitted no line carrying the selected message", surface)
	}
}

// foldCopyFixture writes an original, a compaction marker, its fold copy, and a
// later message — the shape every affected transcript has. The copy is not a
// public entry, so the public transcript holds the original at 0 and the later
// message at 1.
func foldCopyFixture(t *testing.T) (path, root, id, first, last string) {
	t.Helper()
	root = newBucket(t)
	id = "02wMz5Txv1C3Hut0M8GCeB"
	first = "the earlier message"
	last = "the message after the fold"
	original := schema.NewTurn(schema.TurnUserInput, llm.User(first))
	marker := schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]"))
	ordinal := uint64(0)
	copied := schema.NewTurn(schema.TurnUserInput, llm.User(first))
	copied.OriginalOrdinal = &ordinal
	later := schema.NewTurn(schema.TurnUserInput, llm.User(last))
	writeFindTranscript(t, root, id, time.Time{}, original, marker, copied, later)
	return filepath.Clean(transcriptPath(root, id)), root, id, first, last
}

// A range counts public entries, and a fold copy is not one. Selecting the last
// turn must therefore return the message after the copy, not the copy: the
// selection and the emitted lines have to count the same entries, or the range
// that names the newest turn renders something else and leaves it out.
func TestPublicTranscriptRangeSkipsFoldCopyInBothFormats(t *testing.T) {
	t.Parallel()
	path, root, _, first, last := foldCopyFixture(t)

	value, err := readMarkdownPage(context.Background(), path, root, "", schema.SessionMeta{}, "last:1", nil, 0, 0)
	if err != nil {
		t.Fatalf("markdown last:1: %v", err)
	}
	markdown := value.(MarkdownEnvelope).Content
	if !strings.Contains(markdown, last) {
		t.Fatalf("markdown last:1 did not render the newest message; the range counted an entry the public view omits")
	}
	if strings.Contains(markdown, first) {
		t.Fatalf("markdown last:1 rendered the folded message, not the newest one:\n%s", markdown)
	}

	raw, err := readRaw(context.Background(), path, root, "", "last:1")
	if err != nil {
		t.Fatalf("jsonl last:1: %v", err)
	}
	jsonl := raw.(RawEnvelope).Content
	if !strings.Contains(jsonl, last) {
		t.Fatalf("jsonl last:1 did not emit the newest message:\n%s", jsonl)
	}
	if strings.Contains(jsonl, first) {
		t.Fatalf("jsonl last:1 emitted the folded message, not the newest one:\n%s", jsonl)
	}
}

// doctor transcript numbers entries by the same rule read_transcript does, so a
// number it shows addresses the same turn there. A fold copy holding no public
// position must not push that numbering one ahead of the document's.
func TestDoctorTranscriptNumbersMatchReadTranscriptAcrossFoldCopy(t *testing.T) {
	t.Parallel()
	path, root, id, first, last := foldCopyFixture(t)

	doc, err := doctor.Transcript(context.Background(), filepath.Dir(filepath.Dir(path)), id, doctor.TranscriptOpts{})
	if err != nil {
		t.Fatalf("doctor transcript: %v", err)
	}
	var doctorNumber *int
	for i := range doc.Turns {
		if doc.Turns[i].Text == last {
			doctorNumber = doc.Turns[i].Turn
			break
		}
	}
	if doctorNumber == nil {
		t.Fatalf("doctor transcript did not render the newest message as a numbered turn")
	}

	// The same entry through read_transcript, found by its own rendered text so
	// the comparison does not reuse doctor's numbering.
	value, err := readMarkdownPage(context.Background(), path, root, "", schema.SessionMeta{}, "", nil, 0, 0)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	document := value.(MarkdownEnvelope).Content
	address := -1
	for seq := 0; seq < value.(MarkdownEnvelope).Meta.TurnsTotal; seq++ {
		page, err := readMarkdownPage(context.Background(), path, root, "", schema.SessionMeta{}, "", &seq, 0, 0)
		if err != nil || !strings.Contains(page.(MarkdownEnvelope).Content, last) {
			continue
		}
		if strings.Contains(page.(MarkdownEnvelope).Content, first) {
			continue
		}
		address = seq
		break
	}
	if address < 0 || !strings.Contains(document, last) {
		t.Fatalf("read_transcript did not render the newest message as an expandable turn")
	}
	if *doctorNumber != address {
		t.Fatalf("doctor numbers the newest message turn %d, read_transcript addresses it as %d", *doctorNumber, address)
	}
}

// The transcript tool renders through publicTranscriptData, which already
// drops transcript-only entries; the renderers also pass over one directly,
// the way they pass over an attention resolution.
func TestRenderersPassOverTranscriptOnlyEntries(t *testing.T) {
	for _, sample := range transcripttest.Entries(schematest.TranscriptOnlySamples()) {
		one := []transcript.Entry{sample}
		idx := buildResultIndex(one, 0)
		if line, ok := outlineLine(one, 0, &idx); ok {
			t.Errorf("outline gave %s a line: %q", sample.Turn.Kind, line)
		}
		var b strings.Builder
		writeEntry(&b, 0, sample, "communicate", &idx, renderOpts{})
		if b.Len() != 0 {
			t.Errorf("markdown rendered %s: %q", sample.Turn.Kind, b.String())
		}
	}
	plainTurns := schematest.TurnsWithOrphanedCall()
	plain := publicTranscriptData(transcriptDataOf(t, transcripttest.Entries(plainTurns)))
	interleaved := publicTranscriptData(transcriptDataOf(t, transcripttest.Entries(schematest.InterleaveTranscriptOnly(plainTurns))))
	wantOutline, _, _ := renderOutline(plain.Entries, 0, len(plain.Entries)-1)
	if got, _, _ := renderOutline(interleaved.Entries, 0, len(interleaved.Entries)-1); got != wantOutline {
		t.Fatalf("outline differs:\n got %q\nwant %q", got, wantOutline)
	}
	want := renderMarkdown(plain.Header, plain.Entries, 0, renderOpts{})
	if got := renderMarkdown(interleaved.Header, interleaved.Entries, 0, renderOpts{}); got != want {
		t.Fatalf("markdown differs:\n got %q\nwant %q", got, want)
	}
}

func newBucket(t testing.TB) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "evener", "projects", "test-bucket")
}

func transcriptPath(bucketDir, sessionID string) string {
	return schema.SessionTranscriptPath(bucketDir, sessionID)
}

func writeFindTranscript(t *testing.T, bucketDir, id string, created time.Time, turns ...schema.Turn) {
	t.Helper()
	transcripttest.SeedTranscript(t, bucketDir, schema.SessionMeta{ID: id, CreatedAt: created}, turns...)
}

func readMarkdownPage(ctx context.Context, path, root, ref string, meta schema.SessionMeta, rangeArg string, expandTurn *int, offsetBytes, maxBytes int) (any, error) {
	envelope, err := ReadMarkdownPage(ctx, path, root, ref, meta, MarkdownOptions{
		Range:       rangeArg,
		ExpandTurn:  expandTurn,
		OffsetBytes: offsetBytes,
		MaxBytes:    maxBytes,
	})
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func readOutline(ctx context.Context, path, root, ref, rangeArg string) (any, error) {
	envelope, err := ReadOutline(ctx, path, root, ref, OutlineOptions{Range: rangeArg})
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func readRaw(ctx context.Context, path, root, ref, rangeArg string) (any, error) {
	envelope, err := ReadRaw(ctx, path, root, ref, RawOptions{Range: rangeArg})
	if err != nil {
		return nil, err
	}
	return envelope, nil
}

func rawCommunicateCall(id, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "communicate", Arguments: json.RawMessage(args), Type: "function"}
}

func assertOrdered(t *testing.T, label, text string, fragments ...string) {
	t.Helper()
	at := 0
	for _, fragment := range fragments {
		i := strings.Index(text[at:], fragment)
		if i < 0 {
			t.Fatalf("%s = \n%s\nwant %q after position %d", label, text, fragment, at)
		}
		at += i + len(fragment)
	}
}
