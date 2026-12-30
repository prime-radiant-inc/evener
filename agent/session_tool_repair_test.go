package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/llm"
)

// regTool builds a RegisteredTool with a no-op executor so registration succeeds.
func regTool(def llm.ToolDefinition) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: def,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}
}

func TestExecTool_DelegateRejectsUnsupportedWaitWithoutStarting(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.stateDir = t.TempDir()

	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "max_wait_ms", args: `{"prompt":"must not start","max_wait_ms":1000}`},
		{name: "block", args: `{"prompt":"must not start","block":true}`},
		{name: "block_timeout_ms", args: `{"prompt":"must not start","block_timeout_ms":1000}`},
		{name: "background", args: `{"prompt":"must not start","background":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(s.delegateController.Snapshot().rows)
			res := s.execTool(context.Background(), llm.ToolCallData{
				ID:        "delegate-unsupported-" + tc.name,
				Name:      "delegate",
				Arguments: json.RawMessage(tc.args),
			}, "")
			if !res.IsError {
				t.Fatalf("delegate with unsupported %s succeeded: %s", tc.name, res.FullOutput)
			}
			if !strings.Contains(res.FullOutput, tc.name) {
				t.Fatalf("delegate error omitted unsupported parameter %s: %s", tc.name, res.FullOutput)
			}
			if got := len(s.delegateController.Snapshot().rows); got != before {
				t.Fatalf("invalid delegate call started %d delegate(s), want none", got-before)
			}
		})
	}
}

func TestPrepareToolCall_OrdinaryRosterWatch(t *testing.T) {
	t.Parallel()
	ordinary := newTestSession(t)
	registered := ordinary.reg.Get("job_watch")
	if registered == nil {
		t.Fatal("ordinary session has no job_watch registration")
	}
	for _, tc := range []struct {
		name string
		args string
	}{
		{"scope selector", `{"operation":"create","hub":{"scope":"top_level"}}`},
		{"nested source retry", `{"operation":"create","hub":{"scope":"top_level","source":"roster"}}`},
		{"any hub selector", `{"operation":"create","hub":{"ref":"local:worker"}}`},
		{"null hub selector", `{"operation":"create","source":"self","events":["communicate"],"hub":null}`},
		{"valid source trigger plus hub", `{"operation":"create","source":"self","events":["communicate"],"hub":{"scope":"top_level"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := llm.ToolCallData{ID: "roster-" + tc.name, Name: "job_watch", Arguments: json.RawMessage(tc.args)}
			prepared := toolexec.PrepareToolCall(call, registered, []string{"job_watch"}, "job_watch", "communicate", "")
			if prepared.PrevalErr == "" {
				t.Fatalf("hub selector %s was accepted", tc.args)
			}
			if len(prepared.Changes) != 0 {
				t.Fatalf("hub rejection ran argument repair: %+v", prepared.Changes)
			}
			res := ordinary.execTool(context.Background(), call, "")
			if !res.IsError || !res.PrevalOnly {
				t.Fatalf("hub rejection = %+v, want pre-dispatch error", res)
			}
			if got := ordinary.jobManager.watchCount(); got != 0 {
				t.Fatalf("rejected hub watch installed %d watch(es)", got)
			}
		})
	}

	missing := ordinary.reg.ExecuteCall(context.Background(), ordinary.env, llm.ToolCallData{
		ID: "missing-source", Name: "job_watch", Arguments: json.RawMessage(`{"operation":"create"}`),
	})
	if !missing.IsError {
		t.Fatalf("ordinary missing source = %+v, want error", missing)
	}
	if got := ordinary.jobManager.watchCount(); got != 0 {
		t.Fatalf("ordinary missing source installed %d watch(es)", got)
	}

	manager := newSession(t, withConfig(SessionConfig{Manager: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}))
	composed := manager.reg.Get("job_watch")
	if composed == nil {
		t.Fatal("Manager session has no job_watch registration")
	}
	managerCall := llm.ToolCallData{
		ID: "manager-roster", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","hub":{"scope":"top_level"},"intent":"checking roster"}`),
	}
	preparedManager := toolexec.PrepareToolCall(managerCall, composed, []string{"job_watch"}, "job_watch", "communicate", "")
	if preparedManager.PrevalErr != "" {
		t.Fatalf("Manager roster preparation failed: %+v", preparedManager)
	}
}
