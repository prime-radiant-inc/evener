package transcript

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func newPlacementWriter(t *testing.T) *Writer {
	t.Helper()
	w, _ := newRecordWriter(t)
	return w
}

func recordPlaced(t *testing.T, w *Writer, turn schema.Turn, p Placement) schema.Turn {
	t.Helper()
	r, err := w.Record(turn, RecordOptions{Door: DoorBuffered, Place: p})
	if err != nil || !r.Recorded {
		t.Fatalf("record: %+v, %v", r, err)
	}
	return r.Turn
}

func completionTurn() schema.Turn {
	return schema.NewTurn(schema.TurnCompletion, llm.Message{Role: llm.RoleUser})
}

func TestPlacementFollowsTheRunningExecutionGapAndPrelude(t *testing.T) {
	w := newPlacementWriter(t)
	rec := func(p Placement) schema.Turn {
		t.Helper()
		turn := recordPlaced(t, w, steeringTurn("x"), p)
		if turn.Format != schema.TurnFormatIdentity {
			t.Fatalf("format marker missing: %+v", turn)
		}
		return turn
	}
	p1, p2 := rec(PlaceSession), rec(PlaceSession)
	if p1.TurnID != appwire.SystemPreludeTurnID || p1.TurnKind != schema.TurnSpanPrelude || p2.TurnID != p1.TurnID || p2.TurnKind != "" {
		t.Fatalf("prelude = %+v, %+v", p1, p2)
	}
	w.BeginExecution("turn_m1", false)
	if w.RunningTurnID() != "turn_m1" {
		t.Fatalf("running = %q", w.RunningTurnID())
	}
	e1, e2 := rec(PlaceSession), rec(PlaceAsync)
	if e1.TurnID != "turn_m1" || e1.TurnKind != schema.TurnSpanExecution || e2.TurnID != "turn_m1" || e2.TurnKind != "" {
		t.Fatalf("execution = %+v, %+v", e1, e2)
	}
	done := recordPlaced(t, w, completionTurn(), PlaceCompletion)
	if done.TurnID != "turn_m1" || done.TurnKind != "" || w.RunningTurnID() != "" {
		t.Fatalf("completion = %+v, running %q", done, w.RunningTurnID())
	}
	g1, g2 := rec(PlaceSession), rec(PlaceSession)
	if !strings.HasPrefix(g1.TurnID, "t_") || g1.TurnKind != schema.TurnSpanGap || g2.TurnID != g1.TurnID || g2.TurnKind != "" {
		t.Fatalf("gap = %+v, %+v", g1, g2)
	}
	d := rec(PlaceAsync)
	if !strings.HasPrefix(d.TurnID, "t_") || d.TurnID == g1.TurnID || d.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("idle async = %+v", d)
	}
	g3 := rec(PlaceSession)
	if g3.TurnID == g1.TurnID || g3.TurnKind != schema.TurnSpanGap {
		t.Fatalf("a delivery entry must close the gap: %+v", g3)
	}
	if again := rec(PlaceSession); again.TurnID != g3.TurnID || again.TurnKind != "" {
		t.Fatalf("second gap entry = %+v", again)
	}
	explicit := rec(PlaceInTurn("turn_m7"))
	if explicit.TurnID != "turn_m7" || explicit.TurnKind != "" {
		t.Fatalf("explicit = %+v", explicit)
	}
	if g4 := rec(PlaceSession); g4.TurnID == g3.TurnID || g4.TurnKind != schema.TurnSpanGap {
		t.Fatalf("an entry of another turn must close the gap: %+v", g4)
	}
	w.BeginExecution("turn_m8", false)
	if e := rec(PlaceSession); e.TurnID != "turn_m8" || e.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("second execution = %+v", e)
	}
	if p := rec(PlaceSession); p.TurnID == appwire.SystemPreludeTurnID {
		t.Fatal("an execution must end the prelude")
	}
}

func TestVerbatimPlacementWritesTheTurnAsGiven(t *testing.T) {
	w := newPlacementWriter(t)
	copied := steeringTurn("copy")
	copied.TurnID, copied.Format, copied.TurnKind = "turn_m9", schema.TurnFormatIdentity, schema.TurnSpanExecution
	if got := recordPlaced(t, w, copied, PlaceVerbatim); got.TurnID != "turn_m9" || got.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("verbatim = %+v", got)
	}
	if got := recordPlaced(t, w, steeringTurn("legacy copy"), PlaceVerbatim); got.Format != 0 || got.TurnID != "" || got.TurnKind != "" {
		t.Fatalf("verbatim stamped a legacy copy: %+v", got)
	}
	// Copies leave the prelude and gap state alone.
	if got := recordPlaced(t, w, steeringTurn("startup"), PlaceSession); got.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("after verbatim copies = %+v", got)
	}
}

