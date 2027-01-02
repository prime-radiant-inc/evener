package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/fuzz/schemagen"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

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

func makeEntry(turn schema.Turn) transcript.Entry {
	return transcript.Entry{Kind: "entry", Turn: turn}
}

func toolCallEntry(calls ...*llm.ToolCallData) transcript.Entry {
	parts := make([]llm.ContentPart, 0, len(calls))
	for _, c := range calls {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: c})
	}
	msg := llm.Message{Role: llm.RoleAssistant, Content: parts}
	return makeEntry(schema.Turn{Kind: schema.TurnAssistant, Message: msg})
}

func toolResultEntry(results ...*llm.ToolResultData) transcript.Entry {
	parts := make([]llm.ContentPart, 0, len(results))
	for _, r := range results {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: r})
	}
	msg := llm.Message{Role: llm.RoleTool, Content: parts}
	return makeEntry(schema.Turn{Kind: schema.TurnToolResults, Message: msg})
}

func findToolResultInEntries(entries []transcript.Entry, callID string) (llm.ToolResultData, bool) {
	for _, entry := range entries {
		for _, part := range entry.Turn.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return *part.ToolResult, true
			}
		}
	}
	return llm.ToolResultData{}, false
}

func call(id, name, args string) *llm.ToolCallData {
	return &llm.ToolCallData{ID: id, Name: name, Arguments: []byte(args)}
}

func result(callID, name string, content any, isErr bool) *llm.ToolResultData {
	return &llm.ToolResultData{ToolCallID: callID, Name: name, Content: content, IsError: isErr}
}

func writeEntriesTranscript(t *testing.T, entries []transcript.Entry) (path, root, ref string, meta schema.SessionMeta) {
	t.Helper()
	root = t.TempDir()
	const sessionID = "test-session"
	path = schema.SessionTranscriptPath(root, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	header, err := json.Marshal(transcript.Header{Kind: "header", FormatVersion: 2, SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	b.Write(header)
	b.WriteByte('\n')
	for _, entry := range entries {
		if entry.Kind == "" {
			entry.Kind = "entry"
		}
		line, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, root, "local:" + sessionID, schema.SessionMeta{ID: sessionID}
}

func renderEntriesPageMarkdown(t *testing.T, entries []transcript.Entry, opts transcriptview.MarkdownOptions) string {
	t.Helper()
	path, root, ref, meta := writeEntriesTranscript(t, entries)
	envelope, err := transcriptview.ReadMarkdownPage(context.Background(), path, root, ref, meta, opts)
	if err != nil {
		t.Fatal(err)
	}
	return envelope.Content
}

func renderEntriesPageOutline(t *testing.T, entries []transcript.Entry) string {
	t.Helper()
	path, root, ref, _ := writeEntriesTranscript(t, entries)
	envelope, err := transcriptview.ReadOutline(context.Background(), path, root, ref, transcriptview.OutlineOptions{
		Range: fmt.Sprintf("0-%d", len(entries)-1),
	})
	if err != nil {
		t.Fatal(err)
	}
	return envelope.Content
}

func renderedToolCardLine(t *testing.T, name, argsJSON string) string {
	t.Helper()
	out := renderEntriesPageMarkdown(t, []transcript.Entry{
		toolCallEntry(call("c_card", name, argsJSON)),
	}, transcriptview.MarkdownOptions{})
	marker := "`" + name + "`"
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, marker) && strings.Contains(line, "- [") {
			return line
		}
	}
	t.Fatalf("no card line for %s in:\n%s", name, out)
	return ""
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

func transcriptEntries(t *testing.T, s *Session) []transcript.Entry {
	t.Helper()
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// transcriptTurnKinds returns the kind of every entry in a transcript file.
func transcriptTurnKinds(t *testing.T, path string) []schema.TurnKind {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	kinds := make([]schema.TurnKind, 0, len(data.Entries))
	for _, e := range data.Entries {
		kinds = append(kinds, e.Turn.Kind)
	}
	return kinds
}

// withoutRecordedIdentity is turn as a session appended it, before the writer
// stamped the identity and model it records every entry with.
func withoutRecordedIdentity(turn schema.Turn) schema.Turn {
	turn.Format, turn.TurnID, turn.TurnKind, turn.Model = 0, "", "", ""
	return turn
}

func respond(resp llm.Response) func(context.Context) (llm.Response, error) {
	return func(context.Context) (llm.Response, error) { return resp, nil }
}

func entriesOfKind(turns []schema.Turn, kind schema.TurnKind) []schema.Turn {
	var out []schema.Turn
	for _, turn := range turns {
		if turn.Kind == kind {
			out = append(out, turn)
		}
	}
	return out
}

func readBoundTranscript(t *testing.T, sources *transcripttool.Sources, args map[string]any, dest any) {
	t.Helper()
	reg := tool.NewRegistry()
	for _, registered := range transcripttool.Tools(sources) {
		if err := reg.Register(registered); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res := callRegisteredTool(t, reg, nil, "read_transcript", string(raw))
	if res.IsError || res.Truncated {
		t.Fatalf("read_transcript: %+v", res)
	}
	if err := json.Unmarshal([]byte(res.Output), dest); err != nil {
		t.Fatalf("decode read_transcript: %v (output: %s)", err, res.Output)
	}
}

// Decode the public record, so this test can demonstrate missing metadata before
// the schema has an authorship field.
func assertTranscriptAuthor(t *testing.T, value any, author map[string]any, inherited bool) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"author": author, "inherited": inherited}
	if !reflect.DeepEqual(got["authorship"], want) {
		t.Errorf("authorship = %#v, want %#v", got["authorship"], want)
	}
}

func TestTranscriptAuthorshipParentInputs(t *testing.T) {
	t.Parallel()
	t.Run("active steer", func(t *testing.T) {
		c, _ := newDelegateControllerTestHarness(t, 1, 1)
		seedDelegateControllerRunning(t, c, "dlg_target", "")
		fs := afero.NewMemMapFs()
		attachDelegateSteerRuntime(t, c, "dlg_target", fs)
		if _, err := c.Steer(context.Background(), rootDelegateActor("root-session"), "dlg_target", "authorship-steer"); err != nil {
			t.Fatal(err)
		}
		entries := decodeTranscriptEntries(t, fs, "/dlg_target.jsonl")
		if len(entries) != 1 {
			t.Fatalf("entries = %d", len(entries))
		}
		assertTranscriptAuthor(t, entries[0].Turn, map[string]any{"kind": "agent", "session_id": "root-session"}, false)
	})
	t.Run("create and completed send", func(t *testing.T) {
		root, client, _ := newDelegateResourceBootstrapSession(t)
		client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("authorship-answer") }))
		result := root.createDelegate(context.Background(), delegateArgs{Task: "authorship-input", Name: "named-child", DelegationAllowance: new(0)})
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		sub := root.getSub(result.ChildSessionID)
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		<-done
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)
		outcome := (delegateRuntime{owner: root}).send(context.Background(), result.DelegateID, "authorship-followup", 0)
		if outcome.result.Err != nil {
			t.Fatal(outcome.result.Err)
		}
		<-adapter.entered
		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, result.ChildSessionID), "")
		if err != nil {
			t.Fatal(err)
		}
		inputs := 0
		for _, e := range data.Entries {
			if e.Turn.Kind == schema.TurnUserInput {
				inputs++
				assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "agent", "session_id": root.id}, false)
			}
		}
		if inputs != 2 {
			t.Fatalf("inputs = %d", inputs)
		}
	})
}

