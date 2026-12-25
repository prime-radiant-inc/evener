package agent

import (
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// An execution is one real run of the model for one input: from its
// admission in processOneInput to its completion entry, which the input loop
// records once the run's outcome — completed, failed or interrupted — is
// settled. The transcript's append registry holds the running execution's
// TurnID, so every entry the session records meanwhile, and any attention
// delivered from another goroutine, joins it; the completion entry is the
// last entry of the span and ends it.

// executionState is the running execution's bookkeeping on the session,
// guarded by s.mu.
type executionState struct {
	// running is set from the execution's admission to its completion.
	running bool
	// turnID is the TurnID the execution runs under.
	turnID string
	// slotID is the durable active-turn name the execution was admitted under,
	// empty for an unnamed execution. It differs from turnID for a legacy
	// recovered turn, whose fresh execution id runs while the durable slot
	// keeps the recorded turn_<n>.
	slotID string
	// announced records that EventExecutionStarted announced the execution,
	// so its end is announced too.
	announced bool
	// startedAt is when the execution was admitted, for its DurationMS.
	startedAt time.Time
	// readRefusedSince is when the disk began to refuse the execution every read,
	// zero while it reads.
	readRefusedSince time.Time
	// failed records a TURN_FAILURE recorded during the execution: its
	// completion then records failed whatever the input loop saw.
	failed bool
	// spentRounds is how many tool rounds the turn recorded before it was cut
	// short and ran again: they count against its budget.
	spentRounds int
	// reply is the model's reply that the turn, cut short before it was recorded,
	// goes on from; nil once it has.
	reply                      *refusedReply
	acceptedCommunicateCallID  string
	replacementReply           *string
	awaitingAnswerOriginTurnID string
}

func (s *Session) captureExecutionAwaitingAnswerOrigin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.execution.running && s.awaitingAnswer && len(s.askPending) == 0 && s.awaitingAnswerTurnID != "" && s.awaitingAnswerTurnID != s.execution.turnID {
		s.execution.awaitingAnswerOriginTurnID = s.awaitingAnswerTurnID
	}
}

func (s *Session) executionAwaitingAnswerLinks() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.execution.running || s.execution.awaitingAnswerOriginTurnID == "" || s.execution.awaitingAnswerOriginTurnID == s.execution.turnID {
		return nil
	}
	return []string{s.execution.awaitingAnswerOriginTurnID}
}

// executionTurnID is the TurnID an execution runs under: the client-mutation
// name it was admitted with (turn_m<N>), or a fresh t_ id — for a turn with
// no name, and for a legacy-spelled recovered name (turn_<n>), which runs
// again under a fresh id while the turn it names stays as it was recorded.
func executionTurnID(name string) string {
	if _, ok := clientMutationStartSequence(name); ok {
		return name
	}
	return identifier.MustNewTurnID()
}

// beginExecution admits an execution named name (see executionTurnID) on the
// session's transcript, before any of its entries is recorded. The
// execution-started func and EventExecutionStarted learn its TurnID first.
func (s *Session) beginExecution(name string) {
	turnID := executionTurnID(name)
	cut := s.failedClosed.cutTurn.Load()
	waited := cut != nil && cut.name == turnID
	if waited {
		cut.waits.Store(false)
	}
	s.mu.Lock()
	announced := s.sessionStarted
	s.conversation.generation++
	s.conversation.active = nil
	s.execution = executionState{running: true, turnID: turnID, slotID: name, announced: announced, startedAt: s.sclock().Now()}
	// A turn already recorded runs again only when recovery reclaims it or it
	// waited: it reopens, and stays open until its next completion.
	reopen := s.recordedExecutions[turnID]
	started := s.executionStarted
	s.mu.Unlock()
	if announced {
		if started != nil {
			started(turnID)
		}
		s.emit(events.ExecutionStartedData{TurnID: turnID})
		// A new execution clears the reported line, the root meter's own
		// boundary: a row names this turn's work, not the words of a turn
		// that already finished.
		s.noteParentJobIntent("")
	}
	if reopen && s.turnAwaitsMessage(turnID, waited) {
		// The disk may refuse the message for long, and each try is a run.
		s.attachedTranscript().ReopenExecution(turnID)
		return
	}
	s.attachedTranscript().BeginExecution(turnID, reopen)
	if reopen {
		var err error
		if !waited || !cut.reopened.Swap(false) {
			_, err = s.recordTranscriptOnlyThrough(schema.Turn{Kind: schema.TurnReopen}, transcript.DoorBuffered, transcript.PlaceSession)
		}
		if waited {
			s.goOnFromReply(cut)
		}
		err = errors.Join(err, s.resumeCutOffRound(turnID))
		if refused, ok := errors.AsType[refusedEntryError](err); ok {
			// The model must not be asked while the disk still refuses the turn.
			_ = s.failClosed(fmt.Errorf("a turn could not go on: %w", refused))
		}
	}
}