func TestCompletionWithNoRunningExecutionRecordsNothing(t *testing.T) {
	w := newPlacementWriter(t)
	r, err := w.Record(completionTurn(), RecordOptions{Door: DoorDurable, Place: PlaceCompletion})
	if err != nil || r.Recorded {
		t.Fatalf("completion without an execution = %+v, %v", r, err)
	}
}

// beginExecution admits a turn before its first entry is recorded — a
// rejected input (a budget-exhausted start, say) can complete an execution
// that never recorded anything. That completion must not become an orphan
// entry: the running turn is still "fresh" (place already special-cases it
// above), so the completion is skipped exactly as with no execution at all.
func TestCompletionOfAFreshExecutionRecordsNothing(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m5", false)
	r, err := w.Record(completionTurn(), RecordOptions{Door: DoorDurable, Place: PlaceCompletion})
	if err != nil || r.Recorded {
		t.Fatalf("completion of a fresh execution = %+v, %v", r, err)
	}
}

func TestReopenedExecutionDoesNotRestampTurnKind(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m3", true)
	reopen := schema.NewTurn(schema.TurnReopen, llm.Message{Role: llm.RoleUser})
	if got := recordPlaced(t, w, reopen, PlaceSession); got.TurnID != "turn_m3" || got.TurnKind != "" {
		t.Fatalf("reopen marker = %+v", got)
	}
}

// A run of a recorded turn that may come to nothing records its reopen marker
// with its first entry, and leaves the turn alone when it records none.
func TestAReopenedExecutionRecordsItsMarkerWithItsFirstEntry(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m3", false)
	recordPlaced(t, w, steeringTurn("ran"), PlaceSession)
	recordPlaced(t, w, completionTurn(), PlaceCompletion)
	var recorded []Record
	w.OnRecorded(func(r Record) { recorded = append(recorded, r) })

	w.ReopenExecution("turn_m3")
	if r, err := w.Record(completionTurn(), RecordOptions{Door: DoorDurable, Place: PlaceCompletion}); err != nil || r.Recorded || len(recorded) != 0 {
		t.Fatalf("a run that recorded nothing left %+v, %v", recorded, err)
	}

	w.ReopenExecution("turn_m3")
	if _, err := w.Record(steeringTurn("a delivery"), RecordOptions{Door: DoorSynced, Place: PlaceDelivery}); err != nil || len(recorded) != 1 {
		t.Fatalf("a delivery beside the run left %+v, %v", recorded, err)
	}
	recorded = nil
	first, err := w.Record(steeringTurn("runs again"), RecordOptions{Door: DoorDurable, Place: PlaceSession})
	if err != nil {
		t.Fatal(err)
	}
	recordPlaced(t, w, steeringTurn("goes on"), PlaceSession)
	if len(recorded) != 3 || recorded[0].Turn.Kind != schema.TurnReopen || recorded[1].Ordinal != first.Ordinal || first.Turn.Kind != schema.TurnSteering {
		t.Fatalf("the run recorded %+v, want the marker, %+v and one entry more", recorded, first)
	}
	for _, r := range recorded {
		if r.Turn.TurnID != "turn_m3" || r.Turn.TurnKind != "" {
			t.Errorf("entry %d is of turn %q with TurnKind %q, want turn_m3 and none", r.Ordinal, r.Turn.TurnID, r.Turn.TurnKind)
		}
	}
}

func TestResumedTailIsNotInThePrelude(t *testing.T) {
	path := newSharedFileTranscript(t)
	w := openSharedFileWriter(t, path)
	defer w.Close() //nolint:errcheck // fixture
	if got := recordPlaced(t, w, steeringTurn("after resume"), PlaceSession); got.TurnKind != schema.TurnSpanGap {
		t.Fatalf("resume startup entry = %+v; want a gap turn", got)
	}
}

func TestAsyncRecordAfterCompletionTakesADeliveryTurn(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m4", false)
	recordPlaced(t, w, steeringTurn("in turn"), PlaceSession)
	recordPlaced(t, w, completionTurn(), PlaceCompletion)
	late, err := w.Record(steeringTurn("late attention"), RecordOptions{Door: DoorSynced, Place: PlaceAsync})
	if err != nil || late.Turn.TurnID == "turn_m4" || late.Turn.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("late async write = %+v, %v", late.Turn, err)
	}
}