func TestTranscriptAuthorshipNestedParent(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)

	// The middle child's prompt namer is parked inside its provider call for the
	// length of this test, so the close below meets a namer that cannot finish.
	// The close cannot prove it ended: it joins sendersWG (which also counts
	// delegate runs) and only within the close budget, which gives up on a
	// straggler. The proof is a separate unbudgeted sendersWG wait once both
	// delegate runs are settled, so the namer is the only emitter left.
	namerGate := make(chan struct{})
	releaseNamer := sync.OnceFunc(func() { close(namerGate) })
	// Registered before the fixture's own Close: a failure anywhere below must
	// not leave the parked namer for that Close to wait out.
	t.Cleanup(releaseNamer)
	namerEntered := make(chan struct{})
	// Park exactly the FIRST naming call. The root never names (it accepts no
	// prompt), so the first is the middle's, and the leaf's namer the test
	// starts later answers at once.
	var parkFirst sync.Once
	// Replaces the fixture's own namer adapter on the root's client, which is
	// also the middle's: the child config is otherwise untouched.
	client.Register(&agenttest.ScriptedAdapter{Provider: testSessionNamerProvider, Responder: func(request llm.Request) llm.Response {
		first := false
		parkFirst.Do(func() { first = true })
		if first {
			close(namerEntered)
			<-namerGate
		}
		return llm.Response{Provider: testSessionNamerProvider, Model: request.Model, Message: llm.Assistant(`{"name":"Parked Middle Name"}`)}
	}})

	// The middle's own turn is parked too. The close below needs a session with
	// no run in flight: a close that begins mid-run may abandon the delegate stop
	// and return while that run still owes its finalization. The reply is a
	// terminal communicate result, so opening the gate settles the run instead of
	// returning bare text the run would nudge and re-enter on. The call also
	// honors cancellation, so a close that begins while it is parked ends the
	// run through that cancellation rather than blocking on the adapter. The
	// gate is the adapter's otherwise step because the middle's id does not
	// exist until createDelegate returns, with its first run already in flight;
	// the root never calls this adapter and the leaf gets its own client.
	middleRun := newSessionScriptAdapter("openai")
	middleGate := make(chan struct{})
	middleEntered := make(chan struct{})
	closeMiddleEntered := sync.OnceFunc(func() { close(middleEntered) })
	releaseMiddleRun := sync.OnceFunc(func() { close(middleGate) })
	t.Cleanup(releaseMiddleRun)
	middleRun.otherwise = func(ctx context.Context, _ llm.Request) (llm.Response, error) {
		closeMiddleEntered()
		select {
		case <-middleGate:
			return agenttest.FinalResponse("middle-answer"), nil
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
	}
	client.Register(middleRun)
	middleResult := root.createDelegate(context.Background(), delegateArgs{Task: "middle-input", Name: "Middle", DelegationAllowance: new(1)})
	if middleResult.Err != nil {
		t.Fatal(middleResult.Err)
	}
	<-middleEntered
	// The namer closes namerEntered when it reaches its provider call, so the
	// receive is the completion this test waits for: it holds a blocking select
	// rather than a loop that samples a state the close already reports. The
	// helper's ceiling only fires on a genuine hang.
	waitForTestSignal(t, namerEntered, "the middle child's prompt namer reaching its provider call")
	middleSub := root.getSub(middleResult.ChildSessionID)
	middle := middleSub.sess
	human := schema.NewTurn(schema.TurnUserInput, llm.User("nested-original-human"))
	human.Authorship = conversation.HumanTranscriptAuthorship()
	middle.recordTurn(human, human)
	answer := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "nested-original-answer"}, {Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "nested-original-thought"}}}})
	answer.Authorship = &schema.TranscriptAuthorship{Author: middle.transcriptAuthor()}
	middle.recordTurn(answer, answer)
	call := schema.NewTurn(schema.TurnAssistant, forkContextToolCall("nested-copy-comm", "communicate"))
	call.Authorship = answer.Authorship.Clone()
	middle.recordTurn(call, call)
	middle.appendTurn(schema.TurnToolResults, llm.ToolResult("nested-copy-comm", `{"delivery":"delivered"}`, false))
	// The session's config is guarded by mu: the prompt namer this session
	// started reaches metaWithNotes' whole-config snapshot on its own
	// goroutine, so an unlocked write here races that read.
	middle.mu.Lock()
	middle.cfg.testOnly.childClientFactory = func() *llm.Client {
		c := llm.NewClient()
		// The leaf inherits the test namer as its naming provider, so its own
		// client must answer that provider: without this its naming request
		// fails provider resolution, and the two scripted OpenAI replies below
		// stay reserved for the leaf's turns.
		registerTestSessionNamer(c)
		c.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("nested-answer") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("nested-second-answer") }))
		return c
	}
	middle.mu.Unlock()
	c := root.delegateController
	c.mu.Lock()
	lease := c.live[middleResult.DelegateID].binding.Lease()
	c.mu.Unlock()
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	result := middle.createDelegate(ctx, delegateArgs{Task: "nested-input", Name: "Leaf", ForkContext: true, DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	sub := middle.getSub(result.ChildSessionID)
	leaf := sub.sess
	// Joining the namers is a cleanup, not just a tail statement. A failure at
	// any assertion below exits the test goroutine before the explicit join
	// runs, and the fixture's own Close cannot replace it: closeOnce is already
	// spent by the expired close, so that Close is a no-op and the parked namer
	// would still be running when the temporary directories are removed. This
	// runs before the fixture's cleanups and releases the gates itself, so every
	// exit path ends with both namers joined.
	//
	// The wait runs at most once. A join that times out fails the test from
	// inside the tripwire, and the cleanup below would otherwise start a second
	// full wait on the same undrained group: twice the teardown time, and a
	// second waiter parked for the rest of the process, which is the very leak
	// this test exists to catch.
	var joinOnce sync.Once
	joinNamers := func() {
		joinOnce.Do(func() {
			// A wait group cannot report a namer that exits without calling
			// Done, and there is no channel to select on, so this ceiling is
			// the only way a missing Done fails this test by name instead of
			// stalling the shard until the binary's timeout with the fixture
			// never cleaned up.
			awaitWithin(t, 30*time.Second, "the middle and leaf children's namers to finish", func() {
				joinRetirementTreeEmitters(middle)
				joinRetirementTreeEmitters(leaf)
			})
		})
	}
	t.Cleanup(func() {
		releaseNamer()
		releaseMiddleRun()
		joinNamers()
	})
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	<-done
	outcome := (delegateRuntime{owner: middle}).send(ctx, result.DelegateID, "nested-followup", 0)
	if outcome.result.Err != nil {
		t.Fatal(outcome.result.Err)
	}
	sub.mu.Lock()
	done = sub.done
	sub.mu.Unlock()
	<-done
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, result.ChildSessionID), "")
	if err != nil {
		t.Fatal(err)
	}
	inputs, answers, inherited := 0, 0, 0
	for _, e := range data.Entries {
		if e.Turn.Authorship != nil && e.Turn.Authorship.Inherited {
			switch {
			case e.Turn.Message.Text() == "middle-input":
				inherited++
				assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "agent", "session_id": root.id}, true)
			case e.Turn.Message.Text() == "nested-original-human":
				inherited++
				assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "human"}, true)
			case e.Turn.Kind == schema.TurnAssistant:
				inherited++
				assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "agent", "session_id": middle.id, "owner_session_id": root.id, "delegate_id": middleResult.DelegateID, "delegate_name": "Middle"}, true)
			default:
				assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "unknown"}, true)
			}
			continue
		}
		switch e.Turn.Kind {
		case schema.TurnUserInput:
			if e.Turn.Message.Text() != "nested-input" && e.Turn.Message.Text() != "nested-followup" {
				if e.Turn.Authorship != nil {
					t.Fatal("internal child input borrowed human attribution")
				}
				continue
			}
			inputs++
			assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "agent", "session_id": middle.id, "owner_session_id": root.id, "delegate_id": middleResult.DelegateID, "delegate_name": "Middle"}, false)
		case schema.TurnAssistant:
			answers++
			assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "agent", "session_id": result.ChildSessionID, "owner_session_id": middle.id, "delegate_id": result.DelegateID, "delegate_name": "Leaf"}, false)
		}
	}
	if inputs != 2 || answers != 2 || inherited != 4 {
		t.Fatalf("inputs=%d answers=%d inherited=%d", inputs, answers, inherited)
	}
	c.mu.Lock()
	physicalOwner := c.durable[result.DelegateID].Descriptor.OwnerSessionID
	c.mu.Unlock()
	if physicalOwner != root.id || physicalOwner == middle.id {
		t.Fatalf("physical owner = %q", physicalOwner)
	}

	// Settle the middle delegate's own run before the close below, so the close
	// meets nothing but the parked namer. A close that begins with that run still
	// in flight can abandon the delegate stop and finish with the run owing its
	// finalization, which would then land while the fixture's directories are
	// already being removed. The settle happens here, not after the close: the
	// namer gate stays shut until the post-close assertion below, so the parked
	// namer this test exists to join is still parked when the close begins.
	releaseMiddleRun()
	awaitWithin(t, 10*time.Second, "the middle delegate's run to settle", func() {
		for {
			middleSub.mu.Lock()
			generation := middleSub.done
			middleSub.mu.Unlock()
			<-generation
			middleSub.mu.Lock()
			replaced := middleSub.done != generation
			middleSub.mu.Unlock()
			if !replaced {
				return
			}
		}
	})

	// The fixture's close must not outlive the namers this test started. The
	// close budget is spent before the close begins, so closeEventStream's
	// joinWithinCloseBudget gives up on the parked namer and returns with it
	// still running, and closeOnce is spent by that pass. The proof that the
	// namer died is therefore the cleanup's own unbudgeted wait on sendersWG:
	// both delegate runs were settled above, so the only emitter these sessions
	// still hold is the parked namer. The close is bounded here by the tripwire,
	// not by that join: a close that stopped giving up would otherwise hold the
	// test goroutine until the binary's timeout instead of failing here.
	// The run's state is read here, next to the close and outside the settle
	// above, so moving that settle after the close leaves this reading a run in
	// flight and fails below instead of passing on a run the close stopped.
	middleSub.mu.Lock()
	settledBeforeClose := supervision.ChannelClosed(middleSub.done) && !middleSub.running
	middleSub.mu.Unlock()
	// The budget is spent before the close begins, with no clock involved: a
	// context cancelled up front is already done, so every join in the cascade
	// gives up on its first select.
	expired, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()
	awaitWithin(t, 30*time.Second, "the expired-budget close to return", func() {
		root.close(expired, closeOptions{cleanupEnv: true})
	})
	middle.stream.mu.RLock()
	middleStreamClosed := middle.stream.closed
	middle.stream.mu.RUnlock()
	middle.mu.Lock()
	pendingAfterClose := middle.naming.Status().Pending
	middle.mu.Unlock()
	if !settledBeforeClose {
		t.Fatal("the middle delegate's run had not settled when the expired close began, so the close would have had to abandon it")
	}
	if !middleStreamClosed {
		t.Fatal("the expired-budget close returned without closing the middle child's event stream, so it never reached the join this test exists to outlive")
	}
	if pendingAfterClose == 0 {
		t.Fatal("the close reached the middle child's event stream with its namer already done, so this test never crossed the window it exists to prove")
	}
	releaseNamer()
	// The join is the same one the cleanup registers, run here so a failure in
	// the pending assertion below is reported against the join that caused it;
	// the cleanup's second run is a no-op on an already-drained group.
	joinNamers()
	middle.mu.Lock()
	stillNaming := middle.naming.Status().Pending
	middle.mu.Unlock()
	if stillNaming != 0 {
		t.Fatalf("the namer join returned with %d naming attempt(s) still pending", stillNaming)
	}
}

