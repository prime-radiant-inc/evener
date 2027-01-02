package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/schema"
)

const (
	defaultJobListLimit         = jobview.DefaultListLimit
	minJobBlockTimeoutMS        = jobview.MinBlockTimeoutMS
	maxJobBlockTimeoutMS        = jobview.MaxBlockTimeoutMS
	jobToolResultDefaultMaxChar = 20_000
	jobToolResultMinJSONChars   = 800
	jobManagerUnavailableReason = "job manager is not available"
	jobKindAgent                = "agent"
	jobPhaseStarting            = "starting"
	jobPhaseAwaitingModel       = "awaiting_model"
	jobPhaseModelStreaming      = "model_streaming"
	jobPhaseModelRetrying       = "model_retrying"
	jobPhaseToolRunning         = "tool_running"
)

// TurnSlotOccupancy is the live occupancy snapshot surfaced in job_list and
// DetailedStatus while any delegate-turn slot is held.
type TurnSlotOccupancy = delegatetree.TurnSlotOccupancy

type (
	turnSlotOccupancy    = delegatetree.TurnSlotOccupancy
	jobListResult        = delegatetree.JobListResult
	jobListEntry         = delegatetree.JobListEntry
	jobStopResult        = delegatetree.JobStopResult
	delegateStatusResult = delegatetree.DelegateStatusResult
	delegateSendResult   = delegatetree.DelegateSendResult
)

var (
	clampJobBlockTimeout   = jobview.ClampBlockTimeout
	jobListFilterFromArgs  = jobview.FilterFromArgs
	jobStatusArrayArg      = jobview.StatusArrayArg
	jobTypeArrayArg        = jobview.TypeArrayArg
	classifyStopOutcome    = jobview.ClassifyStopOutcome
	jobListItemActivity    = delegatetree.JobListItemActivity
	formatJobList          = delegatetree.FormatJobList
	formatJobStop          = delegatetree.FormatJobStop
	formatDelegateSend     = delegatetree.FormatDelegateSend
	validateDelegateLabel  = delegatetree.ValidateLabel
	decodeDelegateArgs     = delegatetree.DecodeArgs
	normalizeDelegateArgs  = delegatetree.NormalizeArgs
	errHubWatchUnavailable = watch.ErrHubUnavailable
	rejectHubWatchArgs     = watch.RejectHubArgs
)

var rootOnlyJobControlTools = []string{"delegate"}

func registerJobTools(reg *tool.Registry, s *Session, deps *toolDeps) error {
	return registerJobToolsWith(reg, func(registered tool.RegisteredTool) error {
		return deps.register(reg, registered)
	}, s)
}

func registerJobToolsWith(reg *tool.Registry, register func(tool.RegisteredTool) error, s *Session) error {
	if err := register(tool.RegisteredTool{
		Definition: tool.DefJobStatusNamed(s.resultToolName()), ReadOnly: true,
		Limit: schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			if _, hub := args["hub"]; hub {
				return s.hub.InvokeRead(ctx, sessionHubHost{s: s}, "job_status", args)
			}
			value, err := jobStatusTool(s, args, jobToolResultMaxChars(reg, "job_status"))
			var state string
			if err == nil {
				if sr, ok := value.(tool.StateResult); ok {
					state = jobStatusPollState(sr.State)
				}
			}
			return toolexec.RefuseRepeatedJobStatus(&s.jobStatusPolls, strings.TrimSpace(tool.StringArg(args, "job_id")), state, s.resultToolName(), value, err)
		},
	}); err != nil {
		return err
	}
	jobList := tool.DefJobListNamed(s.resultToolName())
	if s.peerMessagingEnabled() {
		jobList = tool.WithPeerListing(jobList)
	}
	if err := register(tool.RegisteredTool{
		Definition: jobList, ReadOnly: true,
		PreValidate: func(args map[string]any) error {
			return hubtool.RejectUnavailablePeersArg(s.peerMessagingEnabled(), args)
		},
		Limit: schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			if _, hub := args["hub"]; hub {
				return s.hub.InvokeRead(ctx, sessionHubHost{s: s}, "job_list", args)
			}
			if _, peers := args["peers"]; peers {
				return s.hub.ListPeers(ctx, sessionHubHost{s: s}, args, jobToolResultMaxChars(s.reg, "job_list"))
			}
			return jobListTool(s, args, jobListOutputMaxChars(reg))
		},
	}); err != nil {
		return err
	}
	if err := register(tool.RegisteredTool{
		Definition: tool.DefJobStop(),
		Limit:      schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return jobStopTool(ctx, s, args, jobToolResultMaxChars(reg, "job_stop"))
		},
	}); err != nil {
		return err
	}
	return register(tool.RegisteredTool{
		Definition:  tool.DefJobWatchNamed(availableEventKindNames(), s.resultToolName()),
		Limit:       schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		PreValidate: rejectHubWatchArgs,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return jobWatchToolWithContext(ctx, s, args, jobToolResultMaxChars(reg, "job_watch"))
		},
	})
}

func sessionJobManager(s *Session) (*jobManager, error) {
	if s == nil || s.jobManager == nil {
		return nil, errors.New(jobManagerUnavailableReason)
	}
	return s.jobManager, nil
}

