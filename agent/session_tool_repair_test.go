package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/identifier"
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

func editTool(t *testing.T) *tool.RegisteredTool {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(tool.DefEditFile())); err != nil {
		t.Fatalf("register: %v", err)
	}
	return reg.Get("edit_file")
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

func TestPrepareToolCall_AliasesArgs(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	call := llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path":"/x","old_str":"a","new_string":"b"}`)}
	res := prepareToolCall(call, et, []string{"edit_file"}, "edit_file", "communicate", "")
	if res.PrevalErr != "" {
		t.Fatalf("unexpected prevalErr: %s", res.PrevalErr)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
		t.Fatalf("unmarshal healed: %v", err)
	}
	edits, ok := got["edits"].([]any)
	if !ok || len(edits) != 1 {
		t.Fatalf("not aliased: %v", got)
	}
	if first, _ := edits[0].(map[string]any); first["old_string"] != "a" {
		t.Fatalf("not aliased: %v", got)
	}
	if len(res.Changes) == 0 {
		t.Fatal("expected changes recorded")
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := llm.ToolCallData{ID: "roster-" + tc.name, Name: "job_watch", Arguments: json.RawMessage(tc.args)}
			prepared := prepareToolCall(call, registered, []string{"job_watch"}, "job_watch", "communicate", "")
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

	t.Run("valid source trigger plus hub still rejects", func(t *testing.T) {
		const validArgs = `{"operation":"create","source":"self","events":["communicate"]}`
		control := newTestSession(t)
		controlRes := control.reg.ExecuteCall(context.Background(), control.env, llm.ToolCallData{
			ID: "valid-source-trigger", Name: "job_watch", Arguments: json.RawMessage(validArgs),
		})
		if controlRes.IsError {
			t.Fatalf("valid source trigger baseline rejected: %+v", controlRes)
		}
		if got := control.jobManager.watchCount(); got != 1 {
			t.Fatalf("valid source trigger baseline installed %d watch(es), want 1", got)
		}

		mixed := llm.ToolCallData{
			ID:        "mixed-hub-watch",
			Name:      "job_watch",
			Arguments: json.RawMessage(`{"operation":"create","source":"self","events":["communicate"],"hub":{"scope":"top_level"}}`),
		}
		prepared := prepareToolCall(mixed, registered, []string{"job_watch"}, "job_watch", "communicate", "")
		if prepared.PrevalErr == "" {
			t.Fatal("mixed source trigger plus hub was accepted")
		}
		if len(prepared.Changes) != 0 {
			t.Fatalf("mixed source trigger plus hub ran argument repair: %+v", prepared.Changes)
		}
		res := ordinary.execTool(context.Background(), mixed, "")
		if !res.IsError || !res.PrevalOnly {
			t.Fatalf("mixed source trigger plus hub = %+v, want pre-dispatch error", res)
		}
		if got := ordinary.jobManager.watchCount(); got != 0 {
			t.Fatalf("mixed source trigger plus hub installed %d watch(es), want 0", got)
		}
	})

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
	preparedManager := prepareToolCall(managerCall, composed, []string{"job_watch"}, "job_watch", "communicate", "")
	if preparedManager.PrevalErr != "" {
		t.Fatalf("Manager roster preparation failed: %+v", preparedManager)
	}
}

func TestPrepareToolCall_UnknownTool(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{ID: "c1", Name: "reed_file", Arguments: json.RawMessage(`{}`)}
	res := prepareToolCall(call, nil, []string{"read_file", "edit_file"}, "reed_file", "communicate", "")
	if res.PrevalErr == "" {
		t.Fatal("expected prevalErr for unknown tool")
	}
}

func TestPrepareToolCall_EmptyArgsValidForNoRequiredTool(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	def := tool.DefListDir()
	_ = reg.Register(regTool(def)) // regTool: helper building a RegisteredTool with a no-op Exec (see below)
	res := prepareToolCall(
		llm.ToolCallData{ID: "c1", Name: "list_dir", Arguments: json.RawMessage(``)},
		reg.Get("list_dir"), []string{"list_dir"}, "list_dir", "communicate", "")
	if res.PrevalErr != "" {
		t.Fatalf("empty args rejected: %s", res.PrevalErr)
	}
}

func TestPrepareToolCall_SynthesizesStableIDWhenEmpty(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	call := llm.ToolCallData{Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path":"/x","edits":[{"old_string":"a","new_string":"b"}]}`)}
	res := prepareToolCall(call, et, []string{"edit_file"}, "edit_file", "communicate", "")
	if res.Call.ID == "" {
		t.Fatal("expected synthesized ID")
	}
}

// A provider may omit the tool-call id (Gemini does). Two id-less calls with
// identical arguments must still get distinct ids: a synthesized id is what the
// live overlay, the recorded item and the list key all identify the call by, so
// a hash-only id would collapse two calls into one row (and one key). The id is
// a UUIDv7 payload (identifier.NewSyntheticCallID), so it is unique across
// process restarts too, not only within one process.
func TestPrepareToolCall_SynthesizedIDsAreUniqueWhenEmpty(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	args := json.RawMessage(`{"file_path":"/x","edits":[{"old_string":"a","new_string":"b"}]}`)
	first := prepareToolCall(llm.ToolCallData{Name: "edit_file", Arguments: args},
		et, []string{"edit_file"}, "edit_file", "communicate", "")
	second := prepareToolCall(llm.ToolCallData{Name: "edit_file", Arguments: args},
		et, []string{"edit_file"}, "edit_file", "communicate", "")
	if first.Call.ID == "" || second.Call.ID == "" {
		t.Fatalf("synthesized ids missing: first=%q second=%q", first.Call.ID, second.Call.ID)
	}
	if first.Call.ID == second.Call.ID {
		t.Fatalf("two id-less calls with identical arguments shared the id %q", first.Call.ID)
	}
	for _, id := range []string{first.Call.ID, second.Call.ID} {
		if err := identifier.ValidateSyntheticCallID(id); err != nil {
			t.Fatalf("synthesized id %q is not a valid synthetic call id: %v", id, err)
		}
	}
}

// A length-stopped turn with unparseable args is truncation, not a JSON
// syntax problem: the error must say so, and no repair may run (a "healed"
// truncated write would silently write a truncated file).
func TestPrepareToolCall_TruncatedByLength(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	truncated := json.RawMessage(`{"file_path":"/x","old_string":"a","new_string":"unterminat`)
	res := prepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file", Arguments: truncated},
		et, []string{"edit_file"}, "edit_file", "communicate", llm.FinishReasonLength)
	if res.PrevalErr == "" || !strings.Contains(res.PrevalErr, "truncated") {
		t.Fatalf("want truncation error, got: %q", res.PrevalErr)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("no repair may run on truncated args, got changes: %v", res.Changes)
	}
}

// A length cut can land before any argument byte streams. Empty args on a
// tool with required parameters would otherwise fail schema validation with
// "missing required field" — the same misdiagnosis the truncation message
// exists to prevent.
func TestPrepareToolCall_TruncatedBeforeAnyArgs(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	res := prepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(``)},
		et, []string{"edit_file"}, "edit_file", "communicate", llm.FinishReasonLength)
	if res.PrevalErr == "" || !strings.Contains(res.PrevalErr, "truncated") {
		t.Fatalf("want truncation error, got: %q", res.PrevalErr)
	}
}

