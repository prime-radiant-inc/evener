package hubtool

import (
	"bytes"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// ScheduleDefinition advertises the scheduled-jobs actions and optional fields.
func ScheduleDefinition(name string) llm.ToolDefinition {
	return WithStrictOff(llm.ToolDefinition{
		Name:        name,
		Description: "Create and manage scheduled runs on this hub. A schedule fires a prompt into a session on a cron trigger in the job's IANA timezone.",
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
						"prompt":    map[string]any{"type": "string"},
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
	})
}

// scheduleToolArgs mirrors ScheduleDefinition's argument shape. The nested job keys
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
		Grace    string `json:"grace"`
		MaxRun   string `json:"max_run"`
		KeepRuns *int   `json:"keep_runs"`
		Enabled  *bool  `json:"enabled"`
	} `json:"job"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
	Intent string `json:"intent"`
}

// DecodeSchedule translates tool arguments to a validated hub request.
func DecodeSchedule(args map[string]any) (appwire.ScheduleRequest, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return appwire.ScheduleRequest{}, appwire.InvalidParams(err.Error())
	}
	decoded, err := DecodeArguments[scheduleToolArgs](raw)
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
			Grace: job.Grace, MaxRun: job.MaxRun,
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

// ScheduleResult exposes only the schedule payload on success.
func ScheduleResult(response appwire.SessionOperationResponse, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if response.Schedule == nil {
		return nil, appwire.InternalError("schedule response missing payload")
	}
	if response.Schedule.Job == nil && response.Schedule.List == nil {
		return response.Schedule, nil
	}

	// Job definitions are copied into update. Match its field names without
	// changing the AppWire view or any of its read-only metadata.
	raw, err := json.Marshal(response.Schedule)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&result); err != nil {
		return nil, err
	}
	useToolFields := func(value any) {
		if job, ok := value.(map[string]any); ok {
			job["max_run"], job["keep_runs"] = job["maxRun"], job["keepRuns"]
			delete(job, "maxRun")
			delete(job, "keepRuns")
		}
	}
	useToolFields(result["job"])
	if list, ok := result["list"].(map[string]any); ok {
		jobs, _ := list["jobs"].([]any)
		for _, job := range jobs {
			useToolFields(job)
		}
	}
	return result, nil
}
