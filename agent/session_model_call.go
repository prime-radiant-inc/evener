package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// ModelAttemptMetadata records continuation, endpoint, and attempt-grouping
// details captured across one model call (including any fallback retries) for
// the attempted or successful semantic assistant turn.
type ModelAttemptMetadata struct {
	conversation   *conversationRequest
	HistoryMode    llm.HistoryMode
	EndpointFamily string
	// Protocol is the wire protocol of the attempt that answered, read back
	// from the round's attempt group. It is empty when an override served the
	// call, because an override makes no transport attempt.
	Protocol                string
	EndpointURL             string
	RequestModel            string
	RequestFingerprint      string
	StorageScopeFingerprint string
	ContextMarker           string
	ContextBoundary         string
	AttemptGroupID          string
	PreviousResponseIDHash  string
	ConversationIDHash      string
	ResponseIDHash          string
	StoragePolicyLabel      string
}

func singleAttemptRequestMetadata(req llm.Request) (llm.Request, ModelAttemptMetadata) {
	if req.HistoryMode == "" {
		req.HistoryMode = llm.HistoryModeFullHistory
	}
	meta := ModelAttemptMetadata{
		HistoryMode:    req.HistoryMode,
		RequestModel:   req.Model,
		AttemptGroupID: newAttemptGroupID(),
	}
	if req.Continuation != nil {
		meta.EndpointFamily = req.Continuation.EndpointFamily
		meta.RequestFingerprint = req.Continuation.RequestFingerprint
		meta.StorageScopeFingerprint = req.Continuation.StorageScopeFingerprint
		meta.ContextMarker = req.Continuation.ContextMarker
		meta.ContextBoundary = req.Continuation.ContextBoundary
		meta.PreviousResponseIDHash = req.Continuation.PreviousResponseIDHash
		meta.ConversationIDHash = req.Continuation.ConversationIDHash
		meta.StoragePolicyLabel = req.Continuation.StoragePolicyLabel
	}
	return req, meta
}

func newAttemptGroupID() string {
	return identifier.MustNewAgentCallID()
}

func completeAttemptMetadata(meta ModelAttemptMetadata, resp llm.Response) ModelAttemptMetadata {
	if resp.Raw != nil {
		if endpoint, _ := resp.Raw["endpoint_url"].(string); endpoint != "" {
			meta.EndpointURL = llm.SanitizeEndpointURL(endpoint)
		}
		if idHash, _ := resp.Raw["id_hash"].(string); idHash != "" {
			meta.ResponseIDHash = idHash
		}
	}
	return meta
}

// effectiveReasoningEffort decides the reasoning effort for one round without
// touching the session's configured value: the current in-progress task's
// override wins when set, even when lower. Deliberately cheap tasks are a
// feature.
func effectiveReasoningEffort(cfg, override string) string {
	if override != "" {
		return override
	}
	return cfg
}

// prepareModelRequestWithError runs the per-round input phases and assembles the
// llm.Request for the round. It snapshots the model inputs (profile, system
// prompt, tool definitions, reasoning effort) under s.mu — keeping the round on
// one consistent model and removing the lock-free read races (PRI-1958 A2/A4) —
// then applies context management and expands history. It records the
// SystemPrompt, ContextMgmt, and HistoryExpand phase timings into t.
//
// It also returns the full-history message list a planned continuation delta was
// cut from. That list is the round's, not the request's: the retry after a
// rejected anchor rebuilds from it, and nothing on the wire ever carries it.

// admitCompactionAuxiliaryCall re-asks the controller for the lease this turn
// holds, immediately before an auxiliary provider call (the compaction note
// elicitor or the summarizer) dispatches (LIFE-01, #2340).
//
// The lease is validated once at the start of preparation, but a Stop can record
// its durable fence at any point after. The main request is protected by
// BeginModelRequest at dispatch; these auxiliary calls have no such claim, so the
// same admission is applied here or a Stop recorded between preparation and
// compaction would still let a summarizer request out.
//
// A session with no controller, or a turn with no lease, is not this gate's
// business: an unleased turn's provider calls are the ordinary non-delegate
// path, and duplicating the lease check here would refuse maintenance work
// that never reaches a provider.
func (s *Session) admitCompactionAuxiliaryCall(ctx context.Context) error {
	lease, ok := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease)
	if !ok || s.delegateController == nil {
		return nil
	}
	return s.delegateController.admitModelRequestLease(lease)
}

func (s *Session) prepareModelRequestWithError(ctx context.Context, round int, t *events.RoundTimings) (profile *provider.Profile, sys string, history []llm.Message, req llm.Request, fullHistory []llm.Message, reasoningEffort string, err error) {
	// A lease's admission comes FIRST, before any phase that can reach a
	// provider. This function is not only a request builder: the
	// context-management phase below elicits a compaction note
	// (maybeElicitNoteBeforeCompaction) and summarizes history inside
	// ManageContext, both of which are provider calls. A check placed after
	// those phases would refuse the round only after the turn had already
	// spent one, which is the very thing it exists to prevent.
	//
	// A root session is not a delegate and has no generation to hold, so it
	// keeps the ordinary path.
	if _, leased := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); leased {
		// A lease in context is not enough: it must still be the child's live
		// generation, and no stop may be pending. The fold's provider calls are
		// cancelled by the round's context, but a stop recorded between that
		// cancellation check and compaction's own start would otherwise let a
		// fenced turn spend a summarizer request.
		if err := s.admitCompactionAuxiliaryCall(ctx); err != nil {
			return nil, "", nil, llm.Request{}, nil, "", err
		}
	}
	if err := s.flushPendingDelegateDeliveries(); err != nil {
		return nil, "", nil, llm.Request{}, nil, "", err
	}
	// A skill-bearing steering message whose admission never reached durable
	// obligations is retained in memory (admitPreparedSkillSelection). Retry it
	// here, before this request is built, so the turn either carries the
	// instructions the selection asked for or fails visibly — the steering prose
	// is already durable, so dispatching without the selection would silently
	// process the user's request with its instructions missing.
	if err := s.admitPendingSkillSelections(); err != nil {
		return nil, "", nil, llm.Request{}, nil, "", err
	}
	// --- Phase: SystemPrompt ---
	tPhaseStart := s.sclock().Now()

	// Re-derive the CLI-MCP exclusion before the prompt and tool definitions are
	// snapshotted below. A project or global config edited after startup can make
	// a name the startup classification excluded reachable again, and nothing
	// else on the request path notices: the caches are otherwise rebuilt only
	// when a delegate ceiling build happens to move the version. Refreshing here
	// is what makes the EDIT the trigger, so the next request's roster and
	// delegate schema agree with the configuration on disk.
	s.refreshCachesForExclusionChangeContext(ctx)

	effortOverride := ""
	// A resumed session may have a persisted task store without having loaded
	// it in this process yet. The once-guarded accessor also avoids racing a
	// task_list mutation that initializes the store concurrently.
	store := s.getOrCreateTaskStore()
	if current, ok := store.CurrentInProgress(); ok {
		effortOverride = normalizeTaskEffort(strings.TrimSpace(current.ReasoningEffort))
	}
	s.mu.Lock()
	profile = s.profile
	sys = s.cachedSystemPrompt
	// The round's tool-definition work is this hand-off, not a build: the list
	// is built once at session init (rebuildToolDefsCache) and rebuilt only when
	// the tool set itself changes, so a round only takes the cached pair.
	tToolDefsStart := s.sclock().Now()
	toolDefs := s.cachedToolDefs
	toolDefsJSONBytes := s.cachedToolDefsJSONBytes
	// Read beside the list itself: the request sends this list, so its generation
	// is the one the provider's input count covers.
	toolDefsGen := s.toolDefsGen
	t.ToolDefs = s.since(tToolDefsStart)
	// The task override applies to this round only; s.cfg.ReasoningEffort keeps
	// the session's configured effort so it is restored when the task ends.
	reasoningEffort = effectiveReasoningEffort(strings.TrimSpace(s.cfg.ReasoningEffort), effortOverride)
	s.mu.Unlock()
	if s.contextMgr != nil {
		s.contextMgr.SetProfile(profile)
	}

	// The tool-definition window is measured inside this one and reported under
	// its own name, so SystemPrompt takes the remainder: the windows nest, so
	// the remainder is never negative, and the two together cover the phase
	// exactly once.
	t.SystemPrompt = s.since(tPhaseStart) - t.ToolDefs

	// --- Phase: ContextMgmt ---
	tPhaseStart = s.sclock().Now()

	// Repair orphaned tool results through the shared locked helper (capture,
	// repair, and publish are one critical section). The paired history
	// snapshots this request consumes live in the fold attempts and in the
	// HistoryExpand phase below.
	s.repairOrphanedToolResults(ctx, "before model request")
	baselineSynced := s.foldHistoryBeforeRequest(ctx, round, len(sys))

	t.ContextMgmt = s.since(tPhaseStart)

	// --- Phase: HistoryExpand ---
	tPhaseStart = s.sclock().Now()

	// Establish the in-flight-turn boundary (spec N4 exemption) for the
	// paths that published no fold above — no strategy configured, the pass
	// found nothing to install, or both fold attempts lost the race. Initialize
	// round zero's boundary under
	// the history lock before the notes refresh; the final snapshot below
	// captures history and its boundary together. A winning fold already
	// initialized the boundary atomically with publication. Round > 0 has
	// nothing to shrink here: a competing fold's transaction corrects the
	// boundary for whatever it folds.
	if !baselineSynced {
		s.mu.Lock()
		if round == 0 && !s.turnBaselineCaptured {
			s.turnBoundaries.capture(len(s.history))
		}
		s.mu.Unlock()
	}
	// A fold that took the environment block out of history owes the model a
	// restatement of it. Only such a fold sets the flag, so a fold that kept the
	// block still deduplicates, and every other entry kind owns its own append
	// site — the turn's last message stays what that path left it. Round 0
	// also picks up an unemitted communicate-contract diff for restored legacy
	// prompts woken by non-user-input turns without injecting unrelated runtime
	// diffs (such as an idle SetModel before an attention wake).
	foldRemoved := s.envContextFoldRemoved.Swap(false)
	mcpRecovered := s.envContextMCPConnected.Swap(false)
	if foldRemoved || (round == 0 && s.communicateContractDrifted()) || (mcpRecovered && s.envContextDue()) {
		if err := s.maybeAppendEnvironmentContextBeforeTrailingSteering(); err != nil {
			return nil, "", nil, llm.Request{}, nil, "", err
		}
	}

	// Shared-notes refresh AFTER any compaction above: a fold drops the
	// previously projected NOTES_CONTEXT turns from what the model sees, so
	// the next projection must re-emit the current state before this request
	// expands history. This is the common path every entry kind (turn,
	// notification wake, delegate attention) funnels through, so the refresh
	// covers entry paths whose accept step projects nothing.
	s.maybeAppendNotesContext()
	// Independent scope reads share one finite wait for this boundary. Workers
	// only return observations, the owner loop appends currentness transitions.
	s.maybeAppendMemoryContext(ctx, round == 0)
	// Re-snapshot so the request expands the refreshed history. The
	// in-flight boundary is re-captured alongside the final history copy
	// under the same lock: a concurrent compaction landing between the two
	// snapshots would otherwise shrink history and update turnBoundaries.inFlight
	// against the new history while this round expands the old one with the
	// stale boundary, losing thinking/signature content on live fallback
	// rounds (G4). The appended turn is plain user-role text, unaffected by
	// the N4 replay-provenance exemption either way, so re-reading the
	// baseline here changes no exemption decision — it only re-pairs the
	// boundary with the exact history it guards.
	//
	// The capture also holds the transcript door: a fold publishes the
	// compacted history — whose marker references the frontier the fold
	// minted — and records that frontier in the chain only inside its own
	// hold of that door, so a snapshot that waits for the door can never
	// observe the half-committed span between the two. The door-then-session
	// order is the lock order every transcript writer already follows.
	s.attentionMu.Lock()
	s.mu.Lock()
	historyTurns := append([]schema.Turn{}, s.history...)
	// The provider's input count describes this history snapshot and the prompt
	// and tool list the builder is about to send, not whatever history holds
	// when the reply settles: a fold or repair that publishes while the reply
	// streams rewrites history, and a turn accepted after this point was never
	// sent. recordResponseUsage validates and records against this capture.
	s.requestMeasurement = requestMeasurement{
		ok:           true,
		length:       len(historyTurns),
		anchor:       contextmgr.PrefixAnchor(historyTurns, len(historyTurns)),
		revision:     s.historyRevision,
		systemPrompt: sys,
		toolDefsGen:  toolDefsGen,
	}
	// A request's coverage belongs to its history snapshot. A later fold may
	// replace a retracted frontier before this request stages its inputs.
	historyCoverage := s.snapshotConversationCoverageLocked(historyTurns)
	boundaries := s.turnBoundaries
	suppressedDocuments := make(map[string]struct{}, len(s.rejectedToolResultDocuments)+len(s.pendingToolResultDocuments))
	for id := range s.rejectedToolResultDocuments {
		suppressedDocuments[id] = struct{}{}
	}
	for id := range s.pendingToolResultDocuments {
		suppressedDocuments[id] = struct{}{}
	}
	var evictedImages map[string]struct{}
	if len(s.evictedToolResultImages) > 0 {
		evictedImages = make(map[string]struct{}, len(s.evictedToolResultImages))
		for id := range s.evictedToolResultImages {
			evictedImages[id] = struct{}{}
		}
	}
	unfoldedPreviews := s.snapshotPendingToolPreviewsLocked()
	afterSnapshot := s.cfg.testOnly.afterModelHistorySnapshot
	s.mu.Unlock()
	s.attentionMu.Unlock()
	hydrated, hydrateErr := s.hydrateCapturedTurns(ctx, historyTurns)
	if hydrateErr != nil {
		return nil, "", nil, llm.Request{}, nil, "", hydrateErr
	}
	historyTurns = hydrated
	if afterSnapshot != nil {
		afterSnapshot()
	}

	// historyTurns already holds this round's refreshed copy, re-snapshotted
	// above under s.mu; replayScope and the request expand that copy directly
	// rather than taking another one. Do not drop the copy above as redundant
	// work — it is what keeps the boundary paired with the history this round
	// actually expands (see the G4 note there).
	scope := replayScope{
		Instance:       profile.ID(),
		Model:          profile.Model(),
		WireID:         profile.Resolved().WireID,
		Protocol:       profile.Protocol(),
		boundaries:     boundaries,
		ResultToolName: s.resultToolName(),
		dropsToolResult: func(tr *llm.ToolResultData) bool {
			_, rejected := suppressedDocuments[tr.ToolCallID]
			return rejected
		},
		evictsToolResultImage: func(tr *llm.ToolResultData) bool {
			_, evicted := evictedImages[tr.ToolCallID]
			return evicted
		},
		// A dropped document was rejected for delivery, not read successfully;
		// the request copy says so and the transcript keeps the payload (#4465).
		annotateDroppedToolResult: true,
		protocolOf:                s.instanceProtocol,
		canonicalModel:            func(model string) string { return s.canonicalModelID(profile.ID(), model) },
	}
	// presentedTurns is the history this request projects: a leased delegate
	// turn projects the controller's own later snapshot, which can hold turns
	// appended after historyTurns was taken.
	presentedTurns := historyTurns
	// presentedBoundary is the unfiltered snapshot length the skill-rebuild
	// path below uses to find turns appended since the snapshot: the
	// held-attention filter can shrink the projected list without reopening
	// that window.
	presentedBoundary := len(historyTurns)
	// roundLease is the lease this request was admitted under: the skill
	// rebuild must withhold a steer the completed claim never saw (#7205).
	var roundLease *delegateLease
	// heldDropped reports that this request's projection kept a held row out
	// — a nonstandard view of the resident history that must not seed or
	// continue from a stored anchor.
	heldDropped := false
	if lease, ok := ctx.Value(delegateRunLeaseContextKey{}).(delegateLease); ok && s.delegateController != nil {
		roundLease = &lease
		claim, claimErr := s.delegateController.BeginModelRequest(lease)
		if claimErr != nil {
			return nil, "", nil, llm.Request{}, nil, "", claimErr
		}
		// The delegate projects its own snapshot, which can hold turns appended
		// after historyTurns was taken, so its coverage and its in-flight
		// boundary must come from that same snapshot rather than the earlier
		// one: a fold landing in between leaves the earlier boundary indexing
		// turns this snapshot no longer holds, and an in-flight turn that falls
		// below it loses the replay exemption that keeps its thinking.
		var projection delegateModelProjection
		var droppedAt []int
		if ctx.Value(delegateAttentionRunContextKey{}) != nil {
			// An automatic attention drive projects the resident history,
			// including the turns a reopen retained — a user-stopped run's
			// held row would ride this drive's presentation, the immediate
			// restart the stop exists to prevent — so the drive's snapshot
			// settles the holds and keeps the held turns out in one critical
			// section. A send builds no attention run and still presents them.
			projection, droppedAt = s.delegateAutomaticAttentionHistorySnapshotWithCoverage()
			heldDropped = len(droppedAt) > 0
			// Each drop shifts every later turn one position left, so the
			// in-flight and image-ownership boundaries — indexes into the
			// projection — move with each drop strictly before them, the same
			// rule the resident drop applies to the baselines.
			projection.boundaries.shiftForDrops(droppedAt)
		} else {
			projection = s.delegateModelHistorySnapshotWithCoverage()
		}
		snapshot := projection.turns
		hydrated, hydrateErr := s.hydrateCapturedTurns(ctx, snapshot)
		if hydrateErr != nil {
			_ = s.delegateController.AbortModelRequest(claim)
			return nil, "", nil, llm.Request{}, nil, "", hydrateErr
		}
		snapshot = hydrated
		historyCoverage = projection.coverage
		scope.boundaries = projection.boundaries
		// The boundary is the unfiltered snapshot's length: the skill-rebuild
		// path below measures what was appended since this capture against it,
		// and a filtered projection must not reopen that window.
		presentedBoundary = len(snapshot) + len(droppedAt)
		presentedTurns, scope, claimErr = s.delegateController.CompleteModelRequest(claim, snapshot, scope)
		if claimErr != nil {
			_ = s.delegateController.AbortModelRequest(claim)
			return nil, "", nil, llm.Request{}, nil, "", claimErr
		}
		// This snapshot can hold a turn appended after the capture above (a
		// parent steer, say), and the request presents it, so the count the
		// provider returns covers it. Move the measurement onto the presented
		// prefix; a rewrite in between refuses the move, and settlement then
		// drops the pre-rewrite count.
		s.mu.Lock()
		s.advanceRequestMeasurementLocked(presentedBoundary)
		s.mu.Unlock()
		// A test can land a steer between the completed claim and the rebuild (#7205).
		s.mu.Lock()
		afterDelegateSnapshot := s.cfg.testOnly.afterDelegateModelSnapshot
		s.mu.Unlock()
		if afterDelegateSnapshot != nil {
			afterDelegateSnapshot()
		}
		history = expandHistory(presentedTurns, scope)
	} else {
		// THE RULE's other reach (LIFE-01, #2340): an unleased turn expands the
		// resident history, and that history is where a deferred watch notice
		// lives -- deferral IS an append. Holding the still-pending rows out by
		// durable identity is what keeps the notice out of an unleased request
		// AND out of its compaction input; a leased turn is the presentation the
		// notice waits for and drops nothing here.
		filtered, droppedAt := s.dropUnleasedWatchAttentionTurns(ctx, historyTurns)
		if len(droppedAt) > 0 {
			// presentedBoundary is NOT adjusted here, and that is load-bearing.
			// It indexes the UNFILTERED resident history, which the skill-rebuild
			// path windows off with `s.history[presentedBoundary:]` to find turns
			// appended since this snapshot. Moving it down would make every
			// dropped row look like a freshly appended turn, and the rebuild would
			// re-append exactly the notice this drop just removed.
			//
			// scope.boundaries indexes the projection this request expands, so
			// a drop before either boundary must shift it, the same rule the
			// held-attention drop applies.
			scope.boundaries.shiftForDrops(droppedAt)
			historyTurns = filtered
			// Continuation planning rebuilds the request from the turns it is
			// given, so it must see the same filtered projection this request
			// expands -- otherwise the delta re-introduces the dropped row.
			presentedTurns = filtered
			// A projection that does not hold the whole resident history must not
			// seed or continue from a stored anchor.
			heldDropped = true
		}
		history = expandHistory(historyTurns, scope)
	}

	t.HistoryExpand = s.since(tPhaseStart)

	// --- Phase: RequestBuild ---
	tPhaseStart = s.sclock().Now()

	// The expanded history keeps the target-policy thinking and every
	// tool-result payload so the fallback chain can apply each target's own
	// replay and media policy; the primary request is projected for the
	// primary's wire before it is built and budgeted (#4563, #4217).
	untrimmedHistory := history
	history = projectThinkingForTarget(profile, history)
	history = s.projectToolResultMediaFor(profile, history)
	history = s.projectUserImagesForTarget(profile, history, presentedTurns, scope)

	req = s.buildModelRequest(profile, sys, history, toolDefs, reasoningEffort, toolDefsJSONBytes)
	req = s.attachFullHistoryInputEstimate(req, historyTurns, len(sys))
	baseReq := req
	// The round's route is priced here, once: the tool list the builder emits is
	// the same list for this request at every admission and estimate below, so
	// initial admission, the continuation shadow, continuation planning, the
	// skill rebuild, and final admission all reuse one measurement. It rides the
	// round's one handoff to the model call.
	route := s.priceRoundRoute(profile, req)
	s.setRoundFallbackSourceWithPreviews(sys, untrimmedHistory, presentedTurns, scope, route, unfoldedPreviews)
	var budget llm.TokenBudget
	if req, budget, err = route.admit(req); err != nil {
		return profile, sys, history, req, nil, reasoningEffort, err
	}
	initialBudget := budget
	// Continuation planning can REBUILD req.Messages from the turns it is
	// given: a delta is expressed relative to an anchor, so a turn present in
	// the projected messages but absent from this slice is dropped from the
	// dispatched request. It must therefore see the snapshot this request
	// projects (presentedTurns), not the earlier capture: a leased round's
	// snapshot can hold a turn — a parent steer, say — accepted after
	// historyTurns was taken.
	//
	// The turns the delta carries come back with it: staging must credit only
	// the inline deliveries this call actually presents.
	var deltaTurns []schema.Turn
	req, fullHistory, deltaTurns = s.planResponsesContinuation(ctx, profile, route, req, presentedTurns, true, heldDropped)
	if req, budget, err = route.admit(req); err != nil {
		return profile, sys, history, req, fullHistory, reasoningEffort, err
	}
	// Admission runs before and after continuation planning because the latter
	// can introduce a larger full-history shadow. Report the two-stage result as
	// one reduction from the caller's original request to the final allocation.
	if initialBudget.LimitedOutput {
		budget.RequestedOutput = initialBudget.RequestedOutput
		budget.LimitedOutput = true
	}
	s.warnOutputReduction(profile, budget)

	// rebuildForAppendedSkillTurns re-snapshots the history the appended typed
	// skill turns (delivery reload notifications, compaction reload carriers,
	// inventory reminders) joined, projects them as-is past the in-flight
	// boundary, and rebuilds and re-budgets the request. Shared by the
	// final-dispatch delivery reload path and the compacted-skill reload path.
	// Its tail also obeys the late-steer predicate (#7205), so a steer appended
	// after the round's controller claim stays out of the rebuilt request and
	// the fallback source. It reports whether any turn had actually been appended.
	rebuildForAppendedSkillTurns := func() (bool, error) {
		s.mu.Lock()
		var appended []schema.Turn
		priorMeasurement := s.requestMeasurement
		// Measure against the snapshot this request projected (presentedTurns),
		// not the round snapshot (historyTurns): a leased delegate round
		// projects the controller's later snapshot, which can already hold the
		// turns that landed in between and would otherwise be appended again.
		boundary := presentedBoundary
		if len(s.history) > presentedBoundary {
			appended = append(appended, s.history[presentedBoundary:]...)
			// The boundary stays on the UNFILTERED length: it indexes resident
			// history, and moving it down with the drop below would make every
			// withheld row look like a fresh append on the next rebuild.
			presentedBoundary = len(s.history)
			// The rebuilt request presents these appended turns, so the count
			// the provider returns covers them. Move the measurement up with the
			// request: left on the pre-rebuild prefix, the reader prices them a
			// second time as a delta. A rewrite since the capture refuses the
			// move, and settlement drops the count instead.
			s.advanceRequestMeasurementLocked(presentedBoundary)
		}
		historyTurns = append([]schema.Turn{}, s.history...)
		s.mu.Unlock()
		if len(appended) == 0 {
			return false, nil
		}
		hydrated, hydrateErr := s.hydrateCapturedTurns(ctx, historyTurns)
		if hydrateErr != nil {
			return true, hydrateErr
		}
		historyTurns = hydrated
		// The rebuild projects the resident history anew, so it obeys the same
		// withholding rule as the request it replaces: a still-pending watch row
		// that landed after this request's snapshot must not ride in through the
		// appended tail. The re-snapshot and the tail are filtered in ONE pass so
		// the projection and the planning copy below can never disagree about
		// which rows are withheld, and the tail's boundary is moved into the
		// filtered coordinates the same way the in-flight boundary is.
		filtered, droppedAt := s.dropUnleasedWatchAttentionTurns(ctx, historyTurns)
		if len(droppedAt) > 0 {
			heldDropped = true
			boundary = shiftBoundaryForDrops(boundary, droppedAt)
			historyTurns = filtered
			appended = filtered[boundary:]
		} else {
			// Hydration preserves length and part positions; the appended tail
			// must name the hydrated elements, not the stub copies captured above.
			appended = historyTurns[boundary:]
		}
		// The tail also obeys the late-steer predicate (#7205): a steer that
		// landed after the claim completed is in no claim, so CompleteModelRequest
		// never filtered this re-read. The planning copy is filtered with the
		// tail so the full-history estimate prices only what the request shows.
		if roundLease != nil {
			if owed := s.delegateController.unpresentedSteeringIDs(*roundLease); len(owed) > 0 {
				historyTurns, _, _ = projectDelegatePendingSteers(historyTurns, nil, owed)
				appended, _, _ = projectDelegatePendingSteers(appended, nil, owed)
			}
			// The boundary already advanced past the withheld steer, so it stays
			// outside every later rebuild window this round; the next claim binds it.
			if len(appended) == 0 {
				// Nothing was rebuilt, so this request still presents the
				// pre-rebuild prefix: the advance above would claim coverage of
				// turns the provider never sees.
				s.mu.Lock()
				s.requestMeasurement = priorMeasurement
				s.mu.Unlock()
				return false, nil
			}
		}
		// The appended turns land after both boundaries and project as-is;
		// append them rather than re-running the delegate claim.
		for _, notification := range appended {
			// The appended turns carry no replay-sensitive thinking or
			// tool-result media; both the dispatched history and the unprojected
			// fallback source take them so a fallback sees the reloaded
			// instructions too (#4563, #4217).
			message := scope.projectTurnMessage(notification, true)
			history = append(history, message)
			untrimmedHistory = append(untrimmedHistory, message)
		}
		presentedTurns = append(slices.Clip(presentedTurns), appended...)
		req = s.buildModelRequest(profile, sys, history, toolDefs, reasoningEffort, toolDefsJSONBytes)
		s.setRoundFallbackSourceWithPreviews(sys, untrimmedHistory, presentedTurns, scope, route, unfoldedPreviews)
		req = s.attachFullHistoryInputEstimate(req, historyTurns, len(sys))
		baseReq = req
		budgetedReq, budgeted, budgetErr := route.admit(req)
		if budgetErr != nil {
			return true, budgetErr
		}
		req, budget = budgetedReq, budgeted
		req, fullHistory, deltaTurns = s.planResponsesContinuation(ctx, profile, route, req, presentedTurns, true, heldDropped)
		budgetedReq, budgeted, budgetErr = route.admit(req)
		if budgetErr != nil {
			return true, budgetErr
		}
		req, budget = budgetedReq, budgeted
		s.warnOutputReduction(profile, budget)
		return true, nil
	}

	// Final-dispatch skill delivery: revalidate every pending obligation
	// against the actual projected request. A carrier lost to folding or
	// projection is reloaded from its recorded source and re-admitted through
	// a typed causal notification appended to the real history; the request
	// then rebuilds so the restored carrier joins this dispatch. A failed
	// reload appends its own explanation notification, and the same rebuild
	// carries it: the model hears why in the dispatch that finalized the
	// obligation. The commit itself lands at callModel's final budget seam.
	deliveryReq, deliveryCommit, deliveryErr := s.prepareSkillDelivery(ctx, profile, historyTurns, req)
	if deliveryErr != nil {
		return profile, sys, history, req, fullHistory, reasoningEffort, deliveryErr
	}
	req = deliveryReq
	if deliveryCommit.appendedNotifications {
		if _, err := rebuildForAppendedSkillTurns(); err != nil {
			return profile, sys, history, req, fullHistory, reasoningEffort, err
		}
	}
	// Compacted-skill reloads: consume the pending compaction handoff
	// receipts — reload the selected skills' current sources and deliver the
	// fallback inventory reminder — then admit the prepared bodies in order
	// against this request's remaining budget. The notification and carrier
	// turns land in the same history the rebuild above projects, so the
	// restored bodies and the reminder join this dispatch.
	reloadBatch, reloadOutcomes, reloadStagedTokens, reloadErr := s.prepareCompactedSkillReloads(ctx)
	if reloadErr != nil {
		return profile, sys, history, req, fullHistory, reasoningEffort, reloadErr
	}
	if reloadBatch != nil {
		if admitErr := s.admitCompactedSkillReloads(ctx, profile, &budget, reloadStagedTokens, reloadBatch, reloadOutcomes); admitErr != nil {
			return profile, sys, history, req, fullHistory, reasoningEffort, admitErr
		}
		if _, err := rebuildForAppendedSkillTurns(); err != nil {
			return profile, sys, history, req, fullHistory, reasoningEffort, err
		}
	}
	if ovReq, ovBudget, ok := s.tryOverlayPendingToolPreviews(profile, route, baseReq, presentedTurns, unfoldedPreviews); ok {
		req, fullHistory, deltaTurns, budget = ovReq, nil, nil, ovBudget
		s.warnOutputReduction(profile, budget)
	}
	// Stage the mid-turn attention this round's request presents. The guard
	// inside is the single gate, whichever path built the history; staging
	// follows the skill rebuilds because credit belongs to what the request
	// actually carries.
	s.stagePresentedAttentionCoverage(ctx, presentedTurns, deltaTurns)
	s.stageConversationInputsWithCoverage(presentedTurns, historyCoverage)
	t.RequestBuild = s.since(tPhaseStart)
	return profile, sys, history, req, fullHistory, reasoningEffort, nil
}

