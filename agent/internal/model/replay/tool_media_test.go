package replay

import (
	"bytes"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func resolvedMediaRow(protocol string, modalities ...string) registry.Resolved {
	return registry.Resolved{
		Instance: "media-test", ModelID: "model", Protocol: protocol,
		Caps: registry.Caps{InputModalities: modalities},
	}
}

func TestDropsToolResultMediaForResolved(t *testing.T) {
	t.Parallel()
	imageCapable := resolvedMediaRow(registry.ProtocolAnthropic, "text", "image", "pdf")
	imageBlind := resolvedMediaRow(registry.ProtocolOpenAIChat, "text")
	unknownModalities := resolvedMediaRow(registry.ProtocolOpenAIChat)
	noPDF := resolvedMediaRow(registry.ProtocolAnthropic, "text", "image")
	responsesPDF := resolvedMediaRow(registry.ProtocolOpenAIResponses, "text", "image", "pdf")

	for _, tc := range []struct {
		name       string
		row        registry.Resolved
		mediaType  string
		dropImages bool
		want       bool
	}{
		{"visible image on capable row", imageCapable, "image/png", false, false},
		{"visible image when row rules out images", imageBlind, "image/png", false, true},
		{"visible image when modalities unknown", unknownModalities, "image/png", false, false},
		{"latched image drop on capable row", imageCapable, "image/png", true, true},
		{"latched convertible image drop on capable row", imageCapable, "image/tiff", true, true},
		{"latched image drop leaves document", imageCapable, "application/pdf", true, false},
		{"delivered document on capable row", imageCapable, "application/pdf", false, false},
		{"undelivered document without pdf capability", noPDF, "application/pdf", false, true},
		{"document on non-anthropic protocol", responsesPDF, "application/pdf", false, true},
		{"unknown media type", imageCapable, "application/octet-stream", false, true},
		{"empty media type reads as image", imageCapable, "", false, false},
		{"empty media type on blind row", imageBlind, "", false, true},
		{"empty media type with latched drop", imageCapable, "", true, true},
	} {
		if got := dropsToolResultMediaForResolved(tc.row, tc.mediaType, tc.dropImages); got != tc.want {
			t.Errorf("%s: dropsToolResultMediaForResolved = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDropsUnencodableToolResultImage(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	garbage := []byte("not-an-image")
	for _, tc := range []struct {
		name      string
		protocol  string
		data      []byte
		mediaType string
		want      bool
	}{
		{"valid png on chat", registry.ProtocolOpenAIChat, png, "image/png", false},
		{"valid png on anthropic", registry.ProtocolAnthropic, png, "image/png", false},
		{"unconvertible tiff on chat", registry.ProtocolOpenAIChat, garbage, "image/tiff", true},
		{"unconvertible tiff on anthropic", registry.ProtocolAnthropic, garbage, "image/tiff", true},
		{"document is not an unencodable image", registry.ProtocolOpenAIChat, garbage, "application/pdf", false},
		{"empty media type defaults to image", registry.ProtocolOpenAIChat, garbage, "", true},
	} {
		if got := dropsUnencodableToolResultImage(tc.protocol, tc.data, tc.mediaType); got != tc.want {
			t.Errorf("%s: dropsUnencodableToolResultImage = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestNeedsToolResultMediaProjection(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	imageCapable := resolvedMediaRow(registry.ProtocolAnthropic, "text", "image", "pdf")
	imageBlind := resolvedMediaRow(registry.ProtocolOpenAIChat, "text")
	responsesPDF := resolvedMediaRow(registry.ProtocolOpenAIResponses, "text", "image", "pdf")

	plain := []llm.Message{
		llm.User("hello"),
		toolResultMediaMessage("call_text", nil, "", "plain result"),
	}
	withImage := append(append([]llm.Message{}, plain...), toolResultMediaMessage("call_img", png, "image/png", "image result"))
	withGarbage := append(append([]llm.Message{}, plain...), toolResultMediaMessage("call_bad", []byte("not-an-image"), "image/tiff", "bad image"))
	withDocument := append(append([]llm.Message{}, plain...), toolResultMediaMessage("call_doc", []byte("%PDF-fake"), "application/pdf", "document"))

	for _, tc := range []struct {
		name       string
		row        registry.Resolved
		dropImages bool
		messages   []llm.Message
		want       bool
	}{
		{"no messages", imageCapable, false, nil, false},
		{"no tool-result media", imageCapable, false, plain, false},
		{"capable target keeps visible image", imageCapable, false, withImage, false},
		{"blind target drops image", imageBlind, false, withImage, true},
		{"latched target drops image", imageCapable, true, withImage, true},
		{"capable target drops unencodable image", imageCapable, false, withGarbage, true},
		{"capable target keeps delivered document", imageCapable, false, withDocument, false},
		{"blind target drops document", imageBlind, false, withDocument, true},
		{"responses target drops undelivered document", responsesPDF, false, withDocument, true},
	} {
		if got := NeedsToolResultMediaProjection(tc.row, tc.dropImages, tc.messages); got != tc.want {
			t.Errorf("%s: NeedsToolResultMediaProjection = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestProjectToolResultMediaForTargetCopyOnWrite pins the copy-on-write
// boundary: an unchanged list comes back as the same slice, a changed list
// copies only changed messages and leaves the underlying source untouched.
func TestProjectToolResultMediaForTargetCopyOnWrite(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	imageCapable := resolvedMediaRow(registry.ProtocolAnthropic, "text", "image", "pdf")
	imageBlind := resolvedMediaRow(registry.ProtocolOpenAIChat, "text")

	kept := []llm.Message{
		llm.User("before"),
		toolResultMediaMessage("call_keep", png, "image/png", "keep text"),
	}
	unchanged := ProjectToolResultMediaForTarget(imageCapable, false, nil, kept)
	if &unchanged[0] != &kept[0] {
		t.Fatal("projection copied a list whose media the target keeps")
	}
	if got := toolImagePayloads(unchanged); len(got) != 1 || !bytes.Equal(got[0], png) {
		t.Fatalf("unchanged projection images = %d, want the original 1", len(got))
	}

	source := []llm.Message{
		llm.User("before"),
		toolResultMediaMessage("call_keep", nil, "", "keep text"),
		toolResultMediaMessage("call_drop", png, "image/png", "drop text"),
	}
	projected := ProjectToolResultMediaForTarget(imageBlind, false, nil, source)
	if len(projected) != len(source) {
		t.Fatalf("projected %d messages, want %d", len(projected), len(source))
	}
	if &projected[0].Content[0] != &source[0].Content[0] {
		t.Fatal("unchanged user message lost its content identity in a changed list")
	}
	if &projected[1].Content[0] != &source[1].Content[0] {
		t.Fatal("unchanged message in a changed list lost its content identity")
	}
	if &projected[2].Content[0] == &source[2].Content[0] {
		t.Fatal("changed tool-result message reused the source content backing")
	}
	if got := toolImagePayloads(projected); len(got) != 0 {
		t.Fatalf("blind target projection kept %d tool-result image(s)", len(got))
	}
	if got := source[2].Content[0].ToolResult; got == nil || len(got.ImageData) == 0 || got.ImageMediaType != "image/png" {
		t.Fatalf("projection mutated the source message: %+v", got)
	}
	if got := source[1].Content[0].ToolResult; got == nil || got.Content != "keep text" || len(got.ImageData) != 0 {
		t.Fatalf("projection mutated the unchanged text result: %+v", got)
	}
	if text := source[2].Content[0].ToolResult.Content; text != "drop text" {
		t.Fatalf("projection mutated source tool-result text: %q", text)
	}
	for i, m := range projected[1:] {
		if tr := m.Content[0].ToolResult; tr == nil || len(tr.ImageData) != 0 || tr.ImageMediaType != "" {
			t.Fatalf("projected tool result %d kept its media: %+v", i, tr)
		}
	}
	if text := projected[2].Content[0].ToolResult.Content; text != "drop text" {
		t.Fatalf("projected tool-result text = %q, want the non-image text preserved", text)
	}
}

// TestProjectToolResultMediaForTargetAnnotatesAndDropsUnencodable pins the two
// drop note sources: the caller's latched-drop note and the unencodable-image
// note, without touching a delivering document beside them.
func TestProjectToolResultMediaForTargetAnnotatesAndDropsUnencodable(t *testing.T) {
	t.Parallel()
	png := agenttest.PNG(t)
	imageCapable := resolvedMediaRow(registry.ProtocolAnthropic, "text", "image", "pdf")
	source := []llm.Message{
		toolResultMediaMessage("call_keep", []byte("%PDF-fake"), "application/pdf", "keep text"),
		toolResultMediaMessage("call_latched", png, "image/png", "latched text"),
	}
	const sentinel = "<7f3a-latched-note>"
	annotations := 0
	projected := ProjectToolResultMediaForTarget(imageCapable, true, func(tr *llm.ToolResultData) string {
		annotations++
		if tr == nil {
			t.Fatal("annotation callback received nil tool result")
		}
		return sentinel
	}, source)
	if annotations != 1 {
		t.Fatalf("latched-drop annotation callback ran %d times, want once for the image dropped by the latch", annotations)
	}
	if got := toolImagePayloads(projected); len(got) != 0 {
		t.Fatalf("projection kept %d image(s), want all dropped", len(got))
	}
	latched, ok := projected[1].Content[0].ToolResult.Content.(string)
	if !ok || !strings.HasPrefix(latched, "latched text") || !strings.Contains(latched, sentinel) {
		t.Fatalf("latched-drop result content = %q, want original text with the callback's note", latched)
	}
	if text := projected[0].Content[0].ToolResult.Content; text != "keep text" {
		t.Fatalf("unchanged result content = %q, want %q", text, "keep text")
	}
	if &projected[0].Content[0] != &source[0].Content[0] {
		t.Fatal("delivered document message lost its content identity")
	}

	unencodableSource := []llm.Message{
		toolResultMediaMessage("call_keep", []byte("%PDF-fake"), "application/pdf", "keep text"),
		toolResultMediaMessage("call_unencodable", []byte("not-an-image"), "image/tiff", "bad text"),
	}
	unencodableProjected := ProjectToolResultMediaForTarget(imageCapable, false, func(tr *llm.ToolResultData) string {
		t.Fatalf("unencodable drop %q called the latched-image annotation", tr.ToolCallID)
		return ""
	}, unencodableSource)
	if got := toolImagePayloads(unencodableProjected); len(got) != 0 {
		t.Fatalf("projection kept %d unencodable image(s)", len(got))
	}
	unencodable, ok := unencodableProjected[1].Content[0].ToolResult.Content.(string)
	if !ok || !strings.HasPrefix(unencodable, "bad text") || unencodable == "bad text" {
		t.Fatalf("unencodable result content = %q, want original text with an omission note", unencodable)
	}
	if text := unencodableSource[1].Content[0].ToolResult.Content; text != "bad text" {
		t.Fatalf("projection mutated source unencodable result content: %q", text)
	}
}
