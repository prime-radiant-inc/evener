package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestJobWatchToolConfiguresWatch(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	shellRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	if shellOut.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"(?i)ready"}`, shellOut.JobID)),
	})
	if res.IsError {
		t.Fatalf("job_watch returned error: %s", res.Output)
	}
	watchJSON := string(toolResultJSON(res))
	if !strings.Contains(watchJSON, `"watching":true`) {
		t.Fatalf("job_watch state = %s, want watching true", watchJSON)
	}
	// The contract's install example shows replaced_existing explicitly false,
	// not omitted (docs/internals/job-control.md § job_watch result).
	if !strings.Contains(watchJSON, `"replaced_existing":false`) {
		t.Fatalf("job_watch state = %s, want explicit replaced_existing:false", watchJSON)
	}
	if s.jobManager.watchCount() != 1 {
		t.Fatalf("watch count = %d, want 1", s.jobManager.watchCount())
	}
}

func TestJobWatchToolTreatsNullOptionalIntegersAsOmitted(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	rec, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, rec.JobID) })

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:   "watch",
		Name: "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(
			`{"operation":"create","source":%q,"output_match":"ready","progress_interval_ms":null,"every":null}`,
			rec.JobID,
		)),
	})
	if res.IsError {
		t.Fatalf("job_watch returned error for null optional integers: %s", res.Output)
	}

	var out jobWatchToolResult
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal job_watch output: %v (output: %s)", err, res.Output)
	}
	if !out.Watching || out.ProgressIntervalMS != 0 {
		t.Fatalf("job_watch output = %+v, want null integers omitted", out)
	}
}

func TestWatchArgsFromToolArgsUsesSource(t *testing.T) {
	t.Parallel()
	got, err := watchArgsFromToolArgs(map[string]any{
		"operation": "create",
		"source":    "parent",
	})
	if err != nil {
		t.Fatalf("watchArgsFromToolArgs returned error: %v", err)
	}
	if got.Source != "parent" {
		t.Fatalf("Source = %q, want parent", got.Source)
	}
	if got.Target != "" {
		t.Fatalf("legacy Target = %q, want empty model-facing parse", got.Target)
	}
}

func TestWatchArgsFromToolArgsRejectsLegacyTargetAndSend(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"target": {
			"operation": "create",
			"target":    "caller",
		},
		"send": {
			"operation": "create",
			"source":    "parent",
			"send":      map[string]any{"to": "dlg_old"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := watchArgsFromToolArgs(args)
			if err == nil {
				t.Fatal("watchArgsFromToolArgs succeeded, want invalid_request")
			}
			if !strings.Contains(err.Error(), "invalid_request") {
				t.Fatalf("error = %v, want invalid_request", err)
			}
		})
	}
}

func TestJobWatchCreateReturnsIDAndClearUsesIDOnly(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	shellRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	if shellOut.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})

	createRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"ready"}`, shellOut.JobID)),
	})
	if createRes.IsError {
		t.Fatalf("job_watch create returned error: %s", createRes.Output)
	}
	var created struct {
		WatchID  string `json:"watch_id"`
		Watching bool   `json:"watching"`
	}
	if err := json.Unmarshal(toolResultJSON(createRes), &created); err != nil {
		t.Fatalf("unmarshal create watch output: %v (output: %s)", err, createRes.Output)
	}
	if !strings.HasPrefix(created.WatchID, "watch_") {
		t.Fatalf("watch_id = %q, want watch_ prefix", created.WatchID)
	}
	if !created.Watching {
		t.Fatalf("create result = %+v, want watching=true", created)
	}

	clearRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "clear",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"clear","watch_id":%q}`, created.WatchID)),
	})
	if clearRes.IsError {
		t.Fatalf("job_watch clear returned error: %s", clearRes.Output)
	}
	var cleared struct {
		WatchID  string `json:"watch_id"`
		Watching bool   `json:"watching"`
	}
	if err := json.Unmarshal(toolResultJSON(clearRes), &cleared); err != nil {
		t.Fatalf("unmarshal clear watch output: %v (output: %s)", err, clearRes.Output)
	}
	if cleared.WatchID != created.WatchID {
		t.Fatalf("cleared watch_id = %q, want %q", cleared.WatchID, created.WatchID)
	}
	if cleared.Watching {
		t.Fatalf("clear result = %+v, want watching=false", cleared)
	}
	watches, err := s.jobManager.store.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if w := watches[created.WatchID]; w == nil || w.Active || w.EndReason != "cleared" {
		t.Fatalf("durable watch %s = %+v, want inactive cleared", created.WatchID, w)
	}

	staleClearRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "clear-again",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"clear","watch_id":%q}`, created.WatchID)),
	})
	if staleClearRes.IsError {
		t.Fatalf("stale job_watch clear returned error: %s", staleClearRes.Output)
	}
	if !strings.Contains(staleClearRes.Output, created.WatchID) || strings.Contains(staleClearRes.Output, "watch on  cleared") {
		t.Fatalf("stale clear output = %q, want watch_id and no empty target footer", staleClearRes.Output)
	}
}

// TestWatchArgsFromToolArgsRejectsTriggerFieldsOnNonCreateOperations covers the
// one-trigger-mode-per-create contract from the other side: trigger fields
// (output_match, events, event_filter, every, progress_interval_ms) select what a
// NEW watch fires on, so supplying them with list/inspect/clear is a misuse the
// parse used to swallow — those operations take only watch_id, and the trigger
// fields silently did nothing.
func TestWatchArgsFromToolArgsRejectsTriggerFieldsOnNonCreateOperations(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"list with events": {
			"operation": "list",
			"events":    []any{"communicate"},
		},
		"list with output_match": {
			"operation":    "list",
			"output_match": "ready",
		},
		"list with progress_interval_ms": {
			"operation":            "list",
			"progress_interval_ms": 5000,
		},
		"list with every": {
			"operation": "list",
			"every":     2,
		},
		"inspect with events": {
			"operation": "inspect",
			"watch_id":  "watch_x",
			"events":    []any{"communicate"},
		},
		"clear with event_filter": {
			"operation":    "clear",
			"watch_id":     "watch_x",
			"event_filter": map[string]any{"tool_name": "read_file"},
		},
		"clear with output_match": {
			"operation":    "clear",
			"watch_id":     "watch_x",
			"output_match": "ready",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := watchArgsFromToolArgs(args)
			if err == nil {
				t.Fatal("watchArgsFromToolArgs succeeded, want invalid_request")
			}
			if !strings.Contains(err.Error(), "invalid_request") {
				t.Fatalf("error = %v, want invalid_request", err)
			}
			for _, field := range []string{"events", "output_match", "progress_interval_ms", "every", "event_filter"} {
				if _, ok := args[field]; ok {
					if !strings.Contains(err.Error(), field) {
						t.Fatalf("error = %v, want it to name the supplied trigger field %q", err, field)
					}
				}
			}
			if !strings.Contains(err.Error(), "operation=\"create\"") {
				t.Fatalf("error = %v, want it to name operation=\"create\" as the valid alternative", err)
			}
		})
	}
}

