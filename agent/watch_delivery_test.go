package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

// TestPersistPendingWatchSendEvictsBeforeStableVerification pins the
// eviction/runtime ordering fixed for roborev on head 68a473c: the
// cap-overflow eviction events land in the same batch as the pending event,
// so the evicted keys must leave the runtime map BEFORE the fallible
// CompleteWatchEnqueue/refold verification — not after it. A verification
// failure still returns persisted=true with the batch already durable, and
// the journal and the runtime map must agree on that path too.
//
// The fault injection fails CompleteWatchEnqueue deterministically: the
// overflow send begins a real stable enqueue, then the test steals the live
// enqueue receipt out of the controller (the stop-capture path in
// TestDelegateWatch_StopFencesAndDrainsBothReceiptClasses proves
// receipts stay completable once admitted) so completion reports a stale
// lease. The batch (pending + eviction) is already durable at that point,
// and the return carries persisted=true + the completion failure. The
// evicted key must already be gone from the runtime map.
func TestPersistPendingWatchSendEvictsBeforeStableVerification(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	jm := fixture.sourceJM
	cfg := fixture.onlyWatchConfig(t)

	build := func(target string) watchSendDelivery {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.watchSendSnapshot(cfg, target, "test", events.SessionEvent{SessionID: jm.sessionID})
	}

	// Fill the pending map to the cap through the durable path. Distinct
	// watched identities build distinct pending keys (ResolvedWatchedIdentity
	// is part of the key), so the map actually grows to the cap instead of
	// coalescing onto one entry.
	for i := range defaultWatchSendPendingCap {
		if _, _, ok, err := jm.recordWatchSend(build(fmt.Sprintf("target_%d", i))); err != nil || !ok {
			t.Fatalf("fill send %d: ok=%v err=%v", i, ok, err)
		}
	}
	if len(cfg.pending) != defaultWatchSendPendingCap {
		t.Fatalf("pending entries = %d, want %d", len(cfg.pending), defaultWatchSendPendingCap)
	}
	oldestKey := cfg.pendingOrder[0]

	// Gate the overflow send's completion: once its batch has landed (seen
	// via the batch seam), steal the live enqueue receipt so
	// CompleteWatchEnqueue reports a stale lease. Every boundary hook fires
	// in order (enqueue admission, then completion), so the completion gate
	// waits for the batch to land first.
	origBoundary := jm.watchReceiptBoundary
	var boundaries int
	batchLanded := make(chan struct{})
	releaseCompletion := make(chan struct{})
	jm.watchReceiptBoundary = func() {
		boundaries++
		if origBoundary != nil {
			origBoundary()
		}
		// The completion boundary is the second hook call (admission is the
		// first). Wait until the batch is durable, then steal the live
		// enqueue receipt so CompleteWatchEnqueue reports a stale lease.
		if boundaries == 2 {
			<-batchLanded
			fixture.controller.mu.Lock()
			for token := range fixture.controller.watchEnqueues {
				delete(fixture.controller.watchEnqueues, token)
			}
			fixture.controller.mu.Unlock()
			<-releaseCompletion
		}
	}
	origBatch := jm.appendEvents
	jm.appendEvents = func(evts []jobstore.Event) error {
		err := origBatch(evts)
		// The overflow group is the only multi-event append in this test:
		// one pending event plus one cap-overflow eviction event.
		if err == nil && len(evts) == 2 {
			close(batchLanded)
		}
		return err
	}
	type overflowResult struct {
		state   jobstore.WatchSendState
		persist bool
		err     error
	}
	done := make(chan overflowResult, 1)
	go func() {
		state, _, ok, err := jm.recordWatchSend(build("target_overflow"))
		done <- overflowResult{state: state, persist: ok, err: err}
	}()
	// Wait for the batch to land, then release the gated completion.
	<-batchLanded
	close(releaseCompletion)
	res := <-done
	jm.appendEvents = origBatch
	jm.watchReceiptBoundary = origBoundary
	if res.err == nil || !res.persist {
		t.Fatalf("overflow with failed verification: ok=%v err=%v, want persisted=true + the completion failure", res.persist, res.err)
	}

	// The batch is durable (pending + eviction landed)...
	folded := loadWatchSendRecord(t, jm).Pending
	if folded[res.state.Key] == nil {
		t.Fatal("overflow send missing from durable pending fold")
	}
	if folded[oldestKey] != nil {
		t.Fatal("evicted oldest key still in durable pending fold")
	}
	// ...and the runtime map agrees: the evicted key is gone even though the
	// verification failed.
	jm.mu.Lock()
	_, evictedStillHeld := cfg.pending[oldestKey]
	_, newcomerHeld := cfg.pending[res.state.Key]
	jm.mu.Unlock()
	if evictedStillHeld {
		t.Fatal("evicted oldest key still in runtime pending map after failed verification")
	}
	if !newcomerHeld {
		t.Fatal("overflow send missing from runtime pending map after failed verification")
	}
}

// TestPersistPendingWatchSendPersistsEachEvictionOnce guards the batch path
// against persisting an eviction's terminal events twice: once in the group
// write and again in a per-eviction loop. A duplicated EventWatchSendEvicted
// collapses invisibly in the durable fold (a map keyed by watch), so this
// counts the raw journal records instead: exactly one eviction event per
// overflow.
func TestPersistPendingWatchSendPersistsEachEvictionOnce(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "caller",
		Events: []string{"assistant.message"},
		Send:   &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	build := func(target string) watchSendDelivery {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.watchSendSnapshot(cfg, target, "test", events.SessionEvent{SessionID: jm.sessionID})
	}
	for i := range defaultWatchSendPendingCap {
		if _, _, ok, err := jm.recordWatchSend(build(fmt.Sprintf("target_%d", i))); err != nil || !ok {
			t.Fatalf("fill send %d: ok=%v err=%v", i, ok, err)
		}
	}
	if _, _, ok, err := jm.recordWatchSend(build("target_overflow")); err != nil || !ok {
		t.Fatalf("overflow send: ok=%v err=%v", ok, err)
	}
	evicted := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendEvicted {
			evicted++
		}
	}
	if evicted != 1 {
		t.Fatalf("persisted %d EventWatchSendEvicted records, want exactly 1 (no double-persist)", evicted)
	}
}

// A stable watch reads its journal back after appending a frame. When that read
// fails the frame is already durable, so the owner is still woken and the frame
// stays pending in memory and on disk.
func TestStableWatchFireWakesOwnerWhenReadingTheJournalBackFails(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	jm := fixture.sourceJM
	journal := filepath.Join(jm.dir, "jobs.jsonl")
	aside := journal + ".aside"

	// The first boundary admits the enqueue before the append; the second
	// completes it between the append and the read.
	boundaries := 0
	jm.watchReceiptBoundary = func() {
		boundaries++
		if boundaries == 2 {
			if err := os.Rename(journal, aside); err != nil {
				t.Fatalf("move the journal aside: %v", err)
			}
		}
	}
	var diagnostics, kicks int
	jm.enqueue = func(delivery.JobNotification) { diagnostics++ }
	jm.wake = func() { kicks++ }
	onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: "hello"})
	if err := os.Rename(aside, journal); err != nil {
		t.Fatalf("restore the journal: %v", err)
	}

	if diagnostics != 1 {
		t.Fatalf("failed journal read queued %d diagnostics, want 1", diagnostics)
	}
	if kicks != 1 {
		t.Fatalf("journaled frame kicked the owner %d times, want 1", kicks)
	}
	held := fixture.requireOnePending(t).state
	durable := loadWatchSendRecord(t, jm).Pending
	if len(durable) != 1 || durable[held.Key] == nil || durable[held.Key].DeliveryID != held.DeliveryID {
		t.Fatalf("durable pending frames = %#v, want only delivery %s", durable, held.DeliveryID)
	}
}

// seedLiveWatches fills the manager's live-watch map with count distinct
// watches built by the real config constructor.
//
// The guard under test counts entries in that map, and a fresh registration
// needs a key of its own: 32 real registrations would need 32 distinct live job
// targets, so the prefix is seeded and the boundary itself is driven through
// configureWatch.
func seedLiveWatches(t *testing.T, jm *jobManager, count int) {
	t.Helper()
	type seeded struct {
		key watchKey
		cfg *watchConfig
	}
	rows := make([]seeded, 0, count)
	for i := range count {
		target := fmt.Sprintf("job_live_cap_seed_%02d", i)
		cfg, err := newWatchConfig(watch.Request{Target: target, Events: []string{"assistant.tool"}}, agenttest.ClockStart(), "")
		if err != nil {
			t.Fatalf("seed watch %d: %v", i, err)
		}
		rows = append(rows, seeded{key: watchKey{VisibleSessionID: jm.sessionID, Target: target}, cfg: cfg})
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, row := range rows {
		jm.watches.Put(row.key, row.cfg)
	}
}

func liveWatchCount(jm *jobManager) int {
	return jm.watchCount()
}

func callerEventWatch() watch.Request {
	return watch.Request{Source: "self", Target: watch.Caller, Events: []string{"assistant.tool"}}
}

// Every live watch row is projected onto AppWire for the hub, which clones and
// fingerprints the rows and only then caps what it displays. An unbounded live
// set therefore carried an unbounded watch payload on every roster probe, so
// registration refuses a key that would grow the set past the cap, the same way
// the timer path already refuses its ninth timer.
func TestConfigureWatch_LiveWatchCapRefusesAFreshKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches)
	_, err := jm.configureWatch(callerEventWatch())
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("too many watches (%d live); clear one first", maxLiveWatches)) {
		t.Fatalf("create past the cap: err = %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("a refused create must leave the live set alone: live = %d", live)
	}
}

// The cap counts every live watch, timers included: with the timer count itself
// under its own cap, a fresh timer is refused by the watch cap, not the timer
// cap.
func TestConfigureWatch_LiveWatchCapCountsTimersToo(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches)
	_, err := jm.configureWatch(watch.Request{Source: "self", Target: watch.Caller, RepeatSeconds: 60})
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("too many watches (%d live); clear one first", maxLiveWatches)) {
		t.Fatalf("fresh timer past the cap: err = %v", err)
	}
}

// Re-registering a key the manager already holds is not growth, so the cap must
// not refuse it. Refusing here would strand every session that reaches the cap
// on a watch whose condition it can no longer change.
func TestConfigureWatch_LiveWatchCapAdmitsTheExistingKey(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches-1)
	first, err := jm.configureWatch(callerEventWatch())
	if err != nil {
		t.Fatalf("create to the cap: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("setup must reach the cap: live = %d", live)
	}
	again, err := jm.configureWatch(callerEventWatch())
	if err != nil {
		t.Fatalf("identical re-registration at the cap: %v", err)
	}
	if again.WatchID != first.WatchID {
		t.Fatalf("identical re-registration must return the same watch: %q vs %q", again.WatchID, first.WatchID)
	}
	changed := callerEventWatch()
	changed.Note = "changed"
	if _, err := jm.configureWatch(changed); err != nil {
		t.Fatalf("replacing an existing key at the cap: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("an existing key must not grow the live set: live = %d", live)
	}
}

// Clearing is not growth either, and the slot a clear frees admits a fresh key.
func TestConfigureWatch_LiveWatchCapAdmitsClearAndFreesTheSlot(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedLiveWatches(t, jm, maxLiveWatches-1)
	installed, err := jm.configureWatch(callerEventWatch())
	if err != nil {
		t.Fatalf("create to the cap: %v", err)
	}
	if _, err := jm.clearWatchByID(installed.WatchID); err != nil {
		t.Fatalf("clear at the cap: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches-1 {
		t.Fatalf("clear must free its slot: live = %d", live)
	}
	if _, err := jm.configureWatch(watch.Request{Source: "self", Target: watch.Caller, RepeatSeconds: 60}); err != nil {
		t.Fatalf("fresh key after a clear: %v", err)
	}
	if live := liveWatchCount(jm); live != maxLiveWatches {
		t.Fatalf("the freed slot must admit one watch: live = %d", live)
	}
}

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

// The teardown paths mark a watch rejecting while its end is persisted. When the
// persist fails the watch has to be live and deliverable again, and a retry
// after the store recovers has to complete the teardown.

func teardownFailureConfig(id, target, sendTo string) (watchKey, *watchConfig) {
	key := watchKey{VisibleSessionID: jobtest.OwnerSessionID, Target: target, SendTo: sendTo}
	cfg := &watchConfig{
		watchID:          id,
		sourcePublic:     "self",
		target:           target,
		send:             &watch.Send{To: sendTo},
		generation:       "gen-" + id,
		outputMatch:      "ready",
		createdAt:        agenttest.ClockStart(),
		pending:          make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
		settledUpdateSeq: make(map[jobstore.WatchSendKey]uint64),
	}
	return key, cfg
}

func addTeardownFailurePending(cfg *watchConfig, wsKey jobstore.WatchSendKey, seq uint64) {
	cfg.pending[wsKey] = &jobstore.WatchSendState{
		Key:        wsKey,
		DeliveryID: "delivery-" + cfg.watchID + string(rune('0'+seq)),
		UpdateSeq:  seq,
		CreatedAt:  agenttest.ClockStart(),
		UpdatedAt:  agenttest.ClockStart(),
	}
	cfg.pendingOrder = append(cfg.pendingOrder, wsKey)
}

func installTeardownFailureConfig(jm *jobManager, key watchKey, cfg *watchConfig) {
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()
}

func watchLiveAndAcceptingDelivery(jm *jobManager, key watchKey, cfg *watchConfig) (live, rejecting bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	current := jm.watches.Get(key)
	return current == cfg, cfg.rejectingDelivery
}

func failWatchClearedAppends(jm *jobManager, fail error) (restore func()) {
	realAppend := jm.appendEvents
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, fail)
	return func() { jm.appendEvents = realAppend }
}

func TestClearWatchPersistFailureLeavesWatchLiveAndRetryable(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	key, cfg := teardownFailureConfig("watch-clear", "job_clear", "dlg_clear")
	installTeardownFailureConfig(jm, key, cfg)

	appendErr := errors.New("teardown persist failed")
	restore := failWatchClearedAppends(jm, appendErr)
	if _, err := jm.clearWatchByID(cfg.watchID); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the persist failure", err)
	}
	if live, rejecting := watchLiveAndAcceptingDelivery(jm, key, cfg); !live || rejecting {
		t.Fatalf("after failed clear: live=%t rejecting=%t, want live and accepting delivery", live, rejecting)
	}

	restore()
	if _, err := jm.clearWatchByID(cfg.watchID); err != nil {
		t.Fatalf("retry clear: %v", err)
	}
	if live, _ := watchLiveAndAcceptingDelivery(jm, key, cfg); live {
		t.Fatal("watch is still live after a successful retry")
	}
}

