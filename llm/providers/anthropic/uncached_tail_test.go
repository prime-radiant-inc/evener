package anthropic

import (
	"context"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestBuildProtocolBody_UncachedTailPlacesCacheControlBeforeTail(t *testing.T) {
	t.Parallel()
	ttl := "5m"
	res := registry.Resolved{
		Instance: "anthropic",
		Protocol: registry.ProtocolAnthropic,
		ModelID:  "claude-sonnet-4-5",
		WireID:   "claude-sonnet-4-5",
		Caps:     registry.Caps{CacheTTL: &ttl},
	}
	req := llm.Request{
		Model: "claude-sonnet-4-5",
		Messages: []llm.Message{
			llm.System("sys"),
			llm.User("inspect output"),
			{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "plan", Signature: "sig_1"}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{"command":"ls"}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "shell", Arguments: []byte(`{"command":"cat big"}`)}},
				},
			},
			llm.ToolResultNamed("c1", "shell", "durable small output", false),
			llm.ToolResultNamed("c2", "shell", "large one-turn uncached preview", false),
		},
		UncachedTailMessages: 1,
	}

	body, err := buildProtocolBodyForOperation(req, res, false)
	if err != nil {
		t.Fatalf("buildProtocolBodyForOperation: %v", err)
	}
	if _, hasTopLevel := body["cache_control"]; hasTopLevel {
		t.Fatalf("top-level cache_control must be omitted when UncachedTailMessages > 0: %#v", body["cache_control"])
	}

	msgs, ok := body["messages"].([]map[string]any)
	if !ok || len(msgs) != 3 {
		t.Fatalf("messages = %#v, want 3 merged anthropic messages", body["messages"])
	}
	// msgs[2] merges the two tool_result blocks into one role="user" message:
	// block 0 is durable c1 (must carry cache_control), block 1 is uncached c2 (must not).
	toolBlocks, ok := msgs[2]["content"].([]map[string]any)
	if !ok || len(toolBlocks) != 2 {
		t.Fatalf("tool user content = %#v, want 2 tool_result blocks", msgs[2]["content"])
	}
	cc0, ok := toolBlocks[0]["cache_control"].(map[string]any)
	if !ok || cc0["type"] != "ephemeral" || cc0["ttl"] != "5m" {
		t.Fatalf("durable prefix end block missing cache_control: %#v", toolBlocks[0])
	}
	if _, hasTailCC := toolBlocks[1]["cache_control"]; hasTailCC {
		t.Fatalf("uncached tail block must not carry cache_control: %#v", toolBlocks[1])
	}

	// Even if Transport.Body pins top-level cache_control, FinalizeBody strips it on uncached-tail requests.
	resWithBodyConst := res
	resWithBodyConst.Transport = registry.Transport{
		Body: map[string]any{"cache_control": map[string]any{"type": "ephemeral"}},
	}
	registry.ApplyBodyConstants(body, resWithBodyConst.Transport.Body)
	call := (&Protocol{}).completionCall("complete", "POST", "https://api.anthropic.com/v1/messages", body, req, resWithBodyConst)
	if err := call.FinalizeBody(context.Background(), body); err != nil {
		t.Fatalf("FinalizeBody: %v", err)
	}
	if _, hasTopLevel := body["cache_control"]; hasTopLevel {
		t.Fatalf("Finalized body retained Transport.Body cache_control on uncached-tail request: %#v", body["cache_control"])
	}
}
