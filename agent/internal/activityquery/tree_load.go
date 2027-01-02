package activityquery

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
)

const (
	// MaxNewDepth bounds recursion depth below the page's target session.
	MaxNewDepth = 32
	// MaxEncodedBytes bounds the marshaled JobActivityTree response envelope.
	MaxEncodedBytes = 4 << 20
	// continuationVersion is the only continuation format this build mints and accepts.
	continuationVersion = 3
	// maxContinuationPathLength is MaxNewDepth+1: the longest absolute path from
	// root that a page resumed one hop down can legitimately mint.
	maxContinuationPathLength = MaxNewDepth + 1
	// MaxDelegatePayloadBytes bounds copied terminal-packet JSON payloads.
	MaxDelegatePayloadBytes = 16 << 10
)

// BoundDelegatePayload clones a terminal-packet payload, or drops it when it
// alone would dominate the envelope. Dropping beats slicing so the wire never
// carries invalid JSON; the full payload remains in the delegate transcript.
func BoundDelegatePayload(payload json.RawMessage) json.RawMessage {
	if len(payload) > MaxDelegatePayloadBytes {
		return nil
	}
	return append(json.RawMessage(nil), payload...)
}

// UsageFromCumulative converts schema cumulative token usage into appwire form,
// returning nil when unknown or entirely zero.
func UsageFromCumulative(usage *schema.CumulativeUsage) *appwire.EvenerUsage {
	if usage == nil || *usage == (schema.CumulativeUsage{}) {
		return nil
	}
	return &appwire.EvenerUsage{
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		CacheReadTokens: usage.CacheReadTokens,
		TotalTokens:     usage.TotalTokens,
	}
}

// CreatorSessionID identifies the session that created a delegate row.
func CreatorSessionID(visibleSessionID, ownerSessionID string) string {
	return cmp.Or(visibleSessionID, ownerSessionID)
}

// DelegateRow is the slim lock-free delegate snapshot read by activity projection.
type DelegateRow struct {
	ID                 string
	Descriptor         delegatestore.Descriptor
	Lifecycle          string
	Phase              delegatestore.Phase
	CurrentRunOpen     bool
	RunStartedAt       time.Time
	Resumable          bool
	NeedsAttention     bool
	Revision           uint64
	NotResumableReason string
	LatestActivityAt   time.Time
	LastOutcome        *delegatestore.Outcome
	LatestPacket       *delegatestore.TerminalPacket
}

// DelegateRowFromAggregate projects a read-only DelegateRow from an immutable aggregate.
func DelegateRowFromAggregate(aggregate *delegatestore.Aggregate) DelegateRow {
	lifecycle := "running"
	if aggregate.Phase == delegatestore.PhaseIdle || aggregate.Phase == delegatestore.PhaseClosed {
		lifecycle = "idle"
	}
	var outcome *delegatestore.Outcome
	if aggregate.LatestOutcome != nil {
		value := *aggregate.LatestOutcome
		if aggregate.LatestOutcome.Resumable != nil {
			resumable := *aggregate.LatestOutcome.Resumable
			value.Resumable = &resumable
		}
		outcome = &value
	}
	return DelegateRow{
		ID:                 aggregate.DelegateID,
		Descriptor:         aggregate.Descriptor,
		Lifecycle:          lifecycle,
		Phase:              aggregate.Phase,
		CurrentRunOpen:     aggregate.CurrentRunOpen,
		RunStartedAt:       aggregate.RunStartedAt,
		Resumable:          aggregate.Resumable,
		NeedsAttention:     aggregate.NeedsAttention,
		Revision:           aggregate.ProjectionRevision,
		NotResumableReason: aggregate.NotResumableReason,
		LatestActivityAt:   aggregate.LatestActivityAt,
		LastOutcome:        outcome,
		LatestPacket:       aggregate.LatestPacket,
	}
}

// AttentionEntry pairs an aggregate with the cold attention projection result.
type AttentionEntry struct {
	Aggregate      *delegatestore.Aggregate
	NeedsAttention bool
	Diagnostics    []string
}

