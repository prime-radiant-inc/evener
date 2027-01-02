package delegatetree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	watchpkg "primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
)

const (
	// ToolResultDefaultMaxChars is the default output budget for job and delegate tool results.
	ToolResultDefaultMaxChars = 20_000
	// ToolResultMinJSONChars is the minimum output budget guaranteed for JSON job/delegate tool results.
	ToolResultMinJSONChars = 800
)

// WorktreeReport is the isolation lane's state as delegate tool results carry
// it on the wire.
type WorktreeReport struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	HeadSHA string `json:"head_sha"`
	Ahead   int    `json:"ahead_commits"`
	Dirty   bool   `json:"dirty"`
	// Unchanged means no commits past the base on HEAD or the branch, and nothing
	// modified, staged or untracked. Ignored files do not count.
	Unchanged bool `json:"unchanged,omitempty"`
	// DisposalHint carries the completion nudge. It MUST be exported so
	// encoding/json retains it.
	DisposalHint string `json:"disposal_hint,omitempty"`
}

// Line formats the worktree report as printed in a tool result.
func (r *WorktreeReport) Line() string {
	return fmt.Sprintf("worktree: path=%s, branch=%s, head=%s, %d commits ahead, dirty=%t, unchanged=%t",
		r.Path, r.Branch, r.HeadSHA, r.Ahead, r.Dirty, r.Unchanged)
}

// TurnSlotOccupancy is the live occupancy snapshot surfaced in job_list and
// DetailedStatus while any delegate-turn slot is held.
type TurnSlotOccupancy struct {
	InUse  int64 `json:"in_use"`
	Cap    int64 `json:"cap"`
	Jobs   int64 `json:"jobs"`
	Drives int64 `json:"drive_turns"`
}

// JobListResult is the wire result for job_list.
type JobListResult struct {
	Items               []JobListEntry           `json:"items"`
	Jobs                []JobListEntry           `json:"-"`
	Count               int                      `json:"count"`
	Offset              int                      `json:"offset,omitempty"`
	Total               int                      `json:"total"`
	TurnSlots           *TurnSlotOccupancy       `json:"turn_slots,omitempty"`
	Watches             []watchpkg.Summary       `json:"watches,omitempty"`
	RecentWatches       []watchpkg.RecentSummary `json:"recent_watches,omitempty"`
	DelegationAllowance int                      `json:"delegation_allowance,omitempty"`
}