// turnAwaitsMessage reports whether turnID is the turn of a message that the
// transcript may not hold yet. A turn that waited to go on is not its steer's
// alone: it goes on, whatever became of the steer.
func (s *Session) turnAwaitsMessage(turnID string, waited bool) bool {
	if s.clientMutations == nil {
		return false
	}
	for _, pending := range s.clientMutations.committed().PendingExecutions {
		if pending.TurnID == turnID && pending.ExecutionState != "incorporated" &&
			(!waited || pending.Method == clientMutationMethodStart || pending.Method == clientMutationMethodQueue) {
			return true
		}
	}
	return false
}

// leaveExecutionOpen ends the running execution without a completion: its turn
// is owed a record, and goes on with it. status is how the run ended.
func (s *Session) leaveExecutionOpen(status schema.TurnCompletionStatus) {
	execution := s.takeExecution()
	s.announceExecutionEnd(execution, status)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noteOpenPendingExecutionLocked(execution.turnID)
}

// noteOpenPendingExecutionLocked marks turnID as an open execution that pending
// work will finish. Callers hold s.mu.
func (s *Session) noteOpenPendingExecutionLocked(turnID string) {
	if s.openPendingExecutions == nil {
		s.openPendingExecutions = map[string]bool{}
	}
	s.openPendingExecutions[turnID] = true
}

// completeExecution records the running execution's completion entry. status
// is how the input loop saw the run end; a TURN_FAILURE recorded during the
// run makes it failed. With no execution running, or one that recorded
// nothing, there is nothing to complete and nothing is written. It announces
// the end of the execution's last round, then, after the completion entry,
// the end of the execution with the status recorded, or owed to a transcript
// that stopped the session (status when neither).
func (s *Session) completeExecution(status schema.TurnCompletionStatus) {
	execution := s.takeExecution()
	if !execution.running {
		return
	}
	ended := status
	if s.attachedTranscript() != nil {
		if execution.failed {
			status = schema.TurnFailed
		}
		now := s.sclock().Now().UTC()
		completion := &schema.TurnCompletionInfo{Status: status, CompletedAt: now, DurationMS: max(now.Sub(execution.startedAt).Milliseconds(), 0)}
		if status == schema.TurnCompleted {
			completion.AcceptedCommunicateCallID = execution.acceptedCommunicateCallID
			completion.ReplacementReply = execution.replacementReply
		}
		entry := schema.Turn{Kind: schema.TurnCompletion, Timestamp: now, Completion: completion}
		rec, err := s.recordTranscriptOnlyThrough(entry, transcript.DoorSynced, transcript.PlaceCompletion)
		if rec.Recorded {
			ended = status
		}
		// A turn's terminal status must never be lost.
		if retained := retainedUnsyncedError(err); retained != nil {
			s.settleRetainedUnsynced(retained, "a turn completion")
		} else if s.failClosedUnlessRecorded(rec, err, "a turn completion") != nil {
			ended = status
			s.attentionMu.Lock()
			s.failedClosed.owedCompletion = &entry
			s.attentionMu.Unlock()
			s.announceFailClosed()
		}
	}
	s.announceExecutionEnd(execution, ended)
}

