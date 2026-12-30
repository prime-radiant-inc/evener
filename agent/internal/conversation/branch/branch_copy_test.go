package branch_test

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// Both ways of forking the second input and an aside at the tip keep the
// complete first exchange under a distinct child ID.
func readCopiedChild(t *testing.T, stateDir, parentID, childID string) (schema.SessionMeta, transcriptview.Data) {
	t.Helper()
	if err := identifier.ValidateSessionID(childID); err != nil {
		t.Fatalf("child session ID %q: %v", childID, err)
	}
	if childID == "" || childID == parentID {
		t.Fatalf("expected a distinct child ID, got %q for parent %q", childID, parentID)
	}
	meta := loadMeta(t, stateDir, childID)
	if meta.ParentSessionID != parentID {
		t.Errorf("child ParentSessionID: got %q, want %q", meta.ParentSessionID, parentID)
	}
	child := storedTranscript(t, stateDir, childID)
	if len(child.Entries) < 2 {
		t.Fatalf("incomplete first exchange: %d entries", len(child.Entries))
	}
	if turn := child.Entries[0].Turn; turn.Kind != schema.TurnUserInput || turn.Message.Text() != "first task" {
		t.Errorf("first user input: got kind=%q text=%q", turn.Kind, turn.Message.Text())
	}
	if turn := child.Entries[1].Turn; turn.Kind != schema.TurnAssistant || turn.Message.Text() != "first reply" {
		t.Errorf("first reply: got kind=%q text=%q", turn.Kind, turn.Message.Text())
	}
	return meta, child
}

func TestForkSession_CopiesPrefixAndAppliesEdit(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	childID, err := agent.ForkSession(stateDir, parentID, 3, "second task, table-driven", "before TDD")
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	childMeta, child := readCopiedChild(t, stateDir, parentID, childID)
	if childMeta.DivergenceTurn != 3 {
		t.Errorf("child DivergenceTurn: got %d, want 3", childMeta.DivergenceTurn)
	}
	if childMeta.TurnCount != 1 {
		t.Errorf("child TurnCount: got %d, want 1", childMeta.TurnCount)
	}
	if childMeta.ForkLabel != "" {
		t.Errorf("child ForkLabel should be empty, got %q", childMeta.ForkLabel)
	}

	// Parent meta should have been updated with the fork label.
	parentMeta := loadMeta(t, stateDir, parentID)
	if parentMeta.ForkLabel != "before TDD" {
		t.Errorf("parent ForkLabel: got %q, want %q", parentMeta.ForkLabel, "before TDD")
	}

	// Child transcript must contain the edited message in its last entry line.
	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	data, err := os.ReadFile(childTranscriptPath)
	if err != nil {
		t.Fatalf("ReadFile(child transcript): %v", err)
	}
	if !strings.Contains(string(data), "second task, table-driven") {
		t.Error("child transcript does not contain the edited message text")
	}

	entries := child.Entries
	if len(entries) != 3 {
		t.Fatalf("child transcript entry count: got %d, want 3", len(entries))
	}

	if entries[2].Turn.Kind != schema.TurnUserInput {
		t.Errorf("entries[2].Kind: got %q, want %q", entries[2].Turn.Kind, schema.TurnUserInput)
	}
	if entries[2].Turn.Message.Text() != "second task, table-driven" {
		t.Errorf("entries[2] text: got %q, want %q", entries[2].Turn.Message.Text(), "second task, table-driven")
	}
}

// The caller gets the diverging input for editing. It cannot auto-run on resume.
func TestForkSessionAtUserTurn_CopiesPrefixWithoutAppendingInput(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	childID, originalInput, err := agent.ForkSessionAtUserTurn(stateDir, parentID, 3, "original branch")
	if err != nil {
		t.Fatalf("ForkSessionAtUserTurn: %v", err)
	}
	if originalInput != "second task" {
		t.Errorf("originalInput: got %q, want %q", originalInput, "second task")
	}

	childMeta, child := readCopiedChild(t, stateDir, parentID, childID)
	if childMeta.DivergenceTurn != 3 {
		t.Errorf("child DivergenceTurn: got %d, want 3", childMeta.DivergenceTurn)
	}
	// Prefix [U1, A1] has one assistant turn and one accepted user input.
	if childMeta.TurnCount != 1 {
		t.Errorf("child TurnCount: got %d, want 1", childMeta.TurnCount)
	}
	if childMeta.AcceptedInputTurns != 1 {
		t.Errorf("child AcceptedInputTurns: got %d, want 1", childMeta.AcceptedInputTurns)
	}

	// Parent meta carries the fork label.
	parentMeta := loadMeta(t, stateDir, parentID)
	if parentMeta.ForkLabel != "original branch" {
		t.Errorf("parent ForkLabel: got %q, want %q", parentMeta.ForkLabel, "original branch")
	}

	childTranscriptPath := schema.SessionTranscriptPath(stateDir, childID)
	if len(child.Entries) != 2 {
		t.Fatalf("child transcript entry count: got %d, want 2 (prefix only)", len(child.Entries))
	}
	data, err := os.ReadFile(childTranscriptPath)
	if err != nil {
		t.Fatalf("ReadFile(child transcript): %v", err)
	}
	if strings.Contains(string(data), "second task") {
		t.Error("child transcript must not contain the diverging user message")
	}
}

