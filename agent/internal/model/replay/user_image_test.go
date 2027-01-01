package replay

import (
	"bytes"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// imageAttachmentUserMessage builds a user message carrying text and one
// inline PNG attachment.
func imageAttachmentUserMessage(text string, data []byte) llm.Message {
	parts := make([]llm.ContentPart, 0, 2)
	if text != "" {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentText, Text: text})
	}
	parts = append(parts, llm.ContentPart{
		Kind:  llm.ContentImage,
		Image: &llm.ImageData{Data: data, MediaType: "image/png"},
	})
	return llm.Message{Role: llm.RoleUser, Content: parts}
}

// toolResultMediaMessage builds a tool-result message carrying media bytes.
func toolResultMediaMessage(callID string, data []byte, mediaType, text string) llm.Message {
	return llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: callID, Name: "read_file", Content: text,
			ImageData: data, ImageMediaType: mediaType,
		},
	}}}
}

// textOnlyImageTarget resolves a row that positively excludes image input.
func textOnlyImageTarget() *provider.Profile {
	return provider.FromResolved(registry.Resolved{
		Instance: "text-only", ModelID: "blind", Protocol: registry.ProtocolOpenAIChat,
		Caps: registry.Caps{InputModalities: []string{"text"}},
	}, nil)
}

// imageCapableTarget resolves a row that accepts image input.
func imageCapableTarget() *provider.Profile {
	return provider.FromResolved(registry.Resolved{
		Instance: "vision", ModelID: "capable", Protocol: registry.ProtocolAnthropic,
		Caps: registry.Caps{InputModalities: []string{"text", "image"}},
	}, nil)
}

// inlineUserImagePayloads collects every non-nil user image payload.
func inlineUserImagePayloads(messages []llm.Message) [][]byte {
	var out [][]byte
	for _, m := range messages {
		if m.Role != llm.RoleUser {
			continue
		}
		for _, p := range m.Content {
			if p.Kind == llm.ContentImage && p.Image != nil {
				out = append(out, p.Image.Data)
			}
		}
	}
	return out
}

// toolImagePayloads collects every tool-result image payload.
func toolImagePayloads(messages []llm.Message) [][]byte {
	var out [][]byte
	for _, m := range messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
				llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				out = append(out, p.ToolResult.ImageData)
			}
		}
	}
	return out
}

func TestMessageHasUserImage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		msg  llm.Message
		want bool
	}{
		{"user text only", llm.User("hello"), false},
		{"user image", imageAttachmentUserMessage("look", []byte("png")), true},
		{"user image without text", imageAttachmentUserMessage("", []byte("png")), true},
		{"assistant image part", llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png")}}}}, false},
		{"tool role image part", llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("png")}}}}, false},
		{"user nil image payload", llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{{Kind: llm.ContentImage}}}, false},
	} {
		if got := MessageHasUserImage(tc.msg); got != tc.want {
			t.Errorf("%s: MessageHasUserImage = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestProjectUserImagesForTargetPreservesOpeningAndSteeringImages pins the
// in-flight ownership boundary: older historical attachments are elided for an
// image-blind target, while the opening prompt's image and steering admitted
// after it stay for the provider's actionable refusal.
func TestProjectUserImagesForTargetPreservesOpeningAndSteeringImages(t *testing.T) {
	t.Parallel()
	oldImage := []byte("old-png")
	promptImage := []byte("prompt-png")
	steerImage := []byte("steer-png")
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("old question", oldImage)),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "old answer"}}}),
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("opening prompt", promptImage)),
		schema.NewTurn(schema.TurnSteering, imageAttachmentUserMessage("steer", steerImage)),
	}
	scope := Scope{Boundaries: Boundaries{Image: 3}}
	messages := Expand(turns, scope)
	original := append([]llm.Message(nil), messages...)

	projected := ProjectUserImagesForTarget(textOnlyImageTarget(), messages, turns, scope, false, true)
	got := inlineUserImagePayloads(projected)
	if len(got) != 2 || !bytes.Equal(got[0], promptImage) || !bytes.Equal(got[1], steerImage) {
		t.Fatalf("projected user images = %q, want only the opening prompt and steering attachments", got)
	}
	if text := projected[0].Text(); text != "old question" {
		t.Fatalf("projected historical message text = %q, want non-image content preserved", text)
	}
	if got := inlineUserImagePayloads(messages); len(got) != 3 {
		t.Fatalf("projection mutated its input: %d user images remain, want 3", len(got))
	}
	// Unchanged messages share the input's content backing; the changed message
	// has its own copy.
	if &projected[1].Content[0] != &original[1].Content[0] {
		t.Fatal("projection copied an unchanged message's content")
	}
	if &projected[0].Content[0] == &original[0].Content[0] {
		t.Fatal("projection reused the changed message's content backing")
	}
}

