package agent

import (
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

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
	for _, cfg := range jm.watches {
		if cfg.pending[key] != nil {
			return cfg
		}
	}
	for cfg := range jm.terminalFlush {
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
	if jm.terminalFlush == nil {
		jm.terminalFlush = make(map[*watchConfig]bool)
	}
	for _, cfg := range cfgs {
		if len(cfg.pending) != 0 {
			jm.terminalFlush[cfg] = true
		}
	}
	return nil
}
