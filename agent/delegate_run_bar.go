package agent

import (
	"errors"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// delegateRunBar keeps automatic drives from starting a delegate whose run
// failed. The next run that launches ends it; a start that fails before its
// launch does not. One that only the disk caused also ends by itself, once the
// disk takes entries again, and any other with the next news queued for the
// delegate. A restart forgets every bar. It outlives the failed run's runtime,
// which an idle release may take away at any time.
type delegateRunBar struct {
	byDisk bool
	// ended is set once the bar no longer stands, for the runtime it gates.
	ended atomic.Bool
}

// stoppedByDisk reports whether err ended a run because the disk refused the
// session's records. Of joined errors the first is what ended the run.
func stoppedByDisk(err error) bool {
	for err != nil {
		switch link := err.(type) { //nolint:errorlint // the loop unwraps link by link, because errors.As would search every joined error
		case llm.Error:
			return false
		case refusedEntryError:
			return true
		case syscall.Errno:
			return link == syscall.ENOSPC || link == syscall.EDQUOT
		case interface{ Unwrap() error }:
			err = link.Unwrap()
		case interface{ Unwrap() []error }:
			err = link.Unwrap()[0]
		default:
			return errors.Is(err, transcript.ErrWriterPoisoned)
		}
	}
	return false
}

// barDelegateRuns bars delegateID's automatic runs and returns the bar.
func (c *delegateTreeController) barDelegateRuns(delegateID string, byDisk bool) *delegateRunBar {
	bar := &delegateRunBar{byDisk: byDisk}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runBars == nil {
		c.runBars = make(map[string]*delegateRunBar)
	}
	if replaced := c.runBars[delegateID]; replaced != nil {
		replaced.ended.Store(true)
	}
	c.runBars[delegateID] = bar
	return bar
}

// delegateRunBar is the bar standing for delegateID, or nil.
func (c *delegateTreeController) delegateRunBar(delegateID string) *delegateRunBar {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.runBars[delegateID]
}

// delegateAwaitsDisk reports whether delegateID is barred until the disk takes
// its records again.
func (c *delegateTreeController) delegateAwaitsDisk(delegateID string) bool {
	bar := c.delegateRunBar(delegateID)
	return bar != nil && bar.byDisk
}

// liftDelegateRunBar ends bar, unless it no longer stands.
func (c *delegateTreeController) liftDelegateRunBar(delegateID string, bar *delegateRunBar) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if bar != nil && c.runBars[delegateID] == bar {
		bar.ended.Store(true)
		delete(c.runBars, delegateID)
	}
}

// newlyOwedLocked is the delegates that events queue news for which they do not
// owe themselves yet. The caller holds c.mu and has not applied events.
func (c *delegateTreeController) newlyOwedLocked(events []delegatestore.Event) (delegateIDs []string) {
	for _, event := range events {
		aggregate := c.durable[event.DelegateID]
		if event.AttentionQueued != nil && aggregate != nil && !slices.ContainsFunc(aggregate.PendingAttention, func(row delegatestore.PendingAttention) bool {
			return row.AttentionID == event.AttentionQueued.AttentionID
		}) {
			delegateIDs = append(delegateIDs, event.DelegateID)
		}
	}
	return delegateIDs
}

// resumeForNewsLocked ends the bar of a delegate that news was just queued for:
// a new reason to run, which starts it once. Nothing runs on a full disk, so
// the disk's bar stays.
func (c *delegateTreeController) resumeForNewsLocked(delegateID string) {
	if bar := c.runBars[delegateID]; bar != nil && !bar.byDisk {
		bar.ended.Store(true)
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

// fatalRunGatedLocked reports whether a's failed run keeps automatic drives off
// it. The runtime of a stable delegate is gated for as long as the delegate is
// barred. The caller holds a.mu.
func (a *subagent) fatalRunGatedLocked() bool {
	return a.fatalRunGated && !a.runBar.lifted()
}

// lifted reports whether bar no longer stands. A run that has no bar, or none
// yet, gates its runtime by itself.
func (bar *delegateRunBar) lifted() bool {
	return bar != nil && bar.ended.Load()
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
		if bar.lifted() {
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
			// takes records. The next run restores the delegate, if nothing
			// restored it already.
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

// reportFailedNotificationTurn gives s, the owner of the delegate sub, the
// failure of a notification turn as a failed run's report. The turn has no
// generation that would settle one. A report the disk refuses is tried again
// under the same identity. A closing owner cut the turn short itself.
func (s *Session) reportFailedNotificationTurn(sub *subagent, failure error) {
	s.mu.Lock()
	closing := s.closingOrClosedLocked()
	s.mu.Unlock()
	if closing {
		return
	}
	name := ""
	if sub.stableDescriptor != nil {
		name = sub.stableDescriptor.Name
	}
	content, err := delegateNotificationContent(delegateDeliveryPlan{
		delegateID: sub.sess.owningDelegateID,
		name:       name,
		packet:     *sub.buildDelegateFinish("", failure).packet,
	})
	if err != nil {
		s.emit(warningDataFromError("report failed notification turn", err))
		return
	}
	s.deliverFailedNotificationTurn("notification-turn:"+sub.sess.owningDelegateID+":"+newQueueEntryID(), content, jobNotificationRetryInitialDelay)
}

func (s *Session) deliverFailedNotificationTurn(attentionID, content string, retryDelay time.Duration) {
	_, err := s.appendDelegateNotificationDurably(attentionID, content)
	if err == nil {
		// A refused arm retries by itself.
		if err := s.armDelegateAttention(attentionID); err != nil {
			s.emit(warningDataFromError("wake for failed notification turn", err))
		}
		return
	}
	s.sclock().AfterFunc(retryDelay, func() {
		s.mu.Lock()
		if s.closingOrClosedLocked() {
			s.mu.Unlock()
			return
		}
		s.sendersWG.Add(1)
		s.mu.Unlock()
		defer s.sendersWG.Done()
		s.deliverFailedNotificationTurn(attentionID, content, min(retryDelay*2, jobNotificationRetryMaxDelay))
	})
}