// foldHistoryBeforeRequest applies context management ahead of a model request
// and reports whether a winning fold already initialized the N4 in-flight-turn
// boundary atomically with its publication. sysLen is the system prompt length
// the fold budgets against. When it reports false (no strategy, or every
// attempt lost the race or was refused) the caller establishes the boundary
// with its own history snapshot.
func (s *Session) foldHistoryBeforeRequest(ctx context.Context, round, sysLen int) (baselineSynced bool) {
	// Apply context management before each LLM request.
	if s.strategy != nil {
		// This can race another ForceCompact/ManageContext publisher
		// (Compact(), applyPendingForceCompact, or the content-filter retry)
		// the same way those three can race each other -- a competing fold
		// publishing between this snapshot and this fold's own publish
		// invalidates the prefix this fold assumed. Retry once against the
		// current history on conflict.
		//
		// historyTurns, preManageLen, and snapRevision are (re-)captured
		// together under ONE lock at the top of EVERY iteration, including
		// the first -- mirroring foldWithForceCompact exactly. Capturing
		// snapRevision separately (say, after maybeElicitNoteBeforeCompaction's
		// potentially multi-second LLM call, itself after a historyTurns
		// snapshot taken well before this block) would let a competing publish
		// land in that gap and bump the revision BEFORE it is read, so the
		// later equality check in publishFoldedHistory would pass and a stale
		// fold would clobber the competing publish. Moving
		// maybeElicitNoteBeforeCompaction inside the loop, after the atomic
		// capture, is safe: its own "already pinned" guard makes a retry's
		// second call cheap, and nothing about its ordering relative to the
		// snapshot matters -- only that snapRevision is paired with the
		// exact historyTurns being folded.
		//
		// If both attempts lose the race, the guarded re-snapshot in the
		// caller (baselineSynced still false) takes the winning
		// competitor's published state before anything else consumes it;
		// the round must continue regardless, and the winning fold already
		// relieved whatever pressure prompted this one.
		const maxFoldAttempts = 2
		for range maxFoldAttempts {
			s.mu.Lock()
			historyTurns := append([]schema.Turn{}, s.history...)
			preManageLen := len(historyTurns)
			snapRevision := s.historyRevision
			snapAppends := s.persistedPairLogBase + len(s.persistedPairLog)
			s.mu.Unlock()
			// The summarizer reads turn bodies, so a stubbed snapshot is hydrated
			// before it is folded. A failed read abandons this fold: the round's own
			// request hydration reports the damaged transcript with its error.
			hydrated, hydrateErr := s.hydrateCapturedTurns(ctx, historyTurns)
			if hydrateErr != nil {
				s.emit(bareWarningDataFromError("hydrate history for compaction", hydrateErr))
				return false
			}
			historyTurns = hydrated

			// Compaction is an auxiliary provider call made on an UNLEASED
			// turn too, so its input obeys THE RULE as well (LIFE-01, #2340):
			// a still-pending watch row must not ride into a summary any more
			// than into the request, because the summary is what later requests
			// expand. Identity, not content, decides.
			//
			// preManageLen is NOT recomputed from the filtered slice. It is the
			// PUBLICATION MERGE BOUNDARY: publishFoldedHistory appends
			// s.history[preManageLen:] onto the folded result to carry turns that
			// arrived concurrently. Lowering it to the filtered length makes every
			// turn between the two look like a concurrent append, so the fold
			// re-appends history that was already in the snapshot it folded --
			// duplicated ordinary history, in exchange for withholding one notice.
			// The filter applies to what the summarizer SEES; the boundary stays
			// the length of the snapshot that was taken.
			//
			// The drop positions are kept because the in-flight turn boundary
			// indexes the FILTERED projection this fold and this request both
			// use: a drop strictly before it moves it, the same rule the
			// held-attention drop applies to its own positions.
			historyTurns, filteredDroppedAt := s.dropUnleasedWatchAttentionTurns(ctx, historyTurns)
			filteredPreLen := len(historyTurns)

			// Auxiliary-call admission (LIFE-01, #2340). The lease was validated
			// once at the top of preparation, but preparation is long: the
			// elicitation below and the fold's summarizer are BOTH provider
			// calls. A Stop that records its durable fence after that first check
			// and before either of them would otherwise let an auxiliary request
			// out, with BeginModelRequest rejecting only the main request
			// afterwards. Re-asking here, at the dispatch boundary, is what makes
			// a Stop between preparation and compaction actually prevent the
			// auxiliary call. A live generation still compacts normally.
			if err := s.admitCompactionAuxiliaryCall(ctx); err != nil {
				// The fold is abandoned, not failed: no fold ran, so no boundary
				// was published and the caller establishes its own from the
				// current history exactly as it does when both attempts lose the
				// race. The main request then meets the same fence at
				// BeginModelRequest and refuses there.
				return false
			}

			// Variant B (forced note): if a compaction is imminent, elicit +
			// pin a must-keep note from the model BEFORE the fold, so
			// erosion-prone facts are re-stamped verbatim rather than
			// decaying through successive summaries.
			s.maybeElicitNoteBeforeCompaction(ctx, historyTurns, sysLen)

			// The elicitation above is itself a provider call, and it can take
			// a while. A Stop that records its durable fence DURING it would
			// otherwise let the summarizer below dispatch anyway: the check at
			// the top of this attempt has already run, and BeginModelRequest
			// only guards the round's main request. Re-asking here, at the
			// summarizer's own dispatch boundary, is what makes that Stop count
			// (LIFE-01, #2340).
			if err := s.admitCompactionAuxiliaryCall(ctx); err != nil {
				return false
			}

			// This per-request fold is the REQUESTING caller of the pending
			// AUTOMATIC operation (the one this round's elicitation just
			// accepted, or one an earlier round deferred): its winning
			// publication claims exactly that generation, note generation
			// included — even for an empty note. A FORCED operation is never
			// captured here; only its round-tail dispatch claims it.
			compactionCtx, emitFn, commit, foldInjected := s.stageCompactionEffects(ctx, &historyTurns, triggerAuto, "")
			commit.captured = s.capturableAutomaticCompaction()
			if err := s.strategy.ManageContext(compactionCtx, &historyTurns, sysLen, emitFn); err != nil {
				s.emit(bareWarningDataFromError("context strategy error", err))
			}
			managedLen := len(historyTurns)
			injectedTurns, strategyReported := foldInjected()

			// A pass that found nothing to fold publishes nothing. The resident
			// history keeps the stubs the sweep installed — the memory the
			// session holds between requests — and this round's request hydrates
			// its own clone from them. Publication installs a rewrite and claims
			// the compaction operation that staged it; with no staged
			// EventContextCompaction (and no attention turn dropped or steering
			// turn injected) there is neither a rewrite to install nor an
			// operation to claim, so the only thing publishing would do is
			// replace an unchanged history and advance historyRevision, which
			// invalidates the request measurement and the estimate memo keyed on
			// it. A strategy that rewrites history stages the event that marks it
			// actual compaction, so an empty stage plus an unchanged length is
			// exactly "nothing folded". A strategy that replaced turns in place
			// (ooda's orientation banner) reports a zero net delta but still
			// changed history, so its report alone forces a publication.
			if commit.stagedCompactionCount() == 0 && len(filteredDroppedAt) == 0 && injectedTurns.inFlight == 0 && injectedTurns.image == 0 && !strategyReported && managedLen == filteredPreLen {
				return baselineSynced
			}

			// publishFoldTransaction commits publish + baseline + note claim
			// + transcript entries + flush as one transaction (see its
			// doc). The N4 baseline init/correction runs inside the publish
			// critical section — publishFoldedHistory's own contract: a
			// competing fold's atomic publish+shrink pair landing between
			// this publish and a separate, later baseline write would be
			// overwritten by round 0's absolute SET or misapplied against
			// the wrong version.
			ok, refused := s.publishFoldTransaction(preManageLen, snapRevision, snapAppends, historyTurns, commit, func(published []schema.Turn, restoredAt []int) {
				if round == 0 && !s.turnBaselineCaptured {
					s.turnBoundaries.capture(len(published))
				} else {
					s.turnBoundaries.rebaseAfterFilteredFold(filteredDroppedAt, filteredPreLen, managedLen, injectedTurns, restoredAt)
				}
				baselineSynced = true
			})
			if ok {
				break
			}
			if refused != nil {
				// Not a conflict: the transcript refuses every append for
				// the rest of the session, so a second attempt would spend
				// another summarizer call to lose the same way. The round
				// continues unfolded, exactly as it does when both attempts
				// lose the race.
				break
			}
			// Conflict: loop retries with a fresh, atomically-paired
			// snapshot. commit is deliberately NOT run — this attempt's
			// side effects must not take effect for a fold that never
			// published.
		}
	}
	return baselineSynced
}

// turnBoundaries pairs the two history boundaries that track the in-flight
// turn: inFlight opens its N4 replay-provenance region, and image marks the
// end of the user images it owns for an image-blind target (#7719). Capture
// and history adjustments move both together; only a quota-wait model switch
// moves inFlight alone (see applyModelSwitchPickedDuringWait). Callers mutate
// a Session's pair under s.mu. Fold-context callbacks carry the same pair as
// contextmgr.TurnBoundaries.
type turnBoundaries struct {
	inFlight int
	image    int
}

// capture sets both boundaries one past the opening user turn at historyLen.
func (b *turnBoundaries) capture(historyLen int) {
	b.inFlight = historyLen
	b.image = historyLen
}

// shiftForDrops moves each boundary left by the number of dropped rows
// strictly before it, clamped at 0.
func (b *turnBoundaries) shiftForDrops(droppedAt []int) {
	b.inFlight = shiftBoundaryForDrops(b.inFlight, droppedAt)
	b.image = shiftBoundaryForDrops(b.image, droppedAt)
}

