package activityquery

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/appwire"
)

const (
	skippedEntrySuffix       = " is too large to render in one response and was skipped"
	skippedEntryShortMessage = "one entry was too large to render and was skipped"
	maxDelegateWarnings      = 8
	maxDelegateWarningRunes  = 512
	ancestorTextFloorRunes   = 64
)

type activityBudget struct {
	visiting     map[string]bool
	bounded      bool
	rootID       string
	maxWorkUnits int
	usedWork     int
	maxDepth     int
	now          time.Time
	revision     uint64
}

func newActivityBudget() *activityBudget {
	return &activityBudget{visiting: make(map[string]bool)}
}

func newBoundedActivityBudget(rootID string, now time.Time, revision uint64) *activityBudget {
	return &activityBudget{
		visiting:     make(map[string]bool),
		bounded:      true,
		rootID:       rootID,
		maxWorkUnits: MaxWorkUnits,
		maxDepth:     MaxNewDepth,
		revision:     revision,
		now:          now,
	}
}

func capDelegateWarnings(warnings []string) []string {
	if len(warnings) == 0 {
		return nil
	}
	kept := min(len(warnings), maxDelegateWarnings)
	capped := make([]string, 0, kept+1)
	for _, warning := range warnings[:kept] {
		capped = append(capped, activitybound.Truncate(warning, maxDelegateWarningRunes))
	}
	if len(warnings) > kept {
		capped = append(capped, fmt.Sprintf("%d more warnings omitted", len(warnings)-kept))
	}
	return capped
}

type sessionEpochs struct {
	jobs                uint64
	delegates           uint64
	jobsAbsent          bool
	jobsUnreadable      bool
	delegatesAbsent     bool
	delegatesUnreadable bool
}

func (s SessionSnapshot) epochs() sessionEpochs {
	return sessionEpochs{
		jobs:                s.JobsEpoch,
		delegates:           s.DelegatesEpoch,
		jobsAbsent:          s.JobsJournalAbsent,
		jobsUnreadable:      s.JobsJournalUnreadable,
		delegatesAbsent:     s.DelegatesJournalAbsent,
		delegatesUnreadable: s.DelegatesJournalUnreadable,
	}
}

func collectSessionEpochs(snapshot SessionSnapshot) map[string]sessionEpochs {
	epochs := make(map[string]sessionEpochs)
	var walk func(s SessionSnapshot)
	walk = func(s SessionSnapshot) {
		epochs[s.SessionID] = s.epochs()
		for _, child := range s.Children {
			if child != nil {
				walk(*child)
			}
		}
	}
	walk(snapshot)
	return epochs
}

// ProjectBoundedTree projects snapshot under work-unit, depth, and response-size budgets.
func ProjectBoundedTree(snapshot SessionSnapshot, rootID string, startDepth, resumeIndex int, revision uint64, now time.Time) (appwire.JobActivityTree, error) {
	budget := newBoundedActivityBudget(rootID, now, revision)
	root := projectSessionAt(snapshot, budget, startDepth, nil, resumeIndex)
	tree := appwire.JobActivityTree{Revision: revision, Root: root}
	resume := trimResume{depth: -startDepth, index: resumeIndex}
	return trimTreeToFit(tree, rootID, collectSessionEpochs(snapshot), revision, resume)
}

