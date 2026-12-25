package agent

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// A served session fails closed when its transcript can no longer record what
// it announces: the transcript could not be created, its writer is poisoned,
// or a COMMUNICATE entry (a message already on its way to the user), a
// completion entry (a turn's terminal status) or an entry a client message's
// turn cannot go on without was not recorded. Failing closed interrupts the
// running execution, refuses every later input, and shows one diagnostic, so
// history is never missing a message a client was shown and nothing
// accumulates in memory that restart would lose. Any other append that is not
// recorded leaves the session running, with the write's warning. That
// includes a presentational notice: its live event is shown as an ephemeral
// notice, as it always was, and only COMMUNICATE is announced as history
// before it is recorded.
//
// The session itself ends the stop (retryDisk): it retries its files with
// backoff for as long as it is open, and admits input again once the
// client-mutation store is saved and the transcript takes entries and holds
// what the stopped turn owes it, so every later entry still follows that. A
// stopped session runs nothing, so it never reports itself busy. Accepted input
// waits in the client-mutation store meanwhile and is woken then.
//
// A turn that the stop cut short (endTurnCutByDisk) is among that input. The
// message of a client's turn stays owed, and the claim that runs a turn a crash
// cut short runs it again. Any other turn a client can address, begun by a
// notice, by a goal or by a steer, waits (keepTurnCutByDisk) and goes on with the
// next wake. Both go on after reconcileCutTurn has read back what the transcript
// holds of them, and ahead of the messages accepted since. A turn that had ended
// keeps the end it had.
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
	// cutTurn is the turn the latest stop cut short; nil before the first.
	cutTurn atomic.Pointer[cutTurn]
}

// cutTurn is a turn that a stop cut short, or one begun by a wake that a restore
// found cut short (reclaimWakeTurn).
type cutTurn struct {
	// name is what the client-mutation store calls the turn.
	name string
	// waits is whether the turn goes on with the next wake, since no message's
	// claim runs it. Until then the turn holds the store's active turn.
	waits atomic.Bool
	// kind is how that wake enters the turn.
	kind EntryKind
	// steered is whether a message that steers began the turn: its rounds are
	// those of a person's input, whatever wake it goes on with.
	steered bool
	// goal is the goal whose continuation the turn is.
	goal goalIdentity
	// news is the delegate attention the turn was woken for, by ID. Only its
	// answer consumes it.
	news []string
	// reopened is whether the transcript holds what the turn's next run begins
	// with: the reopen marker or, in a turn that had recorded nothing, the reply.
	reopened atomic.Bool
	// reply is the model's reply the transcript refused, which the turn goes on
	// from; nil when it refused none, once the turn goes on, and once a Stop ends
	// it.
	reply atomic.Pointer[refusedReply]
}

// refusedReply is a reply of the model that the transcript refused, with what
// its round goes on with.
type refusedReply struct {
	entry                schema.Turn
	response             sessionModelResponse
	request              llm.Request
	attempt              ModelAttemptMetadata
	profile, usedProfile *provider.Profile
	systemPrompt         string
	hook                 hooks.StopResult
}

// refusedEntryError is the error of an append that recorded nothing because the
// transcript refused entry, or one that entry follows.
type refusedEntryError struct {
	error
	entry schema.Turn
	// reply is the model's reply that entry holds, once its round has added what
	// it goes on with.
	reply *refusedReply
}

func (e refusedEntryError) Unwrap() error { return e.error }

// failClosedStop is one stop of the session, from the failure that caused it
// until its transcript records again.
type failClosedStop struct {
	// refusal is what every input gets while the stop is in force.
	refusal error
	// announced is set once the stop's diagnostic is emitted.
	announced atomic.Bool
	// goalDue is whether the goal goes on when the stop ends: the turn it met had
	// completed, or will not go on itself.
	goalDue atomic.Bool
	// cut is whether the stop cut short failClosedState.cutTurn.
	cut atomic.Bool
}

// failClosed stops a served session for cause: the running execution is
// cancelled and every later input is refused until retryDisk ends the stop. The
// diagnostic is emitted by announceFailClosed at the next point that holds no
// session lock. The first cause of a stop wins; an unserved session is left
// running. It returns the refusal in force, nil for an unserved session.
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
		s.waitForDisk()
	}
	return stop.refusal
}

