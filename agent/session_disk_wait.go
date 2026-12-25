package agent

import "sync"

// A disk that refuses a write may take it later. The session keeps what the
// disk refused and tries again with backoff, for as long as it is open. One
// chain of retries (waitForDisk) serves every refusal: the stop of a session
// whose transcript cannot record what it shows (session_fail_closed.go), a
// client-mutation generation only memory holds (mutateSettled), and accepted
// input whose claim or entry was refused.

// diskWait is a session's chain of retries of a disk that refused a write.
type diskWait struct {
	// mu guards the fields below and is a leaf: a refusal is found with any of
	// the session's other locks held.
	mu    sync.Mutex
	retry backoffTimer
	// inputRefusals counts the claimed messages the transcript refused since it
	// last synced an entry.
	inputRefusals int
}

// waitForDisk arms the next retry unless one is armed already. The delay
// doubles from retry to retry until the transcript syncs an entry.
func (s *Session) waitForDisk() {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	if s.disk.retry.active {
		return
	}
	delay, generation := s.disk.retry.arm()
	s.disk.retry.settle(true, delay, jobNotificationRetryMaxDelay)
	s.sclock().AfterFunc(delay, func() {
		s.disk.mu.Lock()
		s.disk.retry.fire(generation)
		s.disk.mu.Unlock()
		if s.retryDisk() {
			s.waitForDisk()
		}
	})
}

// retryDisk gives the disk what it refused and, once it takes that, wakes the
// input that waited for it. It reports whether another retry is owed: not while
// the session closes, since Close records what is still owed.
func (s *Session) retryDisk() (again bool) {
	s.mu.Lock()
	if s.closingOrClosedLocked() || s.transcript == nil {
		s.mu.Unlock()
		return false
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	defer s.sendersWG.Done()
	stopped := s.failedClosedRefusal() != nil
	// A stopped turn that is still unwinding does not know yet which completion
	// it will owe.
	if stopped && s.inputsInFlight.Load() > 0 {
		return true
	}
	if s.clientMutations != nil && s.clientMutations.saveUnsaved() != nil {
		return true
	}
	completed := false
	if stopped {
		var err error
		if completed, err = s.repairStoppedTranscript(); err != nil {
			return true
		}
	}
	// Every wake sent before was spent on a refusal.
	s.wakeRunnableClientMutationStartAfterFence()
	s.wakeForPendingQueuedInput()
	s.wakeForPendingSteering()
	if s.peekNotifications() > 0 || s.pendingRootDelegateAttention() {
		s.notify()
	}
	if completed {
		s.settleGoalAfterStop()
	}
	return false
}

// transcriptRefusedInput notes that the transcript did not take the entry of a
// claimed message, which goes back where it was claimed from. The first refusal
// may be over by the time the message is claimed again; from the second on it
// waits for the disk.
func (s *Session) transcriptRefusedInput() {
	s.disk.mu.Lock()
	s.disk.inputRefusals++
	wait := s.disk.inputRefusals > 1
	s.disk.mu.Unlock()
	if wait {
		s.waitForDisk()
	}
}

// inputWaitsForDisk reports whether accepted input stays unclaimed until the
// next retry of the disk. The serve loop looks for such input after every
// message, wake or not, so without this it would claim a refused one at once
// and for ever.
func (s *Session) inputWaitsForDisk() bool {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	return s.disk.inputRefusals > 1 && s.disk.retry.active
}

// diskTookEntry ends the backoff of a disk that synced a transcript entry.
func (s *Session) diskTookEntry() {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	s.disk.inputRefusals = 0
	s.disk.retry.settle(false, 0, 0)
}