func projectSessionAt(snapshot SessionSnapshot, budget *activityBudget, depth int, path []string, resumeIndex int) appwire.JobActivitySession {
	if budget == nil {
		budget = newActivityBudget()
	}
	effectiveResumeIndex := 0
	if depth == 0 {
		effectiveResumeIndex = resumeIndex
	}
	projected := appwire.JobActivitySession{
		SessionID:   snapshot.SessionID,
		Ref:         snapshot.Ref,
		Label:       activitybound.Truncate(snapshot.Label, activitybound.MaxLabelRunes),
		Entries:     make([]appwire.JobActivityEntry, 0),
		Diagnostics: append([]string(nil), snapshot.Diagnostics...),
	}
	if snapshot.DegradedJobHistory {
		appendBranchError(&projected.Branch, "job history is incomplete: the session job journal was unavailable; showing delegates from the root journal")
	}

	cycleKey := snapshot.SessionID + "\x00" + snapshot.Ref
	if budget.visiting == nil {
		budget.visiting = make(map[string]bool)
	}
	if budget.visiting[cycleKey] {
		projected.Branch.Error = fmt.Sprintf("activity cycle at session %q", snapshot.SessionID)
		projected.Counts, projected.Aggregate = aggregateActivity(projected.Entries, projected.Branch)
		return projected
	}
	budget.visiting[cycleKey] = true
	defer delete(budget.visiting, cycleKey)

	owned := snapshot.Jobs.Counts(snapshot.SessionID)
	if owned.Unsupported > 0 {
		for first := range snapshot.Jobs.Records(snapshot.SessionID, jobstore.Unsupported, 0) {
			appendBranchError(&projected.Branch, unsupportedJobTypesError(owned.Unsupported, first))
			break
		}
	}
	entryIndex := min(effectiveResumeIndex, owned.Shell)
	for rec := range snapshot.Jobs.Records(snapshot.SessionID, jobstore.Shell, entryIndex) {
		if !consumeWorkUnit(budget, 1) {
			markSessionTruncated(&projected, budget, snapshot.SessionID, path, entryIndex, snapshot.epochs())
			projected.Counts, projected.Aggregate = aggregateActivity(projected.Entries, projected.Branch)
			return projected
		}
		entryIndex++
		job := jobview.ActivityJob(rec, snapshot.Ref)
		projected.Entries = append(projected.Entries, appwire.JobActivityEntry{Kind: "shell", Job: &job})
	}
	for _, delegateID := range sortedDelegateIDs(snapshot.Delegates) {
		if entryIndex < effectiveResumeIndex {
			entryIndex++
			continue
		}
		if !consumeWorkUnit(budget, 1) {
			markSessionTruncated(&projected, budget, snapshot.SessionID, path, entryIndex, snapshot.epochs())
			projected.Counts, projected.Aggregate = aggregateActivity(projected.Entries, projected.Branch)
			return projected
		}
		entryIndex++
		delegate := projectDelegate(snapshot, snapshot.Delegates[delegateID], budget, depth, path, resumeIndex)
		projected.Entries = append(projected.Entries, appwire.JobActivityEntry{Kind: "delegate", Delegate: &delegate})
	}

	projected.Counts, projected.Aggregate = aggregateActivity(projected.Entries, projected.Branch)
	return projected
}