func TestTranscriptAuthorshipForkCopiesKnown(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	human := schema.NewTurn(schema.TurnUserInput, llm.User("original-human"))
	human.Authorship = conversation.HumanTranscriptAuthorship()
	root.recordTurn(human, human)
	note := schema.NewTurn(schema.TurnSteering, llm.User("fork-note-7f21"))
	note.Authorship = conversation.HumanTranscriptAuthorship()
	note.SteeringSource, note.SteeringKind = "user", "human-note"
	root.recordTurn(note, note)
	assertNotes := func(entries []transcript.Entry, want int) {
		t.Helper()
		seen := 0
		for index, entry := range entries {
			turn := entry.Turn
			if turn.Message.Text() != note.Message.Text() {
				continue
			}
			seen++
			if turn.Kind != schema.TurnSteering || turn.SteeringSource != "user" || turn.SteeringKind != "human-note" {
				t.Errorf("inherited note kind=%q source=%q steering kind=%q", turn.Kind, turn.SteeringSource, turn.SteeringKind)
			}
			assertTranscriptAuthor(t, turn, map[string]any{"kind": "human"}, true)
			items, _ := apptranscript.ProjectTurnParts("fork-note", index, turn, nil, nil, nil)
			if len(items) != 1 || items[0].Type != "steering" || items[0].Source != "user" || items[0].SteeringKind != "human-note" || items[0].Text != note.Message.Text() {
				t.Errorf("projected inherited note = %+v", items)
			} else {
				assertTranscriptAuthor(t, items[0], map[string]any{"kind": "human"}, true)
			}
		}
		if seen != want {
			t.Errorf("inherited notes=%d, want %d", seen, want)
		}
	}
	answer := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "original-answer"}, {Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "original-thought"}}}})
	answer.Authorship = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: root.id}}
	root.recordTurn(answer, answer)
	call := schema.NewTurn(schema.TurnAssistant, forkContextToolCall("comm-copy", "communicate"))
	call.Message.Content[0].ToolCall.Arguments = []byte(`{"content":"original-communicate","next":"send_and_continue"}`)
	call.Authorship = answer.Authorship.Clone()
	root.recordTurn(call, call)
	root.appendTurn(schema.TurnToolResults, llm.ToolResult("comm-copy", `{"delivery":"delivered"}`, false))
	for _, opt := range []bool{false, true} {
		adapter := newTask6FrozenDescriptorAdapter()
		client.Register(adapter)
		t.Cleanup(adapter.releaseRun)
		result := root.createDelegate(context.Background(), delegateArgs{Task: "fork-input", ForkContext: opt, DelegationAllowance: new(0)})
		if result.Err != nil {
			t.Fatal(result.Err)
		}
		<-adapter.entered
		data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, result.ChildSessionID), "")
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for _, e := range data.Entries {
			if e.Turn.Message.Text() == "original-human" || e.Turn.Message.Text() == "original-answer" || (e.Turn.Kind == schema.TurnAssistant && len(e.Turn.Message.Content) > 0 && e.Turn.Message.Content[0].ToolCall != nil && e.Turn.Message.Content[0].ToolCall.ID == "comm-copy") {
				seen++
				expected := map[string]any{"kind": "agent", "session_id": root.id}
				if e.Turn.Kind == schema.TurnUserInput {
					expected = map[string]any{"kind": "human"}
				}
				assertTranscriptAuthor(t, e.Turn, expected, true)
			}
		}
		if opt && seen != 3 || !opt && seen != 0 {
			t.Fatalf("opt=%v copied=%d", opt, seen)
		}
		if opt {
			assertNotes(data.Entries, 1)
			nested := branch.DelegateConversationEntries(branch.CompletedDelegateContext(data.Entries))
			assertNotes(nested, 1)
			for _, e := range nested {
				if e.Turn.Message.Text() == "original-answer" {
					assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "agent", "session_id": root.id}, true)
					e.Turn.Authorship.Author.SessionID = "changed"
				}
			}
			if answer.Authorship.Author.SessionID != root.id || answer.Authorship.Inherited {
				t.Fatal("copy changed original")
			}
		} else {
			assertNotes(data.Entries, 0)
		}
		adapter.releaseRun()
	}
	// Ordinary edited forks use the same durable evidence but a fresh human edit.
	root.appendTurn(schema.TurnUserInput, llm.User("edit-target"))
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, root.id), "")
	if err != nil {
		t.Fatal(err)
	}
	childID, err := ForkSession(root.stateDir, root.id, len(data.Entries), "edited-human", "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(root.stateDir, childID), "")
	if err != nil {
		t.Fatal(err)
	}
	for text, inherited := range map[string]bool{"original-human": true, "edited-human": false} {
		var matches []schema.Turn
		for _, e := range child.Entries {
			if e.Turn.Kind == schema.TurnUserInput && e.Turn.Message.Text() == text {
				matches = append(matches, e.Turn)
			}
		}
		if len(matches) != 1 {
			t.Fatalf("fork input %q count=%d, want 1", text, len(matches))
		}
		assertTranscriptAuthor(t, matches[0], map[string]any{"kind": "human"}, inherited)
	}
}

