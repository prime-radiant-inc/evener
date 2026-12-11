package acpdelegate

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// operationDelegateStop keys the single-run stop admission: a request id may be
// retried and answers the run status it first earned.
const operationDelegateStop = "delegate_stop"

// interruptedReason is the outcome reason a run ends with when the parent turn
// that admitted it was interrupted or shut down.
const interruptedReason = "parent_interrupt"

// stopPacketReason is the terminal packet a stopped run carries. The fold
// overrides the stopping path's outcome with its own stopped reason.
const stopPacketReason = "stopped by parent"

// acpStopBudget bounds one stop's cancel notification and process teardown.
const acpStopBudget = 5 * time.Second

// ChildStop is what an owned-delegate stop answers: the child's phase and
// whether this call requested the close or found the child already closed.
type ChildStop struct {
	ChildID string `json:"child_id"`
	Status  string `json:"status"`
	Outcome string `json:"outcome"`
}

// Stop outcomes an owned-delegate stop answers.
const (
	// StopOutcomeRequested is the answer while the close is still executing.
	StopOutcomeRequested = "stop_requested"
	// StopOutcomeClosed is the answer once this call stopped the child.
	StopOutcomeClosed = "stopped"
	// StopOutcomeAlreadyClosed is the answer for a child a previous stop closed.
	StopOutcomeAlreadyClosed = "already_closed"
)

// StopRequest is one single-run stop admission.
type StopRequest struct {
	ChildID   string
	AfterRun  string
	RequestID string
}

// RunStop is the answer a single-run stop commits and replays.
type RunStop struct {
	ChildID string `json:"child_id"`
	Run     string `json:"run"`
	Status  string `json:"status"`
}

// stopPlan is one child's queued close. The journal fence is committed only
// when the plan reaches the head of the queue, so a later target's subtree stop
// request never lands while an earlier target's stop is still pending. The
// fields are written and read under the controller lock; done closes after the
// last write.
type stopPlan struct {
	childID string
	stop    ChildStop
	err     error
	done    chan struct{}
}

// stopLoop executes queued stops in request order, one at a time, so two
// different-target stops never fence each other's pending subtree stop.
func (c *Controller) stopLoop() {
	defer c.wg.Done()
	for plan := range c.stopQueue {
		c.executeStop(plan)
	}
}

// StopChild permanently closes one child. A running generation is fenced in
// place: subtree stop request, settlement with its delivery acknowledgement,
// then the teardown that closes resumability and completes the fence. An idle
// resumable child closes without a run fence. The phase is fenced in memory
// before the close is queued, so a send during the stop never sees the child as
// idle; maxWait <= 0 answers as soon as the stop is requested.
func (c *Controller) StopChild(ctx context.Context, childID string, maxWait time.Duration) (ChildStop, error) {
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		return ChildStop{}, ErrClosed
	case c.shuttingDown:
		c.mu.Unlock()
		return ChildStop{}, shuttingDownRefusal()
	}
	child := c.children[childID]
	if child == nil {
		c.mu.Unlock()
		return ChildStop{}, unknownChild(childID)
	}
	if plan, queued := c.stopping[childID]; queued {
		c.mu.Unlock()
		return c.waitStop(ctx, plan, maxWait)
	}
	if aggregate := c.state[childID]; aggregate != nil && !aggregate.Resumable && aggregate.PendingStopSeq == 0 && !c.closeFailed[childID] {
		c.mu.Unlock()
		return ChildStop{ChildID: childID, Status: string(delegatestore.PhaseClosed), Outcome: StopOutcomeAlreadyClosed}, nil
	}
	plan := &stopPlan{
		childID: childID,
		stop:    ChildStop{ChildID: childID, Status: string(delegatestore.PhaseStopping), Outcome: StopOutcomeRequested},
		done:    make(chan struct{}),
	}
	child.phase = delegatestore.PhaseStopping
	c.stopping[childID] = plan
	c.stopQueue <- plan
	c.mu.Unlock()
	return c.waitStop(ctx, plan, maxWait)
}

