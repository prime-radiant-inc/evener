package jobmgr

import (
	"context"
	"errors"
	"fmt"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provenance"
	"slices"
	"strings"
	"time"
)

func (jm *Manager) OnSessionEvent(ev events.SessionEvent) {
	jm.mu.Lock()
	notifications, deliveries, emitting := jm.evaluateWatchesLocked(ev)
	jm.mu.Unlock()
	jm.finishWatchEvaluation(delivery.NoBound{}, notifications, deliveries, emitting)
}

// onSessionEventContext is onSessionEvent on the bound of the caller that sent
// the event. delivery.NoBound is the ordinary path and keeps today's behavior
// exactly.
//
// The bound matters because the flush is SYNCHRONOUS with the send that caused
// it. A close drain's bounded warning can take the last slot in a full
// authoritative stream; the flush that follows runs on the drain's goroutine,
// and on the ordinary path it waits out the whole close cascade -- spending the
// budget the worktree removals need, immediately after the warning itself was
// correctly bounded. An invalidation that cannot be delivered on the bound is
// dropped rather than parked; the receiver's next ordinary event republishes it.
func (jm *Manager) OnSessionEventContext(ctx context.Context, ev events.SessionEvent) {
	jm.mu.Lock()
	notifications, deliveries, emitting := jm.evaluateWatchesLocked(ev)
	jm.mu.Unlock()
	jm.finishWatchEvaluation(ctx, notifications, deliveries, emitting)
}

// evaluateWatchesLocked evaluates every watch against ev. The CALLER holds
// jm.mu, and each entry point above takes it itself rather than through a shared
// wrapper: main's lock guard pins jm.mu being acquired unconditionally inside
// onSessionEvent, so an emit under Manager.mu self-deadlocks loudly instead
// of wedging the daemon. A wrapper that acquired the lock one call deeper would
// satisfy the behaviour and fail the specification.
func (jm *Manager) evaluateWatchesLocked(ev events.SessionEvent) (notifications []delivery.JobNotification, deliveries []watchSendDelivery, emitting bool) {
	kind := ev.Kind
	for cfg := range jm.watches.Values() {
		// A watch never wakes its receiver with the receiver's own event.
		if cfg.receiverSessionID != "" && ev.SessionID == cfg.receiverSessionID {
			continue
		}
		dec := watch.EvaluateEvent(cfg.eventSnapshot(isActiveWatchTargetLocked(jm, cfg.target)), ev)
		cfg.eventCount = dec.EventCount
		if !dec.Matched {
			continue
		}
		cfg.accounting.Match()
		if dec.Send {
			deliveries = append(deliveries, jm.conditionFireSendLocked(jm.watchSendSnapshot(cfg, dec.WatchedIdentity, fmt.Sprintf("event: %s", kind), ev).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, ev.Provenance))))
		} else {
			n, fired := jm.conditionFireNotificationLocked(cfg, dec.NotifyJobID, fmt.Sprintf("event: %s", kind), ev.Provenance)
			if !fired {
				notifications = append(notifications, n...)
				continue
			}
			// A self/parent-target job.notification watch must deliver the
			// concrete completed job's own identity (kata 673k), not the thin
			// generic watch shape watchNotificationFromWatch builds by default —
			// even though dec.NotifyJobID is "" for a session-target watch (the
			// send-coalescing key deliberately stays target-shaped; only the
			// notify-branch frame identity is fixed here).
			if data, ok := jobFinishedEventData(ev.Data); ok && data.JobID != "" {
				n[0] = delivery.WithJobFinishedIdentity(n[0], data)
			}
			notifications = append(notifications, n...)
			jm.countWatchDeliveryLocked(cfg)
		}
	}
	emitting = len(notifications) > 0
	if emitting {
		jm.noticesInFlight++
	}
	return notifications, deliveries, emitting
}

// finishWatchEvaluation persists the sends and wakes, and publishes the watch
// activity that moved, on the caller's bound (delivery.NoBound on the ordinary
// path).
//
// Called from Session.emit; only persist + wake here so watch delivery does not
// re-enter session event emission (spec §3).
func (jm *Manager) finishWatchEvaluation(ctx context.Context, notifications []delivery.JobNotification, deliveries []watchSendDelivery, emitting bool) {
	defer jm.publishWatchActivityContext(ctx)
	jm.recordWatchSendsAndKick(deliveries)
	jm.enqueueWatchNotifications(notifications)
	if emitting {
		jm.noteNoticeEmission(-1)
	}
}

func (cfg *watchConfig) eventSnapshot(targetActive bool) watch.EventSnapshot {
	snap := watch.EventSnapshot{
		Target:         cfg.target,
		TargetActive:   targetActive,
		WildcardEvents: cfg.wildcardEvents,
		EventKinds:     cfg.eventKinds,
		EventFilter:    cfg.eventFilter,
		WatchID:        cfg.watchID,
		Generation:     cfg.generation,
		TriggerKind:    cfg.triggerKind,
		TriggerEvery:   cfg.triggerEvery,
		EventCount:     cfg.eventCount,
	}
	if cfg.send != nil {
		snap.HasSend = true
		snap.SendTo = cfg.send.To
	}
	return snap
}

// selfInfluence is the breaker's read of an incoming triggering provenance for
// one watch.
type selfInfluence struct {
	self          bool // the event carries this watch's (watch_id, generation) key
	gradientDepth int  // distinct delivered priors of this watch, this generation (sidecar-facing)
	fuseDepth     int  // distinct delivered priors of this watch, any generation (runaway fuse)
	truncated     bool // self-influenced AND the diagnostic chain was truncated (depth may undercount)
}

// classifySelfInfluenceLocked classifies triggering provenance p for watch cfg.
// gradientDepth is scoped to the CURRENT identity and generation (a genuine
// re-arm or reconfiguration reads as fresh to the sidecar); fuseDepth is
// generation-agnostic (a re-arm-every-delivery watch cannot reset the fuse)
// but scoped to the current watchID, so a re-created watch starts fresh.
// truncated is the runaway backstop: WatchKeys never truncate so `self` stays
// reliable, but a truncated Chain can undercount the depths. Caller holds
// jm.mu (reads the delivered set via watchSendDeliveredLocked).
func (jm *Manager) classifySelfInfluenceLocked(cfg *watchConfig, p *provenance.Causal) selfInfluence {
	self := provenance.ContainsWatch(p, cfg.watchID, cfg.generation)
	return selfInfluence{
		self:          self,
		gradientDepth: provenance.SelfInfluenceDepth(p, cfg.watchID, cfg.generation, jm.watchSendDeliveredLocked),
		fuseDepth:     jm.fuseDepthLocked(cfg, p),
		truncated:     self && p != nil && p.ChainTruncated,
	}
}

// fuseDepthLocked is the runaway fuse's read of provenance p for cfg: delivered
// priors of the current identity across every generation. Caller holds jm.mu.
func (jm *Manager) fuseDepthLocked(cfg *watchConfig, p *provenance.Causal) int {
	return provenance.SelfInfluenceDepth(p, cfg.watchID, "", jm.watchSendDeliveredLocked)
}

// conditionFireNotificationLocked builds what a no-send watch delivers for one
// condition fire. fired reports a real delivery of the fire, which the caller
// counts. The notification carries a delivery id on its lineage entry, so an
// event the resulting notification turn emits descends from it. A fire
// descending from runawaySelfInfluenceDepth of this watch's own fires is the
// runaway the send rail's fuse drops too: the first one queues a runaway notice
// and records the chain's fires, and any later fire whose lineage holds one of
// them drops silently. The notice carries the triggering lineage unchanged, so
// it is not a fire: a turn it causes stays in the stopped chain however long
// that lineage grows (or truncates). A fire from outside the chain starts again
// at 0, and the watch stays armed. The caller must hold jm.mu.
func (jm *Manager) conditionFireNotificationLocked(cfg *watchConfig, jobID, reason string, root *provenance.Causal) (notifications []delivery.JobNotification, fired bool) {
	own := ownWatchFires(root, cfg.watchID)
	if slices.ContainsFunc(own, cfg.inStoppedRunawayChain) {
		return nil, false
	}
	if len(own) >= runawaySelfInfluenceDepth {
		cfg.rememberStoppedRunawayChain(own)
		diagnostic := WatchSendDiagnosticNotification(cfg.watchID, jobID, "watch notification dropped: runaway")
		diagnostic.Provenance = provenance.Clone(root)
		return []delivery.JobNotification{diagnostic}, false
	}
	n := jm.watchNotificationWithDelivery(cfg, jobID, reason, root, jobstore.NewWatchSendDeliveryID())
	n.BackstopFires = cfg.accounting.Notify(jm.now(), jm.now())
	n.OwnMessageHops = provenance.MessagesFrom(root, jm.watchReceiverSession(cfg))
	return []delivery.JobNotification{n}, true
}

// conditionFireSendLocked marks a condition frame for counting at settlement.
// The caller must hold jm.mu.
func (jm *Manager) conditionFireSendLocked(d watchSendDelivery) watchSendDelivery {
	d.cfg.accounting.TrackFrame(d.deliveryID, func(id string) bool {
		return jm.conditionFrameCanSettleLocked(d.cfg, id)
	})
	d.ownMessageHops = provenance.MessagesFrom(d.triggerProvenance, jm.watchReceiverSession(d.cfg))
	return d
}

// conditionFrameCanSettleLocked reports whether deliveryID still names a frame
// that owes a settle: one still pending, in flight under a delivery claim, or
// handed to the settlement retry. The caller must hold jm.mu.
func (jm *Manager) conditionFrameCanSettleLocked(cfg *watchConfig, deliveryID string) bool {
	return cfg.pendingDeliveryLocked(deliveryID) || jm.watchSends.Held(deliveryID)
}

// watchReceiverSession is the session cfg delivers to: its receiver, or this
// manager's own session.
func (jm *Manager) watchReceiverSession(cfg *watchConfig) string {
	if cfg.receiverSessionID != "" {
		return cfg.receiverSessionID
	}
	return jm.sessionID
}

func (jm *Manager) watchSendBackstopFires(cfg *watchConfig, state jobstore.WatchSendState) int {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if cfg == nil {
		return 0
	}
	return cfg.accounting.FrameNotice(state.DeliveryID, jm.now)
}

// settleConditionFrameLocked counts a settled condition frame toward cfg's
// backstop and, when it carried the notice, records the notice as given. It
// also forgets condition frames that no longer pend (superseded). The caller
// must hold jm.mu.
func (jm *Manager) settleConditionFrameLocked(cfg *watchConfig, deliveryID string) {
	if cfg == nil {
		return
	}
	cfg.accounting.SettleFrame(deliveryID, jm.now, cfg.pendingDeliveryLocked)
}

// pendingDeliveryLocked reports whether deliveryID is still the pending frame
// of one of cfg's keys. The caller must hold jm.mu.
func (cfg *watchConfig) pendingDeliveryLocked(deliveryID string) bool {
	return slices.ContainsFunc(cfg.pendingOrder, func(key jobstore.WatchSendKey) bool {
		state := cfg.pending[key]
		return state != nil && state.DeliveryID == deliveryID
	})
}

// ownWatchFires returns the distinct delivery ids of watchID's own fires in
// p's lineage, from the fire record the chain's bound can never drop and from
// the diagnostic chain alike.
func ownWatchFires(p *provenance.Causal, watchID string) []string {
	if p == nil {
		return nil
	}
	var ids []string
	for _, fire := range p.FireKeys {
		if fire.WatchID == watchID && fire.DeliveryID != "" && !slices.Contains(ids, fire.DeliveryID) {
			ids = append(ids, fire.DeliveryID)
		}
	}
	for _, entry := range p.Chain {
		if entry.Kind == "watch" && entry.WatchID == watchID && entry.DeliveryID != "" && !slices.Contains(ids, entry.DeliveryID) {
			ids = append(ids, entry.DeliveryID)
		}
	}
	return ids
}

// inStoppedRunawayChain reports whether fire is one of the fires of a chain the
// runaway guard has stopped. The caller must hold jm.mu.
func (cfg *watchConfig) inStoppedRunawayChain(fire string) bool {
	return slices.Contains(cfg.stoppedRunawayFires, fire)
}

