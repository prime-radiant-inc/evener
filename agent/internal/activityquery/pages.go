package activityquery

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

const (
	// MaxWorkUnits bounds the work performed per activity read or tree page.
	MaxWorkUnits = 2000
	// MaxTokenBytes bounds encoded continuation and pagination tokens.
	MaxTokenBytes = 16 << 10
	// DefaultReadBytes bounds the raw journal bytes read in one bounded pass.
	DefaultReadBytes = 4 << 20
)

// Host supplies live controller ownership/ancestry snapshots for one activity
// read. Implementations own all locking; nil denotes no delegate controller
// (either a retained read or a ToolsOnly live ACP session).
type Host interface {
	// SnapshotOwners captures live controller ownership/ancestry and delegate
	// summary facts in one lock acquisition. watches=true includes all child
	// sessions that can physically hold receiver watches.
	SnapshotOwners(watches bool) OwnerSnapshot
}

// LiveObserver supplies point-in-time live job and watch observations for one
// activity read. Implementations own all locking; nil denotes a purely retained
// read with no resident session host.
type LiveObserver interface {
	LiveJob(owner, jobID, ownerRef string) (appwire.JobActivityJob, bool)
	LiveWatch(owner, watchID string) LiveWatchObservation
	LiveWatchCount(owner, watchID string) (proven, completed bool)
}

// OwnerSnapshot is the lock-free snapshot returned by Host.SnapshotOwners.
type OwnerSnapshot struct {
	AncestryKnown        bool
	Owners               map[string]bool
	SourceOwners         map[string]bool
	NewSources           map[string]uint64
	Admission            uint64
	Delegates            appwire.SessionActivityCounts
	ActiveDelegatePrefix *int
	DelegatesReady       bool
}

// LiveWatchObservation carries a live watch status or ended-watch history.
type LiveWatchObservation struct {
	Found      bool
	Live       *appwire.EvenerWatchInfo
	Deliveries int
	EndReason  string
}

// ReadDeps holds the immutable inputs and index state for one activity read.
type ReadDeps struct {
	StateDir        string
	RootID          string
	Scope           appwire.SessionActivityScope
	Context         appwire.SessionActivityContext
	Index           *Index
	Revision        *atomic.Uint64
	Host            Host
	Live            LiveObserver
	Budget          int
	Bytes           int64
	WatchHistoryCap int
	FormatWatch     func(*watch.Snapshot) appwire.EvenerWatchInfo
	HasLiveTree     bool
	ScanCalls       *uint64
	initialized     bool
}

// NormalizeParams validates and normalizes a session-activity ref, scope, and limit.
func NormalizeParams(ref string, scope appwire.SessionActivityScope, limit int) (string, appwire.SessionActivityScope, int, error) {
	project, id, err := transcriptsearch.DecodeRef(ref)
	if err != nil || project != "" || schema.ValidateSessionID(id) != nil {
		return "", scope, 0, appwire.InvalidParams("explicit resolved local session ref required")
	}
	if scope == "" {
		scope = appwire.SessionActivityScopeSession
	}
	if scope != appwire.SessionActivityScopeSession && scope != appwire.SessionActivityScopeSubtree {
		return "", scope, 0, appwire.InvalidParams("invalid session activity scope")
	}
	if limit < 0 {
		return "", scope, 0, appwire.InvalidParams("negative session activity limit")
	}
	if limit == 0 {
		limit = 50
	}
	return id, scope, min(limit, 200), nil
}

// SourceCurrent reports whether a completely folded journal still ends where the fold did.
func SourceCurrent(path string, source *Source) bool {
	info, err := os.Stat(path)
	if source.Info == nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return err == nil && filecheck.JournalUnchangedAtEOF(source.Info, info, source.Offset)
}

func (d *ReadDeps) ensureDefaults() {
	if d.initialized {
		return
	}
	if d.Budget == 0 {
		d.Budget = MaxWorkUnits
	}
	if d.Bytes == 0 {
		d.Bytes = DefaultReadBytes
	}
	d.initialized = true
}

