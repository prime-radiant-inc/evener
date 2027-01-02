package server

import (
	"reflect"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// threadEnvelope is the daemon's materialized view of the live session state a
// thread snapshot reports -- everything about a thread except its identity and
// its turns, both of which are already materialized elsewhere.
//
// It exists so a read costs a struct copy. thread/read takes its response cut
// inside the projection gate (see appThreadReadCutForTarget and
// TestServerAppWireReadCutTakesTheSnapshotInsideTheSubscription), so anything
// the read touches is touched while projectionMu and deliveryMu are held. Every
// field here used to be PULLED from a live session callback at that moment,
// which put a transcript fsync, a synchronous jobs.jsonl read, and the session's
// own mutex under the gate; now the read copies this value and reaches nothing.
//
// THE ONE RULE: ordinary sampled fields are written only by refreshFacets.
// Tasks and Goal are initialized by the pre-bridge root seed and a self-contained
// SessionStart CurrentWork seed, then accept typed event carriers inside
// CommitProjection. The carrier path never calls the source callback; session
// and turn checkpoints still sample those fields for old-producer recovery.
// appThread remains the only reader. Never add a callback fallback
// beside a direct carrier.
//
// One writing function is not one serialized writer, and the gap is real rather
// than pedantic. refreshFacets samples outside s.mu, deliberately, and runs
// concurrently from the bridge goroutine and from every mutation handler, so
// two overlapping refreshes of one facet can commit in the opposite order to
// their samples and leave the older value installed. That loss is bounded, not
// permanent: the next event touching the facet corrects it and TURN_ENDED
// re-samples everything. The exception is the queue/pending facet: its sample
// carries the mutation-store revision it was read at from the same committed
// snapshot, which fences out an older sample so a retired pending mutation
// cannot be restored after the turn settled. A live subscriber never sees it
// either, because the notification stream carries the truth. The exposure is a
// cold thread/read landing inside the window.
//
// Slices and pointers stored here are owned by the envelope once written.
// refreshFacets always stores a freshly sampled value and never mutates one in
// place, so a reader that copies the struct can hand the slices straight out.
type threadEnvelope struct {
	LatestExecutionTurnID  string
	ConversationProvenance *appwire.ConversationProvenanceState
	PendingAsk             *appwire.PendingAskState
	ContextPressure        float64
	ContextMetrics         ContextMetrics
	Detailed               *DetailedStatus
	Queue                  appwire.QueueState
	PendingMutations       []appwire.PendingMutation
	// queueSampleRevision is the mutation-store revision the installed
	// queue/pending sample was read at from one snapshot. Older samples are
	// dropped so a delayed refresh cannot restore a retired pending mutation.
	queueSampleRevision uint64
	// pendingMutationsGeneration counts the moves of PendingMutations.
	pendingMutationsGeneration uint64
	// pendingMutationsAnnouncedGeneration is the last one subscribers were
	// told of.
	pendingMutationsAnnouncedGeneration uint64
	Tasks                               *appwire.TaskAggregate
	// TaskStoreOwnerSessionID is projection routing state. It never enters
	// EvenerThread or any other public AppWire shape.
	TaskStoreOwnerSessionID string
	Goal                    *appwire.GoalState
	// HumanNote/AgentNote/SessionURLs are the shared-notes whiteboards and
	// URL list, sampled from SessionMeta beside Goal (which documents the
	// facet/carrier split this struct enforces). Empty means unset;
	// nil/empty SessionURLs means no links.
	HumanNote   string
	AgentNote   string
	SessionURLs []appwire.SessionURL
	// WorkingDir is the installed session environment's cwd. The direct
	// environment carrier and SessionMeta checkpoints share this field; the
	// generation prevents an older in-flight checkpoint from replacing a newer
	// carrier commit.
	WorkingDir           string
	cwdCarrierGeneration uint64
	// Carrier generations are internal per-identity fences. A sampled checkpoint
	// captures them before leaving s.mu and cannot overwrite a newer direct patch.
	taskCarrierGeneration uint64
	goalCarrierGeneration uint64
	// notesCarrierGeneration is goalCarrierGeneration's sibling for the
	// shared-notes whiteboards: NotesUpdatedParams bumps it the way
	// GoalUpdatedParams bumps goalCarrierGeneration, and a sampled facetGoal
	// assign that started before the bump drops its stale note fields instead
	// of overwriting the carrier.
	notesCarrierGeneration uint64
	// urlsCarrierGeneration is the URL list's own fence beside the notes pair.
	// UrlsUpdatedParams bumps it, and a sampled facetGoal assign that started
	// before the bump drops only its stale SessionURLs. The two generations are
	// separate because the carriers are separate pushes: a notes commit landing
	// mid-sample must not discard a newer sampled URL list, and a URLs commit
	// must not discard newer sampled notes.
	urlsCarrierGeneration uint64
	Usage                 *appwire.EvenerUsage
	WorkMillis            int64
	ActiveTurnStartedAt   int64
	FailedToolCalls       *int
	PendingQuestion       *appwire.PendingQuestion
	// AwaitingAnswer reports the session rests on a send_and_await_answer raise,
	// and AwaitingAnswerTurnID names the execution turn that paused it. Both
	// ride the ask facet because a reply clears them at the same boundary.
	AwaitingAnswer       bool
	AwaitingAnswerTurnID string
	// Failure summarizes the failed turn the session rests on (S1c). The
	// snapshot shows it only while the status is systemError. A wait
	// summary (ResumesAt > 0) is additionally bound to the execution that
	// supplied it by failureWaitTurnID: it serves only while that execution
	// is still the running one, so a replacement turn cannot inherit the
	// turn it stopped's wait.
	Failure           *appwire.ThreadFailure
	failureWaitTurnID string
	// HarnessFailure and HarnessFailureText are an ACP thread's harness
	// diagnostic and its rendering, written together by
	// SetACPHarnessDiagnostic and served only on thread/read.
	HarnessFailure        *appwire.HarnessDiagnostic
	HarnessFailureText    string
	PendingEscalations    []appwire.SandboxEscalationRequested
	ReasoningEffort       string
	ReasoningEffortLevels []string
	SupportsReasoning     bool
	// DefaultReasoningEffort is the tier the current model runs at while
	// ReasoningEffort is unset, sampled with the rest of the reasoning facet.
	DefaultReasoningEffort string
	// VisionModel is the session's vision side-channel setting ("", "off", or
	// a model ref), sampled under its own facet beside the reasoning fields.
	VisionModel string
	// Name, Preview, LastTurnEndedAt and LastMessage are the facetMeta fields
	// appThread reads out of schema.SessionMeta. Storing them rather than the
	// whole struct is deliberate: SessionMeta has roughly a dozen other fields
	// (turn counts, pinned notes, worktree paths) that change constantly and
	// silently, and storing them would create a dozen values this envelope
	// claims to keep current and does not. LastTurnEndedAt (Unix ms, 0 before
	// any turn has ended) is current by construction: only a turn ending moves
	// it, and TURN_ENDED re-samples every facet, facetMeta included.
	// LastMessage can move mid-turn and lag until the turn ends, which is when
	// a row shows it (S1d): a Finished row is a session whose turn ended.
	Name            string
	Preview         string
	LastTurnEndedAt int64
	LastMessage     string
	// Access is the session's sandbox mode and network setting (S15), from
	// the sandbox request its meta persists. A session's sandbox is fixed when
	// it starts, so the seed at identity install is the sample that matters.
	Access *appwire.ThreadAccess
	// Manager is the session's start-time Manager property, persisted in its
	// meta. Like Access it is fixed when the session starts, so the seed at
	// identity install is the sample that matters: nothing can move it later.
	Manager        bool
	ProjectManager bool
	// SessionSpawning is the session's persisted start-time child-session
	// spawning allowance, sampled beside Manager from its meta.
	SessionSpawning bool
	// DisableMemory and NonInteractive are the session's persisted start-time
	// memory and headless settings, sampled beside Manager from its meta.
	DisableMemory  bool
	NonInteractive bool
}

// ThreadEnvelopeSource supplies the live session values the thread envelope
// reports. cmd/evener/serve.go implements it over the running agent.Session.
//
// The root is seeded through it before the bridge starts, and the bridge samples
// it at retained checkpoint/legacy moments, never under a read cut. Explicit
// pending-ask pages sample only the ask snapshot outside projection locks. Direct task/goal
// carriers bypass it and patch cached projections. That is the whole point of
// the interface: it collapses sixteen separately
// injected read-time callbacks into one seam with one caller, so a reader can
// see at a glance where session state enters the daemon's projection and can be
// sure it is not under the ordinary read cut.
//
// ADDING A METHOD HERE IS A CONCURRENCY DECISION, not just a wiring one. The
// sampling runs on the authoritative consumer's drain goroutine, so a sample
// that waits on a lock a session emitter holds wedges both (BridgeEvent's LOCK
// RULE note has the full argument). What stops that is the type on the other
// side of the seam: cmd/evener's implementation reaches the session as
// agent.EnvelopeSampling, so a new value has to be declared there, where the
// rule is written and where agent's own suite proves it.
type ThreadEnvelopeSource interface {
	LatestExecutionTurnID() string
	// ContextStatus returns the context pair from one shared history snapshot
	// and one profile/measurement snapshot, not a globally atomic session
	// instant.
	ContextStatus() (ContextMetrics, float64)
	DetailedStatus() DetailedStatus
	ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64)
	TaskAggregate() *appwire.TaskAggregate
	WorkMetrics() (workMillis int64, usage *appwire.EvenerUsage, activeTurnStartedAt int64)
	FailedToolCalls() (count int, measured bool)
	// PendingAskSnapshot returns the excerpt and complete pending set together.
	PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState)
	// AwaitingAnswerState reports whether the session ended its turn with
	// send_and_await_answer and the paused execution turn ID, sampled together.
	AwaitingAnswerState() (bool, string)
	// RestingFailure summarizes the failed turn the session rests on, nil
	// when it rests on none.
	RestingFailure() *appwire.ThreadFailure
	PendingEscalations() []appwire.SandboxEscalationRequested
	ReasoningInfo() (effort string, levels []string, supportsReasoning bool, defaultEffort string)
	VisionModel() string
	SessionMeta() schema.SessionMeta
}