// TestWatchArgsFromToolArgsTreatsNullTriggerFieldsAsOmitted pins the nullable-
// trigger-field contract (roborev review on PR #736): progress_interval_ms and
// every are schema-typed ["integer","null"], and tool.IntArg decodes null as
// omitted everywhere else — a non-create call serializing optional fields as
// null is not arming a trigger and must not be rejected.
func TestWatchArgsFromToolArgsTreatsNullTriggerFieldsAsOmitted(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"list with null progress_interval_ms": {
			"operation":            "list",
			"progress_interval_ms": nil,
		},
		"list with null every": {
			"operation": "list",
			"every":     nil,
		},
		"inspect with both null": {
			"operation":            "inspect",
			"watch_id":             "watch_x",
			"progress_interval_ms": nil,
			"every":                nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a, err := watchArgsFromToolArgs(args)
			if err != nil {
				t.Fatalf("watchArgsFromToolArgs rejected null trigger field: %v", err)
			}
			if a.ProgressIntervalMS != 0 || a.Every != 0 {
				t.Fatalf("null trigger field decoded nonzero: %+v", a)
			}
		})
	}
}

// TestWatchArgsFromToolArgsNormalizesNeutralTriggerShapes covers provider calls
// that materialize optional create-only fields on every operation. Neutral
// values do not arm a trigger and so must parse like absent fields; non-create
// operations still reject a meaningful trigger below.
func TestWatchArgsFromToolArgsNormalizesNeutralTriggerShapes(t *testing.T) {
	t.Parallel()
	operations := []struct {
		name string
		args map[string]any
	}{
		{"create", map[string]any{"operation": "create", "source": "parent"}},
		{"list", map[string]any{"operation": "list"}},
		{"inspect", map[string]any{"operation": "inspect", "watch_id": "watch_x"}},
		{"clear", map[string]any{"operation": "clear", "watch_id": "watch_x"}},
	}
	neutralValues := []struct {
		name  string
		field string
		value any
	}{
		{"null output_match", "output_match", nil},
		{"empty output_match", "output_match", ""},
		{"null events", "events", nil},
		{"empty events", "events", []any{}},
		{"null event_filter", "event_filter", nil},
		{"empty event_filter", "event_filter", map[string]any{}},
		{"null progress_interval_ms", "progress_interval_ms", nil},
		{"zero progress_interval_ms", "progress_interval_ms", 0},
		{"null every", "every", nil},
		{"zero every", "every", 0},
		{"default every", "every", 1},
	}
	for _, operation := range operations {
		for _, neutral := range neutralValues {
			t.Run(operation.name+"/"+neutral.name, func(t *testing.T) {
				t.Parallel()
				args := maps.Clone(operation.args)
				args[neutral.field] = neutral.value
				if _, err := watchArgsFromToolArgs(args); err != nil {
					t.Fatalf("watchArgsFromToolArgs(%#v): %v", args, err)
				}
			})
		}
	}
}

func TestJobWatchToolAcceptsMaterializedNeutralTriggerFields(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	exec := func(id, arguments string) tooldefs.ExecResult {
		t.Helper()
		return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        id,
			Name:      "job_watch",
			Arguments: json.RawMessage(arguments),
		})
	}

	created := exec("create", `{"operation":"create","source":"self","events":["assistant.tool"],"output_match":null,"event_filter":null,"progress_interval_ms":0,"every":1}`)
	if created.IsError {
		t.Fatalf("job_watch create with null optional trigger fields: %s", created.Output)
	}
	var createOut struct {
		WatchID string `json:"watch_id"`
	}
	if err := json.Unmarshal(toolResultJSON(created), &createOut); err != nil {
		t.Fatalf("unmarshal create result: %v (output: %s)", err, created.Output)
	}
	if createOut.WatchID == "" {
		t.Fatalf("create result = %s, want watch_id", created.Output)
	}

	for _, tc := range []struct {
		name string
		args string
	}{
		{"list", `{"operation":"list","output_match":"","events":[],"event_filter":{},"progress_interval_ms":0,"every":1}`},
		{"inspect", fmt.Sprintf(`{"operation":"inspect","watch_id":%q,"output_match":null,"events":null,"event_filter":null,"progress_interval_ms":0,"every":1}`, createOut.WatchID)},
		{"clear", fmt.Sprintf(`{"operation":"clear","watch_id":%q,"output_match":"","events":[],"event_filter":{},"progress_interval_ms":0,"every":1}`, createOut.WatchID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if res := exec(tc.name, tc.args); res.IsError {
				t.Fatalf("job_watch %s with neutral trigger fields: %s", tc.name, res.Output)
			}
		})
	}
}

func TestWatchArgsFromToolArgsRejectsMeaningfulNonCreateFieldsWithRepairShape(t *testing.T) {
	t.Parallel()
	for _, operation := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"list", map[string]any{"operation": "list"}, `{"operation":"list"}`},
		{"inspect", map[string]any{"operation": "inspect", "watch_id": "watch_x"}, `{"operation":"inspect","watch_id":"watch_x"}`},
		{"clear", map[string]any{"operation": "clear", "watch_id": "watch_x"}, `{"operation":"clear","watch_id":"watch_x"}`},
	} {
		t.Run(operation.name, func(t *testing.T) {
			t.Parallel()
			args := maps.Clone(operation.args)
			args["output_match"] = "ready"
			args["progress_interval_ms"] = 5000
			args["events"] = []any{"communicate"}
			args["every"] = 2
			args["event_filter"] = map[string]any{"tool_name": "read_file"}
			_, err := watchArgsFromToolArgs(args)
			if err == nil {
				t.Fatal("watchArgsFromToolArgs succeeded, want invalid_request")
			}
			for _, want := range []string{
				`output_match="ready"`,
				"progress_interval_ms=5000",
				`events=["communicate"]`,
				"every=2",
				`event_filter={"tool_name":"read_file"}`,
				operation.want,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
		})
	}
}

func TestWatchArgsFromToolArgsRequiresWatchIDWithActionableShape(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"inspect", "clear"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			_, err := watchArgsFromToolArgs(map[string]any{"operation": operation})
			if err == nil || !strings.Contains(err.Error(), `"watch_id"`) {
				t.Fatalf("error = %v, want a repair shape that includes watch_id", err)
			}
		})
	}
}

