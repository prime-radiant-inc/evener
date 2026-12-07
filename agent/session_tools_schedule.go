package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const (
	scheduleToolName = "schedule"

	scheduleErrorTargetBusy    = "target_busy"
	scheduleErrorActiveRun     = "active_run"
	scheduleErrorTargetMissing = "target_missing"
	scheduleErrorNotFound      = "not_found"
	scheduleErrorInvalidParams = "invalid_params"
	scheduleErrorUnavailable   = "unavailable"
	scheduleErrorConflict      = "conflict"
)

// DefSchedule returns the Manager-only schedule tool definition matching the
// scheduled-jobs model-facing schema. Every object level closes
// additionalProperties and Strict is explicitly false so optional action
// fields remain optional across strict-tool providers.
func DefSchedule() llm.ToolDefinition {
	strictFalse := false
	return llm.ToolDefinition{
		Name:        scheduleToolName,
		Description: "Create and manage scheduled runs on this hub. A schedule fires a prompt into a session on a cron trigger in the job's IANA timezone.",
		Strict:      &strictFalse,
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"action"},
			"properties": map[string]any{
				"action": map[string]any{
					"type": "string",
					"enum": []string{
						appwire.ScheduleActionList,
						appwire.ScheduleActionGet,
						appwire.ScheduleActionCreate,
						appwire.ScheduleActionUpdate,
						appwire.ScheduleActionDelete,
						appwire.ScheduleActionRunNow,
						appwire.ScheduleActionRuns,
					},
				},
				"id": map[string]any{
					"type": "string",
				},
				"job": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"properties": map[string]any{
						"name": map[string]any{
							"type": "string",
						},
						"declaration_key": map[string]any{
							"type":        "string",
							"description": "Upsert key, unique across jobs.",
						},
						"cron": map[string]any{
							"type":        "string",
							"description": "5-field cron, e.g. '30 8 * * MON-FRI'. Descriptors @daily, @hourly, @weekly, @monthly accepted.",
						},
						"timezone": map[string]any{
							"type":        "string",
							"description": "Required IANA zone.",
						},
						"session": map[string]any{
							"type":        "string",
							"description": "'sticky' (default) reuses one session per job, 'fresh' starts a new one each fire, or an existing session ref. model and cwd apply only when a session is created.",
						},
						"model": map[string]any{
							"type": "string",
						},
						"effort": map[string]any{
							"type": "string",
						},
						"cwd": map[string]any{
							"type":        "string",
							"description": "Absolute working directory; required unless session names an existing ref.",
						},
						"prompt": map[string]any{
							"type": "string",
						},
						"sandbox": map[string]any{
							"type":        "string",
							"enum":        []string{"off", "read-only"},
							"description": "Optional; absent inherits launch.toml.",
						},
						"grace": map[string]any{
							"type": "string",
						},
						"max_run": map[string]any{
							"type": "string",
						},
						"keep_runs": map[string]any{
							"type": "integer",
						},
						"enabled": map[string]any{
							"type": "boolean",
						},
					},
				},
				"limit": map[string]any{
					"type":    "integer",
					"default": 20,
				},
				"offset": map[string]any{
					"type": "integer",
				},
			},
		},
	}
}

func (s *Session) composeHubScheduleTool() {
	if s.hubToolDenied(scheduleToolName) {
		s.reg.Remove(scheduleToolName)
		return
	}
	registered := tool.RegisteredTool{
		Definition: DefSchedule(),
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.invokeHubSchedule(ctx, args)
		},
	}
	_ = s.reg.Register(registered)
}

type scheduleToolJobArgs struct {
	Name           string `json:"name"`
	DeclarationKey string `json:"declaration_key"`
	Cron           string `json:"cron"`
	Timezone       string `json:"timezone"`
	Session        string `json:"session"`
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	CWD            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	Sandbox        string `json:"sandbox"`
	Grace          string `json:"grace"`
	MaxRun         string `json:"max_run"`
	KeepRuns       *int   `json:"keep_runs"`
	Enabled        *bool  `json:"enabled"`
}

type scheduleToolArgs struct {
	Action string               `json:"action"`
	ID     string               `json:"id"`
	Job    *scheduleToolJobArgs `json:"job"`
	Limit  int                  `json:"limit"`
	Offset int                  `json:"offset"`
	Intent string               `json:"intent"`
}

