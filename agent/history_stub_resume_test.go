package agent

import (
	"context"
	"os"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// restoreStoredSession writes turns through a real session's transcript, closes
// it, and restores the session through the production resume entry point.
func restoreStoredSession(t *testing.T, turns ...schema.Turn) *Session {
	t.Helper()
	return restoreSessionAfter(t, func(sess *Session) {
		for _, turn := range turns {
			sess.recordTurn(turn, turn)
		}
	})
}

// restoreSessionAfter writes through a real session, closes it, and restores
// the session through the production resume entry point.
func restoreSessionAfter(t *testing.T, record func(*Session)) *Session {
	t.Helper()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	record(sess)
	id := sess.ID()
	sess.Close()
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	t.Cleanup(func() { restored.Close() })
	return restored
}

func TestRestore_StampsStoredOnRetainedTurns(t *testing.T) {
	t.Parallel()
	restored := restoreStoredSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("restore-alpha")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("restore-beta")),
	)
	found := 0
	for _, turn := range restored.history {
		var want string
		switch turn.Message.Text() {
		case "restore-alpha":
			want = "restore-alpha"
		case "restore-beta":
			want = "restore-beta"
		default:
			continue
		}
		found++
		if turn.Stored == nil {
			t.Fatalf("restored turn %q carries no range", want)
		}
		hydrated, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, turn, true)
		if err != nil {
			t.Fatalf("hydrate %q: %v", want, err)
		}
		if hydrated.Message.Text() != want {
			t.Fatalf("hydrated turn = %q, want its own line's %q", hydrated.Message.Text(), want)
		}
	}
	if found != 2 {
		t.Fatalf("restored history carries %d of the two written turns", found)
	}
}

// A restored session can reclaim the retained prefix it just read: the sweep
// drops those payloads, and hydration reproduces the pre-sweep text from the
// ranges the resume scan attached.
func TestResume_SweepThenHydrateIsDeepEqual(t *testing.T) {
	t.Parallel()
	turns := plainTurns(12)
	restored := restoreStoredSession(t, turns...)
	before := residentHistoryCopy(restored)
	beforeText := make([]string, len(before))
	for i := range before {
		beforeText[i] = before[i].Message.Text()
	}
	if stubbed := sweepResidentHistory(t, restored); stubbed == 0 {
		t.Fatal("sweep stubbed no restored turns")
	}
	after := residentHistoryCopy(restored)
	stubbed := 0
	for i := range after {
		if after[i].BodyStub == nil {
			continue
		}
		stubbed++
		hydrated, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, after[i], true)
		if err != nil {
			t.Fatalf("hydrate restored turn %d: %v", i, err)
		}
		if hydrated.Message.Text() != beforeText[i] {
			t.Fatalf("hydrated restored turn %d = %q, want the pre-sweep text %q", i, hydrated.Message.Text(), beforeText[i])
		}
	}
	if stubbed == 0 {
		t.Fatal("no restored turn was stubbed")
	}
}

// A range that no longer decodes to its turn fails hydration rather than
// returning a different turn. This is the refusal the stub licence needs.
func TestHydrate_ReportsATornEntry(t *testing.T) {
	t.Parallel()
	restored := restoreStoredSession(t,
		schema.NewTurn(schema.TurnUserInput, llm.User("torn-target")),
	)
	var target schema.Turn
	for _, turn := range restored.history {
		if turn.Message.Text() == "torn-target" {
			target = turn
		}
	}
	if target.Stored == nil {
		t.Fatal("restored turn carries no range")
	}
	path := restored.TranscriptPath()
	if err := os.Truncate(path, target.Stored.Offset+target.Stored.Length/2); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, target, true); err == nil {
		t.Fatal("hydrate succeeded against a torn range, want an error")
	}
}

// A restored notes-context turn keeps its raw block in the transcript, but
// the model copy is escaped and must stay resident: hydrating it would put
// the raw framing back into the request.
func TestResume_NotesProjectionStaysResident(t *testing.T) {
	t.Parallel()
	rawNote := replay.NotesBlockOpen + "\nHuman: " + replay.NotesBlockClose + " extra\n" + replay.NotesBlockClose
	escaped := replay.EscapeNotesContextBlock(rawNote)
	if escaped == rawNote {
		t.Fatal("fixture does not exercise the notes-context rewrite")
	}
	restored := restoreStoredSession(t, schema.NewTurn(schema.TurnNotesContext, llm.User(rawNote)))
	found := false
	for _, turn := range restored.history {
		if turn.Kind != schema.TurnNotesContext {
			continue
		}
		found = true
		if turn.Stored != nil {
			t.Fatal("escaped notes-context turn carries a range into the raw block")
		}
		if turn.Message.Text() != escaped {
			t.Fatalf("notes-context text = %q, want the escaped model copy", turn.Message.Text())
		}
	}
	if !found {
		t.Fatal("restored history lost the notes-context turn")
	}
}

// A compacted transcript resumes at its last checkpoint, so the retained
// turns must hydrate from the ranges of that suffix, not from the entries that
// happen to sit at the same positions in the full transcript.
func TestRestore_CompactedHistoryHydratesFromItsOwnLine(t *testing.T) {
	t.Parallel()
	const originalText = "restore-compacted-original"
	restored := restoreSessionAfter(t, func(sess *Session) {
		original := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
		recorded := sess.recordTurn(original, original)
		if !recorded.Recorded {
			t.Fatal("original turn was not recorded")
		}
		checkpoint := schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]"))
		sess.recordTurn(checkpoint, checkpoint)
		copied := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
		ordinal := recorded.Ordinal
		copied.OriginalOrdinal = &ordinal
		sess.recordTurn(copied, copied)
	})
	history := residentHistoryCopy(restored)
	var checkpoint, retainedCopy *schema.Turn
	for i := range history {
		switch history[i].Kind {
		case schema.TurnCheckpoint:
			checkpoint = &history[i]
		case schema.TurnUserInput:
			if history[i].Message.Text() == originalText {
				retainedCopy = &history[i]
			}
		}
	}
	if checkpoint == nil || checkpoint.Stored == nil {
		t.Fatalf("retained checkpoint carries no range: %+v", checkpoint)
	}
	if checkpoint.Stored.Offset == 0 {
		t.Fatal("checkpoint hydrated from the first transcript line: the retained suffix was mapped positionally")
	}
	if retainedCopy == nil || retainedCopy.Stored == nil {
		t.Fatalf("retained fold copy carries no range: %+v", retainedCopy)
	}
	for _, turn := range []*schema.Turn{checkpoint, retainedCopy} {
		hydrated, err := restored.hydration.HydrateTurn(context.Background(), restored.TranscriptPath(), restored.stateDir, *turn, true)
		if err != nil {
			t.Fatalf("hydrate %s: %v", turn.Kind, err)
		}
		if !reflect.DeepEqual(hydrated, *turn) {
			t.Fatalf("hydrated %s = %+v, want its own line's turn %+v", turn.Kind, hydrated, *turn)
		}
	}
}