// envelopeFacet names one independently sampled group of envelope fields. A
// facet is the unit the checkpoint/legacy event map works in: an event declares
// which sampled facets it can have moved, and only those are re-sampled. Typed
// task/goal updates are intentionally handled outside this map.
//
// The grouping follows what one call to the source returns, so a facet can
// never be half-written.
type envelopeFacet uint32

const (
	facetContext envelopeFacet = 1 << iota
	facetDiagnostics
	facetQueue
	facetTasks
	facetGoal
	facetWork
	facetFailures
	facetAsk
	facetEscalations
	facetReasoning
	facetVision
	facetMeta
	// facetTurnFailure is the summary of the failed turn the session rests on
	// (S1c). A failed turn ends with TURN_ENDED, which samples every facet (the
	// failed-turn path emits nothing else), and a snapshot shows that summary
	// only while the status is systemError, so one left over once the next
	// turn starts is never read. Mid-turn it is the summary of a model call
	// waiting out a usage limit: MODEL_RETRY announces the wait, and another
	// MODEL_RETRY, with no delay, announces the retry that ends it; the
	// call's next answer (ASSISTANT_TEXT_END) and a model switch
	// (MODEL_CHANGED) re-sample it too.
	facetTurnFailure
	facetFrontier
)

// facetAll is every facet. Used for the seed at identity install, which is the
// one moment every value changes at once because the session itself changed.
const facetAll = facetContext | facetDiagnostics | facetQueue | facetTasks |
	facetGoal | facetWork | facetFailures | facetAsk | facetEscalations |
	facetReasoning | facetVision | facetMeta | facetTurnFailure | facetFrontier

