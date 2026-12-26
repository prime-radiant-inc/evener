package appwire

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestSessionOperationRequestScheduleValidation(t *testing.T) {
	t.Parallel()

	t.Run("accepts only schedule with each valid action", func(t *testing.T) {
		t.Parallel()
		actions := []string{
			ScheduleActionList,
			ScheduleActionGet,
			ScheduleActionCreate,
			ScheduleActionUpdate,
			ScheduleActionDelete,
			ScheduleActionRunNow,
			ScheduleActionRuns,
		}
		for _, action := range actions {
			t.Run(action, func(t *testing.T) {
				req := SessionOperationRequest{
					Schedule: &ScheduleRequest{Action: action},
				}
				if err := req.Validate(); err != nil {
					t.Fatalf("Validate(%q) failed: %v", action, err)
				}

				raw, err := json.Marshal(req)
				if err != nil {
					t.Fatalf("Marshal(%q): %v", action, err)
				}
				var decoded SessionOperationRequest
				if err := json.Unmarshal(raw, &decoded); err != nil {
					t.Fatalf("Unmarshal(%s): %v", raw, err)
				}
				if decoded.Schedule == nil || decoded.Schedule.Action != action {
					t.Fatalf("decoded schedule = %+v, want action %q", decoded.Schedule, action)
				}
			})
		}
	})

	t.Run("rejects missing or unknown schedule action", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			action string
		}{
			{name: "empty", action: ""},
			{name: "unknown", action: "pause"},
			{name: "set_enabled_not_tool_action", action: "set_enabled"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := SessionOperationRequest{
					Schedule: &ScheduleRequest{Action: tc.action},
				}
				err := req.Validate()
				assertInvalidParamsWireError(t, err)
			})
		}
	})

	t.Run("rejects schedule combined with any other arm", func(t *testing.T) {
		t.Parallel()
		sched := &ScheduleRequest{Action: ScheduleActionList}
		cases := []struct {
			name string
			req  SessionOperationRequest
		}{
			{name: "discover", req: SessionOperationRequest{Schedule: sched, Discover: &ThreadListParams{}}},
			{name: "read", req: SessionOperationRequest{Schedule: sched, Read: &ThreadReadParams{Ref: "local:a"}}},
			{name: "turns", req: SessionOperationRequest{Schedule: sched, Turns: &ThreadTurnsListParams{Ref: "local:a"}}},
			{name: "fetch", req: SessionOperationRequest{Schedule: sched, Fetch: &SessionFetchRequest{Ref: "local:a", FetchCursor: "c"}}},
			{name: "activity", req: SessionOperationRequest{Schedule: sched, Activity: &SessionActivityRequest{Ref: "local:a", Resource: SessionActivityResourceSummary}}},
			{name: "tasks", req: SessionOperationRequest{Schedule: sched, Tasks: &SessionTasksRequest{Ref: "local:a"}}},
			{name: "job", req: SessionOperationRequest{Schedule: sched, Job: &JobsGetParams{Ref: "local:a", JobID: "job_1"}}},
			{name: "jobOutput", req: SessionOperationRequest{Schedule: sched, JobOutput: &JobsOutputParams{Ref: "local:a", JobID: "job_1"}}},
			{name: "models", req: SessionOperationRequest{Schedule: sched, Models: &ModelListParams{}}},
			{name: "create", req: SessionOperationRequest{Schedule: sched, Create: &ThreadStartParams{}}},
			{name: "start", req: SessionOperationRequest{Schedule: sched, Start: &TurnStartParams{}}},
			{name: "queue", req: SessionOperationRequest{Schedule: sched, Queue: &TurnQueueParams{}}},
			{name: "steer", req: SessionOperationRequest{Schedule: sched, Steer: &TurnSteerParams{}}},
			{name: "control", req: SessionOperationRequest{Schedule: sched, Control: &SessionControlRequest{Action: "rename", Rename: &ThreadNameSetParams{}}}},
			{name: "stop", req: SessionOperationRequest{Schedule: sched, Stop: &SessionStopRequest{Mode: "interrupt", Interrupt: &TurnInterruptParams{}}}},
			{name: "spawn", req: SessionOperationRequest{Schedule: sched, Spawn: &SessionSpawnRequest{Task: "work", ClientMutationID: "mut-1"}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.req.Validate()
				assertInvalidParamsWireError(t, err)
			})
		}
	})

	t.Run("rejects unknown field inside schedule json", func(t *testing.T) {
		t.Parallel()
		var req SessionOperationRequest
		err := json.Unmarshal([]byte(`{"schedule":{"action":"list","extra":true}}`), &req)
		assertInvalidParamsWireError(t, err)
	})
}