// Empty args on a length-stopped turn still execute when the tool requires
// nothing — an intentionally argument-free call is not evidence of truncation.
func TestPrepareToolCall_LengthStopEmptyArgsNoRequired(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	_ = reg.Register(regTool(tool.DefListDir()))
	res := prepareToolCall(
		llm.ToolCallData{ID: "c1", Name: "list_dir", Arguments: json.RawMessage(``)},
		reg.Get("list_dir"), []string{"list_dir"}, "list_dir", "communicate", llm.FinishReasonLength)
	if res.PrevalErr != "" {
		t.Fatalf("empty args rejected: %s", res.PrevalErr)
	}
}

// Valid JSON on a length-stopped turn executes normally — the truncation may
// have landed after this tool call closed.
func TestPrepareToolCall_LengthStopWithValidArgs(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	res := prepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path":"/x","edits":[{"old_string":"a","new_string":"b"}]}`)},
		et, []string{"edit_file"}, "edit_file", "communicate", llm.FinishReasonLength)
	if res.PrevalErr != "" {
		t.Fatalf("valid args must execute: %q", res.PrevalErr)
	}
}

func TestPrepareToolCall_TaskListInheritEffortIsValid(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(tool.DefTaskList([]string{"low", "medium", "high"}))); err != nil {
		t.Fatalf("register task_list: %v", err)
	}
	call := llm.ToolCallData{ID: "inherit", Name: "task_list",
		Arguments: json.RawMessage(`{"add":[{"type":"implement","description":"step","prompt":"do it","reasoning_effort":"inherit"}]}`)}
	res := prepareToolCall(call, reg.Get("task_list"), []string{"task_list"}, "task_list", "communicate", "")
	if res.PrevalErr != "" {
		t.Fatalf("inherit effort rejected: %s", res.PrevalErr)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("inherit effort unexpectedly repaired: %+v", res.Changes)
	}
}