func TestWatchArgsFromToolArgsCombinesMissingWatchIDAndMeaningfulTriggerDiagnostics(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"inspect", "clear"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			_, err := watchArgsFromToolArgs(map[string]any{
				"operation":            operation,
				"output_match":         "ready",
				"progress_interval_ms": 5000,
				"events":               []any{"communicate"},
				"every":                2,
				"event_filter":         map[string]any{"tool_name": "read_file"},
			})
			if err == nil {
				t.Fatal("watchArgsFromToolArgs succeeded, want invalid_request")
			}
			repair := fmt.Sprintf(`{"operation":%q,"watch_id":"watch_..."}`, operation)
			for _, want := range []string{
				"watch_id is required",
				`output_match="ready"`,
				"progress_interval_ms=5000",
				`events=["communicate"]`,
				"every=2",
				`event_filter={"tool_name":"read_file"}`,
				repair,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want %q", err, want)
				}
			}
			if !strings.HasSuffix(err.Error(), repair) {
				t.Fatalf("error = %q, want it to end with repair %q", err, repair)
			}
		})
	}
}

// TestWatchArgsFromToolArgsAcceptsTriggerFieldsOnCreate pins the flip side of the
// rejection above: every trigger field stays valid on create, so the new guard
// cannot start rejecting legitimate installs.
func TestWatchArgsFromToolArgsAcceptsTriggerFieldsOnCreate(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]map[string]any{
		"events": {
			"operation": "create",
			"source":    "self",
			"events":    []any{"communicate"},
		},
		"output_match": {
			"operation":    "create",
			"source":       "job_x",
			"output_match": "ready",
		},
		"progress_interval_ms": {
			"operation":            "create",
			"source":               "job_x",
			"progress_interval_ms": 5000,
		},
		"every": {
			"operation": "create",
			"source":    "self",
			"events":    []any{"communicate"},
			"every":     2,
		},
		"event_filter": {
			"operation":    "create",
			"source":       "self",
			"events":       []any{"assistant.tool"},
			"event_filter": map[string]any{"tool_name": "read_file"},
		},
		"none (watch-all)": {
			"operation": "create",
			"source":    "parent",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := watchArgsFromToolArgs(args); err != nil {
				t.Fatalf("watchArgsFromToolArgs returned error: %v", err)
			}
		})
	}
}

// TestJobWatchValidationNamesRuleAndFixForBareEventModifiers covers the two
// "modifier without events" errors the model actually hits: `every` with no
// events names the supplied field, the rule (events must name exactly one
// concrete kind), and the fix; `event_filter` with no events does the same with
// the concrete assistant.tool shape.
func TestJobWatchValidationNamesRuleAndFixForBareEventModifiers(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	for _, tc := range []struct {
		name string
		args string
		want []string
	}{
		{
			name: "every without events",
			args: `{"operation":"create","source":"self","every":3}`,
			want: []string{"every", "events", "exactly one", "communicate"},
		},
		{
			name: "event_filter without events",
			args: `{"operation":"create","source":"self","event_filter":{"tool_name":"read_file","status":"ok"}}`,
			want: []string{"event_filter", "events", "assistant.tool", "tool_name"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "watch",
				Name:      "job_watch",
				Arguments: json.RawMessage(tc.args),
			})
			if !res.IsError {
				t.Fatalf("job_watch succeeded, want validation error: %s", res.Output)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.Output, want) {
					t.Fatalf("job_watch error = %q, want it to contain %q", res.Output, want)
				}
			}
			if s.jobManager.watchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
			}
		})
	}
}

func TestJobWatchRejectsRemovedPublicShapes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{name: "missing operation", args: `{"source":"self","events":["job.notification"]}`, want: "missing properties: 'operation'"},
		{name: "unsupported operation", args: `{"operation":"pause","source":"self","events":["job.notification"]}`, want: "value must be one of"},
		{name: "create without source", args: `{"operation":"create","events":["job.notification"]}`, want: "source is required"},
		{name: "inspect without watch id", args: `{"operation":"inspect"}`, want: "watch_id is required"},
		{name: "clear without watch id", args: `{"operation":"clear"}`, want: "watch_id is required"},
		{name: "source wildcard", args: `{"operation":"create","source":"*","events":["job.notification"]}`, want: "wildcard watch target is not supported"},
		{name: "legacy target rejected", args: `{"operation":"create","target":"caller","events":["job.notification"]}`, want: "additionalProperties 'target' not allowed"},
		{name: "legacy send rejected", args: `{"operation":"create","source":"self","events":["job.notification"],"send":{"to":"job_observer","content":"observe"}}`, want: "additionalProperties 'send' not allowed"},
		{name: "list with trigger field", args: `{"operation":"list","events":["job.notification"]}`, want: "trigger fields apply only to operation=\"create\""},
		{name: "clear with trigger field", args: `{"operation":"clear","watch_id":"watch_x","progress_interval_ms":120000}`, want: "operation=\"create\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "watch",
				Name:      "job_watch",
				Arguments: json.RawMessage(tc.args),
			})
			if !res.IsError {
				t.Fatalf("job_watch succeeded, want error containing %q: %s", tc.want, res.Output)
			}
			if !strings.Contains(res.Output, tc.want) {
				t.Fatalf("job_watch error = %q, want %q", res.Output, tc.want)
			}
			if s.jobManager.watchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
			}
		})
	}
}

// (The former "self tool event loop" case is gone with the create-time
// feedback-loop forbid: watching your own assistant.tool events now installs —
// the runtime breaker bounds the loop. TestJobWatchSelfSourceSelfKindInstalls
// covers the install.)
func TestJobWatchValidationGuidesObserversToParentSource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{
			name: "session output_match",
			args: `{"operation":"create","source":"self","events":["communicate"],"output_match":"ready"}`,
			want: `source="parent"`,
		},
		{
			name: "communicate event filter",
			args: `{"operation":"create","source":"self","events":["communicate"],"event_filter":{"tool_name":"read_file","status":"ok"}}`,
			want: `source="parent"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "watch",
				Name:      "job_watch",
				Arguments: json.RawMessage(tc.args),
			})
			if !res.IsError {
				t.Fatalf("job_watch succeeded, want validation guidance error: %s", res.Output)
			}
			if !strings.Contains(res.Output, tc.want) {
				t.Fatalf("job_watch error = %q, want repair guidance %q", res.Output, tc.want)
			}
			if strings.Contains(res.Output, "send.to") {
				t.Fatalf("job_watch error leaks removed send.to observer guidance: %q", res.Output)
			}
			if s.jobManager.watchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
			}
		})
	}
}

func TestJobWatchDuplicateCreateReturnsSameIDAndChangedConfigReturnsNewID(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	shellRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	if shellOut.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})

	createWatch := func(outputMatch string) string {
		t.Helper()
		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "watch-" + outputMatch,
			Name:      "job_watch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":%q}`, shellOut.JobID, outputMatch)),
		})
		if res.IsError {
			t.Fatalf("job_watch create %q returned error: %s", outputMatch, res.Output)
		}
		var out struct {
			WatchID string `json:"watch_id"`
		}
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal watch output: %v (output: %s)", err, res.Output)
		}
		if !strings.HasPrefix(out.WatchID, "watch_") {
			t.Fatalf("watch_id = %q, want watch_ prefix", out.WatchID)
		}
		return out.WatchID
	}

	firstID := createWatch("ready")
	duplicateID := createWatch("ready")
	if duplicateID != firstID {
		t.Fatalf("duplicate create watch_id = %q, want %q", duplicateID, firstID)
	}

	changedID := createWatch("done")
	if changedID == firstID {
		t.Fatalf("changed config reused watch_id %q", changedID)
	}
}

