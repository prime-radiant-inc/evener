package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// A served session fails closed when its transcript can no longer record what
// it announces: the transcript could not be created, its writer is poisoned,
// or a COMMUNICATE entry (a message already on its way to the user) or a
// completion entry (a turn's terminal status) was not recorded. Failing closed
// interrupts the running execution, refuses every later input, and shows one
// diagnostic, so history is never missing a message a client was shown and
// nothing accumulates in memory that restart would lose. Any other append that
// is not recorded leaves the session running, with the write's warning. That
// includes a presentational notice: its live event is shown as an ephemeral
// notice, as it always was, and only COMMUNICATE is announced as history
// before it is recorded.
//
// The session itself ends the stop (resumeStoppedSession): it retries its files
// with backoff for as long as it is open, and admits input again once the
// client-mutation store holds that the stopped turn is over, so no restart runs
// it again, and the transcript takes entries and holds the completion that turn
// owes, so every later entry still follows it. Accepted input waits in the
// client-mutation store meanwhile and is woken then. A stopped session runs
// nothing, so it never reports itself busy. Only a transcript that was never
// created is not retried: there is no file to repair, and a restart creates it.
//
// It applies to served sessions only (those a daemon consumes events from),
// decided at the moment of failure: an unserved session keeps
// warn-and-continue.

// ErrTranscriptFailedClosed marks the refusal of a session that failed closed:
// every input after the failure is refused with it.
var ErrTranscriptFailedClosed = errors.New("session stopped: its transcript cannot record what it shows")

// failClosedCause is the Cause.Kind of the one diagnostic a session that
// failed closed emits, so a consumer can tell it from other errors.
const failClosedCause = "transcript_failed_closed"

// failClosedState's stop is lock-free so any path can read or set it,
// including claim decisions made under the client-mutation store's lock.
type failClosedState struct {
	// stop is the stop in force; nil while the session admits input.
	stop atomic.Pointer[failClosedStop]
	// cancelExecution cancels the running execution's context; nil while none
	// runs.
	cancelExecution atomic.Pointer[context.CancelFunc]
	// owedCompletion is the completion entry the stopped turn could not
	// record. attentionMu guards it.
	owedCompletion *schema.Turn
}

// failClosedStop is one stop of the session, from the failure that caused it
// until its transcript records again.
type failClosedStop struct {
	// refusal is what every input gets while the stop is in force.
	refusal error
	// announced is set once the stop's diagnostic is emitted.
	announced atomic.Bool
	// turnCompleted is whether the turn that owed its completion to the stop
	// had completed. attentionMu guards it.
	turnCompleted bool
}

// failClosed stops a served session for cause: the running execution is
// cancelled and every later input is refused until resumeStoppedSession ends
// the stop. The diagnostic is emitted by announceFailClosed at the next point
// that holds no session lock. The first cause of a stop wins; an unserved
// session is left running. It returns the refusal in force, nil for an
// unserved session.
func (s *Session) failClosed(cause error) error {
	if refusal := s.failedClosedRefusal(); refusal != nil {
		return refusal
	}
	if !s.servedByDaemon() {
		return nil
	}
	stop := &failClosedStop{refusal: fmt.Errorf("%w: %w", ErrTranscriptFailedClosed, cause)}
	if s.failedClosed.stop.CompareAndSwap(nil, stop) {
		if cancel := s.failedClosed.cancelExecution.Load(); cancel != nil {
			(*cancel)()
		}
		s.scheduleStoppedSessionResume(0)
	}
	return stop.refusal
}

// scheduleStoppedSessionResume arms the stop's attempt'th retry of the
// transcript. One stop has one chain of retries: each arms the next.
func (s *Session) scheduleStoppedSessionResume(attempt int) {
	delay := backoffDelay(attempt, jobNotificationRetryInitialDelay, jobNotificationRetryMaxDelay)
	s.sclock().AfterFunc(delay, func() {
		if s.resumeStoppedSession() {
			s.scheduleStoppedSessionResume(attempt + 1)
		}
	})
}