// waitStop bounds how long a caller waits for a queued close. A plan that times
// out still answers the phase it reached, so the stop reads as in flight rather
// than lost.
func (c *Controller) waitStop(ctx context.Context, plan *stopPlan, maxWait time.Duration) (ChildStop, error) {
	if maxWait > 0 {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		select {
		case <-plan.done:
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	c.mu.Lock()
	stop, err := plan.stop, plan.err
	c.mu.Unlock()
	return stop, err
}

// executeStop runs one queued close outside the controller lock.
func (c *Controller) executeStop(plan *stopPlan) {
	stop := ChildStop{ChildID: plan.childID, Status: string(delegatestore.PhaseClosed), Outcome: StopOutcomeClosed}
	rec, requestSeq, fenced, err := c.fenceStoppedRun(plan.childID)
	if err != nil {
		c.reportError(err)
		c.finishStop(plan, stop, err)
		return
	}
	if fenced {
		c.cancelAndSettleRun(rec, delegatestore.OutcomeStopped, delegatestore.ReasonStoppedByParent, delegatestore.ReasonStoppedByParent, false, false)
	}
	closeErr := c.closeStoppedChild(plan.childID, requestSeq)
	if closeErr != nil {
		c.reportError(closeErr)
		// The teardown failed, so the child is not closed: answer the stopping
		// fence and let a later stop retry the close.
		c.finishStop(plan, ChildStop{ChildID: plan.childID, Status: string(delegatestore.PhaseStopping), Outcome: StopOutcomeRequested}, closeErr)
		return
	}
	c.finishStop(plan, stop, nil)
}

// closeStoppedChild retires one child and closes its resumability, completing
// the subtree fence requestSeq names.
func (c *Controller) closeStoppedChild(childID string, requestSeq uint64) error {
	if err := c.closeLiveChild(childID); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.closeResumabilityLocked(childID, delegatestore.ReasonStoppedByParent); err != nil {
		return err
	}
	if requestSeq == 0 {
		return nil
	}
	_, err := c.appendStampedLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID:           childID,
		TS:                   c.now(),
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: requestSeq},
	})
	return err
}

// fenceStoppedRun commits one child's subtree stop request and marks its open
// run as stopping, answering the run and the stamped request sequence the
// completion must name. The run settles from the prompt's own cancel answer, so
// its captured report survives; an idle child has no run to fence.
func (c *Controller) fenceStoppedRun(childID string) (*runRecord, uint64, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	child := c.children[childID]
	if child == nil {
		return nil, 0, false, unknownChild(childID)
	}
	rec := child.runs[child.generation]
	if rec == nil || rec.settled {
		// The run already settled, so a retried stop owes only the pending
		// stop fence's completion; reusing the settlement appends nothing.
		return nil, c.pendingStopSeqLocked(childID), false, nil
	}
	stamped, err := c.appendStampedLocked(delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
		DelegateID:           childID,
		TS:                   c.now(),
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: childID},
	})
	if err != nil {
		return nil, 0, false, err
	}
	rec.stopping = true
	return rec, stamped[0].Seq, true, nil
}

// finishStop publishes one plan's answer and retires it from the queue.
func (c *Controller) finishStop(plan *stopPlan, stop ChildStop, err error) {
	c.mu.Lock()
	plan.stop, plan.err = stop, err
	delete(c.stopping, plan.childID)
	c.mu.Unlock()
	close(plan.done)
}