func TestJobWatchListAndInspectReturnWatchIDs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	shellRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})

	createRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"ready"}`, shellOut.JobID)),
	})
	if createRes.IsError {
		t.Fatalf("job_watch create returned error: %s", createRes.Output)
	}
	var created struct {
		WatchID string `json:"watch_id"`
	}
	if err := json.Unmarshal(toolResultJSON(createRes), &created); err != nil {
		t.Fatalf("unmarshal create watch output: %v (output: %s)", err, createRes.Output)
	}

	listRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "list",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"list"}`),
	})
	if listRes.IsError {
		t.Fatalf("job_watch list returned error: %s", listRes.Output)
	}
	var listed struct {
		Watches []struct {
			WatchID  string `json:"watch_id"`
			Source   string `json:"source"`
			Watching bool   `json:"watching"`
		} `json:"watches"`
	}
	if err := json.Unmarshal(toolResultJSON(listRes), &listed); err != nil {
		t.Fatalf("unmarshal list watch output: %v (output: %s)", err, listRes.Output)
	}
	if len(listed.Watches) != 1 || listed.Watches[0].WatchID != created.WatchID || listed.Watches[0].Source != shellOut.JobID || !listed.Watches[0].Watching {
		t.Fatalf("list result = %+v, want active watch %s", listed, created.WatchID)
	}

	inspectRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "inspect",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"inspect","watch_id":%q}`, created.WatchID)),
	})
	if inspectRes.IsError {
		t.Fatalf("job_watch inspect returned error: %s", inspectRes.Output)
	}
	var inspected struct {
		WatchID  string `json:"watch_id"`
		Source   string `json:"source"`
		Watching bool   `json:"watching"`
	}
	if err := json.Unmarshal(toolResultJSON(inspectRes), &inspected); err != nil {
		t.Fatalf("unmarshal inspect watch output: %v (output: %s)", err, inspectRes.Output)
	}
	if inspected.WatchID != created.WatchID || inspected.Source != shellOut.JobID || !inspected.Watching {
		t.Fatalf("inspect result = %+v, want active watch %s", inspected, created.WatchID)
	}
}

func TestJobWatchCanImmediatelyWatchReturnedBackgroundShellJob(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         packageFixtureTempDir(t, "watch-state-*"),
	}))
	const token = "WATCH_OUTPUT_TOKEN_ONCE"

	// Use a long-running shell so the job stays alive without a timing
	// dependency. The token is injected directly via the output pipeline below
	// to avoid the wall-clock race that made the original sleep-based approach
	// flaky in CI.
	shellRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "shell",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if shellRes.IsError {
		t.Fatalf("shell returned error: %s", shellRes.Output)
	}
	var shellOut struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(shellRes), &shellOut); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, shellRes.Output)
	}
	if shellOut.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(shellOut.JobID)
		waitForShellDone(t, s.jobManager, shellOut.JobID)
	})

	watchArgs, err := json.Marshal(map[string]any{
		"operation":    "create",
		"source":       shellOut.JobID,
		"output_match": token,
	})
	if err != nil {
		t.Fatal(err)
	}
	watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: watchArgs,
	})
	if watchRes.IsError {
		t.Fatalf("job_watch returned error for returned job_id %s: %s", shellOut.JobID, watchRes.Output)
	}

	// Inject the token through the full output pipeline so watch matchers fire
	// deterministically, without relying on the real shell process timing.
	s.jobManager.mu.Lock()
	run := s.jobManager.running[shellOut.JobID]
	s.jobManager.mu.Unlock()
	if run == nil {
		t.Fatalf("job %s is not running after watch install", shellOut.JobID)
	}
	if _, err := s.jobManager.appendJobOutput(shellOut.JobID, run.output, []byte(token+"\n")); err != nil {
		t.Fatalf("inject token into job output: %v", err)
	}

	// Observation enqueues a caller wake token on the notification queue (no
	// synchronous delivery, spec §3). The live loop would wake and accept; here
	// we wait for the wake and accept it, which renders the frame into the
	// notification turn (a TurnSteering in history) and settles the pending.
	if pending := s.peekNotifications(); pending == 0 {
		t.Fatal("watch output match did not synchronously enqueue a notification")
	}
	drainAndAccept(t, s)

	s.mu.Lock()
	deliveries := 0
	for _, turn := range s.history {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), token) {
			deliveries++
		}
	}
	s.mu.Unlock()
	if deliveries != 1 {
		t.Fatalf("watch deliveries containing %q = %d, want 1", token, deliveries)
	}
}

// TestJobWatchTerminalOutputMatchCatchupThroughTool drives spec §7.1's terminal
// catch-up end to end through the job_watch tool: an output_match-only watch on an
// already-terminal job whose retained output matches returns terminal_catchup with
// fired=true (no live watch installed), and the new fields surface in the tool
// JSON. A non-matching catch-up reports terminal_catchup with an explicit
// fired=false — contract §7.1 promises "fired=false on none", not omission.

// TestJobWatchTerminalOutputMatchCatchupThroughTool drives spec §7.1's terminal
// catch-up end to end through the job_watch tool: an output_match-only watch on an
// already-terminal job whose retained output matches returns terminal_catchup with
// fired=true (no live watch installed), and the new fields surface in the tool
// JSON. A non-matching catch-up reports terminal_catchup with an explicit
// fired=false — contract §7.1 promises "fired=false on none", not omission.
func TestJobWatchTerminalOutputMatchCatchupThroughTool(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// Use a manual job so we have a durable record with known output. Fast
	// commands that produce small output return ephemeral (no job_id) after the
	// complete-or-handle invariant lands; creating the record directly avoids
	// that path and keeps the test focused on §7.1 terminal catch-up.
	rec := newManualRunningJob(t, s)
	appendManualJobOutput(s.jobManager, rec.JobID, "already-done\n")
	if err := s.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "", nil); err != nil {
		t.Fatalf("finalize manual job: %v", err)
	}
	waitForShellDone(t, s.jobManager, rec.JobID)
	watchedJobID := rec.JobID

	watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"already-done"}`, watchedJobID)),
	})
	if watchRes.IsError {
		t.Fatalf("terminal output_match catch-up must not error: %s", watchRes.Output)
	}
	var matched struct {
		Watching        bool   `json:"watching"`
		Fired           bool   `json:"fired"`
		TerminalCatchup bool   `json:"terminal_catchup"`
		Status          string `json:"status"`
	}
	if err := json.Unmarshal(toolResultJSON(watchRes), &matched); err != nil {
		t.Fatalf("unmarshal watch output: %v (%s)", err, watchRes.Output)
	}
	if matched.Watching || !matched.Fired || !matched.TerminalCatchup || matched.Status != "completed" {
		t.Fatalf("matched catch-up tool result = %+v, want fired+terminal_catchup+completed", matched)
	}

	// A non-matching output_match-only watch on the same terminal job catches up
	// without firing.
	noMatchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch2",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"never-printed"}`, watchedJobID)),
	})
	if noMatchRes.IsError {
		t.Fatalf("non-matching terminal catch-up must not error: %s", noMatchRes.Output)
	}
	noMatchJSON := string(toolResultJSON(noMatchRes))
	if !strings.Contains(noMatchJSON, `"terminal_catchup":true`) {
		t.Fatalf("non-matching catch-up state = %s, want terminal_catchup", noMatchJSON)
	}
	if !strings.Contains(noMatchJSON, `"fired":false`) {
		t.Fatalf("non-matching catch-up must report explicit fired:false (contract §7.1): %s", noMatchJSON)
	}

	// A terminal catch-up on a command-outcome job reports the reason the
	// producer stamped, so display surfaces can join the card's words.
	failRec := newManualRunningJob(t, s)
	appendManualJobOutput(s.jobManager, failRec.JobID, "exit 3\n")
	failExit := 3
	if err := s.jobManager.finalize(failRec.JobID, jobstore.StatusCommandExitedNonzero, "exit_nonzero", &failExit); err != nil {
		t.Fatalf("finalize manual failed job: %v", err)
	}
	waitForShellDone(t, s.jobManager, failRec.JobID)
	failRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch3",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"exit 3"}`, failRec.JobID)),
	})
	if failRes.IsError {
		t.Fatalf("command-outcome catch-up must not error: %s", failRes.Output)
	}
	var failMatched struct {
		Fired           bool   `json:"fired"`
		TerminalCatchup bool   `json:"terminal_catchup"`
		Status          string `json:"status"`
		Reason          string `json:"reason"`
	}
	if err := json.Unmarshal(toolResultJSON(failRes), &failMatched); err != nil {
		t.Fatalf("unmarshal failed-job catch-up output: %v (%s)", err, failRes.Output)
	}
	if !failMatched.Fired || !failMatched.TerminalCatchup || failMatched.Status != "command_exited_nonzero" ||
		failMatched.Reason != "exit_nonzero" {
		t.Fatalf("failed-job catch-up result = %+v, want fired+terminal_catchup+command_exited_nonzero+exit_nonzero reason", failMatched)
	}

	// The send branch rebuilds the result, so it needs its own pin: the
	// terminal reason must survive the rebuild. Send watches are created at
	// the manager level — the job_watch tool schema has no send property —
	// so this arm goes through configureWatch directly.
	sendRes, sendErr := s.jobManager.configureWatch(watchArgs{
		Target:      failRec.JobID,
		OutputMatch: "exit 3",
		Send:        &watchSendArgs{To: runtimeMessageAliasCaller},
	})
	if sendErr != nil {
		t.Fatalf("send catch-up must not error: %v", sendErr)
	}
	if !sendRes.Fired || !sendRes.TerminalCatchup || sendRes.Status != string(jobstore.StatusCommandExitedNonzero) ||
		sendRes.Reason != "exit_nonzero" {
		t.Fatalf("send catch-up result = %+v, want fired+terminal_catchup+command_exited_nonzero+exit_nonzero reason", sendRes)
	}
}

