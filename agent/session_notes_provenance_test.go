package agent

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func notesSteeringSnapshot(s *Session) []admission.Steering[ImageAttachment] {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inbox.SteeringSnapshot()
}

// Human-note steering acceptance, retry and queue lifecycle.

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

// Steer provenance rebuilt from the journal, restored history and the legacy
// write-path fallback.

// A kindless ordinary steering record rebuilt from the durable journal must keep
// every byte the user typed, even when the text imitates the exact shape a
// shared-notes update writes. The journal record persists the mutation method,
// and turn/steer is not notes/human/set, so provenance decides and the
// note-origin guess never strips a normal steer.
func TestRestoredKindlessOrdinarySteerWithNotePrefixKeepsBytes(t *testing.T) {
	t.Parallel()
	s := newDurableHumanNoteSession(t)
	const text = "human updated their whiteboard: \x1b[31mred\x1b[0m bytes"

	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodSteer, "cm-steer", appwire.TurnSteerParams{
			ClientMutationID: "cm-steer",
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		})
		snapshot.Journal["cm-steer"] = mutationstore.Record{
			ClientMutationID:  req.ClientMutationID,
			Method:            req.Method,
			Payload:           req.Payload,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationApplied,
			ExecutionState:    "accepted",
			ProjectionState:   appwire.MutationProjectionPending,
			AttemptGeneration: 1,
		}
		snapshot.PendingExecutions["cm-steer"] = appwire.PendingMutation{
			ClientMutationID: "cm-steer",
			Method:           mutationstore.MethodSteer,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
			ExecutionState:   "accepted",
		}
		snapshot.SteeringOrder = append(snapshot.SteeringOrder, "cm-steer")
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Re-read the journal from disk and rebuild the runtime queue, the restart
	// path that produced the finding.
	reloadHumanNoteStore(t, s)
	s.mu.Lock()
	queue := s.inbox.SteeringSnapshot()
	s.mu.Unlock()
	if len(queue) != 1 {
		t.Fatalf("restored steering queue = %+v, want one entry", queue)
	}
	if queue[0].Text != text {
		t.Fatalf("restored ordinary steer = %q, want it verbatim (%q)", queue[0].Text, text)
	}
	if !strings.ContainsRune(queue[0].Text, '\x1b') {
		t.Fatalf("restored ordinary steer lost its control bytes: %q", queue[0].Text)
	}
}

// A kindless note-origin record persisted before SteeringKind existed still
// normalizes: notes/human/set is the persisted mutation method, so provenance
// proves the text came from the whiteboard and the load path strips it.
func TestRebuiltKindlessNoteSteerWithMethodStillNormalizes(t *testing.T) {
	t.Parallel()
	snapshot := mutationstore.Snapshot{
		SteeringOrder: []string{"cm-note"},
		Journal: map[string]mutationstore.Record{
			"cm-note": {ClientMutationID: "cm-note", Method: mutationstore.MethodNotesHumanSet, ExecutionState: "accepted"},
		},
		PendingExecutions: mutationstore.PendingExecutions{
			"cm-note": appwire.PendingMutation{
				ExecutionState: "accepted",
				Input:          []appwire.InputItem{{Type: "text", Text: "human updated their whiteboard: \x1b[31mnote\x1b[0m"}},
			},
		},
	}

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	if strings.ContainsRune(entries[0].Text, '\x1b') {
		t.Fatalf("kindless note-origin steer was not normalized: %q", entries[0].Text)
	}
	if !strings.Contains(entries[0].Text, "note") {
		t.Fatalf("kindless note-origin steer lost its content: %q", entries[0].Text)
	}
	// The kind follows the same evidence: the entry (and the steering/injected
	// event derived from it) carries the note label, not an empty kind.
	if entries[0].Kind != events.SteeringKindHumanNote {
		t.Fatalf("kindless note-origin steer kind = %q, want %q", entries[0].Kind, events.SteeringKindHumanNote)
	}
}

