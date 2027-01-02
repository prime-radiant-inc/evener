package agent

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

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
