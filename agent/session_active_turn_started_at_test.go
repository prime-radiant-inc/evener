package agent

import "testing"

// The in-flight turn's start time is reported only while a turn is running, even
// when a start time from an earlier turn is still recorded.
func TestActiveTurnStartedAtMillisIsZeroOutsideAProcessingTurn(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	started := frozenTestTime

	s.mu.Lock()
	s.turnStartedAt = started
	s.state = SessionProcessing
	s.mu.Unlock()
	if got, want := s.ActiveTurnStartedAtMillis(), started.UnixMilli(); got != want {
		t.Fatalf("processing: ActiveTurnStartedAtMillis = %d, want %d", got, want)
	}

	s.mu.Lock()
	s.state = SessionIdle
	s.mu.Unlock()
	if got := s.ActiveTurnStartedAtMillis(); got != 0 {
		t.Fatalf("idle with a recorded start: ActiveTurnStartedAtMillis = %d, want 0", got)
	}
}
