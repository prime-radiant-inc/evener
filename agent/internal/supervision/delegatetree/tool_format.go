package delegatetree

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/activitybound"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobview"
	watchpkg "primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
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