// facetMeters is the facets metersLocked reads.
const facetMeters = facetContext | facetWork

// facetsByEvent maps a session event to the envelope facets it can have moved.
//
// THIS TABLE IS THE FRESHNESS CONTRACT. A facet is current exactly when every
// event that can move it appears here against that facet. An event absent from
// the table samples nothing, which is what keeps the hot path free: token
// deltas, tool output deltas and reasoning deltas move no envelope field and
// must never be listed.
//
// It is one table in one file on purpose. The alternative -- a publish call at
// each of the ~70 places inside agent and its subsystems where these values
// actually change -- spreads the same contract across eight packages with no
// compiler net over it, where a forgotten site yields a wire field that is
// permanently stale and still reads as plausible.
//
// The cost of that choice, stated plainly: most sampling here is a pull
// relocated from read time to change time. Tasks and goals are the deliberate
// exceptions: their direct typed events patch the cache in CommitProjection,
// while this table retains only checkpoint/legacy recovery for them. Queue,
// meta, escalations, and reasoning's level/support half could be converted one
// at a time later without touching the read path.
var facetsByEvent = map[events.EventKind]envelopeFacet{
	// THE THREE CHECKPOINTS. A session opening or closing restates everything
	// about it, and so does a turn boundary.
	//
	// TURN_ENDED is facetAll deliberately, and it is what makes a whole class of
	// gap structurally impossible rather than individually remembered. Several
	// values move DURING a turn with no event of their own: the reasoning effort
	// is reassigned every model round from the task store and again by loop
	// detection, MCP servers record connection errors, the goal tool's terminal
	// verdict is deferred to the next gate. Worse, the failed-turn return path
	// emits ONLY this event, so anything not re-read here would freeze until the
	// next cleanly-ending turn -- which never comes if the user stops after a
	// failure. Sampling everything once per turn costs one jobs.jsonl read and
	// one task-store read per turn, which is the right price for that.
	events.EventSessionStart:           facetAll,
	events.EventSessionEnd:             facetAll,
	events.EventTurnEnded:              facetAll,
	events.EventExecutionFirstRecorded: facetFrontier,

	// Queue mutations. QUEUE_CHANGED is the direct announcement; the turn-start
	// events are here because a queued entry is CONSUMED into a turn without a
	// QUEUE_CHANGED of its own, and because the client-mutation store's
	// pending-execution set transitions on incorporation and completion.
	//
	// USER_INPUT carries facetMeta because an unnamed thread's preview falls back
	// to meta.OriginalPrompt, which is derived from the first user turn in
	// history: without it a new thread lists as its raw session id for its whole
	// first turn.
	events.EventQueueChanged: facetQueue,
	events.EventEnvironment:  facetContext,
	events.EventUserInput:    facetQueue | facetWork | facetContext | facetAsk | facetMeta | facetFrontier,
	// TURN_STARTED is a turn-OPENING event, so it sits here rather than with
	// TURN_ENDED's facetAll: the checkpoint argument above is about a turn
	// ENDING -- values that drifted during it, and a failed turn that emits
	// nothing else. What a turn opening actually moves is ActiveTurnStartedAt,
	// which facetWork samples, and which is why USER_INPUT carries it too.
	// Without this row thread/read reports an active thread whose turn started
	// at zero for the whole first round of every notification turn.
	//
	// facetQueue is deliberately NOT here: it samples the client input queue
	// and pending mutations, which a notification turn opening does not touch
	// (the queue it drains is the job-notification rail). Nor facetAsk: a wake
	// arriving while a question is pending is refused before it ever reaches
	// the boundary.
	events.EventTurnStarted:      facetWork,
	events.EventSteeringInjected: facetQueue | facetAsk | facetContext | facetFrontier,

	// A completed tool call appends its result to history (context), can be the
	// ask_user whose completion sets the pending-ask bit, and can be a task tool.
	//
	// facetFailures is the one row where the write-then-emit ordering does NOT
	// hold: TOOL_CALL_END is emitted from execToolBatch, and the write that
	// advances the transcript writer's counter happens afterwards in
	// persistToolResults (agent/session_lifecycle.go). So this sample can be one
	// tool call behind. That is not a regression -- the read-time pull it
	// replaced sampled at the same instant, inside the commit for this same
	// event -- and TURN_ENDED re-reads the facet after persistence, so the figure
	// is exact by the turn boundary. It is listed here because the count usually
	// HAS advanced (from earlier calls in the batch) and the finer-grained stamp
	// is worth having; not because the ordering guarantee applies.
	events.EventToolCallEnd: facetFailures | facetAsk | facetTasks | facetContext,

	// A model response moves cumulative usage and context pressure; a side call,
	// which can run with no turn around it, moves usage alone. Compaction
	// rewrites history outright, and an idle /compact has no turn boundary to
	// rescue the preview it can change.
	events.EventAssistantTextEnd:  facetContext | facetWork | facetTurnFailure | facetFrontier,
	events.EventSubLMUsage:        facetWork,
	events.EventCommunicate:       facetContext,
	events.EventContextCompaction: facetContext | facetMeta,
	events.EventCompactionTurn:    facetContext,

	// Values whose events are not direct task/goal carriers.
	events.EventSessionNameChanged:     facetMeta,
	events.EventModelChanged:           facetReasoning | facetContext | facetDiagnostics | facetTurnFailure,
	events.EventReasoningEffortChanged: facetReasoning,
	events.EventVisionModelChanged:     facetVision,

	// Goal state. GOAL_UPDATED is the direct structured carrier for every mutation.
	// It also refreshes diagnostics because update_goal enters the tool surface
	// exactly when a goal is configured. The older lifecycle events remain
	// refresh triggers for compatibility with producers that predate the
	// structured update.
	events.EventGoalUpdated:      facetDiagnostics,
	events.EventGoalContinuation: facetGoal | facetQueue | facetAsk | facetFrontier,
	events.EventGoalEnded:        facetGoal,

	// A model call waiting out a usage limit announces the wait as a retry
	// whose delay runs to the reset, and the retry that ends it as one with no
	// delay (facetTurnFailure above).
	events.EventModelRetry: facetTurnFailure,

	// Sandbox escalations block a tool call awaiting a human.
	events.EventSandboxEscalationRequested: facetEscalations,
	events.EventSandboxEscalationResolved:  facetEscalations,

	// Jobs are part of DetailedStatus. A running job's OutputBytes advances with
	// no event at all (agent/jobs.go stamps it live from the output buffer), so
	// that one number lags by up to one job event. It is a progress counter, not
	// a correctness field: no notification announces diagnostics, so nothing
	// about the response cut depends on it, and no consumer treats it as
	// terminal.
	events.EventJobStarted:           facetDiagnostics,
	events.EventJobFinished:          facetDiagnostics,
	events.EventDelegateUpdated:      facetDiagnostics,
	events.EventPluginLoaded:         facetDiagnostics,
	events.EventToolInventoryChanged: facetDiagnostics,
}