// Regression guard: drives the REAL DefTaskList/DefAskUser definitions
// end-to-end through prepareToolCall so a future schema edit that drifts the
// repair package's hand-built fixtures out of sync fails loudly here, not
// silently in the leaf package's tests.
func TestPrepareToolCall_NestedSchemaErrors_NameRealFieldAndContainer(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(tool.DefTaskList(nil))); err != nil {
		t.Fatalf("register task_list: %v", err)
	}
	if err := reg.Register(regTool(tool.DefAskUser())); err != nil {
		t.Fatalf("register ask_user: %v", err)
	}

	t.Run("task_list update missing id", func(t *testing.T) {
		call := llm.ToolCallData{ID: "c1", Name: "task_list",
			Arguments: json.RawMessage(`{"update":[{"status":"done","notes":"x"}]}`)}
		res := prepareToolCall(call, reg.Get("task_list"), []string{"task_list"}, "task_list", "communicate", "")
		// Same-branch case (issue #626 round 2, finding 3): a correctly-shaped
		// update call missing the required id names the update[0] container and
		// shows the update-array template.
		want := "task_list: missing required argument \"id\" in update[0].\n" +
			"Required arguments in update[0]: id (integer).\n" +
			"Example: {\"update\": [{\"id\": 0}]}"
		if res.PrevalErr != want {
			t.Fatalf("PrevalErr =\n%s\nwant:\n%s", res.PrevalErr, want)
		}
	})

	t.Run("ask_user accepts a long question header", func(t *testing.T) {
		call := llm.ToolCallData{ID: "c2", Name: "ask_user",
			Arguments: json.RawMessage(`{"questions":[{"header":"way too long for a chip label","question":"q","options":[{"label":"a","description":"a"},{"label":"b","description":"b"}]}]}`)}
		res := prepareToolCall(call, reg.Get("ask_user"), []string{"ask_user"}, "ask_user", "communicate", "")
		if res.PrevalErr != "" {
			t.Fatalf("long header was rejected: %s", res.PrevalErr)
		}
	})

	// A bogus status value inside a correctly-shaped update entry is the
	// enum-constraint case (issue #193's RCA class): the error names the
	// enum and the offending value, never a misleading required-arguments
	// line. Verified through the real DefTaskList schema.
	t.Run("task_list update bogus status enum value", func(t *testing.T) {
		call := llm.ToolCallData{ID: "c4", Name: "task_list",
			Arguments: json.RawMessage(`{"update":[{"id":1,"status":"bogus"}]}`)}
		res := prepareToolCall(call, reg.Get("task_list"), []string{"task_list"}, "task_list", "communicate", "")
		want := "task_list: argument \"update[0].status\" is not one of the allowed values: \"open\", \"in_progress\", \"done\", \"cancelled\". Value is \"bogus\"."
		if res.PrevalErr != want {
			t.Fatalf("PrevalErr =\n%s\nwant:\n%s", res.PrevalErr, want)
		}
		if strings.Contains(res.PrevalErr, "Required arguments") {
			t.Fatalf("message must not include the generic required-arguments line: %q", res.PrevalErr)
		}
	})
}

// A non-length stop keeps the existing invalid-JSON coaching path.
func TestPrepareToolCall_BrokenJSONNonLengthStop(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	res := prepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path": nope}`)},
		et, []string{"edit_file"}, "edit_file", "communicate", llm.FinishReasonStop)
	if res.PrevalErr == "" || !strings.Contains(res.PrevalErr, "not valid JSON") {
		t.Fatalf("want invalid-JSON error, got: %q", res.PrevalErr)
	}
}