// resumeStoppedSession tries to end the stop in force and wakes the work that
// waited for it. It reports whether another attempt is owed: not once the
// session admits input again, and not while it closes, since Close records
// what the stop still owes.
func (s *Session) resumeStoppedSession() (retry bool) {
	s.mu.Lock()
	if s.closingOrClosedLocked() || s.transcript == nil {
		s.mu.Unlock()
		return false
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	defer s.sendersWG.Done()
	// The stopped turn is still unwinding, so the completion it will owe is
	// not known yet.
	if s.inputsInFlight.Load() > 0 {
		return true
	}
	if s.clientMutations != nil && s.clientMutations.saveUnsaved() != nil {
		return true
	}
	completed, err := s.repairStoppedTranscript()
	if err != nil {
		return true
	}
	s.wakeWaitingInput()
	if s.nonMutationWorkPending() {
		s.notify()
	}
	if completed {
		s.settleGoalAfterStop()
	}
	return false
}

// wakeWaitingInput wakes every kind of accepted input once the disk takes
// writes again: every wake sent before was spent on a refusal.
func (s *Session) wakeWaitingInput() {
	s.wakeRunnableClientMutationStartAfterFence()
	s.wakeForPendingQueuedInput()
	s.wakeForPendingSteering()
}

// repairStoppedTranscript makes the transcript take entries again, records the
// completion the stopped turn owes, and only then ends the stop. It reports
// whether that turn had completed.
func (s *Session) repairStoppedTranscript() (completed bool, err error) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	writer := s.attachedTranscript()
	if writer.Poisoned() {
		if writer, _, err = s.reopenAttentionTranscriptDurably(writer, s.TranscriptPath(), s.id); err != nil {
			return false, err
		}
	}
	stop := s.failedClosed.stop.Load()
	if owed := s.failedClosed.owedCompletion; owed != nil {
		stop.turnCompleted = owed.Completion.Status == schema.TurnCompleted
	}
	if err := s.recordOwedCompletionLocked(); err != nil {
		return false, err
	}
	if err := writer.EstablishDurability(); err != nil {
		return false, err
	}
	s.failedClosed.stop.Store(nil)
	return stop.turnCompleted, nil
}

// recordOwedCompletionLocked records the completion the stopped turn owes, if
// any, with the status and time that turn ended with. An error leaves it owed
// unless the entry is in the file and only its fsync is outstanding. The caller
// holds attentionMu.
func (s *Session) recordOwedCompletionLocked() error {
	owed := s.failedClosed.owedCompletion
	if owed == nil {
		return nil
	}
	rec, err := s.recordTranscriptLocked(*owed, transcript.DoorSynced, transcript.PlaceCompletion)
	if rec.Recorded || err == nil {
		s.failedClosed.owedCompletion = nil
	}
	return err
}

// settleGoalAfterStop starts the goal continuation the stop kept a completed
// turn from starting. An input admitted since backs the goal itself.
func (s *Session) settleGoalAfterStop() {
	s.mu.Lock()
	inTurn := s.goalInTurn
	s.mu.Unlock()
	if !inTurn {
		s.settleGoalOnIdle()
	}
}

// failClosedUnlessRecorded fails a served session closed when the write of an
// entry whose loss a client would see (a COMMUNICATE message, a turn's
// completion) failed, err being the write's error, and returns the refusal;
// nil when it was recorded, or when the session is not served. A write the
// placement declines without an error recorded nothing because there was
// nothing to record (a completion of an execution that recorded nothing). A
// closed writer is a session shutting down, not a writer failure, so it is
// exempted here too; a caller that must tell that case apart from a genuine
// failure (deliverCommunicate, which must never announce a message a closed
// writer silently dropped) checks Closed() itself before this runs. A missing
// writer is a genuine failure the caller reached without checking first: the
// ordinary path guards its call on attachedTranscript() != nil (a completion,
// which records nothing when there is no writer to record it), so this only
// fires for a caller that skipped that guard, such as deliverCommunicate,
// which has no such guard because its synced write must never be held.
func (s *Session) failClosedUnlessRecorded(rec transcript.Record, err error, what string) error {
	if rec.Recorded || err == nil {
		return nil
	}
	if writer := s.attachedTranscript(); writer != nil && writer.Closed() {
		return nil
	}
	return s.failClosed(fmt.Errorf("%s was not recorded: %w", what, err))
}