// rememberStoppedRunawayChain records the fires of a chain the runaway guard
// has stopped, keeping the newest maxStoppedRunawayFires. The caller must hold
// jm.mu.
func (cfg *watchConfig) rememberStoppedRunawayChain(fires []string) {
	cfg.stoppedRunawayFires = append(cfg.stoppedRunawayFires, fires...)
	if extra := len(cfg.stoppedRunawayFires) - maxStoppedRunawayFires; extra > 0 {
		cfg.stoppedRunawayFires = slices.Delete(cfg.stoppedRunawayFires, 0, extra)
	}
}

// selfInfluenceNotice is the breaker's worker-facing line for a self-influenced
// delivery: terse when shallow, pointed as the loop tightens (or when the chain
// truncated, so the exact depth is unknown). Empty when not self-influenced.
func selfInfluenceNotice(self bool, gradientDepth int, truncated bool) string {
	if !self {
		return ""
	}
	switch {
	case truncated:
		return sysmsg.Reminder("↳ you're many exchanges deep responding to your own influence — consider disengaging.")
	case gradientDepth >= 2:
		return sysmsg.Reminder(fmt.Sprintf("↳ you're ~%d exchanges deep responding to your own influence — consider disengaging.", gradientDepth))
	default:
		return sysmsg.Reminder("↳ this turn responded to your last message.")
	}
}

func isActiveWatchTargetLocked(jm *Manager, target string) bool {
	if watch.IsSessionTarget(target) {
		return true
	}
	run := jm.runs.Get(target)
	return isWatchableConcreteJobLocked(run)
}

// feedJobOutputWithProvenance level-triggers output_match watches on a freshly
// produced chunk whose final byte sits just before stream offset endOffset, the
// job's lifetime output byte count after the append. endOffset is monotone per
// job (the output pump is single-goroutine); a regression is dropped with a
// single warning so a caller bug cannot poison the matcher's scan-offset
// accounting. p is the causal provenance the chunk's matches inherit.
func (jm *Manager) FeedJobOutputWithProvenance(jobID string, chunk []byte, endOffset int64, p *provenance.Causal) {
	defer jm.PublishWatchActivity()
	if len(chunk) == 0 {
		return
	}
	var notifications []delivery.JobNotification
	var deliveries []watchSendDelivery

	root := events.SessionEvent{SessionID: jm.sessionID, Provenance: provenance.Union(jobProvenanceForWatch(jm, jobID), p)}
	jm.mu.Lock()
	// The offset guard lives on the run: an exited job has no run to guard, so
	// a late feed from a draining pump simply proceeds.
	if run := jm.runs.Get(jobID); run != nil {
		if endOffset < run.LastFedOffset {
			last := run.LastFedOffset
			jm.mu.Unlock()
			jm.enqueueWatchNotifications([]delivery.JobNotification{
				delivery.WatchNotification(jobID, fmt.Sprintf("output dropped: feed offset regressed from %d to %d", last, endOffset)),
			})
			return
		}
		run.LastFedOffset = endOffset
	}
	jm.stampLastActivityLocked(jobID)
	for cfg := range jm.watches.Values() {
		if cfg.target != jobID || cfg.outputMatcher == nil {
			continue
		}
		matches := cfg.outputMatcher.FeedAtWithProvenance(chunk, endOffset, root.Provenance)
		for _, match := range matches {
			cfg.accounting.Match()
			matchRoot := root
			matchRoot.Provenance = provenance.Clone(match.Provenance)
			if cfg.send != nil {
				deliveries = append(deliveries, jm.conditionFireSendLocked(jm.watchSendSnapshot(cfg, jobID, "output_match: "+match.Text, matchRoot).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, match.Provenance))))
			} else {
				n, fired := jm.conditionFireNotificationLocked(cfg, jobID, "output_match: "+match.Text, match.Provenance)
				notifications = append(notifications, n...)
				if fired {
					jm.countWatchDeliveryLocked(cfg)
				}
			}
		}
	}
	jm.mu.Unlock()

	jm.enqueueWatchNotifications(notifications)
	jm.recordWatchSendsAndKick(deliveries)
}

// prepareAttachScanLocked primes a freshly installed output_match matcher for a
// level-trigger attach scan and returns the retained output to scan after the
// lock is released. The caller holds jm.mu and has just installed cfg for a
// concrete running target. It returns scan=false (and no data) when cfg has no
// matcher or the target is no longer a readable running job — the only cases are
// a non-output_match watch or a target that finalized in a lock gap, neither of
// which has retained output to level-check.
//
// Under jm.mu it reads the job's retained output and lifetime length N, records
// scanOffset=N on the matcher (so the live FeedAt path will not re-fire bytes the
// scan covers), and seeds the scan window with that retained output (so a token
// straddling the attach boundary completes through FeedAt without firing twice).
// The actual scan runs after the lock is released, in fireAttachScan.
//
// A watchable job with no output store cannot be level-checked at all. That is
// not a quiet no-fire: it is reported to the caller as an unable-to-scan warning
// by way of the error return, so a watch that can never see its target's
// already-produced output says so instead of looking armed.
func (jm *Manager) prepareAttachScanLocked(cfg *watchConfig, run *job.Run) (data []byte, scan bool, err error) {
	if cfg == nil || cfg.outputMatcher == nil {
		return nil, false, nil
	}
	if !isWatchableConcreteJobLocked(run) {
		return nil, false, nil
	}
	if run.Output == nil {
		return nil, false, errors.New("job has no readable output store")
	}
	// truncated is discarded: a pruned prefix can't be level-checked (its bytes
	// are gone), but SetScanOffset(total) uses the full lifetime count, so the
	// live FeedAt path still treats those already-produced bytes as covered (no
	// double-fire).
	buf, total, _, err := run.Output.Tail(job.MaxOutputRetentionBytes)
	if err != nil {
		return nil, false, err
	}
	cfg.outputMatcher.SetScanOffset(total)
	cfg.outputMatcher.SeedCarry(buf)
	return buf, true, nil
}

// completeAttachScan finishes an output_match attach scan after configureWatch
// releases jm.mu and reports whether it fired. A retained-read failure from
// prepareAttachScanLocked surfaces as one warning notification (the watch is
// installed and live regardless — only the level-trigger is lost), mirroring how
// the live feedJobOutputWithProvenance path surfaces an output problem rather than failing the
// install. scan=false (non-output_match watch, or a target that finalized in a
// lock gap) is a quiet no-fire.
func (jm *Manager) completeAttachScan(cfg *watchConfig, jobID string, data []byte, scan bool, prepErr error) bool {
	if prepErr != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			jm.watchNotificationFromWatch(cfg, jobID, "output_match attach scan skipped: "+delivery.LimitWatchText(prepErr.Error(), WatchReadErrorMaxChars), nil),
		})
		return false
	}
	if !scan {
		return false
	}
	return jm.fireAttachScan(cfg, jobID, data)
}

// fireAttachScan applies the watch's regexp to the complete lines in the retained
// output captured at attach and, if any line matches, fires the watch exactly
// once (a level check — "the output already contains the pattern" — not a replay
// of N lines, spec §7.1 "Attach-scan fire cardinality"). The single fire carries
// the LAST matching line and routes through the same rail as a live feedJobOutputWithProvenance
// match: recordWatchSendsAndKick for a send watch, enqueueWatchNotifications for a
// no-send one, and on either rail the same breaker check the live sites make. It
// runs after jm.mu is released.
// Returns whether the scan fired.
func (jm *Manager) fireAttachScan(cfg *watchConfig, jobID string, data []byte) bool {
	defer jm.PublishWatchActivity()
	last, matched := cfg.outputMatcher.ScanRetained(data)
	if !matched {
		return false
	}
	reason := "output_match: " + last
	if cfg.send != nil {
		root := events.SessionEvent{SessionID: jm.sessionID, Provenance: jobProvenanceForWatch(jm, jobID)}
		jm.mu.Lock()
		cfg.accounting.Match()
		delivery := jm.conditionFireSendLocked(jm.watchSendSnapshot(cfg, jobID, reason, root))
		jm.mu.Unlock()
		jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
		return true
	}
	root := jobProvenanceForWatch(jm, jobID)
	jm.mu.Lock()
	cfg.accounting.Match()
	notifications, fired := jm.conditionFireNotificationLocked(cfg, jobID, reason, root)
	if fired {
		jm.countWatchDeliveryLocked(cfg)
	}
	jm.mu.Unlock()
	jm.enqueueWatchNotifications(notifications)
	return true
}

// runTerminalCatchup serves an output_match-only or progress_interval_ms-only
// watch on an already-terminal owned concrete job as a one-shot catch-up. For
// output_match, it scans the terminal job's retained output and fires once on a
// match; for progress_interval_ms, it returns the terminal status without
// reading output or emitting a progress tick. No live watch is installed either
// way; the result reports terminal_catchup with the terminal status, and Fired
// distinguishes a matched output scan from a non-firing catch-up.
//
// The scan is the SAME windowed level scan the attach path runs (ScanRetained)
// over the same retained bytes jm.ReadOutput serves for both running-but-terminal
// and store-only jobs. Catch-up and attach therefore agree on exactly what can
// match — including a match buried in a line longer than the scan window, and a
// match in an unterminated tail, neither of which a line-based scan can see. The
// frame carries the LAST match.
//
// A matched catch-up with a send has no home in the live pending machinery (no
// watch is installed), so it mints a one-shot DETACHED config registered in
// the detached set via rememberDetachedPendingLocked — exactly how
// expireJobWatchesLocked parks a terminal output_match send — so drains, restore,
// and pendingWatchSendDeliveries can see and settle it.
func (jm *Manager) runTerminalCatchup(a watch.Request, key watchKey, status jobstore.Status, terminalReason string) (watch.Result, error) {
	// Build the one-shot detached config up front: it validates and compiles
	// output_match into its matcher (wrapping a bad pattern as
	// "invalid_request: output_match:"), and the send branch reuses it to carry
	// the send through the durable rail with a fresh generation and cloned send.
	// The scan reuses the config's own matcher so output_match compiles once.
	cfg, err := newWatchConfig(a, jm.now(), key.Slot)
	if err != nil {
		return watch.Result{}, err
	}

	result := watch.Result{WatchID: cfg.watchID, Source: cfg.sourcePublic, Target: key.Target, Watching: false, TerminalCatchup: true, Status: string(status), Reason: terminalReason}

	var last string
	var matched bool
	if cfg.outputMatcher != nil {
		// job.MaxOutputRetentionBytes caps retention, so it doubles as the scan budget.
		data, _, _, err := jm.ReadOutput(key.Target, job.MaxOutputRetentionBytes)
		if err != nil {
			return watch.Result{}, err
		}
		last, matched = cfg.outputMatcher.ScanRetained([]byte(data))
	}
	if !matched {
		registryEvents := []jobstore.Event{
			watchRegisteredEvent(jm, cfg),
			watchClearedEvent(jm, cfg, "completed", cfg.accounting.Deliveries()),
		}
		if err := jm.appendWatchRegistryEvents(registryEvents); err != nil {
			return watch.Result{}, err
		}
		jm.mu.Lock()
		jm.recordWatchEndedLocked(key, cfg, "completed")
		jm.mu.Unlock()
		return result, nil
	}
	result.Fired = true
	matchReason := "output_match: " + last
	now := jm.now()
	if a.Send == nil {
		cfg.accounting.CountDelivery()
		cfg.accounting.StampDelivery(now)
	}
	registryEvents := []jobstore.Event{
		watchRegisteredEvent(jm, cfg),
	}
	if a.Send == nil {
		deliveryID := jobstore.NewWatchSendDeliveryID()
		target := cfg.target
		if target == watch.Caller {
			target = "self"
		}
		sendKey := jobstore.WatchSendKey{
			VisibleSessionID:        jm.sessionID,
			WatchID:                 cfg.watchID,
			WatchTarget:             target,
			ResolvedWatchedIdentity: key.Target,
			ResolvedSendTo:          watchSendTo(cfg),
			WatchGeneration:         cfg.generation,
		}
		sendState := &jobstore.WatchSendState{
			Key:                sendKey,
			DeliveryID:         deliveryID,
			TriggerIdentity:    key.Target,
			TriggerReason:      matchReason,
			ReceiverSessionID:  cfg.receiverSessionID,
			ReceiverDelegateID: cfg.receiverDelegateID,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		registryEvents = append(registryEvents,
			jobstore.Event{
				Kind:      jobstore.EventWatchSendPending,
				TS:        now,
				WatchID:   cfg.watchID,
				WatchSend: sendState,
			},
			jobstore.Event{
				Kind:      jobstore.EventWatchSendDelivered,
				TS:        now,
				WatchID:   cfg.watchID,
				WatchSend: sendState,
			},
		)
	}
	registryEvents = append(registryEvents, watchClearedEvent(jm, cfg, "completed", cfg.accounting.Deliveries()))
	if err := jm.appendWatchRegistryEvents(registryEvents); err != nil {
		return watch.Result{}, err
	}
	jm.mu.Lock()
	jm.recordWatchEndedLocked(key, cfg, "completed")
	jm.mu.Unlock()

	if a.Send == nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{jm.watchNotificationFromWatch(cfg, key.Target, matchReason, jobProvenanceForWatch(jm, key.Target))})
		return result, nil
	}
	result = watchResultFromConfig(cfg, false)
	result.Watching = false
	result.Fired = true
	result.TerminalCatchup = true
	result.Status = string(status)
	result.Reason = terminalReason

	root := events.SessionEvent{SessionID: jm.sessionID, Provenance: jobProvenanceForWatch(jm, key.Target)}
	jm.mu.Lock()
	delivery := jm.watchSendSnapshot(cfg, key.Target, matchReason, root)
	delivery.allowAfterTerminalExpiry = true
	jm.rememberDetachedPendingLocked(cfg)
	jm.mu.Unlock()
	jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
	return result, nil
}

