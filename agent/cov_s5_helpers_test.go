package agent

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestS5Cov_SummarizeTaskPrompt(t *testing.T) {
	t.Parallel()
	if got := summarizeTaskPrompt(""); got != "(no description)" {
		t.Errorf("empty → %q, want (no description)", got)
	}
	if got := summarizeTaskPrompt("Fix the bug. Then rest."); got != "Fix the bug." {
		t.Errorf("sentence break → %q, want 'Fix the bug.'", got)
	}
	long := strings.Repeat("word ", 40) // >120 chars, no sentence terminator
	got := summarizeTaskPrompt(long)
	if !strings.HasSuffix(got, "...") || len(got) > 121 {
		t.Errorf("long prompt should be truncated with ellipsis, got %q (len %d)", got, len(got))
	}
	if got := summarizeTaskPrompt("short and sweet"); got != "short and sweet" {
		t.Errorf("short → %q", got)
	}
}

func TestS5Cov_ToolDefinitionHelpers(t *testing.T) {
	t.Parallel()
	defs := []llm.ToolDefinition{
		{Name: "a", Description: "does a"},
		{Name: "b"}, // no description
		{Name: "a"}, // duplicate
		{Name: ""},  // empty
	}
	names := toolNamesFromDefinitions(defs)
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Errorf("toolNamesFromDefinitions = %v, want [a b] (deduped, empty dropped)", names)
	}
	set := toolNameSetFromDefinitions(defs)
	if !set["a"] || !set["b"] || set[""] {
		t.Errorf("toolNameSetFromDefinitions = %v", set)
	}
}

func TestS5Cov_LiveModelFor(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{{ModelID: "gpt-5"}, {ModelID: "Claude-X"}}
	if _, ok := liveModelFor(models, ""); ok {
		t.Error("empty model should not match")
	}
	if row, ok := liveModelFor(models, "gpt-5"); !ok || row.ModelID != "gpt-5" {
		t.Errorf("exact match failed: %+v %v", row, ok)
	}
	if row, ok := liveModelFor(models, "claude-x"); !ok || row.ModelID != "Claude-X" {
		t.Errorf("case-insensitive match failed: %+v %v", row, ok)
	}
	if _, ok := liveModelFor(models, "unknown"); ok {
		t.Error("unknown model should not match")
	}
}

func TestLiveModelFor_PrefersExactIDBeforeWhitespaceNormalization(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{
		{ModelID: "gpt-5", WireID: "normalized"},
		{ModelID: "gpt-5 ", WireID: "exact"},
	}

	row, ok := liveModelFor(models, "gpt-5 ")
	if !ok || row.WireID != "exact" {
		t.Fatalf("liveModelFor exact match = (%+v, %v), want exact raw ID", row, ok)
	}
}

func TestS5Cov_ResolveLiveModelProfile_NilGuards(t *testing.T) {
	t.Parallel()
	if got := resolveLiveModelProfile(context.TODO(), nil, nil); got != nil {
		t.Error("nil client+profile should return the (nil) profile")
	}
}

func TestSummarizeTaskPromptKeepsRunesWhole(t *testing.T) {
	t.Parallel()
	got := summarizeTaskPrompt("a" + strings.Repeat("世", 100))
	if !utf8.ValidString(got) {
		t.Fatalf("summarizeTaskPrompt split a rune: %q", got)
	}
}