// SessionSnapshot is the lock-free input to the activity tree projection.
type SessionSnapshot struct {
	SessionID                  string
	Ref                        string
	Label                      string
	RootID                     string
	Revision                   uint64
	Jobs                       *jobstore.List
	Delegates                  map[string]DelegateRow
	Usage                      *appwire.EvenerUsage
	Diagnostics                []string
	DegradedJobHistory         bool
	JobsEpoch                  uint64
	DelegatesEpoch             uint64
	JobsJournalAbsent          bool
	JobsJournalUnreadable      bool
	DelegatesJournalAbsent     bool
	DelegatesJournalUnreadable bool
	Children                   map[string]*SessionSnapshot
	Errors                     map[string]error
}

// LiveBaseResult is returned by LiveBaseLoader for one live session.
type LiveBaseResult struct {
	Snapshot   SessionSnapshot
	ChildLives map[string]LiveChild
}

// LiveChild identifies a live direct child session returned by LiveBaseLoader.
type LiveChild struct {
	StateDir string
	Loader   LiveBaseLoader
}

// LiveBaseLoader reads one live session's own jobs, delegates, usage, and direct children.
type LiveBaseLoader func(ctx context.Context) (LiveBaseResult, error)

// TreeCaches bundles the shared process-local fold caches and scanners used by
// historical and live activity tree reads.
type TreeCaches struct {
	Jobs         *jobstore.Cache
	Delegates    *delegatestore.FoldCache
	Usage        *apptranscript.TurnCache
	ScanJob      jobstore.Scan
	ScanDelegate delegatestore.Scan
	Attention    attentionfold.Reader
}

func (c TreeCaches) scanJobFn() jobstore.Scan {
	if c.ScanJob != nil {
		return c.ScanJob
	}
	return jobstore.ScanEventsFrom
}

func (c TreeCaches) scanDelegateFn() delegatestore.Scan {
	if c.ScanDelegate != nil {
		return c.ScanDelegate
	}
	return delegatestore.ScanEventsFrom
}

func (c TreeCaches) attentionReaderFn() attentionfold.Reader {
	if c.Attention != nil {
		return c.Attention
	}
	return attentionfold.ReadCheckpointed
}

// JournalState records a journal's fold generation plus conditions where 0 is ambiguous.
type JournalState struct {
	Epoch      uint64
	Absent     bool
	Unreadable bool
}

// Continuation is a checked pagination cursor into a session's activity tree.
type Continuation struct {
	Version             int      `json:"v"`
	RootID              string   `json:"root"`
	SessionID           string   `json:"session"`
	Path                []string `json:"path"`
	ResumeIndex         int      `json:"idx,omitempty"`
	JobsEpoch           uint64   `json:"jobs_epoch,omitempty"`
	DelegatesEpoch      uint64   `json:"dlg_epoch,omitempty"`
	JobsAbsent          bool     `json:"jobs_absent,omitempty"`
	DelegatesAbsent     bool     `json:"dlg_absent,omitempty"`
	JobsUnreadable      bool     `json:"jobs_unreadable,omitempty"`
	DelegatesUnreadable bool     `json:"dlg_unreadable,omitempty"`
	Revision            uint64   `json:"rev,omitempty"`
}

type sessionLocator struct {
	live      LiveBaseLoader
	stateDir  string
	sessionID string
}

type loadedBase struct {
	snapshot   SessionSnapshot
	childLives map[string]LiveChild
}

type rootDelegateIndex struct {
	byCreator   map[string][]string
	state       delegatestore.State
	journal     JournalState
	diagnostics []string
}

type historicalCache struct {
	ctx           context.Context
	caches        TreeCaches
	delegateIndex map[string]*rootDelegateIndex
	rootID        string
	budget        *activityBudget
}

func newHistoricalCache(ctx context.Context, caches TreeCaches, rootID string) *historicalCache {
	return &historicalCache{
		ctx:           ctx,
		caches:        caches,
		delegateIndex: map[string]*rootDelegateIndex{},
		budget:        newBoundedActivityBudget(rootID, time.Time{}, 0),
	}
}

func staleContinuationError(reason string) error {
	return fmt.Errorf("activity continuation is stale: %s; restart pagination without a continuation", reason)
}

func encodeContinuation(cont Continuation) string {
	payload, err := json.Marshal(cont)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(payload)
}