// grow moves each boundary past inserted rows in insertion order. An
// insertion strictly before a boundary shifts it; atOrBefore also shifts a
// boundary an insertion lands exactly on: repair splices a synthetic result
// that completes the pre-boundary call at that index, while restored attention
// rows only precede the turn they were inserted ahead of.
func (b *turnBoundaries) grow(insertedAt []int, atOrBefore bool) {
	for _, at := range insertedAt {
		if at < b.inFlight || (atOrBefore && at == b.inFlight) {
			b.inFlight++
		}
		if at < b.image || (atOrBefore && at == b.image) {
			b.image++
		}
	}
}

// shrink adjusts both boundaries down for a fold. preLen/postLen are the
// caller's own turn counts immediately before/after the fold call
// (ManageContext or ForceCompact); injected is that same call's per-boundary
// correction for turns appended mid-fold after the fold's layers
// (runPreCompactHook's pinned-note handoff, PreCompact plugin hook,
// goal-objective steering, plus any ooda marker removal shifts relative to
// each boundary).
//
// A plain preLen-postLen delta nets the fold's real removal against those
// appends and under-shrinks the boundaries by exactly the injected count: the
// injected turns land strictly after whatever the fold preserved, so they
// never change where an earlier turn ends up, but they do inflate postLen.
// Adding injected back (preLen - postLen + injected) recovers the count the
// fold actually removed regardless of which compaction layers ran or how they
// interacted with the injected turns — issue #634 Finding 1.
//
// The two injected counts are separate because image can stay at the opening
// user turn while a quota-wait model switch moves inFlight to the end of
// history (#7719). An ooda marker removed between them shifts inFlight but not
// image; sharing the in-flight count would decrement image past the opening
// prompt and let an older historical image survive to an image-blind target.
// Clamped at 0. Shared by prepareModelRequestWithError's mid-turn
// ManageContext shrink and every ForceCompact caller that keeps the boundary
// consistent (handleModelError's content-filter retry,
// applyPendingForceCompact's compact_context tool) — they all fold history
// through the same compactionEmitFunc/runPreCompactHook mechanism and so
// share this correction.
func (b *turnBoundaries) shrink(preLen, postLen int, injected turnBoundaries) {
	if shrink := preLen - postLen + injected.inFlight; shrink > 0 {
		b.inFlight = max(0, b.inFlight-shrink)
	}
	if shrink := preLen - postLen + injected.image; shrink > 0 {
		b.image = max(0, b.image-shrink)
	}
}

// shiftBoundaryForDrops moves a boundary that indexes a projection down by the
// number of dropped rows strictly before it, clamped at 0. Each drop shifts
// every later turn one position left, so the boundary moves with each drop that
// precedes it.
func shiftBoundaryForDrops(boundary int, droppedAt []int) int {
	shifted := boundary
	for _, at := range droppedAt {
		if at < boundary {
			shifted--
		}
	}
	if shifted < 0 {
		shifted = 0
	}
	return shifted
}

// rebaseAfterFilteredFold adjusts both boundaries for a fold that ran over a
// watch-filtered projection of resident history. The boundaries were captured
// against the unfiltered resident history, so withheld rows before them are
// shifted out first, then the fold's own shrink (measured against the filtered
// pre-fold length, with each boundary's own injected-turn correction) and any
// restored attention rows are applied.
func (b *turnBoundaries) rebaseAfterFilteredFold(droppedAt []int, filteredPreLen, postLen int, injected turnBoundaries, restoredAt []int) {
	b.shiftForDrops(droppedAt)
	b.shrink(filteredPreLen, postLen, injected)
	b.grow(restoredAt, false)
}

// roundRoute is one configured route with the byte count of the tool list it
// puts on the wire for this round, measured once when the round was prepared
// (priceRoundRoute). Every admission and estimate the round takes bills that one
// measurement: a builder rewrites a tool schema before sending it, so pricing a
// route's emission at each site re-marshals the same emitted list for the same
// request.
//
// resolved carries the round's effective context window, which the profile's
// own row need not: an instance window override reaches admission through the
// profile, not the registry.
type roundRoute struct {
	resolved  registry.Resolved
	toolBytes int
}

// estimate returns the local input estimate for req over this route's measured
// tool list.
func (r roundRoute) estimate(req llm.Request) llm.InputTokenCount {
	return llm.EstimateInputTokensWithToolBytes(r.resolved, req, r.toolBytes)
}

// admit constrains req to this route's input, output, and total-context limits,
// pricing the tool list measured when the route was priced.
func (r roundRoute) admit(req llm.Request) (llm.Request, llm.TokenBudget, error) {
	return llm.ApplyTokenBudgetWithToolBytes(req, r.resolved, r.toolBytes)
}

// withInputEstimate stamps req with its local estimate over this route.
func (r roundRoute) withInputEstimate(req llm.Request) llm.Request {
	req.InputTokensEstimate = r.estimate(req).Tokens
	return req
}

// withFullHistoryInputEstimate stamps both estimates. A request priced for one
// route bills one conversation under either history mode, so the two readings
// are the same number.
func (r roundRoute) withFullHistoryInputEstimate(req llm.Request) llm.Request {
	req = r.withInputEstimate(req)
	req.FullHistoryInputTokensEstimate = req.InputTokensEstimate
	return req
}

// routeForRow prices req for a row a caller already resolved, with no profile
// to read an effective window from. priceRoundRoute is the session's entry
// point; this is its last step.
func routeForRow(res registry.Resolved, req llm.Request, override bool) roundRoute {
	return roundRoute{resolved: res, toolBytes: llm.EffectiveToolsJSONBytes(req, res, override)}
}

// priceRoundRoute resolves profile's row for this round and measures, once, the
// byte count of the tool list that route emits for req. Every admission and
// estimate taken for the same route request reuses the answer.
func (s *Session) priceRoundRoute(profile *provider.Profile, req llm.Request) roundRoute {
	res := resolvedTargetOf(profile)
	if profile != nil {
		if window := profile.ContextWindowSize(); window > 0 {
			res.Caps.ContextWindow = new(window)
		}
	}
	return routeForRow(res, req, s.servesAnOverride(profile))
}

// planResponsesContinuation returns the request to dispatch and, when it planned
// a continuation delta, the full-history message list the delta was cut from, for
// the retry a rejected anchor forces, plus the exact turns the delta carries.
// heldDropped reports that the request's projection kept a held row out.
//
// route is the round's priced route, so the shadow estimate and every stamp this
// call takes bill the same tool list as the admission around it.
//
// The delta's turn set is returned because it is the only record of which items
// this call presents: staging attention coverage must not credit an inline
// delivery whose tool-results turn sits before the anchor, since the delta never
// carried it.
func (s *Session) planResponsesContinuation(ctx context.Context, profile *provider.Profile, route roundRoute, req llm.Request, historyTurns []schema.Turn, stream bool, heldDropped bool) (llm.Request, []llm.Message, []schema.Turn) {
	if heldDropped {
		// A projection that kept a held row out is a nonstandard view of the
		// resident history: no stored exchange matches its prefix, and the
		// state its own exchange would store is missing turns the resident
		// history keeps. It must not continue from an anchor, and the
		// exchange it settles must not become one — dispatch full-history
		// with no continuation metadata, so the response turn records no
		// anchor fingerprint and no later request continues from it.
		if req.HistoryMode == "" {
			req.HistoryMode = llm.HistoryModeFullHistory
		}
		return req, nil, nil
	}
	if llm.ResponsesContinuationMode(strings.TrimSpace(s.cfg.OpenAIResponsesContinuation)) != llm.ResponsesContinuationAuto {
		if req.HistoryMode == "" {
			req.HistoryMode = llm.HistoryModeFullHistory
		}
		return req, nil, nil
	}

	registry := s.responsesContinuationSupportRegistry()
	if !responsesContinuationRegistryHasEnabledSupport(registry) {
		if req.HistoryMode == "" {
			req.HistoryMode = llm.HistoryModeFullHistory
		}
		return req, nil, nil
	}
	req = s.applyResponsesContinuationShadowEstimate(route, req)
	if req.ContinuationDiagnostic == "continuation_shadow_estimate_unavailable" {
		req.HistoryMode = llm.HistoryModeFullHistory
		req.PreviousResponseID = ""
		req.ConversationID = ""
		req.Continuation = nil
		return route.withInputEstimate(req), nil, nil
	}

	plan, err := s.client.PlanResponsesContinuation(ctx, req)
	if err != nil {
		req.HistoryMode = llm.HistoryModeFullHistory
		return route.withInputEstimate(req), nil, nil
	}
	support := llm.ResponsesContinuationSupportFor(registry, plan.EndpointFamily)
	decision := llm.DecideResponsesContinuationForRequest(
		llm.ResponsesContinuationAuto,
		support,
		req,
	)
	if decision.HistoryMode != llm.HistoryModeResponsesDelta {
		req.HistoryMode = llm.HistoryModeFullHistory
		return route.withInputEstimate(req), nil, nil
	}
	if !plan.ContinuationStorageAllowed &&
		support.StorageShapeProven &&
		plan.StoragePolicyLabel == llm.ResponsesStoragePolicyPublicOpenAINoStore {
		storedReq, _ := llm.ApplyResponsesContinuationStoreOverride(req, llm.ResponsesStoragePolicyPublicOpenAIStore)
		storedPlan, err := s.client.PlanResponsesContinuation(ctx, storedReq)
		if err == nil && storedPlan.ContinuationStorageAllowed {
			req = storedReq
			plan = storedPlan
		}
	}
	if !plan.ContinuationStorageAllowed {
		req.HistoryMode = llm.HistoryModeFullHistory
		return route.withInputEstimate(req), nil, nil
	}
	// Sample the boundary identity before the provider call, so a response that
	// lands after a fold publishes a new boundary records the boundary it was
	// actually planned against.
	boundary := responsesContinuationBoundaryIdentity(historyTurns)
	if s.responsesContinuationDisabledForPlan(req, plan, stream) {
		return responsesContinuationFullHistoryRequestForPlan(route, req, plan, boundary), nil, nil
	}

	reservation := reserveResponsesContinuationHistoryBase(historyTurns)
	historyCurrent := responsesContinuationHistoryBaseStillCurrent(reservation, historyTurns)
	if s.cfg.testOnly.responsesContinuationHistoryCurrentFunc != nil {
		historyCurrent = s.cfg.testOnly.responsesContinuationHistoryCurrentFunc(reservation, historyTurns)
	}
	if !historyCurrent {
		req.HistoryMode = llm.HistoryModeFullHistory
		return route.withInputEstimate(req), nil, nil
	}

	candidate, anchorDecision := selectResponsesContinuationAnchorCandidate(s.configSnapshot(), historyTurns)
	if anchorDecision.HistoryMode == llm.HistoryModeResponsesDelta &&
		responsesContinuationCandidateMatchesPlan(candidate, plan) {
		fullHistory := append([]llm.Message(nil), req.Messages...)
		req, _ = llm.ApplyResponsesContinuationStoreOverride(req, plan.StoragePolicyLabel)
		req.HistoryMode = llm.HistoryModeResponsesDelta
		req.PreviousResponseID = strings.TrimSpace(candidate.Turn.ResponseID)
		req.Messages = s.projectToolResultMediaFor(profile, responsesContinuationDeltaMessages(req.Messages, candidate.Delta))
		req.Continuation = &llm.ContinuationMetadata{
			PreviousResponseIDHash:  candidate.Turn.ResponseIDHash,
			AnchorTurnIndex:         candidate.TurnIndex,
			DeltaTurnCount:          len(candidate.Delta),
			DeltaTurnKinds:          responsesContinuationTurnKinds(candidate.Delta),
			EndpointFamily:          string(plan.EndpointFamily),
			RequestFingerprint:      plan.RequestFingerprint,
			ContextMarker:           responseContextMarkerV2,
			ContextBoundary:         boundary,
			StoragePolicyLabel:      plan.StoragePolicyLabel,
			StorageScopeFingerprint: plan.StorageScopeFingerprint,
		}
		return route.withInputEstimate(req), fullHistory, candidate.Delta
	}

	return responsesContinuationFullHistoryRequestForPlan(route, req, plan, boundary), nil, nil
}

func responsesContinuationFullHistoryRequestForPlan(route roundRoute, req llm.Request, plan llm.ResponsesContinuationPlan, boundary string) llm.Request {
	req, _ = llm.ApplyResponsesContinuationStoreOverride(req, plan.StoragePolicyLabel)
	req.HistoryMode = llm.HistoryModeFullHistory
	req.Continuation = &llm.ContinuationMetadata{
		EndpointFamily:          string(plan.EndpointFamily),
		RequestFingerprint:      plan.RequestFingerprint,
		ContextMarker:           responseContextMarkerV2,
		ContextBoundary:         boundary,
		StoragePolicyLabel:      plan.StoragePolicyLabel,
		StorageScopeFingerprint: plan.StorageScopeFingerprint,
	}
	return route.withInputEstimate(req)
}

func (s *Session) applyResponsesContinuationShadowEstimate(route roundRoute, req llm.Request) llm.Request {
	shadowReq := req
	shadowReq.HistoryMode = llm.HistoryModeFullHistory
	shadowReq.PreviousResponseID = ""
	shadowReq.ConversationID = ""
	shadowReq.Continuation = nil
	// The shadow bills the whole conversation, so it bills the same tool list
	// admission does. This runs before the delta is built, and the estimate it
	// produces is carried past that build: pricing the advertised catalog here
	// would leave the full-history figure describing schemas the builder has
	// already replaced, and admission takes the larger of the two. The list is
	// the route's, measured once when the round was priced, so an override bills
	// the definition it marshals and no protocol's emission describes bytes it
	// never sends.
	tokens, ok := s.estimateResponsesContinuationShadow(route, shadowReq)
	if !ok {
		req.HistoryMode = llm.HistoryModeFullHistory
		req.ContinuationDiagnostic = "continuation_shadow_estimate_unavailable"
		return req
	}
	if tokens > req.FullHistoryInputTokensEstimate {
		req.FullHistoryInputTokensEstimate = tokens
	}
	return route.withInputEstimate(req)
}

// servesAnOverride reports whether an adapter override, rather than a built-in
// protocol, serves this profile's requests. Such a route has no builder to price
// through, and its own definition is what it sends.
func (s *Session) servesAnOverride(profile *provider.Profile) bool {
	if s == nil || s.client == nil || profile == nil {
		return false
	}
	return s.client.ServesOverride(profile.ID())
}

func (s *Session) estimateResponsesContinuationShadow(route roundRoute, req llm.Request) (int, bool) {
	if s.cfg.testOnly.responsesContinuationShadowEstimateFunc != nil {
		return s.cfg.testOnly.responsesContinuationShadowEstimateFunc(req)
	}
	count := route.estimate(req)
	return count.Tokens, count.Tokens > 0
}

// resolvedTargetOf returns a profile's resolved registry row, or the zero row
// when there is no profile: the estimator then falls back to the names the
// request carries. Continuation estimates must bill the adapter the target
// selects — thinking text is replayed by some adapters and dropped by others —
// and only the resolved row knows which: a gateway instance's row carries the
// protocol and reasoning capabilities, while its model name carries no marker for
// the name rule to read.
func resolvedTargetOf(prof *provider.Profile) registry.Resolved {
	if prof == nil {
		return registry.Resolved{}
	}
	return prof.Resolved()
}

// attachFullHistoryInputEstimate carries the context manager's conservative
// estimate into the request before any Responses continuation decision. The
// manager may have an exact provider measurement for the visible conversation;
// retaining the larger of that and the request-local estimate keeps a delta from
// hiding the full history from token admission and pressure accounting.
func (s *Session) attachFullHistoryInputEstimate(req llm.Request, history []schema.Turn, sysPromptChars int) llm.Request {
	if s.contextMgr == nil {
		return req
	}
	// EstimateUsage falls back to a local char/4 estimate when no provider
	// measurement exists. Continuation planning supplies its own deterministic
	// full-history shadow in that case; only carry the manager estimate when it
	// is grounded in an actual provider-reported baseline.
	if s.contextMgr.LastInputTokens() <= 0 {
		return req
	}
	estimate := s.contextMgr.EstimateUsage(history, sysPromptChars).Used
	if estimate > req.FullHistoryInputTokensEstimate {
		req.FullHistoryInputTokensEstimate = estimate
	}
	return req
}

func responsesContinuationCandidateMatchesPlan(candidate responsesContinuationAnchorCandidate, plan llm.ResponsesContinuationPlan) bool {
	return strings.TrimSpace(candidate.Turn.ResponseID) != "" &&
		candidate.Turn.ResponseRequestFingerprint == plan.RequestFingerprint &&
		candidate.Turn.ResponseStorageScopeFingerprint == plan.StorageScopeFingerprint &&
		candidate.Turn.ResponseContextMarker == responseContextMarkerV2
}

func responsesContinuationDeltaMessages(base []llm.Message, deltaTurns []schema.Turn) []llm.Message {
	messages := make([]llm.Message, 0, len(base)+len(deltaTurns))
	for _, msg := range base {
		if msg.Role != llm.RoleSystem && msg.Role != llm.RoleDeveloper {
			break
		}
		messages = append(messages, msg)
	}
	// Responses-continuation delta path (openai target): the Responses builder
	// keeps its own reasoning guard, and selectResponsesContinuationAnchorCandidate
	// already filtered self-echo TurnNotesContext turns against the full history.
	messages = append(messages, expandHistory(deltaTurns, replayScope{notesSelfEchoFiltered: true})...)
	return messages
}

func dropsToolResultMediaForResolved(res registry.Resolved, mediaType string, dropImages bool) bool {
	return !llm.RowSeesToolResultMedia(res, mediaType) || (dropImages && llm.IsImageMediaType(mediaType))
}

func (s *Session) toolResultMediaReplayScope(res registry.Resolved, dropImages bool) replayScope {
	scope := replayScope{
		dropsToolResultMedia: func(mediaType string) bool {
			return dropsToolResultMediaForResolved(res, mediaType, dropImages)
		},
		dropsUnencodableToolResultImage: func(data []byte, mediaType string) bool {
			return llm.IsImageMediaType(mediaType) && !llm.ToolResultImageEncodable(res.Protocol, data, mediaType)
		},
	}
	if dropImages && s != nil && !isVisionDisabledSetting(s.VisionModel()) {
		scope.annotateLatchedImageDrop = func(tr *llm.ToolResultData) string {
			if tr == nil || !llm.IsImageMediaType(tr.ImageMediaType) {
				return ""
			}
			if tr.ToolCallID != "" && s.isToolResultImageDescribed(tr.ToolCallID) {
				return ""
			}
			return visionUnavailableSteering("")
		}
	}
	return scope
}

// projectToolResultMediaFor returns messages with tool-result media bytes the
// profile's row cannot see (or that this session latched unsupported, or that
// cannot be wire-encoded) removed. A fallback reuses the primary's built
// request, so it applies the fallback's own delivery decision before dispatch
// and budgeting (#4217).
func (s *Session) projectToolResultMediaFor(profile *provider.Profile, messages []llm.Message) []llm.Message {
	if profile == nil {
		return messages
	}
	res := profile.Resolved()
	dropImages := s.isNativeImageUnsupported(profile)
	// Check without allocating closures or a copied slice: most turns carry no
	// tool-result media that drops (#6448). An unchanged list returns as-is.
	needsCopy := false
	for _, m := range messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
				continue
			}
			if dropsToolResultMediaForResolved(res, p.ToolResult.ImageMediaType, dropImages) ||
				(llm.IsImageMediaType(p.ToolResult.ImageMediaType) && !llm.ToolResultImageEncodable(res.Protocol, p.ToolResult.ImageData, p.ToolResult.ImageMediaType)) {
				needsCopy = true
				break
			}
		}
		if needsCopy {
			break
		}
	}
	if !needsCopy {
		return messages
	}
	scope := s.toolResultMediaReplayScope(res, dropImages)
	out := append([]llm.Message(nil), messages...)
	for i := range out {
		out[i] = scope.projectToolResultMedia(out[i])
	}
	return out
}

