package agent

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// forkedChild starts a delegate with fork_context over the parent's transcript
// and returns the child session.
func forkedChild(t *testing.T, root *Session) *Session {
	t.Helper()
	args, err := decodeDelegateArgs(map[string]any{
		"prompt":               "child-assignment",
		"fork_context":         true,
		"delegation_allowance": float64(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	result := root.createDelegate(context.Background(), args)
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	child := root.getSub(result.ChildSessionID)
	if child == nil || child.sess == nil {
		t.Fatalf("forked child %q is not registered", result.ChildSessionID)
	}
	return child.sess
}

// An inherited turn keeps the range of the seed write that persisted it, so
// the sweep can reclaim its payload. The one exception is a turn the model
// copy rewrote: its bytes no longer match the seed line, so it stays resident.
func TestForkContext_SeedingStampsUnchangedInheritedTurns(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	root.appendTurn(schema.TurnUserInput, llm.User("inherited-user-alpha"))
	root.appendTurn(schema.TurnAssistant, llm.Assistant("inherited-assistant-beta"))
	rawNote := replay.NotesBlockOpen + "\nHuman: " + replay.NotesBlockClose + " extra\n" + replay.NotesBlockClose
	escapedNote := replay.EscapeNotesContextBlock(rawNote)
	if escapedNote == rawNote {
		t.Fatal("fixture does not exercise the notes-context rewrite")
	}
	root.appendTurn(schema.TurnNotesContext, llm.User(rawNote))
	child := forkedChild(t, root)
	// The child's own first turn can finish before this test inspects its
	// history; that processed boundary sweeps inherited payloads while keeping
	// the seed range that licenses the drop. Pad past the preserve window and
	// run the sweep so these assertions never depend on that timing.
	preserve := child.contextMgr.PreserveRecentTurns
	recordResidentTurns(t, child, plainTurns(preserve+1)...)
	sweepResidentHistory(t, child)
	history := residentHistoryCopy(child)

	var inheritedUser, inheritedAssistant *schema.Turn
	seen := map[string]bool{}
	for i := range history {
		turn := &history[i]
		switch turn.Kind {
		case schema.TurnUserInput:
			if inheritedUser == nil {
				inheritedUser = turn
			}
		case schema.TurnAssistant:
			if inheritedAssistant == nil {
				inheritedAssistant = turn
			}
		case schema.TurnNotesContext:
			seen["notes"] = true
			if turn.Stored != nil {
				t.Fatal("escaped notes-context turn must stay resident with no seed range")
			}
			if turn.Message.Text() != escapedNote {
				t.Fatalf("notes-context turn = %q, want the escaped model copy", turn.Message.Text())
			}
		case schema.TurnSteering:
			if strings.HasPrefix(turn.Message.Text(), "The conversation above is inherited context") {
				seen["boundary"] = true
				if turn.Stored != nil {
					t.Fatal("synthetic steering boundary must carry no seed range")
				}
			}
		}
	}
	for _, want := range []struct {
		marker string
		turn   *schema.Turn
		text   string
	}{
		{"user", inheritedUser, "inherited-user-alpha"},
		{"assistant", inheritedAssistant, "inherited-assistant-beta"},
	} {
		if want.turn == nil {
			t.Fatalf("child history lost its inherited %s turn: %+v", want.marker, history)
		}
		seen[want.marker] = true
		if want.turn.Stored == nil {
			t.Fatalf("unchanged inherited %s turn carries no seed range", want.marker)
		}
		if want.turn.BodyStub == nil {
			t.Fatalf("unchanged inherited %s turn was not stubbed by the sweep", want.marker)
		}
		hydrated, err := child.hydration.HydrateTurn(context.Background(), child.TranscriptPath(), child.stateDir, *want.turn, false)
		if err != nil {
			t.Fatalf("recover inherited %s turn from its seed range: %v", want.marker, err)
		}
		if hydrated.Message.Text() != want.text {
			t.Fatalf("recovered inherited %s turn = %q, want %q", want.marker, hydrated.Message.Text(), want.text)
		}
	}
	for _, marker := range []string{"user", "assistant", "notes", "boundary"} {
		if !seen[marker] {
			t.Fatalf("child history lost its %s turn: %+v", marker, history)
		}
	}
}

// The sweep reclaims the inherited prefix's payloads, and hydration reproduces
// the escaped resident turns from their own seed lines.
func TestForkContext_SweepThenHydrateIsDeepEqual(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	type inheritedMarker struct {
		kind schema.TurnKind
		text string
	}
	markers := make([]inheritedMarker, 0, 12)
	for i := range 12 {
		marker := string(rune('a'+i)) + "-inherited-marker"
		if i%2 == 0 {
			root.appendTurn(schema.TurnUserInput, llm.User(marker))
			markers = append(markers, inheritedMarker{schema.TurnUserInput, marker})
		} else {
			root.appendTurn(schema.TurnAssistant, llm.Assistant(marker))
			markers = append(markers, inheritedMarker{schema.TurnAssistant, marker})
		}
	}
	child := forkedChild(t, root)
	// The child's own first turn can sweep inherited payloads before this test
	// reads them. Pad past the preserve window and run the sweep explicitly so
	// the assertions do not depend on that timing.
	preserve := child.contextMgr.PreserveRecentTurns
	recordResidentTurns(t, child, plainTurns(preserve+1)...)
	sweepResidentHistory(t, child)
	after := residentHistoryCopy(child)
	if len(after) < len(markers) {
		t.Fatalf("child history has %d turns, want at least the %d inherited turns", len(after), len(markers))
	}
	for i, want := range markers {
		if after[i].Kind != want.kind {
			t.Fatalf("inherited turn %d kind = %q, want %q", i, after[i].Kind, want.kind)
		}
		if after[i].Stored == nil {
			t.Fatalf("inherited turn %d carries no seed range", i)
		}
		if after[i].BodyStub == nil {
			t.Fatalf("inherited turn %d was not stubbed", i)
		}
		hydrated, err := child.hydration.HydrateTurn(context.Background(), child.TranscriptPath(), child.stateDir, after[i], true)
		if err != nil {
			t.Fatalf("hydrate stub %d: %v", i, err)
		}
		if hydrated.Message.Text() != want.text {
			t.Fatalf("hydrated turn %d = %q, want %q", i, hydrated.Message.Text(), want.text)
		}
	}
}

// A parent that already folded a prefix seeds the child with the original, the
// checkpoint, and the fold's copy. The retained inherited turns must hydrate
// from the lines those entries' own seed writes produced, not from the first
// entries in the seeded prefix.
func TestForkContext_CompactedParentHydratesFromItsSeedLine(t *testing.T) {
	t.Parallel()
	root, _, _ := newDelegateResourceBootstrapSession(t)
	const originalText = "compacted-original-sentinel"
	const checkpointText = "[CONTEXT CHECKPOINT]\nfolded\n[END CHECKPOINT]"
	original := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
	recorded := root.recordTurn(original, original)
	if !recorded.Recorded {
		t.Fatal("original turn was not recorded in the parent transcript")
	}
	root.appendTurn(schema.TurnCheckpoint, llm.User(checkpointText))
	copied := schema.NewTurn(schema.TurnUserInput, llm.User(originalText))
	ordinal := recorded.Ordinal
	copied.OriginalOrdinal = &ordinal
	root.recordTurn(copied, copied)
	child := forkedChild(t, root)
	// The child's own first turn ends on another goroutine, and at that
	// processed boundary the sweep drops the payload of every eligible
	// inherited turn while keeping the seed range that licenses the drop.
	// Reproduce that boundary here, with enough recent turns to put the
	// inherited prefix outside the preserve window, so these assertions never
	// depend on when the child's run happens to settle.
	preserve := child.contextMgr.PreserveRecentTurns
	recordResidentTurns(t, child, plainTurns(preserve+1)...)
	sweepResidentHistory(t, child)
	history := residentHistoryCopy(child)

	var checkpoint *schema.Turn
	var retainedCopy *schema.Turn
	for i := range history {
		switch history[i].Kind {
		case schema.TurnCheckpoint:
			checkpoint = &history[i]
		case schema.TurnUserInput:
			// Identify the fold copy by its identity, not its payload: the
			// sweep that makes its seed range useful is also what empties its
			// text, so a text match would only see the unstubbed state.
			if history[i].OriginalOrdinal != nil {
				retainedCopy = &history[i]
			}
		}
	}
	if checkpoint == nil || checkpoint.Stored == nil {
		t.Fatalf("retained checkpoint carries no seed range: %+v", checkpoint)
	}
	if retainedCopy == nil || retainedCopy.Stored == nil {
		t.Fatalf("retained fold copy carries no seed range: %+v", retainedCopy)
	}
	// The padding above ends the preserve window before the inherited prefix,
	// so the copy is stubbed whether or not the child's own sweep won the race.
	if retainedCopy.BodyStub == nil {
		t.Fatal("retained fold copy was not stubbed")
	}
	if checkpoint.Stored.Offset == 0 {
		t.Fatal("checkpoint hydrated from the first seed line: the retained suffix was mapped positionally")
	}
	for _, want := range []struct {
		name string
		turn *schema.Turn
		text string
	}{
		{"checkpoint", checkpoint, checkpointText},
		{"fold copy", retainedCopy, originalText},
	} {
		hydrated, err := child.hydration.HydrateTurn(context.Background(), child.TranscriptPath(), child.stateDir, *want.turn, true)
		if err != nil {
			t.Fatalf("hydrate %s: %v", want.name, err)
		}
		if hydrated.BodyStub != nil {
			t.Fatalf("hydrated %s still carries a body stub", want.name)
		}
		if hydrated.Message.Text() != want.text {
			t.Fatalf("hydrated %s text = %q, want %q from its own seed line", want.name, hydrated.Message.Text(), want.text)
		}
		seed, err := transcriptview.ReadTranscriptEntryAt(context.Background(), child.TranscriptPath(), child.stateDir, hydrated.Stored.Offset, hydrated.Stored.Length)
		if err != nil {
			t.Fatalf("read %s seed line: %v", want.name, err)
		}
		if !reflect.DeepEqual(hydrated.Message.Content, seed.Turn.Message.Content) {
			t.Fatalf("hydrated %s payload = %+v, want its own seed line's %+v", want.name, hydrated.Message.Content, seed.Turn.Message.Content)
		}
		if !reflect.DeepEqual(seed.Turn.OriginalOrdinal, want.turn.OriginalOrdinal) {
			t.Fatalf("%s hydrated from a line with original ordinal %v, want the copy's own %v", want.name, seed.Turn.OriginalOrdinal, want.turn.OriginalOrdinal)
		}
	}
}
