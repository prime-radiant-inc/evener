package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

const rangeSessionID = "02wMz5TxvEMoJEDTDGOTil"

// rangeFixtureHeader is a valid transcript-v2 header for range fixtures.
func rangeFixtureHeader(t *testing.T) string {
	t.Helper()
	header, err := json.Marshal(transcript.Header{
		Kind:          "header",
		FormatVersion: 2,
		SessionID:     rangeSessionID,
		CreatedAt:     time.Unix(0, 0).UTC(),
	})
	if err != nil {
		t.Fatalf("marshal transcript header: %v", err)
	}
	return string(header)
}

// rangeFixtureEntryLine writes one entry line the way the transcript writer
// does, so DecodeEntry accepts it.
func rangeFixtureEntryLine(t *testing.T, seq int, turn schema.Turn) string {
	t.Helper()
	line, err := json.Marshal(transcript.Entry{Kind: "entry", Seq: seq, Turn: turn})
	if err != nil {
		t.Fatalf("marshal transcript entry %d: %v", seq, err)
	}
	return string(line)
}

// writeRangeFixture writes header + lines as a transcript file and returns its
// path.
func writeRangeFixture(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), rangeSessionID+".transcript.jsonl")
	body := strings.Join(lines, "\n")
	if body != "" {
		body += "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript fixture: %v", err)
	}
	return path
}

// rangeFixtureTurns is a public conversation whose tool rounds and non-public
// entries sit at positions that make a window boundary split them:
//
//	public: 0 user, 1 assistant(call-a), 2 results(call-a), 3 assistant(call-b),
//	        4 results(call-b), 5 user, 6 user, 7 assistant(call-c), 8 results(call-c)
//	private: an attention resolution, a completion, and a fold copy interleaved
//	         between them.
func rangeFixtureTurns() []schema.Turn {
	foldCopy := schema.Turn{
		Kind:            schema.TurnUserInput,
		OriginalOrdinal: new(uint64),
		Message:         llm.User("fold-copy"),
	}
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("u0-first")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: call("call-a", "shell", `{"command":"echo a"}`),
		}}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: result("call-a", "shell", "result-a", false),
		}}}},
		{Kind: schema.TurnAttentionResolution, AttentionResolution: &schema.AttentionResolutionInfo{}},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: call("call-b", "shell", `{"command":"echo b"}`),
		}}}},
		foldCopy,
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: result("call-b", "shell", "result-b", false),
		}}}},
		schema.NewTurn(schema.TurnUserInput, llm.User("u5-middle")),
		{Kind: schema.TurnCompletion, Message: llm.Message{Role: llm.RoleAssistant}},
		schema.NewTurn(schema.TurnUserInput, llm.User("u6-after")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: call("call-c", "shell", `{"command":"echo c"}`),
		}}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: result("call-c", "shell", "result-c", false),
		}}}},
	}
}

func rangeFixturePath(t *testing.T) string {
	t.Helper()
	lines := []string{rangeFixtureHeader(t)}
	for i, turn := range rangeFixtureTurns() {
		lines = append(lines, rangeFixtureEntryLine(t, i, turn))
	}
	return writeRangeFixture(t, lines...)
}

// rangeRead drives one read_transcript format at the tool layer.
func rangeRead(t *testing.T, format, path, rangeArg string) any {
	t.Helper()
	ctx := context.Background()
	meta := schema.SessionMeta{ID: rangeSessionID, Name: "range fixture"}
	switch format {
	case formatMarkdown:
		data, err := readMarkdownPage(ctx, path, "", "local:"+rangeSessionID, meta, rangeArg, nil, 0, 0)
		if err != nil {
			t.Fatalf("markdown %q: %v", rangeArg, err)
		}
		return data
	case formatOutline:
		data, err := readOutline(ctx, path, "", "local:"+rangeSessionID, rangeArg)
		if err != nil {
			t.Fatalf("outline %q: %v", rangeArg, err)
		}
		return data
	case formatJSONL:
		data, err := readRaw(ctx, path, "", "local:"+rangeSessionID, rangeArg)
		if err != nil {
			t.Fatalf("jsonl %q: %v", rangeArg, err)
		}
		return data
	default:
		t.Fatalf("unknown format %q", format)
		return nil
	}
}