func TestColdWriterOnASharedFileTakesADeliveryTurnMidExecution(t *testing.T) {
	path := newSharedFileTranscript(t)
	session := openSharedFileWriter(t, path)
	defer session.Close() //nolint:errcheck // fixture
	session.BeginExecution("turn_m5", false)
	recordPlaced(t, session, steeringTurn("running"), PlaceSession)
	cold := openSharedFileWriter(t, path)
	r, err := cold.Record(steeringTurn("cold"), RecordOptions{Door: DoorSynced, Place: PlaceDelivery})
	if closeErr := cold.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || r.Turn.TurnKind != schema.TurnSpanDelivery || r.Turn.TurnID == "turn_m5" {
		t.Fatalf("cold = %+v, %v", r.Turn, err)
	}
	if after := recordPlaced(t, session, steeringTurn("still running"), PlaceSession); after.TurnID != "turn_m5" || after.TurnKind != "" {
		t.Fatalf("the execution span must continue after a cold write: %+v", after)
	}
}

func TestPlacementStateAdvancesOnlyForRecordedEntries(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m6", false)
	w.mu.Lock()
	w.poisoned = true // every append now fails without recording
	w.mu.Unlock()
	if r, err := w.Record(steeringTurn("lost"), RecordOptions{Place: PlaceSession}); err == nil || r.Recorded {
		t.Fatalf("poisoned append = %+v, %v", r, err)
	}
	w.mu.Lock()
	w.poisoned = false
	w.mu.Unlock()
	if got := recordPlaced(t, w, steeringTurn("first recorded"), PlaceSession); got.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("the first recorded entry must carry the TurnKind the lost one never recorded: %+v", got)
	}
}

func TestPreludeSurvivesAResumeBetweenHeaderAndTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	var resumed *Writer
	fs := afterFirstWriteFs{Fs: afero.NewOsFs(), afterFirstWrite: func() {
		var err error
		if resumed, _, err = OpenWriterForSession(path, sharedFileHeader.SessionID); err != nil {
			t.Fatalf("resume a transcript while it is created: %v", err)
		}
	}}
	w, err := newWriterFS(fs, path, sharedFileHeader, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	t.Cleanup(func() { _ = resumed.Close() })
	if p := recordPlaced(t, w, steeringTurn("x"), PlaceSession); p.TurnID != appwire.SystemPreludeTurnID {
		t.Fatalf("a new transcript's first entry is in turn %q (%s), want the prelude", p.TurnID, p.TurnKind)
	}
}

func TestPlaceInTurnRefusesAnEmptyTurnID(t *testing.T) {
	w := newPlacementWriter(t)
	r, err := w.Record(steeringTurn("x"), RecordOptions{Door: DoorBuffered, Place: PlaceInTurn("")})
	if err == nil || r.Recorded {
		t.Fatalf("an entry placed in an unnamed turn = %+v, %v; want refused", r, err)
	}
}

// A standalone delivery that lands WHILE the prelude is open ends it: a
// delivery is a turn of its own, so the session's later pre-execution writes
// must not rejoin the prelude's id and put one id on two spans another turn
// separates. They share a new gap turn instead, distinct from both.
//
// The other delivery tests deliver into idle prose, after an execution has
// already cleared the prelude, so none of them exercises this window.
func TestDeliveryWhileThePreludeIsOpenStartsAGapTurn(t *testing.T) {
	w := newPlacementWriter(t)
	first := recordPlaced(t, w, steeringTurn("startup"), PlaceSession)
	if first.TurnID != appwire.SystemPreludeTurnID || first.TurnKind != schema.TurnSpanPrelude {
		t.Fatalf("the fresh transcript's first write = %+v, want the prelude", first)
	}
	delivery := recordPlaced(t, w, steeringTurn("delivered"), PlaceDelivery)
	if delivery.TurnID == first.TurnID || delivery.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("delivery while the prelude is open = %+v, want a delivery turn of its own", delivery)
	}
	g1 := recordPlaced(t, w, steeringTurn("after one"), PlaceSession)
	if g1.TurnID == first.TurnID || g1.TurnID == delivery.TurnID {
		t.Fatalf("a session write after a delivery rejoined turn %q; want a gap turn distinct from the prelude %q and the delivery %q",
			g1.TurnID, first.TurnID, delivery.TurnID)
	}
	if g1.TurnKind != schema.TurnSpanGap {
		t.Fatalf("the first write after a delivery = %+v, want a gap turn", g1)
	}
	g2 := recordPlaced(t, w, steeringTurn("after two"), PlaceSession)
	if g2.TurnID != g1.TurnID || g2.TurnKind != "" {
		t.Fatalf("the second write after a delivery = %+v, want to join the gap turn %q", g2, g1.TurnID)
	}
}

func TestBeginExecutionIgnoresAnEmptyTurnID(t *testing.T) {
	w := newPlacementWriter(t)
	w.BeginExecution("turn_m1", false)
	w.BeginExecution("", false)
	if got := w.RunningTurnID(); got != "turn_m1" {
		t.Fatalf("running = %q after an unnamed BeginExecution, want turn_m1", got)
	}
}