func (d *ReadDeps) delegatePath() string {
	return schema.SessionDelegateJournalPath(d.StateDir, d.RootID)
}

func (d *ReadDeps) currentRevision() uint64 {
	if d.Revision == nil {
		return 0
	}
	return d.Revision.Load()
}

func (d *ReadDeps) retainedDelegatesCurrent() bool {
	if !d.Index.DelegateComplete {
		return false
	}
	return SourceCurrent(d.delegatePath(), &d.Index.DelegateSource)
}

func (d *ReadDeps) retainedOwners() map[string]bool {
	if d.Scope == appwire.SessionActivityScopeSession {
		return map[string]bool{d.Context.SessionID: true}
	}
	return SubtreeOwners(d.Index.Delegates, d.Context.SessionID)
}

// expireRetainedJobs withdraws completeness from each folded job source whose
// file has changed. Without a controller another process may write the journals,
// and nothing raises this index's revision when it does.
func (d *ReadDeps) expireRetainedJobs(owners map[string]bool) {
	if d.Host != nil {
		return
	}
	for owner := range owners {
		source := d.Index.Jobs[owner]
		if source != nil && source.Complete && !SourceCurrent(filepath.Join(schema.SessionWorkDir(d.StateDir, owner), "jobs.jsonl"), &source.Source) {
			source.Complete = false
		}
	}
}

// AdvanceDelegates folds one bounded step of the root's delegate journal when
// the read is not backed by a live controller.
func (d *ReadDeps) AdvanceDelegates(ctx context.Context) (bool, error) {
	d.ensureDefaults()
	if d.Host != nil {
		return true, nil
	}
	index := d.Index
	path := d.delegatePath()
	if d.Bytes <= 128 {
		return false, nil
	}
	d.Bytes -= int64(len(index.DelegateSource.Tail))
	info, err := index.CheckSource(path, &index.DelegateSource, nil)
	if err != nil {
		return false, err
	}
	if info == nil {
		index.DelegateComplete = true
		return true, nil
	}
	if index.DelegateComplete && index.DelegateCursor.Journal.Offset == info.Size() {
		return true, nil
	}
	if d.Budget == 0 || d.Bytes <= 128 {
		return false, nil
	}
	reserved := false
	if len(index.DelegatePending) == 0 {
		before := index.DelegateCursor.Journal.Offset
		cursor := index.DelegateCursor
		if d.ScanCalls != nil {
			*d.ScanCalls++
		}
		events, complete, scanErr := delegatestore.ReadPage(ctx, path, &cursor, d.Bytes-128, d.Budget)
		if scanErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, SourceReadError("retained delegate journal unavailable", scanErr)
		}
		used := cursor.Journal.Offset - before
		if _, sourceErr := index.CheckSource(path, &index.DelegateSource, cursor.Journal.Info); sourceErr != nil {
			return false, sourceErr
		}
		index.RawBytes += uint64(cursor.Journal.ReadBytes)
		d.Bytes -= cursor.Journal.ReadBytes + 128
		d.Budget -= max(len(events), cursor.Journal.ReadLines)
		index.Progress += uint64(used) + uint64(len(events))
		if err := index.AcceptDelegatePage(path, cursor, events, complete); err != nil {
			return false, err
		}
		if !complete && used == 0 && len(events) == 0 {
			return false, SourceUnavailable("retained delegate journal append incomplete")
		}
		reserved = true
	}
	return index.FoldDelegates(ctx, &d.Budget, reserved)
}

func (d *ReadDeps) admissionOfRetained(delegateID string) uint64 {
	return uint64(max(0, d.Index.DelegateOffsets[delegateID]))
}