// TestProjectUserImagesForTargetCarriesGate checks the turn-input flag: a
// turn whose own input carried no images keeps no earlier prompt attachment.
func TestProjectUserImagesForTargetCarriesGate(t *testing.T) {
	t.Parallel()
	oldImage := []byte("old-png")
	promptImage := []byte("prompt-png")
	steerImage := []byte("steer-png")
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("old question", oldImage)),
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("opening prompt", promptImage)),
		schema.NewTurn(schema.TurnSteering, imageAttachmentUserMessage("steer", steerImage)),
	}
	scope := Scope{Boundaries: Boundaries{Image: 2}}
	messages := Expand(turns, scope)

	projected := ProjectUserImagesForTarget(textOnlyImageTarget(), messages, turns, scope, false, false)
	got := inlineUserImagePayloads(projected)
	if len(got) != 1 || !bytes.Equal(got[0], steerImage) {
		t.Fatalf("projected user images = %q, want only the steering attachment", got)
	}
}

// TestProjectUserImagesForTargetImageCapableKeepsHistory keeps supported
// targets untouched and returns the original slice.
func TestProjectUserImagesForTargetImageCapableKeepsHistory(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("old question", []byte("old-png"))),
	}
	scope := Scope{Boundaries: Boundaries{Image: len(turns)}}
	messages := Expand(turns, scope)

	projected := ProjectUserImagesForTarget(imageCapableTarget(), messages, turns, scope, false, false)
	if &projected[0] != &messages[0] {
		t.Fatal("image-capable target did not return the unchanged message slice")
	}
	if got := inlineUserImagePayloads(projected); len(got) != 1 {
		t.Fatalf("image-capable target received %d user images, want the retained 1", len(got))
	}
}

// TestProjectUserImagesForTargetRejectionElidesCapableTarget pins the rejected
// latch: a model that once refused user-image history projects old images out
// even when its row advertises image input.
func TestProjectUserImagesForTargetRejectionElidesCapableTarget(t *testing.T) {
	t.Parallel()
	oldImage := []byte("old-png")
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("old question", oldImage)),
	}
	scope := Scope{Boundaries: Boundaries{Image: len(turns)}}
	messages := Expand(turns, scope)

	projected := ProjectUserImagesForTarget(imageCapableTarget(), messages, turns, scope, true, false)
	if got := inlineUserImagePayloads(projected); len(got) != 0 {
		t.Fatalf("rejected capable target replayed %d user image(s)", len(got))
	}
	if got := inlineUserImagePayloads(messages); len(got) != 1 || !bytes.Equal(got[0], oldImage) {
		t.Fatal("rejection projection mutated its input")
	}
}

// TestProjectUserImagesForTargetPreservesNonImageAndToolResults verifies that
// elision leaves text, tool results, and tool-result images alone and returns
// an unchanged list when no user image drops.
func TestProjectUserImagesForTargetPreservesNonImageAndToolResults(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("old question", []byte("old-png"))),
		schema.NewTurn(schema.TurnToolResults, toolResultMediaMessage("call_img", []byte("tool-png"), "image/png", "[image: chart.png]")),
	}
	scope := Scope{Boundaries: Boundaries{Image: len(turns)}}
	messages := Expand(turns, scope)

	projected := ProjectUserImagesForTarget(textOnlyImageTarget(), messages, turns, scope, false, false)
	if got := inlineUserImagePayloads(projected); len(got) != 0 {
		t.Fatalf("projected still carries %d user image(s)", len(got))
	}
	if got := toolImagePayloads(projected); len(got) != 1 || !bytes.Equal(got[0], []byte("tool-png")) {
		t.Fatalf("projection changed a tool-result image: %q", got)
	}
	if text := projected[0].Text(); text != "old question" {
		t.Fatalf("projected historical message text = %q, want non-image text preserved", text)
	}
	if text := projected[1].Content[0].ToolResult.Content; text != "[image: chart.png]" {
		t.Fatalf("projected tool result content = %q, want result text preserved", text)
	}

	// Non-image parts keep their order around the elided attachment.
	mixed := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "before"},
		{Kind: llm.ContentImage, Image: &llm.ImageData{Data: []byte("mixed-png"), MediaType: "image/png"}},
		{Kind: llm.ContentText, Text: "after"},
	}}}
	mixedTurns := []schema.Turn{schema.NewTurn(schema.TurnUserInput, mixed[0])}
	mixedScope := Scope{Boundaries: Boundaries{Image: 1}}
	projectedMixed := ProjectUserImagesForTarget(textOnlyImageTarget(), mixed, mixedTurns, mixedScope, false, false)
	if got := projectedMixed[0].Content; len(got) != 2 || got[0].Text != "before" || got[1].Text != "after" {
		t.Fatalf("projected mixed-content message = %+v, want both non-image text parts in order", got)
	}

	// A history with no user image must come back as the same slice.
	textOnly := []llm.Message{llm.User("hello"), toolResultMediaMessage("call_img", []byte("tool-png"), "image/png", "[image: chart.png]")}
	same := ProjectUserImagesForTarget(textOnlyImageTarget(), textOnly, turns, scope, false, false)
	if &same[0] != &textOnly[0] {
		t.Fatal("projection copied a message list that carried no user image")
	}
	if got := toolImagePayloads(same); len(got) != 1 {
		t.Fatal("projection changed a tool-result image on an unchanged list")
	}
}

