package chatcompletions

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/internal/protocolhttp"
	"primeradiant.com/evener/llm/registry"
)

func assistantTurn(thinking, sig, text string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: thinking, Signature: sig}},
		{Kind: llm.ContentText, Text: text},
	}}
}

func reasoningDetailMaps(t *testing.T, v any) []map[string]any {
	var items []map[string]any
	if raw, err := json.Marshal(v); err != nil || json.Unmarshal(raw, &items) != nil {
		t.Fatalf("reasoning_details = %v, want an item array", v)
	}
	return items
}

func TestChatReplayPreservesReasoningDetailsKeyOrder(t *testing.T) {
	t.Parallel()
	const enc = `{"z":1,"type":"reasoning.encrypted","id":"r1","data":"blob","big":9007199254740993,"index":0.0}`
	caps := registry.Resolved{Protocol: registry.ProtocolOpenAIChat}.Caps
	for _, tc := range [][2]string{
		{`[{"signature":"sig-1","type":"reasoning.text","text":null},` + enc + `]`, `[{"signature":"sig-1","type":"reasoning.text","text":"thought"},` + enc + `]`},
		{`[{"signature":"sig-2","type":"reasoning.text"}]`, `[{"signature":"sig-2","type":"reasoning.text","text":"thought"}]`},
		{`[{"signature":"sig-3","type":"reasoning\u002etext"}]`, `[{"signature":"sig-3","type":"reasoning\u002etext","text":"thought"}]`},
	} {
		resp, err := ExtractRecordedResponse([]byte(`{"choices":[{"message":{"reasoning_text":"thought","reasoning_details":`+tc[0]+`}}]}`), "m")
		msgs, merr := toChatMessages([]llm.Message{resp.Message}, caps, true)
		if err != nil || merr != nil {
			t.Fatal(err, merr)
		}
		if wire, err := protocolhttp.MarshalBody(map[string]any{"messages": msgs}); err != nil || !strings.Contains(string(wire), tc[1]) {
			t.Fatalf("wire = %s (%v), want %s", wire, err, tc[1])
		}
	}
}

func TestToChatMessages_RoleAndContentCaps(t *testing.T) {
	t.Parallel()
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "sys"}}},
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: ""}, {Kind: llm.ContentText, Text: "hi"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "f", Arguments: json.RawMessage(`{"a":1}`)}}}},
		{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "f", Content: "ok"}}}},
		{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "next"}}},
	}
	caps := registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}
	caps.Fields[registry.FieldDeveloperRole] = true
	caps.ToolResultName = new(true)
	caps.StripEmptyContent = new(true)
	caps.AssistantAfterToolResult = new(true)
	out, err := toChatMessages(msgs, caps, false)
	if err != nil {
		t.Fatal(err)
	}
	if out[0]["role"] != "developer" {
		t.Fatalf("developer role: %v", out[0])
	}
	if out[1]["content"] != "hi" {
		t.Fatalf("empty text must be stripped: %v", out[1])
	}
	if out[3]["name"] != "f" {
		t.Fatalf("tool result name: %v", out[3])
	}
	if out[4]["role"] != "assistant" || out[4]["content"] != "" || out[5]["role"] != "user" {
		t.Fatalf("assistant turn must be inserted after the tool result: %v", out[4:])
	}
}

