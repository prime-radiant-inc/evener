package agent

import "sync"

// A disk that refuses a write may take it later. The session keeps what the
// disk refused and tries again with backoff, for as long as it is open. One
// chain of retries (waitForDisk) serves every refusal: the stop of a session
// whose transcript cannot record what it shows (session_fail_closed.go), a
// client-mutation generation only memory holds (mutateSettled), accepted input,
// steers among it, whose claim or entry was refused, and a message that ended
// without a record (recordOwedClientInput).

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
// doubles from retry to retry until the transcript syncs an entry
// (diskTookEntry).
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
// the session closes, since Close makes the last attempt.
func (s *Session) retryDisk() (again bool) {
	s.mu.Lock()
	if s.closingOrClosedLocked() || s.transcript == nil && s.missingTranscript == nil {
		s.mu.Unlock()
		return false
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	defer s.sendersWG.Done()
	stopped := s.failedClosedRefusal() != nil
	// A stopped turn that is still unwinding does not know yet what it will owe.
	if stopped && s.inputsInFlight.Load() > 0 {
		return true
	}
	if s.clientMutations != nil && s.clientMutations.saveUnsaved() != nil {
		return true
	}
	goalDue := false
	if stopped {
		var err error
		if goalDue, err = s.repairStoppedTranscript(); err != nil {
			return true
		}
	}
	// Every wake sent before was spent on a refusal. The steers are free first:
	// they go before what was accepted after them.
	if s.steeringWaitsForDiskNow() {
		s.unparkSteering()
	}
	s.wakeRunnableClientMutationStartAfterFence()
	s.wakeForPendingQueuedInput()
	s.wakeForPendingSteering()
	if s.nonMutationWorkPending() {
		s.notify()
	}
	if goalDue {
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
// and for ever. A message that is still owed its record holds the input behind
// it the same way, so it keeps its place.
func (s *Session) inputWaitsForDisk() bool {
	owed := s.owesClientInput()
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	return (owed || s.disk.inputRefusals > 1) && s.disk.retry.active
}

// diskTookEntry ends the backoff of a disk that synced a transcript entry. The
// completion of a turn does not count: it is small, so a disk can have room for
// it and none for the message that the turn could not record.
func (s *Session) diskTookEntry() {
	s.disk.mu.Lock()
	defer s.disk.mu.Unlock()
	s.disk.inputRefusals = 0
	s.disk.retry.settle(false, 0, 0)
}
