package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/turn"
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
	if origin := s.questions.AwaitingOriginFor(s.execution.running, s.execution.turnID); origin != "" {
		s.execution.awaitingAnswerOriginTurnID = origin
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
	if _, ok := admission.StartSequence(name); ok {
		return name
	}
	return identifier.MustNewTurnID()
}

// beginExecution admits an execution named name (see executionTurnID) on the
// session's transcript, before any of its entries is recorded. The
// execution-started func and EventExecutionStarted learn its TurnID first.
func (s *Session) beginExecution(name string) {
	turnID := executionTurnID(name)
	s.mu.Lock()
	announced := s.sessionStarted
	s.conversation.BeginRun()
	s.execution = executionState{running: true, turnID: turnID, slotID: name, announced: announced, startedAt: s.sclock().Now()}
	// A turn already recorded runs again only when recovery reclaims it: it
	// reopens, and stays open until its next completion.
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
	s.attachedTranscript().BeginExecution(turnID, reopen)
	if reopen {
		var err error
		cut := s.failedClosed.cutTurn.Load()
		waited := cut != nil && cut.name == turnID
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
	s.recorder.NoteRecord(rec)
	if !rec.Recorded || rec.Turn.OriginalOrdinal != nil {
		// A fold's copy of an entry recorded earlier says nothing about the
		// execution running when the copy is written.
		return
	}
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
// that never recur (mintRunningTurnID) — those are inserted and never
// reclaimed, so the set grows with the session rather than staying bounded by
// its client turns. Reopen still answers correctly (every TurnID is unique);
// the cost is memory, slowly, over a very long session. Callers hold s.mu.
func (s *Session) noteRecordedExecutionLocked(turnID string) {
	if _, ok := admission.StartSequence(turnID); !ok {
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
// pending client work will run again: recovery reclaims those, they reopen, and
// the results their last round misses are recorded then. It also settles the
// client message of an execution that had ended. It runs while no execution
// does: at restore, after the writer is attached, and before such a stop ends.
// It tells failed what it could not record or save, and reports whether it
// recorded anything.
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
			if s.openPendingExecutions == nil {
				s.openPendingExecutions = map[string]bool{}
			}
			s.openPendingExecutions[turnID] = true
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

// turnsPendingWork names the turns the client-mutation store still owes a
// run, which restart recovery reclaims under the same TurnID.
func (s *Session) turnsPendingWork() map[string]bool {
	pending := map[string]bool{}
	if s.clientMutations == nil {
		return pending
	}
	for _, execution := range s.clientMutations.Committed().PendingExecutions {
		if execution.TurnID != "" {
			pending[execution.TurnID] = true
		}
	}
	return pending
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
			if sequence, ok := admission.StartSequence(name); ok {
				highest = max(highest, sequence)
			}
		}
	}
	return highest
}

type exhaustedBudget string

const (
	exhaustedBudgetTurns               exhaustedBudget = "max_turns"
	exhaustedBudgetToolRounds          exhaustedBudget = "max_tool_rounds_per_input"
	exhaustedBudgetServerContinuations exhaustedBudget = "max_server_continuations"
)

type budgetExhaustionError struct {
	Budget    exhaustedBudget
	Limit     int
	Resumable bool
}

func (e *budgetExhaustionError) Error() string {
	return fmt.Sprintf("%s exhausted at limit %d", e.Budget, e.Limit)
}

func (e *budgetExhaustionError) reason() string {
	switch e.Budget {
	case exhaustedBudgetTurns:
		return "turn_budget_exhausted"
	case exhaustedBudgetServerContinuations:
		return "server_continuation_budget_exhausted"
	default:
		return "tool_round_budget_exhausted"
	}
}

func budgetExhaustionFromError(err error) (*budgetExhaustionError, bool) {
	var exhausted *budgetExhaustionError
	if !errors.As(err, &exhausted) {
		return nil, false
	}
	return exhausted, true
}

// emitBudgetExhaustionFailure persists and emits a mid-turn budget exhaustion as
// a terminal TurnFailure, so a returning client sees why the turn ended and can
// offer retry instead of only learning it from a daemon log. Cause.Kind carries
// the typed reason so consumers can branch on it rather than the message.
func (s *Session) emitBudgetExhaustionFailure(exhausted *budgetExhaustionError) {
	data := delivery.ErrorDataFromError(exhausted)
	data.Cause = &events.ErrorCause{Kind: exhausted.reason()}
	s.emitTurnFailure(data)
}

func (s *Session) queueTurnBudgetWarning() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg.MaxTurns <= 0 || s.turnBudgetWarningEmitted {
		return
	}
	text, ok := turn.TurnBudgetWarning(
		s.cfg.MaxTurns,
		s.turns,
		s.cfg.spawn.parentSessionID != "" || s.restoredMetaIsSubagent,
	)
	if !ok {
		return
	}
	s.inbox.AppendSteering(steeringMessage{Text: text})
	s.turnBudgetWarningEmitted = true
}

// recordedRound is the last model round of an execution, as its transcript
// entries tell it.
type recordedRound struct {
	started   time.Time
	assistant schema.Turn
	// messages are the round's COMMUNICATE entries, in delivery order.
	messages []schema.Turn
	// unresolved are the round's calls with no recorded result.
	unresolved []llm.ToolCallData
	// draft is whether the round's results hold its answer for a Stop hook.
	draft bool
	// over is whether a reopen marker or a recorded failure followed the
	// round, so that nothing in it ended the turn.
	over bool
	// spent is how many rounds with calls the execution recorded, this one
	// included.
	spent int
}

// lastRecordedRounds reads the last model round of every execution unsettled
// names, and which of them have their completion. A reopen marker takes the
// completion before it back.
func lastRecordedRounds(entries iter.Seq2[int, transcript.Entry], unsettled map[string]bool) (rounds map[string]*recordedRound, ended map[string]bool) {
	rounds, ended = map[string]*recordedRound{}, map[string]bool{}
	started := map[string]time.Time{}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Format == 0 || turn.OriginalOrdinal != nil || !unsettled[turn.TurnID] {
			continue
		}
		if started[turn.TurnID].IsZero() || turn.Kind == schema.TurnReopen {
			started[turn.TurnID] = turn.Timestamp
		}
		if turn.Kind == schema.TurnReopen || turn.Kind == schema.TurnCompletion {
			ended[turn.TurnID] = turn.Kind == schema.TurnCompletion
		}
		round := rounds[turn.TurnID]
		switch {
		case turn.Kind == schema.TurnAssistant:
			next := &recordedRound{started: started[turn.TurnID], assistant: turn, unresolved: conversation.AssistantToolCalls(turn.Message)}
			if round != nil {
				next.spent = round.spent
			}
			if len(next.unresolved) > 0 {
				next.spent++
			}
			rounds[turn.TurnID] = next
		case round == nil:
		case turn.Kind == schema.TurnReopen || turn.Kind == schema.TurnFailure:
			round.over = true
		case turn.Kind == schema.TurnCommunicate && turn.Communicate != nil:
			round.messages = append(round.messages, turn)
		case turn.Kind == schema.TurnToolResults:
			for _, part := range turn.Message.Content {
				if part.ToolResult == nil {
					continue
				}
				round.unresolved = slices.DeleteFunc(round.unresolved, func(call llm.ToolCallData) bool { return call.ID == part.ToolResult.ToolCallID })
				if state, ok := schema.DecodeCommunicateToolState(part.ToolResult.ToolState); ok && state.BoundaryPending {
					round.draft = true
				}
			}
		}
	}
	return rounds, ended
}

