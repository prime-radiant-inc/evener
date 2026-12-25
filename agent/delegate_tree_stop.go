package agent

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
)

// errDelegateGenerationMismatch is returned by StopSubtreeGeneration when the
// caller no longer holds the target delegate: a message has moved it past the
// expected generation.
var errDelegateGenerationMismatch = errors.New("delegate generation mismatch")

// errDelegateStopCoveredByAncestor reports a generation-fenced stop whose
// target is already a member of an in-flight ancestor subtree stop. The
// ancestor's stop owns the target's cancellation, so waiting on it from
// inside that subtree would wait for the waiter.
var errDelegateStopCoveredByAncestor = errors.New("delegate already covered by ancestor subtree stop")

type delegateStopState struct {
	requestSeq        uint64
	targetID          string
	previousLifecycle delegateLifecycle
	outcome           string
	members           map[string]struct{}
	active            map[delegateLease]struct{}
	starts            map[uint64]struct{}
	work              map[delegateWorkToken]string
	deliveries        map[delegateDeliveryToken]struct{}
	quietClaims       map[uint64]struct{}
	steeringClaims    map[uint64]struct{}
	modelClaims       map[uint64]struct{}
	settlementClaims  map[uint64]struct{}
	watchEnqueues     map[uint64]struct{}
	watchDeliveries   map[uint64]struct{}
	waiters           []*delegateInlineWaiter
	done              chan struct{}
	progress          chan struct{}
	// retryArmed marks a scheduled wake for a transient stop-delivery
	// acknowledgment failure. The drain parks on progress meanwhile, so one
	// arm per failure keeps repeated store errors from stacking timers.
	retryArmed bool
	// failureWarned marks a stop whose driver's failure has had its one warning.
	failureWarned bool
	driver        *delegateStopDriver
}

type delegateStopDriver struct {
	done   chan struct{}
	err    error
	ctx    context.Context
	cancel context.CancelFunc
	// retryDelay is the pause before the driver that follows this one's failure.
	retryDelay time.Duration
}

// newDelegateStopDriver mints a driver whose drain is bounded by a context the
// close joins cancel once they give up on it. Without that wake a driver parked
// on delegate stop progress would outlive the closed store for the life of the
// process: nothing else signals a stop whose evidence can never advance again.
func newDelegateStopDriver() *delegateStopDriver {
	ctx, cancel := context.WithCancel(context.Background())
	return &delegateStopDriver{done: make(chan struct{}), ctx: ctx, cancel: cancel, retryDelay: jobNotificationRetryInitialDelay}
}

// abandon cancels the drain context so the driver exits even when it is parked
// on stop progress. It is safe on a nil driver and on an already-finished one.
func (d *delegateStopDriver) abandon() {
	if d != nil && d.cancel != nil {
		d.cancel()
	}
}

type delegateStopResult struct {
	id                string
	previousLifecycle delegateLifecycle
	lifecycle         delegateLifecycle
	outcome           string
	requestSeq        uint64
	done              <-chan struct{}
}

type delegateCancelPlan struct {
	requestSeq uint64
	targetID   string
	cancel     []context.CancelFunc
	children   []*Session
	shells     []delegateShellWork
	waiters    []*delegateInlineWaiter
}

func (c *delegateTreeController) StopSubtree(actor delegateActor, targetID string) (delegateStopResult, delegateCancelPlan, delegateMutationPlans, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, retirementErr
	}
	defer retirementRelease()
	c.mu.Lock()
	if c.stop == nil {
		if err := c.authorizeMutationLocked(actor, targetID); err != nil {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
		}
	}
	result, cancel, plans, err := c.stopSubtreeLocked(actor, targetID, false)
	c.mu.Unlock()
	return result, cancel, plans, err
}

// StopSubtreeAndDrive admits the durable stop and gives its reconciliation to
// the root runtime. The driver is process-only and unique for the exact stop;
// callers may stop waiting without stopping reconciliation.
//
// ctx bounds the caller's own wait; admission is immediate because an
// uncommitted attention reservation is canceled through the stop's start
// claim instead of being waited on.
func (c *delegateTreeController) StopSubtreeAndDrive(ctx context.Context, actor delegateActor, targetID string) (delegateStopResult, delegateCancelPlan, delegateMutationPlans, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, retirementErr
	}
	handedOff := false
	defer func() {
		if !handedOff {
			retirementRelease()
		}
	}()
	c.mu.Lock()
	if c.stop == nil {
		if err := c.authorizeMutationLocked(actor, targetID); err != nil {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
		}
	}
	if c.closing {
		c.mu.Unlock()
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateTargetBusy
	}
	if c.rootRuntime == nil {
		c.mu.Unlock()
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errors.New("delegate root runtime is unavailable")
	}
	if c.stop == nil && c.stopDriver != nil {
		select {
		case <-c.stopDriver.done:
		default:
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateTargetBusy
		}
	}
	result, cancelPlan, plans, err := c.stopSubtreeLocked(actor, targetID, false)
	if err != nil {
		c.mu.Unlock()
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
	}
	stop := c.stop
	root := c.rootRuntime
	driver, startDriver := c.ensureStopDriverLocked(stop)
	c.mu.Unlock()
	if startDriver {
		handedOff = true
		go c.runStopReconcileDriver(stop, driver, root, retirementRelease)
	}
	return result, cancelPlan, plans, nil
}

func (c *delegateTreeController) ensureStopDriverLocked(stop *delegateStopState) (*delegateStopDriver, bool) {
	if stop == nil {
		return nil, false
	}
	if stop.driver == nil {
		stop.driver = newDelegateStopDriver()
		c.stopDriver = stop.driver
		return stop.driver, true
	}
	if stop.driver.err != nil {
		select {
		case <-stop.driver.done:
			stop.driver = newDelegateStopDriver()
			c.stopDriver = stop.driver
			return stop.driver, true
		default:
		}
	}
	return stop.driver, false
}

