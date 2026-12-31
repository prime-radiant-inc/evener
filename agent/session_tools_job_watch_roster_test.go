package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestHubRosterWatchSchema(t *testing.T) {
	t.Parallel()
	_, wire := managerProviderSchemas(t)
	encoded, err := json.Marshal(wire["job_watch"])
	if err != nil {
		t.Fatal(err)
	}
	schema, err := jsonschema.CompileString("https://manager.test/roster-job-watch.json", string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		hub   map[string]any
		valid bool
	}{
		{"scope", map[string]any{"scope": "top_level"}, true},
		{"scope and ref", map[string]any{"scope": "top_level", "ref": "local:worker"}, false},
		{"scope and completion", map[string]any{"scope": "top_level", "completion": true}, false},
		{"scope and events", map[string]any{"scope": "top_level", "events": []any{"status"}}, false},
		{"scope and empty events", map[string]any{"scope": "top_level", "events": []any{}}, false},
		{"scope and false completion", map[string]any{"scope": "top_level", "completion": false}, false},
		{"unknown scope", map[string]any{"scope": "all"}, false},
		{"target", map[string]any{"ref": "local:worker", "events": []any{"status"}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := map[string]any{"operation": "create", "hub": tc.hub, "intent": "checking roster"}
			if err := schema.Validate(args); (err == nil) != tc.valid {
				t.Errorf("valid=%v want=%v: %v", err == nil, tc.valid, err)
			}
		})
	}
}

func TestHubRosterWatchRuntimeSelectors(t *testing.T) {
	t.Parallel()
	for _, selectors := range []map[string]any{
		{"scope": "top_level", "events": []any{}},
		{"scope": "top_level", "completion": false},
		{"scope": "top_level", "ref": ""},
	} {
		_, err := (&Session{}).configureHubWatchRuntime(context.Background(), map[string]any{"operation": "create", "hub": selectors})
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("runtime scope selectors=%+v: got %v, want typed invalid params", selectors, err)
		}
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
			prepared := prepareNamedCall(call, registered)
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
	preparedManager := prepareNamedCall(managerCall, composed)
	if preparedManager.PrevalErr != "" {
		t.Fatalf("Manager roster preparation failed: %+v", preparedManager)
	}
}