// A record older than both SteeringKind and a usable method has no provenance at
// all, so the write-path text shape remains the only marker: a prefix-shaped
// entry still normalizes, while text that does not imitate the shape keeps its
// bytes. This pins the fallback that must survive for truly old records.
func TestRebuiltSteerWithoutProvenanceKeepsPrefixFallback(t *testing.T) {
	t.Parallel()
	rebuild := func(text string) string {
		snapshot := mutationstore.Snapshot{
			SteeringOrder: []string{"cm-legacy"},
			Journal:       map[string]mutationstore.Record{"cm-legacy": {ClientMutationID: "cm-legacy"}},
			PendingExecutions: mutationstore.PendingExecutions{
				"cm-legacy": appwire.PendingMutation{
					ExecutionState: "accepted",
					Input:          []appwire.InputItem{{Type: "text", Text: text}},
				},
			},
		}
		entries := clientSteeringFromSnapshot(snapshot)
		if len(entries) != 1 {
			t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
		}
		return entries[0].Text
	}

	if got := rebuild("human updated their whiteboard: \x1b[31mlegacy\x1b[0m"); strings.ContainsRune(got, '\x1b') {
		t.Fatalf("provenance-free prefix-shaped steer was not normalized: %q", got)
	}
	const ordinary = "run the tests\twith \x1b[31mred\x1b[0m lines"
	if got := rebuild(ordinary); got != ordinary {
		t.Fatalf("provenance-free ordinary steer = %q, want it verbatim (%q)", got, ordinary)
	}
}

// The history copy handed to a resumed request or an inherited prefix is escaped
// from the turns alone, so a kindless steering turn keeps no kind to decide it.
// The journal record that wrote the turn says what it was and is still on disk
// when the copy is rebuilt, so the copy consults it exactly as the rebuilt queue
// entry does: an ordinary steer whose text imitates the note prefix keeps every
// byte, and a note-origin entry whose text lost the write-path shape still
// normalizes. Only a record that persisted neither field keeps the shape
// fallback.
func TestRestoredHistoryCopyKeepsOrdinarySteerThatImitatesTheNotePrefix(t *testing.T) {
	t.Parallel()
	const sessionID = "01KNOTEPROVENANCEESCAPE000"
	const text = "human updated their whiteboard: \x1b[31mred\x1b[0m bytes"
	stateDir := t.TempDir()

	// The record an ordinary client steer leaves in the journal: the mutation
	// method names the steer, and the steer was incorporated before the restart.
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodSteer, "cm-steer", appwire.TurnSteerParams{
			ClientMutationID: "cm-steer",
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		})
		snapshot.Journal["cm-steer"] = mutationstore.Record{
			ClientMutationID:  "cm-steer",
			Method:            mutationstore.MethodSteer,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationTerminal,
			ExecutionState:    "incorporated",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	meta := notesRestoreMeta(sessionID)
	transcripttest.SeedTranscript(t, stateDir, meta, schema.Turn{
		Kind:             schema.TurnSteering,
		ClientMutationID: "cm-steer",
		Message:          llm.User(text),
	})
	restored := restoreSeededNotesSession(t, stateDir, meta)

	if got := modelBoundText(restored); !strings.Contains(got, text) {
		t.Fatalf("restored model context = %q, want the ordinary steer verbatim (%q)", got, text)
	}
}

// The steer method decides, whatever an id spells: a steer whose id ends in the
// retired derivation keeps every byte the user typed and its empty kind, because
// nothing but a recorded kind or method is evidence (see conversation.SteeringOriginFromJournal).
func TestRebuiltSteerWithNoteSteerSuffixButNoOuterRecordKeepsBytes(t *testing.T) {
	t.Parallel()
	const id = "cm-impostor/note-steer"
	const text = "human updated their whiteboard: \x1b[31mtyped\x1b[0m bytes"
	snapshot := mutationstore.Snapshot{
		SteeringOrder: []string{id},
		Journal: map[string]mutationstore.Record{
			id: {ClientMutationID: id, Method: mutationstore.MethodSteer, ExecutionState: "accepted"},
		},
		PendingExecutions: mutationstore.PendingExecutions{
			id: appwire.PendingMutation{
				ExecutionState: "accepted",
				Input:          []appwire.InputItem{{Type: "text", Text: text}},
			},
		},
	}

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	if entries[0].Text != text {
		t.Fatalf("unproven steer = %q, want it verbatim (%q)", entries[0].Text, text)
	}
	if entries[0].Kind != "" {
		t.Fatalf("unproven steer kind = %q, want the recorded empty kind", entries[0].Kind)
	}
}