// StopSubtreeGeneration performs a generation-fenced compare-and-stop on
// targetID, serialized across the controller's single c.stop / c.stopDriver
// slot. Unlike StopSubtreeAndDrive, it waits for any in-flight stop or stop
// driver on another target to finish rather than returning errDelegateTargetBusy,
// and refuses with errDelegateGenerationMismatch if a message has begun or
// joined a generation of targetID after expectedGen. A later generation that
// began from the delegate's own attention, such as a timer it armed, is still
// what the holder of expectedGen stops.
func (c *delegateTreeController) StopSubtreeGeneration(ctx context.Context, actor delegateActor, targetID string, expectedGen uint64) (delegateStopResult, delegateCancelPlan, delegateMutationPlans, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, retirementErr
	}
	handedOff := false
	defer func() {
		if !handedOff {
			retirementRelease()
		}
	}()

	for {
		c.mu.Lock()
		if c.closing {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateTargetBusy
		}
		if c.stop != nil {
			if c.stop.targetID == targetID {
				agg := c.durable[targetID]
				if agg == nil || c.messagedSinceLocked(targetID, expectedGen) {
					c.mu.Unlock()
					return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateGenerationMismatch
				}
				if err := c.authorizeMutationLocked(actor, targetID); err != nil {
					c.mu.Unlock()
					return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
				}
				result := c.stopResultLocked(c.stop)
				cancelPlan := c.cancelPlanForStopLocked(c.stop)
				c.mu.Unlock()
				return result, cancelPlan, delegateMutationPlans{}, nil
			}
			if c.stopCoversLocked(targetID) {
				if err := c.authorizeMutationLocked(actor, targetID); err != nil {
					c.mu.Unlock()
					return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
				}
				agg := c.durable[targetID]
				if agg == nil || c.messagedSinceLocked(targetID, expectedGen) {
					c.mu.Unlock()
					return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateGenerationMismatch
				}
				c.mu.Unlock()
				return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateStopCoveredByAncestor
			}
			doneCh := c.stop.done
			c.mu.Unlock()
			select {
			case <-doneCh:
				continue
			case <-ctx.Done():
				return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, ctx.Err()
			}
		}
		if c.stopDriver != nil {
			select {
			case <-c.stopDriver.done:
			default:
				driverDone := c.stopDriver.done
				c.mu.Unlock()
				select {
				case <-driverDone:
					continue
				case <-ctx.Done():
					return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, ctx.Err()
				}
			}
		}
		if err := c.authorizeMutationLocked(actor, targetID); err != nil {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
		}
		agg := c.durable[targetID]
		if agg == nil || c.messagedSinceLocked(targetID, expectedGen) {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateGenerationMismatch
		}
		for _, rec := range c.reservations {
			if rec != nil && rec.delegateID == targetID && rec.generation != expectedGen && rec.trigger != delegatestore.TriggerAttention {
				c.mu.Unlock()
				return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateGenerationMismatch
			}
		}
		if c.rootRuntime == nil {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errors.New("delegate root runtime is unavailable")
		}
		result, cancelPlan, plans, err := c.stopSubtreeLocked(actor, targetID, false)
		if err != nil {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
		}
		if live := c.live[targetID]; live != nil && agg.CurrentRunOpen && agg.Generation > expectedGen {
			live.silencedGeneration = agg.Generation
		}
		stop := c.stop
		root := c.rootRuntime
		driver, startDriver := c.ensureStopDriverLocked(stop)
		c.mu.Unlock()
		if startDriver {
			handedOff = true
			go c.runStopReconcileDriver(stop, driver, root, retirementRelease)
		}
		return result, cancelPlan, plans, nil
	}
}

// messagedSinceLocked reports whether a message began or joined a generation of
// delegateID after generation, or is still being recorded into one. The caller
// holds c.mu.
func (c *delegateTreeController) messagedSinceLocked(delegateID string, generation uint64) bool {
	if live := c.live[delegateID]; live != nil && live.messagedGeneration > generation {
		return true
	}
	for _, claim := range c.steeringClaims {
		if claim != nil && claim.delegateID == delegateID && claim.lease.generation > generation {
			return true
		}
	}
	return false
}