func decodeScheduleToolRequest(args map[string]any) (appwire.ScheduleRequest, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return appwire.ScheduleRequest{}, appwire.InvalidParams(err.Error())
	}
	var decoded scheduleToolArgs
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&decoded); err != nil {
		return appwire.ScheduleRequest{}, appwire.InvalidParams(err.Error())
	}

	req := appwire.ScheduleRequest{
		Action: decoded.Action,
		ID:     strings.TrimSpace(decoded.ID),
		Limit:  decoded.Limit,
		Offset: decoded.Offset,
	}
	if decoded.Job != nil {
		req.Job = &appwire.ScheduleJobInput{
			Name:           decoded.Job.Name,
			DeclarationKey: decoded.Job.DeclarationKey,
			Cron:           decoded.Job.Cron,
			Timezone:       decoded.Job.Timezone,
			Session:        decoded.Job.Session,
			Model:          decoded.Job.Model,
			Effort:         decoded.Job.Effort,
			CWD:            decoded.Job.CWD,
			Prompt:         decoded.Job.Prompt,
			Sandbox:        decoded.Job.Sandbox,
			Grace:          decoded.Job.Grace,
			MaxRun:         decoded.Job.MaxRun,
			KeepRuns:       decoded.Job.KeepRuns,
			Enabled:        decoded.Job.Enabled,
		}
	}
	if err := req.Validate(); err != nil {
		return appwire.ScheduleRequest{}, err
	}

	switch req.Action {
	case appwire.ScheduleActionGet, appwire.ScheduleActionDelete, appwire.ScheduleActionRunNow, appwire.ScheduleActionRuns:
		if req.ID == "" {
			return appwire.ScheduleRequest{}, appwire.InvalidParams("id is required")
		}
	case appwire.ScheduleActionCreate:
		if req.Job == nil {
			return appwire.ScheduleRequest{}, appwire.InvalidParams("job is required")
		}
	case appwire.ScheduleActionUpdate:
		if req.ID == "" {
			return appwire.ScheduleRequest{}, appwire.InvalidParams("id is required")
		}
		if req.Job == nil {
			return appwire.ScheduleRequest{}, appwire.InvalidParams("job is required")
		}
	}
	return req, nil
}

func (s *Session) invokeHubSchedule(ctx context.Context, args map[string]any) (any, error) {
	req, err := decodeScheduleToolRequest(args)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	client, enabled := s.hubClient, s.hubEnabled
	denied := s.hubToolDenied(scheduleToolName)
	s.mu.Unlock()
	if client == nil && enabled && !denied {
		client = s.waitForHubClient(ctx, hubClientBindingWait)
	}
	if !enabled || denied || client == nil {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}

	opReq := appwire.SessionOperationRequest{Schedule: &req}
	if err := opReq.Validate(); err != nil {
		return nil, err
	}
	response, err := client.Invoke(ctx, opReq)
	if err != nil {
		return classifyScheduleToolError(req.Action, req.ID, err)
	}
	return mapScheduleToolResult(req, response.Schedule)
}

