package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

func TestNewWriterCreatesMissingNestedDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-nested"})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want the header alone", len(lines))
	}
}

// The header's identifying fields are read back from the file and from
// Writer.Header(), because the file is what a resumed session and readers see.
func TestNewWriterPersistsHeaderFieldsToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	createdAt := time.Date(2026, 2, 18, 12, 0, 0, 0, time.UTC)
	want := Header{
		SessionID:    "sess-header-fields",
		CreatedAt:    createdAt,
		ProfileID:    "anthropic-default",
		Model:        "claude-opus-4-6",
		WorkingDir:   "/tmp/test",
		SystemPrompt: "You are Evener.",
	}
	w, err := NewWriter(path, want)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	live := w.Header()
	if live.Kind != "header" || live.FormatVersion != FormatVersion ||
		live.SessionID != want.SessionID || live.ProfileID != want.ProfileID ||
		live.Model != want.Model || live.WorkingDir != want.WorkingDir ||
		live.SystemPrompt != want.SystemPrompt {
		t.Errorf("fresh writer Header() = %#v, want %#v with kind header/%d", live, want, FormatVersion)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var got Header
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode header line: %v", err)
	}
	if got.Kind != "header" || got.FormatVersion != FormatVersion ||
		got.SessionID != want.SessionID || !got.CreatedAt.Equal(createdAt) ||
		got.ProfileID != want.ProfileID || got.Model != want.Model ||
		got.WorkingDir != want.WorkingDir || got.SystemPrompt != want.SystemPrompt {
		t.Errorf("persisted header = %#v, want %#v with kind header/%d", got, want, FormatVersion)
	}
}

// Nil and closed receivers must swallow writes and Close as no-ops, and nil
// Header() returns the zero Header. Close flushes pending writes and is idempotent.
func TestWriter_NilAndClosedNoOps(t *testing.T) {
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("x"))

	var nilW *Writer
	if got := nilW.Header(); !reflect.DeepEqual(got, Header{}) {
		t.Fatalf("nil writer Header() = %#v, want the zero Header", got)
	}
	if _, err := nilW.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("nil Record(DoorBuffered): %v", err)
	}
	if _, err := nilW.Record(turn, RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("nil Record(DoorDurable): %v", err)
	}
	if err := nilW.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}

	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	// Long interval leaves the append un-synced so Close must flush it.
	w.SyncInterval = time.Hour
	if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if !writerDirty(w) {
		t.Fatal("dirty = false before Close, want true (write within interval)")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if writerDirty(w) {
		t.Fatal("dirty = true after Close, want false (Close must flush)")
	}
	// Second Close and post-Close Record are no-ops.
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("closed Record(DoorBuffered): %v", err)
	}
	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if lines := bytes.Count(data, []byte{'\n'}); lines != 2 {
		t.Fatalf("newline count = %d, want 2 (header + flushed entry)", lines)
	}
}