// waitFinalizationQuiesced blocks until any finalizing tail fence for
// delegateID has reported ReportFinalizationQuiesced, or ctx cancels.
func (c *delegateTreeController) waitFinalizationQuiesced(ctx context.Context, delegateID string) error {
	if c == nil || delegateID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		c.mu.Lock()
		fin := c.finalizingLocked(delegateID)
		var released <-chan struct{}
		if fin != nil {
			released = fin.released
		}
		c.mu.Unlock()
		if released == nil {
			return nil
		}
		select {
		case <-released:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// waitStopDriverSettled waits for the active stop reconcile driver (if any) to
// exit cleanly, bounded by ctx.
func (c *delegateTreeController) waitStopDriverSettled(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver == nil {
		return nil
	}
	select {
	case <-driver.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *delegateTreeController) attentionStartBlockerLocked(targetID string) <-chan struct{} {
	members := c.subtreeMembersLocked(targetID)
	tokens := make([]uint64, 0)
	for token, record := range c.reservations {
		if record == nil || record.trigger != delegatestore.TriggerAttention || record.done == nil {
			continue
		}
		if _, covered := members[record.delegateID]; covered {
			tokens = append(tokens, token)
		}
	}
	if len(tokens) == 0 {
		return nil
	}
	slices.Sort(tokens)
	return c.reservations[tokens[0]].done
}

// waitAttentionStartAdmission blocks until the blocker closes or the caller
// context is cancelled, returning the cancellation error so a pre-admission
// caller can give up without writing a stop fence. It is the context-aware
// counterpart of the bare receive that cannot observe caller cancellation.
func waitAttentionStartAdmission(ctx context.Context, blocker <-chan struct{}) error {
	select {
	case <-blocker:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *delegateTreeController) stopSubtreeLocked(actor delegateActor, targetID string, allowClosing bool) (delegateStopResult, delegateCancelPlan, delegateMutationPlans, error) {
	if c.stop != nil {
		if c.stop.targetID == targetID {
			if err := c.authorizeMutationLocked(actor, targetID); err != nil && !allowClosing {
				return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
			}
			return c.stopResultLocked(c.stop), c.cancelPlanForStopLocked(c.stop), delegateMutationPlans{}, nil
		}
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateTargetBusy
	}
	if c.closing && !allowClosing {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateTargetBusy
	}
	if err := c.authorizeMutationLocked(actor, targetID); err != nil {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
	}
	// A stop settles its target's commands and owed attention, which an
	// unavailable target cannot show. A stop of a delegate above it goes on, and
	// so does one that was under way before the target became unavailable;
	// stopHistory settles the rest when the delegate returns.
	if entry := c.unavailable[targetID]; entry != nil {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, &delegateUnavailableError{delegateID: targetID, reason: entry.reason}
	}
	members := c.subtreeMembersLocked(targetID)
	previousLifecycle, outcome := classifyDelegateStopAdmission(c.durable, targetID, members)
	appended, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID: targetID,
		// TS is what the fold turns into Aggregate.PendingStopAt: a caller asking
		// whether the target can still honour this stop needs how LONG it has
		// been pending, and the request sequence is an ordering, not a clock.
		TS: c.now(),
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{
			TargetDelegateID: targetID,
		},
	})
	if err != nil {
		return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, err
	}
	stop := &delegateStopState{
		requestSeq:        appended[0].Seq,
		targetID:          targetID,
		previousLifecycle: previousLifecycle,
		outcome:           outcome,
		members:           members,
		active:            make(map[delegateLease]struct{}),
		starts:            make(map[uint64]struct{}),
		work:              make(map[delegateWorkToken]string),
		deliveries:        make(map[delegateDeliveryToken]struct{}),
		quietClaims:       make(map[uint64]struct{}),
		steeringClaims:    make(map[uint64]struct{}),
		modelClaims:       make(map[uint64]struct{}),
		settlementClaims:  make(map[uint64]struct{}),
		watchEnqueues:     make(map[uint64]struct{}),
		watchDeliveries:   make(map[uint64]struct{}),
		done:              make(chan struct{}),
		progress:          make(chan struct{}, 1),
	}
	plan := delegateCancelPlan{requestSeq: stop.requestSeq, targetID: targetID}
	memberIDs := c.memberIDsLeafFirstLocked(members)
	for _, id := range memberIDs {
		if live := c.live[id]; live != nil && live.binding != nil {
			stop.active[live.binding.lease] = struct{}{}
			if live.binding.cancel != nil {
				plan.cancel = append(plan.cancel, live.binding.cancel)
			}
			if live.binding.runtime != nil {
				plan.children = append(plan.children, live.binding.runtime)
			}
		}
		reservationTokens := make([]uint64, 0)
		for token, reservation := range c.reservations {
			if reservation.delegateID == id {
				reservationTokens = append(reservationTokens, token)
			}
		}
		slices.Sort(reservationTokens)
		for _, token := range reservationTokens {
			reservation := c.reservations[token]
			stop.starts[token] = struct{}{}
			if reservation.cancel != nil {
				plan.cancel = append(plan.cancel, reservation.cancel)
			}
		}
		workTokens := make([]uint64, 0)
		for token, work := range c.work {
			if work.owner.delegateID == id {
				workTokens = append(workTokens, token)
			}
		}
		slices.Sort(workTokens)
		for _, token := range workTokens {
			work := c.work[token]
			stop.work[work.token] = work.jobID
			if work.committed {
				plan.shells = append(plan.shells, *work)
			}
		}
	}
	for _, receipt := range c.deliveries {
		if c.deliveryIntersectsMembersLocked(receipt, members) {
			stop.deliveries[receipt.token] = struct{}{}
		}
	}
	for token, claim := range c.quietClaims {
		if claim == nil {
			continue
		}
		if _, covered := members[claim.lease.delegateID]; covered {
			stop.quietClaims[token] = struct{}{}
		}
	}
	for token, claim := range c.steeringClaims {
		if claim != nil {
			if _, covered := members[claim.delegateID]; covered {
				stop.steeringClaims[token] = struct{}{}
			}
		}
	}
	for token, claim := range c.modelClaims {
		if claim != nil {
			if _, covered := members[claim.lease.delegateID]; covered {
				stop.modelClaims[token] = struct{}{}
			}
		}
	}
	for token, claim := range c.settlementClaims {
		if claim != nil {
			if _, covered := members[claim.lease.delegateID]; covered {
				stop.settlementClaims[token] = struct{}{}
			}
		}
	}
	for token, receipt := range c.watchEnqueues {
		if receipt != nil && c.stopReceiptIntersectsMembersLocked(receipt, members) {
			stop.watchEnqueues[token] = struct{}{}
		}
	}
	for token, receipt := range c.watchDeliveries {
		if receipt != nil && c.stopReceiptIntersectsMembersLocked(receipt, members) {
			stop.watchDeliveries[token] = struct{}{}
		}
	}
	c.stop = stop
	claimIDs := make([]string, 0, len(c.deliveryClaims))
	for deliveryID := range c.deliveryClaims {
		claimIDs = append(claimIDs, deliveryID)
	}
	slices.Sort(claimIDs)
	for _, deliveryID := range claimIDs {
		claim := c.deliveryClaims[deliveryID]
		if claim == nil {
			continue
		}
		_, senderCovered := members[claim.delegateID]
		_, ownerCovered := members[claim.ownerID]
		if !senderCovered && !ownerCovered {
			continue
		}
		delete(c.deliveryClaims, deliveryID)
		stop.waiters = append(stop.waiters, claim.waiter)
		plan.waiters = append(plan.waiters, claim.waiter)
	}
	c.evidenceVersion++
	updates := delegateMutationPlans{}
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		updates.updates = append(updates.updates, c.capturedPlanLocked(id))
	}
	return c.stopResultLocked(stop), plan, updates, nil
}

func (c *delegateTreeController) stopReceiptIntersectsMembersLocked(receipt *delegateWatchReceipt, members map[string]struct{}) bool {
	if receipt == nil {
		return false
	}
	_, sourceCovered := members[receipt.sourceDelegateID]
	_, receiverCovered := members[receipt.receiverDelegateID]
	return sourceCovered || receiverCovered
}

func (c *delegateTreeController) cancelPlanForStopLocked(stop *delegateStopState) delegateCancelPlan {
	plan := delegateCancelPlan{requestSeq: stop.requestSeq, targetID: stop.targetID}
	plan.waiters = append(plan.waiters, stop.waiters...)
	for _, id := range c.memberIDsLeafFirstLocked(stop.members) {
		if live := c.live[id]; live != nil && live.binding != nil {
			if _, active := stop.active[live.binding.lease]; active && live.binding.cancel != nil {
				plan.cancel = append(plan.cancel, live.binding.cancel)
			}
			if _, active := stop.active[live.binding.lease]; active && live.binding.runtime != nil {
				plan.children = append(plan.children, live.binding.runtime)
			}
		}
		reservationTokens := make([]uint64, 0)
		for token := range stop.starts {
			if reservation := c.reservations[token]; reservation != nil && reservation.delegateID == id {
				reservationTokens = append(reservationTokens, token)
			}
		}
		slices.Sort(reservationTokens)
		for _, token := range reservationTokens {
			if cancel := c.reservations[token].cancel; cancel != nil {
				plan.cancel = append(plan.cancel, cancel)
			}
		}
		workTokens := make([]uint64, 0)
		for token, work := range c.work {
			if work.owner.delegateID == id {
				if _, tracked := stop.work[work.token]; tracked {
					workTokens = append(workTokens, token)
				}
			}
		}
		slices.Sort(workTokens)
		for _, token := range workTokens {
			work := c.work[token]
			if work.committed {
				plan.shells = append(plan.shells, *work)
			}
		}
	}
	return plan
}

func (c *delegateTreeController) memberIDsLeafFirstLocked(members map[string]struct{}) []string {
	ids := make([]string, 0, len(members))
	depths := make(map[string]int, len(members))
	for id := range members {
		ids = append(ids, id)
		depths[id] = c.delegateDepthLocked(id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return compareDelegateLeafFirst(depths[a], a, depths[b], b)
	})
	return ids
}

// compareDelegateLeafFirst orders delegates deepest-first, then by ID. The
// teardown claim, bootstrap admission, and reclamation waves all share it so
// a change to leaf-first semantics cannot diverge between them.
func compareDelegateLeafFirst(depthA int, idA string, depthB int, idB string) int {
	if c := cmp.Compare(depthB, depthA); c != 0 {
		return c
	}
	return cmp.Compare(idA, idB)
}

func (c *delegateTreeController) delegateDepthLocked(delegateID string) int {
	depth := 0
	for delegateID != "" {
		aggregate := c.durable[delegateID]
		if aggregate == nil {
			break
		}
		depth++
		delegateID = aggregate.Descriptor.ParentDelegateID
	}
	return depth
}

// deriveDelegateChildrenIndex builds the parent→children edge set for state.
// Nil aggregates are skipped exactly as the membership walk skips them, and
// root-level delegates (empty ParentDelegateID) contribute no edge: no
// delegate carries the empty id, so a membership walk never follows a
// ""-keyed edge.
func deriveDelegateChildrenIndex(state delegatestore.State) map[string]map[string]struct{} {
	children := make(map[string]map[string]struct{})
	for id, aggregate := range state {
		if aggregate == nil {
			continue
		}
		parent := aggregate.Descriptor.ParentDelegateID
		if parent == "" {
			continue
		}
		if children[parent] == nil {
			children[parent] = make(map[string]struct{})
		}
		children[parent][id] = struct{}{}
	}
	return children
}

// addChildEdgeLocked records one delegate's parent edge in the children
// index. Callers must hold c.mu.
func (c *delegateTreeController) addChildEdgeLocked(delegateID, parentID string) {
	if parentID == "" {
		return
	}
	if c.delegateChildren == nil {
		c.delegateChildren = make(map[string]map[string]struct{})
	}
	if c.delegateChildren[parentID] == nil {
		c.delegateChildren[parentID] = make(map[string]struct{})
	}
	c.delegateChildren[parentID][delegateID] = struct{}{}
}

func (c *delegateTreeController) stopResultLocked(stop *delegateStopState) delegateStopResult {
	return delegateStopResult{
		id:                stop.targetID,
		previousLifecycle: stop.previousLifecycle,
		lifecycle:         delegateLifecycleIdle,
		outcome:           stop.outcome,
		requestSeq:        stop.requestSeq,
		done:              stop.done,
	}
}

func classifyDelegateStopAdmission(state delegatestore.State, targetID string, members map[string]struct{}) (delegateLifecycle, string) {
	previousLifecycle := delegateLifecycleIdle
	if aggregate := state[targetID]; aggregate != nil && aggregate.CurrentRunOpen {
		previousLifecycle = delegateLifecycleRunning
	}
	for id := range members {
		if aggregate := state[id]; aggregate != nil && aggregate.CurrentRunOpen {
			return previousLifecycle, "cancelled_by_request"
		}
	}
	return previousLifecycle, "already_idle"
}

// subtreeMembersLocked returns targetID and every transitive child below it.
func (c *delegateTreeController) subtreeMembersLocked(targetID string) map[string]struct{} {
	members := map[string]struct{}{targetID: {}}
	c.walkSubtreeLocked(targetID, func(_, childID string) bool {
		members[childID] = struct{}{}
		return true
	})
	return members
}

// walkSubtreeLocked walks the delegateChildren index — one hop per edge
// instead of one full durable scan per tree level. enter reports whether the
// walk descends into a child, so a caller can prune a branch. The seen set
// keeps a corrupt journal's parent loop from hanging the controller mutex, the
// same property the old fixed-point closure provided.
func (c *delegateTreeController) walkSubtreeLocked(targetID string, enter func(parentID, childID string) bool) {
	seen := map[string]struct{}{targetID: {}}
	stack := []string{targetID}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for child := range c.delegateChildren[id] {
			if _, ok := seen[child]; ok {
				continue
			}
			seen[child] = struct{}{}
			if enter(id, child) {
				stack = append(stack, child)
			}
		}
	}
}

