package appwire

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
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

	t.Run("rejects unknown field inside spawn json", func(t *testing.T) {
		t.Parallel()
		var req SessionOperationRequest
		err := json.Unmarshal([]byte(`{"spawn":{"task":"work","clientMutationId":"mut-1","model":"extra"}}`), &req)
		assertInvalidParamsWireError(t, err)
	})
}

func TestSessionOperationResponseSpawnRoundTrip(t *testing.T) {
	t.Parallel()
	resp := SessionOperationResponse{
		Actor: SessionActor{Kind: "peer"},
		Create: &ThreadStartResponse{
			Thread: Thread{
				ID:        "th_1",
				SessionID: "sess_1",
				Source:    "local",
				Evener: EvenerThread{
					Ref:        "local:sess_1",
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

func TestSessionToolsRemotePeerIdentityNotManagerOperation(t *testing.T) {
	var operation SessionOperationRequest
	for _, encoded := range []string{
		`{"identify":{"hubId":"asserted-hub"}}`,
		`{"read":{"ref":"local:worker"},"identify":{"hubId":"asserted-hub"}}`,
	} {
		if err := json.Unmarshal([]byte(encoded), &operation); err == nil {
			t.Fatalf("Manager tool input established peer identity: %s", encoded)
		}
	}
}

func TestSessionOperationPendingAskPageValidation(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{"read":{"ref":"local:root","unexpectedField":true}}`,
		`{"read":{"ref":"local:root","offset":0}}`,
		`{"read":{"ref":"local:root","expectedAskRevision":0}}`,
		`{"read":{"expectedAskRevision":0,"expectedAskBootGeneration":"1"}}`,
		`{"read":{"ref":"local:root","expectedAskRevision":0,"expectedAskBootGeneration":"1","heldSnapshot":{"incarnation":"x","length":1}}}`,
		`{"read":{"ref":"local:root","expectedAskRevision":0,"expectedAskBootGeneration":"1","answerContinuation":{"ancestorTurnId":"a","candidateTurnId":"b"}}}`,
	} {
		var request SessionOperationRequest
		if err := json.Unmarshal([]byte(raw), &request); err == nil {
			t.Errorf("Manager admitted malformed page: %s", raw)
		}
	}
	for _, raw := range []string{
		`{"read":{"ref":"local:root"}}`,
		`{"read":{"ref":"local:root","expectedAskRevision":0,"expectedAskBootGeneration":"1","offset":0,"limit":0}}`,
		`{"read":{"ref":"local:root","expectedAskRevision":0,"expectedAskBootGeneration":"1","offset":-1,"limit":-1}}`,
	} {
		var request SessionOperationRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Errorf("valid Manager read refused: %v", err)
		}
	}
}

func TestSessionToolsClosedOperationUnion(t *testing.T) {
	for _, raw := range []string{
		`{"watchTargets":[]}`,
		`{"watchTargets":["local:a","b"]}`,
		`{"watchTargets":["local:a"],"read":{"ref":"local:a"}}`,
		`{}`,
		`{"discover":{},"read":{"ref":"local:a"}}`,
		`{"fetch":{"ref":"local:a","fetchCursor":"item"},"turns":{"ref":"local:a"}}`,
		`{"fetch":{"ref":"local:a","fetchCursor":"item"},"jobOutput":{"jobId":"job"}}`,
		`{"method":"thread/read"}`,
		`{"discover":{},"caller":"local:forged"}`,
		`{"read":{"ref":"local:a","includeTurns":true}}`,
		`{"read":{"ref":"local:a","subscribe":true}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			var request SessionOperationRequest
			if err := json.Unmarshal([]byte(raw), &request); err == nil {
				t.Fatalf("accepted %s", raw)
			}
		})
	}
	for _, raw := range []string{
		`{"watchTargets":["local:a","remote:b"]}`,
		`{"discover":{"sourceIds":["local"],"limit":5}}`,
		`{"read":{"ref":"local:a"}}`,
		`{"turns":{"ref":"local:a","turnWindow":{"latest":1},"itemTypes":["messages"]}}`,
		`{"fetch":{"ref":"local:a","fetchCursor":"item"}}`,
	} {
		var request SessionOperationRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			t.Fatalf("rejected %s: %v", raw, err)
		}
	}
}

func TestSessionFetchResponseCarriesRangedCanonicalItem(t *testing.T) {
	want := SessionOperationResponse{Fetch: &SessionFetchResponse{
		Position:    ThreadItemPosition{Entry: 7, Item: 2},
		Version:     4,
		TotalLength: 260_000,
		Offset:      180_000,
		Data:        "Y2Fub25pY2Fs",
		FetchCursor: "next-range",
	}}
	encoded, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got SessionOperationResponse
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if got.Fetch == nil || *got.Fetch != *want.Fetch {
		t.Fatalf("fetch response = %+v, want %+v", got.Fetch, want.Fetch)
	}
}

func TestSessionOperationRequestAcceptsOnlyMessagesShapedWindowContentSelection(t *testing.T) {
	yes, no := true, false
	for _, test := range []struct {
		name    string
		content ThreadContentParams
		valid   bool
	}{
		{
			name: "messages only",
			content: ThreadContentParams{
				IncludeThinking: &no, IncludeToolCalls: &no, IncludeToolCallIntents: &no,
				IncludeSystemMessages: &no, IncludeDiagnostics: &no,
			},
			valid: true,
		},
		{
			name: "explicit conversation",
			content: ThreadContentParams{
				IncludeConversation: &yes, IncludeThinking: &no, IncludeToolCalls: &no,
				IncludeToolCallIntents: &no, IncludeSystemMessages: &no, IncludeDiagnostics: &no,
			},
			valid: true,
		},
		{name: "thinking only exclusion", content: ThreadContentParams{IncludeThinking: &no}},
		{
			name: "conversation excluded",
			content: ThreadContentParams{
				IncludeConversation: &no, IncludeThinking: &no, IncludeToolCalls: &no,
				IncludeToolCallIntents: &no, IncludeSystemMessages: &no, IncludeDiagnostics: &no,
			},
		},
		{
			name: "tool calls included",
			content: ThreadContentParams{
				IncludeThinking: &no, IncludeToolCalls: &yes, IncludeToolCallIntents: &no,
				IncludeSystemMessages: &no, IncludeDiagnostics: &no,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := SessionOperationRequest{Turns: &ThreadTurnsListParams{
				ThreadContentParams: test.content,
				Ref:                 "local:session",
				ItemLimit:           10,
				TurnWindow:          &ThreadTurnWindow{Latest: 2},
			}}
			err := request.Validate()
			if (err == nil) != test.valid {
				t.Fatalf("Validate error = %v, valid = %t", err, test.valid)
			}
			if err != nil {
				var wire WireError
				if !errors.As(err, &wire) {
					t.Fatalf("Validate error = %T %v, want typed wire error", err, err)
				}
				data, ok := DecodedErrorData(wire.Data)
				if !ok || data.EvenerErrorInfo != ErrorInvalidParams {
					t.Fatalf("Validate error data = %#v, want invalid params", wire.Data)
				}
				return
			}
			normalized, err := NormalizeSessionOperationRequest(request)
			if err != nil {
				t.Fatal(err)
			}
			if normalized.Turns.ThreadContentParams != (ThreadContentParams{}) || !slices.Equal(normalized.Turns.ItemTypes, []string{"messages"}) {
				t.Fatalf("normalized turns = %+v, want exact messages selector", normalized.Turns)
			}
		})
	}
}

func TestSessionOperationRequestWindowGrammar(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		valid bool
	}{
		{"legacy", `{"turns":{"ref":"local:a"}}`, true},
		{"latest", `{"turns":{"ref":"local:a","turnWindow":{"latest":2}}}`, true},
		{"turn", `{"turns":{"ref":"local:a","turnWindow":{"turn":"turn_m2"}}}`, true},
		{"since", `{"turns":{"ref":"local:a","turnWindow":{"since":"turn_m2","limit":3}}}`, true},
		{"before", `{"turns":{"ref":"local:a","turnWindow":{"before":{"turnId":"turn_m2","limit":3}}}}`, true},
		{"selectors", `{"turns":{"ref":"local:a","turnWindow":{"latest":1},"itemTypes":["messages","reasoning","commandExecution"],"previewBytes":256,"messageBytes":512,"windowBudgetBytes":1024,"itemLimit":40}}`, true},
		{"empty_window", `{"turns":{"ref":"local:a","turnWindow":{}}}`, false},
		{"zero_latest", `{"turns":{"ref":"local:a","turnWindow":{"latest":0}}}`, false},
		{"mixed_window", `{"turns":{"ref":"local:a","turnWindow":{"latest":1,"turn":"turn_m2"}}}`, false},
		{"since_without_limit", `{"turns":{"ref":"local:a","turnWindow":{"since":"turn_m2"}}}`, false},
		{"before_without_turn", `{"turns":{"ref":"local:a","turnWindow":{"before":{"limit":3}}}}`, false},
		{"before_without_limit", `{"turns":{"ref":"local:a","turnWindow":{"before":{"turnId":"turn_m2"}}}}`, false},
		{"types_without_window", `{"turns":{"ref":"local:a","itemTypes":["messages"]}}`, false},
		{"bounds_without_window", `{"turns":{"ref":"local:a","previewBytes":256}}`, false},
		{"negative_bound", `{"turns":{"ref":"local:a","turnWindow":{"latest":1},"messageBytes":-1}}`, false},
		{"item_limit_over_max", `{"turns":{"ref":"local:a","turnWindow":{"latest":1},"itemLimit":41}}`, false},
		{"unknown_item_type", `{"turns":{"ref":"local:a","turnWindow":{"latest":1},"itemTypes":["unknown"]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var request SessionOperationRequest
			err := json.Unmarshal([]byte(tc.raw), &request)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, want %v: %v", err == nil, tc.valid, err)
			}
		})
	}
}