func sessionRunningJobIDs(s *Session) []string {
	jm, err := sessionJobManager(s)
	if err != nil {
		return nil
	}
	recs := jm.listing().List(jobview.Filter{Status: jobstore.StatusRunning})
	if len(recs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(recs))
	for _, rec := range recs {
		ids = append(ids, rec.JobID)
	}
	return ids
}

func sessionRunningWorkIDs(s *Session) []string {
	ids := sessionRunningJobIDs(s)
	ids = append(ids, s.runningDetachedProcessIDs()...)
	for _, row := range delegateRowsForSession(s, false) {
		if row.snapshot.lifecycle == delegateLifecycleRunning {
			ids = append(ids, "delegate "+row.snapshot.id)
		}
	}
	return ids
}

func (s *Session) recordDetachedProcess(process execenv.DetachedProcess) {
	if s == nil || process.PID <= 0 || process.Done == nil {
		return
	}
	s.mu.Lock()
	s.detachedProcesses = append(s.detachedProcesses, sessionDetachedProcess{pid: process.PID, done: process.Done})
	s.mu.Unlock()
}

func (s *Session) runningDetachedProcessIDs() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	alive := s.detachedProcesses[:0]
	ids := make([]string, 0, len(s.detachedProcesses))
	for _, process := range s.detachedProcesses {
		select {
		case <-process.done:
			continue
		default:
			alive = append(alive, process)
			ids = append(ids, fmt.Sprintf("detached process (pid %d)", process.pid))
		}
	}
	s.detachedProcesses = alive
	return ids
}

func projectJobRecordForViewer(viewer, assessor *Session, rec *jobstore.JobRecord) jobListEntry {
	now := time.Now()
	if viewer != nil && viewer.clock != nil {
		now = viewer.clock.Now()
	}
	if assessor != nil && assessor.jobManager != nil {
		now = assessor.jobManager.now()
	}
	return projectJobRecordAt(viewer, assessor, rec, now)
}

func projectJobRecordAt(_, _ *Session, rec *jobstore.JobRecord, now time.Time) jobListEntry {
	statusView := jobview.ProjectJobStatus(now, rec)
	return jobListEntry{
		ID:                 rec.JobID,
		JobID:              rec.JobID,
		Kind:               statusView.Kind,
		Type:               string(rec.Type),
		Status:             string(rec.Status),
		Phase:              statusView.Phase,
		Reason:             statusView.Reason,
		Description:        statusView.Description,
		ParentJobID:        jobview.OptionalString(rec.ParentJobID),
		ParentDelegateID:   jobview.OptionalString(rec.ParentDelegateID),
		OwnerSessionID:     rec.OwnerSessionID,
		VisibleToSessionID: rec.VisibleToSession,
		TranscriptRef:      jobview.OptionalString(statusView.TranscriptRef),
		ExhaustionBudget:   rec.ExhaustionBudget,
		ExhaustionLimit:    rec.ExhaustionLimit,
		StartedAt:          statusView.StartedAt,
		EndedAt:            statusView.EndedAt,
		RunningForMS:       statusView.RunningForMS,
		DurationMS:         statusView.DurationMS,
		QuietForMS:         statusView.QuietForMS,
		LastEventAt:        statusView.LastEventAt,
		LastActivity:       statusView.LastEventAt,
		ExitCode:           rec.ExitCode,
		TotalBytes:         rec.OutputBytes,
		Command:            jobview.OptionalString(rec.Command),
	}
}

func jobListOutputMaxChars(reg *tool.Registry) int {
	if reg != nil {
		if registered := reg.Get("job_list"); registered != nil {
			return registered.Limit.MaxChars
		}
	}
	return jobToolResultDefaultMaxChar
}

func jobToolResultMaxChars(reg *tool.Registry, name string) int {
	if reg == nil {
		return jobToolResultDefaultMaxChar
	}
	registered := reg.Get(name)
	if registered == nil || registered.Limit.MaxChars <= 0 {
		return jobToolResultDefaultMaxChar
	}
	if registered.Limit.MaxChars < jobToolResultMinJSONChars {
		return jobToolResultMinJSONChars
	}
	return registered.Limit.MaxChars
}

func enforceJobToolJSONLimits(reg *tool.Registry) {
	if reg == nil {
		return
	}
	overrides := map[string]schema.ToolOutputLimit{}
	for _, name := range []string{"job_status", "job_list", "job_stop", "delegate", "job_watch", "delegate_send"} {
		registered := reg.Get(name)
		if registered == nil || registered.Limit.MaxChars >= jobToolResultMinJSONChars {
			continue
		}
		overrides[name] = schema.ToolOutputLimit{MaxChars: jobToolResultMinJSONChars, Strategy: registered.Limit.Strategy}
	}
	if len(overrides) > 0 {
		reg.OverrideLimits(overrides)
	}
}