// SetThreadEnvelopeSource installs the seam the bridge samples session state
// through. Install it before serving anything. A nil source leaves the envelope
// at whatever was last written, which is the correct answer for a daemon with no
// session attached.
func (s *Server) SetThreadEnvelopeSource(src ThreadEnvelopeSource) {
	s.mu.Lock()
	s.appEnvelopeSource = src
	s.appEnvelopeSourceGeneration++
	s.appEnvelope.PendingQuestion = nil
	s.appEnvelope.PendingAsk = nil
	s.appEnvelope.AwaitingAnswer = false
	s.appEnvelope.AwaitingAnswerTurnID = ""
	s.appEnvelope.resetQueueSampleFence()
	s.mu.Unlock()
}

// SetClientMutationProjectionFunc installs a queue/pending-input sampler for an
// owner with no native session, such as an ACP worker. The envelope samples it
// when no full ThreadEnvelopeSource is installed; the revision is read from the
// same mutation-store snapshot as the projection.
func (s *Server) SetClientMutationProjectionFunc(fn func() (appwire.QueueState, []appwire.PendingMutation, uint64)) {
	s.mu.Lock()
	s.clientMutationProjection = fn
	s.appEnvelopeSourceGeneration++
	s.appEnvelope.resetQueueSampleFence()
	s.mu.Unlock()
}