// failClosedOnTranscriptCreation fails a served session closed when its
// transcript could not be created. It is the writer-independent half of
// failClosedOnUnhealthyTranscript; the turn gate calls it before it samples the
// writer, then latches the poison half only when the poisoned writer it decided
// on is still attached.
func (s *Session) failClosedOnTranscriptCreation() {
	if s.transcriptCreateErr != nil {
		_ = s.failClosed(fmt.Errorf("create transcript: %w", s.transcriptCreateErr))
	}
}

// failClosedOnUnhealthyTranscript fails a served session closed when its
// transcript could not be created or its writer is poisoned. Callers hold no
// session lock and no client-mutation store lock. The turn gate does not call
// this: it must revalidate a poison refusal against the attached writer before
// latching (see refuseOnCurrentUnhealthyTranscript).
func (s *Session) failClosedOnUnhealthyTranscript() {
	s.failClosedOnTranscriptCreation()
	if s.attachedTranscript().Poisoned() {
		_ = s.failClosed(errTranscriptRefusesRecords())
	}
}

// durabilityRetryAttempts bounds the background retry of the durability
// barrier for a recorded-but-unsynced (*transcript.RetainedUnsyncedError)
// COMMUNICATE or completion entry, after the one attempt recordSynced already
// made inline. durabilityRetryDelay/durabilityRetryMaxDelay are the same
// shape of exponential backoff as shellFinalizeBackoff (agent/job_shell.go),
// scaled down: a durability barrier is a local fsync, not a store round trip.
const (
	durabilityRetryAttempts = 5
	durabilityRetryDelay    = 20 * time.Millisecond
	durabilityRetryMaxDelay = 200 * time.Millisecond
)

// durabilityRetryBackoff is attempt's backoff delay: durabilityRetryDelay,
// doubling each attempt, capped at durabilityRetryMaxDelay.
func durabilityRetryBackoff(attempt int) time.Duration {
	return backoffDelay(attempt, durabilityRetryDelay, durabilityRetryMaxDelay)
}

// retainedUnsyncedError extracts a *transcript.RetainedUnsyncedError from a
// synced write's error, or nil when err is anything else (including nil).
func retainedUnsyncedError(err error) *transcript.RetainedUnsyncedError {
	retained, _ := errors.AsType[*transcript.RetainedUnsyncedError](err)
	return retained
}

// settleRetainedUnsynced chases durability for a COMMUNICATE or completion
// entry that recordSynced adopted with a *RetainedUnsyncedError: the entry is
// already in the file, already adopted into history, and (for COMMUNICATE)
// already announced. It retries the durability barrier with backoff in its
// own goroutine, so the caller returns immediately and the session keeps
// running while the retry is in flight -- no session lock is held across a
// sleep. If a retry establishes durability, the debt is settled silently. If
// the retry budget is exhausted, a served session fails closed (its terminal
// status or delivered message could not be made durable); an unserved session
// keeps running -- warn-and-continue, matching the ordinary write path -- since
// only a served session's fail-closed rule applies here.
//
// The retry does not start at all if the session is already closing: closing
// tears down the writer itself, and a session shutting down is not a
// durability failure (see failClosedUnlessRecorded's closed-writer exemption).
func (s *Session) settleRetainedUnsynced(retained *transcript.RetainedUnsyncedError, what string) {
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.sendersWG.Done()
		s.retryDurabilityUntilSettledOrExhausted(retained, what)
	}()
}

