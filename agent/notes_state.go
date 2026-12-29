package agent

import (
	"sync/atomic"

	"primeradiant.com/evener/agent/schema"
)

// notesState owns the shared-notes store a session projects: the staged agent
// note and URL list that mutators write before their metadata save and roll
// back when that save fails, the committed cut every reader observes, and the
// record of the last NOTES_CONTEXT block appended to history. The human note is
// not staged here: the mutation store stays its authority, and the caller hands
// its committed value to commit and snapshot.
//
// Session holds notesUpdateMu around every staging, rollback, commit and
// projection-record write, and mu around each method, so a commit always builds
// its cut from the previous published cut while holding the update lock.
// Readers never take either lock: snapshot loads the published cut.
type notesState struct {
	// agent and urls are the live store a mutator writes before its save and
	// restores when the save fails. everProjected and lastProjected record what
	// this process has projected. All four are guarded by Session.mu.
	agent         string
	urls          []schema.SessionURL
	everProjected bool
	lastProjected string

	// committed is the last cut readers see. A mutator commits only after its
	// metadata save returned nil, so a staged value whose save is parked or
	// fails is never observable through a reader. The value is never mutated in
	// place.
	committed atomic.Pointer[committedNotesState]
}

// committedNotesState is one committed notes cut: every notes value a reader
// may observe, installed together through commit.
//
// The human note carries no presence flag: every reader surface collapses
// "authority not established" and "saved clear" to "", as the reads did before
// this cut existed. ReadCanonicalHumanNote still reports presence from disk for
// callers that act on it.
type committedNotesState struct {
	human         string
	agent         string
	urls          []schema.SessionURL
	everProjected bool
}

// staged reads the live store as one value, copying the URL list. Callers hold
// Session.mu.
func (n *notesState) staged() committedNotesState {
	return committedNotesState{
		agent:         n.agent,
		urls:          append([]schema.SessionURL(nil), n.urls...),
		everProjected: n.everProjected,
	}
}

// commit installs staged as the committed cut. The human note is humanOverride
// when the mutation store has written one, and otherwise the previously
// published human note carried forward: the mutation store alone writes that
// note, so an agent-note or link commit must not disturb it. Callers hold
// notesUpdateMu, which serializes every commit, and mu.
func (n *notesState) commit(staged committedNotesState, humanOverride *string) {
	if humanOverride != nil {
		staged.human = *humanOverride
	} else if published := n.committed.Load(); published != nil {
		staged.human = published.human
	}
	n.committed.Store(&staged)
}

// publishProjected advances the published cut's ever-projected flag alone. The
// flag decides whether an empty store renders the explicit cleared marker, so
// it must reach readers before the turn that records the projection. It
// copies the cut already published rather than committing the staged store, so
// it can never carry a value a mutator has staged but not yet saved. Callers
// hold notesUpdateMu.
func (n *notesState) publishProjected() {
	published := n.committed.Load()
	if published == nil || published.everProjected {
		return
	}
	next := *published
	next.everProjected = true
	n.committed.Store(&next)
}

// snapshot returns the committed cut with its URL list copied, so a reader
// cannot change the published one, and false when no cut has been published.
// It takes no lock: readers load the published cut alone.
func (n *notesState) snapshot() (committedNotesState, bool) {
	if published := n.committed.Load(); published != nil {
		return committedNotesState{
			human:         published.human,
			agent:         published.agent,
			urls:          append([]schema.SessionURL(nil), published.urls...),
			everProjected: published.everProjected,
		}, true
	}
	return committedNotesState{}, false
}

// recordProjection compares block against the last projected block and, when
// they differ, records it and marks the store ever-projected. Callers hold
// Session.mu. It reports whether the block is new, so the caller appends the
// NOTES_CONTEXT turn only then: unchanged state across consecutive rounds
// appends nothing, while a transition to empty still records the cleared
// marker.
func (n *notesState) recordProjection(block string) bool {
	if block == n.lastProjected {
		return false
	}
	n.lastProjected = block
	n.everProjected = true
	return true
}

// resetAfterCompaction clears the projection record when a CHECKPOINT or
// SUMMARY turn replaces history, so the next projection re-emits the full
// current block. Callers hold Session.mu.
func (n *notesState) resetAfterCompaction() {
	n.lastProjected = ""
}
