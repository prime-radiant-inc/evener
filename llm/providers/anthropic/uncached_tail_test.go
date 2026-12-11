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

func TestBuildProtocolBody_SystemSplitAtLastWorkspaceMarker(t *testing.T) {
	t.Parallel()
	ttl := "5m"
	res := registry.Resolved{
		Instance: "anthropic",
		Protocol: registry.ProtocolAnthropic,
		ModelID:  "claude-sonnet-4-5",
		WireID:   "claude-sonnet-4-5",
		Caps:     registry.Caps{CacheTTL: &ttl},
	}

	for _, tc := range []struct {
		name           string
		system         string
		responseFormat *llm.ResponseFormat
		wantBlocks     int
		wantSplitAt    string
	}{
		{
			name:        "splits shared prefix from trailing workspace",
			system:      "base instructions\n<launch-context>\nAGENTS\n</launch-context>\n<workspace>\nDate: 2026-12-09\ncwd: /tmp/a\n</workspace>\n## Commit provenance\nCo-authored-by: x",
			wantBlocks:  2,
			wantSplitAt: "\n<workspace>\nDate: 2026-12-09\ncwd: /tmp/a\n</workspace>\n## Commit provenance\nCo-authored-by: x",
		},
		{
			name:        "decoy workspace inside AGENTS.md does not split early",
			system:      "base\n<launch-context>\n----- BEGIN AGENTS.md -----\nexample:\n<workspace>\ndecoy\n</workspace>\n----- END AGENTS.md -----\n</launch-context>\n<workspace>\nDate: 2026-12-09\n</workspace>\n",
			wantBlocks:  2,
			wantSplitAt: "\n<workspace>\nDate: 2026-12-09\n</workspace>\n",
		},
		{
			name:       "no workspace marker stays single block",
			system:     "plain instructions without workspace marker",
			wantBlocks: 1,
		},
		{
			name:       "leading newline workspace marker stays single block",
			system:     "\n<workspace>\nDate: 2026-12-09\n</workspace>\n",
			wantBlocks: 1,
		},
		{
			name:           "response format appends into second block",
			system:         "shared prefix\n<workspace>\nDate: 2026-12-09\n</workspace>",
			responseFormat: &llm.ResponseFormat{Type: "json"},
			wantBlocks:     2,
			wantSplitAt:    "\n<workspace>\nDate: 2026-12-09\n</workspace>\n\nOutput only valid JSON. Do not include any extra text.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := llm.Request{
				Model:          "claude-sonnet-4-5",
				Messages:       []llm.Message{llm.System(tc.system), llm.User("hi")},
				ResponseFormat: tc.responseFormat,
			}
			body, err := (&Protocol{}).BuildBody(llm.ShapeRequest(req, res), res)
			if err != nil {
				t.Fatalf("BuildBody: %v", err)
			}
			blocks, ok := body["system"].([]map[string]any)
			if !ok || len(blocks) != tc.wantBlocks {
				t.Fatalf("len(system) = %d (ok=%v), want %d; system=%#v", len(blocks), ok, tc.wantBlocks, body["system"])
			}
			cc0, ok := blocks[0]["cache_control"].(map[string]any)
			if !ok || cc0["type"] != "ephemeral" || cc0["ttl"] != "5m" {
				t.Fatalf("block[0] cache_control = %#v, want ephemeral 5m", blocks[0]["cache_control"])
			}
			wantFull := tc.system
			if tc.responseFormat != nil {
				wantFull, err = applyAnthropicResponseFormat(tc.system, tc.responseFormat)
				if err != nil {
					t.Fatalf("applyAnthropicResponseFormat: %v", err)
				}
			}
			if tc.wantBlocks == 1 {
				if got := blocks[0]["text"].(string); got != wantFull {
					t.Fatalf("block[0][text] = %q, want %q", got, wantFull)
				}
				return
			}
			t0, _ := blocks[0]["text"].(string)
			t1, _ := blocks[1]["text"].(string)
			if t0 == "" || t1 == "" {
				t.Fatalf("expected non-empty split blocks, got len(t0)=%d len(t1)=%d", len(t0), len(t1))
			}
			if t0+t1 != wantFull {
				t.Fatalf("t0+t1 != wantFull\n got: %q\nwant: %q", t0+t1, wantFull)
			}
			if t1 != tc.wantSplitAt {
				t.Fatalf("block[1][text] = %q, want %q", t1, tc.wantSplitAt)
			}
			if _, hasCC := blocks[1]["cache_control"]; hasCC {
				t.Fatalf("block[1] must not carry cache_control: %#v", blocks[1]["cache_control"])
			}
			if _, hasTopCC := body["cache_control"]; !hasTopCC {
				t.Fatalf("top-level cache_control must remain present to cover block[1] + messages")
			}
		})
	}
}