// WatchSendDiagnosticNotification builds a send-rail diagnostic (a drop, a
// failed persist, an eviction) that names the watch whose delivery failed.
// The watch id rides the display-only OriginWatchID field — never WatchID,
// which would subject the diagnostic to the orphan-tick drop once its watch
// detaches (see OriginWatchID's doc comment in jobs.go).
func WatchSendDiagnosticNotification(watchID, jobID, reason string) delivery.JobNotification {
	n := delivery.WatchNotification(jobID, reason)
	n.OriginWatchID = watchID
	return n
}

func (jm *Manager) watchNotificationFromWatch(cfg *watchConfig, jobID, reason string, root *provenance.Causal) delivery.JobNotification {
	return jm.watchNotificationWithDelivery(cfg, jobID, reason, root, "")
}

// watchNotificationWithDelivery is watchNotificationFromWatch with a delivery id
// on the notification's own lineage entry. A no-send condition fire carries
// one, so the runaway guard can count how many of this watch's fires an
// event descends from (conditionFireNotificationLocked).
func (jm *Manager) watchNotificationWithDelivery(cfg *watchConfig, jobID, reason string, root *provenance.Causal, deliveryID string) delivery.JobNotification {
	n := delivery.WatchNotification(jobID, reason)
	if cfg == nil {
		return n
	}
	// Keep the note raw until delivery renders the block, so notes and
	// excerpts escape ampersands exactly once.
	n.Note = cfg.note
	// The originating watch rides a display-only field, never WatchID: the
	// session drops a non-terminal WatchID-bearing entry whose timer key no
	// longer resolves, and a condition watch's key slot is not its id — so a
	// stamped fire or teardown would vanish as an orphaned tick.
	n.OriginWatchID = cfg.watchID
	visibleSessionID := cfg.receiverSessionID
	if visibleSessionID == "" {
		visibleSessionID = jm.sessionID
	}
	n.Provenance = provenance.WithWatch(root, cfg.watchID, cfg.generation, deliveryID, visibleSessionID, jobID)
	if cfg.receiverSessionID != "" {
		n.ReceiverSessionID = cfg.receiverSessionID
		n.ReceiverNotify = cfg.receiverNotify
		n.ReceiverHoldWake = cfg.receiverHoldWake
	}
	return n
}

func (jm *Manager) enqueueWatchNotifications(notifications []delivery.JobNotification) {
	_ = jm.EnqueueNotifications(jm.routeWatchNotifications(notifications))
}

// routeWatchNotifications delivers every watch notification addressed to
// another session and RETURNS the ones bound for this session's own rail,
// rather than queueing them. A caller that has more to say about the same
// event (armFinalizedJob, which also has the job's terminal status) can then
// queue the whole group with one wake; enqueueWatchNotifications is the
// nothing-else-to-add case.
func (jm *Manager) routeWatchNotifications(notifications []delivery.JobNotification) []delivery.JobNotification {
	if len(notifications) == 0 {
		return nil
	}
	jm.watchNotifyMu.Lock()
	defer jm.watchNotifyMu.Unlock()
	jm.mu.Lock()
	closing := jm.closing
	jm.mu.Unlock()
	if closing {
		return nil
	}
	var own []delivery.JobNotification
	type receiverGroup struct {
		sessionID string
		notify    func(delivery.JobNotification)
		hold      func() func()
		notices   []delivery.JobNotification
	}
	var receiverGroups []receiverGroup
	groupBySession := make(map[string]int)
	for _, n := range notifications {
		if n.ReceiverNotify != nil {
			if n.ReceiverHoldWake == nil {
				enqueue := n.ReceiverNotify
				n.ReceiverNotify = nil
				n.ReceiverHoldWake = nil
				enqueue(n)
				continue
			}
			group, ok := groupBySession[n.ReceiverSessionID]
			if !ok {
				group = len(receiverGroups)
				groupBySession[n.ReceiverSessionID] = group
				receiverGroups = append(receiverGroups, receiverGroup{
					sessionID: n.ReceiverSessionID,
					notify:    n.ReceiverNotify,
					hold:      n.ReceiverHoldWake,
				})
			}
			n.ReceiverNotify = nil
			n.ReceiverHoldWake = nil
			receiverGroups[group].notices = append(receiverGroups[group].notices, n)
			continue
		}
		if n.ReceiverSessionID != "" && n.ReceiverSessionID != jm.sessionID {
			continue
		}
		own = append(own, n)
	}
	for _, group := range receiverGroups {
		release := group.hold()
		func() {
			defer release()
			for _, n := range group.notices {
				group.notify(n)
			}
		}()
	}
	return own
}

func (jm *Manager) snapshotWatchSendFrames(deliveries []watchSendDelivery) []watchSendDelivery {
	for i := range deliveries {
		deliveries[i] = jm.snapshotWatchSendFrame(deliveries[i])
	}
	return deliveries
}

func (jm *Manager) snapshotWatchSendFrame(d watchSendDelivery) watchSendDelivery {
	if d.send == nil {
		return d
	}
	var watchID, note string
	if d.cfg != nil {
		watchID, note = d.cfg.watchID, d.cfg.note
	}
	ev := events.SessionEvent{Kind: d.eventKind, SessionID: jm.sessionID, Data: d.eventData}
	d.frame = watch.Frame(watchID, note, d.watchedIdentity, d.trigger, d.deliveryID, ev, d.triggerProvenance, d.hubObservation)
	d.frame += d.rosterPayload
	if notice := selfInfluenceNotice(d.selfInfluence, d.gradientDepth, d.truncated); notice != "" {
		d.frame = notice + "\n" + d.frame
	}
	if d.ownMessageHops > 0 {
		d.frame = delivery.OwnMessageNotice(d.ownMessageHops) + "\n" + d.frame
	}
	return d
}

// recordWatchSend persists a fired send as pending and returns its state.
// ok=false means the send was superseded or unresolvable (already handled).
// A persist failure after a durable prefix landed (persisted=true) still
// returns ok=true with the persisted state, so the journal and the runtime
// map can be reconciled against it instead of a ghost ok=false.
// Pure observation: no delivery, no Session calls (spec §3).
func (jm *Manager) recordWatchSend(d watchSendDelivery, terminalEvents ...[]jobstore.Event) (state jobstore.WatchSendState, cfg *watchConfig, ok bool, err error) {
	if d.cfg == nil || d.send == nil || !jm.isCurrentWatchSendDelivery(d) {
		return jobstore.WatchSendState{}, nil, false, nil
	}
	// A fire descending from a chain the runaway guard already stopped records
	// nothing and raises nothing: the stop's one diagnostic has been given. A
	// teardown end is exempt: it is the last frame its config ever sends, the
	// watch is deleted as soon as the end commits, so it cannot continue the
	// chain, and suppressing it makes endHubWatch report a persistence failure
	// that endHubWatchUntilPersisted then retries forever against a consumer
	// that has already exited.
	teardown := len(terminalEvents) != 0 && len(terminalEvents[0]) != 0
	chainFires := ownWatchFires(d.triggerProvenance, d.cfg.watchID)
	jm.mu.Lock()
	stopped := slices.ContainsFunc(chainFires, d.cfg.inStoppedRunawayChain)
	jm.mu.Unlock()
	if stopped && !teardown {
		return jobstore.WatchSendState{}, nil, false, nil
	}
	target, terr := ResolveWatchSendTarget(d.send.To, d.watchedIdentity)
	notificationJobID := ""
	if jobID, delegateID, ok := watch.FrameJob(d.eventData); ok {
		d.frame = watch.AppendFrameJobRead(d.frame, jobID)
		notificationJobID = jobID
		_ = delegateID
	}
	state = d.pendingState(target)
	state.NotificationJobID = notificationJobID
	// Coalescing (planWatchSendPending) unions the superseded pending's
	// provenance into the survivor and recomputes the self-influence depth on
	// the union — two below-threshold branches with disjoint delivered priors
	// can cross the runaway threshold only together. Everything downstream
	// (the fuse decision and any drop event) uses the PERSISTED coalesced
	// state so the recorded evidence carries the ancestry that tripped it.
	persistedState, persisted, perr := jm.persistPendingWatchSend(state, d, terminalEvents...)
	if perr != nil {
		if d.allowAfterTerminalExpiry && !persisted {
			jm.rememberUnpersistedTerminalPendingWatchSend(d.cfg, state)
		}
		if !persisted {
			return jobstore.WatchSendState{}, nil, false, perr
		}
		// The pending event (and any durable prefix of its co-generated
		// group) is already journaled and committed to the runtime map:
		// surface the persisted state with ok=true alongside the failure
		// instead of a ghost ok=false that hides the durable prefix.
		return persistedState, d.cfg, true, perr
	}
	if !persisted {
		return jobstore.WatchSendState{}, nil, false, nil
	}
	state = persistedState
	if terr != nil {
		return state, d.cfg, false, jm.dropWatchSend(state, d.cfg, terr.Error())
	}
	// The depth fuse still applies to a teardown: a frame that reaches it is
	// the runaway itself, and dropping it while still detaching the watch is
	// the documented end of this chain.
	if state.SelfInfluenceDepth >= runawaySelfInfluenceDepth {
		// The diagnostic carries the triggering lineage unchanged, so it is not
		// a fire, and the stopped chain's fires are remembered, so a turn it
		// causes stays in the stopped chain.
		jm.mu.Lock()
		d.cfg.rememberStoppedRunawayChain(chainFires)
		jm.mu.Unlock()
		return state, d.cfg, false, jm.dropWatchSendWithLineage(state, d.cfg, "runaway", d.triggerProvenance)
	}
	return state, d.cfg, true, nil
}

// recordWatchSendsAndKick is the observation-side half of watch delivery:
// persist every fired send, enqueue caller wake tokens, kick the owner. It
// never delivers (spec §3); the owner's loop drains and delivers on wake. With
// nothing recorded there is nothing to drain, so the owner is left undisturbed.
func (jm *Manager) recordWatchSendsAndKick(deliveries []watchSendDelivery) {
	_ = jm.recordWatchSendsAndKickErr(deliveries)
}

func (jm *Manager) recordWatchSendsAndKickErr(deliveries []watchSendDelivery) error {
	tokens, recorded, err := jm.recordWatchSends(deliveries)
	// A queued token wakes the owner by itself; a kick is what covers a
	// recorded send that queued nothing.
	if queued := jm.EnqueueNotifications(tokens); recorded && !queued {
		jm.Kick()
	}
	return err
}