// TestForkSessionAtUserTurn_FirstTurnProducesEmptyChild verifies that forking
// at the very first user message yields a child with no transcript entries —
// the conversation rewinds to before anything was entered.
func TestForkSessionAtUserTurn_FirstTurnProducesEmptyChild(t *testing.T) {
	t.Parallel()
	stateDir, parentID := transcripttest.BuildParentSession(t)

	childID, originalInput, err := agent.ForkSessionAtUserTurn(stateDir, parentID, 1, "")
	if err != nil {
		t.Fatalf("ForkSessionAtUserTurn: %v", err)
	}
	if originalInput != "first task" {
		t.Errorf("originalInput: got %q, want %q", originalInput, "first task")
	}
	entries := storedTranscript(t, stateDir, childID).Entries
	if len(entries) != 0 {
		t.Fatalf("child transcript entry count: got %d, want 0", len(entries))
	}
}

// Submit the upload through a real client turn. An empty prefill proves
// nothing unless the parent actually persisted a machinery manifest.
func attachmentPrefill(t *testing.T, input ...appwire.InputItem) (string, schema.Turn) {
	t.Helper()
	stateDir := t.TempDir()
	parent := newParent(t, agent.SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1})
	if _, err := parent.ProcessInput(t.Context(), "first task", nil); err != nil {
		t.Fatal(err)
	}
	id := startClientTurn(t, parent, "upload", input...)
	for i, entry := range storedTranscript(t, stateDir, parent.ID()).Entries {
		turn := entry.Turn
		if turn.Kind != schema.TurnUserInput || turn.StableTurnID != id {
			continue
		}
		if !slices.ContainsFunc(turn.Message.Content, func(part llm.ContentPart) bool {
			return part.Kind == llm.ContentText && part.Machinery && part.Text != ""
		}) {
			t.Fatal("missing attachment manifest")
		}
		_, originalInput, err := agent.ForkSessionAtUserTurn(stateDir, parent.ID(), i+1, "")
		if err != nil {
			t.Fatalf("ForkSessionAtUserTurn: %v", err)
		}
		return originalInput, turn
	}
	t.Fatalf("missing user turn %q", id)
	return "", schema.Turn{}
}

func TestForkSessionAtUserTurn_OmitsMachineryNoteFromOriginalInput(t *testing.T) {
	t.Parallel()
	const text = "look at this picture"
	got, turn := attachmentPrefill(t,
		appwire.InputItem{Type: "text", Text: text},
		appwire.InputItem{Type: "image", Name: "shot.png", MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}},
	)
	if !slices.ContainsFunc(turn.Message.Content, func(part llm.ContentPart) bool { return part.Kind == llm.ContentImage }) {
		t.Fatal("missing image in parent input")
	}
	if got != text {
		t.Fatalf("originalInput=%q, want %q (the machinery note must not reach the fork/edit prefill)", got, text)
	}
}

// A file-only input has no prose to edit. Even the filename fallback used
// for other projections would be incorrect on the fork surface.
func TestFileAttachmentsForkAtFileOnlyTurnReturnsEmptyInput(t *testing.T) {
	t.Parallel()
	got, turn := attachmentPrefill(t, appwire.InputItem{
		Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("a,b\n"), Metadata: map[string]string{"marker": "1"},
	})
	if len(turn.Files) != 1 || turn.Files[0].Marker != 1 || turn.Files[0].Path == "" {
		t.Fatalf("parent attachments = %+v, want one materialized upload", turn.Files)
	}
	if got != "" {
		t.Fatalf("fork prefill = %q, want empty for a file-only turn", got)
	}
}

