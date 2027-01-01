package admission

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// Input is one entry on the per-session input queue. Text and Images are
// forwarded together when the entry is drained as a fresh user turn.
// Provenance carries the causal watch origin (nil for human-typed input) so a
// collapse into steering can fold it into the steering message it injects.
// ID is a stable per-entry identifier minted at enqueue time; it rides the
// queue snapshot so a promote-by-index request can verify the entry it meant
// is still the entry at that index (review F1, issue #22).
type Input[Image any] struct {
	VoicePresentation *appwire.VoicePresentationContext `json:"voice_presentation,omitempty"`
	ID                string                            `json:"id"`
	ClientMutationID  string                            `json:"client_mutation_id,omitempty"`
	StableTurnID      string                            `json:"stable_turn_id,omitempty"`
	Text              string                            `json:"text,omitempty"`
	Images            []Image                           `json:"images,omitempty"`
	// Files are this input's materialized attachments. Images ride the model
	// request inline; files are read back from their Path.
	Files []schema.AttachedFile `json:"files,omitempty"`
	// SkillNames carries the canonical skill identities this durable input
	// selected. Identities only, never bodies: the complete instructions load
	// from the recorded sources at actual consumption.
	SkillNames   []string               `json:"skill_names,omitempty"`
	CommandNames []string               `json:"command_names,omitempty"`
	Mentions     []appwire.InputMention `json:"mentions,omitempty"`
	Provenance   *provenance.Causal     `json:"provenance,omitempty"`
	// SteeringCarrier marks the entry the session synthesizes to run pending
	// user steering as a turn of its own: never queued, never persisted, and
	// carrying no content -- the steering it exists for is drained at the
	// turn's acceptance like any queued message's.
	SteeringCarrier bool `json:"-"`
}

func hasContent[Image any](text string, images []Image, files []schema.AttachedFile, skills, commands []string) bool {
	return strings.TrimSpace(text) != "" || len(images) > 0 || len(files) > 0 || len(skills) > 0 || len(commands) > 0
}

// HasContent counts attachments and selections even when the input has no text.
func (entry Input[Image]) HasContent() bool {
	return hasContent(entry.Text, entry.Images, entry.Files, entry.SkillNames, entry.CommandNames)
}

// ValidateScratchAttachments reports the first recorded attachment whose
// materialized file is gone or is no longer a regular file. A path is the
// authority: the display name is the sanitized original and need not match the
// on-disk entry after a name collision.
func ValidateScratchAttachments(files []schema.AttachedFile) error {
	for _, file := range files {
		if file.Path == "" {
			continue
		}
		info, err := os.Stat(file.Path)
		if err != nil {
			return fmt.Errorf("attachment %q is no longer available: %w", file.Name, err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("attachment %q is no longer a regular file", file.Name)
		}
	}
	return nil
}

// Runnable includes the empty carrier that opens a turn for pending steering.
func (entry Input[Image]) Runnable() bool {
	return entry.SteeringCarrier || entry.HasContent()
}

// QueueChangedData builds a queue-changed snapshot from the input queue for
// publication. FileCounts stays nil while no entry carries files so fileless
// queues stay wire-compatible with older clients running strict validators.
func (in *Inbox[Image]) QueueChangedData() events.QueueChangedData {
	data := events.QueueChangedData{Depth: len(in.inputQueue)}
	if len(in.inputQueue) > 0 {
		data.Preview = make([]string, len(in.inputQueue))
		data.IDs = make([]string, len(in.inputQueue))
		data.Texts = make([]string, len(in.inputQueue))
		data.SkillNames = make([][]string, len(in.inputQueue))
		data.CommandNames = make([][]string, len(in.inputQueue))
		data.Mentions = make([][]appwire.InputMention, len(in.inputQueue))
		data.ImageCounts = make([]int, len(in.inputQueue))
		data.FileCounts = make([]int, len(in.inputQueue))
		for i, entry := range in.inputQueue {
			data.Preview[i] = entry.PreviewLine()
			data.IDs[i] = entry.ID
			data.Texts[i] = entry.Text
			data.SkillNames[i] = slices.Clone(entry.SkillNames)
			data.CommandNames[i] = slices.Clone(entry.CommandNames)
			data.Mentions[i] = slices.Clone(entry.Mentions)
			data.ImageCounts[i] = len(entry.Images)
			data.FileCounts[i] = len(entry.Files)
		}
		data.FileCounts = NonZeroFileCounts(data.FileCounts)
	}
	return data
}

// firstQueueLine returns the first newline-terminated line of msg with a
// trailing CR trimmed. It does not bound the line length -- clients are
// expected to apply their own visual truncation when rendering.
func firstQueueLine(msg string) string {
	if idx := strings.IndexByte(msg, '\n'); idx >= 0 {
		msg = msg[:idx]
	}
	return strings.TrimRight(msg, "\r")
}

// NonZeroFileCounts preserves counts when any entry carries files and
// returns nil when all counts are zero, so fileless queues stay
// wire-compatible with older clients running strict queue validators.
func NonZeroFileCounts(counts []int) []int {
	if slices.ContainsFunc(counts, func(n int) bool { return n > 0 }) {
		return counts
	}
	return nil
}

// PreviewLine returns the preview-line representation of the input. Text
// wins when present; otherwise we surface a synthetic "[image]" placeholder
// (count-prefixed when more than one) so consumers don't render an empty row
// for an image-only queued message.
func (entry Input[Image]) PreviewLine() string {
	if line := firstQueueLine(entry.Text); strings.TrimSpace(line) != "" {
		return line
	}
	if len(entry.Images) == 1 {
		return "[image]"
	}
	if len(entry.Images) > 1 {
		return fmt.Sprintf("[%d images]", len(entry.Images))
	}
	if len(entry.Files) == 1 {
		return "[file]"
	}
	if len(entry.Files) > 1 {
		return fmt.Sprintf("[%d files]", len(entry.Files))
	}
	if len(entry.SkillNames) == 1 {
		return "[skill]"
	}
	if len(entry.SkillNames) > 1 {
		return fmt.Sprintf("[%d skills]", len(entry.SkillNames))
	}
	if len(entry.CommandNames) == 1 {
		return "[command]"
	}
	if len(entry.CommandNames) > 1 {
		return fmt.Sprintf("[%d commands]", len(entry.CommandNames))
	}
	return ""
}