func TestToChatMessages_ReasoningReplay(t *testing.T) {
	t.Parallel()
	base := registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}
	turn := []llm.Message{assistantTurn("thought", "reasoning", "answer")}

	out, _ := toChatMessages(turn, base, false)
	if out[0]["reasoning"] != "thought" {
		t.Fatalf("Signature names the field the text arrived on: %v", out[0])
	}

	field := base
	field.ReasoningField = new("reasoning_content")
	out, _ = toChatMessages(turn, field, false)
	if out[0]["reasoning_content"] != "thought" || out[0]["reasoning"] != nil {
		t.Fatalf("ReasoningField wins over the signature: %v", out[0])
	}

	details := base
	details.ReasoningField = new("reasoning_details")
	out, _ = toChatMessages(turn, details, true)
	items := reasoningDetailMaps(t, out[0]["reasoning_details"])
	if len(items) != 1 || items[0]["text"] != "thought" || items[0]["type"] != "reasoning.text" {
		t.Fatalf("reasoning_details replay: %v", out[0])
	}

	signed := []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "thought", Signature: "reasoning_details", EncryptedContent: `[{"type":"reasoning.text","text":"","signature":"sig-1","format":"anthropic-claude-v1","index":0}]`}},
		{Kind: llm.ContentText, Text: "answer"},
	}}}
	out, _ = toChatMessages(signed, base, false)
	items = reasoningDetailMaps(t, out[0]["reasoning_details"])
	if len(items) != 1 || items[0]["text"] != "thought" || items[0]["signature"] != "sig-1" {
		t.Fatalf("signed item must absorb the text: %v", items)
	}

	asText := base
	asText.ThinkingAsText = new(true)
	out, _ = toChatMessages(turn, asText, false)
	if out[0]["content"] != "thought\n\nanswer" || out[0]["reasoning"] != nil {
		t.Fatalf("thinking as text: %v", out[0])
	}

	off := base
	off.Reasoning = new(false)
	out, _ = toChatMessages(turn, off, false)
	if out[0]["reasoning"] != nil || out[0]["reasoning_content"] != nil || out[0]["reasoning_details"] != nil {
		t.Fatalf("Reasoning=false drops replayed thinking: %v", out[0])
	}

	empty := base
	empty.EmptyReasoningContent = new(true)
	out, _ = toChatMessages([]llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "plain"}}}}, empty, false)
	if v, has := out[0]["reasoning_content"]; !has || v != "" {
		t.Fatalf("empty reasoning_content on assistant turns: %v", out[0])
	}
}

// TestToChatMessages_ReplaysReasoningAcrossFullHistory pins that every prior assistant turn keeps its own reasoning.
func TestToChatMessages_ReplaysReasoningAcrossFullHistory(t *testing.T) {
	t.Parallel()
	msgs := []llm.Message{assistantTurn("one", "reasoning", "a1"), llm.User("q"), assistantTurn("two", "reasoning", "a2")}
	out, err := toChatMessages(msgs, registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}, false)
	if err != nil || out[0]["reasoning"] != "one" || out[2]["reasoning"] != "two" {
		t.Fatalf("full-history reasoning replay = %v, err %v, want both prior turns", out, err)
	}
}

// chatImageMessage is a user message with a text prompt and one image part
// carrying the given detail.
func chatImageMessage(detail string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "look"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte{1}, MediaType: "image/png", Detail: detail}},
	}}
}

// imageCaps is caps carrying an image_detail, or no cap when the value is empty.
func imageCaps(detail string) registry.Caps {
	if detail == "" {
		return registry.Caps{}
	}
	return registry.Caps{ImageDetail: &detail}
}

// imageWireDetail is the detail the chat wire carries for the single image part
// of msg under caps, or nil when the field is absent.
func imageWireDetail(t *testing.T, caps registry.Caps, msg llm.Message) any {
	t.Helper()
	out, err := toChatMessages([]llm.Message{msg}, caps, false)
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := out[0]["content"].([]map[string]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("content = %#v", out[0]["content"])
	}
	return parts[1]["image_url"].(map[string]any)["detail"]
}

