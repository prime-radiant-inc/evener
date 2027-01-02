package agent

import "errors"

// Mutations and matched sends share the enqueue fence with subtree stop. A
// send fills in its cursor when persistence chooses the exact pending head.
func (jm *jobManager) admitWatchProducer(cfg *watchConfig) (*delegateWatchReceipt, error) {
	if !cfg.boundToDelegateRun() {
		return nil, nil
	}
	jm.mu.Lock()
	c, _ := jm.watchTree.(*delegateTreeController)
	jm.mu.Unlock()
	if c == nil {
		return nil, errDelegateStaleLease
	}
	return c.BeginWatchEnqueue(cfg.sourceDelegateID, cfg.sourceGeneration, cfg.receiverDelegateID, "", 0, false)
}

// A clear losing to finish rechecks the original lease. If the run closed,
// its detached frames belong to handoff, never to this clear or a successor.
func (jm *jobManager) admitWatchClear(cfg *watchConfig) (*delegateWatchReceipt, error) {
	for {
		receipt, err := jm.admitWatchProducer(cfg)
		if seal, ok := errors.AsType[delegateFinalizingError](err); ok {
			<-seal.released
			continue
		}
		if errors.Is(err, errDelegateStaleLease) {
			return nil, nil
		}
		return receipt, err
	}
}

func (c *delegateTreeController) releaseWatchEnqueueLocked(receipt *delegateWatchReceipt) {
	delete(c.watchEnqueues, receipt.token)
	if c.stop != nil {
		delete(c.stop.watchEnqueues, receipt.token)
	}
	if receipt.enqueued != nil {
		close(receipt.enqueued)
		receipt.enqueued = nil
	}
}

// The caller holds c.mu through the subsequent finish decision. Removing the
// seal on return leaves failed or suppressed finishes open for new producers.
func (c *delegateTreeController) drainWatchProducersLocked(lease delegateLease) {
	_, live, err := c.exactLeaseLocked(lease)
	for err == nil && live.binding.watchSeal != nil {
		released := live.binding.watchSeal
		c.mu.Unlock()
		<-released
		c.mu.Lock()
		_, live, err = c.exactLeaseLocked(lease)
	}
	if err != nil {
		return
	}
	binding := live.binding
	var pending []<-chan struct{}
	for _, receipt := range c.watchEnqueues {
		if receipt.sourceDelegateID == lease.delegateID && receipt.sourceGeneration == lease.generation {
			if receipt.enqueued == nil {
				receipt.enqueued = make(chan struct{})
			}
			pending = append(pending, receipt.enqueued)
		}
	}
	if len(pending) == 0 {
		return
	}
	binding.watchSeal = make(chan struct{})
	c.mu.Unlock()
	for _, done := range pending {
		<-done
	}
	c.mu.Lock()
	close(binding.watchSeal)
	binding.watchSeal = nil
}
