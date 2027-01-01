package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

func firedWatchClock(at time.Time) watch.Clock {
	var clock watch.Clock
	clock.RecordTick(watch.TickDecision{Fire: true}, at, 0)
	return clock
}

func pendingEndClock() watch.Clock {
	var clock watch.Clock
	clock.MarkEndPending()
	return clock
}

// TestWatchCadencesDeriveNextFireFromTheClockFireNotAnyDelivery pins the
// derivation's anchor. A watch may legally combine output_match with
// progress_interval_ms, and both fires count a delivery, so the newest entry in
// the delivery ring is not necessarily a clock fire. The progress cadence's
// derived next fire must advance from the newest CLOCK fire; reading the ring
// would shift it to an unrelated output match (or suppress the label when the
// match instant is recent). Before the fix this test fails: the newest ring
// entry is the match, so the derived instant lands one interval after the match
// instead of one interval after the tick.
func TestWatchCadencesDeriveNextFireFromTheClockFireNotAnyDelivery(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	start := time.Unix(1_700_000_000, 0).UTC()
	// The fake clock leaves the watch's background progress timer inert; the
	// tick below is driven synchronously, doing exactly that goroutine's work.
	jm.clock = agenttest.NewFakeClockAt(start)
	freezeClockAt(jm, start)

	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{
		Operation:          "create",
		Source:             rec.JobID,
		Target:             rec.JobID,
		OutputMatch:        "ready",
		ProgressIntervalMS: watch.MinProgressIntervalMS,
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	jm.mu.Unlock()
	if !ok {
		t.Fatalf("watch %s is not installed", res.WatchID)
	}

	// One clock tick at +60s: the progress cadence's newest real fire.
	tick := start.Add(60 * time.Second)
	freezeClockAt(jm, tick)
	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("the progress tick ended the watch")
	}

	// An output match lands later, at +90s. Both deliveries are real, but only
	// the tick is a clock fire, so only the tick may anchor the cadence.
	match := start.Add(90 * time.Second)
	freezeClockAt(jm, match)
	chunk := []byte("ready\n")
	jm.feedJobOutputWithProvenance(rec.JobID, chunk, int64(len(chunk)), nil)

	snapshot, _ := jm.observeWatchByID(res.WatchID)
	if snapshot == nil {
		t.Fatalf("watch %s is not observable after its deliveries", res.WatchID)
	}
	if !jm.mu.TryLock() {
		t.Fatal("observeWatchByID returned with jm.mu still held")
	}
	jm.mu.Unlock()
	ring := snapshot.Accounting.DeliveryTimes()
	interval := time.Duration(watch.MinProgressIntervalMS) * time.Millisecond
	next, scheduled := snapshot.Clock.NextFire(snapshot.CreatedAt, interval, snapshot.OneShot, len(ring) > 0)
	cadences := watchStatusInfo(snapshot).Cadence
	// The scenario under test: the newest ring entry is the MATCH, not the tick.
	if len(ring) < 2 || ring[len(ring)-1] != match.Format(time.RFC3339Nano) {
		t.Fatalf("delivery ring = %v, want the output match at %v as the newest entry", ring, match)
	}
	// The tick stamped the clock's own history, and the match did not move it.
	if !scheduled || !next.Equal(tick.Add(interval)) {
		t.Fatalf("clock next fire = %v, %t; want one interval after %v", next, scheduled, tick)
	}

	var got string
	for _, cadence := range cadences {
		if cadence.Kind == "progress" {
			got = cadence.DerivedNextFireAt
		}
	}
	want := tick.Add(interval).Format(time.RFC3339Nano)
	if got != want {
		t.Fatalf("progress derived next fire = %q, want %q (the tick at %v, not the match at %v)", got, want, tick, match)
	}
}

// TestJobManagerHasArmedWatch covers the armed-watch predicate over fixtures
// seeded on a frozen-clock manager: an empty manager has nothing armed, a
// repeating event watch and an armed timer both count, and each single
// one-shot spent signal reads as not armed. Every row asserts through the
// locking wrapper so the table also covers the lock discipline.
func TestJobManagerHasArmedWatch(t *testing.T) {
	t.Parallel()

	t.Run("empty manager has no armed watch", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		if jm.hasArmedWatch() {
			t.Fatal("hasArmedWatch = true on an empty manager, want false")
		}
	})

	t.Run("repeating event watch is armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		if _, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}}); err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		if !jm.hasArmedWatch() {
			t.Fatal("hasArmedWatch = false with a repeating event watch, want true")
		}
	})

	t.Run("armed timer is armed", func(t *testing.T) {
		t.Parallel()
		jm := newTestJM(t)
		// The tool layer always sends Source: "self" with a timer; the manager's
		// validation rejects a timer without it.
		if _, err := jm.configureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		if !jm.hasArmedWatch() {
			t.Fatal("hasArmedWatch = false with an armed timer, want true")
		}
	})

	oneShotSpent := map[string]*watchConfig{
		"firedPendingEnd signal": {oneShot: true, clock: pendingEndClock()},
		"lastClockFire signal":   {oneShot: true, clock: firedWatchClock(time.Now())},
		"deliveryTimes signal":   {oneShot: true, accounting: watchAccounting(0, time.Now())},
	}
	for name, cfg := range oneShotSpent {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			jm.mu.Lock()
			jm.watches.Put(watchKey{Target: "*"}, cfg)
			jm.mu.Unlock()
			if jm.hasArmedWatch() {
				t.Fatalf("hasArmedWatch = true with a spent one-shot (%s), want false", name)
			}
		})
	}
}