// The first transcript of a new project is found again after a power cut, with
// its header.
func TestNewTranscriptOutlivesAPowerCut(t *testing.T) {
	fs, err := fault.NewPowerLossFs("/state")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/state/projects/one/sessions/s1.transcript.jsonl"
	w, err := NewWriterWithFS(fs, path, Header{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	written, err := afero.ReadFile(fs, path)
	if err != nil || len(written) == 0 {
		t.Fatalf("transcript = %q, %v", written, err)
	}
	if after, err := afero.ReadFile(fs.AfterPowerLoss()["names lost"], path); err != nil || !bytes.Equal(after, written) {
		t.Fatalf("after the cut the transcript = %q, %v; want %q", after, err, written)
	}
}

func TestOpenWriterReopen(t *testing.T) {
	t.Run("happy reopen", func(t *testing.T) {
		base, _ := makeValidTranscript(t)
		w, err := openWriterFS(base, faultTranscriptPath)
		if err != nil {
			t.Fatalf("openWriterFS: %v", err)
		}
		if seq := tailNextSeq(w); seq != 2 {
			t.Fatalf("resumed seq = %d, want 2 (maxSeq+1)", seq)
		}
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("c")), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record after resume: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		entries := readEntries(t, base, faultTranscriptPath)
		if len(entries) != 3 || entries[2].Seq != 2 {
			t.Fatalf("entries = %d (last seq %d), want 3 with last seq 2", len(entries), entries[len(entries)-1].Seq)
		}
	})
	t.Run("partial tail truncated", func(t *testing.T) {
		_, data := makeValidTranscript(t)
		partial := append(append([]byte{}, data...), []byte("partial-junk-no-nl")...)
		mem := memWithFile(t, partial)
		w, err := openWriterFS(mem, faultTranscriptPath)
		if err != nil {
			t.Fatalf("openWriterFS on partial tail: %v", err)
		}
		recovered, err := afero.ReadFile(mem, faultTranscriptPath)
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		if !bytes.Equal(recovered, data) || tailNextSeq(w) != 2 {
			t.Fatalf("recovered=%q seq=%d, want original bytes and seq 2", recovered, tailNextSeq(w))
		}
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after crash")), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record after recovery: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		appended, err := afero.ReadFile(mem, faultTranscriptPath)
		if err != nil {
			t.Fatalf("read back after append: %v", err)
		}
		line, ok := bytes.CutPrefix(appended, data)
		if !ok {
			t.Fatalf("append after recovery changed the recovered bytes: %q", appended)
		}
		entry, err := DecodeEntry(bytes.TrimSuffix(line, []byte{'\n'}))
		if err != nil || entry.Seq != 2 || entry.Turn.Message.Text() != "after crash" {
			t.Fatalf("appended entry = %+v, err=%v; want seq 2 with appended text", entry, err)
		}
	})
	t.Run("header-only file starts at seq 0", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "transcript.jsonl")
		writer, err := NewWriter(path, Header{SessionID: "sess-header-only"})
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		resumed, err := OpenWriter(path)
		if err != nil {
			t.Fatalf("OpenWriter: %v", err)
		}
		if _, err := resumed.Record(schema.NewTurn(schema.TurnUserInput, llm.User("first after header")), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
		if err := resumed.Close(); err != nil {
			t.Fatalf("Close resumed: %v", err)
		}
		entries := readEntries(t, afero.NewOsFs(), path)
		if len(entries) != 1 || entries[0].Kind != "entry" || entries[0].Seq != 0 || entries[0].Turn.Message.Text() != "first after header" {
			t.Fatalf("entries = %+v, want one entry at seq 0", entries)
		}
	})
}

// readTranscriptLines reads all non-empty lines from a JSONL transcript file.
func readTranscriptLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open transcript file: %v", err)
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			t.Fatal("unexpected blank line in transcript")
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan transcript file: %v", err)
	}
	return lines
}

// writerDirty reports the writer's unsynced-write flag under its lock.
func writerDirty(w *Writer) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dirty
}

// --- Fix 1: a failed write consumes its seq, never an ordinal ---

func TestWriter_FailedWriteConsumesSeqButNotOrdinal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := NewWriter(path, Header{
		SessionID: "sess-seq-fix",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	// Write one successful entry (seq 0).
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("first")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record 0: %v", err)
	}

	// Close the underlying file to force the next write to fail.
	w.mu.Lock()
	w.file.Close()
	w.mu.Unlock()

	// This Record should fail (file is closed).
	_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("should fail")), RecordOptions{Door: DoorBuffered})
	if err == nil {
		t.Fatal("expected error from Record on closed file")
	}

	// Reopen the file so future writes succeed.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	w.mu.Lock()
	w.file = f
	w.mu.Unlock()

	// The next successful write uses seq 2: the failed write consumed seq 1,
	// though it recorded nothing and so took no entry ordinal.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after failure")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record after reopen: %v", err)
	}

	// Read back and check seq numbers.
	entries := readEntries(t, afero.NewOsFs(), path)
	// The header line is not an entry: two entries were written.
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	entry0, entry1 := entries[0], entries[1]

	if entry0.Seq != 0 {
		t.Errorf("entry0 seq = %d, want 0", entry0.Seq)
	}
	if entry1.Seq != 2 {
		t.Errorf("entry1 seq = %d, want 2 (the failed write consumed 1)", entry1.Seq)
	}
	if w.tail.nextOrdinal != 2 {
		t.Errorf("next ordinal = %d, want 2: only the two recorded lines took ordinals", w.tail.nextOrdinal)
	}
}

