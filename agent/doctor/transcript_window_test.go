package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// windowDecodes counts the entries and bytes the last:N read hands its strict
// decoder.
var windowDecodes, windowDecodedBytes atomic.Int64

// countWindowDecodes routes the window reader's strict decoder through a
// counter for the rest of the test.
func countWindowDecodes(t *testing.T) {
	t.Helper()
	windowDecodes.Store(0)
	windowDecodedBytes.Store(0)
	old := decodeDoctorTranscriptEntry
	decodeDoctorTranscriptEntry = func(line []byte) (transcript.Entry, error) {
		windowDecodes.Add(1)
		windowDecodedBytes.Add(int64(len(line)))
		return transcript.DecodeEntry(line)
	}
	t.Cleanup(func() { decodeDoctorTranscriptEntry = old })
}

// writeWindowSession writes a session whose transcript carries the given turns
// plus a raw tail appended after the writer closes.
func writeWindowSession(t *testing.T, turns []schema.Turn, tail string) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	if tail != "" {
		path := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(tail); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return base, sid
}

// windowFixtureTurns is a conversation with the entry shapes a last:N window
// boundary can cut: a tool call and its result, a non-public attention
// resolution, a transcript-only completion, and a compaction fold copy that
// ends the file without holding a turn of its own.
func windowFixtureTurns() []schema.Turn {
	fold := uint64(1)
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText("a1"), toolCall("shell", `{"command":"echo a"}`),
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("shell", "r1", false),
		}}},
		{Kind: schema.TurnAttentionResolution, AttentionResolution: &schema.AttentionResolutionInfo{}},
		{Kind: schema.TurnCompletion, Message: llm.Message{Role: llm.RoleAssistant}},
		schema.NewTurn(schema.TurnUserInput, llm.User("u5")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText("a6"), toolCall("communicate", `{"message":"done"}`),
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("communicate", "ok", false),
		}}},
		{Kind: schema.TurnUserInput, OriginalOrdinal: &fold, Message: llm.User("fold-copy")},
	}
}

// fullDecodeTranscriptReference is the retired full-decode-then-window
// implementation, kept as the oracle the windowed read must match.
func fullDecodeTranscriptReference(t *testing.T, base, selector, spec string) TranscriptResult {
	t.Helper()
	paths, err := Locate(base, selector)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := loadRecordedTranscriptContext(context.Background(), paths.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	resultTool := resolveResultTool(paths)
	turnOf := make([]int, len(doc.Entries))
	var turnStarts []int
	for i, e := range doc.Entries {
		turnOf[i] = -1
		if e.Turn.InPublicTranscript() {
			turnOf[i] = len(turnStarts)
			turnStarts = append(turnStarts, i)
		}
	}
	total := len(turnStarts)
	lo, hi, rendered := 0, len(doc.Entries), total
	var warning string
	raw := spec
	spec = strings.TrimSpace(raw)
	if spec != "" {
		first, last, err := turnwindow.Parse(spec, total)
		switch {
		case err != nil:
			warning = fmt.Sprintf("invalid range %q; rendered the whole transcript instead. Accepted: %s", raw, turnwindow.Grammar)
		case last < first:
			lo, hi, rendered = 0, 0, 0
		default:
			rendered = last - first + 1
			if first > 0 {
				lo = turnStarts[first]
			}
			if last+1 < total {
				hi = turnStarts[last+1]
			}
		}
	}
	res := TranscriptResult{
		SessionID:     paths.SessionID,
		ResultTool:    resultTool,
		TurnsTotal:    total,
		TurnsRendered: rendered,
		RangeWarning:  warning,
		Elided:        total - rendered,
	}
	for i := lo; i < hi; i++ {
		ts := summarizeTurn(doc.Entries[i], resultTool, DefaultTextMax)
		if turnOf[i] >= 0 {
			ts.Turn = &turnOf[i]
		}
		res.Turns = append(res.Turns, ts)
	}
	return res
}

// TestTranscriptLastNDecodesOnlyTheWindow pins the point of the windowed read:
// a small last:N window of a large transcript decodes only the window's
// entries, not the whole document.
func TestTranscriptLastNDecodesOnlyTheWindow(t *testing.T) {
	const bodyBytes = 8 << 10
	turns := make([]schema.Turn, 40)
	bodies := make([]string, len(turns))
	for i := range turns {
		bodies[i] = fmt.Sprintf("body-%02d-", i) + strings.Repeat("x", bodyBytes)
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.User(bodies[i]))
	}
	base, sid := writeWindowSession(t, turns, "")
	path := filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	countWindowDecodes(t)
	res, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:2"})
	if err != nil {
		t.Fatal(err)
	}
	if res.TurnsTotal != len(turns) || res.TurnsRendered != 2 || len(res.Turns) != 2 {
		t.Fatalf("last:2 totals = %d/%d/%d, want %d/2/2", res.TurnsTotal, res.TurnsRendered, len(res.Turns), len(turns))
	}
	if want := fmt.Sprintf("body-%02d-", len(bodies)-1); !strings.HasPrefix(res.Turns[1].Text, want) {
		t.Fatalf("last:2 rendered the wrong final turn")
	}

	decodes := windowDecodes.Load()
	decoded := windowDecodedBytes.Load()
	if decodes != 2 {
		t.Fatalf("last:2 decoded %d entries, want only the 2-entry window", decodes)
	}
	if decoded > info.Size()/4 {
		t.Fatalf("last:2 decoded %d of %d transcript bytes", decoded, info.Size())
	}
	t.Logf("last:2 decoded %d entries (%d bytes) of %d bytes", decodes, decoded, info.Size())
}