// recordWatchSends is the durable half of recordWatchSendsAndKick: it persists
// every fired send and RETURNS the caller wake tokens rather than queueing
// them, so a caller with more to say about the same event can wake the owner
// once for all of it. recorded reports whether anything was persisted at all —
// with tokens empty, that is what still owes the owner a kick.
// The first error is returned after every send has been attempted.
func (jm *Manager) recordWatchSends(deliveries []watchSendDelivery) (tokens []delivery.JobNotification, recorded bool, err error) {
	if len(deliveries) == 0 {
		return nil, false, nil
	}
	deliveries = jm.snapshotWatchSendFrames(deliveries)
	for _, d := range deliveries {
		state, _, ok, recordErr := jm.recordWatchSend(d)
		if err == nil {
			err = recordErr
		}
		if !ok {
			continue // recordWatchSend already produced diagnostics/drops
		}
		// A stable enqueue whose verification fails still returns ok=true with
		// the persisted state: the pending frame is already journaled and
		// committed to the runtime map, so it owes the owner a wake like any
		// recorded send, or the frame stalls until unrelated activity. The error
		// is returned beside the token or kick below.
		recorded = true
		if state.Key.ResolvedSendTo == watch.Caller {
			tokens = append(tokens, delivery.WatchSendTokenNotification("", state))
		}
	}
	return tokens, recorded, err
}

func (d watchSendDelivery) pendingState(resolvedSendTo string) jobstore.WatchSendState {
	if d.deliveryID == "" {
		d.deliveryID = jobstore.NewWatchSendDeliveryID()
	}
	return jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			VisibleSessionID:        d.visibleSessionID,
			WatchID:                 d.cfg.watchID,
			WatchTarget:             d.watchTarget,
			ResolvedWatchedIdentity: d.watchedIdentity,
			ResolvedSendTo:          resolvedSendTo,
			WatchGeneration:         d.generation,
		},
		DeliveryID:               d.deliveryID,
		UpdateSeq:                d.updateSeq,
		TriggerIdentity:          d.watchedIdentity,
		TriggerReason:            d.trigger,
		Frame:                    d.frame,
		Provenance:               provenance.Clone(d.provenance),
		ReceiverSessionID:        d.cfg.receiverSessionID,
		ReceiverDelegateID:       d.cfg.receiverDelegateID,
		SourceDelegateID:         d.cfg.sourceDelegateID,
		SourceDelegateGeneration: d.cfg.sourceGeneration,
		StableReceiver:           d.cfg.stableReceiver,
		SelfInfluenceDepth:       d.fuseDepth,
		EndNotice:                d.endNotice,
	}
}

// jobFinishedEventData extracts the EventJobFinished payload off a session
// event's data, or ok=false for any other event kind.
func jobFinishedEventData(data events.EventData) (events.JobFinishedData, bool) {
	d, ok := data.(events.JobFinishedData)
	return d, ok
}

func (jm *Manager) deliverPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState, ensurePending bool) (bool, error) {
	if !jm.claimWatchSendDelivery(state.DeliveryID) {
		return false, nil
	}
	defer jm.releaseWatchSendDeliveryClaim(state.DeliveryID)
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return false, nil
	}
	if ensurePending {
		if err := jm.appendWatchSendPendingState(cfg, state); err != nil {
			jm.enqueueWatchNotifications([]delivery.JobNotification{
				WatchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+delivery.LimitWatchText(err.Error(), WatchReadErrorMaxChars)),
			})
			return false, err
		}
	}
	if state.StableReceiver {
		return jm.deliverStableWatchSend(cfg, state)
	}
	return false, jm.dropWatchSend(state, cfg, "retired loose watch receiver")
}

func (jm *Manager) dropWatchSend(state jobstore.WatchSendState, cfg *watchConfig, reason string) error {
	return jm.dropWatchSendWithLineage(state, cfg, reason, nil)
}

// dropWatchSendWithLineage is dropWatchSend whose diagnostic carries lineage.
func (jm *Manager) dropWatchSendWithLineage(state jobstore.WatchSendState, cfg *watchConfig, reason string, lineage *provenance.Causal) error {
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return nil
	}
	if state.StableReceiver && jm.watchTree != nil {
		jm.watchTree.ForgetWatchCause(watch.StableAttentionID(state))
	}
	dropped := state
	dropped.DiagnosticReason = delivery.LimitWatchText(reason, WatchReadErrorMaxChars)
	if err := jm.AppendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendDropped,
		TS:        jm.now(),
		WatchSend: &dropped,
	}}); err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			WatchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send dropped state failed: "+delivery.LimitWatchText(err.Error(), WatchReadErrorMaxChars)),
		})
		return err
	}
	jm.removePendingWatchSend(cfg, dropped.Key, dropped.UpdateSeq)
	jm.releaseStableWatchReceipt(dropped.DeliveryID)
	diagnostic := WatchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send failed: delivery_id="+state.DeliveryID+": "+dropped.DiagnosticReason)
	diagnostic.Provenance = provenance.Clone(lineage)
	jm.enqueueWatchNotifications([]delivery.JobNotification{diagnostic})
	return nil
}

func (jm *Manager) deliverStableWatchSend(cfg *watchConfig, state jobstore.WatchSendState) (bool, error) {
	tree := jm.watchTree
	if tree == nil {
		return false, errors.New("stable watch controller is unavailable")
	}
	receipt := jm.stableWatchReceipt(state.DeliveryID)
	acquiredReceipt := false
	if receipt == nil {
		var err error
		receipt, err = tree.AcquireWatch(state)
		if err != nil {
			return false, err
		}
		jm.rememberStableWatchReceipt(state.DeliveryID, receipt)
		acquiredReceipt = true
	}
	folded, err := jm.store.LoadWatchSends()
	if err != nil {
		return false, err
	}
	pending := folded.Pending[state.Key]
	if pending == nil || pending.DeliveryID != state.DeliveryID || pending.UpdateSeq != state.UpdateSeq {
		// A concurrent deliverer may have already settled this exact delivery
		// (its Delivered marker folds the old pending away). Stand down rather
		// than mistake a completed handoff for stale state, which the drain
		// path would escalate to exit 1 (#327). Reserve the hard error for
		// genuine staleness.
		if jm.watchSendDelivered(state.DeliveryID) {
			if acquiredReceipt {
				jm.releaseStableWatchReceipt(state.DeliveryID)
			}
			return false, nil
		}
		// A newer frame for the same key coalesced over this one while it was
		// being delivered, and carries its content forward: stand down. The
		// mark covers a replacement that has since settled (no pending frame
		// left); the newer durable frame covers the window between the
		// replacement's append and its runtime commit, which sets the mark.
		// Releasing the claim releases this frame's receipt once marked; a
		// commit that finds the claim already gone releases it itself.
		if jm.watchSendSuperseded(state.DeliveryID) || (pending != nil && pending.UpdateSeq > state.UpdateSeq) {
			return false, nil
		}
		return false, errors.New("stable watch delivery is not the durable pending head")
	}
	attentionID := watch.StableAttentionID(state)
	receiver, err := tree.ResolveWatchTarget(state.ReceiverSessionID, state.ReceiverDelegateID, attentionID)
	if err != nil {
		return false, err
	}
	// A frame that carries the hourly backstop notice renders content its
	// durable pending state does not hold. Persist the exact rendered frame
	// before the receiver sees it, so a restart between the transcript append
	// and the delivered marker replays the same content instead of rejecting
	// the receiver's row as conflicting. The same-seq pending event replaces
	// the frame in the fold without touching the runtime cursor.
	rendered := jm.renderWatchSendFrame(cfg, state)
	if rendered != state.Frame {
		noticed := state
		noticed.Frame = rendered
		if err := jm.AppendWatchSendEvents([]jobstore.Event{{
			Kind:      jobstore.EventWatchSendPending,
			TS:        jm.now(),
			WatchSend: &noticed,
		}}); err != nil {
			return false, err
		}
		// The durable pending state now names the rendered frame, so every
		// later attempt at this delivery must deliver that frame too: a retry
		// that re-persisted the original text would leave the durable pending
		// state conflicting with the row the receiver already holds.
		jm.rememberRenderedWatchSendFrame(cfg, noticed)
	}
	// The receiver's turn that consumes the frame adopts the frame's lineage.
	//
	// A frame already noted as unsettled has been durably taken by the
	// receiver on an earlier attempt, and only its settlement is outstanding.
	// That receiver may have resolved the attention and dropped the cause by
	// now, so registering it again would resurrect an exchange the receiver
	// already finished: a later turn would adopt the stale cause and count a
	// fresh watch event as deeper than it is, dropping it as runaway. The
	// retry path re-arms the attention and acknowledges the delivery; it
	// never needs the cause back.
	cause := state.Provenance
	if jm.hasUnsettledWatchSend(state.DeliveryID) {
		cause = nil
	}
	appendErr := receiver.Append(watch.NotificationContent(rendered), cause)
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		if appendErr != nil {
			// A frame the receiver took on an earlier attempt keeps its
			// receipt: releasing the claim hands it to the settlement retry
			// (releaseWatchSendDeliveryClaim). One never taken is done.
			if !jm.hasUnsettledWatchSend(state.DeliveryID) {
				jm.releaseStableWatchReceipt(state.DeliveryID)
			}
			return false, appendErr
		}
		if err := jm.armAcceptedStableWatchFrame(receiver, cfg, state, attentionID); err != nil {
			return false, err
		}
		if err := jm.settleWatchSendDelivered(cfg, state); err != nil {
			jm.rememberStableWatchSettlementRetry(cfg, state)
			return false, err
		}
		return false, nil
	}
	if appendErr != nil {
		return false, appendErr
	}
	if err := jm.armAcceptedStableWatchFrame(receiver, cfg, state, attentionID); err != nil {
		return false, err
	}
	if err := jm.settleWatchSendDelivered(cfg, state); err != nil {
		// While the frame stays pending, the next drain redelivers it. If a
		// replacement coalesces over it, it won't be, and the note sends it
		// to the settlement retry instead (storeWatchSendPendingRecord,
		// releaseWatchSendDeliveryClaim).
		jm.noteUnsettledWatchSend(cfg, state, false)
		return false, err
	}
	return true, nil
}

func (jm *Manager) hasUnsettledWatchSend(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Unsettled(deliveryID)
}

func (jm *Manager) noteUnsettledWatchSend(cfg *watchConfig, state jobstore.WatchSendState, unarmed bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.watchSends.NoteUnsettled(watch.Settlement[*watchConfig]{Config: cfg, State: state, Unarmed: unarmed})
}

// armAcceptedStableWatchFrame arms the attention of a frame the receiver has
// durably taken. A failed arm notes the frame like a failed acknowledgement:
// while it stays pending a redelivery re-arms it, and once a replacement
// coalesces over it the settlement retry arms and acknowledges it.
func (jm *Manager) armAcceptedStableWatchFrame(receiver watch.FrameTarget, cfg *watchConfig, state jobstore.WatchSendState, attentionID string) error {
	err := jm.armStableWatchFrame(receiver, attentionID)
	if err != nil {
		jm.noteUnsettledWatchSend(cfg, state, true)
	}
	return err
}

// armStableWatchFrame arms a stable watch frame's attention on its receiver,
// failing as stableWatchArmFailure says when a test sets it.
func (jm *Manager) armStableWatchFrame(receiver watch.FrameTarget, attentionID string) error {
	if jm.stableWatchArmFailure != nil {
		if err := jm.stableWatchArmFailure(attentionID); err != nil {
			return err
		}
	}
	return receiver.Arm()
}

// renderWatchSendFrame is the frame text cfg's pending state delivers to a
// stable receiver: the frame, led by the hourly backstop notice when this frame
// carries it.
func (jm *Manager) renderWatchSendFrame(cfg *watchConfig, state jobstore.WatchSendState) string {
	if fires := jm.watchSendBackstopFires(cfg, state); fires > 0 {
		notice := delivery.WatchBackstopNotice(cfg.watchID, fires) + "\n"
		// A frame already led by this watch's notice was rendered by an
		// earlier attempt, and its rendered text is what is durable: leading
		// it again would deliver the notice twice.
		if strings.HasPrefix(state.Frame, notice) {
			return state.Frame
		}
		return notice + state.Frame
	}
	return state.Frame
}

