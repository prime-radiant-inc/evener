package contextmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

var _ Strategy = (*SessionLogStrategy)(nil)

func TestSessionLogStrategy_Name(t *testing.T) {
	s := &SessionLogStrategy{}
	if s.Name() != "session-log" {
		t.Errorf("expected name %q, got %q", "session-log", s.Name())
	}
}

func TestSessionLogStrategy_Tools_Empty(t *testing.T) {
	s := &SessionLogStrategy{}
	if tools := s.Tools(); len(tools) != 0 {
		t.Fatalf("expected no tools, got %d", len(tools))
	}
}

func TestSessionLogStrategy_ManageContext_SessionLogCheckpointAtHighPressure(t *testing.T) {
	client := llm.NewClient()
	profile := testOpenAIProfileWithContextWindow(1000)
	cm := NewManager(profile, client, newAuxCaller(client))

	// Set thresholds so checkpoint triggers but not summarize.
	cm.CheckpointThreshold = 0.01
	cm.SummarizeThreshold = 0.99 // don't trigger
	cm.PreserveRecentTurns = 2

	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")
	sessionLog := mustNewSessionLog(t, logPath)

	// Pre-populate the session log with entries.
	_ = sessionLog.Append(sessionlog.SessionLogEntry{
		Turn:    1,
		Action:  "shell",
		Summary: "Ran git status to check repo state",
		Outcome: "success",
	})
	_ = sessionLog.Append(sessionlog.SessionLogEntry{
		Turn:         2,
		Action:       "edit_file",
		Summary:      "Modified auth.go to fix login bug",
		Outcome:      "success",
		FilesTouched: []string{"auth.go"},
	})

	sls := &SessionLogStrategy{
		cm:  cm,
		log: sessionLog,
	}

	// Build history with enough content to trigger checkpoint.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("fix the login bug")},
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: strings.Repeat("thinking about it... ", 500)},
			},
		}},
		{Kind: schema.TurnUserInput, Message: llm.User("keep going")},
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "still working"},
			},
		}},
		// These are the "recent" turns that should be preserved.
		{Kind: schema.TurnUserInput, Message: llm.User("recent question")},
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentText, Text: "recent answer"},
			},
		}},
	}

	var emittedLayers []string
	emitFn := func(kind events.EventKind, data events.EventData) {
		if kind == events.EventContextCompaction {
			if cd, ok := data.(events.ContextCompactionData); ok {
				emittedLayers = append(emittedLayers, cd.Layer)
			}
		}
	}

	err := sls.ManageContext(context.Background(), &history, 0, emitFn)
	if err != nil {
		t.Fatalf("ManageContext returned error: %v", err)
	}

	// Verify checkpoint was applied.
	foundCheckpoint := slices.Contains(emittedLayers, "session_log_checkpoint")
	if !foundCheckpoint {
		t.Fatalf("expected session_log_checkpoint layer in emitted events, got: %v", emittedLayers)
	}

	// The first turn should now be the checkpoint.
	checkpointText := history[0].Message.Text()
	if !strings.Contains(checkpointText, "[CONTEXT CHECKPOINT - SESSION LOG]") {
		t.Errorf("expected checkpoint header, got: %s", checkpointText[:min(200, len(checkpointText))])
	}
	if !strings.Contains(checkpointText, "Original prompt:") || !strings.Contains(checkpointText, "fix the login bug") {
		t.Errorf("expected original prompt in checkpoint, got: %s", checkpointText)
	}
	// Verify session log entries appear in the checkpoint.
	if !strings.Contains(checkpointText, "Ran git status") {
		t.Errorf("expected session log entry in checkpoint, got: %s", checkpointText)
	}
	if !strings.Contains(checkpointText, "Modified auth.go") {
		t.Errorf("expected second session log entry in checkpoint, got: %s", checkpointText)
	}

	// Last 2 turns should be preserved (recent question + recent answer).
	lastTurn := history[len(history)-1]
	if lastTurn.Message.Text() != "recent answer" {
		t.Errorf("expected last turn to be preserved recent turn, got: %s", lastTurn.Message.Text())
	}
}