// Summary computes scoped counts from live authority or warm indexes.
func (d *ReadDeps) Summary(ctx context.Context) (appwire.SessionActivitySummary, error) {
	d.ensureDefaults()
	result := appwire.SessionActivitySummary{Context: d.Context, Scope: d.Scope}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	pageBudget := NewSummaryBudget(result)
	if pageBudget.Oversized() {
		return result, appwire.Unavailable("session activity summary context exceeds response budget")
	}
	if d.Host == nil && d.HasLiveTree {
		if _, err := d.AdvanceDelegates(ctx); err != nil {
			return result, err
		}
	}
	var (
		owners       map[string]bool
		sourceOwners map[string]bool
		newSources   map[string]uint64
	)
	if d.Host != nil {
		snap := d.Host.SnapshotOwners(false)
		if !snap.AncestryKnown {
			return result, nil
		}
		owners = snap.Owners
		sourceOwners = snap.SourceOwners
		newSources = snap.NewSources
		if snap.DelegatesReady {
			result.Delegates = snap.Delegates
			result.ActiveDelegatePrefix = snap.ActiveDelegatePrefix
		}
	} else {
		if !d.Context.AncestryKnown {
			return result, nil
		}
		owners = d.retainedOwners()
		if d.retainedDelegatesCurrent() {
			SummarizeDelegates(&result, d.Index.Delegates, d.Index.DelegateKeys, owners)
		}
		sourceOwners, newSources = d.Index.SummarySources(d.RootID, d.Index.Delegates, d.admissionOfRetained)
	}
	d.expireRetainedJobs(sourceOwners)
	var err error
	result.RefreshPending, result.Issues, err = d.refreshWarmSources(ctx, sourceOwners, newSources, &pageBudget)
	if err != nil {
		return result, err
	}
	// Counts and bounded recovery demand describe one observed revision.
	// An invalidation after this capture belongs to the next summary response.
	version := d.currentRevision()
	d.Index.SummarizeJobs(&result, version, d.Scope, sourceOwners, owners)
	result.Context.Epoch = d.Index.Epoch
	if d.Host == nil && !d.Index.DelegateComplete {
		result.Delegates = appwire.SessionActivityCounts{}
		result.ActiveDelegatePrefix = nil
	}
	// Receiver watches may be physically held by a descendant; their complete
	// counts require the same shared-root watch index used by the collection.
	result.Watches = appwire.SessionActivityCounts{Known: true}
	for owner := range sourceOwners {
		if !d.Index.JobSourceReady(owner, version) {
			result.Watches = appwire.SessionActivityCounts{}
			break
		}
		source := d.Index.Jobs[owner]
		for id, record := range source.Watches {
			selected, completed := source.SummarizeWatch(id, record, owner, owners)
			if !selected {
				continue
			}
			result.Watches.Total++
			if completed {
				result.Watches.Completed++
				continue
			}
			proven := false
			if d.Live != nil {
				var liveCompleted bool
				proven, liveCompleted = d.Live.LiveWatchCount(owner, id)
				if proven {
					if liveCompleted {
						result.Watches.Completed++
					} else {
						result.Watches.Active++
					}
				}
			}
			if !proven {
				result.Watches.Known = false
			}
		}
	}
	return result, nil
}

// PrepareDelegatesToken initializes the pagination token and advances retained
// delegate reconstruction when the read has no live controller.
func (d *ReadDeps) PrepareDelegatesToken(ctx context.Context, params appwire.SessionActivityListParams) (Token, *Walk, appwire.SessionDelegatesResponse, bool, error) {
	d.ensureDefaults()
	result := appwire.SessionDelegatesResponse{Context: d.Context, Scope: d.Scope}
	token, walk, err := d.Index.Token(params, appwire.SessionActivityResourceDelegates, d.Context.SessionID, MaxTokenBytes)
	if err != nil {
		return token, nil, result, false, err
	}
	if d.Host == nil {
		if err := walk.BindDelegateSource(d.RootID, d.delegatePath()); err != nil {
			return token, nil, result, false, err
		}
		complete, scanErr := d.AdvanceDelegates(ctx)
		if scanErr != nil {
			return token, nil, result, false, scanErr
		}
		if !complete || !d.Context.AncestryKnown {
			result.Page.NextCursor = d.Index.Encode(token)
			return token, nil, result, false, nil
		}
	}
	return token, walk, result, true, nil
}