// takeExecution ends the running execution's bookkeeping, and announces the end
// of its last round. The turn was left open to run again at most until here.
func (s *Session) takeExecution() executionState {
	s.mu.Lock()
	execution := s.execution
	s.execution = executionState{}
	s.roundID = ""
	delete(s.openPendingExecutions, execution.turnID)
	s.mu.Unlock()
	s.endLastRound()
	return execution
}

// executionSpentRounds is how many tool rounds the running turn had recorded
// before it was cut short and ran again.
func (s *Session) executionSpentRounds() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execution.spentRounds
}

func (s *Session) announceExecutionEnd(execution executionState, status schema.TurnCompletionStatus) {
	if execution.announced {
		s.emit(events.ExecutionEndedData{TurnID: execution.turnID, Status: string(status)})
	}
}

// noteRecordedLocked keeps the session's bookkeeping of what it recorded: the
// write's ordinal (for the pair log), a client-mutation execution's TurnID
// (the only kind that can run again), a TURN_FAILURE that fails the running
// execution, and a USER_INPUT entry's index, which its USER_INPUT event
// reports. Callers hold s.mu.
func (s *Session) noteRecordedLocked(rec transcript.Record) {
	s.lastRecorded = recordedOrdinal{recorded: rec.Recorded, ordinal: rec.Ordinal, offset: rec.Offset, length: rec.Length, model: rec.Turn.Model}
	if !rec.Recorded || rec.Turn.OriginalOrdinal != nil {
		// A fold's copy of an entry recorded earlier says nothing about the
		// execution running when the copy is written.
		return
	}
	s.conversation.reply = s.conversation.reply.after(rec.Turn)
	s.noteConversationTurnLocked(rec.Turn)
	if rec.Turn.TurnKind == schema.TurnSpanExecution {
		s.noteRecordedExecutionLocked(rec.Turn.TurnID)
	}
	switch rec.Turn.Kind {
	case schema.TurnFailure:
		s.execution.failed = true
	case schema.TurnUserInput:
		s.userInputEntry = int(rec.Ordinal) + 1
	}
}

// noteRecordedExecutionLocked remembers that an execution turn is recorded,
// so that it reopens if it runs again. Only a client-mutation name can run
// again (every other execution runs under a fresh id), but every client-
// mutation-spelled TurnID recorded is kept here for the life of the session,
// including turn_m<N> names minted for a continuation or a notification wake
// (mintRunningTurnID) — those run again only when they were cut short, so the
// set grows with the session rather than staying bounded by its client turns.
// Reopen still answers correctly (every TurnID is unique); the cost is memory,
// slowly, over a very long session. Callers hold s.mu.
func (s *Session) noteRecordedExecutionLocked(turnID string) {
	if _, ok := clientMutationStartSequence(turnID); !ok {
		return
	}
	if s.recordedExecutions == nil {
		s.recordedExecutions = map[string]bool{}
	}
	s.recordedExecutions[turnID] = true
}

// recordedUserInputTurn is the 1-based transcript entry index of the latest
// USER_INPUT entry the session recorded, or fallback — the entry's history
// position — for a session with no transcript.
func (s *Session) recordedUserInputTurn(fallback int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userInputEntry > 0 {
		return s.userInputEntry
	}
	return fallback
}

