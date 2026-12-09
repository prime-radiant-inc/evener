package appwire

// Schedule tool action names carried by ScheduleRequest.Action and echoed by
// ScheduleResponse.Action (evener/runtime/session/invoke).
const (
	ScheduleActionList   = "list"
	ScheduleActionGet    = "get"
	ScheduleActionCreate = "create"
	ScheduleActionUpdate = "update"
	ScheduleActionDelete = "delete"
	ScheduleActionRunNow = "run_now"
	ScheduleActionRuns   = "runs"
)

// Outcomes reported by ScheduleCreateResult.Outcome.
const (
	ScheduleCreateOutcomeCreated = "created"
	ScheduleCreateOutcomeUpdated = "updated"
)

// ScheduleRequest carries one scheduled-job operation on the Manager
// session-tools arm (evener/runtime/session/invoke, ScopeConnection). Action
// selects one of list, get, create, update, delete, run_now, or runs.
type ScheduleRequest struct {
	Action string            `json:"action"`
	ID     string            `json:"id,omitempty"`
	Job    *ScheduleJobInput `json:"job,omitempty"`
	Limit  int               `json:"limit,omitempty"`
	Offset int               `json:"offset,omitempty"`
}

// Validate enforces schema-level invariants on ScheduleRequest: Action must be
// one of the seven schedule actions. Semantic validation of job definitions,
// identifiers, and paging bounds is shared with internal/schedule.Service.
func (r ScheduleRequest) Validate() error {
	switch r.Action {
	case ScheduleActionList,
		ScheduleActionGet,
		ScheduleActionCreate,
		ScheduleActionUpdate,
		ScheduleActionDelete,
		ScheduleActionRunNow,
		ScheduleActionRuns:
		return nil
	default:
		return InvalidParams("unknown schedule action")
	}
}

// ScheduleJobInput carries the full scheduled-job definition fields supplied to
// create or update actions through ScheduleRequest.Job
// (evener/runtime/session/invoke, ScopeConnection). Pointer fields preserve the
// distinction between omitted defaults and explicit values.
type ScheduleJobInput struct {
	Name           string `json:"name,omitempty"`
	DeclarationKey string `json:"declarationKey,omitempty"`
	Cron           string `json:"cron,omitempty"`
	Timezone       string `json:"timezone,omitempty"`
	Session        string `json:"session,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	CWD            string `json:"cwd,omitempty"`
	Prompt         string `json:"prompt,omitempty"`
	Sandbox        string `json:"sandbox,omitempty"`
	Grace          string `json:"grace,omitempty"`
	MaxRun         string `json:"maxRun,omitempty"`
	KeepRuns       *int   `json:"keepRuns,omitempty"`
	Enabled        *bool  `json:"enabled,omitempty"`
}

// ScheduleRun is the wire representation of one scheduled or manual execution
// record returned by evener/hub/schedule/list, evener/hub/schedule/runs,
// evener/hub/schedule/run_now (ScopeHub), and the schedule session-tools arm
// (evener/runtime/session/invoke, ScopeConnection). Timestamps are RFC3339 UTC
// strings.
type ScheduleRun struct {
	RunID           string `json:"runId"`
	Slot            string `json:"slot"`
	Manual          bool   `json:"manual,omitempty"`
	CollapsedCount  int    `json:"collapsedCount,omitempty"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
	SessionID       string `json:"sessionId,omitempty"`
	InstanceID      string `json:"instanceId,omitempty"`
	Ref             string `json:"ref,omitempty"`
	TurnID          string `json:"turnId,omitempty"`
	Attempt         int    `json:"attempt,omitempty"`
	TargetRecreated bool   `json:"targetRecreated,omitempty"`
	StartedAt       string `json:"startedAt,omitempty"`
	EndedAt         string `json:"endedAt,omitempty"`
	Error           string `json:"error,omitempty"`
}