// StopRun ends one child's open generation on the parent's behalf: the run
// settles cancelled with the interruption reason and the child stays resident
// for a later follow-up. A settled latest run answers already_settled and
// commits nothing.
func (c *Controller) StopRun(_ context.Context, req StopRequest) (RunStop, error) {
	digest := stopDigest(req)
	c.mu.Lock()
	// The cancel waits outside the lock, after the answer is committed.
	var stopped *runRecord
	defer func() {
		c.mu.Unlock()
		if stopped != nil {
			c.stopOpenRun(stopped, delegatestore.OutcomeCancelled, interruptedReason)
		}
	}()
	if c.closed {
		return RunStop{}, ErrClosed
	}
	if answer, replayed, err := replayAdmissionLocked[RunStop](c, operationDelegateStop, req.RequestID, digest); err != nil || replayed {
		return answer, err
	}
	if c.shuttingDown {
		return RunStop{}, shuttingDownRefusal()
	}
	if _, pending := c.stopping[req.ChildID]; pending {
		return RunStop{}, stopPendingRefusal(req.ChildID)
	}
	child := c.children[req.ChildID]
	if child == nil {
		return RunStop{}, unknownChild(req.ChildID)
	}
	if req.AfterRun != child.latestRun {
		return RunStop{}, &RefusalError{
			Code:    RefusalAfterRunStale,
			Message: "after_run " + strconv.Quote(req.AfterRun) + " is not child " + strconv.Quote(req.ChildID) + "'s latest run",
		}
	}
	rec := child.runs[child.generation]
	if rec == nil || rec.settled {
		return RunStop{ChildID: req.ChildID, Run: req.AfterRun, Status: "already_settled"}, nil
	}
	answer := RunStop{ChildID: req.ChildID, Run: req.AfterRun, Status: "cancel_requested"}
	raw, err := json.Marshal(answer)
	if err != nil {
		return RunStop{}, err
	}
	rec.stopping = true
	if err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateAdmissionRecorded,
		DelegateID: req.ChildID,
		AdmissionRecorded: &delegatestore.AdmissionRecorded{
			Operation: operationDelegateStop,
			Key:       req.RequestID,
			Digest:    digest,
			Receipt:   raw,
		},
	}); err != nil {
		rec.stopping = false
		return RunStop{}, err
	}
	stopped = rec
	return answer, nil
}

// StopLatestRun ends a child's open generation for the AppWire delegate stop,
// which has no request id to replay. It answers whether a run was stopped.
func (c *Controller) StopLatestRun(_ context.Context, childID string) (bool, error) {
	c.mu.Lock()
	var stopped *runRecord
	defer func() {
		c.mu.Unlock()
		if stopped != nil {
			c.stopOpenRun(stopped, delegatestore.OutcomeCancelled, interruptedReason)
		}
	}()
	switch {
	case c.closed:
		return false, ErrClosed
	case c.shuttingDown:
		return false, shuttingDownRefusal()
	}
	if _, pending := c.stopping[childID]; pending {
		return false, stopPendingRefusal(childID)
	}
	child := c.children[childID]
	if child == nil {
		return false, unknownChild(childID)
	}
	rec := child.runs[child.generation]
	if rec == nil || rec.settled || rec.stopping {
		return false, nil
	}
	rec.stopping = true
	stopped = rec
	return true, nil
}

// stopOpenRun drives one open run's cancel to completion, then settles it. A
// stopped last generation also retires the spent child.
func (c *Controller) stopOpenRun(rec *runRecord, status delegatestore.OutcomeStatus, reason string) {
	c.cancelAndSettleRun(rec, status, reason, "followup_limit", false, true)
	c.retireSpentChild(rec.childID, rec.generation)
}

// cancelAndSettleRun cancels the driver and waits, within one stop budget, for
// the prompt to answer so its captured report is the settlement; closeWithCancel
// retires the process at once, and closeOnTimeout after the budget lapses.
func (c *Controller) cancelAndSettleRun(rec *runRecord, status delegatestore.OutcomeStatus, reason, closeReason string, closeWithCancel, closeOnTimeout bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), acpStopBudget)
	defer cancel()
	if err := c.driver.Cancel(ctx, rec.childID); err != nil {
		c.reportError(err)
	}
	if closeWithCancel {
		_ = c.closeLiveChild(rec.childID)
	}
	select {
	case <-rec.done:
	case <-ctx.Done():
		// A driver that never answers its cancel is retired here when this path
		// owns the teardown, so no later settlement closes it a second time.
		if closeOnTimeout {
			_ = c.closeLiveChild(rec.childID)
		}
	}
	c.mu.Lock()
	if !rec.settled {
		if err := c.settleStoppedRunLocked(rec.childID, rec.generation, status, reason, closeReason, "", false); err != nil {
			c.reportError(err)
		}
	}
	c.mu.Unlock()
}