// FinishDelegatesPage projects captured delegate candidates and encodes the
// response page budget and continuation cursor.
func (d *ReadDeps) FinishDelegatesPage(ctx context.Context, result appwire.SessionDelegatesResponse, token Token, candidates []DelegateCandidate, complete bool) (appwire.SessionDelegatesResponse, error) {
	pageBudget := NewPageBudget(result)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if candidate.Included {
			projected := candidate.Project()
			result.Delegates = append(result.Delegates, projected)
			// Reserve room for the opaque continuation; never consume an excluded row.
			if !pageBudget.Fits(projected, result) {
				result.Delegates = result.Delegates[:len(result.Delegates)-1]
				complete = false
				// Later captured rows must not change the excluded row's budget result.
				d.Budget = candidate.RemainingBudget
				break
			}
		}
		token.After = candidate.Key
	}
	result.Page.Complete = complete
	if !complete {
		if len(result.Delegates) == 0 && d.Budget > 0 {
			return result, appwire.Unavailable("session activity context exceeds response budget")
		}
		result.Page.NextCursor = d.Index.Encode(token)
	}
	return result, nil
}

// CaptureRetainedDelegates captures delegate candidates from the retained index.
func (d *ReadDeps) CaptureRetainedDelegates(ctx context.Context, params appwire.SessionActivityListParams, token Token, walk *Walk) ([]DelegateCandidate, bool, error) {
	return walk.CaptureDelegates(ctx, token, params.Limit, &d.Budget, DelegateSource{
		RootID:      d.RootID,
		State:       d.Index.Delegates,
		Keys:        d.Index.DelegateKeys,
		Admission:   uint64(max(0, d.Index.DelegateCursor.Journal.Offset)),
		AdmissionOf: d.admissionOfRetained,
		Observe: func(_ string, packet *delegatestore.TerminalPacket) DelegateObservation {
			return ObservePacketMetadata(packet)
		},
	})
}

func (d *ReadDeps) prepareSources(ctx context.Context, walk *Walk, watches bool) (bool, error) {
	if d.Host == nil {
		complete, err := d.AdvanceDelegates(ctx)
		if err != nil || !complete {
			return false, err
		}
	}
	if !d.Context.AncestryKnown {
		return false, nil
	}
	if !walk.SourcesReady {
		var (
			admission uint64
			owners    map[string]bool
		)
		if d.Host != nil {
			snap := d.Host.SnapshotOwners(watches)
			admission = snap.Admission
			owners = snap.Owners
		} else {
			admission = uint64(max(0, d.Index.DelegateCursor.Journal.Offset))
			owners = d.retainedOwners()
			if watches {
				owners = map[string]bool{d.RootID: true}
				for _, row := range d.Index.Delegates {
					if row != nil {
						owners[row.Descriptor.ChildSessionID] = true
					}
				}
			}
		}
		if err := d.Index.BindSources(walk, d.StateDir, owners, admission); err != nil {
			return false, err
		}
	}
	for walk.SourcePosition < len(walk.Owners) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		owner := walk.Owners[walk.SourcePosition]
		if !walk.UnavailableSources[owner] {
			ready, err := d.advanceJobs(ctx, owner, walk.Admission)
			if err != nil && !d.Index.ExcludeUnavailableSource(walk, owner, err) {
				return false, err
			}
			if err == nil && !ready {
				return false, nil
			}
		}
		walk.SourcePosition++
		d.Index.Progress++
	}
	walk.SourcePosition = 0
	return true, nil
}

