package transcriptindex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
)

// unconfirmableTurnFile fails the read that confirms the first turn's bucket:
// the one of record 0 right after record 1, which only a second turn sharing
// that bucket makes. Reading the records in order succeeds. The failures are
// limited, so a rebuild that repeats itself still ends.
type unconfirmableTurnFile struct {
	recordFile
	last     int64
	failures int
}

const maxConfirmFailures = 8

func (f *unconfirmableTurnFile) ReadAt(p []byte, off int64) (int, error) {
	if len(p) != turnRecordSize {
		return f.recordFile.ReadAt(p, off)
	}
	last := f.last
	f.last = off
	if off == 0 && last == turnRecordSize && f.failures < maxConfirmFailures {
		f.failures++
		return 0, syscall.EIO
	}
	return f.recordFile.ReadAt(p, off)
}

type unreadableFile struct{ recordFile }

func (unreadableFile) ReadAt([]byte, int64) (int, error) { return 0, syscall.EIO }

// The two turns share a bucket of the smallest table.
const firstCollidingTurn, secondCollidingTurn = "turn_8", "turn_46"

func collidingTurn(id string, second int) []fixtureLine {
	return []fixtureLine{
		entryLine(opens(id, schema.TurnSpanExecution, user("open "+id))),
		entryLine(completion(id, schema.TurnCompleted, second, 1)),
	}
}

func appendSecondCollidingTurn(t *testing.T, path string) {
	t.Helper()
	_, lines := fixture{lines: collidingTurn(secondCollidingTurn, 2)}.encode(t)
	appendBytes(t, path, joinLines(lines))
}

func turnSlotFiles(t *testing.T, x *Index, build string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(x.dir, build))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), turnSlotsName+".") {
			names = append(names, entry.Name())
		}
	}
	return names
}

func requireBothCollidingTurns(t *testing.T, x *Index) {
	t.Helper()
	for want, id := range []string{firstCollidingTurn, secondCollidingTurn} {
		if slot, found, err := x.turnSlotOf(id); err != nil || !found || slot != uint64(want) {
			t.Fatalf("turnSlotOf(%s) = %d, %v, %v, want slot %d", id, slot, found, err, want)
		}
	}
}

// TestTurnSlotTableThatCannotBeFilledIsRebuiltOnce appends a turn while the
// table's entries cannot be confirmed: the table is rebuilt once, the failed
// one leaves nothing behind, and the index serves both turns again afterwards.
func TestTurnSlotTableThatCannotBeFilledIsRebuiltOnce(t *testing.T) {
	t.Parallel()
	if turnSlotHash(firstCollidingTurn)%turnSlotsMinCapacity != turnSlotHash(secondCollidingTurn)%turnSlotsMinCapacity {
		t.Fatal("the two turns no longer share a bucket; pick a pair that does")
	}
	for _, refusing := range []bool{false, true} {
		name := "rebuilds"
		if refusing {
			name = "refuses rebuilds"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := writeFixture(t, fixture{header: transcript.Header{SessionID: "unfillable"}, lines: collidingTurn(firstCollidingTurn, 1)})
			dir := t.TempDir()
			ordinary := openIndex(t, path, dir)
			x := ordinary
			if refusing {
				var err error
				if x, err = OpenRefusing(path, dir); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = x.Close() })
				if err := x.CatchUp(); err != nil {
					t.Fatal(err)
				}
			}
			build, committed := x.build, x.meta.TurnSlotsFile

			// Without its buffers the handle reads records from the file.
			x.releaseRecordBuffers()
			turns := &unconfirmableTurnFile{recordFile: x.turns.file, last: -1}
			x.turns.file = turns
			appendSecondCollidingTurn(t, path)
			err := x.CatchUp()
			if turns.failures != 2 {
				t.Fatalf("%d confirming reads failed, want one for the committed table and one for its replacement", turns.failures)
			}

			if refusing {
				if !errors.Is(err, ErrRebuildRequired) {
					t.Fatalf("CatchUp = %v, want a refused rebuild", err)
				}
				if x.turnSlots != nil || x.turnSlotsNamed != 0 || x.meta.TurnSlotsFile != "" {
					t.Fatalf("the handle keeps the table %q it could not fill", x.meta.TurnSlotsFile)
				}
				if names := turnSlotFiles(t, x, build); len(names) != 1 || names[0] != committed {
					t.Fatalf("table files = %v, want only the committed %s", names, committed)
				}
				requireBothCollidingTurns(t, x)
				if err := ordinary.RebuildIfStillRefused(1<<20, build); err != nil {
					t.Fatal(err)
				}
				err = x.CatchUp()
			}
			if err != nil {
				t.Fatalf("CatchUp once the records read again: %v", err)
			}
			if x.turnSlots == nil || x.turnSlotsNamed != 2 {
				t.Fatal("the recovered index has no table naming both turns")
			}
			if names := turnSlotFiles(t, x, x.build); len(names) != 1 || names[0] != x.meta.TurnSlotsFile {
				t.Fatalf("table files = %v, want only the committed %s", names, x.meta.TurnSlotsFile)
			}
			requireBothCollidingTurns(t, x)
		})
	}
}