func projectDelegate(snapshot SessionSnapshot, row DelegateRow, budget *activityBudget, depth int, path []string, resumeIndex int) appwire.JobActivityDelegate {
	descriptor := row.Descriptor
	task := activitybound.Truncate(descriptor.Task, activitybound.MaxDelegateProseRunes)
	delegate := appwire.JobActivityDelegate{
		DelegateID:          row.ID,
		OwnerSessionID:      descriptor.OwnerSessionID,
		RootSessionID:       snapshot.RootID,
		ChildSessionID:      descriptor.ChildSessionID,
		ChildRef:            descriptor.TranscriptRef,
		ParentDelegateID:    descriptor.ParentDelegateID,
		Type:                "delegate",
		Lifecycle:           row.Lifecycle,
		Phase:               string(row.Phase),
		Status:              row.Lifecycle,
		ProjectionRevision:  row.Revision,
		Resumable:           row.Resumable,
		NeedsAttention:      row.NeedsAttention,
		NotResumableReason:  activitybound.Truncate(row.NotResumableReason, activitybound.MaxDelegateProseRunes),
		Mandate:             task,
		Task:                task,
		Description:         activitybound.Truncate(descriptor.Description, activitybound.MaxDelegateProseRunes),
		AgentType:           descriptor.AgentType,
		RequestedModel:      descriptor.RequestedModel,
		ResolvedProfileID:   descriptor.ResolvedProfileID,
		ResolvedModel:       descriptor.ResolvedModel,
		Model:               descriptor.ResolvedModel,
		ReasoningEffort:     descriptor.Config.ReasoningEffort,
		OriginTurnID:        activitybound.Truncate(descriptor.OriginTurnID, activitybound.MaxLabelRunes),
		OriginToolCallID:    activitybound.Truncate(descriptor.OriginToolCallID, activitybound.MaxLabelRunes),
		OriginItemID:        activitybound.Truncate(descriptor.OriginItemID, activitybound.MaxLabelRunes),
		DelegationAllowance: descriptor.DelegationAllowance,
		ParentWatchGranted:  descriptor.ParentWatchGranted,
	}
	if !row.RunStartedAt.IsZero() {
		delegate.RunStartedAt = row.RunStartedAt.UTC().Format(time.RFC3339Nano)
	}
	if !row.LatestActivityAt.IsZero() {
		delegate.LatestActivityAt = row.LatestActivityAt.UTC().Format(time.RFC3339Nano)
	}
	if row.CurrentRunOpen && !row.RunStartedAt.IsZero() {
		running := max(budget.now.Sub(row.RunStartedAt).Milliseconds(), int64(0))
		delegate.RunningForMS = &running
		quietSince := row.LatestActivityAt
		if quietSince.IsZero() {
			quietSince = row.RunStartedAt
		}
		quiet := max(budget.now.Sub(quietSince).Milliseconds(), int64(0))
		delegate.QuietForMS = &quiet
	} else if row.LastOutcome != nil && !row.RunStartedAt.IsZero() && !row.LastOutcome.EndedAt.IsZero() {
		duration := max(row.LastOutcome.EndedAt.Sub(row.RunStartedAt).Milliseconds(), int64(0))
		delegate.DurationMS = &duration
	}
	if row.LastOutcome != nil {
		delegate.Outcome = string(row.LastOutcome.Status)
		delegate.Reason = activitybound.Truncate(row.LastOutcome.Reason, activitybound.MaxDelegateProseRunes)
		delegate.Error = activitybound.Truncate(row.LastOutcome.Error, activitybound.MaxDelegateProseRunes)
		delegate.Terminal = appwire.DelegateRunTerminal(true, row.CurrentRunOpen)
		if !row.LastOutcome.EndedAt.IsZero() {
			delegate.RunEndedAt = row.LastOutcome.EndedAt.UTC().Format(time.RFC3339Nano)
		}
		delegate.ExhaustionBudget = string(row.LastOutcome.ExhaustionBudget)
		delegate.ExhaustionLimit = row.LastOutcome.ExhaustionLimit
		if row.LastOutcome.Resumable != nil {
			resumable := *row.LastOutcome.Resumable
			delegate.ExhaustionResumable = &resumable
		}
	}
	if packet := row.LatestPacket; packet != nil {
		delegate.PacketKind = string(packet.Kind)
		delegate.Message = BoundDelegatePayload(packet.Message)
		delegate.StructuredResult = BoundDelegatePayload(packet.StructuredResult)
		delegate.StructuredReason = activitybound.Truncate(packet.StructuredResultReason, activitybound.MaxDelegateProseRunes)
		delegate.Warnings = capDelegateWarnings(packet.Warnings)
		if len(packet.Message) > MaxDelegatePayloadBytes || len(packet.StructuredResult) > MaxDelegatePayloadBytes {
			delegate.Diagnostics = append(delegate.Diagnostics, "terminal packet payload omitted: too large for the activity envelope")
		}
		if packet.StructuredResultValid != nil {
			valid := *packet.StructuredResultValid
			delegate.StructuredValid = &valid
		}
		if bounded := BoundDelegatePayload(packet.Metadata); len(bounded) != 0 {
			var metadata delegatetree.TerminalPacketMetadata
			if err := json.Unmarshal(bounded, &metadata); err != nil {
				appendBranchError(&delegate.Branch, "delegate terminal metadata is invalid")
				delegate.Diagnostics = append(delegate.Diagnostics, "delegate terminal metadata is invalid")
			} else {
				delegate.Usage = UsageFromCumulative(metadata.CumulativeUsage)
				if metadata.Worktree != nil {
					delegate.Worktree = &appwire.JobActivityWorktree{
						Path: metadata.Worktree.Path, Branch: metadata.Worktree.Branch,
						HeadSHA: metadata.Worktree.HeadSHA, Ahead: metadata.Worktree.Ahead, Dirty: metadata.Worktree.Dirty,
					}
				}
			}
		}
	}
	childID, err := childSessionForStable(row)
	if err != nil {
		appendBranchError(&delegate.Branch, err.Error())
		return delegate
	}
	if err := snapshot.Errors[childID]; err != nil {
		appendBranchError(&delegate.Branch, err.Error())
		return delegate
	}
	if budget != nil && budget.bounded && depth >= budget.maxDepth {
		delegate.Branch.Truncated = true
		delegate.Diagnostics = append(delegate.Diagnostics, fmt.Sprintf("depth limit reached; request session %q directly", childID))
		return delegate
	}
	child := snapshot.Children[childID]
	if child == nil {
		appendBranchError(&delegate.Branch, fmt.Sprintf("child session %q unavailable", childID))
		return delegate
	}
	if child.SessionID != childID || child.Ref != descriptor.TranscriptRef {
		appendBranchError(&delegate.Branch, fmt.Sprintf("delegate %q child link does not match loaded session", row.ID))
		return delegate
	}
	if delegate.Usage == nil && child.Usage != nil {
		usage := *child.Usage
		delegate.Usage = &usage
	}
	childPath := appendPath(path, row.ID)
	projectedChild := projectSessionAt(*child, budget, depth+1, childPath, resumeIndex)
	delegate.Child = &projectedChild
	return delegate
}

