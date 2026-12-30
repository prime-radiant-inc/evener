package model

import (
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

func toolCallPart(name, args string) llm.ContentPart {
	return llm.ContentPart{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:        "call_1",
			Name:      name,
			Arguments: []byte(args),
		},
	}
}

func assertSalvagedCall(t *testing.T, block, name, fields string) {
	t.Helper()
	marker, body, ok := strings.Cut(block, "\n")
	if !ok || !strings.HasPrefix(marker, "[") || !strings.HasSuffix(marker, "]") || !strings.Contains(marker, name) || body != fields {
		t.Fatalf("salvaged block = %q, want marker for %q followed by %q", block, name, fields)
	}
}

func TestSalvageText_TruncatedToolCallArgs(t *testing.T) {
	t.Parallel()
	for _, tail := range []string{"", "\xf0\x9f"} {
		args := `{"path":"a.md","content":"# Plan\nlots of tex` + tail
		partial := responseWith(toolCallPart("write_file", args))
		assertSalvagedCall(t, SalvageText(partial), "write_file", "path: a.md\ncontent: # Plan\nlots of tex"+tail)
		if got := SalvagedContentBytes(partial); got != len(args) {
			t.Fatalf("salvaged bytes = %d, want %d", got, len(args))
		}
	}
}

func TestSalvageText_TextThenToolMarkerOrdering(t *testing.T) {
	t.Parallel()
	partial := responseWith(
		textPart("here's my plan: "),
		toolCallPart("write_file", `{"path":"a.md"}`),
	)

	text, block, ok := strings.Cut(SalvageText(partial), "\n\n")
	if !ok || text != "here's my plan: " {
		t.Fatalf("unexpected text before tool marker: %q", text)
	}
	assertSalvagedCall(t, block, "write_file", "path: a.md")
}

func TestSalvageText_ReasoningOnly_ReturnsEmpty(t *testing.T) {
	t.Parallel()
	partial := responseWith(thinkingPart("thinking hard about the plan"))

	if got := SalvageText(partial); got != "" {
		t.Fatalf("SalvageText() = %q, want empty (reasoning is never salvaged)", got)
	}
}

func TestSalvageText_ReasoningIgnoredAlongsideText(t *testing.T) {
	t.Parallel()
	partial := responseWith(
		thinkingPart("thinking hard about the plan"),
		textPart("here's my plan"),
	)

	if got := SalvageText(partial); got != "here's my plan" {
		t.Fatalf("SalvageText() = %q, want %q", got, "here's my plan")
	}
}

func TestSalvageText_Nil_ReturnsEmpty(t *testing.T) {
	t.Parallel()
	if got := SalvageText(nil); got != "" {
		t.Fatalf("SalvageText(nil) = %q, want empty", got)
	}
}

func TestSalvageText_MultipleToolCalls_EachGetsAMarker(t *testing.T) {
	t.Parallel()
	partial := responseWith(
		toolCallPart("write_file", `{"path":"a.md"}`),
		toolCallPart("write_file", `{"path":"b.md"}`),
	)

	blocks := strings.Split(SalvageText(partial), "\n\n")
	if len(blocks) != 2 {
		t.Fatalf("salvaged calls = %q, want two blocks", blocks)
	}
	assertSalvagedCall(t, blocks[0], "write_file", "path: a.md")
	assertSalvagedCall(t, blocks[1], "write_file", "path: b.md")
}
