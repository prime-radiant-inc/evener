package contextmgr

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Every model-facing truncation in this package cuts text at a byte cap. Each
// test below builds text whose cap lands inside a 3-byte rune ("世") and
// asserts the result is still valid UTF-8, so a cut never hands the model a
// torn rune.

// multibyteRun is n runes of a 3-byte character, optionally preceded by one
// ASCII byte so the cap can be made to land mid-rune for caps divisible by 3.
func multibyteRun(prefix string, n int) string {
	return prefix + strings.Repeat("世", n)
}

func TestTruncateKeepsRunesWhole(t *testing.T) {
	got := truncate(multibyteRun("", 10), 4)
	if !utf8.ValidString(got) {
		t.Fatalf("truncate split a rune: %q", got)
	}
}

func TestCheckpointShellCommandKeepsRunesWhole(t *testing.T) {
	args, _ := json.Marshal(map[string]string{"command": multibyteRun("a", 40)})
	history := []schema.Turn{{Kind: schema.TurnAssistant, Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			ID: "c1", Name: "shell", Arguments: args,
		}}},
	}}}
	data := collectCheckpointData(history, len(history), "")
	if len(data.lastShellResults) != 1 {
		t.Fatalf("expected one shell result, got %v", data.lastShellResults)
	}
	if got := data.lastShellResults[0]; !utf8.ValidString(got) || strings.Contains(got, `\x`) {
		t.Fatalf("checkpoint shell command split a rune: %q", got)
	}
}

func TestCheckpointWorkingNotesKeepRunesWhole(t *testing.T) {
	prefix := multibyteRun("a", 166) // 499 bytes; the 500-byte cap lands inside the next rune
	want := prefix + "..."
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant(multibyteRun("a", 200))},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}
	text := checkpoint(history, 1, nil, "communicate")[0].Message.Text()
	if !utf8.ValidString(text) {
		t.Fatalf("checkpoint text holds a torn rune")
	}
	notes := extractCheckpointWorkingNotes(text)
	if len(notes) != 1 {
		t.Fatalf("working notes = %d, want 1", len(notes))
	}
	if !utf8.ValidString(notes[0]) || notes[0] != want {
		t.Fatalf("working note = %d bytes (valid=%v), want %d-byte retained prefix plus %d-byte marker", len(notes[0]), utf8.ValidString(notes[0]), len(prefix), len("..."))
	}
	exact := strings.Repeat("a", 497) + "世" // 500 bytes exactly
	history[1] = schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant(exact)}
	text = checkpoint(history, 1, nil, "communicate")[0].Message.Text()
	notes = extractCheckpointWorkingNotes(text)
	if len(notes) != 1 || notes[0] != exact {
		t.Fatalf("exact-fit working note changed; got %d notes", len(notes))
	}
}

func TestSessionLogCheckpointOriginalPromptKeepsRunesWhole(t *testing.T) {
	sls := &SessionLogStrategy{log: mustNewSessionLog(t, filepath.Join(t.TempDir(), "utf8.log.jsonl"))}
	foldPrompt := func(prompt string) string {
		t.Helper()
		history := []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User(prompt)},
			{Kind: schema.TurnAssistant, Message: llm.Assistant("working")},
			{Kind: schema.TurnUserInput, Message: llm.User("recent")},
		}
		result := sls.sessionLogCheckpoint(history, 1)
		if len(result) != 2 || result[0].Kind != schema.TurnCheckpoint {
			t.Fatalf("checkpoint result kinds = %v, want a checkpoint then the recent turn", compactionKinds(result))
		}
		text := result[0].Message.Text()
		if !utf8.ValidString(text) {
			t.Fatalf("session-log checkpoint text holds a torn rune")
		}
		got, ok := extractFencedOriginalPrompt(text)
		if !ok {
			t.Fatalf("session-log checkpoint has no fenced original prompt")
		}
		return got
	}
	prefix := multibyteRun("a", 166) // 499 bytes; the 500-byte cap lands inside the next rune
	want := prefix + "..."
	got := foldPrompt(multibyteRun("a", 200))
	if !utf8.ValidString(got) || got != want {
		t.Fatalf("original prompt = %d bytes (valid=%v), want %d-byte retained prefix plus %d-byte marker", len(got), utf8.ValidString(got), len(prefix), len("..."))
	}
	exact := strings.Repeat("a", 497) + "世" // 500 bytes exactly
	if got := foldPrompt(exact); got != exact {
		t.Fatalf("exact-fit original prompt = %d bytes, want %d bytes unchanged", len(got), len(exact))
	}
}

func TestRenderHistoryForElicitTailKeepsRunesWhole(t *testing.T) {
	history := []schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User(multibyteRun("", 50))}}
	_, body := elicitEntry(history[0])
	// The oldest entry is cut from its body's head, so this budget starts the
	// kept tail 7 bytes into the body: inside its third rune.
	got := renderHistoryForElicit(history, len(body)-7)
	if !utf8.ValidString(got) {
		t.Fatalf("elicit history split a rune: %q", got)
	}
}

// summarizeFold caps user messages at 5000 bytes, tool results at 200 and
// assistant text at 500; each cap here lands mid-rune.
func TestSummarizeFoldCapsKeepRunesWhole(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("## Progress\nsummary")} },
	})
	client := llm.NewClient()
	client.Register(adapter)
	profile := testOpenAIProfileWithContextWindow(1_000_000)
	cm := NewManager(profile, client, newAuxCaller(client))

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(multibyteRun("", 2000))),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(multibyteRun("a", 400))),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("t1", "shell", multibyteRun("", 100), false)),
		schema.NewTurn(schema.TurnUserInput, llm.User("recent")),
	}
	if _, err := cm.summarizeFold(context.Background(), history, 1, "", nil); err != nil {
		t.Fatalf("summarize: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) == 0 {
		t.Fatal("no summarization request was sent")
	}
	for _, req := range reqs {
		for _, m := range req.Messages {
			if !utf8.ValidString(m.Text()) {
				t.Fatalf("summarization prompt holds a torn rune")
			}
		}
	}
}

// TestTruncate covers both branches of truncate.
func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate under limit = %q, want unchanged", got)
	}
	if got := truncate("abcdef", 3); got != "abc..." {
		t.Errorf("truncate over limit = %q, want %q", got, "abc...")
	}
}