// projectUserImagesForTarget omits historical images from the outbound copy
// for targets that exclude or have rejected image input. Opening and steered
// attachments stay in the request so the provider can answer or refuse them.
func (s *Session) projectUserImagesForTarget(profile *provider.Profile, messages []llm.Message, turns []schema.Turn, scope replayScope) []llm.Message {
	if profile == nil {
		return messages
	}
	s.mu.Lock()
	rejected := s.rejectedUserImages[nativeImageUnsupportedKey{Provider: profile.ID(), Model: profile.Model()}]
	carries := s.turnInputCarriesImages
	s.mu.Unlock()
	if !rejected && !llm.RowRulesOutImages(profile.Resolved()) {
		return messages
	}
	if !slices.ContainsFunc(messages, messageHasUserImage) {
		return messages
	}
	// from is the message index just past the opening prompt of the in-flight
	// turn. scope.boundaries.image, unlike scope.boundaries.inFlight, stays at
	// the opening turn across a model switch picked during a quota wait
	// (#7719): the opening prompt itself sits before it and is retained by
	// keep below, while steering images after it stay at i >= from.
	from := len(expandHistory(turns[:min(max(scope.boundaries.image, 0), len(turns))], scope))
	keep := -1
	if carries {
		for i := from - 1; i >= 0; i-- {
			if messageHasUserImage(messages[i]) {
				keep = i
				break
			}
		}
	}
	return withoutHistoricalUserImages(messages, from, keep)
}

func withoutHistoricalUserImages(messages []llm.Message, from, keep int) []llm.Message {
	var out []llm.Message
	for i := range messages {
		if i >= from || i == keep || !messageHasUserImage(messages[i]) {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		out[i] = withoutUserImageParts(messages[i])
	}
	if out == nil {
		return messages
	}
	return out
}

func messageHasUserImage(m llm.Message) bool {
	return m.Role == llm.RoleUser && slices.ContainsFunc(m.Content, func(p llm.ContentPart) bool {
		return p.Kind == llm.ContentImage && p.Image != nil
	})
}

// A mixed request gets the tool-result recovery first. Only a refusal with
// user images alone establishes that the target rejects attachments.
func (s *Session) recoverUserImageHistory(err error, req *llm.Request, target registry.Resolved, source roundFallbackSource) bool {
	if len(source.turns) == 0 || !isUnsupportedImageRejection(err) {
		return false
	}
	if !slices.ContainsFunc(req.Messages, messageHasUserImage) || hasToolResultImage(*req) {
		return false
	}
	// Refusing one format says nothing about other attachments in history.
	text := sanitizedProviderErrorText(err)
	if strings.Contains(text, "image format") || strings.Contains(text, "image_format") {
		return false
	}
	key := nativeImageUnsupportedKey{Provider: target.Instance, Model: target.ModelID}
	s.mu.Lock()
	if s.rejectedUserImages == nil {
		s.rejectedUserImages = make(map[nativeImageUnsupportedKey]bool)
	}
	s.rejectedUserImages[key] = true
	carries := s.turnInputCarriesImages
	s.mu.Unlock()
	// The opening prompt and steering admitted since it started belong to
	// this request. A retry without either would answer a different question.
	from := min(max(source.scope.boundaries.image, 0), len(source.turns))
	if carries || slices.ContainsFunc(source.turns[from:], func(t schema.Turn) bool { return messageHasUserImage(t.Message) }) {
		return false
	}
	req.Messages = withoutHistoricalUserImages(req.Messages, len(req.Messages), -1)
	return true
}

// withoutUserImageParts copies m without its image payloads. A message that
// held nothing else keeps one machinery note naming the omission, so the
// outbound conversation never carries an empty user message.
func withoutUserImageParts(m llm.Message) llm.Message {
	kept := make([]llm.ContentPart, 0, len(m.Content))
	for _, p := range m.Content {
		if p.Kind == llm.ContentImage && p.Image != nil {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		kept = append(kept, llm.MachineryText("[attachment omitted: the selected model does not accept image input]"))
	}
	m.Content = kept
	return m
}

func responsesContinuationTurnKinds(turns []schema.Turn) []string {
	kinds := make([]string, 0, len(turns))
	for _, turn := range turns {
		kinds = append(kinds, string(turn.Kind))
	}
	return kinds
}

func (s *Session) responsesContinuationSupportRegistry() map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport {
	if s.cfg.testOnly.responsesContinuationSupportRegistry != nil {
		return s.cfg.testOnly.responsesContinuationSupportRegistry
	}
	return llm.DefaultResponsesContinuationSupportRegistry()
}

type responsesContinuationDisabledKey struct {
	Provider                string
	Model                   string
	EndpointFamily          string
	StorageScopeFingerprint string
	StoragePolicyLabel      string
	Stream                  bool
}

func responsesContinuationDisabledKeyForPlan(req llm.Request, plan llm.ResponsesContinuationPlan, stream bool) responsesContinuationDisabledKey {
	return responsesContinuationDisabledKey{
		Provider:                strings.TrimSpace(req.Provider),
		Model:                   strings.TrimSpace(req.Model),
		EndpointFamily:          strings.TrimSpace(string(plan.EndpointFamily)),
		StorageScopeFingerprint: strings.TrimSpace(plan.StorageScopeFingerprint),
		StoragePolicyLabel:      strings.TrimSpace(plan.StoragePolicyLabel),
		Stream:                  stream,
	}
}

func responsesContinuationDisabledKeyForMetadata(req llm.Request, meta *llm.ContinuationMetadata, stream bool) responsesContinuationDisabledKey {
	if meta == nil {
		return responsesContinuationDisabledKey{}
	}
	return responsesContinuationDisabledKey{
		Provider:                strings.TrimSpace(req.Provider),
		Model:                   strings.TrimSpace(req.Model),
		EndpointFamily:          strings.TrimSpace(meta.EndpointFamily),
		StorageScopeFingerprint: strings.TrimSpace(meta.StorageScopeFingerprint),
		StoragePolicyLabel:      strings.TrimSpace(meta.StoragePolicyLabel),
		Stream:                  stream,
	}
}

func (s *Session) responsesContinuationDisabledForPlan(req llm.Request, plan llm.ResponsesContinuationPlan, stream bool) bool {
	key := responsesContinuationDisabledKeyForPlan(req, plan, stream)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.responsesContinuationDisabled[key]
}

func (s *Session) disableResponsesContinuationForRequest(req llm.Request, stream bool) {
	key := responsesContinuationDisabledKeyForMetadata(req, req.Continuation, stream)
	if key.Provider == "" || key.Model == "" || key.EndpointFamily == "" ||
		key.StorageScopeFingerprint == "" || key.StoragePolicyLabel == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.responsesContinuationDisabled == nil {
		s.responsesContinuationDisabled = map[responsesContinuationDisabledKey]bool{}
	}
	s.responsesContinuationDisabled[key] = true
}

func responsesContinuationRegistryHasEnabledSupport(registry map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport) bool {
	for _, support := range registry {
		if support.Enabled {
			return true
		}
	}
	return false
}

// handleModelError reacts to a failed model call. It returns retry=true when the
// turn should retry the round — content-filter recovery, which compacts away the
// offending content (the next request often succeeds) and records that it has
// tried once via *contentFilterRetried. Provider retryability governs request
// retries elsewhere; every remaining provider failure is terminal for this turn.
// A cancellation propagates verbatim, but not before settling any partial the
// round had already streamed (settleInterruptedRound).
// The terminal path emits the failure, terminates any active goal, and settles
// the open session through the pending-aware failure boundary before returning
// a "provider error"-wrapped value (so callers can distinguish a provider
// failure from agent quiescence; the original error is preserved via
// errors.Unwrap, kata 3xbh). The outer lifecycle error boundary remains an
// idempotent tail for this provider-owned path.
func (s *Session) handleModelError(ctx context.Context, err error, req llm.Request, contentFilterRetried, documentRejectRetried *bool, contextWarningEmitted bool) (retry bool, ferr error) {
	// A document-stripped retry that still fails did not resolve the error, so
	// its speculative suppression must not outlive it (#4465).
	s.rollbackSpeculativeToolResultDocuments()
	// A provider that rejects a tool-result document fails the whole request.
	// Omit those bytes and retry the round once (#4465); the transcript keeps
	// them, and the warning says what happened. Only a rejection that names a
	// document persists the suppression; any other invalid request strips them
	// for one speculative retry, so an unrelated 400 cannot bury a document the
	// provider already accepted.
	if !*documentRejectRetried && llm.Kind(err) == llm.KindInvalidRequest {
		if ids := toolResultDocumentCallIDs(req); len(ids) > 0 {
			*documentRejectRetried = true
			subject := "a tool-result document"
			if len(ids) > 1 {
				subject = pluralizedUnit(len(ids), "tool-result document")
			}
			if documentRejectionEvidence(err) {
				s.suppressRejectedToolResultDocuments(ids)
				s.emit(bareWarningDataFromError(
					"Provider rejected "+subject+" — retrying without the document payload", err))
			} else {
				s.speculateRejectedToolResultDocuments(ids)
				s.emit(bareWarningDataFromError(
					"Provider rejected the request — retrying without the tool-result document payload", err))
			}
			return true, nil
		}
	}
	dec := classifyModelError(
		isTurnCancellation(ctx, err),
		llm.Kind(err),
		*contentFilterRetried,
		s.contextMgr != nil,
	)

	switch dec.Action {
	case modelErrorCancel:
		// The interrupt ends the turn, but the partial this round already
		// streamed is real work; preserve it with interrupt wording that makes
		// no provider-failure claim. Reaching here means the round produced no
		// answer of its own, so the draft cannot duplicate a delivered response.
		s.settleInterruptedRound()
		return false, err
	case modelErrorContentFilterRetry:
		// Content filter recovery: compaction often removes the offending content,
		// allowing the next request to succeed. Try once.
		*contentFilterRetried = true
		s.emit(bareWarningDataFromError("Content filter hit — compacting context and retrying", err))
		// This can race another ForceCompact/ManageContext publisher
		// (Compact(), applyPendingForceCompact, or the round loop's own
		// ManageContext); forceCompactForModelRecovery publishes through the
		// revision-checked fold, which retries once against the current
		// history on conflict. On total failure the retry proceeds
		// regardless — s.history is whatever the winning competitor
		// published, a valid state to retry against either way, and this
		// path has no channel to report a compaction failure separately
		// from the content-filter retry itself.
		s.forceCompactForModelRecovery(ctx)
		return true, nil
	}

	// Settle before the failure marker so the model-visible turns this round
	// salvaged sit above it, in the order a reader (and the next request's
	// history) needs: draft, then the steering that explains it, then the
	// presentational failure.
	s.settleFailedRound(err)

	errData := errorDataFromError(err)
	errData.Cause = providerCauseFromError(err, req.Model)
	s.emitTurnFailure(errData)

	// The lifecycle emits the context-disagreement recovery warning before its
	// bounded compaction. Retain this compatibility warning for any terminal
	// context path that reaches this handler without that lifecycle emission.
	if dec.EmitContextLenWarn && !contextWarningEmitted {
		s.emit(bareWarningDataFromError("Context length exceeded", err))
	}
	s.terminateGoalOnError(ctx, err)
	s.finishProcessingAtFailureBoundary(ctx)

	// StopFailure, the event an operator uses to log a failed turn and send an
	// alert. It fires after the failure boundary, still in the terminal branch,
	// so a hook's own duration cannot inflate the failed turn's recorded duration
	// or delay the idle transition. It fires instead of Stop: a failed turn never
	// reaches deliverIfCommunicated, so Stop already does not fire. Hooks run
	// outside s.mu, and every output they produce is discarded — the turn is
	// already over, so nothing can steer or stop it.
	if s.hookRunner != nil {
		hi := s.hookInput(plugin.HookStopFailure)
		hi.Error = hooks.ClaudeErrorName(err)
		hi.ErrorDetails = hookErrorDetails(err)
		// last_assistant_message is the failure text the conversation records,
		// trimmed exactly as TurnFailureInfo.Message trims it, not err.Error():
		// a hook must see what the reader sees.
		hi.LastAssistantMessage = strings.TrimSpace(errData.Error)
		_ = s.hookRunner.RunStopFailureFor(s.apiLogContext(ctx), hi, hi.Error)
	}
	return false, fmt.Errorf("provider error: %w", err)
}

// hookErrorDetails renders a failed model call as the StopFailure
// error_details value: the HTTP status and provider error code, whichever are
// known, never a value the error does not carry. It is empty when neither is.
func hookErrorDetails(err error) string {
	providerErr, ok := errors.AsType[llm.Error](err)
	if !ok {
		return ""
	}
	var parts []string
	if status := providerErr.StatusCode(); status != 0 {
		parts = append(parts, fmt.Sprintf("status=%d", status))
	}
	if code := strings.TrimSpace(providerErr.ErrorCode()); code != "" {
		parts = append(parts, "code="+code)
	}
	return strings.Join(parts, ", ")
}

// isProviderTerminalError identifies the wrapper returned by handleModelError
// (and any underlying provider error it carries) so the outer drain loop does
// not repeat goal termination or the idle-boundary provenance transition.
func isProviderTerminalError(err error) bool {
	_, ok := errors.AsType[llm.Error](err)
	return strings.HasPrefix(err.Error(), "provider error: ") && ok
}

// roundFallbackSource is the round's unprojected request input: the system
// prompt and expanded history before the primary's projection, kept unbuilt so
// a round that never falls back pays for no slice (#6442). Its turns and scope
// re-expand under the fallback's own policy.
//
// It carries the round's priced route as well, so the round has one handoff
// rather than two: route is the resolved row admission decides against with the
// byte count of the tool list it emits, measured once during preparation.
type roundFallbackSource struct {
	system   string
	history  []llm.Message
	turns    []schema.Turn
	scope    replayScope
	route    roundRoute
	previews map[string]string
}

// setRoundFallbackSource records the source the fallback chain lays its own
// messages out from. The history is this round's own unprojected expansion;
// the primary's projections replace the slice they return rather than the
// messages it holds, so this remains the unprojected input either way.
func (s *Session) setRoundFallbackSource(system string, history []llm.Message, turns []schema.Turn, scope replayScope, route roundRoute) {
	s.setRoundFallbackSourceWithPreviews(system, history, turns, scope, route, nil)
}

func (s *Session) setRoundFallbackSourceWithPreviews(system string, history []llm.Message, turns []schema.Turn, scope replayScope, route roundRoute, previews map[string]string) {
	s.mu.Lock()
	s.roundFallbackSource = roundFallbackSource{system: system, history: history, turns: turns, scope: scope, route: route, previews: previews}
	s.roundFallbackSourceSet = true
	s.mu.Unlock()
}

// takeRoundFallbackSource returns and clears the round's unprojected request
// source. Clearing keeps a later round from inheriting it, so a round that
// leaves no source reports false rather than the previous round's input.
func (s *Session) takeRoundFallbackSource() (roundFallbackSource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source := s.roundFallbackSource
	set := s.roundFallbackSourceSet
	s.roundFallbackSource, s.roundFallbackSourceSet = roundFallbackSource{}, false
	return source, set
}

// suppressRejectedToolResultDocuments records tool-call IDs whose document
// payload the provider rejected, so request assembly omits those bytes from
// every later request this session makes (#4465). The transcript keeps them.
func (s *Session) suppressRejectedToolResultDocuments(ids []string) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rejectedToolResultDocuments == nil {
		s.rejectedToolResultDocuments = map[string]struct{}{}
	}
	for _, id := range ids {
		s.rejectedToolResultDocuments[id] = struct{}{}
	}
}

// speculateRejectedToolResultDocuments records IDs whose document bytes a
// speculative retry omits. The strip becomes permanent only if the retry
// resolves the error (#4465).
func (s *Session) speculateRejectedToolResultDocuments(ids []string) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pendingToolResultDocuments == nil {
		s.pendingToolResultDocuments = map[string]struct{}{}
	}
	for _, id := range ids {
		s.pendingToolResultDocuments[id] = struct{}{}
	}
}

// rollbackSpeculativeToolResultDocuments drops a speculative strip that did
// not resolve the error, so later requests carry the payload again (#4465).
func (s *Session) rollbackSpeculativeToolResultDocuments() {
	s.mu.Lock()
	s.pendingToolResultDocuments = nil
	s.mu.Unlock()
}

// commitSpeculativeToolResultDocuments promotes a speculative strip whose
// retry succeeded: the rejection was in fact about the documents (#4465).
func (s *Session) commitSpeculativeToolResultDocuments() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pendingToolResultDocuments) == 0 {
		return
	}
	if s.rejectedToolResultDocuments == nil {
		s.rejectedToolResultDocuments = map[string]struct{}{}
	}
	for id := range s.pendingToolResultDocuments {
		s.rejectedToolResultDocuments[id] = struct{}{}
	}
	s.pendingToolResultDocuments = nil
}

// documentRejectionEvidence reports whether a provider rejection names the
// document payload — the only evidence that justifies suppressing it for the
// rest of the session (#4465). It reads the provider's own rejection, not
// Evener's configuration hint (which mentions the provider's documentation) or
// the provider identity label.
func documentRejectionEvidence(err error) bool {
	text := sanitizedProviderErrorText(err)
	return strings.Contains(text, "document") || strings.Contains(text, "pdf")
}

// sanitizedProviderErrorText returns the lowercased provider rejection text
// and error code with Evener's hint and provider identity removed, so a
// provider name or hint cannot match media-rejection keywords.
func sanitizedProviderErrorText(err error) string {
	text := err.Error()
	if hint := llm.ErrorHint(err); hint != "" {
		text = strings.Replace(text, " (hint: "+hint+")", "", 1)
	}
	if providerErr, ok := errors.AsType[llm.Error](err); ok {
		if name := providerErr.Provider(); name != "" {
			text = strings.ReplaceAll(text, name, "")
		}
		if code := strings.TrimSpace(providerErr.ErrorCode()); code != "" {
			text += " " + code
		}
	}
	return strings.ToLower(text)
}

// isUnsupportedImageRejection reports a typed 4xx provider error saying the
// model/endpoint does not support image or multimodal input. It excludes
// 429/5xx/401/403/404/413, context-length and content-filter errors, image
// normalization errors, and unrelated 400s.
func isUnsupportedImageRejection(err error) bool {
	if llm.Kind(err) != llm.KindInvalidRequest || llm.IsImageNormalizationError(err) {
		return false
	}
	haystack := sanitizedProviderErrorText(err)
	// A per-request image-count cap is not a capability statement: the model
	// does see images, it just cannot take this many at once (#8569).
	if _, limited := imageCountLimitText(haystack); limited {
		return false
	}
	containsAny := func(needles []string) bool {
		return slices.ContainsFunc(needles, func(s string) bool { return strings.Contains(haystack, s) })
	}
	return containsAny([]string{"image", "vision", "multimodal"}) && containsAny([]string{
		"not support", "unsupported", "doesn't support",
		"only supported", "no endpoint", "unknown variant",
		"invalid content type", "invalid type", "unexpected type",
		"cannot process", "can't process", "cannot accept", "can't accept",
		"not a vision", "no vision", "without vision", "text-only", "text only",
		"not allowed", "not permitted", "not enabled", "not available", "not accepted", "not compatible",
	})
}

// evictToolResultImages records tool-call IDs whose image bytes Evener evicted
// to fit a provider's per-request image cap (#8569). Request assembly omits
// those bytes silently while keeping the result text and transcript intact.
func (s *Session) evictToolResultImages(ids []string) {
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.evictedToolResultImages == nil {
		s.evictedToolResultImages = map[string]struct{}{}
	}
	for _, id := range ids {
		s.evictedToolResultImages[id] = struct{}{}
	}
}

// imageCountLimitPattern matches a stated per-request image cap, either
// "max 16 images"/"at most 16 images"/"limit of 16 images" or
// "maximum number of images: 16"/"max_images=16". Every branch requires an
// explicit limit keyword so unrelated errors like "invalid image: 400" never
// match.
var imageCountLimitPattern = regexp.MustCompile(`(?:(?:max(?:imum)?|limit|at most|up to|(?:no|not support) more than)(?:\s+(?:number|count|of|allowed|per|request|is))*\s*[:=]?\s*(\d+)\s+images?|(?:max(?:imum)?|limit)(?:[\s_]+(?:number|count|of|allowed|per|request))*[\s_]+images?\s*(?:is\s*)?[:=]\s*(\d+))`)

