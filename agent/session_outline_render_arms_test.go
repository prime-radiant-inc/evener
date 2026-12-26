package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// A job lifecycle call whose result is empty or not a job result renders as an
// ordinary tool call, not as a lifecycle bracket with blank fields.
func TestRenderOutlineLifecycleCallWithoutAJobResultRendersAsOrdinaryCall(t *testing.T) {
	t.Parallel()
	for _, body := range []string{"", "   ", "not json"} {
		entries := s3cov_entries(
			s3cov_assistantCall("delegating", &llm.ToolCallData{ID: "d1", Name: "delegate"}),
			schema.NewTurn(schema.TurnToolResults, llm.ToolResult("d1", body, false)),
		)
		content, _, _ := renderOutline(entries, 0, len(entries)-1)
		if strings.Contains(content, "[status=") {
			t.Errorf("body %q rendered a lifecycle bracket:\n%s", body, content)
		}
	}
}

// A completed job that reports no transcript ref still gets a bracket, with an
// explicit placeholder in place of the ref.
func TestRenderOutlineLifecycleBracketMarksAMissingChildRef(t *testing.T) {
	t.Parallel()
	entries := s3cov_entries(
		s3cov_assistantCall("delegating", &llm.ToolCallData{ID: "d1", Name: "delegate"}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResult("d1", `{"job_id":"J9","status":"completed"}`, false)),
	)
	content, _, _ := renderOutline(entries, 0, len(entries)-1)
	if !strings.Contains(content, "delegate[status=completed child=(none)]") {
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

// A thinking part with no payload contributes no text and does not panic.
func TestTurnPlainTextSkipsAThinkingPartWithoutAPayload(t *testing.T) {
	t.Parallel()
	msg := llm.Assistant("visible")
	msg.Content = append(msg.Content, llm.ContentPart{Kind: llm.ContentThinking})
	if got := turnPlainText(schema.NewTurn(schema.TurnAssistant, msg)); got != "visible" {
		t.Fatalf("turnPlainText = %q, want only the text part", got)
	}
}