func TestAbandonRunningJobsPersistFailureLeavesWatchLive(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const jobID = "job_abandoned"
	key, cfg := teardownFailureConfig("watch-abandon", jobID, "dlg_abandon")
	first := jobstore.WatchSendKey{WatchID: cfg.watchID, WatchTarget: jobID}
	second := jobstore.WatchSendKey{WatchID: cfg.watchID, WatchTarget: jobID, ResolvedSendTo: "second"}
	addTeardownFailurePending(cfg, first, 1)
	addTeardownFailurePending(cfg, second, 2)
	installTeardownFailureConfig(jm, key, cfg)
	jm.mu.Lock()
	jm.runs.Put(job.NewRun(&jobstore.JobRecord{JobID: jobID}, nil, nil))
	jm.mu.Unlock()

	// The first dropped frame lands durably and the second does not: the batch
	// is partly applied.
	appended := 0
	jm.appendEvent = func(event jobstore.Event) error {
		appended++
		if appended > 1 {
			return errors.New("abandon persist failed")
		}
		return nil
	}
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	jm.abandonRunningJobs()

	if live, rejecting := watchLiveAndAcceptingDelivery(jm, key, cfg); !live || rejecting {
		t.Fatalf("after failed abandon: live=%t rejecting=%t, want live and accepting delivery", live, rejecting)
	}
	jm.mu.Lock()
	_, appliedStillPending := cfg.pending[first]
	_, unappliedStillPending := cfg.pending[second]
	jm.mu.Unlock()
	if appliedStillPending {
		t.Fatal("the frame whose drop landed durably is still pending")
	}
	if !unappliedStillPending {
		t.Fatal("the frame whose drop did not land was removed")
	}
	if len(notified) != 1 {
		t.Fatalf("notifications = %d, want one cleanup-failure notice", len(notified))
	}
}

// The thread LIST path holds every row ID before it samples any of them, so it
// resolves the page in one call: one walk of the live tree answers the root, a
// descendant that has rows, and a descendant that has none. An ID this session
// cannot answer for is absent, which is the single-ID resolvers' nil; a known
// descendant with no watches is present with a non-nil empty slice, which is how
// its row sheds a cleared watch. No IDs means no answer map at all.
func TestLiveWatchRowsForSessionsAnswersThePageInOneWalk(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	grandchild := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)
	registerDescendantSession(t, child, grandchild)

	rootWatch := installSessionWatch(t, root, "")
	grandchildWatch := installSessionWatch(t, grandchild, "")

	page := root.LiveWatchRowsForSessions([]string{root.ID(), child.ID(), grandchild.ID(), "nobody", ""})
	if len(page) != 3 {
		t.Fatalf("page answers = %+v, want exactly the root and its two live descendants", page)
	}
	if rows := page[root.ID()]; len(rows) != 1 || rows[0].ID != rootWatch {
		t.Fatalf("root answer = %+v, want its own watch", rows)
	}
	childRows, present := page[child.ID()]
	if !present || childRows == nil || len(childRows) != 0 {
		t.Fatalf("known descendant with no watches = %+v (present %v), want a present non-nil empty answer", childRows, present)
	}
	if rows := page[grandchild.ID()]; len(rows) != 1 || rows[0].ID != grandchildWatch {
		t.Fatalf("nested descendant answer = %+v, want its own watch", rows)
	}
	if _, present := page["nobody"]; present {
		t.Fatalf("unknown ID was answered: %+v", page)
	}
	if _, present := page[""]; present {
		t.Fatalf("empty ID was answered: %+v", page)
	}
	if got := root.LiveWatchRowsForSessions(nil); got != nil {
		t.Fatalf("no IDs = %+v, want nil", got)
	}
}

// A subagent session's own live watches appear on no row today: the daemon
// projects only the root session's status, so the child's row carries none.
// LiveWatchesForDescendant resolves a descendant session by ID and returns
// exactly the rows that child's own projection would show, so the appwire thread
// row can carry them. This is the parent/sibling isolation the hubcore watch
// test pins: a root-receiver watch held by the child stays on the root's row,
// and a child's own keyless watch never leaks onto the root's.
func TestLiveWatchesForDescendantReturnsChildsOwnWatch(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	childWatch := installSessionWatch(t, child, "")

	got := root.LiveWatchesForDescendant(child.ID())
	if len(got) != 1 || got[0].ID != childWatch {
		t.Fatalf("descendant watches = %+v, want the child's own watch", got)
	}
	// The child's watch belongs to the child: the root's row must not claim it.
	if rows := root.liveWatchStatuses(); len(rows) != 0 {
		t.Fatalf("root projection = %+v, want no keyless descendant watch", rows)
	}
	// The root is not a descendant of itself; the seam must not answer for it.
	if rows := root.LiveWatchesForDescendant(root.ID()); rows != nil {
		t.Fatalf("root lookup through the descendant accessor = %+v, want nil", rows)
	}
}

// A nested descendant is reached by recursing through its own parent. The lookup
// snapshots the live child set once and reuses it for both the direct-match and
// recursion loops; this pins the recursion still finds a grandchild's watch.
func TestLiveWatchesForDescendantFindsNestedDescendant(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	grandchild := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)
	registerDescendantSession(t, child, grandchild)

	grandchildWatch := installSessionWatch(t, grandchild, "")

	got := root.LiveWatchesForDescendant(grandchild.ID())
	if len(got) != 1 || got[0].ID != grandchildWatch {
		t.Fatalf("nested descendant watches = %+v, want the grandchild's own watch", got)
	}
}

// A receiver watch for a descendant's work lives in that descendant's manager
// with the root recorded as the receiver. It belongs on the root's row, so the
// descendant accessor must not surface it on the child's row.
func TestLiveWatchesForDescendantExcludesRootReceiverWatch(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	receiverWatch := installDescendantReceiverWatch(t, root, child)

	if rows := root.LiveWatchesForDescendant(child.ID()); len(rows) != 0 {
		t.Fatalf("descendant watches = %+v, want none (the receiver is the root)", rows)
	}
	// The root's own row is resolved from the descendant managers too, and there
	// the receiver watch belongs.
	rows := root.LiveWatchRowsForSessions([]string{root.ID()})[root.ID()]
	if len(rows) != 1 || rows[0].ID != receiverWatch {
		t.Fatalf("root projection = %+v, want the root-receiver watch held by the child", rows)
	}
}

// LiveWatchesForSession is the list path's seam. Unlike the narrower
// LiveWatchesForDescendant it answers for the root's own row as well as a
// descendant's, so a watch armed or cleared on the root since the last
// diagnostics refresh shows up on the next list read. An unknown ID yields nil
// (leave the cached projection alone); the known root with no watches yields a
// non-nil empty answer (the root really has none now).
func TestLiveWatchesForSessionAnswersForRootAndDescendant(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	rootWatch := installSessionWatch(t, root, "")
	childWatch := installSessionWatch(t, child, "")

	rootRows := root.LiveWatchesForSession(root.ID())
	if len(rootRows) != 1 || rootRows[0].ID != rootWatch {
		t.Fatalf("root live watches = %+v, want the root's own watch", rootRows)
	}
	childRows := root.LiveWatchesForSession(child.ID())
	if len(childRows) != 1 || childRows[0].ID != childWatch {
		t.Fatalf("descendant live watches = %+v, want the child's own watch", childRows)
	}
	if rows := root.LiveWatchesForSession("nobody"); rows != nil {
		t.Fatalf("unknown session = %+v, want nil", rows)
	}
	if rows := root.LiveWatchesForSession(""); rows != nil {
		t.Fatalf("empty session = %+v, want nil", rows)
	}
}

// The root with no watches answers with a non-nil empty slice, not nil: the list
// path must be able to tell "the root has no watches now" from "this ID is
// unknown", or a watch cleared since the last refresh could never leave the row.
func TestLiveWatchesForSessionEmptyRootIsNotEmptyAnswer(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	rows := root.LiveWatchesForSession(root.ID())
	if rows == nil || len(rows) != 0 {
		t.Fatalf("empty root live watches = %+v, want a non-nil empty answer", rows)
	}
}

// A KNOWN descendant with no watches must answer with a non-nil empty slice, not
// nil. The list path merges only a non-nil sample, so nil can only mean "this ID
// is not a descendant I can see"; a descendant that just lost its last watch
// would otherwise keep showing stale rows forever. The root, an empty ID, and an
// unknown ID stay nil, and a nested known descendant with no watches is
// non-nil empty too, so the recursion still distinguishes "found, empty" from
// "not found".
func TestLiveWatchesForDescendantKnownEmptyIsNotEmptyAnswer(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	grandchild := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)
	registerDescendantSession(t, child, grandchild)

	childRows := root.LiveWatchesForDescendant(child.ID())
	if childRows == nil || len(childRows) != 0 {
		t.Fatalf("known descendant with no watches = %+v, want a non-nil empty answer", childRows)
	}
	nestedRows := root.LiveWatchesForDescendant(grandchild.ID())
	if nestedRows == nil || len(nestedRows) != 0 {
		t.Fatalf("known nested descendant with no watches = %+v, want a non-nil empty answer", nestedRows)
	}
	if rows := root.LiveWatchesForDescendant(root.ID()); rows != nil {
		t.Fatalf("root lookup through the descendant accessor = %+v, want nil", rows)
	}
	if rows := root.LiveWatchesForDescendant("nobody"); rows != nil {
		t.Fatalf("unknown descendant = %+v, want nil", rows)
	}
	if rows := root.LiveWatchesForDescendant(""); rows != nil {
		t.Fatalf("empty descendant ID = %+v, want nil", rows)
	}
}

// liveWatchStatuses answers for a KNOWN session with no watches with the same
// non-nil empty slice its public siblings use. nil there means "this session
// cannot be answered for", never "it has no watches now", so a caller following
// the documented contract cannot mis-handle the empty case.
func TestLiveWatchStatusesKnownEmptyIsNotEmptyAnswer(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	rows := root.liveWatchStatuses()
	if rows == nil || len(rows) != 0 {
		t.Fatalf("known empty session = %+v, want a non-nil empty answer", rows)
	}
}

// The sampled envelope facet carries only what THIS session's manager owns; the
// receiver rollup that reaches into a descendant's manager is sampled by the
// thread LIST path instead. The split is the sampling contract's: a method on
// the envelope surface runs on the event bridge, where taking another session's
// manager lock could block event consumption (see status.go),
// so the rollup has to leave the bridge -- and it does, because the LIST path
// answers the same question outside it.
func TestDetailedStatusWatchesStayOffTheDescendantManagers(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	child := newDescendantWatchSession(t)
	registerDescendantSession(t, root, child)

	rootWatch := installSessionWatch(t, root, "")
	installDescendantReceiverWatch(t, root, child)

	ds := root.DetailedStatus()
	if len(ds.Watches) != 1 || ds.Watches[0].ID != rootWatch {
		t.Fatalf("DetailedStatus.Watches = %+v, want only the root manager's own row", ds.Watches)
	}
	// The LIST path still carries the receiver row, from the same walk it always
	// used -- off the bridge.
	page := root.LiveWatchRowsForSessions([]string{root.ID()})
	rows := page[root.ID()]
	if len(rows) != 2 {
		t.Fatalf("list page rows = %+v, want the root's own row and the receiver row", rows)
	}
}

func newDescendantWatchSession(t *testing.T) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
}

// installSessionWatch configures one real session-event watch on session's
// manager, keyed to receiverSessionID when set, and returns its watch ID.
func installSessionWatch(t *testing.T, session *Session, receiverSessionID string) string {
	t.Helper()
	res, err := session.jobManager.configureWatch(watch.Request{
		Operation:         "create",
		Source:            "self",
		Target:            watch.Caller,
		Events:            []string{"communicate"},
		ReceiverSessionID: receiverSessionID,
	})
	if err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	return res.WatchID
}

// installDescendantReceiverWatch starts a running job in child and registers
// the root's watch on it the way job_watch does, through the descendant owner
// path, which places a concrete-job watch in the child's manager with the root
// as receiver.
func installDescendantReceiverWatch(t *testing.T, root, child *Session) string {
	t.Helper()
	jobID := startWatchTargetShell(t, child, "watched child job")
	res, forwarded, err := root.configureDescendantReceiverWatch(watch.Request{
		Operation:   "create",
		Source:      jobID,
		Target:      jobID,
		OutputMatch: "READY",
	})
	if err != nil || !forwarded {
		t.Fatalf("register descendant receiver watch: forwarded=%v err=%v", forwarded, err)
	}
	return res.WatchID
}

// registerDescendantSession installs child as a live direct child of root in the
// manager the daemon reaches children through, removing it at cleanup.
func registerDescendantSession(t *testing.T, root, child *Session) {
	t.Helper()
	root.subagents.track(&subagent{id: child.ID(), sess: child, running: true})
	t.Cleanup(func() {
		root.subagents.removeSession(child.ID(), child)
	})
}

