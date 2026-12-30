package activityquery

import (
	"context"
	"encoding/json"
	"time"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/appwire"
)

// DelegateSource is a borrowed view of one retained index or locked controller.
// Observe supplies packet metadata and any live facts only for admitted rows.
// Neither the view nor its callbacks outlive CaptureDelegates.
type DelegateSource struct {
	RootID      string
	State       delegatestore.State
	Keys        []Key
	Admission   uint64
	AdmissionOf func(string) uint64
	Observe     func(string, *delegatestore.TerminalPacket) DelegateObservation
}

// DelegateObservation transfers ownership of the decoded usage and worktree
// along with a single controller sample. Retained reads have no live sample.
type DelegateObservation struct {
	Usage          *appwire.EvenerUsage
	Worktree       *appwire.JobActivityWorktree
	HasLive        bool
	LiveActivityAt time.Time
	LiveIntent     string
	HeldJobs       bool
	JobCount       int
	OldestJob      time.Time
	HeldSubagents  bool
	SubagentCount  int
	HoldSequence   uint64
}

// DelegateCandidate owns a bounded snapshot, including the cursor position
// and work remaining if this row does not fit on the response page.
type DelegateCandidate struct {
	Key             Key
	Included        bool
	RemainingBudget int
	row             appwire.SessionDelegate
	report          json.RawMessage
	reportComplete  bool
}

// CaptureDelegates walks newest first. Excluded keys still advance the cursor,
// but consume only scan work, never the requested row count.
func (walk *Walk) CaptureDelegates(ctx context.Context, token Token, limit int, budget *int, source DelegateSource) ([]DelegateCandidate, bool, error) {
	start := walk.StartDelegates(source.Keys, token.After, source.Admission)
	candidates := make([]DelegateCandidate, 0, limit)
	matched := 0
	capturedReportBytes := 0
	for ; start >= 0 && *budget > 0; start-- {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		key := source.Keys[start]
		*budget--
		if walk.AboveHighwater(key) {
			continue
		}
		aggregate := source.State[key.ID]
		if !OwnsDelegate(source.State, aggregate, token.SessionID, token.Scope) || !walk.Admitted(source.RootID, source.AdmissionOf(key.ID)) {
			candidates = append(candidates, DelegateCandidate{Key: key})
			continue
		}
		candidates = append(candidates, captureDelegate(source.RootID, source.State, aggregate))
		candidate := &candidates[len(candidates)-1]
		candidate.Key = key
		candidate.Included = true
		candidate.RemainingBudget = *budget
		candidate.joinObservation(aggregate, source.Observe(key.ID, aggregate.LatestPacket))
		matched++
		// Stop at the owned-report allowance, with at most one already-bounded
		// candidate overshoot. Other candidate facts have separate bounds.
		capturedReportBytes += len(candidate.report)
		if matched >= limit || capturedReportBytes >= PageBytes {
			start--
			break
		}
	}
	return candidates, start < 0, nil
}

