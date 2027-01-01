// Package notes owns shared whiteboards, links and their raw history projection.
package notes

import (
	"slices"
	"sync/atomic"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
)

// State owns the shared-notes store a session projects: the staged agent
// note and URL list that mutators write before their metadata save and roll
// back when that save fails, the committed cut every reader observes, and the
// record of the last NOTES_CONTEXT block appended to history. The human note is
// not staged here: the mutation store stays its authority, and the caller hands
// its committed value to commit.
//
// Session.mu guards the staged store and the projection record; notesUpdateMu
// serializes every published writer outside construction, so a commit always
// builds its cut from the previous published cut while holding the update
// lock. Readers take neither: snapshot loads the published cut.
type State struct {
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
	committed atomic.Pointer[Snapshot]
}

// Snapshot is one committed notes cut: every notes value a reader
// may observe, installed together through commit.
//
// The human note carries no presence flag: every reader surface collapses
// "authority not established" and "saved clear" to "", as the reads did before
// this cut existed. ReadCanonicalHumanNote still reports presence from disk for
// callers that act on it.
type Snapshot struct {
	human         string
	agent         string
	urls          []schema.SessionURL
	everProjected bool
}

// Values returns a detached cut's fields together, including its own URL list.
func (s Snapshot) Values() (human, agent string, urls []schema.SessionURL, everProjected bool) {
	return s.human, s.agent, s.urls, s.everProjected
}

// Restore seeds the live store and projection memory from persisted values.
// The caller publishes the first cut with the mutation store's human note.
func (n *State) Restore(agent string, urls []schema.SessionURL, block string, projected bool) {
	n.agent = runetrim.StripTextControls(agent)
	n.urls = sanitizeRestoredURLs(urls)
	n.lastProjected = block
	n.everProjected = projected
}

// RestoreAgentNote reinstates an already stored value without normalizing it.
func (n *State) RestoreAgentNote(agent string) {
	n.agent = agent
}

// RestoreURLs reinstates an already stored list without sharing its backing array.
func (n *State) RestoreURLs(urls []schema.SessionURL) {
	n.urls = append([]schema.SessionURL(nil), urls...)
}

// StagedURLs copies the live list for rollback or emission under the writer lock.
func (n *State) StagedURLs() []schema.SessionURL {
	return append([]schema.SessionURL(nil), n.urls...)
}

// Staged reads the live store as one value, copying the URL list. Callers hold
// Session.mu.
func (n *State) Staged() Snapshot {
	return Snapshot{
		agent:         n.agent,
		urls:          n.StagedURLs(),
		everProjected: n.everProjected,
	}
}

// Commit takes ownership of staged as the committed cut. The human note is humanOverride
// when the mutation store has written one, and otherwise the previously
// published human note carried forward: the mutation store alone writes that
// note, so an agent-note or link commit must not disturb it. Callers hold
// notesUpdateMu, which serializes every commit.
func (n *State) Commit(staged Snapshot, humanOverride *string) {
	if humanOverride != nil {
		staged.human = *humanOverride
	} else if published := n.committed.Load(); published != nil {
		staged.human = published.human
	}
	n.committed.Store(&staged)
}

// PublishProjected advances the published cut's ever-projected flag alone. The
// flag decides whether an empty store renders the explicit cleared marker, so
// it must reach readers before the turn that records the projection. It
// copies the cut already published rather than committing the staged store, so
// it can never carry a value a mutator has staged but not yet saved. Callers
// hold notesUpdateMu.
func (n *State) PublishProjected() {
	published := n.committed.Load()
	if published == nil || published.everProjected {
		return
	}
	next := *published
	next.everProjected = true
	n.committed.Store(&next)
}

// Snapshot returns the committed cut with its URL list copied, so a reader
// cannot change the published one, and false when no cut has been published.
// It takes no lock: readers load the published cut alone.
func (n *State) Snapshot() (Snapshot, bool) {
	if published := n.committed.Load(); published != nil {
		cut := *published
		cut.urls = append([]schema.SessionURL(nil), published.urls...)
		return cut, true
	}
	return Snapshot{}, false
}

// RecordProjection compares block against the last projected block and, when
// they differ, records it and marks the store ever-projected. Callers hold
// Session.mu. It reports whether the block is new, so the caller appends the
// NOTES_CONTEXT turn only then: unchanged state across consecutive rounds
// appends nothing, while a transition to empty still records the cleared
// marker.
func (n *State) RecordProjection(block string) bool {
	if block == n.lastProjected {
		return false
	}
	n.lastProjected = block
	n.everProjected = true
	return true
}

// ResetAfterCompaction clears the projection record when a CHECKPOINT or
// SUMMARY turn replaces history, so the next projection re-emits the full
// current block. Callers hold Session.mu.
func (n *State) ResetAfterCompaction() {
	n.lastProjected = ""
}

// LastProjection returns the raw block of the last NOTES_CONTEXT turn in a
// restored history and whether any such turn was present. The projection record
// holds the raw render, because that is what a fresh render is compared against
// to gate the next append, so this must be read before replay.EscapeNotesHistoryTurns
// rewrites those turns for model context. Any NOTES_CONTEXT turn at all marks the
// store as having been projected (the transition-to-empty rule), even when the
// current store is empty.
func LastProjection(history []schema.Turn) (block string, present bool) {
	for i := range slices.Backward(history) {
		if history[i].Kind != schema.TurnNotesContext {
			continue
		}
		return history[i].Message.Text(), true
	}
	return "", false
}