func (c *delegateTreeController) stopCoversLocked(delegateID string) bool {
	if c.stop == nil {
		return false
	}
	_, covered := c.stop.members[delegateID]
	return covered
}

func (c *delegateTreeController) deliveryIntersectsMembersLocked(receipt *delegateDeliveryAdmission, members map[string]struct{}) bool {
	if receipt == nil {
		return false
	}
	_, senderCovered := members[receipt.delegateID]
	_, ownerCovered := members[receipt.ownerID]
	return senderCovered || ownerCovered
}

func (c *delegateTreeController) CloseResumability(actor delegateActor, delegateID, reason string) (result delegateMutationPlans, resultErr error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return delegateMutationPlans{}, retirementErr
	}
	defer func() {
		if resultErr == nil && len(result.updates) != 0 {
			result.retirementRelease = retirementRelease
		} else {
			retirementRelease()
		}
	}()
	c.mu.Lock()
	for {
		if c.closing {
			c.mu.Unlock()
			return delegateMutationPlans{}, errDelegateTargetBusy
		}
		if err := c.authorizeMutationLocked(actor, delegateID); err != nil {
			c.mu.Unlock()
			return delegateMutationPlans{}, err
		}
		if strings.TrimSpace(reason) == "" {
			c.mu.Unlock()
			return delegateMutationPlans{}, errDelegateTargetBusy
		}
		if blocker := c.attentionStartBlockerLocked(delegateID); blocker != nil {
			c.mu.Unlock()
			<-blocker
			c.mu.Lock()
			continue
		}
		break
	}
	defer c.mu.Unlock()
	plan, err := c.appendResumabilityClosureLocked(delegateID, delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: reason},
	})
	if err != nil {
		return delegateMutationPlans{}, err
	}
	return delegateMutationPlans{updates: []delegateUpdatePlan{plan}}, nil
}

