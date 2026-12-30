package transcriptindex

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
)

// countingRecordFile counts the record bytes a read consumes, so a test can
// assert how a read's cost scales without a wall-clock measurement.
type countingRecordFile struct {
	recordFile
	readBytes int64
	reads     int
}

func (f *countingRecordFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := f.recordFile.ReadAt(p, off)
	f.readBytes += int64(n)
	f.reads++
	return n, err
}

// TestTurnWindowScanDoesNotScaleWithSessionSize pins the cost of one
// turn-addressed read: a single-turn window must read a bounded number of
// record bytes, and that bound must hold for a transcript four times larger.
//
// This is the resource oracle the audit's issue names — records scanned
// scaling with the window rather than the session — and it needs no clock:
// recordBufferLimit is shrunk so the tables read through the files, and the
// turns table is wrapped to count what the read actually touches.
func TestTurnWindowScanDoesNotScaleWithSessionSize(t *testing.T) {
	previous := recordBufferLimit
	recordBufferLimit = 1
	t.Cleanup(func() { recordBufferLimit = previous })

	small := countTurnWindowRead(t, 40)
	large := countTurnWindowRead(t, 160)
	t.Logf("reads: small=%+v large=%+v", small, large)
	// A walk of 160 turn summaries is 160*turnRecordSize = 26,880 bytes.
	// Finding the boundary is a hash lookup plus a confirmation probe, so the
	// read stays under a fixed ceiling a walk cannot meet, and grows slower
	// than the fourfold larger session.
	if large.readBytes > 8<<10 {
		t.Fatalf("a one-turn window read %d bytes on a 160-turn session, over the 8 KiB ceiling", large.readBytes)
	}
	if large.readBytes >= 2*small.readBytes {
		t.Fatalf("a one-turn window read %d bytes on a 160-turn session and %d on a 40-turn one: cost tracks the session, not the window",
			large.readBytes, small.readBytes)
	}
}

// countTurnWindowRead answers one single-turn read of a synthetic session and
// returns what the turns table was charged for it.
func countTurnWindowRead(t *testing.T, turns int) *countingRecordFile {
	t.Helper()
	x, counted := openCountedTurns(t, turns, transcript.Header{SessionID: "turn_window_scale"})
	if _, err := x.ResolveTurnWindow(appwire.ThreadTurnWindow{Turn: fmt.Sprintf("turn_%d", turns/2)}); err != nil {
		t.Fatalf("ResolveTurnWindow: %v", err)
	}
	return counted
}

// Only count reads after opening the index, so building the sidecars is free.
func openCountedTurns(t *testing.T, turns int, header transcript.Header) (*Index, *countingRecordFile) {
	t.Helper()
	lines := make([]fixtureLine, 0, 3*turns)
	for i := range turns {
		id := fmt.Sprintf("turn_%d", i)
		lines = append(lines,
			entryLine(opens(id, schema.TurnSpanExecution, user(fmt.Sprintf("question %d", i)))),
			entryLine(inTurn(id, assistant(text(fmt.Sprintf("answer %d", i))))),
			entryLine(completion(id, schema.TurnCompleted, i, 1)),
		)
	}
	path := writeFixture(t, fixture{header: header, lines: lines})
	x := openIndex(t, path, filepath.Join(t.TempDir(), "index"))
	t.Cleanup(func() { _ = x.Close() })
	counted := &countingRecordFile{recordFile: x.turns.file}
	x.turns.file = counted
	return x, counted
}

type measuredTranscript struct {
	transcriptFile
	bytes int
}

func (f *measuredTranscript) ReadAt(buf []byte, off int64) (int, error) {
	n, err := f.transcriptFile.ReadAt(buf, off)
	f.bytes += n
	return n, err
}

