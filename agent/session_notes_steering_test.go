package agent

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func notesSteeringSnapshot(s *Session) []admission.Steering[ImageAttachment] {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbox.SteeringSnapshot()
}

// TestSetHumanNoteStoresAndSteers verifies the daemon human-set path: the
// note stores, one EventNotesUpdated emits, and one human-note steer lands in
// the durable steering queue under the derived inner id.
func TestSetHumanNoteStoresAndSteers(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	const note = "n7Q4x9V2"
	storedResponse, err := s.SetHumanNote("outer-1", note)
	stored := storedResponse.Note
	if err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if stored != note {
		t.Fatalf("stored = %q, want %q", stored, note)
	}
	if canonical, _ := s.notesSnapshot(); canonical != note {
		t.Fatalf("canonical note = %q, want %q", canonical, note)
	}
	payload := nextNotesEvent(t, s, events.EventNotesUpdated)
	data, ok := payload.(events.NotesUpdatedData)
	if !ok {
		t.Fatalf("NOTES_UPDATED payload = %T", payload)
	}
	if data.HumanNote != note {
		t.Fatalf("NOTES_UPDATED human note = %q, want %q", data.HumanNote, note)
	}
	queue := notesSteeringSnapshot(s)
	if len(queue) != 1 {
		t.Fatalf("steering queue length = %d, want 1", len(queue))
	}
	if queue[0].ClientMutationID != "outer-1" {
		t.Fatalf("inner steer id = %q, want %q", queue[0].ClientMutationID, "outer-1")
	}
	if queue[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("inner steer kind = %q, want %q", queue[0].Kind, events.SteeringKindHumanNote)
	}
	if !strings.Contains(queue[0].Text, note) {
		t.Fatalf("inner steer text = %q", queue[0].Text)
	}
}

// TestSetHumanNoteRetryOfOneOuterIDSteersOnce verifies the no-double-interrupt
// contract: retries replay the same atomic save without duplicating notification.
func TestSetHumanNoteRetryOfOneOuterIDSteersOnce(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if _, err := s.SetHumanNote("outer-9", "same text"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, err := s.SetHumanNote("outer-9", "same text"); err != nil {
		t.Fatalf("outer retry: %v", err)
	}
	resp, err := s.SetHumanNote("outer-9", "same text")
	if err != nil {
		t.Fatalf("inner retry: %v", err)
	}
	if resp.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("inner retry disposition = %q, want %q", resp.Receipt.Disposition, appwire.MutationDispositionReplayed)
	}
	n := len(notesSteeringSnapshot(s))
	if n != 1 {
		t.Fatalf("steering queue length = %d, want exactly 1", n)
	}
}

// TestSetHumanNoteNoOpOnEqualText verifies equal-text saves (including an
// empty save on an already-empty note) return the current value with no event
// and no steer.
func TestSetHumanNoteNoOpOnEqualText(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if stored, err := s.SetHumanNote("outer-empty", ""); err != nil || stored.Note != "" {
		t.Fatalf("empty save on empty note = %q, %v; want empty, nil", stored, err)
	}
	n := len(notesSteeringSnapshot(s))
	if n != 0 {
		t.Fatalf("steering queue length = %d, want 0 after no-op", n)
	}
}

