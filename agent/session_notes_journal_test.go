package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func fenceHumanNoteSaves(t *testing.T, s *Session) {
	t.Helper()
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "stop"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestHumanNoteFenceRejectsWholeSave(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("save crossed the interrupt fence")
	}
	human, _ := s.notesSnapshot()
	if human != "" {
		t.Fatalf("refused save changed note to %q", human)
	}
	if n := len(s.clientMutations.Snapshot().SteeringOrder); n != 0 {
		t.Fatalf("refused save queued %d notifications", n)
	}
}

func TestHumanNoteAtomicDurability(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"reservation", "before-effect", "after-effect"} {
		t.Run(boundary, func(t *testing.T) {
			s := newDurableHumanNoteSession(t)
			if _, err := s.SetHumanNote("initial", "old"); err != nil {
				t.Fatal(err)
			}
			fault := func() error { return errors.New("filesystem boundary") }
			switch boundary {
			case "reservation":
				s.clientMutations.Faults.AfterReservation = fault
			case "before-effect":
				s.clientMutations.Faults.BeforeEffectSnapshotRename = fault
			case "after-effect":
				s.clientMutations.Faults.AfterEffectSnapshotRename = fault
			}
			if _, err := s.SetHumanNote("save", " new\nvalue "); err == nil {
				t.Fatal("fault was not reported")
			}
			disk, err := mutationstore.Load(afero.NewOsFs(), s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			want, count := "old", 1
			if boundary == "after-effect" {
				want, count = "new\nvalue", 2
			}
			if disk.HumanNote == nil || *disk.HumanNote != want || len(disk.SteeringOrder) != count {
				t.Fatalf("disk note/steering = %+v / %v; want %q / %d", disk.HumanNote, disk.SteeringOrder, want, count)
			}
			if live, _ := s.notesSnapshot(); live != want {
				t.Fatalf("live = %q, want %q", live, want)
			}
			if got := s.Meta().HumanNote; got != want {
				t.Fatalf("meta = %q, want %q", got, want)
			}
			reloadHumanNoteStore(t, s)
			response, err := s.SetHumanNote("save", " new\nvalue ")
			if err != nil {
				t.Fatal(err)
			}
			if response.Note != "new\nvalue" || response.Receipt.ClientMutationID != "save" {
				t.Fatalf("response = %+v", response)
			}
			if _, err := s.SetHumanNote("newer", "latest"); err != nil {
				t.Fatal(err)
			}
			replay, err := s.SetHumanNote("save", " new\nvalue ")
			if err != nil {
				t.Fatal(err)
			}
			if replay.Note != "new\nvalue" || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("replay = %+v", replay)
			}
			if live, _ := s.notesSnapshot(); live != "latest" {
				t.Fatalf("retry reverted note: %q", live)
			}
			disk, err = mutationstore.Load(afero.NewOsFs(), s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			if len(disk.SteeringOrder) != 3 || len(disk.Journal) != 3 {
				t.Fatalf("duplicate transaction: %+v", disk.SteeringOrder)
			}
			if disk.Journal["save"].SteeringKind != events.SteeringKindHumanNote {
				t.Fatal("durable human-note kind missing")
			}
		})
	}
}

func TestHumanNoteRecoveryChecksEffectFence(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	s.clientMutations.Faults.AfterReservation = func() error { return errors.New("reservation crash") }
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("missing reservation fault")
	}
	store, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.clientMutations = store
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("recovery bypassed effect fence")
	}
	if human, _ := s.notesSnapshot(); human != "" {
		t.Fatalf("refused recovery stored %q", human)
	}
	if len(store.Snapshot().SteeringOrder) != 0 {
		t.Fatal("refused recovery queued notification")
	}
}