// TestWriter_PeriodicSync covers the sync interval's four outcomes, each row
// starting its own writer with the row's interval: writes within a long
// interval stay dirty until Close flushes them, a durable write syncs
// unconditionally and leaves its entry readable, an elapsed interval syncs
// the next buffered write, and a zero interval syncs every write.
func TestWriter_PeriodicSync(t *testing.T) {
	cases := []struct {
		name      string
		sessionID string
		interval  time.Duration
		run       func(t *testing.T, w *Writer, path string)
	}{
		{
			name:      "skips sync within interval",
			sessionID: "sess-sync-001",
			interval:  time.Hour,
			run: func(t *testing.T, w *Writer, path string) {
				for i := range 5 {
					if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), RecordOptions{Door: DoorBuffered}); err != nil {
						t.Fatalf("Record %d: %v", i, err)
					}
				}
				if !writerDirty(w) {
					t.Fatal("expected dirty=true after writes within sync interval")
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				if writerDirty(w) {
					t.Fatal("expected dirty=false after Close (Close must sync pending writes)")
				}
				entries := readEntries(t, afero.NewOsFs(), path)
				// The header line is not an entry: five entries were written.
				if len(entries) != 5 {
					t.Fatalf("expected 5 entries, got %d", len(entries))
				}
			},
		},
		{
			name:      "durable write syncs within interval",
			sessionID: "sess-sync-durable",
			interval:  time.Hour,
			run: func(t *testing.T, w *Writer, path string) {
				before := time.Now()
				if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("durable")), RecordOptions{Door: DoorDurable}); err != nil {
					t.Fatalf("Record(DoorDurable): %v", err)
				}
				w.mu.Lock()
				dirty := w.dirty
				lastSync := w.lastSync
				w.mu.Unlock()
				if dirty {
					t.Fatal("dirty = true, want false after durable append")
				}
				if lastSync.Before(before) {
					t.Fatalf("lastSync = %v, want >= %v", lastSync, before)
				}
				if seq := tailNextSeq(w); seq != 1 {
					t.Fatalf("seq = %d after one durable append, want 1", seq)
				}
				if err := w.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				entries := readEntries(t, afero.NewOsFs(), path)
				if len(entries) != 1 {
					t.Fatalf("entries = %d, want the durable entry", len(entries))
				}
				if got := entries[0].Turn.Message.Text(); got != "durable" {
					t.Fatalf("durable entry text = %q, want %q", got, "durable")
				}
			},
		},
		{
			name:      "syncs after interval expires",
			sessionID: "sess-sync-002",
			interval:  time.Millisecond,
			run: func(t *testing.T, w *Writer, path string) {
				if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("first")), RecordOptions{Door: DoorBuffered}); err != nil {
					t.Fatalf("Record: %v", err)
				}
				w.mu.Lock()
				w.lastSync = time.Now().Add(-2 * time.Millisecond)
				w.mu.Unlock()
				if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("second")), RecordOptions{Door: DoorBuffered}); err != nil {
					t.Fatalf("Record: %v", err)
				}
				if writerDirty(w) {
					t.Fatal("expected dirty=false after sync interval elapsed and write occurred")
				}
			},
		},
		{
			name:      "zero interval syncs every write",
			sessionID: "sess-sync-003",
			interval:  0,
			run: func(t *testing.T, w *Writer, path string) {
				for i := range 3 {
					if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), RecordOptions{Door: DoorBuffered}); err != nil {
						t.Fatalf("Record %d: %v", i, err)
					}
					if writerDirty(w) {
						t.Fatalf("Record %d: expected dirty=false with zero SyncInterval", i)
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			w, err := NewWriter(path, Header{
				SessionID: tc.sessionID,
				CreatedAt: time.Now().UTC(),
				ProfileID: "test",
				Model:     "test-model",
			})
			if err != nil {
				t.Fatalf("NewWriter: %v", err)
			}
			defer w.Close() //nolint:errcheck // fixture
			w.SyncInterval = tc.interval
			tc.run(t, w, path)
		})
	}
}