// roundIDForModelCall is the open model round's id, opening a round with a
// fresh r_ id when none is open. A round covers the requests that can record
// one ASSISTANT entry (a salvage entry included): its attempts, retries and
// fallback groups, up to the first recorded one, which closes it. The end of
// the execution closes it too.
//
// Opening a round announces it, after announcing the end of the round before
// it: a closed round has ended only once the next one opens, because its
// tools and hooks run between the two.
func (s *Session) roundIDForModelCall() string {
	author := s.transcriptAuthor()
	s.mu.Lock()
	if s.roundID != "" {
		defer s.mu.Unlock()
		return s.roundID
	}
	previous := s.lastRoundID
	if s.lastRoundEnded {
		previous = ""
	}
	s.roundID = identifier.MustNewRoundID()
	s.roundAuthorship = &schema.TranscriptAuthorship{Author: author}
	s.lastRoundID, s.lastRoundEnded = s.roundID, false
	roundID := s.roundID
	s.mu.Unlock()
	if previous != "" {
		s.emit(events.RoundEndedData{RoundID: previous})
	}
	s.emit(events.RoundStartedData{RoundID: roundID, Authorship: s.roundTranscriptAuthorship()})
	return roundID
}

// endLastRound announces the end of the latest round the session opened,
// unless it is already announced.
func (s *Session) endLastRound() {
	s.mu.Lock()
	roundID := s.lastRoundID
	ended := s.lastRoundEnded
	s.lastRoundEnded = true
	s.mu.Unlock()
	if roundID != "" && !ended {
		s.emit(events.RoundEndedData{RoundID: roundID})
	}
}

