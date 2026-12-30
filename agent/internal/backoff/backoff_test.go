package backoff

import (
	"testing"
	"time"
)

func TestBackoffDelayDoublesAndSaturatesAtMax(t *testing.T) {
	const initial, limit = 20 * time.Millisecond, 100 * time.Millisecond
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 20 * time.Millisecond},
		{1, 40 * time.Millisecond},
		{2, 80 * time.Millisecond},
		{3, limit},
		{4, limit},
		{1000, limit},
	}
	for _, tc := range cases {
		if got := Delay(tc.attempt, initial, limit); got != tc.want {
			t.Fatalf("Delay(%d) = %v, want %v", tc.attempt, got, tc.want)
		}
	}
}

func TestBackoffTimerFiringOwnsTheTimerUntilSuperseded(t *testing.T) {
	var b Timer
	delay, gen := b.Arm()
	if delay != InitialDelay || !b.Active() {
		t.Fatalf("first arm = (%v, active %v), want the initial delay armed", delay, b.Active())
	}
	if !b.Fire(gen) || b.Active() {
		t.Fatalf("a current firing must own the timer and leave it unarmed")
	}

	_, gen = b.Arm()
	b.Reset()
	if b.Fire(gen) {
		t.Fatalf("a firing armed before a reset must be ignored")
	}
	if b.Active() || b.Delay() != InitialDelay {
		t.Fatalf("after reset: active %v delay %v, want unarmed at the initial delay", b.Active(), b.Delay())
	}

	_, stale := b.Arm()
	b.disarm()
	_, current := b.Arm()
	if b.Fire(stale) || !b.Fire(current) {
		t.Fatalf("only the newest arm may fire after a disarm and re-arm")
	}
}

func TestBackoffTimerDisarmIfArmedLeavesAnIdleTimerAlone(t *testing.T) {
	var b Timer
	b.DisarmIfArmed()
	if b.generation != 0 {
		t.Fatalf("generation = %d, want an idle timer untouched", b.generation)
	}
	b.Arm()
	b.DisarmIfArmed()
	if b.generation != 2 || b.Active() {
		t.Fatalf("armed timer: generation %d active %v, want it disarmed", b.generation, b.Active())
	}
}

func TestBackoffTimerSettleDoublesToCeilingAndResetsWhenDone(t *testing.T) {
	const ceiling = 5 * time.Second
	var b Timer
	delay := InitialDelay
	for range 10 {
		b.Settle(true, delay, ceiling)
		delay = b.Delay()
		if delay > ceiling {
			t.Fatalf("delay %v exceeds the ceiling %v", delay, ceiling)
		}
	}
	if b.Delay() != ceiling {
		t.Fatalf("delay = %v, want saturation at %v", b.Delay(), ceiling)
	}
	b.Settle(false, b.Delay(), ceiling)
	if b.Delay() != InitialDelay {
		t.Fatalf("delay = %v, want a rail with no pending work back at the initial delay", b.Delay())
	}
}

// The stable-delegate rail doubles the delay current at fire time, not the one
// the timer was armed with: a delay reset that landed while the timer was
// armed holds. The other rails double the armed delay.
func TestBackoffTimerSettleFromArmedDelayVersusCurrentDelay(t *testing.T) {
	var armedDelayRail, currentDelayRail Timer
	armedDelayRail.delay = 4 * time.Second
	currentDelayRail.delay = 4 * time.Second
	armed, _ := armedDelayRail.Arm()
	currentDelayRail.Arm()

	armedDelayRail.delay = InitialDelay // a delay reset while armed
	currentDelayRail.delay = InitialDelay

	armedDelayRail.Settle(true, armed, MaxDelay)
	currentDelayRail.Settle(true, currentDelayRail.Delay(), MaxDelay)
	if armedDelayRail.Delay() != MaxDelay {
		t.Fatalf("armed-delay doubling = %v, want %v", armedDelayRail.Delay(), MaxDelay)
	}
	if want := 2 * InitialDelay; currentDelayRail.Delay() != want {
		t.Fatalf("fire-time doubling = %v, want the reset to hold at %v", currentDelayRail.Delay(), want)
	}
}

// A rail whose work succeeded starts its next episode at the initial delay
// while a retry armed for other work stays armed: that retry fires, and the
// backoff doubles from the reset delay rather than the delay it was armed with.
func TestBackoffTimerResetDelayKeepsAnArmedFiring(t *testing.T) {
	var b Timer
	b.Settle(true, InitialDelay, MaxDelay)
	b.Settle(true, 2*InitialDelay, MaxDelay)
	_, armed := b.Arm()
	if b.Delay() != 4*InitialDelay {
		t.Fatalf("armed delay = %v, want the delay the timer was armed with", b.Delay())
	}

	b.ResetDelay()

	if !b.Active() || !b.Fire(armed) {
		t.Fatalf("a delay reset must leave the armed firing current")
	}
	b.Settle(true, b.Delay(), MaxDelay)
	if b.Delay() != 2*InitialDelay {
		t.Fatalf("delay after the reset firing = %v, want %v doubled from the reset delay", b.Delay(), 2*InitialDelay)
	}
}

func TestBackoffTimerArmKeepsTheDelayItWasArmedWith(t *testing.T) {
	var b Timer
	delay, _ := b.Arm()
	if b.Delay() != delay {
		t.Fatalf("armed at %v but delay = %v, want the delay the firing was armed with", delay, b.Delay())
	}
}