func TestTranscriptAuthorshipAcceptedHuman(t *testing.T) {
	t.Parallel()
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "failed"}[fail], func(t *testing.T) {
			s := newQueuePersistTestSession(t, t.TempDir())
			t.Cleanup(s.Close)
			params := appwire.TurnStartParams{ClientMutationID: "author-input", Input: []appwire.InputItem{{Type: "text", Text: "human-input"}}}
			started, err := s.AcceptClientMutationStart(params)
			if err != nil {
				t.Fatal(err)
			}
			claimed, ok, err := s.claimClientMutationStart()
			if err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			injected := errors.New("authorship failure")
			if fail {
				s.clientMutationPreAppendFailure = func(schema.Turn) error { return injected }
			}
			err = s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false)
			if fail && !errors.Is(err, injected) || !fail && err != nil {
				t.Fatalf("accept: %v", err)
			}
			found := 0
			for _, turn := range s.history {
				if turn.Kind == schema.TurnUserInput && turn.ClientMutationID == params.ClientMutationID {
					found++
					assertTranscriptAuthor(t, turn, map[string]any{"kind": "human"}, false)
					if turn.StableTurnID != started.Turn.ID {
						t.Fatal("mutation identity changed")
					}
				}
			}
			if found != 1 {
				t.Fatalf("inputs=%d", found)
			}
		})
	}
}

func TestTranscriptAuthorshipInternalNudgeAndExplicitHuman(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	bare := func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("bare response")} }
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{bare, bare, bare, bare, func(llm.Request) llm.Response { return agenttest.FinalResponse("recovered") }})
	root := restoreSupervisionRoot(t, fixture, nil)
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "inspect", 60_000)
	abortUnpersistedDelegateOutcome(t, outcome)
	if requests := fixture.adapter.Requests(); len(requests) != 5 {
		t.Fatalf("provider requests=%d, want four bare replies and terminal reply", len(requests))
	}
	sub := root.getSub(fixture.childID)
	if sub == nil {
		t.Fatal("missing child")
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sub.sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var inputs []schema.Turn
	var reminders []schema.Turn
	var repliesBeforeInput []int
	replies := 0
	for _, e := range data.Entries {
		if e.Turn.Kind == schema.TurnAssistant {
			replies++
		}
		if e.Turn.Kind == schema.TurnUserInput {
			inputs = append(inputs, e.Turn)
			repliesBeforeInput = append(repliesBeforeInput, replies)
		}
		if e.Turn.Kind == schema.TurnSteering && e.Turn.SteeringKind == events.SteeringKindDelegateNudge {
			reminders = append(reminders, e.Turn)
		}
	}
	// The empty cold transcript receives our instruction, four bare replies,
	// one runtime reminder, then the terminal reply. The reminder is a daemon
	// steering turn, not a user input, so no production wording can select it as
	// caller speech.
	if len(inputs) != 1 || inputs[0].Message.Text() != "inspect" || !reflect.DeepEqual(repliesBeforeInput, []int{0}) || replies != 5 {
		t.Fatalf("inputs=%d replies before inputs=%v total replies=%d", len(inputs), repliesBeforeInput, replies)
	}
	if len(reminders) != 1 {
		t.Fatalf("runtime reminders = %d, want one unlabeled daemon steer", len(reminders))
	}
	if reminders[0].Authorship != nil {
		t.Fatal("runtime reminder labeled human")
	}
	// The same child accepts explicit human/client input without borrowing the
	// harness origin or its parent. No provider call is needed to accept it.
	if err := sub.sess.acceptUserInput(context.Background(), "explicit human", nil, nil, false); err != nil {
		t.Fatal(err)
	}
	data, err = transcriptview.ReadTranscriptFull(context.Background(), sub.sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, e := range data.Entries {
		if e.Turn.Kind == schema.TurnUserInput && e.Turn.Message.Text() == "explicit human" {
			found++
			assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "human"}, false)
		}
	}
	if found != 1 {
		t.Fatalf("explicit human inputs=%d", found)
	}
}

func TestTranscriptAuthorshipQueuedExecution(t *testing.T) {
	s, client, _ := newDelegateResourceBootstrapSession(t)
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("first answer") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("second answer") }))
	s.SetClientMutationStartWakeFunc(func() {})
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "first", Input: []appwire.InputItem{{Type: "text", Text: "first"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "second", Input: []appwire.InputItem{{Type: "text", Text: "second"}}}); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]int{}
	for _, e := range data.Entries {
		if e.Turn.Kind == schema.TurnUserInput {
			seen[e.Turn.ClientMutationID]++
			assertTranscriptAuthor(t, e.Turn, map[string]any{"kind": "human"}, false)
		}
	}
	if !reflect.DeepEqual(seen, map[string]int{"first": 1, "second": 1}) {
		t.Fatal(seen)
	}
}