// The manager owns one live watch, one detached watch and one history row.
// The receiver's watch must stay out of the manager's own projection.
func seedWatchProjectionState(jm *jobManager) {
	live := &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: agenttest.ClockStart(), accounting: fullWatchTimeline(),
	}
	detached := &watchConfig{
		watchID: "watch-two", sourcePublic: "self", target: "job_two",
		createdAt: agenttest.ClockStart(), accounting: watchAccounting(1, agenttest.ClockStart()),
	}
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_one"}, live)
	jm.watches.Put(watchKey{Target: "job_recv", ReceiverSessionID: "RS", ReceiverDelegateID: "RD"}, &watchConfig{
		watchID: "watch-recv", sourcePublic: "self", target: "job_recv",
		receiverSessionID: "RS", receiverDelegateID: "RD", createdAt: agenttest.ClockStart(),
	})
	jm.watches.MarkDetached(detached)
	// A live watch takes precedence over a detached copy with the same ID.
	jm.watches.MarkDetached(&watchConfig{watchID: live.watchID})
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-old", source: "self", target: "self",
		condition: "after_seconds: 600", deliveries: 1,
		endReason: "fired", endedAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()
}

// Visibility runs under jm.mu. The caller gets the lock back and a timeline
// that remains intact after an at-cap delivery shifts the live ring.
func TestWatchInspectSnapshotsCollectUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	visible := watch.VisibleTo(jm.sessionID)
	pending, history := jm.watchInspectSnapshots(func(receiver watch.Receiver) bool {
		if jm.mu.TryLock() {
			jm.mu.Unlock()
			t.Fatal("visibility ran outside the manager lock")
		}
		return visible(receiver)
	})
	if len(pending) != 2 {
		t.Fatalf("watchInspectSnapshots returned %d configs, want the 1 live + 1 detached", len(pending))
	}
	if len(history) != 1 || history[0].ID != "watch-old" {
		t.Fatalf("watchInspectSnapshots returned history %+v, want the 1 visible entry", history)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchInspectSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	for i := range pending {
		if pending[i].ID == "watch-one" {
			checkFrozenWatchTimeline(t, jm, &pending[i])
			return
		}
	}
	t.Fatal("list omitted the live watch")
}

// TestWatchInspectSnapshotsPreserveRowsAndOrder pins that the collector plus the
// pure formatter reproduce exactly what watchListToolResult returns: the same
// rows in the same (source, id) order, over the same three sources. The
// receiver list returns only the rows keyed to its receiver.
func TestWatchInspectSnapshotsPreserveRowsAndOrder(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	sessionPending, sessionHistory := jm.watchInspectSnapshots(watch.VisibleTo(jm.sessionID))
	wantSession := watch.List(sessionPending, sessionHistory)
	if got := jm.watchListToolResult(); !reflect.DeepEqual(got, wantSession) {
		t.Fatalf("watchListToolResult = %+v, want the pure formatter's %+v", got, wantSession)
	}
	// The receiver row is invisible to the session listing but visible to the
	// receiver listing; the receiver list also carries no history entry.
	if wantSession.Count != 2 || len(wantSession.RecentWatches) != 1 {
		t.Fatalf("session list = %+v, want 2 watches (1 live + 1 detached) and 1 recent", wantSession)
	}

	got := jm.watchListToolResultForReceiverShapes("RS", "RD")
	if got.Count != 1 || len(got.Watches) != 1 || got.Watches[0].WatchID != "watch-recv" || len(got.RecentWatches) != 0 {
		t.Fatalf("receiver list = %+v, want just the receiver-matching live watch", got)
	}
}

// TestFindWatchInspectSnapshotCollectsUnderTheLock pins the inspect path's
// seam. The finder copies the matched config under jm.mu and returns with the
// lock free; the copy, not the live config, is what the caller formats.
func TestFindWatchInspectSnapshotCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory,
		watchHistoryEntry{id: "watch-two", endReason: "cleared"},
		watchHistoryEntry{id: "watch-old", deliveries: 3},
		watchHistoryEntry{id: "watch-old", receiverSessionID: "somebody_else", deliveries: 4},
	)
	jm.mu.Unlock()

	visible := watch.VisibleTo(jm.sessionID)
	match, ok := jm.findWatchInspectSnapshot("watch-one", visible)
	if !ok || match.History != nil || match.Detached {
		t.Fatalf("findWatchInspectSnapshot = %+v, %t, want the live watch-one config", match, ok)
	}
	if !jm.mu.TryLock() {
		t.Fatal("findWatchInspectSnapshot returned with jm.mu still held")
	}
	jm.mu.Unlock()

	got := match.Inspect()
	if !got.Watching || got.WatchID != "watch-one" || got.Deliveries != watchDeliveryTimeCap {
		t.Fatalf("formatted match = %+v, want the live watch-one row", got)
	}
	if want := jm.inspectWatchByID("watch-one"); !reflect.DeepEqual(got, want) {
		t.Fatalf("finder+format = %+v, want inspectWatchByID's %+v", got, want)
	}
	checkFrozenWatchTimeline(t, jm, &match.Snapshot)

	// The detached and history legs resolve through the same finder, and a
	// missing id reports no match.
	if detached, ok := jm.findWatchInspectSnapshot("watch-two", visible); !ok || !detached.Detached {
		t.Fatalf("detached finder = %+v, %t, want the terminalFlush watch", detached, ok)
	}
	if historical, ok := jm.findWatchInspectSnapshot("watch-old", visible); !ok || historical.History == nil || historical.Inspect().Deliveries != 3 {
		t.Fatalf("history finder = %+v, %t, want the newest visible ring entry", historical, ok)
	}
	if _, ok := jm.findWatchInspectSnapshot("nope", visible); ok {
		t.Fatal("finder reported a match for a missing id")
	}
}

// TestWatchConfigSnapshotsWhereCollectsUnderTheLock pins the receiver-summary
// collector: it selects by the supplied predicate, returns private copies, and
// leaves jm.mu free. liveWatchSummariesForReceiver now formats those copies with
// the same pure formatter liveWatchSummaries uses.
func TestWatchConfigSnapshotsWhereCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)

	cfgs := jm.watchConfigSnapshotsWhere(watch.NewReceiver("RS", "RD").Matches)
	if len(cfgs) != 1 || cfgs[0].ID != "watch-recv" {
		t.Fatalf("watchConfigSnapshotsWhere = %+v, want just the receiver-matching config", cfgs)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchConfigSnapshotsWhere returned with jm.mu still held")
	}
	jm.mu.Unlock()

	got := watch.Summaries(cfgs)
	want := jm.liveWatchSummariesForReceiver("RS", "RD")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("watch.Summaries(snapshots) = %+v, want liveWatchSummariesForReceiver's %+v", got, want)
	}
}

