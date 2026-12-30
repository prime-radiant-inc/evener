package apptranscript

import (
	"os"
	"runtime"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

// projectionRuns is how many times each form is replayed under
// testing.AllocsPerRun once it is warm.
const projectionRuns = 3

// allocsPerProjection counts one form's allocations per run after a warm-up
// call, using testing.AllocsPerRun to isolate the measurement from process-wide
// heap counters. Elapsed time and allocated bytes come from the warm-up run and
// are logged only.
func allocsPerProjection(fn func()) (allocs float64, elapsed time.Duration, bytes uint64) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	fn()
	elapsed = time.Since(start)
	runtime.ReadMemStats(&after)
	return testing.AllocsPerRun(projectionRuns, fn), elapsed, after.TotalAlloc - before.TotalAlloc
}

// TestItemTurnsFromEntriesAvoidsFileScanAndDecode pins the per-entry
// allocation difference between the file form (scans and decodes every line)
// and the entries form (projects already-decoded entries): the file form must
// pay allocations the entries form never pays, and the entries form's own cost
// must not grow to absorb it. Bounds are measured literals rather than
// ratios, which compress under load and shift as either form gets cheaper.
// Elapsed time is logged, never asserted on.
func TestItemTurnsFromEntriesAvoidsFileScanAndDecode(t *testing.T) {
	path, header, entries := largeEntryProjectionFixture(t)
	entryCount := len(entries)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// File form.
	var fileProj ItemTurnProjection
	var fileErr error
	fileAllocs, fileElapsed, fileBytes := allocsPerProjection(func() {
		fileProj, fileErr = ItemTurnProjectionFromFile(path, 1<<30, largeEntryProjector)
	})
	if fileErr != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", fileErr)
	}
	fileTurns := fileProj.Turns

	var entryTurns []appwire.Turn
	var entriesErr error
	entriesAllocs, entriesElapsed, entriesBytes := allocsPerProjection(func() {
		entryTurns, entriesErr = itemTurnsFromEntries(header, entries, largeEntryProjector)
	})
	if entriesErr != nil {
		t.Fatalf("itemTurnsFromEntries: %v", entriesErr)
	}

	filePerEntry := fileAllocs / float64(entryCount)
	entriesPerEntry := entriesAllocs / float64(entryCount)
	avoidedPerEntry := filePerEntry - entriesPerEntry
	avoidedFloor := minFileScanAllocsPerEntry()
	entriesCeiling := maxEntriesAllocsPerEntry()

	t.Logf("fixture: %d entries, %d bytes (%.1f MB)", entryCount, info.Size(), float64(info.Size())/1024/1024)
	t.Logf("file form (scan+decode+project): %.0f allocs/run over %d runs, warm-up %d bytes in %v, turns=%d", fileAllocs, projectionRuns, fileBytes, fileElapsed, len(fileTurns))
	t.Logf("entries form (project only):     %.0f allocs/run over %d runs, warm-up %d bytes in %v, turns=%d", entriesAllocs, projectionRuns, entriesBytes, entriesElapsed, len(entryTurns))
	t.Logf("per entry: file %.2f, entries %.2f, avoided %.2f (floor %.1f, entries ceiling %.1f, race %v)",
		filePerEntry, entriesPerEntry, avoidedPerEntry, avoidedFloor, entriesCeiling, raceDetectorEnabled)

	// The invariant: the file form pays for the scan and decode, and the
	// entries form does not. If the entries form starts paying it too, it
	// overtakes the file form on this fixture and this difference goes negative.
	if avoidedPerEntry < avoidedFloor {
		t.Fatalf("the file form avoided only %.2f allocations per entry against the entries form (file=%.0f, entries=%.0f, over %d entries), want at least %.1f: the entries projection's skip of the file scan + decode pass is its entire reason to exist, so either the entries form started paying that work or the file form stopped paying it",
			avoidedPerEntry, fileAllocs, entriesAllocs, entryCount, avoidedFloor)
	}
	// The difference alone would also pass if both forms grew together, so the
	// entries form's own cost is pinned. It is the cheaper form and the one
	// callers reached for precisely to avoid work; it must not drift up.
	if entriesPerEntry > entriesCeiling {
		t.Fatalf("the entries form allocated %.2f allocations per entry over %d entries, want at most %.1f: projecting already-decoded entries must not pay for decoding or scanning its input",
			entriesPerEntry, entryCount, entriesCeiling)
	}
	if len(fileTurns) != len(entryTurns) {
		t.Fatalf("turn counts diverge: file=%d entries=%d", len(fileTurns), len(entryTurns))
	}
}

const (
	// The two floors are the least extra allocation per entry the file form
	// must pay over the entries form. The race detector inflates the two forms
	// unevenly, so each build tag gets its own measured floor.
	minFileScanAllocsPerEntryPlain = 4.0
	minFileScanAllocsPerEntryRace  = 10.0

	// The two ceilings bound the entries form's own cost, a quarter above what
	// it measures in that lane: a form that got slower on its own would
	// otherwise be hidden by a file form that stayed expensive.
	maxEntriesAllocsPerEntryPlain = 20.0
	maxEntriesAllocsPerEntryRace  = 23.0
)

// maxEntriesAllocsPerEntry is this lane's ceiling on the entries form's own
// cost, split by build tag so a -race run is not failed by the detector's
// inflation and the plain run is not loosened to accommodate it.
func maxEntriesAllocsPerEntry() float64 {
	if raceDetectorEnabled {
		return maxEntriesAllocsPerEntryRace
	}
	return maxEntriesAllocsPerEntryPlain
}

// minFileScanAllocsPerEntry is this lane's floor on the work the entries form
// skips, split by build tag for the same reason as the ceiling above.
func minFileScanAllocsPerEntry() float64 {
	if raceDetectorEnabled {
		return minFileScanAllocsPerEntryRace
	}
	return minFileScanAllocsPerEntryPlain
}
