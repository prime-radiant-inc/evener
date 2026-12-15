package agent

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"time"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
)

func insertSessionActivityKey(keys []sessionActivityKey, key sessionActivityKey) []sessionActivityKey {
	at, found := slices.BinarySearchFunc(keys, key, sessionActivityKey.compare)
	if found {
		return keys
	}
	return slices.Insert(keys, at, key)
}
func deriveSessionActivityDelegateKeys(state delegatestore.State) []sessionActivityKey {
	keys := make([]sessionActivityKey, 0, len(state))
	for id, row := range state {
		if row != nil {
			keys = append(keys, sessionActivityCreationKey(row.CreatedAt, id))
		}
	}
	slices.SortFunc(keys, sessionActivityKey.compare)
	return keys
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
	result := appwire.SessionDelegatesResponse{Context: read.context, Scope: read.scope}
	token, walk, err := read.index.token(params, appwire.SessionActivityResourceDelegates, read.context.SessionID)
	if err != nil {
		return result, err
	}
	controller := read.index.controller
	if controller == nil {
		if _, ok := walk.Cutoffs[read.rootID]; !ok {
			info, statErr := os.Stat(read.delegatePath())
			if statErr != nil && !os.IsNotExist(statErr) {
				return result, sessionActivitySourceReadError("delegate source unavailable", statErr)
			}
			if info != nil {
				walk.Cutoffs[read.rootID] = info.Size()
			} else {
				walk.Cutoffs[read.rootID] = 0
			}
		}
		complete, scanErr := read.advanceDelegates(ctx)
		if scanErr != nil {
			return result, scanErr
		}
		if !complete || !read.context.AncestryKnown {
			result.Page.NextCursor = read.index.encode(token)
			return result, nil
		}
	}
	candidates, complete, err := read.captureDelegateCandidates(ctx, params, token, walk)
	if err != nil {
		return result, err
	}
	pageBudget := newSessionActivityPageBudget(result)
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if candidate.included {
			projected := candidate.project()
			result.Delegates = append(result.Delegates, projected)
			// Reserve room for the opaque continuation; never consume an excluded row.
			if !pageBudget.fits(projected, result) {
				result.Delegates = result.Delegates[:len(result.Delegates)-1]
				complete = false
				// Later captured rows must not change the excluded row's budget result.
				read.budget = candidate.remainingBudget
				break
			}
		}
		token.After = candidate.key
	}
	result.Page.Complete = complete
	if !complete {
		if len(result.Delegates) == 0 && read.budget > 0 {
			return result, appwire.Unavailable("session activity context exceeds response budget")
		}
		result.Page.NextCursor = read.index.encode(token)
	}
	return result, nil
}

// activityMaxReportPreviewBytes is the raw-byte window agent/activitybound
// bounds a reported packet's preview with.
const activityMaxReportPreviewBytes = activitybound.MaxReportPreviewBytes

// Stop capture after reaching this owned-report allowance, with at most one
// already-bounded candidate overshoot. Other candidate facts have separate bounds.
const activityReportCaptureBudgetBytes = sessionActivityPageBytes

type sessionActivityDelegateCandidate struct {
	key             sessionActivityKey
	included        bool
	remainingBudget int
	row             appwire.SessionDelegate
	report          json.RawMessage
	reportComplete  bool
}

