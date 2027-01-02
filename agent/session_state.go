package agent

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// SessionState represents the current lifecycle state of a session. It is the
// declared session machine in appwire, which also owns the legal edges.
type SessionState = appwire.SessionState

const (
	// SessionIdle indicates the session is not currently processing.
	SessionIdle = appwire.SessionStateIdle
	// SessionProcessing indicates the session is actively processing.
	SessionProcessing = appwire.SessionStateActive
	// SessionAwaiting indicates the session is resting on its human partner:
	// either an unanswered ask_user question, or a
	// communicate(next="send_and_await_answer") reply waiting on a free-form
	// answer or action. An ordinary reply or quiet yield rests idle.
	// The string must stay byte-equal to appwire.ThreadStatusAwaiting
	// ("awaiting"): every status pass-through switch on the wire journey
	// defaults unrecognized strings to idle, so changing this string would
	// silently downgrade an awaiting session to idle across AppWire, the roster,
	// and the NeedsYou tier.
	SessionAwaiting = appwire.SessionStateAwaiting
	// SessionClosed indicates the session has been closed.
	SessionClosed = appwire.SessionStateClosed
)

// State returns the current session state.
func (s *Session) State() SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// awaitingDrainGates samples the two resting-awaiting drain-ladder gates under
// one lock so a concurrent transition cannot land between them:
//   - askAwaiting: unresolved ask_user question (including a legacy restored
//     unparseable ask round that rests SessionAwaiting without awaitingAnswer);
//     holds both notifications and goal continuations.
//   - awaitingAnswer: communicate(next="send_and_await_answer") pause; holds
//     goal continuations while still allowing notifications to wake the turn.
func (s *Session) awaitingDrainGates() (askAwaiting, awaitingAnswer bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.DrainGates(s.state == SessionAwaiting)
}

// hasPendingAskOrAnswer reports whether either human-wait boundary (an
// unresolved ask_user question or an awaited communicate answer) is active,
// sampling both under one lock.
func (s *Session) hasPendingAskOrAnswer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.HasPendingAskOrAnswer()
}

// WireState is the externally-reported session state: restingWireState, with
// one override. A resting session (idle, or resting on a failed turn) with
// undelivered job notifications or claimable queued input reads as "active",
// because work the session owns can start its next turn without user input. A
// queue parked by a Stop is not claimable and reads as resting -- nothing will
// move it until the user acts (kata wms7). News for an idle delegate counts
// when the delegate can be woken for it now, so not while a Stop holds it back,
// and the session's own news not while a hook-stopped prompt does.
// Live child activity belongs to the child's wire state, not the settled
// parent's, also while the child has news unread.
// Work a stopped session holds (failClosed) cannot start until the stop ends, so
// the session reads as resting until then.
//
// Precedence: the override raises a resting state ONLY. A session awaiting
// its user projects as awaiting even with autonomy in flight: a session that
// asked its user (ask-user-question design) cannot proceed without them, and
// masking the question as "working" would deadlock, since the wakes that
// could move the session are gated behind the very answer the user was never
// told to give. TestWireState_AwaitingOutranksAutonomy pins this.
func (s *Session) WireState() string {
	state := s.restingWireState()
	if appwire.IsRestingThreadStatus(state) && s.failedClosedRefusal() == nil && s.sessionWorkPending() {
		return string(SessionProcessing)
	}
	return state
}

// restingWireState is State() with one substitution: a session resting on a
// failed turn publishes appwire.ThreadStatusSystemError, which every client
// shows as Failed. It rests on a failed turn when it is idle, or awaiting with
// no pending question, and its history ends in a recorded turn failure
// (restingFailureLocked). A pending question keeps awaiting: answering it
// is what moves the session, and the failure stays readable in the
// transcript. The next turn to start ends the failure, since it records a
// turn-bearing entry; an interrupt never records a failure at all.
//
// It reads state, the pending asks and the history under one lock, and
// restore rebuilds all three from the transcript, so a restored session
// derives the answer the live session published. RestoreSession stamps
// WireState (this state plus the work-pending override) on its SessionStart
// event, and serve publishes the same WireState before the first turn, so the
// bridge and the synchronous startup write agree (#251).
func (s *Session) restingWireState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, failed := s.restingFailureLocked(); failed {
		return appwire.ThreadStatusSystemError
	}
	return string(s.state)
}

// RestingFailure summarizes the failed turn the session rests on for its row's
// why line (S1c): the failure's headline and its structured cause, never its
// message, which can quote a provider's error body. It reads what
// restingWireState reads, under the same one hold, so it is present only while
// the session publishes systemError, and a restored session summarizes the
// failure the live one did. It is nil when the session rests on no failed
// turn, or when the failure recorded no diagnostic (a legacy entry): the row
// still reads Failed, and there is nothing more to say.
//
// While a model call waits out a usage limit (session_quota_wait.go) the
// session is busy in its turn, not resting, and this is that limit's summary
// instead: the failure the call met, and when it resumes by itself.
func (s *Session) RestingFailure() *appwire.ThreadFailure {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quotaWait != nil {
		return appwire.CloneThreadFailure(&s.quotaWait.failure)
	}
	turn, failed := s.restingFailureLocked()
	if !failed || turn.Error == nil {
		return nil
	}
	failure := &appwire.ThreadFailure{Title: appwire.Excerpt(turn.Error.Title, appwire.MaxFailureTitleRunes)}
	if cause := turn.Error.Cause; cause != nil {
		failure.Cause = &appwire.DiagnosticCause{Kind: cause.Kind, Provider: cause.Provider, Model: cause.Model, Status: cause.Status}
	}
	if failure.Title == "" && failure.Cause == nil {
		return nil
	}
	return failure
}