// TestProjectUserImagesForTargetImageOnlyMessageGetsMachineryNote keeps the
// outbound conversation free of an empty user message.
func TestProjectUserImagesForTargetImageOnlyMessageGetsMachineryNote(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("", []byte("only-png"))),
	}
	scope := Scope{Boundaries: Boundaries{Image: len(turns)}}
	messages := Expand(turns, scope)

	projected := ProjectUserImagesForTarget(textOnlyImageTarget(), messages, turns, scope, false, false)
	if len(projected) != 1 {
		t.Fatalf("projected %d messages, want 1", len(projected))
	}
	if len(projected[0].Content) != 1 {
		t.Fatalf("image-only message kept %d content parts, want one machinery note", len(projected[0].Content))
	}
	part := projected[0].Content[0]
	if part.Kind != llm.ContentText || !part.Machinery || strings.TrimSpace(part.Text) == "" {
		t.Fatalf("empty image-only user message got %+v, want a non-empty machinery text note", part)
	}
}

// TestProjectUserImagesForRetryChecks pins the retry recovery decision: only
// historical images may be elided; current-turn attachments block the retry.
func TestProjectUserImagesForRetryChecks(t *testing.T) {
	t.Parallel()
	oldImage := []byte("old-png")
	promptImage := []byte("prompt-png")
	steerImage := []byte("steer-png")

	historicalTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("old question", oldImage)),
		schema.NewTurn(schema.TurnToolResults, toolResultMediaMessage("call_img", []byte("tool-png"), "image/png", "[image: chart.png]")),
		schema.NewTurn(schema.TurnUserInput, llm.User("latest")),
	}
	scope := Scope{Boundaries: Boundaries{Image: len(historicalTurns)}}
	messages := append([]llm.Message{llm.System("system")}, Expand(historicalTurns, scope)...)
	original := append([]llm.Message(nil), messages...)

	elided, recovered := ProjectUserImagesForRetry(messages, historicalTurns, scope, false)
	if !recovered {
		t.Fatal("historical-only request was not recoverable")
	}
	if got := inlineUserImagePayloads(elided); len(got) != 0 {
		t.Fatalf("recovered request still carries %d user image(s)", len(got))
	}
	if got := toolImagePayloads(elided); len(got) != 1 || !bytes.Equal(got[0], []byte("tool-png")) {
		t.Fatalf("recovered request changed a tool-result image: %q", got)
	}
	if first, last := elided[0].Text(), elided[len(elided)-1].Text(); first != "system" || last != "latest" {
		t.Fatalf("recovered request changed non-image messages: %q, %q", first, last)
	}
	if got := inlineUserImagePayloads(messages); len(got) != 1 || !bytes.Equal(got[0], oldImage) {
		t.Fatal("retry recovery mutated its input")
	}
	if &elided[0].Content[0] != &original[0].Content[0] {
		t.Fatal("recovery copied an unchanged system message")
	}

	// A turn whose own input carried images must not retry without them.
	same, recovered := ProjectUserImagesForRetry(messages, historicalTurns, scope, true)
	if recovered {
		t.Fatal("turn carrying input images reported recoverable")
	}
	if &same[0] != &messages[0] {
		t.Fatal("unrecoverable retry copied its request messages")
	}

	// A steering image admitted after the turn started belongs to this request.
	promptTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("opening")),
		schema.NewTurn(schema.TurnSteering, imageAttachmentUserMessage("steer", steerImage)),
	}
	promptScope := Scope{Boundaries: Boundaries{Image: 1}}
	promptMessages := Expand(promptTurns, promptScope)
	same, recovered = ProjectUserImagesForRetry(promptMessages, promptTurns, promptScope, false)
	if recovered {
		t.Fatal("request with a steering image reported recoverable")
	}
	if &same[0] != &promptMessages[0] {
		t.Fatal("unrecoverable steering retry copied its request messages")
	}

	// The opening prompt's own image is protected by the turn-input flag even
	// when it sits before the boundary.
	openingTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, imageAttachmentUserMessage("opening", promptImage)),
	}
	openingScope := Scope{Boundaries: Boundaries{Image: 1}}
	openingMessages := Expand(openingTurns, openingScope)
	if _, recovered := ProjectUserImagesForRetry(openingMessages, openingTurns, openingScope, true); recovered {
		t.Fatal("opening prompt image was treated as recoverable historical media")
	}
}