// rememberRenderedWatchSendFrame replaces the runtime pending state of a frame
// whose delivered content differs from the text its pending event carried, so
// a retry of the same delivery reuses the rendered frame instead of the
// original. The frame's identity — delivery id and update sequence — is the
// pending state's, and a pending state that has since moved on is left alone.
func (jm *Manager) rememberRenderedWatchSendFrame(cfg *watchConfig, rendered jobstore.WatchSendState) {
	if cfg == nil {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	current := cfg.pending[rendered.Key]
	if current == nil || current.DeliveryID != rendered.DeliveryID || current.UpdateSeq != rendered.UpdateSeq {
		return
	}
	pending := rendered
	cfg.pending[rendered.Key] = &pending
}

func (jm *Manager) isCurrentPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.isCurrentPendingWatchSendLocked(cfg, state)
}

func (jm *Manager) isCurrentPendingWatchSendLocked(cfg *watchConfig, state jobstore.WatchSendState) bool {
	terminalFlush := cfg != nil && jm.watches.IsDetached(cfg)
	if cfg == nil || jm.closing || (cfg.rejectingDelivery && !terminalFlush) {
		return false
	}
	pending := cfg.pending[state.Key]
	if pending == nil || pending.UpdateSeq != state.UpdateSeq || pending.DeliveryID != state.DeliveryID {
		return false
	}
	if terminalFlush {
		return true
	}
	key := watchKey{VisibleSessionID: state.Key.VisibleSessionID, Target: state.Key.WatchTarget, SendTo: cfg.sendTo(), ReceiverSessionID: cfg.receiverSessionID, ReceiverDelegateID: cfg.receiverDelegateID}
	return jm.watches.Get(key) == cfg
}

func (cfg *watchConfig) sendTo() string {
	if cfg == nil || cfg.send == nil {
		return ""
	}
	return cfg.send.To
}

func (jm *Manager) rememberUnpersistedTerminalPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if cfg == nil || cfg.rejectingDelivery || jm.closing {
		return
	}
	if cfg.pending == nil {
		cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
	}
	if cfg.pending[state.Key] == nil {
		cfg.pendingOrder = append(cfg.pendingOrder, state.Key)
	}
	now := jm.now()
	if state.CreatedAt.IsZero() {
		state.CreatedAt = now
	}
	state.UpdatedAt = now
	pending := state
	cfg.pending[state.Key] = &pending
	jm.rememberDetachedPendingLocked(cfg)
}

func (jm *Manager) isCurrentWatchSendDelivery(d watchSendDelivery) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.isCurrentWatchSendDeliveryLocked(d)
}

func (jm *Manager) isCurrentWatchSendDeliveryLocked(d watchSendDelivery) bool {
	if d.cfg == nil || d.cfg.generation != d.generation || (d.cfg.rejectingDelivery && !d.allowAfterTerminalExpiry) || jm.closing {
		return false
	}
	if d.allowAfterTerminalExpiry {
		return jm.watches.IsDetached(d.cfg)
	}
	return jm.watches.Get(d.key) == d.cfg
}

func (jm *Manager) persistPendingWatchSend(state jobstore.WatchSendState, d watchSendDelivery, terminalEvents ...[]jobstore.Event) (jobstore.WatchSendState, bool, error) {
	releasePersistence := jm.beginWatchPersistence()
	defer releasePersistence()

	record := jm.planWatchSendPending(state, d)
	// A plan that pruned a superseded frame's fire holds that frame's delivery
	// claim until this frame is published, so no drain delivers a frame the
	// fuse can no longer see. Release it on every exit: the success path below
	// commits the replacement first, and every error return leaves the frame
	// where it was.
	defer jm.releaseWatchSendReservation(record)
	if record.cfg == nil {
		return state, false, nil
	}
	var teardownEvents []jobstore.Event
	if len(terminalEvents) != 0 {
		teardownEvents = terminalEvents[0]
	}
	enqueueReceipt, err := jm.beginStableWatchEnqueue(record.State)
	if err != nil {
		return state, false, err
	}
	enqueueCompleted := false
	defer func() {
		if enqueueReceipt != nil && !enqueueCompleted {
			jm.observeWatchReceiptBoundary()
			enqueueReceipt.Abort()
		}
	}()
	// Persist the pending event and any cap-overflow eviction terminal events
	// as one group: AppendBatch writes them with a single fsync and rolls the
	// whole group back on failure (all-or-nothing). A lone pending event stays
	// on the appendEvent seam inside appendWatchSendEvents.
	if err := jm.AppendWatchSendEvents(record.Events(teardownEvents)); err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			WatchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+delivery.LimitWatchText(err.Error(), WatchReadErrorMaxChars)),
		})
		return state, false, err
	}
	// The eviction events landed with the pending event above: drop the
	// evicted keys from the runtime map (releasing their receipts) first, so
	// no drain woken during verification finds a frame that is no longer
	// durably pending.
	var evictionSnapshots []watchSendTerminalSnapshot
	if len(record.Evictions) != 0 {
		evictionSnapshots = []watchSendTerminalSnapshot{{cfg: record.cfg, events: record.Evictions}}
	}
	jm.removeWatchSendTerminalSnapshots(evictionSnapshots)
	// Promote the receipt and check the refold before the runtime map
	// publishes the frame to drains: a drain that delivers it at once then
	// reuses that receipt, and its Delivered marker can't fail the refold.
	completed, verr := jm.verifyStableWatchEnqueue(enqueueReceipt, record.State)
	enqueueCompleted = completed
	jm.commitWatchSendPendingRecord(record, d.allowAfterTerminalExpiry)
	for _, event := range record.Evictions {
		evicted := event.WatchSend
		diagnostic := WatchSendDiagnosticNotification(evicted.Key.WatchID, evicted.Key.ResolvedWatchedIdentity, "watch send evicted: "+evicted.TriggerIdentity)
		jm.enqueueWatchNotifications([]delivery.JobNotification{diagnostic})
	}
	return record.State, true, verr
}

// verifyStableWatchEnqueue completes an admitted stable enqueue and checks the
// persisted pending frame survives a durable refold. Callers run it before
// committing the frame to the runtime map, so no drain sees the frame before
// its receipt is promoted and remembered. completed reports whether
// promotion consumed the receipt: the caller must still skip the
// deferred abort when a later refold check fails. A nil receipt is a
// non-stable send: nothing to verify.
func (jm *Manager) verifyStableWatchEnqueue(enqueueReceipt watch.Reservation, persisted jobstore.WatchSendState) (completed bool, err error) {
	if enqueueReceipt == nil {
		return false, nil
	}
	jm.observeWatchReceiptBoundary()
	deliveryReceipt, err := enqueueReceipt.Promote()
	if err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			WatchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+delivery.LimitWatchText(err.Error(), WatchReadErrorMaxChars)),
		})
		return false, err
	}
	jm.rememberStableWatchReceipt(persisted.DeliveryID, deliveryReceipt)
	folded, err := jm.store.LoadWatchSends()
	if err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			WatchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+delivery.LimitWatchText(err.Error(), WatchReadErrorMaxChars)),
		})
		return true, err
	}
	pending := folded.Pending[persisted.Key]
	if pending == nil || pending.DeliveryID != persisted.DeliveryID || pending.UpdateSeq != persisted.UpdateSeq {
		verr := errors.New("stable watch pending frame did not survive durable refold")
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			WatchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+delivery.LimitWatchText(verr.Error(), WatchReadErrorMaxChars)),
		})
		return true, verr
	}
	return true, nil
}

func (jm *Manager) beginWatchPersistence() func() {
	for {
		jm.watchPersistMu.Lock()
		if jm.watchPersistDone == nil {
			done := make(chan struct{})
			jm.watchPersistDone = done
			jm.watchPersistMu.Unlock()
			return func() {
				jm.watchPersistMu.Lock()
				jm.watchPersistDone = nil
				close(done)
				jm.watchPersistMu.Unlock()
			}
		}
		done := jm.watchPersistDone
		jm.watchPersistMu.Unlock()
		<-done
	}
}

func (jm *Manager) beginStableWatchEnqueue(state jobstore.WatchSendState) (watch.Reservation, error) {
	if !state.StableReceiver {
		return nil, nil
	}
	if jm.watchTree == nil {
		return nil, errors.New("stable watch controller is unavailable")
	}
	jm.observeWatchReceiptBoundary()
	return jm.watchTree.ReserveWatch(state)
}

type watchSendPendingRecord struct {
	cfg *watchConfig
	watch.PendingPlan
}

func (jm *Manager) planWatchSendPending(state jobstore.WatchSendState, d watchSendDelivery) watchSendPendingRecord {
	now := jm.now()
	jm.mu.Lock()
	defer jm.mu.Unlock()

	if !jm.isCurrentWatchSendDeliveryLocked(d) {
		return watchSendPendingRecord{}
	}
	cfg := d.cfg
	var rosterRevision *uint64
	if d.watchTarget == hubRosterWatchKey {
		rosterRevision = &d.rosterRevision
	}
	plan, ok := jm.watchSends.PlanPending(watch.PendingQueue{
		WatchID: cfg.watchID,
		Frames:  cfg.pending,
		Order:   cfg.pendingOrder,
		Settled: cfg.settledUpdateSeq,
		Limit:   defaultWatchSendPendingCap,
	}, state, rosterRevision, now)
	if !ok {
		return watchSendPendingRecord{}
	}
	return watchSendPendingRecord{cfg: cfg, PendingPlan: plan}
}

// commitWatchSendPendingRecord installs record's frame as its key's pending
// frame. A frame it replaces under coalescing had its own delivery id, which
// nothing will deliver, drop or settle again, so the replaced frame's receipt
// is released here; otherwise it would fence the receiver's stop until the
// close budget ran out.
func (jm *Manager) commitWatchSendPendingRecord(record watchSendPendingRecord, detached bool) {
	if release := jm.storeWatchSendPendingRecord(record, detached); release != "" {
		jm.releaseStableWatchReceipt(release)
	}
}

// releaseWatchSendReservation releases the delivery claim planWatchSendPending
// took on a superseded frame whose fire it pruned. It runs once per plan, on
// every exit of the persist that owns the record, and is a no-op for a plan
// that reserved nothing.
//
// The commit sees the reservation as the replaced frame's claim, so it leaves
// that frame's condition marker in place; the marker names a delivery that can
// still settle only while a hold exists. With the claim gone, the marker goes
// with it unless some other hold still owes the frame a settle.
func (jm *Manager) releaseWatchSendReservation(record watchSendPendingRecord) {
	if record.ReservedDelivery == "" {
		return
	}
	jm.releaseWatchSendDeliveryClaim(record.ReservedDelivery)
	jm.mu.Lock()
	if !jm.conditionFrameCanSettleLocked(record.cfg, record.ReservedDelivery) {
		record.cfg.accounting.DiscardFrame(record.ReservedDelivery)
	}
	jm.mu.Unlock()
}

// storeWatchSendPendingRecord installs record's frame as its key's pending
// frame and returns the delivery id of the replaced frame whose receipt the
// caller releases, or "" when there is none to release now. A replaced frame
// a deliverer holds the claim on is marked superseded under the same hold that
// publishes its replacement, so that deliverer sees the mark however soon the
// replacement settles; its receipt goes with the claim
// (releaseWatchSendDeliveryClaim). An unclaimed replaced frame the receiver
// took without an acknowledgement goes to the settlement retry, which keeps
// its receipt; the persist caller's wake of the owner runs it
// (recordWatchSendsAndKick).
func (jm *Manager) storeWatchSendPendingRecord(record watchSendPendingRecord, detached bool) (release string) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if record.cfg == nil {
		return ""
	}
	cfg := record.cfg
	if cfg.pending == nil {
		cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
	}
	persisted := record.State
	current := cfg.pending[persisted.Key]
	if current != nil && current.UpdateSeq > persisted.UpdateSeq {
		return ""
	}
	if current == nil {
		cfg.pendingOrder = append(cfg.pendingOrder, persisted.Key)
	} else if replaced := current.DeliveryID; replaced != "" && replaced != persisted.DeliveryID {
		count, releaseReceipt := jm.watchSends.ReplacePending(replaced)
		if count {
			jm.countWatchDeliveryLocked(cfg)
			jm.settleConditionFrameLocked(cfg, replaced)
		}
		if releaseReceipt {
			release = replaced
		}
	}
	cfg.pending[persisted.Key] = &persisted
	// The frame this one replaced can no longer settle as itself, so its
	// condition marker goes unless a delivery claim or the settlement retry
	// still owes it a settle.
	if current != nil && current.DeliveryID != persisted.DeliveryID && !jm.conditionFrameCanSettleLocked(cfg, current.DeliveryID) {
		cfg.accounting.DiscardFrame(current.DeliveryID)
	}
	if detached || cfg.rejectingDelivery || jm.closing {
		jm.rememberDetachedPendingLocked(cfg)
	}
	return release
}