// JobListEntry is one shell or delegate row returned by job_list.
type JobListEntry struct {
	ID                   string    `json:"id"`
	JobID                string    `json:"job_id,omitempty"`
	Kind                 string    `json:"kind"`
	Type                 string    `json:"type"`
	Status               string    `json:"status"`
	Phase                string    `json:"phase,omitempty"`
	Reason               *string   `json:"reason,omitempty"`
	Name                 string    `json:"name,omitempty"`
	Description          string    `json:"description"`
	Task                 string    `json:"task,omitempty"`
	AgentType            string    `json:"agent_type,omitempty"`
	Tools                []string  `json:"tools,omitempty"`
	Model                string    `json:"model,omitempty"`
	ReasoningEffort      string    `json:"reasoning_effort,omitempty"`
	ParentJobID          *string   `json:"parent_job_id,omitempty"`
	ParentDelegateID     *string   `json:"parent_delegate_id,omitempty"`
	OwnerSessionID       string    `json:"owner_session_id"`
	VisibleToSessionID   string    `json:"-"`
	TranscriptRef        *string   `json:"transcript_ref,omitempty"`
	ExhaustionBudget     string    `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit      int       `json:"exhaustion_limit,omitempty"`
	Resumable            *bool     `json:"resumable,omitempty"`
	NotResumableReason   *string   `json:"not_resumable_reason,omitempty"`
	StartedAt            string    `json:"started_at"`
	EndedAt              *string   `json:"ended_at,omitempty"`
	RunningForMS         *int64    `json:"running_for_ms,omitempty"`
	DurationMS           *int64    `json:"duration_ms,omitempty"`
	QuietForMS           *int64    `json:"quiet_for_ms,omitempty"`
	LastEventAt          *string   `json:"last_event_at,omitempty"`
	LastActivity         *string   `json:"last_activity"`
	ExitCode             *int      `json:"exit_code,omitempty"`
	TotalBytes           int64     `json:"total_bytes"`
	Command              *string   `json:"command,omitempty"`
	Depth                int       `json:"depth,omitempty"`
	LatestActivitySortAt time.Time `json:"-"`
}

// JobListItemActivity returns the sort timestamp for a job_list entry.
func JobListItemActivity(item JobListEntry) time.Time {
	if !item.LatestActivitySortAt.IsZero() {
		return item.LatestActivitySortAt
	}
	for _, raw := range []*string{item.LastActivity, item.EndedAt} {
		if raw == nil || *raw == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, *raw); err == nil {
			return parsed
		}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, item.StartedAt); err == nil {
		return parsed
	}
	return time.Time{}
}

type jobListLabel struct {
	name, description string
}

// FormatJobList budgets previews without changing the selected page or its state.
func FormatJobList(out JobListResult, maxChars int) string {
	labels := make([]jobListLabel, len(out.Items))
	for i, j := range out.Items {
		description := j.Description
		if description == "" && j.Task != "" {
			description = j.Task
		}
		if description == "" && j.Command != nil {
			description = *j.Command
		}
		labels[i] = jobListLabel{
			name:        jobview.CollapseWhitespace(activitybound.Truncate(j.Name, activitybound.MaxLabelRunes)),
			description: jobview.CollapseWhitespace(activitybound.Truncate(description, activitybound.MaxLabelRunes)),
		}
	}
	full := renderJobList(out, labels, activitybound.MaxLabelRunes)
	if maxChars <= 0 || utf8.RuneCountInString(full) <= maxChars {
		return full
	}
	best := renderJobList(out, labels, 0)
	if utf8.RuneCountInString(best) >= maxChars {
		return best
	}
	low, high := 1, activitybound.MaxLabelRunes-1
	for low <= high {
		limit := low + (high-low)/2
		candidate := renderJobList(out, labels, limit)
		if utf8.RuneCountInString(candidate) <= maxChars {
			best = candidate
			low = limit + 1
		} else {
			high = limit - 1
		}
	}
	return best
}

func renderJobList(out JobListResult, labels []jobListLabel, labelLimit int) string {
	var b strings.Builder
	if len(out.Items) > 0 {
		b.WriteString("# id  type  status  label  [started · reason · exit · bytes]\n")
	}
	for i, j := range out.Items {
		fmt.Fprintf(&b, "%s  %s  %s", j.ID, j.Type, j.Status)
		if j.Depth > 0 {
			fmt.Fprintf(&b, "  depth=%d", j.Depth)
		}
		parts := make([]string, 0, 2)
		if name := activitybound.Truncate(labels[i].name, labelLimit); name != "" {
			parts = append(parts, name)
		}
		if label := activitybound.Truncate(labels[i].description, labelLimit); label != "" {
			parts = append(parts, label)
		}
		if len(parts) != 0 {
			fmt.Fprintf(&b, "  %s", strings.Join(parts, " — "))
		}
		var detail []string
		if started := jobview.ShortTimestamp(j.StartedAt); started != "" {
			detail = append(detail, "started "+started)
		}
		if j.Phase != "" {
			detail = append(detail, "phase "+j.Phase)
		}
		if j.RunningForMS != nil {
			detail = append(detail, fmt.Sprintf("running_for_ms %d", *j.RunningForMS))
		}
		if j.QuietForMS != nil {
			detail = append(detail, fmt.Sprintf("quiet_for_ms %d", *j.QuietForMS))
		}
		if j.TranscriptRef != nil && *j.TranscriptRef != "" {
			detail = append(detail, "transcript_ref "+*j.TranscriptRef)
		}
		if j.Reason != nil && *j.Reason != "" {
			detail = append(detail, *j.Reason)
		}
		if j.ExitCode != nil {
			detail = append(detail, fmt.Sprintf("exit %d", *j.ExitCode))
		}
		if j.Kind != "delegate" && j.Type != "delegate" {
			detail = append(detail, fmt.Sprintf("%d bytes", j.TotalBytes))
		}
		if j.Resumable != nil && *j.Resumable {
			detail = append(detail, "resumable")
		}
		fmt.Fprintf(&b, "  [%s]\n", strings.Join(detail, " · "))
	}
	if len(out.Items) == 0 {
		b.WriteString("No jobs.\n")
	}
	if out.Offset > 0 || out.Total > len(out.Items) {
		if len(out.Items) == 0 {
			fmt.Fprintf(&b, "\nshowing none of %d jobs (offset %d past end).", out.Total, out.Offset)
		} else {
			fmt.Fprintf(&b, "\nshowing %d-%d of %d jobs.", out.Offset+1, out.Offset+len(out.Items), out.Total)
		}
	} else {
		fmt.Fprintf(&b, "\n%d job(s).", out.Count)
	}
	if ts := out.TurnSlots; ts != nil {
		fmt.Fprintf(&b, " delegate turn slots: %d/%d in use (%d jobs, %d drive turns).", ts.InUse, ts.Cap, ts.Jobs, ts.Drives)
	}
	if out.DelegationAllowance > 0 {
		fmt.Fprintf(&b, " delegation_allowance: %d.", out.DelegationAllowance)
	}
	for _, w := range out.Watches {
		fmt.Fprintf(&b, "\nwatch %s → %s (%s)", w.ID, w.Source, w.Condition)
	}
	for _, w := range out.RecentWatches {
		fmt.Fprintf(&b, "\nrecent watch %s → %s (%s, %d delivered)", w.ID, w.Source, w.EndReason, w.Deliveries)
	}
	return b.String()
}

// JobStopResult is the wire result for job_stop (shell or delegate).
type JobStopResult struct {
	ID                 string             `json:"id"`
	JobID              string             `json:"-"`
	Type               string             `json:"type"`
	Status             string             `json:"status"`
	Reason             *string            `json:"reason"`
	PreviousStatus     string             `json:"previous_status"`
	Outcome            string             `json:"outcome"`
	RequestedBy        string             `json:"requested_by,omitempty"`
	Resumable          *bool              `json:"resumable,omitempty"`
	NotResumableReason string             `json:"not_resumable_reason,omitempty"`
	ScratchPath        string             `json:"scratch_path,omitempty"`
	Worktree           *WorktreeReport    `json:"worktree,omitempty"`
	LiveWatches        []watchpkg.Summary `json:"live_watches,omitempty"`
}

// FormatJobStop renders a job_stop result and any delegate cancellation provenance.
func FormatJobStop(out JobStopResult) string {
	id := out.ID
	if id == "" {
		id = out.JobID
	}
	parts := []string{out.Type + " " + id, out.Status, out.Outcome}
	if out.Reason != nil && *out.Reason != "" {
		parts = append(parts, *out.Reason)
	}
	if out.Type == "delegate" && out.PreviousStatus != "" {
		parts = append(parts, "was "+out.PreviousStatus)
	}
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(strings.Join(parts, " · "))
	b.WriteString("]")
	if out.Type != "delegate" {
		return b.String()
	}
	if out.RequestedBy != "" {
		fmt.Fprintf(&b, "\nrequested by: %s", out.RequestedBy)
	}
	if out.Resumable != nil {
		if *out.Resumable {
			b.WriteString("\nresumable: yes")
		} else {
			reason := out.NotResumableReason
			if reason == "" {
				reason = "not resumable"
			}
			fmt.Fprintf(&b, "\nresumable: no (%s)", reason)
		}
	}
	if out.ScratchPath != "" {
		fmt.Fprintf(&b, "\nscratch: %s", out.ScratchPath)
	}
	if out.Worktree != nil {
		b.WriteString("\n" + out.Worktree.Line())
	}
	if n := len(out.LiveWatches); n > 0 {
		fmt.Fprintf(&b, "\nlive watches: %d still armed and delivering to this delegate", n)
		for i, row := range out.LiveWatches {
			if i >= 5 {
				fmt.Fprintf(&b, "\n  +%d more (see live_watches in state)", n-i)
				break
			}
			detail := row.Condition
			if detail == "" {
				detail = "no condition"
			}
			fmt.Fprintf(&b, "\n  %s · source=%s · %s · clear it (job_watch operation=\"clear\" watch_id=%s)", row.ID, row.Source, detail, row.ID)
		}
	}
	return b.String()
}

// DelegateStatusResult is the wire result for delegate job_status.
type DelegateStatusResult struct {
	ActivityReports    uint64                 `json:"-"`
	ID                 string                 `json:"id"`
	Type               string                 `json:"type"`
	Status             string                 `json:"status"`
	Phase              string                 `json:"phase,omitempty"`
	Name               string                 `json:"name,omitempty"`
	Task               string                 `json:"task"`
	Description        string                 `json:"description,omitempty"`
	AgentType          string                 `json:"agent_type"`
	Tools              []string               `json:"tools,omitempty"`
	Model              string                 `json:"model,omitempty"`
	ReasoningEffort    string                 `json:"reasoning_effort,omitempty"`
	Resumable          bool                   `json:"resumable"`
	NeedsAttention     bool                   `json:"needs_attention"`
	NotResumableReason string                 `json:"not_resumable_reason,omitempty"`
	TranscriptRef      string                 `json:"transcript_ref"`
	Cwd                string                 `json:"cwd,omitempty"`
	Isolation          string                 `json:"isolation,omitempty"`
	SandboxMode        string                 `json:"sandbox_mode,omitempty"`
	SandboxNetwork     *bool                  `json:"sandbox_network,omitempty"`
	RunStartedAt       string                 `json:"run_started_at,omitempty"`
	LatestActivityAt   string                 `json:"latest_activity_at,omitempty"`
	RunningForMS       *int64                 `json:"running_for_ms,omitempty"`
	QuietForMS         *int64                 `json:"quiet_for_ms,omitempty"`
	DurationMS         *int64                 `json:"duration_ms,omitempty"`
	LastOutcome        *delegatestore.Outcome `json:"last_outcome,omitempty"`
}

// DelegateSendResult is the wire result for delegate_send.
type DelegateSendResult struct {
	DelegateID             string                  `json:"delegate_id,omitempty"`
	Type                   string                  `json:"type,omitempty"`
	Status                 string                  `json:"status,omitempty"`
	Reason                 *string                 `json:"reason,omitempty"`
	ExhaustionBudget       string                  `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit        int                     `json:"exhaustion_limit,omitempty"`
	Resumable              *bool                   `json:"resumable,omitempty"`
	RunningInBackground    bool                    `json:"running_in_background"`
	TimedOut               bool                    `json:"timed_out,omitempty"`
	Action                 string                  `json:"action"`
	TranscriptRef          string                  `json:"transcript_ref,omitempty"`
	Output                 *string                 `json:"output,omitempty"`
	Truncated              *bool                   `json:"truncated,omitempty"`
	StructuredResult       any                     `json:"structured_result,omitempty"`
	StructuredResultValid  *bool                   `json:"structured_result_valid,omitempty"`
	StructuredResultReason string                  `json:"structured_result_reason,omitempty"`
	Warnings               []string                `json:"warnings,omitempty"`
	Task                   string                  `json:"task,omitempty"`
	Description            string                  `json:"description,omitempty"`
	AgentType              string                  `json:"agent_type,omitempty"`
	Tools                  []string                `json:"tools,omitempty"`
	RequestedModel         string                  `json:"requested_model,omitempty"`
	ResolvedProfileID      string                  `json:"resolved_profile_id,omitempty"`
	ResolvedModel          string                  `json:"resolved_model,omitempty"`
	ReasoningEffort        string                  `json:"reasoning_effort,omitempty"`
	Name                   string                  `json:"name,omitempty"`
	RunStartedAt           string                  `json:"run_started_at,omitempty"`
	RunEndedAt             string                  `json:"run_ended_at,omitempty"`
	LatestActivityAt       string                  `json:"latest_activity_at,omitempty"`
	CumulativeUsage        *schema.CumulativeUsage `json:"cumulative_usage,omitempty"`
	Worktree               *WorktreeReport         `json:"worktree,omitempty"`
	EarlierResults         []DelegateSendResult    `json:"earlier_results,omitempty"`
}