// advanceJobs folds one bounded step of owner's journal. admission is recorded
// only when this call opens the fold.
func (d *ReadDeps) advanceJobs(ctx context.Context, owner string, admission uint64) (bool, error) {
	index := d.Index.JobSource(owner, admission)
	path := filepath.Join(schema.SessionWorkDir(d.StateDir, owner), "jobs.jsonl")
	version := d.currentRevision()
	if d.Bytes <= 128 {
		return false, nil
	}
	d.Bytes -= int64(len(index.Source.Tail))
	info, err := d.Index.CheckSource(path, &index.Source, nil)
	if err != nil {
		return false, err
	}
	if info == nil {
		index.Complete = true
		index.Established = true
		index.Version = version
		return true, nil
	}
	if index.Complete && index.Cursor.Journal.Offset == info.Size() {
		index.Version = version
		return true, nil
	}
	if d.Budget == 0 || d.Bytes <= 128 {
		return false, nil
	}
	reserved := false
	if len(index.Pending) == 0 {
		cursor := index.Cursor
		before := cursor.Journal.Offset
		if d.ScanCalls != nil {
			*d.ScanCalls++
		}
		events, complete, scanErr := jobstore.ReadPage(ctx, path, &cursor, d.Bytes-128, d.Budget)
		if scanErr != nil {
			// Failed scans do not publish cursor usage. Reserve the remaining
			// allowance so another source cannot exceed this request's budget.
			d.Bytes = 0
			d.Budget = 0
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, SourceReadError("retained job journal unavailable", scanErr)
		}
		used := cursor.Journal.Offset - before
		if _, sourceErr := d.Index.CheckSource(path, &index.Source, cursor.Journal.Info); sourceErr != nil {
			return false, sourceErr
		}
		d.Index.RawBytes += uint64(cursor.Journal.ReadBytes)
		d.Bytes -= cursor.Journal.ReadBytes + 128
		d.Budget -= max(len(events), cursor.Journal.ReadLines)
		d.Index.Progress += uint64(used) + uint64(len(events))
		if err := d.Index.AcceptJobPage(path, index, cursor, events, complete); err != nil {
			return false, err
		}
		if !complete && used == 0 && len(events) == 0 {
			return false, SourceUnavailable("retained job journal append incomplete")
		}
		reserved = true
	}
	return index.Fold(ctx, owner, version, &d.Budget, reserved, d.WatchHistoryCap)
}

// refreshWarmSources catches up only sources whose complete authority was
// already established, and the new descendants of such a source, whose journals
// hold nothing older than that authority. Source replacement retires that
// eligibility with the index.
func (d *ReadDeps) refreshWarmSources(ctx context.Context, owners map[string]bool, newSources map[string]uint64, pageBudget *PageBudget) (bool, []appwire.SessionActivityIssue, error) {
	var ordered []string
	for owner := range owners {
		if !d.Index.JobSourceNeedsRefresh(owner, d.currentRevision(), newSources) {
			continue
		}
		ordered = append(ordered, owner)
	}
	if len(ordered) == 0 {
		return false, nil, nil
	}
	slices.Sort(ordered)
	// Start after the previous admitted source so a growing journal cannot
	// consume every summary budget while another established source waits.
	start, found := slices.BinarySearch(ordered, d.Index.SummaryOwner)
	if found {
		start++
	}
	ordered = append(ordered[start:], ordered[:start]...)
	walk := &Walk{}
	for owner := range owners {
		walk.Owners = append(walk.Owners, owner)
	}
	pending := false
	for _, owner := range ordered {
		if !d.Index.JobSourceNeedsRefresh(owner, d.currentRevision(), newSources) {
			continue
		}
		if d.Budget == 0 || d.Bytes <= 128 {
			pending = true
			break
		}
		// Reserve a possible failure before probing; admit its bytes only if
		// this source is actually unavailable. The cursor stays at the last
		// attempted owner so the next pass starts with the unvisited source.
		candidate := *pageBudget
		issue := appwire.SessionActivityIssue{Ref: bucketref.RefFor("", owner), Code: "unavailable"}
		if !candidate.Fits(issue, nil) {
			if pageBudget.Empty() {
				return false, nil, appwire.Unavailable("session activity summary context and issue exceed response budget")
			}
			pending = true
			break
		}
		d.Index.SummaryOwner = owner
		complete, err := d.advanceJobs(ctx, owner, newSources[owner])
		if err != nil {
			// Source checks can fail before journal scanning spends allowance.
			// Failed scans already consume the remaining request budget.
			d.Budget = max(0, d.Budget-1)
			var wire appwire.WireError
			if errors.As(err, &wire) && d.Context.Epoch != d.Index.Epoch {
				return false, nil, nil
			}
			if d.Index.ExcludeUnavailableSource(walk, owner, err) {
				*pageBudget = candidate
				continue
			}
			return false, nil, err
		}
		pending = pending || !complete
	}
	return pending, walk.Issues, nil
}