func (jm *Manager) removePendingWatchSend(cfg *watchConfig, key jobstore.WatchSendKey, updateSeq uint64) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	removePendingWatchSendLocked(cfg, key, updateSeq)
	jm.forgetTerminalFlushIfEmptyLocked(cfg)
}

func (jm *Manager) RemoveRuntimePendingWatchSend(state jobstore.WatchSendState) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := jm.watchConfigForKeyLocked(state.Key)
	if cfg == nil {
		return
	}
	removePendingWatchSendLocked(cfg, state.Key, state.UpdateSeq)
	jm.forgetTerminalFlushIfEmptyLocked(cfg)
}

func removePendingWatchSendLocked(cfg *watchConfig, key jobstore.WatchSendKey, updateSeq uint64) {
	if cfg == nil {
		return
	}
	settleWatchSendLocked(cfg, key, updateSeq)
	if cfg.pending == nil {
		return
	}
	pending, ok := cfg.pending[key]
	if !ok || updateSeq < pending.UpdateSeq {
		return
	}
	deletePendingWatchSendKeyLocked(cfg, key)
}

func deletePendingWatchSendKeyLocked(cfg *watchConfig, key jobstore.WatchSendKey) {
	if cfg == nil || cfg.pending == nil {
		return
	}
	delete(cfg.pending, key)
	for i, orderedKey := range cfg.pendingOrder {
		if orderedKey != key {
			continue
		}
		copy(cfg.pendingOrder[i:], cfg.pendingOrder[i+1:])
		cfg.pendingOrder = cfg.pendingOrder[:len(cfg.pendingOrder)-1]
		return
	}
}

func settleWatchSendLocked(cfg *watchConfig, key jobstore.WatchSendKey, updateSeq uint64) {
	if cfg.settledUpdateSeq == nil {
		cfg.settledUpdateSeq = make(map[jobstore.WatchSendKey]uint64)
	}
	if _, ok := cfg.settledUpdateSeq[key]; !ok {
		cfg.settledOrder = append(cfg.settledOrder, key)
	}
	if updateSeq > cfg.settledUpdateSeq[key] {
		cfg.settledUpdateSeq[key] = updateSeq
	}
	for len(cfg.settledOrder) > defaultWatchSendPendingCap {
		oldest := cfg.settledOrder[0]
		copy(cfg.settledOrder, cfg.settledOrder[1:])
		cfg.settledOrder = cfg.settledOrder[:len(cfg.settledOrder)-1]
		delete(cfg.settledUpdateSeq, oldest)
	}
}

func (jm *Manager) forgetTerminalFlushIfEmptyLocked(cfg *watchConfig) {
	if cfg == nil || cfg.terminalDeliveryPending || len(cfg.pending) != 0 {
		return
	}
	jm.watches.UnmarkDetached(cfg)
}

func (jm *Manager) rememberDetachedPendingLocked(cfg *watchConfig) {
	if cfg == nil {
		return
	}
	jm.watches.MarkDetached(cfg)
}

type watchSendTerminalSnapshot struct {
	cfg    *watchConfig
	events []jobstore.Event
}

type watchConfigTerminalSnapshot struct {
	key      watchKey
	cfg      *watchConfig
	terminal watchSendTerminalSnapshot
	// endReason, when set, is recorded to the watch history ring as the config is
	// detached from the active set (cleared / replaced / auto_removed_terminal). Left empty by
	// snapshot callers that are not removing an active watch.
	endReason  string
	deliveries int
}

func terminalSnapshots(targets []watchConfigTerminalSnapshot) []watchSendTerminalSnapshot {
	out := make([]watchSendTerminalSnapshot, 0, len(targets))
	for _, target := range targets {
		out = append(out, target.terminal)
	}
	return out
}

func markWatchConfigSnapshotsRejectingLocked(targets []watchConfigTerminalSnapshot) {
	for _, target := range targets {
		if target.cfg != nil {
			target.cfg.rejectingDelivery = true
		}
	}
}

func (jm *Manager) rollbackWatchConfigSnapshotsRejecting(targets []watchConfigTerminalSnapshot) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	rollbackWatchConfigSnapshotsRejectingLocked(jm, targets)
}

func rollbackWatchConfigSnapshotsRejectingLocked(jm *Manager, targets []watchConfigTerminalSnapshot) {
	for _, target := range targets {
		if target.cfg != nil && jm.watches.Get(target.key) == target.cfg {
			target.cfg.rejectingDelivery = false
		}
	}
}

// watchTeardown is the set of configs a teardown freezes while its end is
// persisted: the live watches being ended and the detached configs whose
// pending frames are being dropped. Each site keeps its own persist call and
// failure policy; the mark and the rollback are what they share.
type watchTeardown struct {
	targets      []watchConfigTerminalSnapshot
	detachedCfgs []*watchConfig
}

// markRejectingLocked freezes delivery on every config in the teardown. The
// caller holds jm.mu.
func (t watchTeardown) markRejectingLocked() {
	markWatchConfigSnapshotsRejectingLocked(t.targets)
	markWatchConfigsRejectingLocked(t.detachedCfgs)
}

// rollbackLocked re-enables delivery on the configs that are still where the
// teardown found them. The caller holds jm.mu.
func (t watchTeardown) rollbackLocked(jm *Manager) {
	rollbackWatchConfigSnapshotsRejectingLocked(jm, t.targets)
	rollbackWatchConfigsRejectingLocked(jm, t.detachedCfgs)
}

func (t watchTeardown) rollback(jm *Manager) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	t.rollbackLocked(jm)
}

func (jm *Manager) closeWatchConfigSnapshots(targets []watchConfigTerminalSnapshot) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, target := range targets {
		closeWatchConfig(target.cfg)
	}
}

func (jm *Manager) detachWatchConfigSnapshots(targets []watchConfigTerminalSnapshot) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, target := range targets {
		jm.detachWatchConfigSnapshotLocked(target)
	}
}

// detachWatchConfigSnapshotLocked removes one target's config from the live set
// and reports whether THIS call was the one that removed it. False means the key
// no longer held that config — a concurrent teardown already took it, and owns
// whatever happens to it next. The caller must hold jm.mu.
func (jm *Manager) detachWatchConfigSnapshotLocked(target watchConfigTerminalSnapshot) bool {
	if target.cfg == nil || jm.watches.Get(target.key) != target.cfg {
		return false
	}
	if target.endReason != "" {
		jm.recordWatchEndedLocked(target.key, target.cfg, target.endReason)
	}
	closeWatchConfig(target.cfg)
	jm.watches.Remove(target.key)
	jm.endTimerHoldLocked(target.cfg)
	return true
}

func watchSendTerminalSnapshotsLocked(cfg *watchConfig, kind jobstore.EventKind, reason string, now time.Time) watchSendTerminalSnapshot {
	snapshot := watchSendTerminalSnapshot{cfg: cfg}
	if cfg == nil || len(cfg.pending) == 0 {
		return snapshot
	}
	snapshot.events = make([]jobstore.Event, 0, len(cfg.pending))
	for _, key := range cfg.pendingOrder {
		state := cfg.pending[key]
		if state == nil {
			continue
		}
		terminal := *state
		terminal.DiagnosticReason = reason
		snapshot.events = append(snapshot.events, jobstore.Event{
			Kind:      kind,
			TS:        now,
			WatchSend: &terminal,
		})
	}
	return snapshot
}

func (jm *Manager) detachedWatchSendTerminalSnapshotsLocked(key watchKey, kind jobstore.EventKind, reason string, now time.Time) ([]*watchConfig, []watchSendTerminalSnapshot) {
	var cfgs []*watchConfig
	var snapshots []watchSendTerminalSnapshot
	for cfg := range jm.watches.Detached() {
		if !watchConfigMatchesWatchKey(cfg, key) {
			continue
		}
		snapshot := watchSendTerminalSnapshotMatchingKeyLocked(cfg, key, kind, reason, now)
		if len(snapshot.events) != 0 {
			cfgs = append(cfgs, cfg)
			snapshots = append(snapshots, snapshot)
			continue
		}
		if watchConfigSendToMatchesWatchKey(cfg, key) {
			cfgs = append(cfgs, cfg)
		}
	}
	return cfgs, snapshots
}

func (jm *Manager) detachedWatchSendTerminalSnapshotsByWatchIDLocked(watchID string, kind jobstore.EventKind, reason string, now time.Time, allow func(*watchConfig) bool) ([]*watchConfig, []watchSendTerminalSnapshot, bool) {
	if watchID == "" {
		return nil, nil, false
	}
	var cfgs []*watchConfig
	var snapshots []watchSendTerminalSnapshot
	hidden := false
	for cfg := range jm.watches.Detached() {
		if cfg == nil || cfg.watchID != watchID {
			continue
		}
		if allow != nil && !allow(cfg) {
			hidden = true
			continue
		}
		snapshot := watchSendTerminalSnapshotsLocked(cfg, kind, reason, now)
		cfgs = append(cfgs, cfg)
		if len(snapshot.events) != 0 {
			snapshots = append(snapshots, snapshot)
		}
	}
	return cfgs, snapshots, hidden
}

func watchSendTerminalSnapshotMatchingKeyLocked(cfg *watchConfig, key watchKey, kind jobstore.EventKind, reason string, now time.Time) watchSendTerminalSnapshot {
	snapshot := watchSendTerminalSnapshot{cfg: cfg}
	if cfg == nil || len(cfg.pending) == 0 {
		return snapshot
	}
	for _, pendingKey := range cfg.pendingOrder {
		if !watchSendKeyMatchesWatchKey(pendingKey, key) {
			continue
		}
		state := cfg.pending[pendingKey]
		if state == nil {
			continue
		}
		terminal := *state
		terminal.DiagnosticReason = reason
		snapshot.events = append(snapshot.events, jobstore.Event{
			Kind:      kind,
			TS:        now,
			WatchSend: &terminal,
		})
	}
	return snapshot
}

func watchSendKeyMatchesWatchKey(pending jobstore.WatchSendKey, key watchKey) bool {
	// A durable send key carries no slot, and only send-rail configs reach
	// here, so a timer key never matches a pending send.
	if key.Slot != "" {
		return false
	}
	if pending.VisibleSessionID != key.VisibleSessionID || pending.WatchTarget != key.Target {
		return false
	}
	if key.SendTo == "" || pending.ResolvedSendTo == key.SendTo {
		return true
	}
	return key.SendTo == watch.Watched &&
		pending.ResolvedWatchedIdentity != "" &&
		pending.ResolvedSendTo == pending.ResolvedWatchedIdentity
}

func watchConfigMatchesWatchKey(cfg *watchConfig, key watchKey) bool {
	if cfg == nil || cfg.target != key.Target {
		return false
	}
	if cfg.slot != key.Slot {
		return false
	}
	if !watchConfigReceiverMatchesWatchKey(cfg, key) {
		return false
	}
	if key.SendTo == "" {
		return true
	}
	if key.SendTo == watch.Watched {
		return true
	}
	return watchConfigSendToMatchesWatchKey(cfg, key)
}

func watchConfigSendToMatchesWatchKey(cfg *watchConfig, key watchKey) bool {
	if !watchConfigReceiverMatchesWatchKey(cfg, key) {
		return false
	}
	if key.SendTo == "" {
		return true
	}
	return cfg.send != nil && cfg.send.To == key.SendTo
}

