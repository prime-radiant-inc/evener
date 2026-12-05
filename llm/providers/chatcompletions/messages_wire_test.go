package chatcompletions

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// TestToChatMessages_ThinkingAsTextReasoningOnly pins the ThinkingAsText arm
// for an assistant turn that thought but never answered: the reasoning becomes
// the message content and no reasoning field is set.
func TestToChatMessages_ThinkingAsTextReasoningOnly(t *testing.T) {
	t.Parallel()
	turn := []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "just thinking"}},
	}}}
	out, err := toChatMessages(turn, registry.Caps{ThinkingAsText: new(true), Fields: registry.Baseline(registry.ProtocolOpenAIChat)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0]["content"] != "just thinking" {
		t.Fatalf("content = %v, want the reasoning alone", out[0]["content"])
	}
	for _, field := range []string{"reasoning", "reasoning_content", "reasoning_details"} {
		if v, has := out[0][field]; has && v != nil {
			t.Fatalf("%s = %v, want none when thinking rides as text", field, v)
		}
	}
}

// TestToChatMessages_AssistantTextWithToolCall pins that an assistant turn
// carrying both text and tool calls keeps its text on the wire beside the
// calls, instead of dropping it.
func TestToChatMessages_AssistantTextWithToolCall(t *testing.T) {
	t.Parallel()
	turn := []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "let me check"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "f", Arguments: json.RawMessage(`{"a":1}`)}},
	}}}
	out, err := toChatMessages(turn, registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0]["content"] != "let me check" {
		t.Fatalf("content = %v, want the text kept beside tool_calls", out[0]["content"])
	}
	if calls, _ := out[0]["tool_calls"].([]map[string]any); len(calls) != 1 {
		t.Fatalf("tool_calls = %v", out[0]["tool_calls"])
	}
}

// TestToChatMessages_ToolCallThoughtSignature preserves Gemini's opaque
// continuation token in the OpenAI-compatible escape hatch used by shisa.
func TestToChatMessages_ToolCallThoughtSignature(t *testing.T) {
	t.Parallel()
	turn := []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			ID: "call_gemini", Name: "read_file", Arguments: json.RawMessage(`{"path":"x"}`), ThoughtSignature: "sig-1",
		}},
	}}}
	out, err := toChatMessages(turn, registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}, false)
	if err != nil {
		t.Fatal(err)
	}
	calls := out[0]["tool_calls"].([]map[string]any)
	if len(calls) != 1 {
		t.Fatalf("tool_calls = %#v", calls)
	}
	extra := calls[0]["extra_content"].(map[string]any)
	google := extra["google"].(map[string]any)
	if google["thought_signature"] != "sig-1" {
		t.Fatalf("extra_content = %#v, want the Gemini thought signature", extra)
	}

	turn[0].Content[0].ToolCall.ThoughtSignature = ""
	out, err = toChatMessages(turn, registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}, false)
	if err != nil {
		t.Fatal(err)
	}
	calls = out[0]["tool_calls"].([]map[string]any)
	if _, ok := calls[0]["extra_content"]; ok {
		t.Fatalf("unsigned tool call must not emit provider metadata: %#v", calls[0])
	}
}

// TestToChatMessages_ToolResultNonStringContent pins the non-string arm of
// the tool-result content switch: any non-string value reaches the wire as
// its JSON encoding.
func TestToChatMessages_ToolResultNonStringContent(t *testing.T) {
	t.Parallel()
	turn := []llm.Message{{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Content: map[string]any{"rows": 2}}},
	}}}
	out, err := toChatMessages(turn, registry.Caps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0]["content"] != `{"rows":2}` || out[0]["tool_call_id"] != "c1" {
		t.Fatalf("tool message = %v", out[0])
	}
}

// TestToChatMessages_TextPartsJoinWithNewline pins the text-join separator:
// two text parts in one message become one newline-separated string, and two
// thinking parts join the same way on the reasoning field.
func TestToChatMessages_TextPartsJoinWithNewline(t *testing.T) {
	t.Parallel()
	twoText := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "line one"},
		{Kind: llm.ContentText, Text: "line two"},
	}}}
	out, err := toChatMessages(twoText, registry.Caps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0]["content"] != "line one\nline two" {
		t.Fatalf("content = %q, want the parts joined by a newline", out[0]["content"])
	}

	twoThinking := []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "step one"}},
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "step two"}},
	}}}
	out, err = toChatMessages(twoThinking, registry.Caps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0]["reasoning_content"] != "step one\nstep two" {
		t.Fatalf("reasoning_content = %q, want the parts joined by a newline", out[0]["reasoning_content"])
	}
}