func consumeWorkUnit(budget *activityBudget, units int) bool {
	if budget == nil || !budget.bounded {
		return true
	}
	if units < 0 {
		units = 0
	}
	if budget.usedWork+units > budget.maxWorkUnits {
		return false
	}
	budget.usedWork += units
	return true
}

func markSessionTruncated(session *appwire.JobActivitySession, budget *activityBudget, sessionID string, path []string, resumeIndex int, own sessionEpochs) {
	if session == nil {
		return
	}
	session.Branch.Truncated = true
	if !continuationPathFits(path) {
		appendDiagnosticOnce(&session.Diagnostics, unreachableByPathDiagnostic(sessionID))
		return
	}
	if budget != nil && budget.rootID != "" {
		session.Branch.Continuation = encodeContinuation(Continuation{
			Version:             continuationVersion,
			RootID:              budget.rootID,
			SessionID:           sessionID,
			Path:                append([]string(nil), path...),
			ResumeIndex:         resumeIndex,
			JobsEpoch:           own.jobs,
			DelegatesEpoch:      own.delegates,
			JobsAbsent:          own.jobsAbsent,
			JobsUnreadable:      own.jobsUnreadable,
			DelegatesAbsent:     own.delegatesAbsent,
			DelegatesUnreadable: own.delegatesUnreadable,
			Revision:            budget.revision,
		})
	}
}

func appendDiagnosticOnce(diagnostics *[]string, message string) {
	if diagnostics == nil || slices.Contains(*diagnostics, message) {
		return
	}
	*diagnostics = append(*diagnostics, message)
}

func continuationPathFits(path []string) bool {
	return len(path) <= maxContinuationPathLength
}

func unreachableByPathDiagnostic(sessionID string) string {
	return fmt.Sprintf("continuation path limit reached; request session %q directly", sessionID)
}