// answer is the entry that gave the round's final answer, or nil when the turn
// was not over: the round only reported progress, a Stop hook (stopHook tells
// whether one is configured) had yet to decide on the answer, a question asked
// beside it may never have been posted, or the turn failed or reopened after
// the round. What a Stop hook decided is recorded with the completion alone, so
// an answer it had allowed counts as undecided until then.
func (r *recordedRound) answer(stopHook bool, canonicalName func(string) string) *schema.Turn {
	if r.over {
		return nil
	}
	for _, call := range r.unresolved {
		if canonicalName(call.Name) == askUserToolName {
			return nil
		}
	}
	if r.assistant.AcceptedReply {
		return &r.assistant
	}
	for i, message := range r.messages {
		if !message.Communicate.EndTurn {
			continue
		}
		// An answer that waits for the user goes to no Stop hook, and a hook's
		// own replacement answer has already been decided on.
		if message.Communicate.AwaitAnswer || message.AcceptedReply || !stopHook && !r.draft {
			return &r.messages[i]
		}
		return nil
	}
	return nil
}

// results is the tool-results message the crash cut off. A delivered message
// gets the result its call would have returned: only the first that ended the
// turn was accepted as its answer. Any other call's outcome is unknown.
func (r *recordedRound) results(canonicalName func(string) string) llm.Message {
	message := conversation.SyntheticToolResultsTurn(r.unresolved).Message
	answered := false
	for _, delivered := range r.messages {
		info := delivered.Communicate
		accepted := !info.EndTurn || !answered
		answered = answered || info.EndTurn
		for _, part := range message.Content {
			if part.ToolResult.ToolCallID != info.CallID {
				continue
			}
			next := tool.CommunicateNextSendAndContinue
			if info.AwaitAnswer {
				next = tool.CommunicateNextSendAndAwaitAnswer
			} else if info.EndTurn {
				next = tool.CommunicateNextSendAndEndTurn
			}
			verdict := toolexec.CommunicateVerdict{Next: next, Accepted: accepted, Inbox: []string{}}
			output, state := verdict.Encode()
			// A turn that runs on did not end with this answer. Its completion
			// names the one it does end with.
			state.BoundaryPending = r.over && accepted && info.EndTurn && !info.AwaitAnswer
			toolState, _ := json.Marshal(state)
			*part.ToolResult = llm.ToolResultData{
				ToolCallID: info.CallID,
				Name:       canonicalName(part.ToolResult.Name),
				Content:    output,
				ToolState:  toolState,
			}
		}
	}
	return message
}

