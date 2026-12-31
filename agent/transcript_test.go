package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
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
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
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
	header, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
	header, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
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

func TestSession_RecordsDuringSiblingRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sibling := newSession(t, withStateDir(root))
	sibling.Close()
	release, err := transcript.GuardRemoval(schema.SessionTranscriptPath(root, sibling.ID()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	s := newSession(t, withStateDir(root), withSteps(func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}))
	release()
	if _, err := s.ProcessInput(t.Context(), "question", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	header, entries, _, err := transcriptview.ReadTranscript(t.Context(), schema.SessionTranscriptPath(root, s.ID()), "")
	if err != nil {
		t.Fatal(err)
	}
	if header.SessionID != s.ID() || len(entries) < 3 || entries[1].Turn.Kind != schema.TurnUserInput || entries[2].Turn.Kind != schema.TurnAssistant {
		t.Fatalf("session %q: recorded %d entries for %q", s.ID(), len(entries), header.SessionID)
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
	_, _, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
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
	hdr, _, _, err := transcriptview.ReadTranscript(context.Background(), files[0], "")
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
	hdr, _, _, err := transcriptview.ReadTranscript(context.Background(), files[0], "")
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
	hdr, entries, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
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
	_, entries, skipped, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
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
	header, _, _, err := transcriptview.ReadTranscript(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}

	if header.SystemPrompt == "" {
		t.Fatal("expected non-empty system_prompt in transcript header")
	}

	if header.SystemPrompt != sess.cachedSystemPrompt {
		t.Errorf("transcript header system_prompt differs from the rendered prompt (%d vs %d bytes)",
			len(header.SystemPrompt), len(sess.cachedSystemPrompt))
	}
}