// TestVisibleWatchHistorySnapshotsCollectsUnderTheLock pins the history ring's
// collector: latest first, only the entries visible to the session, private
// values, and jm.mu free on return.
func TestVisibleWatchHistorySnapshotsCollectsUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	jm.mu.Lock()
	jm.watchHistory = append(jm.watchHistory, watchHistoryEntry{
		id: "watch-hidden", source: "self", target: "job_hidden",
		receiverSessionID: "somebody_else", endReason: "cleared", endedAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()

	got := jm.visibleWatchHistorySnapshots(jm.sessionID)
	if len(got) != 1 || got[0].ID != "watch-old" {
		t.Fatalf("visibleWatchHistorySnapshots = %+v, want only the session-visible entry", got)
	}
	if !jm.mu.TryLock() {
		t.Fatal("visibleWatchHistorySnapshots returned with jm.mu still held")
	}
	jm.mu.Unlock()

	want := watch.RecentSummaries(got)
	if live := jm.recentWatchSummaries(); !reflect.DeepEqual(live, want) {
		t.Fatalf("recentWatchSummaries = %+v, want the pure formatter's %+v", live, want)
	}
}

// TestActivityObservationsCollectUnderTheLock pins the manager-owned reads
// activity queries use for a row, a summary count, a released receiver set and
// one running job: each copies under jm.mu and returns with the lock free.
func TestActivityObservationsCollectUnderTheLock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	seedWatchProjectionState(jm)
	assertUnlocked := func(method string) {
		t.Helper()
		if !jm.mu.TryLock() {
			t.Fatalf("%s returned with jm.mu held", method)
		}
		jm.mu.Unlock()
	}

	live, history := jm.observeWatchByID("watch-one")
	assertUnlocked("observeWatchByID")
	if live == nil || live.ID != "watch-one" || history != nil {
		t.Fatalf("observeWatchByID(watch-one) = %+v, %+v, want only the live snapshot", live, history)
	}
	checkFrozenWatchTimeline(t, jm, live)
	live, history = jm.observeWatchByID("watch-old")
	assertUnlocked("observeWatchByID(watch-old)")
	if live != nil || history == nil || history.ID != "watch-old" || history.Deliveries != 1 ||
		history.EndReason != "fired" || !history.EndedAt.Equal(agenttest.ClockStart()) {
		t.Fatalf("observeWatchByID(watch-old) = %+v, %+v, want only the ended timer", live, history)
	}
	if missing, absent := jm.observeWatchByID("missing"); missing != nil || absent != nil {
		t.Fatalf("observeWatchByID(missing) = %+v, %+v, want no observation", missing, absent)
	}
	assertUnlocked("observeWatchByID(missing)")

	for _, tc := range []struct {
		id        string
		proven    bool
		completed bool
	}{
		{id: "watch-one", proven: true},
		{id: "watch-old", proven: true, completed: true},
		{id: "missing"},
	} {
		proven, completed := jm.observeWatchCount(tc.id)
		if proven != tc.proven || completed != tc.completed {
			t.Fatalf("observeWatchCount(%q) = %t, %t, want %t, %t", tc.id, proven, completed, tc.proven, tc.completed)
		}
		assertUnlocked("observeWatchCount")
	}

	receivers := jm.claimReleasedWatchReceivers()
	assertUnlocked("claimReleasedWatchReceivers")
	if len(receivers) != 2 {
		t.Fatalf("claimReleasedWatchReceivers = %v, want the manager and receiver sessions", receivers)
	}
	for _, receiver := range []string{jm.sessionID, "RS"} {
		if _, ok := receivers[receiver]; !ok {
			t.Fatalf("claimReleasedWatchReceivers = %v, missing %q", receivers, receiver)
		}
	}
	if again := jm.claimReleasedWatchReceivers(); !reflect.DeepEqual(again, receivers) {
		t.Fatalf("second claimReleasedWatchReceivers = %v, want %v", again, receivers)
	}
	assertUnlocked("claimReleasedWatchReceivers(second)")

	nonDurable := &jobstore.JobRecord{JobID: "job_pending", Status: jobstore.StatusRunning, Command: "pending"}
	durable := &jobstore.JobRecord{JobID: "job_live", Status: jobstore.StatusRunning, Command: "live"}
	out, err := jobstore.OpenOutputNoSync(filepath.Join(t.TempDir(), "job_live.log"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := out.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := out.Append([]byte("held\n")); err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.runs.Put(&job.Run{Rec: nonDurable})
	jm.runs.Put(&job.Run{Rec: durable, Output: out, DurableStarted: true})
	jm.mu.Unlock()

	row, ok := jm.observeRunningJob("job_live", "local:holder")
	assertUnlocked("observeRunningJob")
	if !ok || row.Command != "live" || row.OwnerRef != "local:holder" || !row.HasOutput || row.OutputBytes != 5 {
		t.Fatalf("observeRunningJob(job_live) = %+v, %t, want holder's live row and 5 output bytes", row, ok)
	}
	durable.Command = "mutated"
	if row.Command != "live" {
		t.Fatal("the activity row changed with the live record")
	}
	if _, ok := jm.observeRunningJob("job_pending", "local:holder"); ok {
		t.Fatal("observeRunningJob observed a run before its durable start")
	}
	assertUnlocked("observeRunningJob(job_pending)")
	if _, ok := jm.observeRunningJob("missing", "local:holder"); ok {
		t.Fatal("observeRunningJob observed a missing job")
	}
	assertUnlocked("observeRunningJob(missing)")
}

// A progress-interval tick that carries no new output must not wake the model.
// These tests pin the ruling on issue #501's tick-coalescing half: the watch
// keeps its cadence and stays armed, but a tick with nothing new to say skips
// the model-bearing delivery until there is something to act on.
//
// Every tick here is driven synchronously through fireProgressTick, the same
// call the ticker goroutine makes, on an injected fake clock that never
// advances — so the watch's own background ticker parks and the test owns the
// cadence. Deliveries are counted through jm.enqueue, the seam the existing
// progress-tick tests use, and through cfg.accounting.Deliveries(), which is the count
// job_list reports.

// coalesceHarness arms a concrete-job progress watch on a parked fake clock.
type coalesceHarness struct {
	jm       *jobManager
	key      watchKey
	cfg      *watchConfig
	jobID    string
	output   *jobstore.OutputStore
	notified []delivery.JobNotification
	start    time.Time
}

func newCoalesceHarness(t *testing.T) *coalesceHarness {
	t.Helper()
	jm := newTestJM(t)
	cleanupJobManager(t, jm)
	h := &coalesceHarness{jm: jm, start: time.Unix(1_700_000_000, 0).UTC()}
	// The fake clock leaves the watch's background progress timer parked; every
	// tick below does exactly the work that goroutine would do.
	jm.clock = agenttest.NewFakeClockAt(h.start)
	freezeClockAt(jm, h.start)
	jm.enqueue = func(n delivery.JobNotification) { h.notified = append(h.notified, n) }

	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	h.jobID = rec.JobID
	run, _, _ := jm.recordForRead(rec.JobID)
	h.output = run.Output

	res, err := jm.configureWatch(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	jm.mu.Lock()
	key, cfg, ok := jm.watchConfigByIDLocked(res.WatchID)
	jm.mu.Unlock()
	if !ok {
		t.Fatalf("watch %s is not installed", res.WatchID)
	}
	h.key, h.cfg = key, cfg
	return h
}

// cleanupJobManager tears a test job manager down in the order the package
// relies on: abandon the running jobs (closing their output files and their done
// channels, which retires any progress ticker still parked on a frozen clock)
// before closing the manager and its store. Tests that leave a job running
// without this leak file descriptors and parked goroutines into the rest of the
// test binary.
func cleanupJobManager(t *testing.T, jm *jobManager) {
	t.Helper()
	t.Cleanup(func() {
		jm.abandonRunningJobs()
		_ = jm.close()
	})
}

// tick fires one progress tick at start+seconds and reports whether the ticker
// is still armed.
func (h *coalesceHarness) tick(t *testing.T, seconds int) bool {
	t.Helper()
	freezeClockAt(h.jm, h.start.Add(time.Duration(seconds)*time.Second))
	return h.jm.fireProgressTick(h.key, h.cfg)
}

// produce appends output to the watched job, the growth a tick looks for.
func (h *coalesceHarness) produce(t *testing.T, text string) {
	t.Helper()
	if _, err := h.jm.appendJobOutput(h.jobID, h.output, []byte(text)); err != nil {
		t.Fatalf("append output: %v", err)
	}
}

func (h *coalesceHarness) deliveries() int {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	return h.cfg.accounting.Deliveries()
}

func (h *coalesceHarness) installed() bool {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	live := h.jm.watches.Get(h.key)
	return live == h.cfg
}

func (h *coalesceHarness) nextFire() (time.Time, bool) {
	h.jm.mu.Lock()
	defer h.jm.mu.Unlock()
	interval := time.Duration(h.cfg.progressIntervalMS) * time.Millisecond
	return h.cfg.clock.NextFire(h.cfg.createdAt, interval, h.cfg.oneShot, h.cfg.accounting.HasDeliveryTime())
}

// The central claim: with no new output, the second and third ticks deliver
// nothing while the first still delivers. The watch stays armed throughout and
// its cadence keeps advancing, so it is coalescing, not going inert.
func TestProgressTickCoalescesTicksWithNoNewOutput(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	// First value: the very first tick delivers even though the job has
	// produced nothing. The model must see the output's content at least once.
	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch, want it armed")
	}
	if len(h.notified) != 1 || h.deliveries() != 1 {
		t.Fatalf("first tick: notifications=%d deliveries=%d, want one of each",
			len(h.notified), h.deliveries())
	}

	// Two empty ticks. Each still fires and still keeps the ticker armed.
	for _, second := range []int{2, 3} {
		if !h.tick(t, second) {
			t.Fatalf("tick at +%ds retired the watch, want it armed and coalesced", second)
		}
		if got := h.deliveries(); got != 1 {
			t.Fatalf("after the tick at +%ds: deliveries=%d, want 1 (an empty tick must not deliver)", second, got)
		}
		if got := len(h.notified); got != 1 {
			t.Fatalf("after the tick at +%ds: notifications=%d, want 1 (an empty tick must not wake the model)", second, got)
		}
	}

	// Liveness: the watch is still registered ...
	if !h.installed() {
		t.Fatal("a coalesced tick cleared its watch, want it still armed")
	}
	// ... and the coalesced tick is recorded as a fire on the cadence it kept.
	want := h.start.Add(3*time.Second + time.Duration(watch.MinProgressIntervalMS)*time.Millisecond)
	if got, ok := h.nextFire(); !ok || !got.Equal(want) {
		t.Fatalf("next clock fire = %v, %t; want %v after the coalesced tick", got, ok, want)
	}
}

// The boundary in the other direction: the tick immediately after new output
// delivers, and the next empty tick after that coalesces again because the
// delivered tick moved the baseline.
func TestProgressTickDeliversAfterNewOutput(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	if got := h.deliveries(); got != 1 {
		t.Fatalf("deliveries before any output = %d, want 1", got)
	}

	h.produce(t, "still booting\n")
	if !h.tick(t, 3) {
		t.Fatal("the tick after new output retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after new output = %d, want 2: the tick carried new bytes", got)
	}

	// The delivering tick is the new baseline, so a quiet tick coalesces again.
	if !h.tick(t, 4) {
		t.Fatal("the quiet tick after a delivering tick retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after the following empty tick = %d, want 2", got)
	}
}

// A target that is stopping is a state transition, never a quiet interval. The
// tick that observes it delivers even though the job wrote nothing.
func TestProgressTickNeverCoalescesAStoppingTarget(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	if got := h.deliveries(); got != 1 {
		t.Fatalf("deliveries before the stop = %d, want 1", got)
	}

	if _, err := h.jm.stop(h.jobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !h.tick(t, 3) {
		t.Fatal("the tick on a stopping target retired the watch")
	}
	if got := h.deliveries(); got != 2 {
		t.Fatalf("deliveries after the stop = %d, want 2: a stopping target is a state change, not an empty tick", got)
	}
}

// A send-routed progress watch coalesces on the same rule: a quiet tick records
// no send delivery, so the rail has nothing new to hand the observer.
func TestProgressTickSendRailCoalescesWithNoNewOutput(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cleanupJobManager(t, jm)
	start := time.Unix(1_700_000_000, 0).UTC()
	jm.clock = agenttest.NewFakeClockAt(start)
	freezeClockAt(jm, start)

	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	installWatchBelowValidation(t, jm, watch.Request{
		Target:             rec.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send:               &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: "dlg_obs"}

	// A non-same-watch provenance so the tick is not suppressed on the send path.
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	tick := func(seconds int) bool {
		freezeClockAt(jm, start.Add(time.Duration(seconds)*time.Second))
		return jm.fireProgressTick(key, cfg)
	}
	if !tick(1) {
		t.Fatal("the first send tick retired the watch")
	}
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("pending sends after the first tick = %d, want 1", len(pending))
	}
	// The frame's update sequence, not the pending count, is what proves a quiet
	// tick recorded nothing: a redundant tick would REPLACE the frame under the
	// same key, so a count of one survives a tick that rebuilds it. The sequence
	// only advances when a new frame is minted (watchSendSnapshot), so holding it
	// fixed across the empty ticks pins that no frame was minted at all.
	var firstSeq uint64
	for _, frame := range pending {
		firstSeq = frame.UpdateSeq
	}
	if firstSeq == 0 {
		t.Fatal("the first tick minted no update sequence, want a first frame")
	}
	for _, second := range []int{2, 3} {
		if !tick(second) {
			t.Fatalf("the send tick at +%ds retired the watch", second)
		}
		pending := loadWatchSendRecord(t, jm).Pending
		if len(pending) != 1 {
			t.Fatalf("pending sends after the empty tick at +%ds = %d, want 1", second, len(pending))
		}
		for _, frame := range pending {
			if frame.UpdateSeq != firstSeq {
				t.Fatalf("the empty tick at +%ds rewrote the pending frame: update sequence %d, want the first frame's %d",
					second, frame.UpdateSeq, firstSeq)
			}
		}
	}
}

// A coalesced tick must not swallow the job's terminal transition: the watch is
// swept when the job finishes, and the model still hears that the job ended.
func TestCoalescedProgressTickStillEndsWithTheJob(t *testing.T) {
	t.Parallel()
	h := newCoalesceHarness(t)

	if !h.tick(t, 1) {
		t.Fatal("the first progress tick retired the watch")
	}
	if !h.tick(t, 2) {
		t.Fatal("an empty tick retired the watch")
	}
	before := len(h.notified)

	code := 0
	if err := h.jm.finalize(h.jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if h.installed() {
		t.Fatal("the watch survived its target going terminal")
	}
	if len(h.notified) != before+1 {
		t.Fatalf("notifications after finalize = %d, want %d: the terminal transition must reach the model",
			len(h.notified), before+1)
	}
	if last := h.notified[len(h.notified)-1]; last.Kind == delivery.JobNotificationKindWatch {
		t.Fatalf("last notification = %+v, want the job terminal notification, not a watch tick", last)
	}
}

// TestW2Conc_FireProgressTickClosingBails pins the closing guard: a progress
// tick that fires while the manager is closing does nothing and reports false.
func TestW2Conc_FireProgressTickClosingBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.closing = true
	jm.mu.Unlock()

	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true while closing, want false")
	}
}

// A watch cleared while its ticks are firing stays cleared, and a tick that
// arrives afterwards does nothing.
func TestW2Conc_FireProgressTickClearRace(t *testing.T) {
	t.Parallel()
	for range 50 {
		jm := newTestJM(t)
		res, err := jm.configureWatch(watch.Request{
			Operation:     "create",
			Source:        "self",
			Target:        "self",
			RepeatSeconds: 60,
		})
		if err != nil {
			t.Fatalf("configureWatch: %v", err)
		}
		cfg := jm.watches.Get(watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: res.WatchID})
		key := watchKey{VisibleSessionID: jm.sessionID, Target: "self", Slot: res.WatchID}

		ticking, done, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			jm.fireProgressTick(key, cfg)
			close(ticking)
			for {
				select {
				case <-done:
					return
				default:
					jm.fireProgressTick(key, cfg)
				}
			}
		}()
		<-ticking
		if _, err := jm.clearWatchByID(res.WatchID); err != nil {
			t.Fatalf("clearWatchByID: %v", err)
		}
		close(done)
		<-stopped
		if jm.fireProgressTick(key, cfg) {
			t.Fatal("a tick fired for a cleared watch")
		}
		if managerWatchActive(jm, res.WatchID) {
			t.Fatal("a racing tick reinstalled the cleared watch")
		}
	}
}

// TestW2Conc_FireProgressTickStaleConfigBails pins the config-mismatch guard: a
// tick whose config no longer occupies its key (cleared/replaced) bails false.
func TestW2Conc_FireProgressTickStaleConfigBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	// Never installed into jm.watches, so jm.watches[key] != cfg.
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true for a config absent from its key, want false")
	}
}

// TestW2Conc_FireProgressTickJobTargetGoneBails pins the dead-target guard: a
// job-targeted tick whose job is no longer running bails false.
func TestW2Conc_FireProgressTickJobTargetGoneBails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	cfg, err := newWatchConfig(watch.Request{Target: "job_gone", ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: "job_gone"}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned true for a non-running job target, want false")
	}
}

// TestW2Conc_FireProgressTickCountsDeliveryAndStaysInstalled pins the
// periodic-tick accounting arm: a notification tick counts its delivery and
// leaves the watch installed. A periodic tick (job progress or a timer) is a
// clock, not a condition, so it never ends the watch.
func TestW2Conc_FireProgressTickCountsDeliveryAndStaysInstalled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	cfg, err := newWatchConfig(watch.Request{Target: rec.JobID, ProgressIntervalMS: watch.MinProgressIntervalMS}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live watch, want true")
	}
	if cfg.accounting.Deliveries() != 1 {
		t.Fatalf("deliveries = %d, want 1", cfg.accounting.Deliveries())
	}
	if len(notified) != 1 {
		t.Fatalf("notifications = %+v, want the one progress tick", notified)
	}
	if !managerWatchActive(jm, cfg.watchID) {
		t.Fatal("a periodic tick cleared the watch")
	}
}

// TestW2Conc_FireProgressTickSendPathSnapshots pins the send (watch_send) arm:
// a tick on a send-configured watch (not suppressed) snapshots a delivery and
// records it as pending rather than enqueuing a notification.
func TestW2Conc_FireProgressTickSendPathSnapshots(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	installWatchBelowValidation(t, jm, watch.Request{
		Target:             rec.JobID,
		ProgressIntervalMS: watch.MinProgressIntervalMS,
		Send:               &watch.Send{To: "dlg_obs"},
	})
	cfg := onlyWatchConfigForTest(t, jm)
	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: "dlg_obs"}

	// A non-same-watch provenance so the tick is not suppressed and takes the
	// send path.
	jm.mu.Lock()
	run := jm.runs.Get(rec.JobID)
	run.Rec.Provenance = provenance.Clone(nil)
	jm.mu.Unlock()

	if !jm.fireProgressTick(key, cfg) {
		t.Fatal("fireProgressTick returned false for a live send watch, want true")
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 1 {
		t.Fatalf("send-path tick pending = %+v, want one recorded delivery", pending)
	}
}

// A thread LIST page resolves every row's watches in one call, so that call has
// to stay linear in the page: one pass over the page's managers, not one pass
// per row. This measures it over a page of subagent rows, which is the shape a
// delegate- or subagent-heavy session actually presents.
func BenchmarkLiveWatchRowsForSessions(b *testing.B) {
	root := benchWatchTreeSession(b)
	ids := make([]string, 0, benchPageSessions+1)
	ids = append(ids, root.ID())
	for index := range benchPageSessions {
		child := benchWatchTreeSession(b)
		root.subagents.mu.Lock()
		root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
		root.subagents.mu.Unlock()
		child.jobManager.mu.Lock()
		for slot := range benchWatchesPerManager {
			target := fmt.Sprintf("job_page_%02d_%02d", index, slot)
			child.jobManager.watches.Put(watchKey{VisibleSessionID: child.ID(), Target: target}, &watchConfig{
				watchID: target, sourcePublic: "self", target: target, createdAt: agenttest.ClockStart(),
			})
		}
		child.jobManager.mu.Unlock()
		ids = append(ids, child.ID())
	}

	b.ReportAllocs()
	for b.Loop() {
		if rows := root.LiveWatchRowsForSessions(ids); len(rows) != len(ids) {
			b.Fatalf("page rows = %d, want %d", len(rows), len(ids))
		}
	}
}