// settleEndedInputs settles the client message of every turn ended names, whose
// completion the transcript holds: that turn is over, and only the disk kept
// its message owed.
func (s *Session) settleEndedInputs(ended map[string]bool, failed func(error)) {
	for _, turnID := range slices.Sorted(maps.Keys(ended)) {
		if !ended[turnID] {
			continue
		}
		if _, err := s.settleEndedInput(turnID); err != nil {
			failed(unfinishedAnswer(err))
		}
	}
}

// finishAnsweredExecutions finishes every open execution whose final answer the
// transcript holds in its last round: the user has that answer, so running the
// turn again would give another. It marks each closed in executions and reports
// whether it recorded anything.
//
// A client message's work is settled before the entries that finish its turn
// are written, as when a turn ends normally: a crash in between leaves an open
// execution that owes no run, which the next restore finishes the same way. A
// turn an accepted Stop names stays the Stop's to end.
func (s *Session) finishAnsweredExecutions(rounds map[string]*recordedRound, executions map[string]bool, failed func(error)) bool {
	recorded := false
	for _, turnID := range slices.Sorted(maps.Keys(rounds)) {
		if !executions[turnID] {
			continue
		}
		round := rounds[turnID]
		answer := round.answer(s.hasReplyStopHook(), s.canonicalToolName)
		if answer == nil {
			continue
		}
		settled, err := s.settleEndedInput(turnID)
		if err != nil {
			failed(unfinishedAnswer(err))
		}
		if !settled {
			continue
		}
		executions[turnID] = false
		wrote, err := s.recordAnsweredTurnEnd(turnID, round, answer)
		if err != nil {
			failed(unfinishedAnswer(err))
		}
		recorded = recorded || wrote
	}
	return recorded
}

func unfinishedAnswer(err error) error {
	return fmt.Errorf("finishing an answered turn failed: %w", err)
}