// restingFailureLocked is the recorded turn failure the session rests on: it is
// idle, or awaiting with no pending question, and its history ends in the
// failure (historyTurnFailure). The caller holds s.mu.
func (s *Session) restingFailureLocked() (schema.Turn, bool) {
	resting := s.state == SessionIdle || s.state == SessionAwaiting
	if !resting || s.questions.HasQuestions() {
		return schema.Turn{}, false
	}
	return historyTurnFailure(s.history)
}

// historyTurnFailure returns the recorded turn failure the history ends in,
// when its last turn-bearing record is one (a TurnFailure, written by
// emitTurnFailure and emitSteeringCarrierTurnFailure): the session's last turn
// failed and no turn has started since. A turn-bearing record is one a turn
// writes as it runs: user input, steering (the interrupt marker included), an
// assistant response, tool results. Bookkeeping records (TurnSystem,
// TurnCheckpoint, TurnSummary, TurnModelSwitch, TurnHookCompleted,
// TurnEnvironment, TurnNotesContext, TurnMemoryContext,
// TurnAttentionResolution) are skipped, so a model switch or a hook line
// after the failure leaves the session failed.
func historyTurnFailure(history []schema.Turn) (schema.Turn, bool) {
	for i := range slices.Backward(history) {
		switch history[i].Kind {
		case schema.TurnFailure:
			return history[i], true
		case schema.TurnUserInput, schema.TurnSteering, schema.TurnAssistant, schema.TurnTool, schema.TurnToolResults:
			return schema.Turn{}, false
		}
	}
	return schema.Turn{}, false
}

// sessionWorkPending reports whether work owned by this session can resume it
// without user input. Child activity is excluded because it is projected on
// the child session, while its eventual notification is included once queued.
// A start that waits behind leftover steering counts, though the steering's
// turn has to run before it can.
func (s *Session) sessionWorkPending() bool {
	return s.nonMutationWorkPending() || s.hasRunnableClientMutationStart() || s.hasWakeableClientMutationStart()
}

func (s *Session) nonMutationWorkPending() bool {
	return s.pendingQueueDepth() > 0 || s.hasPendingDelegateDeliveries() || s.hasPendingDelegateAttentionArmRetry() || (s.jobManager != nil && s.jobManager.hasPendingStableWatchSettlementRetry()) || s.notificationWakeOwed()
}

// notificationWakeOwed reports whether a notification wake has something to pass
// on: a report for this session, news for one of its delegates, or the notice of
// a job or a watch. Whoever sends such a wake for work already owed, or sends one
// again that was turned away, asks this.
//
// A prompt that a hook kept from the model (hookStoppedTheInput) holds back what
// takes a turn of this session, because the model would read the prompt in that
// turn. It waits for the person's next input.
func (s *Session) notificationWakeOwed() bool {
	return s.delegateController.watchRunWakeOwed(s) || s.delegateAttentionWakeOwed() || !s.hookStoppedTheInput() && (s.pendingRootDelegateAttention() || s.peekNotifications() > 0)
}

// endsWithStoppedPrompt reports whether the last thing said in entries is a message
// that a hook kept from the model: its turn completed without a reply.
func endsWithStoppedPrompt(entries *transcript.Entries) bool {
	completed := false
	for _, entry := range entries.Backward() {
		switch turn := entry.Turn; turn.Kind {
		case schema.TurnUserInput:
			return completed
		case schema.TurnAssistant, schema.TurnFailure:
			return false
		case schema.TurnCompletion:
			if completed = turn.Completion.Status == schema.TurnCompleted; !completed {
				return false
			}
		}
	}
	return false
}

// delegateAttentionWakeOwed reports whether a notification input of the root
// would wake a delegate for news now. News a Stop holds back waits for the
// person, and a delegate that already runs with its news unread needs no wake.
func (s *Session) delegateAttentionWakeOwed() bool {
	return s.hasPendingDelegateAttention() && s.delegateController.hasRunnableDelegateAttention() && !s.rootAttentionRailParked()
}

func (s *Session) hasPendingDelegateAttention() bool {
	return s != nil && s.isRootDelegateAttentionReceiver() && s.delegateController.hasPendingDelegateAttention()
}

// hasDeliverableDelegateAttention is hasPendingDelegateAttention minus the
// attention a foreign-held lane has made undeliverable. The drive still retries
// those rows, but a one-shot drain must be able to give up on them.
func (s *Session) hasDeliverableDelegateAttention() bool {
	return s != nil && s.isRootDelegateAttentionReceiver() && s.delegateController.hasDeliverableDelegateAttention()
}

// hasPendingStableSteering reports whether this session's own delegate
// generation holds an admitted steering message no model request has consumed
// yet. A delegate run parked in its finalization drain reads this to run a turn
// so the steering is acted on rather than stranded until an owned job ends
// (#2796). The root session owns no delegate generation, so it is always false
// there.
func (s *Session) hasPendingStableSteering() bool {
	return s != nil && s.owningDelegateID != "" && s.delegateController != nil && s.delegateController.generationOwesSteering(s.owningDelegateID)
}