func decodeContinuation(token, expectedRoot string) (Continuation, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return Continuation{}, errors.New("empty continuation")
	}
	if len(token) > MaxTokenBytes {
		return Continuation{}, fmt.Errorf("continuation exceeds %d bytes", MaxTokenBytes)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return Continuation{}, fmt.Errorf("decode continuation: %w", err)
	}
	var cont Continuation
	if err := json.Unmarshal(raw, &cont); err != nil {
		return Continuation{}, fmt.Errorf("unmarshal continuation: %w", err)
	}
	if cont.Version != continuationVersion {
		return Continuation{}, staleContinuationError(fmt.Sprintf("format version %d is not the %d this build mints", cont.Version, continuationVersion))
	}
	if cont.RootID == "" || cont.SessionID == "" {
		return Continuation{}, errors.New("continuation missing root or session")
	}
	if len(cont.Path) > maxContinuationPathLength {
		return Continuation{}, fmt.Errorf("continuation path length %d exceeds %d", len(cont.Path), maxContinuationPathLength)
	}
	if cont.ResumeIndex < 0 {
		return Continuation{}, fmt.Errorf("continuation resume index %d is negative", cont.ResumeIndex)
	}
	if expectedRoot != "" && cont.RootID != expectedRoot {
		return Continuation{}, fmt.Errorf("continuation root %q does not match %q", cont.RootID, expectedRoot)
	}
	if err := transcriptsearch.ValidIDToken(cont.RootID); err != nil {
		return Continuation{}, fmt.Errorf("invalid continuation root: %w", err)
	}
	if err := transcriptsearch.ValidIDToken(cont.SessionID); err != nil {
		return Continuation{}, fmt.Errorf("invalid continuation session: %w", err)
	}
	seen := make(map[string]bool, len(cont.Path))
	for _, hop := range cont.Path {
		if err := transcriptsearch.ValidIDToken(hop); err != nil {
			return Continuation{}, fmt.Errorf("invalid continuation path hop %q: %w", hop, err)
		}
		if seen[hop] {
			return Continuation{}, fmt.Errorf("duplicate continuation path hop %q", hop)
		}
		seen[hop] = true
	}
	cont.Path = append([]string(nil), cont.Path...)
	return cont, nil
}

// ProjectStableLiveTree retries load up to 8 times until clock's revision stays
// unchanged across the snapshot capture, then projects a bounded tree page.
func ProjectStableLiveTree(clock *supervision.JobActivityClock, rootID string, now time.Time, load func() (*SessionSnapshot, int, int, error)) (appwire.JobActivityTree, error) {
	for range 8 {
		before := clock.Revision()
		snapshot, startDepth, resumeIndex, err := load()
		if err != nil {
			return appwire.JobActivityTree{}, err
		}
		after := clock.Revision()
		if before == after {
			return ProjectBoundedTree(*snapshot, rootID, startDepth, resumeIndex, after, now)
		}
	}
	return appwire.JobActivityTree{}, errors.New("activity tree changed while snapshot was being built; retry")
}

// LoadLiveActivitySnapshot loads a live root's bounded snapshot (or continuation target).
func (c TreeCaches) LoadLiveActivitySnapshot(ctx context.Context, stateDir, sessionID string, clock *supervision.JobActivityClock, live LiveBaseLoader, params appwire.JobsListParams) (*SessionSnapshot, int, int, error) {
	root := sessionLocator{live: live, stateDir: stateDir, sessionID: sessionID}
	return loadActivitySnapshotForParams(ctx, c, root, clock, params)
}

// LoadJobActivityTree loads and projects a retained session's persisted job activity tree.
func (c TreeCaches) LoadJobActivityTree(ctx context.Context, stateDir, sessionID string, params appwire.JobsListParams) (appwire.JobActivityTree, error) {
	if err := ValidateRootRef(params.Ref, sessionID); err != nil {
		return appwire.JobActivityTree{}, err
	}
	root := sessionLocator{stateDir: stateDir, sessionID: sessionID}
	snapshot, startDepth, resumeIndex, err := loadActivitySnapshotForParams(ctx, c, root, nil, params)
	if err != nil {
		return appwire.JobActivityTree{}, err
	}
	rootRevisionID := strings.TrimSpace(snapshot.RootID)
	if rootRevisionID == "" {
		rootRevisionID = sessionID
	}
	// A continuation page echoes the token's revision rather than recomputing
	// a max over a differently shaped bounded walk.
	revision := snapshotPersistedRevision(snapshot, rootRevisionID)
	if token := strings.TrimSpace(params.Continuation); token != "" {
		cont, err := decodeContinuation(token, sessionID)
		if err != nil {
			return appwire.JobActivityTree{}, err
		}
		revision = cont.Revision
	}
	return ProjectBoundedTree(*snapshot, sessionID, startDepth, resumeIndex, revision, time.Now().UTC())
}