// settleEndedInput retires the client message turnID ran for, if any. It
// reports false when the turn is not this recovery's to finish: a Stop names
// it, or its message is still in another state than running. A settled message
// the disk refused to save is an error beside true.
func (s *Session) settleEndedInput(turnID string) (bool, error) {
	if s.clientMutations == nil {
		return true, nil
	}
	snapshot := s.clientMutations.Snapshot()
	if stopEndsTurn(snapshot, turnID) {
		return false, nil
	}
	for id, pending := range snapshot.PendingExecutions {
		if pending.TurnID != turnID {
			continue
		}
		if !s.clientMutationUserTranscriptIncorporated(id, turnID) {
			return false, nil
		}
		if _, err := s.completeClientMutationTurnWithState(id, "terminal"); err != nil {
			return errors.Is(err, mutationstore.ErrUnsaved), err
		}
	}
	return true, nil
}

// stopEndsTurn reports whether an accepted Stop ends turnID: its fence names
// the turn, or it has already settled the turn's message as interrupted, which
// comes before the turn's completion is recorded. The Stop's own record proves
// nothing: a message it put back on the queue runs again under the same name.
func stopEndsTurn(snapshot mutationstore.Snapshot, turnID string) bool {
	if snapshot.InterruptFence != nil && snapshot.InterruptFence.ExpectedTurnID == turnID {
		return true
	}
	for _, record := range snapshot.Journal {
		if record.StableTurnID == turnID && record.ExecutionState == "interrupted" &&
			(record.Method == mutationstore.MethodStart || record.Method == mutationstore.MethodQueue) {
			return true
		}
	}
	return false
}

// recordAnsweredTurnEnd records what the crash cut off after answer: the
// round's missing tool results, while they can still follow it, and the
// completion, which carries the time the answer was given. It reports whether it
// recorded anything.
func (s *Session) recordAnsweredTurnEnd(turnID string, round *recordedRound, answer *schema.Turn) (recorded bool, err error) {
	recorded, err = s.recordMissingResults(turnID, round)
	if err != nil && !recorded {
		return false, err
	}
	message := lastAgentText(answer.Message)
	if answer.Communicate != nil {
		message = answer.Communicate.Message
	}
	s.mu.Lock()
	s.noteAgentMessageLocked(message)
	if answer.Timestamp.After(s.lastTurnEndedAt) {
		s.lastTurnEndedAt = answer.Timestamp
	}
	s.mu.Unlock()
	rec, err := s.recordInTurn(turnID, schema.Turn{Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{
		Status:      schema.TurnCompleted,
		CompletedAt: answer.Timestamp,
		DurationMS:  max(answer.Timestamp.Sub(round.started).Milliseconds(), 0),
	}})
	return recorded || rec.Recorded, err
}

