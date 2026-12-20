package agent

// Tests pinning what the fold phase of prepareModelRequestWithError leaves
// for the history phase: the in-flight boundary.

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
)

func prepareRound(t *testing.T, s *Session, round int) {
	t.Helper()
	var rt events.RoundTimings
	if _, _, _, _, _, _, err := s.prepareModelRequestWithError(context.Background(), round, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
}

func baselineAndHistoryLen(s *Session) (baseline, historyLen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnBoundaries.inFlight, len(s.history)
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
		t.Fatalf("turnBoundaries.inFlight = %d, want the live history length %d", baseline, n)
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
	s.turnBoundaries.inFlight = before
	s.mu.Unlock()

	prepareRound(t, s, 1)

	baseline, n := baselineAndHistoryLen(s)
	if n >= before {
		t.Fatalf("test setup: fold removed nothing (%d -> %d turns)", before, n)
	}
	if baseline != n {
		t.Fatalf("turnBoundaries.inFlight = %d, want %d: the boundary must follow the removed turns", baseline, n)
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
		for _, tc := range []struct {
			name                    string
			injected, imageInjected int
			want                    turnBoundaries
		}{
			{"in-flight marker only", 1, 0, turnBoundaries{inFlight: 4, image: 3}},
			{"image marker only", 0, 1, turnBoundaries{inFlight: 5, image: 2}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				b := turnBoundaries{inFlight: 5, image: 3}
				b.shrink(10, 10, turnBoundaries{inFlight: tc.injected, image: tc.imageInjected})
				if b != tc.want {
					t.Fatalf("boundaries = (in-flight %d, image %d), want (%d, %d)", b.inFlight, b.image, tc.want.inFlight, tc.want.image)
				}
			})
		}
	})

	t.Run("grow counts restored rows before each boundary", func(t *testing.T) {
		t.Parallel()
		b := turnBoundaries{inFlight: 5, image: 3}
		b.grow([]int{1, 4}, false)
		if b.inFlight != 7 || b.image != 4 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (7, 4)", b.inFlight, b.image)
		}
	})

	t.Run("rebase shifts drops, applies per-boundary correction and grows restored rows", func(t *testing.T) {
		t.Parallel()
		b := turnBoundaries{inFlight: 7, image: 4}
		b.rebaseAfterFilteredFold([]int{1, 3, 5}, 10, 10, turnBoundaries{inFlight: 1}, []int{0})
		// Drops shift in-flight 7→4 and image 4→2; the in-flight-only injected
		// correction shrinks in-flight 4→3; restored row at 0 grows both to 4, 3.
		if b.inFlight != 4 || b.image != 3 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (4, 3)", b.inFlight, b.image)
		}
	})
}