// Capture bounded row facts and the immutable settled packet together. Report
// decoding and response byte admission happen after releasing the controller.
func (read *sessionActivityRead) captureDelegateCandidates(ctx context.Context, params appwire.SessionActivityListParams, token sessionActivityToken, walk *sessionActivityWalk) ([]sessionActivityDelegateCandidate, bool, error) {
	controller := read.index.controller
	if controller != nil {
		controller.mu.Lock()
		defer controller.mu.Unlock()
	}
	keys := read.index.delegateKeys
	if controller != nil {
		keys = controller.activityKeys
	}
	if !walk.Ready {
		if controller != nil {
			walk.Admission = controller.activityAdmission
		}
		if len(keys) > 0 {
			walk.Highwater = keys[len(keys)-1]
		}
		walk.Ready = true
	}
	state := read.state()
	start := len(keys) - 1
	if token.After.ID != "" {
		at, _ := slices.BinarySearchFunc(keys, token.After, sessionActivityKey.compare)
		start = at - 1
	}
	candidates := make([]sessionActivityDelegateCandidate, 0, params.Limit)
	matched := 0
	capturedReportBytes := 0
	for ; start >= 0 && read.budget > 0; start-- {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		key := keys[start]
		read.budget--
		if walk.Highwater.before(key) {
			continue
		}
		row := state[key.ID]
		if !read.ownsDelegate(state, row) ||
			(controller != nil && controller.activityAdmissions[key.ID] > walk.Admission) ||
			(controller == nil && read.index.delegateOffsets[key.ID] > walk.Cutoffs[read.rootID]) {
			candidates = append(candidates, sessionActivityDelegateCandidate{key: key})
			continue
		}
		candidate := captureSessionActivityDelegate(read.rootID, state, row, time.Now().UTC())
		candidate.key = key
		candidate.included = true
		candidate.remainingBudget = read.budget
		if controller != nil {
			if live := controller.live[key.ID]; live != nil {
				if live.activityAt.After(row.LatestActivityAt) {
					candidate.row.LatestActivityAt = live.activityAt.UTC().Format(time.RFC3339Nano)
				}
				// The frame builder's join, shared with the capture above: the
				// read and a pushed frame agree for every row state.
				candidate.row.LatestIntent = delegateDisplayIntent(live.intent, candidate.row.LatestIntent)
			}
			// The wait the row cannot otherwise show. A delegate's finalization
			// drain holds its run open while its child session runs a managed
			// shell or while descendant delegates are still open, and no durable
			// aggregate or activity clock carries that hold: the job and the
			// open descendants do. The controller already holds its own lock
			// here, so the join reads the child runtime it resolved and the
			// subtree below it (see sampleDrainHoldLocked). Only a real hold
			// fills the fields; the counts alone would also match a delegate
			// still working with a background shell or running children, which
			// must keep reading as working.
			sample, sequence := controller.drainHoldForDelegateLocked(key.ID)
			// The sequence rides even a cleared hold: a client that saw the wait
			// must be able to tell this clearing is newer than it, not an older
			// sample arriving late. A delegate whose hold never moved carries 0,
			// which the wire omits.
			candidate.row.HoldSequence = sequence
			if sample.heldJobs {
				candidate.row.DrainHeldByJobs = true
				candidate.row.RunningJobCount = sample.jobCount
				if !sample.oldestJob.IsZero() {
					candidate.row.OldestRunningJobStartedAt = sample.oldestJob.UTC().Format(time.RFC3339Nano)
				}
			}
			if sample.heldSubagents {
				candidate.row.DrainHeldBySubagents = true
				candidate.row.RunningSubagentCount = sample.subagentCount
			}
		}
		candidates = append(candidates, candidate)
		matched++
		capturedReportBytes += len(candidate.report)
		if matched >= params.Limit || capturedReportBytes >= activityReportCaptureBudgetBytes {
			start--
			break
		}
	}
	return candidates, start < 0, nil
}

// Created parentage is immutable, so a page only needs the ancestry of the
// candidates it visits, even when the session has a long settled history.
func (read *sessionActivityRead) ownsDelegate(state delegatestore.State, row *delegatestore.Aggregate) bool {
	for remaining := len(state); row != nil && remaining > 0; remaining-- {
		if sessionActivityDelegateOwner(state, row) == read.context.SessionID {
			return true
		}
		if read.scope != appwire.SessionActivityScopeSubtree || row.Descriptor.ParentDelegateID == "" {
			return false
		}
		row = state[row.Descriptor.ParentDelegateID]
	}
	return false
}

