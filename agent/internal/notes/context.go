package notes

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/schema"
)

// ContextBlock renders a complete raw cut, including a cleared marker only
// after the store has projected content.
func ContextBlock(human, agentNote string, urls []schema.SessionURL, everProjected bool) string {
	if human == "" && agentNote == "" && len(urls) == 0 {
		if !everProjected {
			return ""
		}
		return replay.NotesClearedBlock
	}
	var b strings.Builder
	b.WriteString(replay.NotesBlockOpen)
	if human != "" {
		b.WriteString(FormatField("Human:", human) + "\n")
	}
	if agentNote != "" {
		b.WriteString(FormatField("Agent:", agentNote) + "\n")
	}
	for _, u := range urls {
		b.WriteString(FormatLinkLine(u) + "\n")
	}
	b.WriteString(replay.NotesBlockClose)
	return b.String()
}

// FormatField renders a whiteboard under its label ("Human:", "Agent:")
// for the model context block and the notes_read tool output. A whiteboard
// keeps its lines, so each continuation line is indented under the label: a
// line the human writes as "Agent: ..." or "Link: ..." then cannot read as a
// separate field. Blank lines stay empty rather than carrying the indent.
func FormatField(label, note string) string {
	lines := strings.Split(note, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" {
			lines[i] = "  " + lines[i]
		}
	}
	return label + " " + strings.Join(lines, "\n")
}

// FormatLinkLine renders one session URL list entry for the model
// context block and the notes_read tool output. The entry id rides alongside
// the human-readable URL/label because the model never receives the State
// side-channel — only Output — yet urls_remove requires the id.
func FormatLinkLine(u schema.SessionURL) string {
	base := u.URL
	if u.Label != "" {
		base = fmt.Sprintf("%s (%s)", u.Label, u.URL)
	}
	if u.ID != "" {
		return fmt.Sprintf("Link: %s [id: %s]", base, u.ID)
	}
	return "Link: " + base
}
