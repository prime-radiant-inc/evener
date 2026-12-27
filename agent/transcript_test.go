package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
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

func TestTranscriptWriter_LargeEntry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "large.transcript.jsonl")

	hdr := transcript.Header{SessionID: "test-large"}
	tw, err := transcript.NewWriter(path, hdr)
	if err != nil {
		t.Fatal(err)
	}

	// Create a 1MB tool result
	bigContent := strings.Repeat("x", 1024*1024)
	msg := llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_big",
				Content:    bigContent,
			},
		}},
	}
	turn := schema.NewTurn(schema.TurnToolResults, msg)

	if _, err := tw.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	tw.Close()

	// Read back and verify
	_, entries, _, err := readTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	// Verify the content survived the round-trip
	got, ok := entries[0].Turn.Message.Content[0].ToolResult.Content.(string)
	if !ok {
		t.Fatalf("expected string content, got %T", entries[0].Turn.Message.Content[0].ToolResult.Content)
	}
	if got != bigContent {
		t.Errorf("content length mismatch: got %d bytes, want %d", len(got), len(bigContent))
	}
}

// --- readTranscript tests ---

func TestReadTranscript_ReturnsHeaderAndEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	header := transcript.Header{
		SessionID:  "sess-read-001",
		CreatedAt:  time.Date(2026, 2, 18, 12, 0, 0, 0, time.UTC),
		ProfileID:  "anthropic-default",
		Model:      "claude-opus-4-6",
		WorkingDir: "/tmp/test",
	}

	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("Hello")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("Hi there")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResult("call-1", "result", false)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("Done")),
		schema.NewTurn(schema.TurnUserInput, llm.User("Thanks")),
	}
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	w.Close()

	gotHeader, entries, _, err := readTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}

	if gotHeader.SessionID != "sess-read-001" {
		t.Errorf("header session_id = %q, want %q", gotHeader.SessionID, "sess-read-001")
	}
	if gotHeader.ProfileID != "anthropic-default" {
		t.Errorf("header profile_id = %q, want %q", gotHeader.ProfileID, "anthropic-default")
	}
	if gotHeader.Model != "claude-opus-4-6" {
		t.Errorf("header model = %q, want %q", gotHeader.Model, "claude-opus-4-6")
	}

	if len(entries) != 5 {
		t.Fatalf("expected 5 entries, got %d", len(entries))
	}

	for i, entry := range entries {
		if entry.Seq != i {
			t.Errorf("entry %d seq = %d, want %d", i, entry.Seq, i)
		}
		if entry.Turn.Kind != turns[i].Kind {
			t.Errorf("entry %d turn kind = %q, want %q", i, entry.Turn.Kind, turns[i].Kind)
		}
	}
}

func TestReadTranscript_PartialLastLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	header := transcript.Header{
		SessionID: "sess-partial",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	}

	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}

	for i := range 3 {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	w.Close()

	// Append a partial JSON line (no closing brace, no trailing newline) to simulate crash.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	f.WriteString(`{"kind":"entry","seq":3,"turn":{"kind":"ASSISTANT"`)
	f.Close()

	gotHeader, entries, _, err := readTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}

	if gotHeader.SessionID != "sess-partial" {
		t.Errorf("header session_id = %q, want %q", gotHeader.SessionID, "sess-partial")
	}

	if len(entries) != 3 {
		t.Fatalf("expected 3 entries (partial line skipped), got %d", len(entries))
	}

	for i, entry := range entries {
		if entry.Seq != i {
			t.Errorf("entry %d seq = %d, want %d", i, entry.Seq, i)
		}
	}
}

func TestReadTranscript_EmptyFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.jsonl")

	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, _, _, err := readTranscript(context.Background(), path, "")
	if err == nil {
		t.Fatal("expected error for empty file, got nil")
	}
}

func TestReadTranscript_HeaderOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	header := transcript.Header{
		SessionID: "sess-header-only",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	}

	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	w.Close()

	gotHeader, entries, _, err := readTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}

	if gotHeader.SessionID != "sess-header-only" {
		t.Errorf("header session_id = %q, want %q", gotHeader.SessionID, "sess-header-only")
	}

	if len(entries) != 0 {
		t.Errorf("expected 0 entries, got %d", len(entries))
	}
}

// --- ResumeHistory tests ---

func TestResumeHistoryFromTranscript_NoCompaction(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("Hello"))},
		{Kind: "entry", Seq: 1, Turn: schema.NewTurn(schema.TurnAssistant, llm.Assistant("Hi"))},
		{Kind: "entry", Seq: 2, Turn: schema.NewTurn(schema.TurnToolResults, llm.ToolResult("call-1", "ok", false))},
		{Kind: "entry", Seq: 3, Turn: schema.NewTurn(schema.TurnAssistant, llm.Assistant("Done"))},
		{Kind: "entry", Seq: 4, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("Thanks"))},
	}

	history := ResumeHistory(entries)

	if len(history) != 5 {
		t.Fatalf("expected 5 turns, got %d", len(history))
	}

	expectedKinds := []schema.TurnKind{schema.TurnUserInput, schema.TurnAssistant, schema.TurnToolResults, schema.TurnAssistant, schema.TurnUserInput}
	for i, turn := range history {
		if turn.Kind != expectedKinds[i] {
			t.Errorf("turn %d kind = %q, want %q", i, turn.Kind, expectedKinds[i])
		}
	}
}

func TestResumeHistoryFromTranscript_WithCheckpoint(t *testing.T) {
	t.Parallel()
	entries := make([]transcript.Entry, 10)
	for i := range 10 {
		kind := schema.TurnAssistant
		msg := llm.Assistant(fmt.Sprintf("msg %d", i))
		switch i {
		case 0, 4, 9:
			kind = schema.TurnUserInput
			msg = llm.User(fmt.Sprintf("input %d", i))
		case 2, 5, 8:
			kind = schema.TurnToolResults
			msg = llm.ToolResult(fmt.Sprintf("call-%d", i), "ok", false)
		case 6:
			kind = schema.TurnCheckpoint
			msg = llm.User("checkpoint summary")
		}
		entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: schema.NewTurn(kind, msg)}
	}

	history := ResumeHistory(entries)

	// Should return: checkpoint (index 6), plus entries 7, 8, 9 = 4 turns total
	if len(history) != 4 {
		t.Fatalf("expected 4 turns (checkpoint + 3 after), got %d", len(history))
	}

	if history[0].Kind != schema.TurnCheckpoint {
		t.Errorf("first turn kind = %q, want %q", history[0].Kind, schema.TurnCheckpoint)
	}
	if history[0].Message.Text() != "checkpoint summary" {
		t.Errorf("first turn text = %q, want %q", history[0].Message.Text(), "checkpoint summary")
	}

	// Entries 7, 8, 9 follow the checkpoint
	expectedAfter := []schema.TurnKind{schema.TurnAssistant, schema.TurnToolResults, schema.TurnUserInput}
	for i, want := range expectedAfter {
		if history[i+1].Kind != want {
			t.Errorf("turn %d kind = %q, want %q", i+1, history[i+1].Kind, want)
		}
	}
}