// Close fences the whole controller before joining or starting teardown. It
// never creates a second stop: each root subtree is drained through the same
// durable stop operation, in stable order, before the next one can begin.
func (c *delegateTreeController) Close(ctx context.Context) error {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return retirementErr
	}
	defer retirementRelease()
	if err := c.closeRuntimeTree(ctx); err != nil {
		return err
	}
	c.attentionCauses.clear()
	return c.store.Close()
}

// closeRuntimeTree fences admission, durably stops every stable root, joins the
// exact stop reconciliation, and tears resident sessions down leaf-first. Every
// resident runtime is a child session — on its owner's environment or on a
// clone sharing the owner's process table — so each takes the child teardown
// (teardownChildSession, scratch retained), never Session.Close: a shared
// environment stays alive for the owner's own final cleanup, and a clone's
// scratch is released here whether or not any owner's subagent map named it.
// The delegate store remains open for subsequent worktree disposal evidence.
func (c *delegateTreeController) closeRuntimeTree(ctx context.Context) error {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return retirementErr
	}
	defer retirementRelease()
	if ctx == nil {
		ctx = context.Background()
	}
	c.mu.Lock()
	var idleTimers []idleReleaseTimerHandle
	if !c.closing {
		c.closing = true
		c.evidenceVersion++
		idleTimers = c.takeIdleReleaseTimersLocked()
	}
	defer func() {
		for _, handle := range idleTimers {
			handle.timer.Stop()
		}
	}()
	pending := c.stop
	pendingCancelPlan := delegateCancelPlan{}
	joinedMembers := make(map[string]struct{})
	allMembers := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		allMembers[id] = struct{}{}
	}
	children := make([]*Session, 0, len(allMembers))
	for _, id := range c.memberIDsLeafFirstLocked(allMembers) {
		live := c.live[id]
		if live == nil || live.runtime == nil {
			continue
		}
		children = append(children, live.runtime)
	}
	if pending != nil {
		pendingCancelPlan = c.cancelPlanForStopLocked(pending)
		for id := range pending.members {
			joinedMembers[id] = struct{}{}
		}
	}
	c.mu.Unlock()
	children = append(children, pendingCancelPlan.children...)
	if pending != nil {
		executeDelegateCancelPlan(pendingCancelPlan)
		stopCtx, cancelStop := closeStopJoinContext(ctx)
		err := c.joinOrDrainStopForClose(stopCtx, pending)
		cancelStop()
		if err != nil {
			return err
		}
	}

	c.mu.Lock()
	roots := make([]string, 0)
	for id, aggregate := range c.durable {
		if aggregate != nil && aggregate.Descriptor.ParentDelegateID == "" {
			roots = append(roots, id)
		}
	}
	c.mu.Unlock()
	slices.Sort(roots)
	for _, rootID := range roots {
		if _, joined := joinedMembers[rootID]; joined {
			continue
		}
		c.mu.Lock()
		aggregate := c.durable[rootID]
		missing := aggregate == nil
		var cancels []context.CancelFunc
		if !missing && c.stop == nil {
			cancels = c.cancelsAboveUnavailableLocked(rootID)
		}
		c.mu.Unlock()
		if missing {
			continue
		}
		if cancels != nil {
			// A stop here would discard what the unavailable delegate still
			// owes. The next bootstrap settles this subtree instead.
			for _, cancel := range cancels {
				cancel()
			}
			continue
		}
		result, cancelPlan, _, err := c.stopSubtreeForClose(ctx, rootID)
		if err != nil {
			return err
		}
		executeDelegateCancelPlan(cancelPlan)
		children = append(children, cancelPlan.children...)
		stopCtx, cancelStop := closeStopJoinContext(ctx)
		err = c.drainStopForClose(stopCtx, c.stopForResult(result))
		cancelStop()
		if err != nil {
			return err
		}
	}
	closed := make(map[*Session]struct{}, len(children))
	for _, child := range children {
		if child == nil {
			continue
		}
		if _, duplicate := closed[child]; duplicate {
			continue
		}
		closed[child] = struct{}{}
		teardownChildSession(ctx, child)
	}
	if _, err := c.joinStopReconcileDriver(ctx); err != nil {
		return err
	}
	return nil
}

