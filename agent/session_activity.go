package agent

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"sync"
	"sync/atomic"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/attachments"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
)

const (
	sessionActivityCacheRoots = 32
	activityMaxLabelRunes     = activitybound.MaxLabelRunes
	activityMaxProseRunes     = activitybound.MaxDelegateProseRunes

	historicalJobFoldCacheEntries      = 256
	historicalDelegateFoldCacheEntries = 64
)

// Shared process-local fold caches and scanner seams used by activity reads,
// status.go, delegate_tree_controller.go, and targeted tests.
var (
	scanJobJournal              = jobstore.ScanEventsFrom
	scanDelegateJournal         = delegatestore.ScanEventsFrom
	historicalJobFoldCache      = jobstore.NewCache(historicalJobFoldCacheEntries)
	historicalDelegateFoldCache = delegatestore.NewFoldCache(historicalDelegateFoldCacheEntries)
	activityUsageCache          = apptranscript.NewTurnCache()
)

func activityTreeCaches() activityquery.TreeCaches {
	return activityquery.TreeCaches{
		Jobs:         historicalJobFoldCache,
		Delegates:    historicalDelegateFoldCache,
		Usage:        activityUsageCache,
		ScanJob:      scanJobJournal,
		ScanDelegate: scanDelegateJournal,
		Attention:    attentionReader,
	}
}

func activityRootIDFromMeta(sessionID string, meta schema.SessionMeta) string {
	return activityquery.RootIDFromMeta(sessionID, meta)
}

func activityLabelFromMeta(sessionID string, meta schema.SessionMeta, metaErr error) string {
	return activityquery.LabelFromMeta(sessionID, meta, metaErr)
}

func boundActivityDelegatePayload(payload json.RawMessage) json.RawMessage {
	return activityquery.BoundDelegatePayload(payload)
}

func activityUsageFromCumulative(usage *schema.CumulativeUsage) *appwire.EvenerUsage {
	return activityquery.UsageFromCumulative(usage)
}

func activityDelegateOutcome(outcome string) string {
	return appwire.DelegateOutcomeRollup(appwire.DelegateOutcome(outcome))
}

type sessionActivityIndex struct {
	activityquery.Index
	scanCalls uint64

	revision atomic.Uint64

	gate       chan struct{}
	key        string
	element    *list.Element
	controller *delegateTreeController
}

var sessionActivityIndexes = struct {
	sync.Mutex
	entries map[string]*sessionActivityIndex
	order   list.List
}{entries: make(map[string]*sessionActivityIndex)}

