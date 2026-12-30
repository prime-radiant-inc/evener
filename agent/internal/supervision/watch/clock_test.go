package watch

import (
	"testing"
	"time"
)

// A progress tick for a watch that is closing or no longer registered does
// nothing and does not keep its timer alive.
func TestDecideProgressTickEndsForAClosingOrUnregisteredWatch(t *testing.T) {
	t.Parallel()
	var clock Clock
	live := Tick{StillRegistered: true, SessionTarget: true, Timer: true}
	if got := clock.DecideTick(live); !got.KeepAlive {
		t.Fatalf("control: a registered session-target tick = %+v, want it kept alive", got)
	}
	for name, snap := range map[string]Tick{
		"closing":      {Closing: true, StillRegistered: true, SessionTarget: true, Timer: true},
		"unregistered": {StillRegistered: false, SessionTarget: true, Timer: true},
	} {
		if got := clock.DecideTick(snap); got != (TickDecision{}) {
			t.Fatalf("%s: decision = %+v, want nothing to do", name, got)
		}
	}
}

// The pure gate, pinned directly: a snapshot that is quiet in every other
// respect still fires when the target is in transition, and coalesces when it
// is not. This is the terminal/stop transition claim at the decision core, where
// it cannot be masked by a rail.
func TestDecideProgressTickTransitionIsNeverCoalesced(t *testing.T) {
	t.Parallel()
	clock := Clock{tickFired: true, lastTickOutputBytes: 64}
	quiet := Tick{
		StillRegistered:   true,
		TargetRunning:     true,
		TargetOutputBytes: 64,
	}
	if dec := clock.DecideTick(quiet); !dec.Coalesce || dec.Fire {
		t.Fatalf("quiet tick decision = %+v, want coalesce with no fire", dec)
	}
	if dec := clock.DecideTick(quiet); !dec.KeepAlive {
		t.Fatalf("quiet tick decision = %+v, want the ticker kept alive", dec)
	}

	transitioning := quiet
	transitioning.TargetTransitioning = true
	dec := clock.DecideTick(transitioning)
	if !dec.Fire || dec.Coalesce || !dec.Notify {
		t.Fatalf("transitioning tick decision = %+v, want a delivered notification", dec)
	}

	// The first tick is never coalesced, whatever the output baseline says.
	first := clock
	first.tickFired = false
	if dec := first.DecideTick(quiet); !dec.Fire || dec.Coalesce {
		t.Fatalf("first tick decision = %+v, want a delivery", dec)
	}

	// A timer's cadence is time, not output: it keeps delivering.
	timer := quiet
	timer.Timer = true
	if dec := clock.DecideTick(timer); !dec.Fire || dec.Coalesce {
		t.Fatalf("timer tick decision = %+v, want a delivery", dec)
	}

	// A session target has no output stream to grow.
	session := quiet
	session.SessionTarget = true
	session.TargetRunning = false
	if dec := clock.DecideTick(session); !dec.Fire || dec.Coalesce {
		t.Fatalf("session tick decision = %+v, want a delivery", dec)
	}
}

func TestClockCoalescingAdvancesOnlyTheCadence(t *testing.T) {
	t.Parallel()
	var clock Clock
	start := time.Unix(1700000000, 0)
	tick := Tick{StillRegistered: true, TargetRunning: true}
	for i, output := range []int64{64, 32, 64, 65} {
		tick.TargetOutputBytes = output
		dec := clock.DecideTick(tick)
		wantFire := i == 0 || i == 3
		if dec.Fire != wantFire || dec.Coalesce == wantFire {
			t.Fatalf("tick %d at byte %d: %+v, want fire=%t", i, output, dec, wantFire)
		}
		at := start.Add(time.Duration(i+1) * time.Minute)
		clock.RecordTick(dec, at, output)
		if next, ok := clock.NextFire(start, time.Minute, false, true); !ok || !next.Equal(at.Add(time.Minute)) {
			t.Fatalf("tick %d: next = %v, %t; want a minute after %v", i, next, ok, at)
		}
	}
}

func TestClockRetriesPendingEndEvenAfterTargetExit(t *testing.T) {
	t.Parallel()
	var clock Clock
	clock.MarkEndPending()
	tick := Tick{StillRegistered: true, OneShot: true, Timer: true}
	if dec := clock.DecideTick(tick); dec != (TickDecision{KeepAlive: true, EndOneShot: true}) {
		t.Fatalf("pending end decision = %+v, want retry only", dec)
	}
	if next, ok := clock.NextFire(time.Unix(1700000000, 0), time.Minute, true, false); ok {
		t.Fatalf("pending end has next fire at %v", next)
	}
	tick.StillRegistered = false
	if dec := clock.DecideTick(tick); dec != (TickDecision{}) {
		t.Fatalf("detached clock decided %+v", dec)
	}
}