// repairStoppedTranscript makes the transcript take entries again, records what
// the stopped turn owes it, settles what became of that turn, and only then ends
// the stop. It reports whether the goal goes on now.
func (s *Session) repairStoppedTranscript() (goalDue bool, err error) {
	stop := s.failedClosed.stop.Load()
	if err := s.createMissingTranscript(); err != nil {
		return false, err
	}
	if err := s.recordStopDebts(stop); err != nil {
		return false, err
	}
	goalDue = stop.goalDue.Load()
	if stop.cut.Load() {
		if goalDue, err = s.reconcileCutTurn(s.failedClosed.cutTurn.Load()); err != nil {
			return false, err
		}
	}
	s.closeAbandonedExecutions(func(closeErr error) { err = errors.Join(err, closeErr) })
	if err == nil {
		err = s.attachedTranscript().EstablishDurability()
	}
	if err != nil {
		return false, err
	}
	s.failedClosed.stop.Store(nil)
	return goalDue, nil
}

// recordStopDebts makes the transcript take entries again and records what stop
// kept from it.
func (s *Session) recordStopDebts(stop *failClosedStop) (err error) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	writer := s.attachedTranscript()
	if writer.Poisoned() {
		if _, _, err = s.reopenAttentionTranscriptDurably(writer, s.TranscriptPath(), s.id); err != nil {
			return err
		}
	}
	if owed := s.failedClosed.owedCompletion; owed != nil && owed.Completion.Status == schema.TurnCompleted {
		stop.goalDue.Store(true)
	}
	if err := s.recordOwedResultsLocked(); err != nil {
		return err
	}
	return s.recordOwedCompletionLocked()
}

// cutShort reports whether a turn that ended with err may go on: a turn that a
// Stop, a used-up budget or the provider ended is over, whatever the disk refuses
// besides.
func cutShort(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || isProviderTerminalError(err) {
		return false
	}
	_, exhausted := budgetExhaustionFromError(err)
	return !exhausted
}

// stopAtRefusedEntry stops the session, if stops, for the entry whose refusal a
// turn ended with. It returns the stop in force, nil for none, and the model's
// reply that entry held, if it held one.
func (s *Session) stopAtRefusedEntry(err error, stops bool) (*failClosedStop, *refusedReply) {
	refused, ok := errors.AsType[refusedEntryError](err)
	if ok && stops {
		_ = s.failClosed(fmt.Errorf("a turn's entry was not recorded: %w", refused))
	}
	return s.failedClosed.stop.Load(), refused.reply
}

// keepCutTurn has stop's end settle cut, which goes on from reply.
func (s *Session) keepCutTurn(stop *failClosedStop, cut *cutTurn, reply *refusedReply) {
	cut.reply.Store(reply)
	s.failedClosed.cutTurn.Store(cut)
	stop.cut.Store(true)
}

// waitingTurnError is what a turn ended with that waits to go on.
type waitingTurnError struct{ error }

func (e waitingTurnError) Unwrap() error { return e.error }

// keepTurnCutByDisk lets turn, which ran for no message and ended with err, wait
// to go on when only the disk cut it short, and returns a waitingTurnError then,
// err otherwise. Its name is empty when no client can address it: such a turn
// never runs again.
func (s *Session) keepTurnCutByDisk(ctx context.Context, turn *cutTurn, err error) error {
	if turn.name == "" || !cutShort(ctx, err) || stopEndsTurn(s.clientMutations.committed(), turn.name) {
		return err
	}
	stop, reply := s.stopAtRefusedEntry(err, true)
	if stop == nil {
		return err
	}
	turn.waits.Store(true)
	s.keepCutTurn(stop, turn, reply)
	return waitingTurnError{err}
}

// turnToGoOn is the turn that waits for the next wake to go on, nil when none
// does. It runs before any accepted message.
func (s *Session) turnToGoOn() *cutTurn {
	if cut := s.failedClosed.cutTurn.Load(); cut != nil && cut.waits.Load() {
		return cut
	}
	return nil
}