// FormatDelegateSend renders a delegate send/steer/start result and any earlier
// results it carries.
func FormatDelegateSend(out DelegateSendResult) string {
	var b strings.Builder
	for i, earlier := range out.EarlierResults {
		b.WriteString(transcriptview.EarlierResultHeader(i, len(out.EarlierResults)))
		b.WriteString(FormatDelegateSend(earlier))
		b.WriteString("\n\n")
	}
	if len(out.EarlierResults) != 0 {
		b.WriteString(transcriptview.LatestResultHeader)
	}
	if out.Output != nil && *out.Output != "" {
		b.WriteString(*out.Output)
		if !strings.HasSuffix(*out.Output, "\n") {
			b.WriteByte('\n')
		}
	}
	foot := []string{out.Action}
	if out.DelegateID != "" {
		foot = append([]string{"delegate_id " + out.DelegateID}, foot...)
	}
	if out.Status != "" && out.Status != out.Action {
		foot = append(foot, out.Status)
	}
	if out.RunningInBackground {
		foot = append(foot, "running in background")
	}
	b.WriteString("[")
	b.WriteString(strings.Join(foot, " · "))
	b.WriteString("]")
	if out.Worktree != nil {
		b.WriteString("\n" + out.Worktree.Line())
	}
	for _, warning := range out.Warnings {
		fmt.Fprintf(&b, "\nwarning: %s", warning)
	}
	if out.StructuredResult != nil {
		if sr, err := json.Marshal(out.StructuredResult); err == nil {
			valid := out.StructuredResultValid != nil && *out.StructuredResultValid
			fmt.Fprintf(&b, "\nstructured_result (valid=%v): %s", valid, sr)
		}
	}
	if out.Worktree != nil && out.Worktree.DisposalHint != "" {
		fmt.Fprintf(&b, "\ndisposal_hint: %s", out.Worktree.DisposalHint)
	}
	return b.String()
}