func TestSessionLogStrategy_OpeningAssignmentAcrossCompactions(t *testing.T) {
	const task, prompt = "assignment-9e4", "human-a27"
	s, _ := newTestSessionLogStrategy(t, newCompactionManager(llm.NewClient(), 1000, 0.01, 0.99))
	for _, tc := range []struct {
		name     string
		strategy Strategy
		task     string
	}{
		{"session-log", s, task},
		{"ooda", &OODAStrategy{SessionLogStrategy: s}, task},
		{"summary prefix", s, summaryMarkerStart + "\n" + task},
		{"checkpoint prefix", s, "[CONTEXT CHECKPOINT]\n" + task},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opening := agentAuthoredInput(tc.task)
			opening.Actor = &schema.SessionActor{Kind: "agent", AgentRef: "local:parent", AgentSessionID: opening.Authorship.Author.SessionID}
			history := []schema.Turn{opening, schema.NewTurn(schema.TurnAssistant, llm.Assistant("ack"))}
			fold := func(recent, wantPrompt string, wantEntries ...checkpointConversationEntry) {
				t.Helper()
				history = append(history, pingPongHistory(recent, "answer")...)
				if err := tc.strategy.ManageContext(t.Context(), &history, 100, noopEmit); err != nil {
					t.Fatal(err)
				}
				if len(history) != 3 || history[0].Kind != schema.TurnCheckpoint {
					t.Fatalf("expected a checkpoint and two recent turns, got %v", compactionKinds(history))
				}
				text := history[0].Message.Text()
				if got, ok := extractFencedOriginalPrompt(text); !ok || got != wantPrompt {
					t.Errorf("human prompt = %q (found %t), want %q", got, ok, wantPrompt)
				}
				if got := extractCheckpointConversation(text); !slices.Equal(got, wantEntries) {
					t.Errorf("conversation = %+v, want %+v", got, wantEntries)
				}
			}
			assignment := checkpointConversationEntry{Role: "user", Text: tc.task, AgentAuthored: true}
			fold(prompt, "", assignment)
			fold("recent", prompt, assignment, checkpointConversationEntry{Role: "user", Text: prompt})
			if got := opening.Message.Text(); got != tc.task {
				t.Errorf("changed recorded task to %q", got)
			}
		})
	}
}

func TestSessionLogStrategy_CheckpointExcludesFailedAppend(t *testing.T) {
	client := llm.NewClient()
	profile := testOpenAIProfileWithContextWindow(1000)
	cm := NewManager(profile, client, newAuxCaller(client))

	base := t.TempDir()
	blockedDir := filepath.Join(base, "blocked")
	if err := os.WriteFile(blockedDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	failedLog, err := sessionlog.NewSessionLog(filepath.Join(blockedDir, "session.log"))
	if err != nil {
		t.Fatal(err)
	}
	failedEntry := sessionlog.SessionLogEntry{Turn: 7, Action: "shell", Summary: "unpersisted", Outcome: "success"}
	if err := failedLog.Append(failedEntry); err == nil {
		t.Fatal("Append succeeded despite blocked parent directory")
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("initial task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("work")},
		{Kind: schema.TurnUserInput, Message: llm.User("recent")},
	}
	failedCheckpoint := (&SessionLogStrategy{cm: cm, log: failedLog}).sessionLogCheckpoint(history, 1)
	emptyLog, err := sessionlog.NewSessionLog(filepath.Join(base, "empty.log"))
	if err != nil {
		t.Fatal(err)
	}
	emptyCheckpoint := (&SessionLogStrategy{cm: cm, log: emptyLog}).sessionLogCheckpoint(history, 1)
	failedCheckpoint[0].Timestamp = emptyCheckpoint[0].Timestamp
	if !reflect.DeepEqual(failedCheckpoint, emptyCheckpoint) {
		t.Fatalf("checkpoint built after failed append differs from the empty-log checkpoint")
	}
}

func TestSessionLogStrategy_AfterAction_CallsForkSummarizeAndAppendsToLog(t *testing.T) {
	entry := sessionlog.SessionLogEntry{
		Action:       "shell",
		Summary:      "Ran go test and all tests passed.",
		Outcome:      "success",
		FilesTouched: []string{"main.go"},
	}
	entryJSON, _ := json.Marshal(entry)

	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	sls, client := newAfterActionStrategy(t, adapter)

	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test ./..."}`),
				}},
			},
		}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "PASS", false)},
	}

	err := sls.AfterAction(context.Background(), turns, client)
	if err != nil {
		t.Fatalf("AfterAction: %v", err)
	}

	// Verify the session log has the entry.
	entries := sls.log.Entries()
	if len(entries) != 1 {
		t.Fatalf("expected 1 log entry, got %d", len(entries))
	}
	if entries[0].Action != "shell" {
		t.Errorf("expected action %q, got %q", "shell", entries[0].Action)
	}
	if entries[0].Outcome != "success" {
		t.Errorf("expected outcome %q, got %q", "success", entries[0].Outcome)
	}
	// Turn should be set to len(turns).
	if entries[0].Turn != len(turns) {
		t.Errorf("expected turn %d, got %d", len(turns), entries[0].Turn)
	}
}

