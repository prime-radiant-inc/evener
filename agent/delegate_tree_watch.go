package agent

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/transcript"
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
	if aggregate == nil || !aggregate.CurrentRunOpen || aggregate.Phase != delegatestore.PhaseRunning || live == nil || live.binding == nil || !live.binding.ready || live.binding.runtime == nil {
		return delegateWatchSourceBinding{}, fmt.Errorf("source_not_watchable: stable delegate %q is not running", sourceID)
	}
	if c.stopCoversLocked(sourceID) {
		return delegateWatchSourceBinding{}, errDelegateTargetBusy
	}
	lease := live.binding.lease
	return delegateWatchSourceBinding{lease: &lease, runtime: live.binding.runtime}, nil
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
	if parent == nil || !parent.CurrentRunOpen || parent.Phase != delegatestore.PhaseRunning || live == nil || live.binding == nil || !live.binding.ready || live.binding.runtime == nil {
		return delegateWatchSourceBinding{}, fmt.Errorf("source_not_watchable: parent delegate %q is not running", parentID)
	}
	lease := live.binding.lease
	return delegateWatchSourceBinding{lease: &lease, runtime: live.binding.runtime}, nil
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
	c.nextToken++
	receipt := &delegateWatchReceipt{
		controller: c, token: c.nextToken,
		sourceDelegateID: sourceID, sourceGeneration: sourceGeneration,
		receiverDelegateID: receiverID, deliveryID: deliveryID, updateSeq: updateSeq,
	}
	c.watchEnqueues[receipt.token] = receipt
	c.evidenceVersion++
	return receipt, nil
}

func (c *delegateTreeController) CompleteWatchEnqueue(receipt *delegateWatchReceipt) (*delegateWatchReceipt, error) {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	if receipt == nil || receipt.controller != c || c.watchEnqueues[receipt.token] != receipt {
		return nil, errDelegateStaleLease
	}
	delete(c.watchEnqueues, receipt.token)
	if c.stop != nil {
		delete(c.stop.watchEnqueues, receipt.token)
	}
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
	delete(c.watchEnqueues, receipt.token)
	if c.stop != nil {
		delete(c.stop.watchEnqueues, receipt.token)
	}
	c.evidenceVersion++
	c.signalStopProgressLocked()
}