// rangeDecodedBytes counts the entry-line bytes the range read hands its
// strict decoder, so a window read's decode work can be measured on a large
// fixture.
var rangeDecodedBytes atomic.Int64

// TestTranscriptRangeReadDecodesOnlyTheWindow pins the point of the range read:
// a small window of a large transcript must decode a small fraction of it.
func TestTranscriptRangeReadDecodesOnlyTheWindow(t *testing.T) {
	const entryBodyBytes = 8 << 10
	bodies := make([]string, 40)
	for i := range bodies {
		bodies[i] = fmt.Sprintf("body-%02d-", i) + strings.Repeat("x", entryBodyBytes)
	}
	lines := []string{rangeFixtureHeader(t)}
	for i, body := range bodies {
		lines = append(lines, rangeFixtureEntryLine(t, i, schema.NewTurn(schema.TurnUserInput, llm.User(body))))
	}
	path := writeRangeFixture(t, lines...)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat transcript: %v", err)
	}

	oldDecode := decodeTranscriptRangeEntry
	decodes := 0
	decodeTranscriptRangeEntry = func(line []byte) (transcript.Entry, error) {
		decodes++
		rangeDecodedBytes.Add(int64(len(line)))
		return transcript.DecodeEntry(line)
	}
	t.Cleanup(func() { decodeTranscriptRangeEntry = oldDecode })
	before := rangeDecodedBytes.Load()

	envelope, err := readMarkdownPage(context.Background(), path, "", "local:"+rangeSessionID, schema.SessionMeta{ID: rangeSessionID}, "last:2", nil, 0, 0)
	if err != nil {
		t.Fatalf("read markdown last:2: %v", err)
	}
	markdown, ok := envelope.(readMarkdownEnvelope)
	if !ok {
		t.Fatalf("markdown read returned %T", envelope)
	}
	if !strings.Contains(markdown.Content, bodies[len(bodies)-1]) {
		t.Fatalf("last:2 did not render the final turn")
	}
	if strings.Contains(markdown.Content, bodies[0]) {
		t.Fatalf("last:2 rendered an out-of-window turn")
	}

	decoded := rangeDecodedBytes.Load() - before
	if decoded == 0 {
		t.Fatalf("range read did not decode through the range decoder")
	}
	if decoded > info.Size()/4 {
		t.Fatalf("last:2 decoded %d of %d transcript bytes", decoded, info.Size())
	}
	if decodes > 2*2 {
		t.Fatalf("last:2 decoded %d of the fixture's %d entries", decodes, len(bodies))
	}
	t.Logf("last:2 decoded %d entries (%d bytes) of %d entries (%d bytes)", decodes, decoded, len(bodies), info.Size())
}