func loadActivitySnapshotForParams(ctx context.Context, caches TreeCaches, root sessionLocator, clock *supervision.JobActivityClock, params appwire.JobsListParams) (*SessionSnapshot, int, int, error) {
	cache := newHistoricalCache(ctx, caches, root.sessionID)
	if root.live != nil {
		// Seed the live root's resolved root before any child loads so a
		// historical child with missing meta still finds the shared journal.
		cache.rootID = clock.RootID(root.sessionID)
	}
	if strings.TrimSpace(params.Continuation) == "" {
		visited := map[string]bool{root.sessionID: true}
		snapshot, err := buildFullSnapshot(root, visited, false, cache, 0)
		return snapshot, 0, 0, err
	}
	cont, err := decodeContinuation(params.Continuation, root.sessionID)
	if err != nil {
		return nil, 0, 0, err
	}
	visited := map[string]bool{root.sessionID: true}
	snapshot, jobsEpoch, delegatesEpoch, err := buildContinuationSnapshot(root, cont, visited, false, cache)
	if err != nil {
		return nil, 0, 0, err
	}
	target := collectSessionEpochs(*snapshot)[cont.SessionID]
	if cont.JobsEpoch != jobsEpoch || cont.DelegatesEpoch != delegatesEpoch ||
		cont.JobsAbsent != target.jobsAbsent || cont.DelegatesAbsent != target.delegatesAbsent ||
		cont.JobsUnreadable != target.jobsUnreadable ||
		cont.DelegatesUnreadable != target.delegatesUnreadable {
		return nil, 0, 0, staleContinuationError("the underlying journal changed")
	}
	if root.live != nil {
		if current := clock.Revision(); cont.Revision != current {
			return nil, 0, 0, staleContinuationError("the live session changed")
		}
	}
	return snapshot, -len(cont.Path), cont.ResumeIndex, nil
}

func buildFullSnapshot(loc sessionLocator, visited map[string]bool, required bool, cache *historicalCache, depth int) (*SessionSnapshot, error) {
	loaded, err := loadBase(loc, required, cache)
	if err != nil {
		return nil, err
	}
	snapshot := loaded.snapshot
	snapshot.Children = make(map[string]*SessionSnapshot)
	snapshot.Errors = make(map[string]error)
	for _, delegateID := range sortedDelegateIDs(snapshot.Delegates) {
		row := snapshot.Delegates[delegateID]
		childID, err := childSessionForStable(row)
		if err != nil {
			key := delegateID
			if row.Descriptor.ChildSessionID != "" {
				key = row.Descriptor.ChildSessionID
			}
			snapshot.Errors[key] = err
			continue
		}
		if snapshot.Children[childID] != nil || snapshot.Errors[childID] != nil {
			continue
		}
		if visited[childID] {
			snapshot.Errors[childID] = errors.New("cycle detected")
			continue
		}
		if depth >= cache.budget.maxDepth {
			continue
		}
		if !consumeWorkUnit(cache.budget, 1) {
			continue
		}
		childLoc, err := resolveChildByID(loc, loaded, childID)
		if err != nil {
			snapshot.Errors[childID] = err
			continue
		}
		nextVisited := cloneVisited(visited)
		nextVisited[childID] = true
		child, err := buildFullSnapshot(childLoc, nextVisited, true, cache, depth+1)
		if err != nil {
			if cache.ctx.Err() != nil {
				return nil, cache.ctx.Err()
			}
			snapshot.Errors[childID] = err
			continue
		}
		snapshot.Children[childID] = child
	}
	return &snapshot, nil
}

