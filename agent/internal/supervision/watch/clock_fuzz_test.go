//go:build evenerfuzz

package watch

import (
	"testing"
)

// FuzzWvProgressTick drives Clock.DecideTick over adversarial tick snapshots.
//
// Oracles (beyond never-panic):
//   - determinism: the same snapshot yields the same decision;
//   - mutual exclusion: a send delivery and a notification are
//     never both requested by one tick;
//   - mutual exclusion: a coalesced tick never also fires;
//   - a tick that neither fires nor coalesces keeps the goroutine alive only to
//     retry a fired one-shot's end;
//   - a live tick either fires or coalesces, unless it is retrying a one-shot's end,
//     which never fires again. Coalescing is the only way a live tick delivers
//     nothing, and it is exactly the quiet job-targeted tick: never a timer,
//     never a session target, never a target in transition, never the first
//     tick, and never with new output;
//   - a coalesced tick keeps its goroutine alive (it may never go inert) and
//     asks for no one-shot end;
//   - a fire routes exactly one way, and keeps the goroutine alive unless it is
//     a one-shot timer's single fire, which is also its last;
//   - a one-shot end is asked for exactly on a one-shot's fire and on every
//     retry tick, and never for a repeating timer.
func FuzzWvProgressTick(f *testing.F) {
	f.Add(false, true, false, true, true, false, false, false, false, false, int64(0), int64(0), "dlg_1")
	f.Add(false, true, true, false, false, true, false, false, false, false, int64(0), int64(0), "*")
	f.Add(true, true, true, true, true, false, false, false, false, false, int64(0), int64(0), "job_x")
	f.Add(false, true, true, false, false, true, true, false, false, false, int64(0), int64(0), "*")
	f.Add(false, false, false, false, false, false, false, false, false, false, int64(0), int64(0), "")
	// The coalescing shape: a quiet job-targeted tick that has already delivered.
	f.Add(false, true, false, true, false, false, false, false, true, false, int64(64), int64(64), "job_x")
	// The same quiet shape after its target vanished: the liveness gate answers
	// first, so the tick is gated out rather than coalesced.
	f.Add(false, true, false, false, false, false, false, false, true, false, int64(64), int64(64), "job_x")

	f.Fuzz(func(t *testing.T, closing, stillRegistered, sessionTarget, targetRunning, hasSend, oneShot, firedPendingEnd, timer, tickFired, targetTransitioning bool, targetOutputBytes, lastTickOutputBytes int64, target string) {
		clock := Clock{tickFired: tickFired, lastTickOutputBytes: lastTickOutputBytes, firedPendingEnd: firedPendingEnd}
		snap := Tick{
			Closing:             closing,
			StillRegistered:     stillRegistered,
			SessionTarget:       sessionTarget,
			TargetRunning:       targetRunning,
			HasSend:             hasSend,
			OneShot:             oneShot,
			Timer:               timer,
			TargetTransitioning: targetTransitioning,
			TargetOutputBytes:   targetOutputBytes,
			Target:              target,
		}
		dec := clock.DecideTick(snap)
		if dec2 := clock.DecideTick(snap); dec != dec2 {
			t.Fatalf("non-deterministic: %+v vs %+v", dec, dec2)
		}
		if dec.SendDelivery && dec.Notify {
			t.Fatalf("send delivery and notification are mutually exclusive: %+v", dec)
		}
		if dec.Fire && dec.Coalesce {
			t.Fatalf("a tick cannot both fire and coalesce: %+v", dec)
		}
		retrying := stillRegistered && !closing && firedPendingEnd
		if !dec.Fire && !dec.Coalesce && dec.KeepAlive != retrying {
			t.Fatalf("only a fired one-shot's end retry keeps the goroutine alive without firing or coalescing: %+v", dec)
		}
		if stillRegistered && !closing && !retrying && (sessionTarget || targetRunning) && !dec.Fire && !dec.Coalesce {
			t.Fatalf("live tick must fire or coalesce: %+v", dec)
		}
		// Only a quiet job-targeted tick coalesces. A vanished target fails the
		// liveness gate first, so it neither coalesces nor fires.
		wantCoalesce := stillRegistered && !closing && !retrying &&
			targetRunning && !timer && !sessionTarget && !targetTransitioning && tickFired &&
			targetOutputBytes <= lastTickOutputBytes
		if dec.Coalesce != wantCoalesce {
			t.Fatalf("coalesce = %t, want %t for this snapshot: %+v", dec.Coalesce, wantCoalesce, snap)
		}
		if dec.Coalesce {
			if !dec.KeepAlive {
				t.Fatalf("a coalesced tick must keep its goroutine alive: %+v", dec)
			}
			if dec.SendDelivery || dec.Notify || dec.EndOneShot || dec.NotifyJobID != "" {
				t.Fatalf("a coalesced tick must deliver nothing and end nothing: %+v", dec)
			}
		}
		if retrying && (dec.Fire || !dec.EndOneShot) {
			t.Fatalf("an end retry must ask for the end and deliver nothing: %+v", dec)
		}
		if dec.Fire {
			if dec.KeepAlive == oneShot {
				t.Fatalf("a fire keeps the goroutine alive unless it is a one-shot's last: %+v", dec)
			}
			if dec.SendDelivery == dec.Notify {
				t.Fatalf("a firing tick must route exactly one way: %+v", dec)
			}
			if dec.EndOneShot != oneShot {
				t.Fatalf("only a one-shot's fire ends the watch: %+v", dec)
			}
		}
		// A notification for a session target carries no job id;
		// for a concrete target it echoes the target.
		if dec.Notify {
			if sessionTarget && dec.NotifyJobID != "" {
				t.Fatalf("session-target notification must have empty job id: %+v", dec)
			}
			if !sessionTarget && dec.NotifyJobID != target {
				t.Fatalf("concrete-target notification must echo target %q: %+v", target, dec)
			}
		}
	})
}
