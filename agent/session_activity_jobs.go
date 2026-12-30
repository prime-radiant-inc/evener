package agent

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/activitybound"

	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

// ListActivityJobs pages shell jobs without reading their output.
func (s *Session) ListActivityJobs(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	return withActivityList(ctx, params, s.activityRead, (*sessionActivityRead).jobsPage)
}

// LoadSessionActivityJobs pages fully folded retained shell state.
func LoadSessionActivityJobs(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	return withActivityList(ctx, params, func(ctx context.Context, read appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
		return retainedActivityRead(ctx, stateDir, sessionID, read)
	}, (*sessionActivityRead).jobsPage)
}
func (read *sessionActivityRead) runtime(id string) *Session {
	if read.root == nil {
		return nil
	}
	if id == read.rootID {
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
func (read *sessionActivityRead) prepareSources(ctx context.Context, walk *activityquery.Walk, watches bool) (bool, error) {
	if read.index.controller == nil {
		complete, err := read.advanceDelegates(ctx)
		if err != nil || !complete {
			return false, err
		}
	}
	if !read.context.AncestryKnown {
		return false, nil
	}
	if !walk.SourcesReady {
		controller := read.index.controller
		if controller != nil {
			controller.mu.Lock()
		}
		admission := read.latestAdmission()
		owners := read.owners()
		if watches {
			owners = map[string]bool{read.rootID: true}
			for _, row := range read.state() {
				if row != nil {
					owners[row.Descriptor.ChildSessionID] = true
				}
			}
		}
		if controller != nil {
			controller.mu.Unlock()
		}
		if err := read.index.BindSources(walk, read.stateDir, owners, admission); err != nil {
			return false, err
		}
	}
	for walk.SourcePosition < len(walk.Owners) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		owner := walk.Owners[walk.SourcePosition]
		if !walk.UnavailableSources[owner] {
			ready, err := read.advanceJobs(ctx, owner, walk.Admission)
			if err != nil && !read.index.ExcludeUnavailableSource(walk, owner, err) {
				return false, err
			}
			if err == nil && !ready {
				return false, nil
			}
		}
		walk.SourcePosition++
		read.index.Progress++
	}
	walk.SourcePosition = 0
	return true, nil
}

// advanceJobs folds one bounded step of owner's journal. admission is recorded
// only when this call opens the fold.
func (read *sessionActivityRead) advanceJobs(ctx context.Context, owner string, admission uint64) (bool, error) {
	index := read.index.JobSource(owner, admission)
	path := filepath.Join(jobsDir(read.stateDir, owner), "jobs.jsonl")
	version := read.index.revision.Load()
	if read.bytes <= 128 {
		return false, nil
	}
	read.bytes -= int64(len(index.Source.Tail))
	info, err := read.index.CheckSource(path, &index.Source, nil)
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
	if read.budget == 0 || read.bytes <= 128 {
		return false, nil
	}
	reserved := false
	if len(index.Pending) == 0 {
		cursor := index.Cursor
		before := cursor.Journal.Offset
		read.index.scanCalls++
		events, complete, scanErr := jobstore.ReadPage(ctx, path, &cursor, read.bytes-128, read.budget)
		if scanErr != nil {
			// Failed scans do not publish cursor usage. Reserve the remaining
			// allowance so another source cannot exceed this request's budget.
			read.bytes = 0
			read.budget = 0
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, activityquery.SourceReadError("retained job journal unavailable", scanErr)
		}
		used := cursor.Journal.Offset - before
		if _, sourceErr := read.index.CheckSource(path, &index.Source, cursor.Journal.Info); sourceErr != nil {
			return false, sourceErr
		}
		read.index.RawBytes += uint64(cursor.Journal.ReadBytes)
		read.bytes -= cursor.Journal.ReadBytes + 128
		read.budget -= max(len(events), cursor.Journal.ReadLines)
		read.index.Progress += uint64(used) + uint64(len(events))
		if err := read.index.AcceptJobPage(path, index, cursor, events, complete); err != nil {
			return false, err
		}
		if !complete && used == 0 && len(events) == 0 {
			return false, activityquery.SourceUnavailable("retained job journal append incomplete")
		}
		reserved = true
	}
	return index.Fold(ctx, owner, version, &read.budget, reserved, watchHistoryCap)
}

// latestAdmission is the newest delegate admission this read can see. The caller
// holds the controller's lock when there is one.
func (read *sessionActivityRead) latestAdmission() uint64 {
	if controller := read.index.controller; controller != nil {
		return controller.activityAdmission
	}
	return uint64(max(0, read.index.DelegateCursor.Journal.Offset))
}

func (read *sessionActivityRead) admissionOf(delegateID string) uint64 {
	if controller := read.index.controller; controller != nil {
		return controller.activityAdmissions[delegateID]
	}
	return uint64(max(0, read.index.DelegateOffsets[delegateID]))
}

// newSources names the unestablished descendants whose whole journal is newer
// than an established source above them, with the admission that source was
// opened at. A source opened after its own branch was admitted proves nothing
// about that branch, so the climb goes on to the sources above it. A branch below an unestablished older descendant is not new: its
// ancestor's journal still has no complete authority. The caller holds the
// controller's lock when there is one.
func (read *sessionActivityRead) newSources() map[string]uint64 {
	type membership struct {
		parent    string
		admission uint64
	}
	state := read.state()
	members := make(map[string]membership, len(state))
	for id, row := range state {
		if row != nil {
			members[row.Descriptor.ChildSessionID] = membership{parent: activityquery.DelegateOwner(state, row), admission: read.admissionOf(id)}
		}
	}
	established := func(owner string) *activityquery.JobIndex {
		if source := read.index.Jobs[owner]; source != nil && source.Established {
			return source
		}
		return nil
	}
	found := make(map[string]uint64)
	for owner := range members {
		if established(owner) != nil {
			continue
		}
		current := owner
		for range members {
			member, ok := members[current]
			if !ok {
				break
			}
			if source := established(member.parent); source != nil && member.admission > source.Admission {
				found[owner] = source.Admission
				break
			}
			current = member.parent
		}
	}
	return found
}

// Summary demand catches up only sources whose complete authority was already
// established, and the new descendants of such a source, whose journals hold
// nothing older than that authority. Source replacement retires that
// eligibility with the index.
func (read *sessionActivityRead) refreshWarmSources(ctx context.Context, owners map[string]bool, newSources map[string]uint64, pageBudget *activityquery.PageBudget) (bool, []appwire.SessionActivityIssue, error) {
	settled := func(owner string) bool {
		source := read.index.Jobs[owner]
		if source == nil || !source.Established {
			_, isNew := newSources[owner]
			return !isNew
		}
		return source.Complete && source.Version == read.index.revision.Load()
	}
	var ordered []string
	for owner := range owners {
		if settled(owner) {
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
	start, found := slices.BinarySearch(ordered, read.index.SummaryOwner)
	if found {
		start++
	}
	ordered = append(ordered[start:], ordered[:start]...)
	walk := &activityquery.Walk{}
	for owner := range owners {
		walk.Owners = append(walk.Owners, owner)
	}
	pending := false
	for _, owner := range ordered {
		if settled(owner) {
			continue
		}
		if read.budget == 0 || read.bytes <= 128 {
			pending = true
			break
		}
		// Reserve a possible failure before probing; admit its bytes only if
		// this source is actually unavailable. The cursor stays at the last
		// attempted owner so the next pass starts with the unvisited source.
		candidate := *pageBudget
		issue := appwire.SessionActivityIssue{Ref: encodeRef("", owner), Code: "unavailable"}
		if !candidate.Fits(issue, nil) {
			if pageBudget.Empty() {
				return false, nil, appwire.Unavailable("session activity summary context and issue exceed response budget")
			}
			pending = true
			break
		}
		read.index.SummaryOwner = owner
		complete, err := read.advanceJobs(ctx, owner, newSources[owner])
		if err != nil {
			// Source checks can fail before journal scanning spends allowance.
			// Failed scans already consume the remaining request budget.
			read.budget = max(0, read.budget-1)
			var wire appwire.WireError
			if errors.As(err, &wire) && read.context.Epoch != read.index.Epoch {
				return false, nil, nil
			}
			if read.index.ExcludeUnavailableSource(walk, owner, err) {
				*pageBudget = candidate
				continue
			}
			return false, nil, err
		}
		pending = pending || !complete
	}
	return pending, walk.Issues, nil
}

func (read *sessionActivityRead) jobsPage(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
	result := appwire.SessionJobsResponse{Context: read.context, Scope: read.scope}
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceJobs, read.context.SessionID, activityMaxTokenBytes)
	if err != nil {
		return result, err
	}
	complete, err := read.prepareSources(ctx, walk, false)
	if err != nil {
		return result, err
	}
	result.Page.Issues = append([]appwire.SessionActivityIssue(nil), walk.Issues...)
	pageBudget := activityquery.NewPageBudget(result)
	if pageBudget.Oversized() {
		return result, appwire.Unavailable("session activity context and issues exceed response budget")
	}
	if !complete {
		result.Page.NextCursor = read.index.Encode(token)
		return result, nil
	}
	read.index.StartRows(walk, false)
	for read.budget > 0 && len(result.Jobs) < params.Limit {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		owner, key, found := read.index.NextKey(walk, token.After, false)
		if !found {
			result.Page.Complete = true
			break
		}
		read.budget--
		record := read.index.Job(walk, read.scope, owner, key)
		if record == nil {
			token.After = key
			continue
		}
		// OwnerRef names the journal that answers for the row, which for a
		// forwarded copy is its holder; OwnerSessionID names who ran the job.
		row := projectActivityJob(record, encodeRef("", owner))
		if runtime := read.runtime(owner); runtime != nil && runtime.jobManager != nil {
			jm := runtime.jobManager
			jm.mu.Lock()
			if running := jm.running[key.ID]; running != nil && running.durableStarted {
				row = projectActivityJob(running.rec, encodeRef("", owner))
				if running.output != nil {
					row.OutputBytes = running.output.Len()
					row.HasOutput = row.OutputBytes > 0 || row.HasOutput
				}
			}
			jm.mu.Unlock()
		}
		row.OwnerSessionID = cmp.Or(row.OwnerSessionID, owner)
		row.Description = activitybound.Truncate(row.Description, activityMaxDelegateProseRunes)
		row.Command = activitybound.Truncate(row.Command, activityMaxDelegateProseRunes)
		row.Task = activitybound.Truncate(row.Task, activityMaxDelegateProseRunes)
		row.Reason = activitybound.Truncate(row.Reason, activityMaxDelegateProseRunes)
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
		if _, _, found := read.index.NextKey(walk, token.After, false); !found {
			result.Page.Complete = true
		} else {
			result.Page.NextCursor = read.index.Encode(token)
		}
	}
	result.Page.Complete = result.Page.Complete && len(result.Page.Issues) == 0
	return result, nil
}