func TestOpenWriter_SetsLastSync(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	// Create a transcript.
	w, err := NewWriter(path, Header{
		SessionID: "sess-sync-006",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("msg 0")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	w.Close()

	// Reopen for resume.
	before := time.Now()
	w2, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	defer w2.Close()

	// lastSync should be set to approximately now (not zero).
	w2.mu.Lock()
	ls := w2.lastSync
	w2.mu.Unlock()
	if ls.Before(before) {
		t.Errorf("lastSync = %v, expected >= %v", ls, before)
	}
}

func TestTranscriptPreservesToolArgumentsSpellingAndHTMLChars(t *testing.T) {
	const spelled = `{ "b" : 2, "a" : "<a&b>" }`
	spell := llm.ToolCallData{ID: "spelled", Name: "w"}
	spell.Arguments, spell.ArgumentsSpelling = llm.NormalizeToolArguments([]byte(spelled))
	w, path := newRecordWriter(t)
	calls := []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &spell}}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: calls}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	last := readEntries(t, afero.NewOsFs(), path)
	entry := last[len(last)-1]
	if got := entry.Turn.Message.Content; !reflect.DeepEqual(got, calls) || got[0].ToolCall.WireArguments() != spelled {
		t.Fatalf("restored %+v, want live %+v replaying %q", got, calls, spelled)
	}

	// The restored call must also reach both wires with the provider's
	// spelling. Build the bodies through the same exported BuildBody seam the
	// session's protocol registry reaches, from the cold-restored message.
	req := llm.Request{Model: "gpt-5.5", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hi"}}},
		entry.Turn.Message,
	}}
	responsesRes := registry.Resolved{Instance: "openai", Protocol: registry.ProtocolOpenAIResponses, ModelID: "gpt-5.5", WireID: "gpt-5.5",
		Caps: registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIResponses)}}
	responsesBody, err := (&responses.Protocol{}).BuildBody(llm.ShapeRequest(req, responsesRes), responsesRes)
	if err != nil {
		t.Fatalf("responses BuildBody: %v", err)
	}
	items, ok := responsesBody["input"].([]any)
	if !ok {
		t.Fatalf("responses input = %T, want []any", responsesBody["input"])
	}
	var responsesArgs any
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if item["type"] == "function_call" && item["call_id"] == spell.ID {
			responsesArgs = item["arguments"]
		}
	}
	if responsesArgs != spelled {
		t.Fatalf("responses function_call arguments = %v, want the preserved spelling %q", responsesArgs, spelled)
	}

	chatRes := registry.Resolved{Instance: "openai", Protocol: registry.ProtocolOpenAIChat, ModelID: "gpt-5.5", WireID: "gpt-5.5",
		Caps: registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}}
	chatBody, err := (&chatcompletions.Protocol{}).BuildBody(llm.ShapeRequest(req, chatRes), chatRes)
	if err != nil {
		t.Fatalf("chat BuildBody: %v", err)
	}
	msgs, ok := chatBody["messages"].([]map[string]any)
	if !ok {
		t.Fatalf("chat messages = %T, want []map[string]any", chatBody["messages"])
	}
	var chatArgs any
	for _, msg := range msgs {
		if msg["role"] != "assistant" {
			continue
		}
		calls, _ := msg["tool_calls"].([]map[string]any)
		for _, call := range calls {
			if fn, _ := call["function"].(map[string]any); call["id"] == spell.ID {
				chatArgs = fn["arguments"]
			}
		}
	}
	if chatArgs != spelled {
		t.Fatalf("chat assistant tool call arguments = %v, want the preserved spelling %q", chatArgs, spelled)
	}
}