// pendingDelegateUpdateAttentionIDs selects child notifications that can
// start a turn in the coordinator's drain. Before the coordinator reports,
// it takes both reports and updates. Afterward it takes only updates.
// A leased request cannot present or consume a held row, so the drain
// uses the automatic drive's list to exclude those rows. The root has
// its own attention path. A read error leaves attention for a later check
// or the end of the generation.
func (s *Session) pendingDelegateUpdateAttentionIDs() []string {
	if s == nil || s.owningDelegateID == "" {
		return nil
	}
	ids, err := s.automaticDelegateAttentionIDs()
	if err != nil {
		return nil
	}
	if !s.communicatedUnblocked() {
		// While parked at a quiet yield before delivering its own report, a
		// coordinator delegate wakes on nested delegate reports as well as updates.
		return ids
	}
	var updates []string
	for _, attentionID := range ids {
		if isDelegateUpdateAttentionID(attentionID) {
			updates = append(updates, attentionID)
		}
	}
	return updates
}

// presentedDelegateUpdateAttentionIDs lists the updates the turn that just ran
// showed the model: the ones its settled requests credited as coverage. An
// update that arrived after the turn's last request
// is not among them. Coverage alone answers, with no transcript read to fail,
// so an update already marked consumed may be listed too.
func (s *Session) presentedDelegateUpdateAttentionIDs() []string {
	keepAll := !s.communicatedUnblocked()
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	var updates []string
	for _, id := range s.attentionCov.CoveredIDs() {
		if keepAll || isDelegateUpdateAttentionID(id) {
			updates = append(updates, id)
		}
	}
	return updates
}

// hasPendingDelegateUpdateAttention reports whether any update from this
// session's own delegates is unconsumed.
func (s *Session) hasPendingDelegateUpdateAttention() bool {
	return len(s.pendingDelegateUpdateAttentionIDs()) != 0
}

// autonomyInFlight reports whether autonomous work will move this session
// without user input: pending job notifications, queued input, a pending
// delegate report, or a working child subagent (hasWorkingSubagent). Reads
// take each signal's own lock sequentially — never nested — per the settle
// lock discipline (spec v5). A restored-but-unkicked goal is deliberately NOT
// autonomy: nothing will move until the user acts, and amber is what surfaces
// that stall.
func (s *Session) autonomyInFlight() bool {
	// Children first: a child's finalize tail delivers its report before it
	// stops reading as working, so a child read as idle has already delivered
	// whatever the pending-work read after it then sees.
	if s.hasWorkingSubagent() {
		return true
	}
	return s.nonMutationWorkPending() || s.hasWakeableClientMutationStart()
}

// hasWakeableWork reports whether anything can wake a resting session. Used by
// communicate to refuse a quiet yield only when nothing can wake it. Producers
// are read before queues, with notifications last among queue terms, so a
// retirement-to-enqueue handoff cannot fall between reads. Detached processes,
// Stop-held steering, and daemon nudges never count. Watch and emission
// checks allow a possible wake even when the receiver is uncertain.
func (s *Session) hasWakeableWork() bool {
	if len(sessionRunningJobIDs(s)) > 0 {
		return true
	}
	if s.jobManager != nil && s.jobManager.hasLiveRuns() {
		return true
	}
	if s.hasWorkingSubagent() {
		// A working child wakes this session through its delivery; checking it
		// before the holder walk skips that recursive inventory on the common
		// delegate-waiting path.
		return true
	}
	for _, holder := range s.watchHolderSessions() {
		jm := holder.jobManager
		if jm.hasArmedWatch() || jm.hasNoticeEmissionInFlight() {
			return true
		}
	}
	return s.hasRunnableUserSteering() || s.autonomyInFlight() || s.hasPendingAskOrAnswer()
}

// hasOneShotWakeableWork reports whether anything can wake a one-shot
// (TurnEndsProcess) root session before its process exits. An unfired watch
// alone does not hold DrainOwnedJobTree open, so only drainable subtree work,
// live job retirement, in-flight watch/job emission, runnable user steering,
// or a pending ask qualifies.
func (s *Session) hasOneShotWakeableWork() (bool, error) {
	work, err := s.treeHasOutstandingWork()
	if err != nil || work {
		return work, err
	}
	if s.jobManager != nil && s.jobManager.hasLiveRuns() {
		return true, nil
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager.hasNoticeEmissionInFlight() {
			return true, nil
		}
	}
	return s.hasRunnableUserSteering() || s.HasPendingAsk(), nil
}

// cumulativeUsageSnapshot converts the context manager's llm.Usage total to
// the lossy schema.CumulativeUsage persisted in SessionMeta (nil pointers→0,
// Raw dropped).
func cumulativeUsageSnapshot(u llm.Usage) schema.CumulativeUsage {
	cacheRead := int64(0)
	if u.CacheReadTokens != nil {
		cacheRead = int64(*u.CacheReadTokens)
	}
	return schema.CumulativeUsage{
		InputTokens:     int64(u.InputTokens),
		OutputTokens:    int64(u.OutputTokens),
		CacheReadTokens: cacheRead,
		TotalTokens:     int64(u.TotalTokens),
	}
}

