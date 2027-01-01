package replay

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestToolOutputFold_ExpandHistoryReplayRespectsConsumptionBoundary(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
				},
			},
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					{
						Kind: llm.ContentToolResult,
						ToolResult: &llm.ToolResultData{
							ToolCallID: "tc1",
							Name:       "shell",
							Content:    "COMPACT_DIGEST_BODY",
						},
					},
				},
			},
		},
	}

	previews := map[string]string{"tc1": "FULL_PREVIEW_BODY"}
	beforeMsgs, uncachedBefore := OverlayPendingToolPreviewsMessages(Expand(turns, Scope{}), turns, previews)
	if uncachedBefore != 1 {
		t.Fatalf("unconsumed uncachedBefore = %d, want 1", uncachedBefore)
	}
	if got := beforeMsgs[len(beforeMsgs)-1].Content[0].ToolResult.Content; got != "FULL_PREVIEW_BODY" {
		t.Fatalf("unconsumed replay content = %v, want FULL_PREVIEW_BODY", got)
	}

	consumedTurns := append(append([]schema.Turn(nil), turns...), schema.Turn{
		Kind:          schema.TurnAssistant,
		AcceptedReply: true,
		Message:       llm.Assistant("inspected"),
	})
	afterMsgs, uncachedAfter := OverlayPendingToolPreviewsMessages(Expand(consumedTurns, Scope{}), consumedTurns, previews)
	if uncachedAfter != 0 {
		t.Fatalf("consumed uncachedAfter = %d, want 0", uncachedAfter)
	}
	if got := afterMsgs[2].Content[0].ToolResult.Content; got != "COMPACT_DIGEST_BODY" {
		t.Fatalf("consumed replay content = %v, want COMPACT_DIGEST_BODY", got)
	}

	// Non-accepted assistant text (e.g. Anthropic pause_turn or unaccepted draft) must NOT fold.
	pausedTurns := append(append([]schema.Turn(nil), turns...), schema.Turn{
		Kind:          schema.TurnAssistant,
		AcceptedReply: false,
		Message:       llm.Assistant("partial pause_turn prose"),
	})
	pausedMsgs, uncachedPaused := OverlayPendingToolPreviewsMessages(Expand(pausedTurns, Scope{}), pausedTurns, previews)
	if uncachedPaused != 2 {
		t.Fatalf("paused uncachedPaused = %d, want 2 (tool + partial assistant)", uncachedPaused)
	}
	if got := pausedMsgs[2].Content[0].ToolResult.Content; got != "FULL_PREVIEW_BODY" {
		t.Fatalf("pause_turn / unaccepted text prematurely folded preview to %v", got)
	}
}

func TestOverlayPendingToolPreviewsMessagesPreservesInputMessagesAndTurns(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
		}}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("tc1", "shell", "COMPACT_DIGEST_BODY", false)},
	}
	msgs := Expand(turns, Scope{})
	originalResult := msgs[2].Content[0].ToolResult
	originalTurnResult := turns[2].Message.Content[0].ToolResult
	previews := map[string]string{"tc1": "FULL_PREVIEW_BODY"}

	out, uncached := OverlayPendingToolPreviewsMessages(msgs, turns, previews)
	if uncached != 1 {
		t.Fatalf("uncached = %d, want 1", uncached)
	}
	if got := out[2].Content[0].ToolResult.Content; got != "FULL_PREVIEW_BODY" {
		t.Fatalf("overlaid content = %v, want FULL_PREVIEW_BODY", got)
	}
	if msgs[2].Content[0].ToolResult != originalResult || originalResult.Content != "COMPACT_DIGEST_BODY" {
		t.Fatalf("overlay mutated input message content to %v", originalResult.Content)
	}
	if turns[2].Message.Content[0].ToolResult != originalTurnResult || originalTurnResult.Content != "COMPACT_DIGEST_BODY" {
		t.Fatalf("overlay mutated input turn content to %v", originalTurnResult.Content)
	}
	if _, ok := previews["tc1"]; !ok || len(previews) != 1 {
		t.Fatalf("overlay mutated previews map: %v", previews)
	}
}

func TestOverlayPendingToolPreviewsMessagesSkipsIneligibleResults(t *testing.T) {
	t.Parallel()
	withImage := llm.ToolResultNamed("tc1", "web_search", "COMPACT_DIGEST_BODY", false)
	withImage.Content[0].ToolResult.ImageData = []byte{1}

	cases := []struct {
		name     string
		turns    []schema.Turn
		previews map[string]string
	}{
		{
			name: "error result",
			turns: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
				}}},
				{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("tc1", "shell", "COMPACT_DIGEST_BODY", true)},
			},
			previews: map[string]string{"tc1": "FULL_PREVIEW_BODY"},
		},
		{
			name: "web_search result",
			turns: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "web_search", Arguments: []byte(`{}`)}},
				}}},
				{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("tc1", "web_search", "COMPACT_DIGEST_BODY", false)},
			},
			previews: map[string]string{"tc1": "FULL_PREVIEW_BODY"},
		},
		{
			name: "image result",
			turns: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
				}}},
				{Kind: schema.TurnToolResults, Message: withImage},
			},
			previews: map[string]string{"tc1": "FULL_PREVIEW_BODY"},
		},
		{
			name: "omitted web_search marker",
			turns: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
				}}},
				{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("tc1", "shell", OmittedWebSearchToolOutputText, false)},
			},
			previews: map[string]string{"tc1": "FULL_PREVIEW_BODY"},
		},
		{
			name: "empty preview",
			turns: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
				}}},
				{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("tc1", "shell", "COMPACT_DIGEST_BODY", false)},
			},
			previews: map[string]string{"tc1": ""},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msgs := Expand(tc.turns, Scope{})
			out, uncached := OverlayPendingToolPreviewsMessages(msgs, tc.turns, tc.previews)
			if uncached != 0 {
				t.Fatalf("uncached = %d, want 0", uncached)
			}
			for i := range out {
				for _, p := range out[i].Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Content == "FULL_PREVIEW_BODY" {
						t.Fatalf("message %d overlaid an ineligible result", i)
					}
				}
			}
		})
	}
}
