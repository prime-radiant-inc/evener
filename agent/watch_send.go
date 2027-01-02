package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

func (jm *jobManager) snapshotWatchSendFrames(deliveries []watchSendDelivery) []watchSendDelivery {
	for i := range deliveries {
		deliveries[i] = jm.snapshotWatchSendFrame(deliveries[i])
	}
	return deliveries
}

func (jm *jobManager) snapshotWatchSendFrame(d watchSendDelivery) watchSendDelivery {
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
func (jm *jobManager) recordWatchSend(d watchSendDelivery, terminalEvents ...[]jobstore.Event) (state jobstore.WatchSendState, cfg *watchConfig, ok bool, err error) {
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
	target, terr := watch.ResolveSendTarget(d.send.To, d.watchedIdentity)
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
func (jm *jobManager) recordWatchSendsAndKick(deliveries []watchSendDelivery) {
	_ = jm.recordWatchSendsAndKickErr(deliveries)
}

func (jm *jobManager) recordWatchSendsAndKickErr(deliveries []watchSendDelivery) error {
	tokens, recorded, err := jm.recordWatchSends(deliveries)
	// A queued token wakes the owner by itself; a kick is what covers a
	// recorded send that queued nothing.
	if queued := jm.enqueueNotifications(tokens); recorded && !queued {
		jm.kick()
	}
	return err
}

// recordWatchSends is the durable half of recordWatchSendsAndKick: it persists
// every fired send and RETURNS the caller wake tokens rather than queueing
// them, so a caller with more to say about the same event can wake the owner
// once for all of it. recorded reports whether anything was persisted at all —
// with tokens empty, that is what still owes the owner a kick.
// The first error is returned after every send has been attempted.
func (jm *jobManager) recordWatchSends(deliveries []watchSendDelivery) (tokens []delivery.JobNotification, recorded bool, err error) {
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

func (jm *jobManager) deliverPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState, ensurePending bool) (bool, error) {
	if !jm.claimWatchSendDelivery(state.DeliveryID) {
		return false, nil
	}
	defer jm.releaseWatchSendDeliveryClaim(state.DeliveryID)
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return false, nil
	}
	if state.StableReceiver {
		return jm.deliverStableWatchSend(cfg, state, ensurePending)
	}
	if ensurePending {
		if err := jm.appendWatchSendPendingState(cfg, state); err != nil {
			return false, err
		}
	}
	return false, jm.dropWatchSend(state, cfg, "retired loose watch receiver")
}

func (jm *jobManager) dropWatchSend(state jobstore.WatchSendState, cfg *watchConfig, reason string) error {
	return jm.dropWatchSendWithLineage(state, cfg, reason, nil)
}

// dropWatchSendWithLineage is dropWatchSend whose diagnostic carries lineage.
func (jm *jobManager) dropWatchSendWithLineage(state jobstore.WatchSendState, cfg *watchConfig, reason string, lineage *provenance.Causal) error {
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return nil
	}
	if state.StableReceiver && jm.watchTree != nil {
		jm.watchTree.ForgetWatchCause(watch.StableAttentionID(state))
	}
	dropped := state
	dropped.DiagnosticReason = delivery.LimitWatchText(reason, watchReadErrorMaxChars)
	if err := jm.appendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendDropped,
		TS:        jm.now(),
		WatchSend: &dropped,
	}}); err != nil {
		if reason != "" {
			jm.enqueueWatchNotifications([]delivery.JobNotification{
				watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send dropped state failed: "+delivery.LimitWatchText(err.Error(), watchReadErrorMaxChars)),
			})
		}
		return err
	}
	jm.removePendingWatchSend(cfg, dropped.Key, dropped.UpdateSeq)
	jm.releaseStableWatchReceipt(dropped.DeliveryID)
	if reason == "" {
		return nil // A scope change must not wake the Manager with the revoked identity.
	}
	diagnostic := watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send failed: delivery_id="+state.DeliveryID+": "+dropped.DiagnosticReason)
	diagnostic.Provenance = provenance.Clone(lineage)
	jm.enqueueWatchNotifications([]delivery.JobNotification{diagnostic})
	return nil
}