func watchConfigReceiverMatchesWatchKey(cfg *watchConfig, key watchKey) bool {
	if cfg == nil {
		return false
	}
	if key.ReceiverSessionID == "" && key.ReceiverDelegateID == "" {
		return true
	}
	return cfg.receiverSessionID == key.ReceiverSessionID &&
		cfg.receiverDelegateID == key.ReceiverDelegateID
}

func markWatchConfigsRejectingLocked(cfgs []*watchConfig) {
	for _, cfg := range cfgs {
		if cfg != nil {
			cfg.rejectingDelivery = true
		}
	}
}

func (jm *Manager) rollbackWatchConfigsRejecting(cfgs []*watchConfig) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	rollbackWatchConfigsRejectingLocked(jm, cfgs)
}

func rollbackWatchConfigsRejectingLocked(jm *Manager, cfgs []*watchConfig) {
	for _, cfg := range cfgs {
		if cfg != nil && jm.watches.IsDetached(cfg) {
			cfg.rejectingDelivery = false
		}
	}
}

func (jm *Manager) forgetDetachedWatchSendConfigsIfEmpty(cfgs []*watchConfig) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, cfg := range cfgs {
		jm.forgetTerminalFlushIfEmptyLocked(cfg)
	}
}

func (jm *Manager) appendWatchSendTerminalSnapshots(snapshots []watchSendTerminalSnapshot) ([]watchSendTerminalSnapshot, error) {
	applied := make([]watchSendTerminalSnapshot, 0, len(snapshots))
	for _, snapshot := range snapshots {
		appliedSnapshot := watchSendTerminalSnapshot{cfg: snapshot.cfg}
		for _, event := range snapshot.events {
			if err := jm.appendEvent(event); err != nil {
				if len(appliedSnapshot.events) != 0 {
					applied = append(applied, appliedSnapshot)
				}
				return applied, err
			}
			appliedSnapshot.events = append(appliedSnapshot.events, event)
		}
		if len(appliedSnapshot.events) != 0 {
			applied = append(applied, appliedSnapshot)
		}
	}
	return applied, nil
}

func (jm *Manager) removeWatchSendTerminalSnapshots(snapshots []watchSendTerminalSnapshot) {
	jm.mu.Lock()
	var receiptIDs []string
	for _, snapshot := range snapshots {
		for _, event := range snapshot.events {
			if event.WatchSend == nil {
				continue
			}
			receiptIDs = append(receiptIDs, event.WatchSend.DeliveryID)
			removePendingWatchSendLocked(snapshot.cfg, event.WatchSend.Key, event.WatchSend.UpdateSeq)
		}
		jm.forgetTerminalFlushIfEmptyLocked(snapshot.cfg)
	}
	jm.mu.Unlock()
	for _, deliveryID := range receiptIDs {
		jm.releaseStableWatchReceipt(deliveryID)
	}
}

func (jm *Manager) AppendWatchSendEvents(events []jobstore.Event) error {
	if len(events) == 0 {
		return nil
	}
	// Batch multi-event groups through AppendBatch: one fsync, all-or-nothing,
	// so a co-generated group either lands together or rolls back together.
	// Single-event appends stay on the appendEvent seam — one fsync either way,
	// and fault-injection harnesses stubbing only appendEvent keep intercepting
	// settle/drop/pending writes (same shape as appendJobEvents).
	if len(events) > 1 {
		if err := jm.appendEvents(events); err != nil {
			return err
		}
		jm.noteAcceptedWatchEvents(events)
		return nil
	}
	if err := jm.appendEvent(events[0]); err != nil {
		return err
	}
	jm.noteAcceptedWatchEvents(events)
	return nil
}

func (jm *Manager) appendWatchSendPendingState(cfg *watchConfig, state jobstore.WatchSendState) error {
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return nil
	}
	pending := state
	return jm.AppendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendPending,
		TS:        jm.now(),
		WatchSend: &pending,
	}})
}

// PendingWatchSendDelivery pairs a pending durable state snapshot with its
// internal watch registration.
type PendingWatchSendDelivery struct {
	cfg   *watchConfig
	State jobstore.WatchSendState
}

// drainWatchSends routes observer sends through the bound tree. childSessionID
// only suppresses caller tokens when a parent scans a child store.
func (jm *Manager) DrainWatchSends(childSessionID string) (WatchSendDrainResult, error) {
	var result WatchSendDrainResult
	var errs []error
	retrySettled, err := jm.retryStableWatchSettlements()
	if err != nil {
		return result, err
	}
	if !retrySettled {
		return result, nil
	}
	for _, pending := range jm.PendingWatchSendDeliveries() {
		target := pending.State.Key.ResolvedSendTo
		if target == watch.Caller {
			// Caller sends render on the OWNING session's own rail. Tokens are
			// enqueued at observation time; this re-token covers restored /
			// crash-recovered pendings. Duplicates are harmless (render-by-key +
			// batch dedupe). A mid-level owner's caller frame renders in the mid's
			// OWN drive turn (spec §3 mid-owner caller sends): the parent drives
			// the mid on the pending-watch-send signal, and the mid renders here
			// against its own rail (childSessionID == "" from the mid's view). The
			// v2 child-iteration re-route — re-tokening a child's caller pending
			// onto the PARENT's rail with ChildSessionID set — is deleted; the
			// drive signal replaces it, so only the owning session enqueues its
			// own caller token.
			if jm.enqueue != nil && childSessionID == "" {
				jm.enqueue(delivery.WatchSendTokenNotification("", pending.State))
			}
			continue
		}
		delivered, err := jm.deliverPendingWatchSend(pending.cfg, pending.State, true)
		result.ObserverHandoff = result.ObserverHandoff || delivered
		if err != nil {
			errs = append(errs, err)
		}
	}
	return result, errors.Join(errs...)
}

func (jm *Manager) PendingWatchSendDeliveries() []PendingWatchSendDelivery {
	jm.mu.Lock()

	var all []PendingWatchSendDelivery
	seen := make(map[*watchConfig]bool)
	collect := func(cfg *watchConfig) {
		if cfg == nil || seen[cfg] {
			return
		}
		seen[cfg] = true
		for _, key := range cfg.pendingOrder {
			state := cfg.pending[key]
			if state == nil {
				continue
			}
			copied := *state
			all = append(all, PendingWatchSendDelivery{cfg: cfg, State: copied})
		}
	}
	for cfg := range jm.watches.Values() {
		collect(cfg)
	}
	for cfg := range jm.watches.Detached() {
		collect(cfg)
	}
	jm.mu.Unlock()

	return all
}

func (jm *Manager) Kick() {
	if jm.wake != nil {
		jm.wake()
	}
}

// hasLiveUnfiredWatchOnTarget reports whether any ARMED watch that has not yet
// matched its condition targets jobID. Progress ticks and teardown notices are
// deliberately not condition fires: they say the watcher is alive, not that
// the model's requested condition occurred. The undisposed-background-job
// announcement reads this directly rather than inferring "watched" from watch
// frames in the notification queue: on a long progress interval the queue is
// empty between frames, and inferring from it would re-announce — and eventually
// kill — a job the model explicitly said it was waiting on. A cleared watch
// leaves this map, so the job counts as undisposed again.
func (jm *Manager) HasLiveUnfiredWatchOnTarget(jobID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for key, cfg := range jm.watches.All() {
		if key.Target == jobID && cfg.accounting.Matches() == 0 {
			return true
		}
	}
	return false
}

// hasPendingWatchSends reports whether any live or terminal-flush watch config
// holds undelivered pending sends. Drain-loop tails use it to decide whether a
// wake needs a drain pass.
func (jm *Manager) HasPendingWatchSends() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if jm.watchSends.HasPendingRetries() {
		return true
	}
	for cfg := range jm.watches.Values() {
		if len(cfg.pendingOrder) > 0 {
			return true
		}
	}
	for cfg := range jm.watches.Detached() {
		if len(cfg.pendingOrder) > 0 {
			return true
		}
	}
	return false
}

func ResolveWatchSendTarget(target, watchedJobID string) (string, error) {
	if target != watch.Watched {
		return target, nil
	}
	// New watch configurations reject the watched alias. Keep resolution here
	// so historical pending sends can still be folded, drained, or cleared.
	if watchedJobID == "" || watch.IsSessionTarget(watchedJobID) {
		return "", errors.New("watched_unresolved")
	}
	return watchedJobID, nil
}

func (jm *Manager) observeWatchReceiptBoundary() {
	if jm.watchReceiptBoundary != nil {
		jm.watchReceiptBoundary()
	}
}

func (jm *Manager) rememberStableWatchReceipt(deliveryID string, receipt watch.Receipt) {
	if receipt == nil {
		return
	}
	jm.mu.Lock()
	jm.watchSends.RememberReceipt(deliveryID, receipt)
	jm.mu.Unlock()
}

func (jm *Manager) stableWatchReceipt(deliveryID string) watch.Receipt {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Receipt(deliveryID)
}

func (jm *Manager) releaseStableWatchReceipt(deliveryID string) {
	jm.mu.Lock()
	receipt := jm.watchSends.ReleaseReceipt(deliveryID)
	jm.mu.Unlock()
	if receipt != nil {
		jm.observeWatchReceiptBoundary()
		_ = receipt.Complete()
	}
}

func (jm *Manager) rememberStableWatchSettlementRetry(cfg *watchConfig, state jobstore.WatchSendState) {
	if state.DeliveryID == "" {
		return
	}
	jm.mu.Lock()
	jm.watchSends.RememberRetry(watch.Settlement[*watchConfig]{Config: cfg, State: state})
	jm.mu.Unlock()
	jm.Kick()
}

func (jm *Manager) forgetStableWatchSettlementRetry(state jobstore.WatchSendState) {
	jm.mu.Lock()
	jm.watchSends.ForgetRetry(state)
	jm.mu.Unlock()
}

func (jm *Manager) HasPendingStableWatchSettlementRetry() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.HasPendingRetries()
}

func (jm *Manager) retryStableWatchSettlements() (bool, error) {
	jm.mu.Lock()
	retries, claimed := jm.watchSends.ClaimRetries()
	jm.mu.Unlock()
	if !claimed {
		return false, nil
	}
	if len(retries) == 0 {
		return true, nil
	}
	releaseClaim := true
	defer func() {
		if releaseClaim {
			jm.mu.Lock()
			jm.watchSends.FinishRetry()
			jm.mu.Unlock()
		}
	}()
	for {
		for _, retry := range retries {
			tree := jm.watchTree
			if tree == nil {
				return true, errors.New("stable watch controller is unavailable")
			}
			attentionID := watch.StableAttentionID(retry.State)
			receiver, err := tree.ResolveWatchTarget(retry.State.ReceiverSessionID, retry.State.ReceiverDelegateID, attentionID)
			if err != nil {
				return true, err
			}
			// A frame whose arm failed is armed before it is acknowledged:
			// acknowledging releases its receipt and its retry, after which
			// nothing would arm it.
			if retry.Unarmed {
				if err := jm.armStableWatchFrame(receiver, attentionID); err != nil {
					return true, err
				}
			}
			if err := jm.settleWatchSendDelivered(retry.Config, retry.State); err != nil {
				return true, err
			}
			jm.forgetStableWatchSettlementRetry(retry.State)
			if retry.Unarmed {
				continue
			}
			if err := jm.armStableWatchFrame(receiver, attentionID); err != nil {
				return true, err
			}
		}
		jm.mu.Lock()
		var more bool
		retries, more = jm.watchSends.NextRetryBatch()
		jm.mu.Unlock()
		if !more {
			releaseClaim = false
			return true, nil
		}
	}
}

// WatchSendSettlement binds the frame to the registration that issued it.
// A replacement during delivery must not redirect the acknowledgment. Other
// notifications carry the zero value, which has nothing to record or settle.
type WatchSendSettlement struct {
	jm    *Manager
	cfg   *watchConfig
	state jobstore.WatchSendState
}

// State returns the durable watch send state bound to this settlement.
func (s WatchSendSettlement) State() jobstore.WatchSendState { return s.state }