// endWait ends the wait of turnID, which is over, and gives back the active turn
// it held.
func (s *Session) endWait(turnID string) {
	if cut := s.turnToGoOn(); cut != nil && cut.name == turnID && cut.waits.CompareAndSwap(true, false) {
		s.releaseRunningTurnID(turnID)
	}
}

// dropOutdatedGoalTurn closes the waiting continuation of a goal that is not
// pursued any more or has been replaced since. What is pursued now is the goal
// engine's to start.
func (s *Session) dropOutdatedGoalTurn() {
	cut := s.turnToGoOn()
	if cut == nil || !cut.kind.isContinuation() {
		return
	}
	if current, active := s.getOrCreateGoalStore().EvaluationSnapshot(); active && cut.goal.matches(current) {
		return
	}
	s.endWait(cut.name)
	s.closeAbandonedExecutions(func(err error) { s.emit(events.WarningData{Message: err.Error()}) })
}

// endTurnCutByDisk ends a turn that only the disk cut short, err being what it
// ended with, and reports whether it did. message is the client message the turn
// ran for, zero when none did. That message stays owed, or the turn waits
// (keepTurnCutByDisk), and the turn gets no completion, as if the process had
// died: the stop in force refuses every claim and wake until reconcileCutTurn has
// read back what the turn recorded, and then it runs again. A turn that can do
// neither ends interrupted, and the goal goes on after it. A message the
// transcript never took was not run, and is not this function's to end.
func (s *Session) endTurnCutByDisk(ctx context.Context, message queuedClientMutationIdentity, err error) bool {
	_, waits := errors.AsType[waitingTurnError](err)
	owed := message.ClientMutationID != "" && !message.SteeringCarrier
	if !waits {
		if !cutShort(ctx, err) {
			return false
		}
		if owed && (!s.clientMutationUserTranscriptIncorporated(message.ClientMutationID, message.StableTurnID) ||
			stopEndsTurn(s.clientMutations.committed(), message.StableTurnID)) {
			return false
		}
		goalStatus, _, _ := s.GoalStatus()
		stop, reply := s.stopAtRefusedEntry(err, owed || goalStatus == string(goal.StatusActive))
		if stop == nil {
			return false
		}
		if owed {
			s.keepCutTurn(stop, &cutTurn{name: message.StableTurnID}, reply)
		} else {
			stop.goalDue.Store(true)
		}
	}
	s.mu.Lock()
	s.turnInterrupted = true
	s.mu.Unlock()
	s.finishProcessingAtFailureBoundary(ctx)
	s.announceFailClosed()
	if waits || owed {
		s.announceExecutionEnd(s.takeExecution(), schema.TurnInterrupted)
	} else {
		s.completeExecution(schema.TurnInterrupted)
	}
	s.endInputAtInterruption()
	return true
}

// reconcileCutTurn settles the turn a stop cut short from what the transcript
// holds of it, the way restore settles one a crash cut short: a turn whose final
// answer is recorded is finished, one a Stop ended meanwhile is closed, and any
// other stays open to run again. For that run the transcript takes the reopen
// marker and the reply it had refused now, so the stop does not end before the
// disk has room for them. It reports whether the turn is finished.
func (s *Session) reconcileCutTurn(cut *cutTurn) (finished bool, err error) {
	if !cut.reopened.Load() {
		_, entries, _, err := readTranscript(context.Background(), s.TranscriptPath(), s.stateDir)
		if err != nil {
			return false, err
		}
		s.repairOrphanedToolResults(context.Background(), "before accepting new input")
		s.closeCrashedExecutions(transcript.EntriesOf(entries).All(), func(closeErr error) { err = errors.Join(err, closeErr) })
		if err != nil {
			return false, err
		}
		pending, reopens := s.turnsPendingWork()[cut.name], s.executionRecorded(cut.name)
		if !pending || !reopens && !cut.waits.Load() {
			cut.reply.Store(nil)
			return !pending && !stopEndsTurn(s.clientMutations.committed(), cut.name), nil
		}
		if reopens {
			rec, err := s.recordInTurn(cut.name, schema.Turn{Kind: schema.TurnReopen})
			cut.reopened.Store(rec.Recorded)
			if err != nil {
				return false, err
			}
		}
	}
	return false, s.recordRefusedReply(cut)
}