// SetClientConversationProvenanceFunc installs an input-provenance sampler for
// an owner with no native session, such as an ACP worker.
func (s *Server) SetClientConversationProvenanceFunc(fn func() *appwire.ConversationProvenanceState) {
	s.mu.Lock()
	s.clientConversationProvenance = fn
	s.appEnvelopeSourceGeneration++
	s.mu.Unlock()
}

// SetPendingAskSnapshotFunc installs a pending-ask sampler for an owner with
// no full ThreadEnvelopeSource, such as a full-mode ACP root hosting ask_user.
func (s *Server) SetPendingAskSnapshotFunc(fn func() (*appwire.PendingQuestion, *appwire.PendingAskState)) {
	s.mu.Lock()
	s.pendingAskSnapshot = fn
	s.appEnvelopeSourceGeneration++
	s.appEnvelope.PendingQuestion = nil
	s.appEnvelope.PendingAsk = nil
	s.mu.Unlock()
}

// resetQueueSampleFence clears the queue/pending sample watermark so a newly
// installed source or sampler is accepted from any mutation-store revision.
func (e *threadEnvelope) resetQueueSampleFence() {
	e.queueSampleRevision = 0
}

// RefreshThreadEnvelope re-samples every facet for the root's pre-bridge seed.
// SessionStart subsequently reaffirms or replaces current work from its
// self-contained seed inside the first projection commit.
func (s *Server) RefreshThreadEnvelope() {
	s.refreshFacets(facetAll)
}

// RefreshPendingAsk samples the pending-ask facet immediately so a subsequent
// status transition (such as SetProcessingTurn) stamps the updated ask state.
func (s *Server) RefreshPendingAsk() {
	s.refreshFacets(facetAsk)
}

// RefreshPendingAskAndNotify refreshes the pending-ask facet and emits a
// thread/status/changed notification when AskPending transitions while idle,
// so live subscribers drop a cleared pending question immediately on Stop.
func (s *Server) RefreshPendingAskAndNotify() {
	before := s.envelopeAskPending()
	s.refreshFacets(facetAsk)
	after := s.envelopeAskPending()
	if before == after {
		return
	}
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		threadID, ref := s.appRootIdentityLocked()
		processing := s.processing
		statusType := appStatus(s.status.State, processing)
		s.mu.Unlock()
		if threadID == "" || processing {
			return nil
		}
		return s.recordAppNotifications(threadID, []pendingAppNotification{{
			threadID: threadID,
			ref:      ref,
			method:   appwire.NotifyThreadStatusChanged,
			params: appwire.ThreadStatusChangedParams{
				ThreadID: threadID,
				Ref:      ref,
				Status:   appwire.ThreadStatus{Type: statusType},
			},
		}})
	})
}

// refreshThreadEnvelopeForEvent samples the checkpoint/legacy facets ev can
// have moved. Direct task and goal carriers are absent by design and patch the
// cache inside RecordAppEvent's projection commit.
//
// For events that retain sampling, it runs in the bridge BEFORE RecordAppEvent
// projects ev. Where a session writes its state before emitting the checkpoint,
// the sampled envelope can only lead that notification, never lag it. Direct
// task/goal updates instead obtain the stronger guarantee by installing their
// typed state in the projection commit itself.
//
// That write-then-emit guarantee is the session's, not this function's, and it
// does not hold everywhere -- see the facetFailures note on TOOL_CALL_END. Where
// it does not hold, the sample is no worse than the read-time pull it replaced,
// because that pull ran inside the commit for the very same event.
func (s *Server) refreshThreadEnvelopeForEvent(ev events.SessionEvent) {
	facets, ok := facetsByEvent[ev.Kind]
	if !ok {
		return
	}
	if data, ok := ev.Data.(events.TurnStartedData); ev.Kind == events.EventTurnStarted && ok && data.GoalResume {
		// A silent goal resume opens a turn with no GOAL_CONTINUATION behind
		// it, so the goal, queue, ask and frontier facets would ride stale
		// until some later event sampled them. Only the goal-resume flavor
		// broadens; an ordinary turn start keeps its facetWork-only row.
		facets |= facetsByEvent[events.EventGoalContinuation]
	}
	s.refreshFacets(facets)
}