// TestToChatMessages_ImagePartShapes pins the multimodal image walk: a nil
// image part is skipped, inline bytes with no claimed media type derive their
// png type from the bytes, and an image part with neither URL nor data is
// dropped.
func TestToChatMessages_ImagePartShapes(t *testing.T) {
	t.Parallel()
	png := testPNG(t)
	msg := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "look"},
		{Kind: llm.ContentImage, Image: nil},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: png}},
		{Kind: llm.ContentImage, Image: &llm.ImageData{}},
	}}}
	out, err := toChatMessages(msg, registry.Caps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := out[0]["content"].([]map[string]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v, want text plus one image part only", out[0]["content"])
	}
	if parts[0]["type"] != "text" {
		t.Fatalf("parts[0] = %v, want the text part first", parts[0])
	}
	imageURL, _ := parts[1]["image_url"].(map[string]any)
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	if parts[1]["type"] != "image_url" || imageURL["url"] != wantURL {
		t.Fatalf("image part = %v, want a png data URI derived from the bytes", parts[1])
	}
}

// TestRequestWithoutToolResultImagesPrivateCopy pins the strip the builder
// applies on rows without multimodal tool results: the image fields are
// removed from a private copy — the caller's request keeps its bytes, the
// non-matching parts pass through untouched, and later messages can carry the
// image-bearing result without the earlier scan short-circuiting.
func TestRequestWithoutToolResultImagesPrivateCopy(t *testing.T) {
	t.Parallel()
	req := llm.Request{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "run"}}},
		{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "note"},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				ToolCallID: "c1", Content: "shot",
				ImageData:      []byte("fake-bytes"),
				ImageMediaType: "image/png",
			}},
		}},
	}}
	stripped := requestWithoutToolResultImages(req)

	if got := req.Messages[1].Content[1].ToolResult; len(got.ImageData) == 0 || got.ImageMediaType != "image/png" {
		t.Fatalf("the caller's request was mutated: %+v", got)
	}
	toolContent := stripped.Messages[1].Content
	if toolContent[0].Text != "note" {
		t.Fatalf("the non-matching part must pass through: %+v", toolContent[0])
	}
	strippedResult := toolContent[1].ToolResult
	if len(strippedResult.ImageData) != 0 || strippedResult.ImageMediaType != "" || strippedResult.Content != "shot" {
		t.Fatalf("stripped result = %+v, want the image fields removed and the content kept", strippedResult)
	}
	if stripped.Messages[0].Content[0].Text != "run" {
		t.Fatalf("earlier messages must pass through: %+v", stripped.Messages[0])
	}

	// The copy is deep enough that mutating the stripped content cannot be
	// observed in the caller's request.
	stripped.Messages[1].Content[0].Text = "mutated"
	if req.Messages[1].Content[0].Text != "note" {
		t.Fatal("the stripped request shares the caller's content slice")
	}
}

// TestBuildBody_CacheControlMarksMultimodalContent pins the parts-array arm
// of the cache-control marker: a multimodal user message gets its marker on
// the last text part of the content array, not by promoting a string.
func TestBuildBody_CacheControlMarksMultimodalContent(t *testing.T) {
	t.Parallel()
	req := llm.Request{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "look"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.invalid/i.png"}},
		}},
	}}
	body := build(t, req, resolved(func(c *registry.Caps) { c.CacheControl = new("anthropic") }))
	msgs := body["messages"].([]map[string]any)
	content, ok := msgs[0]["content"].([]map[string]any)
	if !ok || len(content) != 2 {
		t.Fatalf("content = %#v, want the multimodal parts array", msgs[0]["content"])
	}
	marker, _ := content[0]["cache_control"].(map[string]any)
	if content[0]["type"] != "text" || marker == nil || marker["type"] != "ephemeral" {
		t.Fatalf("text part = %v, want the ephemeral marker on it", content[0])
	}
	if _, has := content[1]["cache_control"]; has {
		t.Fatalf("image part must not carry the marker: %v", content[1])
	}
	if !strings.HasPrefix(content[1]["image_url"].(map[string]any)["url"].(string), "https://example.invalid/i.png") {
		t.Fatalf("image part = %v", content[1])
	}
}

