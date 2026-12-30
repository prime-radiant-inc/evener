package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/transcriptsearch"

	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

type sessionActivityRead struct {
	context  appwire.SessionActivityContext
	scope    appwire.SessionActivityScope
	index    *sessionActivityIndex
	root     *Session
	stateDir string
	rootID   string
	budget   int
	bytes    int64
}

func normalizeSessionActivity(ref string, scope appwire.SessionActivityScope, limit int) (string, appwire.SessionActivityScope, int, error) {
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

// withActivityList opens one activity read for a list request, pages it and
// releases it. The live and retained entry points differ only in how they open.
func withActivityList[R any](
	ctx context.Context,
	params appwire.SessionActivityListParams,
	open func(context.Context, appwire.SessionActivityReadParams) (*sessionActivityRead, error),
	page func(*sessionActivityRead, context.Context, appwire.SessionActivityListParams) (R, error),
) (R, error) {
	var zero R
	_, scope, limit, err := normalizeSessionActivity(params.Ref, params.Scope, params.Limit)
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

func (s *Session) activityRead(ctx context.Context, params appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
	id, scope, _, err := normalizeSessionActivity(params.Ref, params.Scope, 0)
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
	read := &sessionActivityRead{scope: scope, index: index, root: root, stateDir: s.stateDir, rootID: rootID, budget: activityMaxWorkUnits, bytes: 4 << 20}
	// ReportPreview advertises the producer capability the push design gates the
	// no-read delegate merge on (appwire.SessionActivityContext.ReportPreview).
	read.context = appwire.SessionActivityContext{Ref: params.Ref, SessionID: id, RootRef: encodeRef("", rootID), Epoch: index.Epoch, Availability: "live", ReportPreview: true}
	if controller == nil {
		if id == rootID {
			read.context.AncestryKnown = true
			return read.withBoundedContext()
		}
		// Full-mode ACP root serving a delegated child's activity: populate
		// ancestry from the shared root delegates.jsonl and report live
		// availability only when the child currently has a resident host.
		rootTitle := activityRootTitle(root, s.stateDir, rootID)
		if _, err := read.advanceDelegates(ctx); err != nil {
			index.release()
			return nil, err
		}
		read.context.AncestryKnown = activityContextFromDelegates(&read.context, rootID, index.Delegates, rootTitle)
		if !read.context.AncestryKnown && index.DelegateComplete {
			index.release()
			return nil, appwire.Unavailable("delegate ancestry unavailable")
		}
		if read.runtime(id) == nil {
			read.context.Availability = "retained"
		}
		return read.withBoundedContext()
	}
	// The root row has no delegate descriptor to title from, so it is named the
	// way the activity tree names the root session: its own label. Computed
	// before the controller lock because the label reads the session's own
	// fields under s.mu. A root read names no ancestor, so it skips the read.
	rootTitle := ""
	if id != rootID {
		rootTitle = activityRootTitle(root, s.stateDir, rootID)
	}
	controller.mu.Lock()
	read.context.AncestryKnown = activityContextFromDelegates(&read.context, rootID, controller.durable, rootTitle)
	live := id == rootID
	if !live {
		if delegateID := read.context.DelegateID; delegateID != "" {
			live = controller.live[delegateID] != nil && controller.live[delegateID].runtime != nil
		}
	}
	controller.mu.Unlock()
	if !read.context.AncestryKnown {
		index.release()
		return nil, appwire.InvalidParams("session is outside the activity controller")
	}
	if !live {
		read.context.Availability = "retained"
	}
	return read.withBoundedContext()
}

// Breadcrumb identities stay intact; an unrepresentable context is an explicit
// source failure rather than an oversized response or a stagnant continuation.
func (read *sessionActivityRead) withBoundedContext() (*sessionActivityRead, error) {
	encoded, err := json.Marshal(read.context)
	if err != nil || len(encoded) > activityquery.EnvelopeLimit {
		read.index.release()
		return nil, appwire.Unavailable("session activity context exceeds response budget")
	}
	return read, nil
}

func retainedActivityRead(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
	id, scope, _, err := normalizeSessionActivity(params.Ref, params.Scope, 0)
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
	read := &sessionActivityRead{scope: scope, index: index, stateDir: stateDir, rootID: rootID, budget: activityMaxWorkUnits, bytes: 4 << 20}
	// The retained loader is a producer too, so it authors the same capability
	// the live read and the delegate frame carry.
	read.context = appwire.SessionActivityContext{Ref: params.Ref, SessionID: id, RootRef: encodeRef("", rootID), Epoch: index.Epoch, Availability: "retained", AncestryKnown: id == rootID, ReportPreview: true}
	if id != rootID {
		rootTitle := activityRootTitle(nil, stateDir, rootID)
		read.context.AncestryKnown = activityContextFromDelegates(&read.context, rootID, index.Delegates, rootTitle)
		if !read.context.AncestryKnown {
			_, err = read.advanceDelegates(ctx)
			if err != nil {
				index.release()
				return nil, err
			}
			read.context.AncestryKnown = activityContextFromDelegates(&read.context, rootID, index.Delegates, rootTitle)
			if !read.context.AncestryKnown && index.DelegateComplete {
				index.release()
				return nil, appwire.Unavailable("retained delegate ancestry unavailable")
			}
		}
	}

	return read.withBoundedContext()
}

// sessionSubtreeDelegateIDs lists, in id order, the delegates in sessionID's
// subtree: for a root its whole tree, for a subagent the delegates its own
// delegation chain reaches.
func sessionSubtreeDelegateIDs(state delegatestore.State, sessionID string) []string {
	owners := activityquery.SubtreeOwners(state, sessionID)
	var ids []string
	for id, row := range state {
		if row != nil && owners[activityquery.DelegateOwner(state, row)] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// activityRootTitle names the root ancestor row from the root session's own
// label. A root matching rootID reads its in-memory name; an absent root, or
// one whose id does not match, reads the persisted meta, so a retained read
// and a live read name the row alike.
func activityRootTitle(root *Session, stateDir, rootID string) string {
	if root != nil && root.ID() == rootID {
		return liveActivitySessionLabel(root)
	}
	meta, err := schema.LoadSessionMeta(stateDir, rootID)
	return activityLabelFromMeta(rootID, meta, err)
}

// Immutable Created descriptors prove lineage independently of status history.
//
// rootTitle names the root row; an empty one leaves its session id, the last
// resort every other session label shares.
func activityContextFromDelegates(result *appwire.SessionActivityContext, rootID string, state delegatestore.State, rootTitle string) bool {
	if result.SessionID == rootID {
		return true
	}
	target := result
	proven := *result
	result = &proven
	child := result.SessionID
	seen := make(map[string]bool)
	var chain []appwire.SessionActivityAncestor
	for child != rootID {
		if seen[child] {
			return false
		}
		seen[child] = true
		var aggregate *delegatestore.Aggregate
		for _, candidate := range state {
			if candidate != nil && candidate.Descriptor.ChildSessionID == child {
				aggregate = candidate
				break
			}
		}
		if aggregate == nil {
			return false
		}
		d := aggregate.Descriptor
		owner := activityquery.DelegateOwner(state, aggregate)
		if owner == "" {
			return false
		}
		if result.DelegateID == "" {
			result.DelegateID = aggregate.DelegateID
			result.DelegateName = activitybound.Truncate(d.Name, activityMaxLabelRunes)
			result.ParentRef = encodeRef("", owner)
		}
		parentDelegateID := d.ParentDelegateID
		chain = append(chain, appwire.SessionActivityAncestor{Ref: encodeRef("", owner), SessionID: owner, DelegateID: parentDelegateID, Title: activitybound.Truncate(owner, activityMaxLabelRunes)})
		if parentDelegateID != "" {
			parent := state[parentDelegateID]
			if parent == nil || parent.Descriptor.ChildSessionID != owner {
				return false
			}
			// An ancestor is titled from the parent descriptor's
			// Description, or its Task when none was recorded; an empty
			// title would push the display back onto the opaque session ref.
			chain[len(chain)-1].Title = activitybound.Truncate(cmp.Or(parent.Descriptor.Description, parent.Descriptor.Task), activityMaxLabelRunes)
			chain[len(chain)-1].DelegateName = activitybound.Truncate(parent.Descriptor.Name, activityMaxLabelRunes)
		} else if owner != rootID {
			return false
		}
		child = owner
	}
	slices.Reverse(chain)
	if rootTitle != "" {
		chain[0].Title = activitybound.Truncate(rootTitle, activityMaxLabelRunes)
	}
	result.Ancestors = chain
	*target = *result
	return true
}
func (read *sessionActivityRead) delegatePath() string {
	return schema.SessionDelegateJournalPath(read.stateDir, read.rootID)
}

// A daemon can resume a delegate without touching the hub's retained index.
// Only a collection read should fold the new records.
func (read *sessionActivityRead) retainedDelegatesCurrent() bool {
	if !read.index.DelegateComplete {
		return false
	}
	return sessionActivitySourceCurrent(read.delegatePath(), &read.index.DelegateSource)
}

// sessionActivitySourceCurrent reports whether a completely folded journal
// still ends where the fold did.
func sessionActivitySourceCurrent(path string, source *activityquery.Source) bool {
	info, err := os.Stat(path)
	if source.Info == nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return err == nil && journalUnchangedAtEOF(source.Info, info, source.Offset)
}

// expireRetainedJobs withdraws completeness from each folded job source whose
// file has changed. Without a controller another process may write the journals,
// and nothing raises this index's revision when it does.
func (read *sessionActivityRead) expireRetainedJobs(owners map[string]bool) {
	if read.index.controller != nil {
		return
	}
	for owner := range owners {
		source := read.index.Jobs[owner]
		if source != nil && source.Complete && !sessionActivitySourceCurrent(filepath.Join(jobsDir(read.stateDir, owner), "jobs.jsonl"), &source.Source) {
			source.Complete = false
		}
	}
}

func (read *sessionActivityRead) advanceDelegates(ctx context.Context) (bool, error) {
	if read.index.controller != nil {
		return true, nil
	}
	index := read.index
	path := read.delegatePath()
	if read.bytes <= 128 {
		return false, nil
	}
	read.bytes -= int64(len(index.DelegateSource.Tail))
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
	if read.budget == 0 || read.bytes <= 128 {
		return false, nil
	}
	reserved := false
	if len(index.DelegatePending) == 0 {
		before := index.DelegateCursor.Journal.Offset
		cursor := index.DelegateCursor
		index.scanCalls++
		events, complete, scanErr := delegatestore.ReadPage(ctx, path, &cursor, read.bytes-128, read.budget)
		if scanErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, activityquery.SourceReadError("retained delegate journal unavailable", scanErr)
		}
		used := cursor.Journal.Offset - before
		if _, sourceErr := index.CheckSource(path, &index.DelegateSource, cursor.Journal.Info); sourceErr != nil {
			return false, sourceErr
		}
		index.RawBytes += uint64(cursor.Journal.ReadBytes)
		read.bytes -= cursor.Journal.ReadBytes + 128
		read.budget -= max(len(events), cursor.Journal.ReadLines)
		index.Progress += uint64(used) + uint64(len(events))
		if err := index.AcceptDelegatePage(path, cursor, events, complete); err != nil {
			return false, err
		}
		if !complete && used == 0 && len(events) == 0 {
			return false, activityquery.SourceUnavailable("retained delegate journal append incomplete")
		}
		reserved = true
	}
	return index.FoldDelegates(ctx, &read.budget, reserved)
}

func (read *sessionActivityRead) state() delegatestore.State {
	if read.index.controller != nil {
		return read.index.controller.durable
	}
	return read.index.Delegates
}
func (read *sessionActivityRead) owners() map[string]bool {
	if read.scope == appwire.SessionActivityScopeSession {
		return map[string]bool{read.context.SessionID: true}
	}
	return activityquery.SubtreeOwners(read.state(), read.context.SessionID)
}

// ActivitySummary returns scoped counts from cheap live authority or warm indexes.
func (s *Session) ActivitySummary(ctx context.Context, params appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	read, err := s.activityRead(ctx, params)
	if err != nil {
		return appwire.SessionActivitySummary{}, err
	}
	defer read.index.release()
	return read.summary(ctx)
}

// LoadSessionActivitySummary reads retained context without badge-driven journal scans.
func LoadSessionActivitySummary(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
	read, err := retainedActivityRead(ctx, stateDir, sessionID, params)
	if err != nil {
		return appwire.SessionActivitySummary{}, err
	}
	defer read.index.release()
	return read.summary(ctx)
}
func (read *sessionActivityRead) summary(ctx context.Context) (appwire.SessionActivitySummary, error) {
	result := appwire.SessionActivitySummary{Context: read.context, Scope: read.scope}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	pageBudget := activityquery.NewSummaryBudget(result)
	if pageBudget.Oversized() {
		return result, appwire.Unavailable("session activity summary context exceeds response budget")
	}
	controller := read.index.controller
	if controller == nil && read.root != nil && read.root.cfg.ToolsOnly {
		if _, err := read.advanceDelegates(ctx); err != nil {
			return result, err
		}
	}
	if controller != nil {
		controller.mu.Lock()
	}
	if !read.context.AncestryKnown {
		if controller != nil {
			controller.mu.Unlock()
		}
		return result, nil
	}
	owners := read.owners()
	if controller != nil || read.retainedDelegatesCurrent() {
		result.Delegates.Known = true
		keys := read.index.DelegateKeys
		if controller != nil {
			keys = controller.activityKeys
		}
		state := read.state()
		prefix := 0
		for _, key := range slices.Backward(keys) {
			row := state[key.ID]
			if row != nil && owners[activityquery.DelegateOwner(state, row)] {
				result.Delegates.Total++
				if !delegateRunTerminal(row.LatestOutcome, row.CurrentRunOpen) {
					result.Delegates.Active++
					prefix = result.Delegates.Total
				} else if activityDelegateOutcome(string(row.LatestOutcome.Status)) == "failure" {
					result.Delegates.Failed++
				} else {
					result.Delegates.Completed++
				}
			}
		}
		result.ActiveDelegatePrefix = &prefix
	}
	if controller != nil {
		controller.mu.Unlock()
	}
	// Receiver watches can be held by any physical descendant source.
	sourceOwners := map[string]bool{read.rootID: true}
	if controller != nil {
		controller.mu.Lock()
	}
	for _, row := range read.state() {
		if row != nil {
			sourceOwners[row.Descriptor.ChildSessionID] = true
		}
	}
	newSources := read.newSources()
	if controller != nil {
		controller.mu.Unlock()
	}
	read.expireRetainedJobs(sourceOwners)
	var err error
	result.RefreshPending, result.Issues, err = read.refreshWarmSources(ctx, sourceOwners, newSources, &pageBudget)
	if err != nil {
		return result, err
	}
	// Counts and bounded recovery demand describe one observed revision.
	// An invalidation after this capture belongs to the next summary response.
	version := read.index.revision.Load()
	unavailable := make(map[string]bool, len(result.Issues))
	for _, issue := range result.Issues {
		unavailable[issue.Ref] = true
	}
	for owner := range sourceOwners {
		source := read.index.Jobs[owner]
		if source != nil && source.Established && (!source.Complete || source.Version != version) && !unavailable[encodeRef("", owner)] {
			result.RefreshPending = true
		}
	}
	result.Context.Epoch = read.index.Epoch
	if controller == nil && !read.index.DelegateComplete {
		result.Delegates = appwire.SessionActivityCounts{}
		result.ActiveDelegatePrefix = nil
	}
	// A source that is neither established nor new has no authority to count from.
	result.Jobs.Known = true
	for owner := range owners {
		index := read.index.Jobs[owner]
		if index == nil || !index.Complete || index.Version != version {
			result.Jobs = appwire.SessionActivityCounts{}
			break
		}
		for _, job := range index.Jobs {
			if !activityquery.JobEligible(job) || !read.index.ShowsJob(read.scope, owner, job, func(id string) bool { return owners[id] }) {
				continue
			}
			terminal, outcome := activityOutcome(job.Status)
			result.Jobs.Total++
			if !terminal {
				result.Jobs.Active++
			} else if outcome == "failure" {
				result.Jobs.Failed++
			} else {
				result.Jobs.Completed++
			}
		}
	}
	// Receiver watches may be physically held by a descendant; their complete
	// counts require the same shared-root watch index used by the collection.
	result.Watches = appwire.SessionActivityCounts{Known: true}
	for owner := range sourceOwners {
		source := read.index.Jobs[owner]
		if source == nil || !source.Complete || source.Version != version {
			result.Watches = appwire.SessionActivityCounts{}
			break
		}
		for id, record := range source.Watches {
			receiver := record.ReceiverSessionID
			if receiver == "" {
				receiver = owner
			}
			if !owners[receiver] || (!record.Active && !slices.Contains(source.Ended, id)) {
				continue
			}
			result.Watches.Total++
			if !record.Active {
				result.Watches.Completed++
				continue
			}
			proven := false
			if runtime := read.runtime(owner); runtime != nil && runtime.jobManager != nil {
				jm := runtime.jobManager
				jm.mu.Lock()
				for _, cfg := range jm.watches {
					if cfg != nil && cfg.watchID == id {
						proven = true
						if watchOneShotHasFired(cfg) {
							result.Watches.Completed++
						} else {
							result.Watches.Active++
						}
						break
					}
				}
				// A timer that ended in memory can still owe its end record.
				if !proven && slices.ContainsFunc(jm.watchHistory, func(h watchHistoryEntry) bool { return h.id == id }) {
					proven = true
					result.Watches.Completed++
				}
				jm.mu.Unlock()
			}
			if !proven {
				result.Watches.Known = false
			}

		}
	}
	return result, nil
}