// cancelsAboveUnavailableLocked is nil for a subtree without a delegate whose
// return is awaited, and otherwise the cancels of its open runs, possibly none.
func (c *delegateTreeController) cancelsAboveUnavailableLocked(rootID string) []context.CancelFunc {
	members := c.subtreeMembersLocked(rootID)
	unavailable := false
	for id := range c.awaitedDelegatesLocked() {
		_, member := members[id]
		unavailable = unavailable || member
	}
	if !unavailable {
		return nil
	}
	cancels := []context.CancelFunc{}
	for _, id := range c.memberIDsLeafFirstLocked(members) {
		if live := c.live[id]; live != nil && live.binding != nil && live.binding.cancel != nil {
			cancels = append(cancels, live.binding.cancel)
		}
	}
	return cancels
}

func (c *delegateTreeController) stopSubtreeForClose(ctx context.Context, targetID string) (delegateStopResult, delegateCancelPlan, delegateMutationPlans, error) {
	// The pre-admission wait is part of the stop, so it takes closeStopJoinContext's
	// half budget: one admitted reservation whose drive never commits or aborts
	// must not consume the whole cascade deadline and leave the joins and
	// teardown behind the stop running on a nominal budget.
	var admitCtx context.Context
	var cancelAdmit context.CancelFunc
	defer func() {
		if cancelAdmit != nil {
			cancelAdmit()
		}
	}()
	for {
		c.mu.Lock()
		if c.stop == nil {
			if blocker := c.attentionStartBlockerLocked(targetID); blocker != nil {
				c.mu.Unlock()
				if admitCtx == nil {
					admitCtx, cancelAdmit = closeStopJoinContext(ctx)
				}
				if waitErr := waitAttentionStartAdmission(admitCtx, blocker); waitErr != nil {
					return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, waitErr
				}
				continue
			}
		}
		result, cancel, plans, err := c.stopSubtreeLocked(rootDelegateActor(c.rootSessionID), targetID, true)
		c.mu.Unlock()
		return result, cancel, plans, err
	}
}

func (c *delegateTreeController) stopForResult(result delegateStopResult) *delegateStopState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil && c.stop.requestSeq == result.requestSeq {
		return c.stop
	}
	return nil
}

func (c *delegateTreeController) drainStopForClose(ctx context.Context, stop *delegateStopState) error {
	// The close drain runs the same reconciliation as the stop driver and
	// publishes through the same root runtime, which outlives the drain, but it
	// publishes WARNINGS AND NOTHING ELSE. A closing session still has a reader
	// for a lost result -- the notice it most needs, since the result is gone and
	// the session is about to stop being where its owner would look -- and no
	// turn to deliver into. Two consequences the mode exists to pin:
	//
	//   - It never executes a delivery plan. Acknowledging one receipt here
	//     replans every other pending delivery its owner holds; running that
	//     replay against a session that refuses turns fails, and the failure
	//     would end a close the journal was otherwise able to finish. Each
	//     subtree's own reconciliation settles the receipts it tracks.
	//   - It is bounded by ctx, the stop's own half of the cascade, including the
	//     notification hook. Waiting out the whole cascade to tell a delegate
	//     something spends the budget teardown needs and leaves collectible
	//     worktrees on disk.
	//
	// Neither one lets another subsystem's failure become a failure to stop a
	// subtree.
	c.mu.Lock()
	root := c.rootRuntime
	c.mu.Unlock()
	return c.drainStopAbandonable(ctx, stop, root, nil, true)
}

// publishDrainWarnings publishes the warnings a stop pass settled, on the path
// that caller owns.
//
// The two callers have different obligations and must not share one publisher:
//
//   - The ordinary stop driver (warningsOnly false) publishes on emit, the
//     session's ordinary path. That path fires the configured Notification hook
//     independently of whether the channel accepted the event, which is the
//     guarantee a full best-effort buffer must not remove.
//   - The close drain (warningsOnly true) publishes on emitCloseDrainWarnings,
//     which is bounded by the drain's stop context and retains an undelivered
//     warning for one retry on what the cascade has left after the removals.
//     That retry deliberately does NOT redispatch the hook.
//
// Neither path can run the hook twice: the ordinary path retains nothing, so
// the close-time retry never sees it, and the close path's retry publishes only
// the channel event.
func (s *Session) publishDrainWarnings(ctx context.Context, warningsOnly bool, warnings []events.WarningData) {
	if s == nil || len(warnings) == 0 {
		return
	}
	if warningsOnly {
		s.emitCloseDrainWarnings(ctx, ctx, warnings, hookOnPublication)
		return
	}
	for _, warning := range warnings {
		s.emit(warning)
	}
}