// A buffered append fsyncs only once SyncInterval has passed since the last
// sync. The interval is made to elapse by moving lastSync back, so no test
// sleeps, and the fsync is counted at the filesystem rather than inferred from
// the writer's dirty flag.
func TestBufferedAppendFsyncsOnlyOnceTheSyncIntervalHasElapsed(t *testing.T) {
	fs := &syncCountingFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	defer w.Close() //nolint:errcheck // assertion fixture
	w.SyncInterval = time.Hour
	record := func(text string) {
		t.Helper()
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %q: %v", text, err)
		}
	}

	before := fs.file.syncs
	record("within the interval")
	if got := fs.file.syncs - before; got != 0 {
		t.Fatalf("append within the interval made %d fsyncs, want none", got)
	}

	w.mu.Lock()
	w.lastSync = time.Now().Add(-2 * time.Hour)
	w.mu.Unlock()
	record("after the interval")
	if got := fs.file.syncs - before; got != 1 {
		t.Fatalf("append after the interval made %d fsyncs, want one", got)
	}

	record("right after the sync")
	if got := fs.file.syncs - before; got != 1 {
		t.Fatalf("append right after a sync brought the fsync total to %d, want it to stay at one", got)
	}
}

// freshEntryBytes encodes one entry the way the writer built its line before
// its buffer was reused: a new buffer per append, encoded straight out. It is
// the reference the writer's reused buffer is compared against.
func freshEntryBytes(t *testing.T, seq int, turn schema.Turn) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(Entry{Kind: "entry", Seq: seq, Turn: turn, MachineryFlagged: true}); err != nil {
		t.Fatalf("encode reference entry: %v", err)
	}
	return buf.Bytes()
}

// TestAppendWritesTheFreshBufferBytes proves the writer's reused encode buffer
// leaves the on-disk bytes exactly as a fresh buffer per append did. Each
// Record reports the turn it encoded, placement included, so every line on
// disk is compared byte for byte with a fresh buffer's encoding of that same
// turn. The appends run through PlaceSession, the placement a session's own
// writes take. The second and later appends reuse a buffer an earlier one
// grew, so a stale capacity, a leftover byte, or a shifted line boundary fails
// here rather than in a long-lived transcript reader.
func TestAppendWritesTheFreshBufferBytes(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriterWithFS(fs, path, sharedFileHeader)
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	w.SyncInterval = time.Hour
	w.BeginExecution("turn_bytes", false)

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("first reply")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("second reply, onto a reused buffer")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResult("call-1", "a tool result body long enough to grow the buffer again", false)),
	}
	var recorded []Record
	for _, turn := range turns {
		rec, err := w.Record(turn, RecordOptions{Door: DoorBuffered, Place: PlaceSession})
		if err != nil {
			t.Fatalf("Record: %v", err)
		}
		if !rec.Recorded {
			t.Fatalf("Record reported not recorded for %q", turn.Kind)
		}
		recorded = append(recorded, rec)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var wrote [][]byte
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var boundary struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &boundary); err != nil {
			t.Fatalf("decode line kind: %v", err)
		}
		if boundary.Kind == "entry" {
			wrote = append(wrote, line)
		}
	}
	if len(wrote) != len(recorded) {
		t.Fatalf("transcript holds %d entry lines, want the %d recorded", len(wrote), len(recorded))
	}
	for i, rec := range recorded {
		if want := freshEntryBytes(t, rec.Seq, rec.Turn); !bytes.Equal(wrote[i], want) {
			t.Fatalf("entry %d on disk = %q, want the fresh-buffer encoding %q", i, wrote[i], want)
		}
	}
}