type scheduleToolRun struct {
	RunID           string `json:"run_id"`
	Slot            string `json:"slot"`
	Manual          bool   `json:"manual,omitempty"`
	CollapsedCount  int    `json:"collapsed_count,omitempty"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	InstanceID      string `json:"instance_id,omitempty"`
	Ref             string `json:"ref,omitempty"`
	TurnID          string `json:"turn_id,omitempty"`
	Attempt         int    `json:"attempt,omitempty"`
	TargetRecreated bool   `json:"target_recreated,omitempty"`
	StartedAt       string `json:"started_at,omitempty"`
	EndedAt         string `json:"ended_at,omitempty"`
	Error           string `json:"error,omitempty"`
}

type scheduleToolJobView struct {
	ID              string           `json:"id"`
	Name            string           `json:"name"`
	Enabled         bool             `json:"enabled"`
	Cron            string           `json:"cron"`
	Timezone        string           `json:"timezone"`
	Session         string           `json:"session"`
	Model           string           `json:"model,omitempty"`
	Effort          string           `json:"effort,omitempty"`
	CWD             string           `json:"cwd,omitempty"`
	Prompt          string           `json:"prompt"`
	Sandbox         string           `json:"sandbox,omitempty"`
	Grace           string           `json:"grace"`
	MaxRun          string           `json:"max_run"`
	KeepRuns        int              `json:"keep_runs"`
	DeclarationKey  string           `json:"declaration_key,omitempty"`
	CreatedBy       string           `json:"created_by"`
	CreatedAt       string           `json:"created_at,omitempty"`
	ContentHash     string           `json:"content_hash,omitempty"`
	NextOccurrences []string         `json:"next_occurrences,omitempty"`
	TargetSession   string           `json:"target_session,omitempty"`
	FailStreak      int              `json:"fail_streak,omitempty"`
	PausedBy        string           `json:"paused_by,omitempty"`
	RepairError     string           `json:"repair_error,omitempty"`
	ActiveRun       *scheduleToolRun `json:"active_run,omitempty"`
	LastRun         *scheduleToolRun `json:"last_run,omitempty"`
}

type scheduleListToolResult struct {
	Action       string                `json:"action"`
	Jobs         []scheduleToolJobView `json:"jobs"`
	Warnings     []string              `json:"warnings,omitempty"`
	SchedulesDir string                `json:"schedules_dir,omitempty"`
}

type scheduleGetToolResult struct {
	Action string              `json:"action"`
	Job    scheduleToolJobView `json:"job"`
}

type scheduleCreateToolResult struct {
	Action          string              `json:"action"`
	Outcome         string              `json:"outcome"`
	Job             scheduleToolJobView `json:"job"`
	NextOccurrences []string            `json:"next_occurrences,omitempty"`
}

type scheduleUpdateToolResult struct {
	Action  string `json:"action"`
	ID      string `json:"id"`
	Updated bool   `json:"updated"`
}

type scheduleDeleteToolResult struct {
	Action  string `json:"action"`
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

type scheduleRunNowToolResult struct {
	Action string          `json:"action"`
	ID     string          `json:"id"`
	Run    scheduleToolRun `json:"run"`
}

type scheduleRunsToolResult struct {
	Action string            `json:"action"`
	ID     string            `json:"id"`
	Runs   []scheduleToolRun `json:"runs"`
}

type scheduleToolError struct {
	Action  string `json:"action"`
	ID      string `json:"id,omitempty"`
	Error   string `json:"error"`
	Cause   string `json:"cause,omitempty"`
	Message string `json:"message"`
}

func mapScheduleToolRun(run appwire.ScheduleRun) scheduleToolRun {
	return scheduleToolRun{
		RunID:           run.RunID,
		Slot:            run.Slot,
		Manual:          run.Manual,
		CollapsedCount:  run.CollapsedCount,
		Status:          run.Status,
		Reason:          run.Reason,
		SessionID:       run.SessionID,
		InstanceID:      run.InstanceID,
		Ref:             run.Ref,
		TurnID:          run.TurnID,
		Attempt:         run.Attempt,
		TargetRecreated: run.TargetRecreated,
		StartedAt:       run.StartedAt,
		EndedAt:         run.EndedAt,
		Error:           run.Error,
	}
}

func mapScheduleToolJobView(view appwire.ScheduleJobView) scheduleToolJobView {
	out := scheduleToolJobView{
		ID:              view.ID,
		Name:            view.Name,
		Enabled:         view.Enabled,
		Cron:            view.Cron,
		Timezone:        view.Timezone,
		Session:         view.Session,
		Model:           view.Model,
		Effort:          view.Effort,
		CWD:             view.CWD,
		Prompt:          view.Prompt,
		Sandbox:         view.Sandbox,
		Grace:           view.Grace,
		MaxRun:          view.MaxRun,
		KeepRuns:        view.KeepRuns,
		DeclarationKey:  view.DeclarationKey,
		CreatedBy:       view.CreatedBy,
		CreatedAt:       view.CreatedAt,
		ContentHash:     view.ContentHash,
		NextOccurrences: slices.Clone(view.NextOccurrences),
		TargetSession:   view.TargetSession,
		FailStreak:      view.FailStreak,
		PausedBy:        view.PausedBy,
		RepairError:     view.RepairError,
	}
	if view.ActiveRun != nil {
		ar := mapScheduleToolRun(*view.ActiveRun)
		out.ActiveRun = &ar
	}
	if view.LastRun != nil {
		lr := mapScheduleToolRun(*view.LastRun)
		out.LastRun = &lr
	}
	return out
}

func mapScheduleToolResult(req appwire.ScheduleRequest, resp *appwire.ScheduleResponse) (any, error) {
	if resp == nil {
		return nil, appwire.InternalError("schedule response missing payload")
	}
	action := resp.Action
	if action == "" {
		action = req.Action
	}

	switch req.Action {
	case appwire.ScheduleActionList:
		if resp.List == nil {
			return nil, appwire.InternalError("schedule list response missing list payload")
		}
		jobs := make([]scheduleToolJobView, 0, len(resp.List.Jobs))
		for _, j := range resp.List.Jobs {
			jobs = append(jobs, mapScheduleToolJobView(j))
		}
		return scheduleListToolResult{
			Action:       action,
			Jobs:         jobs,
			Warnings:     slices.Clone(resp.List.Warnings),
			SchedulesDir: resp.List.SchedulesDir,
		}, nil

	case appwire.ScheduleActionGet:
		if resp.Job == nil {
			return nil, appwire.InternalError("schedule get response missing job payload")
		}
		return scheduleGetToolResult{
			Action: action,
			Job:    mapScheduleToolJobView(*resp.Job),
		}, nil

	case appwire.ScheduleActionCreate:
		if resp.Created == nil {
			return nil, appwire.InternalError("schedule create response missing created payload")
		}
		job := mapScheduleToolJobView(resp.Created.Job)
		next := slices.Clone(job.NextOccurrences)
		if len(next) > 3 {
			next = next[:3]
			job.NextOccurrences = slices.Clone(next)
		}
		return scheduleCreateToolResult{
			Action:          action,
			Outcome:         resp.Created.Outcome,
			Job:             job,
			NextOccurrences: next,
		}, nil

	case appwire.ScheduleActionUpdate:
		return scheduleUpdateToolResult{
			Action:  action,
			ID:      req.ID,
			Updated: resp.Updated,
		}, nil

	case appwire.ScheduleActionDelete:
		return scheduleDeleteToolResult{
			Action:  action,
			ID:      req.ID,
			Deleted: resp.Deleted,
		}, nil

	case appwire.ScheduleActionRunNow:
		if resp.Run == nil {
			return nil, appwire.InternalError("schedule run_now response missing run payload")
		}
		return scheduleRunNowToolResult{
			Action: action,
			ID:     req.ID,
			Run:    mapScheduleToolRun(*resp.Run),
		}, nil

	case appwire.ScheduleActionRuns:
		if resp.Runs == nil {
			return nil, appwire.InternalError("schedule runs response missing runs payload")
		}
		runs := make([]scheduleToolRun, 0, len(resp.Runs.Runs))
		for _, r := range resp.Runs.Runs {
			runs = append(runs, mapScheduleToolRun(r))
		}
		return scheduleRunsToolResult{
			Action: action,
			ID:     req.ID,
			Runs:   runs,
		}, nil

	default:
		return nil, appwire.InvalidParams("unknown schedule action")
	}
}

// classifyScheduleToolError surfaces structured error codes (notably
// target_busy vs active_run) alongside the original WireError so the model and
// typed Go callers can distinguish refusal classes without parsing prose.
func classifyScheduleToolError(action, id string, err error) (any, error) {
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		return nil, err
	}
	data, hasData := appwire.DecodedErrorData(wire.Data)
	cause := ""
	if hasData {
		cause = data.Cause
	}

	code := ""
	switch {
	case cause == scheduleErrorActiveRun:
		code = scheduleErrorActiveRun
	case cause == scheduleErrorTargetBusy:
		// The hub maps both ErrActiveRun and ErrTargetBusy to CodeConflict with
		// Cause "target_busy"; ErrActiveRun wraps an "active run" diagnostic so
		// distinguish the two refusal classes for the model.
		if strings.Contains(strings.ToLower(wire.Message), "active run") {
			code = scheduleErrorActiveRun
		} else {
			code = scheduleErrorTargetBusy
		}
	case cause == scheduleErrorTargetMissing:
		code = scheduleErrorTargetMissing
	case hasData && data.EvenerErrorInfo == appwire.ErrorResourceNotFound:
		code = scheduleErrorNotFound
	case wire.Code == appwire.CodeConflict:
		code = scheduleErrorConflict
	case wire.Code == appwire.CodeInvalidParams:
		code = scheduleErrorInvalidParams
	case wire.Code == appwire.CodeUnavailable:
		code = scheduleErrorUnavailable
	case hasData && data.EvenerErrorInfo != "":
		code = string(data.EvenerErrorInfo)
	default:
		return nil, err
	}

	return scheduleToolError{
		Action:  action,
		ID:      id,
		Error:   code,
		Cause:   cause,
		Message: wire.Message,
	}, err
}
