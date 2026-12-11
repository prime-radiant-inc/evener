package acpdelegate

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// noResumeReason is the closure a recovered run carries when its harness
// cannot resume the vendor session the previous worker left behind.
const noResumeReason = "no_resume"

// restartPacket is the terminal packet a run recovered from a worker restart
// carries: the worker that admitted it never saw its ending.
var restartPacket = json.RawMessage(`"the worker restarted before the run settled"`)

// Reconcile repairs every child this journal holds after a worker start. It
// runs for a history-only root too, whose children's archives still need their
// owner restored before a follow-up can reach them.
func (c *Controller) Reconcile(ctx context.Context) {
	c.mu.Lock()
	order := slices.Clone(c.order)
	c.mu.Unlock()
	for _, childID := range order {
		c.reconcileChild(ctx, childID)
	}
}

// reconcileChild re-opens one child's archive through the driver and settles a
// run its previous worker left open. Every repaired child then finishes the
// stop fence a dead worker stranded and closes resumability the harness cannot
// use.
func (c *Controller) reconcileChild(ctx context.Context, childID string) {
	c.mu.Lock()
	child := c.children[childID]
	if child == nil || c.closed {
		c.mu.Unlock()
		return
	}
	generation := child.generation
	input := c.childInputLocked(childID, generation)
	rec := child.runs[generation]
	openRun := rec != nil && !rec.settled
	c.mu.Unlock()

	canResume, err := c.driver.ReconcileChild(ctx, input, openRun)
	if err != nil {
		c.reportError(fmt.Errorf("acpdelegate: reconcile child %s: %w", childID, err))
		return
	}
	if openRun {
		c.mu.Lock()
		rec = c.runs[runReceipt(childID, generation)]
		if rec != nil && !rec.settled {
			finished, ack := stoppedRunEvents(childID, generation, delegatestore.OutcomeFailed, "unavailable", c.now())
			finished.RunFinished.Packet = &delegatestore.TerminalPacket{Kind: delegatestore.PacketTerminalError, Message: restartPacket}
			if err := c.appendLocked(finished, ack); err != nil {
				c.reportError(err)
			}
		}
		c.mu.Unlock()
	}
	c.completeStrandedStop(childID)
	c.closeUnresumable(childID, canResume)
}

// closeUnresumable closes a reconciled child's resumability when its harness
// cannot resume the archived vendor session, unless a completed stop fence
// already closed it.
func (c *Controller) closeUnresumable(childID string, canResume bool) {
	if canResume {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.closeResumabilityLocked(childID, noResumeReason); err != nil {
		c.reportError(err)
	}
}

// completeStrandedStop finishes a permanent stop a previous worker journaled
// but never completed: the run already settled and no delivery is pending, so
// the repair closes resumability and completes the fence the dead worker owed.
// Without it the journal's one-pending-stop invariant refuses every later stop
// of the session.
func (c *Controller) completeStrandedStop(childID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.state[childID]
	if aggregate == nil || aggregate.PendingStopSeq == 0 || aggregate.CurrentRunOpen {
		return
	}
	if len(aggregate.PendingDeliveries) > 0 {
		return
	}
	requestSeq := aggregate.PendingStopSeq
	events := make([]delegatestore.Event, 0, 2)
	if aggregate.Resumable {
		events = append(events, delegatestore.Event{
			Kind:               delegatestore.EventDelegateResumabilityClosed,
			DelegateID:         childID,
			TS:                 c.now(),
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: delegatestore.ReasonStoppedByParent},
		})
	}
	events = append(events, delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		DelegateID:           childID,
		TS:                   c.now(),
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: requestSeq},
	})
	if err := c.appendLocked(events...); err != nil {
		c.reportError(err)
	}
}