// TestUnreadableTurnSlotTableIsReplacedInTheSameBuild pins that a committed
// table that cannot be read costs a new table, not a new build.
func TestUnreadableTurnSlotTableIsReplacedInTheSameBuild(t *testing.T) {
	t.Parallel()
	path := writeFixture(t, fixture{header: transcript.Header{SessionID: "unreadable_slots"}, lines: collidingTurn(firstCollidingTurn, 1)})
	x := openIndex(t, path, t.TempDir())
	build, committed := x.build, x.meta.TurnSlotsFile
	x.turnSlots.file = unreadableFile{x.turnSlots.file}
	appendSecondCollidingTurn(t, path)
	if err := x.CatchUp(); err != nil {
		t.Fatal(err)
	}
	if x.build != build || x.meta.TurnSlotsFile == committed || x.turnSlotsNamed != 2 {
		t.Fatalf("build %s with table %s naming %d turns, want build %s with a new table naming 2", x.build, x.meta.TurnSlotsFile, x.turnSlotsNamed, build)
	}
	if names := turnSlotFiles(t, x, build); len(names) != 1 || names[0] != x.meta.TurnSlotsFile {
		t.Fatalf("table files = %v, want only the committed %s", names, x.meta.TurnSlotsFile)
	}
	requireBothCollidingTurns(t, x)
}

// TestTurnSlotTablePlacesCollidingIDsInProbeOrder pins the insertion walk
// against the one bug this table can hide: double-counting the probe offset.
// Two ids that hash to the same bucket must land on adjacent buckets. An
// insertion that skips a bucket leaves a gap that ends the probe sequence
// early, and every later lookup of the id behind the gap silently falls back
// to scanning.
//
// The oracle is turn-record bytes read, not the answer: a lookup that misses
// falls back to scanning and still returns the right slot, so the answer alone
// cannot see the gap. A table hit confirms the one record its bucket names; a
// scan fallback reads the whole turn table. The colliding pair sits at the
// start, so a backwards scan must read every later record to reach it.
func TestTurnSlotTablePlacesCollidingIDsInProbeOrder(t *testing.T) {
	// Keep the table at its minimum capacity (2*n must not exceed 64)
	// while making a full scan far larger than one confirm read.
	const filler = 30
	if turnSlotHash(firstCollidingTurn)%turnSlotsMinCapacity != turnSlotHash(secondCollidingTurn)%turnSlotsMinCapacity {
		t.Fatalf("%s and %s no longer collide; pick a pair that does", firstCollidingTurn, secondCollidingTurn)
	}
	previous := recordBufferLimit
	recordBufferLimit = 1
	t.Cleanup(func() { recordBufferLimit = previous })

	lines := append(collidingTurn(firstCollidingTurn, 1), collidingTurn(secondCollidingTurn, 2)...)
	for i := range filler {
		lines = append(lines, collidingTurn(fmt.Sprintf("turn_c%d", i), 3+i)...)
	}
	path := writeFixture(t, fixture{header: transcript.Header{SessionID: "colliding_slots"}, lines: lines})
	x := openIndex(t, path, t.TempDir())
	t.Cleanup(func() { _ = x.Close() })

	if x.turnSlots == nil {
		t.Fatal("the build minted no slot table")
	}
	if x.turnSlots.capacity != turnSlotsMinCapacity {
		t.Fatalf("table capacity = %d, want the minimum %d for this fixture", x.turnSlots.capacity, turnSlotsMinCapacity)
	}
	turnsFile := &countingRecordFile{recordFile: x.turns.file}
	x.turns.file = turnsFile

	// A hit costs one confirm read. A miss scans the whole table, which is
	// filler+2 records and far over this ceiling.
	const confirmCeiling = 4 * turnRecordSize
	for want, id := range map[uint64]string{0: firstCollidingTurn, 1: secondCollidingTurn} {
		before := turnsFile.readBytes
		slot, found, err := x.turnSlotOf(id)
		if err != nil {
			t.Fatalf("turnSlotOf(%s): %v", id, err)
		}
		if !found || slot != want {
			t.Fatalf("turnSlotOf(%s) = %d, %v, want slot %d", id, slot, found, want)
		}
		if read := turnsFile.readBytes - before; read > confirmCeiling {
			t.Fatalf("turnSlotOf(%s) read %d bytes of turn records, over %d: the table did not name it, so the lookup scanned", id, read, confirmCeiling)
		}
	}
	// And the windows both name still resolve to their own turns.
	for _, id := range []string{firstCollidingTurn, secondCollidingTurn} {
		window, err := x.ResolveTurnWindow(appwire.ThreadTurnWindow{Turn: id})
		if err != nil {
			t.Fatalf("ResolveTurnWindow(%s): %v", id, err)
		}
		if len(window.TurnIDs) != 1 || window.TurnIDs[0] != id {
			t.Fatalf("window ids = %v, want [%s]", window.TurnIDs, id)
		}
	}
}