// SetExecutionStartedFunc installs a callback run in beginExecution before the
// execution's first entry is recorded, with the execution's TurnID. serve wires
// it to Server.SetProcessingTurn. Install it before the session runs input.
// It is called exactly for the executions EventExecutionStarted announces:
// not for one restore runs before SESSION_START.
func (s *Session) SetExecutionStartedFunc(fn func(turnID string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.executionStarted = fn
}

// SetTranscriptRecordedFunc installs fn as the transcript's recorded-entry hook
// (transcript.Writer.OnRecorded) now and on every writer the session attaches
// or reopens. fn runs under the append lock: see OnRecorded. Appenders hold
// the session's locks around it, so fn must not call back into the session
// (TranscriptRecordedLength included) or take any lock an appender or the
// session holds; it may take leaf locks only.
func (s *Session) SetTranscriptRecordedFunc(fn func(transcript.Record)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transcriptRecorded = fn
	s.installTranscriptRecordedLocked()
}

// setTranscriptLocked makes w the session's writer, installing the session's
// recorded-entry hook on it. The hook belongs to the file's shared append
// tail, and today's reopens (attention recovery) open the new writer while
// the old one still holds that tail, so it already carries the hook; the
// install matters for the first attach and for any reopen made after every
// writer on the file closed, which starts a fresh tail. Callers hold s.mu.
func (s *Session) setTranscriptLocked(w *transcript.Writer) {
	s.transcript = w
	s.installTranscriptRecordedLocked()
}

// TranscriptRecordedLength is the recorded length of the session's transcript,
// 0 when it has none.
func (s *Session) TranscriptRecordedLength() int64 {
	return s.attachedTranscript().RecordedLength()
}

// setDescendantRecordedFunc installs fn on every descendant session this
// session spawns, now and later (inherited like the descendant event func):
// fn(sessionID, record) under that child's append lock. The constraints of
// SetTranscriptRecordedFunc apply: fn must not call back into any session of
// the tree or take a lock an appender or a session holds.
func (s *Session) setDescendantRecordedFunc(fn func(sessionID string, rec transcript.Record)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.spawn.descendantRecorded = fn
}

// descendantRecordedHook is a descendant's own recorded-entry hook: the
// inherited descendant func, told the descendant's session id. Nil when no
// func is inherited.
func descendantRecordedHook(fn func(sessionID string, rec transcript.Record), sessionID string) func(transcript.Record) {
	if fn == nil {
		return nil
	}
	return func(rec transcript.Record) { fn(sessionID, rec) }
}

// closeCrashedExecutions ends every execution that a crash, or a stop the disk
// caused, left open in entries: one that had given its final answer is finished,
// completed, and the rest record an interrupted completion, except the turns
// that will run again (turnsPendingWork): those reopen, and the results their
// last round misses are recorded then. It also settles the client message of an
// execution that had ended. It runs while no execution does: at restore, after
// the writer is attached, and before such a stop ends. It tells failed what it
// could not record or save, and reports whether it recorded anything.
func (s *Session) closeCrashedExecutions(entries iter.Seq2[int, transcript.Entry], failed func(error)) bool {
	executions := transcript.ExecutionTurns(entries)
	unsettled := s.turnsPendingWork()
	for turnID, open := range executions {
		if open {
			unsettled[turnID] = true
		}
	}
	rounds, ended := lastRecordedRounds(entries, unsettled)
	s.settleEndedInputs(ended, failed)
	recorded := s.finishAnsweredExecutions(rounds, executions, failed)
	pending := s.turnsPendingWork()
	s.mu.Lock()
	for turnID, round := range rounds {
		if !pending[turnID] {
			continue
		}
		if s.cutOffRounds == nil {
			s.cutOffRounds = map[string]*recordedRound{}
		}
		s.cutOffRounds[turnID] = round
	}
	for turnID, open := range executions {
		s.noteRecordedExecutionLocked(turnID)
		if open && pending[turnID] {
			s.noteOpenPendingExecutionLocked(turnID)
		}
	}
	s.mu.Unlock()
	for _, turnID := range closeCrashedExecutionTargets(executions, pending) {
		rec, err := s.completeTurn(turnID, schema.TurnInterrupted)
		if err != nil {
			failed(fmt.Errorf("transcript write failed: %w", err))
		}
		recorded = recorded || rec.Recorded
	}
	return recorded
}

// reclaimWakeTurn lets the turn that entries end with wait, if a wake had begun
// it and a crash, or a disk that took no entry, cut it short: nothing else would
// answer the news or the steer that it holds. entries are the session's own: a
// turn it inherited goes on in the session it was copied from. It runs before
// closeCrashedExecutions, on the session's daemon alone.
func (s *Session) reclaimWakeTurn(entries iter.Seq2[int, transcript.Entry]) error {
	var last lastExecution
	for _, entry := range entries {
		last.note(entry.Turn)
	}
	name := last.cutWakeTurn()
	if name == "" || s.clientMutations == nil || stopEndsTurn(s.clientMutations.committed(), name) {
		return nil
	}
	held := false
	if err := s.clientMutations.mutateSettled(func(snapshot *clientMutationSnapshot) error {
		if held = activeSlotFree(snapshot); held {
			snapshot.ActiveTurnID = name
		}
		return nil
	}); err != nil && !errors.Is(err, errClientMutationUnsaved) {
		return fmt.Errorf("reclaim the turn %s: %w", name, err)
	}
	if held {
		cut := &cutTurn{name: name, kind: EntryNotification, steered: last.steered}
		cut.waits.Store(true)
		s.failedClosed.cutTurn.Store(cut)
	}
	return nil
}

// lastExecution follows a transcript, entry by entry, to the execution it ends
// with.
type lastExecution struct {
	id   string
	open bool
	// begun is whether it holds a message, a goal prompt or a reply. woken is
	// whether a notice or a client's steer stands before any of these, and steered
	// whether the first such entry is a steer.
	begun, woken, steered bool
	// over is whether its last round ended it, with a question, a quiet yield or a
	// failure, so that only the completion is missing. A steer after that round
	// asks for another. An answer that ended it is round's to tell.
	over  bool
	round *recordedRound
	// reruns is how many times in a row it ran again without finishing a round of
	// calls.
	reruns int
	// steers are the clients' steers it holds, by mutation ID.
	steers []string
}

// maxWakeTurnReruns is how many times in a row a turn of notices alone runs again
// without getting on. It runs ahead of every accepted message, so one that ends its
// daemon each time would keep them waiting for ever. A turn with a client's steer
// has the hub's bound, as a message has.
const maxWakeTurnReruns = 3

func (l *lastExecution) note(turn schema.Turn) {
	if turn.Format == 0 || turn.OriginalOrdinal != nil {
		return
	}
	if turn.TurnKind == schema.TurnSpanExecution {
		*l = lastExecution{id: turn.TurnID, open: true}
	}
	if l.id == "" || turn.TurnID != l.id {
		return
	}
	l.round = l.round.with(turn, turn.Timestamp)
	switch turn.Kind {
	case schema.TurnCompletion:
		l.open = false
	case schema.TurnReopen:
		l.open, l.over = true, false
		l.reruns++
	case schema.TurnUserInput:
		l.begun = true
	case schema.TurnAssistant:
		l.begun, l.over = true, turn.QuietYield
	case schema.TurnFailure:
		l.over = true
	case schema.TurnToolResults:
		if l.round != nil && !l.round.over {
			l.reruns = 0
		}
		l.over = l.over || endsQuietlyOrAsks(turn)
	case schema.TurnSteering:
		steer := turn.ClientMutationID != ""
		if !l.begun && !l.woken {
			l.woken = steer || turn.SteeringKind == events.SteeringKindNotification
			l.steered = steer
		}
		l.begun = l.begun || turn.GoalContinuation != nil
		if steer {
			l.over = false
			l.steers = append(l.steers, turn.ClientMutationID)
		}
	}
}

// endsQuietlyOrAsks reports whether tool results posted a question or yielded
// without a reply.
func endsQuietlyOrAsks(results schema.Turn) bool {
	return slices.ContainsFunc(results.Message.Content, func(part llm.ContentPart) bool {
		result := part.ToolResult
		return result != nil && !result.IsError &&
			(result.Name == askUserToolName || schema.IsQuietCommunicateState(result.ToolState))
	})
}

// cutWakeTurn names the execution when it was cut short and a notice or a
// client's steer began it, "" otherwise. A goal's own turn is left out: after a
// restart the goal waits for the person.
func (l *lastExecution) cutWakeTurn() string {
	if _, named := clientMutationStartSequence(l.id); !named || !l.open || !l.woken || l.over {
		return ""
	}
	if len(l.steers) == 0 && l.reruns >= maxWakeTurnReruns {
		return ""
	}
	return l.id
}

// answered reports whether the execution's last round holds its final answer. No
// session is there to say whether a Stop hook is configured, or what a model
// calls its tools: the person has read the answer either way.
func (l *lastExecution) answered() bool {
	return l.round != nil && l.round.answer(false, func(name string) string { return name }) != nil
}

// closeAbandonedExecutions closes, interrupted, every execution left open for
// pending work that was then retired without running it — a turn an accepted
// Stop finalized. One that runs again meanwhile ends by itself. It tells failed
// about each it could not close, which stays marked for the next call, and
// reports whether it recorded anything.
func (s *Session) closeAbandonedExecutions(failed func(error)) bool {
	pending := s.turnsPendingWork()
	s.mu.Lock()
	var abandoned []string
	for turnID := range s.openPendingExecutions {
		if !pending[turnID] && (!s.execution.running || s.execution.turnID != turnID) {
			abandoned = append(abandoned, turnID)
		}
	}
	s.mu.Unlock()
	slices.Sort(abandoned)
	recorded := false
	for _, turnID := range abandoned {
		rec, err := s.completeTurn(turnID, schema.TurnInterrupted)
		if err != nil {
			failed(fmt.Errorf("transcript write failed: %w", err))
		}
		if rec.Recorded || err == nil {
			s.takeOpenPendingExecution(turnID)
		}
		recorded = recorded || rec.Recorded
	}
	return recorded
}

// completeTurn records a completion of status for turnID, an execution no
// running process owns any more, through the synced door.
func (s *Session) completeTurn(turnID string, status schema.TurnCompletionStatus) (transcript.Record, error) {
	return s.recordInTurn(turnID, schema.Turn{Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: status, CompletedAt: s.sclock().Now().UTC()}})
}

