package agent

import (
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// clientMutationCommittedHumanNote reads the store's committed canonical human
// note without cloning the journal. Absence and a saved clear both read as "",
// which no caller of this accessor distinguishes.
func clientMutationCommittedHumanNote(store *mutationstore.Store) string {
	if store == nil {
		return ""
	}
	if canonical := store.Committed().HumanNote; canonical != nil {
		return *canonical
	}
	return ""
}

// commitNotesLocked commits the staged store as the committed cut. Callers hold
// notesUpdateMu and call it only at a durability point: after a notes mutator's
// metadata save returned nil, or at construction. The failure paths (a
// rolled-back mutation, a rolled-back URL removal) never commit, so a value a
// reader observed is never retracted.
func (s *Session) commitNotesLocked(humanOverride *string) {
	s.mu.Lock()
	cut := s.notes.Staged()
	s.mu.Unlock()
	s.notes.Commit(cut, humanOverride)
}

// publishCommittedNotesLocked publishes the staged store as the committed cut
// after a notes mutator's metadata save returned nil.
func (s *Session) publishCommittedNotesLocked() {
	s.commitNotesLocked(nil)
}

// seedCommittedNotes installs the first published cut during session
// construction: the restored (or empty) staged store plus the mutation store's
// committed human note. It runs before the session serves any reader, so it
// needs no publisher lock.
func (s *Session) seedCommittedNotes() {
	human := clientMutationCommittedHumanNote(s.clientMutations)
	s.commitNotesLocked(&human)
}

// notesLiveSnapshot reads the notes store as staged: the agent note, URL list,
// and ever-projected flag, plus the mutation store's committed human note. The
// metadata write uses it, because that write is the durability point for a
// mutation whose value is still staged; readers take the published committed
// cut instead (notesProjectionSnapshot).
func (s *Session) notesLiveSnapshot() (human, agent string, urls []schema.SessionURL, everProjected bool) {
	s.mu.Lock()
	cut := s.notes.Staged()
	s.mu.Unlock()
	human = clientMutationCommittedHumanNote(s.clientMutations)
	_, agent, urls, everProjected = cut.Values()
	return human, agent, urls, everProjected
}

// notesSnapshot reads the committed human and agent notes.
func (s *Session) notesSnapshot() (human, agentNote string) {
	human, agentNote, _ = s.notesSnapshotAll()
	return human, agentNote
}

// notesSnapshotAll reads the committed human note, agent note, and URL list as
// one cut.
func (s *Session) notesSnapshotAll() (human, agent string, urls []schema.SessionURL) {
	human, agent, urls, _ = s.notesProjectionSnapshot()
	return human, agent, urls
}

// notesProjectionSnapshot returns one committed notes cut: the human note,
// agent note, URL list, and ever-projected flag all come from a single atomic
// load of the published cut, so a concurrent mutation can no longer make the
// result a mix of pre- and post-mutation values, and a mutation that is still
// inside its metadata save is not visible at all until that save lands. The
// staged fallback covers a session built without NewSession or
// RestoreSessionFromMetaWithConfig.
func (s *Session) notesProjectionSnapshot() (human, agent string, urls []schema.SessionURL, everProjected bool) {
	if cut, ok := s.notes.Snapshot(); ok {
		return cut.Values()
	}
	return s.notesLiveSnapshot()
}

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

// maybeAppendNotesContext records a NOTES_CONTEXT turn carrying the current
// shared-notes block. It runs beside the goal continuation-prompt rendering at
// turn start and on resume, and before the next round when a note event landed,
// so human URL removals reach the agent even though the wire pushes travel
// hub-ward. The persisted note is the source of truth; this turn is its per-turn
// projection.
func (s *Session) maybeAppendNotesContext() {
	// Render under the same update lock that serializes every notes store
	// mutation: a note/URL commit landing between a lock-free render and the
	// bookkeeping below would let this older snapshot append AFTER the newer
	// mutation's own projection and reach the next model request stale. The
	// joined render-compare-record runs as one unit, so the appended turn
	// always matches the last-projected record.
	s.notesUpdateMu.Lock()
	defer s.notesUpdateMu.Unlock()
	block := s.notesContextBlock()
	if block == "" {
		return
	}
	// Read beside the raw block and under the same lock, so the pair cannot
	// straddle a notes change; the escaped copy is what the model reads.
	modelBlock := s.notesContextBlockForModel()
	s.mu.Lock()
	if !s.notes.RecordProjection(block) {
		s.mu.Unlock()
		return
	}
	// appendTurn takes the history lock itself; holding s.mu across it would
	// invert the mu-before-history order the lifecycle path relies on. The
	// record above is set before the append: a concurrent projection attempt
	// sees the newer record and stays silent instead of double-appending.
	turn := schema.TurnNotesContext
	body := llm.UserMachinery(block)
	modelBody := llm.UserMachinery(modelBlock)
	s.mu.Unlock()
	// Readers use the ever-projected flag to decide whether an empty store
	// renders the explicit cleared marker, so publish it before the turn that
	// records the projection.
	s.notes.PublishProjected()
	s.appendTurnWithTranscriptMessage(turn, modelBody, body)
}

// resetNotesProjectionAfterCompaction clears the last-projected notes record
// when a CHECKPOINT/SUMMARY turn replaces history: compaction folds away any
// previously appended NOTES_CONTEXT turns, so the model loses whatever state
// was last projected. Clearing forces the next maybeAppendNotesContext call to
// re-emit the full current block rather than staying silent on state the model
// can no longer see.
func (s *Session) resetNotesProjectionAfterCompaction() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notes.ResetAfterCompaction()
}