const (
	benchPageSessions      = 48
	benchWatchesPerManager = 4
)

func benchWatchTreeSession(b *testing.B) *Session {
	b.Helper()
	dir := b.TempDir()
	sess, err := NewSession(benchClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         dir,
		testOnly:         testConfig{forceRealIO: true},
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(sess.Close)
	return sess
}

type managerWatchClient struct {
	view     appwire.ManagerView
	updates  chan appwire.SessionWatchUpdate
	requests chan appwire.SessionWatchRequest
}

type managerRecoverClient struct {
	mu           sync.Mutex
	view         appwire.ManagerView
	offline      bool
	streams      chan chan appwire.SessionWatchUpdate
	watches      chan struct{}
	offlineReads chan struct{}
	ended        chan struct{}
}

type managerRejectedRebindClient struct {
	*managerRecoverClient
	attempts atomic.Int32
}

func TestHubWatchDeliveryStampsSelfInfluenceAndTripsRunawayFuse(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("configured hub watch is missing")
	}
	priorIDs := make(map[string]struct{}, runawaySelfInfluenceDepth)
	chain := make([]provenance.Entry, 0, runawaySelfInfluenceDepth)
	for i := range runawaySelfInfluenceDepth {
		id := fmt.Sprintf("wd_hub_prior_%d", i)
		priorIDs[id] = struct{}{}
		chain = append(chain, provenance.Entry{Kind: "watch", WatchID: watch.WatchID, WatchGeneration: cfg.generation, DeliveryID: id})
	}
	for id := range priorIDs {
		jm.watchSends.MarkDelivered(id)
	}
	jm.mu.Unlock()

	causal := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: watch.WatchID, WatchGeneration: cfg.generation}},
		Chain:     chain,
	}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{
		Event: "communicate",
		Metadata: appwire.SessionObservationMetadata{
			Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker",
			EntryID: "hub-self-influenced-entry", CausalKnown: true, Causal: causal,
		},
	}); err != nil {
		t.Fatal(err)
	}

	var dropped *jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendDropped && event.WatchSend != nil && event.WatchSend.DiagnosticReason == "runaway" {
			state := *event.WatchSend
			dropped = &state
		}
	}
	if dropped == nil {
		t.Fatal("hub self-influenced delivery did not trip the runaway drop at eight prior hops")
	}
	if dropped.SelfInfluenceDepth != runawaySelfInfluenceDepth {
		t.Fatalf("dropped SelfInfluenceDepth = %d, want %d", dropped.SelfInfluenceDepth, runawaySelfInfluenceDepth)
	}
}

func (c *managerRejectedRebindClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.attempts.Add(1) > 1 {
		return nil, appwire.InvalidParams("observation is no longer supported")
	}
	return c.managerRecoverClient.Watch(ctx, request)
}

func (c *managerRecoverClient) State(context.Context) (appwire.ManagerView, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.offline {
		select {
		case c.offlineReads <- struct{}{}:
		default:
		}
		return appwire.ManagerView{}, errors.New("binding disconnected")
	}
	return c.view, nil
}

func (*managerRecoverClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}

func (c *managerRecoverClient) Watch(ctx context.Context, _ appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	stream := <-c.streams
	c.watches <- struct{}{}
	go func() { <-ctx.Done(); c.ended <- struct{}{} }()
	return stream, nil
}

func TestManagerWatchRuntimeRebindAndCallerReplacement(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	snapshot := appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}}
	for _, replaceCaller := range []bool{false, true} {
		name := "rebind"
		if replaceCaller {
			name = "caller replaced during outage"
		}
		t.Run(name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			first, second := make(chan appwire.SessionWatchUpdate, 2), make(chan appwire.SessionWatchUpdate, 2)
			first <- snapshot
			second <- snapshot
			client := &managerRecoverClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, streams: make(chan chan appwire.SessionWatchUpdate, 2), watches: make(chan struct{}, 2), offlineReads: make(chan struct{}, 1), ended: make(chan struct{}, 2)}
			client.streams <- first
			client.streams <- second
			root.SetHubClient(client)
			result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
			if err != nil {
				t.Fatal(err)
			}
			_ = result
			<-client.watches
			client.mu.Lock()
			client.offline = true
			client.mu.Unlock()
			close(first)
			select {
			case <-client.offlineReads: // The consumer suspended and checked State.
			case <-t.Context().Done():
				t.Fatal("consumer did not suspend on lost connection")
			}
			jm := root.jobManager
			if jm == nil {
				t.Fatal("missing journal owner")
			}
			jm.mu.Lock()
			var watchID string
			for cfg := range jm.watches.Values() {
				if cfg.hubRef == ref {
					watchID = cfg.watchID
					if !cfg.hubSuspended {
						jm.mu.Unlock()
						t.Fatal("connection loss did not suspend existing watch")
					}
				}
			}
			jm.mu.Unlock()
			if watchID == "" {
				t.Fatal("connection loss destroyed watch")
			}
			client.mu.Lock()
			client.offline = false
			if replaceCaller {
				client.view.InstanceID = "replacement-manager"
			}
			client.mu.Unlock()
			root.HubBindingChanged()
			if replaceCaller {
				select {
				case <-client.ended:
				case <-t.Context().Done():
					t.Fatal("caller replacement did not end old watch")
				}
				if managerWatchActive(jm, watchID) {
					t.Fatal("caller replacement rearmed old watch")
				}
				select {
				case <-client.watches:
					t.Fatal("changed caller resubscribed old watch")
				default:
				}
			} else {
				select {
				case <-client.watches:
				case <-t.Context().Done():
					t.Fatal("matching authority did not reissue watch")
				}
				if !managerWatchActive(jm, watchID) {
					t.Fatal("rebind replaced the original watch ID")
				}
				close(second)
				select {
				case <-client.ended:
				case <-t.Context().Done():
					t.Fatal("closed rebound subscription did not end watch")
				}
			}
			interruptions, ends := 0, 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.WatchSend == nil || event.WatchSend.Key.WatchID != watchID {
					continue
				}
				if event.WatchSend.TriggerIdentity == ref+"#interruption" && !event.WatchSend.EndNotice {
					interruptions++
				}
				if event.WatchSend.EndNotice {
					ends++
				}
			}
			// No episode delivers an interruption frame: the rebind episode
			// recovers inside the outage budget, and the closed rebound stream
			// ends through the durable re-register notice (job-control.md).
			if interruptions != 0 || ends != 1 {
				t.Fatalf("watch notices: interruptions=%d, want 0; ends=%d, want 1", interruptions, ends)
			}
		})
	}
}

func TestManagerWatchTargetReplacementAndUnsupportedObservation(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	for _, tc := range []struct {
		name   string
		update appwire.SessionWatchUpdate
	}{
		{"target replaced", appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: "8@worker", Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: "replacement"}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: "replacement", GenerationID: "8@worker"}}},
		{"unsupported observation", appwire.SessionWatchUpdate{Event: "unsupported", Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "bad", CausalKnown: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			stream := make(chan appwire.SessionWatchUpdate, 2)
			stream <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}}
			client := &managerRecoverClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, streams: make(chan chan appwire.SessionWatchUpdate, 1), watches: make(chan struct{}, 1), ended: make(chan struct{}, 1)}
			client.streams <- stream
			root.SetHubClient(client)
			if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}}); err != nil {
				t.Fatal(err)
			}
			<-client.watches
			stream <- tc.update
			select {
			case <-client.ended:
			case <-t.Context().Done():
				t.Fatal("replacement/unsupported observation left watch running")
			}
			for _, event := range loadJobStoreEvents(t, root.jobManager) {
				if event.WatchSend != nil && event.WatchSend.EndNotice {
					if managerWatchActive(root.jobManager, event.WatchSend.Key.WatchID) {
						t.Fatal("ended watch is still active")
					}
					return
				}
			}
			t.Fatal("missing durable end notice")
		})
	}
}

func TestManagerWatchUnrecoverableRebindEndsDurably(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	ctx := t.Context()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	stream := make(chan appwire.SessionWatchUpdate, 1)
	stream <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}}, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}}
	base := &managerRecoverClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, streams: make(chan chan appwire.SessionWatchUpdate, 1), watches: make(chan struct{}, 1), offlineReads: make(chan struct{}, 1), ended: make(chan struct{}, 1)}
	base.streams <- stream
	client := &managerRejectedRebindClient{managerRecoverClient: base}
	root.SetHubClient(client)

	if _, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}}); err != nil {
		t.Fatal(err)
	}
	<-base.watches
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(stream)
	select {
	case <-base.offlineReads:
	case <-ctx.Done():
		t.Fatal("watch did not suspend")
	}
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	root.HubBindingChanged()
	select {
	case <-base.ended:
	case <-ctx.Done():
		t.Fatal("unrecoverable subscription refusal did not end watch")
	}
	if got := client.attempts.Load(); got != 2 {
		t.Fatalf("subscription attempts=%d, want 2", got)
	}
	for _, event := range loadJobStoreEvents(t, root.jobManager) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID != "" && event.WatchSend.TriggerIdentity == ref+"#ended" && event.WatchSend.EndNotice {
			return
		}
	}
	t.Fatal("unrecoverable subscription refusal did not queue a durable end notice")
}

func TestManagerWatchSubscriptionFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"invalid parameters", appwire.InvalidParams("unsupported selector"), true},
		{"invalid request", appwire.InvalidRequest("watch not supported"), true},
		{"unknown method", appwire.WireError{Code: appwire.CodeMethodNotFound, Message: "watch missing"}, true},
		{"temporarily unavailable", appwire.Unavailable("binding changed"), false},
		{"transport failure with invalid params code", appwire.TransportFailureError{WireError: appwire.InvalidParams("transport closed")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := permanentHubWatchError(tc.err); got != tc.permanent {
				t.Fatalf("permanentHubWatchError(%v)=%t, want %t", tc.err, got, tc.permanent)
			}
		})
	}
}

func (c *managerWatchClient) State(context.Context) (appwire.ManagerView, error) {
	return c.view, nil
}

func (c *managerWatchClient) Invoke(context.Context, appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	return appwire.SessionOperationResponse{}, nil
}

func (c *managerWatchClient) Watch(_ context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	c.requests <- request
	return c.updates, nil
}

func TestManagerWatchRuntimeToolRegistersAndObserves(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerWatchClient{view: appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true}, updates: make(chan appwire.SessionWatchUpdate, 8), requests: make(chan appwire.SessionWatchRequest, 2)}
	client.updates <- appwire.SessionWatchUpdate{Snapshot: &appwire.ThreadReadResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: "local:worker", InstanceID: "worker-instance"}}, BootGeneration: "7@worker"}, Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker"}}
	root.SetHubClient(client)

	result := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "watch", Name: "job_watch", Arguments: json.RawMessage(`{"operation":"create","hub":{"ref":"local:worker","events":["communicate"],"completion":true},"intent":"Watching worker completion"}`)})
	if result.IsError {
		t.Fatalf("Manager job_watch rejected: %+v", result)
	}
	select {
	case got := <-client.requests:
		if got.Ref != "local:worker" || !got.Completion {
			t.Fatalf("request=%+v", got)
		}
	case <-t.Context().Done():
		t.Fatal("watch not subscribed")
	}
}

// An accepted terminal winner, not status or request intent, completes a root
// watch. This drives the job manager's real durable watch journal and wake rail.
func TestManagerWatchCompletionAndRestart(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, generation = "local:worker", "7@worker"
	watch, err := jm.configureHubWatch(ref, "worker-instance", generation, "local:manager", []string{"question", "communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	done := true
	rejected := false
	observations := []struct {
		name      string
		metadata  appwire.SessionObservationMetadata
		completed bool
	}{
		{"question", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "question", CausalKnown: true}, false},
		{"wait", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "wait", CausalKnown: true, EndTurn: true, EndReason: "wait", TerminalAccepted: &done}, false},
		{"stale generation", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: "6@worker", EntryID: "stale", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &done}, false},
		{"rejected done", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "rejected", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &rejected}, false},
		{"accepted waiting", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "accepted-waiting", CausalKnown: true, EndTurn: true, EndReason: "wait", TerminalAccepted: &done}, false},
		{"accepted done", appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: "accepted-done", CausalKnown: true, EndTurn: true, EndReason: "done", TerminalAccepted: &done}, true},
	}
	for _, tc := range observations {
		if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: tc.metadata}); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		present := managerWatchActive(jm, watch.WatchID)
		if present == tc.completed {
			t.Fatalf("%s: watch present=%t, completed=%t", tc.name, present, tc.completed)
		}
	}
	events := loadJobStoreEvents(t, jm)
	completions := 0
	for _, event := range events {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/accepted-done::completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("completion deliveries=%d, want 1", completions)
	}
}

func TestManagerWatchCompletionAfterEarlierSameEntryObservation(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	first := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "result", CausalKnown: true}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: first}); err != nil {
		t.Fatal(err)
	}
	if !managerWatchActive(jm, watch.WatchID) {
		t.Fatal("an unaccepted entry completed the watch")
	}
	accepted := true
	terminal := first
	terminal.EndTurn, terminal.EndReason, terminal.TerminalAccepted = true, "done", &accepted
	for range 2 {
		if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}); err != nil {
			t.Fatal(err)
		}
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("accepted terminal evidence for an earlier entry did not complete the watch")
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == instance+"/"+generation+"/result:communicate:completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("terminal evidence delivered %d completions, want exactly one", completions)
	}
}

