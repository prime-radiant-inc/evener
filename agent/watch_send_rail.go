package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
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
	watchID := ""
	generation := ""
	note := ""
	if d.cfg != nil {
		watchID = d.cfg.watchID
		generation = d.cfg.generation
		note = d.cfg.note
	}
	d.frame = jm.buildWatchFrame(&watchConfig{
		watchID:    watchID,
		generation: generation,
		note:       note,
		send:       d.send,
	}, d.watchedIdentity, d.trigger, d.deliveryID, events.SessionEvent{
		Kind:      d.eventKind,
		SessionID: jm.sessionID,
		Data:      d.eventData,
	}, d.triggerProvenance, d.hubObservation)
	if d.rosterPayload != "" {
		d.frame += d.rosterPayload
	} else {
		if d.rosterInitial {
			d.frame += "roster_initial: true\n"
		}
		if d.rosterResync {
			d.frame += rosterRecoveryFrame
		}
	}
	if notice := selfInfluenceNotice(d.selfInfluence, d.gradientDepth, d.truncated); notice != "" {
		d.frame = notice + "\n" + d.frame
	}
	if d.ownMessageHops > 0 {
		d.frame = ownMessageNotice(d.ownMessageHops) + "\n" + d.frame
	}
	return d
}

// supersededFireStillCountsLocked reports whether a frame superseded by a
// coalescing successor can still count toward the runaway fuse. A frame the
// receiver already took, or one whose delivery is in flight or awaiting a
// settlement retry, may yet be marked delivered; only a frame with no such
// hold is certain never to count. An enqueue receipt is deliberately not a
// hold: every stable frame holds one from the moment it is enqueued, before
// anything delivers it, so treating it as evidence would keep every coalesced
// frame's fire entry and let dead ids evict the delivered ancestors the fuse
// counts (#6068). The caller must hold jm.mu.
//
// A transcribed caller frame is the same evidence on the caller rail: its
// content is already in the receiver's transcript, so only its delivered
// record is outstanding, and the settle's last retry records it delivered
// (completeWatchSendSettle) whatever happened to its fire entry. It lives in
// its own map because the receiver-visible half of the settle is done, which
// is exactly why it must hold its fire.
func (jm *jobManager) supersededFireStillCountsLocked(deliveryID string) bool {
	if deliveryID == "" {
		return true
	}
	if jm.watchSendDeliveredLocked(deliveryID) {
		return true
	}
	if _, transcribed := jm.transcribedWatchSends[deliveryID]; transcribed {
		return true
	}
	return jm.watchSendHeldLocked(deliveryID)
}

// watchSendHeldLocked reports whether a delivery is held by anything that can
// still settle it: in flight under a claim, taken by the receiver with its
// settle outstanding, or handed to the settlement retry. The supersession hold
// and the settleability question both read these, so another kind of hold goes
// here rather than into each caller. The caller must hold jm.mu.
func (jm *jobManager) watchSendHeldLocked(deliveryID string) bool {
	if _, delivering := jm.deliveringWatchSends[deliveryID]; delivering {
		return true
	}
	if _, unsettled := jm.unsettledWatchSends[deliveryID]; unsettled {
		return true
	}
	_, retrying := jm.stableWatchSettlementRetries[deliveryID]
	return retrying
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
	target, terr := resolveWatchSendTarget(d.send.To, d.watchedIdentity)
	notificationJobID := ""
	if jobID, delegateID, ok := watchFrameJob(d.eventData); ok {
		d.frame = appendWatchFrameJobRead(d.frame, jobID)
		notificationJobID = jobID
		_ = delegateID
	}
	state = jm.watchSendState(d, target)
	state.NotificationJobID = notificationJobID
	// Coalescing (recordWatchSendPending) unions the superseded pending's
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
func (jm *jobManager) recordWatchSends(deliveries []watchSendDelivery) (tokens []jobNotification, recorded bool, err error) {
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
		// A partial-persist failure still returns ok=true with the persisted
		// state: the pending frame is already journaled and committed to the
		// runtime map, so it owes the owner a wake like any recorded send —
		// otherwise the frame stalls until unrelated activity. The failure
		// itself is already queued as a diagnostic at the persist site, so it
		// coexists with the token/kick below.
		recorded = true
		if state.Key.ResolvedSendTo == runtimeMessageAliasCaller {
			tokens = append(tokens, watchSendTokenNotification("", state))
		}
	}
	return tokens, recorded, err
}

