package agent

import (
	"context"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const scheduleToolName = "schedule"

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
				"id": map[string]any{"type": "string"},
				"job": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"description":          "Complete job definition for 'create' and 'update'. Action 'update' replaces the entire job, so include every desired field.",
					"properties": map[string]any{
						"name": map[string]any{"type": "string"},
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
						"model":  map[string]any{"type": "string"},
						"effort": map[string]any{"type": "string"},
						"cwd": map[string]any{
							"type":        "string",
							"description": "Absolute working directory; required unless session names an existing ref.",
						},
						"prompt": map[string]any{"type": "string"},
						"sandbox": map[string]any{
							"type":        "string",
							"enum":        []string{"off", "read-only"},
							"description": "Optional; absent inherits launch.toml.",
						},
						"grace":     map[string]any{"type": "string"},
						"max_run":   map[string]any{"type": "string"},
						"keep_runs": map[string]any{"type": "integer"},
						"enabled":   map[string]any{"type": "boolean"},
					},
				},
				"limit":  map[string]any{"type": "integer", "default": 20},
				"offset": map[string]any{"type": "integer"},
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

// scheduleToolArgs mirrors DefSchedule's argument shape. The nested job keys
// are snake_case on the wire while appwire.ScheduleJobInput is camelCase.
type scheduleToolArgs struct {
	Action string `json:"action"`
	ID     string `json:"id"`
	Job    *struct {
		Name     string `json:"name"`
		Cron     string `json:"cron"`
		Timezone string `json:"timezone"`
		Session  string `json:"session"`
		Model    string `json:"model"`
		Effort   string `json:"effort"`
		CWD      string `json:"cwd"`
		Prompt   string `json:"prompt"`
		Sandbox  string `json:"sandbox"`
		Grace    string `json:"grace"`
		MaxRun   string `json:"max_run"`
		KeepRuns *int   `json:"keep_runs"`
		Enabled  *bool  `json:"enabled"`
	} `json:"job"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
	Intent string `json:"intent"`
}

func decodeScheduleToolRequest(args map[string]any) (appwire.ScheduleRequest, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return appwire.ScheduleRequest{}, appwire.InvalidParams(err.Error())
	}
	decoded, err := decodeManagerArguments[scheduleToolArgs](raw)
	if err != nil {
		return appwire.ScheduleRequest{}, err
	}

	req := appwire.ScheduleRequest{
		Action: decoded.Action,
		ID:     strings.TrimSpace(decoded.ID),
		Limit:  decoded.Limit,
		Offset: decoded.Offset,
	}
	if job := decoded.Job; job != nil {
		req.Job = &appwire.ScheduleJobInput{
			Name: job.Name, Cron: job.Cron, Timezone: job.Timezone, Session: job.Session,
			Model: job.Model, Effort: job.Effort, CWD: job.CWD, Prompt: job.Prompt,
			Sandbox: job.Sandbox, Grace: job.Grace, MaxRun: job.MaxRun,
			KeepRuns: job.KeepRuns, Enabled: job.Enabled,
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

	response, err := client.Invoke(ctx, appwire.SessionOperationRequest{Schedule: &req})
	if err != nil {
		return nil, err
	}
	if response.Schedule == nil {
		return nil, appwire.InternalError("schedule response missing payload")
	}
	return response.Schedule, nil
}