func TestSessionLogStrategy_AfterAction_SurfacesLLMErrorWithoutAppending(t *testing.T) {
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, errors.New("rate limited")
		},
	}
	sls, client := newAfterActionStrategy(t, adapter)

	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("hello")},
	}

	// The failure must be surfaced to the caller (which reports it as a
	// warning, not a turn failure) instead of reading as a healthy no-op.
	err := sls.AfterAction(context.Background(), turns, client)
	if err == nil {
		t.Fatal("AfterAction must surface the LLM error, got nil")
	}
	if !strings.Contains(err.Error(), "rate limited") {
		t.Errorf("surfaced error must carry the provider cause, got: %v", err)
	}

	// Log should remain empty since the summarize failed.
	if sls.log.Len() != 0 {
		t.Errorf("expected 0 log entries after failed summarize, got %d", sls.log.Len())
	}
}

func TestSessionLogStrategy_SessionLogCheckpoint_EmptyLog(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")

	sls := &SessionLogStrategy{
		log: mustNewSessionLog(t, logPath),
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("do something")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("working")},
		{Kind: schema.TurnUserInput, Message: llm.User("recent")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	result := sls.sessionLogCheckpoint(history, 2)

	// Should still create a checkpoint even with empty log.
	if len(result) != 3 { // checkpoint + 2 preserved
		t.Fatalf("expected 3 turns, got %d", len(result))
	}

	checkpointText := result[0].Message.Text()
	if !strings.Contains(checkpointText, "[CONTEXT CHECKPOINT - SESSION LOG]") {
		t.Errorf("expected checkpoint header in: %s", checkpointText)
	}
	if !strings.Contains(checkpointText, "Original prompt:") || !strings.Contains(checkpointText, "do something") {
		t.Errorf("expected original prompt in checkpoint, got: %s", checkpointText)
	}
}

func TestSessionLogStrategy_ExtractOriginalPromptReadsCurrentAndLegacyCheckpoints(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{name: "fenced", text: "[CONTEXT CHECKPOINT - SESSION LOG]\nOriginal prompt:\n```text\nfix the login bug\n```\n\n[END CHECKPOINT]\n", want: "fix the login bug"},
		{name: "inline", text: "[CONTEXT CHECKPOINT - SESSION LOG]\nOriginal prompt: fix the login bug\n\n[END CHECKPOINT]\n", want: "fix the login bug"},
		{name: "legacy", text: "[CONTEXT CHECKPOINT - SESSION LOG]\nOriginal task: fix the auth bug\n\n[END CHECKPOINT]\n", want: "fix the auth bug"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractOriginalPrompt([]schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User(tc.text)}})
			if got != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, got)
			}
		})
	}
}

