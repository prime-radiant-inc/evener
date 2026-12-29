package agent

import (
	"sync/atomic"

	"primeradiant.com/evener/agent/schema"
)

// notesState owns the shared-notes store a session projects: the staged agent
// note and URL list that mutators write before their metadata save and roll
// back when that save fails, the committed cut every reader observes, and the
// record of the last NOTES_CONTEXT block appended to history. The human note is
// not staged here: the mutation store stays its authority, and a publisher
// hands the committed canonical value in when it builds the next cut.
//
// Session holds notesUpdateMu around every staging, rollback, publish and
// projection-record write, and mu around each field access, so a publisher
// always builds its cut from the previous published cut while holding the
// update lock. Readers never take either lock: they load the published cut.
//
// The zero value is ready: a session that never publishes a cut reads through
// the staged store, exactly as every reader did before the cut existed.
type notesState struct {
	// agent, urls and everProjected are the live store a mutator writes
	// before its save and restores when the save fails. lastProjected is the
	// raw block of the last NOTES_CONTEXT turn this process appended; the
	// next projection compares its render against it to stay silent on
	// unchanged state. All four are guarded by Session.mu.
	agent         string
	urls          []schema.SessionURL
	everProjected bool
	lastProjected string

	// committed is the last cut readers see. A mutator publishes only after
	// its metadata save returned nil, so a staged value whose save is parked
	// or fails is never observable through a reader. Readers load it without
	// Session.mu; the value is never mutated in place.
	committed atomic.Pointer[committedNotesState]
}

// committedNotesState is one committed notes cut: every notes value a reader
// may observe, installed together through publishNotesLocked.
//
// The human note carries no presence flag. Every reader surface (Meta,
// notesSnapshot, notesSnapshotAll, the projection renderer) collapses
// "authority not established" and "saved clear" to "", exactly as the reads did
// before this cut existed, so no consumer distinguishes them;
// ReadCanonicalHumanNote still reports presence from disk for callers that act
// on it.
type committedNotesState struct {
	human         string
	agent         string
	urls          []schema.SessionURL
	everProjected bool
}

// staged reads the live store as one value. Callers hold Session.mu. The URL
// copy is independent of the live slice.
func (n *notesState) staged() committedNotesState {
	return committedNotesState{
		agent:         n.agent,
		urls:          append([]schema.SessionURL(nil), n.urls...),
		everProjected: n.everProjected,
	}
}