// Meta returns the current session metadata without the conversation history.
// Its notes fields are the published committed cut, so an envelope sample taken
// while a notes mutation is mid-save sees the pre-mutation values instead of
// the staged ones.
func (s *Session) Meta() schema.SessionMeta {
	human, agentNote, urls, _ := s.notesProjectionSnapshot()
	return s.metaWithNotes(human, agentNote, urls)
}

// metaWithNotes is Meta with an explicit notes cut. Meta passes the published
// committed cut; saveSessionMetaLocked passes the live staged store, because
// that write is the durability point for a mutation whose value is still
// staged — handing it the published cut would persist the pre-mutation value
// and lose the mutation on the next restore.
func (s *Session) metaWithNotes(human, agentNote string, urls []schema.SessionURL) schema.SessionMeta {
	originalPrompt := s.extractOriginalPrompt()
	// Read the registry-derived verdict before taking s.mu: the predicate reads
	// s.cfg and the tool registry, and every meta save must persist the current
	// answer rather than a value cached at construction.
	memorySaveUnavailable := !s.memorySaveInstructionsEnabled()
	displayHTMLAvailable := s.canInstructTool("display_html")

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.sclock().Now().UTC()
	parentID := s.cfg.spawn.parentSessionID
	divergence := 0
	// The persisted flag uses the same predicate as the ask_user root-only gate:
	// a bare `serve --resume <delegate-id>` restores with an empty spawn carrier
	// (spawn is json:"-", never persisted), so deriving the flag from cfg.spawn
	// alone erases a resumed delegate's lineage on its next autosave.
	// isSubagentSession() takes no lock, so calling it under s.mu is safe.
	isSubagent := s.isSubagentSession()
	if s.fork.divergence > 0 {
		parentID = s.fork.parentID
		divergence = s.fork.divergence
	} else if parentID == "" {
		// A live spawn wins; the persisted parent covers the resume that left the
		// carrier empty, so the delegate keeps the parent row the hub nests it
		// under instead of being rewritten as a parentless subagent.
		parentID = s.restoredMetaParentSessionID
	}
	restoreRoot := ""
	if restore := s.worktree.RestoreEnv(); restore != nil {
		restoreRoot = restore.WorkingDirectory()
	}
	jobTreeRootSessionID := ""
	jobTreeRevision := uint64(0)
	if s.jobActivityClock != nil {
		if rootID := s.jobActivityClock.RootID(""); rootID != "" && rootID != s.id {
			jobTreeRootSessionID = rootID
		}
		jobTreeRevision = s.jobActivityClock.Revision()
	}
	scratchTreeRootID := ""
	if root := s.scratchTreeRootID(); root != s.id {
		scratchTreeRootID = root
	}
	// The scratch the hub serves this session's documents from is the one its
	// environment actually writes into: a delegate that shares its parent's
	// environment, or one that re-roots its parent's kernel wrapper, writes
	// into the parent's scratch directory, while an isolated delegate owns its
	// own. The directory's owning session is the environment's effective
	// scratch owner, not this session's own id.
	scratchDirSessionID := ""
	// The base recorded is the one the session's scratch was actually allocated
	// in, or this process's temp dir while no scratch exists yet, which the
	// archive removal path still needs to find a tree an earlier run recorded.
	scratchTempDir := sandbox.ProcessScratchTempDir()
	// This runs under s.mu, so it reads s.env directly rather than through
	// currentEnv.
	if local, ok := s.env.(*execenv.LocalExecutionEnvironment); ok {
		if session := local.ScratchOwnerSession(); session != "" && session != s.id {
			scratchDirSessionID = session
		}
		if base := local.SessionScratchBase(); base != "" {
			scratchTempDir = base
		}
		// The tree recorded is the one the scratch occupies: a child spawned by
		// a delegate resumed on its own inherits the resumed delegate's id as
		// its delegate-tree root while its environment writes into the original
		// root's tree, so the bookkeeping answer would name a tree nobody wrote
		// into.
		if root := local.SessionScratchTreeRoot(); root != "" && root != s.id {
			scratchTreeRootID = root
		}
	}
	skills := s.skills.Lifecycle().Clone()
	skills.PinnedNoteGen = s.pinnedNoteGen
	contextWindow, contextWindowSource := budgetingWindow(s.profile)
	fallbackPrompt := ""
	if s.persistFallbackPrompt && s.systemPromptFrozen {
		fallbackPrompt = cmp.Or(s.savedFallbackPrompt, s.cachedSystemPrompt)
	}
	lastInputTokens, lastInputMeasuredLen, lastInputAnchor, lastInputTarget := s.contextMgr.LastInputMeasurement(s.profile)
	var lastInputLenPtr *int
	if lastInputTokens > 0 {
		lastInputLenPtr = &lastInputMeasuredLen
	}
	title := s.naming.Status()
	return schema.SessionMeta{
		ID:                       s.id,
		ProfileID:                s.profile.ID(),
		Model:                    s.profile.Model(),
		CheapModel:               s.profile.CheapModelRefString(),
		VisionModel:              s.cfg.VisionModel,
		Manager:                  s.cfg.Manager,
		ProjectManager:           s.cfg.ProjectManager,
		Config:                   s.cfg.toSnapshot(),
		EnvInfo:                  s.envInfo,
		CreatedAt:                s.createdAt,
		UpdatedAt:                now,
		TurnCount:                s.modelResponses,
		AcceptedInputTurns:       s.turns,
		TurnBudgetWarningEmitted: s.turnBudgetWarningEmitted,
		LastInputTokens:          lastInputTokens,
		LastInputMeasuredLen:     lastInputLenPtr,
		LastInputAnchor:          lastInputAnchor,
		LastInputTarget:          lastInputTarget,
		ContextWindow:            contextWindow,
		ContextWindowSource:      contextWindowSource,
		Name:                     title.Name,
		NameSource:               title.Source,
		NameUpdatedAt:            title.UpdatedAt,
		OriginalPrompt:           originalPrompt,
		ParentSessionID:          parentID,
		DivergenceTurn:           divergence,
		ForkLabel:                s.fork.label,
		WorkspaceRef:             s.workspaceRef,
		IsSubagent:               isSubagent,
		MemorySaveUnavailable:    memorySaveUnavailable,
		DisplayHTMLAvailable:     displayHTMLAvailable,
		Origin:                   s.origin,
		Goal:                     s.goalSnapshotForMeta(),
		PinnedNote:               s.pinnedNoteText,
		Skills:                   &skills,
		HumanNote:                human,
		AgentNote:                agentNote,
		SessionURLs:              append([]schema.SessionURL(nil), urls...),
		WorktreePath:             s.worktree.CurrentPath(),
		WorktreeManaged:          s.worktree.CurrentManaged(),
		WorktreeRestoreRoot:      restoreRoot,
		WorkMillis:               s.workMillis,
		LastTurnEndedAt:          s.lastTurnEndedAt,
		LastMessage:              s.lastMessage,
		CumulativeUsage:          cumulativeUsageSnapshot(s.contextMgr.CumulativeUsage()),
		JobTreeRootSessionID:     jobTreeRootSessionID,
		ScratchTempDir:           scratchTempDir,
		ScratchTreeRootID:        scratchTreeRootID,
		ScratchDirSessionID:      scratchDirSessionID,
		JobTreeRevision:          jobTreeRevision,
		EnvContext:               s.envContextState,
		LaunchEnvBaseline:        s.launchEnvBaseline,
		LaunchSystemPrompt:       fallbackPrompt, // only a header that carries none needs this
	}
}