// TestSessionLogStrategy_PromptFenceTruncationKeepsPartnerMessages covers
// #6228: a prompt whose closing fence falls beyond the 500-byte truncation used
// to leave the checkpoint's free-text prefix inside an open fence, so the next
// checkpoint could not find the conversation heading and dropped the partner's
// messages. Two checkpoints must keep the hold.
func TestSessionLogStrategy_PromptFenceTruncationKeepsPartnerMessages(t *testing.T) {
	cm := partnerTestManager(emptySummaryReply)
	cm.CheckpointThreshold = 0.0001
	cm.SummarizeThreshold = 2 // checkpoints only, no summaries
	sls := &SessionLogStrategy{cm: cm, log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "test.log.jsonl"))}

	// The fence opens after the first line and its closing fence is beyond the
	// 500-byte truncation, so the checkpoint keeps an unmatched opener.
	longPrompt := "Here is the plan:\n```\n" + strings.Repeat("x", 700) + "\n```\n"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(longPrompt)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("understood")),
		schema.NewTurn(schema.TurnUserInput, llm.User(partnerHold)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("holding")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	emit := func(events.EventKind, events.EventData) {}

	if err := sls.ManageContext(context.Background(), &history, 0, emit); err != nil {
		t.Fatalf("first checkpoint: %v", err)
	}
	if len(history) == 0 || history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("history does not start with a session-log checkpoint: %v", compactionKinds(history))
	}
	if !strings.Contains(history[0].Message.Text(), partnerHold) {
		t.Fatalf("the first checkpoint dropped the hold it folded:\n%s", history[0].Message.Text())
	}

	history = append(history, moreTurns()...)
	if err := sls.ManageContext(context.Background(), &history, 0, emit); err != nil {
		t.Fatalf("second checkpoint: %v", err)
	}
	if len(history) == 0 || history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("history does not start with a session-log checkpoint: %v", compactionKinds(history))
	}
	if !strings.Contains(history[0].Message.Text(), partnerHold) {
		t.Fatalf("the second checkpoint lost the hold the first carried:\n%s", history[0].Message.Text())
	}
}

func TestSessionLogStrategy_SessionLogCheckpoint_PreservesRecentTurns(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")

	sls := &SessionLogStrategy{
		log: mustNewSessionLog(t, logPath),
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("original prompt")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("old response")},
		{Kind: schema.TurnUserInput, Message: llm.User("keep this")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("and this")},
	}

	result := sls.sessionLogCheckpoint(history, 2)

	// Last 2 turns should be preserved.
	if len(result) < 3 {
		t.Fatalf("expected at least 3 turns, got %d", len(result))
	}
	last := result[len(result)-1]
	if last.Message.Text() != "and this" {
		t.Errorf("expected last preserved turn text %q, got %q", "and this", last.Message.Text())
	}
	secondLast := result[len(result)-2]
	if secondLast.Message.Text() != "keep this" {
		t.Errorf("expected second-to-last turn text %q, got %q", "keep this", secondLast.Message.Text())
	}
}

func TestSessionLogStrategy_SessionLogCheckpoint_TooFewTurns(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")

	sls := &SessionLogStrategy{
		log: mustNewSessionLog(t, logPath),
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("only one")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("response")},
	}

	// With preserveRecent=2 and only 2 turns, no checkpoint should happen.
	result := sls.sessionLogCheckpoint(history, 2)
	if len(result) != 2 {
		t.Fatalf("expected original 2 turns when too few for checkpoint, got %d", len(result))
	}
}