// This file is deliberately NOT behind //go:build evenerfuzz: the transcript
// generator and its deterministic evidence tests (TestTranscriptGenReachesDeeper,
// TestTranscriptReadersAgreeSanity) must compile under the default build so the
// merge gate runs them. Only the native Fuzz* entry points that consume the
// generator stay behind the tag in session_restore_transcript_fuzz_test.go.

// generateTranscript builds a valid-but-adversarial transcript JSONL blob from a
// byte Source. It is the structure-aware counterpart to the raw-byte
// FuzzTranscriptReplay corpus: where random bytes almost always die at the first
// json.Unmarshal of the header line (so transcriptview.ReadTranscriptFull returns early and the
// write/read and resume oracles never run), this synthesizes a real header
// followed by a legal sequence of entries covering EVERY turn kind
// (USER_INPUT/STEERING/ASSISTANT/TOOL/TOOL_RESULTS/SYSTEM/CHECKPOINT/SUMMARY) and
// every content-part kind (text/thinking/redacted_thinking/tool_call/tool_result/
// image/audio/document/web_search), so the fuzzer spends its budget inside
// transcriptview.ReadTranscriptFull, the strict child reader,
// ResumeHistory, and orphan repair rather than in the JSON tokenizer.
//
// Adversarial content lives where the typed decoders accept it: tool_call/result
// pairing spans matched pairs, orphaned calls (forcing synthetic-result repair),
// and orphaned results; bodies use schemagen so the opaque/any regions
// (ToolResult.Content, ToolCall.Arguments, WebSearch.Raw, Usage.Raw) carry weird
// but well-typed values. The envelope (kind, valid RFC3339 timestamps, object
// shapes for map-typed fields, base64-able byte fields) is always structurally
// valid so each line decodes: every input yields a decodable header, and 88.4%
// of them yield at least one entry. The shortfall is not a line failing to
// decode, it is the num_lines draw below coming up zero — see
// TestTranscriptGenReachesDeeper for both rates and for the gap they
// open over raw bytes.
//
// Determinism: the only entropy is the byte Source, drawn through schemagen's
// deterministic primitives. Output ORDER never depends on map iteration — every
// object is a map[string]any handed to json.Marshal, which sorts keys; slices are
// built in source-driven order; no time/rand is consulted. The same bytes always
// yield byte-identical JSONL, so Go's fuzzer can persist crashers.
func generateTranscript(s schemagen.Source) ([]byte, error) {
	g := &transcriptGen{s: s}
	// Draw the line count before the header's optional fields so even a short
	// byte budget reaches the entry-generation path (a longer header would
	// otherwise exhaust the source first and yield a header-only transcript).
	n := s.IntRange(0, 10, "num_lines")
	if err := g.emit(g.header()); err != nil {
		return nil, err
	}
	for range n {
		if err := g.emit(g.entry()); err != nil {
			return nil, err
		}
	}
	// Terminate every record, exactly as transcript.Writer frames them, except
	// the source can choose to withhold the terminator after the last line to
	// model a torn write (transcript.ReadLine treats an unterminated final line
	// as incomplete purely by hitting EOF before '\n', regardless of content, so
	// a complete record missing only its trailing newline is indistinguishable
	// from a genuinely mid-write-chopped fragment). This draw is placed last,
	// after every header and entry draw above, so it never shifts the byte
	// alignment of any earlier draw: an existing byte source that used to
	// produce a well-terminated transcript still produces the identical bytes
	// for every line, and only gains a chance of losing the final newline if it
	// has leftover bytes past what the rest of the generator consumes. That is
	// why the persisted FuzzTranscriptReadersAgree corpus (agent/testdata/fuzz/
	// FuzzTranscriptReadersAgree/) needed no remapping for this change: replayed
	// against generateTranscript before and after, all 8 entries produce
	// byte-identical transcripts. len(g.lines) > 1 keeps the bit from ever
	// tearing the header line when num_lines draws 0 (a torn header fails
	// transcriptview.ReadTranscriptFull outright, before Gate A even runs, wasting the draw on
	// an input outside the three-reader agreement domain).
	tornTail := len(g.lines) > 1 && s.Bool("torn_tail")
	var out []byte
	for i, line := range g.lines {
		out = append(out, line...)
		if tornTail && i == len(g.lines)-1 {
			break // omit the terminator: model a torn write
		}
		out = append(out, '\n')
	}
	return out, nil
}

// transcriptGen accumulates JSONL lines and the cross-line state (sequence
// counter, outstanding tool-call IDs) the pairing logic needs.
type transcriptGen struct {
	s         schemagen.Source
	lines     [][]byte
	seq       int
	pending   []string // tool-call IDs emitted but not yet resolved by a result
	callSeq   int
	orphanSeq int
}

func (g *transcriptGen) emit(obj map[string]any) error {
	data, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("marshal transcript line: %w", err)
	}
	g.lines = append(g.lines, data)
	return nil
}

func (g *transcriptGen) nextSeq() int {
	v := g.seq
	g.seq++
	return v
}

func (g *transcriptGen) newCallID() string {
	id := "call_" + strconv.Itoa(g.callSeq)
	g.callSeq++
	return id
}

// pick is the byte-Source equivalent of schemagen's (unexported) draw helper.
func pick[T any](s schemagen.Source, opts []T, label string) T {
	if len(opts) == 0 {
		var zero T
		return zero
	}
	return opts[s.Intn(len(opts), label)]
}

func (g *transcriptGen) mode(label string) schemagen.Mode {
	if g.s.Bool(label) {
		return schemagen.Adjacent
	}
	return schemagen.Valid
}

// transcriptTimestamps are all valid RFC3339 (so time.Time unmarshal never
// fails), spanning the zero value and the far past/future.
var transcriptTimestamps = []string{
	"2026-06-01T10:00:00Z",
	"2026-06-01T10:00:01.5Z",
	"0001-01-01T00:00:00Z",
	"1970-01-01T00:00:00Z",
	"2999-12-31T23:59:59Z",
	"2026-06-01T10:00:00+09:30",
}

func (g *transcriptGen) timestamp(label string) string {
	return pick(g.s, transcriptTimestamps, label)
}

var (
	transcriptProfiles  = []string{"openai", "anthropic", "google", "kimi", "openrouter", ""}
	transcriptModels    = []string{"gpt-5.5", "claude-opus", "gemini-2.5", "kimi-k2", ""}
	transcriptToolNames = []string{"shell", "read_file", "edit_file", "glob", "grep", "task", ""}
	transcriptSessions  = []string{"s1", "s2", "", "abc-123", "Σ-session", "sessnul"}
	transcriptRoles     = []llm.Role{llm.RoleUser, llm.RoleAssistant, llm.RoleTool, llm.RoleSystem, llm.RoleDeveloper, llm.Role("weird")}
	transcriptText      = []string{"", " ", "hello", "line1\nline2", "\t \ufeff", "\U0001f4a5", "a\x00b", "{{.}}"}
	taskTypes           = []string{"research", "implement", "verify", "fix", ""}
	taskStatuses        = []string{"pending", "in_progress", "done", "blocked", ""}
)

var transcriptGeneratorTurnKinds = []schema.TurnKind{
	schema.TurnUserInput, schema.TurnSteering, schema.TurnAssistant,
	schema.TurnTool, schema.TurnToolResults, schema.TurnSystem,
	schema.TurnCheckpoint, schema.TurnSummary,
}

