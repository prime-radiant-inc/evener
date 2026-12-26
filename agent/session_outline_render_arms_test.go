package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A job lifecycle call whose result is an error message, not a job result,
// renders as an ordinary tool call, not as a bracket with blank fields.
func TestRenderOutlineLifecycleCallWithoutAJobResultRendersAsOrdinaryCall(t *testing.T) {
	t.Parallel()
	entries := s3cov_entries(
		s3cov_assistantCall("delegating", &llm.ToolCallData{ID: "d1", Name: "delegate"}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResult("d1", "delegate refused", true)),
	)
	content, _, _ := renderOutline(entries, 0, len(entries)-1)
	if strings.Contains(content, "[status=") {
		t.Fatalf("a refused delegate rendered a lifecycle bracket:\n%s", content)
	}
}

// A message steered into a delegate that is already running reports no transcript
// ref. It still gets a bracket, with an explicit placeholder in place of the ref.
func TestRenderOutlineLifecycleBracketMarksAMissingChildRef(t *testing.T) {
	t.Parallel()
	steered := delegateSendToolResult(t, "d1", sendMessageResult{
		Target:              "dlg_1",
		DelegateID:          "dlg_1",
		Type:                delegateResourceType,
		Status:              jobstore.StatusRunning,
		RunningInBackground: true,
		Action:              "steered",
	}, 4000)
	entries := s3cov_entries(
		s3cov_assistantCall("steering", &llm.ToolCallData{ID: "d1", Name: "delegate_send"}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{
			Role:    llm.RoleTool,
			Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: steered}},
		}),
	)
	content, _, _ := renderOutline(entries, 0, len(entries)-1)
	if !strings.Contains(content, "delegate_send[status=running child=(none)]") {
		t.Fatalf("outline missing the placeholder child ref:\n%s", content)
	}
}

// A result line exactly resultLineMaxRunes wide is shown whole; one rune wider
// is marked truncated.
func TestRenderOutlineMarksOnlyLinesWiderThanTheLineLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		width         int
		wantTruncated bool
	}{
		{resultLineMaxRunes, false},
		{resultLineMaxRunes + 1, true},
	} {
		entries := s3cov_entries(
			s3cov_assistantCall("reading", &llm.ToolCallData{ID: "c1", Name: "read_file"}),
			schema.NewTurn(schema.TurnToolResults, llm.ToolResult("c1", strings.Repeat("x", tc.width), false)),
		)
		content, _, _ := renderOutline(entries, 0, len(entries)-1)
		if got := strings.Contains(content, "[truncated]"); got != tc.wantTruncated {
			t.Errorf("width %d: truncated note = %v, want %v:\n%s", tc.width, got, tc.wantTruncated, content)
		}
	}
}

// Only turns inside the requested inclusive range get an outline line.
func TestRenderOutlineKeepsOnlyTurnsInsideTheRange(t *testing.T) {
	t.Parallel()
	entries := s3cov_entries(
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second")),
		schema.NewTurn(schema.TurnUserInput, llm.User("third")),
	)
	content, _, _ := renderOutline(entries, 1, 1)
	if strings.Contains(content, "first") || !strings.Contains(content, "second") || strings.Contains(content, "third") {
		t.Fatalf("range [1,1] outline:\n%s", content)
	}
}

// An assistant turn with no tool calls is outlined by its first line of text,
// and a turn that holds only encrypted reasoning adds nothing after the label.
func TestAssistantOutlineSegmentsForATurnWithoutToolCalls(t *testing.T) {
	t.Parallel()
	idx := &resultIndex{}
	spoken := schema.NewTurn(schema.TurnAssistant, llm.Assistant("first line\nsecond line"))
	if got := assistantOutlineSegments(spoken, idx); len(got) != 1 || got[0] != "first line" {
		t.Fatalf("text turn segments = %q, want just the first line", got)
	}
	silent := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{EncryptedContent: "sealed"}},
	}})
	if got := assistantOutlineSegments(silent, idx); len(got) != 0 {
		t.Fatalf("empty turn segments = %q, want none", got)
	}
}

// A job lifecycle call still waiting for its result has no bracket yet, so the
// turn is outlined as an ordinary pending call.
func TestRenderOutlineLifecycleCallWithoutAResultIsPending(t *testing.T) {
	t.Parallel()
	entries := s3cov_entries(
		s3cov_assistantCall("delegating", &llm.ToolCallData{ID: "d1", Name: "delegate"}),
	)
	content, _, _ := renderOutline(entries, 0, len(entries)-1)
	if strings.Contains(content, "[status=") || !strings.Contains(content, "pending") {
		t.Fatalf("outline for an unanswered delegate:\n%s", content)
	}
}