func TestResumeHistoryFromTranscript_WithSummary(t *testing.T) {
	t.Parallel()
	entries := make([]transcript.Entry, 10)
	for i := range 10 {
		kind := schema.TurnAssistant
		msg := llm.Assistant(fmt.Sprintf("msg %d", i))
		switch i {
		case 0, 4, 9:
			kind = schema.TurnUserInput
			msg = llm.User(fmt.Sprintf("input %d", i))
		case 2, 5, 8:
			kind = schema.TurnToolResults
			msg = llm.ToolResult(fmt.Sprintf("call-%d", i), "ok", false)
		case 6:
			kind = schema.TurnSummary
			msg = llm.User("LLM summary of conversation")
		}
		entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: schema.NewTurn(kind, msg)}
	}

	history := ResumeHistory(entries)

	// Should return: summary (index 6), plus entries 7, 8, 9 = 4 turns total
	if len(history) != 4 {
		t.Fatalf("expected 4 turns (summary + 3 after), got %d", len(history))
	}

	if history[0].Kind != schema.TurnSummary {
		t.Errorf("first turn kind = %q, want %q", history[0].Kind, schema.TurnSummary)
	}
	if history[0].Message.Text() != "LLM summary of conversation" {
		t.Errorf("first turn text = %q, want %q", history[0].Message.Text(), "LLM summary of conversation")
	}

	// Entries 7, 8, 9 follow the summary
	expectedAfter := []schema.TurnKind{schema.TurnAssistant, schema.TurnToolResults, schema.TurnUserInput}
	for i, want := range expectedAfter {
		if history[i+1].Kind != want {
			t.Errorf("turn %d kind = %q, want %q", i+1, history[i+1].Kind, want)
		}
	}
}

// --- Session-integration tests ---

func TestSession_TranscriptCreatedOnNewSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Verify the transcript file exists at the expected path.
	tpath := schema.SessionTranscriptPath(stateDir, sess.ID())
	if _, err := os.Stat(tpath); os.IsNotExist(err) {
		t.Fatalf("transcript file not created at %s", tpath)
	}

	// Read it back and verify the header.
	header, entries, _, err := readTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}
	if header.SessionID != sess.ID() {
		t.Errorf("header session_id: got %q want %q", header.SessionID, sess.ID())
	}
	if header.ProfileID != "openai" {
		t.Errorf("header profile_id: got %q want %q", header.ProfileID, "openai")
	}
	if header.Model != "gpt-5.2" {
		t.Errorf("header model: got %q want %q", header.Model, "gpt-5.2")
	}
	if header.FormatVersion != transcript.FormatVersion {
		t.Errorf("header format_version: got %d want %d", header.FormatVersion, transcript.FormatVersion)
	}
	if header.Kind != "header" {
		t.Errorf("header kind: got %q want %q", header.Kind, "header")
	}
	if header.WorkingDir == "" {
		t.Error("header working_dir should not be empty")
	}
	if len(entries) != 0 {
		t.Errorf("expected 0 entries in fresh transcript, got %d", len(entries))
	}
}

func TestSession_NoTranscriptWithoutStateDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	// The transcript field should be nil.
	if sess.transcript != nil {
		t.Fatal("expected nil transcript when StateDir is empty")
	}
}

func TestSession_TranscriptRecordsTurns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("hello back")
	}))

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "hello back" {
		t.Fatalf("unexpected output: %q", out)
	}
	sess.Close()

	// Read the transcript and verify entries were recorded.
	tpath := schema.SessionTranscriptPath(stateDir, sess.ID())
	header, entries, _, err := readTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}
	if header.SessionID != sess.ID() {
		t.Errorf("header session_id mismatch")
	}

	// Expect at least an environment-context turn, a user input turn, and an
	// assistant turn.
	if len(entries) < 3 {
		t.Fatalf("expected at least 3 transcript entries, got %d", len(entries))
	}

	// First entry should be the harness-injected environment context that
	// precedes every first user turn.
	if entries[0].Turn.Kind != schema.TurnEnvironment {
		t.Errorf("first entry kind: got %q want %q", entries[0].Turn.Kind, schema.TurnEnvironment)
	}

	// Second entry should be user input.
	if entries[1].Turn.Kind != schema.TurnUserInput {
		t.Errorf("second entry kind: got %q want %q", entries[1].Turn.Kind, schema.TurnUserInput)
	}
	if entries[1].Turn.Message.Text() != "hello" {
		t.Errorf("second entry text: got %q want %q", entries[1].Turn.Message.Text(), "hello")
	}

	// Third entry should be the assistant's communicate tool call.
	if entries[2].Turn.Kind != schema.TurnAssistant {
		t.Errorf("third entry kind: got %q want %q", entries[2].Turn.Kind, schema.TurnAssistant)
	}
	var communicateCalls int
	for _, part := range entries[2].Turn.Message.Content {
		if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.Name == "communicate" {
			communicateCalls++
		}
	}
	if communicateCalls != 1 {
		t.Errorf("third entry should record communicate tool call, got %+v", entries[2].Turn.Message.Content)
	}

	// Sequence numbers should be monotonically increasing.
	for i := 1; i < len(entries); i++ {
		if entries[i].Seq <= entries[i-1].Seq {
			t.Errorf("entry[%d].Seq = %d not greater than entry[%d].Seq = %d",
				i, entries[i].Seq, i-1, entries[i-1].Seq)
		}
	}
}

func TestSession_TranscriptClosedOnSessionClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(stateDir))

	if sess.transcript == nil {
		t.Fatal("expected non-nil transcript")
	}

	sess.Close()

	// After Close, the transcript file should be readable (properly flushed).
	tpath := schema.SessionTranscriptPath(stateDir, sess.ID())
	_, _, _, err := readTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcript not readable after Close: %v", err)
	}
}