// recordInTurn records an entry of turnID, an execution no running process
// owns any more, through the synced door.
func (s *Session) recordInTurn(turnID string, turn schema.Turn) (transcript.Record, error) {
	turn.Timestamp = s.sclock().Now().UTC()
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	place := transcript.PlaceInTurn(turnID)
	if turn.Kind == schema.TurnCompletion && s.attachedTranscript().RunningTurnID() == turnID {
		// A stop cut the turn short, and the writer still has it running.
		place = transcript.PlaceCompletion
	}
	return s.recordTranscriptLocked(turn, transcript.DoorSynced, place)
}

// takeOpenPendingExecution reports whether turnID was an open execution that
// restore left open for pending work to finish, and forgets it: only one
// finisher completes it.
func (s *Session) takeOpenPendingExecution(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	open := s.openPendingExecutions[turnID]
	delete(s.openPendingExecutions, turnID)
	return open
}

// hasOpenPendingExecution is takeOpenPendingExecution without forgetting: a
// caller that still might not get to finish turnID (its own record of the
// failure to complete it with may yet fail) checks here first and takes the
// marker only once that record has actually succeeded, so a failed attempt
// leaves it for the next one — never dropping it for good.
func (s *Session) hasOpenPendingExecution(turnID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openPendingExecutions[turnID]
}