func buildContinuationSnapshot(loc sessionLocator, cont Continuation, visited map[string]bool, required bool, cache *historicalCache) (*SessionSnapshot, uint64, uint64, error) {
	if len(cont.Path) == 0 {
		if loc.sessionID != cont.SessionID {
			return nil, 0, 0, fmt.Errorf("continuation session %q does not match root %q", cont.SessionID, loc.sessionID)
		}
		snapshot, err := buildFullSnapshot(loc, visited, required, cache, 0)
		if err != nil {
			return nil, 0, 0, err
		}
		return snapshot, snapshot.JobsEpoch, snapshot.DelegatesEpoch, nil
	}
	return buildContinuationAt(loc, cont, 0, visited, required, cache)
}

func buildContinuationAt(loc sessionLocator, cont Continuation, hop int, visited map[string]bool, required bool, cache *historicalCache) (*SessionSnapshot, uint64, uint64, error) {
	if hop == len(cont.Path) {
		if loc.sessionID != cont.SessionID {
			return nil, 0, 0, fmt.Errorf("continuation session %q does not match resolved path %q", cont.SessionID, loc.sessionID)
		}
		snapshot, err := buildFullSnapshot(loc, visited, required, cache, 0)
		if err != nil {
			return nil, 0, 0, err
		}
		return snapshot, snapshot.JobsEpoch, snapshot.DelegatesEpoch, nil
	}
	if !consumeWorkUnit(cache.budget, 1) {
		return nil, 0, 0, errors.New("continuation path exhausted the load budget")
	}
	loaded, err := loadBase(loc, required, cache)
	if err != nil {
		return nil, 0, 0, err
	}
	delegateID := cont.Path[hop]
	if row, ok := loaded.snapshot.Delegates[delegateID]; ok {
		childID, err := childSessionForStable(row)
		if err != nil {
			return nil, 0, 0, err
		}
		if visited[childID] {
			return nil, 0, 0, errors.New("cycle detected")
		}
		childLoc, err := resolveChildByID(loc, loaded, childID)
		if err != nil {
			return nil, 0, 0, err
		}
		nextVisited := cloneVisited(visited)
		nextVisited[childID] = true
		child, jobsEpoch, delegatesEpoch, err := buildContinuationAt(childLoc, cont, hop+1, nextVisited, true, cache)
		if err != nil {
			return nil, 0, 0, err
		}
		filtered := filterSnapshotToDelegate(loaded.snapshot, delegateID, child)
		return &filtered, jobsEpoch, delegatesEpoch, nil
	}
	return nil, 0, 0, fmt.Errorf("continuation path hop %q not found", delegateID)
}

func loadBase(loc sessionLocator, required bool, cache *historicalCache) (loadedBase, error) {
	if loc.live != nil {
		res, err := loc.live(cache.ctx)
		if err != nil {
			return loadedBase{}, err
		}
		return loadedBase{snapshot: res.Snapshot, childLives: res.ChildLives}, nil
	}
	return loadHistoricalBase(loc.stateDir, loc.sessionID, required, cache)
}

func resolveChildByID(parent sessionLocator, loaded loadedBase, childID string) (sessionLocator, error) {
	if live, ok := loaded.childLives[childID]; ok && live.Loader != nil {
		if !sameStateDir(parent.stateDir, live.StateDir) {
			return sessionLocator{}, fmt.Errorf("child session %q crosses state directory boundary", childID)
		}
		return sessionLocator{live: live.Loader, stateDir: parent.stateDir, sessionID: childID}, nil
	}
	if strings.TrimSpace(parent.stateDir) == "" {
		return sessionLocator{}, fmt.Errorf("child session %q unavailable: no state directory", childID)
	}
	return sessionLocator{stateDir: parent.stateDir, sessionID: childID}, nil
}

func sameStateDir(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" {
		return left == right
	}
	return worktree.CanonicalOrClean(left) == worktree.CanonicalOrClean(right)
}

func sessionLabel(meta schema.SessionMeta) string {
	if label := strings.TrimSpace(schema.SessionDisplayName(meta)); label != "" {
		return label
	}
	return strings.TrimSpace(meta.ID)
}

func childSessionForStable(row DelegateRow) (string, error) {
	descriptor := row.Descriptor
	if descriptor.ChildSessionID == "" || descriptor.TranscriptRef == "" {
		return "", fmt.Errorf("delegate %q has an incomplete child link", row.ID)
	}
	projectID, childID, err := transcriptsearch.DecodeRef(descriptor.TranscriptRef)
	if err != nil {
		return "", err
	}
	if projectID != "" {
		return "", fmt.Errorf("transcript ref %q crosses state directory boundary", descriptor.TranscriptRef)
	}
	if childID != descriptor.ChildSessionID {
		return "", fmt.Errorf("delegate %q child link does not match durable child session", row.ID)
	}
	return childID, nil
}

