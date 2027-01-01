package admission

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// BuildUserInputTurn builds the recorded user-input turn for an accepted
// input: prose, images and materialized files render as the model-facing user
// message; a selection-only input renders a selection marker; the typed skill
// selection rides SkillState and prepared command bodies append after the
// original input. Session-owned identity, authorship, voice and files fields
// stay with the Session that records the turn.
func BuildUserInputTurn(input string, images []InputImage, files []schema.AttachedFile, skillInput *schema.SkillInputRecord, commandInput *schema.CommandInputRecord, commandBodies []string) schema.Turn {
	turn := schema.NewTurn(schema.TurnUserInput, BuildSelectedUserInputMessage(input, images, files, skillInputNames(skillInput)))
	turn.CommandInput = commandInput
	if commandInput != nil {
		turn.Message = AppendSelectedCommands(turn.Message, commandInput, commandBodies)
	}
	if skillInput != nil {
		turn.SkillState = &schema.SkillTurnState{Input: skillInput}
	}
	return turn
}

// BuildSelectedUserInputMessage renders the user turn for an input that may
// carry a durable skill selection. Prose and attachments render as
// themselves; a selection-only input renders the bracketed selection marker so
// the recorded turn is never an empty user message.
func BuildSelectedUserInputMessage(input string, images []InputImage, files []schema.AttachedFile, skillNames []string) llm.Message {
	if strings.TrimSpace(input) != "" || len(images) > 0 || len(files) > 0 || len(skillNames) == 0 {
		return BuildUserInputMessage(input, images, files)
	}
	return llm.User(skillSelectionMarker(skillNames))
}

// BuildUserInputMessage constructs the multi-part user message that begins a
// turn. Text becomes a ContentText part (omitted only if empty); each image
// becomes a ContentImage part. Materialized attachments add one trailing
// ContentText part — a <system-notification> manifest pairing each with its
// marker, name, media type, byte size, and stored path — so the model can
// re-read them later (read_file routes the bytes back into context) even
// after context folding drops the inline parts. A file-only turn is that
// manifest alone, which is a valid non-empty user message.
func BuildUserInputMessage(input string, images []InputImage, files []schema.AttachedFile) llm.Message {
	note := persistedAttachmentNote(images, files)
	if len(images) == 0 && note == "" {
		return llm.User(input)
	}
	parts := make([]llm.ContentPart, 0, 2+len(images))
	if input != "" {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentText, Text: input})
	}
	for _, img := range images {
		parts = append(parts, llm.ContentPart{
			Kind: llm.ContentImage,
			Image: &llm.ImageData{
				Data:      img.Data,
				MediaType: img.MediaType,
			},
		})
	}
	if note != "" {
		parts = append(parts, llm.MachineryText(note))
	}
	return llm.Message{Role: llm.RoleUser, Content: parts}
}

// persistedAttachmentNote renders the system-notification manifest naming the
// input's materialized attachments. Every file is listed; an image is listed
// once it is materialized or carries a marker, so a stateless session's
// unpersisted paste keeps today's message shape exactly.
func persistedAttachmentNote(images []InputImage, files []schema.AttachedFile) string {
	lines := make([]string, 0, len(images)+len(files))
	for _, img := range images {
		if img.Path == "" && img.Marker == 0 {
			continue
		}
		lines = append(lines, attachmentManifestLine("image", img.Marker, img.Name, img.MediaType, int64(len(img.Data)), img.Path))
	}
	for _, file := range files {
		lines = append(lines, attachmentManifestLine("file", file.Marker, file.Name, file.MediaType, file.Size, file.Path))
	}
	if len(lines) == 0 {
		return ""
	}
	return sysmsg.Notification("The attachments to this message were saved to disk and can be read again later with the read_file tool:\n" + strings.Join(lines, "\n"))
}

// attachmentManifestLine renders one attachment for the model: its marker
// label when the client paired it with the prose, its recorded name, media
// type and exact byte size, and its path only when the session may promise
// a read of that path.
func attachmentManifestLine(kind string, marker int, name, mediaType string, size int64, path string) string {
	prefix := ""
	if marker > 0 {
		prefix = fmt.Sprintf("attached %s %d: ", kind, marker)
	}
	details := fmt.Sprintf("(%d bytes)", size)
	if mediaType != "" {
		details = fmt.Sprintf("(%s, %d bytes)", mediaType, size)
	}
	if path != "" {
		return fmt.Sprintf("%s%s %s at %s", prefix, name, details, path)
	}
	return fmt.Sprintf("%s%s %s", prefix, name, details)
}

// skillSelectionMarker is the text part a selection-only input carries on its
// user turn: an empty user message is not representable on every provider,
// and the typed selection itself rides the turn's SkillState, which is what
// replay and UIs read.
func skillSelectionMarker(skillNames []string) string {
	return "[skill selection: " + strings.Join(skillNames, ", ") + "]"
}

// skillInputNames returns the selection's canonical names, nil-safe for
// inputs without one.
func skillInputNames(input *schema.SkillInputRecord) []string {
	if input == nil {
		return nil
	}
	return input.Names
}

// AppendSelectedCommands keeps original input in its own content part. Bodies
// are recorded on the same turn, so restore delivers data, not new invocations.
func AppendSelectedCommands(message llm.Message, input *schema.CommandInputRecord, bodies []string) llm.Message {
	if input == nil {
		return message
	}
	for _, body := range bodies {
		if strings.TrimSpace(body) != "" {
			message.Content = append(message.Content, llm.ContentPart{Kind: llm.ContentText, Text: "\n\n" + body})
		}
	}
	if strings.TrimSpace(message.Text()) == "" {
		message.Content = append(message.Content, llm.ContentPart{Kind: llm.ContentText, Text: "[command selection: " + strings.Join(input.Names, ", ") + "]"})
	}
	return message
}