// TestManagerWatchAwaitAnswerNotificationWakeSettlesCompletion reproduces the
// background-wake completion path: a worker pauses with send_and_await_answer,
// a first job wake yields quietly (watch stays open), a second job wake finishes
// the work with send_and_end_turn (watch settles exactly once via the recorded
// continuation link), and later unrelated work after the wait cleared does not
// link back to the paused execution.
// TestManagerWatchAwaitAnswerWakeSettlesCompletion verifies both background-wake
// paths (job notifications and delegate-attention-only wakes): a worker pauses
// with send_and_await_answer, a quiet wake keeps the watch open, a resolving
// wake settles the bound Manager completion watch exactly once via recorded
// continuation links, and later unrelated work after clearing carries no link.
func TestManagerWatchAwaitAnswerWakeSettlesCompletion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		deliver func(t *testing.T, worker *Session, label string)
	}{
		{
			name: "job notification",
			deliver: func(t *testing.T, worker *Session, label string) {
				t.Helper()
				enqueueCompletedJobNotification(t, worker, "job-"+label)
			},
		},
		{
			name: "delegate attention",
			deliver: func(t *testing.T, worker *Session, label string) {
				t.Helper()
				id := "delegate:dlg_" + label + "/report/1"
				body := fmt.Sprintf(`<delegate-notification delegate_id="dlg_%s" kind="report">%s</delegate-notification>`, label, label)
				if appended, err := worker.appendDelegateNotificationDurably(id, body); err != nil || !appended {
					t.Fatalf("appendDelegateNotificationDurably(%s): appended=%t err=%v", id, appended, err)
				}
				if err := worker.armDelegateAttention(id); err != nil {
					t.Fatalf("armDelegateAttention(%s): %v", id, err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workerAdapter := newFakeAdapter("openai",
				awaitAnswerCall("await"),
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet", `{"content":"still waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("finish", `{"content":"work finished and verified","next":"send_and_end_turn"}`))
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("later", `{"content":"unrelated follow-up","next":"send_and_end_turn"}`))
				},
			)
			worker := newSession(t, withAdapter(workerAdapter), withStateDir(t.TempDir()))
			ctx := tripwireCtx(t)

			// Execution A: pause with send_and_await_answer.
			if _, err := worker.ProcessInput(ctx, "start the work", nil); err != nil {
				t.Fatalf("initial ProcessInput: %v", err)
			}
			requireAwaiting(t, worker)

			// Execution B1: wake that yields quietly; wait stays set.
			tc.deliver(t, worker, "quiet")
			if _, err := worker.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("quiet wake: %v", err)
			}
			requireAwaiting(t, worker)

			// Execution B2: wake that resolves with send_and_end_turn.
			tc.deliver(t, worker, "done")
			if _, err := worker.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("resolving wake: %v", err)
			}
			if worker.AwaitingAnswer() || worker.State() != SessionIdle {
				t.Fatalf("after resolving wake: awaiting=%v state=%q, want cleared and idle", worker.AwaitingAnswer(), worker.State())
			}

			// Execution C: unrelated later wake after wait cleared.
			tc.deliver(t, worker, "unrelated")
			if _, err := worker.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
				t.Fatalf("unrelated later wake: %v", err)
			}

			var awaitTurnID, finishTurnID, laterTurnID string
			for _, turn := range transcriptTurnsOf(t, worker) {
				if turn.Kind != schema.TurnCommunicate || turn.Communicate == nil {
					continue
				}
				switch turn.Communicate.CallID {
				case "await":
					awaitTurnID = turn.TurnID
				case "finish":
					finishTurnID = turn.TurnID
				case "later":
					laterTurnID = turn.TurnID
				}
			}
			if awaitTurnID == "" || finishTurnID == "" || laterTurnID == "" {
				t.Fatalf("missing execution turn IDs: await=%q finish=%q later=%q", awaitTurnID, finishTurnID, laterTurnID)
			}

			path := worker.TranscriptPath()
			worker.Close()

			index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
			if err != nil {
				t.Fatalf("transcriptindex.Open: %v", err)
			}
			defer index.Close()

			unrelatedMatch, _, err := index.AnswerContinuation(ctx, awaitTurnID, laterTurnID, nil)
			if err != nil {
				t.Fatalf("AnswerContinuation(unrelated): %v", err)
			}
			if unrelatedMatch {
				t.Fatalf("unrelated later turn %q falsely linked back to paused turn %q", laterTurnID, awaitTurnID)
			}

			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			jm := root.jobManager
			const ref, instance, generation = "local:worker", "instance", "7@worker"
			watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
			if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{
				BootGeneration: generation,
				Thread:         appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: awaitTurnID}},
			}}); err != nil {
				t.Fatal(err)
			}
			lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
				matches, _, err := index.AnswerContinuation(ctx, ancestor, candidate, nil)
				return matches, err
			}
			window, err := index.Latest(40)
			if err != nil {
				t.Fatal(err)
			}
			sawAwait, sawFinish := false, false
			for _, candidate := range window.Candidates {
				obs := candidate.Item.Observation
				if obs == nil || obs.TerminalAccepted == nil || !*obs.TerminalAccepted || !obs.EndTurn {
					continue
				}
				metadata := *obs
				metadata.Ref, metadata.InstanceID, metadata.GenerationID, metadata.EntryID = ref, instance, generation, candidate.Item.TranscriptKey
				if err := jm.onHubObservationLookup(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata}, false, lookup); err != nil {
					t.Fatal(err)
				}
				switch candidate.TurnID {
				case awaitTurnID:
					sawAwait = true
					if !managerWatchActive(jm, watch.WatchID) {
						t.Fatal("send_and_await_answer settled the completion watch instead of pausing it")
					}
				case finishTurnID:
					sawFinish = true
					if managerWatchActive(jm, watch.WatchID) {
						t.Fatal("resolving wake did not settle the Manager completion watch")
					}
				}
			}
			if !sawAwait || !sawFinish {
				t.Fatalf("projection saw await=%v finish=%v, want both", sawAwait, sawFinish)
			}
			completions := 0
			for _, event := range loadJobStoreEvents(t, jm) {
				if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
					completions++
				}
			}
			if completions != 1 {
				t.Fatalf("completions = %d, want 1", completions)
			}
		})
	}
}

// TestManagerWatchFreshBindAfterQuietWakeUsesAwaitingTurn verifies that a
// completion watch registered after a waiting worker ran quiet background
// wakes binds to the paused send_and_await_answer execution rather than the
// latest quiet wake — both when the daemon reports AwaitingAnswerTurnID
// directly (even after >40 quiet wakes push the paused turn past the initial
// snapshot window) and when an older daemon omits AwaitingAnswerTurnID and the
// paused turn still sits inside the snapshot window.
func TestManagerWatchFreshBindAfterQuietWakeUsesAwaitingTurn(t *testing.T) {
	t.Parallel()
	accepted := true
	cases := []struct {
		name           string
		awaitingAnswer bool
		awaitingTurnID string
		snapshotTurns  []appwire.Turn
		wantSettled    bool
	}{
		{
			name:           "authoritative_turn_id_past_snapshot_window",
			awaitingAnswer: true,
			awaitingTurnID: "A",
			snapshotTurns:  nil, // Turn A fell off the initial 40-item window.
			wantSettled:    true,
		},
		{
			name:           "older_daemon_snapshot_window_fallback",
			awaitingAnswer: true,
			awaitingTurnID: "",
			snapshotTurns: []appwire.Turn{{
				ID: "A",
				Items: []appwire.ThreadItem{{
					Type: "agentMessage",
					Observation: &appwire.SessionObservationMetadata{
						TurnID:           "A",
						EndTurn:          true,
						EndReason:        "await_answer",
						TerminalAccepted: &accepted,
						CausalKnown:      true,
					},
				}},
			}},
			wantSettled: true,
		},
		{
			name:           "cleared_awaiting_ignores_stray_turn_id",
			awaitingAnswer: false,
			awaitingTurnID: "A",
			snapshotTurns:  nil,
			wantSettled:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
			jm := root.jobManager
			const ref, instance, generation = "local:worker", "instance", "7@worker"
			watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "worker.jsonl")
			w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
			if err != nil {
				t.Fatal(err)
			}
			appendEntry := func(e schema.Turn) {
				t.Helper()
				e.Format = schema.TurnFormatIdentity
				if _, err := w.Record(e, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
					t.Fatal(err)
				}
			}
			// A paused with send_and_await_answer; B was a quiet wake (not an
			// answer to A); C is the reply linking to A.
			appendEntry(schema.Turn{TurnID: "A", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true,
				Communicate: &schema.CommunicateInfo{CallID: "await-a", Message: "Which db?", EndTurn: true, AwaitAnswer: true}})
			appendEntry(schema.Turn{TurnID: "A", Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "await-a", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}},
			}}})
			appendEntry(schema.Turn{TurnID: "B", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnSteering, SteeringKind: events.SteeringKindNotification, Message: llm.User("job tick")})
			appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("postgres"), AnswerToTurnIDs: []string{"A"}})
			appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true,
				Communicate: &schema.CommunicateInfo{CallID: "done-c", Message: "done", EndTurn: true}})
			appendEntry(schema.Turn{TurnID: "C", Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "done-c", Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}},
			}}})
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
			if err != nil {
				t.Fatal(err)
			}
			defer index.Close()

			scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
			if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{
				BootGeneration:        generation,
				LatestExecutionTurnID: "B",
				Thread: appwire.Thread{
					Evener: appwire.EvenerThread{
						Ref:                  ref,
						InstanceID:           instance,
						AwaitingAnswer:       tc.awaitingAnswer,
						AwaitingAnswerTurnID: tc.awaitingTurnID,
					},
					Turns: tc.snapshotTurns,
				},
			}}); err != nil {
				t.Fatal(err)
			}

			lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
				matches, _, err := index.AnswerContinuation(context.Background(), ancestor, candidate, nil)
				return matches, err
			}
			doneMeta := appwire.SessionObservationMetadata{
				Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "entry-c",
				TurnID: "C", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true,
			}
			if err := jm.onHubObservationLookup(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: doneMeta}, false, lookup); err != nil {
				t.Fatal(err)
			}
			settled := !managerWatchActive(jm, watch.WatchID)
			if settled != tc.wantSettled {
				t.Fatalf("watch settled = %v, want %v", settled, tc.wantSettled)
			}
		})
	}
}

// send_and_await_answer ends its execution without being the reply the
// Manager's completion watch is waiting for. The recorded observation says
// await_answer, which keeps the watch live; the later reply's execution links
// back through AnswerToTurnIDs and its accepted send settles the watch exactly
// once.
func TestManagerWatchAwaitAnswerPausesCompletion(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	scope := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation}
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: scope, Snapshot: &appwire.ThreadReadResponse{
		BootGeneration: generation,
		Thread:         appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance, ActiveTurnID: "A"}},
	}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worker.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	appendEntry := func(e schema.Turn) {
		t.Helper()
		e.Format = schema.TurnFormatIdentity
		if _, err := w.Record(e, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	appendAccepted := func(id string, awaitAnswer bool) {
		appendEntry(schema.Turn{TurnID: id, TurnKind: schema.TurnSpanExecution, Kind: schema.TurnCommunicate, CausalKnown: true,
			Communicate: &schema.CommunicateInfo{CallID: id, Message: id, EndTurn: true, AwaitAnswer: awaitAnswer}})
		appendEntry(schema.Turn{TurnID: id, Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "communicate", Content: `{"accepted":true,"end_turn":true}`}},
		}}})
	}
	appendAccepted("A", true)
	appendEntry(schema.Turn{TurnID: "B", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("B"), AnswerToTurnIDs: []string{"A"}})
	appendEntry(schema.Turn{TurnID: "C", TurnKind: schema.TurnSpanExecution, Kind: schema.TurnUserInput, Message: llm.User("C"), AnswerToTurnIDs: []string{"B"}})
	appendAccepted("C", false)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	index, err := transcriptindex.Open(path, filepath.Join(t.TempDir(), "index"))
	if err != nil {
		t.Fatal(err)
	}
	defer index.Close()
	lookup := func(_, _, _, ancestor, candidate string) (bool, error) {
		matches, _, err := index.AnswerContinuation(context.Background(), ancestor, candidate, nil)
		return matches, err
	}
	window, err := index.Latest(40)
	if err != nil {
		t.Fatal(err)
	}
	delivered := map[string]bool{}
	for _, candidate := range window.Candidates {
		obs := candidate.Item.Observation
		if obs == nil || obs.TerminalAccepted == nil || !*obs.TerminalAccepted || !obs.EndTurn {
			continue
		}
		metadata := *obs
		metadata.Ref, metadata.InstanceID, metadata.GenerationID, metadata.EntryID = ref, instance, generation, candidate.Item.TranscriptKey
		if err := jm.onHubObservationLookup(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata}, false, lookup); err != nil {
			t.Fatal(err)
		}
		switch candidate.TurnID {
		case "A":
			delivered["A"] = true
			if !managerWatchActive(jm, watch.WatchID) {
				t.Fatal("send_and_await_answer settled the completion watch instead of pausing it")
			}
		case "C":
			delivered["C"] = true
			if managerWatchActive(jm, watch.WatchID) {
				t.Fatal("the later reply's terminal evidence did not settle the watch")
			}
		}
	}
	if !delivered["A"] || !delivered["C"] {
		t.Fatalf("projection delivered turns %v, want both the wait and the reply", delivered)
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("completion deliveries=%d, want exactly one", completions)
	}
}