// closeCrashedExecutionTargets is the open executions resume closes: every
// open one but those pending work names, in TurnID order.
func closeCrashedExecutionTargets(executions map[string]bool, pending map[string]bool) []string {
	var targets []string
	for turnID, open := range executions {
		if open && !pending[turnID] {
			targets = append(targets, turnID)
		}
	}
	slices.Sort(targets)
	return targets
}

// turnsPendingWork names the turns that will run again under the same TurnID:
// those the client-mutation store still owes a run, and the one that waits.
func (s *Session) turnsPendingWork() map[string]bool {
	pending := map[string]bool{}
	if cut := s.turnToGoOn(); cut != nil {
		pending[cut.name] = true
	}
	if s.clientMutations == nil {
		return pending
	}
	for _, execution := range s.clientMutations.committed().PendingExecutions {
		if execution.TurnID != "" {
			pending[execution.TurnID] = true
		}
	}
	return pending
}

// recordedOrdinal is whether a write was recorded, at which entry ordinal and
// byte range, and with which model.
type recordedOrdinal struct {
	recorded bool
	ordinal  uint64
	offset   int64
	length   int64
	model    string
}

// recordTranscriptOnlyAt records a transcript-only entry with the given
// placement. It never enters history. A write that fails is reported as a
// warning.
func (s *Session) recordTranscriptOnlyAt(turn schema.Turn, place transcript.Placement) transcript.Record {
	rec, _ := s.recordTranscriptOnlyThrough(turn, transcript.DoorBuffered, place)
	return rec
}

// recordTranscriptOnlyThrough is recordTranscriptOnlyAt through door. A
// COMMUNICATE or completion entry goes through the synced door, so a
// delivered message or a terminal status survives a crash. It returns the
// write's error too, already reported as a warning.
func (s *Session) recordTranscriptOnlyThrough(turn schema.Turn, door transcript.Door, place transcript.Placement) (transcript.Record, error) {
	if turn.Timestamp.IsZero() {
		turn.Timestamp = s.sclock().Now().UTC()
	}
	rec, err := func() (transcript.Record, error) {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		return s.recordTranscriptLocked(turn, door, place)
	}()
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	s.surfaceTranscriptWarnings()
	return rec, err
}

// recordNotice records a presentational notice, the history form of a live
// notice a reader would otherwise lose on reload. A notice whose payload does
// not match schema.NoticeInfo.Validate()'s own contract is refused instead of
// recorded: the read side (internal/apptranscript/notice.go) would otherwise
// drop the mismatch silently.
func (s *Session) recordNotice(notice schema.NoticeInfo) {
	if err := notice.Validate(); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("invalid notice not recorded: %v", err)})
		return
	}
	_ = s.recordTranscriptOnlyAt(schema.Turn{Kind: schema.TurnNotice, Notice: &notice}, transcript.PlaceSession)
}

