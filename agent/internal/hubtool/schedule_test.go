package hubtool

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/appwire"
)

func TestDefScheduleSchema(t *testing.T) {
	def := ScheduleDefinition("schedule")
	if def.Name != "schedule" || def.Strict == nil || *def.Strict || def.Description == "" {
		t.Fatalf("definition = %+v", def)
	}
	raw, err := json.Marshal(def.Parameters)
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(root.Required, []string{"action"}) {
		t.Fatalf("required = %v", root.Required)
	}
	var action, job struct {
		Enum       []string                   `json:"enum"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(root.Properties["action"], &action); err != nil {
		t.Fatal(err)
	}
	wantActions := []string{"list", "get", "create", "update", "delete", "run_now", "runs"}
	if !slices.Equal(action.Enum, wantActions) {
		t.Fatalf("action enum = %v, want %v", action.Enum, wantActions)
	}
	if err := json.Unmarshal(root.Properties["job"], &job); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"name", "cron", "timezone", "session", "cwd", "model", "effort", "prompt", "grace", "max_run", "maxRun", "keep_runs", "keepRuns", "enabled"} {
		if job.Properties[key] == nil {
			t.Errorf("job.%s missing", key)
		}
	}
	if job.Properties["sandbox"] != nil {
		t.Errorf("job.sandbox must not be exposed on Manager schedule tool")
	}

	compiled, err := jsonschema.CompileString("https://evener.test/schedule.json", string(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  string
		valid bool
	}{
		{`{"action":"create","job":{"cron":"@daily","timezone":"UTC","max_run":"45m","keep_runs":10}}`, true},
		{`{"action":"update","id":"morning","job":{"cron":"@daily","timezone":"UTC","maxRun":"45m","keepRuns":20}}`, true},
		{`{"action":"create","job":{"cron":"@daily","timezone":"UTC","sandbox":"off"}}`, false},
		{`{"action":"list","extra":true}`, false},
		{`{"action":"create","job":{"unknown":"x"}}`, false},
	} {
		var payload any
		if err := json.Unmarshal([]byte(tc.args), &payload); err != nil {
			t.Fatal(err)
		}
		if err := compiled.Validate(payload); (err == nil) != tc.valid {
			t.Errorf("Validate(%s) valid=%v, want %v (err=%v)", tc.args, err == nil, tc.valid, err)
		}
	}
}

func TestScheduleToolRequest(t *testing.T) {
	t.Parallel()
	paging, err := DecodeSchedule(map[string]any{"action": "runs", "id": " morning ", "limit": math.MaxInt, "offset": -1})
	if err != nil || paging.ID != "morning" || paging.Limit != math.MaxInt || paging.Offset != -1 {
		t.Fatalf("paging = %+v, err = %v", paging, err)
	}
	for _, explicit := range []bool{false, true} {
		job := map[string]any{"max_run": "1h"}
		if explicit {
			job["keep_runs"], job["enabled"] = 0, false
		}
		req, err := DecodeSchedule(map[string]any{"action": "create", "job": job})
		if err != nil || req.Job == nil || req.Job.MaxRun != "1h" {
			t.Fatalf("job = %+v, err = %v", req.Job, err)
		}
		if (req.Job.KeepRuns != nil) != explicit || (req.Job.Enabled != nil) != explicit || explicit && (*req.Job.KeepRuns != 0 || *req.Job.Enabled) {
			t.Fatalf("explicit=%v: job = %+v", explicit, req.Job)
		}
	}
	fromGet, err := DecodeSchedule(map[string]any{
		"action": "update",
		"id":     "morning",
		"job": map[string]any{
			"name": "morning", "cron": "@daily", "timezone": "UTC", "session": "sticky",
			"prompt": "changed", "grace": "5m", "maxRun": "45m", "keepRuns": 20, "enabled": true,
		},
	})
	if err != nil || fromGet.Job == nil || fromGet.Job.MaxRun != "45m" || fromGet.Job.KeepRuns == nil || *fromGet.Job.KeepRuns != 20 {
		t.Fatalf("get names = %+v, err = %v", fromGet.Job, err)
	}
}

func TestScheduleToolInvalidArguments(t *testing.T) {
	t.Parallel()
	for _, args := range []map[string]any{
		{"action": "unknown"},
		{"action": "delete", "id": " "},
		{"action": "update", "job": map[string]any{}},
		{"action": "runs", "id": "morning", "offset": 1.5},
		{"action": "list", "limit": json.Number("9223372036854775808")},
		{"action": "create", "job": map[string]any{"keep_runs": 2.5}},
		{"action": "create", "job": map[string]any{"sandbox": "off"}},
		{"action": "create", "job": map[string]any{"max_run": "45m", "maxRun": "1h"}},
		{"action": "create", "job": map[string]any{"keep_runs": 10, "keepRuns": 20}},
	} {
		_, err := DecodeSchedule(args)
		if wire, ok := errors.AsType[appwire.WireError](err); !ok || wire.Code != appwire.CodeInvalidParams {
			t.Errorf("DecodeSchedule(%v) error = %v", args, err)
		}
	}
}

func TestScheduleToolResult(t *testing.T) {
	t.Parallel()
	resp := appwire.SessionOperationResponse{Schedule: &appwire.ScheduleResponse{Action: "list"}}
	if got, err := ScheduleResult(resp, nil); err != nil || got != resp.Schedule {
		t.Fatalf("result = %+v, err = %v", got, err)
	}
	refusal := errors.New("refusal")
	if got, err := ScheduleResult(resp, refusal); got != nil || !errors.Is(err, refusal) {
		t.Fatalf("refused result = %+v, err = %v", got, err)
	}
	got, err := ScheduleResult(appwire.SessionOperationResponse{}, nil)
	if wire, ok := errors.AsType[appwire.WireError](err); got != nil || !ok || wire.Code != appwire.CodeInternalError {
		t.Fatalf("missing payload result = %+v, err = %v", got, err)
	}
}