func TestManagerWatchUnknownCausalityReplay(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, generation = "local:worker", "7@worker"
	watch, err := jm.configureHubWatch(ref, "worker-instance", generation, "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		event string
		known bool
	}{{"old-unstamped", "status", false}, {"current-stamped", "communicate", true}} {
		if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: tc.event, Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: "worker-instance", GenerationID: generation, EntryID: tc.id, CausalKnown: tc.known}}); err != nil {
			t.Fatal(err)
		}
	}
	events := loadJobStoreEvents(t, jm)
	qualified, gaps := 0, 0
	for _, event := range events {
		if event.WatchSend == nil {
			continue
		}
		if event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/old-unstamped:status" && !event.WatchSend.EndNotice {
			gaps++
		}
		if event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/current-stamped:communicate" && !event.WatchSend.EndNotice {
			qualified++
		}
	}
	if gaps != 1 || qualified != 1 {
		t.Fatalf("unknown replay or later delivery mishandled: gaps=%d qualified=%d", gaps, qualified)
	}
}

func (jm *jobManager) endHubWatches(reason string) error {
	jm.mu.Lock()
	ids := []string{}
	for cfg := range jm.watches.Values() {
		if cfg.hubRef != "" {
			ids = append(ids, cfg.watchID)
		}
	}
	jm.mu.Unlock()
	for _, id := range ids {
		if err := jm.endHubWatch(id, reason, nil); err != nil {
			return err
		}
	}
	return nil
}

func TestManagerWatchRebindAndDisable(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	watch, err := jm.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"status"}, false)
	if err != nil {
		t.Fatal(err)
	}
	jm.suspendHubWatch(watch.WatchID)
	present := managerWatchActive(jm, watch.WatchID)
	if !present {
		t.Fatal("transport loss destroyed watch")
	}
	if err := jm.endHubWatches("manager disabled"); err != nil {
		t.Fatal(err)
	}
	present = managerWatchActive(jm, watch.WatchID)
	if present {
		t.Fatal("disabled watch remains active")
	}
	events := loadJobStoreEvents(t, jm)
	ended := 0
	for _, event := range events {
		if event.WatchSend != nil && event.WatchSend.EndNotice {
			ended++
		}
	}
	if ended != 1 {
		t.Fatalf("ended notices=%d, want 1", ended)
	}
	// A later enabled setting cannot recreate a watch that left the journal.
	if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", CausalKnown: true, EntryID: "later"}}); err != nil {
		t.Fatal(err)
	}
	present = managerWatchActive(jm, watch.WatchID)
	if present {
		t.Fatal("off/on resurrected old watch")
	}
}

func TestManagerWatchRuntimeRestartAfterEarlierDelivery(t *testing.T) {
	stateDir := t.TempDir()
	original, err := newJobManagerNoSync(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatal(err)
	}
	freezeClock(original)
	watch, err := original.configureHubWatch("local:worker", "worker-instance", "7@worker", "local:manager", []string{"communicate"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := original.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker", EntryID: "first", CausalKnown: true}}); err != nil {
		t.Fatal(err)
	}
	before := loadWatchSendRecord(t, original)
	if len(before.Pending) == 0 {
		t.Fatal("earlier delivery was not durably pending before restart")
	}
	crashJobManager(t, original)
	restarted := restartJobManager(t, stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	after := loadWatchSendRecord(t, restarted)
	for key, send := range before.Pending {
		if got := after.Pending[key]; got == nil || got.DeliveryID != send.DeliveryID {
			t.Fatalf("pending ID lost for %+v: before=%+v after=%+v", key, send, got)
		}
	}
	ends := 0
	for _, event := range loadJobStoreEvents(t, restarted) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("restart ended notices=%d want=1", ends)
	}
}

func TestManagerWatchSnapshotLiveRaceAndPendingIdentity(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	jm := root.jobManager
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	accepted := true
	metadata := appwire.SessionObservationMetadata{EntryID: "terminal-1", EndTurn: true, EndReason: "done", TerminalAccepted: &accepted, CausalKnown: true}
	initial := appwire.SessionWatchUpdate{
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
		Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{
			Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance},
			Turns:  []appwire.Turn{{Items: []appwire.ThreadItem{{ID: "terminal-1", Observation: &metadata}}}},
		}},
	}
	if err := jm.onHubObservation(watch.WatchID, initial); err != nil {
		t.Fatal(err)
	}
	live := appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata}
	live.Metadata.Ref, live.Metadata.InstanceID, live.Metadata.GenerationID = ref, instance, generation
	if err := jm.onHubObservation(watch.WatchID, live); err != nil {
		t.Fatal(err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("completed watch remained active at wake")
	}
	completions := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.TriggerIdentity == "worker-instance/7@worker/terminal-1:communicate:completed" && !event.WatchSend.EndNotice {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("snapshot/live completion deliveries=%d, want one", completions)
	}
}

func managerWatchActive(jm *jobManager, id string) bool {
	observed, _ := jm.observeWatchByID(id)
	return observed != nil
}

// Terminal delivery retries need an advancing clock.
func newHubWatchManager(t *testing.T) *jobManager {
	t.Helper()
	jm, err := newJobManagerNoSync(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jm.close() })
	return jm
}

// TestHubWatchEndPersistsClearWhenTheCompletionDescendsFromAStoppedChain proves
// the stopped-chain guard suppresses ordinary fires only. A terminal
// observation that descends from a chain the runaway guard already stopped
// still has to retire its watch: endHubWatch treats an unpersisted end as a
// persistence failure, and endHubWatchUntilPersisted retries that end forever,
// so a suppressed completion leaves the watch registered with no consumer.
func TestHubWatchEndPersistsClearWhenTheCompletionDescendsFromAStoppedChain(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// An earlier runaway in this watch stopped a chain. The terminal completion
	// now arrives descending from one of the fires in that chain.
	const stoppedFire = "wd_stopped_chain_fire"
	jm.mu.Lock()
	_, cfg, ok := jm.watchConfigByIDLocked(watch.WatchID)
	if !ok {
		jm.mu.Unlock()
		t.Fatal("the watch is not registered")
	}
	cfg.rememberStoppedRunawayChain([]string{stoppedFire})
	jm.mu.Unlock()

	completion := jm.watchSendSnapshot(cfg, ref, "completed: accepted terminal done", events.SessionEvent{
		SessionID:  jm.sessionID,
		Kind:       events.EventCommunicate,
		Provenance: provenance.WithWatch(nil, watch.WatchID, cfg.generation, stoppedFire, jm.sessionID, ref),
	})
	const endReason = "completed"
	if err := jm.endHubWatch(watch.WatchID, endReason, &completion); err != nil {
		t.Fatalf("ending a watch whose completion descends from a stopped chain failed: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the stopped chain suppressed the end: the watch stayed registered")
	}
	ends := 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == endReason {
			ends++
		}
	}
	if ends != 1 {
		t.Fatalf("end records=%d, want 1", ends)
	}
}

func TestHubWatchCompletionRetriesTerminalSendUntilJournalRecovers(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal refuses the terminal group's first write, then recovers. The
	// completion's end must retry its durable send instead of surfacing the
	// failure to the consumer, whose fallback end would leave the registered
	// watch with no consumer and drop the completion it had already verified.
	realAppendEvents := jm.appendEvents
	var failedWrite atomic.Bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if !failedWrite.Swap(true) {
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	accepted := true
	completion := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
		Ref: ref, InstanceID: instance, GenerationID: generation,
		EntryID: "terminal-1", EndTurn: true, EndReason: "done",
		TerminalAccepted: &accepted, CausalKnown: true,
	}}
	if err := jm.onHubObservation(watch.WatchID, completion); err != nil {
		t.Fatalf("completion must ride out a transient journal failure: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the completed watch stayed registered")
	}
	ends, deliveries := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == "completed" {
			ends++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID &&
			event.WatchSend.TriggerReason == "completed: accepted terminal done" && !event.WatchSend.EndNotice {
			deliveries++
		}
	}
	if ends != 1 {
		t.Fatalf("completed end records=%d, want 1", ends)
	}
	if deliveries != 1 {
		t.Fatalf("completion deliveries=%d, want 1", deliveries)
	}
}

func TestHubWatchEndRetriesUntilJournalRecovers(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	jm.testOnlyTerminalSendRetryDelay = 10 * time.Millisecond
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal refuses the end transaction's first write, then recovers. A
	// non-completion end must retry its durable end the way the completion
	// path does: the consumer that started this end has already exited, so a
	// single failed attempt would strand the registered watch with no
	// consumer and no re-registration notice.
	realAppendEvents := jm.appendEvents
	var failedWrite atomic.Bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if !failedWrite.Swap(true) {
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	const endReason = "observation failed: synthetic"
	if err := jm.endHubWatchUntilPersisted(watch.WatchID, endReason, nil); err != nil {
		t.Fatalf("end must ride out a transient journal failure: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the ended watch stayed registered")
	}
	ends, notices := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == endReason {
			ends++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID && event.WatchSend.EndNotice {
			notices++
		}
	}
	if ends != 1 {
		t.Fatalf("end records=%d, want 1", ends)
	}
	if notices != 1 {
		t.Fatalf("end notices=%d, want 1", notices)
	}
}

func TestHubWatchEndRetryYieldsToReplacement(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	jm.testOnlyTerminalSendRetryDelay = 10 * time.Millisecond
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal keeps refusing this end's clear record while a
	// re-registration replaces the watch. The retrying end must yield to the
	// replacement: it stops retrying, and it never ends the replacement,
	// whose own registration already retired the old entry.
	const endReason = "observation failed: synthetic"
	realAppendEvents := jm.appendEvents
	var refused atomic.Int32
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == endReason {
				refused.Add(1)
				return errors.New("journal write failed")
			}
		}
		return realAppendEvents(events)
	}
	ended := make(chan error, 1)
	go func() {
		ended <- jm.endHubWatchUntilPersisted(watch.WatchID, endReason, nil)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for refused.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("the end never attempted a journal write")
		}
		time.Sleep(time.Millisecond)
	}
	replacement, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate", "status"}, true)
	if err != nil {
		t.Fatalf("replacement registration failed: %v", err)
	}
	select {
	case err := <-ended:
		// A replacement landing mid-retry exits the loop through either
		// outcome: the next end attempt finds nothing to end and reports
		// nil, or the loop's presence check notices the replacement first
		// and returns the last write failure. Both are a yield — the
		// assertions below pin that it yielded without ending the
		// replacement.
		if err != nil && !strings.Contains(err.Error(), "journal write failed") {
			t.Fatalf("a yielded end reported an unexpected error: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the end retry did not yield to the replacement")
	}
	if replacement.WatchID == watch.WatchID {
		t.Fatal("the replacement must be a new watch")
	}
	if !managerWatchActive(jm, replacement.WatchID) {
		t.Fatal("the replacement watch was ended by the old watch's retry")
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the old watch stayed registered after the replacement")
	}
}

func TestHubWatchCompletionDedupWaitsForTerminalPersistence(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// While the terminal send is failing, the completion's dedup marker must
	// not be committed: the watch stays registered when the end fails, and a
	// committed marker would suppress the replay that re-delivers the
	// completion once journal writes return.
	realAppendEvents := jm.appendEvents
	firstWriteFailed := make(chan struct{})
	var failedWrite atomic.Bool
	jm.appendEvents = func(events []jobstore.Event) error {
		if !failedWrite.Swap(true) {
			close(firstWriteFailed)
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	accepted := true
	completion := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
		Ref: ref, InstanceID: instance, GenerationID: generation,
		EntryID: "terminal-1", EndTurn: true, EndReason: "done",
		TerminalAccepted: &accepted, CausalKnown: true,
	}}
	observed := make(chan error, 1)
	go func() {
		observed <- jm.onHubObservation(watch.WatchID, completion)
	}()
	<-firstWriteFailed
	jm.mu.Lock()
	_, cfg, present := jm.watchConfigByIDLocked(watch.WatchID)
	seen := 0
	if present && cfg.hubSeen != nil {
		seen = len(cfg.hubSeen)
	}
	jm.mu.Unlock()
	if !present || seen != 0 {
		t.Fatalf("dedup committed before the terminal send persisted: present=%v seen=%d", present, seen)
	}
	if err := <-observed; err != nil {
		t.Fatal(err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the completed watch stayed registered")
	}
}

func TestHubWatchCompletionKeepsTerminalOwnershipPastRetryWindow(t *testing.T) {
	t.Parallel()
	jm := newHubWatchManager(t)
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The journal stays down longer than the terminal send's bounded retry
	// window. The completion's end must keep owning the send until
	// persistence returns, not abandon the completion after a fixed number
	// of failed attempts and leave the registered watch with neither a
	// consumer nor the completion it already verified.
	jm.testOnlyTerminalSendRetryDelay = 10 * time.Millisecond
	realAppendEvents := jm.appendEvents
	var attempts atomic.Int32
	jm.appendEvents = func(events []jobstore.Event) error {
		if attempts.Add(1) <= 6 {
			return errors.New("journal write failed")
		}
		return realAppendEvents(events)
	}
	accepted := true
	completion := appwire.SessionWatchUpdate{Event: "communicate", Metadata: appwire.SessionObservationMetadata{
		Ref: ref, InstanceID: instance, GenerationID: generation,
		EntryID: "terminal-1", EndTurn: true, EndReason: "done",
		TerminalAccepted: &accepted, CausalKnown: true,
	}}
	if err := jm.onHubObservation(watch.WatchID, completion); err != nil {
		t.Fatalf("completion must keep its terminal ownership past the retry window: %v", err)
	}
	if managerWatchActive(jm, watch.WatchID) {
		t.Fatal("the completed watch stayed registered")
	}
	ends, deliveries := 0, 0
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Watch != nil && event.WatchID == watch.WatchID && event.Watch.EndReason == "completed" {
			ends++
		}
		if event.WatchSend != nil && event.WatchSend.Key.WatchID == watch.WatchID &&
			event.WatchSend.TriggerReason == "completed: accepted terminal done" && !event.WatchSend.EndNotice {
			deliveries++
		}
	}
	if ends != 1 {
		t.Fatalf("completed end records=%d, want 1", ends)
	}
	if deliveries != 1 {
		t.Fatalf("completion deliveries=%d, want 1", deliveries)
	}
}