// saveMeta returns persistence failures to this feature's lifecycle-sensitive
// callers (skill activation, delivery admission, compaction receipts). The
// write itself is main's autoSaveMeta: this branch and main independently
// extracted the same inline body into a helper, and the rebase keeps main's one
// implementation under our call sites' name rather than two copies of the
// locking, meta-FS and flush sequence.
func (s *Session) saveMeta() error {
	return s.autoSaveMeta()
}

// goalSnapshotForMeta calls PersistState on the goal store and maps the
// resulting state to a *schema.GoalSnapshot. Returns nil when no goal is set.
// Called from Meta() which holds s.mu; the goal store has its own independent
// mutex, so there is no lock-order issue.
func (s *Session) goalSnapshotForMeta() *schema.GoalSnapshot {
	ps, ok := s.getOrCreateGoalStore().PersistState()
	if !ok {
		return nil
	}
	var intervention *schema.GoalStallIntervention
	if ps.StallIntervention != nil {
		intervention = &schema.GoalStallIntervention{
			Evidence:      ps.StallIntervention.Evidence,
			NextStep:      ps.StallIntervention.NextStep,
			ImpedimentKey: ps.StallIntervention.ImpedimentKey,
			IterationAt:   ps.StallIntervention.IterationAt,
			Count:         ps.StallIntervention.Count,
		}
	}
	return &schema.GoalSnapshot{
		Objective:         ps.Objective,
		Status:            ps.Status,
		Iterations:        ps.Iterations,
		NoProgressStreak:  ps.NoProgressStreak,
		TurnsSinceEval:    ps.TurnsSinceEval,
		EvalDue:           ps.EvalDue,
		EvalLoopDetected:  ps.EvalLoopDetected,
		StallIntervention: intervention,
		StopReason:        ps.StopReason,
		CreatedAt:         ps.CreatedAt,
		UpdatedAt:         ps.UpdatedAt,
	}
}

// contextPressure returns the estimated context pressure as a fraction. It may
// exceed 1.0 when used exceeds the window. Returns 0 if the context manager is
// not initialized. Each call takes one full sample.
func (s *Session) contextPressure() float64 {
	_, pressure := s.ContextStatus()
	return pressure
}

func (s *Session) closingOrClosedLocked() bool {
	return s.closing || s.state == SessionClosed
}

func (s *Session) setStateIfOpenLocked(state SessionState) {
	if s.closingOrClosedLocked() {
		return
	}
	s.state = state
}