func acquireSessionActivityIndex(ctx context.Context, key string, controller *delegateTreeController) (*sessionActivityIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sessionActivityIndexes.Lock()
	index := sessionActivityIndexes.entries[key]
	if index == nil || index.controller != controller {
		if index != nil {
			sessionActivityIndexes.order.Remove(index.element)
		}
		index = &sessionActivityIndex{gate: make(chan struct{}, 1), key: key, controller: controller}
		index.Reset()
		index.element = sessionActivityIndexes.order.PushFront(index)
		sessionActivityIndexes.entries[key] = index
	} else {
		sessionActivityIndexes.order.MoveToFront(index.element)
	}
	for len(sessionActivityIndexes.entries) > sessionActivityCacheRoots {
		oldest := sessionActivityIndexes.order.Back()
		cached := oldest.Value.(*sessionActivityIndex)
		delete(sessionActivityIndexes.entries, cached.key)
		sessionActivityIndexes.order.Remove(oldest)
	}
	sessionActivityIndexes.Unlock()
	select {
	case index.gate <- struct{}{}:
		return index, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (index *sessionActivityIndex) release() { <-index.gate }

type sessionActivityRead struct {
	index *sessionActivityIndex
	root  *Session
	deps  activityquery.ReadDeps
}

func (read *sessionActivityRead) runtime(id string) *Session {
	if read.root == nil {
		return nil
	}
	if id == read.deps.RootID {
		return read.root
	}
	controller := read.index.controller
	if controller == nil {
		if read.root.cfg.ExternalChildSession != nil {
			return read.root.cfg.ExternalChildSession(id)
		}
		return nil
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	delegateID := controller.delegateOwnerOfSessionLocked(id)
	if live := controller.live[delegateID]; live != nil {
		return live.runtime
	}
	return nil
}

// SnapshotOwners captures live controller ownership, ancestry, and delegate
// summary facts in one lock acquisition.
func (read *sessionActivityRead) SnapshotOwners(watches bool) activityquery.OwnerSnapshot {
	controller := read.index.controller
	controller.mu.Lock()
	defer controller.mu.Unlock()
	snap := activityquery.OwnerSnapshot{
		AncestryKnown:  read.deps.Context.AncestryKnown,
		Admission:      controller.activityAdmission,
		DelegatesReady: true,
	}
	if !snap.AncestryKnown {
		return snap
	}
	if read.deps.Scope == appwire.SessionActivityScopeSession {
		snap.Owners = map[string]bool{read.deps.Context.SessionID: true}
	} else {
		snap.Owners = activityquery.SubtreeOwners(controller.durable, read.deps.Context.SessionID)
	}
	var summary appwire.SessionActivitySummary
	activityquery.SummarizeDelegates(&summary, controller.durable, controller.activityKeys, snap.Owners)
	snap.Delegates = summary.Delegates
	snap.ActiveDelegatePrefix = summary.ActiveDelegatePrefix
	snap.SourceOwners, snap.NewSources = read.index.SummarySources(read.deps.RootID, controller.durable, func(delegateID string) uint64 {
		return controller.activityAdmissions[delegateID]
	})
	if watches {
		snap.Owners = map[string]bool{read.deps.RootID: true}
		for _, row := range controller.durable {
			if row != nil {
				snap.Owners[row.Descriptor.ChildSessionID] = true
			}
		}
	}
	return snap
}

func (read *sessionActivityRead) LiveJob(owner, jobID, ownerRef string) (appwire.JobActivityJob, bool) {
	if runtime := read.runtime(owner); runtime != nil && runtime.jobManager != nil {
		return runtime.jobManager.observeRunningJob(jobID, ownerRef)
	}
	return appwire.JobActivityJob{}, false
}

func (read *sessionActivityRead) LiveWatch(owner, watchID string) activityquery.LiveWatchObservation {
	runtime := read.runtime(owner)
	if runtime == nil || runtime.jobManager == nil {
		return activityquery.LiveWatchObservation{}
	}
	live, history := runtime.jobManager.observeWatchByID(watchID)
	if live != nil {
		info := watchInfoFromStatus(watchStatusInfo(live))
		return activityquery.LiveWatchObservation{Found: true, Live: &info}
	}
	if history != nil {
		return activityquery.LiveWatchObservation{Found: true, Deliveries: history.Deliveries, EndReason: history.EndReason}
	}
	return activityquery.LiveWatchObservation{}
}

func (read *sessionActivityRead) LiveWatchCount(owner, watchID string) (bool, bool) {
	if runtime := read.runtime(owner); runtime != nil && runtime.jobManager != nil {
		return runtime.jobManager.observeWatchCount(watchID)
	}
	return false, false
}

func formatWatchSnapshot(s *watch.Snapshot) appwire.EvenerWatchInfo {
	return watchInfoFromStatus(watchStatusInfo(s))
}

func watchInfoFromStatus(status WatchStatusInfo) appwire.EvenerWatchInfo {
	target := status.Target
	if target == watch.Caller {
		target = "self"
	}
	result := appwire.EvenerWatchInfo{
		ID:             status.ID,
		Source:         activitybound.Truncate(status.Source, activityMaxLabelRunes),
		Target:         activitybound.Truncate(target, activityMaxLabelRunes),
		SendTo:         activitybound.Truncate(status.SendTo, activityMaxLabelRunes),
		Note:           activitybound.Truncate(status.Note, activityMaxProseRunes),
		OutputMatch:    activitybound.Truncate(status.OutputMatch, activityMaxProseRunes),
		Events:         append([]string(nil), status.Events...),
		WildcardEvents: status.WildcardEvents,
		Deliveries:     status.Deliveries,
		DeliveryTimes:  append([]string(nil), status.DeliveryTimes...),
		CreatedAt:      status.CreatedAt,
		Active:         status.Active,
		EndReason:      activitybound.Truncate(status.EndReason, activityMaxProseRunes),
	}
	for _, cadence := range status.Cadence {
		result.Cadence = append(result.Cadence, appwire.EvenerWatchCadence{
			Kind:              cadence.Kind,
			Seconds:           cadence.Seconds,
			DerivedNextFireAt: cadence.DerivedNextFireAt,
			Every:             cadence.Every,
			Filter:            activitybound.Truncate(cadence.Filter, activityMaxLabelRunes),
		})
	}
	return result
}

func withActivityList[R any](
	ctx context.Context,
	params appwire.SessionActivityListParams,
	open func(context.Context, appwire.SessionActivityReadParams) (*sessionActivityRead, error),
	page func(*sessionActivityRead, context.Context, appwire.SessionActivityListParams) (R, error),
) (R, error) {
	var zero R
	_, scope, limit, err := activityquery.NormalizeParams(params.Ref, params.Scope, params.Limit)
	if err != nil {
		return zero, err
	}
	params.Scope = scope
	params.Limit = limit
	read, err := open(ctx, appwire.SessionActivityReadParams{Ref: params.Ref, Scope: scope})
	if err != nil {
		return zero, err
	}
	defer read.index.release()
	return page(read, ctx, params)
}

func newSessionActivityRead(stateDir, rootID string, scope appwire.SessionActivityScope, index *sessionActivityIndex, root *Session, ctxInfo appwire.SessionActivityContext) *sessionActivityRead {
	read := &sessionActivityRead{index: index, root: root}
	var host activityquery.Host
	if index.controller != nil {
		host = read
	}
	var live activityquery.LiveObserver
	if root != nil {
		live = read
	}
	read.deps = activityquery.ReadDeps{
		StateDir:        stateDir,
		RootID:          rootID,
		Scope:           scope,
		Context:         ctxInfo,
		Index:           &index.Index,
		Revision:        &index.revision,
		Host:            host,
		Live:            live,
		Budget:          activityquery.MaxWorkUnits,
		Bytes:           activityquery.DefaultReadBytes,
		WatchHistoryCap: watchHistoryCap,
		FormatWatch:     formatWatchSnapshot,
		HasLiveTree:     root != nil && root.cfg.ToolsOnly,
		ScanCalls:       &index.scanCalls,
	}
	return read
}

func (s *Session) activityRead(ctx context.Context, params appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
	id, scope, _, err := activityquery.NormalizeParams(params.Ref, params.Scope, 0)
	if err != nil {
		return nil, err
	}
	controller := s.delegateController
	rootID := s.ID()
	root := s
	if controller != nil {
		rootID = controller.rootSessionID
		root = controller.rootRuntime
	} else if s.cfg.ToolsOnly && s.cfg.ToolsOnlyTreeRootID != "" {
		rootID = s.cfg.ToolsOnlyTreeRootID
	}
	acpRootTree := controller == nil && s.cfg.ToolsOnly && !s.cfg.ToolsOnlyChild
	if id != s.ID() && controller == nil && !acpRootTree {
		return nil, appwire.InvalidParams("session is outside the activity controller")
	}
	index, err := acquireSessionActivityIndex(ctx, s.stateDir+"\x00"+rootID, controller)
	if err != nil {
		return nil, err
	}
	ctxInfo := appwire.SessionActivityContext{
		Ref: params.Ref, SessionID: id, RootRef: bucketref.RefFor("", rootID),
		Epoch: index.Epoch, Availability: "live", ReportPreview: true,
	}
	read := newSessionActivityRead(s.stateDir, rootID, scope, index, root, ctxInfo)
	if controller == nil {
		if id == rootID {
			read.deps.Context.AncestryKnown = true
			return read.withBoundedContext()
		}
		rootTitle := activityRootTitle(root, s.stateDir, rootID)
		if _, err := read.deps.AdvanceDelegates(ctx); err != nil {
			index.release()
			return nil, err
		}
		read.deps.Context.AncestryKnown = activityquery.ContextFromDelegates(&read.deps.Context, rootID, index.Delegates, rootTitle)
		if !read.deps.Context.AncestryKnown && index.DelegateComplete {
			index.release()
			return nil, appwire.Unavailable("delegate ancestry unavailable")
		}
		if read.runtime(id) == nil {
			read.deps.Context.Availability = "retained"
		}
		return read.withBoundedContext()
	}
	rootTitle := ""
	if id != rootID {
		rootTitle = activityRootTitle(root, s.stateDir, rootID)
	}
	controller.mu.Lock()
	read.deps.Context.AncestryKnown = activityquery.ContextFromDelegates(&read.deps.Context, rootID, controller.durable, rootTitle)
	live := id == rootID
	if !live {
		if delegateID := read.deps.Context.DelegateID; delegateID != "" {
			live = controller.live[delegateID] != nil && controller.live[delegateID].runtime != nil
		}
	}
	controller.mu.Unlock()
	if !read.deps.Context.AncestryKnown {
		index.release()
		return nil, appwire.InvalidParams("session is outside the activity controller")
	}
	if !live {
		read.deps.Context.Availability = "retained"
	}
	return read.withBoundedContext()
}

func (read *sessionActivityRead) withBoundedContext() (*sessionActivityRead, error) {
	encoded, err := json.Marshal(read.deps.Context)
	if err != nil || len(encoded) > activityquery.EnvelopeLimit {
		read.index.release()
		return nil, appwire.Unavailable("session activity context exceeds response budget")
	}
	return read, nil
}

func retainedActivityRead(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
	id, scope, _, err := activityquery.NormalizeParams(params.Ref, params.Scope, 0)
	if err != nil {
		return nil, err
	}
	if id != sessionID {
		return nil, appwire.InvalidParams("ref does not name the retained session")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, appwire.ResourceNotFound("session activity source missing")
		}
		return nil, activityquery.SourceReadError("session activity metadata unavailable", err)
	}
	rootID := activityRootIDFromMeta(id, meta)
	if schema.ValidateSessionID(rootID) != nil {
		return nil, appwire.Unavailable("invalid retained activity root")
	}
	index, err := acquireSessionActivityIndex(ctx, stateDir+"\x00"+rootID, nil)
	if err != nil {
		return nil, err
	}
	ctxInfo := appwire.SessionActivityContext{
		Ref: params.Ref, SessionID: id, RootRef: bucketref.RefFor("", rootID),
		Epoch: index.Epoch, Availability: "retained", AncestryKnown: id == rootID, ReportPreview: true,
	}
	read := newSessionActivityRead(stateDir, rootID, scope, index, nil, ctxInfo)
	if id != rootID {
		rootTitle := activityRootTitle(nil, stateDir, rootID)
		read.deps.Context.AncestryKnown = activityquery.ContextFromDelegates(&read.deps.Context, rootID, index.Delegates, rootTitle)
		if !read.deps.Context.AncestryKnown {
			if _, err = read.deps.AdvanceDelegates(ctx); err != nil {
				index.release()
				return nil, err
			}
			read.deps.Context.AncestryKnown = activityquery.ContextFromDelegates(&read.deps.Context, rootID, index.Delegates, rootTitle)
			if !read.deps.Context.AncestryKnown && index.DelegateComplete {
				index.release()
				return nil, appwire.Unavailable("retained delegate ancestry unavailable")
			}
		}
	}
	return read.withBoundedContext()
}

func activityRootTitle(root *Session, stateDir, rootID string) string {
	if root != nil && root.ID() == rootID {
		return liveActivitySessionLabel(root)
	}
	meta, err := schema.LoadSessionMeta(stateDir, rootID)
	return activityLabelFromMeta(rootID, meta, err)
}

// ActivitySummary returns scoped counts from cheap live authority or warm indexes.
func (s *Session) ActivitySummary(ctx context.Context, params appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	read, err := s.activityRead(ctx, params)
	if err != nil {
		return appwire.SessionActivitySummary{}, err
	}
	defer read.index.release()
	return read.deps.Summary(ctx)
}

// LoadSessionActivitySummary reads retained context without badge-driven journal scans.
func LoadSessionActivitySummary(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	read, err := retainedActivityRead(ctx, stateDir, sessionID, params)
	if err != nil {
		return appwire.SessionActivitySummary{}, err
	}
	defer read.index.release()
	return read.deps.Summary(ctx)
}

// ListActivityDelegates pages stable logical delegate owners within this controller.
func (s *Session) ListActivityDelegates(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error) {
	return withActivityList(ctx, params, s.activityRead, (*sessionActivityRead).delegatesPage)
}

// LoadSessionActivityDelegates advances bounded retained delegate reconstruction.
func LoadSessionActivityDelegates(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error) {
	return withActivityList(ctx, params, func(ctx context.Context, read appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
		return retainedActivityRead(ctx, stateDir, sessionID, read)
	}, (*sessionActivityRead).delegatesPage)
}

func (read *sessionActivityRead) delegatesPage(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionDelegatesResponse, error) {
	token, walk, result, ready, err := read.deps.PrepareDelegatesToken(ctx, params)
	if err != nil || !ready {
		return result, err
	}
	var (
		candidates []activityquery.DelegateCandidate
		complete   bool
	)
	if read.index.controller != nil {
		candidates, complete, err = read.captureLiveDelegateCandidates(ctx, params, token, walk)
	} else {
		candidates, complete, err = read.deps.CaptureRetainedDelegates(ctx, params, token, walk)
	}
	if err != nil {
		return result, err
	}
	return read.deps.FinishDelegatesPage(ctx, result, token, candidates, complete)
}

func (read *sessionActivityRead) captureLiveDelegateCandidates(ctx context.Context, params appwire.SessionActivityListParams, token activityquery.Token, walk *activityquery.Walk) ([]activityquery.DelegateCandidate, bool, error) {
	controller := read.index.controller
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return walk.CaptureDelegates(ctx, token, params.Limit, &read.deps.Budget, activityquery.DelegateSource{
		RootID:    read.deps.RootID,
		State:     controller.durable,
		Keys:      controller.activityKeys,
		Admission: controller.activityAdmission,
		AdmissionOf: func(delegateID string) uint64 {
			return controller.activityAdmissions[delegateID]
		},
		Observe: controller.observeActivityDelegateLocked,
	})
}

func (c *delegateTreeController) observeActivityDelegateLocked(id string, packet *delegatestore.TerminalPacket) activityquery.DelegateObservation {
	facts := activityquery.ObservePacketMetadata(packet)
	if c == nil {
		return facts
	}
	if live := c.live[id]; live != nil {
		facts.HasLive = true
		facts.LiveActivityAt = live.activityAt
		facts.LiveIntent = live.intent
	}
	sample, sequence := c.drainHoldForDelegateLocked(id)
	facts.HoldSequence = sequence
	facts.HeldJobs = sample.heldJobs
	facts.JobCount = sample.jobCount
	facts.OldestJob = sample.oldestJob
	facts.HeldSubagents = sample.heldSubagents
	facts.SubagentCount = sample.subagentCount
	return facts
}

// ListActivityJobs pages shell jobs without reading their output.
func (s *Session) ListActivityJobs(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	return withActivityList(ctx, params, s.activityRead, func(read *sessionActivityRead, ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
		return read.deps.JobsPage(ctx, p)
	})
}

// LoadSessionActivityJobs pages fully folded retained shell state.
func LoadSessionActivityJobs(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	return withActivityList(ctx, params, func(ctx context.Context, read appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
		return retainedActivityRead(ctx, stateDir, sessionID, read)
	}, func(read *sessionActivityRead, ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
		return read.deps.JobsPage(ctx, p)
	})
}

// ListActivityWatches pages receiver-owned watches, including child-held sources.
func (s *Session) ListActivityWatches(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	return withActivityList(ctx, params, s.activityRead, func(read *sessionActivityRead, ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
		return read.deps.WatchesPage(ctx, p)
	})
}

// LoadSessionActivityWatches distinguishes retained registration from proven armed state.
func LoadSessionActivityWatches(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	return withActivityList(ctx, params, func(ctx context.Context, read appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
		return retainedActivityRead(ctx, stateDir, sessionID, read)
	}, func(read *sessionActivityRead, ctx context.Context, p appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
		return read.deps.WatchesPage(ctx, p)
	})
}

// JobActivityTree builds the session's job-activity tree reported over
// appwire, after validating params' root reference against this session.
func (s *Session) JobActivityTree(ctx context.Context, params appwire.JobsListParams) (appwire.JobActivityTree, error) {
	if s == nil {
		return appwire.JobActivityTree{}, errors.New("session unavailable")
	}
	if err := activityquery.ValidateRootRef(params.Ref, s.ID()); err != nil {
		return appwire.JobActivityTree{}, err
	}
	now := s.sclock().Now().UTC()
	caches := activityTreeCaches()
	live := liveActivityBaseLoader(s)
	if s.jobActivityClock == nil {
		snapshot, startDepth, resumeIndex, err := caches.LoadLiveActivitySnapshot(ctx, s.stateDir, s.ID(), nil, live, params)
		if err != nil {
			return appwire.JobActivityTree{}, err
		}
		return activityquery.ProjectBoundedTree(*snapshot, s.ID(), startDepth, resumeIndex, 0, now)
	}
	return activityquery.ProjectStableLiveTree(s.jobActivityClock, s.ID(), now, func() (*activityquery.SessionSnapshot, int, int, error) {
		return caches.LoadLiveActivitySnapshot(ctx, s.stateDir, s.ID(), s.jobActivityClock, live, params)
	})
}

// LoadSessionJobActivityTree loads and projects a session's persisted job activity tree.
func LoadSessionJobActivityTree(ctx context.Context, stateDir, sessionID string, params appwire.JobsListParams) (appwire.JobActivityTree, error) {
	return activityTreeCaches().LoadJobActivityTree(ctx, stateDir, sessionID, params)
}

func loadHistoricalStableActivityWithAttention(ctx context.Context, stateDir, rootSessionID, sessionID string) (map[string]delegateSnapshot, []string, error) {
	entries, diagnostics, err := activityTreeCaches().LoadStableActivityWithAttention(ctx, stateDir, rootSessionID, sessionID)
	if err != nil {
		return nil, nil, err
	}
	rows := make(map[string]delegateSnapshot, len(entries))
	for id, entry := range entries {
		row := captureDelegateSnapshot(entry.Aggregate)
		row.needsAttention = entry.NeedsAttention
		row.diagnostics = entry.Diagnostics
		rows[id] = row
	}
	return rows, diagnostics, nil
}

func liveActivityBaseLoader(s *Session) activityquery.LiveBaseLoader {
	return func(ctx context.Context) (activityquery.LiveBaseResult, error) {
		return loadLiveActivityBase(ctx, s)
	}
}

func loadLiveActivityBase(ctx context.Context, s *Session) (activityquery.LiveBaseResult, error) {
	if s == nil {
		return activityquery.LiveBaseResult{}, errors.New("session unavailable")
	}
	if err := ctx.Err(); err != nil {
		return activityquery.LiveBaseResult{}, err
	}
	snapshot := activityquery.SessionSnapshot{
		SessionID: s.ID(),
		Ref:       bucketref.RefFor("", s.ID()),
		Label:     liveActivitySessionLabel(s),
		RootID:    s.jobActivityClock.RootID(s.ID()),
		Revision:  s.jobActivityClock.Revision(),
		Delegates: map[string]activityquery.DelegateRow{},
	}
	if s.delegateController != nil {
		for _, row := range s.delegateController.Snapshot().rows {
			if delegateCreatorSessionID(row.descriptor.VisibleSessionID, row.descriptor.OwnerSessionID) == s.ID() {
				snapshot.Delegates[row.id] = delegateRowFromSnapshot(row)
			}
		}
	}
	snapshot.Usage = appwire.EvenerUsageFromLLM(s.CumulativeUsageSnapshot())
	if jm, err := sessionJobManager(s); err == nil {
		snapshot.Jobs, snapshot.JobsEpoch, err = jm.liveActivityJobs(ctx, scanJobJournal)
		if err != nil {
			return activityquery.LiveBaseResult{}, err
		}
	}
	children := make(map[string]activityquery.LiveChild)
	if s.subagents != nil {
		for _, sub := range s.subagents.directSubagents() {
			if sub == nil || sub.sess == nil {
				continue
			}
			sub.mu.Lock()
			closed := sub.closed
			sub.mu.Unlock()
			if !closed {
				children[sub.id] = activityquery.LiveChild{
					StateDir: sub.sess.StateDir(),
					Loader:   liveActivityBaseLoader(sub.sess),
				}
			}
		}
	}
	return activityquery.LiveBaseResult{Snapshot: snapshot, ChildLives: children}, nil
}

func delegateRowFromSnapshot(row delegateSnapshot) activityquery.DelegateRow {
	return activityquery.DelegateRow{
		ID:                 row.id,
		Descriptor:         row.descriptor,
		Lifecycle:          string(row.lifecycle),
		Phase:              row.phase,
		CurrentRunOpen:     row.currentRunOpen,
		RunStartedAt:       row.runStartedAt,
		Resumable:          row.resumable,
		NeedsAttention:     row.needsAttention,
		Revision:           row.revision,
		NotResumableReason: row.notResumableReason,
		LatestActivityAt:   row.latestActivityAt,
		LastOutcome:        row.lastOutcome,
		LatestPacket:       row.latestPacket,
	}
}

func (jm *jobManager) liveActivityJobs(ctx context.Context, scan jobstore.Scan) (*jobstore.List, uint64, error) {
	if jm == nil || jm.store == nil {
		return nil, 0, nil
	}
	// Sample live records before reading the committed boundary so every live
	// job is at or before the boundary folded below.
	live := jm.listing().Live()
	committed, err := jm.store.CommittedJournal(ctx)
	if err != nil {
		return nil, 0, err
	}
	folded, err := jm.liveActivityFold.Records(ctx, committed.Path, committed, func(readCtx context.Context) (jobstore.CommittedJournalState, error) {
		return jm.store.CommittedJournal(readCtx)
	}, scan)
	if err != nil {
		return nil, 0, err
	}
	jobs := jm.liveActivityFold.OverlayLive(folded, live)
	return jobs, folded.Epoch, nil
}

func liveActivitySessionLabel(s *Session) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	id := s.id
	name := s.naming.Status().Name
	prompt := s.cfg.spawn.subagentTask
	s.mu.Unlock()
	if turn, ok := s.hydrateResidentTurn(false, func(t schema.Turn) bool { return t.Kind == schema.TurnUserInput }); ok {
		prompt = apptranscript.UserFacingTextForTurn(turn.Message, len(turn.Files) > 0)
		if prompt == "" && len(turn.Files) > 0 {
			prompt = attachments.AttachedFileSummary(turn.Files)
		}
	}
	return activityLabelFromMeta(id, schema.SessionMeta{ID: id, Name: name, OriginalPrompt: prompt}, nil)
}

// Activity invalidations travel through the existing bridge without becoming
// model-facing watch observations. Publication happens outside domain locks.
func (s *Session) emitSessionActivityChanged(owner string, resource appwire.SessionActivityResource) {
	s.emitSessionActivityChangedBounded(delivery.NoBound{}, owner, resource)
}

// emitSessionActivityChangedBounded is emitSessionActivityChanged on the bound
// of the caller whose event caused the change; see publishWatchActivityContext.
// It reports whether the invalidation reached the stream, so a bounded caller
// that lost it can keep the receiver pending for the next ordinary flush.
func (s *Session) emitSessionActivityChangedBounded(ctx context.Context, owner string, resource appwire.SessionActivityResource) bool {
	if s == nil || owner == "" {
		return true
	}
	targets := []string{owner}
	if controller := s.delegateController; controller != nil {
		controller.mu.Lock()
		targets = controller.sessionAncestryLocked(owner)
		controller.mu.Unlock()
	} else if s.cfg.ToolsOnlyTreeRootID != "" && s.cfg.ToolsOnlyTreeRootID != owner {
		targets = append(targets, s.cfg.ToolsOnlyTreeRootID)
	}
	if !delivery.SuppliedCallerBound(ctx) {
		s.publishSessionActivityChanged(owner, targets, resource)
		return true
	}
	return s.publishSessionActivityChangedContext(ctx, owner, targets, resource)
}

// publishSessionActivityChanged invalidates owner's activity on each target
// thread; targets is owner's sessionAncestryLocked chain, which a caller that
// already holds it passes in rather than walking the tree again.
func (s *Session) publishSessionActivityChanged(owner string, targets []string, resource appwire.SessionActivityResource) {
	s.publishSessionActivityChangedContext(context.Background(), owner, targets, resource)
}

// sendActivityInvalidation publishes one target's invalidation and reports
// whether it reached the stream. An unmarked context keeps the session's own
// publication path exactly as sendEventOnContext has it.
func (s *Session) sendActivityInvalidation(ctx context.Context, data events.EventData) bool {
	if !delivery.SuppliedCallerBound(ctx) {
		ctx = context.Background()
	}
	_, _, delivered := s.sendEventContext(ctx, data, nil)
	return delivered
}

// publishSessionActivityChangedContext is publishSessionActivityChanged on a
// caller's bound. The invalidation is part of the announcement a close drain's
// pass publishes, so it must release on that pass's bound rather than the full
// close budget: a nested pass that parks here still holds the pass open, and the
// budget it spends is the one that removes the remaining collectible lanes.
//
// Only a caller that has a bound passes one. Every other caller reaches this
// through publishSessionActivityChanged, which supplies context.Background and
// so keeps today's behavior exactly: the session's published close budget, when
// there is one, and no caller deadline otherwise.
// It reports whether EVERY target's invalidation reached the stream. A bounded
// caller that lost one keeps the receiver pending: a flush that dropped an
// invalidation and forgot it left an open Watches view stale until a manual
// refresh, because the receiver set is cleared before the sends.
func (s *Session) publishSessionActivityChangedContext(ctx context.Context, owner string, targets []string, resource appwire.SessionActivityResource) bool {
	if s == nil || owner == "" {
		return true
	}
	rootID := s.ID()
	if s.delegateController != nil {
		rootID = s.delegateController.rootSessionID
	} else if s.cfg.ToolsOnlyTreeRootID != "" {
		rootID = s.cfg.ToolsOnlyTreeRootID
	}
	sessionActivityIndexes.Lock()
	index := sessionActivityIndexes.entries[s.stateDir+"\x00"+rootID]
	if index != nil {
		index.revision.Add(1)
	}
	sessionActivityIndexes.Unlock()
	delivered := true
	for _, target := range targets {
		if !s.sendActivityInvalidation(ctx, events.SessionActivityChangedData{ThreadID: target, Ref: bucketref.RefFor("", target), SessionID: owner, Resources: []appwire.SessionActivityResource{appwire.SessionActivityResourceSummary, resource}}) {
			delivered = false
		}
	}
	return delivered
}

// sessionAncestryLocked is sessionID followed by each session above it in the
// tree's logical ownership, nearest first, ending at the root: the sessions
// whose subtree holds sessionID.
func (c *delegateTreeController) sessionAncestryLocked(sessionID string) []string {
	chain := []string{sessionID}
	seen := map[string]bool{sessionID: true}
	for current := sessionID; current != c.rootSessionID; {
		row := c.durable[c.delegateOwnerOfSessionLocked(current)]
		if row == nil {
			break
		}
		current = activityquery.DelegateOwner(c.durable, row)
		if current == "" || seen[current] {
			break
		}
		seen[current] = true
		chain = append(chain, current)
	}
	return chain
}

func (s *Session) emitWatchActivity(ctx context.Context, receiver string) bool {
	return s.emitSessionActivityChangedBounded(ctx, receiver, appwire.SessionActivityResourceWatches)
}

func (jm *jobManager) noteWatchActivity(receiver string) {
	if receiver == "" {
		receiver = jm.sessionID
	}
	jm.watchActivityMu.Lock()
	if jm.watchActivityReceivers == nil {
		jm.watchActivityReceivers = make(map[string]struct{})
	}
	jm.watchActivityReceivers[receiver] = struct{}{}
	jm.watchActivityMu.Unlock()
}
func (jm *jobManager) publishWatchActivity() {
	jm.publishWatchActivityContext(delivery.NoBound{})
}

// publishWatchActivityContext flushes the receivers whose watch activity moved,
// on the bound of the caller that caused the move. delivery.NoBound is the
// ordinary path and keeps today's behavior exactly: the session's published
// close budget when there is one, and no caller deadline otherwise.
//
// It exists because the flush is SYNCHRONOUS with the send that triggered it.
// A close drain publishing a lost-result warning can take the last slot in a
// full authoritative stream; the flush that follows then runs on the drain's
// goroutine, and on the ordinary path it waits out the whole close cascade --
// spending the budget the worktree removals need, after the warning itself was
// already correctly bounded. Undelivered invalidations are simply not published;
// the receiver's next ordinary event publishes them, exactly as before.
func (jm *jobManager) publishWatchActivityContext(ctx context.Context) {
	if jm == nil || jm.emitWatchActivity == nil {
		return
	}
	for receiver := range jm.takeWatchActivity() {
		if !jm.emitWatchActivity(ctx, receiver) {
			// The bounded send expired with the receiver's invalidation still
			// in it. Dropping it here is permanent: the set was cleared before
			// the sends, so the next ordinary flush would see nothing pending
			// and an open Watches view would stay stale until a manual
			// refresh. Requeue instead; noteWatchActivity merges with any
			// change recorded while this flush was running.
			jm.noteWatchActivity(receiver)
		}
	}
}

// takeWatchActivity claims the receivers whose watch activity awaits a flush.
func (jm *jobManager) takeWatchActivity() map[string]struct{} {
	jm.watchActivityMu.Lock()
	defer jm.watchActivityMu.Unlock()
	receivers := jm.watchActivityReceivers
	jm.watchActivityReceivers = nil
	return receivers
}

// publishReleasedWatchActivity invalidates the receivers of the watches the
// released runtimes held: only a live runtime proves a watch armed, so its
// release changes what a read says. Call it once the controller no longer names
// the runtimes, with no lock held. s publishes because a released runtime's own
// stream may already be closed.
func (s *Session) publishReleasedWatchActivity(released ...*Session) {
	receivers := make(map[string]struct{})
	for _, runtime := range released {
		if runtime == nil || runtime.jobManager == nil {
			continue
		}
		maps.Copy(receivers, runtime.jobManager.claimReleasedWatchReceivers())
	}
	for receiver := range receivers {
		s.emitSessionActivityChanged(receiver, appwire.SessionActivityResourceWatches)
	}
}

func (jm *jobManager) noteAcceptedWatchEvents(batch []jobstore.Event) {
	for _, event := range batch {
		if event.Kind == jobstore.EventWatchRegistered && event.Watch != nil {
			receiver := ""
			if config := event.Watch.Config; config != nil {
				receiver = config.ReceiverSessionID
			}
			jm.noteWatchActivity(receiver)
		}
	}
}