func TestSubagent_TranscriptHasParentLinkage(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	cfg := SessionConfig{
		StateDir: stateDir,
		spawn: spawnConfig{
			parentSessionID: "parent-session-123",
			subagentTask:    "implement auth middleware",
			depth:           2,
		},
	}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Drain the event channel so Close doesn't block.
	drainSessionEvents(sess)

	// Read the transcript and verify parent linkage fields.
	files, _ := filepath.Glob(filepath.Join(stateDir, schema.SessionsSubdir, "*.transcript.jsonl"))
	if len(files) != 1 {
		t.Fatalf("expected 1 transcript, got %d", len(files))
	}
	hdr, _, _, err := readTranscript(context.Background(), files[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if hdr.ParentSessionID != "parent-session-123" {
		t.Errorf("ParentSessionID = %q, want %q", hdr.ParentSessionID, "parent-session-123")
	}
	if hdr.Task != "implement auth middleware" {
		t.Errorf("Task = %q, want %q", hdr.Task, "implement auth middleware")
	}
	if hdr.Depth != 2 {
		t.Errorf("Depth = %d, want 2", hdr.Depth)
	}
}

func TestRootSession_TranscriptHasEmptyParentFields(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	// Root session: no parent fields set.
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	drainSessionEvents(sess)

	files, _ := filepath.Glob(filepath.Join(stateDir, schema.SessionsSubdir, "*.transcript.jsonl"))
	if len(files) != 1 {
		t.Fatalf("expected 1 transcript, got %d", len(files))
	}
	hdr, _, _, err := readTranscript(context.Background(), files[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if hdr.ParentSessionID != "" {
		t.Errorf("ParentSessionID = %q, want empty", hdr.ParentSessionID)
	}
	if hdr.Task != "" {
		t.Errorf("Task = %q, want empty", hdr.Task)
	}
	if hdr.Depth != 0 {
		t.Errorf("Depth = %d, want 0", hdr.Depth)
	}
}

func TestSubagent_DepthSetFromConfig(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		spawn: spawnConfig{depth: 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	drainSessionEvents(sess)

	if sess.depth != 3 {
		t.Errorf("sess.depth = %d, want 3", sess.depth)
	}
}

// --- Full lifecycle integration test ---

func TestSession_TranscriptFullLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	c := llm.NewClient()
	var window int

	// Adapter: first call returns a read_file tool call, second call returns "done".
	// This pattern repeats for each ProcessInput.
	secondReadDone := func(req llm.Request) llm.Response { return agenttest.FinalResponse("done with second read") }
	steps := []func(llm.Request) llm.Response{
		// Round 1, input 1: read a big file.
		func(req llm.Request) llm.Response {
			return llm.Response{
				Usage: llm.Usage{InputTokens: window * 91 / 100},
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:        "c1",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"file_path":"big.txt"}`),
						}},
					},
				},
			}
		},
		// Round 1, after tool result: finish.
		func(req llm.Request) llm.Response {
			return agenttest.FinalResponse("finished reading")
		},
		// Round 2, input 2: read again.
		func(req llm.Request) llm.Response {
			return llm.Response{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:        "c2",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"file_path":"big.txt"}`),
						}},
					},
				},
			}
		},
		// Round 2, after tool result: finish.
		secondReadDone,
		// Some context-management paths can trigger one more completion round
		// after compaction before returning the final answer.
		secondReadDone,
	}
	c.Register(newFakeAdapter("openai", steps...))

	// Write a big file that will fill a small context window.
	bigContent := strings.Repeat("line of content\n", 200)
	env := execenv.NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("big.txt", bigContent); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Size the window from this session's own standing request. The system
	// prompt states host facts (temp paths, toolchain probes), so a fixed
	// window fits on one host and not another. The window holds the standing
	// request plus a checkpoint and two reads of big.txt (about 2.5k tokens)
	// above the 91% usage the first round reports, which clears the 90%
	// checkpoint trigger of whatever window results; 15k of headroom keeps the
	// next request under the window (9% of it exceeds that growth).
	profile := withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2"))
	standing := standingRequestTokens(t, dir, profile, SessionConfig{StateDir: t.TempDir()}, "read the big file")
	window = standing + 15_000
	profile = withContextWindow(profile, window)

	sess, err := NewSession(c, profile, env, SessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// This lifecycle test scripts exact model steps and crosses the compaction
	// threshold; mute the default-on note elicitation so it doesn't steal a step.
	muteNoteElicitation(sess)
	sess.contextMgr.PreserveRecentTurns = 2

	// Drain events in background to prevent blocking.
	var evs []events.SessionEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			evs = append(evs, ev)
		}
	}()

	// TRIPWIRE: every model step here is scripted and answered in-process with
	// no I/O; the full two-input lifecycle normally completes in well under a
	// second. 30s only fires on a genuine hang.
	ctx := tripwireCtx(t)

	// First input: reads big file, fills context.
	out1, err := sess.ProcessInput(ctx, "read the big file", nil)
	if err != nil {
		t.Fatalf("ProcessInput 1: %v", err)
	}
	if out1 == "" {
		t.Fatal("ProcessInput 1 returned empty")
	}

	// Second input: reads again, should trigger compaction.
	out2, err := sess.ProcessInput(ctx, "read it again", nil)
	if err != nil {
		t.Fatalf("ProcessInput 2: %v", err)
	}
	if out2 == "" {
		t.Fatal("ProcessInput 2 returned empty")
	}

	sess.Close()
	<-done

	// --- Verify compaction occurred ---
	foundCompaction := false
	for _, e := range evs {
		if e.Kind == events.EventContextCompaction {
			foundCompaction = true
		}
	}
	if !foundCompaction {
		t.Fatal("expected CONTEXT_COMPACTION event with small context window")
	}

	// --- Read the transcript ---
	tpath := schema.SessionTranscriptPath(stateDir, sess.ID())
	hdr, entries, _, err := readTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}

	// --- Verify header ---
	if hdr.Kind != "header" {
		t.Errorf("header kind = %q, want %q", hdr.Kind, "header")
	}
	if hdr.FormatVersion != transcript.FormatVersion {
		t.Errorf("FormatVersion = %d, want %d", hdr.FormatVersion, transcript.FormatVersion)
	}
	if hdr.SessionID != sess.ID() {
		t.Errorf("SessionID = %q, want %q", hdr.SessionID, sess.ID())
	}
	if hdr.ProfileID != "openai" {
		t.Errorf("ProfileID = %q, want %q", hdr.ProfileID, "openai")
	}
	if hdr.Model != "gpt-5.2" {
		t.Errorf("Model = %q, want %q", hdr.Model, "gpt-5.2")
	}

	// --- Verify seq numbers are monotonically increasing ---
	for i, e := range entries {
		if e.Kind != "entry" {
			t.Errorf("entry %d: kind = %q, want %q", i, e.Kind, "entry")
		}
		if i > 0 && e.Seq <= entries[i-1].Seq {
			t.Errorf("entry %d: seq = %d not greater than entry %d: seq = %d",
				i, e.Seq, i-1, entries[i-1].Seq)
		}
	}

	// --- Collect turn kinds ---
	kinds := map[schema.TurnKind]int{}
	for _, e := range entries {
		kinds[e.Turn.Kind]++
	}

	// Must have user input, assistant, and tool results turns.
	if kinds[schema.TurnUserInput] == 0 {
		t.Error("no USER_INPUT turns in transcript")
	}
	if kinds[schema.TurnAssistant] == 0 {
		t.Error("no ASSISTANT turns in transcript")
	}
	if kinds[schema.TurnToolResults] == 0 {
		t.Error("no TOOL_RESULTS turns in transcript")
	}

	// Must have at least one compaction turn (checkpoint or summary).
	if kinds[schema.TurnCheckpoint]+kinds[schema.TurnSummary] == 0 {
		t.Errorf("no compaction turns (CHECKPOINT or SUMMARY) in transcript; kinds: %v", kinds)
	}

	// --- Verify compaction turn is sequenced correctly ---
	// The compaction turn should appear after the turns that preceded it, not at the very start.
	var firstCompactionSeq = -1
	for _, e := range entries {
		if e.Turn.Kind == schema.TurnCheckpoint || e.Turn.Kind == schema.TurnSummary {
			firstCompactionSeq = e.Seq
			break
		}
	}
	if firstCompactionSeq < 1 {
		t.Errorf("compaction turn at seq %d; expected after at least one regular turn", firstCompactionSeq)
	}

	// --- Verify original tool output is preserved in transcript (not masked) ---
	// Compaction rewrites only the in-memory history; the transcript keeps the
	// full original content.
	for _, e := range entries {
		if e.Turn.Kind == schema.TurnToolResults {
			text := toolResultContent(e.Turn)
			// The original tool output should contain the actual file content,
			// not a masked summary like "[read_file: big.txt, N lines]".
			if strings.HasPrefix(text, "[read_file:") {
				t.Errorf("tool result at seq %d appears masked in transcript: %q", e.Seq, text[:min(len(text), 60)])
			}
			break // check just the first tool result
		}
	}

	// --- Verify total entry count is reasonable ---
	// Two ProcessInput calls, each with: user_input, assistant (tool call), tool_results, assistant (text)
	// = 8 regular turns + at least 1 compaction turn = 9+
	if len(entries) < 5 {
		t.Errorf("expected at least 5 transcript entries, got %d", len(entries))
	}
}