// TestAppendReusesTheEncodeBuffer pins the reuse itself, without counting
// allocations: an append of a small turn onto a writer that already encoded a
// larger one keeps the larger capacity. A fresh buffer per append would leave
// only what the small turn needed.
func TestAppendReusesTheEncodeBuffer(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriterWithFS(fs, path, sharedFileHeader)
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	w.SyncInterval = time.Hour

	at := time.Unix(0, 0).UTC()
	big := schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResult("call-1", strings.Repeat("x", 64<<10), false), Timestamp: at}
	if _, err := w.Record(big, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record big: %v", err)
	}
	grown := w.entryBuf.Cap()
	if grown < 64<<10 {
		t.Fatalf("the buffer holds %d bytes after a %d-byte turn", grown, 64<<10)
	}
	small := schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("small"), Timestamp: at}
	if _, err := w.Record(small, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record small again: %v", err)
	}
	if got := w.entryBuf.Cap(); got != grown {
		t.Fatalf("a small append left the buffer at %d bytes, want the %d it already had: the buffer must be reused, not reallocated", got, grown)
	}
}

// TestAppendBatchWritesTheFreshBufferBytes proves the reused buffer does not
// blur a batch's entry boundaries: a batch encodes several entries into one
// buffer, so each line's start is where the previous line ended. Every line on
// disk is compared with a fresh buffer's encoding of that turn alone, which
// fails if the start offset or the per-entry length is taken from the wrong
// place.
func TestAppendBatchWritesTheFreshBufferBytes(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriterWithFS(fs, path, sharedFileHeader)
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	w.SyncInterval = time.Hour

	at := time.Unix(0, 0).UTC()
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("one"), Timestamp: at},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("two, a longer line than the first"), Timestamp: at},
		{Kind: schema.TurnToolResults, Message: llm.ToolResult("call-1", "three", false), Timestamp: at},
	}
	if _, _, err := w.appendBatch(turns, PlaceVerbatim, DoorDurable); err != nil {
		t.Fatalf("appendBatch: %v", err)
	}
	after := schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("four"), Timestamp: at}
	records, _, err := w.appendBatch([]schema.Turn{after}, PlaceVerbatim, DoorDurable)
	if err != nil {
		t.Fatalf("appendBatch (second): %v", err)
	}
	first := firstRecord(records).Seq
	if first != len(turns) {
		t.Fatalf("second batch firstSeq = %d, want %d", first, len(turns))
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	var wrote [][]byte
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var boundary struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(line, &boundary); err != nil {
			t.Fatalf("decode line kind: %v", err)
		}
		if boundary.Kind == "entry" {
			wrote = append(wrote, line)
		}
	}
	all := make([]schema.Turn, 0, len(turns)+1)
	all = append(all, turns...)
	all = append(all, after)
	if len(wrote) != len(all) {
		t.Fatalf("transcript holds %d entry lines, want the %d written", len(wrote), len(all))
	}
	for i, turn := range all {
		if want := freshEntryBytes(t, i, turn); !bytes.Equal(wrote[i], want) {
			t.Fatalf("entry %d on disk = %q, want the fresh-buffer encoding %q", i, wrote[i], want)
		}
	}
	// Each entry's length is what advances the tail's recorded length, so a
	// boundary taken from the wrong offset would leave the writer reporting a
	// prefix that is not the file's.
	if got, want := w.RecordedLength(), int64(len(data)); got != want {
		t.Fatalf("recorded length %d, file %d: a batch entry's length was measured from the wrong offset", got, want)
	}
}