func TestSessionLogStrategy_SessionLogCheckpoint_ContainsTranscriptRecoveryPointer(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")

	const sessionID = "sess-abc-123"
	cm := NewManager(nil, nil, newAuxCaller(nil))
	cm.Meta.AvailableTranscriptTools = []string{"read_transcript", "find_session_transcripts"}
	sls := &SessionLogStrategy{
		cm:      cm,
		log:     mustNewSessionLog(t, logPath),
		session: &fakeStrategyHost{id: sessionID},
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("do something")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("working")},
		{Kind: schema.TurnUserInput, Message: llm.User("recent")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	result := sls.sessionLogCheckpoint(history, 2)

	if len(result) < 1 {
		t.Fatal("expected at least 1 turn in result")
	}
	checkpointText := result[0].Message.Text()
	if !strings.Contains(checkpointText, sessionID) {
		t.Errorf("expected session id %q in checkpoint, got: %s", sessionID, checkpointText)
	}
	if !strings.Contains(checkpointText, "read_transcript") {
		t.Errorf("expected read_transcript in checkpoint, got: %s", checkpointText)
	}
}

func TestSessionLogStrategy_SessionLogCheckpoint_TurnKind(t *testing.T) {
	// sessionLogCheckpoint() should create TurnCheckpoint, not TurnUserInput.
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")

	sls := &SessionLogStrategy{
		log: mustNewSessionLog(t, logPath),
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("do something")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("working")},
		{Kind: schema.TurnUserInput, Message: llm.User("recent")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	result := sls.sessionLogCheckpoint(history, 2)

	if len(result) < 1 {
		t.Fatal("expected at least 1 turn in result")
	}
	if result[0].Kind != schema.TurnCheckpoint {
		t.Errorf("expected TurnCheckpoint for session log checkpoint, got %s", result[0].Kind)
	}
}

func TestSessionLogCheckpoint_AttentionResolutionDoesNotConsumeRecentSlots(t *testing.T) {
	marker := schema.NewTurn(schema.TurnAttentionResolution, llm.System("private marker"))
	marker.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "private", Disposition: "consumed"}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent answer")),
		marker,
		schema.NewTurn(schema.TurnUserInput, llm.User("latest")),
	}
	sls := &SessionLogStrategy{log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "attention.log.jsonl"))}
	if got := sls.sessionLogCheckpoint(history, 2); !reflect.DeepEqual(got, history) {
		t.Fatalf("private marker triggered session-log checkpoint:\n got %#v\nwant %#v", got, history)
	}
}

func TestSessionLogStrategy_FiresOnCompactionTurn_Checkpoint(t *testing.T) {
	client := llm.NewClient()
	profile := testOpenAIProfileWithContextWindow(1000)
	cm := NewManager(profile, client, newAuxCaller(client))
	cm.CheckpointThreshold = 0.0001
	cm.SummarizeThreshold = 2.0 // Disable layer 4.
	cm.PreserveRecentTurns = 2

	var callbackTurns []schema.Turn
	cm.OnCompactionTurn = func(t schema.Turn) {
		callbackTurns = append(callbackTurns, t)
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")
	sls := &SessionLogStrategy{
		cm:  cm,
		log: mustNewSessionLog(t, logPath),
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("fix the bug")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("I'll fix it")},
		{Kind: schema.TurnUserInput, Message: llm.User("also fix tests")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("fixing tests")},
		{Kind: schema.TurnUserInput, Message: llm.User("status")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("almost done")},
	}

	emitFn := func(kind events.EventKind, data events.EventData) {}

	err := sls.ManageContext(context.Background(), &history, 0, emitFn)
	if err != nil {
		t.Fatalf("ManageContext returned error: %v", err)
	}

	// Callback should have fired with the checkpoint turn.
	if len(callbackTurns) != 1 {
		t.Fatalf("expected 1 callback turn, got %d", len(callbackTurns))
	}
	if callbackTurns[0].Kind != schema.TurnCheckpoint {
		t.Errorf("expected TurnCheckpoint, got %s", callbackTurns[0].Kind)
	}
	if !strings.Contains(callbackTurns[0].Message.Text(), "[CONTEXT CHECKPOINT - SESSION LOG]") {
		t.Errorf("expected session log checkpoint content, got: %s", callbackTurns[0].Message.Text()[:80])
	}
}

