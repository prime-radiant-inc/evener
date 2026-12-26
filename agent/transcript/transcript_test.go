package transcript

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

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

// TestWriter_HeaderReturnsWrittenHeaderOnFreshWriter pins that a fresh
// NewWriter's Header() reports the header NewWriter wrote (with Kind and
// FormatVersion filled in by the writer itself), not a zero value.
func TestWriter_HeaderReturnsWrittenHeaderOnFreshWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	want := Header{SessionID: "hdr_fresh", ProfileID: "openai", Model: "gpt-5.2", SystemPrompt: "You are Evener."}
	w, err := NewWriter(path, want)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close() //nolint:errcheck // read-only assertion fixture
	got := w.Header()
	if got.SessionID != want.SessionID || got.ProfileID != want.ProfileID || got.Model != want.Model || got.SystemPrompt != want.SystemPrompt {
		t.Fatalf("fresh writer Header() = %#v, want the header NewWriter wrote %#v", got, want)
	}
	if got.Kind != "header" || got.FormatVersion != FormatVersion {
		t.Fatalf("fresh writer Header() kind/version = %q/%d, want header/%d", got.Kind, got.FormatVersion, FormatVersion)
	}
}

// TestWriter_HeaderOnNilWriterReturnsZeroHeader pins the nil-receiver
// contract: a nil *Writer reports the zero Header rather than panicking.
func TestWriter_HeaderOnNilWriterReturnsZeroHeader(t *testing.T) {
	var w *Writer
	if got := w.Header(); !reflect.DeepEqual(got, Header{}) {
		t.Fatalf("nil writer Header() = %#v, want the zero Header", got)
	}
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
	lines := readTranscriptLines(t, path)
	// header + 2 successful entries
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(lines))
	}

	var entry0, entry1 Entry
	if err := json.Unmarshal([]byte(lines[1]), &entry0); err != nil {
		t.Fatalf("unmarshal entry0: %v", err)
	}
	if err := json.Unmarshal([]byte(lines[2]), &entry1); err != nil {
		t.Fatalf("unmarshal entry1: %v", err)
	}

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

func TestWriter_PeriodicSync_SkipsSyncWithinInterval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := NewWriter(path, Header{
		SessionID: "sess-sync-001",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	// Set a long sync interval so rapid writes don't trigger sync.
	w.SyncInterval = 1 * time.Hour

	// Write several entries rapidly.
	for i := range 5 {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}

	// The dirty flag should be true (writes happened but no sync since header).
	w.mu.Lock()
	dirty := w.dirty
	w.mu.Unlock()
	if !dirty {
		t.Error("expected dirty=true after writes within sync interval")
	}

	// Close should flush all data.
	w.Close()

	// dirty must be false after Close: Close() is required to sync pending
	// writes before closing the file handle.
	w.mu.Lock()
	dirtyAfterClose := w.dirty
	w.mu.Unlock()
	if dirtyAfterClose {
		t.Error("expected dirty=false after Close() (Close must sync pending writes)")
	}

	// All data should be present after Close (header + 5 entries).
	lines := readTranscriptLines(t, path)
	if len(lines) != 6 {
		t.Fatalf("expected 6 lines (header + 5 entries), got %d", len(lines))
	}
}

func TestWriter_AppendDurableSyncsWithinInterval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := NewWriter(path, Header{
		SessionID: "sess-sync-durable",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()
	w.SyncInterval = 1 * time.Hour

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

	lines := readTranscriptLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want header + durable entry", len(lines))
	}
}

func TestWriter_PeriodicSync_SyncsAfterIntervalExpires(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := NewWriter(path, Header{
		SessionID: "sess-sync-002",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	// Set a very short sync interval.
	w.SyncInterval = 1 * time.Millisecond

	// Write first entry.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("first")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	// Advance lastSync into the past so the interval appears elapsed without
	// sleeping: the test is in the same package so it can reach the field directly.
	w.mu.Lock()
	w.lastSync = time.Now().Add(-2 * time.Millisecond)
	w.mu.Unlock()

	// Next write should trigger a sync because the interval has elapsed.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("second")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}

	// After the sync, dirty should be false.
	w.mu.Lock()
	dirty := w.dirty
	w.mu.Unlock()
	if dirty {
		t.Error("expected dirty=false after sync interval elapsed and write occurred")
	}
}

func TestWriter_PeriodicSync_ZeroIntervalSyncsEveryWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := NewWriter(path, Header{
		SessionID: "sess-sync-003",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	defer w.Close()

	// Zero interval = sync every write (backward compat).
	w.SyncInterval = 0

	for i := range 3 {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
		// After each write with zero interval, dirty should be false.
		w.mu.Lock()
		dirty := w.dirty
		w.mu.Unlock()
		if dirty {
			t.Errorf("Record %d: expected dirty=false with zero SyncInterval", i)
		}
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
				lines := readTranscriptLines(t, path)
				if len(lines) != 6 {
					t.Fatalf("expected 6 lines (header + 5 entries), got %d", len(lines))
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
				entries := readSharedFileEntries(t, path)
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
	last := readTranscriptLines(t, path)
	entry, err := DecodeEntry([]byte(last[len(last)-1]))
	if got := entry.Turn.Message.Content; err != nil || !reflect.DeepEqual(got, calls) || got[0].ToolCall.WireArguments() != spelled {
		t.Fatalf("restored %+v (%v), want live %+v replaying %q", got, err, calls, spelled)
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
