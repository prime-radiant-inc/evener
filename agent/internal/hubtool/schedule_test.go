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

func scheduleSchema(t *testing.T, params map[string]any) ([]byte, *jsonschema.Schema) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := jsonschema.CompileString("https://evener.test/schedule.json", string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return raw, compiled
}

func TestDefScheduleSchema(t *testing.T) {
	def := ScheduleDefinition("schedule")
	if def.Name != "schedule" || def.Strict == nil || *def.Strict || def.Description == "" {
		t.Fatalf("definition = %+v", def)
	}
	raw, compiled := scheduleSchema(t, def.Parameters)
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
	for _, key := range []string{"name", "cron", "timezone", "session", "cwd", "model", "effort", "prompt", "grace", "max_run", "keep_runs", "enabled"} {
		if job.Properties[key] == nil {
			t.Errorf("job.%s missing", key)
		}
	}
	if job.Properties["sandbox"] != nil {
		t.Errorf("job.sandbox must not be exposed on Manager schedule tool")
	}

	for _, tc := range []struct {
		args  string
		valid bool
	}{
		{`{"action":"create","job":{"cron":"@daily","timezone":"UTC","max_run":"45m","keep_runs":10}}`, true},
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

func TestScheduleToolEditReturnedJob(t *testing.T) {
	t.Parallel()
	job := appwire.ScheduleJobView{
		ID: "morning", Name: "report", Cron: "@daily", Timezone: "UTC", Session: "local:worker",
		Prompt: "original", Grace: "2h", MaxRun: "17m", KeepRuns: 7, Enabled: false, CreatedBy: "manager",
	}
	_, schema := scheduleSchema(t, ScheduleDefinition("schedule").Parameters)
	for _, response := range []appwire.ScheduleResponse{
		{Action: "get", Job: &job},
		{Action: "create", Job: &job},
		{Action: "list", List: &appwire.ScheduleListResponse{Jobs: []appwire.ScheduleJobView{job}}},
	} {
		t.Run(response.Action, func(t *testing.T) {
			result, err := ScheduleResult(appwire.SessionOperationResponse{Schedule: &response}, nil)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var returned struct {
				Job  map[string]any
				List struct{ Jobs []map[string]any }
			}
			if err := json.Unmarshal(raw, &returned); err != nil {
				t.Fatal(err)
			}
			edit := returned.Job
			if response.List != nil {
				edit = returned.List.Jobs[0]
			}
			args := map[string]any{"action": "update", "id": edit["id"], "job": edit}
			delete(edit, "id")
			delete(edit, "createdBy")
			edit["prompt"] = "revised"
			if err := schema.Validate(args); err != nil {
				t.Fatal(err)
			}
			req, err := DecodeSchedule(args)
			if err != nil {
				t.Fatal(err)
			}
			got := req.Job
			if req.ID != job.ID || got.Name != job.Name || got.Cron != job.Cron || got.Timezone != job.Timezone ||
				got.Session != job.Session || got.Prompt != "revised" || got.Grace != job.Grace || got.MaxRun != job.MaxRun ||
				got.KeepRuns == nil || *got.KeepRuns != job.KeepRuns || got.Enabled == nil || *got.Enabled != job.Enabled {
				t.Fatalf("update id=%q job=%+v", req.ID, got)
			}
		})
	}
}