// retryDurabilityUntilSettledOrExhausted is settleRetainedUnsynced's retry
// loop; split out so tests can call it synchronously.
func (s *Session) retryDurabilityUntilSettledOrExhausted(retained *transcript.RetainedUnsyncedError, what string) {
	lastErr := error(retained)
	for attempt := range durabilityRetryAttempts {
		s.sclock().Sleep(durabilityRetryBackoff(attempt))
		// Re-fetched every attempt, not captured once: attention recovery can
		// reopen the transcript on a new *Writer for the same file mid-retry,
		// closing the old handle. A stale handle would read Closed() true on
		// a session that never shut down and abandon the retry silently. An
		// EstablishDurability barrier on the reopened handle still settles
		// the earlier bytes -- fsync flushes the whole file, not only what
		// this handle itself wrote.
		writer := s.attachedTranscript()
		if writer == nil || writer.Closed() {
			return // the session is shutting down, not a genuine durability failure
		}
		err := writer.EstablishDurability()
		if err == nil {
			return // settled
		}
		lastErr = err
	}
	if writer := s.attachedTranscript(); writer == nil || writer.Closed() {
		return // the session shut down while the last attempt was in flight
	}
	if !s.servedByDaemon() {
		s.emit(events.WarningData{Message: fmt.Sprintf("%s could not be made durable after retrying: %v", what, lastErr)})
		return
	}
	if refusal := s.failClosed(fmt.Errorf("%s could not be made durable after retrying: %w", what, lastErr)); refusal != nil {
		s.announceFailClosed()
	}
}

// failedClosedRefusal is the refusal of a session that failed closed, or nil.
func (s *Session) failedClosedRefusal() error {
	if stop := s.failedClosed.stop.Load(); stop != nil {
		return stop.refusal
	}
	return nil
}

// announceFailClosed emits the one diagnostic of the stop in force.
// Callers hold no session lock: the event's notification hook takes them.
func (s *Session) announceFailClosed() {
	s.announceFailClosedOn(noBound)
}

// announceFailClosedOn is announceFailClosed for a caller that carries a close
// publication bound. noBound is the ordinary path, unchanged.
//
// The bound is what a close-dispatched hook completion records under, and the
// diagnostic it may have just latched must not be the thing that spends the
// cascade: on the ordinary path a full authoritative buffer holds this send until
// the whole close budget is gone, leaving no time for worktree disposal. So a
// bounded send that cannot be delivered leaves the diagnostic PENDING -- the
// latch is not taken -- and a later announcement on a live bound still reports
// it. Taking the latch first and sending second is what loses the diagnostic;
// sending first and latching on delivery is what makes "announced" mean it.
func (s *Session) announceFailClosedOn(bound context.Context) {
	stop := s.failedClosed.stop.Load()
	if stop == nil || !stop.announced.CompareAndSwap(false, true) {
		return
	}
	hint := "Its transcript cannot record new history right now. The session continues by itself, with the messages sent meanwhile, once it can. A turn that was cut short is not repeated: send its message again."
	if s.attachedTranscript() == nil {
		hint = "Its transcript could not be created. Restart the session once its storage accepts new files."
	}
	data := events.ErrorData{
		Error: stop.refusal.Error(),
		Title: "Session stopped",
		Hint:  hint,
		Cause: &events.ErrorCause{Kind: failClosedCause},
	}
	if !suppliedCallerBound(bound) {
		// The ordinary path, unchanged: emit owns the fan-out and any hook.
		s.emit(data)
		return
	}
	_, ev, delivered := s.sendEventContext(bound, data, s.activeCausalProvenance())
	if !delivered {
		// Pending, not announced: the latch goes back so a later call on a live
		// bound still reports it. Losing the diagnostic is the one outcome the
		// latch must not cause.
		stop.announced.Store(false)
		return
	}
	if s.jobManager != nil {
		s.jobManager.onSessionEventContext(bound, ev)
	}
}

// trackExecutionCancel lets failClosed interrupt the execution whose context
// cancel is; the returned func stops tracking it. The cleanup only clears
// the pointer it stored, by compare-and-swap: two executions can overlap
// (one finishing while a newer one starts), and an unconditional clear would
// let the finishing one erase the newer one's cancel, leaving failClosed
// with nothing to interrupt the run still in flight.
func (s *Session) trackExecutionCancel(cancel context.CancelFunc) func() {
	tracked := &cancel
	s.failedClosed.cancelExecution.Store(tracked)
	if s.failedClosedRefusal() != nil {
		cancel() // failed closed before this execution was tracked
	}
	return func() { s.failedClosed.cancelExecution.CompareAndSwap(tracked, nil) }
}
