package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestAskRestoreKeepsAsksPostedAfterADurableAnswer pins the restore scan's
// recency scoping, which the redesigned clear must agree with. Walking
// backward, deriveRestoredAskPending accumulates ask rounds it passes and
// a durable user input survives restore even though a live whole-set clear at
// the input's consumption would have wiped it. The spike's scoped clear
// (clearing exactly the calls the answer was admitted against) makes the live
// session agree with this restore behavior instead of leaving the crash
// window resurrecting questions the live clear removed. This test passes
// today; it is the restore half of the scoped semantics the implementer lane
// inherits, and the anti-regression for the restore changes.
func TestAskRestoreKeepsAsksPostedAfterADurableAnswer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))

	call1 := agenttest.AskUserCall("ask-call-early", agenttest.AskUserArgsValid())
	s.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call1}}})
	earlyTurnID := s.history[len(s.history)-1].TurnID
	s.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool,
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			Name: "ask_user", ToolCallID: call1.ID, Content: "ack", ToolState: asktest.CanonicalAskToolState(t, agenttest.AskUserArgsValid())}}}})

	// A durable answer naming the ask it resolves.
	answer := schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser,
		Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "answer to the early ask"}}})
	answer.AnswerToTurnIDs = []string{earlyTurnID}
	if err := s.appendTurnAfterTranscriptWrite(answer, func() error { return s.appendClientMutationTranscriptLocked(answer) },
		func() { s.history = append(s.history, answer) },
	); err != nil {
		t.Fatalf("append answer: %v", err)
	}

	// A later ask, posted after the answer.
	call2 := agenttest.AskUserCall("ask-call-late", agenttest.AskUserArgsValid())
	s.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call2}}})
	s.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool,
		Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
			Name: "ask_user", ToolCallID: call2.ID, Content: "ack", ToolState: asktest.CanonicalAskToolState(t, agenttest.AskUserArgsValid())}}}})

	meta, closing := s.Meta(), s.stateDir
	s.Close()
	restored := restoreAskSession(t, meta, closing)

	if !restored.HasPendingAsk() {
		t.Fatal("restore dropped the ask posted after the durable answer — the restore scan is recency-scoped and must keep it")
	}
	_, got := restored.PendingAskSnapshot()
	if got == nil || len(got.Calls) != 1 || got.Calls[0].CallID != "ask-call-late" {
		t.Fatalf("restored pending set = %+v, want exactly the late ask's call", got)
	}
}