func (s *Session) finishProcessingAtBoundary(ctx context.Context, state SessionState) {
	s.mu.Lock()
	transitioned, turnMS := s.transitionProcessingAtBoundaryLocked(state)
	sweep := transitioned && s.profile != nil && s.contextMgr != nil
	var resolved registry.Resolved
	if sweep {
		resolved = s.profile.Resolved()
	}
	s.mu.Unlock()
	if sweep {
		// The turn that just finished is no longer in flight, so the sweep runs
		// once here rather than inside the transition: it takes both doors in
		// the ordinary order, which endTurnLocked cannot do under s.mu.
		s.attentionMu.Lock()
		s.mu.Lock()
		s.stubResidentHistoryLocked(resolved)
		s.mu.Unlock()
		s.attentionMu.Unlock()
	}
	s.finishProcessingAtBoundaryEvents(ctx, transitioned, turnMS)
}

// transitionProcessingAtBoundaryLocked publishes a processing boundary while
// the caller holds s.mu. The restored transcript boundary nests this under
// attentionMu so the state assignment cannot race a new durable transcript
// append between restoration and publication.
func (s *Session) transitionProcessingAtBoundaryLocked(state SessionState) (transitioned bool, turnMS int64) {
	if s.state == SessionProcessing && !s.closingOrClosedLocked() {
		s.state = state
		turnMS = s.endTurnLocked()
		transitioned = true
	}
	return transitioned, turnMS
}

func (s *Session) finishProcessingAtBoundaryEvents(ctx context.Context, transitioned bool, turnMS int64) {
	if transitioned {
		s.emit(events.TurnEndedData{TurnDurationMS: turnMS})
		if err := s.drainPendingWatchSends(ctx); err != nil {
			s.emit(events.WarningData{Message: "watch send retry at processing boundary failed: " + err.Error()})
		}
		s.finishActiveProvenance()
	}
}

// finishProcessingAtFailureBoundary settles a failed turn to the same boundary
// state restore derives from its transcript. A pending ask survives provider,
// retry-budget, and other terminal failures, so those paths must remain
// awaiting instead of reporting idle to the live client.
func (s *Session) finishProcessingAtFailureBoundary(ctx context.Context) {
	state := SessionIdle
	if s.hasPendingAskOrAnswer() {
		state = SessionAwaiting
	}
	s.finishProcessingAtBoundary(ctx, state)
}

// finishProcessingAtRestoredFailureBoundary settles an interrupt whose marker
// was rejected by the same transcript-tail rule restore uses. Marker rejection
// can follow an admitted reply that clears askPending in memory before the
// transcript records the answer. Generic failures keep the pending-set rule above; this path is
// only for an interrupt marker that never became a boundary record.
func (s *Session) finishProcessingAtRestoredFailureBoundary(ctx context.Context) {
	// recordTurn retains the live pair before an ordinary transcript write
	// reports a clean rollback. Read the transcript while attentionMu excludes
	// another append, and hold it through state publication so this boundary
	// sees only recorded or adopted turns. The read parses the whole
	// transcript file under attentionMu — the door every append and fold
	// publication passes — so a large transcript stalls appends for the
	// parse duration. The path is rare (only a rejected interrupt marker)
	// and matches the existing convention (snapshotDelegateContext reads
	// under the same door); if it ever matters in practice, derive the
	// decisive tail from the last compaction anchor (conversation.RetainedFrom already
	// identifies it) instead of the full file.
	var recovered conversation.Recovery
	var restoredEntries *transcript.Entries
	path := s.TranscriptPath()
	s.attentionMu.Lock()
	if path != "" {
		// The interrupt that sends us here already cancelled ctx; the durable
		// transcript must still be read to reconcile the boundary.
		_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, s.stateDir)
		if err == nil {
			restoredEntries = transcript.EntriesOf(entries)
			recovered = conversation.Resume(restoredEntries, verifiedAttention(restoredEntries))
		}
	}
	release := func(transitioned bool, turnMS int64) {
		s.mu.Unlock()
		if hook := s.cfg.testOnly.beforeRestoredFailureBoundaryDoorRelease; hook != nil {
			hook()
		}
		s.attentionMu.Unlock()
		s.finishProcessingAtBoundaryEvents(ctx, transitioned, turnMS)
	}

	s.mu.Lock()
	divergence := s.fork.divergence
	if recovered.Turns != nil {
		// Map the immutable full-transcript divergence into the resumed
		// history's coordinates (retained window, skipped transcript-only
		// entries and repair insertions) before consulting journal provenance.
		divergence = recovered.Divergence(divergence)
	}
	origins := conversation.ClientMutationSteeringOrigins(s.clientMutations)
	if recovered.Turns == nil {
		// Without a readable transcript there is no confirmed replacement for
		// the live history. Preserve the existing pending-aware failure rule.
		state := SessionIdle
		if s.questions.HasPendingAskOrAnswer() {
			state = SessionAwaiting
		}
		transitioned, turnMS := s.transitionProcessingAtBoundaryLocked(state)
		release(transitioned, turnMS)
		return
	}
	state, pending, isAskRound := admission.DeriveRestoredState(recovered.Turns, divergence, origins)
	awaitingAnswer, awaitingAnswerTurnID := admission.DeriveRestoredAwaitingAnswer(restoredEntries, conversation.CommunicateToolMatcher(s.resultToolName()), s.fork.divergence, origins)
	if awaitingAnswer {
		state = SessionAwaiting
	}
	transitioned, turnMS := s.transitionProcessingAtBoundaryLocked(state)
	if transitioned {
		// The settlement is atomic with the state publication: a no-op
		// transition (already settled, or closing) leaves the live pending
		// set untouched rather than half-settling it against an unchanged
		// state. replace also clears the live call arguments: pending
		// is a re-derivation from the transcript, carrying no raw call
		// arguments of its own to keep in step with it.
		s.questions.Replace(pending)
		s.questions.SetAwaitingAnswer(awaitingAnswer, awaitingAnswerTurnID)
		s.syncIdleBlockedLocked()
	}
	release(transitioned, turnMS)
	if transitioned && isAskRound && len(pending) == 0 {
		// Mirror the restore path's warning — gated on the settlement it
		// describes: an ask round the transcript says was pending, but
		// none of whose questions parsed, left the pending-ask holds
		// inert. On a no-op transition the live pending set was left
		// untouched, so the holds still apply and the warning would be
		// false. An operator hitting that on the interrupt-rejection path
		// gets the same diagnostic a restart emits (session_restore.go), and
		// neither may ever fail the boundary.
		s.emit(events.WarningData{Message: "interrupt boundary: found a pending ask_user round but could not parse any of its questions; the pending-ask holds will not apply this session"})
	}
}