// The compact projection reads only already-owned fields, without cloning the
// immutable frozen prompt or traversing child transcripts and worktrees.
func captureSessionActivityDelegate(rootID string, state delegatestore.State, aggregate *delegatestore.Aggregate, now time.Time) sessionActivityDelegateCandidate {
	snapshot := delegateSnapshot{id: aggregate.DelegateID, parentID: aggregate.Descriptor.ParentDelegateID, descriptor: aggregate.Descriptor, generation: aggregate.Generation, phase: aggregate.Phase, currentRunOpen: aggregate.CurrentRunOpen, runStartedAt: aggregate.RunStartedAt, resumable: aggregate.Resumable, needsAttention: aggregate.NeedsAttention, notResumableReason: aggregate.NotResumableReason, latestActivityAt: aggregate.LatestActivityAt, lastOutcome: aggregate.LatestOutcome}
	snapshot.lifecycle = delegateLifecycleRunning
	if aggregate.Phase == delegatestore.PhaseIdle || aggregate.Phase == delegatestore.PhaseClosed {
		snapshot.lifecycle = delegateLifecycleIdle
	}
	status := projectDelegateStatus(now, snapshot)
	d := aggregate.Descriptor
	row := appwire.SessionDelegate{Name: activitybound.Truncate(d.Name, activityMaxLabelRunes), DelegateID: aggregate.DelegateID, RunGeneration: aggregate.Generation, ProjectionRevision: aggregate.ProjectionRevision, OwnerRef: encodeRef("", sessionActivityDelegateOwner(state, aggregate)), RootRef: encodeRef("", rootID), ChildRef: encodeRef("", d.ChildSessionID), ParentDelegateID: d.ParentDelegateID, Description: activitybound.Truncate(d.Description, activityMaxDelegateProseRunes), Task: activitybound.Truncate(d.Task, activityMaxDelegateProseRunes), Type: "delegate", Lifecycle: string(snapshot.lifecycle), Phase: string(aggregate.Phase), Status: string(snapshot.lifecycle), Resumable: aggregate.Resumable, NeedsAttention: aggregate.NeedsAttention, NotResumableReason: activitybound.Truncate(aggregate.NotResumableReason, activityMaxDelegateProseRunes), Model: activitybound.Truncate(d.ResolvedModel, activityMaxLabelRunes), ReasoningEffort: d.Config.ReasoningEffort, RunStartedAt: status.RunStartedAt, LatestActivityAt: status.LatestActivityAt, LatestIntent: appwire.Excerpt(aggregate.LatestIntent, appwire.MaxIntentRunes)}
	// LatestOutcome remains the immutable prior settlement while a new run is
	// open. Its ending must not be attributed to the current run generation.
	if outcome := aggregate.LatestOutcome; delegateRunTerminal(outcome, aggregate.CurrentRunOpen) {
		row.Reason = activitybound.Truncate(outcome.Reason, activityMaxDelegateProseRunes)
		row.Error = activitybound.Truncate(outcome.Error, activityMaxDelegateProseRunes)
		row.Outcome = string(outcome.Status)
		row.Terminal = true
		if !outcome.EndedAt.IsZero() {
			row.RunEndedAt = outcome.EndedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	candidate := sessionActivityDelegateCandidate{}
	// RunFinished replaces the immutable packet for the exact open generation
	// and closes that run atomically. A resumed run still owns the old packet.
	if packet := aggregate.LatestPacket; !aggregate.CurrentRunOpen && aggregate.LatestOutcome != nil && packet != nil && packet.Kind == delegatestore.PacketReported {
		candidate.report, candidate.reportComplete = activitybound.BoundMessage(packet.Message)
	}
	if packet := aggregate.LatestPacket; packet != nil && len(packet.Metadata) <= activityMaxDelegatePayloadBytes {
		var metadata delegateTerminalPacketMetadata
		if json.Unmarshal(packet.Metadata, &metadata) == nil {
			row.Usage = activityUsageFromCumulative(metadata.CumulativeUsage)
			if wt := metadata.Worktree; wt != nil {
				row.Worktree = &appwire.JobActivityWorktree{Path: activitybound.Truncate(wt.Path, activityMaxDelegateProseRunes), Branch: activitybound.Truncate(wt.Branch, activityMaxLabelRunes), HeadSHA: activitybound.Truncate(wt.HeadSHA, activityMaxLabelRunes), Ahead: wt.Ahead, Dirty: wt.Dirty}
			}
		}
	}
	candidate.row = row
	return candidate
}

func (candidate sessionActivityDelegateCandidate) project() appwire.SessionDelegate {
	row := candidate.row
	preview, truncated := activitybound.Preview(candidate.report, candidate.reportComplete)
	row.ReportPreview = preview
	row.ReportPreviewTruncated = truncated
	return row
}