// drainStopAbandonable is drainStop plus an optional abandon signal. The stop
// driver passes its own cancellable context's Done channel, so a close join
// timeout -- which cancels that context -- can break the drain out of a busy
// branch that never waits on the context. The close's own drains pass nil: they
// keep reconciling even after their budget is cancelled, which the stop's final
// reconciliation relies on, and only the wait at the loop's foot observes their
// context.
//
// warningsOnly publishes the pass's warnings to root and withholds every other
// plan it settled. The close drain sets it: a closing root can still record a
// warning, but executing a delivery there would run a replay against a session
// that is refusing turns, and an error from that replay would abort a close the
// journal was otherwise able to complete.
func (c *delegateTreeController) drainStopAbandonable(ctx context.Context, stop *delegateStopState, root *Session, abandon <-chan struct{}, warningsOnly bool) error {
	if stop == nil {
		return nil
	}
	// Nothing this pass causes may reach the full close budget: the drain is on
	// the close-join critical path, so a wake warning or a closure announcement
	// parked on the session's own delivery path spends the budget reserved for
	// leaving collectible worktrees on disk.
	//
	// The bound is PASSED to each Reconcile, not installed on the controller.
	// The controller is shared with the live root, so a bound installed here
	// applied to every delegate publication for as long as this drain ran: an
	// unrelated sibling finishing in that window had its update and activity
	// suppressed by this pass's deadline. A bound belongs to the pass that
	// supplied it.
	// Each Reconcile hands back a retirement-mutation lease, and the drain
	// deliberately holds every one until it returns. Collect them and release
	// all on return — LIFO, as the per-iteration defers did — rather than
	// deferring inside the loop.
	var retirementReleases []func()
	defer func() {
		for _, retirementRelease := range slices.Backward(retirementReleases) {
			retirementRelease()
		}
	}()
	// ONE publication decision for both callers, and one budget for the close
	// side, so neither question is answered twice at two publish sites.
	//
	// The ordinary stop driver keeps the guarantee the ordinary path had.
	// Routing its warnings through emitCloseDrainWarnings makes the hook a
	// CONSEQUENCE of channel delivery: that helper retains an undelivered
	// warning, so a full best-effort buffer would convert a notification that
	// must arrive into one that silently did not. publishDrainWarnings keeps the
	// ordinary path on emit, which dispatches the hook independently of delivery
	// and retains nothing -- so the close-time retry can never deliver it twice.
	//
	// A close-driven drain must not reserve a fresh slice per subtree. Each
	// top-level subtree gets its own stop context, and passing that to the
	// warning sends lets every otherwise-complete stop spend another slice of the
	// cascade against a full stream. The publications are capped at the
	// cascade's SHARED absolute cutoff instead; the stop context still governs
	// reconciliation, which is a join, not a publication.
	pubCtx := ctx
	if warningsOnly {
		capped, cancelCapped := closeCascadePublicationContext(ctx)
		defer cancelCapped()
		pubCtx = capped
	}
	for {
		select {
		case <-stop.done:
			return nil
		default:
		}
		// The drain's busy branches below (stale requirements, reconcile-busy,
		// and repair/attention plans) re-enter the loop without waiting on the
		// context. An abandoned driver would otherwise spin forever, so check
		// the abandon signal at each such boundary; the wait at the loop's foot
		// still prefers exact progress over cancellation.
		requirements, current := c.stopReconcileRequirements(stop)
		if !current {
			if channelClosed(abandon) {
				return ctx.Err()
			}
			continue
		}
		evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
		if err != nil {
			return err
		}
		plans, err := c.Reconcile(evidence)
		// A pass that ends before it runs its deliveries gives their claims back:
		// a claimed delivery is never planned again, neither by a later pass nor
		// by the store.
		giveClaimsBack := func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.dropDeliveryPlanClaimsLocked(plans)
		}
		if plans.retirementRelease != nil {
			retirementReleases = append(retirementReleases, plans.retirementRelease)
		}
		if err != nil {
			if errors.Is(err, errDelegateTargetBusy) {
				if channelClosed(abandon) {
					return ctx.Err()
				}
				continue
			}
			// A warning the pass settled is published even when the pass
			// failed: the receipt that produced it is gone from the store,
			// so no later pass can settle it again.
			if root != nil {
				root.publishDrainWarnings(pubCtx, warningsOnly, plans.warnings)
			}
			giveClaimsBack()
			return err
		}
		// Publication comes before any plan runs. A warning this pass settled
		// names a receipt that was abandoned during the pass and cannot be
		// settled again, so a repair or cleanup that fails below must not carry
		// it out of the drain unpublished. Publishing first also keeps the
		// warning off the plan-execution path: it is news, not an effect.
		if root != nil {
			root.publishDrainWarnings(pubCtx, warningsOnly, plans.warnings)
		}
		plans.warnings = nil
		for _, plan := range plans.shellRepairs {
			if err := executeDelegateShellRepair(plan, c.now()); err != nil {
				giveClaimsBack()
				return err
			}
		}
		for _, plan := range plans.attention {
			if err := c.executeDelegateAttentionCleanup(plan); err != nil {
				if errors.Is(err, errDelegateStaleLease) {
					continue
				}
				giveClaimsBack()
				return err
			}
		}
		if warningsOnly {
			// Each subtree's reconciliation, or a later store re-plan, picks the
			// deliveries withheld here up.
			giveClaimsBack()
		} else if root != nil {
			rootPlans := plans
			rootPlans.attention = nil
			if err := root.executeDelegateMutationPlans(rootPlans); err != nil {
				return err
			}
		}
		if len(plans.attention) != 0 || len(plans.shellRepairs) != 0 {
			if channelClosed(abandon) {
				return ctx.Err()
			}
			continue
		}
		if !delegateStopDone(stop) {
			if err := waitForDelegateStopProgress(ctx, stop); err != nil {
				return err
			}
		}
	}
}

// runStopReconcileDriver drains stop with driver and publishes how that ended.
// A stop the driver leaves unfinished gets its next driver after a pause, so
// whoever waits for this one never waits through the pause.
func (c *delegateTreeController) runStopReconcileDriver(stop *delegateStopState, driver *delegateStopDriver, root *Session, release func()) {
	err := c.drainStopAbandonable(driver.ctx, stop, root, driver.ctx.Done(), false)
	if c.publishStopDriverDone(stop, driver, root, release, err) {
		// The one warning about this stop: the retries stay silent.
		root.emit(warningDataFromError("delegate stop incomplete", err))
	}
}

// publishStopDriverDone releases the handoff's retirement admission and
// publishes done in one owner-lock critical section, the same lock the
// retirement evidence scan takes. A claim cannot slip between the release and
// the publication: it either meets the lease and is refused before admission
// closes, or observes done closed and the lease gone. Done stays the barrier
// callers use to observe the settled stop.
//
// A driver that leaves its stop unfinished has the next one scheduled by the
// time done is closed. The result reports whether this failure is the stop's
// first, which is the one to warn about.
func (c *delegateTreeController) publishStopDriverDone(stop *delegateStopState, driver *delegateStopDriver, root *Session, release func(), err error) (warn bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	driver.err = err
	release()
	defer close(driver.done)
	if err == nil || driver.ctx.Err() != nil || !c.stopDriverOwedLocked(stop, driver) {
		return false
	}
	if delegateJournalCanRecover(err) {
		c.scheduleStopDriver(stop, driver, root, driver.retryDelay)
	}
	warn = !stop.failureWarned
	stop.failureWarned = true
	return warn
}