// imageCountLimitPhrases name a per-request image cap without a number.
var imageCountLimitPhrases = []string{
	"too many images",
	"too_many_images",
	"maximum number of images",
	"image limit exceeded",
	"exceeded the image limit",
	"exceeds the image limit",
}

// imageCountLimitText reports whether provider error text rejects a request for
// carrying more images than the endpoint accepts, returning a stated cap.
func imageCountLimitText(text string) (maxImages int, ok bool) {
	if !strings.Contains(text, "image") {
		return 0, false
	}
	if m := imageCountLimitPattern.FindStringSubmatch(text); m != nil {
		if n, err := strconv.Atoi(cmp.Or(m[1], m[2])); err == nil && n > 0 {
			maxImages = n
		}
		return maxImages, true
	}
	return 0, slices.ContainsFunc(imageCountLimitPhrases, func(p string) bool { return strings.Contains(text, p) })
}

// imageCountLimit reports a provider 4xx rejecting a request for carrying too
// many images, and the stated per-request cap when there is one.
func imageCountLimit(err error) (int, bool) {
	if llm.Kind(err) != llm.KindInvalidRequest || llm.IsImageNormalizationError(err) {
		return 0, false
	}
	return imageCountLimitText(sanitizedProviderErrorText(err))
}

// isImageCountLimitRejection reports a provider 4xx rejecting too many images.
func isImageCountLimitRejection(err error) bool {
	_, ok := imageCountLimit(err)
	return ok
}

type rejectedToolResultImage struct {
	path string
	res  tool.ExecResult
}

func toolResultImagesInRequest(req llm.Request) []rejectedToolResultImage {
	var out []rejectedToolResultImage
	var seen map[string]bool
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 || !llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				continue
			}
			id := p.ToolResult.ToolCallID
			if id != "" {
				if seen[id] {
					continue
				}
				if seen == nil {
					seen = map[string]bool{}
				}
				seen[id] = true
			}
			out = append(out, rejectedToolResultImage{res: tool.ExecResult{
				CallID: id, ToolName: p.ToolResult.Name, ImageData: p.ToolResult.ImageData,
				ImageMediaType: p.ToolResult.ImageMediaType,
			}})
		}
	}
	if len(out) == 0 || len(seen) == 0 {
		return out
	}
	type readImageArgs struct {
		FilePath     string `json:"file_path"`
		VisionPrompt string `json:"vision_prompt"`
	}
	metaByID := make(map[string]readImageArgs, len(seen))
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolCall || p.ToolCall == nil || !seen[p.ToolCall.ID] {
				continue
			}
			var args readImageArgs
			if json.Unmarshal(p.ToolCall.Arguments, &args) == nil {
				metaByID[p.ToolCall.ID] = args
			}
		}
	}
	for i := range out {
		if meta, ok := metaByID[out[i].res.CallID]; ok {
			out[i].path = meta.FilePath
			out[i].res.ImagePrompt = meta.VisionPrompt
		}
	}
	return out
}

func (s *Session) recoverNativeImageRejection(ctx context.Context, prov, model string, err error, images []rejectedToolResultImage) error {
	s.latchNativeImageUnsupported(prov, model)
	s.emit(bareWarningDataFromError(
		"Provider rejected native image input for "+prov+"/"+model+" — retrying without raw image bytes", err))
	for _, img := range images {
		if s.isToolResultImageDescribed(img.res.CallID) {
			continue
		}
		if sideErr := s.runVisionSideChannelForResult(ctx, img.path, img.res, true); sideErr != nil {
			return sideErr
		}
	}
	s.injectDrainedSteering()
	return nil
}

func (s *Session) recoverUnsupportedNativeImages(ctx context.Context, err error, req llm.Request) (retry bool, cancelErr error) {
	if !isUnsupportedImageRejection(err) {
		return false, nil
	}
	images := toolResultImagesInRequest(req)
	if len(images) == 0 {
		return false, nil
	}
	prov, model := strings.TrimSpace(req.Provider), strings.TrimSpace(req.Model)
	if prof := s.currentProfile(); prof != nil {
		prov = cmp.Or(prov, strings.TrimSpace(prof.ID()))
		model = cmp.Or(model, strings.TrimSpace(prof.Model()))
	}
	if prov == "" || model == "" {
		return false, nil
	}
	if sideErr := s.recoverNativeImageRejection(ctx, prov, model, err, images); sideErr != nil {
		return false, sideErr
	}
	return true, nil
}

// maxImageCapRecoveryRetries bounds same-round image-cap retries. Each retry
// evicts at least one tool-result image and stops when none remain, so the
// bound backs up a malformed rejection rather than defining termination.
const maxImageCapRecoveryRetries = 64

// hasToolResultImage reports whether req carries at least one tool-result
// raster image payload, short-circuiting on the first match.
func hasToolResultImage(req llm.Request) bool {
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil &&
				len(p.ToolResult.ImageData) > 0 && llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
				return true
			}
		}
	}
	return false
}

// requestImageSummary counts every image req carries (user ContentImage parts
// and tool-result raster payloads) and collects deduplicated non-empty
// tool-result image call IDs in chronological request order in a single pass.
func requestImageSummary(req llm.Request) (total int, toolIDs []string) {
	var seen map[string]struct{}
	for _, m := range req.Messages {
		for _, p := range m.Content {
			switch p.Kind {
			case llm.ContentImage:
				if p.Image != nil {
					total++
				}
			case llm.ContentToolResult:
				if p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 || !llm.IsImageMediaType(p.ToolResult.ImageMediaType) {
					continue
				}
				total++
				id := p.ToolResult.ToolCallID
				if id == "" {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				if seen == nil {
					seen = map[string]struct{}{}
				}
				seen[id] = struct{}{}
				toolIDs = append(toolIDs, id)
			}
		}
	}
	return total, toolIDs
}

// recoverToolResultImageCap evicts the oldest tool-result image payloads when a
// provider rejects a request for carrying more images than its per-request cap
// (#8569). The results' text stays, the transcript keeps the bytes, and the
// evicted IDs are suppressed for the rest of the session.
func (s *Session) recoverToolResultImageCap(err error, req llm.Request) bool {
	maxImages, ok := imageCountLimit(err)
	if !ok {
		return false
	}
	total, toolIDs := requestImageSummary(req)
	if len(toolIDs) == 0 {
		return false
	}
	drop := max(1, len(toolIDs)/2)
	if maxImages > 0 {
		// A stated cap leaves room for exactly maxImages images; evict at least
		// one so a provider counting differently still makes progress.
		drop = max(1, total-maxImages)
	}
	s.evictToolResultImages(toolIDs[:min(drop, len(toolIDs))])
	s.emit(bareWarningDataFromError("Request exceeded the provider's per-request image limit — retrying without the oldest tool-result images", err))
	return true
}

// isDocumentPayloadSizeRejection reports a request-size rejection (HTTP 413 or
// its error code). Compaction cannot recover one caused by the newest tool
// results, because compaction preserves that tail (#4465).
func isDocumentPayloadSizeRejection(err error) bool {
	providerErr, ok := errors.AsType[llm.Error](err)
	if !ok {
		return false
	}
	if providerErr.StatusCode() == 413 {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(providerErr.ErrorCode())) {
	case "request_too_large", "payload_too_large", "too_large":
		return true
	}
	return false
}

// toolResultDocumentCallIDs returns the tool-call IDs of the tool-result
// document payloads a request carries.
func toolResultDocumentCallIDs(req llm.Request) []string {
	var ids []string
	for _, m := range req.Messages {
		for _, p := range m.Content {
			if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
				continue
			}
			if !llm.IsDocumentMediaType(p.ToolResult.ImageMediaType) {
				continue
			}
			ids = append(ids, p.ToolResult.ToolCallID)
		}
	}
	return ids
}

// modelErrorAction names the branch handleModelError takes on a failed model call.
type modelErrorAction int

const (
	// modelErrorCancel: the failure is a turn cancellation; propagate it verbatim.
	modelErrorCancel modelErrorAction = iota
	// modelErrorContentFilterRetry: recover from a content filter by compacting
	// away the offending content and retrying the round once.
	modelErrorContentFilterRetry
	// modelErrorTerminal: emit the terminal error and end the round.
	modelErrorTerminal
)

// modelErrorDecision is the outcome of classifyModelError.
type modelErrorDecision struct {
	Action             modelErrorAction
	EmitContextLenWarn bool
}

// classifyModelError is the pure decision core lifted out of handleModelError. It
// classifies a failed model call into cancel / content-filter-retry / terminal and,
// for the terminal case, whether to warn about context overflow. haveContextMgr
// gates content-filter recovery (which needs the context manager to compact). All
// side effects stay in the caller.
func classifyModelError(isCancellation bool, kind llm.ErrorKind, contentFilterAlreadyRetried bool, haveContextMgr bool) modelErrorDecision {
	if isCancellation {
		return modelErrorDecision{Action: modelErrorCancel}
	}
	if kind == llm.KindContentFilter && !contentFilterAlreadyRetried && haveContextMgr {
		return modelErrorDecision{Action: modelErrorContentFilterRetry}
	}
	return modelErrorDecision{
		Action:             modelErrorTerminal,
		EmitContextLenWarn: kind == llm.KindContextLength,
	}
}

// recordResponseUsage accumulates the response usage into the context manager and
// records the input token count for pressure calculation. For continuation delta
// requests, pressure uses the larger full-history shadow estimate so local
// compaction decisions still reflect the visible conversation. Anthropic makes
// multiple forward passes for server-side web search, reporting combined usage
// (~2x actual); that inflated baseline is skipped so the previous value stays valid.
func (s *Session) recordResponseUsage(resp llm.Response, req llm.Request, answeringProfile *provider.Profile) {
	if s.contextMgr == nil {
		return
	}
	s.contextMgr.AddUsage(resp.Usage)

	tokens, record := effectiveRecordedInputTokens(
		resp.Usage,
		req.FullHistoryInputTokensEstimate,
		responseHasServerWebSearch(resp.Message.Content) || req.UncachedTailMessages > 0,
	)
	if record {
		// The check and the recording are one critical section: a publication
		// rewrites history and clears the count under s.mu, so a reply that
		// validated just before it could otherwise reinstall its count after the
		// clear.
		s.mu.Lock()
		defer s.mu.Unlock()
		hLen, anchor, ok := s.settleRequestMeasurementLocked()
		if !ok {
			return
		}
		// Only the profile that answered may own this measurement: a SetModel
		// during the request cleared the measurement it belonged to (roborev's
		// fifteenth round).
		s.contextMgr.RecordInputTokensFor(answeringProfile, tokens, hLen, anchor)
	}
}

// requestMeasurement is the history and request shape a model request was built
// from. length and anchor name the resident prefix the provider's input count
// covers, revision is the historyRevision at that snapshot (an ordinary append
// never bumps it), and systemPrompt/toolDefsGen name the non-history overhead
// the builder sent.
type requestMeasurement struct {
	ok           bool
	length       int
	anchor       string
	revision     int
	systemPrompt string
	toolDefsGen  int
}

// advanceRequestMeasurementLocked moves the pending capture forward to a later
// resident prefix the request now presents, whose turns the provider's count
// will cover. It refuses unless the captured history is still the one it
// captured — the revision is unchanged and the captured prefix still holds at
// its length — leaving the stale capture for settlement to drop. Callers hold
// s.mu.
func (s *Session) advanceRequestMeasurementLocked(to int) {
	m := s.requestMeasurement
	if !m.ok || to < m.length || to > len(s.history) || !s.measurementHoldsLocked(m) {
		return
	}
	m.length = to
	m.anchor = contextmgr.PrefixAnchor(s.history, to)
	s.requestMeasurement = m
}

// measurementHoldsLocked reports whether the captured history is still the one
// the capture describes: no rewrite since it was taken (same revision) and the
// captured prefix still holds at its length. Callers hold s.mu.
func (s *Session) measurementHoldsLocked(m requestMeasurement) bool {
	if m.revision != s.historyRevision || len(s.history) < m.length {
		return false
	}
	return m.length == 0 || contextmgr.PrefixAnchor(s.history, m.length) == m.anchor
}

// settleRequestMeasurementLocked returns the prefix a response's input count may
// be recorded against. A rewrite while the reply streamed (the revision changed,
// history shrank below the captured prefix, or the prefix itself was rewritten)
// or a request shape that changed under it (system prompt, tool list) means the
// count describes a request this session no longer sends, so it is dropped
// instead of being paired with the new shape. History that only grew keeps the
// captured prefix, and the reader prices the appended turns as a delta. A
// session with no capture — a caller outside the round loop — measures what is
// resident now. The caller holds s.mu across this check and the recording, so a
// publication cannot interleave between them.
func (s *Session) settleRequestMeasurementLocked() (length int, anchor string, ok bool) {
	m := s.requestMeasurement
	s.requestMeasurement = requestMeasurement{}
	if !m.ok {
		length = len(s.history)
		return length, contextmgr.PrefixAnchor(s.history, length), true
	}
	if !s.measurementHoldsLocked(m) {
		return 0, "", false
	}
	if s.cachedSystemPrompt != m.systemPrompt || s.toolDefsGen != m.toolDefsGen {
		return 0, "", false
	}
	return m.length, m.anchor, true
}

// responseHasServerWebSearch reports whether a response's content includes a
// server-side web-search part, whose combined (~2x) usage baseline is skipped for
// pressure calculation.
func responseHasServerWebSearch(content []llm.ContentPart) bool {
	for _, p := range content {
		if p.Kind == llm.ContentWebSearch {
			return true
		}
	}
	return false
}

// effectiveRecordedInputTokens is the pure decision core lifted out of
// recordResponseUsage: it computes the input token count to record for pressure
// (real input + cache reads/writes, floored by the full-history shadow estimate for
// continuation delta requests) and whether to record it at all. A response carrying
// server-side web search is never recorded (its inflated baseline would corrupt the
// previous value), and a non-positive count is not recorded.
func effectiveRecordedInputTokens(usage llm.Usage, fullHistoryEstimate int, hasServerWebSearch bool) (tokens int, record bool) {
	if hasServerWebSearch {
		return 0, false
	}
	totalInput := usage.InputTokens
	if usage.CacheReadTokens != nil {
		totalInput += *usage.CacheReadTokens
	}
	if usage.CacheWriteTokens != nil {
		totalInput += *usage.CacheWriteTokens
	}
	if fullHistoryEstimate > totalInput {
		totalInput = fullHistoryEstimate
	}
	return totalInput, totalInput > 0
}

// emitAssistantResponse emits the assistant text lifecycle events for a round (start
// /delta/end, skipping start/delta when the assistant already streamed) and appends
// the assistant turn to history unless the response was empty without phase metadata.
// It runs under withResponseSideEffects and returns its abort error.
func (s *Session) emitAssistantResponse(ctx context.Context, resp llm.Response, modelResp sessionModelResponse, txt string, skipHistory bool, finalAttempt ModelAttemptMetadata, acceptedReply, quietYield, quietCompanion bool) error {
	var persistErr error
	if err := s.withResponseSideEffects(ctx, func() {
		if !modelResp.StreamedAssistant {
			s.emit(events.AssistantTextStartData{
				Model: resp.Model,
			})
		}
		if !skipHistory && !modelResp.recorded {
			persistErr = s.appendAssistantTurnWithAcceptance(resp, finalAttempt, acceptedReply, quietYield, quietCompanion)
			if persistErr != nil {
				return
			}
		}
		if !modelResp.StreamedAssistant && strings.TrimSpace(txt) != "" {
			s.emit(events.AssistantTextDeltaData{Delta: txt})
		}
		textEndData := events.AssistantTextEndData{
			Text:         txt,
			Usage:        resp.Usage,
			FinishReason: resp.Finish.Reason,
			Model:        resp.Model,
			Provider:     resp.Provider,
		}
		if reasoning := resp.ReasoningText(); reasoning != "" {
			textEndData.Reasoning = reasoning
		}
		s.emit(textEndData)
		s.mu.Lock()
		s.modelResponses++
		if !skipHistory && resp.Finish.Reason != llm.FinishReasonPauseTurn && (len(resp.ToolCalls()) > 0 || acceptedReply || quietYield) {
			s.clearPendingToolPreviewsLocked()
		}
		s.mu.Unlock()
	}); err != nil {
		return err
	}
	return persistErr
}

// providerWebSearchEnabled reports whether provider-native web search — the
// server-side web egress the provider runs for the model — may be requested for
// this profile. It starts from the profile's own capability and, when the session
// is sandboxed with network egress off, additionally requires that the provider's
// web egress is allowed under net=off. That decision comes from the
// provider-capability registry, which fails closed for unknown providers, so
// net=off can never be silently false through provider-native web (a path the user
// cannot inspect). A non-sandboxed session (wrapper nil) passes the profile
// capability through unchanged — byte-identical to before the flag exists.
func (s *Session) providerWebSearchEnabled(profile *provider.Profile) bool {
	if !profile.SupportsWebSearch() {
		return false
	}
	if s.isCodeModeOnlySurface() {
		return false
	}
	if w := s.sandboxWrapper(); w != nil && !w.Policy().Network {
		return sandbox.ProviderWebAllowedUnderNetOff(profile.ProviderID())
	}
	return true
}

// providerNativeWebSearchEnabled reports whether this session's request will
// carry the provider's own web_search tool.
func (s *Session) providerNativeWebSearchEnabled(profile *provider.Profile) bool {
	return profile != nil && s.providerWebSearchEnabled(profile) && protocolInjectsNativeWebSearch(profile.Protocol())
}

// protocolInjectsNativeWebSearch reports whether the wire protocol adds its
// provider's own web_search tool to a request with req.WebSearch set. The
// anthropic and OpenAI Responses builders do (llm/providers/anthropic and
// llm/providers/responses); chat completions injects nothing, so the name stays
// free there.
func protocolInjectsNativeWebSearch(protocol string) bool {
	return protocol == registry.ProtocolAnthropic || protocol == registry.ProtocolOpenAIResponses
}

// buildModelRequest assembles the llm.Request for one round: it lays out the
// system prompt + history into messages (honoring SystemPromptAsUser), then
// applies tools, provider options, reasoning effort, and model metadata.
//
// toolDefsJSONBytes is toolDefs' serialized length, and travels beside the list
// rather than being read from the session so the two cannot disagree: the
// request prices its tools from it, which keeps the estimate's value identical
// while sparing every round a re-serialization of the whole schema list (#6406).
func (s *Session) buildModelRequest(profile *provider.Profile, sys string, history []llm.Message, toolDefs []llm.ToolDefinition, reasoningEffort string, toolDefsJSONBytes int) llm.Request {
	idleTimeout, _ := ParseProviderIdleTimeout(s.cfg.ProviderIdleTimeout) // validated at session construction/restore
	req := llm.Request{
		Model:          profile.Model(),
		Provider:       profile.ID(),
		Messages:       s.requestMessages(sys, history),
		Tools:          toolDefs,
		ToolsJSONBytes: toolDefsJSONBytes,
		// Ask for a tool call; never force one. A forcing tool_choice leaves a
		// model that cannot honor it with no legal way to stop, and evener targets
		// arbitrary gateways and models where that capability is unknowable in
		// advance. The result-tool contract is enforced in software instead —
		// decideNoToolCalls steers bare text back, and a delegate that ends
		// without communicating gets communicateNudge.
		ToolChoice:         &llm.ToolChoice{Mode: "auto"},
		WebSearch:          s.providerNativeWebSearchEnabled(profile),
		AuthoritativeTools: s.isCodeModeOnlySurface(),
		AdapterTimeout: &llm.AdapterTimeout{
			Connect:    10 * time.Second,
			StreamRead: idleTimeout,
		},
	}
	if opts := profile.ProviderOptions(); opts != nil {
		req.ProviderOptions = opts
	}
	// Request the model's full output budget. Adapters default liberally too
	// (defense in depth), but filling it here makes the cap uniform across
	// providers and immune to any one adapter's default.
	if mt := profile.MaxOutputTokens(); mt > 0 {
		req.MaxTokens = &mt
	}
	req.ReasoningEffort = resolveRequestEffort(reasoningEffort, profile.SupportsReasoning(), profile.ReasoningEffortLevels(), profile.DefaultReasoningEffort())
	s.applyModelRequestMetadata(&req)
	return req
}

