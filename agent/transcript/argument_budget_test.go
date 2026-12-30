package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