func TestJobWatchTerminalProgressCatchupThroughTool(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	for _, tc := range []struct {
		name     string
		status   jobstore.Status
		reason   string
		exitCode int
		output   string
	}{
		{
			name:     "completed",
			status:   jobstore.StatusCompleted,
			reason:   "exit_zero",
			exitCode: 0,
			output:   "all tests passed\n",
		},
		{
			name:     "command_exited_nonzero",
			status:   jobstore.StatusCommandExitedNonzero,
			reason:   "exit_nonzero",
			exitCode: 101,
			output:   "test failed\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newManualRunningJob(t, s)
			appendManualJobOutput(s.jobManager, rec.JobID, tc.output)
			code := tc.exitCode
			if err := s.jobManager.finalize(rec.JobID, tc.status, tc.reason, &code); err != nil {
				t.Fatalf("finalize manual job: %v", err)
			}
			waitForShellDone(t, s.jobManager, rec.JobID)

			watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "watch_" + tc.name,
				Name:      "job_watch",
				Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"progress_interval_ms":180000}`, rec.JobID)),
			})
			if watchRes.IsError {
				t.Fatalf("terminal progress catch-up must not error: %s", watchRes.Output)
			}
			var got struct {
				WatchID         string `json:"watch_id"`
				Source          string `json:"source"`
				Watching        bool   `json:"watching"`
				Fired           bool   `json:"fired"`
				TerminalCatchup bool   `json:"terminal_catchup"`
				Status          string `json:"status"`
				Reason          string `json:"reason"`
				TranscriptRef   string `json:"transcript_ref"`
			}
			rawState := toolResultJSON(watchRes)
			if err := json.Unmarshal(rawState, &got); err != nil {
				t.Fatalf("unmarshal watch state: %v (%s)", err, watchRes.Output)
			}
			wantRef := "job:" + rec.JobID
			if got.WatchID == "" || got.Source != rec.JobID || got.Watching || got.Fired || !got.TerminalCatchup {
				t.Fatalf("progress catch-up state = %+v, want watch_id!=empty source=%s watching=false fired=false terminal_catchup=true", got, rec.JobID)
			}
			if got.Status != string(tc.status) || got.Reason != tc.reason || got.TranscriptRef != wantRef {
				t.Fatalf("progress catch-up state = %+v, want status=%s reason=%s transcript_ref=%s", got, tc.status, tc.reason, wantRef)
			}
			if !strings.Contains(string(rawState), `"fired":false`) {
				t.Fatalf("progress catch-up JSON must carry explicit fired:false: %s", rawState)
			}
			for _, token := range []string{got.WatchID, string(tc.status), tc.reason, wantRef, "read_transcript"} {
				if !strings.Contains(watchRes.Output, token) {
					t.Fatalf("model output missing %q: %s", token, watchRes.Output)
				}
			}
			if s.jobManager.watchCount() != 0 {
				t.Fatalf("watch count after catch-up = %d, want 0", s.jobManager.watchCount())
			}

			inspectRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "inspect_" + tc.name,
				Name:      "job_watch",
				Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"inspect","watch_id":%q}`, got.WatchID)),
			})
			if inspectRes.IsError {
				t.Fatalf("inspect catch-up watch: %s", inspectRes.Output)
			}
			var inspected struct {
				WatchID   string `json:"watch_id"`
				Watching  bool   `json:"watching"`
				EndReason string `json:"end_reason"`
			}
			if err := json.Unmarshal(toolResultJSON(inspectRes), &inspected); err != nil {
				t.Fatalf("unmarshal inspect state: %v", err)
			}
			if inspected.WatchID != got.WatchID || inspected.Watching || inspected.EndReason != "completed" {
				t.Fatalf("inspect state = %+v, want watch_id=%s watching=false end_reason=completed", inspected, got.WatchID)
			}

			readRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "read_" + tc.name,
				Name:      "read_transcript",
				Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":%q}`, got.TranscriptRef)),
			})
			if readRes.IsError {
				t.Fatalf("read_transcript(%s) failed: %s", got.TranscriptRef, readRes.Output)
			}
			if !strings.Contains(readRes.Output, strings.TrimSpace(tc.output)) {
				t.Fatalf("read_transcript(%s) output missing %q: %s", got.TranscriptRef, strings.TrimSpace(tc.output), readRes.Output)
			}
		})
	}

	t.Run("invalid progress_interval_ms rejected on terminal target", func(t *testing.T) {
		rec := newManualRunningJob(t, s)
		code := 0
		if err := s.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize manual job: %v", err)
		}
		waitForShellDone(t, s.jobManager, rec.JobID)

		for _, rawArgs := range []string{
			fmt.Sprintf(`{"operation":"create","source":%q,"progress_interval_ms":-100}`, rec.JobID),
			fmt.Sprintf(`{"operation":"create","source":%q,"progress_interval_ms":1.5}`, rec.JobID),
		} {
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "bad_prog",
				Name:      "job_watch",
				Arguments: json.RawMessage(rawArgs),
			})
			if !res.IsError {
				t.Fatalf("args %s succeeded, want error: %s", rawArgs, res.Output)
			}
			if s.jobManager.watchCount() != 0 {
				t.Fatalf("watch count after invalid args = %d, want 0", s.jobManager.watchCount())
			}
		}
	})
}

