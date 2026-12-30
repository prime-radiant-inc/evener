package transcriptindex

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
)

func memoFixture(name string, turns int) fixture {
	fx := fixture{name: name, header: derivedTotalsHeader()}
	for i := 1; i <= turns; i++ {
		id := fmt.Sprintf("t%d", i)
		fx.lines = append(fx.lines,
			entryLine(opens(id, schema.TurnSpanExecution, user("q"))),
			entryLine(usageTurn(opens(id, schema.TurnSpanExecution, user("q")), 100*i, 10*i)),
		)
	}
	return fx
}

// TestDerivedTotalsMemoMatchesAFullRecomputation is the check #6417 asks for: a
// memoized answer must equal what a full recomputation of the same records
// gives, across a mixed sequence of appends.
//
// The comparison is between the resumed handle's memoized answer and a
// freshly opened handle, which recomputes from the records. Comparing against
// the transcript scan would compare an index answer to a different source:
// this handle has not necessarily folded the appended entries into turn
// summaries yet, and the scan reads raw transcript lines.
func TestDerivedTotalsMemoMatchesAFullRecomputation(t *testing.T) {
	fx := memoFixture("derived-memo", 3)
	fxHeader, lines := fx.encode(t)

	path := writeEncodedFixture(t, fxHeader, lines[:2])
	// One sidecar directory for every handle, so a later open EXTENDS the
	// previous build instead of starting a private one.
	dir := t.TempDir()

	// The long-lived handle whose memo is under test.
	x := openIndex(t, path, dir)
	defer x.Close() //nolint:errcheck // read-only test handle
	if _, _, err := x.DerivedTotals(0); err != nil {
		t.Fatalf("initial DerivedTotals: %v", err)
	}

	for _, line := range lines[2:] {
		appendBytes(t, path, line)
		// An extender folds the append into the sidecar; without it the resumed
		// handle has no reason to see a new record.
		extender := openIndex(t, path, dir)
		if _, _, err := extender.DerivedTotals(0); err != nil {
			t.Fatalf("extender DerivedTotals: %v", err)
		}
		_ = extender.Close()

		gotUsage, gotFailures, gotErr := x.DerivedTotals(0)
		if gotErr != nil {
			t.Fatalf("memoized DerivedTotals: %v", gotErr)
		}
		fresh := openIndex(t, path, dir)
		wantUsage, wantFailures, wantErr := fresh.DerivedTotals(0)
		_ = fresh.Close()
		if wantErr != nil {
			t.Fatalf("full recomputation: %v", wantErr)
		}
		if gotUsage == nil || wantUsage == nil {
			if (gotUsage == nil) != (wantUsage == nil) {
				t.Fatalf("usage presence differs: memoized=%v recomputed=%v", gotUsage, wantUsage)
			}
			continue
		}
		if *gotUsage != *wantUsage {
			t.Fatalf("memoized usage = %+v, recomputed = %+v", *gotUsage, *wantUsage)
		}
		if gotFailures != wantFailures {
			t.Fatalf("memoized failures = %d, recomputed = %d", gotFailures, wantFailures)
		}
	}
}

// TestDerivedTotalsMemoAgreesWithTheScan pins the memo against the source the
// figure is defined by: the transcript scan. It runs once over a settled index,
// so both sides describe the same folded records.

func TestDerivedTotalsMemoAgreesWithTheScan(t *testing.T) {
	fx := memoFixture("derived-memo-scan", 2)
	path := writeFixture(t, fx)
	lines := len(fx.lines)
	dir := t.TempDir()

	x := openIndex(t, path, dir)
	defer x.Close() //nolint:errcheck // read-only test handle

	for from := 0; from <= lines+1; from++ {
		gotUsage, gotFailures, gotErr := x.DerivedTotals(from)
		wantUsage, wantFailures, wantErr := apptranscript.NewTurnCache().DerivedTotalsFromFile(path, transcript.DefaultMaxLineBytes, from)
		if wantErr != nil {
			t.Fatalf("cut %d: scan failed: %v", from, wantErr)
		}
		if errors.Is(gotErr, ErrDerivedTotalsUnavailable) {
			// A cut between a turn's first and last entry cannot be expressed by
			// the turn record, so the index refuses and the caller falls back to
			// the scan. That refusal is the documented contract, not a failure —
			// what must never happen is a figure the scan would not produce.
			continue
		}
		if gotErr != nil {
			t.Fatalf("cut %d: unexpected error: %v", from, gotErr)
		}
		if gotUsage == nil || wantUsage == nil {
			if (gotUsage == nil) != (wantUsage == nil) {
				t.Fatalf("cut %d: usage presence differs: index=%v scan=%v", from, gotUsage, wantUsage)
			}
			continue
		}
		if *gotUsage != *wantUsage || gotFailures != wantFailures {
			t.Fatalf("cut %d: index = (%+v, %d), scan = (%+v, %d)", from, *gotUsage, gotFailures, *wantUsage, wantFailures)
		}
	}
}