func appendPath(path []string, delegateID string) []string {
	next := append([]string(nil), path...)
	if delegateID != "" {
		next = append(next, delegateID)
	}
	return next
}

func appendBranchError(branch *appwire.JobActivityBranchState, message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	if branch.Error == "" {
		branch.Error = message
		return
	}
	branch.Error += "; " + message
}

func unsupportedJobTypesError(count int, first *jobstore.JobRecord) string {
	if count == 1 {
		return fmt.Sprintf("job %q has unsupported type %q", offenderID(first.JobID), offenderType(first.Type))
	}
	return fmt.Sprintf("%d job records have unsupported types; first is job %q type %q", count, offenderID(first.JobID), offenderType(first.Type))
}

func offenderID(id string) string { return activitybound.Truncate(id, activitybound.MaxLabelRunes) }

func offenderType(typ jobstore.JobType) string {
	return activitybound.Truncate(string(typ), activitybound.MaxLabelRunes)
}

func aggregateActivity(entries []appwire.JobActivityEntry, branch appwire.JobActivityBranchState) (appwire.JobActivityCounts, string) {
	counts := appwire.JobActivityCounts{Complete: branchComplete(branch)}
	addJob := func(job appwire.JobActivityJob) {
		if !job.Terminal {
			counts.Active++
			return
		}
		if job.Outcome == "failure" {
			counts.Failed++
			return
		}
		counts.Completed++
	}
	for _, entry := range entries {
		if entry.Job != nil {
			addJob(*entry.Job)
		}
		if entry.Delegate == nil {
			continue
		}
		addJob(appwire.JobActivityJob{Terminal: entry.Delegate.Terminal, Outcome: delegateOutcome(entry.Delegate.Outcome)})
		if !branchComplete(entry.Delegate.Branch) {
			counts.Complete = false
		}
		if entry.Delegate.Child != nil {
			counts.Active += entry.Delegate.Child.Counts.Active
			counts.Failed += entry.Delegate.Child.Counts.Failed
			counts.Completed += entry.Delegate.Child.Counts.Completed
			if !entry.Delegate.Child.Counts.Complete {
				counts.Complete = false
			}
		}
	}

	switch {
	case counts.Active > 0:
		return counts, "working"
	case counts.Failed > 0:
		return counts, "failed"
	case !counts.Complete:
		return counts, "unavailable"
	case counts.Completed > 0:
		return counts, "ended"
	default:
		return counts, "idle"
	}
}

func delegateOutcome(outcome string) string {
	return appwire.DelegateOutcomeRollup(appwire.DelegateOutcome(outcome))
}

func branchComplete(branch appwire.JobActivityBranchState) bool {
	return branch.Error == "" && !branch.Truncated && branch.Continuation == ""
}

type trimResume struct {
	depth int
	index int
}

func (r trimResume) targets(path []string) bool {
	return len(path) == r.depth
}

func (r trimResume) offsetAt(path []string) int {
	if !r.targets(path) {
		return 0
	}
	return r.index
}

func shrinkAncestors(root *appwire.JobActivitySession, ancestors int) bool {
	if root == nil || ancestors <= 0 {
		return false
	}
	changed := false
	shrinkText := func(s string) string {
		if n := utf8.RuneCountInString(s); n > ancestorTextFloorRunes {
			changed = true
			return activitybound.Truncate(s, max(ancestorTextFloorRunes, n/2))
		}
		return s
	}
	session := root
	for level := 0; level < ancestors && session != nil; level++ {
		var delegate *appwire.JobActivityDelegate
		for _, entry := range slices.Backward(session.Entries) {
			if entry.Delegate != nil {
				delegate = entry.Delegate
				break
			}
		}
		if delegate == nil {
			return changed
		}
		delegate.Mandate = shrinkText(delegate.Mandate)
		delegate.Task = shrinkText(delegate.Task)
		delegate.Description = shrinkText(delegate.Description)
		delegate.Reason = shrinkText(delegate.Reason)
		delegate.Error = shrinkText(delegate.Error)
		delegate.NotResumableReason = shrinkText(delegate.NotResumableReason)
		delegate.StructuredReason = shrinkText(delegate.StructuredReason)
		if delegate.Message != nil {
			delegate.Message = nil
			changed = true
		}
		if delegate.StructuredResult != nil {
			delegate.StructuredResult = nil
			changed = true
		}
		if len(delegate.Warnings) > 1 {
			delegate.Warnings = delegate.Warnings[:len(delegate.Warnings)/2]
			changed = true
		}
		session = delegate.Child
	}
	return changed
}

