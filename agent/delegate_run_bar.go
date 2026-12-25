package agent

import (
	"errors"
	"syscall"
	"time"

	"primeradiant.com/evener/agent/transcript"
)

// delegateRunBar keeps automatic drives from starting a delegate whose run
// failed. An explicit start ends it (commitStart). One that only the disk caused
// also ends by itself, once the disk takes entries again. A restart forgets
// every bar. It outlives the failed run's runtime, which an idle release may
// take away at any time.
type delegateRunBar struct {
	byDisk bool
}

// stoppedByDisk reports whether err ended a run only because the disk refused
// the session's records. A run the provider ended is over, whatever the disk
// refused besides.
func stoppedByDisk(err error) bool {
	if err == nil || isProviderTerminalError(err) {
		return false
	}
	_, refused := errors.AsType[refusedEntryError](err)
	return refused ||
		errors.Is(err, transcript.ErrWriterPoisoned) ||
		errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// barDelegateRuns bars delegateID's automatic runs and returns the bar.
func (c *delegateTreeController) barDelegateRuns(delegateID string, byDisk bool) *delegateRunBar {
	bar := &delegateRunBar{byDisk: byDisk}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runBars == nil {
		c.runBars = make(map[string]*delegateRunBar)
	}
	c.runBars[delegateID] = bar
	return bar
}

// delegateRunsBarred reports whether bar still bars delegateID, or any bar does
// when bar is nil.
func (c *delegateTreeController) delegateRunsBarred(delegateID string, bar *delegateRunBar) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	standing := c.runBars[delegateID]
	return standing != nil && (bar == nil || bar == standing)
}

// delegateAwaitsDisk reports whether delegateID is barred until the disk takes
// its records again.
func (c *delegateTreeController) delegateAwaitsDisk(delegateID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	bar := c.runBars[delegateID]
	return bar != nil && bar.byDisk
}

// liftDelegateRunBar ends bar, unless a start or a later failure replaced it.
func (c *delegateTreeController) liftDelegateRunBar(delegateID string, bar *delegateRunBar) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runBars[delegateID] == bar {
		delete(c.runBars, delegateID)
	}
}

// runBarLocked is the bar that keeps delegateID's owed attention from being
// presented, or nil. Attention a closed ancestor fences off goes to the root,
// which no bar prevents. The caller holds c.mu.
func (c *delegateTreeController) runBarLocked(delegateID string) *delegateRunBar {
	bar := c.runBars[delegateID]
	if bar == nil || c.durable[delegateID] == nil {
		return nil
	}
	if _, closedAncestorID := c.attentionWakeAncestorGateLocked(delegateID); closedAncestorID != "" {
		return nil
	}
	return bar
}

// diskRunRetryMaxDelay bounds the wait before a delegate whose runs the disk
// keeps cutting short runs once more. Each such run asks the model and reports
// to the parent, so a disk with room for little must not start one often.
const diskRunRetryMaxDelay = time.Minute

// awaitDisk lifts bar once the disk takes a's records again, and drives what a
// is owed. Any other end of the bar ends the wait.
func (a *subagent) awaitDisk(bar *delegateRunBar, delay time.Duration) {
	c, delegateID := a.sess.delegateController, a.sess.owningDelegateID
	a.sess.sclock().AfterFunc(delay, func() {
		if !c.delegateRunsBarred(delegateID, bar) {
			return
		}
		a.sess.mu.Lock()
		released := a.sess.closingOrClosedLocked()
		if !released {
			a.sess.sendersWG.Add(1)
		}
		a.sess.mu.Unlock()
		if released {
			// A release under capacity pressure saved the metadata, so the disk
			// takes records. The next run restores the delegate.
			c.liftDelegateRunBar(delegateID, bar)
			c.retryDelegateAttentionLater()
			return
		}
		defer a.sess.sendersWG.Done()
		if !a.liftRunBar(bar) {
			a.awaitDisk(bar, min(delay*2, jobNotificationRetryMaxDelay))
			return
		}
		if c.owesDelegateAttention(delegateID) {
			c.retryDelegateAttentionLater()
		}
		if a.sess.nonMutationWorkPending() || a.sess.jobManager != nil && a.sess.jobManager.hasPendingWatchSends() {
			a.sess.notify()
		}
	})
}

// liftRunBar ends bar if the delegate rests and the disk takes its records.
func (a *subagent) liftRunBar(bar *delegateRunBar) bool {
	a.mu.Lock()
	busy := a.startBlockedLocked()
	a.mu.Unlock()
	if busy {
		return false
	}
	release, err := a.sess.beginRetirementMutation("delegate")
	if err != nil {
		return false
	}
	defer release()
	if a.sess.recordsAfterDiskRefusal() != nil {
		return false
	}
	a.mu.Lock()
	a.fatalRunGated = false
	a.mu.Unlock()
	a.sess.delegateController.liftDelegateRunBar(a.sess.owningDelegateID, bar)
	return true
}

// recordsAfterDiskRefusal makes the session's files take writes again, or
// returns why they do not. Saving the metadata is what needs room on the disk:
// the transcript may owe no entry.
func (s *Session) recordsAfterDiskRefusal() error {
	if err := s.repairTranscriptRecords(); err != nil {
		return err
	}
	return s.autoSaveMeta()
}

func (s *Session) repairTranscriptRecords() error {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	if writer := s.attachedTranscript(); writer.Poisoned() {
		if _, _, err := s.reopenAttentionTranscriptDurably(writer, s.TranscriptPath(), s.id); err != nil {
			return err
		}
	}
	if err := s.recordOwedResultsLocked(); err != nil {
		return err
	}
	return s.attachedTranscript().EstablishDurability()
}
