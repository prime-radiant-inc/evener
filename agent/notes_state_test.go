package agent

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// notesStateOwner builds a Session whose notes owner is seeded from the
// staged store the way NewSession seeds it, before any publisher runs.
func notesStateOwner(t *testing.T) *Session {
	t.Helper()
	s := &Session{}
	s.notes.agent = "committed agent note"
	s.notes.urls = []schema.SessionURL{{ID: "u1", URL: "https://committed.test/a", Label: "a"}}
	s.seedCommittedNotes()
	return s
}

// TestNotesStateReadersSeeThePriorCommittedCutWhileAChangeIsStaged pins the
// owner's two halves: a mutator stages a value in the live store, and until
// that mutator's save returns nil and it publishes, every reader still gets
// the prior committed cut. A rollback restores the staged store without
// touching what readers saw; a publish advances the whole cut at once.
func TestNotesStateReadersSeeThePriorCommittedCutWhileAChangeIsStaged(t *testing.T) {
	s := notesStateOwner(t)
	prior := readNotesProjectionCut(s)
	if prior.agent != "committed agent note" {
		t.Fatalf("seeded projection agent note = %q", prior.agent)
	}

	// Stage a new agent note and link the way mutators do under mu, with the
	// save still outstanding.
	s.mu.Lock()
	s.notes.agent = "tentative agent note"
	s.notes.urls = append(s.notes.urls, schema.SessionURL{ID: "u2", URL: "https://tentative.test/b"})
	s.mu.Unlock()

	staged := readNotesProjectionCut(s)
	if staged.agent != "committed agent note" || len(staged.urls) != 1 {
		t.Errorf("projection while staged = %s, want the prior committed cut", staged)
	}
	if live := s.notes.committed.Load(); live.agent != "committed agent note" || len(live.urls) != 1 {
		t.Errorf("committed cut while staged = %+v, want untouched", live)
	}

	// The save failed: roll the staged store back. Readers never moved.
	s.mu.Lock()
	s.notes.agent = prior.agent
	s.notes.urls = s.notes.urls[:len(s.notes.urls)-1]
	s.mu.Unlock()
	if after := readNotesProjectionCut(s); !reflect.DeepEqual(after, prior) {
		t.Errorf("projection after rollback = %s, want the prior cut %s", after, prior)
	}

	// A later mutation commits and publishes: the whole cut advances.
	s.mu.Lock()
	s.notes.agent = "next agent note"
	s.mu.Unlock()
	s.publishCommittedNotesLocked()
	next := readNotesProjectionCut(s)
	if next.agent != "next agent note" || next.human != prior.human || len(next.urls) != 1 || next.everProjected != prior.everProjected {
		t.Errorf("projection after publish = %s, want the staged agent note published and the rest carried forward from %s", next, prior)
	}
}

// TestNotesStateLinksSnapshotIndependentlyOfNotes pins that the URL list is its
// own ledger: a link change commits without touching either note, and each
// published cut hands out its own copy of the list.
func TestNotesStateLinksSnapshotIndependentlyOfNotes(t *testing.T) {
	s := notesStateOwner(t)

	first := readNotesProjectionCut(s)
	first.urls[0].URL = "https://mutated.test/x"
	if stored := s.notes.committed.Load(); stored.urls[0].URL != "https://committed.test/a" {
		t.Errorf("committed cut's URL list moved through a published copy: %s", formatNotesCutURLs(stored.urls))
	}

	s.mu.Lock()
	s.notes.urls = nil
	s.mu.Unlock()
	s.publishCommittedNotesLocked()
	after := readNotesProjectionCut(s)
	if len(after.urls) != 0 {
		t.Errorf("URL list after the removal published = %s, want empty", formatNotesCutURLs(after.urls))
	}
	if after.agent != first.agent || after.everProjected != first.everProjected {
		t.Errorf("projection after the link removal = %s, want the notes carried forward from %s", after, first)
	}
}

// TestNotesStatePublishesTheEverProjectedTransitionWithoutStagedValues stages
// a note the way a mutator does before its save, then records the projection.
// The ever-projected flag must reach readers while the staged note must not:
// the transition publishes from the already committed cut, never from staging.
func TestNotesStatePublishesTheEverProjectedTransitionWithoutStagedValues(t *testing.T) {
	s := notesStateOwner(t)
	if s.notes.committed.Load().everProjected {
		t.Fatal("seeded cut is already ever-projected")
	}

	s.mu.Lock()
	s.notes.agent = "tentative agent note"
	s.mu.Unlock()
	s.maybeAppendNotesContext()

	published := s.notes.committed.Load()
	if !published.everProjected {
		t.Errorf("committed cut after the projection = %+v, want the ever-projected transition published", published)
	}
	if published.agent != "committed agent note" {
		t.Errorf("committed cut carried the staged agent note %q, want the committed %q", published.agent, "committed agent note")
	}
}

// TestNotesStateTransitionToEmptyStillProjects covers the cleared-marker rule at
// the owner's boundary: once a populated store empties, the projection record
// advances so the next projection re-emits instead of staying silent, and the
// published cut reports the empty values with the flag still set.
func TestNotesStateTransitionToEmptyStillProjects(t *testing.T) {
	s := notesStateOwner(t)
	s.maybeAppendNotesContext()
	s.mu.Lock()
	lastPopulated := s.notes.lastProjected
	s.mu.Unlock()

	s.mu.Lock()
	s.notes.agent = ""
	s.notes.urls = nil
	s.mu.Unlock()
	s.publishCommittedNotesLocked()
	s.maybeAppendNotesContext()
	s.mu.Lock()
	lastEmpty := s.notes.lastProjected
	s.mu.Unlock()
	if lastEmpty == "" || lastEmpty == lastPopulated {
		t.Errorf("projection record after the store emptied = %q, want the cleared marker recorded", lastEmpty)
	}
	if cut := s.notes.committed.Load(); cut.agent != "" || len(cut.urls) != 0 || !cut.everProjected {
		t.Errorf("committed cut after the store emptied = %+v, want empty values with the flag still set", cut)
	}
}

// TestNotesStateCompactionResetForcesTheNextProjection clears the record the
// way a checkpoint does; the next projection appends again instead of staying
// silent on state the model can no longer see.
func TestNotesStateCompactionResetForcesTheNextProjection(t *testing.T) {
	s := notesStateOwner(t)
	s.maybeAppendNotesContext()
	s.resetNotesProjectionAfterCompaction()
	s.mu.Lock()
	cleared := s.notes.lastProjected
	s.mu.Unlock()
	if cleared != "" {
		t.Fatalf("projection record after compaction = %q, want cleared", cleared)
	}
	s.maybeAppendNotesContext()
	s.mu.Lock()
	reprojected := s.notes.lastProjected
	s.mu.Unlock()
	if reprojected == "" {
		t.Error("projection after the compaction reset appended nothing")
	}
}

// TestNotesStatePublishCarriesTheHumanNoteForward pins that an agent-note or
// link publish never disturbs the human note: it is carried from the
// previously published cut, because the mutation store alone writes it.
func TestNotesStatePublishCarriesTheHumanNoteForward(t *testing.T) {
	s := notesStateOwner(t)
	human := "committed human note"
	s.publishNotesLocked(&human)

	s.mu.Lock()
	s.notes.agent = "next agent note"
	s.mu.Unlock()
	s.publishCommittedNotesLocked()
	if cut := s.notes.committed.Load(); cut.human != human {
		t.Errorf("human note after an agent-note publish = %q, want %q carried forward", cut.human, human)
	}
}