// TestDerivedTotalsMemoSurvivesAcrossObservedReads pins the memo where
// production actually keeps it. ReadObserved wraps the handle in a fresh view
// per request (readAtLocked), so a memo stored on the view would be discarded
// before the next request could reuse it: every read of a large history would
// walk every turn record again. This drives the real entry point twice and
// requires the second read to answer without walking.
func TestDerivedTotalsMemoSurvivesAcrossObservedReads(t *testing.T) {
	fx := memoFixture("derived-memo-observed", 3)
	path := writeFixture(t, fx)
	x := openIndex(t, path, t.TempDir())
	defer x.Close() //nolint:errcheck // read-only test handle

	read := func() *appwire.EvenerUsage {
		t.Helper()
		var got *appwire.EvenerUsage
		if err := x.ReadObserved(func() time.Time { return fixtureClock }, func(s *Snapshot, _ time.Time) error {
			usage, _, err := s.DerivedTotals(0)
			got = usage
			return err
		}); err != nil {
			t.Fatalf("ReadObserved: %v", err)
		}
		return got
	}
	first := read()
	if walked := x.derivedWalks; walked != 1 {
		t.Fatalf("walks after the first observed read = %d, want 1", walked)
	}
	second := read()
	if walked := x.derivedWalks; walked != 1 {
		t.Fatalf("walks after a repeated observed read = %d, want 1: the memo did not survive the per-request view", walked)
	}
	if first == nil || second == nil {
		t.Fatalf("usage presence = (%v, %v), want both", first, second)
	}
	if *first != *second {
		t.Fatalf("repeated read usage = %+v, first = %+v", *second, *first)
	}
}

// TestDerivedTotalsReplayOwnsItsMemo is the regression a review asked for, and
// it asserts the invariant rather than staging the collision.
//
// A full-prefix replay builds a private turn table by replaying a prefix, and
// it must answer from its own memo. The memo is keyed on the table's epoch and
// turn count, which a private prefix can reach describing different records
// than the handle's full table, so sharing the handle's memo lets a historical
// read and a current read answer each other's totals. Staging that collision
// needs an exact epoch and count match, which the public API does not offer;
// the invariant that prevents it is exact and is what the fix establishes.
//
// The read below must take the replay: the tail announces a deferred
// communicate call, and reconstructAtCut refuses a cut whose tail announced one
// because the announce leaves no committed record distinguishing it from a
// re-announcement.
func TestDerivedTotalsReplayOwnsItsMemo(t *testing.T) {
	fx := memoFixture("derived-replay-memo", 2)
	fx.lines = append(fx.lines, entryLine(communicated("t2", "c1", "hello")))
	fxHeader, lines := fx.encode(t)
	path := writeEncodedFixture(t, fxHeader, lines)
	x := openIndex(t, path, t.TempDir())
	defer x.Close() //nolint:errcheck // read-only test handle

	cut := int64(len(fxHeader) + len(lines[0]) + len(lines[1]))
	if x.reconstructAtCut(cut) != nil {
		t.Fatal("the cut reconstructs, so this test would not exercise the replay fallback")
	}

	if err := x.ReadAt(cut, func(s *Snapshot) error {
		if s.index.derivedOwner != nil {
			t.Fatal("a full-prefix replay shares the handle's derived memo: its private table can reach the handle's epoch and turn count describing different records")
		}
		// The read must still answer.
		usage, _, err := s.DerivedTotals(0)
		if err != nil {
			return err
		}
		if usage == nil || usage.InputTokens != 100 {
			t.Fatalf("replay totals = %+v, want the first turn's 100 input tokens", usage)
		}
		return nil
	}); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}

	// The current-boundary view does answer from the handle, or the memo it
	// exists to serve would never be reused.
	if err := x.ReadAt(x.meta.Length, func(s *Snapshot) error {
		if s.index.derivedOwner == nil {
			t.Fatal("a current-boundary view does not answer from the handle, so its memo dies with the request")
		}
		return nil
	}); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
}