func TestJobWatchNoConditionErrors(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rec, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, rec.JobID) })

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q}`, rec.JobID)),
	})
	if !res.IsError {
		t.Fatalf("job_watch succeeded, want error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "invalid_request: nothing to watch") {
		t.Fatalf("job_watch error = %q, want no-condition error", res.Output)
	}
}

func TestJobWatchToolMainAliasTargetFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","target":"main"}`),
	})

	if !res.IsError {
		t.Fatalf("job_watch succeeded, want error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties 'target' not allowed") {
		t.Fatalf("job_watch error = %q, want public target rejection", res.Output)
	}
	if s.jobManager.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
	}
}

func TestJobWatchToolWatchedTargetWithoutContextFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","target":"watched"}`),
	})

	if !res.IsError {
		t.Fatalf("job_watch succeeded, want error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties 'target' not allowed") {
		t.Fatalf("job_watch error = %q, want public target rejection", res.Output)
	}
	if s.jobManager.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
	}
}

func TestJobWatchToolSendToMainAliasFailsTargetNotFound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","target":"caller","events":["communicate"],"send":{"to":"main","content":"observe"}}`),
	})

	if !res.IsError {
		t.Fatalf("job_watch succeeded, want error: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties") ||
		!strings.Contains(res.Output, "'target'") ||
		!strings.Contains(res.Output, "'send'") {
		t.Fatalf("job_watch error = %q, want public target/send rejection", res.Output)
	}
	if s.jobManager.watchCount() != 0 {
		t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
	}
}

func TestJobWatchSendToRequired(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		send string
	}{
		{name: "message without target", send: `{"message":"observe"}`},
		{name: "excerpt without target", send: `{"to":"   ","include_excerpt":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
				ID:        "watch",
				Name:      "job_watch",
				Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":"self","events":["communicate"],"send":%s}`, tc.send)),
			})
			if !res.IsError {
				t.Fatalf("job_watch succeeded, want public send rejection: %s", res.Output)
			}
			if !strings.Contains(res.Output, "additionalProperties 'send' not allowed") {
				t.Fatalf("job_watch error = %q, want public send rejection", res.Output)
			}
			if s.jobManager.watchCount() != 0 {
				t.Fatalf("watch count = %d, want 0", s.jobManager.watchCount())
			}
		})
	}
}

