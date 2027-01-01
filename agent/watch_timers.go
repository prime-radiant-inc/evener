package agent

import (
	"fmt"
	"slices"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

func (jm *jobManager) startProgressTimer(key watchKey, cfg *watchConfig, stop <-chan struct{}) {
	if cfg == nil || cfg.progressIntervalMS <= 0 || stop == nil {
		return
	}
	interval := time.Duration(cfg.progressIntervalMS) * time.Millisecond
	ticker := jm.clock.NewTicker(interval)

	go func() {
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C():
				if !jm.fireProgressTick(key, cfg) {
					return
				}
			case <-stop:
				return
			}
		}
	}()
}

// runOutputBytesLocked reports a running job's lifetime output length — the same
// offset space the output matcher scans in — or 0 for a nil run. It is the
// cursor a progress tick compares against, not a new one: jobstore.OutputStore
// already owns the count, and job.Listing.Live reports the same value as a
// running job's OutputBytes. The store's mutex is independent of jm.mu and takes no
// callback into the manager, so reading it under jm.mu cannot invert a lock
// order. The caller must hold jm.mu.
func runOutputBytesLocked(run *job.Run) int64 {
	if run == nil || run.Output == nil {
		return 0
	}
	return run.Output.Len()
}

func (jm *jobManager) fireProgressTick(key watchKey, cfg *watchConfig) bool {
	defer jm.publishWatchActivity()
	release, err := jm.beginRetirementMutation("watch")
	if err != nil {
		// Refusal must not consume the firing or end its registration. If a
		// tentative claim aborts, the existing ticker retries normally.
		return true
	}
	defer release()
	var notifications []delivery.JobNotification
	var deliveries []watchSendDelivery

	root := events.SessionEvent{SessionID: jm.sessionID, Provenance: jobProvenanceForWatch(jm, cfg.target)}
	jm.mu.Lock()
	run := jm.runs.Get(cfg.target)
	snap := watch.Tick{
		Closing:             jm.closing,
		StillRegistered:     jm.watches.Get(key) == cfg,
		SessionTarget:       watch.IsSessionTarget(cfg.target),
		TargetRunning:       run != nil,
		HasSend:             cfg.send != nil,
		OneShot:             cfg.oneShot,
		Timer:               cfg.timer,
		TargetOutputBytes:   runOutputBytesLocked(run),
		Target:              cfg.target,
		TargetTransitioning: run.IsTransitioningLocked(),
	}
	dec := cfg.clock.DecideTick(snap)
	if dec.Fire || dec.Coalesce {
		cfg.clock.RecordTick(dec, jm.now(), snap.TargetOutputBytes)
	}
	if !dec.Fire && !dec.EndOneShot {
		jm.mu.Unlock()
		return dec.KeepAlive
	}
	if dec.SendDelivery {
		deliveries = append(deliveries, jm.watchSendSnapshot(cfg, cfg.target, "progress_tick", root).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, root.Provenance)))
	}
	if dec.Notify {
		reason := "progress_tick"
		if cfg.timer {
			reason = "repeat"
			if cfg.oneShot {
				reason = "after"
			}
		}
		n := jm.watchNotificationFromWatch(cfg, dec.NotifyJobID, reason, root.Provenance)
		// The identity of this fire, taken before countWatchDeliveryLocked below
		// counts it, and 1-based because deferredWatchAttentionID reads a
		// non-positive ordinal as "no ordinal". Every progress tick is its own
		// delivery, timer or not: two ticks of one watch differ here and nowhere
		// else, so without this a second tick re-derives the first tick's
		// durable attention identity -- same watch, same job, same reason -- and
		// the reuse is either a silent no-op or a conflicting-content error. A
		// coalesced batch keeps the first fire's value because the queue entry
		// is the survivor (appendOrFoldJobNotificationLocked).
		n.OriginWatchID, n.DeliveryOrdinal = cfg.watchID, cfg.accounting.Deliveries()+1
		if cfg.timer {
			n.WatchID, n.Fires, n.IntervalSeconds, n.Terminal = cfg.watchID, 1, cfg.timerSeconds, cfg.oneShot
		}
		notifications = append(notifications, n)
		// A periodic tick is a clock, not a condition fire.
		jm.countWatchDeliveryLocked(cfg)
	}
	emitting := len(notifications) > 0
	if emitting {
		jm.noticesInFlight++
		jm.timerHolds.Add(1)
	}
	jm.mu.Unlock()

	// A one-shot ends on the tick that fires it, or on a later tick retrying an
	// end that did not persist. An end that lands stops the ticker with the
	// watch; one that fails keeps it armed for the next retry.
	if dec.EndOneShot {
		dec.KeepAlive = !jm.endFiredOneShot(cfg)
		if dec.KeepAlive {
			jm.markOneShotFiredPendingEnd(cfg)
		}
	}
	jm.enqueueWatchNotifications(notifications)
	jm.recordWatchSendsAndKick(deliveries)
	if emitting {
		jm.timerHolds.Add(-1)
		jm.noteNoticeEmission(-1)
	}
	return dec.KeepAlive
}

