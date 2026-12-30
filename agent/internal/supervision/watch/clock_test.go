package watch

import "testing"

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

	// Even a job with no output delivers its first tick.
	var first Clock
	if dec := first.DecideTick(Tick{StillRegistered: true, TargetRunning: true}); !dec.Fire || dec.Coalesce {
		t.Fatalf("first tick decision = %+v, want a delivery", dec)
	}

	// A repeating self timer has no output stream to grow.
	timer := Tick{StillRegistered: true, SessionTarget: true, Timer: true}
	repeat := Clock{tickFired: true}
	if dec := repeat.DecideTick(timer); !dec.Fire || dec.Coalesce {
		t.Fatalf("timer tick decision = %+v, want a delivery", dec)
	}
}