func (jm *jobManager) deliverStableWatchSend(cfg *watchConfig, state jobstore.WatchSendState, ensurePending bool) (bool, error) {
	tree := jm.watchTree
	if tree == nil {
		return false, errors.New("stable watch controller is unavailable")
	}
	receipt, err := tree.AcquireWatch(state)
	if err != nil || receipt == nil {
		jm.releaseStableWatchReceipt(state.DeliveryID)
		return false, err
	}
	jm.rememberStableWatchReceipt(state.DeliveryID, receipt)
	defer receipt.Park()
	folded, err := jm.store.LoadWatchSends()
	// A detached root-parent notice can survive a refused first append only
	// in memory. Retry under the receipt, never over a pending or settled row.
	if err == nil && ensurePending && state.EndNotice && cfg.sourcePublic == "parent" &&
		state.SourceDelegateID == "" && state.SourceDelegateGeneration == 0 && !folded.HasSend(state.Key) {
		if err = jm.appendWatchSendPendingState(cfg, state); err == nil {
			folded, err = jm.store.LoadWatchSends()
		}
	}
	if err != nil {
		jm.releaseStableWatchReceipt(state.DeliveryID)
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
			jm.releaseStableWatchReceipt(state.DeliveryID)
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
		jm.releaseStableWatchReceipt(state.DeliveryID)
		return false, errors.New("stable watch delivery is not the durable pending head")
	}
	if !pending.StableReceiver || pending.ReceiverSessionID != state.ReceiverSessionID || pending.ReceiverDelegateID != state.ReceiverDelegateID ||
		pending.SourceDelegateID != state.SourceDelegateID || pending.SourceDelegateGeneration != state.SourceDelegateGeneration || pending.EndNotice != state.EndNotice {
		jm.releaseStableWatchReceipt(state.DeliveryID)
		return false, errDelegateStaleLease
	}
	action, err := tree.CheckWatchReplay(jm.store, state)
	if err != nil || action == watch.Defer {
		jm.releaseStableWatchReceipt(state.DeliveryID)
		return false, err
	}
	if action == watch.DropObsolete {
		return false, jm.dropWatchSend(state, cfg, watch.ObsoleteReason)
	}
	// Refresh the verified journal head, never an unvalidated cached copy.
	state = *pending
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
		if err := jm.appendWatchSendEvents([]jobstore.Event{{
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

func (jm *jobManager) hasUnsettledWatchSend(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Unsettled(deliveryID)
}

func (jm *jobManager) noteUnsettledWatchSend(cfg *watchConfig, state jobstore.WatchSendState, unarmed bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.watchSends.NoteUnsettled(watch.Settlement[*watchConfig]{Config: cfg, State: state, Unarmed: unarmed})
}

// armAcceptedStableWatchFrame arms the attention of a frame the receiver has
// durably taken. A failed arm notes the frame like a failed acknowledgement:
// while it stays pending a redelivery re-arms it, and once a replacement
// coalesces over it the settlement retry arms and acknowledges it.
func (jm *jobManager) armAcceptedStableWatchFrame(receiver watch.FrameTarget, cfg *watchConfig, state jobstore.WatchSendState, attentionID string) error {
	err := jm.armStableWatchFrame(receiver, attentionID)
	if err != nil {
		jm.noteUnsettledWatchSend(cfg, state, true)
	}
	return err
}

// armStableWatchFrame arms a stable watch frame's attention on its receiver,
// failing as stableWatchArmFailure says when a test sets it.
func (jm *jobManager) armStableWatchFrame(receiver watch.FrameTarget, attentionID string) error {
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
func (jm *jobManager) renderWatchSendFrame(cfg *watchConfig, state jobstore.WatchSendState) string {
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
func (jm *jobManager) rememberRenderedWatchSendFrame(cfg *watchConfig, rendered jobstore.WatchSendState) {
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

func (jm *jobManager) isCurrentPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.isCurrentPendingWatchSendLocked(cfg, state)
}

func (jm *jobManager) isCurrentPendingWatchSendLocked(cfg *watchConfig, state jobstore.WatchSendState) bool {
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

func (jm *jobManager) rememberUnpersistedTerminalPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState) {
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

func (jm *jobManager) isCurrentWatchSendDelivery(d watchSendDelivery) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.isCurrentWatchSendDeliveryLocked(d)
}

func (jm *jobManager) isCurrentWatchSendDeliveryLocked(d watchSendDelivery) bool {
	if d.cfg == nil || d.cfg.generation != d.generation || (d.cfg.rejectingDelivery && !d.allowAfterTerminalExpiry) || jm.closing {
		return false
	}
	if d.allowAfterTerminalExpiry {
		return jm.watches.IsDetached(d.cfg)
	}
	return jm.watches.Get(d.key) == d.cfg
}

func (jm *jobManager) persistPendingWatchSend(state jobstore.WatchSendState, d watchSendDelivery, terminalEvents ...[]jobstore.Event) (jobstore.WatchSendState, bool, error) {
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
	enqueueReceipt, err := jm.beginStableWatchEnqueue(record.State, d.admission)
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
	if err := jm.appendWatchSendEvents(record.Events(teardownEvents)); err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+delivery.LimitWatchText(err.Error(), watchReadErrorMaxChars)),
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
		diagnostic := watchSendDiagnosticNotification(evicted.Key.WatchID, evicted.Key.ResolvedWatchedIdentity, "watch send evicted: "+evicted.TriggerIdentity)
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
func (jm *jobManager) verifyStableWatchEnqueue(enqueueReceipt watch.Reservation, persisted jobstore.WatchSendState) (completed bool, err error) {
	if enqueueReceipt == nil {
		return false, nil
	}
	jm.observeWatchReceiptBoundary()
	deliveryReceipt, err := enqueueReceipt.Promote()
	if err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			watchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+delivery.LimitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
		return false, err
	}
	jm.rememberStableWatchReceipt(persisted.DeliveryID, deliveryReceipt)
	defer deliveryReceipt.Park()
	folded, err := jm.store.LoadWatchSends()
	if err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			watchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+delivery.LimitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
		return true, err
	}
	pending := folded.Pending[persisted.Key]
	if pending == nil || pending.DeliveryID != persisted.DeliveryID || pending.UpdateSeq != persisted.UpdateSeq {
		verr := errors.New("stable watch pending frame did not survive durable refold")
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			watchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+delivery.LimitWatchText(verr.Error(), watchReadErrorMaxChars)),
		})
		return true, verr
	}
	return true, nil
}

func (jm *jobManager) beginWatchPersistence() func() {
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

func (jm *jobManager) beginStableWatchEnqueue(state jobstore.WatchSendState, admission *delegateWatchReceipt) (watch.Reservation, error) {
	if !state.StableReceiver {
		return nil, nil
	}
	if jm.watchTree == nil {
		return nil, errors.New("stable watch controller is unavailable")
	}
	jm.observeWatchReceiptBoundary()
	if admission != nil {
		c := admission.controller
		c.mu.Lock()
		admission.deliveryID, admission.updateSeq = state.DeliveryID, state.UpdateSeq
		c.mu.Unlock()
		return admission, nil
	}
	return jm.watchTree.ReserveWatch(state)
}

type watchSendPendingRecord struct {
	cfg *watchConfig
	watch.PendingPlan
}

func (jm *jobManager) planWatchSendPending(state jobstore.WatchSendState, d watchSendDelivery) watchSendPendingRecord {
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
func (jm *jobManager) commitWatchSendPendingRecord(record watchSendPendingRecord, detached bool) {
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
func (jm *jobManager) releaseWatchSendReservation(record watchSendPendingRecord) {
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
func (jm *jobManager) storeWatchSendPendingRecord(record watchSendPendingRecord, detached bool) (release string) {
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

func (jm *jobManager) removePendingWatchSend(cfg *watchConfig, key jobstore.WatchSendKey, updateSeq uint64) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	removePendingWatchSendLocked(cfg, key, updateSeq)
	jm.forgetTerminalFlushIfEmptyLocked(cfg)
}

func (jm *jobManager) removeRuntimePendingWatchSend(state jobstore.WatchSendState) {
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

func (jm *jobManager) forgetTerminalFlushIfEmptyLocked(cfg *watchConfig) {
	if cfg == nil || cfg.terminalDeliveryPending || len(cfg.pending) != 0 {
		return
	}
	jm.watches.UnmarkDetached(cfg)
}

func (jm *jobManager) rememberDetachedPendingLocked(cfg *watchConfig) {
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

func (jm *jobManager) rollbackWatchConfigSnapshotsRejecting(targets []watchConfigTerminalSnapshot) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	rollbackWatchConfigSnapshotsRejectingLocked(jm, targets)
}

func rollbackWatchConfigSnapshotsRejectingLocked(jm *jobManager, targets []watchConfigTerminalSnapshot) {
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
func (t watchTeardown) rollbackLocked(jm *jobManager) {
	rollbackWatchConfigSnapshotsRejectingLocked(jm, t.targets)
	rollbackWatchConfigsRejectingLocked(jm, t.detachedCfgs)
}

func (t watchTeardown) rollback(jm *jobManager) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	t.rollbackLocked(jm)
}

func (jm *jobManager) closeWatchConfigSnapshots(targets []watchConfigTerminalSnapshot) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, target := range targets {
		closeWatchConfig(target.cfg)
	}
}

func (jm *jobManager) detachWatchConfigSnapshots(targets []watchConfigTerminalSnapshot) {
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
func (jm *jobManager) detachWatchConfigSnapshotLocked(target watchConfigTerminalSnapshot) bool {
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

// A detached delegate frame belongs to its finished run. Neither a successor
// using the same public key nor a later clear owns its delivery.
func (jm *jobManager) detachedWatchSendTerminalSnapshotsLocked(key watchKey, kind jobstore.EventKind, reason string, now time.Time) ([]*watchConfig, []watchSendTerminalSnapshot) {
	var cfgs []*watchConfig
	var snapshots []watchSendTerminalSnapshot
	for cfg := range jm.watches.Detached() {
		if cfg.boundToDelegateRun() || !watchConfigMatchesWatchKey(cfg, key) {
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

func (jm *jobManager) detachedWatchSendTerminalSnapshotsByWatchIDLocked(watchID string, kind jobstore.EventKind, reason string, now time.Time, allow func(*watchConfig) bool) ([]*watchConfig, []watchSendTerminalSnapshot, bool) {
	if watchID == "" {
		return nil, nil, false
	}
	var cfgs []*watchConfig
	var snapshots []watchSendTerminalSnapshot
	hidden := false
	for cfg := range jm.watches.Detached() {
		if cfg == nil || cfg.watchID != watchID || cfg.boundToDelegateRun() {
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

func (jm *jobManager) rollbackWatchConfigsRejecting(cfgs []*watchConfig) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	rollbackWatchConfigsRejectingLocked(jm, cfgs)
}

func rollbackWatchConfigsRejectingLocked(jm *jobManager, cfgs []*watchConfig) {
	for _, cfg := range cfgs {
		if cfg != nil && jm.watches.IsDetached(cfg) {
			cfg.rejectingDelivery = false
		}
	}
}

func (jm *jobManager) forgetDetachedWatchSendConfigsIfEmpty(cfgs []*watchConfig) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, cfg := range cfgs {
		jm.forgetTerminalFlushIfEmptyLocked(cfg)
	}
}

func (jm *jobManager) appendWatchSendTerminalSnapshots(snapshots []watchSendTerminalSnapshot) ([]watchSendTerminalSnapshot, error) {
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

func (jm *jobManager) removeWatchSendTerminalSnapshots(snapshots []watchSendTerminalSnapshot) {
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

func (jm *jobManager) appendWatchSendEvents(events []jobstore.Event) error {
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

func (jm *jobManager) appendWatchSendPendingState(cfg *watchConfig, state jobstore.WatchSendState) error {
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return nil
	}
	pending := state
	err := jm.appendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendPending,
		TS:        jm.now(),
		WatchSend: &pending,
	}})
	if err != nil {
		jm.enqueueWatchNotifications([]delivery.JobNotification{
			watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+delivery.LimitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
	}
	return err
}

type pendingWatchSendDelivery struct {
	cfg   *watchConfig
	state jobstore.WatchSendState
}

// drainWatchSends routes observer sends through the bound tree. childSessionID
// only suppresses caller tokens when a parent scans a child store.
func (jm *jobManager) drainWatchSends(childSessionID string) (watchSendDrainResult, error) {
	var result watchSendDrainResult
	var errs []error
	retrySettled, err := jm.retryStableWatchSettlements()
	if err != nil {
		return result, err
	}
	if !retrySettled {
		return result, nil
	}
	for _, pending := range jm.pendingWatchSendDeliveries() {
		target := pending.state.Key.ResolvedSendTo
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
				jm.enqueue(delivery.WatchSendTokenNotification("", pending.state))
			}
			continue
		}
		delivered, err := jm.deliverPendingWatchSend(pending.cfg, pending.state, true)
		result.observerHandoff = result.observerHandoff || delivered
		if err != nil {
			errs = append(errs, err)
		}
	}
	return result, errors.Join(errs...)
}

func (jm *jobManager) pendingWatchSendDeliveries() []pendingWatchSendDelivery {
	jm.mu.Lock()

	var all []pendingWatchSendDelivery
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
			all = append(all, pendingWatchSendDelivery{cfg: cfg, state: copied})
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

func (jm *jobManager) kick() {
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
func (jm *jobManager) hasLiveUnfiredWatchOnTarget(jobID string) bool {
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
func (jm *jobManager) hasPendingWatchSends() bool {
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

func (jm *jobManager) observeWatchReceiptBoundary() {
	if jm.watchReceiptBoundary != nil {
		jm.watchReceiptBoundary()
	}
}

func (jm *jobManager) rememberStableWatchReceipt(deliveryID string, receipt watch.Receipt) {
	if receipt == nil {
		return
	}
	jm.mu.Lock()
	prior := jm.watchSends.Receipt(deliveryID)
	jm.watchSends.RememberReceipt(deliveryID, receipt)
	jm.mu.Unlock()
	if prior != nil && prior != receipt {
		_ = prior.Complete()
	}
}

func (jm *jobManager) stableWatchReceipt(deliveryID string) watch.Receipt {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Receipt(deliveryID)
}

func (jm *jobManager) releaseStableWatchReceipt(deliveryID string) {
	jm.mu.Lock()
	receipt := jm.watchSends.ReleaseReceipt(deliveryID)
	jm.mu.Unlock()
	if receipt != nil {
		jm.observeWatchReceiptBoundary()
		_ = receipt.Complete()
	}
}

func (jm *jobManager) rememberStableWatchSettlementRetry(cfg *watchConfig, state jobstore.WatchSendState) {
	if state.DeliveryID == "" {
		return
	}
	jm.mu.Lock()
	jm.watchSends.RememberRetry(watch.Settlement[*watchConfig]{Config: cfg, State: state})
	jm.mu.Unlock()
	jm.kick()
}

func (jm *jobManager) forgetStableWatchSettlementRetry(state jobstore.WatchSendState) {
	jm.mu.Lock()
	jm.watchSends.ForgetRetry(state)
	jm.mu.Unlock()
}

func (jm *jobManager) hasPendingStableWatchSettlementRetry() bool {
	if jm == nil {
		return false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.HasPendingRetries()
}

func (jm *jobManager) retryStableWatchSettlements() (bool, error) {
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

// jobManagerForToken resolves which jobManager owns a token's pending state.
func (s *Session) jobManagerForToken(tok *delivery.WatchSendToken) *jobManager {
	if tok == nil {
		return nil
	}
	if tok.ChildSessionID == "" {
		return s.jobManager
	}
	if s.subagents == nil {
		return nil
	}
	if sub := s.subagents.get(tok.ChildSessionID); sub != nil && sub.sess != nil {
		return sub.sess.jobManager
	}
	return nil
}

// watchSendSettlement binds the frame to the registration that issued it.
// A replacement during delivery must not redirect the acknowledgment. Other
// notifications carry the zero value, which has nothing to record or settle.
type watchSendSettlement struct {
	jm    *jobManager
	cfg   *watchConfig
	state jobstore.WatchSendState
}

// resolveWatchSendToken accepts only the current frame, including one held
// for terminal flush after the watch left the live registry.
func (jm *jobManager) resolveWatchSendToken(tok *delivery.WatchSendToken) (watchSendSettlement, bool) {
	if jm == nil || tok == nil {
		return watchSendSettlement{}, false
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	cfg := jm.watchConfigForKeyLocked(tok.Key)
	if cfg == nil {
		return watchSendSettlement{}, false
	}
	cur := cfg.pending[tok.Key]
	if cur == nil || cur.UpdateSeq != tok.UpdateSeq {
		return watchSendSettlement{}, false
	}
	return watchSendSettlement{jm: jm, cfg: cfg, state: *cur}, true
}

// prepare fills the notification for rendering. If the model already has
// this frame, retry only its delivery record.
func (w watchSendSettlement) prepare(n *delivery.JobNotification) (bool, error) {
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

func (w watchSendSettlement) settle() error {
	if w.jm == nil {
		return nil
	}
	return w.jm.settleWatchSendDelivered(w.cfg, w.state)
}

// watchConfigForKeyLocked returns the live or terminal-flush watch config that
// currently holds a pending entry for key, or nil. Caller holds jm.mu.
func (jm *jobManager) watchConfigForKeyLocked(key jobstore.WatchSendKey) *watchConfig {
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
func (jm *jobManager) settleWatchSendDelivered(cfg *watchConfig, state jobstore.WatchSendState) error {
	defer jm.publishWatchActivity()
	delivered := state
	if err := jm.appendWatchSendEvents([]jobstore.Event{{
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
func (jm *jobManager) completeWatchSendSettle(cfg *watchConfig, delivered jobstore.WatchSendState) {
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
const transcribedWatchSendSettleRetries = 3

// settleTranscribedWatchSend retries the delivered record of a caller frame
// that is already in the receiver's transcript. Every notification pass
// re-enqueues a pending caller frame, so a journal that keeps refusing the
// record would otherwise drive an endless run of empty notification turns.
// After transcribedWatchSendSettleRetries failed retries the frame is settled
// in memory only and the error is still returned for the caller's warning, whose
// event publishes the count; the journal keeps the frame pending, so a restart
// can show it to the model once more.
func (jm *jobManager) settleTranscribedWatchSend(cfg *watchConfig, state jobstore.WatchSendState) error {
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
func (w watchSendSettlement) noteTranscribed() {
	if w.jm == nil || w.state.DeliveryID == "" {
		return
	}
	w.jm.mu.Lock()
	defer w.jm.mu.Unlock()
	w.jm.watchSends.NoteTranscribed(w.state.DeliveryID)
}

// watchSendTranscribed reports whether the caller frame deliveryID is already
// in the receiver's transcript with its settle outstanding.
func (jm *jobManager) watchSendTranscribed(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.Transcribed(deliveryID)
}

// watchSendDeliveredLocked reports whether a watch-send with deliveryID has
// settled delivered. Caller holds jm.mu.
func (jm *jobManager) watchSendDeliveredLocked(deliveryID string) bool {
	return jm.watchSends.Delivered(deliveryID)
}

// watchSendDelivered reports whether a watch-send with deliveryID has settled
// delivered, taking jm.mu for callers outside a locked section.
func (jm *jobManager) watchSendDelivered(deliveryID string) bool {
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
func (jm *jobManager) claimWatchSendDelivery(deliveryID string) bool {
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
func (jm *jobManager) releaseWatchSendDeliveryClaim(deliveryID string) {
	if deliveryID == "" {
		return
	}
	jm.mu.Lock()
	kickRetry, releaseReceipt := jm.watchSends.ReleaseClaim(deliveryID)
	jm.mu.Unlock()
	if kickRetry {
		jm.kick()
	}
	if releaseReceipt {
		jm.releaseStableWatchReceipt(deliveryID)
	}
}

// watchSendSuperseded reports whether a coalesced frame replaced the claimed
// delivery deliveryID while it was being delivered.
func (jm *jobManager) watchSendSuperseded(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.watchSends.SupersededClaim(deliveryID)
}

func (jm *jobManager) watchSendSnapshot(cfg *watchConfig, jobID, trigger string, root events.SessionEvent) watchSendDelivery {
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
func jobProvenanceForWatch(jm *jobManager, jobID string) *provenance.Causal {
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

type watchSendLoader func() (jobstore.WatchSendRecord, error)

func (jm *jobManager) restoreWatchSendPending() error {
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

// drainPendingWatchSends is the ONLY executor of watch-send delivery. Call it
// solely from loop-owned code: never from event observation, never under
// responseSideEffectsMu (spec §3/§4.2). A wake submits an EntryNotification; an
// all-token batch renders and settles in the notification turn; an EMPTY accept
// hits finishNotificationNoop → finishProcessingAtBoundary → here, so
// delegate-only wakes deliver with zero model turns.
type watchSendDrainResult struct {
	observerHandoff bool
}

func (s *Session) drainPendingWatchSends(ctx context.Context) error {
	_, err := s.drainPendingWatchSendsReport(ctx)
	return err
}

func (s *Session) drainPendingWatchSendsReport(context.Context) (watchSendDrainResult, error) {
	var result watchSendDrainResult
	var errs []error
	if s.isRootDelegateAttentionReceiver() {
		result.observerHandoff = s.delegateController.drainWatchRunEnds()
	}
	if s.jobManager != nil {
		drained, err := s.jobManager.drainWatchSends("")
		result.observerHandoff = result.observerHandoff || drained.observerHandoff
		errs = append(errs, err)
	}
	if s.subagents != nil {
		for _, child := range s.subagents.sessions() {
			// sessions filters nil subagents and sessions before returning.
			if child.jobManager == nil {
				continue
			}
			drained, err := child.jobManager.drainWatchSends(child.id)
			result.observerHandoff = result.observerHandoff || drained.observerHandoff
			errs = append(errs, err)
		}
	}
	s.driveChildrenWithUndeliveredAttention()
	return result, errors.Join(errs...)
}

// driveChildrenWithUndeliveredAttention re-purposes the parent's loop-boundary
// child traversal as a DRIVE-SIGNAL reader (spec §3): for each LIVE, IDLE direct
// child with undelivered attention, the parent launches ONE EntryNotification
// turn on the child's own drain loop. This is signal-reading only: it renders no
// notification on the parent's rail (worker terminals reach the child's own
// model, never the parent's — spec §3). The drive turn is async
// (driveSubagentNotificationTurn fires a goroutine), so the parent's boundary
// never blocks on a child's loop.
//
// Drive signals (spec §3): (a) queued job notifications (peekNotifications) and
// (b) pending caller-targeted watch sends (hasPendingWatchSends). Signal (b) is
// read here now that the v2 child-iteration re-route is deleted — a mid-owner
// caller frame renders in the mid's own drive turn instead of being re-tokened
// onto the parent's rail. A deliberately stopped child is stop-gated (no
// resurrection); a successful handoff settles the parent's forwarded drive
// signal; a child that cannot be driven escalates as "child unreachable:".
func (s *Session) driveChildrenWithUndeliveredAttention() {
	live := make(map[string]bool)
	for _, sub := range s.liveDirectSubagents() {
		child := sub.sess
		// liveDirectSubagents filters nil subagents and sessions.
		live[child.id] = true
		// Stop-gating (spec §3): a deliberately stopped child is never resurrected
		// by a drive for attention that predates the stop. New work clears the gate.
		// A child the one-shot drain has given up on is skipped for the same
		// reason and, additionally, for consistency: the drain declares it not
		// live work, so driving it here would have the drain kicking a child it
		// has already told the operator it abandoned — and abandoning a queued
		// notification the drive loop was mid-way through delivering.
		if s.childDriveGated(child.id) {
			continue
		}
		if child.peekNotifications() > 0 || child.jobManager.hasPendingWatchSends() {
			if s.driveSubagentNotificationTurn(sub) {
				// Settle the parent's forwarded drive signal on a successful
				// handoff so the same stale pending does not re-drive forever; the
				// child's own ledger stays the source of truth.
				s.settleDrivenChildForwardedPendings(child.id)
			}
		}
	}
	s.renderUnreachableChildPendings(live)
}

// redriveLiveChild re-drives the ONE live direct child whose wake a held
// claim or guard dropped, once that claim or guard is let go and no run took
// the dropped wake. Two exits use it:
//   - a committed-send-start rollback (#940): while the claim was held the
//     wake edge (driveChildIfNotStopGated) and the attention primitive
//     (driveDelegateAttention) refused every drive for that child, so a
//     child notification, pending watch send or armed stable attention that
//     landed in the window was DROPPED;
//   - an attention drive that launched no run, or a notification turn, after
//     an attention drive was refused on its drive guard (#3723), such as the
//     finalize tail's re-arm drive landing while a drive refused busy still
//     held the guard.
//
// Nothing that ran drains the dropped wake, so the exit must re-drive it.
// Only that child can hold the dropped wake, so this is scoped to
// childSessionID: a whole-tree sweep would re-drive unrelated children and
// read every child's transcript fold.
//
// It delegates to the shared wake-edge driver driveChildIfNotStopGated so the
// re-drive order cannot drift from the wake edge: stable delegate attention
// FIRST (its run drains the child's notification queue itself), and only the
// notification turn when no attention is owed. The previous inline order drove
// the notification turn first; when both were pending the notification drive
// set sub.driving synchronously, the attention drive then refused on that flag,
// and nothing retried it -- the armed attention stayed stranded. The claim or
// guard is released before this call, so driveChildIfNotStopGated's own
// childDriveGated check is the same stop/fatal/drain gate every other drive
// reads.
func (s *Session) redriveLiveChild(childSessionID string) {
	if s == nil || childSessionID == "" {
		return
	}
	for _, sub := range s.liveDirectSubagents() {
		if sub == nil || sub.sess == nil || sub.sess.id != childSessionID {
			continue
		}
		s.driveChildIfNotStopGated(sub)
		return
	}
}

// stableDelegateChild reports whether sess belongs to a STABLE delegate child: a
// delegate whose runs are exact generations under a controller lease. Ephemeral
// subagents carry no owning delegate id (subagents.go sets it empty), so they are
// not covered and keep the notification-turn fallback they legitimately use.
func stableDelegateChild(sess *Session) bool {
	return sess != nil && sess.owningDelegateID != "" && sess.delegateController != nil
}

// driveChildIfNotStopGated is the wake-edge drive: it skips a stop-gated child so
// a deliberately stopped child is not resurrected by its own pre-stop notify
// (spec §3 stop-gating), and a child the one-shot drain has abandoned for the
// same reason driveChildrenWithUndeliveredAttention does. On a successful
// handoff it settles the parent's forwarded drive signal for that child.
func (s *Session) driveChildIfNotStopGated(sub *subagent) {
	if sub == nil || sub.sess == nil {
		return
	}
	if s.childDriveGated(sub.sess.id) {
		return
	}
	if s.driveDelegateAttention(sub) {
		return
	}
	if s.driveSubagentNotificationTurn(sub) {
		s.settleDrivenChildForwardedPendings(sub.sess.id)
	}
}

// renderUnreachableChildPendings is the failure fallback (spec §3): a forwarded
// pending in the parent's store whose owner child cannot be driven — the child is
// not a live direct subagent AND is non-resumable (closed, descriptor-less,
// validation failure) — is rendered by the parent itself, prefixed "child
// unreachable:". Attention escalates one honest level instead of vanishing. live
// is the set of session ids that ARE live direct subagents this pass (those are
// driven, not rendered here). A child that is terminal-but-resumable is left
// pending for its own future drive/resume turn — not falsely escalated.
func (s *Session) renderUnreachableChildPendings(live map[string]bool) {
	if s == nil || s.jobManager == nil {
		return
	}
	jm := s.jobManager
	s.renderUnreachableChildPendingsWithLoaders(live, jm.loadDescendantPendingJobRecords, jm.loadPendingWatchSends)
}

// owesDescendantNotification reports whether rec is a descendant's finished job
// whose notification this session can see and nobody has delivered.
func (jm *jobManager) owesDescendantNotification(rec *jobstore.JobRecord) bool {
	return rec.OwnerSessionID != "" &&
		rec.OwnerSessionID != jm.sessionID &&
		rec.VisibleToSession == jm.sessionID &&
		rec.TerminalGen != "" &&
		rec.NotifyState == jobstore.NotifyPending
}

// loadDescendantPendingJobRecords reads the durable finished jobs whose pending
// notification this session shows on behalf of a descendant. The caller decides
// which child sessions are live, resumable, or driven.
func (jm *jobManager) loadDescendantPendingJobRecords() (map[string]*jobstore.JobRecord, error) {
	return jm.store.LoadJobsWhere(jm.owesDescendantNotification)
}

// loadDrivenChildForwardedPendingJobRecords reads the parent's forwarded pending
// job copies owned by the child just handed a drive turn.
func (jm *jobManager) loadDrivenChildForwardedPendingJobRecords(childSessionID string) (map[string]*jobstore.JobRecord, error) {
	return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.OwnerSessionID == childSessionID && jm.owesDescendantNotification(rec)
	})
}

// loadPendingWatchSends reads the durable pending watch sends the parent store
// holds, including forwarded child sends the runtime does not track.
func (jm *jobManager) loadPendingWatchSends() (jobstore.WatchSendRecord, error) {
	return jm.store.LoadWatchSends()
}

// dropUnreachableChildWatchSend journals a forwarded child watch send as
// dropped with its diagnostic reason and clears its runtime pending copy. It
// does not enqueue a diagnostic of its own: the caller owns the parent's
// fallback notice.
func (jm *jobManager) dropUnreachableChildWatchSend(state jobstore.WatchSendState, diagnosticReason string) error {
	dropped := state
	dropped.DiagnosticReason = diagnosticReason
	if err := jm.appendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendDropped,
		TS:        jm.now(),
		WatchSend: &dropped,
	}}); err != nil {
		return err
	}
	jm.removeRuntimePendingWatchSend(dropped)
	return nil
}

func (s *Session) renderUnreachableChildPendingsWithLoaders(
	live map[string]bool,
	loadJobs func() (map[string]*jobstore.JobRecord, error),
	loadWatchSends watchSendLoader,
) {
	jm := s.jobManager
	recs, err := loadJobs()
	if err != nil {
		return
	}
	for _, rec := range recs {
		if live[rec.OwnerSessionID] {
			continue // driven, not rendered
		}
		if s.childResumable(rec.OwnerSessionID) {
			continue // resumable but idle: left for its own future drive/resume turn
		}
		n := delivery.FromRecord(rec)
		n.Reason = strings.TrimSpace("child unreachable: " + rec.Reason)
		s.enqueueJobNotification(n)
	}
	watchSends, err := loadWatchSends()
	if err != nil {
		return
	}
	for _, state := range watchSends.Pending {
		if state == nil ||
			state.Key.ResolvedSendTo != watch.Caller ||
			state.Key.VisibleSessionID == "" ||
			jm.ownsSession(state.Key.VisibleSessionID) {
			continue
		}
		childSessionID := state.Key.VisibleSessionID
		if live[childSessionID] {
			continue // driven, not rendered
		}
		if s.childResumable(childSessionID) {
			continue // resumable but idle: left for its own future drive/resume turn
		}
		diagnosticReason := delivery.LimitWatchText("child unreachable: "+state.TriggerReason, watchReadErrorMaxChars)
		if err := jm.dropUnreachableChildWatchSend(*state, diagnosticReason); err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("watch-send fallback drop failed: %v", err)})
			continue
		}
		n := watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, diagnosticReason)
		n.Provenance = provenance.Clone(state.Provenance)
		s.enqueueJobNotification(n)
	}
}

// childResumable reports whether the stable controller holds a direct child
// descriptor that is currently resumable.
func (s *Session) childResumable(childSessionID string) bool {
	row, ok := s.directDelegateForChildSession(childSessionID)
	return ok && row.resumable
}

func (s *Session) directDelegateForChildSession(childSessionID string) (delegateSnapshot, bool) {
	if s == nil || s.delegateController == nil || childSessionID == "" {
		return delegateSnapshot{}, false
	}
	for _, row := range s.delegateController.snapshotsForChildSession(childSessionID) {
		if delegateRowVisibleTo(s, row.parentID, row.descriptor.OwnerSessionID, row.descriptor.VisibleSessionID) {
			return row, true
		}
	}
	return delegateSnapshot{}, false
}

// childStopGated reports whether the direct stable delegate's latest settled
// generation was deliberately stopped by its parent. A newer running
// generation clears the gate.
func (s *Session) childStopGated(childSessionID string) bool {
	row, ok := s.directDelegateForChildSession(childSessionID)
	return ok && delegateRowStopGated(row)
}

// childCommittedSendStart reports whether childSessionID has a committed send
// start whose owning run has not yet taken the generation over (#940). The
// claim is keyed by child session id, not by the child object, so it covers the
// stretch CommitStart -> restoreIdleForSend -> admitReconstructed/AttachRuntime
// where the child does not exist yet or is still idle and drivable. Every
// wake-edge drivability check reads it, and driveSubagentNotificationTurn reads
// it too, so the drive refuses without needing a resolved child object.
func (s *Session) childCommittedSendStart(childSessionID string) bool {
	if s == nil || childSessionID == "" {
		return false
	}
	s.childCommittedSendMu.Lock()
	defer s.childCommittedSendMu.Unlock()
	_, held := s.childCommittedSendChildren[childSessionID]
	return held
}

// childDriveGated is the drive-gate conjunction every child-attention drive
// consults: a deliberately stopped child, a fatal-run-gated child, a child the
// one-shot drain has abandoned, a child with a drain grace window pending, and a
// child holding a committed-send-start claim are each refused a drive. It lives
// in one place so a new gate cannot be added to some call sites and not others.
func (s *Session) childDriveGated(childSessionID string) bool {
	return s.childStopGated(childSessionID) ||
		s.childFatalRunGated(childSessionID) ||
		s.childDrainAbandoned(childSessionID) ||
		s.childDrainGracePending(childSessionID) ||
		s.childCommittedSendStart(childSessionID)
}

// claimChildCommittedSendStart takes the id-keyed committed-send-start claim.
// It returns false when the claim is already held — a second committed start
// racing on the same delegate — so the caller refuses as busy rather than
// launching a second turn on the session the first start is about to run.
func (s *Session) claimChildCommittedSendStart(childSessionID string) bool {
	if s == nil || childSessionID == "" {
		return false
	}
	s.childCommittedSendMu.Lock()
	defer s.childCommittedSendMu.Unlock()
	if _, held := s.childCommittedSendChildren[childSessionID]; held {
		return false
	}
	if s.childCommittedSendChildren == nil {
		s.childCommittedSendChildren = make(map[string]struct{})
	}
	s.childCommittedSendChildren[childSessionID] = struct{}{}
	return true
}

// releaseChildCommittedSendStart drops the id-keyed committed-send-start claim.
func (s *Session) releaseChildCommittedSendStart(childSessionID string) {
	if s == nil || childSessionID == "" {
		return
	}
	s.childCommittedSendMu.Lock()
	delete(s.childCommittedSendChildren, childSessionID)
	s.childCommittedSendMu.Unlock()
}

// delegateRowStopGated is childStopGated's verdict on a row the caller already
// holds. The drain's abandonment pass takes one snapshot per session per pass
// and asks several questions of each row, so it must not re-snapshot the whole
// controller to ask this one.
func delegateRowStopGated(row delegateSnapshot) bool {
	return delegateOutcomeStopGated(row.lastOutcome, row.currentRunOpen)
}

// settleDrivenChildForwardedPendings marks the parent's forwarded pending COPIES
// for childSessionID delivered at a successful drive handoff (spec §3 settle).
// This is safe because the parent's forwarded copy is only a DRIVE SIGNAL, not
// the delivery ledger: the child's own durable queue (armed at the original
// enqueue, re-armed at the child's restore) is the ledger, and the no-loss clause
// keeps its meaning on the owner's copy. Settling the signal stops the same stale
// pending from re-driving forever; it never touches the child's own store.
func (s *Session) settleDrivenChildForwardedPendings(childSessionID string) {
	if s == nil || s.jobManager == nil || childSessionID == "" {
		return
	}
	jm := s.jobManager
	recs, err := jm.loadDrivenChildForwardedPendingJobRecords(childSessionID)
	if err != nil {
		return
	}
	for _, rec := range recs {
		if err := jm.appendJobNotificationDelivered(rec.JobID, rec.TerminalGen); err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("drive settle mark failed: %v", err)})
		}
	}
}

// enqueueOwnCallerWatchSendTokens enqueues this manager's pending caller-targeted
// watch-send tokens onto its owner's OWN rail. A drive turn launched on the
// hasPendingWatchSends signal (drive signal b) may have no token queued yet; this
// puts the caller frames on the rail so they render in the same drive turn. It is
// caller-only — it does not deliver delegate-targeted observer frames, which the loop
// boundary handles — so it never duplicates a sidecar delivery.
func (jm *jobManager) enqueueOwnCallerWatchSendTokens() {
	if jm == nil || jm.enqueue == nil {
		return
	}
	for _, pending := range jm.pendingWatchSendDeliveries() {
		if pending.state.Key.ResolvedSendTo != watch.Caller {
			continue
		}
		jm.enqueue(delivery.WatchSendTokenNotification("", pending.state))
	}
}

func (jm *jobManager) retryRestoredPendingWatchSends() error {
	if jm == nil {
		return nil
	}
	deliveries := jm.pendingWatchSendDeliveries()
	for _, pending := range deliveries {
		if pending.state.Key.ResolvedSendTo == watch.Caller {
			if jm.enqueue != nil {
				jm.enqueue(delivery.WatchSendTokenNotification("", pending.state))
			}
			continue
		}
		if pending.state.StableReceiver {
			jm.kick()
			continue
		}
		if err := jm.dropWatchSend(pending.state, pending.cfg, "retired loose watch receiver"); err != nil {
			return err
		}
	}
	return nil
}
