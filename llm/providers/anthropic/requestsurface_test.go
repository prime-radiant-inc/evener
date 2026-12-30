package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// tool_choice mode "none" must drop the tools and emit no tool_choice at all.
func TestBuildBodyToolChoiceNoneDropsTools(t *testing.T) {
	t.Parallel()
	req := protoReq("")
	req.Tools = []llm.ToolDefinition{{Name: "f"}}
	req.ToolChoice = &llm.ToolChoice{Mode: "none"}
	body, err := (&Protocol{}).BuildBody(req, protoRes(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, has := body["tools"]; has {
		t.Fatalf("tool_choice none must drop the tools: %#v", body["tools"])
	}
	if _, has := body["tool_choice"]; has {
		t.Fatalf("tool_choice none must not emit a tool_choice: %#v", body["tool_choice"])
	}
}

func TestBuildBodyNamedToolChoiceRequiresName(t *testing.T) {
	t.Parallel()
	req := protoReq("")
	req.Tools = []llm.ToolDefinition{{Name: "f"}}
	req.ToolChoice = &llm.ToolChoice{Mode: "named"}
	_, err := (&Protocol{}).BuildBody(req, protoRes(nil))
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("named tool_choice without a name must be a configuration error, got %T %v", err, err)
	}
}

func TestApplyAnthropicResponseFormat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rf   *llm.ResponseFormat
	}{
		{"nil is a pass-through", nil},
		{"empty type is a pass-through", &llm.ResponseFormat{Type: ""}},
		{"text type is a pass-through", &llm.ResponseFormat{Type: "text"}},
		{"unknown type is a pass-through", &llm.ResponseFormat{Type: "yaml"}},
		{"json_schema without a schema is a pass-through", &llm.ResponseFormat{Type: "json_schema"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := applyAnthropicResponseFormat("sys prompt", tc.rf)
			if err != nil {
				t.Fatalf("applyAnthropicResponseFormat: %v", err)
			}
			if got != "sys prompt" {
				t.Fatalf("a pass-through format must leave the system prompt unchanged: %q", got)
			}
		})
	}

	t.Run("json appends the instruction", func(t *testing.T) {
		got, err := applyAnthropicResponseFormat("sys prompt", &llm.ResponseFormat{Type: "json"})
		if err != nil {
			t.Fatalf("applyAnthropicResponseFormat: %v", err)
		}
		if got == "sys prompt" {
			t.Fatal("the json format must augment the system prompt")
		}
		if !strings.Contains(got, "sys prompt") {
			t.Fatalf("the json format must preserve the caller system prompt: %q", got)
		}
	})

	t.Run("json_schema appends the instruction and the marshaled schema", func(t *testing.T) {
		got, err := applyAnthropicResponseFormat("sys prompt", &llm.ResponseFormat{
			Type:       "json_schema",
			JSONSchema: map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
		})
		if err != nil {
			t.Fatalf("applyAnthropicResponseFormat: %v", err)
		}
		if got == "sys prompt" {
			t.Fatal("the json_schema format must augment the system prompt")
		}
		if !strings.Contains(got, "sys prompt") {
			t.Fatalf("the json_schema format must preserve the caller system prompt: %q", got)
		}
		if !strings.Contains(got, `"type":"object"`) {
			t.Fatalf("the augmented prompt must embed the marshaled schema: %q", got)
		}
	})

	// A schema JSON cannot marshal (a channel value) must fail the build, not
	// silently drop the format.
	t.Run("unmarshalable schema fails the build", func(t *testing.T) {
		req := protoReq("")
		req.ResponseFormat = &llm.ResponseFormat{Type: "json_schema", JSONSchema: map[string]any{"ch": make(chan int)}}
		_, err := applyAnthropicResponseFormat("sys", req.ResponseFormat)
		if err == nil {
			t.Fatal("an unmarshalable schema must error")
		}
		if _, err := (&Protocol{}).BuildBody(req, protoRes(nil)); err == nil {
			t.Fatal("BuildBody must propagate the response-format error")
		}
	})
}