func TestSessionOperationRequestSpawnValidation(t *testing.T) {
	t.Parallel()

	t.Run("round trips task and mutation id", func(t *testing.T) {
		t.Parallel()
		req := SessionOperationRequest{
			Spawn: &SessionSpawnRequest{
				Task:             "Investigate the flaky test and report the root cause.",
				ClientMutationID: "mut-spawn-1",
			},
		}
		if err := req.Validate(); err != nil {
			t.Fatalf("Validate() failed: %v", err)
		}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("Marshal(): %v", err)
		}
		var decoded SessionOperationRequest
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("Unmarshal(%s): %v", raw, err)
		}
		if !reflect.DeepEqual(decoded, req) {
			t.Fatalf("decoded = %+v, want %+v", decoded, req)
		}
	})

	t.Run("rejects missing or invalid fields", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			req  SessionOperationRequest
		}{
			{name: "missing task", req: SessionOperationRequest{Spawn: &SessionSpawnRequest{ClientMutationID: "mut-1"}}},
			{name: "blank task", req: SessionOperationRequest{Spawn: &SessionSpawnRequest{Task: " \n\t", ClientMutationID: "mut-1"}}},
			{name: "missing mutation id", req: SessionOperationRequest{Spawn: &SessionSpawnRequest{Task: "work"}}},
			{name: "invalid mutation id", req: SessionOperationRequest{Spawn: &SessionSpawnRequest{Task: "work", ClientMutationID: "mut\nid"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assertInvalidParamsWireError(t, tc.req.Validate())
			})
		}
	})

	t.Run("rejects spawn combined with any other arm", func(t *testing.T) {
		t.Parallel()
		spawn := &SessionSpawnRequest{Task: "work", ClientMutationID: "mut-1"}
		cases := []struct {
			name string
			req  SessionOperationRequest
		}{
			{name: "discover", req: SessionOperationRequest{Spawn: spawn, Discover: &ThreadListParams{}}},
			{name: "read", req: SessionOperationRequest{Spawn: spawn, Read: &ThreadReadParams{Ref: "local:a"}}},
			{name: "turns", req: SessionOperationRequest{Spawn: spawn, Turns: &ThreadTurnsListParams{Ref: "local:a"}}},
			{name: "fetch", req: SessionOperationRequest{Spawn: spawn, Fetch: &SessionFetchRequest{Ref: "local:a", FetchCursor: "c"}}},
			{name: "activity", req: SessionOperationRequest{Spawn: spawn, Activity: &SessionActivityRequest{Ref: "local:a", Resource: SessionActivityResourceSummary}}},
			{name: "tasks", req: SessionOperationRequest{Spawn: spawn, Tasks: &SessionTasksRequest{Ref: "local:a"}}},
			{name: "job", req: SessionOperationRequest{Spawn: spawn, Job: &JobsGetParams{Ref: "local:a", JobID: "job_1"}}},
			{name: "jobOutput", req: SessionOperationRequest{Spawn: spawn, JobOutput: &JobsOutputParams{Ref: "local:a", JobID: "job_1"}}},
			{name: "models", req: SessionOperationRequest{Spawn: spawn, Models: &ModelListParams{}}},
			{name: "create", req: SessionOperationRequest{Spawn: spawn, Create: &ThreadStartParams{}}},
			{name: "start", req: SessionOperationRequest{Spawn: spawn, Start: &TurnStartParams{}}},
			{name: "queue", req: SessionOperationRequest{Spawn: spawn, Queue: &TurnQueueParams{}}},
			{name: "steer", req: SessionOperationRequest{Spawn: spawn, Steer: &TurnSteerParams{}}},
			{name: "control", req: SessionOperationRequest{Spawn: spawn, Control: &SessionControlRequest{Action: "rename", Rename: &ThreadNameSetParams{}}}},
			{name: "stop", req: SessionOperationRequest{Spawn: spawn, Stop: &SessionStopRequest{Mode: "interrupt", Interrupt: &TurnInterruptParams{}}}},
			{name: "schedule", req: SessionOperationRequest{Spawn: spawn, Schedule: &ScheduleRequest{Action: ScheduleActionList}}},
			{name: "peers", req: SessionOperationRequest{Spawn: spawn, Peers: &SessionPeersRequest{}}},
			{name: "message", req: SessionOperationRequest{Spawn: spawn, Message: &SessionMessageRequest{}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				assertInvalidParamsWireError(t, tc.req.Validate())
			})
		}
	})

	t.Run("rejects unknown field inside spawn json", func(t *testing.T) {
		t.Parallel()
		var req SessionOperationRequest
		err := json.Unmarshal([]byte(`{"spawn":{"task":"work","clientMutationId":"mut-1","model":"extra"}}`), &req)
		assertInvalidParamsWireError(t, err)
	})

	t.Run("rejects unknown top-level arm with spawn", func(t *testing.T) {
		t.Parallel()
		var req SessionOperationRequest
		err := json.Unmarshal([]byte(`{"spawn":{"task":"work","clientMutationId":"mut-1"},"control":{}}`), &req)
		assertInvalidParamsWireError(t, err)
	})
}