// JobToolHost supplies lock-free job and delegate runtime operations to
// ExecJobList, ExecJobStatus, and ExecJobStop. Implementations own their own
// locking.
type JobToolHost interface {
	ListJobs(filter jobview.Filter) (JobListSnapshot, error)
	JobStatus(jobID string) (now time.Time, rec *jobstore.JobRecord, err error)
	DelegateStatus(delegateID string) (DelegateStatusSnapshot, error)
	StopJob(ctx context.Context, jobID string, includeChildren bool, maxWaitMS int) (previousStatus jobstore.Status, rec *jobstore.JobRecord, err error)
	StopDelegate(ctx context.Context, delegateID string, maxWaitMS int) (DelegateStopSnapshot, error)
}

// DelegateRow is the session-free projection input for a visible delegate row.
type DelegateRow struct {
	ID                 string
	ParentID           string
	Depth              int
	Descriptor         delegatestore.Descriptor
	Lifecycle          Lifecycle
	Phase              delegatestore.Phase
	CurrentRunOpen     bool
	RunStartedAt       time.Time
	LatestActivityAt   time.Time
	Resumable          bool
	NeedsAttention     bool
	NotResumableReason string
	TranscriptRef      string
	ActivityReports    uint64
	LastOutcome        *delegatestore.Outcome
	LatestPacket       *delegatestore.TerminalPacket
}