// beta_headers ride the HTTP header, never the request body: the ProviderOptions
// overlay must skip the key while still merging its siblings.
func TestBuildBodySkipsBetaHeadersKeyInBody(t *testing.T) {
	t.Parallel()
	req := protoReq("")
	req.ProviderOptions = map[string]any{registry.ProtocolAnthropic: map[string]any{
		"beta_headers": "context-1m-2025-08-07",
		"custom_key":   7,
	}}
	body, err := (&Protocol{}).BuildBody(req, protoRes(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, has := body["beta_headers"]; has {
		t.Fatalf("beta_headers must never land in the body: %#v", body["beta_headers"])
	}
	if body["custom_key"] != 7 {
		t.Fatalf("sibling provider options must still merge: %#v", body)
	}
}

// A provider_options.anthropic value that is not an object contributes no beta
// header and must not break the call.
func TestCompleteBetaHeaderFromNonObjectProviderOptions(t *testing.T) {
	t.Parallel()
	srv, got := protoServer(t, func(*http.Request) (int, string) { return 200, messagesJSON })
	res := protoLive(srv)
	res.Headers = nil // no ambient anthropic-beta from the resolved headers
	req := protoReq("")
	req.ProviderOptions = map[string]any{registry.ProtocolAnthropic: "not-an-object"}
	if _, err := (&Protocol{Client: srv.Client()}).Complete(context.Background(), req, res); err != nil {
		t.Fatal(err)
	}
	if got.header.Get("anthropic-beta") != "" {
		t.Fatalf("a non-object provider_options.anthropic must contribute no beta header: %v", got.header)
	}
}

// The thinking budget the completion contract reconciles can arrive as any
// JSON-decoded numeric shape; int64 and json.Number must both size the
// ContextBudgetError the same way.
func TestBuildBodyThinkingBudgetNumericTypes(t *testing.T) {
	t.Parallel()
	for name, budget := range map[string]any{
		"int64":       int64(2000),
		"json.Number": json.Number("2000"),
	} {
		t.Run(name, func(t *testing.T) {
			req := protoReq("")
			req.MaxTokens = new(100)
			req.ProviderOptions = map[string]any{registry.ProtocolAnthropic: map[string]any{
				"thinking": map[string]any{"type": "enabled", "budget_tokens": budget},
			}}
			_, err := (&Protocol{}).BuildBody(req, protoRes(nil))
			cbe, ok := errors.AsType[*llm.ContextBudgetError](err)
			if !ok {
				t.Fatalf("max_tokens below the thinking budget must fail as a ContextBudgetError, got %T %v", err, err)
			}
			if cbe.OutputTokens != 2001 || cbe.Maximum != 100 {
				t.Fatalf("ContextBudgetError = %+v, want required 2001 above the ceiling 100", cbe)
			}
		})
	}
}

func TestAnthropicImageBlockLocalAndRefusalArms(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	noExt := filepath.Join(dir, "shot")
	if err := os.WriteFile(noExt, []byte("\x89PNG\r\n\x1a\nbytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("extension-less local read defaults to image/png", func(t *testing.T) {
		block, err := anthropicImageBlock(llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{URL: noExt}})
		if err != nil {
			t.Fatal(err)
		}
		src := block["source"].(map[string]any)
		if src["media_type"] != "image/png" || src["type"] != "base64" {
			t.Fatalf("an extension that infers no media type must fall back to image/png: %#v", src)
		}
		if src["data"] != base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nbytes")) {
			t.Fatalf("the file's bytes must ride the source unchanged: %#v", src)
		}
	})

	var onePx bytes.Buffer
	if err := png.Encode(&onePx, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	t.Run("inline bytes with no media type keep the image/png default", func(t *testing.T) {
		block, err := anthropicImageBlock(llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{Data: onePx.Bytes()}})
		if err != nil {
			t.Fatal(err)
		}
		src := block["source"].(map[string]any)
		if src["media_type"] != "image/png" {
			t.Fatalf("media_type = %v, want image/png", src["media_type"])
		}
	})

	t.Run("undecodable bytes with an unaccepted media type refuse loudly", func(t *testing.T) {
		_, err := anthropicImageBlock(llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{
			Data: []byte("not-an-image"), MediaType: "image/bmp",
		}})
		cfgErr, ok := errors.AsType[*llm.ConfigurationError](err)
		if !ok {
			t.Fatalf("err = %T %v, want *llm.ConfigurationError", err, err)
		}
		if cfgErr.Cause == nil {
			t.Fatalf("the decoder's own error must ride the cause: %v", err)
		}
	})

	t.Run("image part with neither bytes nor a URL is dropped", func(t *testing.T) {
		block, err := anthropicImageBlock(llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{}})
		if err != nil || block != nil {
			t.Fatalf("empty image = (%#v, %v), want (nil, nil)", block, err)
		}
	})
}