// A user's unflagged paste of a machinery block is user prose, even with an
// image attached. The writer records which parts were marked as machinery.
func TestForkSessionAtUserTurn_KeepsVerbatimMachineryPaste(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parentID := "01PARENT00000000000000001"
	paste := "<system-notification>attachment shot.png saved to /state/sessions/x/attachments/abcdef0123456789-shot.png</system-notification>"
	msg := llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentPart{
			{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}}},
			{Kind: llm.ContentText, Text: paste},
		},
	}
	meta := schema.SessionMeta{
		ID:        parentID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 50},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/tmp/test"},
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
		TurnCount: 1,
	}
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("first task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("first reply")),
		schema.NewTurn(schema.TurnUserInput, msg),
	)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	_, originalInput, err := agent.ForkSessionAtUserTurn(stateDir, parentID, 3, "")
	if err != nil {
		t.Fatalf("ForkSessionAtUserTurn: %v", err)
	}
	if got, want := originalInput, paste; got != want {
		t.Fatalf("originalInput=%q, want %q (a marked entry's unflagged block is the user's own paste and must survive)", got, want)
	}
}

// TestAsideSession_CopiesFullTranscriptAtTip verifies the aside contract: the
// child is a complete copy of the parent transcript — including the trailing
// assistant turn a divergent fork cannot end on — and inherits the parent's
// profile, model, and config (permissions) through its meta.
func TestAsideSession_CopiesFullTranscriptAtTip(t *testing.T) {
	t.Parallel()
	stateDir, parentID := buildAsideParentSession(t)

	childID, err := agent.AsideSession(stateDir, parentID)
	if err != nil {
		t.Fatalf("AsideSession: %v", err)
	}
	childMeta, child := readCopiedChild(t, stateDir, parentID, childID)
	header, entries := child.Header, child.Entries
	if header.ParentSessionID != parentID {
		t.Errorf("child header ParentSessionID: got %q, want %q", header.ParentSessionID, parentID)
	}
	if len(entries) != 4 {
		t.Fatalf("child transcript entry count: got %d, want 4", len(entries))
	}
	last := entries[len(entries)-1]
	if last.Turn.Kind != schema.TurnAssistant || last.Turn.Message.Text() != "second reply" {
		t.Errorf("last child entry: got kind=%q text=%q, want assistant %q",
			last.Turn.Kind, last.Turn.Message.Text(), "second reply")
	}

	// Child meta: lineage at the tip, inherited config, fresh counters derived
	// from the copied entries.
	if childMeta.DivergenceTurn != 5 {
		t.Errorf("child DivergenceTurn: got %d, want 5 (first turn past the shared tip)", childMeta.DivergenceTurn)
	}
	if childMeta.TurnCount != 2 {
		t.Errorf("child TurnCount: got %d, want 2", childMeta.TurnCount)
	}
	if childMeta.AcceptedInputTurns != 2 {
		t.Errorf("child AcceptedInputTurns: got %d, want 2", childMeta.AcceptedInputTurns)
	}
	if childMeta.ProfileID != "openai" || childMeta.Model != "gpt-5.2" {
		t.Errorf("child profile/model: got %q/%q, want openai/gpt-5.2", childMeta.ProfileID, childMeta.Model)
	}
	if childMeta.Config.Sandbox != "workspace-write" {
		t.Errorf("child sandbox mode: got %q, want %q (inherited permissions)", childMeta.Config.Sandbox, "workspace-write")
	}
	if childMeta.Config.MaxToolRoundsPerInput != 50 {
		t.Errorf("child MaxToolRoundsPerInput: got %d, want 50", childMeta.Config.MaxToolRoundsPerInput)
	}
	if childMeta.ForkLabel != "" {
		t.Errorf("child ForkLabel should be empty, got %q", childMeta.ForkLabel)
	}

	// The parent meta is untouched: an aside does not relabel the main branch.
	parentMeta := loadMeta(t, stateDir, parentID)
	if parentMeta.ForkLabel != "" {
		t.Errorf("parent ForkLabel: got %q, want empty (aside leaves the parent untouched)", parentMeta.ForkLabel)
	}
}

// TestAsideSession_EmptyParentTranscript pins behavior for a session with no
// turns yet: the aside child is an empty copy diverging at turn 1.
func TestAsideSession_EmptyParentTranscript(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	parentID := "01PARENTEMPTY0000000000AS"

	meta := schema.SessionMeta{
		ID:        parentID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	transcripttest.SeedTranscript(t, stateDir, meta)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	childID, err := agent.AsideSession(stateDir, parentID)
	if err != nil {
		t.Fatalf("AsideSession: %v", err)
	}
	childMeta := loadMeta(t, stateDir, childID)
	if childMeta.DivergenceTurn != 1 || childMeta.TurnCount != 0 || childMeta.AcceptedInputTurns != 0 {
		t.Errorf("child meta divergence/turns: got %d/%d/%d, want 1/0/0",
			childMeta.DivergenceTurn, childMeta.TurnCount, childMeta.AcceptedInputTurns)
	}
}