func TestHumanNoteRestoreCanonicalFixtures(t *testing.T) {
	t.Parallel()
	for _, note := range []string{"saved-sentinel", ""} {
		t.Run(note, func(t *testing.T) {
			s := newNotesToolSession(t)
			meta := s.Meta()
			meta.HumanNote = "stale-sentinel"
			stateDir := t.TempDir()
			path := mutationstore.FilePath(stateDir, meta.ID)
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			data := []byte(fmt.Sprintf(`{"version":1,"session_id":%q,"human_note":%q,"accepted_turns":0,"journal":{},"input_queue":[],"queue_revision":0,"next_turn_sequence":0,"next_queue_entry_sequence":0,"budget_reservations":{},"pending_executions":{}}`, meta.ID, note))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			read, present, err := ReadCanonicalHumanNote(stateDir, meta.ID)
			if err != nil || !present || read != note {
				t.Fatalf("read = %q, %v, %v", read, present, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, data) {
				t.Fatal("read helper rewrote journal")
			}
			restored, err := RestoreSessionFromMeta(s.client, s.profile, s.env, meta, stateDir)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if got := restored.Meta().HumanNote; got != note {
				t.Fatalf("restored metadata = %q, want %q", got, note)
			}
			if got, _ := restored.notesSnapshot(); got != note {
				t.Fatalf("restored notes = %q, want %q", got, note)
			}
			context := restored.notesContextBlock()
			if strings.Contains(context, "stale-sentinel") {
				t.Fatal("model context includes stale metadata sentinel")
			}
			if note != "" && !strings.Contains(context, note) {
				t.Fatal("committed sentinel missing from model context")
			}
			snapshot := restored.clientMutations.Snapshot()
			*snapshot.HumanNote = "mutated copy"
			if got, _ := restored.notesSnapshot(); got != note {
				t.Fatal("snapshot clone aliases canonical authority")
			}
		})
	}
}

// A refused atomic save changes neither storage nor publication.
func TestSetHumanNoteRefusalDoesNotPublish(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "note one"); !isHumanNoteConflict(err) {
		t.Fatalf("refusal = %v", err)
	}
	if note, _ := s.notesSnapshot(); note != "" {
		t.Fatalf("refused note = %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 0 {
		t.Fatal("refused save queued notification")
	}
	for len(s.Events()) > 0 {
		if ev := <-s.Events(); ev.Kind == events.EventNotesUpdated || ev.Kind == events.EventSteeringInjected {
			t.Fatalf("refused save emitted %s", ev.Kind)
		}
	}
}

func TestSetHumanNoteRejectedReplayKeepsNewer(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	fenceHumanNoteSaves(t, s)
	if _, err := s.SetHumanNote("save", "old"); !isHumanNoteConflict(err) {
		t.Fatalf("refusal = %v", err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error { snapshot.InterruptFence = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("newer", "latest"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHumanNote("save", "old"); !isHumanNoteConflict(err) {
		t.Fatalf("rejected replay = %v", err)
	}
	if note, _ := s.notesSnapshot(); note != "latest" {
		t.Fatalf("rejected retry changed note to %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("rejected retry queued notification")
	}
}

// TestNotesPersistenceFailureBlocksSuccessJournal verifies F4: a metadata
// persistence failure surfaces with no success journaled: human-note journal
// persistence and URL metadata persistence each use their actual filesystem seam.
func TestNotesPersistenceFailureBlocksSuccessJournal(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	injected := errors.New("injected meta save failure")
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return injected }
	s.cfg.testOnly.notesAutoSaveFault = func() error { return injected }
	if _, err := s.SetHumanNote("outer-f4a", "doomed note"); err == nil {
		t.Fatalf("human save err = %v, want injected failure", err)
	}
	if _, ok := s.clientMutations.Snapshot().Journal["outer-f4a"]; !ok {
		t.Fatalf("outer record missing after failed save (reservation must survive for retry)")
	} else if s.clientMutations.Snapshot().Journal["outer-f4a"].OperationState == mutationstore.OperationApplied {
		t.Fatalf("failed save journaled applied success")
	}
	s.clientMutations.Faults = mutationstore.Faults{}
	entry, err := s.addSessionURL("https://x.test/y", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := s.RemoveSessionURL("outer-f4b", entry.ID); !errors.Is(err, injected) {
		t.Fatalf("url remove err = %v, want injected failure", err)
	}
	if rec, ok := s.clientMutations.Snapshot().Journal["outer-f4b"]; ok &&
		rec.OperationState == mutationstore.OperationApplied {
		t.Fatalf("failed url remove journaled applied success")
	}
	// Recovery completes the durable write: with the fault cleared, the
	// still-owned reservation's retry persists and journals success.
	s.cfg.testOnly.notesAutoSaveFault = nil
	if _, err := s.SetHumanNote("outer-f4a", "doomed note"); err != nil {
		t.Fatalf("retry after fault cleared: %v", err)
	}
	if rec := s.clientMutations.Snapshot().Journal["outer-f4a"]; rec.OperationState != mutationstore.OperationApplied {
		t.Fatalf("retry state = %q, want applied", rec.OperationState)
	}
}

func TestFailedNoteSaveRetryDelivers(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("failed rename") }
	if _, err := s.SetHumanNote("save", "sentinel"); err == nil {
		t.Fatal("missing fault")
	}
	if note, _ := s.notesSnapshot(); note != "" {
		t.Fatalf("failed save stored %q", note)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 0 {
		t.Fatal("failed save queued notification")
	}
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("save", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Note != "sentinel" {
		t.Fatalf("retry = %+v", response)
	}
	if len(s.clientMutations.Snapshot().SteeringOrder) != 1 {
		t.Fatal("retry lost or duplicated notification")
	}
	nextNotesEvent(t, s, events.EventNotesUpdated)
}

func TestNotesSingleIdentitySurvivesAcceptedRestart(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	saveHumanNoteWithLostResponse(t, s, "save", "sentinel")
	reloadHumanNoteStore(t, s)
	response, err := s.SetHumanNote("save", "sentinel")
	if err != nil {
		t.Fatal(err)
	}
	if response.Receipt.ClientMutationID != "save" {
		t.Fatalf("receipt = %+v", response.Receipt)
	}
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.Journal) != 1 || len(snapshot.SteeringOrder) != 1 || snapshot.SteeringOrder[0] != "save" {
		t.Fatalf("nested or duplicate mutation: %v", snapshot.SteeringOrder)
	}
	rebuilt := clientSteeringFromSnapshot(snapshot)
	if len(rebuilt) != 1 || rebuilt[0].ClientMutationID != "save" || rebuilt[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("rebuilt steering = %+v", rebuilt)
	}
}