func TestToAnthropicMessagesDroppedAndRefusedParts(t *testing.T) {
	t.Parallel()
	t.Run("document parts with no document or no payload are dropped", func(t *testing.T) {
		_, messages, err := toAnthropicMessages([]llm.Message{{
			Role: llm.RoleUser,
			Content: []llm.ContentPart{
				{Kind: llm.ContentDocument, Document: nil},
				{Kind: llm.ContentDocument, Document: &llm.DocumentData{}},
			},
		}}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) != 0 {
			t.Fatalf("messages = %#v, want none: every document part is undecodable and dropped", messages)
		}
	})

	t.Run("tool-result image outside the accepted set refuses loudly", func(t *testing.T) {
		_, _, err := toAnthropicMessages([]llm.Message{{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "c1", Content: "ok", ImageData: []byte("junk"), ImageMediaType: "image/bmp",
			}}},
		}}, false)
		if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
			t.Fatalf("a tool-result image that cannot be normalized must be a configuration error, got %T %v", err, err)
		}
	})
}

func TestToAnthropicMessages_SkipsGoogleInteractionThinking(t *testing.T) {
	t.Parallel()
	msgs := []llm.Message{
		llm.User("hi"),
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{
					Kind: llm.ContentThinking,
					Thinking: &llm.ThinkingData{
						GoogleInteraction: true,
						GoogleInstance:    "google",
						GoogleModel:       "gemini-4-neon",
						Text:              "google reasoning summary",
						Signature:         "sig_google",
						Summary:           []string{"google reasoning summary"},
					},
				},
				{
					Kind: llm.ContentThinking,
					Thinking: &llm.ThinkingData{
						Text:      "native anthropic reasoning",
						Signature: "sig_anthropic",
					},
				},
				{Kind: llm.ContentText, Text: "answer"},
			},
		},
	}

	_, out, err := toAnthropicMessages(msgs, false)
	if err != nil {
		t.Fatalf("toAnthropicMessages: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("messages = %d, want 2", len(out))
	}
	blocks, ok := out[1]["content"].([]map[string]any)
	if !ok {
		t.Fatalf("assistant content = %T, want []map[string]any", out[1]["content"])
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %#v, want 2 (native thinking + text; Google thinking skipped)", blocks)
	}
	if blocks[0]["type"] != "thinking" || blocks[0]["thinking"] != "native anthropic reasoning" || blocks[0]["signature"] != "sig_anthropic" {
		t.Fatalf("blocks[0] = %#v, want native anthropic thinking", blocks[0])
	}
	if blocks[1]["type"] != "text" || blocks[1]["text"] != "answer" {
		t.Fatalf("blocks[1] = %#v, want text 'answer'", blocks[1])
	}
}