// TestToChatMessages_ToolResultImagesFollowUpUserMessage pins native raster
// tool-result image delivery on Chat Completions: tool messages stay pure
// role:"tool" and their raster images follow in one role:"user" image_url
// message, respecting AssistantAfterToolResult, BMP->PNG normalization, and
// keeping PDFs out of the image path.
func TestToChatMessages_ToolResultImagesFollowUpUserMessage(t *testing.T) {
	t.Parallel()
	png := testPNG(t)
	bmpBytes := testBMP(t)

	t.Run("single tool result image", func(t *testing.T) {
		t.Parallel()
		msgs := []llm.Message{
			{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"a.png"}`)}},
			}},
			{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c1", Name: "read_file", Content: "[image: a.png]",
					ImageData: png, ImageMediaType: "image/png",
				}},
			}},
		}
		out, err := toChatMessages(msgs, registry.Caps{}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 3 {
			t.Fatalf("got %d messages, want 3 (assistant, tool, user): %#v", len(out), out)
		}
		if out[1]["role"] != "tool" || out[1]["tool_call_id"] != "c1" || out[1]["content"] != "[image: a.png]" {
			t.Fatalf("tool msg = %#v", out[1])
		}
		if out[2]["role"] != "user" {
			t.Fatalf("follow-up role = %v, want user", out[2]["role"])
		}
		parts, ok := out[2]["content"].([]map[string]any)
		if !ok || len(parts) != 1 || parts[0]["type"] != "image_url" {
			t.Fatalf("follow-up content = %#v, want one image_url part", out[2]["content"])
		}
		wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
		if gotURL := parts[0]["image_url"].(map[string]any)["url"]; gotURL != wantURL {
			t.Fatalf("image_url = %v, want %v", gotURL, wantURL)
		}
	})

	t.Run("multiple tool results in one turn and consecutive tool messages", func(t *testing.T) {
		t.Parallel()
		msgs := []llm.Message{
			{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c1", Name: "read_file", Content: "[image: a.png]",
					ImageData: png, ImageMediaType: "image/png",
				}},
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c2", Name: "read_file", Content: "[image: b.bmp]",
					ImageData: bmpBytes, ImageMediaType: "image/bmp",
				}},
			}},
			{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c3", Name: "read_file", Content: "[document: doc.pdf]",
					ImageData: []byte("%PDF-1.4"), ImageMediaType: "application/pdf",
				}},
			}},
			{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "follow up"}}},
		}
		out, err := toChatMessages(msgs, registry.Caps{}, false)
		if err != nil {
			t.Fatal(err)
		}
		// Expect: tool(c1), tool(c2), tool(c3), user([png, normalized-bmp-as-png]), user("follow up")
		if len(out) != 5 {
			t.Fatalf("got %d messages, want 5: %#v", len(out), out)
		}
		for i := range 3 {
			if out[i]["role"] != "tool" {
				t.Fatalf("out[%d] role = %v, want tool", i, out[i]["role"])
			}
		}
		if out[3]["role"] != "user" {
			t.Fatalf("out[3] role = %v, want user carrying images", out[3]["role"])
		}
		parts, ok := out[3]["content"].([]map[string]any)
		if !ok || len(parts) != 2 {
			t.Fatalf("image follow-up content = %#v, want 2 raster image_url parts (PDF excluded)", out[3]["content"])
		}
		for i, p := range parts {
			url := p["image_url"].(map[string]any)["url"].(string)
			if p["type"] != "image_url" || !strings.HasPrefix(url, "data:image/png;base64,") {
				t.Fatalf("parts[%d] = %#v, want png data URI", i, p)
			}
		}
		if out[4]["role"] != "user" || out[4]["content"] != "follow up" {
			t.Fatalf("out[4] = %#v, want trailing user message", out[4])
		}
	})

	t.Run("AssistantAfterToolResult inserts empty assistant before image user message", func(t *testing.T) {
		t.Parallel()
		msgs := []llm.Message{
			{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c1", Name: "read_file", Content: "[image: a.png]",
					ImageData: png, ImageMediaType: "image/png",
				}},
			}},
		}
		out, err := toChatMessages(msgs, registry.Caps{AssistantAfterToolResult: new(true)}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 3 {
			t.Fatalf("got %d messages, want 3 (tool, assistant, user): %#v", len(out), out)
		}
		if out[0]["role"] != "tool" || out[1]["role"] != "assistant" || out[1]["content"] != "" || out[2]["role"] != "user" {
			t.Fatalf("messages = %#v, want tool -> empty assistant -> user", out)
		}
	})

	t.Run("buildBody strips tool-result images for text-only target and keeps for vision or unknown", func(t *testing.T) {
		t.Parallel()
		req := llm.Request{Model: "m", Messages: []llm.Message{
			{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c1", Name: "read_file", Content: "[image: a.png]",
					ImageData: png, ImageMediaType: "image/png",
				}},
			}},
		}}

		textOnly := build(t, req, resolved(func(c *registry.Caps) { c.InputModalities = []string{"text"} }))
		textMsgs := textOnly["messages"].([]map[string]any)
		if len(textMsgs) != 1 || textMsgs[0]["role"] != "tool" {
			t.Fatalf("text-only messages = %#v, want only the tool message", textMsgs)
		}

		vision := build(t, req, resolved(func(c *registry.Caps) { c.InputModalities = []string{"text", "image"} }))
		visionMsgs := vision["messages"].([]map[string]any)
		if len(visionMsgs) != 2 || visionMsgs[1]["role"] != "user" {
			t.Fatalf("vision messages = %#v, want tool + user image_url message", visionMsgs)
		}
		if !finalBodyHasImagePart(vision) {
			t.Fatal("vision body must be recognized by image recovery as carrying an image_url part")
		}

		unknown := build(t, req, resolved(nil))
		unknownMsgs := unknown["messages"].([]map[string]any)
		if len(unknownMsgs) != 2 || unknownMsgs[1]["role"] != "user" {
			t.Fatalf("unknown-modality messages = %#v, want tool + user image_url message", unknownMsgs)
		}
	})

	t.Run("unencodable retained tool-result raster is omitted while sibling images and user refusal stay intact", func(t *testing.T) {
		t.Parallel()
		// Minimal 54-byte BMP header declaring a 5000x4000 (20 MP > 16 MP budget)
		// canvas, matching a retained oversized pre-upgrade tool-result raster.
		oversizedBMP := make([]byte, 54)
		oversizedBMP[0], oversizedBMP[1] = 'B', 'M'
		oversizedBMP[2] = 54 // file size
		oversizedBMP[10] = 54
		oversizedBMP[14] = 40 // BITMAPINFOHEADER size
		// Width = 5000 (0x1388) little-endian at offset 18
		oversizedBMP[18], oversizedBMP[19] = 0x88, 0x13
		// Height = 4000 (0x0FA0) little-endian at offset 22
		oversizedBMP[22], oversizedBMP[23] = 0xA0, 0x0F
		oversizedBMP[26] = 1  // planes
		oversizedBMP[28] = 24 // bpp

		msgs := []llm.Message{
			{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c1", Name: "read_file", Content: "[image: legacy.bmp]",
					ImageData: oversizedBMP, ImageMediaType: "image/bmp",
				}},
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
					ToolCallID: "c2", Name: "read_file", Content: "[image: ok.png]",
					ImageData: png, ImageMediaType: "image/png",
				}},
			}},
		}
		out, err := toChatMessages(msgs, registry.Caps{}, false)
		if err != nil {
			t.Fatalf("toChatMessages failed on retained unencodable tool-result raster: %v", err)
		}
		if len(out) != 3 || out[2]["role"] != "user" {
			t.Fatalf("messages = %#v, want 2 tool messages + 1 user follow-up", out)
		}
		parts, ok := out[2]["content"].([]map[string]any)
		if !ok || len(parts) != 2 {
			t.Fatalf("follow-up content = %#v, want 1 omission text part + 1 image_url part", out[2]["content"])
		}
		if parts[0]["type"] != "text" || parts[0]["text"] == "" {
			t.Fatalf("parts[0] = %#v, want non-empty omission text part", parts[0])
		}
		if parts[1]["type"] != "image_url" {
			t.Fatalf("parts[1] = %#v, want surviving valid image_url part", parts[1])
		}
		if got := msgs[0].Content[0].ToolResult.ImageData; len(got) != len(oversizedBMP) {
			t.Fatalf("retained transcript bytes were mutated: len=%d, want %d", len(got), len(oversizedBMP))
		}

		// User-supplied oversized raster keeps the existing local refusal error.
		userMsgs := []llm.Message{chatImageMessageWith(oversizedBMP, "image/bmp")}
		if _, err := toChatMessages(userMsgs, registry.Caps{}, false); err == nil {
			t.Fatal("user-supplied oversized BMP unexpectedly succeeded; want refusal error")
		}
	})
}