// refreshFacets samples the named facets from the installed source and stores
// them. Sampling happens OUTSIDE s.mu: a source call can take the session's own
// mutex, the task store's, or read jobs.jsonl, and holding s.mu across that
// would put session I/O back under a lock the read path takes. The store is a
// separate, purely in-memory critical section.
func (s *Server) refreshFacets(facets envelopeFacet) {
	s.mu.RLock()
	src := s.appEnvelopeSource
	sourceGeneration := s.appEnvelopeSourceGeneration
	threadID := s.appThreadID
	sourceID := s.appSourceID
	taskCarrierGeneration := s.appEnvelope.taskCarrierGeneration
	goalCarrierGeneration := s.appEnvelope.goalCarrierGeneration
	cwdCarrierGeneration := s.appEnvelope.cwdCarrierGeneration
	notesCarrierGeneration := s.appEnvelope.notesCarrierGeneration
	urlsCarrierGeneration := s.appEnvelope.urlsCarrierGeneration
	activeTurnID := s.appActiveTurnID
	ref := s.appRef
	projectionFn := s.clientMutationProjection
	provenanceFn := s.clientConversationProvenance
	pendingAskFn := s.pendingAskSnapshot
	s.mu.RUnlock()
	if src == nil {
		var allowed envelopeFacet
		if projectionFn != nil {
			allowed |= facetQueue
		}
		if pendingAskFn != nil {
			allowed |= facetAsk
		}
		facets &= allowed
		if facets == 0 {
			return
		}
	}
	stampSourceID := sourceID
	if stampSourceID == "" {
		stampSourceID = "local"
	}
	if ref == "" {
		ref = appwire.Ref{SourceID: stampSourceID, ThreadID: threadID}.String()
	}

	var next threadEnvelope
	if facets&facetFrontier != 0 {
		next.LatestExecutionTurnID = src.LatestExecutionTurnID()
	}
	if facets&facetContext != 0 {
		next.ContextMetrics, next.ContextPressure = src.ContextStatus()
	}
	if facets&facetDiagnostics != 0 {
		detailed := src.DetailedStatus()
		next.Detailed = &detailed
	}
	if facets&(facetQueue|facetContext) != 0 {
		if provenance, ok := src.(conversationProvenanceSource); ok {
			next.ConversationProvenance = provenance.ConversationProvenance()
		} else if src == nil && provenanceFn != nil {
			next.ConversationProvenance = provenanceFn()
		}
	}
	if facets&facetQueue != 0 {
		if src != nil {
			next.Queue, next.PendingMutations, next.queueSampleRevision = src.ClientMutationProjectionSnapshot()
		} else if projectionFn != nil {
			next.Queue, next.PendingMutations, next.queueSampleRevision = projectionFn()
		}
	}
	if facets&facetTasks != 0 {
		next.Tasks = src.TaskAggregate()
		next.TaskStoreOwnerSessionID = threadID
	}
	if facets&facetWork != 0 {
		next.WorkMillis, next.Usage, next.ActiveTurnStartedAt = src.WorkMetrics()
	}
	if facets&facetFailures != 0 {
		// An unmeasured count stays absent. A zero here would let a daemon that
		// never counted anything claim in the session's own chrome that the run
		// was clean.
		if count, measured := src.FailedToolCalls(); measured {
			next.FailedToolCalls = &count
		}
	}
	if facets&facetAsk != 0 {
		if src != nil {
			next.PendingQuestion, next.PendingAsk = src.PendingAskSnapshot()
			next.AwaitingAnswer, next.AwaitingAnswerTurnID = src.AwaitingAnswerState()
		} else if pendingAskFn != nil {
			next.PendingQuestion, next.PendingAsk = pendingAskFn()
		}
		next.PendingQuestion = appwire.ClonePendingQuestion(next.PendingQuestion)
		next.PendingAsk = appwire.ClonePendingAsk(next.PendingAsk)
	}
	if facets&facetTurnFailure != 0 {
		next.Failure = src.RestingFailure()
		// A wait summary is bound to the execution that supplied it, read
		// from the same hold as the identity test below so the binding names
		// the turn that was running when the session wrote this sample.
		// Ordinary resting failures carry no binding and serve as before.
		if next.Failure != nil && next.Failure.ResumesAt > 0 {
			next.failureWaitTurnID = activeTurnID
		}
	}
	if facets&facetEscalations != 0 {
		next.PendingEscalations = src.PendingEscalations()
		// Stamp each card with this thread's identifiers HERE, at the write, so
		// the read hands out the stored slice without touching it. Stamping on
		// the read would mutate installed state through the copy every reader
		// takes.
		for i := range next.PendingEscalations {
			next.PendingEscalations[i].ThreadID = threadID
			next.PendingEscalations[i].Ref = ref
		}
	}
	if facets&facetReasoning != 0 {
		next.ReasoningEffort, next.ReasoningEffortLevels, next.SupportsReasoning, next.DefaultReasoningEffort = src.ReasoningInfo()
	}
	if facets&facetVision != 0 {
		next.VisionModel = src.VisionModel()
	}
	if facets&(facetMeta|facetGoal) != 0 {
		meta := src.SessionMeta()
		if facets&facetMeta != 0 {
			next.WorkingDir = meta.EnvInfo.WorkingDir
			next.Name = strings.TrimSpace(meta.Name)
			next.Preview = strings.TrimSpace(schema.SessionDisplayName(meta))
			if !meta.LastTurnEndedAt.IsZero() {
				next.LastTurnEndedAt = meta.LastTurnEndedAt.UnixMilli()
			}
			next.LastMessage = meta.LastMessage
			next.Access = appwire.SessionAccess(meta.Config.Sandbox, meta.Config.SandboxNet)
			next.Manager = meta.Manager
			next.ProjectManager = meta.ProjectManager
			next.SessionSpawning = meta.Config.SessionSpawning
			next.DisableMemory = meta.Config.DisableMemory
			next.NonInteractive = meta.Config.NonInteractive
		}
		if facets&facetGoal != 0 {
			if meta.Goal != nil {
				next.Goal = &appwire.GoalState{Objective: meta.Goal.Objective, Status: meta.Goal.Status, Iterations: meta.Goal.Iterations}
			}
			// Canonical normalization can clamp immediately after a space.
			// Project its exact text rather than normalizing it a second time.
			next.HumanNote = meta.HumanNote
			next.AgentNote = meta.AgentNote
			if len(meta.SessionURLs) > 0 {
				urls := make([]appwire.SessionURL, 0, len(meta.SessionURLs))
				for _, u := range meta.SessionURLs {
					urls = append(urls, appwire.SessionURL{ID: u.ID, URL: u.URL, Label: u.Label, AddedBy: u.AddedBy, AddedAt: u.AddedAt})
				}
				next.SessionURLs = urls
			} else {
				next.SessionURLs = nil
			}
		}
	}

	s.mu.Lock()
	// Re-test the identity in the same hold as the write, exactly as
	// applySessionEventStatus does, and drop a sample that no longer describes
	// this daemon's session.
	//
	// Sampling above ran outside s.mu and took no projection lock, so unlike the
	// read-time pull this replaced it is NOT mutually excluded from
	// ReplaceAppIdentity's commit -- and in production it genuinely interleaves,
	// because thread/clear runs that commit while the outgoing session's bridge is
	// still draining and only closes it afterwards. Storing a sample taken
	// before the replacement would publish the retired session's title, queue,
	// failure count and escalation cards under its successor's identity, with
	// nothing afterwards to correct it. The fix is NOT to sample under the gate:
	// that is the I/O this change exists to move off it.
	if s.appThreadID == threadID && s.appSourceID == sourceID && s.appEnvelopeSourceGeneration == sourceGeneration {
		assignFacets := facets
		if assignFacets&facetTasks != 0 && s.appEnvelope.taskCarrierGeneration != taskCarrierGeneration {
			assignFacets &^= facetTasks
		}
		if assignFacets&facetGoal != 0 && s.appEnvelope.goalCarrierGeneration != goalCarrierGeneration {
			assignFacets &^= facetGoal
		}
		cwdStale := s.appEnvelope.cwdCarrierGeneration != cwdCarrierGeneration
		// The notes and URLs carriers ride the goal facet's sample (SessionMeta
		// holds Goal, HumanNote, AgentNote, and SessionURLs together), so the
		// guard cannot clear the whole facet the way the task/goal guards do —
		// that would drop the sampled Goal alongside the stale fields. The
		// overlapping-carrier cases are handled inside assign: each group keeps
		// the carrier's fields and the sample supplies the rest, including Goal.
		// The notes pair and the URL list are compared independently, mirroring
		// their independent carriers.
		notesStale := s.appEnvelope.notesCarrierGeneration != notesCarrierGeneration
		urlsStale := s.appEnvelope.urlsCarrierGeneration != urlsCarrierGeneration
		s.appEnvelope.assign(assignFacets, next, cwdStale, notesStale, urlsStale)
	}
	generation := s.appEnvelope.pendingMutationsGeneration
	announced := s.appEnvelope.pendingMutationsAnnouncedGeneration
	s.mu.Unlock()
	s.commitConversationProvenance(threadID, sourceID, ref, sourceGeneration, next.ConversationProvenance)
	if generation == announced {
		return
	}
	// An input that left the set because a turn took it is in the transcript.
	// Tell clients once history shows it there, so it is never in neither.
	announce := func() { s.announcePendingMutations(threadID, sourceID, ref, generation) }
	if history := s.appHistories.get(threadID); history == nil || !history.publishAfterRecorded(announce) {
		announce()
	}
}