// TestToChatMessages_ImageDetailHonorsRowCap pins the wire detail an image part
// carries. The chat wire accepts only auto|low|high: the cap vocabulary's
// "original" (full resolution) reaches it as "high", "omit" drops the field,
// and a part that names no detail takes the row's cap. A part's own detail
// otherwise wins.
func TestToChatMessages_ImageDetailHonorsRowCap(t *testing.T) {
	t.Parallel()
	if got := imageWireDetail(t, imageCaps("original"), chatImageMessage("")); got != "high" {
		t.Fatalf(`image_detail "original" wire detail = %v, want "high"`, got)
	}
	if got := imageWireDetail(t, imageCaps("omit"), chatImageMessage("")); got != nil {
		t.Fatalf(`image_detail "omit" must drop the detail field, got %v`, got)
	}
	if got := imageWireDetail(t, imageCaps("low"), chatImageMessage("")); got != "low" {
		t.Fatalf(`image_detail "low" wire detail = %v, want "low"`, got)
	}
	if got := imageWireDetail(t, registry.Caps{}, chatImageMessage("")); got != nil {
		t.Fatalf("no image_detail must drop the field, got %v", got)
	}
	if got := imageWireDetail(t, registry.Caps{}, chatImageMessage("original")); got != "high" {
		t.Fatalf(`part detail "original" must map to "high", got %v`, got)
	}
	if got := imageWireDetail(t, imageCaps("low"), chatImageMessage("high")); got != "high" {
		t.Fatalf("a part's own detail must win over the row cap, got %v", got)
	}
	if got := imageWireDetail(t, imageCaps("omit"), chatImageMessage("low")); got != nil {
		t.Fatalf(`image_detail "omit" must drop the field even when the part names a detail, got %v`, got)
	}
}

// Bytes win over a URL as in every other provider's image arm, and over a
// local path in particular: a part that carries inline bytes never becomes
// the marker, whatever its URL field names.
func TestToChatMessages_InlineDataWinsOverALocalPathURL(t *testing.T) {
	t.Parallel()
	msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("opaque"), MediaType: "image/png", URL: "/tmp/pic.png"}},
	}}}
	out, err := toChatMessages(msgs, registry.Caps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	parts := out[0]["content"].([]map[string]any)
	if len(parts) != 1 {
		t.Fatalf("content = %#v, want the single image part", parts)
	}
	urlObj, ok := parts[0]["image_url"].(map[string]any)
	if !ok || !strings.HasPrefix(urlObj["url"].(string), "data:image/png;base64,") {
		t.Fatalf("image_url = %#v, want the inline bytes as a data URI", parts[0])
	}
}

// TestToChatMessages_LocalPathImageNamesItselfToTheModel pins the chat
// protocol's local-path image rule: a bare-path image part becomes a text
// part naming its source (see buildMultimodalParts for why), not a bogus
// image_url the endpoint cannot fetch.
func TestToChatMessages_LocalPathImageNamesItselfToTheModel(t *testing.T) {
	t.Parallel()
	msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "/tmp/pic.png"}},
		{Kind: llm.ContentText, Text: "describe this"},
	}}}
	out, err := toChatMessages(msgs, registry.Caps{}, false)
	if err != nil {
		t.Fatal(err)
	}
	parts, ok := out[0]["content"].([]map[string]any)
	if !ok {
		t.Fatalf("an image-bearing user message must build the multimodal array, got %T", out[0]["content"])
	}
	if len(parts) != 2 {
		t.Fatalf("content = %#v, want the image-naming part and the text part", parts)
	}
	if parts[0]["type"] != "text" || parts[0]["text"] != "[image: /tmp/pic.png]" {
		t.Fatalf("parts[0] = %v, want a text part naming the local-path image", parts[0])
	}
	if parts[1]["type"] != "text" || parts[1]["text"] != "describe this" {
		t.Fatalf("parts[1] = %v, want the text part riding along", parts[1])
	}
}

