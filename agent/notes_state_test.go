package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// newNotesState seeds an owner the way a restored session does: a staged store
// and the first published cut built from it.
func newNotesState() *notesState {
	humanNote := "committed human note"
	n := &notesState{agent: "committed agent note", urls: []schema.SessionURL{{ID: "u1", URL: "https://committed.test/a"}}}
	n.commit(n.staged(), &humanNote)
	return n
}

// TestNotesStateReadersSeeThePriorCommittedCutWhileAChangeIsStaged pins the
// owner's two halves: a mutator stages a value in the live store, and until it
// commits after its save, every reader still gets the prior cut. A rollback
// restores the staged store without touching what readers saw; a commit
// advances the whole cut at once.
func TestNotesStateReadersSeeThePriorCommittedCutWhileAChangeIsStaged(t *testing.T) {
	n := newNotesState()
	prior := mustPublished(n, t)

	n.agent = "tentative agent note"
	n.urls = append(n.urls, schema.SessionURL{ID: "u2", URL: "https://tentative.test/b"})

	if got := mustPublished(n, t); got.agent != prior.agent || len(got.urls) != 1 {
		t.Errorf("snapshot while staged = %+v, want the prior cut %+v", got, prior)
	}

	n.agent = prior.agent
	n.urls = n.urls[:len(n.urls)-1]
	if got := mustPublished(n, t); got.agent != prior.agent || len(got.urls) != 1 {
		t.Errorf("snapshot after rollback = %+v, want the prior cut %+v", got, prior)
	}

	n.agent = "next agent note"
	n.commit(n.staged(), nil)
	got := mustPublished(n, t)
	if got.agent != "next agent note" || got.human != prior.human || len(got.urls) != 1 || got.everProjected {
		t.Errorf("snapshot after commit = %+v, want the staged agent note and the rest carried forward from %+v", got, prior)
	}
}

// TestNotesStateLinksSnapshotIndependentlyOfNotes pins that the URL list is its
// own ledger: a published copy is independent of the owner's list, and a link
// change commits without touching either note.
func TestNotesStateLinksSnapshotIndependentlyOfNotes(t *testing.T) {
	n := newNotesState()
	first := mustPublished(n, t)
	first.urls[0].URL = "https://mutated.test/x"
	if stored := mustPublished(n, t); stored.urls[0].URL != "https://committed.test/a" {
		t.Errorf("committed URL list moved through a published copy: %s", formatNotesCutURLs(stored.urls))
	}

	n.urls = nil
	n.commit(n.staged(), nil)
	after := mustPublished(n, t)
	if len(after.urls) != 0 {
		t.Errorf("URL list after the removal committed = %s, want empty", formatNotesCutURLs(after.urls))
	}
	if after.agent != first.agent || after.everProjected != first.everProjected {
		t.Errorf("cut after the link removal = %+v, want the notes carried forward from %+v", after, first)
	}
}

// TestNotesStatePublishesTheEverProjectedTransitionWithoutStagedValues stages
// a note the way a mutator does before its save, then records the projection.
// The ever-projected flag must reach readers while the staged note must not:
// the transition advances only the flag on the committed cut.
func TestNotesStatePublishesTheEverProjectedTransitionWithoutStagedValues(t *testing.T) {
	n := newNotesState()
	if mustPublished(n, t).everProjected {
		t.Fatal("seeded cut is already ever-projected")
	}

	n.agent = "tentative agent note"
	if !n.recordProjection("<shared-notes>\npopulated\n</shared-notes>") {
		t.Error("first projection was not recorded")
	}
	n.publishProjected()

	published := mustPublished(n, t)
	if !published.everProjected {
		t.Errorf("cut after the projection = %+v, want the ever-projected transition published", published)
	}
	if published.agent != "committed agent note" {
		t.Errorf("cut carried the staged agent note %q, want the committed %q", published.agent, "committed agent note")
	}
}

// TestNotesStateTransitionToEmptyStillProjects covers the cleared-marker rule at
// the owner's boundary: once a populated store empties, the projection record
// advances so the next projection re-emits instead of staying silent.
func TestNotesStateTransitionToEmptyStillProjects(t *testing.T) {
	s := &Session{}
	n := &s.notes
	human := "saved"
	n.agent = "agent"
	n.urls = []schema.SessionURL{{ID: "u1", URL: "https://saved.test/"}}
	n.commit(n.staged(), &human)
	if !n.recordProjection(s.notesContextBlock()) {
		t.Fatal("populated projection was not recorded")
	}
	n.publishProjected()
	n.agent = ""
	n.urls = nil
	cleared := ""
	n.commit(n.staged(), &cleared)

	if block := s.notesContextBlock(); block == "" || !n.recordProjection(block) || n.recordProjection(block) {
		t.Error("clearing the last note must project the empty store exactly once")
	}
	cut := mustPublished(n, t)
	if cut.human != "" || cut.agent != "" || len(cut.urls) != 0 || !cut.everProjected {
		t.Errorf("cut after the store emptied = %+v, want empty values with the flag still set", cut)
	}
}

// TestNotesStateCompactionResetForcesTheNextProjection clears the record the
// way a checkpoint does; the next projection appends again instead of staying
// silent on state the model can no longer see.
func TestNotesStateCompactionResetForcesTheNextProjection(t *testing.T) {
	n := newNotesState()
	block := "<shared-notes>\npopulated\n</shared-notes>"
	if !n.recordProjection(block) {
		t.Fatal("first projection was not recorded")
	}
	if n.recordProjection(block) {
		t.Fatal("unchanged projection appended again")
	}

	n.resetAfterCompaction()
	if !n.recordProjection(block) {
		t.Error("projection after the compaction reset stayed silent")
	}
}

// TestNotesStatePublishCarriesTheHumanNoteForward pins that an agent-note or
// link commit never disturbs the human note: it is carried from the
// previously published cut, because the mutation store alone writes it.
func TestNotesStatePublishCarriesTheHumanNoteForward(t *testing.T) {
	n := newNotesState()
	n.agent = "next agent note"
	n.commit(n.staged(), nil)
	if got := mustPublished(n, t); got.human != "committed human note" {
		t.Errorf("human note after an agent-note commit = %q, want carried forward", got.human)
	}

	cleared := ""
	n.commit(n.staged(), &cleared)
	n.agent = "another agent note"
	n.commit(n.staged(), nil)
	if got := mustPublished(n, t); got.human != "" {
		t.Errorf("agent-note commit resurrected a cleared human note: %q", got.human)
	}
}

// TestNotesStateUnpublishedOwnerFallsBackToTheStagedStore pins the zero value:
// a session that never published a cut reads its staged store and the caller's
// human note, as every reader did before the cut existed.
func TestNotesStateUnpublishedOwnerFallsBackToTheStagedStore(t *testing.T) {
	n := &notesState{agent: "live agent note", urls: []schema.SessionURL{{ID: "u1", URL: "https://live.test/a"}}, everProjected: true, lastProjected: "x"}
	if cut, ok := n.snapshot(); ok {
		t.Errorf("unpublished snapshot = %+v, want no committed cut", cut)
	}
	if staged := n.staged(); staged.agent != "live agent note" || !staged.everProjected {
		t.Errorf("staged store = %+v, want the seeded values", staged)
	}
}

// mustPublished reads the owner's committed cut, failing when none exists.
func mustPublished(n *notesState, t *testing.T) committedNotesState {
	t.Helper()
	cut, ok := n.snapshot()
	if !ok {
		t.Fatal("no committed cut published")
	}
	return cut
}
