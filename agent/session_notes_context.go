package agent

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/schema"
)

// notesContextBlock renders the current notes plus URL list for agent context
// injection: beside the goal continuation-prompt rendering at turn start and
// on resume, refreshed from note events before the next round. Empty state
// renders the explicit cleared marker (see replay.NotesClearedBlock), except that a
// session whose store was NEVER non-empty this process renders nothing, so a
// fresh session's context is byte-identical to today.
func (s *Session) notesContextBlock() string {
	return s.renderNotesContextBlock()
}

// notesContextBlockForModel renders the model-facing copy of the block: the
// framing tags stay literal and everything between them is escaped, so a note or
// label carrying the closing tag cannot terminate the block and make the model
// read attacker-chosen text as harness-authored context (persistent indirect
// prompt injection). Only this copy escapes — the raw block is what persists,
// displays, and feeds tool output, so real URLs and text survive.
func (s *Session) notesContextBlockForModel() string {
	return replay.EscapeNotesContextBlock(s.renderNotesContextBlock())
}

func (s *Session) renderNotesContextBlock() string {
	human, agentNote, urls, everProjected := s.notesProjectionSnapshot()
	if human == "" && agentNote == "" && len(urls) == 0 {
		if !everProjected {
			return ""
		}
		return replay.NotesClearedBlock
	}
	var b strings.Builder
	b.WriteString(replay.NotesBlockOpen)
	if human != "" {
		b.WriteString(formatNotesField("Human:", human) + "\n")
	}
	if agentNote != "" {
		b.WriteString(formatNotesField("Agent:", agentNote) + "\n")
	}
	for _, u := range urls {
		b.WriteString(formatNotesLinkLine(u) + "\n")
	}
	b.WriteString(replay.NotesBlockClose)
	return b.String()
}

// formatNotesField renders a whiteboard under its label ("Human:", "Agent:")
// for the model context block and the notes_read tool output. A whiteboard
// keeps its lines, so each continuation line is indented under the label: a
// line the human writes as "Agent: ..." or "Link: ..." then cannot read as a
// separate field. Blank lines stay empty rather than carrying the indent.
func formatNotesField(label, note string) string {
	lines := strings.Split(note, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "" {
			lines[i] = "  " + lines[i]
		}
	}
	return label + " " + strings.Join(lines, "\n")
}

// formatNotesLinkLine renders one session URL list entry for the model
// context block and the notes_read tool output. The entry id rides alongside
// the human-readable URL/label because the model never receives the State
// side-channel — only Output — yet urls_remove requires the id.
func formatNotesLinkLine(u schema.SessionURL) string {
	base := u.URL
	if u.Label != "" {
		base = fmt.Sprintf("%s (%s)", u.Label, u.URL)
	}
	if u.ID != "" {
		return fmt.Sprintf("Link: %s [id: %s]", base, u.ID)
	}
	return "Link: " + base
}