// TestTranscriptRangeReadMatchesFullDecode proves the range read returns the
// same envelopes as a full decode for every format and range shape, with the
// seams swapped to full-decode oracles.
func TestTranscriptRangeReadMatchesFullDecode(t *testing.T) {
	path := rangeFixturePath(t)
	ranges := []string{"", "last:2", "start:2", "1-3", "4-4", "7-7", "3-3", "2-5", "0-0", "last:40", "bad-range"}

	for _, format := range []string{formatMarkdown, formatOutline, formatJSONL} {
		for _, rangeArg := range ranges {
			got := rangeRead(t, format, path, rangeArg)

			var rangeReadUsed, countUsed, lineUsed atomic.Bool
			oldRange, oldOutline, oldCount, oldLine := readTranscriptPublicRange, readTranscriptPublicOutlineRange, countPublicTranscriptEntries, rawLinePublic
			readTranscriptPublicRange = func(ctx context.Context, path, root string, _ transcriptRangeWindow) (transcriptData, error) {
				rangeReadUsed.Store(true)
				data, err := readTranscriptFull(ctx, path, root)
				if err != nil {
					return transcriptData{}, err
				}
				return publicTranscriptData(data), nil
			}
			readTranscriptPublicOutlineRange = func(ctx context.Context, path, root string, _ transcriptRangeWindow) (transcriptData, error) {
				rangeReadUsed.Store(true)
				data, err := readTranscriptFull(ctx, path, root)
				if err != nil {
					return transcriptData{}, err
				}
				return publicTranscriptData(data), nil
			}
			countPublicTranscriptEntries = func(ctx context.Context, path, root string) (int, error) {
				countUsed.Store(true)
				_, entries, _, err := readTranscript(ctx, path, root)
				if err != nil {
					return 0, err
				}
				return len(publicTranscriptEntries(entries)), nil
			}
			rawLinePublic = func(line []byte) (bool, error) {
				lineUsed.Store(true)
				decoded, err := transcript.DecodeEntry(line)
				if err != nil {
					return false, err
				}
				return decoded.Turn.InPublicTranscript(), nil
			}
			want := rangeRead(t, format, path, rangeArg)
			readTranscriptPublicRange, readTranscriptPublicOutlineRange, countPublicTranscriptEntries, rawLinePublic = oldRange, oldOutline, oldCount, oldLine

			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s range %q differs from the full decode:\nrange read: %#v\nfull read:  %#v", format, rangeArg, got, want)
			}
			switch format {
			case formatMarkdown, formatOutline:
				if !rangeReadUsed.Load() {
					t.Fatalf("%s range %q did not read through the range scan", format, rangeArg)
				}
			case formatJSONL:
				if !countUsed.Load() || !lineUsed.Load() {
					t.Fatalf("%s range %q did not scan lines for publicness (count=%v lines=%v)", format, rangeArg, countUsed.Load(), lineUsed.Load())
				}
			}
		}
	}
}

// TestTranscriptRangeReadCorruptLines pins the corrupt-line policy: a corrupt
// line keeps the whole-file reader's error even when it is outside the window,
// and a schema-invalid out-of-window line can no longer fail the read, because
// a window read never decodes it.
func TestTranscriptRangeReadCorruptLines(t *testing.T) {
	t.Run("syntactically corrupt line", func(t *testing.T) {
		path := writeRangeFixture(t,
			rangeFixtureHeader(t),
			rangeFixtureEntryLine(t, 0, schema.NewTurn(schema.TurnUserInput, llm.User("u0"))),
			"{not-json",
			rangeFixtureEntryLine(t, 2, schema.NewTurn(schema.TurnUserInput, llm.User("u2"))),
		)
		_, fullErr := readTranscriptFull(context.Background(), path, "")
		if fullErr == nil {
			t.Fatal("full read accepted a corrupt line")
		}
		if _, err := readMarkdownPage(context.Background(), path, "", "local:"+rangeSessionID, schema.SessionMeta{ID: rangeSessionID}, "last:1", nil, 0, 0); err == nil {
			t.Fatal("range read tolerated a syntactically corrupt line outside its window")
		} else if err.Error() != fullErr.Error() {
			t.Fatalf("range read error = %q, full read error = %q", err, fullErr)
		}
	})

	t.Run("schema-invalid line outside the window", func(t *testing.T) {
		path := writeRangeFixture(t,
			rangeFixtureHeader(t),
			rangeFixtureEntryLine(t, 0, schema.NewTurn(schema.TurnUserInput, llm.User("u0"))),
			`{"kind":"entry","seq":1,"turn":{"unknown":true}}`,
			rangeFixtureEntryLine(t, 2, schema.NewTurn(schema.TurnUserInput, llm.User("u2"))),
		)
		if _, err := readMarkdownPage(context.Background(), path, "", "local:"+rangeSessionID, schema.SessionMeta{ID: rangeSessionID}, "last:1", nil, 0, 0); err != nil {
			t.Fatalf("window read failed on an out-of-window schema-invalid line: %v", err)
		}
		if _, err := readMarkdownPage(context.Background(), path, "", "local:"+rangeSessionID, schema.SessionMeta{ID: rangeSessionID}, "1-1", nil, 0, 0); err == nil {
			t.Fatal("window read tolerated a schema-invalid line in its window")
		}
	})
}
