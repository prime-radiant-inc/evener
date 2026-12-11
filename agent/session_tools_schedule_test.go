package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestDefScheduleSchema(t *testing.T) {
	def := DefSchedule()
	if def.Name != scheduleToolName || def.Strict == nil || *def.Strict || def.Description == "" {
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
	for _, key := range []string{"name", "cron", "timezone", "session", "cwd", "model", "effort", "prompt", "grace", "max_run", "keep_runs", "enabled"} {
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

func TestScheduleToolManagerOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		manager bool
		want    bool
	}{
		{"ordinary", false, false},
		{"manager", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = tc.manager })
			root.SetHubClient(&refusingStateClient{})
			if got := root.reg.Get("schedule") != nil; got != tc.want {
				t.Fatalf("schedule registered = %v, want %v", got, tc.want)
			}
			var advertised bool
			for _, td := range root.ToolDefinitions() {
				advertised = advertised || td.Name == "schedule"
			}
			if advertised != tc.want {
				t.Fatalf("schedule advertised = %v, want %v", advertised, tc.want)
			}
		})
	}
}

type scheduleHubStub struct {
	requests []appwire.SessionOperationRequest
	handler  func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error)
}

func (*scheduleHubStub) State(context.Context) (appwire.ManagerView, error) {
	return appwire.ManagerView{Ref: "local:manager", InstanceID: "inst-mgr", Manager: true}, nil
}

func (s *scheduleHubStub) Invoke(_ context.Context, req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
	s.requests = append(s.requests, req)
	return s.handler(req)
}

func (*scheduleHubStub) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("not implemented")
}

func TestScheduleToolDispatch(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	stub := &scheduleHubStub{}
	root.SetHubClient(stub)
	stub.handler = func(req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		resp := &appwire.ScheduleResponse{Action: req.Schedule.Action}
		switch req.Schedule.Action {
		case appwire.ScheduleActionList:
			resp.List = &appwire.ScheduleListResponse{Jobs: []appwire.ScheduleJobView{{ID: "morning"}}}
		case appwire.ScheduleActionGet:
			resp.Job = &appwire.ScheduleJobView{ID: req.Schedule.ID}
		case appwire.ScheduleActionCreate:
			resp.Job = &appwire.ScheduleJobView{ID: "sch_1", NextOccurrences: []string{"2026-12-08T00:00:00Z"}}
		case appwire.ScheduleActionUpdate:
			resp.Updated = true
		case appwire.ScheduleActionDelete:
			resp.Deleted = true
		case appwire.ScheduleActionRunNow:
			resp.Run = &appwire.ScheduleRun{RunID: "run_now_1", Status: "running"}
		case appwire.ScheduleActionRuns:
			resp.Runs = &appwire.ScheduleRunsResponse{Runs: []appwire.ScheduleRun{{RunID: "run_1"}}}
		}
		return appwire.SessionOperationResponse{Schedule: resp}, nil
	}

	calls := []struct {
		action string
		args   string
		arm    string
	}{
		{"list", `{"action":"list","intent":"Listing jobs"}`, "list"},
		{"get", `{"action":"get","id":"morning","intent":"Reading job"}`, "job"},
		{"create", `{"action":"create","job":{"name":"Morning","cron":"30 8 * * MON-FRI","timezone":"UTC","session":"sticky","cwd":"/repo","prompt":"Check","grace":"6h","max_run":"45m","keep_runs":15,"enabled":false},"intent":"Creating job"}`, "job"},
		{"update", `{"action":"update","id":"morning","job":{"cron":"@hourly","timezone":"UTC","cwd":"/repo","prompt":"Check"},"intent":"Updating job"}`, "updated"},
		{"delete", `{"action":"delete","id":"morning","intent":"Deleting job"}`, "deleted"},
		{"run_now", `{"action":"run_now","id":"morning","intent":"Running job"}`, "run"},
		{"runs", `{"action":"runs","id":"morning","limit":10,"offset":5,"intent":"Listing runs"}`, "runs"},
	}
	for i, c := range calls {
		res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: c.action, Name: "schedule", Arguments: json.RawMessage(c.args)})
		if res.IsError {
			t.Fatalf("%s failed: %s", c.action, res.Output)
		}
		if len(stub.requests) != i+1 || stub.requests[i].Schedule == nil || stub.requests[i].Schedule.Action != c.action {
			t.Fatalf("%s request = %+v", c.action, stub.requests)
		}
		if err := stub.requests[i].Validate(); err != nil {
			t.Fatalf("%s request arms: %v", c.action, err)
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(res.Output), &decoded); err != nil {
			t.Fatalf("%s output: %v", c.action, err)
		}
		if _, ok := decoded[c.arm]; !ok {
			t.Fatalf("%s output = %s, missing %q arm", c.action, res.Output, c.arm)
		}
	}

	create := stub.requests[2].Schedule
	if create.Job == nil || create.Job.KeepRuns == nil || *create.Job.KeepRuns != 15 ||
		create.Job.MaxRun != "45m" || create.Job.Enabled == nil || *create.Job.Enabled {
		t.Fatalf("create job mapping = %+v", create.Job)
	}
	if runs := stub.requests[6].Schedule; runs.Limit != 10 || runs.Offset != 5 {
		t.Fatalf("runs paging = %+v", runs)
	}
}

func TestScheduleToolPropagatesWireRefusal(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	root.SetHubClient(&scheduleHubStub{handler: func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		return appwire.SessionOperationResponse{}, appwire.TargetBusy("schedule target is busy")
	}})
	res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
		ID: "busy", Name: "schedule", Arguments: json.RawMessage(`{"action":"run_now","id":"morning","intent":"Running job"}`),
	})
	var wire appwire.WireError
	if !res.IsError || !errors.As(res.Err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("res.Err = %T (%v), want CodeConflict WireError", res.Err, res.Err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy {
		t.Fatalf("wire.Data = %#v, want targetBusy", wire.Data)
	}
}

func TestScheduleToolRejectsMissingArgumentsBeforeHub(t *testing.T) {
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	root.SetHubClient(&scheduleHubStub{handler: func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
		t.Fatal("invalid call reached the hub")
		return appwire.SessionOperationResponse{}, nil
	}})
	for _, args := range []string{
		`{"action":"create","intent":"x"}`,
		`{"action":"get","intent":"x"}`,
		`{"action":"update","id":"morning","intent":"x"}`,
	} {
		res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{ID: "bad", Name: "schedule", Arguments: json.RawMessage(args)})
		if !res.IsError {
			t.Fatalf("args %s: expected error, got %+v", args, res)
		}
	}
}
