package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestOpenWriterRejectsSymlinkWithoutChangingTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.jsonl")
	path := filepath.Join(dir, "transcript.jsonl")
	body := `{"kind":"header","format_version":2,"session_id":"session-a"}` + "\npartial-tail"
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	w, err := OpenWriter(path)
	if w != nil {
		_ = w.Close()
	}
	if err == nil {
		t.Fatal("OpenWriter followed a symlink")
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("ReadFile target: %v", readErr)
	}
	if string(got) != body {
		t.Fatalf("symlink target changed: got %q want %q", got, body)
	}
}

func TestTranscriptAuthorshipStrictRoundtrip(t *testing.T) {
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("author-sentinel"))
	turn.Authorship = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "sess_author", OwnerSessionID: "sess_owner", DelegateID: "dlg_author", DelegateName: "Author"}, Inherited: true}
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess_author"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	entries := readEntries(t, afero.NewOsFs(), path)
	entry := entries[0]
	if entry.Turn.Authorship == nil || *entry.Turn.Authorship != *turn.Authorship {
		t.Fatalf("authorship = %#v", entry.Turn.Authorship)
	}
	for _, raw := range []string{
		`{"kind":"entry","seq":0,"turn":{"kind":"ASSISTANT","authorship":{"author":{"kind":"agent","extra":1},"inherited":false}}}`,
		`{"kind":"entry","seq":0,"turn":{"kind":"ASSISTANT","authorship":{"author":{"kind":2},"inherited":false}}}`,
	} {
		if _, err := DecodeEntry([]byte(raw)); err == nil {
			t.Fatal("strict reader accepted malformed authorship")
		}
	}
}

// TestOpenWriterForSessionWithFS_OpenError covers the open-error path in
// OpenWriterForSessionWithFS.
func TestOpenWriterForSessionWithFS_OpenError(t *testing.T) {
	fs := afero.NewMemMapFs()
	_, _, err := OpenWriterForSessionWithFS(fs, "/nonexistent/path/transcript.jsonl", "sid")
	if err == nil {
		t.Error("OpenWriterForSessionWithFS on nonexistent path should return error")
	}
}

// TestOpenTranscriptAppendFile_NonRegular covers the non-regular-file branch: opening a device special file (which succeeds with
// O_RDWR|O_NOFOLLOW) and then detecting it is not a regular file.
func TestOpenTranscriptAppendFile_NonRegular(t *testing.T) {
	// /dev/null is a character device — open succeeds, but Stat().IsRegular()
	// returns false, triggering the "not a regular file" error.
	_, err := openTranscriptAppendFile("/dev/null")
	if err == nil {
		t.Fatal("expected error opening non-regular file as transcript")
	}
	if !errors.Is(err, identifier.ErrNotRegularFile) {
		t.Fatalf("error = %v, want identifier.ErrNotRegularFile", err)
	}
}

// TestOpenTranscriptAppendFile_NotExist covers the open-error branch: a missing path returns an error.
func TestOpenTranscriptAppendFile_NotExist(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "nope.jsonl")
	_, err := openTranscriptAppendFile(missing)
	if err == nil {
		t.Fatal("expected error for missing file")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want fs.ErrNotExist", err)
	}
}

func TestDelegateAttentionSchemaStrictRoundTrip(t *testing.T) {
	t.Parallel()
	entries := [][]byte{
		[]byte(`{"kind":"entry","seq":0,"turn":{"kind":"STEERING","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_id":"shell:job-shell:terminal-1"}}`),
		[]byte(`{"kind":"entry","seq":1,"turn":{"kind":"ATTENTION_RESOLUTION","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_resolution":{"attention_id":"shell:job-shell:terminal-1","disposition":"discarded"}}}`),
	}
	for _, raw := range entries {
		entry, err := DecodeEntry(raw)
		if err != nil {
			t.Fatalf("strict decode %s: %v", raw, err)
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("marshal decoded entry: %v", err)
		}
		if bytes.Contains(raw, []byte(`"attention_id"`)) && !bytes.Contains(encoded, []byte(`"attention_id"`)) {
			t.Fatalf("private attention identity was dropped: %s", encoded)
		}
	}
}

// Superseded entries are held in another form, and a reader must not be able to
// tell: each yields exactly what the release left, whichever fields that is.
func TestEntriesYieldWhatTheReleaseLeft(t *testing.T) {
	t.Parallel()
	ordinal := uint64(7)
	bare := Entry{Kind: "entry", Seq: 1, MachineryFlagged: true, Turn: schema.Turn{
		Kind: schema.TurnAssistant, Format: 1, TurnID: "turn_1", Message: llm.Message{Role: llm.RoleAssistant},
		ConversationProvenance: &schema.ConversationOutputProvenance{Version: 1, FrontierID: "frontier"},
	}}
	given := []Entry{bare}
	// Every other field of a turn, one at a time, beside the ones that have a place.
	turnType := reflect.TypeFor[schema.Turn]()
	for i := range turnType.NumField() {
		entry := bare
		entry.Seq = len(given) + 1
		field := reflect.ValueOf(&entry.Turn).Elem().Field(i)
		if !field.IsZero() || !setNonZero(field) {
			continue
		}
		given = append(given, entry)
	}
	copied := bare
	copied.Turn.OriginalOrdinal = &ordinal
	dated := bare
	dated.Turn.Timestamp = time.Unix(1, 0).UTC()
	given = append(given, copied, dated, Entry{Kind: "entry"})
	if len(given) < 20 {
		t.Fatalf("only %d entries to compare", len(given))
	}

	entries := EntriesOf(append([]Entry(nil), given...))
	last := Entry{Kind: "entry", Seq: 99, Turn: schema.Turn{Kind: schema.TurnCheckpoint}}
	entries.supersede(func(*Entry) {})
	entries.retained = append(entries.retained, last)

	want := append(append([]Entry(nil), given...), last)
	var forward, backward []Entry
	for i, entry := range entries.All() {
		if i != len(forward) {
			t.Fatalf("index %d for entry %d", i, len(forward))
		}
		forward = append(forward, entry)
	}
	for i, entry := range entries.Backward() {
		if i != len(want)-1-len(backward) {
			t.Fatalf("index %d for entry %d from the end", i, len(backward))
		}
		backward = append(backward, entry)
	}
	if entries.Len() != len(want) || !reflect.DeepEqual(forward, want) {
		t.Errorf("entries read forward differ from what the release left")
	}
	for i := range backward {
		if !reflect.DeepEqual(backward[i], want[len(want)-1-i]) {
			t.Errorf("entry %d read backward = %+v, want %+v", i, backward[i], want[len(want)-1-i])
		}
	}
	for i := range entries.From(len(given)) {
		if i != len(given) {
			t.Errorf("reading from the last entry reached entry %d", i)
		}
	}
}