func TestSessionLogStrategy_FiresOnCompactionTurn_Summarize(t *testing.T) {
	// When LLM summarization runs (layer 4), the callback should fire with summary turn.
	client := llm.NewClient()
	f := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{
				Model:   "gpt-4.1-mini",
				Message: llm.Assistant("## Progress\nSummary of the conversation so far."),
			}, nil
		},
	}
	client.Register(f)

	profile := testOpenAIProfileWithContextWindow(minSummarizingWindow)
	cm := NewManager(profile, client, newAuxCaller(client))
	// All thresholds very low so all layers fire.
	cm.CheckpointThreshold = 0.0001
	cm.SummarizeThreshold = 0.0001
	cm.PreserveRecentTurns = 2

	var callbackTurns []schema.Turn
	cm.OnCompactionTurn = func(t schema.Turn) {
		callbackTurns = append(callbackTurns, t)
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log.jsonl")
	sls := &SessionLogStrategy{
		cm:  cm,
		log: mustNewSessionLog(t, logPath),
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("fix the bug")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("I'll fix it")},
		{Kind: schema.TurnUserInput, Message: llm.User("also fix tests")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("fixing tests")},
		{Kind: schema.TurnUserInput, Message: llm.User("status")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("almost done")},
	}

	emitFn := func(kind events.EventKind, data events.EventData) {}

	err := sls.ManageContext(context.Background(), &history, 0, emitFn)
	if err != nil {
		t.Fatalf("ManageContext returned error: %v", err)
	}

	// Should have 2 callback turns: checkpoint + summary.
	if len(callbackTurns) != 2 {
		t.Fatalf("expected 2 callback turns (checkpoint+summary), got %d", len(callbackTurns))
	}
	if callbackTurns[0].Kind != schema.TurnCheckpoint {
		t.Errorf("expected first callback to be TurnCheckpoint, got %s", callbackTurns[0].Kind)
	}
	if callbackTurns[1].Kind != schema.TurnSummary {
		t.Errorf("expected second callback to be TurnSummary, got %s", callbackTurns[1].Kind)
	}
}

// The session-log checkpoint folds the partner's messages out of the history
// and keeps only the original prompt and the log, so a summary completing the
// same pass reads the partner's messages from what the checkpoint folded.
func TestSessionLogStrategy_ManageContext_SummaryKeepsPartnerMessagesTheCheckpointFolded(t *testing.T) {
	cm := partnerTestManager(emptySummaryReply)
	cm.CheckpointThreshold = 0.0001
	cm.SummarizeThreshold = 0.0001
	sls := &SessionLogStrategy{cm: cm, log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "test.log.jsonl"))}
	history := partnerHoldHistory()
	// The hold is not the first message, so the checkpoint's original-prompt
	// line does not carry it.
	history = append([]schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("start the release notes"))}, history...)

	if err := sls.ManageContext(context.Background(), &history, 0, func(events.EventKind, events.EventData) {}); err != nil {
		t.Fatalf("ManageContext returned error: %v", err)
	}
	requirePartnerHoldInContext(t, history, schema.TurnSummary)
}

// A compaction after a session-log checkpoint must still see the permissions
// and holds that checkpoint folded. The checkpoint now carries the partner's
// messages verbatim in the shared conversation format, so a later summary can
// recover them from the checkpoint itself (#4181).
func TestSessionLogStrategy_CheckpointCarriesPartnerMessagesForLaterCompaction(t *testing.T) {
	cm := partnerTestManager(emptySummaryReply)
	cm.CheckpointThreshold = 0.0001
	cm.SummarizeThreshold = 2 // checkpoint only on the first pass
	sls := &SessionLogStrategy{cm: cm, log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "test.log.jsonl"))}
	history := partnerHoldHistory()
	// The hold is not the first message, so the checkpoint's original-prompt
	// line does not carry it.
	history = append([]schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("start the release notes"))}, history...)
	emit := func(events.EventKind, events.EventData) {}

	if err := sls.ManageContext(context.Background(), &history, 0, emit); err != nil {
		t.Fatalf("checkpoint pass: %v", err)
	}
	if len(history) == 0 || history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("history does not start with a session-log checkpoint: %v", compactionKinds(history))
	}
	if !strings.Contains(history[0].Message.Text(), partnerHold) {
		t.Fatalf("the session-log checkpoint dropped the hold it folded:\n%s", history[0].Message.Text())
	}

	// A later compaction folds this checkpoint and nothing else still holds the
	// hold verbatim: the summary must recover it from the checkpoint.
	history = append(history, moreTurns()...)
	cm.CheckpointThreshold = 2 // no second checkpoint
	cm.SummarizeThreshold = 0.0001
	if err := sls.ManageContext(context.Background(), &history, 0, emit); err != nil {
		t.Fatalf("summary pass: %v", err)
	}
	requirePartnerHoldInContext(t, history, schema.TurnSummary)
}