var encodeActivityTree = func(tree appwire.JobActivityTree) ([]byte, error) {
	return json.Marshal(tree)
}

func trimTreeToFit(tree appwire.JobActivityTree, rootID string, epochs map[string]sessionEpochs, revision uint64, resume trimResume) (appwire.JobActivityTree, error) {
	size, floor := 0, 0
	measure := func() error {
		recomputeSession(&tree.Root)
		raw, err := encodeActivityTree(tree)
		if err != nil {
			return err
		}
		size = len(raw)
		floor = size - activityTrimSlack(&tree.Root)
		return nil
	}
	for {
		if floor <= MaxEncodedBytes {
			if err := measure(); err != nil {
				return appwire.JobActivityTree{}, err
			}
			if size <= MaxEncodedBytes {
				return tree, nil
			}
		}
		if shrinkAncestors(&tree.Root, resume.depth) {
			floor = 0
			continue
		}
		dropped, ok := trimTrailingEntry(&tree.Root, rootID, nil, epochs, revision, resume)
		if !ok {
			if err := measure(); err != nil {
				return appwire.JobActivityTree{}, err
			}
			markEnvelopeTooLarge(&tree.Root, size)
			recomputeSession(&tree.Root)
			return tree, nil
		}
		if !dropped.unrepresentable {
			entry, err := json.Marshal(dropped.entry)
			if err != nil {
				return appwire.JobActivityTree{}, err
			}
			floor -= len(entry) + 1
			continue
		}
		recomputeSession(&tree.Root)
		without, err := encodeActivityTree(tree)
		if err != nil {
			return appwire.JobActivityTree{}, err
		}
		if len(without) > MaxEncodedBytes {
			floor = 0
			continue
		}
		mintTrimContinuation(dropped, rootID, dropped.index+1, epochs, revision)
		recomputeSession(&tree.Root)
		advanced, err := encodeActivityTree(tree)
		if err != nil {
			return appwire.JobActivityTree{}, err
		}
		if len(advanced) > MaxEncodedBytes {
			slog.Warn("activity page skipped an entry with no room to carry the advance",
				"entry", dropped.ref, "session", dropped.session.SessionID,
				"bytes", len(advanced), "limit", MaxEncodedBytes)
			return tree, nil
		}
		if err := explainSkippedEntry(&tree, dropped); err != nil {
			return appwire.JobActivityTree{}, err
		}
		return tree, nil
	}
}

var activityTrimSlack = func(root *appwire.JobActivitySession) int {
	slack := 0
	var walk func(*appwire.JobActivitySession)
	walk = func(session *appwire.JobActivitySession) {
		for _, value := range []any{session.Counts, session.Aggregate, session.Branch} {
			encoded, err := json.Marshal(value)
			if err != nil {
				slack = math.MaxInt / 2
				return
			}
			slack += len(encoded)
		}
		for i := range session.Entries {
			if delegate := session.Entries[i].Delegate; delegate != nil && delegate.Child != nil {
				walk(delegate.Child)
			}
		}
	}
	walk(root)
	return slack
}

func markEnvelopeTooLarge(session *appwire.JobActivitySession, size int) {
	if session == nil {
		return
	}
	session.Branch.Continuation = ""
	appendBranchError(&session.Branch, fmt.Sprintf("activity response is %d bytes with no entries rendered, over the %d-byte limit", size, MaxEncodedBytes))
}