func TestNilEntriesAreEmpty(t *testing.T) {
	t.Parallel()
	var entries *Entries
	for range entries.All() {
		t.Fatal("nil entries yielded one")
	}
	for range entries.Backward() {
		t.Fatal("nil entries yielded one backward")
	}
	if entries.Len() != 0 || entries.Retained() != nil {
		t.Fatalf("nil entries hold %d", entries.Len())
	}
}

func setNonZero(field reflect.Value) bool {
	switch field.Kind() {
	case reflect.String:
		field.SetString("set")
	case reflect.Bool:
		field.SetBool(true)
	case reflect.Int, reflect.Int64:
		field.SetInt(3)
	case reflect.Pointer:
		field.Set(reflect.New(field.Type().Elem()))
	case reflect.Slice:
		field.Set(reflect.MakeSlice(field.Type(), 1, 1))
	default:
		return false
	}
	return true
}

func TestEntriesReadAppended(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "appended.jsonl")
	writer, err := NewWriter(path, Header{SessionID: "appended"})
	if err != nil {
		t.Fatal(err)
	}
	record := func(text string) {
		t.Helper()
		if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(text)), RecordOptions{Door: DoorDurable}); err != nil {
			t.Fatal(err)
		}
	}
	readOn := func(entries *Entries, tail string) error {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return entries.ReadAppended(bytes.NewReader(append(content[entries.End():], tail...)))
	}
	record("one")
	resumed, scanned, _, err := OpenWriterForRestore(path, "appended", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	fromStart := EntriesOf(nil)
	for _, text := range []string{"two", "three"} {
		record(text)
		for _, entries := range []*Entries{scanned, fromStart} {
			if err := readOn(entries, `{"kind":"entry"`); err != nil {
				t.Fatal(err)
			}
			if entries.End() != writer.RecordedLength() {
				t.Errorf("read through %d, want %d with the torn line left alone", entries.End(), writer.RecordedLength())
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for name, entries := range map[string]*Entries{"after a scan": scanned, "from the start": fromStart} {
		var texts []string
		for _, entry := range entries.All() {
			texts = append(texts, entry.Turn.Message.Text())
		}
		if !slices.Equal(texts, []string{"one", "two", "three"}) {
			t.Errorf("%s: entries = %q", name, texts)
		}
		end := entries.End()
		if err := readOn(entries, "{not json}\n"); err == nil || entries.Len() != 3 || entries.End() != end {
			t.Errorf("%s: a corrupt record gave %v, %d entries through %d", name, err, entries.Len(), entries.End())
		}
	}
}

func TestRecordReportsOrdinalSeqAndRecordedLength(t *testing.T) {
	w, path := newRecordWriter(t)
	headerLen := w.RecordedLength()
	if headerLen <= 0 {
		t.Fatalf("a new transcript's recorded length is %d, want its header line", headerLen)
	}
	first, err := w.Record(steeringTurn("one"), RecordOptions{Door: DoorDurable})
	if err != nil || !first.Recorded || first.Ordinal != 0 || first.Seq != 0 || first.Offset != headerLen || first.Length <= 0 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	second, err := w.Record(steeringTurn("two"), RecordOptions{Door: DoorBuffered})
	if err != nil || !second.Recorded || second.Ordinal != 1 || second.Seq != 1 || second.Offset != first.Offset+first.Length {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if second.Turn.Message.Text() != "two" {
		t.Fatalf("record carries turn %+v", second.Turn)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if w.RecordedLength() != info.Size() {
		t.Fatalf("recorded length %d, file %d", w.RecordedLength(), info.Size())
	}

	// A writer resumed on the same file, while this one is open, continues
	// the ordinal and the recorded length from the shared tail.
	resumed := openSharedFileWriter(t, path)
	defer resumed.Close() //nolint:errcheck // fixture
	third, err := resumed.Record(steeringTurn("three"), RecordOptions{Door: DoorSynced})
	if err != nil || third.Ordinal != 2 || third.Seq != 2 || third.Offset != info.Size() {
		t.Fatalf("third = %+v, %v", third, err)
	}
	if w.RecordedLength() != third.Offset+third.Length || resumed.RecordedLength() != w.RecordedLength() {
		t.Fatalf("writers disagree on the recorded length: %d, %d", w.RecordedLength(), resumed.RecordedLength())
	}
	entries := readEntries(t, afero.NewOsFs(), path)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	for i, want := range []string{"one", "two", "three"} {
		if entries[i].Seq != i {
			t.Fatalf("entry %d seq = %d, want %d", i, entries[i].Seq, i)
		}
		if got := entries[i].Turn.Message.Text(); got != want {
			t.Fatalf("entry %d text = %q, want %q", i, got, want)
		}
	}
}

func TestRecordOrdinalAfterResumeCountsEntryLines(t *testing.T) {
	path := newSharedFileTranscript(t) // header plus one entry, writer closed
	w := openSharedFileWriter(t, path)
	defer w.Close() //nolint:errcheck // fixture
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if w.RecordedLength() != info.Size() {
		t.Fatalf("resumed recorded length %d, file %d", w.RecordedLength(), info.Size())
	}
	rec, err := w.Record(steeringTurn("after resume"), RecordOptions{Door: DoorDurable})
	if err != nil || rec.Ordinal != 1 {
		t.Fatalf("record after resume = %+v, %v", rec, err)
	}
}

// TestRecordOnNilAndClosedWriter covers every door on both a nil and a closed
// receiver: ordinary doors are silent no-ops that leave the file unchanged, and
// only the synced owner fails closed so it never reads a dropped write as
// durable. The locked path is covered separately by
// TestWriterAppendRechecksClosedStateAfterLock.
func TestRecordOnNilAndClosedWriter(t *testing.T) {
	cases := []struct {
		name          string
		nilWriter     bool
		door          Door
		wantClosedErr bool
	}{
		{"nil writer buffered", true, DoorBuffered, false},
		{"nil writer durable", true, DoorDurable, false},
		{"nil writer synced", true, DoorSynced, false},
		{"closed writer buffered", false, DoorBuffered, false},
		{"closed writer durable", false, DoorDurable, false},
		{"closed writer synced", false, DoorSynced, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var w *Writer
			var path string
			var before []byte
			if !tc.nilWriter {
				w, path = newRecordWriter(t)
				var err error
				before, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			}

			turn := steeringTurn("x")
			rec, err := w.Record(turn, RecordOptions{Door: tc.door})
			if tc.wantClosedErr {
				if !errors.Is(err, ErrWriterClosed) || rec.Recorded {
					t.Fatalf("Record on %s: %+v, %v; want ErrWriterClosed and not recorded", tc.name, rec, err)
				}
			} else if err != nil || rec.Recorded {
				t.Fatalf("Record on %s: %+v, %v; want a no-op", tc.name, rec, err)
			}
			if tc.nilWriter {
				if w.RecordedLength() != 0 {
					t.Fatal("a nil writer reports a recorded length")
				}
				return
			}

			_, retained, err := w.appendBatch([]schema.Turn{turn}, PlaceVerbatim, tc.door)
			if tc.wantClosedErr {
				if !errors.Is(err, ErrWriterClosed) || retained != nil {
					t.Fatalf("appendBatch on %s = (retained %v, err %v), want ErrWriterClosed", tc.name, retained, err)
				}
			} else if err != nil || retained != nil {
				t.Fatalf("appendBatch on %s = (retained %v, err %v), want the silent nil no-op", tc.name, retained, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("writes on %s changed transcript:\nbefore=%q\nafter=%q", tc.name, before, after)
			}
		})
	}
}

// Text, tool call, tool result and thinking parts survive a trip through the
// file: each line decodes to the turn that was recorded, in sequence. The file is
// read while the writer is still open, because readers follow a live session: a
// record must reach the file when it is recorded, not when the writer closes.
func TestRecordedTurnPartsRoundTripThroughTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-parts"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close() //nolint:errcheck // assertion fixture
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("Hello world")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "Let me check that."},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call-1",
					Name:      "read_file",
					Arguments: json.RawMessage(`{"path":"/tmp/foo"}`),
				}},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "call-1",
					Name:       "read_file",
					Content:    "file contents here",
				}},
			},
		}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "Let me think about this..."}},
				{Kind: llm.ContentText, Text: "Here's what I found."},
			},
		}),
	}
	for i, turn := range turns {
		if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}

	lines := readTranscriptLines(t, path)
	if len(lines) != 1+len(turns) {
		t.Fatalf("lines = %d, want header and %d entries", len(lines), len(turns))
	}
	entries := make([]Entry, len(turns))
	for i := range turns {
		entry, err := DecodeEntry([]byte(lines[1+i]))
		if err != nil {
			t.Fatalf("entry %d does not decode: %v", i, err)
		}
		if entry.Seq != i || entry.Turn.Kind != turns[i].Kind {
			t.Fatalf("entry %d = seq %d kind %q, want seq %d kind %q", i, entry.Seq, entry.Turn.Kind, i, turns[i].Kind)
		}
		entries[i] = entry
	}

	if got := entries[0].Turn.Message.Text(); got != "Hello world" {
		t.Errorf("user text = %q", got)
	}

	call := entries[1].Turn.Message.Content
	if len(call) != 2 || call[0].Text != "Let me check that." || call[1].ToolCall == nil {
		t.Fatalf("tool call turn parts = %+v", call)
	}
	if got := call[1].ToolCall; got.ID != "call-1" || got.Name != "read_file" || string(got.Arguments) != `{"path":"/tmp/foo"}` {
		t.Errorf("tool call = %+v", got)
	}

	result := entries[2].Turn.Message.Content
	if len(result) != 1 || result[0].ToolResult == nil {
		t.Fatalf("tool result turn parts = %+v", result)
	}
	if got := result[0].ToolResult; got.ToolCallID != "call-1" || got.Name != "read_file" || got.Content != "file contents here" {
		t.Errorf("tool result = %+v", got)
	}

	thinking := entries[3].Turn.Message.Content
	if len(thinking) != 2 || thinking[0].Thinking == nil || thinking[1].Text != "Here's what I found." {
		t.Fatalf("thinking turn parts = %+v", thinking)
	}
	if got := thinking[0].Thinking.Text; got != "Let me think about this..." {
		t.Errorf("thinking text = %q", got)
	}
}