// defaultReasoningEffort is what a reasoning model runs at when nothing
// configured it and no model data states a better default.
const defaultReasoningEffort = "medium"

// requestMessages lays out a request's system prompt and expanded history into
// the message slice buildModelRequest dispatches. It is the only part of a
// request that depends on the history it is built from, so the fallback chain
// lays out its own messages through it instead of paying for a whole second
// build on rounds that never fall back.
func (s *Session) requestMessages(sys string, history []llm.Message) []llm.Message {
	if s.cfg.SystemPromptAsUser {
		// Combine system prompt with the first user-role message into one
		// message, since GPT-5.4 ignores the instructions parameter and
		// follows user messages. That first message is usually the task, but
		// maybeAppendEnvironmentContext's harness-injected ENVIRONMENT turn
		// can land ahead of it — the system prompt then combines with that
		// instead, still leading with instructions in a user-role message.
		if len(history) > 0 && history[0].Role == llm.RoleUser {
			messages := make([]llm.Message, len(history))
			copy(messages, history)
			messages[0] = prependSystemPromptToUserMessage(sys, history[0])
			return messages
		}
		return append([]llm.Message{llm.User(sys)}, history...)
	}
	return append([]llm.Message{llm.System(sys)}, history...)
}

// DefaultReasoningEffort is the tier a session actually runs at while nothing
// configured one, so a client can name the tier behind its "(default)" readout
// instead of guessing. It starts from resolveRequestEffort's unset branch, then
// answers the one question a readout must not get wrong: whether that tier
// reaches the provider at all. A dialect that only spells level names drops one
// its row's ladder cannot vouch for, leaving the provider's own default in
// charge; naming the dropped tier would present an unknown default as a known
// one (#6557). Budget-shaped thinking and the OpenRouter pass-through do put an
// unlisted tier to work, so those keep it. A model's own stated default is
// reported either way: the row is the evidence for it. Empty for a model that
// does not reason, which carries no effort at all.
func DefaultReasoningEffort(res registry.Resolved) string {
	modelDefault := llm.StatedDefaultEffort(res.Caps)
	level := resolveRequestEffort("", !res.Caps.ReasoningDisabled(), res.Caps.EffortValues, modelDefault)
	if level == nil {
		return ""
	}
	// A stated default is the model's own statement about the tier it runs at
	// when nothing is asked of it, so it holds even where evener cannot spell
	// it: the provider runs at that tier anyway. A level the ladder clamped
	// away from that statement is evener's own choice instead, so it must
	// reach the wire on its own merits — reporting it would name a tier
	// neither the model nor the wire says.
	if (modelDefault != "" && *level == modelDefault) || llm.EffortReachesWire(*level, res) {
		return *level
	}
	return ""
}

// profileDefaultReasoningEffort is DefaultReasoningEffort over profile's row.
func profileDefaultReasoningEffort(profile *provider.Profile) string {
	return DefaultReasoningEffort(profile.Resolved())
}

// resolveRequestEffort is the one rule for the effort a request carries, shared
// by the primary and fallback paths:
//
//   - A model that does not reason (catalog, live /models, or providers.toml
//     reasoning=false) never gets an effort, even if one is configured;
//     ClampReasoningEffort would pass it through an empty level list and the
//     provider would 400.
//   - An explicit off ("none") is carried on every reasoning model, never
//     replaced by a default and never clamped into a tier. Which models can
//     be told off, and how it is spelled, is the adapters' call (spec §8.4):
//     they send it where the row's ladder lists an off level and the dialect
//     has a value for one, and omit the control otherwise. Carrying it is
//     also what keeps it distinguishable from "nothing configured", without
//     which a mandatory-thinking row's builder default reads an off as unset
//     and switches thinking back on.
//   - A configured effort is clamped to the model's levels so loop-detector
//     escalation, the --reasoning-effort flag, and the UI selector never send
//     a tier the model rejects.
//   - Nothing configured: the model's own stated default (adaptive Claude runs
//     at high), else medium, clamped. Leaving the field out lets the provider
//     pick, and a gateway-fronted glm-5.3 spent 25k reasoning tokens on one
//     turn that way; mandatory-thinking models reject a reasoning-less
//     request outright.
func resolveRequestEffort(configured string, supportsReasoning bool, levels []string, modelDefault string) *string {
	if !supportsReasoning {
		return nil
	}
	// Normalize here too: config entry points normalize on the way in, but a
	// value that slipped past them ("None", a stored alias) must still be an
	// off, not an unknown level a provider 400s on.
	effort := llm.NormalizeReasoningEffort(configured)
	if effort == "" {
		effort = modelDefault
	}
	if effort == "" {
		effort = defaultReasoningEffort
	}
	if effort == llm.ReasoningEffortNone {
		// Off, whether the user or the model's data said so, carried as the
		// canonical lowercase "none" whatever the model's ladder holds. The
		// adapters decide the wire: the dialects with a real off value send
		// it for a model whose ladder lists the off level, everything else
		// omits the control. Carrying it rather than returning nil is what
		// keeps a mandatory-thinking row's backstop from reading the off as
		// "nothing configured" and switching thinking back on.
		return &effort
	}
	v := llm.ClampReasoningEffort(effort, levels)
	return &v
}

// callModelWithFallback issues the model call for one round and, on a
// fallback-eligible permanent error, retries each configured fallback model in
// order. It returns the (possibly fallback-updated) request actually used so
// downstream logging reflects the model that answered.
func (s *Session) callModelWithFallback(ctx context.Context, profile *provider.Profile, req llm.Request, fullHistory []llm.Message, requestedEffort string, _ int) (sessionModelResponse, llm.Request, ModelAttemptMetadata, *provider.Profile, error) {
	previewCalls := map[string]struct{}{}
	defer func() {
		if recovered := recover(); recovered != nil {
			s.resetCommunicatePreviews(previewCalls)
			panic(recovered)
		}
	}()
	rememberPreviews := func(resp sessionModelResponse) {
		for _, callID := range resp.CommunicatePreviewCallIDs {
			previewCalls[callID] = struct{}{}
		}
	}
	withPreviews := func(resp sessionModelResponse) sessionModelResponse {
		resp.CommunicatePreviewCallIDs = sortedPreviewCallIDs(previewCalls)
		return resp
	}
	policy := llm.DefaultRetryPolicy()
	if s.cfg.LLMRetryPolicy != nil {
		policy = *s.cfg.LLMRetryPolicy
	}
	// The primary request was projected for its target. Fallbacks apply their
	// own thinking and media policy to the round's unprojected messages instead
	// of inheriting the primary's (#4563, #4217). A direct caller with no
	// prepared round keeps the
	// request's own full-history shadows.
	fallbackHistory := fullHistory
	// Taking the source clears it whether or not a fallback runs, so a later
	// round cannot inherit this one's input. Its layout waits for the chain
	// below: a round with no fallback target pays nothing for it (#6442).
	fallbackSource, hasFallbackSource := s.takeRoundFallbackSource()
	// The round's route rode that same handoff: it was priced once during
	// preparation, and its tool-byte count is the one every admission in this
	// call reuses. A direct caller that prepared no round prices the primary
	// request here instead.
	primaryRoute := fallbackSource.route
	if !hasFallbackSource {
		primaryRoute = s.priceRoundRoute(profile, req)
	}
	// The round's fallback chain is fixed here, at the round's model-call
	// boundary, from a copy taken under s.mu. SetModel revalidates and may
	// rewrite s.cfg.ModelFallbacks while this round's primary call is
	// outstanding (a cross-surface switch drops same-surface entries), so
	// reading the live slice in the fallback chain below both raced that write
	// and let the in-flight round run the configuration a later switch left
	// behind — including silently losing a fallback it was dispatched with
	// (CORE-02). Future rounds re-snapshot, so SetModel still affects only
	// subsequent calls.
	s.mu.Lock()
	fallbacks := append([]string(nil), s.cfg.ModelFallbacks...)
	s.mu.Unlock()
	req, attempt := singleAttemptRequestMetadata(req)
	// Every request up to the round's first recorded assistant entry belongs
	// to its round: the attempts, the retries and the fallback groups.
	s.roundIDForModelCall()
	group := llm.NewAPIAttemptGroup(attempt.AttemptGroupID)
	callCtx := llm.WithAPIAttemptGroup(ctx, group)
	// Each callModel invocation is one retry group; the round's recorder keeps
	// them all so settlement can see the largest partial the round produced,
	// whichever group produced it. Groups are appended whole (never held by
	// pointer across an append) so a later group's growth cannot relocate an
	// earlier one under a caller holding it.
	recorder := s.roundSalvageRecorder()
	// OnReset clears partial output within one callModel invocation. Between
	// groups, check again because any group can stream before failing.
	resetGroup := func() {
		if _, from := recorder.BestSalvage(); from != nil {
			s.emit(events.AssistantTextResetData{})
		}
		s.resetCommunicatePreviews(previewCalls)
	}
	call := func(route roundRoute, request *llm.Request) (sessionModelResponse, error) {
		send := func() (sessionModelResponse, error) {
			var record groupRecord
			resp, err := s.callModel(callCtx, policy, route, *request, &record)
			rememberPreviews(resp)
			recorder.Groups = append(recorder.Groups, record)
			return resp, err
		}
		resp, err := send()
		if err != nil && s.recoverUserImageHistory(err, request, route.resolved, fallbackSource) {
			resetGroup()
			return send()
		}
		return resp, err
	}
	// usedProfile names the model the round's outcome belongs to: the primary,
	// unless a fallback answered. Everything downstream that describes the
	// request's model — the context window, compaction pressure, the usage
	// warning — must describe that same model.
	usedProfile := profile
	modelResp, err := call(primaryRoute, &req)
	// Context disagreement belongs to the outer lifecycle, which owns the one
	// force-compaction/rebuild retry. Do not let the permanent-error fallback
	// chain route around a request that should be retried against the same model
	// after compaction.
	if err != nil && isProviderContextLengthError(err) {
		group.SettleResult(callCtx, err)
		return withPreviews(modelResp), req, attempt, usedProfile, err
	}
	// len(fullHistory) > 0 keeps the retry's precondition next to the retry:
	// the rebuilt request sends fullHistory, so a delta paired with an empty
	// one would dispatch a message-less round instead of declining.
	if err != nil && len(fullHistory) > 0 && shouldRetryResponsesContinuationAsFullHistory(req, err) {
		s.disableResponsesContinuationForRequest(req, true)
		retryReq := responsesContinuationFullHistoryFallbackRequest(primaryRoute, req, fullHistory)
		var budget llm.TokenBudget
		retryReq, budget, budgetErr := primaryRoute.admit(retryReq)
		if budgetErr == nil {
			s.warnOutputReduction(profile, budget)
		}
		resetGroup()
		if budgetErr != nil {
			err = budgetErr
			recorder.Groups = append(recorder.Groups, groupRecord{})
		} else {
			modelResp, err = call(primaryRoute, &retryReq)
		}
		if err == nil {
			req = retryReq
			attempt.RequestModel = retryReq.Model
			attempt.HistoryMode = llm.HistoryModeFullHistoryFallback
		}
	}
	if err != nil && isProviderContextLengthError(err) {
		group.SettleResult(callCtx, err)
		return withPreviews(modelResp), req, attempt, usedProfile, err
	}
	// Fallback chain: when the primary model returns a Permanent-class
	// provider error (403/404/422/..., including an endpoint that cannot
	// serve the model at all), try each configured fallback in literal order. Stops at the first
	// success; if all fallbacks also fail, the LAST attempt's error is
	// returned to the caller. Retryable errors (429/5xx) burn the
	// existing retry budget on the same model and DO NOT trigger the
	// fallback chain — they are handled by the retry loop inside
	// callModel. Kata cxw8.
	//
	// The one exception, and it is not a softening of that rule: a server-set
	// Retry-After longer than the backoff cap, which the retry loop refuses to
	// wait out and returns immediately with zero retries spent (kata r128).
	// Nothing burned a budget there, so "handled by the retry loop" is false for
	// that error alone. See modelFallbackEligible.
	// Let native-image rejection recover on the primary before walking
	// model_fallbacks: latching and retrying the primary stripped avoids falling
	// back on every subsequent round while preserving fallback order for other
	// failures.
	if err != nil && (isUnsupportedImageRejection(err) || isImageCountLimitRejection(err)) && hasToolResultImage(req) {
		group.SettleResult(callCtx, err)
		return withPreviews(modelResp), req, attempt, usedProfile, err
	}
	if err != nil && len(fallbacks) > 0 && modelFallbackEligible(err, policy) {
		if hasFallbackSource {
			fallbackHistory = s.requestMessages(fallbackSource.system, fallbackSource.history)
		}
		// requestedEffort is the snapshot taken under lock in prepareModelRequestWithError,
		// before it was clamped to the primary model. Using the snapshot (rather
		// than re-reading live session config) keeps a concurrent runtime effort
		// change from racing/leaking into this request's fallback, and lets a
		// fallback that supports a higher level than the primary use it.
		origEffort := requestedEffort
		for _, fbModel := range fallbacks {
			// validateModelFallbacks keeps a cross-instance entry whose surface
			// matches the session's (spec §7.5), so this is where the session
			// resolver first runs for such an entry — it is no longer the
			// guaranteed WithModel projection it was when every slashed entry
			// was refused. An entry the resolver cannot answer for right now is
			// skipped so the rest of the chain still gets its turn.
			fbProfile, _, resolveErr := s.resolveProfileForRef(profile, fbModel)
			if resolveErr != nil {
				s.emit(warningDataFromError(
					fmt.Sprintf("model_fallbacks entry %q could not be resolved; skipping it", fbModel), resolveErr))
				continue
			}
			// Re-lay it out: the primary's expansion dropped this row's reasoning. A
			// test that seeds no turns keeps the round's history.
			fbBaseReq := req
			if len(fallbackSource.turns) > 0 {
				scope := fallbackSource.scope
				scope.Instance, scope.Model, scope.WireID, scope.Protocol = fbProfile.ID(), fbProfile.Model(), fbProfile.Resolved().WireID, fbProfile.Protocol()
				scope.canonicalModel = func(model string) string { return s.canonicalModelID(fbProfile.ID(), model) }
				fallbackTurns := expandHistory(fallbackSource.turns, scope)
				fallbackHistory = s.requestMessages(fallbackSource.system,
					s.projectUserImagesForTarget(fbProfile, fallbackTurns, fallbackSource.turns, scope))
				fbBaseReq.UncachedTailMessages = 0
			}
			fbReq, fallbackRoute, ok := s.responsesContinuationFallbackRequest(fbProfile, fbBaseReq, fallbackHistory, origEffort)
			if !ok {
				break
			}
			var budget llm.TokenBudget
			fbReq, budget, budgetErr := fallbackRoute.admit(fbReq)
			if budgetErr == nil {
				if ovReq, ovBudget, ovOK := s.tryOverlayPendingToolPreviews(fbProfile, fallbackRoute, fbReq, fallbackSource.turns, fallbackSource.previews); ovOK {
					fbReq, budget = ovReq, ovBudget
				}
				s.warnOutputReduction(fbProfile, budget)
			}
			resetGroup()
			if budgetErr != nil {
				err = budgetErr
				recorder.Groups = append(recorder.Groups, groupRecord{})
			} else {
				modelResp, err = call(fallbackRoute, &fbReq)
			}
			if err != nil && isUnsupportedImageRejection(err) {
				if images := toolResultImagesInRequest(fbReq); len(images) > 0 {
					fbProv := cmp.Or(strings.TrimSpace(fbReq.Provider), strings.TrimSpace(fbProfile.ID()))
					fbMod := cmp.Or(strings.TrimSpace(fbReq.Model), strings.TrimSpace(fbProfile.Model()))
					if fbProv != "" && fbMod != "" {
						s.mu.Lock()
						prevTurns := len(s.history)
						s.mu.Unlock()
						if sideErr := s.recoverNativeImageRejection(callCtx, fbProv, fbMod, err, images); sideErr != nil {
							req = fbReq
							usedProfile = fbProfile
							group.SettleResult(callCtx, sideErr)
							return withPreviews(modelResp), req, attempt, usedProfile, sideErr
						}
						fbReq.Messages = s.projectToolResultMediaFor(fbProfile, fbReq.Messages)
						s.mu.Lock()
						var appended []schema.Turn
						if len(s.history) > prevTurns {
							appended = slices.Clone(s.history[prevTurns:])
						}
						s.mu.Unlock()
						if len(appended) > 0 {
							// The retry and any later fallback must see the same fresh steering.
							fallbackSource.turns = slices.Concat(fallbackSource.turns, appended)
							extra := expandHistory(appended, replayScope{})
							fbReq.Messages = append(fbReq.Messages, extra...)
							if fbReq.UncachedTailMessages > 0 {
								fbReq.UncachedTailMessages += len(extra)
							}
						}
						modelResp, err = call(fallbackRoute, &fbReq)
					}
				}
				if err != nil {
					req = fbReq
					usedProfile = fbProfile
				}
			}
			if err != nil && (isProviderContextLengthError(err) || (isImageCountLimitRejection(err) && hasToolResultImage(fbReq))) {
				req = fbReq
				usedProfile = fbProfile
				group.SettleResult(callCtx, err)
				return withPreviews(modelResp), req, attempt, usedProfile, err
			}
			if err == nil {
				// Reflect the model that actually answered in the
				// request used for downstream logging (transcript,
				// EventAssistantTextStart fallback path, etc).
				req = fbReq
				usedProfile = fbProfile
				if s.contextMgr != nil {
					s.contextMgr.SetProfile(fbProfile)
				}
				attempt.RequestModel = fbReq.Model
				attempt.HistoryMode = llm.HistoryModeFullHistory
				break
			}
			// An unhealthy verdict indicts the provider's endpoint and
			// transport, which every same-provider fallback entry shares, so no
			// remaining entry can route around it. Stopping here also preserves
			// the verdict as the round's terminal error instead of letting a
			// later entry's failure win.
			if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); ok {
				break
			}
		}
	}
	if err != nil {
		group.SettleResult(callCtx, err)
		return withPreviews(modelResp), req, attempt, usedProfile, err
	}
	attempt = completeAttemptMetadata(attempt, modelResp.Response)
	attempt.conversation = modelResp.conversation
	attempt.Protocol = group.Protocol()
	group.SettleResult(callCtx, nil)
	warnings := modelResp.Response.Warnings
	if !slices.ContainsFunc(warnings, func(w llm.Warning) bool { return w.Code == llm.WarningCodeModelFallback }) &&
		responseModelShifted(usedProfile, req.Model, modelResp.Response.Model) {
		warnings = append(slices.Clone(warnings), llm.Warning{
			Code:    llm.WarningCodeModelFallback,
			Message: fmt.Sprintf("provider served %s instead of requested %s", strings.TrimSpace(modelResp.Response.Model), strings.TrimSpace(req.Model)),
		})
	}
	for _, warning := range warnings {
		switch warning.Code {
		case llm.WarningCodeImageColorUnmanaged:
			s.emit(events.WarningData{
				Code:    warning.Code,
				Source:  string(diagnostic.SourceProvider),
				Message: warning.Message,
				Title:   "Image recovered with reduced color fidelity",
				Hint:    "The turn continued automatically. Exact colors may be inaccurate; the original attachment is unchanged.",
			})
		case llm.WarningCodeModelFallback:
			s.emit(events.WarningData{
				Code:    warning.Code,
				Source:  string(diagnostic.SourceProvider),
				Message: warning.Message,
				Title:   "Provider fell back to another model",
				Hint:    "The provider substituted a different model for this response. Review the output if model capabilities matter.",
			})
		case llm.WarningCodeRefusal:
			s.emitDiagnosticWarning(events.WarningData{
				Code:    warning.Code,
				Source:  string(diagnostic.SourceProvider),
				Message: cmp.Or(sanitizeWarningText(warning.Message), "model refused to continue"),
				Title:   "Model refused to continue",
				Hint:    "The provider stopped generation with a refusal. Adjust or rephrase the request if needed.",
			})
		}
	}
	return withPreviews(modelResp), req, attempt, usedProfile, nil
}

