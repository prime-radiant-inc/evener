package agent

import (
	"context"
	"encoding/json"
	"time"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
)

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
	result := appwire.SessionDelegatesResponse{Context: read.context, Scope: read.scope}
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceDelegates, read.context.SessionID, activityMaxTokenBytes)
	if err != nil {
		return result, err
	}
	controller := read.index.controller
	if controller == nil {
		if err := walk.BindDelegateSource(read.rootID, read.delegatePath()); err != nil {
			return result, err
		}
		complete, scanErr := read.advanceDelegates(ctx)
		if scanErr != nil {
			return result, scanErr
		}
		if !complete || !read.context.AncestryKnown {
			result.Page.NextCursor = read.index.Encode(token)
			return result, nil
		}
	}
	candidates, complete, err := read.captureDelegateCandidates(ctx, params, token, walk)
	if err != nil {
		return result, err
	}
	pageBudget := activityquery.NewPageBudget(result)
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
				read.budget = candidate.RemainingBudget
				break
			}
		}
		token.After = candidate.Key
	}
	result.Page.Complete = complete
	if !complete {
		if len(result.Delegates) == 0 && read.budget > 0 {
			return result, appwire.Unavailable("session activity context exceeds response budget")
		}
		result.Page.NextCursor = read.index.Encode(token)
	}
	return result, nil
}

// Capture bounded row facts and the immutable settled packet together. Report
// decoding and response byte admission happen after releasing the controller.
func (read *sessionActivityRead) captureDelegateCandidates(ctx context.Context, params appwire.SessionActivityListParams, token activityquery.Token, walk *activityquery.Walk) ([]activityquery.DelegateCandidate, bool, error) {
	controller := read.index.controller
	if controller != nil {
		controller.mu.Lock()
		defer controller.mu.Unlock()
	}
	keys := read.index.DelegateKeys
	if controller != nil {
		keys = controller.activityKeys
	}
	return walk.CaptureDelegates(ctx, token, params.Limit, &read.budget, activityquery.DelegateSource{
		RootID:      read.rootID,
		State:       read.state(),
		Keys:        keys,
		Admission:   read.latestAdmission(),
		AdmissionOf: read.admissionOf,
		Observe:     controller.observeActivityDelegateLocked,
	})
}

// Retained reads have no controller but share the full terminal packet schema
// with live reads. Only a locked controller can supply the clock, intent and hold.
func (controller *delegateTreeController) observeActivityDelegateLocked(id string, aggregate *delegatestore.Aggregate, row *appwire.SessionDelegate) {
	if packet := aggregate.LatestPacket; packet != nil && len(packet.Metadata) <= activityMaxDelegatePayloadBytes {
		var metadata delegateTerminalPacketMetadata
		if json.Unmarshal(packet.Metadata, &metadata) == nil {
			row.Usage = activityUsageFromCumulative(metadata.CumulativeUsage)
			if wt := metadata.Worktree; wt != nil {
				row.Worktree = &appwire.JobActivityWorktree{Path: activitybound.Truncate(wt.Path, activityMaxDelegateProseRunes), Branch: activitybound.Truncate(wt.Branch, activityMaxLabelRunes), HeadSHA: activitybound.Truncate(wt.HeadSHA, activityMaxLabelRunes), Ahead: wt.Ahead, Dirty: wt.Dirty}
			}
		}
	}
	if controller == nil {
		return
	}
	if live := controller.live[id]; live != nil {
		if live.activityAt.After(aggregate.LatestActivityAt) {
			row.LatestActivityAt = live.activityAt.UTC().Format(time.RFC3339Nano)
		}
		// Reads and pushed frames must agree on which intent to show.
		row.LatestIntent = delegateDisplayIntent(live.intent, row.LatestIntent)
	}
	// Only a finalization hold makes the delegate wait. Job and descendant
	// counts alone also match a delegate still working in the background.
	sample, sequence := controller.drainHoldForDelegateLocked(id)
	// The sequence rides even a cleared hold so a client can distinguish a
	// clearing from an older sample arriving late.
	row.HoldSequence = sequence
	if sample.heldJobs {
		row.DrainHeldByJobs = true
		row.RunningJobCount = sample.jobCount
		if !sample.oldestJob.IsZero() {
			row.OldestRunningJobStartedAt = sample.oldestJob.UTC().Format(time.RFC3339Nano)
		}
	}
	if sample.heldSubagents {
		row.DrainHeldBySubagents = true
		row.RunningSubagentCount = sample.subagentCount
	}
}