func sortedDelegateIDs(records map[string]DelegateRow) []string {
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func cloneVisited(visited map[string]bool) map[string]bool {
	clone := make(map[string]bool, len(visited))
	maps.Copy(clone, visited)
	return clone
}

func filterSnapshotToDelegate(base SessionSnapshot, delegateID string, child *SessionSnapshot) SessionSnapshot {
	filtered := SessionSnapshot{
		SessionID:                  base.SessionID,
		Ref:                        base.Ref,
		Label:                      base.Label,
		RootID:                     base.RootID,
		Revision:                   base.Revision,
		JobsEpoch:                  base.JobsEpoch,
		DelegatesEpoch:             base.DelegatesEpoch,
		JobsJournalAbsent:          base.JobsJournalAbsent,
		JobsJournalUnreadable:      base.JobsJournalUnreadable,
		DelegatesJournalAbsent:     base.DelegatesJournalAbsent,
		DelegatesJournalUnreadable: base.DelegatesJournalUnreadable,
		Delegates:                  make(map[string]DelegateRow, 1),
		Diagnostics:                append([]string(nil), base.Diagnostics...),
		DegradedJobHistory:         base.DegradedJobHistory,
		Children:                   make(map[string]*SessionSnapshot),
		Errors:                     make(map[string]error),
	}
	if row, ok := base.Delegates[delegateID]; ok {
		filtered.Delegates[delegateID] = row
		if child != nil && row.Descriptor.ChildSessionID != "" {
			filtered.Children[row.Descriptor.ChildSessionID] = child
		}
	}
	return filtered
}

func snapshotPersistedRevision(snapshot *SessionSnapshot, rootID string) uint64 {
	if snapshot == nil {
		return 0
	}
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		rootID = strings.TrimSpace(snapshot.RootID)
		if rootID == "" {
			rootID = strings.TrimSpace(snapshot.SessionID)
		}
	}
	var maxRevision uint64
	var walk func(*SessionSnapshot)
	walk = func(node *SessionSnapshot) {
		if node == nil {
			return
		}
		nodeRoot := strings.TrimSpace(node.RootID)
		if (nodeRoot == "" || rootID == "" || nodeRoot == rootID) && node.Revision > maxRevision {
			maxRevision = node.Revision
		}
		for _, row := range node.Delegates {
			if row.Revision > maxRevision {
				maxRevision = row.Revision
			}
		}
		for _, childID := range sortedChildIDs(node.Children) {
			walk(node.Children[childID])
		}
	}
	walk(snapshot)
	return maxRevision
}