// resumeCutOffRound goes on from the last round turnID recorded before it was
// cut short, its reopen marker being recorded: the rounds it ran stay spent, and
// every call that round left without a result gets one. The marker comes first,
// so readers know that the call's run had ended and the result only explains it.
// A crash in between leaves the round as it was, and the next restore finds the
// same calls again. It returns the error of a write that did not record them.
func (s *Session) resumeCutOffRound(turnID string) error {
	s.mu.Lock()
	round := s.cutOffRounds[turnID]
	delete(s.cutOffRounds, turnID)
	if round != nil {
		s.execution.spentRounds = round.spent
	}
	s.mu.Unlock()
	if round == nil {
		return nil
	}
	round.over = true
	_, err := s.recordMissingResults(turnID, round)
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// recordMissingResults records a result for every call of round that has none,
// and reports whether it did.
//
// A result can only be recorded while it still follows its round in the model's
// history. Behind any other turn, a reload would hand the provider a result
// without its call, so such a round keeps the history repair's stand-in alone.
func (s *Session) recordMissingResults(turnID string, round *recordedRound) (recorded bool, err error) {
	if len(round.unresolved) == 0 {
		return false, nil
	}
	callID := round.unresolved[0].ID
	s.mu.Lock()
	follows := s.toolResultStandInLocked(callID, true) >= 0
	s.mu.Unlock()
	if !follows {
		return false, nil
	}
	rec, err := s.recordInTurn(turnID, s.newToolResultsTurn(round.results(s.canonicalToolName)))
	if rec.Recorded {
		s.replaceToolResultStandIn(callID, rec.Turn)
	}
	return rec.Recorded, err
}

// replaceToolResultStandIn puts a recorded tool-results turn where the history
// repair stood in for it, behind the last assistant turn, so the model reads
// the outcomes the transcript holds.
func (s *Session) replaceToolResultStandIn(callID string, recorded schema.Turn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at := s.toolResultStandInLocked(callID, false); at >= 0 {
		s.history[at] = recorded
		s.bumpHistoryRevisionLocked()
	}
}

// toolResultStandInLocked is the place in history of the tool results that
// answer callID behind the last assistant turn, or -1. With latest, nothing
// that ends a tool round may follow them. Callers hold s.mu.
func (s *Session) toolResultStandInLocked(callID string, latest bool) int {
	for i, turn := range slices.Backward(s.history) {
		switch {
		case turn.Kind == schema.TurnToolResults && slices.ContainsFunc(turn.Message.Content, func(part llm.ContentPart) bool {
			return part.ToolResult != nil && part.ToolResult.ToolCallID == callID
		}):
			return i
		case turn.Kind == schema.TurnAssistant || latest && !conversation.KeepsToolRoundOpen(turn.Kind):
			return -1
		}
	}
	return -1
}

// A turn's identity has one owner: whatever opened it. A client's turn/start
// and a queued message claimed off the input queue arrive already named — the
// reservation before the turn runs is what makes them retry-safe across a
// crash. Everything else — a goal continuation, a job or delegate
// notification wake — is named here, so the id the daemon publishes is always
// an id the mutation preconditions accept, and Steer, Send and Stop work on
// every turn rather than only on the ones a client started.
//
// The id is minted, never adopted. An ActiveTurnID this call did not write
// belongs to a mutation that is about to run; taking it would let a Stop
// aimed at that mutation cancel this turn instead, and mark a message the
// user sent — and the session never ran — "interrupted".

// servedByDaemon reports whether a daemon is draining this session's events,
// which is the same thing as "a client can address this session's turns".
// ConsumeEventsLossless is the only writer of the flag and has only root-path
// callers, so in-process subagents and one-shot CLI runs read false.
//
// It gates both halves of naming a turn: whether to reserve a durable id at
// all, and whether to announce the turn on the wire. A session no client
// watches needs neither, and paying for them would put a durable write on
// every delegate wake.
func (s *Session) servedByDaemon() bool {
	return s.stream.hasConsumer()
}

// turnNameRefusal says WHY mintRunningTurnID declined to name a turn. An empty
// id alone conflates three situations that want three different answers from
// the caller: a name another mutation is running will be handed back, a store
// that would not take the write says nothing at all about the name, and a
// session nobody serves never wanted one. Collapsing the middle case into the
// others is what let a failing disk read as a stale name (kata ajg5).
type turnNameRefusal int

const (
	// turnNameMinted is the non-refusal: an id was taken.
	turnNameMinted turnNameRefusal = iota
	// turnNameUnserved: no daemon drains this session, so no client can address
	// its turns and none needs a durable name. Not a failure.
	turnNameUnserved
	// turnNameHeld: another mutation owns the slot. Whether THIS name comes
	// back is a separate question (runningTurnNameHasOwner); that it is held
	// is what this reports.
	turnNameHeld
	// turnNameFenced: an accepted interrupt is already ending a turn. Distinct
	// from turnNameHeld because a fence over a turn the daemon never named
	// carries the EMPTY name that turn had, so runningTurnNameHasOwner -- which
	// asks about ActiveTurnID alone -- answers false for it. Collapsing the two
	// sent a Stop pressed on an unnamed turn into the stale-name arm, which
	// warns and does not re-arm; the fence clears two durable writes later.
	turnNameFenced
	// turnNameStoreFailed: the durable store could not be opened or written.
	// The name may be perfectly free; nobody can tell from here.
	turnNameStoreFailed
)

// mintRunningTurnID names the turn that is about to run and records it as the
// durable authority, or returns "" when this turn must run unnamed, with the
// reason. The caller carries the id to the turn's opening event; "" there means
// the daemon could not name this turn.
func (s *Session) mintRunningTurnID() (string, turnNameRefusal) {
	// A session nobody serves has no client to name a turn to. In-process
	// subagents share the parent's StateDir (subagents.go), so this gate is
	// the difference between a durable write per delegate wake and none.
	if !s.servedByDaemon() {
		return "", turnNameUnserved
	}
	if err := s.ensureClientMutationStore(); err != nil {
		s.warnStoreUnhealthyOnce(fmt.Sprintf("open client mutation store: %v", err))
		return "", turnNameStoreFailed
	}
	var turnID string
	refusal := turnNameMinted
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		// Both refusals mirror every other durable entry point: an interrupt
		// is already ending a turn, or a mutation already owns the slot.
		// Running unnamed is the pre-existing behaviour for this turn kind, so
		// refusing costs nothing that was not already lost. Which one it was is
		// carried out because the caller waits differently for each.
		if snapshot.InterruptFence != nil {
			refusal = turnNameFenced
			return nil
		}
		if snapshot.ActiveTurnID != "" {
			refusal = turnNameHeld
			return nil
		}
		var record mutationstore.Record
		admission.ReserveTurnID(snapshot, &record)
		snapshot.ActiveTurnID = record.StableTurnID
		turnID = record.StableTurnID
		refusal = turnNameMinted
		return nil
	}); err != nil {
		s.warnStoreUnhealthyOnce(fmt.Sprintf("name running turn failed: %v", err))
		return "", turnNameStoreFailed
	}
	// The store took a write, so the next failure is news again.
	s.clearStoreUnhealthyWarning()
	return turnID, refusal
}

