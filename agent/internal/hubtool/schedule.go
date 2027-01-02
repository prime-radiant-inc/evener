package hubtool

import (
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
						"prompt": map[string]any{"type": "string"},
						"grace":  map[string]any{"type": "string"},
						"max_run": map[string]any{
							"type":        "string",
							"description": "Longest run before the hub interrupts it. `maxRun` from schedule get is accepted as the same field.",
						},
						"maxRun": map[string]any{
							"type":        "string",
							"description": "Alias of max_run, matching the name returned by schedule get.",
						},
						"keep_runs": map[string]any{
							"type":        "integer",
							"description": "How many past runs to keep. `keepRuns` from schedule get is accepted as the same field.",
						},
						"keepRuns": map[string]any{
							"type":        "integer",
							"description": "Alias of keep_runs, matching the name returned by schedule get.",
						},
						"enabled": map[string]any{"type": "boolean"},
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
		Name          string `json:"name"`
		Cron          string `json:"cron"`
		Timezone      string `json:"timezone"`
		Session       string `json:"session"`
		Model         string `json:"model"`
		Effort        string `json:"effort"`
		CWD           string `json:"cwd"`
		Prompt        string `json:"prompt"`
		Grace         string `json:"grace"`
		MaxRun        string `json:"max_run"`
		MaxRunCamel   string `json:"maxRun"` //nolint:tagliatelle // schedule get returns this AppWire camelCase name
		KeepRuns      *int   `json:"keep_runs"`
		KeepRunsCamel *int   `json:"keepRuns"` //nolint:tagliatelle // schedule get returns this AppWire camelCase name
		Enabled       *bool  `json:"enabled"`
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
		maxRun, err := coalesceScheduleString("max_run", job.MaxRun, "maxRun", job.MaxRunCamel)
		if err != nil {
			return appwire.ScheduleRequest{}, err
		}
		keepRuns, err := coalesceScheduleInt("keep_runs", job.KeepRuns, "keepRuns", job.KeepRunsCamel)
		if err != nil {
			return appwire.ScheduleRequest{}, err
		}
		req.Job = &appwire.ScheduleJobInput{
			Name: job.Name, Cron: job.Cron, Timezone: job.Timezone, Session: job.Session,
			Model: job.Model, Effort: job.Effort, CWD: job.CWD, Prompt: job.Prompt,
			Grace: job.Grace, MaxRun: maxRun,
			KeepRuns: keepRuns, Enabled: job.Enabled,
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

func coalesceScheduleString(snakeName, snake, camelName, camel string) (string, error) {
	if snake != "" && camel != "" && snake != camel {
		return "", appwire.InvalidParams(snakeName + " and " + camelName + " must match")
	}
	if snake != "" {
		return snake, nil
	}
	return camel, nil
}

func coalesceScheduleInt(snakeName string, snake *int, camelName string, camel *int) (*int, error) {
	if snake != nil && camel != nil && *snake != *camel {
		return nil, appwire.InvalidParams(snakeName + " and " + camelName + " must match")
	}
	if snake != nil {
		return snake, nil
	}
	return camel, nil
}

// ScheduleResult exposes only the schedule payload on success.
func ScheduleResult(response appwire.SessionOperationResponse, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if response.Schedule == nil {
		return nil, appwire.InternalError("schedule response missing payload")
	}
	return response.Schedule, nil
}