func TestJobWatchEmptySendPlaceholderIsOmitted(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"self","events":["job.notification"],"send":{"to":"","content":"","include_excerpt":false}}`),
	})
	if !res.IsError {
		t.Fatalf("job_watch accepted public send placeholder, want schema rejection: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties 'send' not allowed") {
		t.Fatalf("job_watch error = %q, want public send rejection", res.Output)
	}
}

func TestMarshalWatchResultSurfacesEventFilter(t *testing.T) {
	t.Parallel()
	res, err := marshalWatchResult(watchResult{
		Target:   runtimeMessageAliasCaller,
		Watching: true,
		Events:   []string{"assistant.tool"},
		EventFilter: &watchEventFilter{
			ToolName: "read_file",
			Status:   "ok",
		},
	}, 4096)
	if err != nil {
		t.Fatalf("marshal watch result: %v", err)
	}
	var out jobWatchToolResult
	if err := json.Unmarshal(handlerJSON(t, res), &out); err != nil {
		t.Fatalf("unmarshal watch result: %v (%s)", err, res)
	}
	if out.EventFilter == nil || out.EventFilter.ToolName != "read_file" || out.EventFilter.Status != "ok" {
		t.Fatalf("event_filter = %+v, want read_file/ok", out.EventFilter)
	}
	state, ok := res.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("result type = %T, want StateResult", res)
	}
	if !strings.Contains(state.Output, "where tool_name=read_file,status=ok") {
		t.Fatalf("model output = %q, want event filter summary", state.Output)
	}
}

func TestMarshalWatchResultSurfacesWatchIDInModelOutput(t *testing.T) {
	t.Parallel()
	created, err := marshalWatchResult(watchResult{
		WatchID:  "watch_visible",
		Target:   runtimeMessageAliasCaller,
		Watching: true,
		Events:   []string{"assistant.tool"},
	}, 4096)
	if err != nil {
		t.Fatalf("marshal created watch result: %v", err)
	}
	createdState, ok := created.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("created result type = %T, want StateResult", created)
	}
	if !strings.Contains(createdState.Output, "watch_id watch_visible") {
		t.Fatalf("created model output = %q, want watch_id", createdState.Output)
	}

	cleared, err := marshalWatchResult(watchResult{
		WatchID:  "watch_visible",
		Target:   runtimeMessageAliasCaller,
		Watching: false,
	}, 4096)
	if err != nil {
		t.Fatalf("marshal cleared watch result: %v", err)
	}
	clearedState, ok := cleared.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("cleared result type = %T, want StateResult", cleared)
	}
	if !strings.Contains(clearedState.Output, "watch_id watch_visible") {
		t.Fatalf("cleared model output = %q, want watch_id", clearedState.Output)
	}
}

// TestMarshalWatchResultSurfacesFired pins the tool-JSON projection of an
// attach-time fire: a watchResult with Fired=true renders "fired":true, and
// Fired=false omits the field (omitempty), so the agent learns its condition was
// already true without waiting a turn (spec §7.1).

// TestMarshalWatchResultSurfacesFired pins the tool-JSON projection of an
// attach-time fire: a watchResult with Fired=true renders "fired":true, and
// Fired=false omits the field (omitempty), so the agent learns its condition was
// already true without waiting a turn (spec §7.1).
func TestMarshalWatchResultSurfacesFired(t *testing.T) {
	t.Parallel()
	firedOut, err := marshalWatchResult(watchResult{
		Target:      "job_1",
		Watching:    true,
		OutputMatch: "ready",
		Fired:       true,
	}, 4096)
	if err != nil {
		t.Fatalf("marshal fired result: %v", err)
	}
	var fired jobWatchToolResult
	if err := json.Unmarshal(handlerJSON(t, firedOut), &fired); err != nil {
		t.Fatalf("unmarshal fired result: %v (%s)", err, firedOut)
	}
	if !fired.Fired {
		t.Fatalf("fired result must project fired=true, got %s", firedOut)
	}
	if !strings.Contains(string(handlerJSON(t, firedOut)), `"fired":true`) {
		t.Fatalf("fired result JSON = %s, want it to contain \"fired\":true", firedOut)
	}

	notFiredOut, err := marshalWatchResult(watchResult{
		Target:      "job_1",
		Watching:    true,
		OutputMatch: "ready",
		Fired:       false,
	}, 4096)
	if err != nil {
		t.Fatalf("marshal not-fired result: %v", err)
	}
	// Contract §7.1: fired serializes explicitly even when false.
	if !strings.Contains(string(handlerJSON(t, notFiredOut)), `"fired":false`) {
		t.Fatalf("not-fired result JSON = %s, want explicit \"fired\":false", notFiredOut)
	}
	var notFired jobWatchToolResult
	if err := json.Unmarshal(handlerJSON(t, notFiredOut), &notFired); err != nil {
		t.Fatalf("unmarshal not-fired result: %v (%s)", err, notFiredOut)
	}
	if notFired.Fired {
		t.Fatal("not-fired result must project fired=false")
	}
}

func TestJobWatchAdvertisedDefinitionUsesCanonicalEventKinds(t *testing.T) {
	t.Parallel()
	want := tooldefs.DefJobWatch(WatchEventKindNames)
	var got *llm.ToolDefinition
	for _, def := range NewOpenAIProfile("gpt-5.2").ToolDefinitions() {
		if def.Name == "job_watch" {
			got = &def
			break
		}
	}
	if got == nil {
		t.Fatal("OpenAI profile does not advertise job_watch")
	}
	if got.Description != want.Description {
		t.Fatalf("job_watch description drifted from WatchEventKindNames\n got: %q\nwant: %q", got.Description, want.Description)
	}
}

func TestTerminalCatchupWatchIDAndInspectHistory(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = stateDir
	s := newSession(t, withConfig(cfg))
	rec := newManualRunningJob(t, s)
	appendManualJobOutput(s.jobManager, rec.JobID, "server ready\n")
	if err := s.jobManager.finalize(rec.JobID, jobstore.StatusCompleted, "", nil); err != nil {
		t.Fatalf("finalize manual job: %v", err)
	}
	waitForShellDone(t, s.jobManager, rec.JobID)

	watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch1",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"ready"}`, rec.JobID)),
	})
	if watchRes.IsError {
		t.Fatalf("terminal output_match catch-up must not error: %s", watchRes.Output)
	}
	var matched struct {
		WatchID         string `json:"watch_id"`
		Watching        bool   `json:"watching"`
		Fired           bool   `json:"fired"`
		TerminalCatchup bool   `json:"terminal_catchup"`
		Status          string `json:"status"`
	}
	if err := json.Unmarshal(toolResultJSON(watchRes), &matched); err != nil {
		t.Fatalf("unmarshal watch output: %v (%s)", err, watchRes.Output)
	}
	if matched.WatchID == "" {
		t.Fatal("terminal catch-up must return non-empty watch_id")
	}
	// The model reads the rendered output, not the structured state, so the
	// id must appear in it — asserted on the id alone, never on label copy.
	if !strings.Contains(watchRes.Output, matched.WatchID) {
		t.Fatalf("terminal catch-up tool output missing the watch id: %s", watchRes.Output)
	}

	// Inspect by the returned watch_id.
	inspectRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "inspect1",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"inspect","watch_id":%q}`, matched.WatchID)),
	})
	if inspectRes.IsError {
		t.Fatalf("inspect error: %s", inspectRes.Output)
	}
	var inspectOut struct {
		WatchID   string `json:"watch_id"`
		Source    string `json:"source"`
		Watching  bool   `json:"watching"`
		Condition string `json:"condition"`
		EndReason string `json:"end_reason"`
	}
	if err := json.Unmarshal(toolResultJSON(inspectRes), &inspectOut); err != nil {
		t.Fatalf("unmarshal inspect output: %v (%s)", err, inspectRes.Output)
	}
	if inspectOut.WatchID != matched.WatchID || inspectOut.Watching || inspectOut.EndReason != "completed" || inspectOut.Source != rec.JobID {
		t.Fatalf("inspect result = %+v, want WatchID=%s Watching=false EndReason=completed Source=%s", inspectOut, matched.WatchID, rec.JobID)
	}

	// Also verify that doctor_evener(command="watches") sees it in jobs.jsonl.
	_ = os.WriteFile(schema.SessionTranscriptPath(s.stateDir, s.ID()), []byte("{}\n"), 0o644)
	docReport, err := doctor.Watches(t.Context(), s.stateDir, s.ID(), doctor.WatchOpts{WatchID: matched.WatchID})
	if err != nil {
		t.Fatalf("doctor.Watches: %v", err)
	}
	if len(docReport.Watches) != 1 {
		t.Fatalf("doctor.Watches found %d watches, want 1", len(docReport.Watches))
	}
	docView := docReport.Watches[0]
	if docView.WatchID != matched.WatchID || docView.Active || docView.EndReason != "completed" || docView.Target != rec.JobID {
		t.Fatalf("doctor watch view = %+v, want WatchID=%s Active=false EndReason=completed Target=%s", docView, matched.WatchID, rec.JobID)
	}
	if docView.DistinctDeliveries != 1 || docView.Delivered != 1 {
		t.Fatalf("doctor watch view deliveries = %d/%d, want 1/1", docView.DistinctDeliveries, docView.Delivered)
	}

	reopenedJM, err := newJobManager(stateDir, s.ID(), func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("reopen jobManager: %v", err)
	}
	defer reopenedJM.closeRuntimeState(context.Background())

	inspectedAfterRestore := reopenedJM.inspectWatchByID(matched.WatchID)
	if inspectedAfterRestore.WatchID != matched.WatchID || inspectedAfterRestore.Deliveries != 1 || inspectedAfterRestore.EndReason != "completed" {
		t.Fatalf("inspect after restore = %+v, want WatchID=%s Deliveries=1 EndReason=completed", inspectedAfterRestore, matched.WatchID)
	}

	// Non-matching terminal catch-up also returns a watch_id, records history, and is inspectable.
	noMatchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch_nomatch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"create","source":%q,"output_match":"not-found"}`, rec.JobID)),
	})
	if noMatchRes.IsError {
		t.Fatalf("non-matching terminal catch-up error: %s", noMatchRes.Output)
	}
	var noMatch struct {
		WatchID         string `json:"watch_id"`
		Watching        bool   `json:"watching"`
		Fired           bool   `json:"fired"`
		TerminalCatchup bool   `json:"terminal_catchup"`
	}
	if err := json.Unmarshal(toolResultJSON(noMatchRes), &noMatch); err != nil {
		t.Fatalf("unmarshal no-match watch output: %v (%s)", err, noMatchRes.Output)
	}
	if noMatch.WatchID == "" || noMatch.Watching || noMatch.Fired || !noMatch.TerminalCatchup {
		t.Fatalf("no-match catch-up result = %+v, want non-empty WatchID, watching=false, fired=false, terminal_catchup=true", noMatch)
	}
	if !strings.Contains(noMatchRes.Output, noMatch.WatchID) {
		t.Fatalf("no-match catch-up tool output missing the watch id: %s", noMatchRes.Output)
	}

	inspectNoMatchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "inspect_nomatch",
		Name:      "job_watch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"operation":"inspect","watch_id":%q}`, noMatch.WatchID)),
	})
	if inspectNoMatchRes.IsError {
		t.Fatalf("inspect no-match error: %s", inspectNoMatchRes.Output)
	}
	var inspectNoMatchOut struct {
		WatchID   string `json:"watch_id"`
		EndReason string `json:"end_reason"`
	}
	if err := json.Unmarshal(toolResultJSON(inspectNoMatchRes), &inspectNoMatchOut); err != nil {
		t.Fatalf("unmarshal inspect no-match output: %v", err)
	}
	if inspectNoMatchOut.WatchID != noMatch.WatchID || inspectNoMatchOut.EndReason != "completed" {
		t.Fatalf("inspect no-match result = %+v, want WatchID=%s EndReason=completed", inspectNoMatchOut, noMatch.WatchID)
	}
}