// accumulateWorkLocked adds the just-ended turn's wall-clock, up to end, to
// workMillis and returns that turn's duration in ms. Caller holds s.mu; a zero
// turnStartedAt (no turn was timed) contributes nothing.
func (s *Session) accumulateWorkLocked(end time.Time) int64 {
	if s.turnStartedAt.IsZero() {
		return 0
	}
	ms := max(end.Sub(s.turnStartedAt).Milliseconds(), 0)
	s.workMillis += ms
	s.turnStartedAt = time.Time{}
	return ms
}

// endTurnLocked settles the turn that just ended: it adds the turn's
// wall-clock to workMillis, stamps lastTurnEndedAt, and returns the turn's
// duration in ms. Both places a turn ends call it: the processing boundary,
// and a Close that lands mid-turn, which never reaches the boundary. Caller
// holds s.mu.
func (s *Session) endTurnLocked() int64 {
	end := s.sclock().Now()
	turnMS := s.accumulateWorkLocked(end)
	s.lastTurnEndedAt = end.UTC()
	return turnMS
}

func (s *Session) abortIfClosing(ctx context.Context) error {
	s.mu.Lock()
	closing := s.closingOrClosedLocked()
	s.mu.Unlock()
	if closing {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (s *Session) errIfClosing() error {
	s.mu.Lock()
	closing := s.closingOrClosedLocked()
	s.mu.Unlock()
	if closing {
		return context.Canceled
	}
	return nil
}

func (s *Session) abortResponseProcessing(ctx context.Context) error {
	s.mu.Lock()
	closing := s.closingOrClosedLocked()
	s.mu.Unlock()
	if closing {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		s.emit(delivery.ErrorDataFromError(err))
		return err
	}
	return nil
}

func (s *Session) withResponseSideEffects(ctx context.Context, fn func()) error {
	s.responseSideEffectsMu.Lock()
	defer s.responseSideEffectsMu.Unlock()
	if err := s.abortResponseProcessing(ctx); err != nil {
		return err
	}
	fn()
	return nil
}

func (s *Session) isClosingOrClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closingOrClosedLocked()
}

// armAwaitingAtSettle gives a pending question precedence over queued or
// autonomous work. Only an open idle session can move to awaiting here.
func (s *Session) armAwaitingAtSettle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.questions.HasPendingAskOrAnswer() && s.state == SessionIdle && !s.closingOrClosedLocked() {
		s.state = SessionAwaiting
	}
}

// tracedRWMutex reports shared and exclusive holds separately. Its zero
// value has the locking behavior of a sync.RWMutex.
type tracedRWMutex struct {
	mu sync.RWMutex
	locktrace.Identity
}

func (l *tracedRWMutex) Lock() {
	l.mu.Lock()
	l.Acquired(locktrace.Write, l)
}

func (l *tracedRWMutex) Unlock() {
	l.Released(locktrace.Write, l)
	l.mu.Unlock()
}

func (l *tracedRWMutex) RLock() {
	l.mu.RLock()
	l.Acquired(locktrace.Read, l)
}

func (l *tracedRWMutex) RUnlock() {
	l.Released(locktrace.Read, l)
	l.mu.RUnlock()
}

// A live parent, a restored delegate flag, or a tools-only child
// identifies a subagent. A bare resume loses the live spawn record.
// A forked root has ancestry but can still ask its own user.
func (s *Session) isSubagentSession() bool {
	return s.cfg.spawn.parentSessionID != "" || s.restoredMetaIsSubagent || s.cfg.ToolsOnlyChild
}

// interactiveRootSession takes the config by pointer so that a turn, with or
// without the session lock, reads only fields that are fixed at construction.
func interactiveRootSession(cfg *SessionConfig, subagent bool) bool {
	return !cfg.NonInteractive && cfg.spawn.parentSessionID == "" && !subagent
}

// isInteractiveRoot reports whether this session is an interactive
// human-partner root session. Unlike hasHumanPartnerToAsk, an attached
// --ask-responder does not make a one-shot headless run interactive.
func (s *Session) isInteractiveRoot() bool {
	return interactiveRootSession(&s.cfg, s.isSubagentSession())
}