// AcquireWatchDelivery admits the delivery of a send its source already made.
// The send outlives the run that made it: a source that has ended that run, or
// begun another, still owes it, and a run never comes back, so refusing it for
// its generation would refuse it for ever.
func (c *delegateTreeController) AcquireWatchDelivery(sourceID string, sourceGeneration uint64, receiverID, deliveryID string, updateSeq uint64) (*delegateWatchReceipt, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return nil, retirementErr
	}
	defer retirementRelease()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.validateWatchRouteLocked(sourceID, receiverID); err != nil {
		return nil, err
	}
	for _, receipt := range c.watchDeliveries {
		if receipt != nil && receipt.deliveryID == deliveryID && receipt.updateSeq == updateSeq {
			if receipt.sourceDelegateID != sourceID || receipt.sourceGeneration != sourceGeneration || receipt.receiverDelegateID != receiverID {
				return nil, errDelegateStaleLease
			}
			return receipt, nil
		}
	}
	if c.stopIntersectsWatchLocked(sourceID, receiverID) {
		return nil, errDelegateTargetBusy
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

// errWatchReceiverGone refuses a watch send whose receiver never takes news
// again. Every other refusal ends with a change of the receiver's state.
var errWatchReceiverGone = fmt.Errorf("%w", errDelegateDeliveryReceiverUnavailable)

// watchSendMustWait reports whether err refuses a watch send only for now: a
// stop or a close is under way, or the receiver cannot take news yet. Nothing
// failed, and the send stays owed.
func watchSendMustWait(err error) bool {
	return errors.Is(err, errDelegateTargetBusy) || errors.Is(err, errDelegateDeliveryReceiverUnavailable)
}

// watchSendTaker is who takes state now: its receiver or, once that one is
// closed for good, the root, which takes over what a closed delegate is owed.
// Only a send of the root itself then has nobody left to take it.
func (c *delegateTreeController) watchSendTaker(state jobstore.WatchSendState) (receiver delegateDeliveryReceiver, delegateID string, err error) {
	receiver, err = c.stableWatchReceiver(state.ReceiverSessionID, state.ReceiverDelegateID)
	if !errors.Is(err, errWatchReceiverGone) || state.SourceDelegateID == "" {
		return receiver, state.ReceiverDelegateID, err
	}
	receiver, err = c.stableWatchReceiver(c.rootSessionID, "")
	return receiver, "", err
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
		return nil, errWatchReceiverGone
	}
	// A closed delegate may still have a runtime, which reads nothing any more.
	if aggregate.Phase == delegatestore.PhaseClosed {
		return nil, errWatchReceiverGone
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

// wakeOwedWatchSources wakes every live session that owes a watch send, whose
// loop then delivers it, and hands over what waits in the journals of delegates
// without a runtime. What held a send back calls it once it no longer does.
func (c *delegateTreeController) wakeOwedWatchSources() {
	for _, source := range c.watchSourceSessions() {
		if source.jobManager != nil && source.jobManager.hasPendingWatchSends() {
			source.jobManager.kick()
		}
	}
	c.mu.Lock()
	c.coldWatchWakes++
	var sources []string
	for id := range c.coldWatchOwed {
		if c.coldWatchSourceLocked(id) && c.coldWatchReceiverReadyLocked(id) {
			sources = append(sources, id)
		}
	}
	c.mu.Unlock()
	slices.Sort(sources)
	for _, sourceID := range sources {
		if err := c.deliverColdWatchSendsOf(sourceID); err != nil {
			slog.Warn("watch news of a delegate without a runtime still waits", "delegate", sourceID, "err", err)
		}
	}
}

// deliverColdWatchSends hands over the sends that wait in the journals of all
// delegates without a runtime. No wake reaches those: they have no loop. What
// cannot go out now is remembered for the next wake.
func (c *delegateTreeController) deliverColdWatchSends() error {
	c.mu.Lock()
	c.coldWatchWakes++
	sources := make([]string, 0, len(c.durable))
	for id, aggregate := range c.durable {
		if aggregate != nil && c.unavailable[id] == nil {
			sources = append(sources, id)
		}
	}
	c.mu.Unlock()
	slices.Sort(sources)
	var errs []error
	for _, sourceID := range sources {
		errs = append(errs, c.deliverColdWatchSendsOf(sourceID))
	}
	return errors.Join(errs...)
}

// coldWatchSourceLocked reports whether nothing has the journal of the delegate
// open or is about to open it. Callers must hold c.mu.
func (c *delegateTreeController) coldWatchSourceLocked(sourceID string) bool {
	live := c.live[sourceID]
	return !c.closing && c.unavailable[sourceID] == nil && c.durable[sourceID].Phase != delegatestore.PhaseRunning &&
		(live == nil || live.runtime == nil && live.binding == nil) &&
		c.releasing[sourceID] == nil && c.laneRestores[sourceID] == 0 && !c.reclamationCoversLocked(sourceID) &&
		!c.delegateStartReservedLocked(sourceID)
}

func (c *delegateTreeController) delegateStartReservedLocked(delegateID string) bool {
	for _, reservation := range c.reservations {
		if reservation.delegateID == delegateID {
			return true
		}
	}
	return false
}

// noteColdWatchOwedLocked remembers that sends wait in the journal of a delegate
// without a runtime: for each receiver the time of the newest, or nil when only
// the journal can tell. Callers must hold c.mu.
func (c *delegateTreeController) noteColdWatchOwedLocked(sourceID string, newest map[string]time.Time) {
	if c.coldWatchOwed == nil {
		c.coldWatchOwed = make(map[string]map[string]time.Time)
	}
	c.coldWatchOwed[sourceID] = newest
}

// coldWatchReceiverReadyLocked reports, without the disk, whether a send that
// waits in the journal of the source may be able to go out.
func (c *delegateTreeController) coldWatchReceiverReadyLocked(sourceID string) bool {
	newest, owed := c.coldWatchOwed[sourceID]
	if !owed || newest == nil {
		return owed
	}
	for receiverID, savedAt := range newest {
		if !c.newsWaitsLocked(receiverID, savedAt) {
			return true
		}
	}
	return false
}

// deliverColdWatchSendsOf hands over what the source owes. A wake that comes
// during a pass finds the source taken, so the pass is made again for it.
func (c *delegateTreeController) deliverColdWatchSendsOf(sourceID string) error {
	for {
		c.mu.Lock()
		if !c.coldWatchSourceLocked(sourceID) {
			if live := c.live[sourceID]; live == nil || live.runtime == nil {
				c.noteColdWatchOwedLocked(sourceID, nil)
			}
			c.mu.Unlock()
			return nil
		}
		wakes := c.coldWatchWakes
		path := filepath.Join(jobsDir(c.stateDir, c.durable[sourceID].Descriptor.ChildSessionID), "jobs.jsonl")
		c.mu.Unlock()
		newest, err := c.passColdWatchSends(sourceID, path)
		c.mu.Lock()
		if err != nil {
			newest = nil
		}
		if newest != nil && len(newest) == 0 {
			delete(c.coldWatchOwed, sourceID)
		} else {
			c.noteColdWatchOwedLocked(sourceID, newest)
		}
		again := err == nil && c.coldWatchWakes != wakes && c.coldWatchReceiverReadyLocked(sourceID)
		c.mu.Unlock()
		if !again {
			return err
		}
	}
}

// passColdWatchSends delivers the sends in the journal at path that can go out,
// and returns the newest time of the others for each receiver, or nil when it
// could not tell them.
func (c *delegateTreeController) passColdWatchSends(sourceID, path string) (newest map[string]time.Time, err error) {
	waits := func(state jobstore.WatchSendState) {
		if savedAt := coldWatchNewsSavedAt(state); newest[state.ReceiverDelegateID].Before(savedAt) || newest[state.ReceiverDelegateID].IsZero() {
			newest[state.ReceiverDelegateID] = savedAt
		}
	}
	ready := func() ([]jobstore.WatchSendState, error) {
		newest = make(map[string]time.Time)
		saved, _, err := jobstore.ReadEventsWhere(path, func(event *jobstore.Event) bool { return event.WatchSend != nil })
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		var states []jobstore.WatchSendState
		for _, state := range jobstore.FoldWatchSends(saved).Pending {
			switch {
			case !state.StableReceiver:
			case c.coldWatchSendWaits(*state):
				waits(*state)
			default:
				states = append(states, *state)
			}
		}
		slices.SortFunc(states, func(a, b jobstore.WatchSendState) int { return compareWatchSendState(&a, &b) })
		return states, err
	}
	if states, err := ready(); err != nil || len(states) == 0 {
		return newest, err
	}
	c.mu.Lock()
	if !c.coldWatchSourceLocked(sourceID) {
		c.mu.Unlock()
		return nil, nil
	}
	claim := c.armRuntimeReclamationClaimLocked(nil, []delegateRuntimeReclamationEntry{{delegateID: sourceID}})
	c.mu.Unlock()
	defer func() { err = errors.Join(err, c.AbortRuntimeReclamation(claim)) }()
	// A run of the source may have come and gone before the claim.
	states, err := ready()
	if err != nil || len(states) == 0 {
		return newest, err
	}
	store, err := jobstore.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	for _, state := range states {
		if err := c.deliverColdWatchSend(store, state); watchSendMustWait(err) {
			waits(state)
		} else if err != nil {
			return nil, err
		}
	}
	return newest, nil
}

// coldWatchNewsSavedAt is watchNewsSavedAt for a send that no runtime holds.
func coldWatchNewsSavedAt(state jobstore.WatchSendState) time.Time {
	if state.EndNotice {
		return time.Time{}
	}
	return state.UpdatedAt
}

func (c *delegateTreeController) coldWatchSendWaits(state jobstore.WatchSendState) bool {
	return state.StableReceiver && c.newsWaits(state.ReceiverDelegateID, coldWatchNewsSavedAt(state))
}

func (c *delegateTreeController) deliverColdWatchSend(store *jobstore.Store, state jobstore.WatchSendState) error {
	savedAt := coldWatchNewsSavedAt(state)
	if c.newsWaits(state.ReceiverDelegateID, savedAt) {
		return errDelegateDeliveryReceiverUnavailable
	}
	receipt, err := c.AcquireWatchDelivery(state.SourceDelegateID, state.SourceDelegateGeneration, state.ReceiverDelegateID, state.DeliveryID, state.UpdateSeq)
	if err != nil {
		return err
	}
	defer func() { _ = c.CompleteWatchDelivery(receipt) }()
	receiver, takerID, err := c.watchSendTaker(state)
	if err != nil {
		return err
	}
	attentionID := stableWatchAttentionID(state)
	if _, err := receiver.appendDelegateNotificationDurably(attentionID, stableWatchNotificationContent(state.Frame)); err != nil {
		return err
	}
	if err := armWatchNews(c, receiver, takerID, attentionID, savedAt); err != nil {
		return err
	}
	return store.Append(jobstore.Event{Kind: jobstore.EventWatchSendDelivered, TS: c.now(), WatchSend: &state})
}

// validateWatchReceiptLocked admits a new send. Only the source's current run
// may start one; terminalSource lets that run's end notice in after it closed.
func (c *delegateTreeController) validateWatchReceiptLocked(sourceID string, sourceGeneration uint64, receiverID string, terminalSource bool) error {
	if err := c.validateWatchRouteLocked(sourceID, receiverID); err != nil {
		return err
	}
	if sourceID != "" {
		aggregate := c.durable[sourceID]
		if aggregate.Generation != sourceGeneration || (!terminalSource && !aggregate.CurrentRunOpen) {
			return errDelegateStaleLease
		}
	}
	return nil
}

// validateWatchRouteLocked checks that both ends of a watch send are delegates
// this controller knows, whatever run either is in.
func (c *delegateTreeController) validateWatchRouteLocked(sourceID, receiverID string) error {
	if c.closing {
		return errDelegateTargetBusy
	}
	if sourceID != "" && c.durable[sourceID] == nil {
		return errDelegateStaleLease
	}
	if receiverID != "" && c.durable[receiverID] == nil {
		return errDelegateNotControllable
	}
	return nil
}

func (c *delegateTreeController) stopHoldsWatchSend(sourceID, receiverID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopIntersectsWatchLocked(sourceID, receiverID)
}

// newsWaits reports whether news saved at savedAt waits at its source for the
// delegate, which is set aside or has not run since a stop.
func (c *delegateTreeController) newsWaits(delegateID string, savedAt time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.newsWaitsLocked(delegateID, savedAt)
}

func (c *delegateTreeController) newsWaitsLocked(delegateID string, savedAt time.Time) bool {
	_, away := c.awaitedDelegatesLocked()[delegateID]
	return away || c.stopQuietsNewsLocked(delegateID, savedAt)
}

// collectOwedWatchNews brings the delegate, at the start of a run, the sends that
// waited for it at their sources, so that its first request holds them. What
// cannot go out now stays owed, and its source is woken for it.
func (c *delegateTreeController) collectOwedWatchNews(delegateID string) error {
	c.mu.Lock()
	resumed := c.stopHistory.resumed[delegateID]
	delete(c.stopHistory.resumed, delegateID)
	c.mu.Unlock()
	var err error
	if resumed {
		err = c.deliverColdWatchSends()
	}
	for _, source := range c.watchSourceSessions() {
		if source.jobManager == nil || source.owningDelegateID == delegateID {
			continue
		}
		for _, delivery := range source.jobManager.pendingWatchSendDeliveries(func(state *jobstore.WatchSendState) bool {
			return state.StableReceiver && state.ReceiverDelegateID == delegateID
		}) {
			if _, failed := source.jobManager.deliverPendingWatchSend(delivery.cfg, delivery.state, true); failed != nil {
				source.jobManager.kick()
				break
			}
		}
	}
	return err
}

// handOverWatchSendsOfClosed sends on what live delegates that can take no turn
// any more owe others: closed is the subtree of a closure, whose loops never
// drive again.
func (c *delegateTreeController) handOverWatchSendsOfClosed(closed map[string]struct{}) {
	for _, source := range c.watchSourceSessions() {
		if _, member := closed[source.owningDelegateID]; !member || source.jobManager == nil {
			continue
		}
		for _, delivery := range source.jobManager.pendingWatchSendDeliveries(nil) {
			if source.jobManager.watchSendMustRest(delivery) {
				continue
			}
			if _, err := source.jobManager.deliverPendingWatchSend(delivery.cfg, delivery.state, true); err != nil {
				slog.Warn("watch news of a delegate below a closed one waits for the next start", "delegate", source.owningDelegateID, "delivery", delivery.state.DeliveryID, "err", err)
				break
			}
		}
	}
}

// newsOutlivesSourceLocked reports whether news saved at savedAt stays owed when
// the runtime of its source ends: it waits for the delegate, or for the root to
// take it over because the delegate is closed for good. Callers must hold c.mu.
func (c *delegateTreeController) newsOutlivesSourceLocked(delegateID string, savedAt time.Time) bool {
	_, closedID := c.ancestorFenceLocked(delegateID)
	return closedID != "" || c.newsWaitsLocked(delegateID, savedAt)
}

func (c *delegateTreeController) stopIntersectsWatchLocked(sourceID, receiverID string) bool {
	if c.stop == nil {
		return false
	}
	_, sourceCovered := c.stop.members[sourceID]
	_, receiverCovered := c.stop.members[receiverID]
	return sourceCovered || receiverCovered
}

type stableWatchBootstrapSnapshot struct {
	stateDir      string
	storePaths    []string
	sourceByPath  map[string]string // the delegate each store belongs to; empty for the root
	receiverByID  map[string]stableWatchReceiverSnapshot
	unavailable   map[string]bool
	waits         func(jobstore.WatchSendState) bool // the send stays at its source
	attentionOpen delegateAttentionWriterOpener
	now           func() time.Time
}

type stableWatchReceiverSnapshot struct {
	sessionID     string
	transcriptRef string
	closed        bool // for good, so that the root takes its news
}

type stableWatchDeliveryIdentity struct {
	deliveryID string
	updateSeq  uint64
}

// exactUnacknowledgedStableWatchSends reconstructs exact crash-repair
// candidates from the existing source journal. A newer coalesced cursor does
// not erase an older identity here: the receiver transcript separately proves
// whether that older frame crossed its durability boundary.
func exactUnacknowledgedStableWatchSends(events []jobstore.Event) []jobstore.WatchSendState {
	terminal := make(map[stableWatchDeliveryIdentity]struct{})
	pending := make(map[stableWatchDeliveryIdentity]jobstore.WatchSendState)
	for _, event := range events {
		state := event.WatchSend
		if state == nil || state.DeliveryID == "" {
			continue
		}
		identity := stableWatchDeliveryIdentity{deliveryID: state.DeliveryID, updateSeq: state.UpdateSeq}
		switch event.Kind {
		case jobstore.EventWatchSendPending:
			if !state.StableReceiver {
				continue
			}
			if _, settled := terminal[identity]; settled {
				continue
			}
			pending[identity] = *state
		case jobstore.EventWatchSendDelivered, jobstore.EventWatchSendDropped, jobstore.EventWatchSendEvicted:
			terminal[identity] = struct{}{}
			delete(pending, identity)
		}
	}
	states := make([]jobstore.WatchSendState, 0, len(pending))
	for _, state := range pending {
		states = append(states, state)
	}
	slices.SortFunc(states, func(a, b jobstore.WatchSendState) int {
		if c := compareWatchSendState(&a, &b); c != 0 {
			return c
		}
		return cmp.Compare(a.DeliveryID, b.DeliveryID)
	})
	return states
}

// repairStableWatchDeliveriesForBootstrap completes source-journal handoffs
// before the controller is published. Process receipts do not survive a crash,
// so startup refolds each stable pending cursor, durably appends its exact
// receiver attention, and only then acknowledges the source journal.
func repairStableWatchDeliveriesForBootstrap(c *delegateTreeController) error {
	if c == nil {
		return errors.New("stable watch bootstrap controller is nil")
	}
	snapshot := c.stableWatchBootstrapSnapshot()
	for _, storePath := range snapshot.storePaths {
		sourceID := snapshot.sourceByPath[storePath]
		for {
			snapshot.unavailable = c.unavailableDelegateIDs()
			if snapshot.unavailable[sourceID] {
				break
			}
			err := repairStableWatchStoreForBootstrap(snapshot, storePath)
			if err == nil {
				break
			}
			// A receiver that fails is set aside, and the frames for the
			// others go through on the next pass.
			if c.noteStorageFailure(err) || c.noteStorageUnavailable(sourceID, err) {
				continue
			}
			return err
		}
	}
	return nil
}

func (c *delegateTreeController) stableWatchBootstrapSnapshot() stableWatchBootstrapSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	paths := map[string]string{
		filepath.Join(jobsDir(c.stateDir, c.rootSessionID), "jobs.jsonl"): "",
	}
	receivers := map[string]stableWatchReceiverSnapshot{
		"": {sessionID: c.rootSessionID, transcriptRef: "local:" + c.rootSessionID},
	}
	for id, aggregate := range c.durable {
		if aggregate == nil {
			continue
		}
		descriptor := aggregate.Descriptor
		paths[filepath.Join(jobsDir(c.stateDir, descriptor.ChildSessionID), "jobs.jsonl")] = id
		receivers[id] = stableWatchReceiverSnapshot{
			sessionID:     descriptor.ChildSessionID,
			transcriptRef: descriptor.TranscriptRef,
			closed:        aggregate.Phase == delegatestore.PhaseClosed,
		}
	}
	storePaths := make([]string, 0, len(paths))
	for path := range paths {
		storePaths = append(storePaths, path)
	}
	slices.Sort(storePaths)
	return stableWatchBootstrapSnapshot{
		stateDir:      c.stateDir,
		storePaths:    storePaths,
		sourceByPath:  paths,
		receiverByID:  receivers,
		waits:         c.coldWatchSendWaits,
		attentionOpen: c.attentionOpen,
		now:           c.now,
	}
}

func repairStableWatchStoreForBootstrap(snapshot stableWatchBootstrapSnapshot, storePath string) (err error) {
	info, err := os.Stat(storePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat stable watch source journal: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("stable watch source journal %s is not a regular file", storePath)
	}
	// Read before opening: opening a store decodes its whole journal, and is
	// needed only to acknowledge a watch send or to cut a torn tail.
	eventsLog, diagnostics, err := jobstore.ReadEventsWhere(storePath, func(event *jobstore.Event) bool { return event.WatchSend != nil })
	if err != nil {
		return err
	}
	if len(eventsLog) == 0 && !diagnostics.TornTail {
		return nil
	}
	store, err := jobstore.Open(storePath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	folded := jobstore.FoldWatchSends(eventsLog)
	pending := make([]jobstore.WatchSendState, 0, len(folded.Pending))
	current := make(map[stableWatchDeliveryIdentity]struct{}, len(folded.Pending))
	for _, state := range folded.Pending {
		// What waits for its receiver's return or next run stays pending in its
		// source, from where a closure of the receiver can still send it to the
		// root.
		if state == nil || !state.StableReceiver || snapshot.unavailable[state.ReceiverDelegateID] || snapshot.waits(*state) {
			continue
		}
		pending = append(pending, *state)
		// A frame that a closed receiver took before it closed is acknowledged
		// below; only one it never had goes to the root.
		if !snapshot.receiverByID[state.ReceiverDelegateID].closed {
			current[stableWatchDeliveryIdentity{deliveryID: state.DeliveryID, updateSeq: state.UpdateSeq}] = struct{}{}
		}
	}
	slices.SortFunc(pending, func(a, b jobstore.WatchSendState) int {
		if c := compareWatchSendState(&a, &b); c != 0 {
			return c
		}
		return cmp.Compare(a.DeliveryID, b.DeliveryID)
	})
	for _, state := range exactUnacknowledgedStableWatchSends(eventsLog) {
		identity := stableWatchDeliveryIdentity{deliveryID: state.DeliveryID, updateSeq: state.UpdateSeq}
		if _, isCurrent := current[identity]; isCurrent || snapshot.unavailable[state.ReceiverDelegateID] {
			continue
		}
		receiver, ok := snapshot.receiverByID[state.ReceiverDelegateID]
		if !ok || receiver.sessionID == "" || receiver.transcriptRef == "" || receiver.sessionID != state.ReceiverSessionID {
			continue
		}
		path, sessionID, err := delegateTranscriptPathFromRef(snapshot.stateDir, receiver.transcriptRef)
		if err != nil {
			return err
		}
		if sessionID != receiver.sessionID {
			return fmt.Errorf("stable watch receiver transcript session %q does not match %q", sessionID, receiver.sessionID)
		}
		fold, err := readDelegateAttentionFold(path, sessionID)
		if err != nil {
			return delegateStorageFailure(state.ReceiverDelegateID, err)
		}
		if _, exists := fold.content[stableWatchAttentionID(state)]; !exists {
			continue
		}
		now := time.Now().UTC()
		if snapshot.now != nil {
			now = snapshot.now()
		}
		acknowledged := state
		if err := store.Append(jobstore.Event{
			Kind:      jobstore.EventWatchSendDelivered,
			TS:        now,
			WatchSend: &acknowledged,
		}); err != nil {
			return err
		}
	}
	for _, state := range pending {
		current, err := store.LoadWatchSends()
		if err != nil {
			return err
		}
		exact := current.Pending[state.Key]
		if exact == nil || exact.DeliveryID != state.DeliveryID || exact.UpdateSeq != state.UpdateSeq {
			continue
		}
		receiver, ok := snapshot.receiverByID[state.ReceiverDelegateID]
		if !ok || receiver.sessionID == "" || receiver.transcriptRef == "" || receiver.sessionID != state.ReceiverSessionID {
			return fmt.Errorf("stable watch receiver %q is unavailable", state.ReceiverDelegateID)
		}
		takerID := state.ReceiverDelegateID
		if receiver.closed {
			takerID, receiver = "", snapshot.receiverByID[""]
		}
		path, sessionID, err := delegateTranscriptPathFromRef(snapshot.stateDir, receiver.transcriptRef)
		if err != nil {
			return err
		}
		if sessionID != receiver.sessionID {
			return fmt.Errorf("stable watch receiver transcript session %q does not match %q", sessionID, receiver.sessionID)
		}
		now := time.Now().UTC()
		if snapshot.now != nil {
			now = snapshot.now()
		}
		open := snapshot.attentionOpen
		if open == nil {
			open = transcript.OpenWriterForSession
		}
		if _, err := appendColdDelegateNotificationDurablyWithOpen(path, sessionID, stableWatchAttentionID(state), stableWatchNotificationContent(state.Frame), now, open); err != nil {
			return delegateStorageFailure(takerID, err)
		}
		if err := store.Append(jobstore.Event{
			Kind:      jobstore.EventWatchSendDelivered,
			TS:        now,
			WatchSend: exact,
		}); err != nil {
			return err
		}
	}
	return nil
}