// A note record beside a steer is not evidence about that steer: the note write's
// own record carries the note kind (or, when it changed nothing, a kindless
// notes/human/set), and no rule reads it to classify another mutation's record, so
// a steer whose id merely imitates an old derivation keeps its bytes and its empty
// kind.
func TestRebuiltSteerImitatingTheGrammarBesideAModernNoteRecordKeepsBytes(t *testing.T) {
	t.Parallel()
	const id = "cm-note/note-steer"
	const text = "human updated their whiteboard: \x1b[31mforged\x1b[0m bytes"
	snapshot := mutationstore.Snapshot{
		SteeringOrder: []string{id},
		Journal: map[string]mutationstore.Record{
			"cm-note": {
				ClientMutationID: "cm-note", Method: mutationstore.MethodNotesHumanSet,
				SteeringKind: events.SteeringKindHumanNote, ExecutionState: "accepted",
			},
			id: {ClientMutationID: id, Method: mutationstore.MethodSteer, ExecutionState: "accepted"},
		},
		PendingExecutions: mutationstore.PendingExecutions{
			id: appwire.PendingMutation{
				ExecutionState: "accepted",
				Input:          []appwire.InputItem{{Type: "text", Text: text}},
			},
		},
	}

	entries := clientSteeringFromSnapshot(snapshot)
	if len(entries) != 1 {
		t.Fatalf("rebuilt %d steering entries, want 1", len(entries))
	}
	if entries[0].Text != text {
		t.Fatalf("steer beside a modern note record = %q, want it verbatim (%q)", entries[0].Text, text)
	}
	if entries[0].Kind != "" {
		t.Fatalf("steer beside a modern note record kind = %q, want the recorded empty kind", entries[0].Kind)
	}
}

// Fork prefixes carry the parent's provenance; a child journal never classifies
// an inherited turn.

// notesRestoreMeta is the session meta restored notes tests seed: the default
// profile and model with no fork provenance.
func notesRestoreMeta(sessionID string) schema.SessionMeta {
	return schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
}

// forkRestoreMeta adds the parent boundary that makes the restored session a
// fork whose first divergenceTurn turns are inherited.
func forkRestoreMeta(sessionID string, divergenceTurn int) schema.SessionMeta {
	meta := notesRestoreMeta(sessionID)
	meta.ParentSessionID = "01KPARENT0000000000000000"
	meta.DivergenceTurn = divergenceTurn
	return meta
}

func seedForkNoteJournal(t *testing.T, stateDir, sessionID string, notesByID map[string]string) {
	t.Helper()
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		for id, note := range notesByID {
			req := testClientMutationRequest(t, mutationstore.MethodNotesHumanSet, id, struct{ Note string }{Note: note})
			snapshot.Journal[id] = mutationstore.Record{
				ClientMutationID:  id,
				Method:            req.Method,
				Payload:           req.Payload,
				PayloadHash:       req.PayloadHash,
				OperationState:    mutationstore.OperationTerminal,
				ExecutionState:    "incorporated",
				ProjectionState:   appwire.MutationProjectionReflected,
				AttemptGeneration: 1,
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// An inherited prefix is decided by its own turns: the child's journal is not in
// reach when a forked session escapes its history, so a child mutation that reuses
// a parent's client mutation id cannot classify a parent's steer. Note-shaped text
// is still normalized by the write-path shape, and a steer that does not imitate
// it keeps every byte.
func TestInheritedHistoryIsEscapedWithoutAJournalInReach(t *testing.T) {
	t.Parallel()
	const id = "cm-parent"
	const ordinary = "run the tests \x1b[31mnow\x1b[0m"
	inherited := []transcript.Entry{
		{Turn: schema.Turn{Kind: schema.TurnSteering, ClientMutationID: id, Message: llm.User("human updated their whiteboard: \x1b[31mnote\x1b[0m")}},
		{Turn: schema.Turn{Kind: schema.TurnSteering, ClientMutationID: id, Message: llm.User(ordinary)}},
	}

	out := escapeInheritedHistory(inherited)
	if len(out) != 2 {
		t.Fatalf("inherited history = %d turns, want 2", len(out))
	}
	if got := out[0].Message.Text(); strings.ContainsRune(got, 0x1b) {
		t.Fatalf("note-shaped inherited steer was not normalized: %q", got)
	}
	if got := out[1].Message.Text(); got != ordinary {
		t.Fatalf("ordinary inherited steer = %q, want it verbatim (%q)", got, ordinary)
	}
}

// A restored fork's inherited prefix belongs to the parent's session, so the
// child's journal must not decide it even when an id collides -- while the
// session's own turns still consult that journal. meta.DivergenceTurn names where
// the child's history diverges, so everything before it is inherited.
func TestRestoredForkEscapesItsInheritedPrefixWithoutTheChildJournal(t *testing.T) {
	t.Parallel()
	const sessionID = "01KRESTOFEPREFIXBOUND00000"
	// The inherited turn's id collides with a child record that claims the note
	// write; the child's own turn has its own note-origin record.
	const inheritedID = "cm-collides"
	const ownID = "cm-own"
	const inheritedText = "run the inherited tests\x1b[31mwith red lines\x1b[0m"
	const ownText = "run the child tests\x1b[31mwith red lines\x1b[0m"
	stateDir := t.TempDir()

	seedForkNoteJournal(t, stateDir, sessionID, map[string]string{inheritedID: "a note this session never wrote", ownID: "own note"})
	// The child diverged after its first turn: one inherited turn precedes it.
	meta := forkRestoreMeta(sessionID, 2)
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: inheritedID, Message: llm.User(inheritedText)},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: ownID, Message: llm.User(ownText)},
	)
	restored := restoreSeededNotesSession(t, stateDir, meta)

	got := modelBoundText(restored)
	if !strings.Contains(got, inheritedText) {
		t.Fatalf("inherited prefix was decided by the child journal: %q", got)
	}
	if strings.Contains(got, ownText) {
		t.Fatalf("the session's own note-origin turn kept its controls: %q", got)
	}
}

