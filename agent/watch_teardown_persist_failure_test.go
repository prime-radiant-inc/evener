package agent

import (
	"errors"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// The teardown paths mark a watch rejecting while its end is persisted. When the
// persist fails the watch has to be live and deliverable again, and a retry
// after the store recovers has to complete the teardown.

func teardownFailureConfig(id, target, sendTo string) (watchKey, *watchConfig) {
	key := watchKey{VisibleSessionID: testOwnerSessionID, Target: target, SendTo: sendTo}
	cfg := &watchConfig{
		watchID:          id,
		sourcePublic:     "self",
		target:           target,
		send:             &watch.Send{To: sendTo},
		generation:       "gen-" + id,
		outputMatch:      "ready",
		createdAt:        frozenTestTime,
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
		CreatedAt:  frozenTestTime,
		UpdatedAt:  frozenTestTime,
	}
	cfg.pendingOrder = append(cfg.pendingOrder, wsKey)
}

func installTeardownFailureConfig(jm *jobManager, key watchKey, cfg *watchConfig) {
	jm.mu.Lock()
	jm.watches[key] = cfg
	jm.mu.Unlock()
}

func watchLiveAndAcceptingDelivery(jm *jobManager, key watchKey, cfg *watchConfig) (live, rejecting bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watches[key] == cfg, cfg.rejectingDelivery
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
	jm.running[jobID] = &runningJob{rec: &jobstore.JobRecord{JobID: jobID}, done: make(chan struct{})}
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

// A clear request for a watch ID with no active watch is an idempotent no-op
// success.
func TestS1Cov_clearWatchByID_NoActiveWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.clearWatchByID("wch_missing")
	if err != nil {
		t.Fatalf("clear missing watch: %v", err)
	}
	if res.Watching {
		t.Fatalf("cleared watch must report Watching=false; got %+v", res)
	}
}

// Clearing a live watch appends its WatchCleared teardown durably. When that
// append fails the clear returns the error and the watch config stays reachable
// (the rejecting mark is rolled back), so the model can retry.
func TestW2Watch_clearWatchByIDMatchingTeardownAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	watchID := res.WatchID
	if watchID == "" {
		t.Fatal("install produced no watch id")
	}

	appendErr := errors.New("teardown append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the teardown append failure", err)
	}

	jm.mu.Lock()
	_, _, stillLive := jm.watchConfigByIDLocked(watchID)
	rejecting := false
	for _, cfg := range jm.watches {
		if cfg.watchID == watchID {
			rejecting = cfg.rejectingDelivery
		}
	}
	jm.mu.Unlock()
	if !stillLive {
		t.Fatal("watch config was torn down after a failed teardown append")
	}
	if rejecting {
		t.Fatal("watch config stayed rejecting after a failed teardown append")
	}
}

// A durable clear for an unknown watch id loads the durable watch table to mint
// its WatchCleared event; when that load fails the store error propagates.
func TestW2Watch_clearWatchByIDDurableLoadError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, err := jm.createShell(createShellOpts{Command: "x"}); err != nil {
		t.Fatalf("createShell: %v", err)
	}
	s1cov_corruptJobLog(t, filepath.Join(jm.dir, "jobs.jsonl"))

	if _, err := jm.clearWatchByID("w_unknown"); err == nil {
		t.Fatal("durable clear over a corrupt store succeeded, want the load error")
	}
}

// w2watch_seedDetachedPending installs a detached (terminal-flush) watch config
// holding one caller-facing pending watch-send for target/sendTo. This is the
// residue a torn-down watch leaves behind, and the shape configureWatch and
// clearWatchByIDMatching must drain when a new config or a clear lands on the
// same key.
func w2watch_seedDetachedPending(t *testing.T, jm *jobManager, watchID, target, sendTo string) *watchConfig {
	t.Helper()
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             target,
		ResolvedWatchedIdentity: target,
		ResolvedSendTo:          sendTo,
		WatchGeneration:         jobstore.NewWatchGeneration(),
	}
	detached := &watchConfig{
		watchID:    watchID,
		target:     target,
		send:       &watch.Send{To: sendTo},
		generation: pendingKey.WatchGeneration,
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			pendingKey: {
				Key:           pendingKey,
				DeliveryID:    "watch_delivery_" + watchID,
				UpdateSeq:     1,
				Frame:         "observe",
				TriggerReason: "output_match: ready",
			},
		},
		pendingOrder: []jobstore.WatchSendKey{pendingKey},
	}
	jm.mu.Lock()
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.terminalFlush[detached] = true
	jm.mu.Unlock()
	return detached
}

func w2watch_failAppendEventsOnKind(jm *jobManager, kind jobstore.EventKind, err error) {
	prev := jm.appendEvents
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, e := range events {
			if e.Kind == kind {
				return err
			}
		}
		return prev(events)
	}
}

// Clearing a watch id that has no live config but does have a detached pending
// drains that pending durably; when the drain append fails the clear returns the
// error and leaves the detached config reachable for retry (rejecting rolled back).
func TestW2Watch_clearWatchByIDMatchingDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const watchID = "w_detached"
	detached := w2watch_seedDetachedPending(t, jm, watchID, "job_x", "dlg_obs")

	appendErr := errors.New("detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the detached drain append failure", err)
	}

	jm.mu.Lock()
	reachable := jm.terminalFlush[detached]
	rejecting := detached.rejectingDelivery
	jm.mu.Unlock()
	if !reachable {
		t.Fatal("detached config forgotten after a failed drain append")
	}
	if rejecting {
		t.Fatal("detached config stayed rejecting after a failed drain append")
	}
}

// A NEW watch install that lands on a key still holding a detached pending drains
// that pending first; when that drain append fails the install aborts with the
// error and no live watch is registered.
func TestW2Watch_configureWatchNewWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	w2watch_seedDetachedPending(t, jm, "w_old", rec.JobID, watch.Caller)

	// The new-watch detached drain writes its dropped tombstones one at a time via
	// appendEvent, so fault that seam rather than the batch seam.
	failAppendN(jm, jobstore.EventWatchSendDropped, 1)

	if _, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	}); err == nil {
		t.Fatal("install succeeded, want the detached snapshot append failure")
	}

	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: watch.Caller}
	jm.mu.Lock()
	_, installed := jm.watches[key]
	jm.mu.Unlock()
	if installed {
		t.Fatal("watch registered despite the detached snapshot append failure")
	}
}

// An IDEMPOTENT re-configure (config hash unchanged) that finds a detached pending
// on the same key drains that residue; when the drain append fails the reconfigure
// returns the error and the existing live watch is untouched.
func TestW2Watch_configureWatchEqualWithDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, _ := jm.createShell(createShellOpts{Command: "sleep 30"})
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	args := watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	}
	res, err := jm.configureWatch(args)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	firstID := res.WatchID

	w2watch_seedDetachedPending(t, jm, "w_old", rec.JobID, watch.Caller)

	appendErr := errors.New("equal-path detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.configureWatch(args); !errors.Is(err, appendErr) {
		t.Fatalf("idempotent reconfigure error = %v, want the drain append failure", err)
	}

	key := watchKey{VisibleSessionID: jm.sessionID, Target: rec.JobID, SendTo: watch.Caller}
	jm.mu.Lock()
	cfg := jm.watches[key]
	jm.mu.Unlock()
	if cfg == nil || cfg.watchID != firstID {
		t.Fatalf("existing watch changed after failed drain: %+v (want %s intact)", cfg, firstID)
	}
}