// --- Compaction turns flow through transcript ---

// --- Sub-agent transcript persistence ---
func TestSession_StateDirSessionsPathConflictFailsClosedAtDelegateBootstrap(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	if err := os.WriteFile(schema.SessionsDir(stateDir), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("first")
	}))

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	cfg := SessionConfig{StateDir: stateDir}
	sess, err := NewSession(c, testProfile("openai", "test", 100000), env, cfg)
	if err == nil {
		sess.Close()
		t.Fatal("NewSession succeeded with unusable state sessions path")
	}
}

// --- Fix 2: readTranscript returns corrupt line count ---

func TestReadTranscript_RejectsCorruptInteriorLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	// Write a valid transcript with 3 entries.
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "sess-corrupt",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	for i := range 3 {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("msg %d", i))), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	w.Close()

	// Insert two corrupt lines into the middle.
	data, _ := os.ReadFile(path)
	lines := bytes.Split(data, []byte("\n"))
	// lines: header, entry0, entry1, entry2, "" (trailing)
	// Insert corrupt lines between entry1 and entry2.
	rebuilt := [][]byte{
		lines[0], // header
		lines[1], // entry0
		[]byte(`{not valid json`),
		lines[2], // entry1
		[]byte(`also corrupt`),
		lines[3], // entry2
	}
	os.WriteFile(path, bytes.Join(rebuilt, []byte("\n")), 0o644)
	// Append final newline.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	f.WriteString("\n")
	f.Close()

	_, entries, skipped, err := readTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("readTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

func TestReadTranscript_ZeroCorruptLinesOnCleanFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "sess-clean",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("msg")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	w.Close()

	_, entries, skipped, err := readTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if skipped != 0 {
		t.Errorf("expected 0 skipped lines, got %d", skipped)
	}
}

// --- Fix 3: transcript.OpenWriter single file handle ---

func TestOpenTranscriptWriter_SingleFileHandle(t *testing.T) {
	t.Parallel()
	// This test verifies that transcript.OpenWriter uses a single file handle
	// for read-truncate-append, not separate open calls. We do this by
	// verifying that a partial-line truncation + append works correctly
	// even in a single operation. If there were separate open calls, we
	// couldn't observe a difference directly, but we verify the behavior
	// is correct (truncation + append with correct seq).
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")

	// Write header + 2 entries.
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "sess-handle",
		CreatedAt: time.Now().UTC(),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	for _, text := range []string{"msg 0", "msg 1"} {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	w.Close()

	// Append a partial line to simulate a crash.
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	f.WriteString(`{"kind":"entry","seq":2`)
	f.Close()

	// Open for resume: should truncate partial line and continue at seq 2.
	w2, err := transcript.OpenWriter(path)
	if err != nil {
		t.Fatalf("transcript.OpenWriter: %v", err)
	}
	if _, err := w2.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("msg 2")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	w2.Close()

	// Read back: should have header + 3 clean entries, no partial line.
	_, entries, skipped, err := readTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}
	if skipped != 0 {
		t.Errorf("expected 0 skipped, got %d", skipped)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	for i, e := range entries {
		if e.Seq != i {
			t.Errorf("entry %d seq = %d, want %d", i, e.Seq, i)
		}
	}
}

func TestSession_TranscriptHeaderContainsSystemPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	tpath := schema.SessionTranscriptPath(stateDir, sess.ID())
	header, _, _, err := readTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("readTranscript: %v", err)
	}

	if header.SystemPrompt == "" {
		t.Fatal("expected non-empty system_prompt in transcript header")
	}

	if header.SystemPrompt != sess.cachedSystemPrompt {
		t.Errorf("transcript header system_prompt differs from the rendered prompt (%d vs %d bytes)",
			len(header.SystemPrompt), len(sess.cachedSystemPrompt))
	}
}

func TestTranscriptReadersRejectCorruptNonFinalLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "child-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("hello")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append turn: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("transcript lines = %d, want header and entry", len(lines))
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	if _, err := f.WriteString("{not-json}\n"); err != nil {
		t.Fatalf("append corrupt line: %v", err)
	}
	if _, err := f.WriteString(lines[1] + "\n"); err != nil {
		t.Fatalf("append valid line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}

	if _, err := readStrictChildTranscript(path, "", "child-session", 0); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
	_, entries, skipped, err := readTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("readTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

func TestStrictChildTranscriptSessionMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "other-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}

	if _, err := readStrictChildTranscript(path, "", "child-session", 0); err == nil || !strings.Contains(err.Error(), "transcript_session_mismatch") {
		t.Fatalf("strict read error = %v, want transcript_session_mismatch", err)
	}
}

func TestStrictChildTranscriptCorruptBodyPrecedesSessionMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "other-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("hello")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append turn: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	lines := readTranscriptLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("transcript lines = %d, want header and entry", len(lines))
	}
	if err := os.WriteFile(path, []byte(lines[0]+"\n{not-json}\n"+lines[1]+"\n"), 0o644); err != nil {
		t.Fatalf("rewrite transcript: %v", err)
	}

	if _, err := readStrictChildTranscript(path, "", "child-session", 0); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
	_, entries, skipped, err := readTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("readTranscript = entries %d skipped %d err %v, want corruption error", len(entries), skipped, err)
	}
}