// endFiredOneShot retires a one-shot timer after its only fire through the
// same snapshot, persist, detach sequence clearWatch uses, recorded with end
// reason "fired" so history distinguishes it from a clear. Called with jm.mu
// released; the fire's notification is enqueued by the caller afterwards. It
// reports whether the end persisted; a failure is warned about and left for the
// caller to retry.
func (jm *jobManager) endFiredOneShot(cfg *watchConfig) bool {
	if _, err := jm.clearWatchByIDMatchingWithReason(cfg.watchID, func(c *watchConfig) bool { return c == cfg }, true, "fired"); err != nil {
		if jm.emit != nil {
			jm.emit(events.EventWarning, events.WarningData{
				Message: fmt.Sprintf("job_watch: one-shot %s fired but its teardown did not persist: %v", cfg.watchID, err),
			}, nil)
		}
		return false
	}
	return true
}

// markOneShotFiredPendingEnd records that a one-shot has spent its single fire
// and still owes a durable end, so the next tick retries the teardown without
// delivering again. It can never fire again, so it stops holding the runtime.
func (jm *jobManager) markOneShotFiredPendingEnd(cfg *watchConfig) {
	if cfg == nil {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg.clock.MarkEndPending()
	jm.endTimerHoldLocked(cfg)
}

// holdRuntimeForTimerLocked counts a newly installed timer as work of this
// runtime. Timers watch only their own session, so every timer here is the
// session's own; no other watch holds a runtime. The caller holds jm.mu.
func (jm *jobManager) holdRuntimeForTimerLocked(cfg *watchConfig) {
	if !cfg.timer || cfg.holdsRuntime {
		return
	}
	cfg.holdsRuntime = true
	jm.timerHolds.Add(1)
}

// endTimerHoldLocked ends cfg's hold, once. The caller holds jm.mu.
func (jm *jobManager) endTimerHoldLocked(cfg *watchConfig) {
	if !cfg.holdsRuntime {
		return
	}
	cfg.holdsRuntime = false
	jm.timerHolds.Add(-1)
}

// holdsRuntimeForOwnTimer reports whether releasing this runtime would lose a
// timer the session armed for itself. A resting session's timer fires only
// while its runtime is resident.
func (s *Session) holdsRuntimeForOwnTimer() bool {
	return s.jobManager != nil && s.jobManager.holdsRuntimeForTimer()
}

// holdsRuntimeForTimer reports whether this manager holds its runtime for an
// armed timer or a notice from one still in flight.
func (jm *jobManager) holdsRuntimeForTimer() bool {
	return jm.timerHolds.Load() > 0
}

// endOwnTimers ends every timer this session armed for itself. A Stop of a
// delegate calls it: a timer keeps the runtime resident and would otherwise
// wake the stopped delegate again. So does a fatal run error, after which no
// timer can wake the delegate. The timers end in memory at once, whatever
// the journal says; a record it refuses is owed and retried.
func (s *Session) endOwnTimers() {
	if s == nil || s.jobManager == nil {
		return
	}
	jm := s.jobManager
	if !jm.endOwnTimerWatches() {
		return
	}
	jm.publishWatchActivity()
	if err := jm.recordOwedTimerEnds(); err != nil {
		s.emit(delivery.WarningDataFromError("record the end of a stopped delegate's timer", err))
	}
}

// endOwnTimerWatches detaches every timer this session armed for itself and
// queues its end record as owed. It reports whether any timer ended in memory.
func (jm *jobManager) endOwnTimerWatches() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	ended := false
	for key, cfg := range jm.watches.All() {
		if !cfg.timer {
			continue
		}
		target := watchConfigTerminalSnapshot{key: key, cfg: cfg, endReason: "cleared", deliveries: cfg.accounting.Deliveries()}
		jm.detachWatchConfigSnapshotLocked(target)
		jm.owedTimerEnds = append(jm.owedTimerEnds, target)
		ended = true
	}
	return ended
}

// recordOwedTimerEnds writes the end records of timers that already ended in
// memory. Records the journal refuses stay owed and are retried at a capped
// backoff until the manager closes. An owed record is not work and does not
// hold the delegate's runtime: a restore ends every registration the journal
// still calls active. While the disk refuses, it can hold the daemon from
// retiring.
func (jm *jobManager) recordOwedTimerEnds() error {
	jm.mu.Lock()
	owed := jm.owedTimerEnds
	jm.owedTimerEnds = nil
	jm.mu.Unlock()
	if len(owed) == 0 {
		return nil
	}
	err := jm.appendTimerEnds(owed)
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if err == nil {
		if len(jm.owedTimerEnds) == 0 {
			jm.owedTimerEndRetry.Reset()
		}
		return nil
	}
	jm.owedTimerEnds = append(owed, jm.owedTimerEnds...)
	if jm.closing {
		return err
	}
	delay, generation := jm.owedTimerEndRetry.Arm()
	jm.owedTimerEndRetry.Settle(true, delay, backoff.MaxDelay)
	jm.clock.AfterFunc(delay, func() {
		jm.mu.Lock()
		current := !jm.closing && jm.owedTimerEndRetry.Fire(generation)
		jm.mu.Unlock()
		if current {
			_ = jm.recordOwedTimerEnds()
		}
	})
	return err
}

// appendTimerEnds appends an end record for each timer the journal still calls
// active, so a timer whose end another path recorded gets no second one. It takes no
// retirement lease: a lease restarts the idle interval, so retries against a
// refusing disk would keep the process for ever, and a release that overtakes
// the append only leaves the end to the restore.
func (jm *jobManager) appendTimerEnds(ended []watchConfigTerminalSnapshot) error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	unrecorded := slices.DeleteFunc(slices.Clone(ended), func(target watchConfigTerminalSnapshot) bool {
		record := watches[target.cfg.watchID]
		return record == nil || !record.Active
	})
	return jm.appendWatchTeardownBatch(nil, unrecorded)
}