// closeLiveChild retires one child's runtime when the live index holds it. The
// liveness bit clears only once the driver confirms the close, so a failed
// teardown leaves the child claimable by a later stop or send.
func (c *Controller) closeLiveChild(childID string) error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), acpStopBudget)
	defer cancel()
	c.mu.Lock()
	// A recorded liveness bit or a failed close means a handle may still own an
	// unreaped process: close it even when the transport already ended. The
	// driver probe covers a child bound by a resume the controller has not
	// marked live yet.
	needsClose := c.live[childID] || c.closeFailed[childID]
	if !needsClose {
		needsClose = c.childLiveLocked(childID)
	}
	if !needsClose {
		// The harness exited on its own: clear stale bookkeeping so a later
		// stop or shutdown does not reselect a child that is already gone.
		delete(c.live, childID)
		delete(c.closeFailed, childID)
	}
	c.mu.Unlock()
	if !needsClose {
		return nil
	}
	if err := c.driver.Close(ctx, childID); err != nil {
		c.reportError(err)
		c.mu.Lock()
		c.closeFailed[childID] = true
		c.mu.Unlock()
		return err
	}
	c.mu.Lock()
	delete(c.live, childID)
	delete(c.closeFailed, childID)
	c.mu.Unlock()
	return nil
}

// retireSpentChild closes a spent follow-up child once across the stop paths.
// A stop or shutdown in flight owns the teardown, so this path stays out of
// the way rather than racing the close it would duplicate.
func (c *Controller) retireSpentChild(childID string, generation uint64) {
	if generation < delegateFollowupLimit {
		return
	}
	c.mu.Lock()
	owned := c.shuttingDown || c.stopping[childID] != nil || c.pendingStopSeqLocked(childID) != 0
	c.mu.Unlock()
	if owned {
		return
	}
	_ = c.closeLiveChild(childID)
}

// ShutdownChildren closes every child this controller still lists. Each open
// run settles as interrupted and its resumability closes, so a shutdown leaves
// nothing to resume and no run without an outcome. A stranded pending stop is
// completed too, so the journal is not left with a pending sequence. A close
// that cannot confirm the harness exited keeps the child retryable instead of
// claiming it unreachable; a repeat shutdown closes what that attempt left.
func (c *Controller) ShutdownChildren(_ context.Context) {
	c.mu.Lock()
	c.shuttingDown = true
	order := make([]string, 0, len(c.order))
	for _, childID := range c.order {
		if aggregate := c.state[childID]; aggregate != nil && (aggregate.Resumable || c.pendingStopSeqLocked(childID) != 0 || c.live[childID] || c.closeFailed[childID]) {
			order = append(order, childID)
		}
	}
	queued := slices.Collect(maps.Values(c.stopping))
	c.mu.Unlock()
	for _, plan := range queued {
		<-plan.done
	}
	for _, childID := range order {
		c.stopForShutdown(childID)
	}
}