// TestAppendDropsAnEntryBufferPastTheRetentionCap pins that a batch whose
// buffer grew past maxRetainedEntryBuf is not kept: the writer holds no more
// than the cap between appends, so one oversized tool result cannot pin its
// memory for the session's life.
func TestAppendDropsAnEntryBufferPastTheRetentionCap(t *testing.T) {
	t.Parallel()
	fs := afero.NewMemMapFs()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriterWithFS(fs, path, sharedFileHeader)
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	w.SyncInterval = time.Hour

	oversized := schema.Turn{
		Kind:      schema.TurnToolResults,
		Message:   llm.ToolResult("call-1", strings.Repeat("x", maxRetainedEntryBuf), false),
		Timestamp: time.Unix(0, 0).UTC(),
	}
	if _, err := w.Record(oversized, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record oversized: %v", err)
	}
	if got := w.entryBuf.Cap(); got >= maxRetainedEntryBuf {
		t.Fatalf("the writer retained a %d-byte buffer after a %d-byte append, want it dropped", got, maxRetainedEntryBuf)
	}
}

// discardFS drops every byte its transcript file receives. An in-memory file
// that kept them would reallocate and copy its whole contents on each append,
// so the fixture's growth — not the append — would dominate the measurement. A
// real file does not: it takes the line into the page cache. The write still
// copies the line, which is the cost a real append pays; only the stored bytes
// are dropped.
type discardFS struct {
	afero.Fs
}

func (fs *discardFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &discardFile{File: file}, nil
}

type discardFile struct {
	afero.File
	copied []byte
}

func (f *discardFile) Write(p []byte) (int, error) {
	f.copied = append(f.copied[:0], p...)
	return len(p), nil
}

// BenchmarkRecordTranscriptEntry measures one session append on an established
// writer: the JSON encode of a turn into the entry buffer, and its write. The
// writer, its placement state and the turn are built before the loop and
// excluded from it, and the SyncInterval gate keeps fsync out of the measured
// region — the steady state production runs at (agent/session_init.go sets
// 1s).
func BenchmarkRecordTranscriptEntry(b *testing.B) {
	path := filepath.Join(b.TempDir(), "transcript.jsonl")
	w, err := NewWriterWithFS(&discardFS{Fs: afero.NewMemMapFs()}, path, sharedFileHeader)
	if err != nil {
		b.Fatalf("NewWriterWithFS: %v", err)
	}
	defer w.Close() //nolint:errcheck // benchmark fixture
	w.SyncInterval = time.Hour
	w.BeginExecution("turn_bench", false)
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("the assistant reply body ", 40)))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered, Place: PlaceSession}); err != nil {
			b.Fatalf("Record: %v", err)
		}
	}
}