func (g *transcriptGen) header() map[string]any {
	s := g.s
	h := map[string]any{
		"kind":           "header",
		"format_version": 2,
		"session_id":     pick(s, transcriptSessions, "session_id"),
		"created_at":     g.timestamp("created_at"),
		"profile_id":     pick(s, transcriptProfiles, "profile_id"),
		"model":          pick(s, transcriptModels, "model"),
	}
	if s.Bool("hdr_parent") {
		h["parent_session_id"] = pick(s, transcriptSessions, "parent_session_id")
		h["parent_tool_call_id"] = g.newCallID()
	}
	if s.Bool("hdr_task") {
		h["task"] = s.String("hdr_task_text")
	}
	if s.Bool("hdr_working_dir") {
		h["working_dir"] = s.String("hdr_wd")
	}
	if s.Bool("hdr_depth") {
		h["depth"] = s.IntRange(0, 5, "hdr_depth_v")
	}
	if s.Bool("hdr_build") {
		h["build_version"] = s.String("hdr_build_v")
	}
	if s.Bool("hdr_agent_tasks") {
		h["agent_tasks"] = g.agentTasks()
	}
	return h
}

func (g *transcriptGen) agentTasks() []any {
	s := g.s
	n := s.IntRange(0, 2, "n_tasks")
	out := make([]any, 0, n)
	for range n {
		out = append(out, map[string]any{
			"id":          s.IntRange(1, 100, "task_id"),
			"type":        pick(s, taskTypes, "task_type"),
			"description": s.String("task_desc"),
			"status":      pick(s, taskStatuses, "task_status"),
		})
	}
	return out
}

func (g *transcriptGen) entry() map[string]any {
	kind := pick(g.s, transcriptGeneratorTurnKinds, "turn_kind")
	return map[string]any{
		"kind": "entry",
		"seq":  g.nextSeq(),
		"turn": g.turn(kind),
	}
}

func (g *transcriptGen) turn(kind schema.TurnKind) map[string]any {
	s := g.s
	t := map[string]any{
		"kind":      string(kind),
		"message":   g.message(kind),
		"timestamp": g.timestamp("turn_ts"),
	}
	if kind == schema.TurnAssistant {
		if s.Bool("turn_attempt_group") {
			t["attempt_group_id"] = "ag_fuzz_" + strconv.Itoa(g.seq)
		}
		if s.Bool("turn_usage") {
			t["usage"] = g.usage()
		}
		if s.Bool("turn_response_meta") {
			t["response_id"] = s.String("resp_id")
			t["response_provider"] = pick(s, transcriptProfiles, "resp_provider")
			t["response_model"] = pick(s, transcriptModels, "resp_model")
		}
	}
	return t
}

func roleFor(k schema.TurnKind) llm.Role {
	switch k {
	case schema.TurnUserInput, schema.TurnSteering:
		return llm.RoleUser
	case schema.TurnAssistant, schema.TurnSummary, schema.TurnCheckpoint:
		return llm.RoleAssistant
	case schema.TurnTool, schema.TurnToolResults:
		return llm.RoleTool
	case schema.TurnSystem:
		return llm.RoleSystem
	default:
		return llm.RoleUser
	}
}

func (g *transcriptGen) message(kind schema.TurnKind) map[string]any {
	s := g.s
	role := roleFor(kind)
	if s.Bool("role_override") {
		role = pick(s, transcriptRoles, "role")
	}

	var parts []any
	switch kind {
	case schema.TurnAssistant:
		n := s.IntRange(0, 4, "asst_parts")
		for range n {
			switch s.Intn(3, "asst_part_kind") {
			case 0:
				parts = append(parts, g.textPart())
			case 1:
				parts = append(parts, g.thinkingPart())
			default:
				parts = append(parts, g.toolCallPart())
			}
		}
	case schema.TurnTool, schema.TurnToolResults:
		parts = g.toolResultParts()
	default:
		n := s.IntRange(0, 3, "msg_parts")
		for range n {
			parts = append(parts, g.contentPart())
		}
	}

	msg := map[string]any{
		"role":    string(role),
		"content": parts,
	}
	if s.Bool("msg_name") {
		msg["name"] = s.String("msg_name_v")
	}
	if s.Bool("msg_tool_call_id") {
		msg["tool_call_id"] = g.newCallID()
	}
	return msg
}

// contentPart yields one of the non-tool-call content kinds (tool-call pairing is
// driven separately on assistant turns).
func (g *transcriptGen) contentPart() any {
	switch g.s.Intn(6, "content_kind") {
	case 0:
		return g.textPart()
	case 1:
		return g.thinkingPart()
	case 2:
		return g.imagePart()
	case 3:
		return g.audioPart()
	case 4:
		return g.documentPart()
	default:
		return g.webSearchPart()
	}
}

func (g *transcriptGen) textPart() any {
	s := g.s
	p := map[string]any{
		"kind": "text",
		"text": pick(s, transcriptText, "text"),
	}
	if s.Bool("text_phase") {
		p["phase"] = pick(s, []string{"commentary", "final_answer", ""}, "phase")
	}
	return p
}

func (g *transcriptGen) thinkingPart() any {
	s := g.s
	th := map[string]any{"text": pick(s, transcriptText, "think_text")}
	if s.Bool("th_id") {
		th["id"] = s.String("th_id_v")
	}
	if s.Bool("th_signature") {
		th["signature"] = s.String("th_sig")
	}
	if s.Bool("th_redacted") {
		th["redacted"] = true
	}
	if s.Bool("th_encrypted") {
		th["encrypted_content"] = s.String("th_enc")
	}
	if s.Bool("th_summary") {
		th["summary"] = g.stringList("th_sum")
	}
	kind := "thinking"
	if s.Bool("th_is_redacted_kind") {
		kind = "redacted_thinking"
	}
	return map[string]any{"kind": kind, "thinking": th}
}

func (g *transcriptGen) toolCallPart() any {
	s := g.s
	tc := map[string]any{"name": pick(s, transcriptToolNames, "tc_name")}
	if s.Bool("tc_has_id") {
		id := g.newCallID()
		g.pending = append(g.pending, id)
		tc["id"] = id
	} else {
		tc["id"] = ""
	}
	if s.Bool("tc_args") {
		tc["arguments"] = schemagen.Value(s, nil, g.mode("tc_args_mode"))
	}
	if s.Bool("tc_type") {
		tc["type"] = "function"
	}
	if s.Bool("tc_item_id") {
		tc["item_id"] = s.String("tc_item")
	}
	if s.Bool("tc_signature") {
		tc["thought_signature"] = s.String("tc_sig")
	}
	return map[string]any{"kind": "tool_call", "tool_call": tc}
}

func (g *transcriptGen) toolResultParts() []any {
	s := g.s
	var parts []any
	// Resolve a deterministic prefix of the outstanding calls; the rest stay
	// pending so the next assistant flush sees orphaned CALLS (synthetic-result
	// repair territory).
	if len(g.pending) > 0 && s.Bool("resolve_pending") {
		k := s.IntRange(0, len(g.pending), "resolve_n")
		for i := range k {
			parts = append(parts, g.toolResultPart(g.pending[i]))
		}
		g.pending = g.pending[k:]
	}
	// Emit results for IDs that were never called (orphaned RESULTS).
	if s.Bool("orphan_results") {
		m := s.IntRange(0, 2, "orphan_n")
		for range m {
			parts = append(parts, g.toolResultPart("orphan_"+strconv.Itoa(g.orphanSeq)))
			g.orphanSeq++
		}
	}
	return parts
}

