package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/backoff"
)

func TestBackoffDelayCallersKeepTheirSchedules(t *testing.T) {
	ms := time.Millisecond
	for attempt, want := range []time.Duration{20 * ms, 40 * ms, 50 * ms, 50 * ms} {
		if got := shellFinalizeBackoff(attempt); got != want {
			t.Fatalf("shellFinalizeBackoff(%d) = %v, want %v", attempt, got, want)
		}
	}
	for attempt, want := range []time.Duration{20 * ms, 40 * ms, 80 * ms, 160 * ms, 200 * ms, 200 * ms} {
		if got := durabilityRetryBackoff(attempt); got != want {
			t.Fatalf("durabilityRetryBackoff(%d) = %v, want %v", attempt, got, want)
		}
	}
}

// Each retry rail is a generation-guarded one-shot timer: a reset that lands
// while the timer is armed strands that firing, and a firing that stays current
// doubles the delay for the next arm. These pin both for the rails whose
// owning file has no other fake-clock coverage of them.

func TestRunningTurnNameRetryResetWhileArmedStrandsTheFiring(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	s := h.sess

	s.scheduleRunningTurnNameRetry(backoff.MaxDelay)
	s.resetRunningTurnNameRetry()
	h.clock.Advance(backoff.InitialDelay)
	h.clock.Drain()
	if got := h.wakeCount(); got != 0 {
		t.Fatalf("wakes after the armed firing was reset = %d, want 0", got)
	}

	s.scheduleRunningTurnNameRetry(backoff.MaxDelay)
	h.clock.Advance(backoff.InitialDelay)
	h.clock.Drain()
	<-h.woken
	s.turnNameRetryMu.Lock()
	active, delay := s.turnNameRetry.Active(), s.turnNameRetry.Delay()
	s.turnNameRetryMu.Unlock()
	if active || delay != 2*backoff.InitialDelay {
		t.Fatalf("after a current firing: active %v delay %v, want unarmed and doubled", active, delay)
	}
}

func TestRunningTurnNameRetryDoublesOnlyToItsCeiling(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	s := h.sess
	ceiling := 3 * backoff.InitialDelay

	for range 4 {
		s.scheduleRunningTurnNameRetry(ceiling)
		s.turnNameRetryMu.Lock()
		delay := s.turnNameRetry.Delay()
		s.turnNameRetryMu.Unlock()
		if delay <= 0 {
			delay = backoff.InitialDelay
		}
		h.clock.Advance(delay)
		h.clock.Drain()
		<-h.woken
	}
	s.turnNameRetryMu.Lock()
	delay := s.turnNameRetry.Delay()
	s.turnNameRetryMu.Unlock()
	if delay != ceiling {
		t.Fatalf("delay after repeated firings = %v, want the ceiling %v", delay, ceiling)
	}
}

func TestDelegateDeliveryRetryResetWhileArmedStrandsTheFiring(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	s := h.sess
	clk := h.clock

	s.delegateDeliveryMu.Lock()
	s.pendingDelegateDeliveries = append(s.pendingDelegateDeliveries, delegateDeliveryPlan{})
	s.scheduleDelegateDeliveryRetryLocked()
	s.resetDelegateDeliveryRetryLocked()
	s.delegateDeliveryMu.Unlock()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if got := h.wakeCount(); got != 0 {
		t.Fatalf("wakes after the armed firing was reset = %d, want 0", got)
	}

	s.delegateDeliveryMu.Lock()
	s.scheduleDelegateDeliveryRetryLocked()
	s.delegateDeliveryMu.Unlock()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	<-h.woken
	s.delegateDeliveryMu.Lock()
	active, delay, wake := s.delegateDeliveryRetry.Active(), s.delegateDeliveryRetry.Delay(), s.delegateDeliveryWake
	s.delegateDeliveryMu.Unlock()
	if active || !wake || delay != 2*backoff.InitialDelay {
		t.Fatalf("after a current firing: active %v wake %v delay %v, want unarmed, woken and doubled", active, wake, delay)
	}
}

func TestDelegateDeliveryRetryWithNothingPendingStartsOver(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	s := h.sess

	s.delegateDeliveryMu.Lock()
	s.pendingDelegateDeliveries = append(s.pendingDelegateDeliveries, delegateDeliveryPlan{})
	s.delegateDeliveryMu.Unlock()

	// Two firings that find the plan pending back the rail off to four times
	// the initial delay. Each spends the wake it owed, and the next arm needs
	// that wake clear, as a flush leaves it.
	for _, step := range []time.Duration{backoff.InitialDelay, 2 * backoff.InitialDelay} {
		s.delegateDeliveryMu.Lock()
		s.delegateDeliveryWake = false
		s.scheduleDelegateDeliveryRetryLocked()
		s.delegateDeliveryMu.Unlock()
		h.clock.Advance(step)
		h.clock.Drain()
		<-h.woken
	}

	s.delegateDeliveryMu.Lock()
	s.delegateDeliveryWake = false
	s.scheduleDelegateDeliveryRetryLocked()
	// The plan drains before the retry armed for it fires.
	s.pendingDelegateDeliveries = nil
	s.delegateDeliveryMu.Unlock()
	wakes := h.wakeCount()
	h.clock.Advance(4 * backoff.InitialDelay)
	h.clock.Drain()

	s.delegateDeliveryMu.Lock()
	delay := s.delegateDeliveryRetry.Delay()
	s.delegateDeliveryMu.Unlock()
	if delay != backoff.InitialDelay {
		t.Fatalf("delay after the work drained = %v, want the initial delay", delay)
	}
	if got := h.wakeCount() - wakes; got != 0 {
		t.Fatalf("wakes with nothing pending = %d, want 0", got)
	}
}