type trimmedEntry struct {
	session         *appwire.JobActivitySession
	entry           appwire.JobActivityEntry
	path            []string
	ref             string
	index           int
	unrepresentable bool
}

func explainSkippedEntry(tree *appwire.JobActivityTree, dropped trimmedEntry) error {
	advanced := dropped.session.Branch
	for _, message := range []string{dropped.ref + skippedEntrySuffix, skippedEntryShortMessage} {
		dropped.session.Branch = advanced
		appendBranchError(&dropped.session.Branch, message)
		recomputeSession(&tree.Root)
		raw, err := encodeActivityTree(*tree)
		if err != nil {
			return err
		}
		if len(raw) <= MaxEncodedBytes {
			return nil
		}
	}
	dropped.session.Branch = advanced
	recomputeSession(&tree.Root)
	slog.Warn("activity page skipped an entry it had no room to report",
		"entry", dropped.ref, "session", dropped.session.SessionID)
	return nil
}

func mintTrimContinuation(dropped trimmedEntry, rootID string, resumeIndex int, epochs map[string]sessionEpochs, revision uint64) {
	if !continuationPathFits(dropped.path) {
		appendDiagnosticOnce(&dropped.session.Diagnostics, unreachableByPathDiagnostic(dropped.session.SessionID))
		return
	}
	own := epochs[dropped.session.SessionID]
	dropped.session.Branch.Continuation = encodeContinuation(Continuation{
		Version:             continuationVersion,
		RootID:              rootID,
		SessionID:           dropped.session.SessionID,
		Path:                append([]string(nil), dropped.path...),
		ResumeIndex:         resumeIndex,
		JobsEpoch:           own.jobs,
		DelegatesEpoch:      own.delegates,
		JobsAbsent:          own.jobsAbsent,
		JobsUnreadable:      own.jobsUnreadable,
		DelegatesAbsent:     own.delegatesAbsent,
		DelegatesUnreadable: own.delegatesUnreadable,
		Revision:            revision,
	})
}

func trimTrailingEntry(session *appwire.JobActivitySession, rootID string, path []string, epochs map[string]sessionEpochs, revision uint64, resume trimResume) (trimmedEntry, bool) {
	if session == nil || len(session.Entries) == 0 {
		return trimmedEntry{}, false
	}
	i := len(session.Entries) - 1
	entry := &session.Entries[i]
	if entry.Delegate != nil && entry.Delegate.Child != nil {
		if dropped, ok := trimTrailingEntry(entry.Delegate.Child, rootID, appendPath(path, entry.Delegate.DelegateID), epochs, revision, resume); ok {
			return dropped, true
		}
	}
	dropped := trimmedEntry{
		session:         session,
		entry:           *entry,
		path:            append([]string(nil), path...),
		ref:             entryRef(*entry),
		index:           resume.offsetAt(path) + i,
		unrepresentable: i == 0 && resume.targets(path),
	}
	session.Entries = session.Entries[:i]
	session.Branch.Truncated = true
	mintTrimContinuation(dropped, rootID, dropped.index, epochs, revision)
	return dropped, true
}

func entryRef(entry appwire.JobActivityEntry) string {
	switch {
	case entry.Job != nil:
		return fmt.Sprintf("job %q", entry.Job.JobID)
	case entry.Delegate != nil:
		return fmt.Sprintf("delegate %q", entry.Delegate.DelegateID)
	default:
		return fmt.Sprintf("entry of kind %q", entry.Kind)
	}
}

func recomputeSession(session *appwire.JobActivitySession) {
	if session == nil {
		return
	}
	for i := range session.Entries {
		delegate := session.Entries[i].Delegate
		if delegate != nil && delegate.Child != nil {
			recomputeSession(delegate.Child)
		}
	}
	session.Counts, session.Aggregate = aggregateActivity(session.Entries, session.Branch)
}