// warnStoreUnhealthyOnce reports a client-mutation-store failure at most once
// per unhealthy episode, and clearStoreUnhealthyWarning ends the episode on the
// next write the store accepts.
//
// The latch exists because this warning is on a retry loop. s.emit for
// EventWarning fires the user's Notification hook unconditionally
// (session_events.go's emitWithProvenance), unlike emitDiagnosticWarning, so a
// store that is permanently unwritable -- a read-only mount, a full disk, a
// deleted state dir -- otherwise costs a thread-visible warning AND a hook
// subprocess on every retry for the life of the daemon. The diagnostic is worth
// saying; it is worth saying once, and the hook is what makes repeating it
// expensive rather than merely noisy.
func (s *Session) warnStoreUnhealthyOnce(message string) {
	s.turnNameRetryMu.Lock()
	alreadyWarned := s.turnNameStoreUnhealthy
	s.turnNameStoreUnhealthy = true
	s.turnNameRetryMu.Unlock()
	if alreadyWarned {
		return
	}
	s.emit(events.WarningData{Message: message})
}

func (s *Session) clearStoreUnhealthyWarning() {
	s.turnNameRetryMu.Lock()
	s.turnNameStoreUnhealthy = false
	s.turnNameRetryMu.Unlock()
}

// scheduleRunningTurnNameRetry arms ONE paced wake for a notification that
// stood down because it could not name its turn.
//
// It replaces the immediate notify() that stand-down used to fire. That kick
// was a hot loop for as long as its condition held: the serve loop reads the
// wake, finds the name still unavailable, stands down and kicks again. The
// condition was assumed to be brief -- a client turn/start that would finish
// and hand the name back -- but a mutation store failing writes holds it
// indefinitely, because the pending turn can then neither be claimed nor
// released. The guard that was supposed to catch a name nobody would return
// (runningTurnNameHasOwner) reads such a turn as owned, so it passes.
//
// The wake stays guaranteed rather than best-effort; only its timing changes.
// Stand-downs coalesce into the one armed timer, and each firing that does not
// clear the condition doubles the delay to the same ceiling job notifications
// use, so a persistently unhappy disk costs a wake every few seconds instead of
// a full core.
func (s *Session) scheduleRunningTurnNameRetry(ceiling time.Duration) {
	s.turnNameRetryMu.Lock()
	if s.turnNameRetry.Active() {
		s.turnNameRetryMu.Unlock()
		return
	}
	delay, generation := s.turnNameRetry.Arm()
	s.turnNameRetryMu.Unlock()
	s.sclock().AfterFunc(delay, func() {
		s.turnNameRetryMu.Lock()
		if !s.turnNameRetry.Fire(generation) {
			s.turnNameRetryMu.Unlock()
			return
		}
		s.turnNameRetry.Settle(true, delay, ceiling)
		s.turnNameRetryMu.Unlock()
		s.notify()
	})
}