// resolveWatchSendToken accepts only the current frame, including one held
// for terminal flush after the watch left the live registry.
func (jm *Manager) ResolveWatchSendToken(tok *delivery.WatchSendToken) (WatchSendSettlement, bool) {
	if jm == nil || tok == nil {
		return WatchSendSettlement{}, false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := jm.watchConfigForKeyLocked(tok.Key)
	if cfg == nil {
		return WatchSendSettlement{}, false
	}
	cur := cfg.pending[tok.Key]
	if cur == nil || cur.UpdateSeq != tok.UpdateSeq {
		return WatchSendSettlement{}, false
	}
	return WatchSendSettlement{jm: jm, cfg: cfg, state: *cur}, true
}

// prepare fills the notification for rendering. If the model already has
// this frame, retry only its delivery record.
func (w WatchSendSettlement) Prepare(n *delivery.JobNotification) (bool, error) {
	if w.jm.watchSendTranscribed(w.state.DeliveryID) {
		return false, w.jm.settleTranscribedWatchSend(w.cfg, w.state)
	}
	n.WatchSendFrame = w.state.Frame
	n.BackstopFires = w.jm.watchSendBackstopFires(w.cfg, w.state)
	if n.BackstopFires > 0 && n.OriginWatchID == "" {
		n.OriginWatchID = w.cfg.watchID
	}
	n.Provenance = provenance.Union(n.Provenance, w.state.Provenance)
	return true, nil
}

func (w WatchSendSettlement) Settle() error {
	if w.jm == nil {
		return nil
	}
	return w.jm.settleWatchSendDelivered(w.cfg, w.state)
}

// watchConfigForKeyLocked returns the live or terminal-flush watch config that
// currently holds a pending entry for key, or nil. Caller holds jm.mu.
func (jm *Manager) watchConfigForKeyLocked(key jobstore.WatchSendKey) *watchConfig {
	for cfg := range jm.watches.Values() {
		if cfg.pending[key] != nil {
			return cfg
		}
	}
	for cfg := range jm.watches.Detached() {
		if cfg.pending[key] != nil {
			return cfg
		}
	}
	return nil
}

// settleWatchSendDelivered durably records delivery for a watch-send state and
// removes its exact pending entry when it is still the current cursor. A newer
// coalesced cursor is preserved while this delivered source is acknowledged.
// The caller is responsible for any error-notification behavior. This is the
// model-facing completion for both watch-send rails (delegate sidecar sends and
// caller frames), so it is where the send half of the delivery count is kept;
// observation/coalescing does not count.
func (jm *Manager) settleWatchSendDelivered(cfg *watchConfig, state jobstore.WatchSendState) error {
	defer jm.PublishWatchActivity()
	delivered := state
	if err := jm.AppendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendDelivered,
		TS:        jm.now(),
		WatchSend: &delivered,
	}}); err != nil {
		return err
	}
	jm.completeWatchSendSettle(cfg, delivered)
	return nil
}

// completeWatchSendSettle is the in-memory half of a settle: the frame leaves
// the pending set, its receipt is released, and it counts as delivered.
// Counting is the one mark a delivery puts on its receiver's watch activity, so
// a notice never precedes the count a reader would see. The caller flushes.
func (jm *Manager) completeWatchSendSettle(cfg *watchConfig, delivered jobstore.WatchSendState) {
	jm.removePendingWatchSend(cfg, delivered.Key, delivered.UpdateSeq)
	jm.releaseStableWatchReceipt(delivered.DeliveryID)
	jm.mu.Lock()
	jm.watchSends.MarkDelivered(delivered.DeliveryID)
	jm.countWatchDeliveryLocked(cfg)
	jm.settleConditionFrameLocked(cfg, delivered.DeliveryID)
	jm.mu.Unlock()
}

// transcribedWatchSendSettleRetries bounds the settle retries for a caller frame
// the model already has.
// TranscribedWatchSendSettleRetries bounds the settle retries for a caller frame.
const TranscribedWatchSendSettleRetries = transcribedWatchSendSettleRetries

const transcribedWatchSendSettleRetries = 3

// settleTranscribedWatchSend retries the delivered record of a caller frame
// that is already in the receiver's transcript. Every notification pass
// re-enqueues a pending caller frame, so a journal that keeps refusing the
// record would otherwise drive an endless run of empty notification turns.
// After transcribedWatchSendSettleRetries failed retries the frame is settled
// in memory only and the error is still returned for the caller's warning, whose
// event publishes the count; the journal keeps the frame pending, so a restart
// can show it to the model once more.
func (jm *Manager) settleTranscribedWatchSend(cfg *watchConfig, state jobstore.WatchSendState) error {
	err := jm.settleWatchSendDelivered(cfg, state)
	if err == nil {
		return nil
	}
	jm.mu.Lock()
	failures := jm.watchSends.NoteTranscribedSettleFailure(state.DeliveryID)
	jm.mu.Unlock()
	exhausted := failures >= transcribedWatchSendSettleRetries
	if exhausted {
		jm.completeWatchSendSettle(cfg, state)
	}
	return err
}

// noteTranscribed prevents a failed settle from rendering the frame twice.
func (w WatchSendSettlement) NoteTranscribed() {
	if w.jm == nil || w.state.DeliveryID == "" {
		return
	}
	w.jm.mu.Lock()
	defer w.jm.mu.Unlock()
	w.jm.watchSends.NoteTranscribed(w.state.DeliveryID)
}

// watchSendTranscribed reports whether the caller frame deliveryID is already
// in the receiver's transcript with its settle outstanding.
func (jm *Manager) watchSendTranscribed(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Transcribed(deliveryID)
}

// watchSendDeliveredLocked reports whether a watch-send with deliveryID has
// settled delivered. Caller holds jm.mu.
func (jm *Manager) watchSendDeliveredLocked(deliveryID string) bool {
	return jm.watchSends.Delivered(deliveryID)
}

// watchSendDelivered reports whether a watch-send with deliveryID has settled
// delivered, taking jm.mu for callers outside a locked section.
func (jm *Manager) watchSendDelivered(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSendDeliveredLocked(deliveryID)
}

// claimWatchSendDelivery takes process-local ownership of one watch-send
// delivery id. It returns false when another executor already owns it, so the
// second caller stands down instead of racing the same store write. A
// coalescing plan takes the same ledger claim on a frame whose fire it is
// about to prune, so no drain can deliver that frame before its replacement is
// published; the persist path releases it.
func (jm *Manager) claimWatchSendDelivery(deliveryID string) bool {
	if deliveryID == "" {
		return true
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Claim(deliveryID)
}

// releaseWatchSendDeliveryClaim releases a claim taken by
// claimWatchSendDelivery. It is safe to call on a delivery id that was never
// claimed.
func (jm *Manager) releaseWatchSendDeliveryClaim(deliveryID string) {
	if deliveryID == "" {
		return
	}
	jm.mu.Lock()
	kickRetry, releaseReceipt := jm.watchSends.ReleaseClaim(deliveryID)
	jm.mu.Unlock()
	if kickRetry {
		jm.Kick()
	}
	if releaseReceipt {
		jm.releaseStableWatchReceipt(deliveryID)
	}
}

// watchSendSuperseded reports whether a coalesced frame replaced the claimed
// delivery deliveryID while it was being delivered.
func (jm *Manager) watchSendSuperseded(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.SupersededClaim(deliveryID)
}

func (jm *Manager) watchSendSnapshot(cfg *watchConfig, jobID, trigger string, root events.SessionEvent) watchSendDelivery {
	sendTo := ""
	if cfg.send != nil {
		sendTo = cfg.send.To
	}
	cfg.nextUpdateSeq++
	deliveryID := jobstore.NewWatchSendDeliveryID()
	return watchSendDelivery{
		cfg:               cfg,
		key:               watchKey{VisibleSessionID: jm.sessionID, Target: cfg.target, SendTo: sendTo, ReceiverSessionID: cfg.receiverSessionID, ReceiverDelegateID: cfg.receiverDelegateID},
		generation:        cfg.generation,
		updateSeq:         cfg.nextUpdateSeq,
		send:              watch.CloneSend(cfg.send),
		deliveryID:        deliveryID,
		visibleSessionID:  jm.sessionID,
		watchTarget:       cfg.target,
		watchedIdentity:   jobID,
		trigger:           trigger,
		triggerProvenance: provenance.Clone(root.Provenance),
		provenance:        provenance.WithWatch(root.Provenance, cfg.watchID, cfg.generation, deliveryID, root.SessionID, jobID),
		eventKind:         root.Kind,
		eventData:         root.Data,
	}
}

// jobProvenanceForWatch returns a clone of the watched job's recorded causal
// provenance, the base for a synthetic delivery root on the non-session-event
// fire paths (output_match, attach scan, terminal catch-up, terminal flush,
// progress tick) where there is no triggering SessionEvent to carry it. It is
// self-locking and reads the store on a fallback, so callers MUST NOT hold
// jm.mu. A session-target jobID (or an unknown job) has no job provenance and
// returns nil.
func jobProvenanceForWatch(jm *Manager, jobID string) *provenance.Causal {
	if jm == nil || jobID == "" || watch.IsSessionTarget(jobID) {
		return nil
	}
	jm.mu.Lock()
	if run := jm.runs.Get(jobID); run != nil {
		p := provenance.Clone(run.Rec.Provenance)
		jm.mu.Unlock()
		return p
	}
	jm.mu.Unlock()
	rec, err := jm.store.LoadJob(jobID)
	if err != nil {
		return nil
	}
	if rec != nil {
		return provenance.Clone(rec.Provenance)
	}
	return nil
}

type WatchSendLoader func() (jobstore.WatchSendRecord, error)

func (jm *Manager) restoreWatchSendPending() error {
	rec, err := jm.store.LoadWatchSends()
	if err != nil {
		return err
	}
	if len(rec.Pending) == 0 {
		return nil
	}
	retired, err := job.RetiredDelegateJobIDs(jm.store)
	if err != nil {
		return err
	}
	states := make([]*jobstore.WatchSendState, 0, len(rec.Pending))
	for _, state := range rec.Pending {
		if state == nil || job.AddressedThroughRetiredDelegate(state.Key, retired) {
			continue
		}
		copied := *state
		states = append(states, &copied)
	}
	slices.SortStableFunc(states, watch.CompareState)

	cfgs := make(map[restoredWatchConfigKey]*watchConfig)
	for _, state := range states {
		key := state.Key
		cfgKey := restoredWatchConfigKey{
			visibleSessionID:   key.VisibleSessionID,
			watchID:            key.WatchID,
			target:             key.WatchTarget,
			sendTo:             key.ResolvedSendTo,
			receiverSessionID:  strings.TrimSpace(state.ReceiverSessionID),
			receiverDelegateID: strings.TrimSpace(state.ReceiverDelegateID),
			generation:         key.WatchGeneration,
			sourceDelegateID:   strings.TrimSpace(state.SourceDelegateID),
			sourceGeneration:   state.SourceDelegateGeneration,
			stableReceiver:     state.StableReceiver,
		}
		cfg := cfgs[cfgKey]
		if cfg == nil {
			sourcePublic := watch.PublicSource(state.SourceDelegateID, key.WatchTarget)
			if cfgKey.sourceDelegateID == "" && cfgKey.receiverSessionID != "" && key.WatchTarget == watch.Caller {
				sourcePublic = "parent"
			}
			cfg = &watchConfig{
				watchID:            key.WatchID,
				sourcePublic:       sourcePublic,
				receiverSessionID:  cfgKey.receiverSessionID,
				receiverDelegateID: cfgKey.receiverDelegateID,
				target:             key.WatchTarget,
				send:               &watch.Send{To: key.ResolvedSendTo},
				generation:         key.WatchGeneration,
				pending:            make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
				sourceDelegateID:   cfgKey.sourceDelegateID,
				sourceGeneration:   cfgKey.sourceGeneration,
				stableReceiver:     cfgKey.stableReceiver,
			}
			cfgs[cfgKey] = cfg
		}
		pending := *state
		cfg.pending[key] = &pending
		cfg.pendingOrder = append(cfg.pendingOrder, key)
		if pending.UpdateSeq > cfg.nextUpdateSeq {
			cfg.nextUpdateSeq = pending.UpdateSeq
		}
	}
	for _, cfg := range cfgs {
		if len(cfg.pending) != 0 {
			jm.watches.MarkDetached(cfg)
		}
	}
	return nil
}