// A strategy with no manager, no host, or a host with no profile has nothing to
// manage or summarize: it leaves the history alone, makes no model call and
// reports no error.
func TestSessionLogStrategy_WithoutAManagerOrHostProfileDoesNothing(t *testing.T) {
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			t.Error("a strategy without a host profile called the model")
			return llm.Response{}, errors.New("unexpected call")
		},
	})
	profile := testOpenAIProfileWithContextWindow(1000)
	history := pingPongHistory("hello", "world")

	managed := append([]schema.Turn(nil), history...)
	if err := (&SessionLogStrategy{}).ManageContext(context.Background(), &managed, 0, func(events.EventKind, events.EventData) {}); err != nil {
		t.Fatalf("ManageContext without a manager: %v", err)
	}
	if !reflect.DeepEqual(managed, history) {
		t.Fatal("ManageContext without a manager changed the history")
	}

	for name, strategy := range map[string]*SessionLogStrategy{
		"no host":    {cm: NewManager(profile, client, newAuxCaller(client))},
		"no profile": {cm: NewManager(profile, client, newAuxCaller(client)), session: &fakeStrategyHost{}},
	} {
		if err := strategy.AfterAction(context.Background(), history, client); err != nil {
			t.Errorf("AfterAction with %s: %v", name, err)
		}
	}
}

// The checkpoint's original prompt is capped, because the folded conversation
// below it already carries every partner message verbatim: a long prompt
// appears once whole, not twice.
func TestSessionLogStrategy_SessionLogCheckpoint_CapsTheOriginalPrompt(t *testing.T) {
	longRun := strings.Repeat("Z", 600)
	sls := &SessionLogStrategy{log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "test.log.jsonl"))}
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("PROMPT_HEAD_SENTINEL " + longRun)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("working")},
		{Kind: schema.TurnUserInput, Message: llm.User("recent")},
	}

	result := sls.sessionLogCheckpoint(history, 1)

	if len(result) != 2 || result[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("checkpoint result kinds = %v, want a checkpoint then the recent turn", result)
	}
	text := result[0].Message.Text()
	if !strings.Contains(text, "PROMPT_HEAD_SENTINEL") {
		t.Fatalf("checkpoint lost the start of the original prompt: %s", text)
	}
	if got := strings.Count(text, longRun); got != 1 {
		t.Fatalf("the whole 600-byte prompt run appears %d times in the checkpoint, want once (the capped original prompt keeps only its head)", got)
	}
}

// Turns that are not the person's prompt never stand in for it: an assistant
// turn, a checkpoint that records no prompt and a summary are passed over for
// the next real prompt, and a history with none has no original prompt.
func TestSessionLogStrategy_ExtractOriginalPromptPassesOverTurnsThatAreNotThePrompt(t *testing.T) {
	assistantTurn := schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("working")}
	bareCheckpoint := schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("[CONTEXT CHECKPOINT]\nno prompt recorded here")}
	priorSummary := schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(summaryMarkerStart + "\nearlier work")}
	realPrompt := schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("REAL_PROMPT_SENTINEL")}

	for _, tc := range []struct {
		name    string
		history []schema.Turn
		want    string
	}{
		{"assistant turn first", []schema.Turn{assistantTurn, realPrompt}, "REAL_PROMPT_SENTINEL"},
		{"checkpoint without a prompt first", []schema.Turn{bareCheckpoint, realPrompt}, "REAL_PROMPT_SENTINEL"},
		{"summary first", []schema.Turn{priorSummary, realPrompt}, "REAL_PROMPT_SENTINEL"},
		{"no prompt at all", []schema.Turn{assistantTurn, bareCheckpoint, priorSummary}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractOriginalPrompt(tc.history); got != tc.want {
				t.Fatalf("extractOriginalPrompt = %q, want %q", got, tc.want)
			}
		})
	}
}