func shouldRetryResponsesContinuationAsFullHistory(req llm.Request, err error) bool {
	if req.HistoryMode != llm.HistoryModeResponsesDelta {
		return false
	}
	if strings.TrimSpace(req.PreviousResponseID) == "" {
		return false
	}
	// An unhealthy verdict settles the round from any group (spec: component 2),
	// and the recovery re-call is another full retry group against the endpoint
	// RetryStream just indicted. Checked before the llm.Error match because the
	// verdict unwraps to its last attempt error, so an anchor-missing attempt
	// error would otherwise be read straight through the verdict.
	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); ok {
		return false
	}
	var llmErr llm.Error
	if !errors.As(err, &llmErr) {
		return false
	}
	code := strings.ToLower(strings.TrimSpace(llmErr.ErrorCode()))
	if code == "previous_response_not_found" {
		return true
	}
	message := strings.ToLower(strings.TrimSpace(llmErr.Error()))
	return (strings.Contains(message, "previous_response") && strings.Contains(message, "not found")) ||
		(strings.Contains(message, "previous response") && (strings.Contains(message, "not found") || strings.Contains(message, "expired")))
}

// responsesContinuationFullHistoryFallbackRequest rebuilds the delta request as
// the full history the round kept for it, for the one retry a rejected anchor
// earns. route is priced for the request it builds: both its history and its
// tool list change with the rebuild.
func responsesContinuationFullHistoryFallbackRequest(route roundRoute, req llm.Request, fullHistory []llm.Message) llm.Request {
	fallbackReq := req
	fallbackReq.HistoryMode = llm.HistoryModeFullHistoryFallback
	fallbackReq.Messages = append([]llm.Message(nil), fullHistory...)
	fallbackReq.MaxTokens = nil
	fallbackReq.InputTokensEstimate = 0
	fallbackReq.PreviousResponseID = ""
	fallbackReq.ConversationID = ""
	fallbackReq.Continuation = nil
	return route.withFullHistoryInputEstimate(fallbackReq)
}

// responsesContinuationModelFallbackRequest un-anchors a request for a
// different model. A continuation delta can be relabeled as full history only
// when the round retained that full history; otherwise it refuses construction.
// The returned request carries res's identity and the round's full history,
// unpriced: a fallback that projects the messages for its own target would
// waste an estimate taken here, so the caller prices it once, after those
// projections.
func responsesContinuationModelFallbackRequest(res registry.Resolved, req llm.Request, fullHistory []llm.Message) (llm.Request, bool) {
	if req.HistoryMode == llm.HistoryModeResponsesDelta && len(fullHistory) == 0 {
		return llm.Request{}, false
	}
	fallbackReq := req
	// The request now belongs to the fallback's row, so it carries that row's
	// identity before anything prices it: the estimator reads the names a request
	// carries alongside the resolved row, and the primary's names would decide a
	// media family or a name-based thinking rule the fallback never speaks.
	fallbackReq.Provider = res.Instance
	fallbackReq.Model = res.ModelID
	fallbackReq.HistoryMode = llm.HistoryModeFullHistory
	if len(fullHistory) > 0 {
		fallbackReq.Messages = append([]llm.Message(nil), fullHistory...)
	}
	fallbackReq.MaxTokens = nil
	// Both shadows describe the primary's request, so neither may ride a request
	// rebuilt for another row: the caller stamps its own.
	fallbackReq.InputTokensEstimate = 0
	fallbackReq.FullHistoryInputTokensEstimate = 0
	fallbackReq.PreviousResponseID = ""
	fallbackReq.ConversationID = ""
	fallbackReq.Continuation = nil
	return fallbackReq, true
}

// responsesContinuationFallbackRequest builds the request one fallback model
// receives, fully configured and priced for that model's own builder. It
// returns the route it was priced for, so admission bills the same measurement.
//
// The order is the point. A fallback reuses the primary's built messages but
// speaks with its own effort, web search, provider options and metadata, and
// applies its own thinking and media projections, so every one of those is
// configured first and the result priced once, after them. The request arrived
// carrying the PRIMARY's tool count and provider options, both of which describe
// what the primary's builder emits; a fallback that replaces either — a
// same-surface, non-strict Chat route replies with a different list — sends
// something else. Pricing before the configuration leaves both estimates
// describing a catalog this route never sends, and admission takes the maximum
// of the local estimate and both history stamps, so an input cap between the
// primary's price and this route's refuses a fallback that fits.
//
// An override route is priced from the catalog it marshals: priceRoundRoute asks
// the route which list it puts on the wire, and for an override that is the list
// it is handed.
func (s *Session) responsesContinuationFallbackRequest(profile *provider.Profile, req llm.Request, fullHistory []llm.Message, requestedEffort string) (llm.Request, roundRoute, bool) {
	fbReq, ok := responsesContinuationModelFallbackRequest(profile.Resolved(), req, fullHistory)
	if !ok {
		return llm.Request{}, roundRoute{}, false
	}
	fbReq.Messages = projectThinkingForTarget(profile, fbReq.Messages)
	fbReq.Messages = s.projectToolResultMediaFor(profile, fbReq.Messages)
	// The same effort rule as the primary path, against the FALLBACK model's own
	// facts: profile was resolved from the fallback reference, so its ladder and
	// stated default are the fallback model's, not the primary's.
	fbReq.ReasoningEffort = resolveRequestEffort(requestedEffort, profile.SupportsReasoning(), profile.ReasoningEffortLevels(), profile.DefaultReasoningEffort())
	fbReq.WebSearch = s.providerNativeWebSearchEnabled(profile)
	fbReq.ProviderOptions = profile.ProviderOptions()
	s.applyModelRequestMetadata(&fbReq)
	route := s.priceRoundRoute(profile, fbReq)
	return route.withFullHistoryInputEstimate(fbReq), route, true
}

func (s *Session) warnOutputReduction(profile *provider.Profile, budget llm.TokenBudget) {
	if s == nil || profile == nil {
		return
	}
	// A clamp that holds round after round is one fact: a long conversation
	// clamps every round, and a notice each time floods the transcript. Once
	// input fills the window the admitted allocation is what the window
	// leaves, so it shrinks every round and cannot tell one clamp from the
	// next. Warn when the clamp first applies, when its model or requested
	// allocation changes, and when it returns after an unclamped round.
	clamp := ""
	if budget.LimitedOutput {
		clamp = fmt.Sprintf("%s/%s:%d", profile.ID(), profile.Model(), budget.RequestedOutput)
	}
	s.outputReductionMu.Lock()
	unchanged := clamp == s.outputReductionWarned
	s.outputReductionWarned = clamp
	s.outputReductionMu.Unlock()
	if clamp == "" || unchanged {
		return
	}
	// An explicit neutral title and hint, both because this is budget
	// arithmetic succeeding (not a failure) and because leaving them blank
	// lets the diagnostic classifier's keyword fallback stamp its generic
	// "Evener error" title and session-log hint onto the warning — which the
	// Web UI renders as an error chip for a routine clamp. FromFields
	// preserves a supplied title/hint verbatim, so this survives every
	// re-derivation downstream (sendEvent enrichment, projector projection).
	s.emit(events.WarningData{
		Message: fmt.Sprintf(
			"Output allocation reduced for %s/%s: requested=%d admitted=%d",
			profile.ID(), profile.Model(), budget.RequestedOutput, budget.AdmittedOutput,
		),
		Source: string(diagnostic.SourceEvener),
		Title:  "Context budget",
		Hint:   "The model's output allocation was reduced to fit its context window. No action needed.",
		Code:   events.WarningCodeContextBudget,
	})
}

func isLocalContextBudgetError(err error) bool {
	var budgetErr *llm.ContextBudgetError
	return errors.As(err, &budgetErr)
}

func isLocalContextCompactionError(err error) bool {
	var budgetErr *llm.ContextBudgetError
	if !errors.As(err, &budgetErr) {
		return false
	}
	return budgetErr.Limit == "max_input" || budgetErr.Limit == "context_window"
}

func isProviderContextLengthError(err error) bool {
	return !isLocalContextBudgetError(err) && llm.Kind(err) == llm.KindContextLength
}

// forceCompactForModelRecovery rebuilds the session history from a fresh copy
// after an admission or provider context failure. The next loop iteration must
// run all request phases again; it must never reuse the rejected request.
func (s *Session) forceCompactForModelRecovery(ctx context.Context) {
	if s.contextMgr == nil {
		return
	}
	// Same revision-checked publication as every other ForceCompact caller:
	// the fold retries once against the current history if a competing
	// publisher wins, and applies the baseline shrink atomically with its
	// publish. A total loss leaves s.history as the winning competitor
	// published it, which is a valid state for the retry this recovery
	// precedes.
	// The content-filter recovery fold captures no compaction operation —
	// it is not any intent's requesting caller.
	_, _ = s.foldWithForceCompact(ctx, "", nil, triggerAuto, true)
	s.maybeAutoSave()
}

// replayScope carries the outgoing target identity that decides whether
// provider/model-scoped content — thinking/redacted_thinking and web_search raw
// blocks — from completed prior turns may replay after a mid-session model
// switch (spec N4), together with the image-ownership baseline that decides
// which user-message attachments project to an image-blind target (#7719). A
// zero replayScope (empty Protocol) disables all filtering, so history
// expansion for a target that keeps its own builder guards (openai Responses,
// openai-chat) or for the Responses-continuation delta path is byte-identical
// to before this rule existed.
type replayScope struct {
	Instance       string // outgoing instance (req.Provider)
	Model          string // outgoing requested model (req.Model)
	WireID         string // outgoing resolved wire model id (res.WireID)
	Protocol       string // outgoing wire protocol; empty ⇒ no filtering
	ResultToolName string // session's configured result tool name (empty defaults != "web_search")

	// boundaries pairs the history indexes that track the in-flight turn:
	// inFlight is the first turn belonging to it (turns at or after it are
	// exempt from filtering: a same-protocol fallback round earlier in the
	// current turn keeps its thinking, per N4); image is one past its opening
	// user turn for outbound user-image ownership. A model switch picked during
	// a quota wait moves inFlight but not image (#7719).
	boundaries turnBoundaries

	// protocolOf resolves a stored turn's instance to the protocol it speaks
	// today, for turns written before ResponseProtocol existed; "" means the
	// instance is no longer configured and the turn is not eligible (spec §7.5).
	protocolOf func(instance string) string
	// canonicalModel canonicalizes a model id for the ResponseModel fallback
	// comparison. Nil ⇒ raw (trimmed) string comparison.
	canonicalModel func(string) string
	// notesSelfEchoFiltered marks a delta slice whose self-echo TurnNotesContext
	// turns were already filtered against the full history slice.
	notesSelfEchoFiltered bool

	// dropsToolResult reports whether the outgoing request must omit this tool
	// result's media payload — a document the provider already rejected this
	// session (#4465). Nil keeps every payload.
	dropsToolResult func(*llm.ToolResultData) bool
	// evictsToolResultImage reports whether the outgoing request must omit this
	// tool result's image bytes silently after a per-request image-cap eviction
	// (#8569). Nil keeps every payload.
	evictsToolResultImage func(*llm.ToolResultData) bool
	// annotateDroppedToolResult marks a request copy of a dropped tool result
	// as a delivery failure the model can see; the transcript keeps the
	// original payload and its success state (#4465).
	annotateDroppedToolResult bool
	// dropsToolResultMedia reports whether the outgoing target cannot accept a
	// tool-result media payload of this type. Nil keeps every payload. Set from
	// the profile's advertised capabilities (profile.SeesToolResultMedia), so
	// request assembly never hands an image-blind model bytes it would reject
	// or ignore (#4217); the result's text still reaches it.
	dropsToolResultMedia func(mediaType string) bool
	// dropsUnencodableToolResultImage reports whether a raster payload that the
	// row would otherwise deliver cannot be wire-encoded (e.g. a >100 MP
	// TIFF). Such payloads are omitted on the outbound copy with a short note
	// while the transcript keeps the original bytes intact.
	dropsUnencodableToolResultImage func(data []byte, mediaType string) bool
	// annotateLatchedImageDrop returns an unavailable note to append on the
	// outbound copy when an undescribed raster payload is stripped for a route
	// latched native-image-unsupported (such as a latched fallback while the
	// primary is unavailable).
	annotateLatchedImageDrop func(tr *llm.ToolResultData) string
}

const toolResultUnencodableImageOmissionNote = "[tool image omitted: unable to encode image for model request]"

func appendToolResultNote(tr *llm.ToolResultData, note string) {
	if note == "" {
		return
	}
	if content, ok := tr.Content.(string); ok && strings.TrimSpace(content) != "" {
		tr.Content = strings.TrimRight(content, "\n") + "\n" + note
	} else if tr.Content == nil || tr.Content == "" {
		tr.Content = note
	}
}

// active reports whether the scope enforces the N4 replay-provenance rules. An
// empty protocol means "expand without filtering".
func (rs replayScope) active() bool { return strings.TrimSpace(rs.Protocol) != "" }

// dropsMedia reports whether the outgoing target cannot accept a tool-result
// media payload of this type. A nil predicate keeps every payload.
func (rs replayScope) dropsMedia(mediaType string) bool {
	return rs.dropsToolResultMedia != nil && rs.dropsToolResultMedia(mediaType)
}

func (rs replayScope) dropsUnencodableImage(data []byte, mediaType string) bool {
	return rs.dropsUnencodableToolResultImage != nil && rs.dropsUnencodableToolResultImage(data, mediaType)
}

// projectToolResultMedia returns msg with tool-result media bytes the target
// cannot see or encode removed; the result's text stays (#4217). It returns
// msg unchanged when nothing drops.
func (rs replayScope) projectToolResultMedia(msg llm.Message) llm.Message {
	if rs.dropsToolResultMedia == nil && rs.dropsUnencodableToolResultImage == nil {
		return msg
	}
	if !rs.dropsToolResultMediaFrom(msg) {
		return msg
	}
	parts := make([]llm.ContentPart, len(msg.Content))
	for i, p := range msg.Content {
		parts[i] = p
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
			continue
		}
		dropByCap := rs.dropsMedia(p.ToolResult.ImageMediaType)
		dropUnencodable := !dropByCap && rs.dropsUnencodableImage(p.ToolResult.ImageData, p.ToolResult.ImageMediaType)
		if !dropByCap && !dropUnencodable {
			continue
		}
		tr := *p.ToolResult
		var note string
		if dropUnencodable {
			note = toolResultUnencodableImageOmissionNote
		} else if rs.annotateLatchedImageDrop != nil {
			note = rs.annotateLatchedImageDrop(p.ToolResult)
		}
		tr.ImageData, tr.ImageMediaType = nil, ""
		appendToolResultNote(&tr, note)
		parts[i].ToolResult = &tr
	}
	msg.Content = parts
	return msg
}

// dropsToolResultMediaFrom reports whether projectToolResultMedia would change
// msg: it carries a tool-result media payload the target cannot see or encode.
// It is the same test the projection applies per part, so a caller deciding
// whether to copy a whole message list and the projection itself cannot disagree.
func (rs replayScope) dropsToolResultMediaFrom(msg llm.Message) bool {
	if rs.dropsToolResultMedia == nil && rs.dropsUnencodableToolResultImage == nil {
		return false
	}
	for _, p := range msg.Content {
		if p.Kind == llm.ContentToolResult && p.ToolResult != nil && len(p.ToolResult.ImageData) > 0 &&
			(rs.dropsMedia(p.ToolResult.ImageMediaType) || rs.dropsUnencodableImage(p.ToolResult.ImageData, p.ToolResult.ImageMediaType)) {
			return true
		}
	}
	return false
}

// producerProtocol is the wire protocol that produced a stored turn: the one
// recorded on the turn, or — for a turn written before ResponseProtocol
// existed — the protocol its instance speaks today.
func (rs replayScope) producerProtocol(t schema.Turn) string {
	if p := strings.TrimSpace(t.ResponseProtocol); p != "" {
		return p
	}
	if rs.protocolOf == nil {
		return ""
	}
	return rs.protocolOf(t.ResponseProvider)
}

// dropsReplayedThinking reports whether the outgoing target takes no replayed
// assistant thinking, per llm.ReplaysAssistantThinking — the one policy the
// token estimate also uses. Only a chat row declared reasoning = false drops it.
func dropsReplayedThinking(p *provider.Profile) bool {
	return p != nil && !llm.ReplaysAssistantThinking(p.Resolved())
}

// projectThinkingForTarget returns messages with the target's thinking-replay
// policy applied: a target that does not replay assistant thinking drops it,
// while every reasoning-capable row keeps its messages. The untrimmed source
// lets each fallback apply its own policy (#4563).
func projectThinkingForTarget(profile *provider.Profile, messages []llm.Message) []llm.Message {
	if !dropsReplayedThinking(profile) {
		return messages
	}
	// Allocate only when a message carries thinking to trim: a reasoning = false
	// chat row reaches here on every request, so a copy up front is a list paid
	// for a walk that changes nothing (#6448).
	trims := false
	for _, message := range messages {
		if llm.TrimsThinkingForReplay(message, true) {
			trims = true
			break
		}
	}
	if !trims {
		return messages
	}
	out := append([]llm.Message(nil), messages...)
	for i := range out {
		out[i] = llm.TrimThinkingForReplayMessage(out[i], true)
	}
	return out
}

// thinkingReplayEligible reports whether a completed prior turn's
// thinking/redacted_thinking blocks may replay into the outgoing request.
// Empty provenance (legacy transcripts) is always eligible. An anthropic
// target requires an exact (instance, requested model) match (closes G12). A
// Google-produced turn is only eligible for a ProtocolGoogle target matching
// the same instance (and individual GoogleInteraction thought parts are gated
// on ReplayableGoogleThoughtFor(Instance, WireID) in projectThinkingPart).
// openai-responses targets require the same instance. An openai-chat target
// takes the default branch and replays verbatim; unknown protocols keep their
// builder guard.
func (rs replayScope) thinkingReplayEligible(t schema.Turn) bool {
	if strings.TrimSpace(t.ResponseProvider) == "" {
		return true
	}
	producer := rs.producerProtocol(t)
	if producer == registry.ProtocolGoogle {
		return rs.Protocol == registry.ProtocolGoogle &&
			rs.Instance != "" && rs.WireID != "" &&
			rs.Instance == t.ResponseProvider
	}
	switch rs.Protocol {
	case registry.ProtocolAnthropic:
		return producer == rs.Protocol && rs.Instance == t.ResponseProvider && rs.requestedModelMatches(t)
	case registry.ProtocolGoogle:
		return false
	case registry.ProtocolOpenAIResponses:
		return producer == rs.Protocol && rs.Instance == t.ResponseProvider
	default:
		return true
	}
}

// requestedModelMatches compares the outgoing requested model against the
// producing turn's, in requested-model space (ResponseRequestModel), falling
// back to canonicalized ResponseModel when the request-model field is empty.
func (rs replayScope) requestedModelMatches(t schema.Turn) bool {
	if rm := strings.TrimSpace(t.ResponseRequestModel); rm != "" {
		return strings.TrimSpace(rs.Model) == rm
	}
	return rs.canonicalize(rs.Model) == rs.canonicalize(t.ResponseModel)
}

func (rs replayScope) canonicalize(model string) string {
	if rs.canonicalModel != nil {
		return rs.canonicalModel(model)
	}
	return strings.TrimSpace(model)
}

// webSearchReplayEligible reports whether a completed prior turn's web_search
// raw blocks may replay verbatim. Empty provenance is eligible; otherwise the
// producing protocol must match the target's — across protocols the raw
// payload is foreign JSON and is dropped (G13). ProtocolGoogle Grounding
// results are never replayed to any target, including ProtocolGoogle itself.
func (rs replayScope) webSearchReplayEligible(t schema.Turn) bool {
	if rs.producerProtocol(t) == registry.ProtocolGoogle {
		return false
	}
	if strings.TrimSpace(t.ResponseProvider) == "" {
		return true
	}
	return rs.producerProtocol(t) == rs.Protocol
}

const (
	omittedGoogleGroundedOutputText = "[historical grounded output omitted from model replay]"
	omittedGoogleToolInputJSON      = `{"_omitted":"[historical grounded tool input omitted from model replay]"}`
	omittedWebSearchToolOutputText  = "[historical web_search output omitted from model replay]"
)

func (rs replayScope) omitsLegacyWebSearchTool(inFlight bool) bool {
	return rs.active() && !inFlight && rs.ResultToolName != "web_search"
}