// A compacted fork keeps its own turns' provenance: DivergenceTurn indexes the
// full transcript, so a history that resumes partway through it has to shift the
// bound -- otherwise the child's own turns are escaped as if they were the
// parent's, and a kindless note-origin turn keeps its controls.
func TestRestoredCompactedForkKeepsItsOwnTurnProvenance(t *testing.T) {
	t.Parallel()
	const sessionID = "01KCOMPACTEDFORKBOUND00000"
	const ownID = "cm-own-after-compaction"
	const ownText = "run the child tests\x1b[31mwith red lines\x1b[0m"
	stateDir := t.TempDir()

	seedForkNoteJournal(t, stateDir, sessionID, map[string]string{ownID: "own note"})

	// The child's transcript: two inherited turns, a compaction checkpoint, then
	// the child's own steering turn.
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: "cm-parent-one", Message: llm.User("parent one")},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: "cm-parent-two", Message: llm.User("parent two")},
		schema.Turn{Kind: schema.TurnCheckpoint, Message: llm.User("checkpoint the child wrote after inheriting")},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: ownID, Message: llm.User(ownText)},
	)

	// Two inherited turns precede the child's own history.
	meta := forkRestoreMeta(sessionID, 3)
	restored := restoreSeededNotesSession(t, stateDir, meta)

	got := modelBoundText(restored)
	if strings.Contains(got, ownText) {
		t.Fatalf("the child's own note-origin turn kept its controls through a compacted resume: %q", got)
	}
}

// A fork boundary measured against the raw transcript must survive repair: an
// orphaned tool call inside the inherited prefix splices a synthetic result into
// the resumed history, and a boundary that ignores the insertion slides one turn
// early -- handing the prefix's steering turn to the child's journal, whose
// colliding record says note and strips bytes the parent wrote.
func TestRestoredForkBoundaryCountsRepairInsertions(t *testing.T) {
	t.Parallel()
	const sessionID = "01KFORKREPAIRBOUND00000000"
	const collideID = "cm-collide-notes"
	const inheritedText = "keep \x1b[31mthese\x1b[0m parent bytes"
	stateDir := t.TempDir()

	seedForkNoteJournal(t, stateDir, sessionID, map[string]string{collideID: "child note"})

	// The child's transcript. The first three turns are inherited: an assistant
	// turn whose tool call was never answered (repair splices a synthetic result
	// for it before the parent's user turn), the parent's user turn, and a
	// kindless parent steering turn whose id collides with a child note record.
	// The child's own turn follows.
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-orphan", Name: "read_file", Arguments: []byte("{}")}},
		}}},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("parent user turn")},
		schema.Turn{Kind: schema.TurnSteering, ClientMutationID: collideID, Message: llm.User(inheritedText)},
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("child own turn")},
	)

	// Three inherited turns precede the child's own history.
	meta := forkRestoreMeta(sessionID, 4)
	restored := restoreSeededNotesSession(t, stateDir, meta)

	got := modelBoundText(restored)
	if !strings.Contains(got, inheritedText) {
		t.Fatalf("the inherited steer lost bytes to the child's colliding record: %q", got)
	}
}