// The fork summarizer is asked about what just happened, so it is sent only
// the most recent turns, while the entry it produces is numbered by the whole
// history's length.
func TestSessionLogStrategy_AfterAction_SummarizesOnlyTheRecentTurns(t *testing.T) {
	entryJSON, _ := json.Marshal(sessionlog.SessionLogEntry{Action: "assistant", Summary: "ok", Outcome: "success"})
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	sls, client := newAfterActionStrategy(t, adapter)
	const turnCount = 12
	history := make([]schema.Turn, turnCount)
	for i := range history {
		history[i] = schema.NewTurn(schema.TurnAssistant, llm.Assistant(fmt.Sprintf("TURN_SENTINEL_%02d", i)))
	}

	if err := sls.AfterAction(context.Background(), history, client); err != nil {
		t.Fatalf("AfterAction: %v", err)
	}

	prompt := adapter.lastReq.Messages[0].Text()
	for i := range history {
		sentinel := fmt.Sprintf("TURN_SENTINEL_%02d", i)
		if sent := strings.Contains(prompt, sentinel); sent != (i >= turnCount-10) {
			t.Errorf("turn %d sent to the summarizer = %v, want only the last 10 turns sent", i, sent)
		}
	}
	entries := sls.log.Entries()
	if len(entries) != 1 || entries[0].Turn != turnCount {
		t.Fatalf("log entries = %+v, want one numbered by the full history length %d", entries, turnCount)
	}
}

// A history with no safe place to fold, here a tool result whose call is not
// in it, is left as it is rather than checkpointed through the pairing.
func TestSessionLogStrategy_SessionLogCheckpoint_NoSafeFoldPointLeavesTheHistory(t *testing.T) {
	sls := &SessionLogStrategy{log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "test.log.jsonl"))}
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("prompt")},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("orphan", "shell", "ORPHAN_SENTINEL", false)},
	}

	result := sls.sessionLogCheckpoint(history, 1)

	if !reflect.DeepEqual(result, history) {
		t.Fatalf("checkpoint changed a history with no safe fold point: %+v", result)
	}
}

// errAuxProviderDown is the scripted auxiliary-provider failure an opt-in
// memory strategy must surface to its caller instead of swallowing.
var errAuxProviderDown = errors.New("aux provider down")

// failingAuxAdapter fails every completion, standing in for an auxiliary
// cheap-model outage at the LLM boundary.
func failingAuxAdapter() *stubSummarizeAdapter {
	return &stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			return llm.Response{}, errAuxProviderDown
		},
	}
}

func newAfterActionStrategy(t *testing.T, adapter *stubSummarizeAdapter) (*SessionLogStrategy, *llm.Client) {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	profile := testOpenAIProfileWithContextWindow(1000)
	sls := &SessionLogStrategy{
		cm:      NewManager(profile, client, newAuxCaller(client)),
		log:     mustNewSessionLog(t, filepath.Join(t.TempDir(), "test.log.jsonl")),
		session: &fakeStrategyHost{profile: profile},
	}
	return sls, client
}

// TestSessionLogStrategy_AfterAction_SurfacesForkSummarizeFailure proves the
// opt-in session-log strategy reports its auxiliary summarization failure to
// the caller (which surfaces it as a warning) instead of swallowing it as a
// silent success, while still not appending a bogus log entry.
func TestSessionLogStrategy_AfterAction_SurfacesForkSummarizeFailure(t *testing.T) {
	sls, client := newAfterActionStrategy(t, failingAuxAdapter())

	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("hello")},
	}

	err := sls.AfterAction(context.Background(), turns, client)
	if !errors.Is(err, errAuxProviderDown) {
		t.Fatalf("AfterAction must surface the auxiliary failure, got %v", err)
	}
	if sls.log.Len() != 0 {
		t.Errorf("a failed summarize must not append, got %d entries", sls.log.Len())
	}
}