func jobListTool(s *Session, args map[string]any, maxChars int) (any, error) {
	if _, hub := args["hub"]; hub {
		return nil, errors.New("hub discovery requires authenticated dispatch")
	}
	jm, err := sessionJobManager(s)
	if err != nil {
		return "", err
	}
	filter, err := jobListFilterFromArgs(args)
	if err != nil {
		return "", err
	}
	now := s.sclock().Now()
	items, err := stableJobListCandidates(s, jm, filter, now)
	if err != nil {
		return "", err
	}
	slices.SortFunc(items, func(a, b jobListEntry) int {
		return jobview.CompareActivity(jobListItemActivity(a), a.ID, jobListItemActivity(b), b.ID)
	})
	total := len(items)
	start, end := filter.Bounds(total)
	items = items[start:end]
	if filter.Offset > 0 && len(items) == 0 {
		items = nil
	}
	s.mu.Lock()
	allowance := s.delegationAllowance
	s.mu.Unlock()
	result := jobListResult{
		Items:         items,
		Count:         len(items),
		Offset:        filter.Offset,
		Total:         total,
		TurnSlots:     turnSlotOccupancyOf(s),
		Watches:       jm.liveWatchSummaries(),
		RecentWatches: jm.recentWatchSummaries(),
	}
	if canGrantDelegation(allowance) {
		result.DelegationAllowance = allowance
	}
	return tool.StateResult{Output: formatJobList(result, maxChars), State: result}, nil
}

func stableJobListCandidates(s *Session, jm *jobManager, filter jobview.Filter, now time.Time) ([]jobListEntry, error) {
	shellFilter := filter
	if shellFilter.Type == "" {
		shellFilter.Type = jobstore.JobShell
	} else if shellFilter.Type != jobstore.JobShell {
		shellFilter.Types = []jobstore.JobType{jobstore.JobShell}
	}
	shellFilter.Offset = 0
	shellFilter.Limit = 0

	var shellItems []jobListEntry
	if filter.IncludeDescendants {
		shellFilter.Status = ""
		shellFilter.Statuses = nil
		rows, _, err := s.walkDescendantJobs(shellFilter)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Type != string(jobstore.JobShell) {
				continue
			}
			row.ID = row.JobID
			shellItems = append(shellItems, row)
		}
	} else {
		records, _, err := jm.listing().ListPage(shellFilter)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			if record.Type != jobstore.JobShell {
				continue
			}
			row := projectJobRecordAt(s, s, record, now)
			row.ID = row.JobID
			shellItems = append(shellItems, row)
		}
	}

	items := make([]jobListEntry, 0, len(shellItems))
	for _, item := range shellItems {
		if filter.Matches(jobstore.Status(item.Status), jobstore.JobType(item.Type)) {
			items = append(items, item)
		}
	}
	nameMap := s.currentToolNameMap()
	for _, visible := range delegateRowsForSession(s, filter.IncludeNested || filter.IncludeDescendants) {
		item := projectDelegateListItem(now, visible, nameMap)
		if filter.Matches(jobstore.Status(item.Status), jobstore.JobType(item.Type)) {
			items = append(items, item)
		}
	}
	return items, nil
}

func turnSlotOccupancyOf(s *Session) *turnSlotOccupancy {
	if s == nil {
		return nil
	}
	var total, jobs, limit int64
	if s.delegateController != nil {
		total, limit = s.delegateController.admittedTurns()
		jobs = total
	} else {
		limit = int64(s.cfg.MaxConcurrentDelegateTurns)
		if limit <= 0 {
			limit = defaultMaxConcurrentDelegateTurns
		}
	}
	var drives int64
	if s.delegateController != nil {
		drives = s.delegateController.admittedDrives()
	}
	if s.driveCounter != nil {
		legacyDrives, _ := s.driveCounter.Occupancy()
		drives += legacyDrives
	}
	if total == 0 && drives == 0 {
		return nil
	}
	return &turnSlotOccupancy{InUse: total, Cap: limit, Jobs: jobs, Drives: drives}
}

type delegateVisibleRow struct {
	snapshot delegateSnapshot
	depth    int
}

func delegateRowsForSession(s *Session, includeDescendants bool) []delegateVisibleRow {
	if s == nil || s.delegateController == nil {
		return nil
	}
	snapshots := s.delegateController.Snapshot().rows
	byID := make(map[string]delegateSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		byID[snapshot.id] = snapshot
	}
	depths := make(map[string]int)
	for _, snapshot := range snapshots {
		if !delegateRowVisibleTo(s, snapshot.parentID, snapshot.descriptor.OwnerSessionID, snapshot.descriptor.VisibleSessionID) {
			continue
		}
		depths[snapshot.id] = 0
	}
	if includeDescendants {
		for changed := true; changed; {
			changed = false
			for _, snapshot := range snapshots {
				if _, known := depths[snapshot.id]; known {
					continue
				}
				parentDepth, parentVisible := depths[snapshot.parentID]
				if !parentVisible {
					continue
				}
				depths[snapshot.id] = parentDepth + 1
				changed = true
			}
		}
	}
	rows := make([]delegateVisibleRow, 0, len(depths))
	for id, depth := range depths {
		rows = append(rows, delegateVisibleRow{snapshot: byID[id], depth: depth})
	}
	slices.SortFunc(rows, func(a, b delegateVisibleRow) int { return cmp.Compare(a.snapshot.id, b.snapshot.id) })
	return rows
}