func (g *transcriptGen) toolResultPart(id string) any {
	s := g.s
	tr := map[string]any{
		"tool_call_id": id,
		"content":      schemagen.Value(s, nil, g.mode("tr_content_mode")),
		"is_error":     s.Bool("tr_is_error"),
	}
	if s.Bool("tr_name") {
		tr["name"] = pick(s, transcriptToolNames, "tr_name_v")
	}
	if s.Bool("tr_duration") {
		tr["duration_ms"] = s.IntRange(0, 100000, "tr_dur")
	}
	if s.Bool("tr_state") {
		// tool_state is json.RawMessage; any well-typed value round-trips.
		tr["tool_state"] = schemagen.Value(s, nil, g.mode("tr_state_mode"))
	}
	if s.Bool("tr_image") {
		tr["image_data"] = g.bytesField("tr_img")
		tr["image_media_type"] = pick(s, []string{"image/png", "image/jpeg", ""}, "tr_img_mt")
	}
	return map[string]any{"kind": "tool_result", "tool_result": tr}
}

func (g *transcriptGen) imagePart() any {
	s := g.s
	img := map[string]any{}
	if s.Bool("img_url") {
		img["url"] = s.String("img_url_v")
	}
	if s.Bool("img_data") {
		img["data"] = g.bytesField("img_data")
	}
	if s.Bool("img_media") {
		img["media_type"] = pick(s, []string{"image/png", "image/jpeg", "image/webp", ""}, "img_mt")
	}
	if s.Bool("img_detail") {
		img["detail"] = pick(s, []string{"auto", "low", "high", ""}, "img_detail_v")
	}
	return map[string]any{"kind": "image", "image": img}
}

func (g *transcriptGen) audioPart() any {
	s := g.s
	a := map[string]any{}
	if s.Bool("aud_url") {
		a["url"] = s.String("aud_url_v")
	}
	if s.Bool("aud_data") {
		a["data"] = g.bytesField("aud_data")
	}
	if s.Bool("aud_media") {
		a["media_type"] = pick(s, []string{"audio/mpeg", "audio/wav", ""}, "aud_mt")
	}
	return map[string]any{"kind": "audio", "audio": a}
}

func (g *transcriptGen) documentPart() any {
	s := g.s
	d := map[string]any{}
	if s.Bool("doc_url") {
		d["url"] = s.String("doc_url_v")
	}
	if s.Bool("doc_data") {
		d["data"] = g.bytesField("doc_data")
	}
	if s.Bool("doc_media") {
		d["media_type"] = pick(s, []string{"application/pdf", "text/plain", ""}, "doc_mt")
	}
	if s.Bool("doc_name") {
		d["file_name"] = s.String("doc_name_v")
	}
	return map[string]any{"kind": "document", "document": d}
}

func (g *transcriptGen) webSearchPart() any {
	s := g.s
	ws := map[string]any{
		// Raw is json.RawMessage with no omitempty; always supply a well-typed body.
		"raw": schemagen.Value(s, nil, g.mode("ws_raw_mode")),
	}
	if s.Bool("ws_query") {
		ws["query"] = s.String("ws_query_v")
	}
	return map[string]any{"kind": "web_search", "web_search": ws}
}

func (g *transcriptGen) usage() map[string]any {
	s := g.s
	u := map[string]any{
		"input_tokens":  s.IntRange(0, 1000000, "in_tok"),
		"output_tokens": s.IntRange(0, 1000000, "out_tok"),
		"total_tokens":  s.IntRange(0, 2000000, "tot_tok"),
	}
	if s.Bool("u_reasoning") {
		u["reasoning_tokens"] = s.IntRange(0, 100000, "u_r")
	}
	if s.Bool("u_cache_read") {
		u["cache_read_tokens"] = s.IntRange(0, 100000, "u_cr")
	}
	if s.Bool("u_cache_write") {
		u["cache_write_tokens"] = s.IntRange(0, 100000, "u_cw")
	}
	if s.Bool("u_raw") {
		// Usage.Raw is map[string]any; an object value keeps the line decodable.
		u["raw"] = map[string]any{"k": schemagen.Value(s, nil, g.mode("u_raw_mode"))}
	}
	return u
}

func (g *transcriptGen) stringList(label string) []any {
	n := g.s.IntRange(0, 3, label+"_n")
	out := make([]any, 0, n)
	for range n {
		out = append(out, pick(g.s, transcriptText, label+"_v"))
	}
	return out
}

// bytesField returns raw bytes; json.Marshal base64-encodes them, so a []byte
// struct field (ImageData.Data, etc.) decodes cleanly and round-trips.
func (g *transcriptGen) bytesField(label string) []byte {
	n := g.s.IntRange(0, 8, label+"_n")
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(g.s.Intn(256, label+"_b"))
	}
	return b
}