// ScheduleJobView is the read projection of one scheduled job returned by
// evener/hub/schedule/list (ScopeHub) and the list, get, and create actions on
// the schedule session-tools arm (evener/runtime/session/invoke,
// ScopeConnection). It flattens the validated definition alongside its content
// hash, next three derived occurrences, and runtime state summary.
type ScheduleJobView struct {
	ID              string       `json:"id"`
	Name            string       `json:"name"`
	Enabled         bool         `json:"enabled"`
	Cron            string       `json:"cron"`
	Timezone        string       `json:"timezone"`
	Session         string       `json:"session"`
	Model           string       `json:"model,omitempty"`
	Effort          string       `json:"effort,omitempty"`
	CWD             string       `json:"cwd,omitempty"`
	Prompt          string       `json:"prompt"`
	Sandbox         string       `json:"sandbox,omitempty"`
	Grace           string       `json:"grace"`
	MaxRun          string       `json:"maxRun"`
	KeepRuns        int          `json:"keepRuns"`
	DeclarationKey  string       `json:"declarationKey,omitempty"`
	CreatedBy       string       `json:"createdBy"`
	CreatedAt       string       `json:"createdAt,omitempty"`
	ContentHash     string       `json:"contentHash,omitempty"`
	NextOccurrences []string     `json:"nextOccurrences,omitempty"`
	TargetSession   string       `json:"targetSession,omitempty"`
	FailStreak      int          `json:"failStreak,omitempty"`
	PausedBy        string       `json:"pausedBy,omitempty"`
	RepairError     string       `json:"repairError,omitempty"`
	ActiveRun       *ScheduleRun `json:"activeRun,omitempty"`
	LastRun         *ScheduleRun `json:"lastRun,omitempty"`
}

// ScheduleCreateResult reports whether a schedule create action on
// evener/runtime/session/invoke (ScopeConnection) minted a new job ("created")
// or updated an existing job matched by declarationKey ("updated").
type ScheduleCreateResult struct {
	Job     ScheduleJobView `json:"job"`
	Outcome string          `json:"outcome"`
}

// ScheduleListResponse is the result of evener/hub/schedule/list (ScopeHub) and
// the list arm of ScheduleResponse (evener/runtime/session/invoke,
// ScopeConnection).
type ScheduleListResponse struct {
	Jobs         []ScheduleJobView `json:"jobs"`
	Warnings     []string          `json:"warnings,omitempty"`
	SchedulesDir string            `json:"schedulesDir,omitempty"`
}

// ScheduleRunsParams is the evener/hub/schedule/runs (ScopeHub) payload: one
// job id and optional newest-first paging bounds.
type ScheduleRunsParams struct {
	ID     string `json:"id"`
	Limit  int    `json:"limit,omitempty"`
	Offset int    `json:"offset,omitempty"`
}

// ScheduleRunsResponse is the result of evener/hub/schedule/runs (ScopeHub) and
// the runs arm of ScheduleResponse (evener/runtime/session/invoke,
// ScopeConnection).
type ScheduleRunsResponse struct {
	Runs []ScheduleRun `json:"runs"`
}

// ScheduleSetEnabledParams is the evener/hub/schedule/set_enabled (ScopeHub)
// payload: patches only the root enabled key in the job's TOML definition and
// updates pause state.
type ScheduleSetEnabledParams struct {
	ID      string `json:"id"`
	Enabled bool   `json:"enabled"`
}

// ScheduleRunNowParams is the evener/hub/schedule/run_now (ScopeHub) payload:
// starts one manual run for the named job.
type ScheduleRunNowParams struct {
	ID string `json:"id"`
}

// ScheduleRunNowResponse is the result of evener/hub/schedule/run_now
// (ScopeHub): the recorded manual run.
type ScheduleRunNowResponse struct {
	Run ScheduleRun `json:"run"`
}

// ScheduleDeleteParams is the evener/hub/schedule/delete (ScopeHub) payload:
// removes the job definition file and cancels any live run.
type ScheduleDeleteParams struct {
	ID string `json:"id"`
}

// ScheduleUpdatedNotification is the payload of evener/hub/schedule/updated:
// hints open Schedules panes to refresh after a definition or run-state change.
type ScheduleUpdatedNotification struct {
	JobID  string `json:"jobId,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ScheduleResponse carries the result of one Manager schedule tool action on
// SessionOperationResponse.Schedule (evener/runtime/session/invoke,
// ScopeConnection). Action echoes the executed ScheduleRequest.Action and the
// matching result arm is populated.
type ScheduleResponse struct {
	Action  string                `json:"action"`
	List    *ScheduleListResponse `json:"list,omitempty"`
	Job     *ScheduleJobView      `json:"job,omitempty"`
	Created *ScheduleCreateResult `json:"created,omitempty"`
	Run     *ScheduleRun          `json:"run,omitempty"`
	Runs    *ScheduleRunsResponse `json:"runs,omitempty"`
	Updated bool                  `json:"updated,omitempty"`
	Deleted bool                  `json:"deleted,omitempty"`
}