func projectDelegateListItem(now time.Time, visible delegateVisibleRow, nameMap ...map[string]string) jobListEntry {
	snapshot := visible.snapshot
	status := projectDelegateStatus(now, snapshot, nameMap...)
	resumable := snapshot.resumable
	tools := append([]string(nil), snapshot.descriptor.ToolNameCeiling...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	item := jobListEntry{
		ID:                   snapshot.id,
		Kind:                 "delegate",
		Type:                 "delegate",
		Status:               status.Status,
		Phase:                string(snapshot.phase),
		Name:                 snapshot.descriptor.Name,
		Description:          snapshot.descriptor.Description,
		OwnerSessionID:       snapshot.descriptor.OwnerSessionID,
		VisibleToSessionID:   snapshot.descriptor.VisibleSessionID,
		TranscriptRef:        jobview.OptionalString(snapshot.transcriptRef),
		Resumable:            &resumable,
		NotResumableReason:   jobview.OptionalString(snapshot.notResumableReason),
		StartedAt:            status.RunStartedAt,
		RunningForMS:         status.RunningForMS,
		DurationMS:           status.DurationMS,
		QuietForMS:           status.QuietForMS,
		LastActivity:         jobview.OptionalString(status.LatestActivityAt),
		Depth:                visible.depth,
		Task:                 snapshot.descriptor.Task,
		AgentType:            snapshot.descriptor.AgentType,
		Tools:                tools,
		Model:                snapshot.descriptor.ResolvedModel,
		ReasoningEffort:      snapshot.descriptor.Config.ReasoningEffort,
		ParentDelegateID:     jobview.OptionalString(snapshot.parentID),
		LatestActivitySortAt: snapshot.latestActivityAt,
	}
	if snapshot.lastOutcome != nil {
		item.Reason = jobview.OptionalString(snapshot.lastOutcome.Reason)
		item.ExhaustionBudget = string(snapshot.lastOutcome.ExhaustionBudget)
		item.ExhaustionLimit = snapshot.lastOutcome.ExhaustionLimit
		endedAt := snapshot.lastOutcome.EndedAt
		item.EndedAt = jobview.OptionalTime(&endedAt)
	}
	return item
}

func jobStatusTool(s *Session, args map[string]any, maxChars int) (any, error) {
	if _, hub := args["hub"]; hub {
		return nil, errors.New("hub status requires authenticated dispatch")
	}
	target := strings.TrimSpace(tool.StringArg(args, "job_id"))
	if target == "" {
		return "", errors.New("invalid_request: job_id is required")
	}
	if strings.HasPrefix(target, "dlg_") {
		return delegateStatusTool(s, target, maxChars)
	}
	jm, rec, err := s.nestedOrLocalJobManager(target)
	if err != nil {
		return "", err
	}
	if string(rec.Type) == jobstore.DelegateResourceType {
		return "", fmt.Errorf("legacy_delegate_activation: %s is a retired delegate activation alias; use its stable delegate_id", target)
	}
	if live, liveErr := jm.findJobRecord(target); liveErr == nil {
		rec = live
	}
	out := jobview.ProjectJobStatus(jm.now(), rec)
	rendered, err := toolexec.MarshalBoundedJSON(out, maxChars)
	if err != nil {
		return "", err
	}
	return tool.StateResult{Output: rendered, State: out}, nil
}

func delegateStatusTool(s *Session, delegateID string, maxChars int) (any, error) {
	if s == nil || s.delegateController == nil {
		return "", errors.New("delegate controller is unavailable")
	}
	rows := delegateRowsForSession(s, true)
	var row *delegateVisibleRow
	for i := range rows {
		if rows[i].snapshot.id == delegateID {
			row = &rows[i]
			break
		}
	}
	if row == nil {
		return "", fmt.Errorf("not_controllable: stable delegate %s is not visible to this session", delegateID)
	}
	out := projectDelegateStatus(s.sclock().Now(), row.snapshot, s.currentToolNameMap())
	rendered, err := toolexec.MarshalBoundedJSON(out, maxChars)
	if err != nil {
		return "", err
	}
	return tool.StateResult{Output: rendered, State: out}, nil
}

func (jm *jobManager) consumeTerminalJobNotification(readerID string, rec *jobstore.JobRecord) (markErr, forwardErr error) {
	if jm == nil || rec == nil || rec.TerminalGen == "" {
		return nil, nil
	}
	if !rec.Status.IsTerminal() || (rec.NotifyState != jobstore.NotifyPending && rec.NotifyState != jobstore.NotifyNotArmed) {
		return nil, nil
	}
	ownerSessionID := rec.OwnerSessionID
	if ownerSessionID == "" {
		ownerSessionID = jm.sessionID
	}
	if ownerSessionID != readerID {
		return nil, nil
	}
	consumed := jobstore.Event{
		Kind:        jobstore.EventJobNotificationConsumed,
		TS:          jm.now(),
		JobID:       rec.JobID,
		TerminalGen: rec.TerminalGen,
	}
	if err := jm.appendEvent(consumed); err != nil {
		return err, nil
	}
	rec.NotifyState = jobstore.NotifyConsumed
	if jm.consume != nil {
		jm.consume(rec.JobID)
	}
	if err := jm.forwardSnapshot(consumed); err != nil {
		return nil, err
	}
	return nil, nil
}

func jobStopTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	target := strings.TrimSpace(tool.StringArg(args, "job_id"))
	if target == "" {
		return "", errors.New("invalid_request: job_id is required")
	}
	maxWaitMS := 0
	if n, ok := tool.IntArg(args, "max_wait_ms"); ok && n != 0 {
		if n < 0 {
			return "", errors.New("invalid_request: max_wait_ms must be non-negative")
		}
		maxWaitMS = n
	}
	if strings.HasPrefix(target, "dlg_") {
		return stopDelegate(ctx, s, target, maxWaitMS)
	}
	jm, err := sessionJobManager(s)
	if err != nil {
		return "", err
	}
	targetJM := jm
	if routed, rec, err := s.nestedOrLocalJobManager(target); err == nil {
		if string(rec.Type) == jobstore.DelegateResourceType {
			return "", fmt.Errorf("legacy_delegate_activation: %s is a retired delegate activation alias; use its stable delegate_id", target)
		}
		targetJM = routed
	}
	var childStopErr error
	if tool.BoolArg(args, "include_children") {
		_, childStopErr = s.stopChildren(target)
	}
	var previousStatus jobstore.Status
	if _, pre, lookupErr := s.nestedOrLocalJobManager(target); lookupErr == nil && pre != nil {
		previousStatus = pre.Status
	}
	rec, err := s.stopNestedOrLocal(target)
	if err != nil {
		return "", errors.Join(childStopErr, err)
	}
	if maxWaitMS > 0 {
		done := targetJM.waitForJobDone(ctx, target, clampJobBlockTimeout(maxWaitMS))
		if _, latest, err := s.nestedOrLocalJobManager(target); err == nil {
			rec = latest
		}
		if !done && rec != nil && !rec.Status.IsTerminal() {
			pending := rec.Clone()
			pending.Reason = "stop_pending"
			rec = pending
		}
	}
	if childStopErr != nil {
		return "", childStopErr
	}
	_ = maxChars
	stop := jobStopResult{
		ID:             rec.JobID,
		JobID:          rec.JobID,
		Type:           string(rec.Type),
		Status:         string(rec.Status),
		Reason:         jobview.OptionalString(rec.Reason),
		PreviousStatus: string(previousStatus),
		Outcome:        classifyStopOutcome(previousStatus, rec),
	}
	return tool.StateResult{Output: formatJobStop(stop), State: stop}, nil
}

