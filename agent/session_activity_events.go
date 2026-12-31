package agent

import (
	"context"
	"maps"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

// Activity invalidations travel through the existing bridge without becoming
// model-facing watch observations. Publication happens outside domain locks.
func (s *Session) emitSessionActivityChanged(owner string, resource appwire.SessionActivityResource) {
	s.emitSessionActivityChangedBounded(delivery.NoBound{}, owner, resource)
}

// emitSessionActivityChangedBounded is emitSessionActivityChanged on the bound
// of the caller whose event caused the change; see publishWatchActivityContext.
// It reports whether the invalidation reached the stream, so a bounded caller
// that lost it can keep the receiver pending for the next ordinary flush.
func (s *Session) emitSessionActivityChangedBounded(ctx context.Context, owner string, resource appwire.SessionActivityResource) bool {
	if s == nil || owner == "" {
		return true
	}
	targets := []string{owner}
	if controller := s.delegateController; controller != nil {
		controller.mu.Lock()
		targets = controller.sessionAncestryLocked(owner)
		controller.mu.Unlock()
	} else if s.cfg.ToolsOnlyTreeRootID != "" && s.cfg.ToolsOnlyTreeRootID != owner {
		targets = append(targets, s.cfg.ToolsOnlyTreeRootID)
	}
	if !delivery.SuppliedCallerBound(ctx) {
		s.publishSessionActivityChanged(owner, targets, resource)
		return true
	}
	return s.publishSessionActivityChangedContext(ctx, owner, targets, resource)
}

// publishSessionActivityChanged invalidates owner's activity on each target
// thread; targets is owner's sessionAncestryLocked chain, which a caller that
// already holds it passes in rather than walking the tree again.
func (s *Session) publishSessionActivityChanged(owner string, targets []string, resource appwire.SessionActivityResource) {
	s.publishSessionActivityChangedContext(context.Background(), owner, targets, resource)
}

// sendActivityInvalidation publishes one target's invalidation and reports
// whether it reached the stream. An unmarked context keeps the session's own
// publication path exactly as sendEventOnContext has it.
func (s *Session) sendActivityInvalidation(ctx context.Context, data events.EventData) bool {
	if !delivery.SuppliedCallerBound(ctx) {
		ctx = context.Background()
	}
	_, _, delivered := s.sendEventContext(ctx, data, nil)
	return delivered
}

// publishSessionActivityChangedContext is publishSessionActivityChanged on a
// caller's bound. The invalidation is part of the announcement a close drain's
// pass publishes, so it must release on that pass's bound rather than the full
// close budget: a nested pass that parks here still holds the pass open, and the
// budget it spends is the one that removes the remaining collectible lanes.
//
// Only a caller that has a bound passes one. Every other caller reaches this
// through publishSessionActivityChanged, which supplies context.Background and
// so keeps today's behavior exactly: the session's published close budget, when
// there is one, and no caller deadline otherwise.
// It reports whether EVERY target's invalidation reached the stream. A bounded
// caller that lost one keeps the receiver pending: a flush that dropped an
// invalidation and forgot it left an open Watches view stale until a manual
// refresh, because the receiver set is cleared before the sends.
func (s *Session) publishSessionActivityChangedContext(ctx context.Context, owner string, targets []string, resource appwire.SessionActivityResource) bool {
	if s == nil || owner == "" {
		return true
	}
	rootID := s.ID()
	if s.delegateController != nil {
		rootID = s.delegateController.rootSessionID
	} else if s.cfg.ToolsOnlyTreeRootID != "" {
		rootID = s.cfg.ToolsOnlyTreeRootID
	}
	sessionActivityIndexes.Lock()
	index := sessionActivityIndexes.entries[s.stateDir+"\x00"+rootID]
	if index != nil {
		index.revision.Add(1)
	}
	sessionActivityIndexes.Unlock()
	delivered := true
	for _, target := range targets {
		if !s.sendActivityInvalidation(ctx, events.SessionActivityChangedData{ThreadID: target, Ref: bucketref.RefFor("", target), SessionID: owner, Resources: []appwire.SessionActivityResource{appwire.SessionActivityResourceSummary, resource}}) {
			delivered = false
		}
	}
	return delivered
}

// sessionAncestryLocked is sessionID followed by each session above it in the
// tree's logical ownership, nearest first, ending at the root: the sessions
// whose subtree holds sessionID.
func (c *delegateTreeController) sessionAncestryLocked(sessionID string) []string {
	chain := []string{sessionID}
	seen := map[string]bool{sessionID: true}
	for current := sessionID; current != c.rootSessionID; {
		row := c.durable[c.delegateOwnerOfSessionLocked(current)]
		if row == nil {
			break
		}
		current = activityquery.DelegateOwner(c.durable, row)
		if current == "" || seen[current] {
			break
		}
		seen[current] = true
		chain = append(chain, current)
	}
	return chain
}

func (s *Session) emitWatchActivity(ctx context.Context, receiver string) bool {
	return s.emitSessionActivityChangedBounded(ctx, receiver, appwire.SessionActivityResourceWatches)
}

func (jm *jobManager) noteWatchActivity(receiver string) {
	if receiver == "" {
		receiver = jm.sessionID
	}
	jm.watchActivityMu.Lock()
	if jm.watchActivityReceivers == nil {
		jm.watchActivityReceivers = make(map[string]struct{})
	}
	jm.watchActivityReceivers[receiver] = struct{}{}
	jm.watchActivityMu.Unlock()
}
func (jm *jobManager) publishWatchActivity() {
	jm.publishWatchActivityContext(delivery.NoBound{})
}

// publishWatchActivityContext flushes the receivers whose watch activity moved,
// on the bound of the caller that caused the move. delivery.NoBound is the
// ordinary path and keeps today's behavior exactly: the session's published
// close budget when there is one, and no caller deadline otherwise.
//
// It exists because the flush is SYNCHRONOUS with the send that triggered it.
// A close drain publishing a lost-result warning can take the last slot in a
// full authoritative stream; the flush that follows then runs on the drain's
// goroutine, and on the ordinary path it waits out the whole close cascade --
// spending the budget the worktree removals need, after the warning itself was
// already correctly bounded. Undelivered invalidations are simply not published;
// the receiver's next ordinary event publishes them, exactly as before.
func (jm *jobManager) publishWatchActivityContext(ctx context.Context) {
	if jm == nil || jm.emitWatchActivity == nil {
		return
	}
	for receiver := range jm.takeWatchActivity() {
		if !jm.emitWatchActivity(ctx, receiver) {
			// The bounded send expired with the receiver's invalidation still
			// in it. Dropping it here is permanent: the set was cleared before
			// the sends, so the next ordinary flush would see nothing pending
			// and an open Watches view would stay stale until a manual
			// refresh. Requeue instead; noteWatchActivity merges with any
			// change recorded while this flush was running.
			jm.noteWatchActivity(receiver)
		}
	}
}

// takeWatchActivity claims the receivers whose watch activity awaits a flush.
func (jm *jobManager) takeWatchActivity() map[string]struct{} {
	jm.watchActivityMu.Lock()
	defer jm.watchActivityMu.Unlock()
	receivers := jm.watchActivityReceivers
	jm.watchActivityReceivers = nil
	return receivers
}

// publishReleasedWatchActivity invalidates the receivers of the watches the
// released runtimes held: only a live runtime proves a watch armed, so its
// release changes what a read says. Call it once the controller no longer names
// the runtimes, with no lock held. s publishes because a released runtime's own
// stream may already be closed.
func (s *Session) publishReleasedWatchActivity(released ...*Session) {
	receivers := make(map[string]struct{})
	for _, runtime := range released {
		if runtime == nil || runtime.jobManager == nil {
			continue
		}
		maps.Copy(receivers, runtime.jobManager.claimReleasedWatchReceivers())
	}
	for receiver := range receivers {
		s.emitSessionActivityChanged(receiver, appwire.SessionActivityResourceWatches)
	}
}

func (jm *jobManager) noteAcceptedWatchEvents(batch []jobstore.Event) {
	for _, event := range batch {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil {
			receiver := ""
			if config := event.Watch.Config; config != nil {
				receiver = config.ReceiverSessionID
			}
			jm.noteWatchActivity(receiver)
		}
	}
}