// JobsPage pages shell jobs without reading their output.
func (d *ReadDeps) JobsPage(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	d.ensureDefaults()
	result := appwire.SessionJobsResponse{Context: d.Context, Scope: d.Scope}
	token, walk, err := d.Index.Token(params, appwire.SessionActivityResourceJobs, d.Context.SessionID, MaxTokenBytes)
	if err != nil {
		return result, err
	}
	complete, err := d.prepareSources(ctx, walk, false)
	if err != nil {
		return result, err
	}
	result.Page.Issues = append([]appwire.SessionActivityIssue(nil), walk.Issues...)
	pageBudget := NewPageBudget(result)
	if pageBudget.Oversized() {
		return result, appwire.Unavailable("session activity context and issues exceed response budget")
	}
	if !complete {
		result.Page.NextCursor = d.Index.Encode(token)
		return result, nil
	}
	d.Index.StartRows(walk, false)
	for d.Budget > 0 && len(result.Jobs) < params.Limit {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		owner, key, found := d.Index.NextKey(walk, token.After, false)
		if !found {
			result.Page.Complete = true
			break
		}
		d.Budget--
		record := d.Index.Job(walk, d.Scope, owner, key)
		if record == nil {
			token.After = key
			continue
		}
		ownerRef := bucketref.RefFor("", owner)
		var row appwire.JobActivityJob
		var live bool
		if d.Live != nil {
			row, live = d.Live.LiveJob(owner, key.ID, ownerRef)
		}
		if !live {
			row = jobview.ActivityJob(record, ownerRef)
		}
		row.OwnerSessionID = cmp.Or(row.OwnerSessionID, owner)
		row.Description = activitybound.Truncate(row.Description, activitybound.MaxDelegateProseRunes)
		row.Command = activitybound.Truncate(row.Command, activitybound.MaxDelegateProseRunes)
		row.Task = activitybound.Truncate(row.Task, activitybound.MaxDelegateProseRunes)
		row.Reason = activitybound.Truncate(row.Reason, activitybound.MaxDelegateProseRunes)
		result.Jobs = append(result.Jobs, row)
		if !pageBudget.Fits(row, result) {
			result.Jobs = result.Jobs[:len(result.Jobs)-1]
			if len(result.Jobs) == 0 {
				return result, appwire.Unavailable("session activity row exceeds response budget")
			}
			break
		}
		token.After = key
	}
	if !result.Page.Complete {
		if _, _, found := d.Index.NextKey(walk, token.After, false); !found {
			result.Page.Complete = true
		} else {
			result.Page.NextCursor = d.Index.Encode(token)
		}
	}
	result.Page.Complete = result.Page.Complete && len(result.Page.Issues) == 0
	return result, nil
}

