package contextmgr

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// communicateTurn builds an assistant turn carrying a single communicate
// tool call with an explicit end_turn flag and message, so the summarizer's
// per-turn extraction can be driven through its Agent Reply / Agent Status /
// empty-message arms deterministically.
func communicateTurn(endTurn bool, message string) schema.Turn {
	raw, _ := json.Marshal(map[string]any{"message": message, "end_turn": endTurn})
	return schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "communicate", Arguments: raw, Type: "function"}},
	}})
}

// digestRequest folds all but history's last turn and returns the resulting
// history with the digest the summarizer was sent.
func digestRequest(t *testing.T, history []schema.Turn) (result []schema.Turn, prompt string) {
	t.Helper()
	profile := testOpenAIProfileWithContextWindow(1_000_000)
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider: profile.ID(),
		Responder: func(req llm.Request) llm.Response {
			prompt = req.Messages[0].Text()
			return llm.Response{Model: req.Model, Message: llm.Assistant("## Progress\nhandoff summary body")}
		},
	})
	result, err := NewManager(profile, client, newAuxCaller(client)).summarizeFold(context.Background(), history, 1, "", nil)
	if err != nil {
		t.Fatalf("summarize: %v", err)
	}
	if len(result) == 0 || result[0].Kind != schema.TurnSummary {
		t.Fatalf("expected a leading SUMMARY turn, got %+v", result)
	}
	return result, prompt
}

// The summarizer reads what the agent told the user, both final replies and
// status updates, and a long tool result shortened in the middle. The turn after
// the fold is kept as it was.
func TestSummarizeSteeredDigestIncludesRepliesStatusAndToolOutputs(t *testing.T) {
	result, prompt := digestRequest(t, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("kick off the task")),
		communicateTurn(true, "REPLY_SENTINEL"),
		communicateTurn(false, "STATUS_SENTINEL"),
		communicateTurn(true, ""),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("t1", "shell", "RESULT_HEAD "+strings.Repeat("\u017c", 3000)+" RESULT_TAIL", false)),
		schema.NewTurn(schema.TurnUserInput, llm.User("most recent message")),
	})
	for _, want := range []string{"REPLY_SENTINEL", "STATUS_SENTINEL", "RESULT_HEAD", "RESULT_TAIL"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("digest lacks %s:\n%s", want, prompt)
		}
	}
	if n := strings.Count(prompt, "\u017c"); n == 0 || n >= 3000 {
		t.Errorf("digest carries %d of the tool result's 3000 filler runes, want a shortened copy", n)
	}
	if got := result[len(result)-1].Message.Text(); got != "most recent message" {
		t.Fatalf("recent turn not preserved: %q", got)
	}
}

// The digest stops at 80,000 characters however long the folded history is.
func TestSummarizeSteeredDigestCapsHistoryChars(t *testing.T) {
	const perTurn = 500
	history := make([]schema.Turn, 0, 320)
	for range 300 {
		history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("\u017c", perTurn/2))))
	}
	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("tail")))

	_, prompt := digestRequest(t, history)
	if n := 2 * strings.Count(prompt, "\u017c"); n > 80_000 || n < 40_000 {
		t.Fatalf("digest carries %d of the history's %d bytes, want it filled up to the 80,000-character cap", n, 300*perTurn)
	}
}

// A profile with neither an active nor a configured cheap model yields no
// summarization routes, so the summarizer reports the empty-model error rather
// than attempting a call.
func TestSummarizeSteeredWithoutRoutesReportsError(t *testing.T) {
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("older")),
		schema.NewTurn(schema.TurnUserInput, llm.User("recent")),
	}
	// A record with no model id: the degenerate profile that routes nowhere.
	profile := provider.FromResolved(registry.Resolved{Instance: "openai"}, nil)
	client := ctxmgr_scriptedClient("openai", "unused", nil)
	cm := NewManager(profile, client, newAuxCaller(client))

	if _, err := cm.summarizeFold(context.Background(), history, 1, "", nil); err == nil {
		t.Fatalf("expected an empty-model error")
	}
}

// TestSetCumulativeUsage pins the invariant that SetCumulativeUsage seeds the running
// total (used on restore to re-hydrate persisted per-session token counts),
// and a subsequent AddUsage accumulates on top of the seed rather than
// replacing it.
func TestSetCumulativeUsage(t *testing.T) {
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), nil, newAuxCaller(nil))

	cm.SetCumulativeUsage(llm.Usage{InputTokens: 10, OutputTokens: 20})
	got := cm.CumulativeUsage()
	if got.InputTokens != 10 || got.OutputTokens != 20 {
		t.Fatalf("CumulativeUsage after seed = %+v, want InputTokens=10 OutputTokens=20", got)
	}

	cm.AddUsage(llm.Usage{InputTokens: 5})
	got = cm.CumulativeUsage()
	if got.InputTokens != 15 {
		t.Fatalf("CumulativeUsage after AddUsage = %+v, want InputTokens=15 (seed 10 + added 5)", got)
	}
}
