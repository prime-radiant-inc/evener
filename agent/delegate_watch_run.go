package agent

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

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