// scheduleStopDriver gives stop a new driver after delay in the place of
// failed, unless a close, the stop's completion or another driver comes first.
func (c *delegateTreeController) scheduleStopDriver(stop *delegateStopState, failed *delegateStopDriver, root *Session, delay time.Duration) {
	nextDelay := min(delay*2, jobNotificationRetryMaxDelay)
	root.sclock().AfterFunc(delay, func() {
		release, retirementErr := c.beginRetirementMutation()
		c.mu.Lock()
		if owed := c.stopDriverOwedLocked(stop, failed); !owed || retirementErr != nil {
			c.mu.Unlock()
			if retirementErr == nil {
				release()
			} else if owed {
				// A retirement that looks at this tree finds the stop pending and
				// opens admission again.
				c.scheduleStopDriver(stop, failed, root, nextDelay)
			}
			return
		}
		driver, _ := c.ensureStopDriverLocked(stop)
		driver.retryDelay = nextDelay
		c.mu.Unlock()
		go c.runStopReconcileDriver(stop, driver, root, release)
	})
}

// stopDriverOwedLocked reports whether stop waits for a driver to follow
// failed: it is pending, no close has taken it over and no other driver has
// started. The caller holds c.mu.
func (c *delegateTreeController) stopDriverOwedLocked(stop *delegateStopState, failed *delegateStopDriver) bool {
	return !c.closing && c.stop == stop && stop.driver == failed
}

func (c *delegateTreeController) joinOrDrainStopForClose(ctx context.Context, stop *delegateStopState) error {
	c.mu.Lock()
	driver := stop.driver
	c.mu.Unlock()
	if driver == nil {
		return c.drainStopForClose(ctx, stop)
	}
	joined, err := c.joinExactStopReconcileDriver(ctx, driver)
	if !joined {
		return err
	}
	if err != nil {
		if retryErr := c.drainStopForClose(ctx, stop); retryErr != nil {
			return retryErr
		}
		c.mu.Lock()
		if stop.driver == driver {
			stop.driver = nil
		}
		if c.stopDriver == driver {
			c.stopDriver = nil
		}
		c.mu.Unlock()
	}
	return nil
}

func (c *delegateTreeController) joinStopReconcileDriver(ctx context.Context) (bool, error) {
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	return c.joinExactStopReconcileDriver(ctx, driver)
}

func (c *delegateTreeController) closeStoreAfterStopReconcileDriver(ctx context.Context) error {
	c.mu.Lock()
	var idleTimers []idleReleaseTimerHandle
	if !c.closing {
		c.closing = true
		c.evidenceVersion++
		idleTimers = c.takeIdleReleaseTimersLocked()
	}
	driver := c.stopDriver
	c.mu.Unlock()
	for _, handle := range idleTimers {
		handle.timer.Stop()
	}
	joined, driverErr := c.joinExactStopReconcileDriver(ctx, driver)
	if !joined {
		return driverErr
	}
	return errors.Join(driverErr, c.store.Close())
}

func (c *delegateTreeController) joinExactStopReconcileDriver(ctx context.Context, driver *delegateStopDriver) (bool, error) {
	if driver == nil {
		return true, nil
	}
	select {
	case <-driver.done:
		c.mu.Lock()
		err := driver.err
		c.mu.Unlock()
		return true, err
	case <-ctx.Done():
		select {
		case <-driver.done:
			c.mu.Lock()
			err := driver.err
			c.mu.Unlock()
			return true, err
		default:
			// The bounded join is giving up on this driver; cancel its drain so
			// it cannot stay parked forever once the store closes behind it.
			driver.abandon()
			return false, ctx.Err()
		}
	}
}

func (c *delegateTreeController) signalStopProgressLocked() {
	if c.stop == nil {
		return
	}
	select {
	case c.stop.progress <- struct{}{}:
	default:
	}
}

// untrackStopLocked drops key from the stop-state map pick selects, when a stop
// is in flight and tracks it, and wakes the stop drain so it re-checks.
func untrackStopLocked[K comparable, V any](c *delegateTreeController, pick func(*delegateStopState) map[K]V, key K) {
	if c.stop == nil {
		return
	}
	m := pick(c.stop)
	if _, tracked := m[key]; tracked {
		delete(m, key)
		c.signalStopProgressLocked()
	}
}

func waitForDelegateStopProgress(ctx context.Context, stop *delegateStopState) error {
	select {
	case <-stop.done:
		return nil
	case <-stop.progress:
		return nil
	default:
	}
	if observe := observeDelegateStopWait.Load(); observe != nil {
		(*observe)()
	}
	select {
	case <-stop.done:
		return nil
	case <-stop.progress:
		return nil
	case <-ctx.Done():
		// Exact progress wins over cancellation when both become observable at
		// the wait boundary, so close gets one final evidence recollection.
		select {
		case <-stop.done:
			return nil
		case <-stop.progress:
			return nil
		default:
			return ctx.Err()
		}
	}
}

// observeDelegateStopWait, when stored, runs just before a stop drain parks on
// delegate stop progress. Tests store it to prove the reconcile driver is parked
// before a close wakes it; empty in production. An atomic pointer keeps the read
// in waitForDelegateStopProgress race-free against a test storing or clearing
// the hook, the same convention as ObserveCloseStopJoinBudget.
var observeDelegateStopWait atomic.Pointer[func()]

func executeDelegateCancelPlan(plan delegateCancelPlan) {
	for _, cancel := range plan.cancel {
		if cancel != nil {
			cancel()
		}
	}
	for _, shell := range plan.shells {
		if shell.cancel != nil {
			shell.cancel()
		}
	}
	for _, waiter := range plan.waiters {
		resolveDelegateInlineClaim(waiter, delegateInlineResolution{fallback: true})
	}
}

func delegateStopDone(stop *delegateStopState) bool {
	if stop == nil {
		return true
	}
	select {
	case <-stop.done:
		return true
	default:
		return false
	}
}
