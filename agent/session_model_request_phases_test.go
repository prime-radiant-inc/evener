package agent

// Tests pinning what the fold phase of prepareModelRequestWithError leaves
// for the history phase: the in-flight boundary.

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

func prepareRound(t *testing.T, s *Session, round int) {
	t.Helper()
	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), round, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
}

func baselineAndHistoryLen(s *Session) (baseline, historyLen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnBoundaries.InFlight, len(s.history)
}

// With no context strategy there is no fold phase, so round zero must
// establish the in-flight boundary at the end of the live history itself.
func TestPrepareModelRequest_RoundZeroWithoutStrategyBoundsInFlightAtHistoryEnd(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.strategy = nil
	seedNumberedSessionHistory(t, s, 5)

	prepareRound(t, s, 0)

	if baseline, n := baselineAndHistoryLen(s); baseline != n {
		t.Fatalf("replay.Boundaries.InFlight = %d, want the live history length %d", baseline, n)
	}
}

// A later round that wins a fold translates the existing boundary past the
// removed turns instead of resetting it: a boundary at the old history end
// lands at the folded history's end.
func TestPrepareModelRequest_LaterRoundFoldShiftsBoundaryWithRemovedTurns(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedNumberedSessionHistory(t, s, 12)
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	forcePressureAbove(t, s, 0.92)
	s.mu.Lock()
	before := len(s.history)
	s.turnBoundaries.InFlight = before
	s.mu.Unlock()

	prepareRound(t, s, 1)

	baseline, n := baselineAndHistoryLen(s)
	if n >= before {
		t.Fatalf("test setup: fold removed nothing (%d -> %d turns)", before, n)
	}
	if baseline != n {
		t.Fatalf("replay.Boundaries.InFlight = %d, want %d: the boundary must follow the removed turns", baseline, n)
	}
}

// TestTurnBoundaries_FoldAdjustments pins the paired boundary arithmetic
// through shrink, grow, and the filtered-fold rebase (#7719). The per-boundary
// injected corrections and divergent starting positions matter after a
// quota-wait model switch moves inFlight while image stays at the opening turn.
func TestTurnBoundaries_FoldAdjustments(t *testing.T) {
	t.Parallel()
	t.Run("shrink applies each boundary's own injected count", func(t *testing.T) {
		t.Parallel()
		b := replay.Boundaries{InFlight: 5, Image: 3}
		// A marker removed between the image boundary (3) and the replay
		// boundary (5) shifts only the replay boundary.
		b.Shrink(10, 10, replay.Boundaries{InFlight: 1})
		if b.InFlight != 4 || b.Image != 3 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (4, 3)", b.InFlight, b.Image)
		}
	})

	t.Run("grow counts restored rows before each boundary", func(t *testing.T) {
		t.Parallel()
		b := replay.Boundaries{InFlight: 5, Image: 3}
		b.Grow([]int{1, 4}, false)
		if b.InFlight != 7 || b.Image != 4 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (7, 4)", b.InFlight, b.Image)
		}
	})

	t.Run("rebase shifts drops, applies per-boundary correction and grows restored rows", func(t *testing.T) {
		t.Parallel()
		b := replay.Boundaries{InFlight: 7, Image: 4}
		b.RebaseAfterFilteredFold([]int{1, 3, 5}, 10, 10, replay.Boundaries{InFlight: 1}, []int{0})
		// Drops shift in-flight 7→4 and image 4→2; the in-flight-only injected
		// correction shrinks in-flight 4→3; restored row at 0 grows both to 4, 3.
		if b.InFlight != 4 || b.Image != 3 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (4, 3)", b.InFlight, b.Image)
		}
	})
}