// announcePendingMutations tells subscribers which accepted inputs wait, at
// most once per generation of the installed set. The set is read inside the
// commit, so a frame never carries an older one than a read answered before it.
// A generation that a later one overtook is not announced: the later set can
// lack an input that history does not show yet, and its own announcement waits
// for that.
func (s *Server) announcePendingMutations(threadID, sourceID, ref string, generation uint64) {
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.appThreadID != threadID || s.appSourceID != sourceID ||
			s.appEnvelope.pendingMutationsGeneration != generation || s.appEnvelope.pendingMutationsAnnouncedGeneration == generation {
			return nil
		}
		s.appEnvelope.pendingMutationsAnnouncedGeneration = generation
		return []appserver.SequencedNotification{s.appNotifier.Record(ref, appwire.NotifyPendingMutationsChanged, appwire.PendingMutationsChangedParams{
			ThreadID: threadID, Ref: ref, PendingMutations: withoutImageBytes(s.appEnvelope.PendingMutations),
		})}
	})
}

// withoutImageBytes is a copy of pending for a push, never nil. Every move of the
// set goes whole to every subscriber and stays in the replay history, so the
// bytes of its images travel only in the reads, which answer with pending itself.
func withoutImageBytes(pending []appwire.PendingMutation) []appwire.PendingMutation {
	pushed := append([]appwire.PendingMutation{}, pending...)
	for i := range pushed {
		pushed[i].Input = slices.Clone(pushed[i].Input)
		for j := range pushed[i].Input {
			if pushed[i].Input[j].Type == "image" {
				pushed[i].Input[j].Data = nil
			}
		}
	}
	return pushed
}

