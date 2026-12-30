package agent

import (
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/notes"
)

// notesContextBlock renders the current notes plus URL list for agent context
// injection: beside the goal continuation-prompt rendering at turn start and
// on resume, refreshed from note events before the next round. Empty state
// renders the explicit cleared marker (see replay.NotesClearedBlock), except that a
// session whose store was NEVER non-empty this process renders nothing, so a
// fresh session's context is byte-identical to today.
func (s *Session) notesContextBlock() string {
	return notes.ContextBlock(s.notesProjectionSnapshot())
}

// notesContextBlockForModel renders the model-facing copy of the block: the
// framing tags stay literal and everything between them is escaped, so a note or
// label carrying the closing tag cannot terminate the block and make the model
// read attacker-chosen text as harness-authored context (persistent indirect
// prompt injection). Only this copy escapes — the raw block is what persists,
// displays, and feeds tool output, so real URLs and text survive.
func (s *Session) notesContextBlockForModel() string {
	return replay.EscapeNotesContextBlock(s.notesContextBlock())
}