const machineryBlock = "<system-notification>stored at /state/attachments/shot.png</system-notification>"

func entryTurn(part llm.ContentPart) schema.Turn {
	return schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{part}})
}

func marshalEntryLine(t *testing.T, entry Entry) []byte {
	t.Helper()
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	return raw
}

// TestAppendWritesMachineryFlaggedMarker: every entry a current build writes
// carries machinery_flagged, so readers treat its parts' Machinery flags as
// authoritative instead of inferring machinery from text shape.
func TestAppendWritesMachineryFlaggedMarker(t *testing.T) {
	fs := afero.NewMemMapFs()
	w, err := NewWriterWithFS(fs, "/machinery.jsonl", Header{SessionID: "sess-mach"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("hello")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	entries := readEntries(t, fs, "/machinery.jsonl")
	// The header line is not an entry: one entry was written.
	if len(entries) != 1 {
		t.Fatalf("entries=%d, want one entry", len(entries))
	}
	raw, err := afero.ReadFile(fs, "/machinery.jsonl")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	headerLine, entryLine, ok := bytes.Cut(raw, []byte("\n"))
	if !ok {
		t.Fatalf("transcript has no header line: %s", raw)
	}
	if bytes.Contains(headerLine, []byte("machinery_flagged")) {
		t.Fatalf("header carries machinery_flagged: %s", headerLine)
	}
	if !bytes.Contains(entryLine, []byte(`"machinery_flagged":true`)) {
		t.Fatalf("entry line lacks machinery_flagged:true: %s", entryLine)
	}
}

// TestAppendFlaggedMachineryPartRoundTrips: a producer-flagged part keeps its
// flag through the persisted bytes and the strict decode.
func TestAppendFlaggedMachineryPartRoundTrips(t *testing.T) {
	fs := afero.NewMemMapFs()
	w, err := NewWriterWithFS(fs, "/machinery.jsonl", Header{SessionID: "sess-mach"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if _, err := w.Record(entryTurn(llm.MachineryText(machineryBlock)), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	entries := readEntries(t, fs, "/machinery.jsonl")
	// The header line is not an entry: one entry was written.
	if len(entries) != 1 {
		t.Fatalf("entries=%d, want one entry", len(entries))
	}
	raw, err := afero.ReadFile(fs, "/machinery.jsonl")
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	_, entryLine, ok := bytes.Cut(raw, []byte("\n"))
	if !ok {
		t.Fatalf("transcript has no header line: %s", raw)
	}
	if !bytes.Contains(entryLine, []byte(`"machinery":true`)) {
		t.Fatalf("entry line lost the part's machinery flag: %s", entryLine)
	}
	entry := entries[0]
	if part := entry.Turn.Message.Content[0]; !part.Machinery {
		t.Fatalf("flagged part lost its machinery flag in decode: %+v", part)
	}
}

// TestDecodeEntryInfersMachineryForUnmarkedEntries: entries written before
// the flag existed carry no marker, so decode must infer machinery from the
// exact-block shape — otherwise those transcripts' machinery notes would
// surface in reloaded bubbles under flag-only filtering.
func TestDecodeEntryInfersMachineryForUnmarkedEntries(t *testing.T) {
	line := marshalEntryLine(t, Entry{Kind: "entry", Seq: 3, Turn: entryTurn(llm.ContentPart{Kind: llm.ContentText, Text: machineryBlock})})
	if strings.Contains(string(line), "machinery_flagged") {
		t.Fatalf("fixture unexpectedly carries the marker: %s", line)
	}
	entry, err := DecodeEntry(line)
	if err != nil {
		t.Fatalf("DecodeEntry: %v", err)
	}
	if part := entry.Turn.Message.Content[0]; !part.Machinery {
		t.Fatalf("unmarked entry's block-shaped part = %+v, want the pre-flag inference to flag it", part)
	}
}

// TestDecodeEntryHonorsMachineryFlaggedMarker: in a marked entry the flags
// are authoritative. An unflagged block-shaped part is a user pasting the
// block verbatim and must stay unflagged — this is exactly the paste the
// shape-based filter used to eat.
func TestDecodeEntryHonorsMachineryFlaggedMarker(t *testing.T) {
	marked := Entry{Kind: "entry", Seq: 4, MachineryFlagged: true, Turn: entryTurn(llm.ContentPart{Kind: llm.ContentText, Text: machineryBlock})}
	line := marshalEntryLine(t, marked)
	if !strings.Contains(string(line), `"machinery_flagged":true`) {
		t.Fatalf("fixture lacks the marker: %s", line)
	}
	entry, err := DecodeEntry(line)
	if err != nil {
		t.Fatalf("DecodeEntry rejected a flagged entry: %v", err)
	}
	if !entry.MachineryFlagged {
		t.Fatal("marker lost in decode")
	}
	if part := entry.Turn.Message.Content[0]; part.Machinery {
		t.Fatalf("marked entry's block-shaped part = %+v, want a verbatim paste to stay unflagged", part)
	}
}

// maxRecordPayload is the guard's ceiling for one record's payload. Main's
// Writer enforces no record budget (the writer-side check is candidate-only in
// #6866), so this is the size a resume must be able to frame, not a limit the
// append path applies.
const maxRecordPayload = 4 << 10

// spellingToolCallTurn builds a tool call whose exact bytes outrun their canonical form.
func spellingToolCallTurn(t *testing.T, exact string) schema.Turn {
	t.Helper()
	call := llm.ToolCallData{ID: "call_budget", Name: "write_file"}
	call.Arguments, call.ArgumentsSpelling = llm.NormalizeToolArguments([]byte(exact))
	if call.ArgumentsSpelling == "" {
		t.Fatalf("fixture arguments %q do not need a second spelling", exact)
	}
	return schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &call},
	}})
}

// TestToolCallSpellingColdReplaysExactly is issue #6897's first acceptance
// point: a record carrying both argument representations cold-replays to the
// caller's exact bytes.
func TestToolCallSpellingColdReplaysExactly(t *testing.T) {
	exact := `{` + strings.Repeat(" ", 2500) + `"content" : "<a&b> \"quoted\"\nline", "path" : "x.png" }`
	turn := spellingToolCallTurn(t, exact)
	wantCanonical := string(turn.Message.Content[0].ToolCall.Arguments)
	w, path := newRecordWriter(t)
	if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("transcript holds %d lines, want the header and the tool call", len(lines))
	}
	entryLine := []byte(lines[1])
	for _, field := range []string{`"arguments":`, `"arguments_spelling":`} {
		if !bytes.Contains(entryLine, []byte(field)) {
			t.Fatalf("record does not carry %s alongside its exact spelling: %s", field, entryLine)
		}
	}
	cold, entries, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatalf("cold replay: %v", err)
	}
	t.Cleanup(func() { _ = cold.Close() })
	if len(entries) != 1 || len(entries[0].Turn.Message.Content) != 1 {
		t.Fatalf("cold replay returned %d entries, want the one tool call", len(entries))
	}
	if call := entries[0].Turn.Message.Content[0].ToolCall; call == nil || call.WireArguments() != exact || call.SentArguments() != wantCanonical {
		t.Fatalf("cold replay call = %+v, want exact %q and canonical %q", call, exact, wantCanonical)
	}
}