// stopForShutdown closes one child without a caller waiting on it. A queued
// stop for the same child already owns the close.
func (c *Controller) stopForShutdown(childID string) {
	c.mu.Lock()
	if _, inFlight := c.stopping[childID]; inFlight {
		c.mu.Unlock()
		return
	}
	child := c.children[childID]
	if child == nil {
		c.mu.Unlock()
		return
	}
	var rec *runRecord
	if r := child.runs[child.generation]; r != nil && !r.settled {
		r.stopping = true
		rec = r
	}
	requestSeq := c.pendingStopSeqLocked(childID)
	c.mu.Unlock()
	if rec != nil {
		c.cancelAndSettleRun(rec, delegatestore.OutcomeCancelled, interruptedReason, delegatestore.ReasonStoppedByParent, true, false)
	}
	if err := c.closeStoppedChild(childID, requestSeq); err != nil {
		c.reportError(err)
	}
}

// settleStoppedRunLocked commits one open run's settlement and its delivery
// acknowledgement. A stopped last generation closes the child's resumability in
// the same batch. The caller holds the mutex.
func (c *Controller) settleStoppedRunLocked(childID string, generation uint64, status delegatestore.OutcomeStatus, reason, closeReason, text string, truncated bool) error {
	finished, ack := stoppedRunEvents(childID, generation, status, reason, c.now())
	if text != "" {
		// The captured report replaces the synthetic stop packet.
		packet, _, _ := terminalFor(Ending{Status: OutcomeCancelled, Reason: reason, Text: text, Truncated: truncated}, c.now())
		finished.RunFinished.Packet = &packet
	}
	events := []delegatestore.Event{finished}
	if generation >= delegateFollowupLimit {
		if aggregate := c.state[childID]; aggregate != nil && aggregate.Resumable {
			events = append(events, delegatestore.Event{
				Kind:               delegatestore.EventDelegateResumabilityClosed,
				DelegateID:         childID,
				ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: closeReason},
			})
		}
	}
	return c.appendLocked(append(events, ack)...)
}

// stoppedRunEvents builds the settlement pair a parent-requested stop commits:
// the run's finish with its terminal packet and the acknowledgement of that
// delivery, so the stop leaves no pending delivery behind.
func stoppedRunEvents(childID string, generation uint64, status delegatestore.OutcomeStatus, reason string, now time.Time) (delegatestore.Event, delegatestore.Event) {
	deliveryID := runDeliveryID(childID, generation)
	message, _ := json.Marshal(stopPacketReason)
	finished := delegatestore.Event{
		Kind:       delegatestore.EventDelegateRunFinished,
		DelegateID: childID,
		TS:         now,
		RunFinished: &delegatestore.RunFinished{
			Generation:  generation,
			Outcome:     delegatestore.Outcome{Status: status, Reason: reason, EndedAt: now},
			Disposition: delegatestore.DispositionTerminalError,
			DeliveryID:  deliveryID,
			Packet:      &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: message},
		},
	}
	ack := delegatestore.Event{
		Kind:                 delegatestore.EventDelegateDeliveryAcknowledged,
		DelegateID:           childID,
		TS:                   now,
		DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{DeliveryID: deliveryID},
	}
	return finished, ack
}

// shuttingDownRefusal is the typed refusal every delegation verb answers once
// the parent session began its shutdown.
func shuttingDownRefusal() error {
	return &RefusalError{Code: RefusalShuttingDown, Message: "the parent session is shutting down"}
}

// stopPendingRefusal is the typed refusal a verb answers while a permanent stop
// of the same child is still executing in memory.
func stopPendingRefusal(childID string) error {
	return &RefusalError{Code: RefusalChildClosed, Message: "child " + strconv.Quote(childID) + " is being stopped"}
}

// stopDigest is the canonical identity of a stop request's parameters. It
// excludes the request id, so a retry replays the answer it first earned.
func stopDigest(req StopRequest) string {
	return jsonDigest(struct {
		ChildID  string `json:"child_id"`
		AfterRun string `json:"after_run"`
	}{ChildID: req.ChildID, AfterRun: req.AfterRun})
}

// unknownChild is the typed refusal for a delegate id this journal never held.
func unknownChild(childID string) error {
	return &RefusalError{Code: "unknown_child", Message: "no delegated child " + strconv.Quote(childID) + " in this delegate journal"}
}