// TestToChatMessages_DocumentBecomesFilePart pins the wire form a document
// takes on the chat protocol across payload sources: a user message bearing
// a document part builds the multimodal content array with a file part
// carrying the bytes as a data URI, or the source URL when no bytes are set,
// and the bytes win when both are set, as in every other document-capable
// builder. The plain-text form silently drops the document, and the model
// answers the prompt with no document in hand (#5472).
func TestToChatMessages_DocumentBecomesFilePart(t *testing.T) {
	t.Parallel()
	const pdfDataURI = "data:application/pdf;base64,JVBERi0xLjcgc3R1Yg=="
	cases := []struct {
		name     string
		document llm.DocumentData
		wantData string
	}{
		{"bytes", llm.DocumentData{Data: []byte("%PDF-1.7 stub"), MediaType: "application/pdf"}, pdfDataURI},
		{"bytes with a blank media type", llm.DocumentData{Data: []byte("%PDF-1.7 stub")}, pdfDataURI},
		{"bytes win over a url", llm.DocumentData{Data: []byte("%PDF-1.7 stub"), MediaType: "application/pdf", URL: "https://example.com/doc.pdf"}, pdfDataURI},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
				{Kind: llm.ContentDocument, Document: &tc.document},
				{Kind: llm.ContentText, Text: "describe this"},
			}}}
			caps := registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}
			out, err := toChatMessages(msgs, caps, false)
			if err != nil {
				t.Fatal(err)
			}
			parts, ok := out[0]["content"].([]map[string]any)
			if !ok {
				t.Fatalf("a document-bearing user message must build the multimodal array, got %T", out[0]["content"])
			}
			if len(parts) != 2 {
				t.Fatalf("content = %v, want the file part and the text part", parts)
			}
			if parts[0]["type"] != "file" {
				t.Fatalf("parts[0] = %v, want the file part first", parts[0])
			}
			file, ok := parts[0]["file"].(map[string]any)
			if !ok {
				t.Fatalf("file part carries a file object, got %v", parts[0])
			}
			if file["file_data"] != tc.wantData {
				t.Fatalf("file_data = %v, want %v", file["file_data"], tc.wantData)
			}
			if parts[1]["type"] != "text" || parts[1]["text"] != "describe this" {
				t.Fatalf("parts[1] = %v, want the text part riding along", parts[1])
			}
		})
	}
}

func TestToChatMessages_GoogleInteractionGuards(t *testing.T) {
	t.Parallel()
	msgs := []llm.Message{{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{
				Kind: llm.ContentThinking,
				Thinking: &llm.ThinkingData{
					GoogleInteraction:    true,
					GoogleInstance:       "google",
					GoogleModel:          "gemini-4-neon",
					Text:                 "google thought",
					Signature:            "reasoning",
					ScalarReasoningField: "reasoning",
					ScalarReasoningText:  "google scalar thought",
				},
			},
			{Kind: llm.ContentText, Text: "answer"},
			{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					GoogleInteraction: true,
					GoogleInstance:    "google",
					GoogleModel:       "gemini-4-neon",
					ID:                "tc_g",
					Name:              "lookup",
					Arguments:         []byte(`{}`),
					ThoughtSignature:  "sig_google_interaction",
				},
			},
			{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					GoogleInteraction: false,
					ID:                "tc_legacy",
					Name:              "legacy",
					Arguments:         []byte(`{}`),
					ThoughtSignature:  "sig_legacy_compat",
				},
			},
		},
	}}

	for _, thinkingAsText := range []bool{false, true} {
		caps := registry.Caps{
			Fields:         registry.Baseline(registry.ProtocolOpenAIChat),
			ThinkingAsText: &thinkingAsText,
		}
		out, err := toChatMessages(msgs, caps, false)
		if err != nil {
			t.Fatal(err)
		}
		msg := out[0]
		if msg["reasoning"] != nil || msg["reasoning_content"] != nil || msg["reasoning_details"] != nil {
			t.Fatalf("thinkingAsText=%v emitted GoogleInteraction reasoning: %#v", thinkingAsText, msg)
		}
		if msg["content"] != "answer" {
			t.Fatalf("thinkingAsText=%v content = %#v, want exact \"answer\"", thinkingAsText, msg["content"])
		}
		calls := msg["tool_calls"].([]map[string]any)
		if _, hasExtra := calls[0]["extra_content"]; hasExtra {
			t.Fatalf("GoogleInteraction tool_call must not emit extra_content: %#v", calls[0])
		}
		extra, _ := calls[1]["extra_content"].(map[string]any)
		googleExtra, _ := extra["google"].(map[string]any)
		if googleExtra["thought_signature"] != "sig_legacy_compat" {
			t.Fatalf("non-GoogleInteraction tool_call lost extra_content.google.thought_signature: %#v", calls[1])
		}
	}
}

