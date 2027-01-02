package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/internal/shorthash"
)

func (jm *jobManager) onSessionEvent(ev events.SessionEvent) {
	jm.mu.Lock()
	admitted := jm.admitWatchMatchesLocked(ev)
	notifications, deliveries, emitting := jm.evaluateWatchesLocked(ev, admitted)
	jm.mu.Unlock()
	jm.finishWatchEvaluation(delivery.NoBound{}, notifications, deliveries, emitting, admitted)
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
func (jm *jobManager) onSessionEventContext(ctx context.Context, ev events.SessionEvent) {
	jm.mu.Lock()
	admitted := jm.admitWatchMatchesLocked(ev)
	notifications, deliveries, emitting := jm.evaluateWatchesLocked(ev, admitted)
	jm.mu.Unlock()
	jm.finishWatchEvaluation(ctx, notifications, deliveries, emitting, admitted)
}

// Only the same registrations may match when we retake jm.mu. A replacement
// installed during admission cannot inherit an event from its predecessor.
func (jm *jobManager) admitWatchMatchesLocked(ev events.SessionEvent) map[*watchConfig]*delegateWatchReceipt {
	var admitted map[*watchConfig]*delegateWatchReceipt
	for cfg := range jm.watches.Values() {
		if cfg.boundToDelegateRun() && (cfg.wildcardEvents || cfg.eventKinds[ev.Kind]) {
			if admitted == nil {
				admitted = make(map[*watchConfig]*delegateWatchReceipt)
			}
			admitted[cfg] = nil
		}
	}
	if len(admitted) != 0 {
		jm.mu.Unlock()
		for cfg := range admitted {
			admitted[cfg], _ = jm.admitWatchProducer(cfg)
		}
		jm.mu.Lock()
	}
	return admitted
}

// evaluateWatchesLocked evaluates every watch against ev. The CALLER holds
// jm.mu, and each entry point above takes it itself rather than through a shared
// wrapper: main's lock guard pins jm.mu being acquired unconditionally inside
// onSessionEvent, so an emit under jobManager.mu self-deadlocks loudly instead
// of wedging the daemon. A wrapper that acquired the lock one call deeper would
// satisfy the behaviour and fail the specification.
func (jm *jobManager) evaluateWatchesLocked(ev events.SessionEvent, admitted map[*watchConfig]*delegateWatchReceipt) (notifications []delivery.JobNotification, deliveries []watchSendDelivery, emitting bool) {
	kind := ev.Kind
	for cfg := range jm.watches.Values() {
		if cfg.boundToDelegateRun() && admitted[cfg] == nil {
			continue
		}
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
			d := jm.watchSendSnapshot(cfg, dec.WatchedIdentity, fmt.Sprintf("event: %s", kind), ev).withSelfInfluence(jm.classifySelfInfluenceLocked(cfg, ev.Provenance))
			d.admission = admitted[cfg]
			deliveries = append(deliveries, jm.conditionFireSendLocked(d))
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
func (jm *jobManager) finishWatchEvaluation(ctx context.Context, notifications []delivery.JobNotification, deliveries []watchSendDelivery, emitting bool, admitted map[*watchConfig]*delegateWatchReceipt) {
	defer jm.publishWatchActivityContext(ctx)
	jm.recordWatchSendsAndKick(deliveries)
	for _, receipt := range admitted {
		if receipt != nil {
			receipt.Abort()
		}
	}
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
func (jm *jobManager) classifySelfInfluenceLocked(cfg *watchConfig, p *provenance.Causal) selfInfluence {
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
func (jm *jobManager) fuseDepthLocked(cfg *watchConfig, p *provenance.Causal) int {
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
func (jm *jobManager) conditionFireNotificationLocked(cfg *watchConfig, jobID, reason string, root *provenance.Causal) (notifications []delivery.JobNotification, fired bool) {
	own := ownWatchFires(root, cfg.watchID)
	if slices.ContainsFunc(own, cfg.inStoppedRunawayChain) {
		return nil, false
	}
	if len(own) >= runawaySelfInfluenceDepth {
		cfg.rememberStoppedRunawayChain(own)
		diagnostic := watchSendDiagnosticNotification(cfg.watchID, jobID, "watch notification dropped: runaway")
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
func (jm *jobManager) conditionFireSendLocked(d watchSendDelivery) watchSendDelivery {
	d.cfg.accounting.TrackFrame(d.deliveryID, func(id string) bool {
		return jm.conditionFrameCanSettleLocked(d.cfg, id)
	})
	d.ownMessageHops = provenance.MessagesFrom(d.triggerProvenance, jm.watchReceiverSession(d.cfg))
	return d
}

// conditionFrameCanSettleLocked reports whether deliveryID still names a frame
// that owes a settle: one still pending, in flight under a delivery claim, or
// handed to the settlement retry. The caller must hold jm.mu.
func (jm *jobManager) conditionFrameCanSettleLocked(cfg *watchConfig, deliveryID string) bool {
	return cfg.pendingDeliveryLocked(deliveryID) || jm.watchSends.Held(deliveryID)
}

// watchReceiverSession is the session cfg delivers to: its receiver, or this
// manager's own session.
func (jm *jobManager) watchReceiverSession(cfg *watchConfig) string {
	if cfg.receiverSessionID != "" {
		return cfg.receiverSessionID
	}
	return jm.sessionID
}

func (jm *jobManager) watchSendBackstopFires(cfg *watchConfig, state jobstore.WatchSendState) int {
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
func (jm *jobManager) settleConditionFrameLocked(cfg *watchConfig, deliveryID string) {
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

func isActiveWatchTargetLocked(jm *jobManager, target string) bool {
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
func (jm *jobManager) feedJobOutputWithProvenance(jobID string, chunk []byte, endOffset int64, p *provenance.Causal) {
	defer jm.publishWatchActivity()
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
func (jm *jobManager) prepareAttachScanLocked(cfg *watchConfig, run *job.Run) (data []byte, scan bool, err error) {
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
func (jm *jobManager) completeAttachScan(cfg *watchConfig, jobID string, data []byte, scan bool, prepErr error) bool {
	if prepErr != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			jm.watchNotificationFromWatch(cfg, jobID, "output_match attach scan skipped: "+delivery.LimitWatchText(prepErr.Error(), watchReadErrorMaxChars), nil),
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
func (jm *jobManager) fireAttachScan(cfg *watchConfig, jobID string, data []byte) bool {
	defer jm.publishWatchActivity()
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
// over the same retained bytes jm.readOutput serves for both running-but-terminal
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
func (jm *jobManager) runTerminalCatchup(a watch.Request, key watchKey, status jobstore.Status, terminalReason string) (watch.Result, error) {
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
		data, _, _, err := jm.readOutput(key.Target, job.MaxOutputRetentionBytes)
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

type expiredJobWatch struct {
	key       watchKey
	cfg       *watchConfig
	endReason string
}

func (jm *jobManager) expireJobWatchesLocked(jobID string) ([]jobstore.Event, []expiredJobWatch, *provenance.Causal) {
	var registryEvents []jobstore.Event
	var expired []expiredJobWatch

	// The terminal job's record is still in jm.runs here (the caller removes it
	// after this returns), so its provenance is readable under the held lock
	// without the store fallback jobProvenanceForWatch would otherwise need.
	root := events.SessionEvent{SessionID: jm.sessionID}
	if run := jm.runs.Get(jobID); run != nil {
		root.Provenance = provenance.Clone(run.Rec.Provenance)
	}

	for key, cfg := range jm.watches.All() {
		if key.Target != jobID {
			continue
		}
		registryEvents = append(registryEvents, watchClearedEvent(jm, cfg, "auto_removed_terminal", cfg.accounting.Deliveries()))
		expired = append(expired, expiredJobWatch{key: key, cfg: cfg, endReason: "auto_removed_terminal"})
	}

	return registryEvents, expired, root.Provenance
}

func (jm *jobManager) completeExpiredJobWatchesLocked(jobID string, expired []expiredJobWatch, rootProvenance *provenance.Causal) ([]delivery.JobNotification, []watchSendDelivery) {
	if len(expired) == 0 {
		return nil, nil
	}
	var notifications []delivery.JobNotification
	var deliveries []watchSendDelivery
	root := events.SessionEvent{SessionID: jm.sessionID, Provenance: provenance.Clone(rootProvenance)}
	endStatus, endReason, endOutputBytes := jm.terminalJobFactsLocked(jobID)
	for _, e := range expired {
		if jm.watches.Get(e.key) != e.cfg {
			continue
		}
		cfg := e.cfg
		spoke := watchEverDelivered(cfg)
		// There is no terminal flush for an output_match watch: the byte-window
		// scanner matches every byte as it arrives instead of waiting for a line
		// terminator, so nothing is ever left buffered when the job ends.
		if len(cfg.pending) != 0 {
			jm.rememberDetachedPendingLocked(cfg)
		}
		if !spoke {
			// The watch is ending without ever having put anything on its own
			// channel. Its watcher is waiting on a condition that can no longer
			// match, and for a cross-session send_to there is no owner-side
			// job-stopped notification to fall back on, so this one frame is the
			// only thing that ever tells it to stop waiting.
			//
			// It is teardown, not a condition fire, which settles both accounting
			// questions: it is not counted into cfg.accounting.Deliveries() (that count is what
			// reports "this watch never matched" to job_list), and it carries no
			// self-influence depth (a runaway fuse drop would silently reopen the
			// hole this frame exists to close, and one frame from a config that is
			// deleted on the next line cannot cascade).
			trigger := watchEndedUnfiredMessage(jobID, endStatus, endReason, endOutputBytes)
			if cfg.send != nil {
				delivery := jm.watchSendSnapshot(cfg, jobID, trigger, root)
				delivery.allowAfterTerminalExpiry = true
				delivery.endNotice = true
				deliveries = append(deliveries, delivery)
				jm.rememberDetachedPendingLocked(cfg)
			} else {
				notifications = append(notifications, jm.watchNotificationFromWatch(cfg, jobID, trigger, root.Provenance))
			}
		}
		jm.recordWatchEndedLocked(e.key, e.cfg, e.endReason)
		closeWatchConfig(e.cfg)
		jm.watches.Remove(e.key)
	}
	return notifications, deliveries
}

// watchEverDelivered reports whether cfg has ever put a frame on its own
// channel. deliveries counts settled model-facing deliveries (no-send
// notifications immediately, sends when they settle); nextUpdateSeq rises once
// per send frame built, so a send that fired and is still in flight counts as
// spoken even though nothing has settled yet.
func watchEverDelivered(cfg *watchConfig) bool {
	return cfg != nil && (cfg.accounting.Deliveries() > 0 || cfg.nextUpdateSeq > 0)
}

// publishRestoredWatchActivity invalidates the receivers of the watches this
// restore ended (watchesLostAtRestore). The caller runs it once the restored
// runtime is installed, so a read made on the invalidation shows those watches
// ended. It notes every lost watch's receiver before publishing one batch;
// the flush still runs when no watch was lost, so any receiver already noted
// publishes now. The lost records stay intact for noticeUnrestoredWatchEnds
// later in the restore sequence.
func (jm *jobManager) publishRestoredWatchActivity() {
	if jm == nil {
		return
	}
	for _, w := range jm.watchesLostAtRestore {
		jm.noteWatchActivity(w.ReceiverSessionID)
	}
	jm.publishWatchActivity()
}

// noticeUnrestoredWatchEnds is the restart-side half of the watch teardown
// contract completeExpiredJobWatchesLocked keeps on the live path. A no-send
// callback watch is process-local, so restore cancels it and tells its receiver
// through the durable steering queue. Send watches retain their separate
// restart end-notice path below.
//
// Callback cancellation is coalesced once per receiver session. A single notice
// is enough to tell an agent that every callback closure from the lost runtime is
// invalid, and avoids one startup reminder per watch.
//
// Send notices still require a recorded target and durable watch-send evidence:
// any watch-send frame ever persisted for that generation, settled or pending,
// means the watch already spoke.
//
// The target's state picks WHICH notice, and the two are different claims. A
// terminal target gets watchEndedUnfiredMessage — the condition can never match
// again, and the terminal outcome is why. A target still running gets
// watchLostAtRestartMessage: reconcileLostJobs leaves foreign-owned records
// alone, so their owner recovers them and the condition may still occur, with
// nothing watching for it. Borrowing the terminal frame there would be a lie
// about a job that is still going.
//
// It must run AFTER reconcileLostJobs so a target lost with the runtime is
// already terminal, and it is idempotent — the notice it appends is itself a
// watch-send frame, so a repeat pass reads that watch as having spoken.
func (jm *jobManager) noticeUnrestoredWatchEnds() error {
	if len(jm.watchesLostAtRestore) == 0 {
		return nil
	}
	// A receiver that can't be routed to — its Session not yet reconstructed,
	// or gone for good — must not hold every OTHER lost watch's end notice
	// hostage. Log the aggregate and keep going; restore itself never fails on
	// a notification-delivery miss.
	if err := jm.notifyRestartCancelledCallbackWatches(); err != nil && jm.emit != nil {
		jm.emit(events.EventWarning, events.WarningData{Message: fmt.Sprintf("restart callback cancellation: %v", err)}, nil)
	}
	targets := make(map[string]bool, len(jm.watchesLostAtRestore))
	for _, w := range jm.watchesLostAtRestore {
		targets[w.Target] = true
	}
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return targets[rec.JobID] })
	if err != nil {
		return err
	}
	sends, err := jm.store.LoadEventsWhere(func(event *jobstore.Event) bool { return event.WatchSend != nil })
	if err != nil {
		return err
	}
	spoke := watch.GenerationsThatSpoke(sends)
	ended := make(map[watch.FrameOrigin]bool)
	for _, event := range sends {
		if event.WatchSend.EndNotice {
			ended[watch.FrameOrigin{WatchID: event.WatchSend.Key.WatchID, Generation: event.WatchSend.Key.WatchGeneration}] = true
		}
	}
	for _, w := range jm.watchesLostAtRestore {
		origin := watch.FrameOrigin{WatchID: w.WatchID, Generation: w.Generation}
		if w.SendTo == "" || ended[origin] || (!hubWatchLostAtRestart(w) && spoke[origin]) {
			continue
		}
		var trigger string
		if hubWatchLostAtRestart(w) {
			trigger = "watch ended: Manager runtime restarted; observation of " + w.HubRef + " stopped, re-register if still needed"
		} else if w.SourceDelegateID != "" {
			trigger = watchLostAtRestartDelegateMessage(w.SourceDelegateID)
		} else if watch.IsSessionTarget(w.Target) {
			// A session-target watch (source "self" or "parent") has no job
			// record: its target is this session's own live event stream, not a
			// job with a terminal outcome. recs[watch.Target] would never match
			// (watch.Target is the "caller" alias), silently dropping the notice.
			// The session itself keeps running past restart, so this is
			// watchLostAtRestartMessage's claim, not watchEndedUnfiredMessage's.
			trigger = watchLostAtRestartSessionMessage()
		} else {
			rec := recs[w.Target]
			if rec == nil {
				continue
			}
			trigger = watchLostAtRestartMessage(w.Target, rec.Status)
			if rec.Status.IsTerminal() {
				trigger = watchEndedUnfiredMessage(w.Target, rec.Status, rec.Reason, rec.OutputBytes)
			}
		}
		cfg := detachedWatchConfig(w)
		root := events.SessionEvent{SessionID: jm.sessionID, Provenance: jobProvenanceForWatch(jm, w.Target)}
		jm.mu.Lock()
		delivery := jm.watchSendSnapshot(cfg, w.Target, trigger, root)
		delivery.allowAfterTerminalExpiry = true
		delivery.endNotice = true
		jm.rememberDetachedPendingLocked(cfg)
		jm.mu.Unlock()
		// Teardown, not a condition fire: no delivery count and no self-influence
		// depth, for the reasons the live notice records.
		jm.recordWatchSendsAndKick([]watchSendDelivery{delivery})
	}
	return nil
}

// A detached config routes and settles an owed frame without matching events.
func detachedWatchConfig(w *jobstore.WatchRecord) *watchConfig {
	return &watchConfig{
		watchID:            w.WatchID,
		sourcePublic:       watch.PublicSource(w.Source, w.Target),
		receiverSessionID:  w.ReceiverSessionID,
		receiverDelegateID: w.ReceiverDelegateID,
		target:             w.Target,
		send:               &watch.Send{To: w.SendTo},
		generation:         w.Generation,
		pending:            make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
		sourceDelegateID:   w.SourceDelegateID,
		sourceGeneration:   w.SourceDelegateGeneration,
		stableReceiver:     w.StableReceiver,
	}
}

func (jm *jobManager) notifyRestartCancelledCallbackWatches() error {
	receivers := make(map[string][]*jobstore.WatchRecord)
	for _, w := range jm.watchesLostAtRestore {
		if w == nil || w.SendTo != "" {
			continue
		}
		receiver := strings.TrimSpace(w.ReceiverSessionID)
		if receiver == "" {
			receiver = jm.sessionID
		}
		receivers[receiver] = append(receivers[receiver], w)
	}
	if len(receivers) == 0 {
		return nil
	}

	ids := slices.Sorted(maps.Keys(receivers))
	// One receiver's route being unavailable must not stop the rest from being
	// told: collect every failure and keep notifying the remaining receivers,
	// so a single unroutable session can never suppress a legitimate notice to
	// another.
	var errs []error
	for _, receiver := range ids {
		attentionID := restartCancelledCallbackWatchAttentionID(receiver, receivers[receiver])
		// A STABLE delegate receiver takes the notice as durable typed watch
		// attention. Its steering queue cannot carry it: only a leased
		// generation presents a watch notice, and the notice names a watch, so
		// presenting it unleased would both misreport it and leave the row
		// pending. The attention row is a watch row, so an unleased projection
		// withholds it and the arm wakes the generation that may present it.
		// Every other receiver keeps the steering fallback: its wake carries
		// ordinary steering just fine and it holds no leased generation to arm.
		if jm.watchAttention != nil && jm.watchAttention(receiver, attentionID, callbackWatchesCancelledAtRestartMessage) {
			continue
		}
		if jm.notifySystem != nil {
			if !jm.notifySystem(receiver, callbackWatchesCancelledAtRestartMessage) {
				errs = append(errs, fmt.Errorf("route callback cancellation notification to session %q: session unavailable", receiver))
			}
			continue
		}
		// Job-manager-only tests and legacy restore fixtures have no Session
		// tree to route through. Keep their local notification behavior on the
		// standard queue; production managers always install notifySystem.
		if receiver != jm.sessionID || jm.enqueue == nil {
			errs = append(errs, fmt.Errorf("route callback cancellation notification to session %q: no system-notification route", receiver))
			continue
		}
		jm.enqueue(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch, Reason: callbackWatchesCancelledAtRestartMessage})
	}
	return errors.Join(errs...)
}

// restartCancelledCallbackWatchAttentionID is the durable attention identity of
// the restart-cancelled callback notice one receiver takes. The notice is
// per-receiver, not per-watch -- cancellation is coalesced once per receiver --
// so the receiver and the CANCELLED GENERATIONS together name it.
//
// The generations are what tell two batches apart. A receiver that already took
// the notice has a resolved row under the old identity, and the append would
// deduplicate a new batch against it: no row, no wake, and the delegate never
// hears that the watches it registered since then are gone. Keying on the batch
// makes a later restart's cancellations a new item while a retry of the SAME
// batch still derives the identity its row already holds.
//
// The identity is sorted and hashed so it is stable however the batch was
// ordered, and it stays one row however many watches one restart cancels.
func restartCancelledCallbackWatchAttentionID(receiverSessionID string, cancelled []*jobstore.WatchRecord) string {
	origins := make([]string, 0, len(cancelled))
	for _, w := range cancelled {
		if w == nil {
			continue
		}
		origins = append(origins, w.WatchID+"@"+w.Generation)
	}
	slices.Sort(origins)
	return watch.SendAttentionPrefix + "restart_cancelled_callback_watches:" + receiverSessionID + ":" + shorthash.Sum([]byte(strings.Join(origins, "\n")))
}

// terminalJobFactsLocked reads the watched job's terminal outcome for the
// end-notice text. The caller holds jm.mu and runs inside the finalize path,
// before the run record is deleted, so the terminal is still reachable.
func (jm *jobManager) terminalJobFactsLocked(jobID string) (status jobstore.Status, reason string, outputBytes int64) {
	run := jm.runs.Get(jobID)
	if run == nil || run.Terminal == nil {
		return "", "", 0
	}
	return run.Terminal.Status, run.Terminal.Reason, run.Terminal.OutputBytes
}

type delegateWatchSourceBinding struct {
	lease   *delegateLease
	runtime *Session
}

type delegateWatchReceipt struct {
	controller         *delegateTreeController
	token              uint64
	sourceDelegateID   string
	sourceGeneration   uint64
	receiverDelegateID string
	deliveryID         string
	updateSeq          uint64
	parked             bool
	enqueued           chan struct{}
}

func (c *delegateTreeController) ResolveStableWatchSource(actor delegateActor, sourceID string) (delegateWatchSourceBinding, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return delegateWatchSourceBinding{}, errDelegateTargetBusy
	}
	if err := c.authorizeMutationLocked(actor, sourceID); err != nil {
		return delegateWatchSourceBinding{}, err
	}
	aggregate := c.durable[sourceID]
	live := c.live[sourceID]
	if aggregate == nil || !aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseRunning || live == nil || live.binding == nil || !live.binding.Ready() || live.binding.Runtime() == nil {
		return delegateWatchSourceBinding{}, fmt.Errorf("source_not_watchable: stable delegate %q is not running", sourceID)
	}
	if c.stopCoversLocked(sourceID) {
		return delegateWatchSourceBinding{}, errDelegateTargetBusy
	}
	lease := live.binding.Lease()
	return delegateWatchSourceBinding{lease: &lease, runtime: live.binding.Runtime()}, nil
}

func (c *delegateTreeController) ResolveParentWatchSource(actor delegateActor) (delegateWatchSourceBinding, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || actor.lease == nil {
		return delegateWatchSourceBinding{}, errDelegateNotControllable
	}
	child, _, err := c.exactLeaseLocked(*actor.lease)
	if err != nil {
		return delegateWatchSourceBinding{}, err
	}
	if !child.Descriptor.ParentWatchGranted {
		return delegateWatchSourceBinding{}, errors.New("source_not_watchable: source parent requires delegate(watch_parent=true)")
	}
	parentID := child.Descriptor.ParentDelegateID
	if parentID == "" {
		if c.rootRuntime == nil {
			return delegateWatchSourceBinding{}, errDelegateTargetBusy
		}
		return delegateWatchSourceBinding{runtime: c.rootRuntime}, nil
	}
	parent := c.durable[parentID]
	live := c.live[parentID]
	if parent == nil || !parent.CurrentRunOpen || parent.Phase != delegatestore.PhaseRunning || live == nil || live.binding == nil || !live.binding.Ready() || live.binding.Runtime() == nil {
		return delegateWatchSourceBinding{}, fmt.Errorf("source_not_watchable: parent delegate %q is not running", parentID)
	}
	lease := live.binding.Lease()
	return delegateWatchSourceBinding{lease: &lease, runtime: live.binding.Runtime()}, nil
}

func (c *delegateTreeController) ReserveWatch(state jobstore.WatchSendState) (watch.Reservation, error) {
	receipt, err := c.BeginWatchEnqueue(state.SourceDelegateID, state.SourceDelegateGeneration, state.ReceiverDelegateID, state.DeliveryID, state.UpdateSeq, state.EndNotice)
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func (c *delegateTreeController) AcquireWatch(state jobstore.WatchSendState) (watch.Receipt, error) {
	receipt, err := c.AcquireWatchDelivery(state.SourceDelegateID, state.SourceDelegateGeneration, state.ReceiverDelegateID, state.DeliveryID, state.UpdateSeq, state.EndNotice)
	if errors.Is(err, errDelegateTargetBusy) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func (r *delegateWatchReceipt) Abort() {
	r.controller.AbortWatchEnqueue(r)
}

func (r *delegateWatchReceipt) Promote() (watch.Receipt, error) {
	delivery, err := r.controller.CompleteWatchEnqueue(r)
	if err != nil {
		return nil, err
	}
	return delivery, nil
}

func (r *delegateWatchReceipt) Complete() error {
	return r.controller.CompleteWatchDelivery(r)
}

func (r *delegateWatchReceipt) Park() {
	c := r.controller
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.watchDeliveries[r.token] == r {
		r.parked = true
		c.signalStopProgressLocked()
	}
}

func (c *delegateTreeController) BeginWatchEnqueue(sourceID string, sourceGeneration uint64, receiverID, deliveryID string, updateSeq uint64, terminalSource bool) (*delegateWatchReceipt, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return nil, retirementErr
	}
	defer retirementRelease()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.validateWatchReceiptLocked(sourceID, sourceGeneration, receiverID, terminalSource); err != nil {
		return nil, err
	}
	if c.stopIntersectsWatchLocked(sourceID, receiverID) {
		return nil, errDelegateTargetBusy
	}
	if live := c.live[sourceID]; !terminalSource && live != nil && live.binding != nil && live.binding.watchSeal != nil {
		return nil, delegateFinalizingError{released: live.binding.watchSeal}
	}
	return c.beginWatchEnqueueLocked(sourceID, sourceGeneration, receiverID, deliveryID, updateSeq), nil
}

func (c *delegateTreeController) beginWatchEnqueueLocked(sourceID string, sourceGeneration uint64, receiverID, deliveryID string, updateSeq uint64) *delegateWatchReceipt {
	c.nextToken++
	receipt := &delegateWatchReceipt{
		controller: c, token: c.nextToken,
		sourceDelegateID: sourceID, sourceGeneration: sourceGeneration,
		receiverDelegateID: receiverID, deliveryID: deliveryID, updateSeq: updateSeq,
	}
	c.watchEnqueues[receipt.token] = receipt
	c.evidenceVersion++
	return receipt
}

func (c *delegateTreeController) CompleteWatchEnqueue(receipt *delegateWatchReceipt) (*delegateWatchReceipt, error) {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt == nil || receipt.controller != c || c.watchEnqueues[receipt.token] != receipt {
		return nil, errDelegateStaleLease
	}
	c.releaseWatchEnqueueLocked(receipt)
	c.nextToken++
	delivery := *receipt
	delivery.token = c.nextToken
	c.watchDeliveries[delivery.token] = &delivery
	if c.stopIntersectsWatchLocked(delivery.sourceDelegateID, delivery.receiverDelegateID) {
		c.stop.watchDeliveries[delivery.token] = struct{}{}
	}
	c.evidenceVersion++
	c.signalStopProgressLocked()
	return &delivery, nil
}

func (c *delegateTreeController) AbortWatchEnqueue(receipt *delegateWatchReceipt) {
	defer c.retirementChanged()
	if receipt == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt.controller != c || c.watchEnqueues[receipt.token] != receipt {
		return
	}
	c.releaseWatchEnqueueLocked(receipt)
	c.evidenceVersion++
	c.signalStopProgressLocked()
}

func (c *delegateTreeController) watchBlockedByResultLocked(sourceID string, generation uint64, receiverID string) bool {
	if agg := c.durable[sourceID]; agg != nil {
		for _, p := range agg.PendingDeliveries {
			if !p.InlineOnly && p.Generation == generation && p.OwnerDelegateID == receiverID {
				return true
			}
		}
	}
	return false
}

func (c *delegateTreeController) CheckWatchReplay(store *jobstore.Store, state jobstore.WatchSendState) (watch.ReplayAction, error) {
	c.mu.Lock()
	source, receiver := c.durable[state.SourceDelegateID], c.durable[state.ReceiverDelegateID]
	blocked := c.closing || c.stopIntersectsWatchLocked(state.SourceDelegateID, state.ReceiverDelegateID) ||
		state.EndNotice && c.watchBlockedByResultLocked(state.SourceDelegateID, state.SourceDelegateGeneration, state.ReceiverDelegateID)
	ref, receiverID := "local:"+c.rootSessionID, c.rootSessionID
	if receiver != nil {
		ref, receiverID = receiver.Descriptor.TranscriptRef, receiver.Descriptor.ChildSessionID
	}
	invalidSource := state.SourceDelegateID != "" && (source == nil || state.SourceDelegateGeneration == 0 ||
		source.Generation < state.SourceDelegateGeneration || source.Descriptor.ChildSessionID != state.Key.VisibleSessionID)
	advanced := source != nil && source.Generation > state.SourceDelegateGeneration
	c.mu.Unlock()
	if blocked {
		return watch.Defer, nil
	}
	if invalidSource {
		return watch.Defer, errDelegateStaleLease
	}
	if state.ReceiverDelegateID != "" && receiver == nil || receiverID != state.ReceiverSessionID {
		return watch.Defer, errDelegateDeliveryReceiverUnavailable
	}
	if advanced && state.EndNotice {
		return watch.AdvancedNotice(store, state, c.stateDir, ref)
	}
	return watch.Publish, nil
}

// Acquisition fences publication of an existing durable head. Only enqueue
// requires a current source lease. A stop takes precedence over a cached token.
func (c *delegateTreeController) AcquireWatchDelivery(sourceID string, sourceGeneration uint64, receiverID, deliveryID string, updateSeq uint64, terminalSource bool) (*delegateWatchReceipt, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return nil, retirementErr
	}
	defer retirementRelease()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing || c.stopIntersectsWatchLocked(sourceID, receiverID) || terminalSource && c.watchBlockedByResultLocked(sourceID, sourceGeneration, receiverID) {
		return nil, errDelegateTargetBusy
	}
	if sourceID != "" {
		source := c.durable[sourceID]
		if source == nil || sourceGeneration == 0 || sourceGeneration > source.Generation {
			return nil, errDelegateStaleLease
		}
	}
	if receiverID != "" && c.durable[receiverID] == nil {
		return nil, errDelegateNotControllable
	}
	for _, receipt := range c.watchDeliveries {
		if receipt != nil && receipt.deliveryID == deliveryID && receipt.updateSeq == updateSeq {
			if receipt.sourceDelegateID != sourceID || receipt.sourceGeneration != sourceGeneration || receipt.receiverDelegateID != receiverID {
				return nil, errDelegateStaleLease
			}
			receipt.parked = false
			return receipt, nil
		}
	}
	c.nextToken++
	receipt := &delegateWatchReceipt{
		controller: c, token: c.nextToken,
		sourceDelegateID: sourceID, sourceGeneration: sourceGeneration,
		receiverDelegateID: receiverID, deliveryID: deliveryID, updateSeq: updateSeq,
	}
	c.watchDeliveries[receipt.token] = receipt
	c.evidenceVersion++
	return receipt, nil
}

func (c *delegateTreeController) CompleteWatchDelivery(receipt *delegateWatchReceipt) error {
	defer c.retirementChanged()
	if receipt == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt.controller != c || c.watchDeliveries[receipt.token] != receipt {
		return errDelegateStaleLease
	}
	delete(c.watchDeliveries, receipt.token)
	if c.stop != nil {
		delete(c.stop.watchDeliveries, receipt.token)
	}
	c.evidenceVersion++
	c.signalStopProgressLocked()
	return nil
}

type delegateWatchTarget struct {
	controller  *delegateTreeController
	receiver    delegateDeliveryReceiver
	delegateID  string
	attentionID string
}

func (c *delegateTreeController) ResolveWatchTarget(sessionID, delegateID, attentionID string) (watch.FrameTarget, error) {
	receiver, err := c.stableWatchReceiver(sessionID, delegateID)
	if err != nil {
		return nil, err
	}
	return &delegateWatchTarget{controller: c, receiver: receiver, delegateID: delegateID, attentionID: attentionID}, nil
}

func (c *delegateTreeController) ForgetWatchCause(attentionID string) {
	c.attentionCauses.Forget(attentionID)
}

func (t *delegateWatchTarget) Append(content string, cause *provenance.Causal) error {
	t.controller.attentionCauses.Remember(t.attentionID, cause)
	_, err := t.receiver.appendDelegateNotificationDurably(t.attentionID, content)
	return err
}

func (t *delegateWatchTarget) Arm() error {
	switch receiver := t.receiver.(type) {
	case *Session:
		return receiver.armDelegateAttention(t.attentionID)
	case coldDelegateDeliveryReceiver:
		return t.controller.armColdDelegateAttention(t.delegateID, t.attentionID)
	}
	return nil
}

func (c *delegateTreeController) stableWatchReceiver(receiverSessionID, receiverDelegateID string) (delegateDeliveryReceiver, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if receiverDelegateID == "" {
		if receiverSessionID != c.rootSessionID || c.rootRuntime == nil {
			return nil, errDelegateDeliveryReceiverUnavailable
		}
		return c.rootRuntime, nil
	}
	aggregate := c.durable[receiverDelegateID]
	if aggregate == nil || aggregate.Descriptor.ChildSessionID != receiverSessionID {
		return nil, errDelegateDeliveryReceiverUnavailable
	}
	receiver := c.deliveryReceiverLocked(receiverDelegateID)
	if receiver == nil {
		return nil, errDelegateDeliveryReceiverUnavailable
	}
	return receiver, nil
}

func (c *delegateTreeController) watchSourceSessions() []*Session {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[*Session]struct{})
	var sessions []*Session
	add := func(session *Session) {
		if session == nil {
			return
		}
		if _, ok := seen[session]; ok {
			return
		}
		seen[session] = struct{}{}
		sessions = append(sessions, session)
	}
	add(c.rootRuntime)
	for _, live := range c.live {
		if live != nil {
			add(live.runtime)
		}
	}
	return sessions
}

func (c *delegateTreeController) validateWatchReceiptLocked(sourceID string, sourceGeneration uint64, receiverID string, terminalSource bool) error {
	if c.closing {
		return errDelegateTargetBusy
	}
	if sourceID != "" {
		aggregate := c.durable[sourceID]
		if aggregate == nil || aggregate.Generation != sourceGeneration || (!terminalSource && !aggregate.CurrentRunOpen) {
			return errDelegateStaleLease
		}
	}
	if receiverID != "" && c.durable[receiverID] == nil {
		return errDelegateNotControllable
	}
	return nil
}

func (c *delegateTreeController) stopIntersectsWatchLocked(sourceID, receiverID string) bool {
	if c.stop == nil {
		return false
	}
	_, sourceCovered := c.stop.members[sourceID]
	_, receiverCovered := c.stop.members[receiverID]
	return sourceCovered || receiverCovered
}

// repairStableWatchDeliveriesForBootstrap completes source-journal handoffs
// before the controller is published. Process receipts do not survive a crash,
// so startup refolds each stable pending cursor, durably appends its exact
// receiver attention, and only then acknowledges the source journal.
func repairStableWatchDeliveriesForBootstrap(c *delegateTreeController) error {
	if c == nil {
		return errors.New("stable watch bootstrap controller is nil")
	}
	return c.stableWatchBootstrapSnapshot().Repair()
}

func (c *delegateTreeController) stableWatchBootstrapSnapshot() watch.BootstrapSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	paths := map[string]struct{}{
		filepath.Join(jobsDir(c.stateDir, c.rootSessionID), "jobs.jsonl"): {},
	}
	receivers := map[string]watch.ReceiverSnapshot{
		"": {SessionID: c.rootSessionID, TranscriptRef: "local:" + c.rootSessionID},
	}
	for id, aggregate := range c.durable {
		if aggregate == nil {
			continue
		}
		descriptor := aggregate.Descriptor
		paths[filepath.Join(jobsDir(c.stateDir, descriptor.ChildSessionID), "jobs.jsonl")] = struct{}{}
		receivers[id] = watch.ReceiverSnapshot{
			SessionID:         descriptor.ChildSessionID,
			TranscriptRef:     descriptor.TranscriptRef,
			PermanentlyClosed: !aggregate.Resumable && aggregate.Phase == delegatestore.PhaseClosed,
		}
	}
	storePaths := make([]string, 0, len(paths))
	for path := range paths {
		storePaths = append(storePaths, path)
	}
	slices.Sort(storePaths)
	return watch.BootstrapSnapshot{
		StateDir:      c.stateDir,
		CheckReplay:   c.CheckWatchReplay,
		StorePaths:    storePaths,
		ReceiverByID:  receivers,
		AttentionOpen: c.attentionOpen,
		Now:           c.now,
	}
}

// Mutations and matched sends share the enqueue fence with subtree stop. A
// send fills in its cursor when persistence chooses the exact pending head.
func (jm *jobManager) admitWatchProducer(cfg *watchConfig) (*delegateWatchReceipt, error) {
	if !cfg.boundToDelegateRun() {
		return nil, nil
	}
	jm.mu.Lock()
	c, _ := jm.watchTree.(*delegateTreeController)
	jm.mu.Unlock()
	if c == nil {
		return nil, errDelegateStaleLease
	}
	return c.BeginWatchEnqueue(cfg.sourceDelegateID, cfg.sourceGeneration, cfg.receiverDelegateID, "", 0, false)
}

// A clear losing to finish rechecks the original lease. If the run closed,
// its detached frames belong to handoff, never to this clear or a successor.
func (jm *jobManager) admitWatchClear(cfg *watchConfig) (*delegateWatchReceipt, error) {
	for {
		receipt, err := jm.admitWatchProducer(cfg)
		if seal, ok := errors.AsType[delegateFinalizingError](err); ok {
			<-seal.released
			continue
		}
		if errors.Is(err, errDelegateStaleLease) {
			return nil, nil
		}
		return receipt, err
	}
}

func (c *delegateTreeController) releaseWatchEnqueueLocked(receipt *delegateWatchReceipt) {
	delete(c.watchEnqueues, receipt.token)
	if c.stop != nil {
		delete(c.stop.watchEnqueues, receipt.token)
	}
	if receipt.enqueued != nil {
		close(receipt.enqueued)
		receipt.enqueued = nil
	}
}

// The caller holds c.mu through the subsequent finish decision. Removing the
// seal on return leaves failed or suppressed finishes open for new producers.
func (c *delegateTreeController) drainWatchProducersLocked(lease delegateLease) {
	_, live, err := c.exactLeaseLocked(lease)
	for err == nil && live.binding.watchSeal != nil {
		released := live.binding.watchSeal
		c.mu.Unlock()
		<-released
		c.mu.Lock()
		_, live, err = c.exactLeaseLocked(lease)
	}
	if err != nil {
		return
	}
	binding := live.binding
	var pending []<-chan struct{}
	for _, receipt := range c.watchEnqueues {
		if receipt.sourceDelegateID == lease.delegateID && receipt.sourceGeneration == lease.generation {
			if receipt.enqueued == nil {
				receipt.enqueued = make(chan struct{})
			}
			pending = append(pending, receipt.enqueued)
		}
	}
	if len(pending) == 0 {
		return
	}
	binding.watchSeal = make(chan struct{})
	c.mu.Unlock()
	for _, done := range pending {
		<-done
	}
	c.mu.Lock()
	close(binding.watchSeal)
	binding.watchSeal = nil
}

// A successor waits for the source journal handoff, never for the receiver.
// The controller retains the journal identity even if the source runtime exits.
type delegateWatchRunEnd struct {
	lease    delegateLease
	source   *jobManager
	released chan struct{}
	ready    bool
	attempt  int
}

func (c *delegateTreeController) handingOffWatchesLocked(id string) bool {
	end := c.watchRunEnds[id]
	return end != nil && end.released != nil
}

func (c *delegateTreeController) reserveWatchRunEndLocked(lease delegateLease) func() {
	id := lease.delegateID
	agg := c.durable[id]
	if agg == nil || agg.Generation != lease.generation || agg.CurrentRunOpen || c.stopCoversLocked(id) || c.handingOffWatchesLocked(id) {
		return nil
	}
	end := &delegateWatchRunEnd{lease: lease, released: make(chan struct{})}
	if live := c.live[id]; live != nil && live.runtime != nil {
		end.source = live.runtime.jobManager
	}
	if c.watchRunEnds == nil {
		c.watchRunEnds = make(map[string]*delegateWatchRunEnd)
	}
	c.watchRunEnds[id] = end
	c.evidenceVersion++
	return func() { c.finishWatchRun(end) }
}

// WithStore pins the writer across close and reopen. A resident manager also
// serializes this callback with live watch mutations; a cold journal needs no
// runtime and a missing journal has no watch to end.
func (c *delegateTreeController) withDelegateWatchSource(id string, use func(*jobManager) error) error {
	return c.withWatchSourceWriter(id, true, use)
}

func (c *delegateTreeController) withWatchSourceWriter(id string, mutation bool, use func(*jobManager) error) error {
	c.mu.Lock()
	sessionID := c.rootSessionID
	var resident *jobManager
	if id == "" {
		if c.rootRuntime != nil {
			resident = c.rootRuntime.jobManager
		}
	} else {
		agg := c.durable[id]
		if agg == nil {
			c.mu.Unlock()
			return errDelegateNotControllable
		}
		sessionID = agg.Descriptor.ChildSessionID
		if live := c.live[id]; live != nil && live.runtime != nil {
			resident = live.runtime.jobManager
		} else if end := c.watchRunEnds[id]; end != nil {
			resident = end.source
		}
	}
	c.mu.Unlock()
	path := filepath.Join(jobsDir(c.stateDir, sessionID), "jobs.jsonl")
	journal, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if resident == nil && mutation {
		if evidence, ok := c.shellEvidence.Cached(path, journal); ok && evidence.WatchFree {
			return nil
		}
	}
	if resident != nil && mutation {
		defer resident.publishWatchActivity()
		defer resident.beginWatchPersistence()()
	}
	return jobstore.WithStore(path, func(store *jobstore.Store) error {
		if resident != nil && resident.store == store {
			resident.mu.Lock()
			closing := resident.closing
			resident.mu.Unlock()
			if mutation || !closing {
				return use(resident)
			}
		}
		jm := &jobManager{
			sessionID: sessionID, store: store, now: c.now, watchTree: c,
			appendEvent: store.Append, appendEvents: store.AppendBatch,
		}
		if !mutation {
			if err := jm.restoreWatchSendPending(); err != nil {
				return err
			}
		}
		return use(jm)
	})
}

// The source persistence turn spans the decision, the verified pending append
// and the clear. Retrying from either durable prefix uses the same notice slot.
func (c *delegateTreeController) endRunWatches(jm *jobManager, lease delegateLease) error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	clears := watch.ClearEventsForRecords(watches, jm.now(), "auto_removed_terminal", func(w *jobstore.WatchRecord) bool {
		return w.StableReceiver && w.SourceDelegateID == lease.delegateID && w.SourceDelegateGeneration > 0 && w.SourceDelegateGeneration <= lease.generation &&
			w.OwnerSessionID == jm.sessionID && w.VisibleSessionID == jm.sessionID
	})
	sends, err := jm.store.LoadWatchSends()
	if err != nil {
		return err
	}
	for _, event := range clears {
		w := watches[event.WatchID]
		if !w.NotifyOnRunEnd {
			continue
		}
		silent, issued, high := sends.RunEnd(w)
		if !silent || issued {
			continue
		}
		if err := c.enqueueWatchRunEnd(jm, w, high); err != nil {
			return err
		}
	}
	if err := jm.appendWatchRegistryEvents(clears); err != nil {
		return err
	}
	sends, err = jm.store.LoadWatchSends()
	if err != nil {
		return err
	}
	// Also detach a registration whose clear committed despite an error. A
	// concurrent publisher still owns its original config and pending cursor.
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for key, cfg := range jm.watches.All() {
		w := watches[cfg.watchID]
		if w == nil || w.Generation != cfg.generation || !cfg.boundToDelegateRun() || cfg.sourceDelegateID != lease.delegateID || cfg.sourceGeneration > lease.generation {
			continue
		}
		jm.detachWatchConfigSnapshotLocked(watchConfigTerminalSnapshot{key: key, cfg: cfg, endReason: "auto_removed_terminal"})
		for k, state := range sends.Pending {
			if state.EndNotice && k.WatchID == cfg.watchID && k.WatchGeneration == cfg.generation && cfg.pending[k] == nil {
				if cfg.pending == nil {
					cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
				}
				cfg.pending[k] = state
				cfg.pendingOrder = append(cfg.pendingOrder, k)
			}
		}
		if len(cfg.pending) != 0 {
			jm.rememberDetachedPendingLocked(cfg)
		}
	}
	return nil
}

func (c *delegateTreeController) enqueueWatchRunEnd(jm *jobManager, w *jobstore.WatchRecord, high uint64) error {
	if high == math.MaxUint64 {
		return errors.New("delegate watch update sequence exhausted")
	}
	verb := "finished"
	c.mu.Lock()
	agg := c.durable[w.SourceDelegateID]
	if agg != nil && agg.Generation == w.SourceDelegateGeneration && agg.LatestOutcome != nil && agg.LatestOutcome.Status == delegatestore.OutcomeStopped {
		verb = "stopped"
	}
	c.mu.Unlock()
	trigger := fmt.Sprintf("watch ended: delegate %s run %d %s without sending a watch frame. Register a new watch to follow another run.", w.SourceDelegateID, w.SourceDelegateGeneration, verb)
	cfg := detachedWatchConfig(w)
	cfg.nextUpdateSeq, cfg.note = high, w.Note
	d := jm.watchSendSnapshot(cfg, w.SourceDelegateID, trigger, events.SessionEvent{SessionID: jm.sessionID})
	d.endNotice = true
	state := jm.snapshotWatchSendFrame(d).pendingState(w.SendTo)
	// The source writer still holds the armed registration. Recovery can owe
	// its notice even after a newer run has taken the live enqueue lease.
	c.mu.Lock()
	agg = c.durable[w.SourceDelegateID]
	if agg == nil || agg.Generation < w.SourceDelegateGeneration || agg.Generation == w.SourceDelegateGeneration && agg.CurrentRunOpen {
		c.mu.Unlock()
		return errDelegateStaleLease
	}
	if c.closing || c.stopIntersectsWatchLocked(w.SourceDelegateID, w.ReceiverDelegateID) {
		c.mu.Unlock()
		return errDelegateTargetBusy
	}
	receipt := c.beginWatchEnqueueLocked(w.SourceDelegateID, w.SourceDelegateGeneration, w.ReceiverDelegateID, state.DeliveryID, state.UpdateSeq)
	c.mu.Unlock()
	if err := jm.appendWatchSendEvents([]jobstore.Event{{Kind: jobstore.EventWatchSendPending, TS: jm.now(), WatchSend: &state}}); err != nil {
		receipt.Abort()
		return err
	}
	// No publisher owns this frame yet. Release the receipt even when a packet
	// still blocks publication: stop must not wait for a receiver's next turn.
	promoted, err := jm.verifyStableWatchEnqueue(receipt, state)
	if promoted {
		jm.releaseStableWatchReceipt(state.DeliveryID)
	} else {
		receipt.Abort()
	}
	return err
}

// Bootstrap has exclusive controller ownership. An open run only proves that
// earlier generations ended. A journal can contain a registration but no send.
func (c *delegateTreeController) repairWatchRunEnds() error {
	for id, agg := range c.durable {
		generation := agg.Generation
		if agg.CurrentRunOpen && generation > 0 {
			generation--
		}
		if generation == 0 {
			continue
		}
		end := &delegateWatchRunEnd{lease: leaseForRun(id, generation), ready: true}
		if err := c.withDelegateWatchSource(id, func(jm *jobManager) error {
			if err := c.endRunWatches(jm, end.lease); err != nil {
				return err
			}
			pending, err := end.pending(jm)
			if pending {
				c.watchRunEnds[id] = end
			}
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (c *delegateTreeController) finishWatchRun(end *delegateWatchRunEnd) {
	id := end.lease.delegateID
	var pending bool
	err := c.withDelegateWatchSource(id, func(jm *jobManager) error {
		if err := c.endRunWatches(jm, end.lease); err != nil {
			return err
		}
		var err error
		pending, err = end.pending(jm)
		return err
	})
	if err != nil {
		c.retryWatchRunEnd(end)
		return
	}
	c.mu.Lock()
	close(end.released)
	end.released = nil
	end.ready = pending
	if !pending {
		delete(c.watchRunEnds, id)
	}
	c.evidenceVersion++
	root := c.rootRuntime
	wake := pending || len(c.durable[id].PendingAttention) != 0
	c.mu.Unlock()
	c.retirementChanged()
	if wake && root != nil {
		root.notify()
	}
}

// A newer finish can take over a source's older heads. No open successor's
// frames belong to this drain, even when it reuses the same public target.
func (end *delegateWatchRunEnd) owns(state *jobstore.WatchSendState, sessionID string) bool {
	return state != nil && state.StableReceiver && state.Key.VisibleSessionID == sessionID &&
		state.SourceDelegateID == end.lease.delegateID && state.SourceDelegateGeneration != 0 && state.SourceDelegateGeneration <= end.lease.generation
}

func (end *delegateWatchRunEnd) pending(jm *jobManager) (bool, error) {
	sends, err := jm.store.LoadWatchSends()
	if err != nil {
		return false, err
	}
	for _, state := range sends.Pending {
		if end.owns(state, jm.sessionID) {
			return true, nil
		}
	}
	return false, nil
}

func (c *delegateTreeController) retryWatchRunEnd(end *delegateWatchRunEnd) {
	c.mu.Lock()
	defer c.mu.Unlock()
	root := c.rootRuntime
	if root == nil || c.closing || c.watchRunEnds[end.lease.delegateID] != end {
		return
	}
	delay := backoff.Delay(end.attempt, backoff.InitialDelay, backoff.MaxDelay)
	end.attempt++
	root.sclock().AfterFunc(delay, func() {
		c.mu.Lock()
		if c.closing || c.watchRunEnds[end.lease.delegateID] != end {
			c.mu.Unlock()
			return
		}
		if end.released == nil {
			end.ready = true
			c.mu.Unlock()
			root.notify()
			return
		}
		c.mu.Unlock()
		// The root may be waiting in delegate_send for this handoff. Retry
		// only the source write here, so stop can join it like any producer.
		receipt, err := c.BeginWatchEnqueue(end.lease.delegateID, end.lease.generation, "", "", 0, true)
		if err != nil {
			c.retryWatchRunEnd(end)
			return
		}
		defer receipt.Abort()
		c.finishWatchRun(end)
	})
}

func (c *delegateTreeController) watchRunWakeOwed(s *Session) bool {
	if c == nil || c.rootRuntime != s {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, end := range c.watchRunEnds {
		if end.ready {
			return true
		}
	}
	return false
}

func (c *delegateTreeController) drainWatchRunEnds() bool {
	c.mu.Lock()
	var work []*delegateWatchRunEnd
	for _, end := range c.watchRunEnds {
		if end.ready {
			end.ready = false
			work = append(work, end)
		}
	}
	c.mu.Unlock()
	var delivered bool
	for _, end := range work {
		id := end.lease.delegateID
		var pending, retry bool
		err := c.withWatchSourceWriter(id, false, func(jm *jobManager) error {
			settled, err := jm.retryStableWatchSettlements()
			if err != nil || !settled {
				pending, retry = true, true
				return err
			}
			for _, head := range jm.pendingWatchSendDeliveries() {
				if !end.owns(&head.state, jm.sessionID) {
					continue
				}
				c.mu.Lock()
				blocked := head.state.EndNotice && c.watchBlockedByResultLocked(id, head.state.SourceDelegateGeneration, head.state.ReceiverDelegateID)
				c.mu.Unlock()
				if blocked {
					continue
				}
				handed, err := jm.deliverPendingWatchSend(head.cfg, head.state, false)
				delivered = delivered || handed
				if err != nil {
					jm.releaseStableWatchReceipt(head.state.DeliveryID)
					return err
				}
				retry = retry || !handed
			}
			pending, err = end.pending(jm)
			return err
		})
		if err != nil || retry && pending {
			c.retryWatchRunEnd(end)
		} else if !pending {
			c.mu.Lock()
			if c.watchRunEnds[id] == end {
				delete(c.watchRunEnds, id)
				c.evidenceVersion++
			}
			c.mu.Unlock()
			c.retirementChanged()
		}
	}
	return delivered
}

// The stop fence excludes new work at either endpoint. Keep it in place while
// the source journals are pinned, without holding the controller over I/O.
func (c *delegateTreeController) discardStoppedWatchesLocked(stop *delegateStopState) error {
	receivers := make(map[string]string, len(stop.members))
	sources := make([]string, 0, len(stop.members)+1)
	for id := range stop.members {
		desc := c.durable[id].Descriptor
		receivers[id] = desc.ChildSessionID
		sources = append(sources, id)
		// Direct watches cross one parent-child edge. Only the subtree
		// root's parent can be a source outside the stopped subtree.
		if _, inside := stop.members[desc.ParentDelegateID]; !inside {
			sources = append(sources, desc.ParentDelegateID)
		}
	}
	stop.cleaningWatches = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		stop.cleaningWatches = false
		c.signalStopProgressLocked()
	}()
	slices.Sort(sources)
	for _, id := range sources {
		if err := c.withDelegateWatchSource(id, func(jm *jobManager) error {
			return jm.discardStoppedWatchReceivers(id, receivers)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (jm *jobManager) discardStoppedWatchReceivers(sourceID string, receivers map[string]string) error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	sends, err := jm.store.LoadWatchSends()
	if err != nil {
		return err
	}
	// A root parent has no run lease. Discard its pre-stop frames but leave
	// the registration in place for new events after the stop.
	covered := func(s jobstore.WatchSendState) bool {
		return s.StableReceiver && s.SourceDelegateID == sourceID && (s.SourceDelegateGeneration == 0) == (sourceID == "") &&
			s.Key.VisibleSessionID == jm.sessionID && s.ReceiverSessionID != "" && receivers[s.ReceiverDelegateID] == s.ReceiverSessionID
	}
	registered := func(w *jobstore.WatchRecord) bool {
		return sourceID != "" && w.StableReceiver && w.SourceDelegateID == sourceID && w.SourceDelegateGeneration != 0 &&
			w.OwnerSessionID == jm.sessionID && w.VisibleSessionID == jm.sessionID &&
			w.ReceiverSessionID != "" && receivers[w.ReceiverDelegateID] == w.ReceiverSessionID
	}
	// A detached frame can outlive its registration. Settle each such head
	// independently, without the diagnostic notification of an ordinary drop.
	now := jm.now()
	var events []jobstore.Event
	for _, head := range sends.Pending {
		if covered(*head) {
			dropped := *head
			dropped.DiagnosticReason = "receiver_stopped"
			events = append(events, jobstore.Event{Kind: jobstore.EventWatchSendDropped, TS: now, WatchSend: &dropped})
		}
	}
	clears := watch.ClearEventsForRecords(watches, now, "auto_removed_terminal", registered)
	if err := jm.appendWatchRegistryEvents(append(events, clears...)); err != nil {
		return err
	}

	// A previous attempt may already have committed its rows before failing.
	// Reconcile the resident state even when this pass appended nothing.
	for _, pending := range jm.pendingWatchSendDeliveries() {
		s := pending.state
		if covered(s) {
			jm.removePendingWatchSend(pending.cfg, s.Key, s.UpdateSeq)
			jm.forgetStableWatchSettlementRetry(s)
			jm.releaseStableWatchReceipt(s.DeliveryID)
			jm.watchTree.ForgetWatchCause(watch.StableAttentionID(s))
		}
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for key, cfg := range jm.watches.All() {
		if w := watches[cfg.watchID]; w != nil && w.Generation == cfg.generation && registered(w) {
			jm.detachWatchConfigSnapshotLocked(watchConfigTerminalSnapshot{key: key, cfg: cfg, endReason: "auto_removed_terminal"})
		}
	}
	return nil
}

func (s *Session) configureStableWatchOnSource(sourcePublic string, binding delegateWatchSourceBinding, a watch.Request) (watch.Result, error) {
	if s == nil || binding.runtime == nil || binding.runtime.jobManager == nil || s.delegateController == nil {
		return watch.Result{}, errors.New("source_not_watchable: stable watch source is unavailable")
	}
	a.Source = sourcePublic
	a.Target = watch.Caller
	a.ReceiverSessionID = s.ID()
	a.ReceiverDelegateID = s.owningDelegateID
	a.StableReceiver = true
	a.ReceiverSendInternal = true
	if binding.lease != nil {
		a.SourceDelegateID = binding.lease.delegateID
		a.SourceGeneration = binding.lease.generation
	}
	return binding.runtime.jobManager.configureWatch(a)
}

func (s *Session) configureDescendantReceiverWatch(a watch.Request) (watch.Result, bool, error) {
	if s == nil || !strings.HasPrefix(a.Target, "job_") {
		return watch.Result{}, false, nil
	}
	ownerJM, ownerSess, _, _, ok := s.resolveDescendantJobOwner(a.Target)
	if !ok || ownerJM == nil || ownerSess == nil {
		return watch.Result{}, false, nil
	}
	childArgs := a
	childArgs.ReceiverSessionID = s.ID()
	childArgs.ReceiverDelegateID = ""
	childArgs.ReceiverNotify = func(n delivery.JobNotification) { s.jobNotifs.enqueueAndNotify(n, s.notify) }
	childArgs.ReceiverHoldWake = func() func() { return s.jobNotifs.holdWake(s.notify) }
	res, err := ownerJM.configureWatch(childArgs)
	return res, true, err
}

func (s *Session) watchListToolResultWithDescendantReceivers(local watch.ListResult) watch.ListResult {
	for _, child := range s.watchHolderSessions() {
		descendant := child.jobManager.watchListToolResultForReceiverShapes(s.ID(), s.owningDelegateID)
		local.Watches = append(local.Watches, descendant.Watches...)
		local.RecentWatches = append(local.RecentWatches, descendant.RecentWatches...)
	}
	return watch.MergeRows(local, watchHistoryCap)
}

func (s *Session) inspectDescendantReceiverWatchByID(watchID string) (watch.InspectResult, bool) {
	for _, child := range s.watchHolderSessions() {
		if inspect, ok := child.jobManager.inspectReceiverWatchByIDShapes(watchID, s.ID(), s.owningDelegateID); ok {
			return inspect, true
		}
	}
	return watch.InspectResult{}, false
}

func (s *Session) clearStableReceiverWatchByID(watchID string) (watch.Result, bool, error) {
	for _, child := range s.watchHolderSessions() {
		if _, ok := child.jobManager.inspectReceiverWatchByID(watchID, s.ID(), s.owningDelegateID); !ok {
			continue
		}
		res, err := child.jobManager.clearReceiverWatchByID(watchID, s.ID(), s.owningDelegateID)
		return res, true, err
	}
	return watch.Result{}, false, nil
}

func (s *Session) receiverWatchAnywhereByID(watchID string) (receiverSessionID, receiverDelegateID string, found bool) {
	if s == nil || watchID == "" {
		return "", "", false
	}
	if s.jobManager != nil {
		if receiverSession, receiverDelegate, ok := s.jobManager.watchReceiverIdentity(watchID); ok {
			return receiverSession, receiverDelegate, true
		}
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager == s.jobManager {
			continue
		}
		if receiverSession, receiverDelegate, ok := holder.jobManager.watchReceiverIdentity(watchID); ok {
			return receiverSession, receiverDelegate, true
		}
	}
	return "", "", false
}

func (s *Session) jobManagerHoldingWatch(watchID string) *jobManager {
	if s == nil || watchID == "" {
		return nil
	}
	holders := make([]*jobManager, 0, 2)
	if s.jobManager != nil {
		holders = append(holders, s.jobManager)
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager != s.jobManager {
			holders = append(holders, holder.jobManager)
		}
	}
	for _, holder := range holders {
		if _, _, found := holder.watchReceiverIdentity(watchID); found {
			return holder
		}
	}
	return nil
}

func (s *Session) stableWatchSourceSessions() []*Session {
	if s == nil || s.delegateController == nil {
		return s.liveDescendantSessions()
	}
	return s.delegateController.watchSourceSessions()
}

func (s *Session) watchHolderSessions() []*Session {
	if s == nil {
		return nil
	}
	sessionSeen := make(map[*Session]struct{})
	var sessions []*Session
	add := func(session *Session) {
		if session == nil {
			return
		}
		if _, ok := sessionSeen[session]; ok {
			return
		}
		sessionSeen[session] = struct{}{}
		sessions = append(sessions, session)
	}
	addTree := func(root *Session) {
		add(root)
		for _, descendant := range root.liveDescendantSessions() {
			add(descendant)
		}
	}
	for _, source := range s.stableWatchSourceSessions() {
		addTree(source)
	}
	addTree(s)
	managerSeen := make(map[*jobManager]struct{})
	out := make([]*Session, 0, len(sessions))
	for _, session := range sessions {
		if session.jobManager == nil {
			continue
		}
		if _, ok := managerSeen[session.jobManager]; ok {
			continue
		}
		managerSeen[session.jobManager] = struct{}{}
		out = append(out, session)
	}
	return out
}

func (s *Session) liveWatchesDeliveringToDelegate(delegateID string) []watch.Summary {
	if s == nil || delegateID == "" || s.delegateController == nil {
		return nil
	}
	receiverKeys := s.delegateController.subtreeReceiverKeysForDelegate(delegateID)
	if len(receiverKeys) == 0 {
		return nil
	}
	var entries []watch.Summary
	for _, holder := range s.watchHolderSessions() {
		for _, key := range receiverKeys {
			entries = append(entries, holder.jobManager.liveWatchSummariesForReceiver(key.sessionID, key.delegateID)...)
		}
	}
	slices.SortStableFunc(entries, watch.CompareSummaries)
	return entries
}

func (s *Session) liveDescendantSessions() []*Session {
	if s == nil {
		return nil
	}
	var out []*Session
	for _, child := range s.liveSubagentSessions() {
		out = append(out, child)
		out = append(out, child.liveDescendantSessions()...)
	}
	return out
}