func (jm *jobManager) watchSendState(d watchSendDelivery, resolvedSendTo string) jobstore.WatchSendState {
	deliveryID := d.deliveryID
	if deliveryID == "" {
		deliveryID = jobstore.NewWatchSendDeliveryID()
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
		DeliveryID:               deliveryID,
		UpdateSeq:                d.updateSeq,
		Frame:                    d.frame,
		TriggerIdentity:          d.watchedIdentity,
		TriggerReason:            d.trigger,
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

// watchTargetSessionID resolves a delegate target to its child session.
func watchFrameJob(data events.EventData) (jobID, delegateID string, ok bool) {
	switch d := data.(type) {
	case events.JobFinishedData:
		return d.JobID, d.DelegateID, d.JobID != ""
	default:
		return "", "", false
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
	if ensurePending {
		if err := jm.appendWatchSendPendingState(cfg, state); err != nil {
			jm.enqueueWatchNotifications([]jobNotification{
				watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
			})
			return false, err
		}
	}
	if state.StableReceiver {
		return jm.deliverStableWatchSend(cfg, state)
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
	if state.StableReceiver && jm.delegateController != nil {
		jm.delegateController.attentionCauses.forget(stableWatchAttentionID(state))
	}
	dropped := state
	dropped.DiagnosticReason = limitWatchText(reason, watchReadErrorMaxChars)
	if err := jm.appendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendDropped,
		TS:        jm.now(),
		WatchSend: &dropped,
	}}); err != nil {
		jm.enqueueWatchNotifications([]jobNotification{
			watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send dropped state failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
		return err
	}
	jm.removePendingWatchSend(cfg, dropped.Key, dropped.UpdateSeq)
	jm.releaseStableWatchReceipt(dropped.DeliveryID)
	diagnostic := watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send failed: delivery_id="+state.DeliveryID+": "+dropped.DiagnosticReason)
	diagnostic.Provenance = provenance.Clone(lineage)
	jm.enqueueWatchNotifications([]jobNotification{diagnostic})
	return nil
}

// watchSendTaken reports whether the receiver holds the frame of the send with
// its attention armed. Only the acknowledgement is owed then, which asks nothing
// of the receiver: it may have read the frame and closed since.
func (jm *jobManager) watchSendTaken(deliveryID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	unsettled, noted := jm.unsettledWatchSends[deliveryID]
	return noted && !unsettled.unarmed
}

// dropUndeliverableWatchSend ends a send whose receiver never takes news again.
// One the receiver took before it closed is acknowledged instead.
func (jm *jobManager) dropUndeliverableWatchSend(cfg *watchConfig, state jobstore.WatchSendState) error {
	if jm.hasUnsettledWatchSend(state.DeliveryID) {
		return jm.settleWatchSendDelivered(cfg, state)
	}
	if err := jm.dropWatchSend(state, cfg, errWatchReceiverGone.Error()); err != nil {
		return err
	}
	slog.Warn("watch send dropped", "session", jm.sessionID, "watch", state.Key.WatchID, "delivery", state.DeliveryID, "receiver", state.ReceiverDelegateID)
	return nil
}

func (jm *jobManager) deliverStableWatchSend(cfg *watchConfig, state jobstore.WatchSendState) (bool, error) {
	controller := jm.delegateController
	if controller == nil {
		return false, errors.New("stable watch controller is unavailable")
	}
	if jm.watchSendTaken(state.DeliveryID) {
		if err := jm.settleWatchSendDelivered(cfg, state); err != nil {
			return false, err
		}
		return true, nil
	}
	receipt := jm.stableWatchReceipt(state.DeliveryID)
	acquiredReceipt := false
	if receipt == nil {
		var err error
		receipt, err = controller.AcquireWatchDelivery(
			state.SourceDelegateID,
			state.SourceDelegateGeneration,
			state.ReceiverDelegateID,
			state.DeliveryID,
			state.UpdateSeq,
		)
		if errors.Is(err, errDelegateNotControllable) {
			return false, jm.dropUndeliverableWatchSend(cfg, state)
		}
		if err != nil {
			return false, err
		}
		jm.rememberStableWatchReceipt(receipt)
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
	receiver, takerID, err := controller.watchSendTaker(state)
	if errors.Is(err, errWatchReceiverGone) {
		return false, jm.dropUndeliverableWatchSend(cfg, state)
	}
	if err != nil {
		if watchSendMustWait(err) {
			// A stop and the end of the process wait for the receipt, and the
			// send waits for them. The append under the same id can be repeated.
			jm.releaseStableWatchReceipt(state.DeliveryID)
		}
		return false, err
	}
	if takerID != state.ReceiverDelegateID {
		slog.Warn("watch send handed to the root", "session", jm.sessionID, "watch", state.Key.WatchID, "delivery", state.DeliveryID, "receiver", state.ReceiverDelegateID)
	}
	attentionID := stableWatchAttentionID(state)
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
	if !jm.hasUnsettledWatchSend(state.DeliveryID) {
		controller.attentionCauses.remember(attentionID, state.Provenance)
	}
	_, appendErr := receiver.appendDelegateNotificationDurably(attentionID, stableWatchNotificationContent(rendered))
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
		if err := jm.armAcceptedStableWatchFrame(controller, receiver, takerID, cfg, state); err != nil {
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
	if err := jm.armAcceptedStableWatchFrame(controller, receiver, takerID, cfg, state); err != nil {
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
	_, accepted := jm.unsettledWatchSends[deliveryID]
	return accepted
}

func (jm *jobManager) noteUnsettledWatchSend(cfg *watchConfig, state jobstore.WatchSendState, unarmed bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	// A frame whose receipt is gone was retired meanwhile (its watch cleared
	// or the frame dropped); nothing would ever clear a note for it.
	if _, held := jm.stableWatchReceipts[state.DeliveryID]; !held {
		return
	}
	if jm.unsettledWatchSends == nil {
		jm.unsettledWatchSends = make(map[string]pendingWatchSendDelivery)
	}
	jm.unsettledWatchSends[state.DeliveryID] = pendingWatchSendDelivery{cfg: cfg, state: state, unarmed: unarmed}
}

// armAcceptedStableWatchFrame arms the attention of a frame the receiver has
// durably taken. A failed arm notes the frame like a failed acknowledgement:
// while it stays pending a redelivery re-arms it, and once a replacement
// coalesces over it the settlement retry arms and acknowledges it.
func (jm *jobManager) armAcceptedStableWatchFrame(controller *delegateTreeController, receiver delegateDeliveryReceiver, receiverDelegateID string, cfg *watchConfig, state jobstore.WatchSendState) error {
	err := jm.armStableWatchFrame(controller, receiver, receiverDelegateID, cfg, state)
	if err != nil {
		jm.noteUnsettledWatchSend(cfg, state, true)
	}
	return err
}

// armStableWatchFrame arms a stable watch frame's attention on its receiver,
// failing as stableWatchArmFailure says when a test sets it.
func (jm *jobManager) armStableWatchFrame(controller *delegateTreeController, receiver delegateDeliveryReceiver, receiverDelegateID string, cfg *watchConfig, state jobstore.WatchSendState) error {
	attentionID := stableWatchAttentionID(state)
	if jm.stableWatchArmFailure != nil {
		if err := jm.stableWatchArmFailure(attentionID); err != nil {
			return err
		}
	}
	return armWatchNews(controller, receiver, receiverDelegateID, attentionID, watchNewsSavedAt(cfg, state))
}

// armWatchNews arms attention for news that was saved at savedAt, which decides
// whether it wakes a delegate that was stopped.
func armWatchNews(controller *delegateTreeController, receiver delegateDeliveryReceiver, receiverDelegateID, attentionID string, savedAt time.Time) error {
	if receiverDelegateID == "" {
		return armStableWatchAttention(controller, receiver, receiverDelegateID, attentionID)
	}
	controller.noteNewsSavedAt(attentionID, savedAt)
	err := armStableWatchAttention(controller, receiver, receiverDelegateID, attentionID)
	if err == nil {
		controller.forgetNewsSavedAt(attentionID)
	}
	return err
}

// watchNewsSavedAt is when the news of a send arose. The end notice of a watch
// that this process never ran is written by a restart and tells of the process
// before it, so its own time says nothing.
func watchNewsSavedAt(cfg *watchConfig, state jobstore.WatchSendState) time.Time {
	if state.EndNotice && cfg.createdAt.IsZero() {
		return time.Time{}
	}
	return state.UpdatedAt
}

func armStableWatchAttention(controller *delegateTreeController, receiver delegateDeliveryReceiver, receiverDelegateID, attentionID string) error {
	switch receiver := receiver.(type) {
	case *Session:
		return receiver.armDelegateAttention(attentionID)
	case coldDelegateDeliveryReceiver:
		return controller.armColdDelegateAttention(receiverDelegateID, attentionID)
	}
	return nil
}

func stableWatchAttentionID(state jobstore.WatchSendState) string {
	return watchSendAttentionPrefix + state.DeliveryID + ":" + strconv.FormatUint(state.UpdateSeq, 10)
}

// renderWatchSendFrame is the frame text cfg's pending state delivers to a
// stable receiver: the frame, led by the hourly backstop notice when this frame
// carries it.
func (jm *jobManager) renderWatchSendFrame(cfg *watchConfig, state jobstore.WatchSendState) string {
	if fires := jm.watchSendBackstopFires(cfg, state); fires > 0 {
		notice := watchBackstopNotice(cfg.watchID, fires) + "\n"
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

// stableWatchNotificationContent is the attention content a stable receiver
// gets for frame: the frame without its delivery_id lines.
func stableWatchNotificationContent(frame string) string {
	lines := strings.Split(frame, "\n")
	out := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "delivery_id:") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func (jm *jobManager) isCurrentPendingWatchSend(cfg *watchConfig, state jobstore.WatchSendState) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.isCurrentPendingWatchSendLocked(cfg, state)
}

func (jm *jobManager) isCurrentPendingWatchSendLocked(cfg *watchConfig, state jobstore.WatchSendState) bool {
	terminalFlush := cfg != nil && jm.terminalFlush != nil && jm.terminalFlush[cfg]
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
	return jm.watches[key] == cfg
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
		return jm.terminalFlush != nil && jm.terminalFlush[d.cfg]
	}
	return jm.watches[d.key] == d.cfg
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
	if len(record.pendingEvents) == 0 {
		return state, false, nil
	}
	var teardownEvents []jobstore.Event
	if len(terminalEvents) != 0 {
		teardownEvents = terminalEvents[0]
	}
	enqueueReceipt, err := jm.beginStableWatchEnqueue(record.persisted)
	if err != nil {
		return state, false, err
	}
	enqueueCompleted := false
	defer func() {
		if enqueueReceipt != nil && !enqueueCompleted {
			jm.observeWatchReceiptBoundary()
			enqueueReceipt.controller.AbortWatchEnqueue(enqueueReceipt)
		}
	}()
	// Persist the pending event and any cap-overflow eviction terminal events
	// as one group: AppendBatch writes them with a single fsync and rolls the
	// whole group back on failure (all-or-nothing). A lone pending event stays
	// on the appendEvent seam inside appendWatchSendEvents.
	// Without the batch seam (jm.appendEvents == nil) a multi-event group has
	// no atomic write: keep the pre-batch sequential protocol instead, so a
	// later eviction write can fail while the pending event is already
	// durable — persisted=true with each durable prefix committed to the
	// runtime map — instead of leaving a durable prefix behind an ok=false
	// return that never commits it.
	if len(record.evictions) != 0 && jm.appendEvents == nil && len(teardownEvents) == 0 {
		if err := jm.appendWatchSendEvents(record.pendingEvents); err != nil {
			jm.enqueueWatchNotifications([]jobNotification{
				watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
			})
			return state, false, err
		}
		// Promote the receipt before the runtime map publishes the frame to
		// drains, so a drain that delivers it at once reuses that receipt.
		completed, verr := jm.verifyStableWatchEnqueue(enqueueReceipt, record.persisted)
		enqueueCompleted = completed
		jm.commitWatchSendPendingRecord(record, d.allowAfterTerminalExpiry)
		var evictionDiagnostics []jobNotification
		for _, eviction := range record.evictions {
			applied, err := jm.appendWatchSendTerminalSnapshots([]watchSendTerminalSnapshot{eviction.terminal})
			if err != nil {
				jm.removeWatchSendTerminalSnapshots(applied)
				jm.enqueueWatchNotifications([]jobNotification{
					watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
				})
				return record.persisted, true, err
			}
			jm.removeWatchSendTerminalSnapshots(applied)
			evictionDiagnostics = append(evictionDiagnostics, eviction.diagnostic)
		}
		for _, diagnostic := range evictionDiagnostics {
			jm.enqueueWatchNotifications([]jobNotification{diagnostic})
		}
		return record.persisted, true, verr
	}
	group := append([]jobstore.Event(nil), record.pendingEvents...)
	group = append(group, teardownEvents...)
	var evictionSnapshots []watchSendTerminalSnapshot
	for _, eviction := range record.evictions {
		evictionSnapshots = append(evictionSnapshots, eviction.terminal)
		group = append(group, eviction.terminal.events...)
	}
	if err := jm.appendWatchSendEvents(group); err != nil {
		jm.enqueueWatchNotifications([]jobNotification{
			watchSendDiagnosticNotification(state.Key.WatchID, state.Key.ResolvedWatchedIdentity, "watch send pending state failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
		return state, false, err
	}
	// The eviction events landed with the pending event above: drop the
	// evicted keys from the runtime map (releasing their receipts) first, so
	// no drain woken during verification finds a frame that is no longer
	// durably pending.
	jm.removeWatchSendTerminalSnapshots(evictionSnapshots)
	// Promote the receipt and check the refold before the runtime map
	// publishes the frame to drains: a drain that delivers it at once then
	// reuses that receipt, and its Delivered marker can't fail the refold.
	completed, verr := jm.verifyStableWatchEnqueue(enqueueReceipt, record.persisted)
	enqueueCompleted = completed
	jm.commitWatchSendPendingRecord(record, d.allowAfterTerminalExpiry)
	var evictionDiagnostics []jobNotification
	for _, eviction := range record.evictions {
		evictionDiagnostics = append(evictionDiagnostics, eviction.diagnostic)
	}
	for _, diagnostic := range evictionDiagnostics {
		jm.enqueueWatchNotifications([]jobNotification{diagnostic})
	}
	return record.persisted, true, verr
}

// verifyStableWatchEnqueue completes an admitted stable enqueue and checks the
// persisted pending frame survives a durable refold. Callers run it before
// committing the frame to the runtime map, so no drain sees the frame before
// its receipt is promoted and remembered. Both persist branches
// (the nil-seam sequential protocol and the batch group write) share it so
// their verification cannot diverge. completed reports whether
// CompleteWatchEnqueue consumed the receipt: the caller must still skip the
// deferred abort when a later refold check fails. A nil receipt is a
// non-stable send: nothing to verify.
func (jm *jobManager) verifyStableWatchEnqueue(enqueueReceipt *delegateWatchReceipt, persisted jobstore.WatchSendState) (completed bool, err error) {
	if enqueueReceipt == nil {
		return false, nil
	}
	jm.observeWatchReceiptBoundary()
	deliveryReceipt, err := enqueueReceipt.controller.CompleteWatchEnqueue(enqueueReceipt)
	if err != nil {
		jm.enqueueWatchNotifications([]jobNotification{
			watchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
		return false, err
	}
	jm.rememberStableWatchReceipt(deliveryReceipt)
	folded, err := jm.store.LoadWatchSends()
	if err != nil {
		jm.enqueueWatchNotifications([]jobNotification{
			watchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+limitWatchText(err.Error(), watchReadErrorMaxChars)),
		})
		return true, err
	}
	pending := folded.Pending[persisted.Key]
	if pending == nil || pending.DeliveryID != persisted.DeliveryID || pending.UpdateSeq != persisted.UpdateSeq {
		verr := errors.New("stable watch pending frame did not survive durable refold")
		jm.enqueueWatchNotifications([]jobNotification{
			watchSendDiagnosticNotification(persisted.Key.WatchID, persisted.Key.ResolvedWatchedIdentity, "watch send stable enqueue failed: "+limitWatchText(verr.Error(), watchReadErrorMaxChars)),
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

func (jm *jobManager) beginStableWatchEnqueue(state jobstore.WatchSendState) (*delegateWatchReceipt, error) {
	if !state.StableReceiver {
		return nil, nil
	}
	if jm.delegateController == nil {
		return nil, errors.New("stable watch controller is unavailable")
	}
	jm.observeWatchReceiptBoundary()
	return jm.delegateController.BeginWatchEnqueue(
		state.SourceDelegateID,
		state.SourceDelegateGeneration,
		state.ReceiverDelegateID,
		state.DeliveryID,
		state.UpdateSeq,
		state.EndNotice,
	)
}

type watchSendPendingRecord struct {
	pendingEvents []jobstore.Event
	evictions     []watchSendEviction
	cfg           *watchConfig
	key           jobstore.WatchSendKey
	previous      *jobstore.WatchSendState
	// reservedDelivery is the delivery id of the frame whose fire the plan
	// pruned, under a delivery claim the plan took so no drain can deliver it
	// before this frame is published. persistPendingWatchSend releases it
	// exactly once, on every exit.
	reservedDelivery string
	// persisted is the exact state written to the pending map and event log
	// (post-coalescing: unioned provenance, recomputed self-influence depth).
	persisted jobstore.WatchSendState
}

type watchSendEviction struct {
	terminal   watchSendTerminalSnapshot
	diagnostic jobNotification
}

func (jm *jobManager) planWatchSendPending(state jobstore.WatchSendState, d watchSendDelivery) watchSendPendingRecord {
	now := jm.now()
	jm.mu.Lock()
	defer jm.mu.Unlock()

	if !jm.isCurrentWatchSendDeliveryLocked(d) {
		return watchSendPendingRecord{}
	}
	cfg := d.cfg
	if settled, ok := cfg.settledUpdateSeq[state.Key]; ok && state.UpdateSeq <= settled {
		return watchSendPendingRecord{}
	}
	// The pending map is created only after the pending event is durable.
	record := watchSendPendingRecord{
		cfg: cfg,
		key: state.Key,
	}
	if existing := cfg.pending[state.Key]; existing != nil {
		if state.UpdateSeq < existing.UpdateSeq {
			return watchSendPendingRecord{}
		}
		previous := *existing
		record.previous = &previous
		if d.watchTarget == hubRosterWatchKey {
			state.Frame = mergeHubRosterFrames(existing.Frame, state.Frame)
		}
		state.CoalescedCount = existing.CoalescedCount + 1
		state.CreatedAt = existing.CreatedAt
		// A superseded frame the receiver never took can never count toward
		// the runaway fuse. Its fire entry is spend from the record's bounded
		// ancestry, and enough of them evict the delivered ancestors the fuse
		// does count. Drop it here, where supersession is known, and only for
		// a frame no receipt, claim or delivered marker holds.
		if !jm.supersededFireStillCountsLocked(existing.DeliveryID) {
			// Pruning is a decision about a frame that is still the pending
			// frame in this map until the replacement commits, an fsync and a
			// store refold later. Hold the frame's delivery claim across that
			// window, so a drain cannot deliver it after its fire is gone —
			// the fuse would then count one fewer delivered ancestor than
			// reality. The claim is released once the replacement is
			// published, or when the persist fails.
			if jm.claimWatchSendDeliveryLocked(existing.DeliveryID) {
				record.reservedDelivery = existing.DeliveryID
				// Prune a private copy: existing is the published pending frame,
				// and a replacement that never reaches the store must leave it
				// deliverable with its own fire still counted.
				pruned := *existing
				pruned.Provenance = provenance.Clone(existing.Provenance)
				provenance.DropSupersededDelivery(pruned.Provenance, existing.DeliveryID)
				existing = &pruned
			}
		}
		// The coalesced frame stands in for both the superseded delivery and this
		// one, so it must carry both causes so either's downstream echo is
		// recognized — and the breaker must judge the UNION: two below-threshold
		// branches with disjoint delivered priors can cross the runaway
		// threshold only together.
		state.Provenance = provenance.Union(existing.Provenance, state.Provenance)
		if ud := jm.fuseDepthLocked(cfg, state.Provenance); ud > state.SelfInfluenceDepth {
			state.SelfInfluenceDepth = ud
		}
	}
	if state.CreatedAt.IsZero() {
		state.CreatedAt = now
	}
	state.UpdatedAt = now
	pendingState := state
	record.persisted = pendingState

	record.pendingEvents = []jobstore.Event{{
		Kind:      jobstore.EventWatchSendPending,
		TS:        now,
		WatchSend: &pendingState,
	}}
	projectedPending := len(cfg.pending)
	if cfg.pending[state.Key] == nil {
		projectedPending++
	}
	overflow := projectedPending - defaultWatchSendPendingCap
	for _, evictedKey := range cfg.pendingOrder {
		if overflow <= 0 {
			break
		}
		evicted := cfg.pending[evictedKey]
		if evicted == nil {
			continue
		}
		evictedState := *evicted
		evictedState.DiagnosticReason = "pending cap exceeded"
		record.evictions = append(record.evictions, watchSendEviction{
			terminal: watchSendTerminalSnapshot{cfg: cfg, events: []jobstore.Event{{
				Kind:      jobstore.EventWatchSendEvicted,
				TS:        now,
				WatchSend: &evictedState,
			}}},
			diagnostic: watchSendDiagnosticNotification(evictedState.Key.WatchID, evictedState.Key.ResolvedWatchedIdentity, "watch send evicted: "+evictedState.TriggerIdentity),
		})
		overflow--
	}
	return record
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
	if record.reservedDelivery == "" {
		return
	}
	jm.releaseWatchSendDeliveryClaim(record.reservedDelivery)
	jm.mu.Lock()
	if !jm.conditionFrameCanSettleLocked(record.cfg, record.reservedDelivery) {
		delete(record.cfg.conditionFrames, record.reservedDelivery)
	}
	jm.mu.Unlock()
}

// settleReplacedTranscribedFrameLocked records a caller frame the model already
// has as delivered after a newer frame replaced its pending state. Its delivery
// token is stale from then on, so nothing else can retry the record; without
// this the transcript entry stays behind, never counts as a delivered fire, and
// a loop that delivers every frame stays under the runaway depth. The pending
// map is left alone: the replacement installs its own state for the key. The
// caller holds jm.mu.
func (jm *jobManager) settleReplacedTranscribedFrameLocked(cfg *watchConfig, replaced *jobstore.WatchSendState) {
	if replaced == nil || replaced.DeliveryID == "" {
		return
	}
	if _, transcribed := jm.transcribedWatchSends[replaced.DeliveryID]; !transcribed {
		return
	}
	if jm.deliveredWatchSendIDs == nil {
		jm.deliveredWatchSendIDs = make(map[string]struct{})
	}
	jm.deliveredWatchSendIDs[replaced.DeliveryID] = struct{}{}
	delete(jm.transcribedWatchSends, replaced.DeliveryID)
	jm.countWatchDeliveryLocked(cfg)
	jm.settleConditionFrameLocked(cfg, replaced.DeliveryID)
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
	if record.cfg == nil || len(record.pendingEvents) == 0 {
		return ""
	}
	cfg := record.cfg
	if cfg.pending == nil {
		cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
	}
	current := cfg.pending[record.key]
	if current != nil && current.UpdateSeq > record.persisted.UpdateSeq {
		return ""
	}
	if current == nil {
		cfg.pendingOrder = append(cfg.pendingOrder, record.key)
	} else if replaced := current.DeliveryID; replaced != "" && replaced != record.persisted.DeliveryID {
		if _, delivering := jm.deliveringWatchSends[replaced]; delivering {
			if jm.supersededWatchSends == nil {
				jm.supersededWatchSends = make(map[string]struct{})
			}
			jm.supersededWatchSends[replaced] = struct{}{}
		} else if !jm.retryUnsettledWatchSendLocked(replaced) {
			// A caller frame already in the receiver's transcript has no token
			// left to retry it once this frame replaces its pending state, so
			// the replacement settles its in-memory accounting here. Its
			// content stays in the transcript; only the delivered record is
			// dropped, which is what the settle's retry bound would have done.
			jm.settleReplacedTranscribedFrameLocked(cfg, current)
			release = replaced
		}
	}
	persisted := record.persisted
	cfg.pending[record.key] = &persisted
	// The frame this one replaced can no longer settle as itself, so its
	// condition marker goes unless a delivery claim or the settlement retry
	// still owes it a settle.
	if current != nil && current.DeliveryID != persisted.DeliveryID && !jm.conditionFrameCanSettleLocked(cfg, current.DeliveryID) {
		delete(cfg.conditionFrames, current.DeliveryID)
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
	if cfg == nil || cfg.terminalDeliveryPending || len(cfg.pending) != 0 || jm.terminalFlush == nil {
		return
	}
	delete(jm.terminalFlush, cfg)
}

func (jm *jobManager) rememberDetachedPendingLocked(cfg *watchConfig) {
	if cfg == nil {
		return
	}
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	jm.terminalFlush[cfg] = true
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
		if target.cfg != nil && jm.watches[target.key] == target.cfg {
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
	if target.cfg == nil || jm.watches[target.key] != target.cfg {
		return false
	}
	if target.endReason != "" {
		jm.recordWatchEndedLocked(target.key, target.cfg, target.endReason)
	}
	closeWatchConfig(target.cfg)
	delete(jm.watches, target.key)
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

func (jm *jobManager) detachedWatchSendTerminalSnapshotsLocked(key watchKey, kind jobstore.EventKind, reason string, now time.Time) ([]*watchConfig, []watchSendTerminalSnapshot) {
	var cfgs []*watchConfig
	var snapshots []watchSendTerminalSnapshot
	for cfg := range jm.terminalFlush {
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

func (jm *jobManager) detachedWatchSendTerminalSnapshotsByWatchIDLocked(watchID string, kind jobstore.EventKind, reason string, now time.Time, allow func(*watchConfig) bool) ([]*watchConfig, []watchSendTerminalSnapshot, bool) {
	if watchID == "" {
		return nil, nil, false
	}
	var cfgs []*watchConfig
	var snapshots []watchSendTerminalSnapshot
	hidden := false
	for cfg := range jm.terminalFlush {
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
	return key.SendTo == runtimeMessageAliasWatched &&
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
	if key.SendTo == runtimeMessageAliasWatched {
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
		if cfg != nil && jm.terminalFlush != nil && jm.terminalFlush[cfg] {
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
	if len(events) > 1 && jm.appendEvents != nil {
		if err := jm.appendEvents(events); err != nil {
			return err
		}
		jm.noteAcceptedWatchEvents(events)
		return nil
	}
	for _, e := range events {
		if err := jm.appendEvent(e); err != nil {
			return err
		}
		jm.noteAcceptedWatchEvents([]jobstore.Event{e})
	}
	return nil
}

// appendWatchSendPendingState makes state the journal's pending send unless it
// already is, so that no attempt at a send that waits writes anything.
func (jm *jobManager) appendWatchSendPendingState(cfg *watchConfig, state jobstore.WatchSendState) error {
	if !jm.isCurrentPendingWatchSend(cfg, state) {
		return nil
	}
	folded, err := jm.store.LoadWatchSends()
	if err != nil {
		return err
	}
	if saved := folded.Pending[state.Key]; saved != nil && saved.DeliveryID == state.DeliveryID && saved.UpdateSeq == state.UpdateSeq && saved.Frame == state.Frame {
		return nil
	}
	pending := state
	return jm.appendWatchSendEvents([]jobstore.Event{{
		Kind:      jobstore.EventWatchSendPending,
		TS:        jm.now(),
		WatchSend: &pending,
	}})
}

type pendingWatchSendDelivery struct {
	cfg   *watchConfig
	state jobstore.WatchSendState
	// unarmed marks a settlement retry for a frame the receiver took whose
	// attention arm failed: the retry arms it before acknowledging it.
	unarmed bool
}

// drainJobManagerWatchSends drains jm through the session that owns jm. The
// receiver is the control surface for delegate-targeted sends; childSessionID is
// only the caller-token routing marker used when a parent scans a child store.
func (s *Session) drainJobManagerWatchSends(ctx context.Context, jm *jobManager, childSessionID string) (watchSendDrainResult, error) {
	var result watchSendDrainResult
	var errs []error
	retrySettled, err := jm.retryStableWatchSettlements()
	if err != nil {
		return result, err
	}
	if !retrySettled {
		return result, nil
	}
	for _, delivery := range jm.pendingWatchSendDeliveries(nil) {
		if jm.watchSendMustRest(delivery) {
			jm.releaseStableWatchReceipt(delivery.state.DeliveryID)
			continue
		}
		target := delivery.state.Key.ResolvedSendTo
		if target == runtimeMessageAliasCaller {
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
				jm.enqueue(watchSendTokenNotification("", delivery.state))
			}
			continue
		}
		delivered, err := jm.deliverPendingWatchSend(delivery.cfg, delivery.state, true)
		result.observerHandoff = result.observerHandoff || delivered
		if err != nil && !watchSendMustWait(err) {
			errs = append(errs, err)
		}
	}
	return result, errors.Join(errs...)
}

// pendingWatchSendDeliveries lists what jm still owes, the oldest send first
// whichever watch or run made it.
func (jm *jobManager) pendingWatchSendDeliveries(include func(*jobstore.WatchSendState) bool) []pendingWatchSendDelivery {
	jm.mu.Lock()
	all := jm.pendingWatchSendsLocked()
	jm.mu.Unlock()

	deliveries := all[:0]
	for _, delivery := range all {
		if include == nil || include(&delivery.state) {
			deliveries = append(deliveries, delivery)
		}
	}
	slices.SortStableFunc(deliveries, func(a, b pendingWatchSendDelivery) int {
		return compareWatchSendState(&a.state, &b.state)
	})
	return deliveries
}

func (jm *jobManager) pendingWatchSendsLocked() []pendingWatchSendDelivery {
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
	for _, cfg := range jm.watches {
		collect(cfg)
	}
	for cfg := range jm.terminalFlush {
		collect(cfg)
	}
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
	for key, cfg := range jm.watches {
		if key.Target == jobID && cfg.conditionFires == 0 {
			return true
		}
	}
	return false
}

// hasPendingWatchSends reports whether any live or terminal-flush watch config
// holds undelivered sends that go out without somebody's doing. Drain-loop tails
// use it to decide whether a wake needs a drain pass, so a send for a delegate
// that is set aside or stopped does not count: the delegate's return, or its
// next run, fetches it. One that still has its receipt does: the pass lets the
// receipt go, which a stop would wait for.
func (jm *jobManager) hasPendingWatchSends() bool {
	return jm.hasPendingStableWatchSettlementRetry() || slices.ContainsFunc(jm.pendingWatchSendDeliveries(nil), func(delivery pendingWatchSendDelivery) bool {
		return !jm.watchReceiverUnready(delivery) || jm.stableWatchReceipt(delivery.state.DeliveryID) != nil
	})
}

// hasDrivableWatchSends reports whether a drain can hand over a send now, so
// that a turn of the session's own is due for it. A send that a stop holds is
// owed but not drivable: a drive would find it held for as long as the stop
// lasts, and the end of the stop wakes the source (wakeOwedWatchSources). A
// drive that this wake finds running asks again once it is over, and the stop
// is gone from the controller before the wake goes out, so neither misses it.
func (jm *jobManager) hasDrivableWatchSends() bool {
	return jm.hasPendingStableWatchSettlementRetry() || slices.ContainsFunc(jm.pendingWatchSendDeliveries(nil), func(delivery pendingWatchSendDelivery) bool {
		return !jm.watchSendMustRest(delivery) || jm.stableWatchReceipt(delivery.state.DeliveryID) != nil
	})
}

// watchSendMustRest reports whether the send cannot go out until something wakes
// its source: its receiver is not ready for it, or a stop under way refuses it.
// A send with a receipt goes out despite that stop, which waits for it. The
// caller must not hold jm.mu.
func (jm *jobManager) watchSendMustRest(delivery pendingWatchSendDelivery) bool {
	if jm.watchReceiverUnready(delivery) {
		return true
	}
	state := &delivery.state
	return state.StableReceiver && jm.delegateController != nil && jm.stableWatchReceipt(state.DeliveryID) == nil &&
		jm.delegateController.stopHoldsWatchSend(state.SourceDelegateID, state.ReceiverDelegateID)
}

// watchReceiverUnready reports whether the send waits for a delegate that is set
// aside or that has not run since a stop. Staying at the source, the news of one
// watch folds into its latest frame. A send that is only to be acknowledged
// waits for nobody. The caller must not hold jm.mu.
func (jm *jobManager) watchReceiverUnready(delivery pendingWatchSendDelivery) bool {
	state := &delivery.state
	if !state.StableReceiver || state.ReceiverDelegateID == "" || jm.delegateController == nil || jm.watchSendTaken(state.DeliveryID) {
		return false
	}
	return jm.delegateController.newsWaits(state.ReceiverDelegateID, watchNewsSavedAt(delivery.cfg, *state))
}

// waitingWatchSends is the sends for which watchReceiverUnready holds. They are
// saved, and the receiver's return or its next run fetches them, in this process
// or a later one, so nothing is lost when the runtime of their source ends. try
// and ok are those of owedWatchSends.
func (jm *jobManager) waitingWatchSends(try bool) (waiting map[jobstore.WatchSendKey]bool, ok bool) {
	return jm.owedWatchSends(try, (*delegateTreeController).newsWaitsLocked)
}

// owedWatchSends is the sends to delegates, not yet taken, for which include
// holds; it is asked under the controller's lock about the receiver and the age
// of the news. With try it waits for no lock and reports ok only if it read both
// owners. The caller must not hold jm.mu.
func (jm *jobManager) owedWatchSends(try bool, include func(c *delegateTreeController, receiverID string, savedAt time.Time) bool) (included map[jobstore.WatchSendKey]bool, ok bool) {
	c := jm.delegateController
	if c == nil {
		return nil, true
	}
	if !try {
		jm.mu.Lock()
	} else if !jm.mu.TryLock() {
		return nil, false
	}
	var owed []pendingWatchSendDelivery
	for _, delivery := range jm.pendingWatchSendsLocked() {
		if _, taken := jm.unsettledWatchSends[delivery.state.DeliveryID]; !taken && delivery.state.StableReceiver && delivery.state.ReceiverDelegateID != "" {
			owed = append(owed, delivery)
		}
	}
	jm.mu.Unlock()
	if len(owed) == 0 {
		return nil, true
	}
	if !try {
		c.mu.Lock()
	} else if !c.mu.TryLock() {
		return nil, false
	}
	defer c.mu.Unlock()
	included = make(map[jobstore.WatchSendKey]bool, len(owed))
	for _, delivery := range owed {
		if include(c, delivery.state.ReceiverDelegateID, watchNewsSavedAt(delivery.cfg, delivery.state)) {
			included[delivery.state.Key] = true
		}
	}
	return included, true
}

// onlyWaitingWatchSends reports whether the ended watch cfg is kept for nothing
// but sends in waiting. The caller holds jm.mu.
func onlyWaitingWatchSends(cfg *watchConfig, waiting map[jobstore.WatchSendKey]bool) bool {
	if cfg.terminalDeliveryPending || len(cfg.pending) == 0 {
		return false
	}
	for key := range cfg.pending {
		if !waiting[key] {
			return false
		}
	}
	return true
}

func (jm *jobManager) anyWatchReceiverPresent(receivers map[string]struct{}) bool {
	for receiverID := range receivers {
		if !jm.watchReceiverAway(receiverID) {
			return true
		}
	}
	return false
}

// watchReceiverAway reports whether the receiver is a delegate that is set aside
// until its files can be read. The caller must not hold jm.mu.
func (jm *jobManager) watchReceiverAway(receiverDelegateID string) bool {
	return receiverDelegateID != "" && jm.delegateController != nil && jm.delegateController.awaitsStorage(receiverDelegateID)
}

func resolveWatchSendTarget(target, watchedJobID string) (string, error) {
	if target != runtimeMessageAliasWatched {
		return target, nil
	}
	// New watch configurations reject the watched alias. Keep resolution here
	// so historical pending sends can still be folded, drained, or cleared.
	if watchedJobID == "" || isWatchSessionTarget(watchedJobID) {
		return "", errors.New("watched_unresolved")
	}
	return watchedJobID, nil
}