// TestTranscriptLastNMatchesFullDecode proves the windowed read's result is
// byte-identical to the full-decode-then-window answer for every window shape
// a last:N spec can select.
func TestTranscriptLastNMatchesFullDecode(t *testing.T) {
	fixtures := []struct {
		name  string
		turns []schema.Turn
		tail  string
	}{
		{name: "empty"},
		{name: "single", turns: []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("only"))}},
		{name: "mixed", turns: windowFixtureTurns()},
		{name: "mixed-torn-tail", turns: windowFixtureTurns(), tail: `{"kind":"entry","seq":99`},
		{name: "mixed-blank-lines", turns: windowFixtureTurns(), tail: "\n\n"},
		{name: "trailing-completion", turns: []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
			{Kind: schema.TurnCompletion, Message: llm.Message{Role: llm.RoleAssistant}},
		}},
		{name: "leading-attention", turns: []schema.Turn{
			{Kind: schema.TurnAttentionResolution, AttentionResolution: &schema.AttentionResolutionInfo{}},
			schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
			schema.NewTurn(schema.TurnUserInput, llm.User("u1")),
		}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			base, sid := writeWindowSession(t, fixture.turns, fixture.tail)
			countWindowDecodes(t)
			for _, spec := range []string{"last:1", "last:2", "last:3", "last:6", "last:7", "last:99"} {
				windowDecodes.Store(0)
				got, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: spec})
				if err != nil {
					t.Fatalf("%s: %v", spec, err)
				}
				want := fullDecodeTranscriptReference(t, base, sid, spec)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s differs from the full decode:\nwindowed: %#v\nfull:     %#v", spec, got, want)
				}
				if want.TurnsTotal > 0 && want.TurnsRendered < want.TurnsTotal && windowDecodes.Load() == 0 {
					t.Fatalf("%s did not read through the transcript window", spec)
				}
			}
		})
	}
}

// TestTranscriptLastNCorruptLines pins the corrupt-line policy the windowed
// read shares with PR 8565's range reads: a corrupt line keeps the whole-file
// reader's error even outside the window, while a schema-invalid line outside
// the window is tolerated because the read never decodes it.
func TestTranscriptLastNCorruptLines(t *testing.T) {
	t.Run("syntactically corrupt line", func(t *testing.T) {
		base, sid := writeWindowSession(t, windowFixtureTurns(), "{not-json\n")
		_, fullErr := loadRecordedTranscriptContext(context.Background(), filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl"))
		if fullErr == nil {
			t.Fatal("full read accepted a corrupt line")
		}
		_, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:1"})
		if err == nil {
			t.Fatal("windowed read tolerated a syntactically corrupt line")
		}
		var gotLine, wantLine *transcript.LineError
		if !errors.As(err, &gotLine) || !errors.As(fullErr, &wantLine) {
			t.Fatalf("windowed error %T / full error %T are not line errors", err, fullErr)
		}
		if gotLine.Line != wantLine.Line {
			t.Fatalf("windowed line %d, full read line %d", gotLine.Line, wantLine.Line)
		}
	})

	// The skim counts a schema-invalid line by its parsed kind, so the line
	// sits before a valid final entry to stay outside a last:1 window.
	schemaInvalid := `{"kind":"entry","seq":90,"turn":{"unknown":true}}` + "\n"
	invalidTail := schemaInvalid + windowEntryLine(t, schema.NewTurn(schema.TurnUserInput, llm.User("last")))
	t.Run("schema-invalid line outside the window", func(t *testing.T) {
		base, sid := writeWindowSession(t, windowFixtureTurns(), invalidTail)
		if _, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:1"}); err != nil {
			t.Fatalf("windowed read failed on an out-of-window schema-invalid line: %v", err)
		}
		if _, err := loadRecordedTranscriptContext(context.Background(), filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl")); err == nil {
			t.Fatal("full read accepted a schema-invalid line")
		}
	})

	t.Run("schema-invalid line in the window", func(t *testing.T) {
		base, sid := writeWindowSession(t, windowFixtureTurns(), invalidTail)
		if _, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:2"}); err == nil {
			t.Fatal("windowed read tolerated a schema-invalid line in its window")
		}
	})
}

// windowEntryLine writes one entry line the way the transcript writer does.
func windowEntryLine(t *testing.T, turn schema.Turn) string {
	t.Helper()
	line, err := json.Marshal(transcript.Entry{Kind: "entry", Turn: turn})
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

// TestTranscriptLastNFixtureHasFoldCopy keeps the identity matrix honest: the
// mixed fixture's final line must be a fold copy the recorded view drops.
func TestTranscriptLastNFixtureHasFoldCopy(t *testing.T) {
	base, sid := writeWindowSession(t, windowFixtureTurns(), "")
	raw, err := os.ReadFile(filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var last transcript.Entry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if last.Turn.OriginalOrdinal == nil {
		t.Fatal("fixture's final line is not a fold copy")
	}
}