func sortedChildIDs(children map[string]*SessionSnapshot) []string {
	ids := make([]string, 0, len(children))
	for id := range children {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// ScanRootDelegateState folds rootSessionID's shared delegates.jsonl through
// c.Delegates, containing ErrLineTooLong as a diagnostic and empty state.
func (c TreeCaches) ScanRootDelegateState(ctx context.Context, stateDir, rootSessionID string) (delegatestore.State, JournalState, []string, error) {
	path := schema.SessionDelegateJournalPath(stateDir, rootSessionID)
	result, err := c.Delegates.Load(ctx, path, c.scanDelegateFn())
	if err != nil {
		if errors.Is(err, delegatestore.ErrLineTooLong) {
			return delegatestore.State{}, JournalState{Unreadable: true}, []string{fmt.Sprintf("delegate_journal_line_too_long: %v", err)}, nil
		}
		return nil, JournalState{}, nil, err
	}
	var diagnostics []string
	if result.TornTail {
		diagnostics = append(diagnostics, "delegate_journal_torn_tail: ignored unterminated trailing batch")
	}
	return result.State, JournalState{Epoch: result.Epoch, Absent: result.Absent}, diagnostics, nil
}

func (c *historicalCache) rootDelegates(stateDir, rootSessionID string) (*rootDelegateIndex, error) {
	if idx, ok := c.delegateIndex[rootSessionID]; ok {
		return idx, nil
	}
	state, journal, diagnostics, err := c.caches.ScanRootDelegateState(c.ctx, stateDir, rootSessionID)
	if err != nil {
		return nil, err
	}
	byCreator := make(map[string][]string)
	for id, aggregate := range state {
		if aggregate == nil {
			continue
		}
		creator := CreatorSessionID(aggregate.Descriptor.VisibleSessionID, aggregate.Descriptor.OwnerSessionID)
		byCreator[creator] = append(byCreator[creator], id)
	}
	for creator := range byCreator {
		slices.Sort(byCreator[creator])
	}
	idx := &rootDelegateIndex{byCreator: byCreator, state: state, journal: journal, diagnostics: diagnostics}
	c.delegateIndex[rootSessionID] = idx
	return idx, nil
}

func (c TreeCaches) historicalUsage(stateDir, sessionID string, meta schema.SessionMeta) *appwire.EvenerUsage {
	if c.Usage == nil {
		return nil
	}
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	total, err := c.Usage.UsageTotalFromFile(path, transcript.DefaultMaxLineBytes, meta.DivergenceTurn)
	if err != nil {
		return nil
	}
	return total
}

func loadHistoricalBase(stateDir, sessionID string, required bool, cache *historicalCache) (loadedBase, error) {
	if err := cache.ctx.Err(); err != nil {
		return loadedBase{}, err
	}
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return loadedBase{}, err
	}
	meta, metaErr := schema.LoadSessionMeta(stateDir, sessionID)
	rootID := RootIDFromMeta(sessionID, meta)
	if metaErr != nil {
		if cache.rootID != "" {
			rootID = cache.rootID
		}
	} else if cache.rootID == "" {
		cache.rootID = rootID
	}
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessionID), "jobs.jsonl")
	jobs, jobsEpoch, jobsAbsent, jobErr := cache.caches.Jobs.Load(cache.ctx, jobsPath, cache.caches.scanJobFn())
	if jobErr != nil && !required {
		return loadedBase{}, jobErr
	}
	if cache.ctx.Err() != nil {
		return loadedBase{}, cache.ctx.Err()
	}
	stable, delegates, diagnostics, err := loadHistoricalStableActivity(cache, stateDir, rootID, sessionID)
	if err != nil {
		return loadedBase{}, err
	}
	degradedJobHistory := false
	if required && (jobErr != nil || jobsAbsent) {
		if len(stable) == 0 {
			if jobErr != nil {
				return loadedBase{}, jobErr
			}
			return loadedBase{}, fmt.Errorf("child session %q unavailable in state directory", sessionID)
		}
		reason := "unavailable in state directory"
		if jobErr != nil {
			reason = fmt.Sprintf("unreadable: %v", jobErr)
		}
		diagnostics = append(diagnostics, fmt.Sprintf("child session %q job journal %s; showing delegates from the root journal", sessionID, reason))
		degradedJobHistory = true
	}
	return loadedBase{snapshot: SessionSnapshot{
		SessionID:                  sessionID,
		Ref:                        bucketref.RefFor("", sessionID),
		Label:                      LabelFromMeta(sessionID, meta, metaErr),
		RootID:                     rootID,
		Revision:                   meta.JobTreeRevision,
		Jobs:                       jobs,
		Delegates:                  stable,
		Usage:                      cache.caches.historicalUsage(stateDir, sessionID, meta),
		Diagnostics:                diagnostics,
		DegradedJobHistory:         degradedJobHistory,
		JobsEpoch:                  jobsEpoch,
		DelegatesEpoch:             delegates.Epoch,
		JobsJournalAbsent:          jobsAbsent,
		JobsJournalUnreadable:      jobErr != nil,
		DelegatesJournalAbsent:     delegates.Absent,
		DelegatesJournalUnreadable: delegates.Unreadable,
	}}, nil
}

func loadHistoricalStableActivity(cache *historicalCache, stateDir, rootSessionID, creatorSessionID string) (map[string]DelegateRow, JournalState, []string, error) {
	idx, err := cache.rootDelegates(stateDir, rootSessionID)
	if err != nil {
		return nil, JournalState{}, nil, err
	}
	ids := idx.byCreator[creatorSessionID]
	rows := make(map[string]DelegateRow, len(ids))
	for _, id := range ids {
		rows[id] = DelegateRowFromAggregate(idx.state[id])
	}
	return rows, idx.journal, idx.diagnostics, nil
}

