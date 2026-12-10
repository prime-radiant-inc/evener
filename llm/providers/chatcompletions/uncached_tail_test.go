package chatcompletions

import (
	"encoding/base64"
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

func TestBuildBody_AnthropicCacheControlWithToolImageBeforeUncachedTail(t *testing.T) {
	t.Parallel()
	ccMode := "anthropic"
	ttl := "5m"
	oneByOnePNG, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	res := resolved(func(c *registry.Caps) {
		c.CacheControl = &ccMode
		c.CacheTTL = &ttl
	})

	req := llm.Request{
		Model: "m",
		Messages: []llm.Message{
			llm.System("sys"),
			llm.User("inspect image and log"),
			{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: []byte(`{}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "shell", Arguments: []byte(`{}`)}},
				},
			},
			{
				Role:       llm.RoleTool,
				ToolCallID: "c1",
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID:     "c1",
						Name:           "read_file",
						Content:        "[image: a.png]",
						ImageData:      oneByOnePNG,
						ImageMediaType: "image/png",
					},
				}},
			},
			llm.ToolResultNamed("c2", "shell", "large uncached preview", false),
		},
		UncachedTailMessages: 1,
	}

	body, err := buildBody(req, res, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	msgs, ok := body["messages"].([]map[string]any)
	if !ok || len(msgs) != 6 {
		t.Fatalf("messages = %#v, want 6 wire messages (including deferred user image flush)", body["messages"])
	}

	// msgs[3] is durable tool c1; msgs[4] is uncached tool c2; msgs[5] is flushed user image.
	if _, markedPreview := msgs[4]["content"].([]map[string]any); markedPreview {
		t.Fatalf("msgs[4] uncached preview c2 must NOT receive cache_control: %#v", msgs[4])
	}
	durableParts, ok := msgs[3]["content"].([]map[string]any)
	if !ok || len(durableParts) != 1 {
		t.Fatalf("msgs[3] durable tool c1 not marked: %#v", msgs[3])
	}
}

func TestBuildBody_DisablePromptCacheOmitsAnthropicCacheControl(t *testing.T) {
	t.Parallel()
	ccMode := "anthropic"
	ttl := "5m"
	res := resolved(func(c *registry.Caps) {
		c.CacheControl = &ccMode
		c.CacheTTL = &ttl
	})
	req := llm.Request{
		Model:              "anthropic/claude-opus-5",
		Messages:           []llm.Message{llm.System("sys"), llm.User("summarize this")},
		DisablePromptCache: true,
	}

	body := build(t, req, res)
	if _, hasTop := body["cache_control"]; hasTop {
		t.Fatalf("top-level cache_control must be omitted when DisablePromptCache is true: %#v", body["cache_control"])
	}
	msgs, ok := body["messages"].([]map[string]any)
	if !ok {
		t.Fatalf("messages = %#v, want []map[string]any", body["messages"])
	}
	for i, msg := range msgs {
		parts, ok := msg["content"].([]map[string]any)
		if !ok {
			continue
		}
		for _, part := range parts {
			if _, hasCC := part["cache_control"]; hasCC {
				t.Fatalf("messages[%d] part unexpectedly carries cache_control: %#v", i, part)
			}
		}
	}
}