// TestToChatMessages_UncarriableDocumentDoesNotHideLaterMedia pins the gate's
// scan: a document part the wire cannot carry must not end the scan, or later
// valid media would silently ride the plain-text form and drop.
func TestToChatMessages_UncarriableDocumentDoesNotHideLaterMedia(t *testing.T) {
	t.Parallel()
	pdfBytes := []byte("%PDF-1.7 stub")
	cases := []struct {
		name      string
		earlyPart llm.ContentPart
		laterPart llm.ContentPart
		wantType  string
	}{
		{
			"empty document before an image",
			llm.ContentPart{Kind: llm.ContentDocument, Document: &llm.DocumentData{MediaType: "application/pdf"}},
			llm.ContentPart{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png-bytes"), MediaType: "image/png"}},
			"image_url",
		},
		{
			"url-only document before a document with bytes",
			llm.ContentPart{Kind: llm.ContentDocument, Document: &llm.DocumentData{URL: "https://example.com/doc.pdf"}},
			llm.ContentPart{Kind: llm.ContentDocument, Document: &llm.DocumentData{Data: pdfBytes, MediaType: "application/pdf"}},
			"file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
				tc.earlyPart,
				tc.laterPart,
				{Kind: llm.ContentText, Text: "describe this"},
			}}}
			caps := registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}
			out, err := toChatMessages(msgs, caps, false)
			if err != nil {
				t.Fatal(err)
			}
			parts, ok := out[0]["content"].([]map[string]any)
			if !ok {
				t.Fatalf("later valid media must still take the multimodal array, got %T", out[0]["content"])
			}
			if len(parts) != 2 {
				t.Fatalf("content = %v, want the %s part and the text part", parts, tc.wantType)
			}
			if parts[0]["type"] != tc.wantType {
				t.Fatalf("parts[0] = %v, want the %s part from the later media", parts[0], tc.wantType)
			}
			if parts[1]["type"] != "text" || parts[1]["text"] != "describe this" {
				t.Fatalf("parts[1] = %v, want the text part riding along", parts[1])
			}
		})
	}
}

// TestToChatMessages_DocumentWithoutBytesStaysPlain pins the gate's negative:
// a document part the chat wire cannot carry cannot become a file part, so
// the message keeps the plain-text form and the part is dropped rather than
// emitting a file part with nothing to carry. Chat Completions has no URL
// file mechanism — file_data takes base64 bytes only — so a URL-only
// document stays here too.
func TestToChatMessages_DocumentWithoutBytesStaysPlain(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		document llm.DocumentData
	}{
		{"no payload", llm.DocumentData{MediaType: "application/pdf"}},
		{"url only", llm.DocumentData{URL: "https://example.com/doc.pdf"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
				{Kind: llm.ContentDocument, Document: &tc.document},
				{Kind: llm.ContentText, Text: "hi"},
			}}}
			caps := registry.Caps{Fields: registry.Baseline(registry.ProtocolOpenAIChat)}
			out, err := toChatMessages(msgs, caps, false)
			if err != nil {
				t.Fatal(err)
			}
			if out[0]["content"] != "hi" {
				t.Fatalf("a document the chat wire cannot carry must be dropped, got %v", out[0]["content"])
			}
		})
	}
}

// TestToChatMessages_NeverEmitsAnInvalidImageDetail pins the #4489 invariant:
// the chat wire accepts only auto|low|high, so no combination of row cap and
// part detail may put any other value on it.
func TestToChatMessages_NeverEmitsAnInvalidImageDetail(t *testing.T) {
	t.Parallel()
	for _, capDetail := range []string{"", "original", "omit", "low", "high"} {
		for _, partDetail := range []string{"", "original", "low", "high", "auto", "medium", "ORIGINAL"} {
			d := imageWireDetail(t, imageCaps(capDetail), chatImageMessage(partDetail))
			if d == nil {
				continue
			}
			switch d {
			case "auto", "low", "high":
			default:
				t.Fatalf("cap %q part %q emitted the invalid detail %v", capDetail, partDetail, d)
			}
		}
	}
}