// resetRunningTurnNameRetry drops the backoff and cancels any armed retry once
// a wake has been named. Bumping the generation is what stops an already-armed
// timer firing a wake nothing is waiting for.
func (s *Session) resetRunningTurnNameRetry() {
	s.turnNameRetryMu.Lock()
	s.turnNameRetry.Reset()
	s.turnNameRetryMu.Unlock()
}

// runningTurnNameHasOwner reports whether a pending client mutation owns the
// name currently held -- which is the same thing as "somebody is going to run
// that turn and then release it".
//
// It is the live reading of the rule forgetRunningTurnNoOneOwns applies at
// load: a name no pending execution claims belongs to a turn that will never
// finish, because there is nothing left to finish it. A caller that wants to
// wait for the name must not wait on one of those.
func (s *Session) runningTurnNameHasOwner() bool {
	if s.clientMutations == nil {
		return false
	}
	snapshot := s.clientMutations.Committed()
	if snapshot.ActiveTurnID == "" {
		return false
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.TurnID == snapshot.ActiveTurnID {
			return true
		}
	}
	return false
}

// turnNameReleaseResult says what became of a release of the running turn's
// name. A write the store refused has stranded a name that names a dead turn,
// a slot this turn does not own has stranded nothing, and a released name is
// the ordinary end of a turn -- three situations the caller cannot tell apart
// from the durable slot alone once the write is over.
type turnNameReleaseResult int

const (
	// turnNameReleased: the slot named this turn and no longer does.
	turnNameReleased turnNameReleaseResult = iota
	// turnNameReleaseNoop: this turn ran unnamed, or the slot already names
	// another mutation's turn. Nothing of this turn's was in the slot, so a
	// store that refused the write left nothing behind.
	turnNameReleaseNoop
	// turnNameReleaseStoreFailed: the slot still names this turn because the
	// durable store would not take the write. Every later turn on the session
	// is refused against that name until it is cleared.
	turnNameReleaseStoreFailed
)

// releaseRunningTurnID clears an id minted by mintRunningTurnID. It is a
// no-op for any other id, so a turn that ended after a client mutation took
// the slot cannot clear that mutation's identity out from under its own
// settle path.
//
// A store that refuses the write is the case that strands the session. The id
// left in the slot names a turn that is already over, and what would take the
// slot next waits behind it -- mintRunningTurnID answers turnNameHeld and no
// steering carrier is claimed -- while the only thing that clears such a name,
// forgetRunningTurnNoOneOwns, runs at load and nowhere else. So the write is
// re-attempted rather than dropped (kata fbmy).
func (s *Session) releaseRunningTurnID(turnID string) turnNameReleaseResult {
	if turnID == "" || s.clientMutations == nil {
		return turnNameReleaseNoop
	}
	clearing := false
	err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		if snapshot.ActiveTurnID != turnID {
			return nil
		}
		snapshot.ActiveTurnID = ""
		clearing = true
		return nil
	})
	if !clearing {
		// The closure decides this before the write is attempted, so the answer
		// holds either way: nothing of this turn's was in the slot, and a
		// refused write therefore stranded nothing to retry.
		//
		// It also ends any strand that WAS outstanding. The slot holding some
		// other id means the name this session was stuck on is gone -- an
		// interrupt cleared it mid-unwind and a client mutation claimed it
		// (session_client_mutation.go's compare-and-clear note) -- so the
		// budget belongs to whatever fails next, not to that.
		s.clearRunningTurnReleaseRetry()
		return turnNameReleaseNoop
	}
	if err != nil {
		s.warnStoreUnhealthyOnce(fmt.Sprintf("release running turn failed: %v", err))
		s.scheduleRunningTurnReleaseRetry(turnID)
		return turnNameReleaseStoreFailed
	}
	// The store took a write, so the next failure is news again.
	s.clearStoreUnhealthyWarning()
	s.clearRunningTurnReleaseRetry()
	return turnNameReleased
}

