package agent

import (
	"context"
	"slices"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/appwire"
)

// ListActivityWatches pages receiver-owned watches, including child-held sources.
func (s *Session) ListActivityWatches(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	return withActivityList(ctx, params, s.activityRead, (*sessionActivityRead).watchesPage)
}

// LoadSessionActivityWatches distinguishes retained registration from proven armed state.
func LoadSessionActivityWatches(ctx context.Context, stateDir, sessionID string, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	return withActivityList(ctx, params, func(ctx context.Context, read appwire.SessionActivityReadParams) (*sessionActivityRead, error) {
		return retainedActivityRead(ctx, stateDir, sessionID, read)
	}, (*sessionActivityRead).watchesPage)
}
func (read *sessionActivityRead) watchesPage(ctx context.Context, params appwire.SessionActivityListParams) (appwire.SessionWatchesResponse, error) {
	result := appwire.SessionWatchesResponse{Context: read.context, Scope: read.scope}
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceWatches, read.context.SessionID, activityMaxTokenBytes)
	if err != nil {
		return result, err
	}
	complete, err := read.prepareSources(ctx, walk, true)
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
	read.index.StartRows(walk, true)
	controller := read.index.controller
	if controller != nil {
		controller.mu.Lock()
	}
	owners := read.owners()
	if controller != nil {
		controller.mu.Unlock()
	}
	for read.budget > 0 && len(result.Watches) < params.Limit {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		sourceOwner, key, found := read.index.NextKey(walk, token.After, true)
		if !found {
			result.Page.Complete = true
			break
		}
		read.budget--
		source := read.index.Jobs[sourceOwner]
		record, receiver := walk.Watch(source, sourceOwner, key, owners)
		if record == nil {
			token.After = key
			continue
		}
		row := projectRetainedSessionWatch(sourceOwner, receiver, record, source)
		if runtime := read.runtime(sourceOwner); runtime != nil && runtime.jobManager != nil {
			live, history := runtime.jobManager.observeWatchByID(key.ID)
			if live != nil {
				row.Watch = watchInfoFromStatus(watchStatusInfo(live))
				row.State = appwire.WatchState(row.Watch.Active)
			}
			for i := range history {
				row.Watch.Deliveries = max(row.Watch.Deliveries, history[i].Deliveries)
				row.Watch.EndReason = activitybound.Truncate(history[i].EndReason, activityMaxDelegateProseRunes)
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
		if _, _, found := read.index.NextKey(walk, token.After, true); !found {
			result.Page.Complete = true
		} else {
			result.Page.NextCursor = read.index.Encode(token)
		}
	}
	result.Page.Complete = result.Page.Complete && len(result.Page.Issues) == 0
	return result, nil
}
func projectRetainedSessionWatch(owner, receiver string, record *jobstore.WatchRecord, index *activityquery.JobIndex) appwire.SessionWatch {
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
		condition.OutputMatch = activitybound.Truncate(snapshot.OutputMatch, activityMaxDelegateProseRunes)
		condition.ProgressIntervalMS = snapshot.ProgressIntervalMS
		condition.Note = activitybound.Truncate(snapshot.Note, activityMaxDelegateProseRunes)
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
	info := watchInfoFromStatus(watchStatusInfo(&retained))
	info.SendTo = activitybound.Truncate(record.SendTo, activityMaxLabelRunes)
	info.Active = false
	info.EndReason = activitybound.Truncate(record.EndReason, activityMaxDelegateProseRunes)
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
func watchInfoFromStatus(status WatchStatusInfo) appwire.EvenerWatchInfo {
	target := status.Target
	if target == watch.Caller {
		target = "self"
	}
	result := appwire.EvenerWatchInfo{ID: status.ID, Source: activitybound.Truncate(status.Source, activityMaxLabelRunes), Target: activitybound.Truncate(target, activityMaxLabelRunes), SendTo: activitybound.Truncate(status.SendTo, activityMaxLabelRunes), Note: activitybound.Truncate(status.Note, activityMaxDelegateProseRunes), OutputMatch: activitybound.Truncate(status.OutputMatch, activityMaxDelegateProseRunes), Events: append([]string(nil), status.Events...), WildcardEvents: status.WildcardEvents, Deliveries: status.Deliveries, DeliveryTimes: append([]string(nil), status.DeliveryTimes...), CreatedAt: status.CreatedAt, Active: status.Active, EndReason: activitybound.Truncate(status.EndReason, activityMaxDelegateProseRunes)}
	for _, cadence := range status.Cadence {
		result.Cadence = append(result.Cadence, appwire.EvenerWatchCadence{Kind: cadence.Kind, Seconds: cadence.Seconds, DerivedNextFireAt: cadence.DerivedNextFireAt, Every: cadence.Every, Filter: activitybound.Truncate(cadence.Filter, activityMaxLabelRunes)})
	}
	return result
}