// WatchesPage pages receiver-owned watches, including child-held sources.
func (d *ReadDeps) WatchesPage(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	d.ensureDefaults()
	result := appwire.SessionWatchesResponse{Context: d.Context, Scope: d.Scope}
	token, walk, err := d.Index.Token(params, appwire.SessionActivityResourceWatches, d.Context.SessionID, MaxTokenBytes)
	if err != nil {
		return result, err
	}
	complete, err := d.prepareSources(ctx, walk, true)
	if err != nil {
		return result, err
	}
	result.Page.Issues = append([]appwire.SessionActivityIssue(nil), walk.Issues...)
	pageBudget := NewPageBudget(result)
	if pageBudget.Oversized() {
		return result, appwire.Unavailable("session activity context and issues exceed response budget")
	}
	if !complete {
		result.Page.NextCursor = d.Index.Encode(token)
		return result, nil
	}
	d.Index.StartRows(walk, true)
	var owners map[string]bool
	if d.Host != nil {
		owners = d.Host.SnapshotOwners(false).Owners
	} else {
		owners = d.retainedOwners()
	}
	for d.Budget > 0 && len(result.Watches) < params.Limit {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		sourceOwner, key, found := d.Index.NextKey(walk, token.After, true)
		if !found {
			result.Page.Complete = true
			break
		}
		d.Budget--
		source := d.Index.Jobs[sourceOwner]
		record, receiver := walk.Watch(source, sourceOwner, key, owners)
		if record == nil {
			token.After = key
			continue
		}
		row := d.projectRetainedSessionWatch(sourceOwner, receiver, record, source)
		if d.Live != nil {
			obs := d.Live.LiveWatch(sourceOwner, key.ID)
			if obs.Live != nil {
				row.Watch = *obs.Live
				row.State = appwire.WatchState(row.Watch.Active)
			} else if obs.Found {
				row.Watch.Deliveries = max(row.Watch.Deliveries, obs.Deliveries)
				row.Watch.EndReason = activitybound.Truncate(obs.EndReason, activitybound.MaxDelegateProseRunes)
				row.Watch.Active = false
				row.State = appwire.SessionWatchStateEnded
			}
		}
		result.Watches = append(result.Watches, row)
		if !pageBudget.Fits(row, result) {
			result.Watches = result.Watches[:len(result.Watches)-1]
			if len(result.Watches) == 0 {
				return result, appwire.Unavailable("session activity row exceeds response budget")
			}
			break
		}
		token.After = key
	}
	if !result.Page.Complete {
		if _, _, found := d.Index.NextKey(walk, token.After, true); !found {
			result.Page.Complete = true
		} else {
			result.Page.NextCursor = d.Index.Encode(token)
		}
	}
	result.Page.Complete = result.Page.Complete && len(result.Page.Issues) == 0
	return result, nil
}

func (d *ReadDeps) projectRetainedSessionWatch(owner, receiver string, record *jobstore.WatchRecord, index *JobIndex) appwire.SessionWatch {
	target := record.Target
	if target == watch.Caller {
		target = "self"
	}
	condition := watch.Condition{}
	if snapshot := index.Configs[record.WatchID]; snapshot != nil {
		snapTarget := snapshot.Target
		if snapTarget == watch.Caller {
			snapTarget = "self"
		}
		target = snapTarget
		condition.OutputMatch = activitybound.Truncate(snapshot.OutputMatch, activitybound.MaxDelegateProseRunes)
		condition.ProgressIntervalMS = snapshot.ProgressIntervalMS
		condition.Note = activitybound.Truncate(snapshot.Note, activitybound.MaxDelegateProseRunes)
		condition.Events = snapshot.Events
		condition.TriggerEvery = snapshot.Every
		condition.WildcardEvents = slices.Contains(snapshot.Events, "*")
		if filter := snapshot.EventFilter; filter != nil {
			condition.EventFilter = &watch.EventFilter{ToolName: filter.ToolName, Status: filter.Status}
		}
		if snapshot.AfterSeconds > 0 {
			condition.Timer = true
			condition.OneShot = true
			condition.TimerSeconds = snapshot.AfterSeconds
		} else if snapshot.RepeatSeconds > 0 {
			condition.Timer = true
			condition.TimerSeconds = snapshot.RepeatSeconds
		}
	}
	retained := watch.Snapshot{
		Condition: condition,
		ID:        record.WatchID,
		Source:    record.Source,
		Target:    target,
		CreatedAt: index.Created[record.WatchID],
	}
	info := d.FormatWatch(&retained)
	info.SendTo = activitybound.Truncate(record.SendTo, activitybound.MaxLabelRunes)
	info.Active = false
	info.EndReason = activitybound.Truncate(record.EndReason, activitybound.MaxDelegateProseRunes)
	info.Deliveries = max(record.Deliveries, index.DeliveryCounts[record.WatchID])
	info.DeliveryTimes = append([]string(nil), index.DeliveryTimes[record.WatchID]...)
	for i := range info.Cadence {
		info.Cadence[i].DerivedNextFireAt = ""
	}
	state := appwire.SessionWatchStateUnknown
	if !record.Active {
		state = appwire.SessionWatchStateEnded
	}
	return appwire.SessionWatch{SourceRef: bucketref.RefFor("", owner), OwnerRef: bucketref.RefFor("", receiver), ReceiverRef: bucketref.RefFor("", receiver), State: state, Watch: info}
}