// TestOverLimitToolCallKeepsEarlierAndLaterRecordsRecoverable is issue #6897's
// second acceptance point, pinned to main's live contract. Main's Writer has no
// record budget, so the over-limit turn appends and a whole-file Scan stops at
// it with ErrLineTooLong, while a range reader that drains the bad line still
// decodes both neighbours. The writer-side rejection the issue asks for is
// candidate-only in #6866; a PR that adds it must update this test.
func TestOverLimitToolCallKeepsEarlierAndLaterRecordsRecoverable(t *testing.T) {
	w, path := newRecordWriter(t)
	before, err := w.Record(steeringTurn("before the over-limit call"), RecordOptions{Door: DoorDurable})
	if err != nil || !before.Recorded {
		t.Fatalf("record before = %+v, %v", before, err)
	}
	beforeLen := w.RecordedLength()
	over := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:        "call_over",
			Name:      "write_file",
			Arguments: json.RawMessage(`{"content":"` + strings.Repeat("x", maxRecordPayload+64) + `"}`),
		},
	}}})
	overRec, overErr := w.Record(over, RecordOptions{Door: DoorDurable})
	if overErr != nil || !overRec.Recorded {
		t.Fatalf("main's writer has no record budget, so the over-limit turn must append: %+v, %v", overRec, overErr)
	}
	if overRec.Length-1 <= maxRecordPayload {
		t.Fatalf("fixture record holds %d payload bytes, want over the %d bound", overRec.Length-1, maxRecordPayload)
	}
	if got := w.RecordedLength(); got != beforeLen+overRec.Length {
		t.Fatalf("accepted over-limit record moved the recorded length to %d, want %d", got, beforeLen+overRec.Length)
	}
	if after, err := w.Record(steeringTurn("after the over-limit call"), RecordOptions{Door: DoorDurable}); err != nil || !after.Recorded {
		t.Fatalf("record after = %+v, %v", after, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if got, want := int64(len(data)), w.RecordedLength(); got != want {
		t.Fatalf("file holds %d bytes, recorded length %d", got, want)
	}
	var lineErr *LineError
	if _, scanErr := Scan(context.Background(), bytes.NewReader(data), maxRecordPayload, nil); !errors.Is(scanErr, ErrLineTooLong) ||
		!errors.As(scanErr, &lineErr) || lineErr.Line != 3 {
		t.Fatalf("scan over the appended over-limit record = %v, want ErrLineTooLong at line 3", scanErr)
	}
	// A range reader keeps its own ReadLine loop and resumes past the drained
	// over-limit record, which is how the good lines stay recoverable.
	reader := bufio.NewReader(bytes.NewReader(data))
	var texts []string
	overLimit := 0
	for i := 0; ; i++ {
		line, complete, _, readErr := ReadLine(reader, maxRecordPayload)
		if errors.Is(readErr, ErrLineTooLong) {
			overLimit++
			continue
		}
		if readErr != nil {
			t.Fatalf("read transcript: %v", readErr)
		}
		if !complete {
			break
		}
		if i == 0 { // header
			continue
		}
		entry, decodeErr := DecodeEntry(line)
		if decodeErr != nil {
			t.Fatalf("decode entry: %v", decodeErr)
		}
		texts = append(texts, entry.Turn.Message.Text())
	}
	if overLimit != 1 {
		t.Fatalf("reader reported %d over-limit lines, want the one the writer appended", overLimit)
	}
	if len(texts) != 2 || texts[0] != "before the over-limit call" || texts[1] != "after the over-limit call" {
		t.Fatalf("recovered texts = %q, want both records around the over-limit line", texts)
	}
}

// The writer only produces a string arguments_spelling, so these tests write
// through it, then swap the placeholder for an object-form value on disk.
const (
	damagedSpellingPlaceholder = "DAMAGED_SPELLING_PLACEHOLDER"
	spelledArguments           = `{"path":"a.png","intent":"read a.png"}`
	spelledDigest              = `0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef`
)

func spelledToolCallTurn() schema.Turn {
	return schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:                "call_spelling",
			Name:              "read_file",
			Arguments:         json.RawMessage(spelledArguments),
			ArgumentsSpelling: llm.Spelling(damagedSpellingPlaceholder),
		},
	}}})
}