// TestTranscriptGenReachesDeeper is the evidence (and determinism guard)
// for lane 8.4. Over a fixed-seed Monte Carlo it measures, for each target, the
// fraction of inputs whose first line decodes as a transcript header (so
// transcriptview.ReadTranscriptFull returns nil and the oracles run at all) and the fraction
// that yield at least one decoded entry (so the write/read + resume oracles run
// over real turns). Raw random bytes essentially never form a valid header line;
// the structured generator does so on nearly every input.
//
// It also measures the torn_tail bit (issue #156): the fraction of structured
// inputs whose final record is left unterminated (full.Skipped > 0, so Gate A
// of FuzzTranscriptReadersAgree actually gets a torn-tail-shaped input to
// exercise) versus the fraction that stay fully clean (full.Skipped == 0, so
// Gate B — the strict-reader comparison, which already bails out whenever
// Skipped != 0 — keeps seeing a live population to compare against).
func TestTranscriptGenReachesDeeper(t *testing.T) {
	// The rates below are near-deterministic generator properties, not
	// statistical flukes, so a reduced sample count under -short (the gate's
	// mode) clears the same thresholds while keeping gate latency sane.
	samples := 3000
	if testing.Short() {
		samples = 300
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "probe.jsonl")

	write := func(b []byte) transcriptview.Data {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		d, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
		if err != nil {
			return transcriptview.Data{Skipped: -1} // sentinel: header did not decode
		}
		return d
	}

	rng := rand.New(rand.NewSource(1)) //nolint:gosec // deterministic test fixture, not security
	var rawHeader, rawEntries, structHeader, structEntries, structTornTail, gateBEligible int
	for i := 0; i < samples; i++ {
		// 128 (not 64): the torn_tail draw (issue #156) is the LAST thing
		// generateTranscript reads from the source, so it only ever fires when a
		// source has leftover bytes past everything header/entry generation
		// already consumes. A 0-63 byte budget rarely has any left over, which
		// starved torn_tail's coverage under -short's reduced sample count; 128
		// gives sources enough headroom to reach that draw often enough to be
		// measured reliably even at 300 samples, without needing more samples.
		data := make([]byte, rng.Intn(128))
		_, _ = rng.Read(data)

		if d := write(data); d.Skipped != -1 {
			rawHeader++
			if len(d.Entries) > 0 {
				rawEntries++
			}
		}

		gen, err := generateTranscript(schemagen.NewByteSource(data))
		if err != nil {
			t.Fatalf("generateTranscript(%x): %v", data, err)
		}
		// Determinism: identical bytes must yield identical transcripts.
		gen2, err := generateTranscript(schemagen.NewByteSource(data))
		if err != nil {
			t.Fatalf("generateTranscript(%x) second call: %v", data, err)
		}
		if !bytes.Equal(gen, gen2) {
			t.Fatalf("generateTranscript not deterministic for %x:\n once=%s\n twice=%s", data, gen, gen2)
		}

		if d := write(gen); d.Skipped != -1 {
			structHeader++
			if len(d.Entries) > 0 {
				structEntries++
			}
			if d.Skipped > 0 {
				structTornTail++
			} else {
				gateBEligible++
			}
		}
	}

	rawHeaderRate := float64(rawHeader) / float64(samples)
	structHeaderRate := float64(structHeader) / float64(samples)
	structEntryRate := float64(structEntries) / float64(samples)
	structTornTailRate := float64(structTornTail) / float64(samples)
	gateBEligibleRate := float64(gateBEligible) / float64(samples)
	t.Logf("header decode: raw=%.1f%% (%d)  structured=%.1f%% (%d)",
		rawHeaderRate*100, rawHeader, structHeaderRate*100, structHeader)
	t.Logf("entry yield (>=1 decoded entry): raw=%.1f%% (%d)  structured=%.1f%% (%d)",
		float64(rawEntries)/float64(samples)*100, rawEntries, structEntryRate*100, structEntries)
	t.Logf("torn tail (Skipped>0): structured=%.1f%% (%d)  gate-B-eligible (Skipped==0): structured=%.1f%% (%d)",
		structTornTailRate*100, structTornTail, gateBEligibleRate*100, gateBEligible)

	if rawHeaderRate > 0.05 {
		t.Errorf("raw random bytes should rarely form a transcript header, got %.1f%%", rawHeaderRate*100)
	}
	if structHeaderRate < 0.99 {
		t.Errorf("structured generator should produce a decodable header almost always, got %.1f%%", structHeaderRate*100)
	}
	if structEntryRate < 0.5 {
		t.Errorf("structured generator should yield decoded entries most of the time, got %.1f%%", structEntryRate*100)
	}
	if structHeaderRate <= rawHeaderRate {
		t.Errorf("structured (%.1f%%) must reach the reader more than raw bytes (%.1f%%)",
			structHeaderRate*100, rawHeaderRate*100)
	}
	if structTornTailRate <= 0 {
		t.Errorf("structured generator should produce torn tails at least sometimes (issue #156), got %.1f%%", structTornTailRate*100)
	}
	if gateBEligibleRate < 0.9 {
		t.Errorf("torn_tail should stay rare enough that Gate B keeps a live population, got %.1f%% eligible", gateBEligibleRate*100)
	}
}

// turnsOf extracts the Turn payloads from transcript entries.
func turnsOf(entries []transcript.Entry) []schema.Turn {
	turns := make([]schema.Turn, len(entries))
	for i, e := range entries {
		turns[i] = e.Turn
	}
	return turns
}

// jsonEqual reports whether a and b marshal to identical JSON. schema.Turn
// carries `any` (ToolResult.Content) and json.RawMessage fields, so a JSON
// compare (not reflect.DeepEqual) is the right equality after a write/read or
// resume round-trip; both sides are post-decode values.
func jsonEqual(t *testing.T, a, b any) (bool, []byte, []byte) {
	t.Helper()
	ab, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal lhs: %v", err)
	}
	bb, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal rhs: %v", err)
	}
	return bytes.Equal(ab, bb), ab, bb
}

func assertReaderHeadersEqual(t *testing.T, aName string, a transcript.Header, bName string, b transcript.Header, raw []byte) {
	t.Helper()
	if eq, ab, bb := jsonEqual(t, a, b); !eq {
		t.Fatalf("transcript header differs between %s and %s:\n  %s=%s\n  %s=%s\n  transcript=%s",
			aName, bName, aName, ab, bName, bb, raw)
	}
}

func assertReaderEntriesEqual(t *testing.T, aName string, a []transcript.Entry, bName string, b []transcript.Entry, raw []byte) {
	t.Helper()
	if len(a) != len(b) {
		t.Fatalf("transcript entry count differs: %s=%d %s=%d\n  transcript=%s", aName, len(a), bName, len(b), raw)
	}
	if eq, ab, bb := jsonEqual(t, turnsOf(a), turnsOf(b)); !eq {
		t.Fatalf("transcript entries differ between %s and %s:\n  %s=%s\n  %s=%s\n  transcript=%s",
			aName, bName, aName, ab, bName, bb, raw)
	}
}

// TestTranscriptReadersAgreeSanity is a fast, explicit seed check (no fuzzing):
// a fixed transcript with a header and every turn kind must read
// back identically through all three readers. It documents the oracle's intent
// and guards the readers independently of the fuzz engine.
func TestTranscriptReadersAgreeSanity(t *testing.T) {
	t.Parallel()
	// Every record ends with a newline, as transcript.Writer writes them: an
	// unterminated final line is a torn write and the readers discard it.
	const tx = `{"kind":"header","format_version":2,"session_id":"sane-1","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"hello"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"text","text":"hi"},{"kind":"tool_call","tool_call":{"id":"c1","name":"shell","arguments":{"command":"ls"}}}]},"timestamp":"2026-06-01T10:00:01Z"}}
{"kind":"entry","seq":2,"turn":{"kind":"TOOL_RESULTS","message":{"role":"tool","content":[{"kind":"tool_result","tool_result":{"tool_call_id":"c1","name":"shell","content":"out","is_error":false}}]},"timestamp":"2026-06-01T10:00:02Z"}}
`

	dir := t.TempDir()
	path := filepath.Join(dir, "t.jsonl")
	if err := os.WriteFile(path, []byte(tx), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	full, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	lh, lentries, lskipped, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	strict, err := transcriptview.ReadStrictChildTranscript(path, "", full.Header.SessionID, transcript.DefaultMaxLineBytes)
	if err != nil {
		t.Fatalf("transcriptview.ReadStrictChildTranscript: %v", err)
	}

	if lskipped != 0 || full.Skipped != 0 || strict.Skipped != 0 {
		t.Fatalf("clean transcript reported skips: transcriptview.ReadTranscript=%d full=%d strict=%d", lskipped, full.Skipped, strict.Skipped)
	}
	if len(full.Entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(full.Entries))
	}
	assertReaderHeadersEqual(t, "transcriptview.ReadTranscript", lh, "transcriptview.ReadTranscriptFull", full.Header, []byte(tx))
	assertReaderHeadersEqual(t, "transcriptview.ReadTranscriptFull", full.Header, "strict", strict.Header, []byte(tx))
	assertReaderEntriesEqual(t, "transcriptview.ReadTranscript", lentries, "transcriptview.ReadTranscriptFull", full.Entries, []byte(tx))
	assertReaderEntriesEqual(t, "transcriptview.ReadTranscriptFull", full.Entries, "strict", strict.Entries, []byte(tx))
}