// JobListSnapshot holds the session-local inputs ExecJobList needs to project,
// filter, sort, slice, and format one job_list call.
type JobListSnapshot struct {
	Now                 time.Time
	ShellRecords        []*jobstore.JobRecord
	ShellItems          []JobListEntry
	Delegates           []DelegateRow
	ToolNameMap         map[string]string
	TurnSlots           *TurnSlotOccupancy
	Watches             []watchpkg.Summary
	RecentWatches       []watchpkg.RecentSummary
	DelegationAllowance int
}

// DelegateStatusSnapshot holds the inputs ExecJobStatus needs for one dlg_ target.
type DelegateStatusSnapshot struct {
	Now         time.Time
	Row         DelegateRow
	ToolNameMap map[string]string
}

// DelegateStopInput carries the settled or pending delegate stop outcome fields.
type DelegateStopInput struct {
	ID                string
	PreviousLifecycle Lifecycle
	Lifecycle         Lifecycle
	Outcome           string
}

// DelegateStopSnapshot holds the runtime outcome ExecJobStop formats for a dlg_ target.
type DelegateStopSnapshot struct {
	Result      DelegateStopInput
	Completed   bool
	RequestedBy string
	LiveWatches []watchpkg.Summary
	Row         *DelegateRow
}

// ProjectJobRecordAt projects one shell job record into a job_list row at now.
func ProjectJobRecordAt(rec *jobstore.JobRecord, now time.Time) JobListEntry {
	statusView := jobview.ProjectJobStatus(now, rec)
	return JobListEntry{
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

// JobListOutputMaxChars returns the configured job_list output budget.
func JobListOutputMaxChars(reg *tool.Registry) int {
	if reg != nil {
		if registered := reg.Get("job_list"); registered != nil {
			return registered.Limit.MaxChars
		}
	}
	return ToolResultDefaultMaxChars
}

// JobToolResultMaxChars returns the clamped output budget for a named job or delegate tool.
func JobToolResultMaxChars(reg *tool.Registry, name string) int {
	if reg == nil {
		return ToolResultDefaultMaxChars
	}
	registered := reg.Get(name)
	if registered == nil || registered.Limit.MaxChars <= 0 {
		return ToolResultDefaultMaxChars
	}
	if registered.Limit.MaxChars < ToolResultMinJSONChars {
		return ToolResultMinJSONChars
	}
	return registered.Limit.MaxChars
}

// EnforceJobToolJSONLimits raises undersized limits for JSON-bearing job and
// delegate tools to ToolResultMinJSONChars.
func EnforceJobToolJSONLimits(reg *tool.Registry) {
	if reg == nil {
		return
	}
	overrides := map[string]schema.ToolOutputLimit{}
	for _, name := range []string{"job_status", "job_list", "job_stop", "delegate", "job_watch", "delegate_send"} {
		registered := reg.Get(name)
		if registered == nil || registered.Limit.MaxChars >= ToolResultMinJSONChars {
			continue
		}
		overrides[name] = schema.ToolOutputLimit{MaxChars: ToolResultMinJSONChars, Strategy: registered.Limit.Strategy}
	}
	if len(overrides) > 0 {
		reg.OverrideLimits(overrides)
	}
}

// ProjectDelegateListItem projects one visible delegate row into a job_list entry.
func ProjectDelegateListItem(now time.Time, row DelegateRow, nameMap ...map[string]string) JobListEntry {
	status := ProjectDelegateStatus(now, row, nameMap...)
	resumable := row.Resumable
	tools := append([]string(nil), row.Descriptor.ToolNameCeiling...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	item := JobListEntry{
		ID:                   row.ID,
		Kind:                 "delegate",
		Type:                 "delegate",
		Status:               status.Status,
		Phase:                string(row.Phase),
		Name:                 row.Descriptor.Name,
		Description:          row.Descriptor.Description,
		OwnerSessionID:       row.Descriptor.OwnerSessionID,
		VisibleToSessionID:   row.Descriptor.VisibleSessionID,
		TranscriptRef:        jobview.OptionalString(row.TranscriptRef),
		Resumable:            &resumable,
		NotResumableReason:   jobview.OptionalString(row.NotResumableReason),
		StartedAt:            status.RunStartedAt,
		RunningForMS:         status.RunningForMS,
		DurationMS:           status.DurationMS,
		QuietForMS:           status.QuietForMS,
		LastActivity:         jobview.OptionalString(status.LatestActivityAt),
		Depth:                row.Depth,
		Task:                 row.Descriptor.Task,
		AgentType:            row.Descriptor.AgentType,
		Tools:                tools,
		Model:                row.Descriptor.ResolvedModel,
		ReasoningEffort:      row.Descriptor.Config.ReasoningEffort,
		ParentDelegateID:     jobview.OptionalString(row.ParentID),
		LatestActivitySortAt: row.LatestActivityAt,
	}
	if row.LastOutcome != nil {
		item.Reason = jobview.OptionalString(row.LastOutcome.Reason)
		item.ExhaustionBudget = string(row.LastOutcome.ExhaustionBudget)
		item.ExhaustionLimit = row.LastOutcome.ExhaustionLimit
		endedAt := row.LastOutcome.EndedAt
		item.EndedAt = jobview.OptionalTime(&endedAt)
	}
	return item
}

// ProjectDelegateStatus projects one delegate row into a delegate job_status result.
func ProjectDelegateStatus(now time.Time, row DelegateRow, nameMap ...map[string]string) DelegateStatusResult {
	descriptor := row.Descriptor
	tools := append([]string(nil), descriptor.ToolNameCeiling...)
	if len(nameMap) > 0 && nameMap[0] != nil {
		tools = toolcatalog.ProviderVisibleNames(tools, nameMap[0])
	}
	out := DelegateStatusResult{
		ID:                 row.ID,
		Type:               "delegate",
		Status:             string(row.Lifecycle),
		Phase:              string(row.Phase),
		Name:               descriptor.Name,
		Task:               descriptor.Task,
		Description:        descriptor.Description,
		AgentType:          descriptor.AgentType,
		Tools:              tools,
		Model:              descriptor.ResolvedModel,
		ReasoningEffort:    descriptor.Config.ReasoningEffort,
		Resumable:          row.Resumable,
		NeedsAttention:     row.NeedsAttention,
		NotResumableReason: row.NotResumableReason,
		TranscriptRef:      row.TranscriptRef,
		LastOutcome:        row.LastOutcome,
		Cwd:                descriptor.WorkingDir,
		Isolation:          descriptor.Isolation,
		ActivityReports:    row.ActivityReports,
	}
	if descriptor.Sandbox != nil {
		out.SandboxMode = descriptor.Sandbox.Mode
		net := true
		if descriptor.Sandbox.Network != nil {
			net = *descriptor.Sandbox.Network
		}
		out.SandboxNetwork = &net
	}
	if !row.RunStartedAt.IsZero() {
		out.RunStartedAt = row.RunStartedAt.UTC().Format(time.RFC3339Nano)
	}
	if !row.LatestActivityAt.IsZero() {
		out.LatestActivityAt = row.LatestActivityAt.UTC().Format(time.RFC3339Nano)
	}
	if row.CurrentRunOpen && !row.RunStartedAt.IsZero() {
		running := max(now.Sub(row.RunStartedAt).Milliseconds(), int64(0))
		out.RunningForMS = &running
		quietSince := row.LatestActivityAt
		if quietSince.IsZero() {
			quietSince = row.RunStartedAt
		}
		quiet := max(now.Sub(quietSince).Milliseconds(), int64(0))
		out.QuietForMS = &quiet
	} else if row.LastOutcome != nil && !row.RunStartedAt.IsZero() && !row.LastOutcome.EndedAt.IsZero() {
		duration := max(row.LastOutcome.EndedAt.Sub(row.RunStartedAt).Milliseconds(), int64(0))
		out.DurationMS = &duration
	}
	return out
}

// DelegateStopJobResult builds the wire result for a delegate job_stop call.
func DelegateStopJobResult(input DelegateStopInput, completed bool, requestedBy string) JobStopResult {
	reason := "stop_pending"
	status := string(jobstore.StatusRunning)
	outcome := "stop_requested"
	if completed {
		reason = "stopped_by_parent"
		status = string(input.Lifecycle)
		outcome = input.Outcome
	}
	return JobStopResult{
		ID:             input.ID,
		JobID:          input.ID,
		Type:           "delegate",
		Status:         status,
		Reason:         &reason,
		PreviousStatus: string(input.PreviousLifecycle),
		Outcome:        outcome,
		RequestedBy:    requestedBy,
	}
}

// PopulateDelegateStopEvidence attaches resumability and terminal worktree/scratch
// metadata from a delegate row to a completed job_stop result.
func PopulateDelegateStopEvidence(stop *JobStopResult, row *DelegateRow) {
	if stop == nil || row == nil {
		return
	}
	resumable := row.Resumable
	stop.Resumable = &resumable
	stop.NotResumableReason = row.NotResumableReason
	if packet := row.LatestPacket; packet != nil && len(packet.Metadata) != 0 {
		var metadata TerminalPacketMetadata
		if err := json.Unmarshal(packet.Metadata, &metadata); err == nil {
			stop.ScratchPath = metadata.ScratchPath
			if wt := metadata.Worktree; wt != nil {
				stop.Worktree = &WorktreeReport{
					Path: wt.Path, Branch: wt.Branch, HeadSHA: wt.HeadSHA, Ahead: wt.Ahead, Dirty: wt.Dirty, Unchanged: wt.Unchanged,
				}
			}
		}
	}
}

// ExecJobList parses, projects, filters, sorts, slices, and formats one job_list call.
func ExecJobList(host JobToolHost, args map[string]any, maxChars int) (any, error) {
	if _, hub := args["hub"]; hub {
		return nil, errors.New("hub discovery requires authenticated dispatch")
	}
	filter, err := jobview.FilterFromArgs(args)
	if err != nil {
		return "", err
	}
	snap, err := host.ListJobs(filter)
	if err != nil {
		return "", err
	}
	var shellItems []JobListEntry
	if filter.IncludeDescendants {
		for _, row := range snap.ShellItems {
			if row.Type != string(jobstore.JobShell) {
				continue
			}
			row.ID = row.JobID
			shellItems = append(shellItems, row)
		}
	} else {
		for _, rec := range snap.ShellRecords {
			if rec.Type != jobstore.JobShell {
				continue
			}
			row := ProjectJobRecordAt(rec, snap.Now)
			row.ID = row.JobID
			shellItems = append(shellItems, row)
		}
	}
	items := make([]JobListEntry, 0, len(shellItems))
	for _, item := range shellItems {
		if filter.Matches(jobstore.Status(item.Status), jobstore.JobType(item.Type)) {
			items = append(items, item)
		}
	}
	for _, row := range snap.Delegates {
		item := ProjectDelegateListItem(snap.Now, row, snap.ToolNameMap)
		if filter.Matches(jobstore.Status(item.Status), jobstore.JobType(item.Type)) {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b JobListEntry) int {
		return jobview.CompareActivity(JobListItemActivity(a), a.ID, JobListItemActivity(b), b.ID)
	})
	total := len(items)
	start, end := filter.Bounds(total)
	items = items[start:end]
	if filter.Offset > 0 && len(items) == 0 {
		items = nil
	}
	result := JobListResult{
		Items:               items,
		Count:               len(items),
		Offset:              filter.Offset,
		Total:               total,
		TurnSlots:           snap.TurnSlots,
		Watches:             snap.Watches,
		RecentWatches:       snap.RecentWatches,
		DelegationAllowance: snap.DelegationAllowance,
	}
	return tool.StateResult{Output: FormatJobList(result, maxChars), State: result}, nil
}

var errLegacyDelegateActivation = errors.New("legacy_delegate_activation")

// ExecJobStatus parses, dispatches, and formats one job_status call.
func ExecJobStatus(host JobToolHost, args map[string]any, maxChars int) (any, error) {
	if _, hub := args["hub"]; hub {
		return nil, errors.New("hub status requires authenticated dispatch")
	}
	target := strings.TrimSpace(tool.StringArg(args, "job_id"))
	if target == "" {
		return "", errors.New("invalid_request: job_id is required")
	}
	if strings.HasPrefix(target, "dlg_") {
		snap, err := host.DelegateStatus(target)
		if err != nil {
			return "", err
		}
		out := ProjectDelegateStatus(snap.Now, snap.Row, snap.ToolNameMap)
		rendered, err := toolexec.MarshalBoundedJSON(out, maxChars)
		if err != nil {
			return "", err
		}
		return tool.StateResult{Output: rendered, State: out}, nil
	}
	now, rec, err := host.JobStatus(target)
	if err != nil {
		return "", err
	}
	if string(rec.Type) == jobstore.DelegateResourceType {
		return "", fmt.Errorf("%w: %s is a retired delegate activation alias; use its stable delegate_id", errLegacyDelegateActivation, target)
	}
	out := jobview.ProjectJobStatus(now, rec)
	rendered, err := toolexec.MarshalBoundedJSON(out, maxChars)
	if err != nil {
		return "", err
	}
	return tool.StateResult{Output: rendered, State: out}, nil
}

// ExecJobStop parses, dispatches, and formats one job_stop call.
func ExecJobStop(ctx context.Context, host JobToolHost, args map[string]any, maxChars int) (any, error) {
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
		snap, err := host.StopDelegate(ctx, target, maxWaitMS)
		if err != nil {
			return "", err
		}
		stop := DelegateStopJobResult(snap.Result, snap.Completed, snap.RequestedBy)
		stop.LiveWatches = snap.LiveWatches
		if snap.Completed {
			PopulateDelegateStopEvidence(&stop, snap.Row)
		}
		return tool.StateResult{Output: FormatJobStop(stop), State: stop}, nil
	}
	previousStatus, rec, err := host.StopJob(ctx, target, tool.BoolArg(args, "include_children"), maxWaitMS)
	if err != nil {
		return "", err
	}
	_ = maxChars
	stop := JobStopResult{
		ID:             rec.JobID,
		JobID:          rec.JobID,
		Type:           string(rec.Type),
		Status:         string(rec.Status),
		Reason:         jobview.OptionalString(rec.Reason),
		PreviousStatus: string(previousStatus),
		Outcome:        jobview.ClassifyStopOutcome(previousStatus, rec),
	}
	return tool.StateResult{Output: FormatJobStop(stop), State: stop}, nil
}
