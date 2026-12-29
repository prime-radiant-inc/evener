package agent

import (
	"slices"

	"primeradiant.com/evener/agent/internal/mutationstore"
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
	cut := s.notes.staged()
	s.mu.Unlock()
	s.notes.commit(cut, humanOverride)
}

// publishCommittedNotesLocked publishes the staged store as the committed cut
// after a notes mutator's metadata save returned nil.
func (s *Session) publishCommittedNotesLocked() {
	s.commitNotesLocked(nil)
}

// publishCommittedHumanNoteLocked publishes the mutation store's committed
// canonical human note as the cut's human field. SetHumanNote is the only writer
// of the committed human note, and every notes publisher holds notesUpdateMu, so
// the carried fields cannot move underneath this publish.
func (s *Session) publishCommittedHumanNoteLocked() {
	human := clientMutationCommittedHumanNote(s.clientMutations)
	s.commitNotesLocked(&human)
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
	cut := s.notes.staged()
	s.mu.Unlock()
	human = clientMutationCommittedHumanNote(s.clientMutations)
	return human, cut.agent, cut.urls, cut.everProjected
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
	if cut, ok := s.notes.snapshot(); ok {
		return cut.human, cut.agent, cut.urls, cut.everProjected
	}
	return s.notesLiveSnapshot()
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
	if !s.notes.recordProjection(block) {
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
	s.notes.publishProjected()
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
	s.notes.resetAfterCompaction()
}

// lastNotesProjection returns the raw block of the last NOTES_CONTEXT turn in a
// restored history and whether any such turn was present. The projection record
// holds the raw render, because that is what a fresh render is compared against
// to gate the next append, so this must be read before escapeNotesHistoryTurns
// rewrites those turns for model context. Any NOTES_CONTEXT turn at all marks the
// store as having been projected (the transition-to-empty rule), even when the
// current store is empty.
func lastNotesProjection(history []schema.Turn) (block string, present bool) {
	for i := range slices.Backward(history) {
		if history[i].Kind != schema.TurnNotesContext {
			continue
		}
		return history[i].Message.Text(), true
	}
	return "", false
}