func TestStrictChildTranscriptRejectsMalformedHeaderShape(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		line string
	}{
		{
			name: "missing kind",
			line: `{"session_id":"child-session","format_version":2}`,
		},
		{
			name: "wrong kind",
			line: `{"kind":"entry","session_id":"child-session","format_version":2}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(tc.line+"\n"), 0o644); err != nil {
				t.Fatalf("write transcript: %v", err)
			}

			if _, err := readStrictChildTranscript(path, "", "child-session", 0); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("strict read error = %v, want ErrUnsupportedFormat", err)
			}
			if _, _, _, err := readTranscript(context.Background(), path, ""); !errors.Is(err, transcript.ErrUnsupportedFormat) {
				t.Fatalf("readTranscript error = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

func TestStrictChildTranscriptRejectsOversizedHeaderLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 65)+"\n"), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	if _, err := readStrictChildTranscript(path, "", "child-session", 64); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
}

func TestStrictChildTranscriptRejectsOversizedBodyLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID: "child-session",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open transcript for append: %v", err)
	}
	if _, err := f.WriteString(strings.Repeat("x", 65) + "\n"); err != nil {
		t.Fatalf("append oversized line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}

	if _, err := readStrictChildTranscript(path, "", "child-session", 64); err == nil || !strings.Contains(err.Error(), "corrupt_child_transcript") {
		t.Fatalf("strict read error = %v, want corrupt_child_transcript", err)
	}
	_, _, _, err = readTranscript(context.Background(), path, "")
	if !isTranscriptLineError(err) {
		t.Fatalf("readTranscript error = %v, want corruption error", err)
	}
}

func TestReadSessionTranscriptRejectsInvalidArgumentsBeforeOpeningTranscript(t *testing.T) {
	dir := newBucket(t)
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	writeFindSession(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()}, "semantic turn")
	deps := &toolDeps{stateDir: dir, sessionID: sessionID}

	originalOpen := openTranscriptFile
	openCount := 0
	openTranscriptFile = func(path, root string) (io.ReadCloser, error) {
		openCount++
		return originalOpen(path, root)
	}
	t.Cleanup(func() { openTranscriptFile = originalOpen })

	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "offset without expansion", args: map[string]any{"offset_bytes": float64(1)}, want: "invalid_request: offset_bytes"},
		{name: "max without expansion", args: map[string]any{"max_bytes": float64(1)}, want: "invalid_request: max_bytes"},
		{name: "negative expand turn", args: map[string]any{"expand_turn": float64(-1)}, want: "invalid_request: expand_turn"},
		{name: "negative offset", args: map[string]any{"expand_turn": float64(1), "offset_bytes": float64(-1)}, want: "invalid_request: offset_bytes"},
		{name: "zero max", args: map[string]any{"expand_turn": float64(1), "max_bytes": float64(0)}, want: "invalid_request: max_bytes"},
		{name: "oversized max", args: map[string]any{"expand_turn": float64(1), "max_bytes": float64(maxExpansionBytes + 1)}, want: "invalid_request: max_bytes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := openCount
			_, err := execReadSessionTranscript(context.Background(), deps, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			if openCount != before {
				t.Fatalf("invalid request opened transcript %d times", openCount-before)
			}
		})
	}
}

func executeReadSessionTranscript(t *testing.T, deps *toolDeps, args map[string]any) tool.ExecResult {
	t.Helper()
	value, err := execReadSessionTranscript(context.Background(), deps, args)
	if err != nil {
		return tool.ExecResult{ToolName: "read_transcript", IsError: true, Output: err.Error(), FullOutput: err.Error(), Err: err}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal internal transcript read: %v", err)
	}
	return tool.ExecResult{ToolName: "read_transcript", Output: string(raw), FullOutput: string(raw)}
}

func TestReadSessionTranscriptOversizedExpansionIsBytePaged(t *testing.T) {
	t.Parallel()
	dir := newBucket(t)
	const sessionID = "02wMz5Txv9yYdSRJat13MZ"
	path := transcriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	callID := "call-oversized-expansion"
	assistant := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: callID, Name: "shell", Arguments: json.RawMessage(`{"command":"large"}`)},
	}}}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, assistant), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	var largeResult strings.Builder
	for i := range 200 {
		fmt.Fprintf(&largeResult, "oversized-line-%03d-%s\n", i, strings.Repeat("x", 3000))
	}
	toolResult := llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "shell", Content: largeResult.String()},
	}}}
	if _, err := w.Record(schema.NewTurn(schema.TurnToolResults, toolResult), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})
	deps := &toolDeps{stateDir: dir, sessionID: sessionID}

	first := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"expand_turn": float64(0),
		"max_bytes":   float64(1024),
	}))
	content := first["content"].(string)
	if !strings.Contains(content, "oversized-line-000") || !strings.Contains(content, "oversized-line-199") {
		t.Fatalf("bounded content lacks head/tail evidence: %s", content[:min(len(content), 2000)])
	}
	if strings.Contains(content, "oversized-line-100") {
		t.Fatal("bounded content included elided middle evidence")
	}
	expansion, ok := first["expansion"].(map[string]any)
	if !ok || expansion["bytes_returned"] != float64(1024) || expansion["total_bytes"].(float64) <= 1024 {
		t.Fatalf("first expansion = %#v", first["expansion"])
	}
	continuation, ok := first["continuation"].(map[string]any)
	if !ok || continuation["expand_turn"] != float64(0) || continuation["offset_bytes"] != float64(1024) {
		t.Fatalf("first continuation = %#v", first["continuation"])
	}

	second := decodeReadEnvelope(t, marshalRead(t, deps, map[string]any{
		"expand_turn":  float64(0),
		"offset_bytes": continuation["offset_bytes"],
		"max_bytes":    float64(1024),
	}))
	secondExpansion := second["expansion"].(map[string]any)
	if secondExpansion["offset_bytes"] != float64(1024) || secondExpansion["bytes_returned"].(float64) > 1024 {
		t.Fatalf("second expansion = %#v", secondExpansion)
	}
	if got := len(marshalRead(t, deps, map[string]any{"expand_turn": float64(0), "max_bytes": float64(maxExpansionBytes)})); got > hardCapChars {
		t.Fatalf("maximum transcript expansion envelope = %d bytes, exceeds hard cap %d", got, hardCapChars)
	}
}

func TestReadSessionTranscriptOversizedAssistantSpansUseHeadTailWithinFinalOutputBound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message func(*testing.T, string) llm.Message
	}{
		{
			name: "assistant text",
			message: func(_ *testing.T, payload string) llm.Message {
				return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: payload}}}
			},
		},
		{
			name: "result tool message",
			message: func(t *testing.T, payload string) llm.Message {
				t.Helper()
				args, err := json.Marshal(map[string]any{"message": payload})
				if err != nil {
					t.Fatalf("marshal result-tool message: %v", err)
				}
				return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "call-result-tool-oversized",
						Name:      "communicate",
						Arguments: args,
					},
				}}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newBucket(t)
			sessionID := identifier.MustNewSessionID()
			path := transcriptPath(dir, sessionID)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			prefix := strings.ReplaceAll(tc.name, " ", "-")
			head := prefix + "-head-sentinel"
			middle := prefix + "-middle-sentinel"
			tail := prefix + "-tail-sentinel"
			payload := head + "\n" + strings.Repeat("h", 120_000) + middle + strings.Repeat("t", 120_000) + "\n" + tail
			w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, tc.message(t, payload)), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				_ = w.Close()
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})

			result := executeReadSessionTranscript(t, &toolDeps{stateDir: dir, sessionID: sessionID}, map[string]any{
				"expand_turn": float64(0),
				"max_bytes":   float64(maxExpansionBytes),
			})
			if result.IsError {
				t.Fatalf("read_session_transcript error: %s", result.Output)
			}
			if got := len([]byte(result.Output)); got > hardCapChars {
				t.Errorf("final emitted transcript = %d bytes, exceeds %d", got, hardCapChars)
			}
			var env map[string]any
			if err := json.Unmarshal([]byte(result.Output), &env); err != nil {
				t.Fatalf("decode emitted transcript: %v", err)
			}
			content, _ := env["content"].(string)
			for _, sentinel := range []string{head, tail} {
				if !strings.Contains(content, sentinel) {
					t.Errorf("bounded content omitted %q", sentinel)
				}
			}
			if strings.Contains(content, middle) {
				t.Errorf("bounded content retained middle sentinel %q", middle)
			}
			if _, ok := env["continuation"].(map[string]any); !ok {
				t.Error("oversized exact span omitted continuation")
			}
		})
	}
}

func TestReadSessionTranscriptOversizedEscapeHeavyExpansionBudgetsFinalOutput(t *testing.T) {
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const (
		head   = "escape-heavy-head-sentinel"
		middle = "escape-heavy-middle-sentinel"
		tail   = "escape-heavy-tail-sentinel"
	)
	payload := head + strings.Repeat("\x00", 40_000) + middle + strings.Repeat("\x00", 40_000) + tail
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(payload)), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})

	result := executeReadSessionTranscript(t, &toolDeps{stateDir: dir, sessionID: sessionID}, map[string]any{
		"expand_turn": float64(0),
		"max_bytes":   float64(maxExpansionBytes),
	})
	if result.IsError {
		t.Fatalf("read_session_transcript error: %s", result.Output)
	}
	if got := len([]byte(result.Output)); got > hardCapChars {
		t.Fatalf("final emitted transcript = %d bytes, exceeds %d", got, hardCapChars)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(result.Output), &env); err != nil {
		t.Fatalf("decode emitted transcript: %v", err)
	}
	content := env["content"].(string)
	if !strings.Contains(content, head) || !strings.Contains(content, tail) || strings.Contains(content, middle) {
		t.Fatalf("escape-heavy head/tail content contract failed")
	}
	expansion := env["expansion"].(map[string]any)
	if expansion["bytes_returned"].(float64) <= 0 {
		t.Fatalf("escape-heavy expansion = %#v", expansion)
	}
	if _, ok := env["continuation"].(map[string]any); !ok {
		t.Fatal("escape-heavy expansion omitted continuation")
	}
}

func TestReadSessionTranscriptEscapeHeavyMarkdownStaysValidWithinSerializedBackstop(t *testing.T) {
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	const (
		head   = "ordinary-escape-head-sentinel"
		middle = "ordinary-escape-middle-sentinel"
		tail   = "ordinary-escape-tail-sentinel"
	)
	payload := head + strings.Repeat("\x00", 55_000) + middle + strings.Repeat("\x00", 55_000) + tail
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User(payload)), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})

	result := executeReadSessionTranscript(t, &toolDeps{stateDir: dir, sessionID: sessionID}, nil)
	if result.IsError {
		t.Fatalf("read_session_transcript error: %s", result.Output)
	}
	if got := len([]byte(result.Output)); got > hardCapChars {
		t.Fatalf("serialized markdown envelope = %d bytes, exceeds %d", got, hardCapChars)
	}
	var envelope map[string]any
	if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
		t.Fatalf("registry emitted invalid transcript JSON: %v", err)
	}
	content, _ := envelope["content"].(string)
	if !strings.Contains(content, head) || !strings.Contains(content, tail) {
		t.Fatalf("bounded markdown omitted head/tail evidence")
	}
	if strings.Contains(content, middle) {
		t.Fatalf("bounded markdown retained elided middle evidence")
	}
}

func TestReadSessionTranscriptExpansionLosslesslyReturnsEverySemanticTurn(t *testing.T) {
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	fixed := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	turn := func(kind schema.TurnKind, message llm.Message) schema.Turn {
		return schema.Turn{Kind: kind, Message: message, Timestamp: fixed}
	}
	assistant := turn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: "duplicate", Name: "inspect", Arguments: json.RawMessage(`{"path":"/tmp/a"}`)},
	}}})
	assistant.AttemptGroupID = "attempt-group-1"
	assistant.ResponseID = "resp-1"
	assistant.ResponseIDHash = "resp-hash-1"
	assistant.ResponseProvider = "provider-1"
	assistant.ResponseModel = "model-1"
	assistant.ResponseRequestModel = "request-model-1"
	assistant.ResponseEndpointFamily = "endpoint-family-1"
	assistant.ResponseProtocol = "protocol-1"
	assistant.ResponseEndpoint = "endpoint-1"
	assistant.ResponseStorageScopeFingerprint = "storage-scope-1"
	assistant.ResponseRequestFingerprint = "request-fingerprint-1"
	assistant.ResponseContextMarker = "context-marker-1"
	assistant.Usage = llm.Usage{InputTokens: 111, OutputTokens: 22, TotalTokens: 133}

	steering := turn(schema.TurnSteering, llm.User("steering"))
	steering.SteeringSource = events.SteeringSourceUser
	steering.SteeringKind = events.SteeringKindTaskInactive
	steering.GoalContinuation = &schema.GoalContinuationInfo{Text: "goal continuation notice"}
	steering.ClientMutationID = "client-mutation-1"
	steering.StableTurnID = "stable-turn-1"
	steering.OwningTurnID = "owning-turn-1"

	modelSwitch := turn(schema.TurnModelSwitch, llm.User("model switch"))
	modelSwitch.ModelSwitch = &schema.ModelSwitchInfo{
		OldProvider: "old-provider", OldModel: "old-model",
		NewProvider: "new-provider", NewModel: "new-model",
	}

	userInput := turn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "user image"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte{0, 255, 1, 254}, MediaType: "image/png", Detail: "high"}},
	}})
	userInput.SkillState = &schema.SkillTurnState{
		Outcomes: []schema.SkillActivationOutcome{{
			Revision: 7, SessionID: "session-1", InvocationID: "invocation-1",
			ToolCallID: "tool-call-1", ClientMutationID: "cmid-1", Status: "active",
		}},
		Obligations: []schema.SkillDeliveryObligation{{
			InvocationID: "invocation-1", ToolCallID: "tool-call-1",
			ClientMutationID: "cmid-1", AtomicGroupID: "group-1", Route: "tool",
		}},
	}

	failed := turn(schema.TurnFailure, llm.System("provider failed"))
	failed.Error = &schema.TurnFailureInfo{
		Message: "provider failed", Source: "provider",
		Title: "provider failed", Hint: "retry",
	}

	hookDone := turn(schema.TurnHookCompleted, llm.System("hook ran"))
	hookDone.Hook = &schema.HookInfo{
		Event: "PreToolUse", HookType: "command", Matcher: "shell",
		PluginName: "plugin-1", ExitCode: 0, DurationMS: 12,
	}

	toolResults := turn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "duplicate", Name: "inspect", Content: map[string]any{"paired": true}}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "duplicate", Name: "inspect", Content: "duplicate-id-result"}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "inspect", Content: "empty-id-result", ToolState: json.RawMessage(`{"state":"empty"}`)}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "orphan", Name: "inspect", Content: "orphan-result", ImageData: []byte{0, 1, 2}, ImageMediaType: "image/png"}},
	}})
	toolResults.CodeCalls = schema.NewCodeCalls([]schema.CodeCallEvidence{{
		OuterCallID:    "duplicate",
		ResultOrdinal:  0,
		CellID:         "cell-lossless-1",
		WorkspaceGenID: "gen-lossless-1",
		DurationMS:     42,
		Status:         "completed",
		Phases:         []schema.CodePhaseRecord{{Phase: "load", TimestampMS: 1000}},
	}})

	turns := []schema.Turn{
		assistant,
		toolResults,
		userInput,
		turn(schema.TurnTool, llm.ToolResultNamed("legacy", "legacy_tool", map[string]any{"legacy": true}, false)),
		steering,
		turn(schema.TurnSystem, llm.Message{Role: llm.RoleSystem, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "system"}}}),
		turn(schema.TurnCheckpoint, llm.User("checkpoint")),
		turn(schema.TurnSummary, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "summary"}}}),
		modelSwitch,
		failed,
		hookDone,
		turn(schema.TurnEnvironment, llm.System("environment")),
		turn(schema.TurnNotesContext, llm.User("notes context")),
	}
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	for _, semanticTurn := range turns {
		if _, err := w.Record(semanticTurn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			_ = w.Close()
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: fixed})

	lines := readTranscriptLines(t, path)[1:]
	expectedEntries := make([]transcript.Entry, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal([]byte(line), &expectedEntries[i]); err != nil {
			t.Fatalf("decode persisted entry %d: %v", i, err)
		}
	}
	type expectedSpan struct {
		first int
		last  int
	}
	// Selecting either side of an owned assistant/results pair expands the same
	// exact persisted span.
	expectedSpans := map[int]expectedSpan{0: {first: 0, last: 2}, 1: {first: 0, last: 2}}
	for i := 2; i < len(expectedEntries); i++ {
		expectedSpans[i] = expectedSpan{first: i, last: i + 1}
	}

	deps := &toolDeps{stateDir: dir, sessionID: sessionID}
	for selector, span := range expectedSpans {
		t.Run(fmt.Sprintf("turn_%d_%s", selector, turns[selector].Kind), func(t *testing.T) {
			var recovered []byte
			offset := 0
			for range 100 {
				result := executeReadSessionTranscript(t, deps, map[string]any{
					"expand_turn":  float64(selector),
					"offset_bytes": float64(offset),
					"max_bytes":    float64(37),
				})
				if result.IsError {
					t.Fatalf("expand semantic turn: %s", result.Output)
				}
				var envelope struct {
					Expansion struct {
						transcriptTurnExpansion
						Representation string `json:"representation"`
					} `json:"expansion"`
					Continuation *transcriptTurnContinuation `json:"continuation"`
				}
				if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
					t.Fatalf("decode expansion envelope: %v", err)
				}
				if envelope.Expansion.Representation != transcriptV2JSONLRepresentation {
					t.Fatalf("expansion representation = %q", envelope.Expansion.Representation)
				}
				chunk, err := decodeTranscriptExpansion(&envelope.Expansion.transcriptTurnExpansion)
				if err != nil {
					t.Fatal(err)
				}
				recovered = append(recovered, chunk...)
				if envelope.Continuation == nil {
					break
				}
				if envelope.Continuation.OffsetBytes <= offset {
					t.Fatalf("continuation did not advance: %d -> %d", offset, envelope.Continuation.OffsetBytes)
				}
				offset = envelope.Continuation.OffsetBytes
			}

			var got []transcript.Entry
			scanner := bufio.NewScanner(bytes.NewReader(recovered))
			for scanner.Scan() {
				var entry transcript.Entry
				if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
					t.Fatalf("expanded JSONL is not a transcript entry: %v", err)
				}
				got = append(got, entry)
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			wantRaw := []byte(strings.Join(lines[span.first:span.last], "\n") + "\n")
			if !bytes.Equal(recovered, wantRaw) {
				t.Fatalf("expanded JSONL differs from persisted entries for turn %d", selector)
			}
			want := expectedEntries[span.first:span.last]
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("expanded entries = %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

func TestReadSessionTranscriptExpansionPagesRawBytesNotEnvelopeEscapes(t *testing.T) {
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("\x00", 512))), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})
	rawBytes := len(readTranscriptLines(t, path)[1]) + 1

	result := executeReadSessionTranscript(t, &toolDeps{stateDir: dir, sessionID: sessionID}, map[string]any{
		"expand_turn": float64(0),
		"max_bytes":   float64(rawBytes + 1),
	})
	if result.IsError {
		t.Fatalf("expand semantic turn: %s", result.Output)
	}
	var envelope struct {
		Expansion    transcriptTurnExpansion     `json:"expansion"`
		Continuation *transcriptTurnContinuation `json:"continuation"`
	}
	if err := json.Unmarshal([]byte(result.Output), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Expansion.TotalBytes != rawBytes || envelope.Expansion.BytesReturned != rawBytes {
		t.Fatalf("raw expansion bytes = %d/%d, want %d/%d", envelope.Expansion.BytesReturned, envelope.Expansion.TotalBytes, rawBytes, rawBytes)
	}
	if envelope.Continuation != nil {
		t.Fatalf("outer JSON escaping incorrectly paged raw expansion: %+v", envelope.Continuation)
	}
}

func TestReadJobTranscriptBoundMarkerIsNonActionable(t *testing.T) {
	stateDir := t.TempDir()
	ownerSessionID := identifier.MustNewSessionID()
	jm, err := newJobManagerNoSync(stateDir, ownerSessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jm.store.Close() })
	jobID := identifier.MustNewJobID(ownerSessionID)
	started := time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	output, err := jobstore.OpenOutputNoSync(outputPath, maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := output.Append(make([]byte, hardCapChars+1)); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started, OutputPath: outputPath,
	}); err != nil {
		t.Fatal(err)
	}

	result, err := readJobTranscript(&toolDeps{stateDir: stateDir, sessionID: ownerSessionID}, "job:"+jobID, "", formatMarkdown)
	if err != nil {
		t.Fatal(err)
	}
	envelope := result.(readMarkdownEnvelope)
	if strings.Contains(envelope.Content, "expand_turn") {
		t.Fatal("job transcript recommends unsupported expand_turn")
	}
	if strings.Contains(envelope.Content, "job_read_output") {
		t.Fatal("job transcript recommends a tool unavailable to the model")
	}
	if !strings.Contains(envelope.Content, "additional output is not available from this transcript view") {
		t.Fatal("job transcript omitted its non-actionable truncation notice")
	}
	encoded, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > hardCapChars {
		t.Fatalf("serialized job transcript = %d bytes, exceeds %d", len(encoded), hardCapChars)
	}
}

func TestReadSessionTranscriptRejectsUnknownExpansionTurn(t *testing.T) {
	t.Parallel()
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID, Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("only turn")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})

	deps := &toolDeps{stateDir: dir, sessionID: sessionID}
	// The one turn in this transcript is the positive control: expanding it
	// must succeed, so a refusal below is the pin falling outside the
	// transcript rather than expansion being unavailable in this session.
	existing := executeReadSessionTranscript(t, deps, map[string]any{"expand_turn": float64(0)})
	if existing.IsError {
		t.Fatalf("expanding the transcript's only turn failed: %s", existing.Output)
	}
	if !strings.Contains(existing.Output, `"expansion"`) {
		t.Fatalf("expanding turn 0 emitted no expansion envelope: %s", existing.Output)
	}

	// Ask the tool itself, not the helper: the helper copies err.Error() into
	// Output, so a message that mentions expansion and a payload returned
	// alongside an error would look the same there. A refusal is an error with
	// no value.
	value, err := execReadSessionTranscript(context.Background(), deps, map[string]any{"expand_turn": float64(9)})
	if err == nil {
		t.Fatalf("expanding nonexistent turn 9 succeeded: value=%#v", value)
	}
	if value != nil {
		t.Fatalf("refused expansion returned a value: %#v", value)
	}
}

func TestLargestTranscriptExpansionPrefixHandlesUTF8EncodingTransitions(t *testing.T) {
	t.Parallel()
	raw := []byte("€€€")
	envelope := readMarkdownEnvelope{
		TranscriptRef: "local:test",
		Format:        formatMarkdown,
		ContentType:   "text/markdown",
		Meta:          readMarkdownMeta{TurnsTotal: 1, TurnsRendered: 1},
		Expansion: &transcriptTurnExpansion{
			ExpandTurn: 0,
			TotalBytes: 100,
			Encoding:   "utf8",
			Data:       string(raw),
		},
		Continuation: &transcriptTurnContinuation{ExpandTurn: 0, OffsetBytes: len(raw)},
	}
	three := transcriptEnvelopeWithExpansionBytes(envelope, raw[:3])
	encodedThree, err := json.MarshalIndent(three, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	padding := hardCapChars - len(encodedThree)
	if padding <= 0 {
		t.Fatalf("test envelope metadata unexpectedly exceeds cap: %d", len(encodedThree))
	}
	envelope.Content = strings.Repeat("x", padding)

	best, err := largestTranscriptExpansionPrefix(envelope, raw, hardCapChars)
	if err != nil {
		t.Fatalf("size UTF-8 expansion: %v", err)
	}
	if best != 3 {
		t.Fatalf("largest fitting expansion prefix = %d, want 3-byte UTF-8 boundary", best)
	}
}

func TestReadSessionTranscriptJSONLIsSemanticOnly(t *testing.T) {
	t.Parallel()
	dir := newBucket(t)
	const sessionID = "02wMz5TxvBRJC3228LTWod"
	path := transcriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID:    sessionID,
		Model:        "test-model",
		SystemPrompt: "private-system-prompt-sentinel",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("semantic-entry")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})

	env := decodeReadEnvelope(t, marshalRead(t, &toolDeps{stateDir: dir, sessionID: sessionID}, map[string]any{"format": "jsonl"}))
	content := env["content"].(string)
	for _, forbidden := range []string{"private-system-prompt-sentinel", `"kind":"api_call"`} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("semantic JSONL leaked %q: %s", forbidden, content)
		}
	}
	for line := range strings.SplitSeq(strings.TrimSpace(content), "\n") {
		var record struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("semantic JSONL line is invalid: %v", err)
		}
		if record.Kind != "header" && record.Kind != "entry" {
			t.Fatalf("semantic JSONL record kind = %q", record.Kind)
		}
	}
	if hint := readMetaMap(t, env)["hint"].(string); !strings.Contains(hint, "semantic") || !strings.Contains(hint, "API") {
		t.Fatalf("JSONL hint = %q", hint)
	}
}

func TestReadSessionTranscriptJSONLRejectsHeaderLargerThanHardOutputCap(t *testing.T) {
	t.Parallel()
	dir := newBucket(t)
	sessionID := identifier.MustNewSessionID()
	path := transcriptPath(dir, sessionID)
	w, err := transcript.NewWriter(path, transcript.Header{
		SessionID:  sessionID,
		Model:      "test-model",
		WorkingDir: strings.Repeat("w", hardCapChars+1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saveFindMeta(t, dir, findMetaSpec{id: sessionID, updated: time.Now().UTC()})

	result := executeReadSessionTranscript(t, &toolDeps{stateDir: dir, sessionID: sessionID}, map[string]any{"format": "jsonl"})
	if !result.IsError {
		t.Fatalf("oversized JSONL header succeeded with %d output bytes", len(result.Output))
	}
	// The refusal must be a bounded error that carries no transcript payload:
	// the header alone is over hardCapChars, so emitting any of it would mean
	// the cap was not what stopped the read.
	if len(result.Output) > 1024 {
		t.Fatalf("oversized JSONL header error is not bounded: len=%d output=%q", len(result.Output), result.Output)
	}
	if strings.Contains(result.Output, "wwwwwwww") {
		t.Fatalf("oversized JSONL header error carried the oversized header: %q", result.Output)
	}
}
