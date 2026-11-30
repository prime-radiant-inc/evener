package agent

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// ImageAttachment carries a single image attached to user input.
// Data is the raw image bytes; JSON un/marshals it as base64.
type ImageAttachment struct {
	MediaType string `json:"media_type"`     // MIME type, e.g. "image/png"
	Data      []byte `json:"data"`           // raw image bytes (base64 in JSON)
	Name      string `json:"name,omitempty"` // original filename, when known
	// Marker is the inline attachment number the user's prose pairs this
	// image with ("attached image 2"), 0 when the client sent none. It
	// rides the queue snapshot so a restored entry keeps its pairing.
	Marker int `json:"marker,omitempty"`
	// Path is the on-disk location the session materialized these bytes to
	// under its scratch uploads, set only when the session's own file tools
	// can read it back. In-session-only metadata: clients never send it,
	// the user-input event projection does not carry it, and json:"-"
	// keeps it out of the durable queue snapshots, whose restored entries
	// must stay wire-shaped so a later build re-derives the path for the
	// machine it runs on.
	Path string `json:"-"`
}

// inputHasContent reports whether a durable input's typed parts carry
// content. Prose, images, materialized files, and selected skill or command
// identities all count: a selection-only or file-only input is content even
// with no text of its own.
func inputHasContent(text string, images []ImageAttachment, files []schema.AttachedFile, selections ...[]string) bool {
	if strings.TrimSpace(text) != "" || len(images) > 0 || len(files) > 0 {
		return true
	}
	for _, names := range selections {
		if len(names) > 0 {
			return true
		}
	}
	return false
}

// userInputImagesFromAttachments converts the attachments into the
// UserInputImage slice the USER_INPUT event payload expects,
// returning nil when there are no images.
func userInputImagesFromAttachments(images []ImageAttachment) []events.UserInputImage {
	if len(images) == 0 {
		return nil
	}
	out := make([]events.UserInputImage, 0, len(images))
	for _, img := range images {
		out = append(out, events.UserInputImage{
			MediaType: img.MediaType,
			Data:      img.Data,
			Name:      img.Name,
		})
	}
	return out
}

// buildUserInputMessage constructs the multi-part user message that begins a
// turn. Text becomes a ContentText part (omitted only if empty); each image
// becomes a ContentImage part. Materialized attachments add one trailing
// ContentText part — a <system-notification> manifest pairing each with its
// marker, name, media type, byte size, and stored path — so the model can
// re-read them later (read_file routes the bytes back into context) even
// after context folding drops the inline parts. A file-only turn is that
// manifest alone, which is a valid non-empty user message.
func buildUserInputMessage(input string, images []ImageAttachment, files []schema.AttachedFile) llm.Message {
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

// projectFileOnlyUserInput supplies a non-machinery user-authored reference
// part in the outgoing provider request when a user turn or user steer carries
// only materialized files and no prose. The stored turn keeps only the
// machinery manifest so transcript prose stays empty, while providers such as
// Copilot still classify the user's file-only steer as user-initiated rather
// than a machinery-only agent continuation.
func projectFileOnlyUserInput(t schema.Turn, msg llm.Message) llm.Message {
	if len(t.Files) == 0 || msg.Role != llm.RoleUser {
		return msg
	}
	if t.Kind != schema.TurnUserInput && (t.Kind != schema.TurnSteering || t.SteeringKind != "") {
		return msg
	}
	for _, part := range msg.Content {
		if !part.Machinery {
			return msg
		}
	}
	parts := make([]llm.ContentPart, 0, 1+len(msg.Content))
	parts = append(parts, llm.ContentPart{Kind: llm.ContentText, Text: attachedFileUserReference(t.Files)})
	parts = append(parts, msg.Content...)
	msg.Content = parts
	return msg
}

func attachedFileUserReference(files []schema.AttachedFile) string {
	refs := make([]string, 0, len(files))
	for _, file := range files {
		if file.Marker > 0 {
			refs = append(refs, fmt.Sprintf("(attached file %d: %s)", file.Marker, file.Name))
		} else {
			refs = append(refs, fmt.Sprintf("(attached file: %s)", file.Name))
		}
	}
	return strings.Join(refs, ", ")
}

// persistedAttachmentNote renders the system-notification manifest naming the
// input's materialized attachments. Every file is listed; an image is listed
// once it is materialized or carries a marker, so a stateless session's
// unpersisted paste keeps today's message shape exactly.
func persistedAttachmentNote(images []ImageAttachment, files []schema.AttachedFile) string {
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
	return systemNotificationf("The attachments to this message were saved to disk and can be read again later with the read_file tool:\n%s", strings.Join(lines, "\n"))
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

// modelFacingFiles returns the attachments as the model manifest should see
// them: an entry whose path the session's own file tools cannot read loses
// that path, so the note never promises a read the tools would refuse. The
// recorded turn keeps the full attachment.
func (s *Session) modelFacingFiles(files []schema.AttachedFile) []schema.AttachedFile {
	if len(files) == 0 || s == nil {
		return files
	}
	out := append([]schema.AttachedFile(nil), files...)
	for i := range out {
		if out[i].Path != "" && !s.fileToolsCanRead(out[i].Path) {
			out[i].Path = ""
		}
	}
	return out
}

// attachedFileSummary names a turn's attachments for a surface that needs a
// one-line identity (a title, a search string, an activity label) when the
// turn carries no prose of its own.
func attachedFileSummary(files []schema.AttachedFile) string {
	names := make([]string, 0, len(files))
	for _, file := range files {
		if name := strings.TrimSpace(file.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// skillSelectionMarker is the text part a selection-only input carries on its
// user turn: an empty user message is not representable on every provider,
// and the typed selection itself rides the turn's SkillState, which is what
// replay and UIs read.
func skillSelectionMarker(skillNames []string) string {
	return "[skill selection: " + strings.Join(skillNames, ", ") + "]"
}

// buildSelectedUserInputMessage renders the user turn for an input that may
// carry a durable skill selection. Prose and attachments render as
// themselves; a selection-only input renders the bracketed selection marker so
// the recorded turn is never an empty user message.
func buildSelectedUserInputMessage(input string, images []ImageAttachment, files []schema.AttachedFile, skillNames []string) llm.Message {
	if strings.TrimSpace(input) != "" || len(images) > 0 || len(files) > 0 || len(skillNames) == 0 {
		return buildUserInputMessage(input, images, files)
	}
	return llm.User(skillSelectionMarker(skillNames))
}

// skillInputNames returns the selection's canonical names, nil-safe for
// inputs without one.
func skillInputNames(input *schema.SkillInputRecord) []string {
	if input == nil {
		return nil
	}
	return input.Names
}