// The compact projection reads only already-owned fields, without cloning the
// immutable frozen prompt or traversing child transcripts and worktrees.
func captureDelegate(rootID string, state delegatestore.State, aggregate *delegatestore.Aggregate) DelegateCandidate {
	lifecycle := "running"
	if aggregate.Phase == delegatestore.PhaseIdle || aggregate.Phase == delegatestore.PhaseClosed {
		lifecycle = "idle"
	}
	d := &aggregate.Descriptor
	row := appwire.SessionDelegate{
		Name:               activitybound.Truncate(d.Name, activitybound.MaxLabelRunes),
		DelegateID:         aggregate.DelegateID,
		RunGeneration:      aggregate.Generation,
		ProjectionRevision: aggregate.ProjectionRevision,
		OwnerRef:           bucketref.RefFor("", DelegateOwner(state, aggregate)),
		RootRef:            bucketref.RefFor("", rootID),
		ChildRef:           bucketref.RefFor("", d.ChildSessionID),
		ParentDelegateID:   d.ParentDelegateID,
		Description:        activitybound.Truncate(d.Description, activitybound.MaxDelegateProseRunes),
		Task:               activitybound.Truncate(d.Task, activitybound.MaxDelegateProseRunes),
		Type:               "delegate",
		Lifecycle:          lifecycle,
		Phase:              string(aggregate.Phase),
		Status:             lifecycle,
		Resumable:          aggregate.Resumable,
		NeedsAttention:     aggregate.NeedsAttention,
		NotResumableReason: activitybound.Truncate(aggregate.NotResumableReason, activitybound.MaxDelegateProseRunes),
		Model:              activitybound.Truncate(d.ResolvedModel, activitybound.MaxLabelRunes),
		ReasoningEffort:    d.Config.ReasoningEffort,
	}
	if !aggregate.RunStartedAt.IsZero() {
		row.RunStartedAt = aggregate.RunStartedAt.UTC().Format(time.RFC3339Nano)
	}
	// LatestOutcome remains the immutable prior settlement while a new run is
	// open. Its ending must not be attributed to the current run generation.
	if outcome := aggregate.LatestOutcome; appwire.DelegateRunTerminal(outcome != nil, aggregate.CurrentRunOpen) {
		row.Reason = activitybound.Truncate(outcome.Reason, activitybound.MaxDelegateProseRunes)
		row.Error = activitybound.Truncate(outcome.Error, activitybound.MaxDelegateProseRunes)
		row.Outcome = string(outcome.Status)
		row.Terminal = true
		if !outcome.EndedAt.IsZero() {
			row.RunEndedAt = outcome.EndedAt.UTC().Format(time.RFC3339Nano)
		}
	}
	candidate := DelegateCandidate{row: row}
	// RunFinished replaces the immutable packet for the exact open generation
	// and closes that run atomically. A resumed run still owns the old packet.
	if packet := aggregate.LatestPacket; row.Terminal && packet != nil && packet.Kind == delegatestore.PacketReported {
		candidate.report, candidate.reportComplete = activitybound.BoundMessage(packet.Message)
	}
	return candidate
}

// DelegateDisplayIntent prefers the live line, falling back to the folded
// intent during restore. Pushed frames only offer a live line for open runs.
func DelegateDisplayIntent(live, folded string) string {
	if live != "" {
		return live
	}
	return folded
}

func (candidate *DelegateCandidate) joinObservation(aggregate *delegatestore.Aggregate, facts DelegateObservation) {
	row := &candidate.row
	if facts.HasLive && facts.LiveActivityAt.After(aggregate.LatestActivityAt) {
		row.LatestActivityAt = facts.LiveActivityAt.UTC().Format(time.RFC3339Nano)
	} else if !aggregate.LatestActivityAt.IsZero() {
		row.LatestActivityAt = aggregate.LatestActivityAt.UTC().Format(time.RFC3339Nano)
	}
	row.LatestIntent = DelegateDisplayIntent(facts.LiveIntent, appwire.Excerpt(aggregate.LatestIntent, appwire.MaxIntentRunes))
	row.Usage = facts.Usage
	if wt := facts.Worktree; wt != nil {
		wt.Path = activitybound.Truncate(wt.Path, activitybound.MaxDelegateProseRunes)
		wt.Branch = activitybound.Truncate(wt.Branch, activitybound.MaxLabelRunes)
		wt.HeadSHA = activitybound.Truncate(wt.HeadSHA, activitybound.MaxLabelRunes)
		row.Worktree = wt
	}
	// A clearing carries its sequence so a late sample cannot revive it.
	// Counts alone also match a delegate still working in the background.
	row.HoldSequence = facts.HoldSequence
	if facts.HeldJobs {
		row.DrainHeldByJobs = true
		row.RunningJobCount = facts.JobCount
		if !facts.OldestJob.IsZero() {
			row.OldestRunningJobStartedAt = facts.OldestJob.UTC().Format(time.RFC3339Nano)
		}
	}
	if facts.HeldSubagents {
		row.DrainHeldBySubagents = true
		row.RunningSubagentCount = facts.SubagentCount
	}
}

// Project decodes the owned report window after the caller releases its lock.
func (candidate DelegateCandidate) Project() appwire.SessionDelegate {
	row := candidate.row
	row.ReportPreview, row.ReportPreviewTruncated = activitybound.Preview(candidate.report, candidate.reportComplete)
	return row
}