// deliverCommunicate delivers a communicate message: it is recorded as a
// COMMUNICATE entry first, and announced only once the entry is recorded, so a
// delivered message is never missing from history. A served session whose
// transcript does not record it fails closed and delivers nothing, returning
// the refusal; a session nobody serves announces it as it always has.
func (s *Session) deliverCommunicate(data events.CommunicateData) error {
	return s.deliverCommunicateWithAcceptance(data, false)
}

func (s *Session) deliverCommunicateWithAcceptance(data events.CommunicateData, acceptedReply bool) error {
	// A session that already failed closed refuses immediately: its
	// execution is being cancelled, but a tool call already in flight (this
	// one) can still reach delivery before that lands, and it must not
	// record or announce a message the session is refusing everything else
	// for.
	if refusal := s.failedClosedRefusal(); refusal != nil {
		s.announceFailClosed()
		return refusal
	}
	causal := s.activeCausalProvenance()
	var answerLinks []string
	if data.EndTurn {
		answerLinks = s.executionAwaitingAnswerLinks()
	}
	rec, err := s.recordTranscriptOnlyThrough(schema.Turn{Kind: schema.TurnCommunicate, AcceptedReply: acceptedReply, AnswerToTurnIDs: answerLinks, ConversationProvenance: s.activeConversationProvenance(), CausalKnown: true, Causal: causal, Authorship: s.roundTranscriptAuthorship(), Communicate: &schema.CommunicateInfo{CallID: data.CallID, EndTurn: data.EndTurn, AwaitAnswer: data.AwaitAnswer, Message: data.Message, EndReason: data.EndReason}}, transcript.DoorSynced, transcript.PlaceSession)
	if !rec.Recorded && s.servedByDaemon() {
		switch writer := s.attachedTranscript(); {
		case writer != nil && writer.Closed():
			// A closed writer is a session shutting down, not a writer
			// failure: refuse so the model is not told an unrecorded message
			// succeeded, but without the fail-closed diagnostic a genuine
			// writer failure gets.
			return errTranscriptClosed()
		case writer == nil:
			// No writer at all, recorded with no error (Record is nil-safe):
			// a genuine failure this call reached without the completion
			// path's attachedTranscript() != nil guard, since a synced write
			// must never be held for one to appear later.
			if refusal := s.failClosed(errors.New("a communicate message was not recorded: no transcript writer")); refusal != nil {
				s.announceFailClosed()
				return refusal
			}
		}
	}
	if retained := retainedUnsyncedError(err); retained != nil {
		s.settleRetainedUnsynced(retained, "a communicate message")
	} else if refusal := s.failClosedUnlessRecorded(rec, err, "a communicate message"); refusal != nil {
		s.announceFailClosed()
		return refusal
	}
	s.mu.Lock()
	s.noteAgentMessageLocked(data.Message)
	if !data.EndTurn {
		// A non-terminal update is not a result, but the delegate did reach its
		// parent; the missing-report reminder must not claim otherwise (#3734).
		s.comm.updated = true
	}
	s.mu.Unlock()
	// The recorded turn above retains causal; the live envelope gets its own
	// copy so a durable record and a delivered event never share one stamp.
	s.emitWithProvenance(data, provenance.Clone(causal))
	return nil
}

// highestClientMutationTurnSequence is the highest turn_m<N> sequence any of
// entries names, as its TurnID, StableTurnID or OwningTurnID; 0 when none does.
// A transcript holding copied turns (a fork's prefix) names sequences its own
// client-mutation store never reserved, and its next reservation must exceed
// them.
func highestClientMutationTurnSequence(entries iter.Seq2[int, transcript.Entry]) uint64 {
	var highest uint64
	for _, entry := range entries {
		turn := entry.Turn
		for _, name := range []string{turn.TurnID, turn.StableTurnID, turn.OwningTurnID} {
			if sequence, ok := clientMutationStartSequence(name); ok {
				highest = max(highest, sequence)
			}
		}
	}
	return highest
}