func stopDelegate(ctx context.Context, s *Session, delegateID string, maxWaitMS int) (any, error) {
	if s == nil || s.delegateController == nil {
		return "", errors.New("delegate controller is unavailable")
	}
	actor, err := s.delegateActor(ctx)
	if err != nil {
		return "", err
	}
	result, cancelPlan, plans, err := s.delegateController.StopSubtreeAndDrive(ctx, actor, delegateID)
	if err != nil {
		return "", err
	}
	executeDelegateCancelPlan(cancelPlan)
	s.stopSubtreeDrives(delegateID)
	s.endSubtreeOwnTimers(delegateID)
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		return "", err
	}
	completed := false
	if maxWaitMS > 0 {
		completed = waitForDelegateStopDone(ctx, s, result.done, clampJobBlockTimeout(maxWaitMS))
	}
	live := s.liveWatchesDeliveringToDelegate(delegateID)
	stop := delegateStopJobResult(result, completed, actor.describe())
	stop.LiveWatches = live
	if completed {
		populateDelegateStopEvidence(&stop, s, delegateID)
	}
	return tool.StateResult{Output: formatJobStop(stop), State: stop}, nil
}

func populateDelegateStopEvidence(stop *jobStopResult, s *Session, delegateID string) {
	for _, row := range delegateRowsForSession(s, true) {
		if row.snapshot.id != delegateID {
			continue
		}
		resumable := row.snapshot.resumable
		stop.Resumable = &resumable
		stop.NotResumableReason = row.snapshot.notResumableReason
		if packet := row.snapshot.latestPacket; packet != nil && len(packet.Metadata) != 0 {
			var metadata delegateTerminalPacketMetadata
			if err := json.Unmarshal(packet.Metadata, &metadata); err == nil {
				stop.ScratchPath = metadata.ScratchPath
				if wt := metadata.Worktree; wt != nil {
					stop.Worktree = &delegateWorktreeReport{
						Path: wt.Path, Branch: wt.Branch, HeadSHA: wt.HeadSHA, Ahead: wt.Ahead, Dirty: wt.Dirty, Unchanged: wt.Unchanged,
					}
				}
			}
		}
		return
	}
}

func waitForDelegateStopDone(ctx context.Context, s *Session, done <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-done:
		return true
	default:
	}
	timer := s.sclock().NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C():
		return false
	case <-ctx.Done():
		return false
	}
}

func delegateStopJobResult(result delegateStopResult, completed bool, requestedBy string) jobStopResult {
	reason := "stop_pending"
	status := string(jobstore.StatusRunning)
	outcome := "stop_requested"
	if completed {
		reason = "stopped_by_parent"
		status = string(result.lifecycle)
		outcome = result.outcome
	}
	return jobStopResult{
		ID:             result.id,
		JobID:          result.id,
		Type:           "delegate",
		Status:         status,
		Reason:         &reason,
		PreviousStatus: string(result.previousLifecycle),
		Outcome:        outcome,
		RequestedBy:    requestedBy,
	}
}