// assign copies exactly the named facets out of next. notesStale and urlsStale
// name the overlapping-carrier cases: a notes carrier or a URLs carrier
// committed after this sample was taken, so the sampled fields that carrier
// owns are older than the installed carrier and must not overwrite it. The two
// groups are independent, mirroring the carriers: a notes commit fences
// HumanNote/AgentNote but not SessionURLs, and a URLs commit fences SessionURLs
// but not the notes pair. The sampled Goal still applies — Goal has its own
// carrier — so the facet splits: Goal from the sample, and from the sample
// whichever groups no newer carrier has overwritten.
//
// Writing through one method keeps the facet-to-field mapping in a single
// place: a field added to the struct without a line here is a field that is
// sampled and then dropped, which is far easier to see in six lines of
// assignment than spread across the sampler.
func (e *threadEnvelope) assign(facets envelopeFacet, next threadEnvelope, cwdStale, notesStale, urlsStale bool) {
	if facets&facetFrontier != 0 {
		e.LatestExecutionTurnID = next.LatestExecutionTurnID
	}
	if facets&facetContext != 0 {
		e.ContextPressure = next.ContextPressure
		e.ContextMetrics = next.ContextMetrics
	}
	if facets&facetDiagnostics != 0 {
		e.Detailed = next.Detailed
	}
	if facets&facetQueue != 0 {
		// The mutation-store revision orders concurrent queue/pending samples.
		if next.queueSampleRevision >= e.queueSampleRevision {
			e.Queue = next.Queue
			if !slices.EqualFunc(e.PendingMutations, next.PendingMutations, func(a, b appwire.PendingMutation) bool { return reflect.DeepEqual(a, b) }) {
				e.pendingMutationsGeneration++
			}
			e.PendingMutations = next.PendingMutations
			e.queueSampleRevision = next.queueSampleRevision
		}
	}
	if facets&facetTasks != 0 {
		e.Tasks = next.Tasks
		e.TaskStoreOwnerSessionID = next.TaskStoreOwnerSessionID
	}
	if facets&facetGoal != 0 {
		e.Goal = next.Goal
		if !notesStale {
			e.HumanNote = next.HumanNote
			e.AgentNote = next.AgentNote
		}
		if !urlsStale {
			e.SessionURLs = next.SessionURLs
		}
	}
	if facets&facetWork != 0 {
		e.WorkMillis = next.WorkMillis
		e.Usage = next.Usage
		e.ActiveTurnStartedAt = next.ActiveTurnStartedAt
	}
	if facets&facetFailures != 0 {
		e.FailedToolCalls = next.FailedToolCalls
	}
	if facets&facetAsk != 0 {
		e.AwaitingAnswer = next.AwaitingAnswer
		e.AwaitingAnswerTurnID = next.AwaitingAnswerTurnID
		// The excerpt and state are one sample. Revisions only order samples
		// within a boot, and a source replacement resets the stored state.
		if e.PendingAsk == nil || next.PendingAsk != nil &&
			(e.PendingAsk.InstanceID != next.PendingAsk.InstanceID ||
				appwire.CompareBootGeneration(e.PendingAsk.BootGeneration, next.PendingAsk.BootGeneration) == appwire.BootGenerationReplace ||
				e.PendingAsk.BootGeneration == next.PendingAsk.BootGeneration && e.PendingAsk.Revision < next.PendingAsk.Revision) {
			e.PendingQuestion = next.PendingQuestion
			e.PendingAsk = next.PendingAsk
		}
	}
	if facets&facetTurnFailure != 0 {
		e.Failure = next.Failure
		e.failureWaitTurnID = next.failureWaitTurnID
	}
	if facets&facetEscalations != 0 {
		e.PendingEscalations = next.PendingEscalations
	}
	if facets&facetReasoning != 0 {
		e.ReasoningEffort = next.ReasoningEffort
		e.ReasoningEffortLevels = next.ReasoningEffortLevels
		e.SupportsReasoning = next.SupportsReasoning
		e.DefaultReasoningEffort = next.DefaultReasoningEffort
	}
	if facets&facetVision != 0 {
		e.VisionModel = next.VisionModel
	}
	if facets&facetMeta != 0 {
		if !cwdStale {
			e.WorkingDir = next.WorkingDir
		}
		e.Name = next.Name
		e.Preview = next.Preview
		e.LastTurnEndedAt = next.LastTurnEndedAt
		e.LastMessage = next.LastMessage
		e.Access = next.Access
		e.Manager = next.Manager
		e.ProjectManager = next.ProjectManager
		e.SessionSpawning = next.SessionSpawning
		e.DisableMemory = next.DisableMemory
		e.NonInteractive = next.NonInteractive
	}
}