func TestSessionOperationResponseSpawnRoundTrip(t *testing.T) {
	t.Parallel()
	resp := SessionOperationResponse{
		Actor: SessionActor{Kind: "agent"},
		Create: &ThreadStartResponse{
			Thread: Thread{
				ID:        "th_1",
				SessionID: "sess_1",
				Source:    "local",
				Evener: EvenerThread{
					Ref:        "session:local:sess_1",
					InstanceID: "inst_1",
				},
			},
			Turn:             Turn{ID: "turn_1"},
			ClientMutationID: "mut-spawn-1",
			Disposition:      MutationDispositionApplied,
		},
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("Marshal(): %v", err)
	}
	var decoded SessionOperationResponse
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal(%s): %v", raw, err)
	}
	if !reflect.DeepEqual(decoded, resp) {
		t.Fatalf("decoded = %+v, want %+v", decoded, resp)
	}
}

func TestSessionOperationResponseScheduleRoundTrip(t *testing.T) {
	t.Parallel()

	enabledFalse := false
	keepRuns := 10
	req := SessionOperationRequest{
		Schedule: &ScheduleRequest{
			Action: ScheduleActionCreate,
			Job: &ScheduleJobInput{
				Name:     "Morning review",
				Cron:     "30 8 * * MON-FRI",
				Timezone: "America/Los_Angeles",
				Session:  "sticky",
				Model:    "anthropic/claude-sonnet-4.5",
				Effort:   "high",
				CWD:      "/work/repo",
				Prompt:   "Review open pull requests.",
				Sandbox:  "read-only",
				Grace:    "6h",
				MaxRun:   "45m",
				KeepRuns: &keepRuns,
				Enabled:  &enabledFalse,
			},
		},
	}
	encodedReq, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var decodedReq SessionOperationRequest
	if err := json.Unmarshal(encodedReq, &decodedReq); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	if !reflect.DeepEqual(decodedReq, req) {
		t.Fatalf("request round-trip = %+v, want %+v", decodedReq, req)
	}

	// Omitted pointer fields stay absent on the wire.
	minimalReq := SessionOperationRequest{
		Schedule: &ScheduleRequest{
			Action: ScheduleActionCreate,
			Job:    &ScheduleJobInput{Cron: "@daily", Timezone: "UTC", Prompt: "Check status."},
		},
	}
	minimalBytes, err := json.Marshal(minimalReq)
	if err != nil {
		t.Fatalf("marshal minimal request: %v", err)
	}
	if strings.Contains(string(minimalBytes), `"enabled"`) || strings.Contains(string(minimalBytes), `"keepRuns"`) {
		t.Fatalf("omitted pointer fields serialized: %s", minimalBytes)
	}

	run := ScheduleRun{
		RunID:      "run_5q2n7c",
		Slot:       "2026-12-07T16:30:00Z",
		Manual:     true,
		Status:     "succeeded",
		Reason:     "",
		SessionID:  "01J8Z4K7Q2",
		InstanceID: "01J8Z4K7Q2-i3",
		Ref:        "local:01J8Z4K7Q2",
		TurnID:     "01J8Z4K7Q2-t9",
		StartedAt:  "2026-12-07T16:30:01Z",
		EndedAt:    "2026-12-07T16:31:12Z",
	}
	view := ScheduleJobView{
		ID:              "sch_morning",
		Name:            "Morning review",
		Enabled:         false,
		Cron:            "30 8 * * MON-FRI",
		Timezone:        "America/Los_Angeles",
		Session:         "sticky",
		Model:           "anthropic/claude-sonnet-4.5",
		Effort:          "high",
		CWD:             "/work/repo",
		Prompt:          "Review open pull requests.",
		Sandbox:         "read-only",
		Grace:           "6h",
		MaxRun:          "45m",
		KeepRuns:        20,
		CreatedBy:       "model:local:manager",
		CreatedAt:       "2026-12-07T16:04:00Z",
		NextOccurrences: []string{"2026-12-08T16:30:00Z", "2026-12-09T16:30:00Z", "2026-12-10T16:30:00Z"},
		TargetSession:   "local:01J8Z4K7Q2",
		FailStreak:      2,
		PausedBy:        "fail_streak",
		LastRun:         &run,
	}

	resp := SessionOperationResponse{
		Actor: SessionActor{Kind: "manager", ManagerRef: "local:manager"},
		Schedule: &ScheduleResponse{
			Action: ScheduleActionCreate,
			Job:    &view,
		},
	}
	encodedResp, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	if !strings.Contains(string(encodedResp), `"enabled":false`) {
		t.Fatalf("enabled=false must serialize explicitly: %s", encodedResp)
	}
	var decodedResp SessionOperationResponse
	if err := json.Unmarshal(encodedResp, &decodedResp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !reflect.DeepEqual(decodedResp, resp) {
		t.Fatalf("response round-trip = %+v, want %+v", decodedResp, resp)
	}
}

func assertInvalidParamsWireError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var wireErr WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %T (%v), want WireError", err, err)
	}
	if wireErr.Code != CodeInvalidParams {
		t.Fatalf("wire error code = %d, want %d", wireErr.Code, CodeInvalidParams)
	}
}