func projectDelegateStatus(now time.Time, snapshot delegateSnapshot, nameMap ...map[string]string) delegateStatusResult {
	descriptor := snapshot.descriptor
	tools := append([]string(nil), descriptor.ToolNameCeiling...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	out := delegateStatusResult{
		ID:                 snapshot.id,
		Type:               "delegate",
		Status:             string(snapshot.lifecycle),
		Phase:              string(snapshot.phase),
		Name:               descriptor.Name,
		Task:               descriptor.Task,
		Description:        descriptor.Description,
		AgentType:          descriptor.AgentType,
		Tools:              tools,
		Model:              descriptor.ResolvedModel,
		ReasoningEffort:    descriptor.Config.ReasoningEffort,
		Resumable:          snapshot.resumable,
		NeedsAttention:     snapshot.needsAttention,
		NotResumableReason: snapshot.notResumableReason,
		TranscriptRef:      snapshot.transcriptRef,
		LastOutcome:        snapshot.lastOutcome,
		Cwd:                descriptor.WorkingDir,
		Isolation:          descriptor.Isolation,
		ActivityReports:    snapshot.activityReports,
	}
	if descriptor.Sandbox != nil {
		out.SandboxMode = descriptor.Sandbox.Mode
		net := true
		if descriptor.Sandbox.Network != nil {
			net = *descriptor.Sandbox.Network
		}
		out.SandboxNetwork = &net
	}
	if !snapshot.runStartedAt.IsZero() {
		out.RunStartedAt = snapshot.runStartedAt.UTC().Format(time.RFC3339Nano)
	}
	if !snapshot.latestActivityAt.IsZero() {
		out.LatestActivityAt = snapshot.latestActivityAt.UTC().Format(time.RFC3339Nano)
	}
	if snapshot.currentRunOpen && !snapshot.runStartedAt.IsZero() {
		running := max(now.Sub(snapshot.runStartedAt).Milliseconds(), int64(0))
		out.RunningForMS = &running
		quietSince := snapshot.latestActivityAt
		if quietSince.IsZero() {
			quietSince = snapshot.runStartedAt
		}
		quiet := max(now.Sub(quietSince).Milliseconds(), int64(0))
		out.QuietForMS = &quiet
	} else if snapshot.lastOutcome != nil && !snapshot.runStartedAt.IsZero() && !snapshot.lastOutcome.EndedAt.IsZero() {
		duration := max(snapshot.lastOutcome.EndedAt.Sub(snapshot.runStartedAt).Milliseconds(), int64(0))
		out.DurationMS = &duration
	}
	return out
}

func marshalDelegateSendResult(res sendMessageResult, maxChars int, nameMap ...map[string]string) (any, error) {
	_ = maxChars
	out := delegateSendResultFrom(res, nameMap...)
	return tool.StateResult{
		Output:  formatDelegateSend(out),
		State:   out,
		IsError: res.Status == jobstore.StatusFailed,
	}, nil
}

func delegateSendResultFrom(res sendMessageResult, nameMap ...map[string]string) delegateSendResult {
	tools := append([]string(nil), res.Tools...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	out := delegateSendResult{
		DelegateID:          res.DelegateID,
		Type:                res.Type,
		Status:              string(res.Status),
		Reason:              jobview.OptionalString(res.Reason),
		ExhaustionBudget:    res.ExhaustionBudget,
		ExhaustionLimit:     res.ExhaustionLimit,
		Resumable:           res.Resumable,
		RunningInBackground: res.RunningInBackground,
		TimedOut:            res.TimedOut,
		Action:              res.Action,
		TranscriptRef:       res.TranscriptRef,
		Warnings:            append([]string(nil), res.Warnings...),
		Task:                res.Task,
		Description:         res.Description,
		AgentType:           res.AgentType,
		Tools:               tools,
		RequestedModel:      res.RequestedModel,
		ResolvedProfileID:   res.ResolvedProfileID,
		ResolvedModel:       res.ResolvedModel,
		Name:                res.Name,
		ReasoningEffort:     res.ReasoningEffort,
		RunStartedAt:        res.RunStartedAt,
		RunEndedAt:          res.RunEndedAt,
		LatestActivityAt:    res.LatestActivityAt,
		CumulativeUsage:     res.CumulativeUsage,
		Worktree:            res.Worktree,
	}
	if !res.RunningInBackground || res.TimedOut {
		out.Output = &res.Output
		out.Truncated = &res.Truncated
	}
	if res.StructuredResult != nil || res.StructuredResultValidSet {
		valid := res.StructuredResultValid
		out.StructuredResult = res.StructuredResult
		out.StructuredResultValid = &valid
		out.StructuredResultReason = res.StructuredResultReason
	}
	for _, packet := range res.Earlier {
		earlier := sendMessageResult{DelegateID: res.DelegateID, Type: res.Type, TranscriptRef: res.TranscriptRef}
		if packet.Kind == delegatestore.PacketUpdate {
			earlier.Action = "update"
			message, err := delegateUpdateMessage(packet)
			if err != nil {
				message = err.Error()
			}
			earlier.Output = message
		} else {
			completeDelegateSendResult(&earlier, packet, nameMap...)
		}
		out.EarlierResults = append(out.EarlierResults, delegateSendResultFrom(earlier, nameMap...))
	}
	return out
}

type watchToolHost struct {
	session *Session
	jm      *jobManager
}

func (h watchToolHost) CreateLocal(req watch.Request) (watch.Result, error) {
	if req.Target != "" && strings.HasPrefix(req.Target, "job_") {
		if ownerRes, forwarded, ownerErr := h.session.configureDescendantReceiverWatch(req); forwarded || ownerErr != nil {
			return ownerRes, ownerErr
		}
	}
	return h.jm.configureWatch(req)
}

func (h watchToolHost) CreateStable(ctx context.Context, source watch.Source, req watch.Request) (watch.Result, error) {
	if h.session.delegateController == nil {
		if source.Kind == watch.ParentSession {
			return watch.Result{}, errors.New("source_not_watchable: stable delegate controller is unavailable")
		}
		return watch.Result{}, errors.New("delegate controller is unavailable")
	}
	actor, err := h.session.delegateActor(ctx)
	if err != nil {
		return watch.Result{}, err
	}
	if source.Kind == watch.ParentSession {
		binding, bindErr := h.session.delegateController.ResolveParentWatchSource(actor)
		if bindErr != nil {
			return watch.Result{}, bindErr
		}
		return h.session.configureStableWatchOnSource("parent", binding, req)
	}
	binding, bindErr := h.session.delegateController.ResolveStableWatchSource(actor, source.Public)
	if bindErr != nil {
		return watch.Result{}, bindErr
	}
	return h.session.configureStableWatchOnSource(source.Public, binding, req)
}

func (h watchToolHost) Clear(watchID string) (watch.Result, error) {
	local, err := h.jm.hasWatchID(watchID)
	if err != nil {
		return watch.Result{}, err
	}
	if local {
		res, clearErr := h.jm.clearWatchByID(watchID)
		if clearErr == nil {
			h.session.cancelHubWatch(watchID)
		}
		return res, clearErr
	}
	if ownerRes, found, ownerErr := h.session.clearStableReceiverWatchByID(watchID); found || ownerErr != nil {
		return ownerRes, ownerErr
	}
	if receiverSession, receiverDelegate, ok := h.session.receiverWatchAnywhereByID(watchID); ok {
		if h.session.delegateController == nil || !h.session.delegateController.watchClearAuthority(h.session.ID(), h.session.owningDelegateID, receiverSession, receiverDelegate) {
			receiver := receiverDelegate
			if receiver == "" {
				receiver = "session " + receiverSession
			}
			return watch.Result{}, fmt.Errorf("invalid_request: watch %s delivers to %s, which this session may not clear", watchID, receiver)
		}
		holder := h.session.jobManagerHoldingWatch(watchID)
		if holder == nil {
			holder = h.jm
		}
		return holder.clearReceiverWatchByID(watchID, receiverSession, receiverDelegate)
	}
	return h.jm.clearWatchByID(watchID)
}

func (h watchToolHost) List() watch.ListResult {
	return h.session.watchListToolResultWithDescendantReceivers(h.jm.watchListToolResult())
}

func (h watchToolHost) Inspect(watchID string) watch.InspectResult {
	inspect := h.jm.inspectWatchByID(watchID)
	if watch.InspectFound(inspect) {
		return inspect
	}
	if ownerInspect, found := h.session.inspectDescendantReceiverWatchByID(watchID); found {
		return ownerInspect
	}
	return inspect
}

func jobWatchToolWithContext(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	jm, err := sessionJobManager(s)
	if err != nil {
		return "", err
	}
	return watch.ExecTool(ctx, watchToolHost{session: s, jm: jm}, args, s.resultToolName(), s.cfg.TurnEndsProcess, maxChars)
}

func (s *Session) configureStableWatchOnSource(sourcePublic string, binding delegateWatchSourceBinding, a watch.Request) (watch.Result, error) {
	if s == nil || binding.runtime == nil || binding.runtime.jobManager == nil || s.delegateController == nil {
		return watch.Result{}, errors.New("source_not_watchable: stable watch source is unavailable")
	}
	a.Source = sourcePublic
	a.Target = watch.Caller
	a.ReceiverSessionID = s.ID()
	a.ReceiverDelegateID = s.owningDelegateID
	a.StableReceiver = true
	a.ReceiverSendInternal = true
	if binding.lease != nil {
		a.SourceDelegateID = binding.lease.delegateID
		a.SourceGeneration = binding.lease.generation
	}
	return binding.runtime.jobManager.configureWatch(a)
}

func (s *Session) configureDescendantReceiverWatch(a watch.Request) (watch.Result, bool, error) {
	if s == nil || !strings.HasPrefix(a.Target, "job_") {
		return watch.Result{}, false, nil
	}
	ownerJM, ownerSess, _, _, ok := s.resolveDescendantJobOwner(a.Target)
	if !ok || ownerJM == nil || ownerSess == nil {
		return watch.Result{}, false, nil
	}
	childArgs := a
	childArgs.ReceiverSessionID = s.ID()
	childArgs.ReceiverDelegateID = ""
	childArgs.ReceiverNotify = s.enqueueJobNotificationAndNotify
	childArgs.ReceiverHoldWake = s.holdJobNotificationWake
	res, err := ownerJM.configureWatch(childArgs)
	return res, true, err
}

func (s *Session) watchListToolResultWithDescendantReceivers(local watch.ListResult) watch.ListResult {
	for _, child := range s.watchHolderSessions() {
		descendant := child.jobManager.watchListToolResultForReceiverShapes(s.ID(), s.owningDelegateID)
		local.Watches = append(local.Watches, descendant.Watches...)
		local.RecentWatches = append(local.RecentWatches, descendant.RecentWatches...)
	}
	return watch.MergeRows(local, watchHistoryCap)
}

func (s *Session) inspectDescendantReceiverWatchByID(watchID string) (watch.InspectResult, bool) {
	for _, child := range s.watchHolderSessions() {
		if inspect, ok := child.jobManager.inspectReceiverWatchByIDShapes(watchID, s.ID(), s.owningDelegateID); ok {
			return inspect, true
		}
	}
	return watch.InspectResult{}, false
}

func (s *Session) clearStableReceiverWatchByID(watchID string) (watch.Result, bool, error) {
	for _, child := range s.watchHolderSessions() {
		if _, ok := child.jobManager.inspectReceiverWatchByID(watchID, s.ID(), s.owningDelegateID); !ok {
			continue
		}
		res, err := child.jobManager.clearReceiverWatchByID(watchID, s.ID(), s.owningDelegateID)
		return res, true, err
	}
	return watch.Result{}, false, nil
}

func (s *Session) receiverWatchAnywhereByID(watchID string) (receiverSessionID, receiverDelegateID string, found bool) {
	if s == nil || watchID == "" {
		return "", "", false
	}
	if s.jobManager != nil {
		if receiverSession, receiverDelegate, ok := s.jobManager.watchReceiverIdentity(watchID); ok {
			return receiverSession, receiverDelegate, true
		}
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager == s.jobManager {
			continue
		}
		if receiverSession, receiverDelegate, ok := holder.jobManager.watchReceiverIdentity(watchID); ok {
			return receiverSession, receiverDelegate, true
		}
	}
	return "", "", false
}

func (s *Session) jobManagerHoldingWatch(watchID string) *jobManager {
	if s == nil || watchID == "" {
		return nil
	}
	holders := make([]*jobManager, 0, 2)
	if s.jobManager != nil {
		holders = append(holders, s.jobManager)
	}
	for _, holder := range s.watchHolderSessions() {
		if holder.jobManager != s.jobManager {
			holders = append(holders, holder.jobManager)
		}
	}
	for _, holder := range holders {
		if _, _, found := holder.watchReceiverIdentity(watchID); found {
			return holder
		}
	}
	return nil
}

func (s *Session) stableWatchSourceSessions() []*Session {
	if s == nil || s.delegateController == nil {
		return s.liveDescendantSessions()
	}
	return s.delegateController.watchSourceSessions()
}

func (s *Session) watchHolderSessions() []*Session {
	if s == nil {
		return nil
	}
	sessionSeen := make(map[*Session]struct{})
	var sessions []*Session
	add := func(session *Session) {
		if session == nil {
			return
		}
		if _, ok := sessionSeen[session]; ok {
			return
		}
		sessionSeen[session] = struct{}{}
		sessions = append(sessions, session)
	}
	addTree := func(root *Session) {
		add(root)
		for _, descendant := range root.liveDescendantSessions() {
			add(descendant)
		}
	}
	for _, source := range s.stableWatchSourceSessions() {
		addTree(source)
	}
	addTree(s)
	managerSeen := make(map[*jobManager]struct{})
	out := make([]*Session, 0, len(sessions))
	for _, session := range sessions {
		if session.jobManager == nil {
			continue
		}
		if _, ok := managerSeen[session.jobManager]; ok {
			continue
		}
		managerSeen[session.jobManager] = struct{}{}
		out = append(out, session)
	}
	return out
}

func (s *Session) liveWatchesDeliveringToDelegate(delegateID string) []watch.Summary {
	if s == nil || delegateID == "" || s.delegateController == nil {
		return nil
	}
	receiverKeys := s.delegateController.subtreeReceiverKeysForDelegate(delegateID)
	if len(receiverKeys) == 0 {
		return nil
	}
	var entries []watch.Summary
	for _, holder := range s.watchHolderSessions() {
		for _, key := range receiverKeys {
			entries = append(entries, holder.jobManager.liveWatchSummariesForReceiver(key.sessionID, key.delegateID)...)
		}
	}
	slices.SortStableFunc(entries, watch.CompareSummaries)
	return entries
}

func (s *Session) liveDescendantSessions() []*Session {
	if s == nil {
		return nil
	}
	var out []*Session
	for _, child := range s.liveSubagentSessions() {
		out = append(out, child)
		out = append(out, child.liveDescendantSessions()...)
	}
	return out
}