// executionRecorded reports whether the transcript holds an entry of the
// execution turnID, a client-mutation name.
func (s *Session) executionRecorded(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recordedExecutions[turnID]
}

// recordRefusedReply records the reply the transcript refused, once.
func (s *Session) recordRefusedReply(cut *cutTurn) error {
	reply := cut.reply.Load()
	if reply == nil || reply.response.recorded {
		return nil
	}
	first := !s.executionRecorded(cut.name)
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	place := transcript.PlaceInTurn(cut.name)
	if first {
		s.attachedTranscript().BeginExecution(cut.name, false)
		place = transcript.PlaceSession
	}
	err := s.appendTurnAfterTranscriptWriteLocked(
		reply.entry,
		func() error {
			_, err := s.recordTranscriptLocked(reply.entry, transcript.DoorSynced, place)
			return err
		},
		func() { s.adoptReplyLocked(reply.entry) },
	)
	reply.response.recorded = err == nil
	if first && err == nil {
		cut.reopened.Store(true)
	}
	return err
}

// goOnFromReply lets the turn a stop cut short, running again, go on from the
// reply the transcript has taken since. Once the person has said more, or other
// work has followed the reply, it is a round the stop cut off: its calls never
// run, and the model is asked again.
func (s *Session) goOnFromReply(cut *cutTurn) {
	reply := cut.reply.Swap(nil)
	if reply == nil || !reply.response.recorded {
		return
	}
	superseded := s.hasRunnableUserSteering()
	s.mu.Lock()
	last := s.history[len(s.history)-1]
	if !superseded && last.Kind == schema.TurnAssistant && last.RoundID == reply.entry.RoundID {
		s.execution.reply = reply
		s.mu.Unlock()
		return
	}
	round := &recordedRound{assistant: reply.entry, unresolved: assistantToolCalls(reply.entry.Message)}
	if before := s.cutOffRounds[cut.name]; before != nil {
		round.spent = before.spent
	}
	if len(round.unresolved) > 0 {
		round.spent++
	}
	if s.cutOffRounds == nil {
		s.cutOffRounds = map[string]*recordedRound{}
	}
	s.cutOffRounds[cut.name] = round
	s.mu.Unlock()
	s.repairOrphanedToolResults(context.Background(), "before accepting new input")
}

// goesOnFromReply reports whether the running turn has yet to go on from a reply.
func (s *Session) goesOnFromReply() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execution.reply != nil
}

// takeReply is the reply the running turn goes on from instead of asking the
// model, once; nil when there is none.
func (s *Session) takeReply() *refusedReply {
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := s.execution.reply
	s.execution.reply = nil
	return reply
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

// settleGoalAfterStop starts the goal continuation the stop kept from starting.
// An input admitted since backs the goal itself.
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

// failClosedOnMissingTranscript creates the transcript a served session could
// not create at launch, and fails the session closed when it still cannot. It is
// the writer-independent half of failClosedOnUnhealthyTranscript; the turn gate
// calls it before it samples the writer, then latches the poison half only when
// the poisoned writer it decided on is still attached.
func (s *Session) failClosedOnMissingTranscript() {
	if !s.servedByDaemon() || s.failedClosedRefusal() != nil {
		return
	}
	if err := s.createMissingTranscript(); err != nil {
		_ = s.failClosed(err)
	}
}

// failClosedOnUnhealthyTranscript fails a served session closed when its
// transcript could not be created or its writer is poisoned. Callers hold no
// session lock and no client-mutation store lock. The turn gate does not call
// this: it must revalidate a poison refusal against the attached writer before
// latching (see refuseOnCurrentUnhealthyTranscript).
func (s *Session) failClosedOnUnhealthyTranscript() {
	s.failClosedOnMissingTranscript()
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
	data := events.ErrorData{
		Error: stop.refusal.Error(),
		Title: "Session stopped",
		Hint:  "Its transcript cannot record new history right now. The session continues by itself, with the messages sent meanwhile, once it can. A turn that was cut short goes on where it stopped: no need to send its message again.",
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