func assertNoCacheControlAnywhere(t *testing.T, path string, v any) {
	t.Helper()
	switch x := v.(type) {
	case map[string]any:
		if _, has := x["cache_control"]; has {
			t.Fatalf("unexpected cache_control at %s: %#v", path, x["cache_control"])
		}
		for k, child := range x {
			assertNoCacheControlAnywhere(t, path+"."+k, child)
		}
	case []map[string]any:
		for _, child := range x {
			assertNoCacheControlAnywhere(t, path+"[]", child)
		}
	case []any:
		for _, child := range x {
			assertNoCacheControlAnywhere(t, path+"[]", child)
		}
	}
}

func TestBuildProtocolBody_DisablePromptCacheStripsAllMarkers(t *testing.T) {
	t.Parallel()
	ttl := "1h"
	res := registry.Resolved{
		Instance: "anthropic",
		Protocol: registry.ProtocolAnthropic,
		ModelID:  "claude-sonnet-4-5",
		WireID:   "claude-sonnet-4-5",
		Caps:     registry.Caps{CacheTTL: &ttl},
	}

	for _, tc := range []struct {
		name string
		req  llm.Request
	}{
		{
			name: "with system workspace, tools, uncached tail, and provider option cache_control",
			req: llm.Request{
				Model: "claude-sonnet-4-5",
				Messages: []llm.Message{
					llm.System("shared\n<workspace>\ncwd: /a\n</workspace>"),
					llm.User("turn 1"),
					llm.Assistant("reply 1"),
					llm.User("turn 2"),
				},
				Tools:                []llm.ToolDefinition{{Name: "read_file", Parameters: map[string]any{"type": "object"}}},
				WebSearch:            true,
				UncachedTailMessages: 1,
				DisablePromptCache:   true,
				ProviderOptions: map[string]any{
					registry.ProtocolAnthropic: map[string]any{
						"cache_control": map[string]any{"type": "ephemeral"},
					},
				},
			},
		},
		{
			name: "without system or tools",
			req: llm.Request{
				Model:              "claude-haiku-4-5",
				Messages:           []llm.Message{llm.User("summarize this")},
				DisablePromptCache: true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			shaped := llm.ShapeRequest(tc.req, res)
			if !shaped.DisablePromptCache {
				t.Fatalf("ShapeRequest zeroed DisablePromptCache")
			}
			body, err := (&Protocol{}).BuildBody(shaped, res)
			if err != nil {
				t.Fatalf("BuildBody: %v", err)
			}
			assertNoCacheControlAnywhere(t, "body", body)
			if blocks, ok := body["system"].([]map[string]any); ok && len(blocks) != 1 {
				t.Fatalf("DisablePromptCache system should stay single block, got %d", len(blocks))
			}

			resWithBodyConst := res
			resWithBodyConst.Transport = registry.Transport{
				Body: map[string]any{"cache_control": map[string]any{"type": "ephemeral"}},
			}
			registry.ApplyBodyConstants(body, resWithBodyConst.Transport.Body)
			call := (&Protocol{}).completionCall("complete", "POST", "https://api.anthropic.com/v1/messages", body, shaped, resWithBodyConst)
			if err := call.FinalizeBody(context.Background(), body); err != nil {
				t.Fatalf("FinalizeBody: %v", err)
			}
			assertNoCacheControlAnywhere(t, "finalBody", body)
		})
	}
}