func TestMessageWindowSkipsToolBodies(t *testing.T) {
	lines := outlineLines()
	human := steering(bigOutput())
	human.SteeringSource = "user"
	lines = append(lines, entryLine(human), entryLine(steering(bigOutput())))
	output := strings.Repeat("x", 512<<10)
	lines = append(lines, entryLine(assistant(call("huge", "shell", "{}"))),
		entryLine(results(result("huge", "shell", output))))
	path := writeOutlineFixture(t, outlineHeader(), lines)
	x := openIndex(t, path, DirFor(path))
	selector := appwire.ThreadTurnWindow{Latest: 2}
	full, err := x.ResolveTurnWindow(selector)
	if err != nil {
		t.Fatal(err)
	}
	file := &measuredTranscript{transcriptFile: x.transcript}
	x.transcript = file
	var got ResolvedTurnWindow
	err = x.ReadAt(x.meta.Length, func(s *Snapshot) error {
		got, err = s.ResolveMessageWindow(selector)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("message window read %d journal bytes", file.bytes)
	if file.bytes >= len(output) {
		t.Errorf("read %d journal bytes for a window with a %d-byte excluded result", file.bytes, len(output))
	}
	if len(got.Candidates) != len(full.Candidates) || !slices.Equal(got.TurnIDs, full.TurnIDs) {
		t.Fatalf("lost a candidate or turn: %d/%d, %v/%v", len(got.Candidates), len(full.Candidates), got.TurnIDs, full.TurnIDs)
	}
	messages := appwire.ThreadWindowParams{ItemTypes: []string{"messages"}}
	var tool, steeringSeen bool
	for i, c := range full.Candidates {
		item := got.Candidates[i].Item
		if messages.IncludesItem(c.Item) {
			steeringSeen = steeringSeen || item.Type == "steering"
			if !reflect.DeepEqual(item, c.Item) {
				t.Errorf("changed selected %s at %d", c.Item.Type, i)
			}
			continue
		}
		tool = tool || len(c.Item.Output) >= len(output)
		if messages.IncludesItem(item) || item.Type != c.Item.Type || item.TranscriptKey != c.Item.TranscriptKey || item.Version != c.Item.Version || item.Position == nil || *item.Position != c.Position || item.Output != "" || item.Text != "" || item.ArgumentsJSON != "" {
			t.Errorf("bad exclusion for %s at %d", c.Item.Type, i)
		}
	}
	if !tool || !steeringSeen {
		t.Fatalf("fixture missing tool=%t or human steering=%t", tool, steeringSeen)
	}
}

// TestRepeatedSnapshotReadsDoNotScaleWithSessionSize pins the cost of the read
// production makes: the hub opens a handle, calls ReadAt for one turn window,
// and releases it. That read wraps the handle in a fresh view per request, so
// anything cached on the view is recomputed on the next one. This goes through
// ReadAt rather than ResolveTurnWindow for exactly that reason: a test calling
// the handle directly would miss the per-request view, and a memo kept there
// would look effective while production paid the walk every time.
//
// The header carries a SystemPrompt and no entry opens a turn_system summary,
// so the prelude is a transcript position the turn table does not hold and its
// id is checked on every turn-addressed read.
//
// The first read on a handle may pay that check once — an O(turns) cost per
// acquire, which the issue does not claim to fix. What it claims is the
// per-request cost, so the assertion is on the second read: a steady-state read
// must be bounded, and must not grow with the session.
func TestRepeatedSnapshotReadsDoNotScaleWithSessionSize(t *testing.T) {
	previous := recordBufferLimit
	recordBufferLimit = 1
	t.Cleanup(func() { recordBufferLimit = previous })

	small := steadyStateSnapshotRead(t, 40)
	large := steadyStateSnapshotRead(t, 160)
	t.Logf("second read: small=%d bytes large=%d bytes", small, large)
	// A walk of 160 turn summaries is 160*turnRecordSize = 26,880 bytes. The
	// second read opens the sidecars and does a lookup, so a fixed ceiling a
	// walk cannot meet holds, and the fourfold larger session must not double
	// the cost.
	if large > 8<<10 {
		t.Fatalf("the second snapshot read cost %d bytes on a 160-turn session, over the 8 KiB ceiling", large)
	}
	if large >= 2*small {
		t.Fatalf("the second snapshot read cost %d bytes on a 160-turn session and %d on a 40-turn one: cost tracks the session, not the window",
			large, small)
	}
}

// steadyStateSnapshotRead answers two single-turn snapshot reads of a
// synthetic session and returns what the second was charged against the turn
// table.
func steadyStateSnapshotRead(t *testing.T, turns int) int64 {
	t.Helper()
	x, counted := openCountedTurns(t, turns, transcript.Header{SessionID: "prelude_scale", SystemPrompt: "you are a test"})
	target := fmt.Sprintf("turn_%d", turns/2)
	var second int64
	for i := range 2 {
		before := counted.readBytes
		if err := x.ReadAt(x.meta.Length, func(s *Snapshot) error {
			_, err := s.ResolveTurnWindow(appwire.ThreadTurnWindow{Turn: target})
			return err
		}); err != nil {
			t.Fatalf("ReadAt: %v", err)
		}
		if i == 1 {
			second = counted.readBytes - before
		}
	}
	return second
}
