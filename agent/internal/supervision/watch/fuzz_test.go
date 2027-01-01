//go:build evenerfuzz

package watch

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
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

// FuzzWxEvaluateWatchEvent drives EvaluateEvent — the pure decision core
// lifted out of onSessionEvent — with adversarial watch snapshots and events,
// asserting the invariants that the effectful onSessionEvent wrapper relies on.
// Oracles (beyond never-panic):
//   - determinism: the same (snapshot, event) yields the same decision;
//   - inactive target never matches or sends;
//   - a send decision implies the watch both matched AND has a send target;
//   - eventCount only ever holds or advances by one (throttle accounting).
func FuzzWxEvaluateWatchEvent(f *testing.F) {
	kinds := []events.EventKind{
		events.EventJobStarted, events.EventJobFinished, events.EventContextCompaction,
		events.EventError, events.EventCommunicate,
	}
	f.Add("job_1", true, false, uint8(1), "job_1", true, "dlg_2", 0, 0, uint8(2), "hi")
	f.Add("*", true, true, uint8(2), "sess_x", false, "", 3, 5, uint8(0), "")
	f.Add("", false, false, uint8(0), "w", false, "", 0, 0, uint8(1), "x")

	f.Fuzz(func(t *testing.T, target string, active, wildcard bool, kindSel uint8,
		watchID string, hasSend bool, sendTo string, triggerEvery, eventCount int,
		triggerSel uint8, dataText string) {

		kind := kinds[int(kindSel)%len(kinds)]
		snap := EventSnapshot{
			Target:         target,
			TargetActive:   active,
			WildcardEvents: wildcard,
			EventKinds:     map[events.EventKind]bool{kind: true},
			WatchID:        watchID,
			Generation:     "g1",
			TriggerKind:    kinds[int(triggerSel)%len(kinds)],
			TriggerEvery:   triggerEvery,
			EventCount:     eventCount,
			HasSend:        hasSend,
			SendTo:         sendTo,
		}
		ev := events.SessionEvent{Kind: kind, Data: events.JobStartedData{JobID: dataText}}

		dec := EvaluateEvent(snap, ev)
		if dec2 := EvaluateEvent(snap, ev); dec != dec2 {
			t.Fatalf("non-deterministic: %+v vs %+v", dec, dec2)
		}
		if !active && (dec.Matched || dec.Send) {
			t.Fatalf("inactive target must not match/Send: %+v", dec)
		}
		if dec.Send && !dec.Matched {
			t.Fatalf("send implies Matched: %+v", dec)
		}
		if dec.Send && !snap.HasSend {
			t.Fatalf("send decision without a send Target: %+v", dec)
		}
		if dec.EventCount < eventCount || dec.EventCount > eventCount+1 {
			t.Fatalf("eventCount %d out of [%d,%d]", dec.EventCount, eventCount, eventCount+1)
		}

		// Inform+breaker invariant: the routing decision is provenance-
		// INDEPENDENT. An event carrying this watch's own (watch_id,
		// generation) key must decide identically to the bare event — the echo
		// is delivered and classified at the observation site, never gated
		// here (the runaway fuse in recordWatchSend bounds the loop).
		selfEv := ev
		selfEv.Provenance = provenance.WithWatch(nil, snap.WatchID, snap.Generation, "wd_fuzz", "sess_fuzz", snap.Target)
		if selfDec := EvaluateEvent(snap, selfEv); selfDec != dec {
			t.Fatalf("self-influenced provenance changed the decision: %+v vs %+v", selfDec, dec)
		}
	})
}