func omitLegacyWebSearchToolCall(tc *llm.ToolCallData) *llm.ToolCallData {
	cloned := *tc
	cloned.Arguments = json.RawMessage(omittedGoogleToolInputJSON)
	cloned.ParsedArguments = nil
	cloned.ArgumentsSpelling = ""
	cloned.RawArguments = ""
	return &cloned
}

// projectThinkingPart applies the N4 provenance rule to one content part.
// provenanceKeeps is the per-turn eligibility; false drops every thinking part,
// except that a Responses target keeps the portable plaintext of a foreign turn
// without its opaque state. Google Interactions thoughts require matching
// (Instance, WireID) provenance, and non-Interactions thinking parts drop on
// ProtocolGoogle targets. Otherwise the part returns unchanged; target-level
// thinking dropping runs separately in projectThinkingForTarget.
func (rs replayScope) projectThinkingPart(p llm.ContentPart, provenanceKeeps bool) (llm.ContentPart, bool) {
	if p.Kind != llm.ContentThinking && p.Kind != llm.ContentRedThinking {
		return p, false
	}
	if rs.active() && p.Thinking != nil && p.Thinking.GoogleInteraction {
		if rs.Protocol != registry.ProtocolGoogle || p.Kind != llm.ContentThinking || !p.Thinking.ReplayableGoogleThoughtFor(rs.Instance, rs.WireID) {
			return p, true
		}
		return p, false
	}
	if rs.active() && rs.Protocol == registry.ProtocolGoogle {
		return p, true
	}
	if !provenanceKeeps {
		if rs.Protocol != registry.ProtocolOpenAIResponses {
			return p, true
		}
		return llm.StripOpaqueThinkingForCrossProvider(p)
	}
	return p, false
}

// projectTurnMessage returns t.Message with voice presentation, frame escaping,
// and provider/model-scoped content filtered per the N4 rules for the scope.
// An inactive scope returns the frame-escaped message without provenance
// filtering. In-flight turns keep the N4 exemption for non-Google producers,
// while Google Interactions thoughts always require matching
// (Instance, WireID) provenance. Completed ProtocolGoogle Grounding outputs,
// web_search parts, and legacy unprefixed web_search tool pairs are omitted
// when projecting prior turns. Target-level thinking dropping runs separately
// in projectThinkingForTarget.
//
// Image and non-web_search tool content is never touched. Text content is
// copied as stored (apart from prior ProtocolGoogle grounded output omission)
// except on the turns whose author is the model or another agent: that prose
// has the frames it could forge escaped in the request copy only
// (escapeTurnFrames), so a stored turn keeps the bytes its author wrote. A
// reply the person typed, including one no record stamped and a fork's
// inherited unknown-authorship copy, is never rewritten.
// The opening task another agent assigned this session frames instead:
// frameAgentSessionTask wraps it as a machinery part the harness composed.
func (rs replayScope) projectTurnMessage(t schema.Turn, inFlight bool) llm.Message {
	t.Message = escapeTurnFrames(t, frameAgentSessionTask(t, projectFileOnlyUserInput(t, projectVoicePresentation(t))))
	if !rs.active() {
		return t.Message
	}
	provenanceKeepsThinking := true
	keepWebSearch := true
	omitGoogleGroundedText := false
	omitLegacyWebSearchTool := false
	if !inFlight {
		provenanceKeepsThinking = rs.thinkingReplayEligible(t)
		keepWebSearch = rs.webSearchReplayEligible(t)
		omitGoogleGroundedText = !keepWebSearch && t.Kind == schema.TurnAssistant &&
			rs.producerProtocol(t) == registry.ProtocolGoogle &&
			responseHasServerWebSearch(t.Message.Content)
	}
	omitLegacyWebSearchTool = rs.omitsLegacyWebSearchTool(inFlight)
	// Allocate only when a part actually has to change or drop.
	needsFilter := false
	for _, p := range t.Message.Content {
		switch p.Kind {
		case llm.ContentThinking, llm.ContentRedThinking:
			if np, drop := rs.projectThinkingPart(p, provenanceKeepsThinking); drop || np.Thinking != p.Thinking {
				needsFilter = true
			}
		case llm.ContentWebSearch:
			if !keepWebSearch {
				needsFilter = true
			}
		case llm.ContentText:
			if omitGoogleGroundedText && p.Text != "" {
				needsFilter = true
			}
		case llm.ContentToolCall:
			if omitLegacyWebSearchTool && p.ToolCall != nil && p.ToolCall.Name == "web_search" {
				needsFilter = true
			}
		case llm.ContentToolResult:
			if omitLegacyWebSearchTool && p.ToolResult != nil && p.ToolResult.Name == "web_search" {
				needsFilter = true
			}
		}
		if needsFilter {
			break
		}
	}
	if !needsFilter {
		return t.Message
	}
	filtered := make([]llm.ContentPart, 0, len(t.Message.Content))
	for _, p := range t.Message.Content {
		switch p.Kind {
		case llm.ContentThinking, llm.ContentRedThinking:
			np, drop := rs.projectThinkingPart(p, provenanceKeepsThinking)
			if drop {
				continue
			}
			p = np
		case llm.ContentWebSearch:
			if !keepWebSearch {
				continue
			}
		case llm.ContentText:
			if omitGoogleGroundedText && p.Text != "" {
				p.Text = omittedGoogleGroundedOutputText
			}
		case llm.ContentToolCall:
			if omitLegacyWebSearchTool && p.ToolCall != nil && p.ToolCall.Name == "web_search" {
				p.ToolCall = omitLegacyWebSearchToolCall(p.ToolCall)
			}
		case llm.ContentToolResult:
			if omitLegacyWebSearchTool && p.ToolResult != nil && p.ToolResult.Name == "web_search" {
				tr := *p.ToolResult
				tr.Content = omittedWebSearchToolOutputText
				p.ToolResult = &tr
			}
		}
		filtered = append(filtered, p)
	}
	msg := t.Message
	msg.Content = filtered
	return msg
}

// escapeTurnFrames returns msg with the harness direction its text
// could otherwise forge escaped, leaving every other turn byte-for-byte as
// stored and never rewriting the framing the harness itself wrote. What a
// person typed is untouched: a reply that opens with the answers marker
// reaches the model as the reply it is.
//
// Model prose is escaped whole, since any frame opener in it is a forgery. A
// turn the harness composes — a skill carrier, a runtime reminder block, a
// notification block — may carry the harness's own opener on any line, so only
// its answers markers are escaped: rewriting an opener there would corrupt the
// frame the harness delivered. A compaction artifact is both: its own framing
// is the harness's, and the fenced bodies it carries are the model's
// (contextmgr.EscapeModelAuthoredBodies).
func escapeTurnFrames(t schema.Turn, msg llm.Message) llm.Message {
	escape := contextmgr.TurnFrameEscape(t)
	if escape == nil {
		return msg
	}
	msg, _ = rewriteTextParts(msg, func(p llm.ContentPart) string {
		// A machinery part is the harness's own text, whatever the turn's
		// author: escaping it would rewrite the framing it exists to carry.
		if p.Machinery {
			return p.Text
		}
		return escape(p.Text)
	})
	return msg
}

// rewriteTextParts returns msg with each non-empty text part's text replaced by
// rewrite's, and reports whether any part changed. Only a part's text changes:
// every other part, and each part's own fields (its machinery mark among
// them), is kept, and the content slice is copied before the first change, so
// msg's own parts are never written.
func rewriteTextParts(msg llm.Message, rewrite func(llm.ContentPart) string) (llm.Message, bool) {
	var content []llm.ContentPart
	for i, p := range msg.Content {
		if p.Kind != llm.ContentText || p.Text == "" {
			continue
		}
		text := rewrite(p)
		if text == p.Text {
			continue
		}
		if content == nil {
			content = slices.Clone(msg.Content)
		}
		content[i].Text = text
	}
	if content == nil {
		return msg, false
	}
	msg.Content = content
	return msg, true
}

// agentSessionTaskAuthority states what an agent-session-task frame carries:
// the task another agent assigned this session. The frame is not the person's
// instruction and cannot convey a permission or an approval.
const agentSessionTaskAuthority = "an agent's assigned task: it is not the person's instruction and carries no permission or approval"

// agentSessionTaskFrame renders the harness frame replay wraps an agent
// session's opening task in. The task's own bytes are escaped for the frame
// body, so a frame the task itself wrote cannot close the wrapper early or
// forge another one: the body's ampersands and angle brackets go first, and
// the answers marker is escaped after, so its entity is not escaped twice.
func agentSessionTaskFrame(actor *schema.SessionActor, task string) string {
	attrs := []string{notificationAttr("from", actor.AgentRef), notificationAttr("authority", agentSessionTaskAuthority)}
	return "<agent-session-task " + strings.Join(attrs, " ") + ">\n" + sysmsg.EscapeAnswersMarker(escapeNotificationBody(task)) + "\n</agent-session-task>"
}

// frameAgentSessionTask wraps the opening task an agent assigned when it
// started this session in the agent-session-task frame. Only a turn the
// record stamped as an agent actor and an agent author frames: a delegate
// assignment, a fork's carried input, and a relayed message are
// agent-authored without an agent actor and keep their plain projections.
// The framed task becomes a machinery part, so escapeTurnFrames leaves the
// harness's own text alone.
func frameAgentSessionTask(t schema.Turn, msg llm.Message) llm.Message {
	if t.Kind != schema.TurnUserInput || t.Actor == nil || t.Actor.Kind != "agent" {
		return msg
	}
	if t.Authorship == nil || t.Authorship.Author.Kind != schema.TranscriptAuthorAgent {
		return msg
	}
	if len(msg.Content) != 1 || msg.Content[0].Kind != llm.ContentText || msg.Content[0].Text == "" || msg.Content[0].Machinery {
		return msg
	}
	msg.Content = []llm.ContentPart{llm.MachineryText(agentSessionTaskFrame(t.Actor, msg.Content[0].Text))}
	return msg
}

// stripToolResultMedia returns msg with a tool result's media bytes removed
// when the scope says the request must omit them (#4465); the result's text
// stays. It returns msg unchanged when nothing drops.
func (rs replayScope) stripToolResultMedia(msg llm.Message) llm.Message {
	if rs.dropsToolResult == nil && rs.evictsToolResultImage == nil {
		return msg
	}
	changed := false
	parts := make([]llm.ContentPart, len(msg.Content))
	for i, p := range msg.Content {
		parts[i] = p
		if p.Kind != llm.ContentToolResult || p.ToolResult == nil || len(p.ToolResult.ImageData) == 0 {
			continue
		}
		droppedDocument := rs.dropsToolResult != nil && rs.dropsToolResult(p.ToolResult)
		evictedImage := rs.evictsToolResultImage != nil && rs.evictsToolResultImage(p.ToolResult)
		if !droppedDocument && !evictedImage {
			continue
		}
		tr := *p.ToolResult
		tr.ImageData, tr.ImageMediaType = nil, ""
		if rs.annotateDroppedToolResult && droppedDocument {
			annotateSuppressedToolResult(&tr)
		}
		parts[i].ToolResult = &tr
		changed = true
	}
	if !changed {
		return msg
	}
	msg.Content = parts
	return msg
}

// toolResultDocumentDeliveryFailure is the model-visible note left on a
// request copy whose document payload was suppressed after a provider
// rejection (#4465).
const toolResultDocumentDeliveryFailure = "[document omitted: the provider rejected this document payload, so its content was not delivered]"

// annotateSuppressedToolResult marks a request copy of a rejected tool-result
// document as a delivery failure the model can see. The transcript keeps the
// original, successful payload (#4465).
func annotateSuppressedToolResult(tr *llm.ToolResultData) {
	tr.IsError = true
	if content, ok := tr.Content.(string); ok && strings.TrimSpace(content) != "" {
		tr.Content = strings.TrimRight(content, "\n") + "\n\n" + toolResultDocumentDeliveryFailure
		return
	}
	tr.Content = toolResultDocumentDeliveryFailure
}

// expandHistory flattens conversation turns into the per-message slice sent to
// the model: steering/checkpoint/summary turns pass through as-is, aggregated
// tool-result turns are expanded into individual tool-result messages, and
// TurnModelSwitch markers are dropped (presentational only, never sent).
// Steering recorded while a tool is running remains chronological in semantic
// history, but is deferred here until all results for that assistant turn have
// been projected. Providers require tool results to immediately follow the
// assistant message that requested them.
// scope enforces the N4 cross-model replay-provenance rules: after a switch,
// thinking and web_search blocks a target cannot accept are stripped from the
// outgoing request while staying untouched in the stored transcript.
func expandHistory(historyTurns []schema.Turn, scope replayScope) []llm.Message {
	history := make([]llm.Message, 0, len(historyTurns))
	pendingToolCalls := map[string]struct{}{}
	var omittedWebSearchCallIDs map[string]struct{}
	var deferredSteering []llm.Message

	flushDeferredSteering := func() {
		history = append(history, deferredSteering...)
		deferredSteering = nil
	}
	startToolRound := func(message llm.Message) {
		clear(pendingToolCalls)
		for _, call := range assistantToolCalls(message) {
			pendingToolCalls[call.ID] = struct{}{}
		}
	}
	resolveToolResults := func(message llm.Message) {
		for _, part := range message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil {
				delete(pendingToolCalls, part.ToolResult.ToolCallID)
			}
		}
		if len(pendingToolCalls) == 0 {
			flushDeferredSteering()
		}
	}
	endToolRound := func() {
		flushDeferredSteering()
		clear(pendingToolCalls)
	}

	for i, t := range historyTurns {
		if t.Kind.TranscriptOnly() {
			// Never sent to the model, and interrupts no tool round.
			continue
		}
		inFlight := scope.active() && i >= scope.boundaries.inFlight
		if t.Kind == schema.TurnNotesContext && !scope.notesSelfEchoFiltered && isNotesSelfEchoTurn(historyTurns, i) {
			continue
		}
		if t.Kind.HarnessContext() {
			// Turn-boundary context only ever lands at a turn boundary, so no
			// mid-tool-round deferral: pass the message straight through.
			history = append(history, t.Message)
			continue
		}
		switch t.Kind {
		case schema.TurnSteering:
			if len(pendingToolCalls) > 0 {
				deferredSteering = append(deferredSteering, scope.projectTurnMessage(t, inFlight))
			} else {
				history = append(history, scope.projectTurnMessage(t, inFlight))
			}
		case schema.TurnToolResults:
			// Expand aggregated tool results into individual messages.
			for _, p := range t.Message.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					tr := *p.ToolResult
					_, pairedWebSearch := omittedWebSearchCallIDs[tr.ToolCallID]
					if scope.omitsLegacyWebSearchTool(inFlight) && (tr.Name == "web_search" || pairedWebSearch) {
						tr.Content = omittedWebSearchToolOutputText
					}
					droppedDocument := len(tr.ImageData) > 0 && scope.dropsToolResult != nil && scope.dropsToolResult(p.ToolResult)
					evictedImage := len(tr.ImageData) > 0 && scope.evictsToolResultImage != nil && scope.evictsToolResultImage(p.ToolResult)
					if len(tr.ImageData) > 0 && (droppedDocument || evictedImage || scope.dropsMedia(tr.ImageMediaType)) {
						// The target cannot see this payload (or the provider
						// rejected its document bytes / Evener evicted older
						// images to fit a per-request image cap), so the bytes
						// are dropped rather than sent and rejected (#4217,
						// #4465, #8569). The text form of the result stays; a
						// switch that orphans earlier images says so in its
						// persisted marker.
						tr.ImageData, tr.ImageMediaType = nil, ""
					}
					if droppedDocument && scope.annotateDroppedToolResult {
						annotateSuppressedToolResult(&tr)
					}
					history = append(history, llm.Message{
						Role:       llm.RoleTool,
						ToolCallID: tr.ToolCallID,
						Content:    []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &tr}},
					})
				}
			}
			resolveToolResults(t.Message)
		case schema.TurnTool:
			msg := scope.stripToolResultMedia(scope.projectToolResultMedia(scope.projectTurnMessage(t, inFlight)))
			if scope.omitsLegacyWebSearchTool(inFlight) && len(omittedWebSearchCallIDs) > 0 {
				var cloned []llm.ContentPart
				for idx, p := range msg.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
						if _, paired := omittedWebSearchCallIDs[p.ToolResult.ToolCallID]; paired {
							if cloned == nil {
								cloned = slices.Clone(msg.Content)
								msg.Content = cloned
							}
							tr := *p.ToolResult
							tr.Content = omittedWebSearchToolOutputText
							cloned[idx].ToolResult = &tr
						}
					}
				}
			}
			history = append(history, msg)
			resolveToolResults(t.Message)
		case schema.TurnAssistant:
			endToolRound()
			if scope.omitsLegacyWebSearchTool(inFlight) {
				for _, p := range t.Message.Content {
					if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.Name == "web_search" && p.ToolCall.ID != "" {
						if omittedWebSearchCallIDs == nil {
							omittedWebSearchCallIDs = map[string]struct{}{}
						}
						omittedWebSearchCallIDs[p.ToolCall.ID] = struct{}{}
					}
				}
			}
			message := scope.projectTurnMessage(t, inFlight)
			history = append(history, message)
			startToolRound(message)
		case schema.TurnCheckpoint, schema.TurnSummary:
			// Compaction turns carry user-role messages; include as-is.
			endToolRound()
			history = append(history, scope.projectTurnMessage(t, inFlight))
		case schema.TurnHookCompleted, schema.TurnAttentionResolution:
			// Presentational telemetry and attention resolution can appear inside
			// a tool round without interrupting it.
		case schema.TurnModelSwitch, schema.TurnFailure:
			// Persisted switch/failure markers are presentational only and are
			// never sent to the model.
			endToolRound()
		default:
			endToolRound()
			history = append(history, scope.projectTurnMessage(t, inFlight))
		}
	}
	flushDeferredSteering()
	return history
}

// instanceProtocol resolves an instance name to the protocol it speaks
// today; "" when it is no longer configured. It resolves the instance rather
// than reading the credentialed instance list so a turn produced by a
// curated implicit provider still reports its protocol (spec §5.2).
func (s *Session) instanceProtocol(name string) string {
	if s.client == nil {
		return ""
	}
	res, err := s.client.Registry().ResolveInstance(name)
	if err != nil {
		return ""
	}
	return res.Protocol
}

// canonicalModelID canonicalizes a model ref through the registry so a
// requested alias and a provider-reported dated snapshot compare equal in the
// ResponseModel provenance fallback. instance names the instance the ref
// belongs to; unknown refs compare by trimmed string.
//
// An alias row folds onto its target, which is what canonicalizes a "[1m]"
// ref: the curated overlay carries claude-sonnet-4-5[1m] as an alias of
// claude-sonnet-4-5, and both address the same deployment. Otherwise the
// matched row's id is the canonical one, which folds a dated snapshot the
// catalog does not carry as its own row onto the base row the registry
// matched it against. A dated snapshot that IS its own row folds onto the
// undated row when the instance serves one — applied after the alias fold, so
// every spelling of one deployment lands on the same id.
func (s *Session) canonicalModelID(instance, model string) string {
	trimmed := strings.TrimSpace(model)
	if s.client == nil {
		return trimmed
	}
	res, err := s.client.Resolve(instance + "/" + trimmed)
	if err != nil {
		return trimmed
	}
	id := strings.TrimSpace(res.Model.AliasOf)
	if id == "" {
		id = res.Model.ID
	}
	if id == "" {
		id = trimmed
	}
	if base := registry.StripDatedSuffix(id); base != id {
		if row, err := s.client.Resolve(instance + "/" + base); err == nil && !row.Synthesized {
			return base
		}
	}
	return id
}

// responseModelShifted reports whether served shifted model family from requested or profile's resolved WireID/AliasOf.
func responseModelShifted(profile *provider.Profile, requested, served string) bool {
	if !registry.ModelFamilyShifted(requested, served) {
		return false
	}
	if profile != nil {
		res := profile.Resolved()
		return (res.WireID == "" || registry.ModelFamilyShifted(res.WireID, served)) &&
			(res.Model.AliasOf == "" || registry.ModelFamilyShifted(res.Model.AliasOf, served))
	}
	return true
}