func TestSourceSelfPersistsAsSelfAndRendersSelf(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = stateDir
	s := newSession(t, withConfig(cfg))

	watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch_self",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"self","events":["communicate"]}`),
	})
	if watchRes.IsError {
		t.Fatalf("job_watch create source=self: %s", watchRes.Output)
	}

	watches, err := s.jobManager.store.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if len(watches) != 1 {
		t.Fatalf("LoadWatches found %d watches, want 1", len(watches))
	}
	for _, w := range watches {
		if w.Target != "self" {
			t.Fatalf("durable watch Target = %q, want self (not caller)", w.Target)
		}
	}

	_ = os.WriteFile(schema.SessionTranscriptPath(s.stateDir, s.ID()), []byte("{}\n"), 0o644)
	docReport, err := doctor.Watches(t.Context(), s.stateDir, s.ID(), doctor.WatchOpts{})
	if err != nil {
		t.Fatalf("doctor.Watches: %v", err)
	}
	rendered := doctor.RenderWatches(docReport)
	if !strings.Contains(rendered, "target=self") || strings.Contains(rendered, "target=caller") {
		t.Fatalf("doctor RenderWatches must contain target=self and not target=caller:\n%s", rendered)
	}
}

func TestSession_TimerWatchIsLive_PublicSourceSelf(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	watchRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch_timer",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"self","repeat_seconds":60}`),
	})
	if watchRes.IsError {
		t.Fatalf("job_watch create timer: %s", watchRes.Output)
	}
	var created struct {
		WatchID string `json:"watch_id"`
	}
	if err := json.Unmarshal(toolResultJSON(watchRes), &created); err != nil {
		t.Fatalf("unmarshal timer create: %v", err)
	}
	if created.WatchID == "" {
		t.Fatal("timer create returned empty watch_id")
	}

	if !s.timerWatchIsLive(created.WatchID) {
		t.Fatalf("timerWatchIsLive(%q) = false, want true for timer created via public job_watch source=self", created.WatchID)
	}

	// Verify filterDeliverableJobNotifications keeps a tick from this live timer.
	tick := delivery.JobNotification{
		Kind:            delivery.JobNotificationKindWatch,
		WatchID:         created.WatchID,
		IntervalSeconds: 60,
		Fires:           1,
		Reason:          "Timer fired (every 60s), 1 times since your last turn.",
	}
	survivors, err, _ := s.filterDeliverableJobNotifications([]delivery.JobNotification{tick})
	if err != nil {
		t.Fatalf("filterDeliverableJobNotifications: %v", err)
	}
	if len(survivors) != 1 {
		t.Fatalf("filterDeliverableJobNotifications dropped live timer tick: %+v", survivors)
	}
}

func TestJobWatch_ProgressIntervalOnSourceSelfRejected(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "watch_prog",
		Name:      "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"self","progress_interval_ms":1000}`),
	})
	if !res.IsError {
		t.Fatalf("job_watch create progress on self succeeded, want error: %s", res.Output)
	}
	if s.jobManager.watchCount() != 0 {
		t.Fatalf("watchCount = %d, want 0", s.jobManager.watchCount())
	}
	if len(s.jobManager.recentWatchSummaries()) != 0 {
		t.Fatalf("recentWatchSummaries = %+v, want empty", s.jobManager.recentWatchSummaries())
	}
}
