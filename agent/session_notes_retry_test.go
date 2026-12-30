package agent

import (
	"fmt"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func TestSetHumanNoteJournalFaultRetryDeliversWithoutRewrite(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", " note\nvalue ")
	if note, _ := s.notesSnapshot(); note != "note\nvalue" {
		t.Fatalf("committed note = %q", note)
	}
	reloadHumanNoteStore(t, s)
	replay, err := s.SetHumanNote("save", " note\nvalue ")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Note != "note\nvalue" || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay = %+v", replay)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("retry duplicated notification")
	}
}

func TestSetHumanNoteJournalFaultInterveningSaveKeepsNewer(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", "note A")
	reloadHumanNoteStore(t, s)
	if _, err := s.SetHumanNote("newer", "note B"); err != nil {
		t.Fatal(err)
	}
	replay, err := s.SetHumanNote("save", "note A")
	if err != nil {
		t.Fatal(err)
	}
	if replay.Note != "note A" {
		t.Fatalf("recorded response = %+v", replay)
	}
	if note, _ := s.notesSnapshot(); note != "note B" {
		t.Fatalf("retry reverted note to %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 2 {
		t.Fatal("retry duplicated notification")
	}
}

func TestHumanNoteCommittedErrorPublishesAcceptance(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	for len(s.Events()) > 0 {
		<-s.Events()
	}
	saveHumanNoteWithLostResponse(t, s, "save", "sentinel")
	updates := 0
	for len(s.Events()) > 0 {
		event := <-s.Events()
		if event.Kind == events.EventNotesUpdated {
			data, ok := event.Data.(events.NotesUpdatedData)
			if !ok || data.HumanNote != "sentinel" {
				t.Fatalf("publication = %+v", event.Data)
			}
			updates++
		}
	}
	if updates != 1 {
		t.Fatalf("committed save published %d updates, want 1", updates)
	}
	if queue := s.SteeringQueueSnapshot(); len(queue) != 1 {
		t.Fatalf("committed save reflected %d notifications", len(queue))
	}
}

// A definite refusal records no write; a fresh request after the fence lifts
// can accept the note. Reusing the rejected ID remains a definite rejection.
func TestSetHumanNoteFreshIDAfterRefusal(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("first", "sentinel"); !isHumanNoteConflict(err) {
		t.Fatalf("refusal = %v", err)
	}
	if note, _ := s.notesSnapshot(); note != "" {
		t.Fatalf("refusal stored %q", note)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.InterruptFence = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("first", "sentinel"); !isHumanNoteConflict(err) {
		t.Fatalf("rejected replay = %v", err)
	}
	if _, err := s.SetHumanNote("second", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("third", "sentinel"); err != nil {
		t.Fatal(err)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "second" {
		t.Fatalf("notification = %v", got)
	}
}

func TestSetHumanNoteFreshIDAfterUncertainCommit(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "first", "sentinel")
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("second", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("noop = %+v", response)
	}
	if got := s.clientMutations.Snapshot().SteeringOrder; len(got) != 1 || got[0] != "first" {
		t.Fatalf("notification = %v", got)
	}
}

func TestSetHumanNoteFreshIDDifferentValueKeepsNewer(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	if _, err := s.SetHumanNote("first", "A"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("second", "B"); err != nil {
		t.Fatal(err)
	}
	response, err := s.SetHumanNote("third", "A")
	if err != nil {
		t.Fatal(err)
	}
	if response.Note != "A" {
		t.Fatalf("new write = %+v", response)
	}
	if note, _ := s.notesSnapshot(); note != "A" {
		t.Fatalf("new write did not win: %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 3 {
		t.Fatal("distinct transition lost notification")
	}
}

func TestHumanNoteConcurrentSameValueNotifiesOnce(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			response, err := s.SetHumanNote(fmt.Sprintf("save-%d", i), " shared\nvalue ")
			if err != nil {
				t.Error(err)
				return
			}
			if response.Note != "shared\nvalue" {
				t.Errorf("response = %+v", response)
			}
		})
	}
	wg.Wait()
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.Journal) != 8 || len(snapshot.PendingExecutions) != 1 || len(snapshot.SteeringOrder) != 1 {
		t.Fatalf("same-value saves = %d records, %v steering", len(snapshot.Journal), snapshot.SteeringOrder)
	}
	updates := 0
	for len(s.Events()) > 0 {
		if ev := <-s.Events(); ev.Kind == events.EventNotesUpdated {
			updates++
		}
	}
	if updates != 1 {
		t.Fatalf("same-value updates = %d", updates)
	}
	reloadHumanNoteStore(t, s)
	if note, _ := s.notesSnapshot(); note != "shared\nvalue" {
		t.Fatalf("restored note = %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("restore duplicated notification")
	}
}