// LoadStableActivityWithAttention reads sessionID's subtree delegate rows with
// cold attention state derived from the delegate journal and child transcripts.
func (c TreeCaches) LoadStableActivityWithAttention(ctx context.Context, stateDir, rootSessionID, sessionID string) (map[string]AttentionEntry, []string, error) {
	state, _, diagnostics, err := c.ScanRootDelegateState(ctx, stateDir, rootSessionID)
	if err != nil {
		return nil, nil, err
	}
	ids := SubtreeDelegateIDs(state, sessionID)
	rows := make(map[string]AttentionEntry, len(ids))
	reader := c.attentionReaderFn()
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		aggregate := state[id]
		entry := AttentionEntry{Aggregate: aggregate}
		if delegatestore.AttentionProjectionEligible(state, id) {
			queued := make(map[string]struct{}, len(aggregate.PendingAttention))
			for _, pending := range aggregate.PendingAttention {
				queued[pending.AttentionID] = struct{}{}
				if pending.HeldThrough == 0 {
					entry.NeedsAttention = true
				}
			}
			// A foreign ACP harness owns its child's attention; the vendor
			// transcript is not an Evener session transcript.
			if !entry.NeedsAttention && aggregate.Descriptor.ACPHarness == "" {
				transcriptPath, childSessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, aggregate.Descriptor.TranscriptRef)
				if err != nil {
					return nil, nil, fmt.Errorf("delegate %s attention transcript: %w", id, err)
				}
				attentionIDs, err := reader.Pending(transcriptPath, childSessionID)
				if err != nil {
					return nil, nil, fmt.Errorf("delegate %s attention transcript: %w", id, err)
				}
				if _, err := os.Stat(transcriptPath); errors.Is(err, os.ErrNotExist) {
					entry.Diagnostics = append(entry.Diagnostics, "the delegate's transcript is missing: attention recorded only there is not shown")
				}
				for _, attentionID := range attentionIDs {
					if _, resolved := aggregate.ResolvedAttention[attentionID]; resolved {
						continue
					}
					if _, still := queued[attentionID]; still {
						continue
					}
					entry.NeedsAttention = true
					break
				}
			}
		}
		rows[id] = entry
	}
	return rows, diagnostics, nil
}

// RootIDFromMeta returns meta's activity tree root session ID, falling back to sessionID.
func RootIDFromMeta(sessionID string, meta schema.SessionMeta) string {
	if rootID := strings.TrimSpace(meta.JobTreeRootSessionID); rootID != "" {
		return rootID
	}
	return strings.TrimSpace(sessionID)
}

// LabelFromMeta returns the display label from meta when metaErr is nil, or sessionID.
func LabelFromMeta(sessionID string, meta schema.SessionMeta, metaErr error) string {
	if metaErr == nil {
		return sessionLabel(meta)
	}
	return strings.TrimSpace(sessionID)
}

// ValidateRootRef checks that an optional jobs/list ref names expectedSessionID locally.
func ValidateRootRef(ref, expectedSessionID string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	projectID, sessionID, err := transcriptsearch.DecodeRef(ref)
	if err != nil {
		return err
	}
	if projectID != "" {
		return fmt.Errorf("activity root ref %q crosses source boundary", ref)
	}
	if sessionID != expectedSessionID {
		return fmt.Errorf("activity root ref %q does not match session %q", ref, expectedSessionID)
	}
	return nil
}

// ObservePacketMetadata decodes bounded terminal packet metadata for a delegate row.
func ObservePacketMetadata(packet *delegatestore.TerminalPacket) DelegateObservation {
	var facts DelegateObservation
	if packet != nil && len(packet.Metadata) <= MaxDelegatePayloadBytes {
		var metadata delegatetree.TerminalPacketMetadata
		if json.Unmarshal(packet.Metadata, &metadata) == nil {
			facts.Usage = UsageFromCumulative(metadata.CumulativeUsage)
			if wt := metadata.Worktree; wt != nil {
				facts.Worktree = &appwire.JobActivityWorktree{Path: wt.Path, Branch: wt.Branch, HeadSHA: wt.HeadSHA, Ahead: wt.Ahead, Dirty: wt.Dirty}
			}
		}
	}
	return facts
}