// scheduleRunningTurnReleaseRetry arms ONE paced re-attempt of a release write
// the store refused, or -- once the budget is spent -- says so and stops.
//
// It re-attempts the WRITE, which is what separates it from
// scheduleRunningTurnNameRetry. Mint runs on every wake, so re-waking the serve
// loop is enough to re-enter it; release runs once, in the unwind of the turn
// that held the name, and nothing re-enters it. A wake would find the name
// still held and stand down again.
//
// The delay doubles to the ceiling job notifications use, and the budget is
// finite. Unlike the stand-down's re-wake, which can poll a broken mount
// forever because each poll costs only a wake, this loop is holding a name no
// later turn can take, so it has to end in an answer.
func (s *Session) scheduleRunningTurnReleaseRetry(turnID string) {
	s.releaseRetryMu.Lock()
	if s.runningTurnReleaseRetry.attempts >= runningTurnReleaseRetryLimit {
		s.releaseRetryMu.Unlock()
		// Reset the budget so a later episode -- the slot cleared by the
		// interrupt path, then a new turn's release hits a failing store -- gets
		// its full retry count rather than inheriting this one's exhaustion. The
		// name this episode stranded is still held; the reset is for whatever
		// fails next, not for this name.
		s.clearRunningTurnReleaseRetry()
		// Loud, not diagnostic: the name is still held, and nothing in this
		// process clears it. forgetRunningTurnNoOneOwns drops an ActiveTurnID no
		// pending execution claims at daemon load, so that is the event the
		// warning names, not a "session restart".
		s.emit(events.WarningData{
			Message: fmt.Sprintf(
				"running turn %s could not be released after %d attempts; this session refuses every later turn until the daemon restarts (the stale turn name is cleared at daemon load)",
				turnID, runningTurnReleaseRetryLimit),
		})
		return
	}
	s.runningTurnReleaseRetry.attempts++
	delay, generation := s.runningTurnReleaseRetry.Arm()
	s.runningTurnReleaseRetry.Settle(true, delay, backoff.MaxDelay)
	s.releaseRetryMu.Unlock()

	s.sclock().AfterFunc(delay, func() {
		s.releaseRetryMu.Lock()
		current := s.runningTurnReleaseRetry.Fire(generation)
		s.releaseRetryMu.Unlock()
		if !current {
			return
		}
		if s.releaseRunningTurnID(turnID) != turnNameReleased {
			return
		}
		// The name is free again, and nothing else will notice: whatever stood
		// down for it is waiting out a backoff of its own -- as long as
		// turnNameStoreRetryMaxDelay -- with no way to learn that the answer
		// changed early. The steering carrier's claim refused the taken slot
		// too (admission.SteeringCarrierRailOpen); the wake carries what it held back.
		s.wakeForPendingSteering()
		s.notify()
	})
}

// clearRunningTurnReleaseRetry drops the backoff and strands any armed
// re-attempt once there is no longer a name of this turn's stuck in the slot.
// Bumping the generation is what stops a timer already in flight writing again
// behind it.
func (s *Session) clearRunningTurnReleaseRetry() {
	s.releaseRetryMu.Lock()
	s.runningTurnReleaseRetry.Reset()
	s.runningTurnReleaseRetry.attempts = 0
	s.releaseRetryMu.Unlock()
}