// hasHumanPartnerToAsk enables ask_user for an interactive root or a
// root with an attached responder.
func (s *Session) hasHumanPartnerToAsk() bool {
	return !s.cfg.noOneToAsk() && !s.isSubagentSession()
}

// canAwaitAnswer reports whether a communicate reply may pause the session for
// a free-form human answer. Besides a human partner, the process must outlive
// the turn: a one-shot turn ends the process, so nothing would ever resume on
// the answer. Fixed for a session's lifetime, keeping the advertised tool list
// KV-cache invariant.
func (s *Session) canAwaitAnswer() bool {
	return s.hasHumanPartnerToAsk() && !s.cfg.TurnEndsProcess
}

// reportsToParent reports whether this session's communicate messages go to
// a parent agent rather than a human partner; communicate's wording follows
// it. It is isSubagentSession, the predicate behind the system prompt's
// IsSubagent branches, so the tool and the prompt cannot disagree.
func (s *Session) reportsToParent() bool {
	return s.isSubagentSession()
}

// askPendingCount counts questions across all pending calls.
func (s *Session) askPendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.questions.Questions())
}

// HasPendingAsk lets the daemon avoid marking the session as processing
// for a wake the session will refuse. An old acknowledgment can restore
// the awaiting state without any questions the session can parse.
func (s *Session) HasPendingAsk() bool {
	return s.askPendingCount() > 0
}

// SetBootGeneration installs the durably minted generation before serving input.
func (s *Session) SetBootGeneration(generation string) {
	s.mu.Lock()
	s.bootGeneration = generation
	publish := s.transcriptFrontier.publish
	s.mu.Unlock()
	if publish != nil {
		publish(generation)
	}
}

// mintBootGeneration installs the session's durable boot generation. A session
// without a state dir has no persisted history for clients to hold a
// generation against, so it serves at generation 1 without a counter file.
func (s *Session) mintBootGeneration() error {
	generation := uint64(1)
	if s.stateDir != "" {
		var err error
		generation, err = schema.NextBootGeneration(s.stateDir, s.ID(), 0)
		if err != nil {
			return err
		}
	}
	s.SetBootGeneration(appwire.BootGeneration(generation))
	return nil
}

// BootGeneration returns the installed durable serving generation.
func (s *Session) BootGeneration() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bootGeneration
}

// PendingAskSnapshot samples the excerpt and the complete pending-call set in
// one lock hold. Wire projections, not this owner, clamp the returned call list.
func (s *Session) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.Snapshot(s.id, s.bootGeneration)
}

// pendingAskTurnIDs reads the same pending set durable admission will clear.
// A restored question without recorded execution identity supplies no link.
func (s *Session) pendingAskTurnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.AskTurnIDs()
}

// pendingAnswerTurnIDs lists every turn a user reply answers (and every turn
// replay or compaction must preserve an answering link for): the pending ask
// questions plus the turn whose communicate(next="send_and_await_answer")
// reply paused the session.
func (s *Session) pendingAnswerTurnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.AnswerTurnIDs()
}

// clearAskPending empties the pending set. The live call arguments clear in
// lockstep — the two never disagree about what is still pending.
func (s *Session) clearAskPending() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// The same user act that answers an ask answers a send_and_await_answer
	// pause; both markers must clear together.
	s.questions.Clear()
	s.syncIdleBlockedLocked()
}

func (s *Session) clearAskPendingResolution(resolution *schema.AskResolution) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.questions.ClearResolution(resolution)
	s.syncIdleBlockedLocked()
}

// PendingAskArguments copies the normalized arguments of live pending
// ask_user calls in call order. Parse each with ParseAskUserCallArguments.
// The responder can poll here even if the event stream drops a call.
func (s *Session) PendingAskArguments() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.questions.Arguments()
}

// clearAskPendingForResolvingSteer clears the pending set the moment a
// drained user-sourced steer that resolves it actually lands in the
// transcript — not just at the next accepted-turn entry.
func (s *Session) clearAskPendingForResolvingSteer(t schema.Turn) {
	if admission.SteeringAnswersAsk(t.SteeringSource, conversation.SteeringOrigin{Kind: t.SteeringKind}, "") {
		s.clearAskPendingResolution(t.AskResolution)
	}
}

// steeringCarrierClaimAnswersAsk reports whether the steer a steering-carrier
// identity is about to carry answers a pending ask per steeringAnswersAsk.
// A carrier identity whose journal record is MISSING entirely fails CLOSED.
func (s *Session) steeringCarrierClaimAnswersAsk(identity queuedClientMutationIdentity) bool {
	if !identity.SteeringCarrier || identity.ClientMutationID == "" || s.clientMutations == nil {
		return true
	}
	journal := s.clientMutations.Committed().Journal
	if _, ok := journal[identity.ClientMutationID]; !ok {
		return false
	}
	origin := conversation.SteeringOriginFromJournal(journal, identity.ClientMutationID)
	return admission.SteeringAnswersAsk(origin.Source(), origin, "")
}

// ParseAskUserCallArguments parses one ask_user call's arguments, as the
// session records them for PendingAskArguments, into its full questions,
// including each option's description text.
func ParseAskUserCallArguments(argsJSON []byte) ([]schema.AskUserQuestion, error) {
	return admission.ParseAskUserCallArguments(argsJSON)
}