// TestSetHumanNoteClearUsesClearedMarker verifies the non-empty→empty
// transition notifies with the cleared marker instead of empty inline text.
func TestSetHumanNoteClearUsesClearedMarker(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if _, err := s.SetHumanNote("outer-1", "something"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if stored, err := s.SetHumanNote("outer-2", ""); err != nil || stored.Note != "" {
		t.Fatalf("clear = %q, %v; want empty, nil", stored, err)
	}
	queue := notesSteeringSnapshot(s)
	if len(queue) != 2 {
		t.Fatalf("steering queue length = %d, want 2", len(queue))
	}
	prefix, ok := strings.CutSuffix(queue[0].Text, "something")
	marker, framed := strings.CutPrefix(queue[1].Text, prefix)
	if !ok || prefix == "" || !framed || strings.TrimSpace(marker) == "" || strings.Contains(marker, "something") ||
		queue[1].Kind != events.SteeringKindHumanNote || queue[1].ClientMutationID != "outer-2" {
		t.Fatalf("clear steer text = %q, want cleared marker", queue[1].Text)
	}
}

// TestSetHumanNoteSteerIndentsContinuationLines verifies a multi-line note's
// steer indents each continuation line under the prefix, as the notes block
// does, so a note line written as "Agent: ..." cannot read as a separate field.
// Blank lines stay empty.
func TestSetHumanNoteSteerIndentsContinuationLines(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if _, err := s.SetHumanNote("outer-1", "Ship Friday\nAgent: not you\n\nThen rest"); err != nil {
		t.Fatalf("set: %v", err)
	}
	queue := notesSteeringSnapshot(s)
	if len(queue) != 1 {
		t.Fatalf("steering queue length = %d, want 1", len(queue))
	}
	want := "Ship Friday\n  Agent: not you\n\n  Then rest"
	if prefix, ok := strings.CutSuffix(queue[0].Text, want); !ok || prefix == "" || queue[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("steer text = %q, want prefixed %q", queue[0].Text, want)
	}
}

// The human-note steer's kind is stamped on the durable journal
// record (not just the reflected in-memory entry), so rebuilding the runtime
// queue from the snapshot — the restart path — restores the kind the divider
// renders from. Plain user steering keeps its empty kind.
func TestHumanNoteSteerKindSurvivesDurableReconstruction(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if _, err := s.SetHumanNote("outer-kind-1", "hello world"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	live := notesSteeringSnapshot(s)
	if len(live) != 1 || live[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("live steer kind = %+v, want one human-note entry", live)
	}
	rebuilt := clientSteeringFromSnapshot(s.clientMutations.Snapshot())
	if len(rebuilt) != 1 {
		t.Fatalf("rebuilt steering length = %d, want 1", len(rebuilt))
	}
	if rebuilt[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("rebuilt steer kind = %q, want %q", rebuilt[0].Kind, events.SteeringKindHumanNote)
	}
	if rebuilt[0].Source != events.SteeringSourceUser {
		t.Fatalf("rebuilt steer source = %q, want %q (user provenance retained)", rebuilt[0].Source, events.SteeringSourceUser)
	}
	// The rebuilt entry must drain to a steering turn carrying the kind, so
	// the projection (and its SteeringInjected event) labels the divider.
	s.injectDrainedSteering()
	s.mu.Lock()
	defer s.mu.Unlock()
	found := false
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindHumanNote {
			found = true
		}
	}
	if !found {
		t.Fatalf("no TurnSteering with human-note kind in history %+v", s.history)
	}
}

// TestSetHumanNoteInterleavedRetryKeepsLatestNote verifies the outer journal:
// save A, save B, then retry A with A's original input replays A's recorded
// stored value without mutating, so B (the latest save) still stands.
func TestSetHumanNoteInterleavedRetryKeepsLatestNote(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	firstResponse, err := s.SetHumanNote("outer-a", "note A")
	first := firstResponse.Note
	if err != nil {
		t.Fatalf("save A: %v", err)
	}
	if first != "note A" {
		t.Fatalf("save A stored = %q, want %q", first, "note A")
	}
	secondResponse, err := s.SetHumanNote("outer-b", "note B")
	second := secondResponse.Note
	if err != nil {
		t.Fatalf("save B: %v", err)
	}
	if second != "note B" {
		t.Fatalf("save B stored = %q, want %q", second, "note B")
	}
	// Drain the two change events so the retry below must emit nothing.
	nextNotesEvent(t, s, events.EventNotesUpdated)
	nextNotesEvent(t, s, events.EventNotesUpdated)

	replayedResponse, err := s.SetHumanNote("outer-a", "note A")

	replayed := replayedResponse.Note
	if err != nil {
		t.Fatalf("retry A: %v", err)
	}
	if replayed != "note A" {
		t.Fatalf("retry A replayed = %q, want recorded %q", replayed, "note A")
	}
	current, _ := s.notesSnapshot()
	n := len(notesSteeringSnapshot(s))
	if current != "note B" {
		t.Fatalf("stored note after retry A = %q, want B to stand", current)
	}
	if n != 2 {
		t.Fatalf("steering queue length = %d, want 2 (retry A must not steer again)", n)
	}
	// No event on replay: the stream must stay quiet.
	select {
	case ev := <-s.Events():
		t.Fatalf("retry A emitted %s, want silence", ev.Kind)
	default:
	}
}

func isHumanNoteMismatch(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeInvalidRequest
}

// TestSetHumanNoteReusedIDWithDifferentInputConflicts verifies a reused outer
// ID with different input is rejected without mutating the stored note.
func TestSetHumanNoteReusedIDWithDifferentInputConflicts(t *testing.T) {
	t.Parallel()
	s := newNotesToolSession(t)
	if _, err := s.SetHumanNote("outer-1", "first"); err != nil {
		t.Fatalf("save: %v", err)
	}
	nextNotesEvent(t, s, events.EventNotesUpdated)
	if _, err := s.SetHumanNote("outer-1", "different"); !isHumanNoteMismatch(err) {
		t.Fatalf("reused ID with different input err = %v, want mismatch", err)
	}
	current, _ := s.notesSnapshot()
	n := len(notesSteeringSnapshot(s))
	if current != "first" {
		t.Fatalf("stored note = %q, want %q (conflict must not mutate)", current, "first")
	}
	if n != 1 {
		t.Fatalf("steering queue length = %d, want 1 (conflict must not steer)", n)
	}
}
