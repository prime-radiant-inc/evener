package agent

import (
	"errors"
	"os"
	"path/filepath"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// A successor waits for the source journal handoff, never for the receiver.
// The controller retains the journal identity even if the source runtime exits.
type delegateWatchRunEnd struct {
	lease    delegateLease
	source   *jobManager
	released chan struct{}
}

func (c *delegateTreeController) handingOffWatchesLocked(id string) bool {
	end := c.watchRunEnds[id]
	return end != nil && end.released != nil
}

func (c *delegateTreeController) reserveWatchRunEndLocked(lease delegateLease) func() {
	id := lease.delegateID
	agg := c.durable[id]
	if agg == nil || agg.Generation != lease.generation || agg.CurrentRunOpen || c.handingOffWatchesLocked(id) {
		return nil
	}
	end := &delegateWatchRunEnd{lease: lease, released: make(chan struct{})}
	if live := c.live[id]; live != nil && live.runtime != nil {
		end.source = live.runtime.jobManager
	}
	c.watchRunEnds[id] = end
	c.evidenceVersion++
	return func() { c.finishWatchRun(end) }
}

// WithStore pins the writer across close and reopen. A resident manager also
// serializes this callback with live watch mutations; a cold journal needs no
// runtime and a missing journal has no watch to end.
func (c *delegateTreeController) withDelegateWatchSource(id string, use func(*jobManager) error) error {
	c.mu.Lock()
	agg := c.durable[id]
	if agg == nil {
		c.mu.Unlock()
		return errDelegateNotControllable
	}
	sessionID := agg.Descriptor.ChildSessionID
	var resident *jobManager
	if live := c.live[id]; live != nil && live.runtime != nil {
		resident = live.runtime.jobManager
	} else if end := c.watchRunEnds[id]; end != nil {
		resident = end.source
	}
	c.mu.Unlock()
	path := filepath.Join(jobsDir(c.stateDir, sessionID), "jobs.jsonl")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if resident != nil {
		defer resident.beginWatchPersistence()()
	}
	return jobstore.WithStore(path, func(store *jobstore.Store) error {
		if resident != nil && resident.store == store {
			return use(resident)
		}
		return use(&jobManager{
			sessionID: sessionID, store: store, now: c.now, watchTree: c,
			appendEvent: store.Append, appendEvents: store.AppendBatch,
		})
	})
}

func (c *delegateTreeController) finishWatchRun(end *delegateWatchRunEnd) {
	id := end.lease.delegateID
	err := c.withDelegateWatchSource(id, func(jm *jobManager) error {
		watches, err := jm.store.LoadWatches()
		if err != nil {
			return err
		}
		clears := watchClearEventsForRecords(watches, jm.now(), "auto_removed_terminal", func(w *jobstore.WatchRecord) bool {
			return w.StableReceiver && w.SourceDelegateID == id && w.SourceDelegateGeneration == end.lease.generation &&
				w.OwnerSessionID == jm.sessionID && w.VisibleSessionID == jm.sessionID
		})
		if err := jm.appendWatchRegistryEvents(clears); err != nil {
			return err
		}
		jm.mu.Lock()
		defer jm.mu.Unlock()
		for _, clear := range clears {
			for key, cfg := range jm.watches.All() {
				if cfg.watchID == clear.WatchID && cfg.generation == clear.Watch.Generation {
					jm.detachWatchConfigSnapshotLocked(watchConfigTerminalSnapshot{key: key, cfg: cfg, endReason: clear.Watch.EndReason})
					if len(cfg.pending) != 0 {
						jm.rememberDetachedPendingLocked(cfg)
					}
				}
			}
		}
		return nil
	})
	c.mu.Lock()
	if err == nil {
		close(end.released)
		delete(c.watchRunEnds, id)
		c.evidenceVersion++
	}
	root := c.rootRuntime
	wake := err != nil || len(c.durable[id].PendingAttention) != 0
	c.mu.Unlock()
	c.retirementChanged()
	if wake && root != nil {
		root.notify()
	}
}