func TestHubCompletionFromRecordedRootReplies(t *testing.T) {
	for _, tc := range []struct {
		name           string
		steps          []func(llm.Request) llm.Response
		legacyReason   string
		stopResult     string
		wantTerminal   string
		delegates, job bool
		wantMessages   int
		wantCompletion bool
	}{
		{name: "quiet with three running delegates", delegates: true, steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return quietYieldResponse("quiet", `{"content":"waiting on delegates","next":"log_quietly_and_end_turn"}`)
			},
		}},
		{name: "explicit reply with running job", job: true, wantMessages: 1, wantCompletion: true, wantTerminal: "Server up", steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: json.RawMessage(`{"command":"serve","mode":"background"}`)})
			},
			func(llm.Request) llm.Response { return quietYieldResponse("reply", `{"content":"Server up"}`) },
		}},
		{name: "bare-text reply", wantMessages: 1, wantCompletion: true, wantTerminal: "Server up", steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return bareTextResponse("Server up", llm.FinishReasonStop) },
			func(llm.Request) llm.Response { return agenttest.FinalResponse("Unexpected retry") },
		}},
		{name: "bare-text Stop replacement", wantMessages: 2, wantCompletion: true, wantTerminal: "Replacement", stopResult: `{"continue":false,"stopReason":"Replacement"}`, steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return bareTextResponse("Vetoed draft", llm.FinishReasonStop) },
		}},
		{name: "historical waiting_on_work", legacyReason: "waiting_on_work", wantMessages: 1},
		{name: "historical needs_response", legacyReason: "needs_response", wantMessages: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newHeldJobEnvironment(t.TempDir())
			watched := newSession(t, withEnv(env), withSteps(tc.steps...), withStateDir(t.TempDir()))
			t.Cleanup(env.releaseJob)
			if tc.delegates {
				for i := range 3 {
					child := newSession(t)
					id := fmt.Sprintf("child-%d", i)
					watched.subagents.track(&subagent{id: id, sess: child, running: true})
					t.Cleanup(func() { watched.subagents.remove(id) })
				}
			}
			open := func() *transcriptindex.Index {
				t.Helper()
				idx, err := transcriptindex.Open(watched.TranscriptPath(), t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := idx.Close(); err != nil {
						t.Error(err)
					}
				})
				return idx
			}
			live := open()
			if tc.stopResult != "" {
				installCommunicateStopHook(watched, func() string { return tc.stopResult })
			}
			if tc.legacyReason != "" {
				if err := watched.deliverCommunicate(events.CommunicateData{CallID: "legacy", EndTurn: true, Message: "Historical reply", EndReason: tc.legacyReason}); err != nil {
					t.Fatal(err)
				}
				state := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true}`)
				watched.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "legacy", Name: "communicate", ToolState: state}}}})
			} else {
				reply, err := watched.ProcessInput(tripwireCtx(t), "Question", nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.delegates && (!watched.quietlyYielded() || reply != "") {
					t.Fatalf("quiet reply=%q, yielded=%v", reply, watched.quietlyYielded())
				}
				if tc.job && len(sessionRunningJobIDs(watched)) != 1 {
					t.Fatal("background job not running when reply was delivered")
				}
			}
			const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
			for _, read := range []struct {
				idx    *transcriptindex.Index
				replay bool
			}{{live, false}, {open(), true}} {
				jm := newHubWatchManager(t)
				watch, err := jm.configureHubWatch(ref, instance, generation, "local:manager", []string{"communicate"}, true)
				if err != nil {
					t.Fatal(err)
				}
				var window transcriptindex.Window
				if err := read.idx.ReadObserved(time.Now, func(s *transcriptindex.Snapshot, _ time.Time) error { window, err = s.Latest(40); return err }); err != nil {
					t.Fatal(err)
				}
				var turns []appwire.Turn
				var accepted []string
				for _, candidate := range window.Candidates {
					item := candidate.Item
					if item.Type != "agentMessage" {
						continue
					}
					if obs := item.Observation; obs != nil && obs.TerminalAccepted != nil && *obs.TerminalAccepted {
						accepted = append(accepted, item.Text)
						if tc.legacyReason != "" && obs.EndReason != tc.legacyReason {
							t.Errorf("replay=%t: end reason=%q, want %q", read.replay, obs.EndReason, tc.legacyReason)
						}
					}
					turn := candidate.Turn
					turn.Items = []appwire.ThreadItem{item}
					turns = append(turns, turn)
					if !read.replay && item.Observation != nil {
						obs := *item.Observation
						obs.Ref, obs.InstanceID, obs.GenerationID, obs.EntryID = ref, instance, generation, item.ID
						if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Metadata: obs, Event: "communicate"}); err != nil {
							t.Fatal(err)
						}
					}
				}
				if len(turns) != tc.wantMessages {
					t.Errorf("replay=%t: agent messages=%d, want %d", read.replay, len(turns), tc.wantMessages)
				}
				wantTerminal := tc.wantTerminal
				if tc.legacyReason != "" {
					wantTerminal = "Historical reply"
				}
				if wantTerminal != "" && (len(accepted) != 1 || accepted[0] != wantTerminal) || wantTerminal == "" && len(accepted) != 0 {
					t.Errorf("replay=%t: accepted=%q, want %q", read.replay, accepted, wantTerminal)
				}
				if read.replay {
					snapshot := &appwire.ThreadReadResponse{Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}, Turns: turns}, BootGeneration: generation, LatestExecutionTurnID: window.LatestExecutionTurnID}
					if err := jm.onHubObservation(watch.WatchID, appwire.SessionWatchUpdate{Snapshot: snapshot}); err != nil {
						t.Fatal(err)
					}
				}
				if active := managerWatchActive(jm, watch.WatchID); active == tc.wantCompletion {
					t.Errorf("replay=%t: active=%t, want completion=%t", read.replay, active, tc.wantCompletion)
				}
			}
		})
	}
}

func TestHubCompletionWaitsForExplicitReplyStopHook(t *testing.T) {
	var readMidTurn func()
	watched := newSession(t, withSteps(
		func(llm.Request) llm.Response { return quietYieldResponse("first", `{"content":"First winner"}`) },
		func(llm.Request) llm.Response {
			readMidTurn()
			return quietYieldResponse("second", `{"content":"Second call"}`)
		},
	), withStateDir(t.TempDir()))
	idx, err := transcriptindex.Open(watched.TranscriptPath(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := idx.Close(); err != nil {
			t.Error(err)
		}
	}()
	check := func(want bool) {
		t.Helper()
		if err := idx.ReadObserved(time.Now, func(s *transcriptindex.Snapshot, _ time.Time) error {
			window, err := s.Latest(40)
			if err != nil {
				return err
			}
			for _, candidate := range window.Candidates {
				if candidate.Item.CallID != "first" || candidate.Item.Type != "agentMessage" {
					continue
				}
				obs := candidate.Item.Observation
				if got := obs != nil && obs.TerminalAccepted != nil && *obs.TerminalAccepted; got != want {
					t.Errorf("first call terminal acceptance=%t, want %t", got, want)
				}
				return nil
			}
			return errors.New("first communicate card not found")
		}); err != nil {
			t.Error(err)
		}
	}
	var sawBlock bool
	readMidTurn = func() { sawBlock = true; check(false) }
	stops := 0
	installCommunicateStopHook(watched, func() string {
		stops++
		if stops == 1 {
			return `{"decision":"block","reason":"Continue"}`
		}
		return `{}`
	})
	got, err := watched.ProcessInput(tripwireCtx(t), "Question", nil)
	if err != nil || !sawBlock || got != "First winner" {
		t.Fatalf("reply=%q continued=%t err=%v", got, sawBlock, err)
	}
	check(true)
}

// The hub watch tool takes the same arguments as the ordinary watch tool
// wherever they can apply to a session-level watch. These tests pin the
// affordances through configureHubWatchRuntime, the Manager's real tool entry,
// with the shared hub watch machinery (journal, pending rail, projections)
// exercised underneath — the same rails ordinary watches use.

// hubWatchAffordancesRoot wires a Manager session to a stub hub client whose
// first update is preloaded, so a hub watch create settles synchronously.
func hubWatchAffordancesRoot(t *testing.T, first appwire.SessionWatchUpdate) (*Session, *managerWatchClient) {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	client := &managerWatchClient{
		view:     appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		updates:  make(chan appwire.SessionWatchUpdate, 8),
		requests: make(chan appwire.SessionWatchRequest, 2),
	}
	client.updates <- first
	root.SetHubClient(client)
	return root, client
}

func hubWorkerSnapshot() appwire.SessionWatchUpdate {
	return managerWatchSnapshot("local:worker", "worker-instance", "7@worker")
}

// hubWorkerObserve feeds one communicate observation of local:worker to the
// watch, or — with terminal — an accepted terminal-done entry that satisfies a
// completion watch.
func hubWorkerObserve(jm *jobManager, watchID, entry string, terminal bool) error {
	metadata := appwire.SessionObservationMetadata{
		Ref: "local:worker", InstanceID: "worker-instance", GenerationID: "7@worker",
		EntryID: entry, CausalKnown: true,
	}
	if terminal {
		accepted := true
		metadata.EndTurn, metadata.EndReason, metadata.TerminalAccepted = true, "done", &accepted
	}
	return jm.onHubObservation(watchID, appwire.SessionWatchUpdate{Event: "communicate", Metadata: metadata})
}

func hubCreateResultState(t *testing.T, result any) watch.ToolResult {
	t.Helper()
	stateResult, ok := result.(tool.StateResult)
	if !ok {
		t.Fatalf("hub watch create result %T is not a state result", result)
	}
	state, ok := stateResult.State.(watch.ToolResult)
	if !ok {
		t.Fatalf("hub watch create state %T is not a job_watch result", stateResult.State)
	}
	return state
}

func hubWatchPendingSends(t *testing.T, jm *jobManager, watchID string) []jobstore.WatchSendState {
	t.Helper()
	var sends []jobstore.WatchSendState
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchSendPending && event.WatchSend != nil && event.WatchSend.Key.WatchID == watchID {
			sends = append(sends, *event.WatchSend)
		}
	}
	return sends
}

func hubWatchSentIdentities(sends []jobstore.WatchSendState) []string {
	identities := make([]string, 0, len(sends))
	for _, send := range sends {
		identities = append(identities, send.TriggerIdentity)
	}
	return identities
}

// The acceptance centerpiece: note must work end to end on hub watches —
// accepted at create, reported by the create result, stored on the durable
// watch record, shown by job_watch list and inspect, and delivered with every
// fire of the watch, exactly like an ordinary watch.
func TestHubWatchNoteRidesCreateListInspectAndDelivery(t *testing.T) {
	t.Parallel()
	const note = "annotating this watch per the fleet checklist"
	root, _ := hubWatchAffordancesRoot(t, hubWorkerSnapshot())

	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"ref": "local:worker", "events": []string{"communicate"}},
		"note":      note,
	})
	if err != nil {
		t.Fatalf("hub watch create with note rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	if state.Note != note {
		t.Fatalf("create result note=%q, want %q", state.Note, note)
	}
	jm := root.jobManager

	registered := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil && event.Watch.Config != nil && event.WatchID == state.WatchID {
			registered = true
			if event.Watch.Config.Note != note {
				t.Fatalf("registered watch note=%q, want %q", event.Watch.Config.Note, note)
			}
		}
	}
	if !registered {
		t.Fatal("hub watch registration record not found")
	}

	var listed watch.InspectResult
	for _, row := range jm.watchListToolResult().Watches {
		if row.WatchID == state.WatchID {
			listed = row
		}
	}
	if listed.WatchID == "" {
		t.Fatal("hub watch missing from job_watch list")
	}
	if listed.Note != note {
		t.Fatalf("list row note=%q, want %q", listed.Note, note)
	}
	if inspect := jm.inspectWatchByID(state.WatchID); inspect.Note != note {
		t.Fatalf("inspect note=%q, want %q", inspect.Note, note)
	}

	if err := hubWorkerObserve(jm, state.WatchID, "result", false); err != nil {
		t.Fatal(err)
	}
	sends := hubWatchPendingSends(t, jm, state.WatchID)
	if len(sends) != 1 {
		t.Fatalf("observation deliveries=%d, want 1", len(sends))
	}
	if !strings.Contains(sends[0].Frame, note) {
		t.Fatalf("delivered frame does not carry the note:\n%s", sends[0].Frame)
	}
}

// The roster watch is also a watch the Manager annotates: its note rides the
// initial snapshot frame like any other watch payload.
func TestHubRosterWatchNoteRidesTheRosterFrame(t *testing.T) {
	t.Parallel()
	const note = "fleet roster annotated for the morning sweep"
	root, _ := hubWatchAffordancesRoot(t, rosterUpdate(1, true, rosterEntry("local:worker", "new")))

	result, err := root.configureHubWatchRuntime(t.Context(), map[string]any{
		"operation": "create",
		"hub":       map[string]any{"scope": "top_level"},
		"note":      note,
	})
	if err != nil {
		t.Fatalf("roster watch create with note rejected: %v", err)
	}
	state := hubCreateResultState(t, result)
	if state.Note != note {
		t.Fatalf("create result note=%q, want %q", state.Note, note)
	}
	sends := hubWatchPendingSends(t, root.jobManager, state.WatchID)
	if len(sends) != 1 {
		t.Fatalf("roster deliveries=%d, want the initial snapshot", len(sends))
	}
	if !strings.Contains(sends[0].Frame, note) {
		t.Fatalf("roster frame does not carry the note:\n%s", sends[0].Frame)
	}
}