// replaceSpelling swaps the marshaled placeholder token for the raw spelling
// value, so the bytes carry spelling exactly as given.
func replaceSpelling(t *testing.T, data []byte, spelling string) []byte {
	t.Helper()
	token := []byte(`"arguments_spelling":"` + damagedSpellingPlaceholder + `"`)
	if n := bytes.Count(data, token); n != 1 {
		t.Fatalf("data carries %d spelling placeholders, want 1", n)
	}
	return bytes.Replace(data, token, []byte(`"arguments_spelling":`+spelling), 1)
}

// writeSpelledFile writes one transcript whose tool call carries spelling.
func writeSpelledFile(t *testing.T, spelling string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "damaged-spelling.transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "034DamagedSpelling"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(spelledToolCallTurn(), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if err := os.WriteFile(path, replaceSpelling(t, data, spelling), 0o600); err != nil {
		t.Fatalf("rewrite transcript: %v", err)
	}
	return path
}

// TestColdOpenToleratesDamagedOptionalArgumentsSpelling pins the invariant:
// damage to any optional spelling field must not quarantine a record whose
// structured arguments are intact. Each case cold-opens a real file through
// OpenWriterForSession and gets the replayed arguments back byte for byte. The
// final subtest holds that tolerance to the spelling field.
func TestColdOpenToleratesDamagedOptionalArgumentsSpelling(t *testing.T) {
	cases := []struct {
		name     string
		spelling string
	}{
		{"damaged digest", `{"sha256":17,"edits":[{"at":0,"bytes":"IA=="}]}`},
		{"damaged edit offset", `{"sha256":"` + spelledDigest + `","edits":[{"at":1.5,"bytes":"IA=="}]}`},
		{"damaged edit payload", `{"sha256":"` + spelledDigest + `","edits":[{"at":0,"bytes":"!!not-base64!!"}]}`},
		{"edits not an array", `{"sha256":"` + spelledDigest + `","edits":{"at":0}}`},
		{"primitive spelling", `17`},
		{"array spelling", `[]`},
		{"null spelling", `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const sessionID = "034DamagedSpelling"
			resumed, entries, err := OpenWriterForSession(writeSpelledFile(t, tc.spelling), sessionID)
			if err != nil {
				t.Fatalf("OpenWriterForSession over a %s: %v", tc.name, err)
			}
			defer func() { _ = resumed.Close() }()
			if len(entries) != 1 {
				t.Fatalf("entries = %d, want the one spelled entry", len(entries))
			}
			parts := entries[0].Turn.Message.Content
			if len(parts) != 1 || parts[0].ToolCall == nil {
				t.Fatalf("content = %+v, want the one tool call", parts)
			}
			if got := parts[0].ToolCall.SentArguments(); got != spelledArguments {
				t.Fatalf("SentArguments() = %q, want the intact structured %q", got, spelledArguments)
			}
			if got, wire := parts[0].ToolCall.ArgumentsSpelling, parts[0].ToolCall.WireArguments(); got != "" || wire != spelledArguments {
				t.Fatalf("spelling = %q, WireArguments() = %q, want discarded and %q", got, wire, spelledArguments)
			}
		})
	}

	t.Run("unknown member still rejected", func(t *testing.T) {
		path := writeSpelledFile(t, `{"sha256":17,"edits":[{"at":1.5,"bytes":"!!"}]}`)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read transcript: %v", err)
		}
		unknown := bytes.Replace(data, []byte(`"tool_call":{`), []byte(`"tool_call":{"argumnts":{},`), 1)
		if bytes.Equal(unknown, data) {
			t.Fatalf("no tool_call object to wrap: %s", data)
		}
		if err := os.WriteFile(path, unknown, 0o600); err != nil {
			t.Fatalf("rewrite transcript: %v", err)
		}
		if _, _, err := OpenWriterForSession(path, "034DamagedSpelling"); err == nil {
			t.Fatalf("OpenWriterForSession accepted an unknown member beside arguments")
		}
	})
}

func newPlacementWriter(t *testing.T) *Writer {
	t.Helper()
	w, _ := newRecordWriter(t)
	return w
}

func recordPlaced(t *testing.T, w *Writer, turn schema.Turn, p Placement) schema.Turn {
	t.Helper()
	r, err := w.Record(turn, RecordOptions{Door: DoorBuffered, Place: p})
	if err != nil || !r.Recorded {
		t.Fatalf("record: %+v, %v", r, err)
	}
	return r.Turn
}

func completionTurn() schema.Turn {
	return schema.NewTurn(schema.TurnCompletion, llm.Message{Role: llm.RoleUser})
}

func TestPlacementFollowsTheRunningExecutionGapAndPrelude(t *testing.T) {
	w := newPlacementWriter(t)
	rec := func(p Placement) schema.Turn {
		t.Helper()
		turn := recordPlaced(t, w, steeringTurn("x"), p)
		if turn.Format != schema.TurnFormatIdentity {
			t.Fatalf("format marker missing: %+v", turn)
		}
		return turn
	}
	p1, p2 := rec(PlaceSession), rec(PlaceSession)
	if p1.TurnID != appwire.SystemPreludeTurnID || p1.TurnKind != schema.TurnSpanPrelude || p2.TurnID != p1.TurnID || p2.TurnKind != "" {
		t.Fatalf("prelude = %+v, %+v", p1, p2)
	}
	w.BeginExecution("turn_m1", false)
	if w.RunningTurnID() != "turn_m1" {
		t.Fatalf("running = %q", w.RunningTurnID())
	}
	e1, e2 := rec(PlaceSession), rec(PlaceAsync)
	if e1.TurnID != "turn_m1" || e1.TurnKind != schema.TurnSpanExecution || e2.TurnID != "turn_m1" || e2.TurnKind != "" {
		t.Fatalf("execution = %+v, %+v", e1, e2)
	}
	done := recordPlaced(t, w, completionTurn(), PlaceCompletion)
	if done.TurnID != "turn_m1" || done.TurnKind != "" || w.RunningTurnID() != "" {
		t.Fatalf("completion = %+v, running %q", done, w.RunningTurnID())
	}
	g1, g2 := rec(PlaceSession), rec(PlaceSession)
	if !strings.HasPrefix(g1.TurnID, "t_") || g1.TurnKind != schema.TurnSpanGap || g2.TurnID != g1.TurnID || g2.TurnKind != "" {
		t.Fatalf("gap = %+v, %+v", g1, g2)
	}
	d := rec(PlaceAsync)
	if !strings.HasPrefix(d.TurnID, "t_") || d.TurnID == g1.TurnID || d.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("idle async = %+v", d)
	}
	g3 := rec(PlaceSession)
	if g3.TurnID == g1.TurnID || g3.TurnKind != schema.TurnSpanGap {
		t.Fatalf("a delivery entry must close the gap: %+v", g3)
	}
	if again := rec(PlaceSession); again.TurnID != g3.TurnID || again.TurnKind != "" {
		t.Fatalf("second gap entry = %+v", again)
	}
	explicit := rec(PlaceInTurn("turn_m7"))
	if explicit.TurnID != "turn_m7" || explicit.TurnKind != "" {
		t.Fatalf("explicit = %+v", explicit)
	}
	if g4 := rec(PlaceSession); g4.TurnID == g3.TurnID || g4.TurnKind != schema.TurnSpanGap {
		t.Fatalf("an entry of another turn must close the gap: %+v", g4)
	}
	w.BeginExecution("turn_m8", false)
	if e := rec(PlaceSession); e.TurnID != "turn_m8" || e.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("second execution = %+v", e)
	}
	if p := rec(PlaceSession); p.TurnID == appwire.SystemPreludeTurnID {
		t.Fatal("an execution must end the prelude")
	}
}

func TestVerbatimPlacementWritesTheTurnAsGiven(t *testing.T) {
	w := newPlacementWriter(t)
	copied := steeringTurn("copy")
	copied.TurnID, copied.Format, copied.TurnKind = "turn_m9", schema.TurnFormatIdentity, schema.TurnSpanExecution
	if got := recordPlaced(t, w, copied, PlaceVerbatim); got.TurnID != "turn_m9" || got.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("verbatim = %+v", got)
	}
	if got := recordPlaced(t, w, steeringTurn("legacy copy"), PlaceVerbatim); got.Format != 0 || got.TurnID != "" || got.TurnKind != "" {
		t.Fatalf("verbatim stamped a legacy copy: %+v", got)
	}
	// Copies leave the prelude and gap state alone.
	if got := recordPlaced(t, w, steeringTurn("startup"), PlaceSession); got.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("after verbatim copies = %+v", got)
	}
}

func TestCompletionWithNoRunningExecutionRecordsNothing(t *testing.T) {
	w := newPlacementWriter(t)
	r, err := w.Record(completionTurn(), RecordOptions{Door: DoorDurable, Place: PlaceCompletion})
	if err != nil || r.Recorded {
		t.Fatalf("completion without an execution = %+v, %v", r, err)
	}
}

// beginExecution admits a turn before its first entry is recorded — a
// rejected input (a budget-exhausted start, say) can complete an execution
// that never recorded anything. That completion must not become an orphan
// entry: the running turn is still "fresh" (place already special-cases it
// above), so the completion is skipped exactly as with no execution at all.
func TestCompletionOfAFreshExecutionRecordsNothing(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m5", false)
	r, err := w.Record(completionTurn(), RecordOptions{Door: DoorDurable, Place: PlaceCompletion})
	if err != nil || r.Recorded {
		t.Fatalf("completion of a fresh execution = %+v, %v", r, err)
	}
}

func TestReopenedExecutionDoesNotRestampTurnKind(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m3", true)
	reopen := schema.NewTurn(schema.TurnReopen, llm.Message{Role: llm.RoleUser})
	if got := recordPlaced(t, w, reopen, PlaceSession); got.TurnID != "turn_m3" || got.TurnKind != "" {
		t.Fatalf("reopen marker = %+v", got)
	}
}

func TestResumedTailIsNotInThePrelude(t *testing.T) {
	path := newSharedFileTranscript(t)
	w := openSharedFileWriter(t, path)
	defer w.Close() //nolint:errcheck // fixture
	if got := recordPlaced(t, w, steeringTurn("after resume"), PlaceSession); got.TurnKind != schema.TurnSpanGap {
		t.Fatalf("resume startup entry = %+v; want a gap turn", got)
	}
}

func TestAsyncRecordAfterCompletionTakesADeliveryTurn(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m4", false)
	recordPlaced(t, w, steeringTurn("in turn"), PlaceSession)
	recordPlaced(t, w, completionTurn(), PlaceCompletion)
	late, err := w.Record(steeringTurn("late attention"), RecordOptions{Door: DoorSynced, Place: PlaceAsync})
	if err != nil || late.Turn.TurnID == "turn_m4" || late.Turn.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("late async write = %+v, %v", late.Turn, err)
	}
}

func TestColdWriterOnASharedFileTakesADeliveryTurnMidExecution(t *testing.T) {
	path := newSharedFileTranscript(t)
	session := openSharedFileWriter(t, path)
	defer session.Close() //nolint:errcheck // fixture
	session.BeginExecution("turn_m5", false)
	recordPlaced(t, session, steeringTurn("running"), PlaceSession)
	cold := openSharedFileWriter(t, path)
	r, err := cold.Record(steeringTurn("cold"), RecordOptions{Door: DoorSynced, Place: PlaceDelivery})
	if closeErr := cold.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || r.Turn.TurnKind != schema.TurnSpanDelivery || r.Turn.TurnID == "turn_m5" {
		t.Fatalf("cold = %+v, %v", r.Turn, err)
	}
	if after := recordPlaced(t, session, steeringTurn("still running"), PlaceSession); after.TurnID != "turn_m5" || after.TurnKind != "" {
		t.Fatalf("the execution span must continue after a cold write: %+v", after)
	}
}

func TestPlacementStateAdvancesOnlyForRecordedEntries(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m6", false)
	w.mu.Lock()
	w.poisoned = true // every append now fails without recording
	w.mu.Unlock()
	if r, err := w.Record(steeringTurn("lost"), RecordOptions{Place: PlaceSession}); err == nil || r.Recorded {
		t.Fatalf("poisoned append = %+v, %v", r, err)
	}
	w.mu.Lock()
	w.poisoned = false
	w.mu.Unlock()
	if got := recordPlaced(t, w, steeringTurn("first recorded"), PlaceSession); got.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("the first recorded entry must carry the TurnKind the lost one never recorded: %+v", got)
	}
}

func TestPreludeSurvivesAResumeBetweenHeaderAndTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	var resumed *Writer
	fs := afterFirstWriteFs{Fs: afero.NewOsFs(), afterFirstWrite: func() {
		var err error
		if resumed, _, err = OpenWriterForSession(path, sharedFileHeader.SessionID); err != nil {
			t.Fatalf("resume a transcript while it is created: %v", err)
		}
	}}
	w, err := newWriterFS(fs, path, sharedFileHeader, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	t.Cleanup(func() { _ = resumed.Close() })
	if p := recordPlaced(t, w, steeringTurn("x"), PlaceSession); p.TurnID != appwire.SystemPreludeTurnID {
		t.Fatalf("a new transcript's first entry is in turn %q (%s), want the prelude", p.TurnID, p.TurnKind)
	}
}

func TestPlaceInTurnRefusesAnEmptyTurnID(t *testing.T) {
	w := newPlacementWriter(t)
	r, err := w.Record(steeringTurn("x"), RecordOptions{Door: DoorBuffered, Place: PlaceInTurn("")})
	if err == nil || r.Recorded {
		t.Fatalf("an entry placed in an unnamed turn = %+v, %v; want refused", r, err)
	}
}

// A standalone delivery that lands WHILE the prelude is open ends it: a
// delivery is a turn of its own, so the session's later pre-execution writes
// must not rejoin the prelude's id and put one id on two spans another turn
// separates. They share a new gap turn instead, distinct from both.
//
// The other delivery tests deliver into idle prose, after an execution has
// already cleared the prelude, so none of them exercises this window.
func TestDeliveryWhileThePreludeIsOpenStartsAGapTurn(t *testing.T) {
	w := newPlacementWriter(t)
	first := recordPlaced(t, w, steeringTurn("startup"), PlaceSession)
	if first.TurnID != appwire.SystemPreludeTurnID || first.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("the fresh transcript's first write = %+v, want the prelude", first)
	}
	delivery := recordPlaced(t, w, steeringTurn("delivered"), PlaceDelivery)
	if delivery.TurnID == first.TurnID || delivery.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("delivery while the prelude is open = %+v, want a delivery turn of its own", delivery)
	}
	g1 := recordPlaced(t, w, steeringTurn("after one"), PlaceSession)
	if g1.TurnID == first.TurnID || g1.TurnID == delivery.TurnID {
		t.Fatalf("a session write after a delivery rejoined turn %q; want a gap turn distinct from the prelude %q and the delivery %q",
			g1.TurnID, first.TurnID, delivery.TurnID)
	}
	if g1.TurnKind != schema.TurnSpanGap {
		t.Fatalf("the first write after a delivery = %+v, want a gap turn", g1)
	}
	g2 := recordPlaced(t, w, steeringTurn("after two"), PlaceSession)
	if g2.TurnID != g1.TurnID || g2.TurnKind != "" {
		t.Fatalf("the second write after a delivery = %+v, want to join the gap turn %q", g2, g1.TurnID)
	}
}

func TestBeginExecutionIgnoresAnEmptyTurnID(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m1", false)
	w.BeginExecution("", false)
	if got := w.RunningTurnID(); got != "turn_m1" {
		t.Fatalf("running = %q after an unnamed BeginExecution, want turn_m1", got)
	}
}

func statusEntry(kind schema.TurnKind, turnID string, span schema.TurnSpanKind, status schema.TurnCompletionStatus) Entry {
	turn := schema.Turn{Kind: kind, TurnID: turnID, TurnKind: span, Format: schema.TurnFormatIdentity}
	if kind == schema.TurnCompletion {
		turn.Completion = &schema.TurnCompletionInfo{Status: status}
	}
	return Entry{Kind: "entry", Turn: turn}
}

func TestExecutionTurnsAndWhichAreOpen(t *testing.T) {
	entries := []Entry{
		{Kind: "entry", Turn: schema.Turn{Kind: schema.TurnUserInput}}, // legacy: ignored
		statusEntry(schema.TurnUserInput, "turn_m1", schema.TurnSpanExecution, ""),
		statusEntry(schema.TurnCompletion, "turn_m1", "", schema.TurnCompleted),
		statusEntry(schema.TurnUserInput, "t_open", schema.TurnSpanExecution, ""),
		statusEntry(schema.TurnHookCompleted, "t_gap", schema.TurnSpanGap, ""),
		statusEntry(schema.TurnUserInput, "turn_m2", schema.TurnSpanExecution, ""),
		statusEntry(schema.TurnCompletion, "turn_m2", "", schema.TurnFailed),
		statusEntry(schema.TurnReopen, "turn_m2", "", ""),
		statusEntry(schema.TurnUserInput, "turn_m3", schema.TurnSpanExecution, ""),
		statusEntry(schema.TurnCompletion, "turn_m3", "", schema.TurnInterrupted),
		statusEntry(schema.TurnReopen, "turn_m3", "", ""),
		statusEntry(schema.TurnCompletion, "turn_m3", "", schema.TurnCompleted),
	}
	executions := ExecutionTurns(slices.All(entries))
	want := map[string]bool{"turn_m1": false, "t_open": true, "turn_m2": true, "turn_m3": false}
	if !reflect.DeepEqual(executions, want) {
		t.Fatalf("execution turns = %v, want %v", executions, want)
	}
}

// A fold's rewrite re-appends a persisted pair as a copy carrying
// OriginalOrdinal, its first entry restamped with the turn's TurnKind exactly
// as the original was (conversation.Recorder.SettlePair). A copy of an
// already-completed turn's opening entry must not resurrect it as open: the
// copy is not a new start, and nothing after it in the file completes it
// again.
func TestExecutionTurnsIgnoresAFoldsCopyOfACompletedTurn(t *testing.T) {
	completedCopy := statusEntry(schema.TurnUserInput, "turn_m1", schema.TurnSpanExecution, "")
	ordinal := uint64(0)
	completedCopy.Turn.OriginalOrdinal = &ordinal
	entries := []Entry{
		statusEntry(schema.TurnUserInput, "turn_m1", schema.TurnSpanExecution, ""),
		statusEntry(schema.TurnCompletion, "turn_m1", "", schema.TurnCompleted),
		statusEntry(schema.TurnUserInput, "turn_m2", schema.TurnSpanExecution, ""),
		// A fold running mid-turn_m2 re-appends turn_m1's still-unpruned
		// opening pair after the fold's markers.
		completedCopy,
	}
	executions := ExecutionTurns(slices.All(entries))
	want := map[string]bool{"turn_m1": false, "turn_m2": true}
	if !reflect.DeepEqual(executions, want) {
		t.Fatalf("execution turns = %v, want %v (a fold copy resurrected turn_m1 as open)", executions, want)
	}
}
