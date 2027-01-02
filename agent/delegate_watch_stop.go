package agent

import (
	"slices"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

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
