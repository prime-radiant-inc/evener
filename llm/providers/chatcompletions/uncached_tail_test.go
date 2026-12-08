package chatcompletions

import (
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestBuildBody_AnthropicCacheControlStopsBeforeUncachedTail(t *testing.T) {
	t.Parallel()
	ccMode := "anthropic"
	ttl := "5m"
	res := resolved(func(c *registry.Caps) {
		c.CacheControl = &ccMode
		c.CacheTTL = &ttl
	})

	req := llm.Request{
		Model: "m",
		Messages: []llm.Message{
			llm.System("sys"),
			llm.User("run checks"),
			{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "shell", Arguments: []byte(`{}`)}},
				},
			},
			llm.ToolResultNamed("c1", "shell", "durable small output", false),
			llm.ToolResultNamed("c2", "shell", "large uncached preview", false),
		},
		UncachedTailMessages: 1,
	}

	body := build(t, req, res)
	msgs, ok := body["messages"].([]map[string]any)
	if !ok || len(msgs) != 5 {
		t.Fatalf("messages = %#v, want 5 wire messages", body["messages"])
	}

	// msgs[3] is durable tool c1 (must carry cache_control on its content part);
	// msgs[4] is uncached tool c2 (must remain unmarked).
	durableParts, ok := msgs[3]["content"].([]map[string]any)
	if !ok || len(durableParts) != 1 {
		t.Fatalf("durable tool message content = %#v, want 1 marked part", msgs[3]["content"])
	}
	cc, ok := durableParts[0]["cache_control"].(map[string]any)
	if !ok || cc["type"] != "ephemeral" || cc["ttl"] != "5m" {
		t.Fatalf("durable tool message missing cache_control: %#v", durableParts[0])
	}
	if _, markedTail := msgs[4]["content"].([]map[string]any); markedTail {
		t.Fatalf("uncached tail tool message must not be promoted/marked with cache_control: %#v", msgs[4])
	}
}