func newFailureTestWriter(t *testing.T, path string) *Writer {
	t.Helper()
	w, err := NewWriter(path, Header{
		SessionID: "sess-failures",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	return w
}

func TestWriterReportsNoCountUntilItIsAskedToTrack(t *testing.T) {
	// Absent and zero are different claims. A writer nobody installed a counter
	// on has measured nothing, and must say so rather than report a clean 0 —
	// a producer that forgets to track has to fall silent, not vouch.
	w := newFailureTestWriter(t, filepath.Join(t.TempDir(), "transcript.jsonl"))
	defer w.Close()

	if _, err := w.Record(toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if count, ok := w.FailedToolCalls(); ok {
		t.Fatalf("FailedToolCalls() = (%d, true), want absent on an untracked writer", count)
	}
}

func TestWriterCountsFailuresAsTheyAreWritten(t *testing.T) {
	w := newFailureTestWriter(t, filepath.Join(t.TempDir(), "transcript.jsonl"))
	defer w.Close()
	w.TrackFailures(nil, 0)

	if count, ok := w.FailedToolCalls(); !ok || count != 0 {
		t.Fatalf("FailedToolCalls() = (%d, %t), want a measured 0 before anything is written", count, ok)
	}
	if _, err := w.Record(toolCallTurn("call_1", "read_file"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record call: %v", err)
	}
	if _, err := w.Record(toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record result: %v", err)
	}
	if count, ok := w.FailedToolCalls(); !ok || count != 1 {
		t.Fatalf("FailedToolCalls() = (%d, %t), want (1, true) right after the failure landed", count, ok)
	}
	if _, err := w.Record(toolResultTurn(llm.ToolResultData{ToolCallID: "call_2", Name: "read_file", IsError: true}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record second result: %v", err)
	}
	if count, _ := w.FailedToolCalls(); count != 2 {
		t.Fatalf("FailedToolCalls() = %d, want 2", count)
	}
}

func TestWriterSeedsFromTheEntriesAlreadyOnDisk(t *testing.T) {
	// A resumed session's earlier failures are on disk and nowhere in memory
	// (compaction rewrites history). Seeding from the entries the resume read
	// is what makes the live figure whole-session rather than since-restart.
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w := newFailureTestWriter(t, path)
	w.TrackFailures(nil, 0)
	if _, err := w.Record(toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, entries, err := OpenWriterForSession(path, "sess-failures")
	if err != nil {
		t.Fatalf("OpenWriterForSession: %v", err)
	}
	defer reopened.Close()
	reopened.TrackFailures(entries, 0)

	if count, ok := reopened.FailedToolCalls(); !ok || count != 1 {
		t.Fatalf("FailedToolCalls() = (%d, %t), want (1, true) seeded from the transcript", count, ok)
	}
	if _, err := reopened.Record(toolResultTurn(llm.ToolResultData{ToolCallID: "call_2", Name: "read_file", IsError: true}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record after resume: %v", err)
	}
	if count, _ := reopened.FailedToolCalls(); count != 2 {
		t.Fatalf("FailedToolCalls() = %d, want 2 (seed plus this run)", count)
	}
}

func TestWriterKeepsItsCountAfterClose(t *testing.T) {
	// A session that ends while someone is watching keeps serving its thread
	// from the daemon until the next read reroutes to disk. The final count has
	// to survive Close or the figure blinks out exactly at the moment it settles.
	w := newFailureTestWriter(t, filepath.Join(t.TempDir(), "transcript.jsonl"))
	w.TrackFailures(nil, 0)
	if _, err := w.Record(toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true}), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if count, ok := w.FailedToolCalls(); !ok || count != 1 {
		t.Fatalf("FailedToolCalls() after Close = (%d, %t), want (1, true)", count, ok)
	}
}

// The count is a statement about the transcript, so it may only move for bytes
// that stayed in it: an entry that never landed leaves no glyph to agree with.
func TestWriterDoesNotCountAnEntryThatFailedToLand(t *testing.T) {
	failed := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	t.Run("closed writer", func(t *testing.T) {
		w := newFailureTestWriter(t, filepath.Join(t.TempDir(), "transcript.jsonl"))
		w.TrackFailures(nil, 0)
		if err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// A closed writer drops appends on the floor.
		if _, err := w.Record(failed, RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record after close: %v", err)
		}
		if count, _ := w.FailedToolCalls(); count != 0 {
			t.Fatalf("FailedToolCalls() = %d, want 0: the entry never reached the transcript", count)
		}
	})
	t.Run("rolled-back write", func(t *testing.T) {
		w, err := newWriterFS(fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created+1))), faultTranscriptPath, faultTestHeader(), true)
		if err != nil {
			t.Fatal(err)
		}
		w.TrackFailures(nil, 0)
		if rec, err := w.Record(failed, RecordOptions{Door: DoorDurable}); err == nil || rec.Recorded {
			t.Fatalf("faulted append = %+v, %v, want nothing recorded", rec, err)
		}
		if count, _ := w.FailedToolCalls(); count != 0 {
			t.Fatalf("FailedToolCalls() = %d, want 0: the entry was rolled back", count)
		}
		if _, err := w.Record(failed, RecordOptions{Door: DoorDurable}); err != nil {
			t.Fatal(err)
		}
		if count, _ := w.FailedToolCalls(); count != 1 {
			t.Fatalf("FailedToolCalls() = %d, want 1 once the retry landed", count)
		}
	})
}
