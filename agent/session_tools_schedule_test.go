package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestDefSchedule_SchemaStrict(t *testing.T) {
	t.Parallel()

	def := DefSchedule()
	if def.Name != "schedule" {
		t.Fatalf("Name = %q, want %q", def.Name, "schedule")
	}
	if def.Description == "" {
		t.Fatal("Description must be non-empty")
	}
	if def.Strict == nil || *def.Strict {
		t.Fatalf("Strict = %v, want explicit false", def.Strict)
	}

	raw, err := json.Marshal(def.Parameters)
	if err != nil {
		t.Fatalf("marshal Parameters: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal Parameters: %v", err)
	}

	// Walk every object level to verify additionalProperties: false and explicit types.
	var walk func(node map[string]any, path string)
	walk = func(node map[string]any, path string) {
		t.Helper()
		typ, ok := node["type"].(string)
		if !ok || typ == "" {
			t.Errorf("%s: missing explicit string type", path)
		}
		if typ == "object" {
			if ap, present := node["additionalProperties"]; !present || ap != false {
				t.Errorf("%s: additionalProperties = %v (present=%v), want false", path, ap, present)
			}
		}
		if props, ok := node["properties"].(map[string]any); ok {
			for k, v := range props {
				child, ok := v.(map[string]any)
				if !ok {
					t.Errorf("%s.properties.%s: not an object schema", path, k)
					continue
				}
				walk(child, path+".properties."+k)
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			walk(items, path+".items")
		}
	}
	walk(root, "schedule")

	// Top-level required and properties.
	reqRaw, ok := root["required"].([]any)
	if !ok || len(reqRaw) != 1 || reqRaw[0] != "action" {
		t.Fatalf("required = %#v, want [\"action\"]", root["required"])
	}
	props := root["properties"].(map[string]any)
	wantTopProps := []string{"action", "id", "job", "limit", "offset"}
	if got := slices.Sorted(maps.Keys(props)); !slices.Equal(got, wantTopProps) {
		t.Fatalf("top-level properties = %v, want %v", got, wantTopProps)
	}

	// Action enum matches spec §12.
	actionSchema := props["action"].(map[string]any)
	actionEnumRaw, ok := actionSchema["enum"].([]any)
	if !ok {
		t.Fatalf("action.enum = %#v, want array", actionSchema["enum"])
	}
	var gotActions []string
	for _, v := range actionEnumRaw {
		gotActions = append(gotActions, v.(string))
	}
	wantActions := []string{"list", "get", "create", "update", "delete", "run_now", "runs"}
	if !slices.Equal(gotActions, wantActions) {
		t.Fatalf("action.enum = %v, want %v", gotActions, wantActions)
	}

	// Flat job object matches spec §12 fields and types.
	jobSchema := props["job"].(map[string]any)
	jobProps := jobSchema["properties"].(map[string]any)
	wantJobTypes := map[string]string{
		"name":            "string",
		"declaration_key": "string",
		"cron":            "string",
		"timezone":        "string",
		"session":         "string",
		"model":           "string",
		"effort":          "string",
		"cwd":             "string",
		"prompt":          "string",
		"sandbox":         "string",
		"grace":           "string",
		"max_run":         "string",
		"keep_runs":       "integer",
		"enabled":         "boolean",
	}
	if got, want := slices.Sorted(maps.Keys(jobProps)), slices.Sorted(maps.Keys(wantJobTypes)); !slices.Equal(got, want) {
		t.Fatalf("job properties = %v, want %v", got, want)
	}
	for field, wantType := range wantJobTypes {
		fieldSchema := jobProps[field].(map[string]any)
		if gotType, _ := fieldSchema["type"].(string); gotType != wantType {
			t.Errorf("job.%s.type = %q, want %q", field, gotType, wantType)
		}
	}
	sandboxEnumRaw, ok := jobProps["sandbox"].(map[string]any)["enum"].([]any)
	if !ok {
		t.Fatalf("job.sandbox.enum missing")
	}
	var gotSandbox []string
	for _, v := range sandboxEnumRaw {
		gotSandbox = append(gotSandbox, v.(string))
	}
	if wantSandbox := []string{"off", "read-only"}; !slices.Equal(gotSandbox, wantSandbox) {
		t.Fatalf("job.sandbox.enum = %v, want %v", gotSandbox, wantSandbox)
	}

	// Paging properties.
	limitSchema := props["limit"].(map[string]any)
	if limitSchema["type"] != "integer" || limitSchema["default"] != float64(20) {
		t.Errorf("limit schema = %#v, want integer with default 20", limitSchema)
	}
	if props["offset"].(map[string]any)["type"] != "integer" {
		t.Errorf("offset type = %v, want integer", props["offset"].(map[string]any)["type"])
	}

	// Compiled schema accepts valid calls and rejects unknown properties / invalid enums.
	compiled, err := jsonschema.CompileString("https://evener.test/schedule.json", string(raw))
	if err != nil {
		t.Fatalf("compile schedule schema: %v", err)
	}
	for _, tc := range []struct {
		name  string
		args  string
		valid bool
	}{
		{"list", `{"action":"list"}`, true},
		{"create_full", `{"action":"create","job":{"name":"Morning","declaration_key":"morning","cron":"30 8 * * MON-FRI","timezone":"America/Los_Angeles","session":"sticky","model":"openai/gpt-5.2","effort":"high","cwd":"/repo","prompt":"Check PRs","sandbox":"read-only","grace":"6h","max_run":"45m","keep_runs":20,"enabled":true}}`, true},
		{"runs_paged", `{"action":"runs","id":"morning","limit":10,"offset":5}`, true},
		{"missing_action", `{"id":"morning"}`, false},
		{"invalid_action", `{"action":"pause"}`, false},
		{"unknown_top_field", `{"action":"list","extra":true}`, false},
		{"unknown_job_field", `{"action":"create","job":{"cron":"@daily","unknown":"x"}}`, false},
		{"invalid_sandbox", `{"action":"create","job":{"sandbox":"workspace-write"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload any
			if err := json.Unmarshal([]byte(tc.args), &payload); err != nil {
				t.Fatal(err)
			}
			if err := compiled.Validate(payload); (err == nil) != tc.valid {
				t.Errorf("Validate(%s) valid=%v, want %v (err=%v)", tc.name, err == nil, tc.valid, err)
			}
		})
	}
}

func TestScheduleTool_ManagerOnly(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		manager   bool
		denied    []string
		allowed   []string
		wantTool  bool
		wantMOnly bool
	}{
		{name: "ordinary_session", manager: false, wantTool: false, wantMOnly: false},
		{name: "manager_session", manager: true, wantTool: true, wantMOnly: true},
		{name: "manager_denied_schedule", manager: true, denied: []string{"schedule"}, wantTool: false, wantMOnly: false},
		{name: "manager_allowlist_without_schedule", manager: true, allowed: []string{"communicate"}, wantTool: false, wantMOnly: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
				cfg.Manager = tc.manager
				cfg.spawn.deniedToolNames = tc.denied
				cfg.spawn.allowedToolNames = tc.allowed
			})
			client := &refusingStateClient{}
			root.SetHubClient(client)

			regTool := root.reg.Get("schedule")
			if (regTool != nil) != tc.wantTool {
				t.Fatalf("reg.Get(schedule) present=%v, want %v", regTool != nil, tc.wantTool)
			}
			if client.invoked {
				t.Fatal("schedule tool availability must not call hub client State")
			}

			var advertised *llm.ToolDefinition
			for _, td := range root.ToolDefinitions() {
				if td.Name == "schedule" {
					copyDef := td
					advertised = &copyDef
					break
				}
			}
			if (advertised != nil) != tc.wantTool {
				t.Fatalf("ToolDefinitions() contains schedule=%v, want %v", advertised != nil, tc.wantTool)
			}
			if advertised != nil {
				if advertised.Strict == nil || *advertised.Strict {
					t.Errorf("advertised schedule Strict = %v, want false", advertised.Strict)
				}
				if advertised.Description == "" {
					t.Errorf("advertised schedule was deferred as an empty stub; Manager-only tool must be preloaded")
				}
			}

			root.mu.Lock()
			inManagerOnly := root.managerOnlyTools["schedule"]
			root.mu.Unlock()
			if inManagerOnly != tc.wantMOnly {
				t.Fatalf("managerOnlyTools[schedule] = %v, want %v", inManagerOnly, tc.wantMOnly)
			}

			if tc.wantMOnly {
				childReachable := root.removeChildUnreachableTools([]string{"schedule", "read_file"}, "", false)
				if slices.Contains(childReachable, "schedule") {
					t.Fatalf("child reachable tools kept Manager-only schedule: %v", childReachable)
				}
			}

			if !tc.wantTool {
				res := root.reg.ExecuteCall(t.Context(), root.currentEnv(), llm.ToolCallData{
					ID:        "denied-call",
					Name:      "schedule",
					Arguments: json.RawMessage(`{"action":"list","intent":"Listing schedules"}`),
				})
				if !res.IsError {
					t.Fatalf("schedule call succeeded when unavailable: %+v", res)
				}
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
	if s.handler != nil {
		return s.handler(req)
	}
	return appwire.SessionOperationResponse{}, errors.New("no stub handler")
}

func (*scheduleHubStub) Watch(context.Context, appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	return nil, errors.New("not implemented")
}

func assertOnlyScheduleArmSet(t *testing.T, req appwire.SessionOperationRequest) {
	t.Helper()
	if req.Schedule == nil {
		t.Fatalf("request.Schedule is nil: %+v", req)
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("request.Validate() failed: %v", err)
	}
	if req.Discover != nil || req.Read != nil || req.Turns != nil || req.Fetch != nil ||
		req.Activity != nil || req.Tasks != nil || req.Job != nil || req.JobOutput != nil ||
		req.Models != nil || req.Create != nil || req.Start != nil || req.Queue != nil ||
		req.Steer != nil || req.Control != nil || req.Stop != nil {
		t.Fatalf("expected only Schedule arm to be set, got %+v", req)
	}
}

func TestScheduleTool_HandlerReachesArm(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) { cfg.Manager = true })
	stub := &scheduleHubStub{}
	root.SetHubClient(stub)

	t.Run("create_maps_flat_job_and_returns_next_three_occurrences", func(t *testing.T) {
		stub.requests = nil
		nextThree := []string{
			"2026-12-08T16:30:00Z",
			"2026-12-09T16:30:00Z",
			"2026-12-10T16:30:00Z",
		}
		stub.handler = func(req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
			return appwire.SessionOperationResponse{
				Schedule: &appwire.ScheduleResponse{
					Action: appwire.ScheduleActionCreate,
					Created: &appwire.ScheduleCreateResult{
						Outcome: appwire.ScheduleCreateOutcomeCreated,
						Job: appwire.ScheduleJobView{
							ID:              "sch_abc123",
							Name:            "Morning PR review",
							Enabled:         false,
							Cron:            "30 8 * * MON-FRI",
							Timezone:        "America/Los_Angeles",
							Session:         "sticky",
							Model:           "openai/gpt-5.2",
							Effort:          "high",
							CWD:             "/repo",
							Prompt:          "Check PRs",
							Sandbox:         "read-only",
							Grace:           "6h",
							MaxRun:          "45m",
							KeepRuns:        15,
							DeclarationKey:  "pr-review",
							CreatedBy:       "model:local:manager",
							ContentHash:     "sha256:deadbeef",
							NextOccurrences: nextThree,
						},
					},
				},
			}, nil
		}

		args := `{"action":"create","job":{"name":"Morning PR review","declaration_key":"pr-review","cron":"30 8 * * MON-FRI","timezone":"America/Los_Angeles","session":"sticky","model":"openai/gpt-5.2","effort":"high","cwd":"/repo","prompt":"Check PRs","sandbox":"read-only","grace":"6h","max_run":"45m","keep_runs":15,"enabled":false},"intent":"Creating morning review schedule"}`
		res := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{
			ID:        "create-1",
			Name:      "schedule",
			Arguments: json.RawMessage(args),
		})
		if res.IsError {
			t.Fatalf("create failed: %s", res.Output)
		}
		if len(stub.requests) != 1 {
			t.Fatalf("recorded %d requests, want 1", len(stub.requests))
		}
		req := stub.requests[0]
		assertOnlyScheduleArmSet(t, req)
		if req.Schedule.Action != appwire.ScheduleActionCreate || req.Schedule.Job == nil {
			t.Fatalf("recorded schedule request = %+v", req.Schedule)
		}
		j := req.Schedule.Job
		if j.Name != "Morning PR review" || j.DeclarationKey != "pr-review" ||
			j.Cron != "30 8 * * MON-FRI" || j.Timezone != "America/Los_Angeles" ||
			j.Session != "sticky" || j.Model != "openai/gpt-5.2" ||
			j.Effort != "high" || j.CWD != "/repo" || j.Prompt != "Check PRs" ||
			j.Sandbox != "read-only" || j.Grace != "6h" || j.MaxRun != "45m" ||
			j.KeepRuns == nil || *j.KeepRuns != 15 || j.Enabled == nil || *j.Enabled {
			t.Fatalf("ScheduleJobInput mapping mismatch: %+v", j)
		}

		var out struct {
			Action          string   `json:"action"`
			Outcome         string   `json:"outcome"`
			NextOccurrences []string `json:"next_occurrences"`
			Job             struct {
				ID              string   `json:"id"`
				ContentHash     string   `json:"content_hash"`
				NextOccurrences []string `json:"next_occurrences"`
			} `json:"job"`
		}
		if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
			t.Fatalf("unmarshal create output: %v\noutput=%s", err, res.Output)
		}
		if out.Action != appwire.ScheduleActionCreate || out.Outcome != appwire.ScheduleCreateOutcomeCreated {
			t.Fatalf("create output action/outcome = (%q, %q)", out.Action, out.Outcome)
		}
		if out.Job.ID != "sch_abc123" || out.Job.ContentHash != "sha256:deadbeef" {
			t.Fatalf("create output job = %+v", out.Job)
		}
		if !slices.Equal(out.NextOccurrences, nextThree) || !slices.Equal(out.Job.NextOccurrences, nextThree) {
			t.Fatalf("next_occurrences = %v / %v, want %v", out.NextOccurrences, out.Job.NextOccurrences, nextThree)
		}
	})

	t.Run("list_get_update_delete_run_now_runs_reach_arm", func(t *testing.T) {
		stub.requests = nil
		stub.handler = func(req appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
			switch req.Schedule.Action {
			case appwire.ScheduleActionList:
				return appwire.SessionOperationResponse{
					Schedule: &appwire.ScheduleResponse{
						Action: appwire.ScheduleActionList,
						List: &appwire.ScheduleListResponse{
							Jobs: []appwire.ScheduleJobView{{
								ID:              "morning",
								Name:            "Morning",
								Enabled:         true,
								Cron:            "@daily",
								Timezone:        "UTC",
								Session:         "sticky",
								Prompt:          "Run checks",
								Grace:           "6h",
								MaxRun:          "45m",
								KeepRuns:        20,
								CreatedBy:       "user",
								FailStreak:      2,
								PausedBy:        "fail_streak",
								RepairError:     "creator_busy",
								NextOccurrences: []string{"2026-12-08T00:00:00Z"},
								LastRun:         &appwire.ScheduleRun{RunID: "run_1", Slot: "2026-12-07T00:00:00Z", Status: "missed", Reason: "grace_expired"},
							}},
							Warnings:     []string{"broken.toml: parse error"},
							SchedulesDir: "/state/schedules",
						},
					},
				}, nil
			case appwire.ScheduleActionGet:
				return appwire.SessionOperationResponse{
					Schedule: &appwire.ScheduleResponse{
						Action: appwire.ScheduleActionGet,
						Job: &appwire.ScheduleJobView{
							ID:              req.Schedule.ID,
							Name:            "Morning",
							Enabled:         true,
							Cron:            "@daily",
							Timezone:        "UTC",
							Session:         "sticky",
							Prompt:          "Run checks",
							Grace:           "6h",
							MaxRun:          "45m",
							KeepRuns:        20,
							CreatedBy:       "user",
							ContentHash:     "sha256:1111",
							NextOccurrences: []string{"2026-12-08T00:00:00Z"},
						},
					},
				}, nil
			case appwire.ScheduleActionUpdate:
				return appwire.SessionOperationResponse{
					Schedule: &appwire.ScheduleResponse{
						Action:  appwire.ScheduleActionUpdate,
						Updated: true,
					},
				}, nil
			case appwire.ScheduleActionDelete:
				return appwire.SessionOperationResponse{
					Schedule: &appwire.ScheduleResponse{
						Action:  appwire.ScheduleActionDelete,
						Deleted: true,
					},
				}, nil
			case appwire.ScheduleActionRunNow:
				return appwire.SessionOperationResponse{
					Schedule: &appwire.ScheduleResponse{
						Action: appwire.ScheduleActionRunNow,
						Run: &appwire.ScheduleRun{
							RunID:  "run_now_1",
							Slot:   "2026-12-07T08:00:00Z",
							Manual: true,
							Status: "running",
							Ref:    "local:sess1",
							TurnID: "turn-1",
						},
					},
				}, nil
			case appwire.ScheduleActionRuns:
				return appwire.SessionOperationResponse{
					Schedule: &appwire.ScheduleResponse{
						Action: appwire.ScheduleActionRuns,
						Runs: &appwire.ScheduleRunsResponse{
							Runs: []appwire.ScheduleRun{
								{RunID: "run_2", Slot: "2026-12-07T07:00:00Z", Status: "skipped", Reason: "overlap_skip"},
								{RunID: "run_1", Slot: "2026-12-07T06:00:00Z", Status: "succeeded"},
							},
						},
					},
				}, nil
			default:
				return appwire.SessionOperationResponse{}, errors.New("unexpected action")
			}
		}

		calls := []struct {
			action string
			args   string
		}{
			{appwire.ScheduleActionList, `{"action":"list","intent":"Listing jobs"}`},
			{appwire.ScheduleActionGet, `{"action":"get","id":"morning","intent":"Reading job"}`},
			{appwire.ScheduleActionUpdate, `{"action":"update","id":"morning","job":{"cron":"@hourly","timezone":"UTC","cwd":"/repo","model":"openai/gpt-5.2","prompt":"Check"},"intent":"Updating job"}`},
			{appwire.ScheduleActionDelete, `{"action":"delete","id":"morning","intent":"Deleting job"}`},
			{appwire.ScheduleActionRunNow, `{"action":"run_now","id":"morning","intent":"Running job now"}`},
			{appwire.ScheduleActionRuns, `{"action":"runs","id":"morning","limit":10,"offset":5,"intent":"Listing runs"}`},
		}
		outputs := map[string]map[string]any{}
		for i, c := range calls {
			res := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{
				ID:        c.action,
				Name:      "schedule",
				Arguments: json.RawMessage(c.args),
			})
			if res.IsError {
				t.Fatalf("action %s failed: %s", c.action, res.Output)
			}
			if len(stub.requests) != i+1 {
				t.Fatalf("after %s: recorded %d requests, want %d", c.action, len(stub.requests), i+1)
			}
			assertOnlyScheduleArmSet(t, stub.requests[i])
			if stub.requests[i].Schedule.Action != c.action {
				t.Fatalf("request[%d].Schedule.Action = %q, want %q", i, stub.requests[i].Schedule.Action, c.action)
			}
			var decoded map[string]any
			if err := json.Unmarshal([]byte(res.Output), &decoded); err != nil {
				t.Fatalf("unmarshal %s output: %v", c.action, err)
			}
			outputs[c.action] = decoded
		}

		// Verify runs paging args reached the hub.
		runsReq := stub.requests[5].Schedule
		if runsReq.ID != "morning" || runsReq.Limit != 10 || runsReq.Offset != 5 {
			t.Fatalf("runs request = %+v, want id=morning limit=10 offset=5", runsReq)
		}

		// Verify statuses, reasons, occurrences, and flags are mapped structurally.
		listJobs := outputs[appwire.ScheduleActionList]["jobs"].([]any)
		firstJob := listJobs[0].(map[string]any)
		lastRun := firstJob["last_run"].(map[string]any)
		if lastRun["status"] != "missed" || lastRun["reason"] != "grace_expired" {
			t.Fatalf("list last_run = %#v, want missed/grace_expired", lastRun)
		}
		if outputs[appwire.ScheduleActionUpdate]["updated"] != true {
			t.Fatalf("update output = %#v", outputs[appwire.ScheduleActionUpdate])
		}
		if outputs[appwire.ScheduleActionDelete]["deleted"] != true {
			t.Fatalf("delete output = %#v", outputs[appwire.ScheduleActionDelete])
		}
		runNow := outputs[appwire.ScheduleActionRunNow]["run"].(map[string]any)
		if runNow["run_id"] != "run_now_1" || runNow["manual"] != true || runNow["status"] != "running" {
			t.Fatalf("run_now output = %#v", runNow)
		}
		runsList := outputs[appwire.ScheduleActionRuns]["runs"].([]any)
		if len(runsList) != 2 || runsList[0].(map[string]any)["reason"] != "overlap_skip" {
			t.Fatalf("runs output = %#v", runsList)
		}
	})

	t.Run("typed_errors_distinguish_target_busy_and_active_run", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			wireErr   appwire.WireError
			wantError string
			wantCause string
		}{
			{
				name: "target_busy",
				wireErr: appwire.WireError{
					Code:    appwire.CodeConflict,
					Message: "schedule target is busy",
					Data: appwire.ErrorData{
						EvenerErrorInfo: appwire.ErrorConflict,
						Cause:           "target_busy",
					},
				},
				wantError: "target_busy",
				wantCause: "target_busy",
			},
			{
				name: "active_run_from_hub_wire_error",
				wireErr: appwire.WireError{
					Code:    appwire.CodeConflict,
					Message: "schedule job already has an active run: schedule target is busy",
					Data: appwire.ErrorData{
						EvenerErrorInfo: appwire.ErrorConflict,
						Cause:           "target_busy",
					},
				},
				wantError: "active_run",
				wantCause: "target_busy",
			},
			{
				name: "active_run_explicit_cause",
				wireErr: appwire.WireError{
					Code:    appwire.CodeConflict,
					Message: "job already running",
					Data: appwire.ErrorData{
						EvenerErrorInfo: appwire.ErrorConflict,
						Cause:           "active_run",
					},
				},
				wantError: "active_run",
				wantCause: "active_run",
			},
			{
				name: "target_missing",
				wireErr: appwire.WireError{
					Code:    appwire.CodeUnavailable,
					Message: "explicit target session missing",
					Data: appwire.ErrorData{
						EvenerErrorInfo: appwire.ErrorResourceNotFound,
						Cause:           "target_missing",
					},
				},
				wantError: "target_missing",
				wantCause: "target_missing",
			},
			{
				name:      "not_found",
				wireErr:   appwire.ResourceNotFound("schedule job missing"),
				wantError: "not_found",
				wantCause: "",
			},
			{
				name:      "unavailable",
				wireErr:   appwire.Unavailable("schedule store is read-only"),
				wantError: "unavailable",
				wantCause: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stub.requests = nil
				jobID := "job_" + tc.name
				stub.handler = func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
					return appwire.SessionOperationResponse{}, tc.wireErr
				}
				res := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{
					ID:        "err-" + tc.name,
					Name:      "schedule",
					Arguments: json.RawMessage(`{"action":"run_now","id":"` + jobID + `","intent":"Triggering manual run"}`),
				})
				if !res.IsError {
					t.Fatalf("expected error result, got %+v", res)
				}
				var gotWire appwire.WireError
				if !errors.As(res.Err, &gotWire) || gotWire.Code != tc.wireErr.Code {
					t.Fatalf("res.Err = %T (%v), want WireError code %d", res.Err, res.Err, tc.wireErr.Code)
				}
				var out struct {
					Action string `json:"action"`
					ID     string `json:"id"`
					Error  string `json:"error"`
					Cause  string `json:"cause"`
				}
				if err := json.Unmarshal([]byte(res.Output), &out); err != nil {
					t.Fatalf("unmarshal error output: %v\noutput=%s", err, res.Output)
				}
				if out.Action != appwire.ScheduleActionRunNow || out.ID != jobID {
					t.Fatalf("error action/id = (%q, %q)", out.Action, out.ID)
				}
				if out.Error != tc.wantError || out.Cause != tc.wantCause {
					t.Fatalf("error/cause = (%q, %q), want (%q, %q)", out.Error, out.Cause, tc.wantError, tc.wantCause)
				}
			})
		}
	})

	t.Run("missing_required_action_arguments_rejected_before_hub", func(t *testing.T) {
		stub.requests = nil
		stub.handler = func(appwire.SessionOperationRequest) (appwire.SessionOperationResponse, error) {
			t.Fatal("invalid call should not reach hub")
			return appwire.SessionOperationResponse{}, nil
		}
		for _, tc := range []struct {
			name string
			args string
		}{
			{"create_without_job", `{"action":"create","intent":"Creating without job"}`},
			{"update_without_id", `{"action":"update","job":{"cron":"@daily"},"intent":"Updating without id"}`},
			{"update_without_job", `{"action":"update","id":"morning","intent":"Updating without job"}`},
			{"get_without_id", `{"action":"get","intent":"Getting without id"}`},
			{"delete_without_id", `{"action":"delete","intent":"Deleting without id"}`},
			{"run_now_without_id", `{"action":"run_now","intent":"Running without id"}`},
			{"runs_without_id", `{"action":"runs","intent":"Listing runs without id"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := root.reg.ExecuteCall(ctx, root.currentEnv(), llm.ToolCallData{
					ID:        tc.name,
					Name:      "schedule",
					Arguments: json.RawMessage(tc.args),
				})
				if !res.IsError {
					t.Fatalf("%s: expected error result, got %+v", tc.name, res)
				}
				if len(stub.requests) != 0 {
					t.Fatalf("%s: reached hub unexpectedly: %+v", tc.name, stub.requests)
				}
			})
		}
	})
}
