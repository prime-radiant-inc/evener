package agent

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
)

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
