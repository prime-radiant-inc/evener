package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
)

// errDelegateGenerationMismatch is returned by StopSubtreeGeneration when the
// target delegate has advanced past the caller's expected generation.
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
	cleaningWatches   bool
	watchesCleaned    bool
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
	return &delegateStopDriver{done: make(chan struct{}), ctx: ctx, cancel: cancel, retryDelay: backoff.InitialDelay}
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
// and refuses with errDelegateGenerationMismatch if targetID has already
// advanced to a different generation (for example after delegate_send
// reactivation).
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
				if agg == nil || agg.Generation != expectedGen {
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
				if agg == nil || agg.Generation != expectedGen {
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
		if agg == nil || agg.Generation != expectedGen {
			c.mu.Unlock()
			return delegateStopResult{}, delegateCancelPlan{}, delegateMutationPlans{}, errDelegateGenerationMismatch
		}
		for _, rec := range c.reservations {
			if rec != nil && rec.delegateID == targetID && rec.generation != expectedGen {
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
			released = fin.Released()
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
			stop.active[live.binding.Lease()] = struct{}{}
			if live.binding.cancel != nil {
				plan.cancel = append(plan.cancel, live.binding.cancel)
			}
			if live.binding.Runtime() != nil {
				plan.children = append(plan.children, live.binding.Runtime())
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
			if _, active := stop.active[live.binding.Lease()]; active && live.binding.cancel != nil {
				plan.cancel = append(plan.cancel, live.binding.cancel)
			}
			if _, active := stop.active[live.binding.Lease()]; active && live.binding.Runtime() != nil {
				plan.children = append(plan.children, live.binding.Runtime())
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
	return delegatetree.MemberIDsLeafFirst(c.durable, members)
}

func (c *delegateTreeController) delegateDepthLocked(delegateID string) int {
	return delegatetree.Depth(c.durable, delegateID)
}

func deriveDelegateChildrenIndex(state delegatestore.State) map[string]map[string]struct{} {
	return delegatetree.DeriveChildrenIndex(state)
}

func (c *delegateTreeController) addChildEdgeLocked(delegateID, parentID string) {
	c.delegateChildren = delegatetree.AddChildEdge(c.delegateChildren, delegateID, parentID)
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
	return delegatetree.ClassifyStopAdmission(state, targetID, members)
}

func (c *delegateTreeController) subtreeMembersLocked(targetID string) map[string]struct{} {
	return delegatetree.SubtreeMembers(c.delegateChildren, targetID)
}

func (c *delegateTreeController) walkSubtreeLocked(targetID string, enter func(parentID, childID string) bool) {
	delegatetree.WalkSubtree(c.delegateChildren, targetID, enter)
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
	c.attentionCauses.Clear()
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
		c.mu.Unlock()
		if missing {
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
			if supervision.ChannelClosed(abandon) {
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
				if supervision.ChannelClosed(abandon) {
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
			if supervision.ChannelClosed(abandon) {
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
		root.emit(delivery.WarningDataFromError("delegate stop incomplete", err))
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
	nextDelay := min(delay*2, backoff.MaxDelay)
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
	return stop == nil || supervision.ChannelClosed(stop.done)
}

// delegateIdleReleaseDelayDefault is how long a stable delegate stays warm
// after its generation finalizes before its resident runtime subtree is
// released non-terminally. The grace exists because the warm follow-up is a
// documented, load-bearing pattern: a completed delegate is routinely driven
// again moments after it finishes (delegate_send steering, attention
// callbacks), and "a caller that needs a drivable child must wait for
// quiescence first" would be meaningless if quiescence itself released the
// runtime. Thirty seconds covers those bursts while still
// bounding the leak this release exists for — a daemon's retained stdio MCP
// server processes previously lived as long as the daemon did (days), not
// half a minute. Tests override it via testOnly.delegateIdleReleaseDelay.
const delegateIdleReleaseDelayDefault = 30 * time.Second

type delegateRuntimeReclamationEntry struct {
	delegateID     string
	childSessionID string
	runtime        *Session
	ownerRuntime   *Session
	// depth is the member's depth in the durable tree, computed under the
	// controller mutex when the claim builds its entries. The idle
	// teardown groups members into depth waves — deepest first — so
	// same-depth members settle concurrently while a member never starts
	// before every deeper descendant has finished.
	depth int
}

type delegateRuntimeReclamationClaim struct {
	token   uint64
	roots   []delegateRuntimeReclamationEntry
	entries []delegateRuntimeReclamationEntry
}

type delegateRuntimeReclamationCandidate struct {
	root         delegateRuntimeReclamationEntry
	entries      []delegateRuntimeReclamationEntry
	closed       bool
	acknowledged bool
	endedAt      time.Time
}

// ClaimRuntimeReclamation reserves enough quiescent terminal runtime subtrees
// to admit required new resident runtimes. The durable delegate tree is not
// mutated; the claim only fences process-local runtime ownership while callers
// release the selected sessions outside the controller mutex.
//
// Capacity reclamation is residency-only, exactly like the idle release: it
// unloads resident runtimes without closing resumability, so it must also
// refuse a subtree that owns a shared task store. A resolver elsewhere in the
// tree that names a released member as its shared-store owner would fail its
// owner-residency check on the next cold restore.
func (c *delegateTreeController) ClaimRuntimeReclamation(required int) (*delegateRuntimeReclamationClaim, error) {
	retirementRelease, retirementErr := c.beginRetirementMutation()
	if retirementErr != nil {
		return nil, retirementErr
	}
	defer retirementRelease()
	if c == nil {
		return nil, errors.New("delegate controller is unavailable")
	}
	if required <= 0 {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, errDelegateTargetBusy
	}

	// A resident subtree another in-flight claim — an idle release closing a
	// just-finalized generation — is already settling and frees capacity the
	// moment it completes, so admission must not fail loudly for capacity that
	// is about to appear: count only what no claim is currently settling. An
	// aborted claim restores residency and a later spawn recomputes, so an
	// over-promise self-heals rather than stranding the spawn. Serializing
	// admission until the settling claim completes was rejected: it would put
	// a retirement-mutation wait on the spawn path, trading this self-healing
	// over-admission for a new refusal mode.
	resident := 0
	for id, aggregate := range c.durable {
		if !c.isResidentTerminalRuntimeLocked(id, aggregate) {
			continue
		}
		if _, settling := c.reclaiming[id]; settling {
			continue
		}
		resident++
	}
	needed := resident + required - c.maxRetainedTerminal
	if needed <= 0 {
		return nil, nil
	}

	// A residency-only release must keep any session named as a shared task
	// store owner resident. Collect the owners once: the per-candidate check
	// below runs under this mutex and would otherwise rescan the whole tree for
	// every candidate.
	sharedStoreOwners := c.sharedTaskStoreOwnerSessionsLocked()
	candidatesByID := make(map[string]delegateRuntimeReclamationCandidate)
	for id, aggregate := range c.durable {
		if !c.isResidentTerminalRuntimeLocked(id, aggregate) {
			continue
		}
		entries, ok := c.claimableRuntimeSubtreeLocked(id)
		if !ok {
			continue
		}
		if subtreeOwnsSharedTaskStore(entries, sharedStoreOwners) {
			// Residency-only release keeps every member resumable, so a
			// resolver naming one of them as its shared task store owner
			// must keep that owner resident. Skip the subtree; admission
			// fails loudly if too few safe candidates remain.
			continue
		}
		candidatesByID[id] = delegateRuntimeReclamationCandidate{
			root:         c.runtimeReclamationEntryLocked(id),
			entries:      entries,
			closed:       aggregate.Phase == delegatestore.PhaseClosed || !aggregate.Resumable,
			acknowledged: len(aggregate.PendingDeliveries) == 0,
			endedAt:      aggregate.LatestOutcome.EndedAt,
		}
	}

	// A claim releases a whole quiescent subtree. Keep only its highest resident
	// root so descendants are never selected twice or released independently of
	// a reclaimable retained parent.
	candidates := make([]delegateRuntimeReclamationCandidate, 0, len(candidatesByID))
	for id, candidate := range candidatesByID {
		hasCandidateAncestor := false
		for parentID := c.durable[id].Descriptor.ParentDelegateID; parentID != ""; {
			if _, ok := candidatesByID[parentID]; ok {
				hasCandidateAncestor = true
				break
			}
			parent := c.durable[parentID]
			if parent == nil {
				break
			}
			parentID = parent.Descriptor.ParentDelegateID
		}
		if !hasCandidateAncestor {
			candidates = append(candidates, candidate)
		}
	}
	slices.SortFunc(candidates, func(left, right delegateRuntimeReclamationCandidate) int {
		if left.closed != right.closed {
			if left.closed {
				return -1
			}
			return 1
		}
		if left.acknowledged != right.acknowledged {
			if left.acknowledged {
				return -1
			}
			return 1
		}
		if c := left.endedAt.Compare(right.endedAt); c != 0 {
			return c
		}
		return cmp.Compare(left.root.delegateID, right.root.delegateID)
	})

	selected := make([]delegateRuntimeReclamationCandidate, 0, len(candidates))
	claimed := 0
	for _, candidate := range candidates {
		selected = append(selected, candidate)
		claimed += len(candidate.entries)
		if claimed >= needed {
			break
		}
	}
	if claimed < needed {
		return nil, fmt.Errorf("retained delegate limit reached (%d): no delegate at rest can give up the %d required place(s). A delegate gives up its place when it and its descendants have finished, their background commands have ended, and the timers they armed for themselves have fired for the last time or been cleared. Wait for that, or call job_stop on a delegate you no longer need: it ends the commands and timers of that delegate and its descendants", c.maxRetainedTerminal, needed)
	}

	roots := make([]delegateRuntimeReclamationEntry, 0, len(selected))
	entries := make([]delegateRuntimeReclamationEntry, 0, claimed)
	for _, candidate := range selected {
		roots = append(roots, candidate.root)
		entries = append(entries, candidate.entries...)
	}
	return c.armRuntimeReclamationClaimLocked(roots, entries), nil
}

// CompleteRuntimeReclamation clears only the exact runtime pointers that the
// caller reports closed. A replacement installed after the claim survives.
func (c *delegateTreeController) CompleteRuntimeReclamation(claim *delegateRuntimeReclamationClaim, closed map[string]*Session) error {
	defer c.retirementChanged()
	if c == nil {
		return errors.New("delegate controller is unavailable")
	}
	if claim == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reclamations[claim.token] != claim {
		return errDelegateStaleLease
	}
	for _, entry := range claim.entries {
		if closed[entry.delegateID] != entry.runtime {
			continue
		}
		c.clearResidentRuntimeIfExactLocked(entry.delegateID, entry.runtime)
	}
	c.releaseRuntimeReclamationLocked(claim)
	return nil
}

func (c *delegateTreeController) AbortRuntimeReclamation(claim *delegateRuntimeReclamationClaim) error {
	defer c.retirementChanged()
	if c == nil {
		return errors.New("delegate controller is unavailable")
	}
	if claim == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reclamations[claim.token] != claim {
		return errDelegateStaleLease
	}
	c.releaseRuntimeReclamationLocked(claim)
	return nil
}

func (c *delegateTreeController) releaseRuntimeReclamationLocked(claim *delegateRuntimeReclamationClaim) {
	delete(c.reclamations, claim.token)
	for _, entry := range claim.entries {
		if c.reclaiming[entry.delegateID] == claim.token {
			delete(c.reclaiming, entry.delegateID)
		}
	}
	c.evidenceVersion++
}

// armRuntimeReclamationClaimLocked mints the claim token, fences every claimed
// member under the reclaiming map, registers the claim, and bumps the evidence
// version. Both claim entrypoints — capacity selection over retained-terminal
// pressure and the named idle-release subtree — share it, so the claim-side
// invariants live in one place, mirroring releaseRuntimeReclamationLocked on
// the completion side.
func (c *delegateTreeController) armRuntimeReclamationClaimLocked(roots, entries []delegateRuntimeReclamationEntry) *delegateRuntimeReclamationClaim {
	c.nextToken++
	claim := &delegateRuntimeReclamationClaim{token: c.nextToken, roots: roots, entries: entries}
	for _, entry := range claim.entries {
		c.reclaiming[entry.delegateID] = claim.token
	}
	c.reclamations[claim.token] = claim
	c.evidenceVersion++
	return claim
}

func (c *delegateTreeController) isResidentTerminalRuntimeLocked(id string, aggregate *delegatestore.Aggregate) bool {
	if aggregate == nil || !delegateRunTerminal(aggregate.LatestOutcome, aggregate.CurrentRunOpen) || aggregate.Phase != delegatestore.PhaseIdle && aggregate.Phase != delegatestore.PhaseClosed {
		return false
	}
	if c.attentionRestoreHeldLocked(id) {
		// An attention wake pass owns this runtime between its cold restore
		// and its reservation decision; it is not plain terminal-idle yet.
		return false
	}
	live := c.live[id]
	return live != nil && live.binding == nil && live.runtime != nil
}

func (c *delegateTreeController) claimableRuntimeSubtreeLocked(rootID string) ([]delegateRuntimeReclamationEntry, bool) {
	members := c.subtreeMembersLocked(rootID)
	for id := range members {
		if c.laneHandoffCoversLocked(id) {
			// A lane handoff owns this subtree; a reclaim would release
			// runtimes the handoff is about to hand over.
			return nil, false
		}
	}
	if c.runtimeReclamationIntersectsProcessWorkLocked(members) {
		return nil, false
	}
	entries := make([]delegateRuntimeReclamationEntry, 0, len(members))
	for _, id := range c.memberIDsLeafFirstLocked(members) {
		aggregate := c.durable[id]
		if aggregate == nil || !delegateRunTerminal(aggregate.LatestOutcome, aggregate.CurrentRunOpen) || aggregate.Phase != delegatestore.PhaseIdle && aggregate.Phase != delegatestore.PhaseClosed {
			return nil, false
		}
		if c.attentionRestoreHeldLocked(id) {
			// A wake pass holds this member between its cold restore and its
			// reservation decision. Held members refuse the subtree before
			// the live-entry check: a member mid cold restore has no live
			// entry yet, and its absence must not let a claim sweep the
			// restored parent the chain restore is still using.
			return nil, false
		}
		if live := c.live[id]; live != nil {
			// Only steering a LIVE generation still owes counts as work in
			// flight. An admission carried across a covering stop is a parcel
			// for a successor, and stopping a delegate is normally terminal --
			// once resumability is closed ReserveStart refuses, so no successor
			// can ever consume it. Counting it here would pin this runtime, and
			// the bail below is subtree-wide, so it would pin every sibling too:
			// one stopped-and-forgotten delegate burning a maxRetainedTerminal
			// slot for the life of the process.
			if live.binding != nil || live.recoveryRequired || live.finalizationRecoveryRequired || live.recoveryRunnerPending || liveGenerationOwesSteering(live) || len(live.waiters) != 0 || live.quietClaim != nil {
				return nil, false
			}
			// A turn still running on the runtime -- a parent's notification
			// drive, whose model call can wait out a usage limit for hours --
			// would be torn out from under it, by the idle release and by
			// capacity reclamation alike.
			if live.runtime != nil && live.runtime.inputsInFlight.Load() > 0 {
				return nil, false
			}
			// An armed timer of the member's own is work, like a running
			// background command: it fires only on this runtime. Other watches
			// are not: a self watch on events cannot fire at rest, and a watch
			// another session receives must not pin what it observes.
			if live.runtime != nil && live.runtime.holdsRuntimeForOwnTimer() {
				return nil, false
			}
			if live.runtime != nil {
				entries = append(entries, c.runtimeReclamationEntryLocked(id))
			}
		}
	}
	return entries, len(entries) != 0
}

func (c *delegateTreeController) runtimeReclamationEntryLocked(id string) delegateRuntimeReclamationEntry {
	aggregate := c.durable[id]
	live := c.live[id]
	entry := delegateRuntimeReclamationEntry{delegateID: id}
	if aggregate != nil {
		entry.childSessionID = aggregate.Descriptor.ChildSessionID
		entry.ownerRuntime = c.ownerRuntimeLocked(aggregate)
		entry.depth = c.delegateDepthLocked(id)
	}
	if live != nil {
		entry.runtime = live.runtime
	}
	return entry
}

func (c *delegateTreeController) runtimeReclamationIntersectsProcessWorkLocked(members map[string]struct{}) bool {
	if c.stop != nil {
		for id := range members {
			if _, ok := c.stop.members[id]; ok {
				return true
			}
		}
	}
	for id := range members {
		if _, ok := c.reclaiming[id]; ok {
			return true
		}
	}
	for id := range members {
		if c.releasing[id] != nil {
			// The idle release unhooks and clears pointers BEFORE teardown, so
			// the claim maps alone cannot see it.
			return true
		}
	}
	for _, reservation := range c.reservations {
		if reservation != nil && delegateIDInSet(reservation.delegateID, members) {
			return true
		}
	}
	if c.inputClaims.Intersects(members) {
		return true
	}
	for _, claim := range c.steeringClaims {
		if claim != nil && delegateIDInSet(claim.delegateID, members) {
			return true
		}
	}
	for _, claim := range c.modelClaims {
		if claim != nil && delegateIDInSet(claim.lease.delegateID, members) {
			return true
		}
	}
	for _, claim := range c.settlementClaims {
		if claim != nil && delegateIDInSet(claim.lease.delegateID, members) {
			return true
		}
	}
	for _, work := range c.work {
		if work != nil && delegateIDInSet(work.owner.delegateID, members) {
			return true
		}
	}
	for _, receipt := range c.deliveries {
		if receipt != nil && (delegateIDInSet(receipt.delegateID, members) || delegateIDInSet(receipt.ownerID, members)) {
			return true
		}
	}
	for _, claim := range c.deliveryClaims {
		if claim != nil && (delegateIDInSet(claim.delegateID, members) || delegateIDInSet(claim.ownerID, members)) {
			return true
		}
	}
	for _, claim := range c.quietClaims {
		if claim != nil && delegateIDInSet(claim.lease.delegateID, members) {
			return true
		}
	}
	for _, receipt := range c.watchEnqueues {
		if receipt != nil && (delegateIDInSet(receipt.sourceDelegateID, members) || delegateIDInSet(receipt.receiverDelegateID, members)) {
			return true
		}
	}
	for _, receipt := range c.watchDeliveries {
		if receipt != nil && (delegateIDInSet(receipt.sourceDelegateID, members) || delegateIDInSet(receipt.receiverDelegateID, members)) {
			return true
		}
	}
	for _, lease := range c.reconcileOrder {
		if delegateIDInSet(lease.delegateID, members) {
			return true
		}
	}
	return false
}

func delegateIDInSet(id string, ids map[string]struct{}) bool {
	if id == "" {
		return false
	}
	_, ok := ids[id]
	return ok
}

func (c *delegateTreeController) reclamationCoversLocked(delegateID string) bool {
	for id := delegateID; id != ""; {
		if _, ok := c.reclaiming[id]; ok {
			return true
		}
		aggregate := c.durable[id]
		if aggregate == nil {
			return false
		}
		id = aggregate.Descriptor.ParentDelegateID
	}
	return false
}

// ownerRuntimeLocked returns the resident session that tracks the delegate's
// runtime as a child: the root runtime for a root delegate, otherwise the
// parent delegate's runtime, or nil when the parent is not resident.
func (c *delegateTreeController) ownerRuntimeLocked(aggregate *delegatestore.Aggregate) *Session {
	parentID := aggregate.Descriptor.ParentDelegateID
	if parentID == "" {
		return c.rootRuntime
	}
	if parent := c.live[parentID]; parent != nil {
		return parent.runtime
	}
	return nil
}

// unhookReclaimedRuntimeRecord removes a reclaimed member's record from its
// owner's subagent manager so the released runtime leaves no live record
// behind. Both reclamation paths — capacity pressure and the idle release —
// run the same sequence: unhook, clear the exact resident pointers, and only
// then settle the released runtimes.
func unhookReclaimedRuntimeRecord(entry delegateRuntimeReclamationEntry) {
	entry.runtime.releaseTranscriptFrontier()
	if entry.ownerRuntime != nil && entry.ownerRuntime.subagents != nil {
		entry.ownerRuntime.subagents.removeSession(entry.childSessionID, entry.runtime)
	}
}

// reclaimDelegateRuntimeCapacity frees resident runtime capacity for required
// new resident runtimes. It selects quiescent terminal subtrees and releases
// them residency-only, exactly as the idle timer does: the resident runtime is
// unhooked from its owner's manager and its exact live pointer cleared, and
// only process-local resources settle. Durable identity, transcripts, watches,
// isolation lanes and worktrees survive, and every released member stays
// resumable; no SessionEnd hook runs and no session_closed boundary is emitted.
func (s *Session) reclaimDelegateRuntimeCapacity(required int) (err error) {
	if s == nil || s.delegateController == nil {
		return errors.New("delegate controller is unavailable")
	}
	claim, err := s.delegateController.ClaimRuntimeReclamation(required)
	if err != nil || claim == nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			err = errors.Join(err, s.delegateController.AbortRuntimeReclamation(claim))
		}
	}()

	// Releasing a runtime with session-local work still unsettled would strand
	// that work: this release is non-terminal, so a queued notification, a
	// pending watch send, or a delivery parcel would lose its only consumer
	// while the delegate itself stays resumable. Refuse the claim rather than
	// force the release; the runtime stays warm and admission fails loudly.
	for _, entry := range claim.entries {
		if !entry.runtime.idleReleasePregatesClear() {
			return fmt.Errorf("retained delegate limit reached (%d): claimed runtime subtree still holds unsettled session work", s.delegateController.maxRetainedTerminal)
		}
	}

	// Persist each member's durable meta first: unlike a terminal close, this
	// release never reaches the close's meta flush, so a goal or note staged in
	// memory but not yet written would die with the only copy. A failed write
	// aborts the claim and leaves the runtime warm rather than dropping state
	// it could not persist.
	for _, entry := range claim.entries {
		if err := entry.runtime.autoSaveMeta(); err != nil {
			return fmt.Errorf("persist delegate meta before capacity reclamation: %w", err)
		}
	}

	// Record the in-flight window before the unhook, and unhook BEFORE the
	// teardowns: this release is non-terminal, so a lane handoff during the
	// teardown must see the subtree as busy, and a send racing it must
	// cold-restore instead of meeting a runtime that still reads as resident.
	s.delegateController.beginRuntimeReleaseInFlight(claim.entries)
	defer s.delegateController.endRuntimeReleaseInFlight(claim.entries)

	closed := make(map[string]*Session, len(claim.entries))
	for _, entry := range claim.entries {
		closed[entry.delegateID] = entry.runtime
		unhookReclaimedRuntimeRecord(entry)
	}
	if err := s.delegateController.CompleteRuntimeReclamation(claim, closed); err != nil {
		return err
	}
	completed = true
	s.publishReleasedWatchActivity(slices.Collect(maps.Values(closed))...)

	s.mu.Lock()
	closeRuntime := s.cfg.testOnly.delegateRuntimeReclaimClose
	s.mu.Unlock()
	if closeRuntime != nil {
		// A test observes the release instead of performing it. Claim entries
		// are leaf-first, so the hook sees the post-order the release uses.
		for _, entry := range claim.entries {
			closeRuntime(entry.runtime)
		}
		return nil
	}
	s.teardownReclaimedRuntimes(claim.entries)
	return nil
}

// ClaimIdleRuntimeRelease reserves one named quiescent terminal delegate's
// resident runtime subtree for non-terminal idle release: the caller unhooks
// and releases those runtimes outside the controller mutex and reports them
// closed via CompleteRuntimeReclamation, which clears the live runtime
// pointers so future sends and drives take the cold restore path. It is the
// targeted counterpart of ClaimRuntimeReclamation, which selects whole
// subtrees by retained-terminal capacity pressure; the idle release after a
// generation finalizes wants exactly one named subtree.
//
// A nil claim with a nil error means "not releasable right now": the delegate
// is missing, not terminal-idle, holds no resident runtime, or its subtree
// intersects process work — pending deliveries, claims, watchers, recovery
// flags, waiters, a member's own armed timer, or a shared task store owned inside the subtree — that must
// settle first. Callers skip without forcing; the delegate's next finalize or
// the capacity reclamation backstop will retry.
//
// The second return, retryable, splits that nil-claim class: transient
// refusals — a member holds process work, recovery flags, waiters, steering
// debt, or its own armed timer, or a descendant is still running, all of which
// end without a new finalize of this delegate —
// tell the caller to re-arm one more grace window; terminal refusals — the
// delegate missing, not terminal-idle, already released, or a shared task
// store owner — wait for the next finalize or the capacity backstop.
func (c *delegateTreeController) ClaimIdleRuntimeRelease(delegateID string) (*delegateRuntimeReclamationClaim, bool, error) {
	if c == nil {
		return nil, false, errors.New("delegate controller is unavailable")
	}
	// Fence the provisional claim through its abort without counting a
	// periodic check as activity. Admission precedes every owner lock.
	if root := c.rootRuntime; root != nil {
		if outer := root.retirementController.Load(); outer != nil {
			release, err := outer.BeginIdleReleaseCheck(root.id)
			if err != nil {
				return nil, false, err
			}
			defer release()
		}
	}
	claim, retryable, err := c.claimIdleSubtree(delegateID)
	if claim == nil {
		return nil, retryable, err
	}
	// Gate every member outside the tree lock before unhooking any. Local
	// residue settles when its consumer runs, so retry after another grace.
	for _, entry := range claim.entries {
		if !entry.runtime.idleReleasePregatesClear() {
			return nil, true, c.AbortRuntimeReclamation(claim)
		}
	}
	return claim, false, nil
}

func (c *delegateTreeController) claimIdleSubtree(delegateID string) (*delegateRuntimeReclamationClaim, bool, error) {
	if delegateID == "" {
		return nil, false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return nil, false, errDelegateTargetBusy
	}
	// A wake pass holds the runtime it just restored until its reservation
	// commits or the pass declines; that span is transient, so the grace
	// timer re-arms one more window instead of losing the release.
	if c.attentionRestoreHeldLocked(delegateID) {
		return nil, true, nil
	}
	aggregate := c.durable[delegateID]
	if aggregate == nil || !c.isResidentTerminalRuntimeLocked(delegateID, aggregate) {
		return nil, false, nil
	}
	entries, ok := c.claimableRuntimeSubtreeLocked(delegateID)
	if !ok {
		return nil, true, nil
	}
	if subtreeOwnsSharedTaskStore(entries, c.sharedTaskStoreOwnerSessionsLocked()) {
		return nil, false, nil
	}
	// Leaf-first ordering puts the named root last among the entries, so the
	// claim's roots entry is the entries' final element already. Copy it so
	// the claim's slices never alias a backing array both could append to.
	roots := append([]delegateRuntimeReclamationEntry(nil), entries[len(entries)-1])
	return c.armRuntimeReclamationClaimLocked(roots, entries), false, nil
}

// sharedTaskStoreOwnerSessionsLocked returns every session ID the tree's
// aggregates name as a shared task store owner, or nil when none do. Callers
// must hold c.mu.
func (c *delegateTreeController) sharedTaskStoreOwnerSessionsLocked() map[string]struct{} {
	var owners map[string]struct{}
	for _, aggregate := range c.durable {
		if owner := aggregate.Descriptor.SharedTaskStoreOwnerSessionID; owner != "" {
			if owners == nil {
				owners = make(map[string]struct{})
			}
			owners[owner] = struct{}{}
		}
	}
	return owners
}

// subtreeOwnsSharedTaskStore reports whether releasing the claim's
// subtree would strand a shared task store resolver: one of the subtree's
// sessions is named as an owner in owners (see
// sharedTaskStoreOwnerSessionsLocked). A released owner has no resident runtime,
// so resolveStableSharedTaskStore's owner-residency requirement would fail the
// resolver's next resume.
func subtreeOwnsSharedTaskStore(entries []delegateRuntimeReclamationEntry, owners map[string]struct{}) bool {
	if len(owners) == 0 {
		return false
	}
	for _, entry := range entries {
		if _, ok := owners[entry.childSessionID]; ok {
			return true
		}
	}
	return false
}

// releaseIdleRuntimeAfterFinalize non-terminally releases this just-finalized
// stable delegate's resident runtime subtree. It unhooks each member's record
// from its owner's subagent manager, releases every member's runtime under
// the retirement policy — settling process-local resources, stdio MCP server
// processes above all, while durable identity, transcripts, scratch pins, and
// resumability stay intact — and clears the controller's live runtime
// pointers so the next send or drive takes the cold restore path.
//
// The caller is the finished child's own run goroutine at the end of the
// finalize tail: the generation outcome is durably committed, remaining
// delegate attention is re-armed, and quiescence is reported. Every quiescence
// precondition is checked BEFORE any teardown runs, because releaseRuntime
// consumes the session's single teardown pass: a refusal arriving mid-release
// would leave a half-settled runtime that can never be warm-resumed.
//
// It returns false — leaving the runtime warm — when any gate fails, and
// never forces. Terminal refusals — the delegate missing, not resident, or
// a shared task store owner — retry only at the next finalize or through the
// capacity reclamation backstop; the transient kinds — subtree members
// holding process work or a descendant still running, pre-gate residue that
// has not settled, a whole-tree retirement that has not decided — re-arm one
// more grace window so a one-shot refusal cannot lose the release. A closing
// controller is final and never retried. A root session (no owning delegate
// identity) hosts the tree and must stay resident; a non-stable child has no
// cold-restore path, so it is out of scope by construction (its parent is a
// stable delegate, and releasing that parent drains it as a subtree member).
// Manager records the durable subtree never tracked — no production spawn
// creates them today — settle with their member's teardown instead of
// outliving it.
func (s *Session) releaseIdleRuntimeAfterFinalize() bool {
	if s == nil || s.delegateController == nil || s.owningDelegateID == "" {
		return false
	}
	claim, retryable, err := s.delegateController.ClaimIdleRuntimeRelease(s.owningDelegateID)
	if err != nil {
		switch {
		case errors.Is(err, errDelegateTargetBusy):
			// Closing is final: the tree's own teardown owns everything now,
			// and a grace timer deliberately outlives the Close, so this
			// expected fire stays silent.
		case errors.Is(err, ErrRetirementUnavailable):
			// A whole-tree retirement owns this delegate's runtime while it
			// holds. If it commits, the tree's release settles everything;
			// if it aborts, the re-armed retry below picks the idle release
			// back up.
			s.rescheduleIdleRuntimeReleaseRetry()
		default:
			s.emit(delivery.WarningDataFromError("idle runtime release claim failed", err))
		}
		return false
	}
	if claim == nil {
		// Transient refusals settle on their own, so one more grace window
		// bounds the retry; terminal ones wait for the next finalize or the
		// capacity backstop.
		if retryable {
			s.rescheduleIdleRuntimeReleaseRetry()
		}
		return false
	}
	completed := false
	defer func() {
		// Abort only while the claim can still be meaningful: once the pointers
		// are cleared the claim is released and Abort would just report a stale
		// lease; every path below either completes the claim or fails before
		// any controller mutation, so the abort path never leaves a half-done
		// release.
		if !completed {
			_ = s.delegateController.AbortRuntimeReclamation(claim)
		}
	}()

	retirementRelease, err := s.delegateController.beginRetirementMutation()
	if err != nil {
		s.rescheduleIdleRuntimeReleaseRetry()
		return false
	}
	defer retirementRelease()

	// The unhook and pointer clear below happen BEFORE teardown, so record the
	// in-flight window first: a lane handoff that starts during the teardown
	// must see the subtree as busy rather than as a vacant lane.
	s.delegateController.beginRuntimeReleaseInFlight(claim.entries)
	defer s.delegateController.endRuntimeReleaseInFlight(claim.entries)

	// Unhook first — record removal plus live-pointer clear — and only then run
	// the teardowns, WITHOUT holding the reclamation fence across them. The
	// fence exists to keep process work off a runtime that is being DESTROYED;
	// this release is non-terminal, so a send racing the teardown must find a
	// non-resident idle delegate and cold-restore a fresh runtime, exactly as
	// it would after a daemon restart, instead of being refused target_busy by
	// the fence. CompleteRuntimeReclamation clears only the exact pointers this
	//	claim captured, so a replacement runtime installed by such a racing send
	//	survives. Work a callback registers between the pre-gate snapshot and the
	//	teardown is the one race this ordering accepts: it lands on a runtime
	//	whose release is already committed and gets the same refusals and
	//	settlement warnings any abandoned work gets. Joining every callback
	//	source first would put unbounded waits back into a bounded release,
	//	which the retirement teardown's close budget exists to avoid.
	closed := make(map[string]*Session, len(claim.entries))
	for _, entry := range claim.entries {
		closed[entry.delegateID] = entry.runtime
		unhookReclaimedRuntimeRecord(entry)
	}
	if err := s.delegateController.CompleteRuntimeReclamation(claim, closed); err != nil {
		s.emit(delivery.WarningDataFromError("idle runtime release completion failed", err))
		return false
	}
	completed = true
	s.publishReleasedWatchActivity(slices.Collect(maps.Values(closed))...)

	s.teardownReclaimedRuntimes(claim.entries)
	return true
}

// teardownReclaimedRuntimes settles the process-local resources of an
// already-completed reclamation claim. Members settle in depth waves, deepest
// first, with same-depth members torn down concurrently under a bounded cap. A
// member teardown is wait-dominated — signaling processes and honoring bounded
// closes, where a stdio MCP member's close can take seconds — and the members
// share no locks here: the unhook and the claim completion are already done,
// and each member's body keeps one Background context and its own close
// cascade. Batches inside a wave cap how many of those waits overlap; a wave
// drains completely before the next one starts, which is what keeps a member
// from beginning before every descendant of a deeper wave has settled.
//
// Both reclamation paths share it: capacity pressure and the idle release
// differ only in how they pick a claim, never in how they settle one.
func (s *Session) teardownReclaimedRuntimes(entries []delegateRuntimeReclamationEntry) {
	limit := s.idleTeardownConcurrency()
	for _, wave := range reclamationTeardownWaves(entries) {
		for start := 0; start < len(wave); start += limit {
			var wg sync.WaitGroup
			for _, entry := range wave[start:min(start+limit, len(wave))] {
				wg.Go(func() {
					s.teardownReclaimedRuntimeEntry(entry)
				})
			}
			wg.Wait()
		}
	}
}

// delegateTeardownConcurrencyDefault caps how many same-depth members the
// idle release tears down at once. The wait-dominated teardown means a
// modest bound already collapses a wide subtree's wall clock — the members
// overlap their waits rather than add work — without contending the machine.
// Tests override it via testOnly.idleTeardownConcurrency.
const delegateTeardownConcurrencyDefault = 8

// idleTeardownConcurrency is how many same-depth members the idle release
// may tear down concurrently.
func (s *Session) idleTeardownConcurrency() int {
	if override := s.cfg.testOnly.idleTeardownConcurrency; override != nil && *override > 0 {
		return *override
	}
	return delegateTeardownConcurrencyDefault
}

// reclamationTeardownWaves groups reclamation entries into depth waves:
// members are sorted deepest-first with delegate-id order breaking ties —
// the same ordering memberIDsLeafFirstLocked pins for the claim — and then
// split on depth boundaries. Within a wave every member sits at the same
// depth, so tearing the wave's members down concurrently cannot let a
// member start before a descendant settles: every descendant lives in a
// deeper wave, which the caller drains to completion first.
func reclamationTeardownWaves(entries []delegateRuntimeReclamationEntry) [][]delegateRuntimeReclamationEntry {
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b delegateRuntimeReclamationEntry) int {
		return delegatetree.CompareLeafFirst(a.depth, a.delegateID, b.depth, b.delegateID)
	})
	var waves [][]delegateRuntimeReclamationEntry
	for start := 0; start < len(sorted); {
		end := start + 1
		for end < len(sorted) && sorted[end].depth == sorted[start].depth {
			end++
		}
		waves = append(waves, sorted[start:end])
		start = end
	}
	return waves
}

// teardownReclaimedRuntimeEntry settles one reclaimed member's process-local
// resources after the claim completed: the runtime's manager-held children
// the durable subtree never tracked, then the runtime itself, non-terminally.
func (s *Session) teardownReclaimedRuntimeEntry(entry delegateRuntimeReclamationEntry) {
	// The teardown hooks are runtime-mutable through updateSessionTestConfig,
	// so their reads share the setter's session mutex.
	s.mu.Lock()
	hook := s.cfg.testOnly.idleTeardownMemberStarted
	s.mu.Unlock()
	if hook != nil {
		hook(entry.runtime)
	}
	defer func() {
		s.mu.Lock()
		hook := s.cfg.testOnly.idleTeardownMemberSettled
		s.mu.Unlock()
		if hook != nil {
			hook(entry.runtime)
		}
	}()
	// A released runtime's manager can hold children the durable
	// subtree never tracked. No production spawn creates such records
	// today — every manager insertion is the stable-delegate machinery —
	// but a record landing there by any other route must not outlive the
	// release: settle it the way this runtime's own close would have,
	// terminal teardown with the scratch retained for the handoff.
	if entry.runtime.subagents != nil {
		for _, sub := range entry.runtime.subagents.drainForClose() {
			teardownChildSession(context.Background(), sub.sess)
		}
	}
	// A teardown error after the pre-gates leaves the pass spent — this
	// runtime instance can never be warm-resumed — so unhooking is the
	// consistent outcome either way: durable state and scratch pins survive
	// for a cold restore, and the teardown body emits its own warnings for
	// the settlements that did not complete. Capacity reclamation follows the
	// same contract because both paths share this teardown.
	_ = entry.runtime.releaseChildRuntimeForRetirement(context.Background())
}

// scheduleIdleRuntimeRelease arms the idle release for this just-finalized
// stable delegate: after the grace period (delegateIdleReleaseDelayDefault,
// or the testOnly override), the resident runtime subtree releases
// non-terminally. The timer routes through the session clock — the one seam
// every delayed callback uses — so clock-controlled tests observe the
// scheduled release like any other timer.
//
// finalizedGeneration guards staleness: a later generation that starts or
// finalizes before this timer fires supersedes it — that generation's own
// finalize tail arms a fresh timer — so the stale fire stands down instead
// of cutting the newer generation's grace short. Grace is measured from the
// most recent finalize, never from an earlier one.
//
// At most one grace timer per delegate is ever armed: the arm swaps the
// delegate's outstanding handle and stops the replaced one, so the finalize
// tail's timer and each refusal's retry collapse into a single timer instead
// of stacking one per refusal. An arm paused between creating its timer and
// installing it cannot displace a newer generation's install, and a same-
// generation arm cannot displace a newer retry of its own generation — the
// displaced live timer would leave the delegate with no grace window at all
// when the displacer has already fired (the stale timer is stopped instead).
// An arm whose callback already ran before the install step is never
// installed: a spent timer must not become the delegate's outstanding handle,
// because its own retire found no entry to drop and nothing else would retire
// it. A closing controller rejects every arm — the close's sweep empties the
// map exactly once, so a post-sweep install would arm a callback the teardown
// already promised to stop. The fired callback retires its own entry, so a
// spent handle never pins the arm's closure — and the *Session it captures —
// for the life of the process. The handle lives on the controller keyed by
// delegate: a cold restore replaces the *Session, and the new generation's
// arm must still retire the window the previous runtime armed, which a
// session-keyed map could not find. It is
// deliberately NOT joined by any WaitGroup a session's Close joins: Close's
// bounded joins must never wait out a grace period, and a timer that fires
// after the session or tree has closed is harmless — the stale-generation
// guard and the release claim refuse on a closing controller, a superseded
// generation, or an already-released runtime, and every gate re-checks state
// at fire time.
func (s *Session) scheduleIdleRuntimeRelease(finalizedGeneration uint64) {
	if s == nil || s.delegateController == nil {
		return
	}
	delay := delegateIdleReleaseDelayDefault
	// The seam is runtime-mutable through updateSessionTestConfig, so its
	// read shares the setter's session mutex.
	s.mu.Lock()
	override := s.cfg.testOnly.delegateIdleReleaseDelay
	s.mu.Unlock()
	if override != nil {
		delay = *override
	}
	arm := s.delegateController.nextIdleReleaseArmID()
	fired := new(atomic.Bool)
	timer := s.sclock().AfterFunc(delay, func() {
		// Mark this arm's handle spent before anything else: a callback that
		// runs before its arm finishes installing must leave the install step
		// nothing to install — the already-fired timer would otherwise be
		// installed as the delegate's outstanding handle and pin this closure
		// (and the *Session it captures) until some later arm displaced it.
		fired.Store(true)
		// A fired callback retires its own installed handle so the entry
		// cannot outlive the arm it belongs to.
		s.delegateController.retireIdleReleaseTimer(s.owningDelegateID, arm)
		if !s.delegateController.idleReleaseGenerationCurrent(s.owningDelegateID, finalizedGeneration) {
			return
		}
		_ = s.releaseIdleRuntimeAfterFinalize()
	})
	// Stop the displaced timer outside the controller mutex: Timer.Stop takes
	// the clock seam's own lock, and callbacks dispatch on their own
	// goroutines, so holding c.mu across the stop buys nothing. The displaced
	// timer is whichever of the two lost the swap: the window this arm
	// replaced, or this arm's own timer when a newer generation already
	// installed — the stale arm's callback would decline on the generation
	// guard, leaving the newer generation with no timer at all.
	if displaced := s.delegateController.swapIdleReleaseTimer(s.owningDelegateID, timer, finalizedGeneration, arm, fired); displaced != nil {
		displaced.Stop()
	}
}

// idleReleaseTimerHandle is one delegate's installed idle-release grace
// window: the armed timer, the generation whose finalize armed it, and the arm
// identity its fired callback uses to retire the entry.
type idleReleaseTimerHandle struct {
	timer      clock.Timer
	generation uint64
	arm        uint64
}

// swapIdleReleaseTimer installs handle as delegateID's one outstanding
// idle-release grace timer and returns the timer the caller must stop: the
// one this arm displaced, or the newly armed one when the install is stale.
// Every arm site — the finalize tail and each transient-refusal retry —
// funnels through this swap, so a delegate holds at most one armed grace
// timer. Arming and installing are two steps, so an older arm paused between
// them can resume after something newer installed its own: a stale arm must
// not displace it — a newer generation's callback would decline on the
// generation guard, and a same-generation arm's displacement of a newer retry
// leaves the delegate with no live window when the displacer has already
// fired — so the stale timer is the one stopped instead. An arm whose callback
// already ran never installs, and a closing controller rejects every arm: the
// close's sweep empties the map once, and a post-sweep install would arm a
// callback nothing would stop.
func (c *delegateTreeController) swapIdleReleaseTimer(delegateID string, handle clock.Timer, generation, arm uint64, fired *atomic.Bool) clock.Timer {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return handle
	}
	if fired != nil && fired.Load() {
		return handle
	}
	installed := c.idleReleaseTimers[delegateID]
	if installed.timer != nil && (installed.generation > generation ||
		(installed.generation == generation && installed.arm > arm)) {
		return handle
	}
	c.idleReleaseTimers[delegateID] = idleReleaseTimerHandle{timer: handle, generation: generation, arm: arm}
	return installed.timer
}

// nextIdleReleaseArmID mints the identity of one grace-timer arm. The fired
// callback carries it so the entry it retires is provably its own, even when
// a same-generation arm has since replaced it.
func (c *delegateTreeController) nextIdleReleaseArmID() uint64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.idleReleaseArmSeq++
	return c.idleReleaseArmSeq
}

// retireIdleReleaseTimer drops delegateID's installed arm when it is still
// this one, so a fired or stood-down callback leaves no handle behind: a
// spent clock timer can otherwise pin the arm's callback closure — and the
// *Session it captures — for the life of the process.
func (c *delegateTreeController) retireIdleReleaseTimer(delegateID string, arm uint64) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if installed := c.idleReleaseTimers[delegateID]; installed.timer != nil && installed.arm == arm {
		delete(c.idleReleaseTimers, delegateID)
	}
}

// takeIdleReleaseTimersLocked empties the idle-release timer map on a
// controller that is closing. The caller stops the returned handles outside
// c.mu — Timer.Stop takes the clock seam's lock. A timer that slips a fire in
// before the stop is refused by the closing controller's claim guard, so the
// sweep is hygiene, not correctness.
func (c *delegateTreeController) takeIdleReleaseTimersLocked() []idleReleaseTimerHandle {
	taken := make([]idleReleaseTimerHandle, 0, len(c.idleReleaseTimers))
	for _, handle := range c.idleReleaseTimers {
		taken = append(taken, handle)
	}
	c.idleReleaseTimers = make(map[string]idleReleaseTimerHandle)
	return taken
}

// idleReleaseGenerationCurrent reports whether the delegate's durable
// generation is still the one whose finalize armed a pending idle-release
// timer — false once any later generation has started or finalized.
func (c *delegateTreeController) idleReleaseGenerationCurrent(delegateID string, generation uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	return aggregate != nil && aggregate.Generation == generation
}

// currentDelegateGeneration returns the delegate's current durable
// generation, zero when it has no aggregate. A retry timer armed with it
// stands down as soon as any newer generation finalizes — that finalize tail
// armed a fresh timer of its own.
func (c *delegateTreeController) currentDelegateGeneration(delegateID string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if aggregate := c.durable[delegateID]; aggregate != nil {
		return aggregate.Generation
	}
	return 0
}

// rescheduleIdleRuntimeReleaseRetry re-arms the idle release after a refusal
// that is transient by construction: pre-gate residue that has not settled,
// or a whole-tree retirement that has not decided. The fixtures that opt out
// of the release entirely opt out of its retries too.
func (s *Session) rescheduleIdleRuntimeReleaseRetry() {
	// The seam is runtime-mutable through updateSessionTestConfig, so its
	// read shares the setter's session mutex.
	s.mu.Lock()
	releaseDisabled := s.cfg.testOnly.disableDelegateIdleRelease
	s.mu.Unlock()
	if releaseDisabled {
		return
	}
	s.scheduleIdleRuntimeRelease(s.delegateController.currentDelegateGeneration(s.owningDelegateID))
}

// idleReleasePregatesClear reports whether every precondition that must hold
// BEFORE a non-terminal teardown holds for this session: no queued
// notifications, no pending watch sends, no job-manager runtime obligations
// (running jobs or a pending terminal flush) that releaseQuiescentRuntime
// would refuse on mid-release, no manager child still running — an
// opportunistic release must not abandon a subagent mid-execution — and
// none of the session-local residue retirement refuses on: a
// delegate-delivery parcel the pump has not consumed, a manager already
// closing. A turn in flight on the runtime (a parent's notification drive) is
// refused earlier, by claimableRuntimeSubtreeLocked, for both releases.
func (s *Session) idleReleasePregatesClear() bool {
	if s.peekNotifications() != 0 {
		return false
	}
	if s.jobManager != nil && (s.jobManager.hasPendingWatchSends() || s.jobManager.hasRuntimeObligations()) {
		return false
	}
	if s.subagents != nil && s.subagents.hasRunningChildren() {
		return false
	}
	if s.delegateDeliveryResiduePending() {
		return false
	}
	if s.subagents != nil {
		s.subagents.mu.Lock()
		closing := s.subagents.children.Closing()
		s.subagents.mu.Unlock()
		if closing {
			return false
		}
	}
	return true
}

// admitRuntimeInput counts an input in flight on runtime unless a
// reclamation claim already covers its delegate. It runs under c.mu, the
// lock claimableRuntimeSubtreeLocked reads the count under, so a claim and
// an admission are ordered: whichever comes second sees the other.
func (c *delegateTreeController) admitRuntimeInput(runtime *Session) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, reclaiming := c.reclaiming[runtime.owningDelegateID]; reclaiming {
		return false
	}
	runtime.inputsInFlight.Add(1)
	return true
}
