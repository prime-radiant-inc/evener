package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/provider"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func newDependentTaskHarness(t *testing.T) *taskToolHarness {
	t.Helper()
	return newTaskToolHarness(t, []taskpkg.TaskInput{
		{Description: "first", Prompt: "p1"},
		{Description: "second", Prompt: "p2", DependsOn: []int{1}},
	})
}

func taskByID(t *testing.T, store *taskpkg.TaskStore, id int) taskpkg.Task {
	t.Helper()
	for _, task := range store.View() {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %d not found", id)
	return taskpkg.Task{}
}

func TestTaskListSchema_ReasoningEffortEnumPerProvider(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		profile *provider.Profile
	}{
		{"openai", NewOpenAIProfile("gpt-5.2")},
		{"anthropic", newAnthropicProfile("claude-opus-4-6")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			levels := tc.profile.ReasoningEffortLevels()
			if len(levels) == 0 {
				t.Fatalf("%s/%s advertises no effort ladder", tc.profile.ID(), tc.profile.Model())
			}
			// Strict-mode providers require a value even when the task inherits the session effort.
			want := append(slices.Clone(levels), "inherit")
			for _, def := range tc.profile.ToolDefinitions() {
				if def.Name != "task_list" {
					continue
				}
				props := def.Parameters["properties"].(map[string]any)
				for _, field := range []string{"add", "update"} {
					items := props[field].(map[string]any)["items"].(map[string]any)
					fields := items["properties"].(map[string]any)
					got, _ := fields["reasoning_effort"].(map[string]any)["enum"].([]string)
					if !slices.Equal(got, want) {
						t.Fatalf("%s effort enum: got %v, want %v", field, got, want)
					}
					if field == "add" {
						types, _ := fields["type"].(map[string]any)["enum"].([]string)
						if !slices.Equal(types, []string{"research", "implement", "verify", "fix"}) {
							t.Fatalf("add task type enum: got %v", types)
						}
					}
				}
				return
			}
			t.Fatal("task_list tool definition not found in profile")
		})
	}
}

func TestTaskTool_UpdateNullDependsOnPassesPreparation(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	registered := h.reg.Get("task_list")
	if registered == nil {
		t.Fatal("task_list not registered")
	}
	raw := json.RawMessage(`{"update":[{"id":2,"status":"cancelled","depends_on":null}]}`)
	prepared := toolexec.PrepareToolCall(llm.ToolCallData{ID: "c", Name: "task_list", Arguments: raw}, registered, []string{"task_list"}, "task_list", "communicate", "")
	if prepared.PrevalErr != "" {
		t.Fatalf("null depends_on rejected in preparation: %s", prepared.PrevalErr)
	}
}

// updatePlaceholderCases lists, per optional update field, values whose
// effect is identical to omitting the field.
var updatePlaceholderCases = []struct {
	field string
	value any
}{
	{"status", ""},
	{"status", nil},
	{"notes", ""},
	{"notes", "null"},
	{"notes", " NULL "},
	{"notes", nil},
	{"depends_on", []any{}},
	{"depends_on", nil},
	{"reasoning_effort", ""},
	{"reasoning_effort", "  "},
	{"reasoning_effort", "inherit"},
	{"reasoning_effort", " Inherit "},
	{"reasoning_effort", nil},
}

// fingerprintsAsOmitted reports whether an update setting field to value
// shares a failure fingerprint with the same update leaving field out. The
// base entry fails in the store (unknown task) and does not use field, so
// value is the only difference.
func fingerprintsAsOmitted(t *testing.T, reg *tool.Registry, field string, value any) bool {
	t.Helper()
	omitted := map[string]any{"id": 99, "notes": "real note"}
	if field == "notes" {
		omitted = map[string]any{"id": 99, "status": "done"}
	}
	with := maps.Clone(omitted)
	with[field] = value
	call := func(entry map[string]any) string { return mustJSON(t, map[string]any{"update": []any{entry}}) }
	return thirdCallParked(t, reg, "task_list", call(with), call(omitted))
}

func TestTaskTool_EveryUpdatePlaceholderFingerprintsAsOmitted(t *testing.T) {
	t.Parallel()
	for _, tc := range updatePlaceholderCases {
		t.Run(fmt.Sprintf("%s=%#v", tc.field, tc.value), func(t *testing.T) {
			t.Parallel()
			if !fingerprintsAsOmitted(t, newDependentTaskHarness(t).reg, tc.field, tc.value) {
				t.Errorf("%s: %#v should fingerprint as the omitted field", tc.field, tc.value)
			}
		})
	}
}

func TestTaskTool_EveryPlaceholderOnlyEntryLetsSiblingApply(t *testing.T) {
	t.Parallel()
	for _, tc := range updatePlaceholderCases {
		t.Run(fmt.Sprintf("%s=%#v", tc.field, tc.value), func(t *testing.T) {
			t.Parallel()
			h := newDependentTaskHarness(t)
			res := h.update(t,
				map[string]any{"id": 2, tc.field: tc.value},
				map[string]any{"id": 1, "status": "in_progress"},
			)
			if res.IsError {
				t.Fatalf("the sibling update should apply: %s", res.FullOutput)
			}
			if got := taskByID(t, h.store, 1).Status; got != taskpkg.TaskInProgress {
				t.Fatalf("task 1 status = %q, want in_progress", got)
			}
		})
	}
}

// A live session prepares a call (schema gate, argument repair) before
// dispatch. Placeholders the schema rejects, or that enum repair strips to a
// bare id, must still be skipped there, so the real sibling applies.
func TestTaskTool_PreparedPlaceholderOnlyEntriesLetSiblingApply(t *testing.T) {
	t.Parallel()
	for name, placeholders := range map[string][]any{
		"notes null":        {map[string]any{"id": 2, "notes": nil}},
		"status empty":      {map[string]any{"id": 2, "status": ""}},
		"status null":       {map[string]any{"id": 2, "status": nil}},
		"effort null":       {map[string]any{"id": 2, "reasoning_effort": nil}},
		"notes and status":  {map[string]any{"id": 2, "notes": nil, "status": ""}},
		"two placeholders":  {map[string]any{"id": 2, "notes": nil}, map[string]any{"id": 2, "status": ""}},
		"depends_on null":   {map[string]any{"id": 2, "depends_on": nil}},
		"effort whitespace": {map[string]any{"id": 2, "reasoning_effort": "  "}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newDependentTaskHarness(t)
			updates := append(slices.Clone(placeholders), map[string]any{"id": 1, "status": "in_progress"})
			registered := h.reg.Get("task_list")
			prepared := toolexec.PrepareToolCall(llm.ToolCallData{ID: "c", Name: "task_list", Arguments: json.RawMessage(mustJSON(t, map[string]any{"update": updates}))},
				registered, []string{"task_list"}, "task_list", "communicate", "")
			if prepared.PrevalErr != "" {
				t.Fatalf("preparation rejected the call: %s", prepared.PrevalErr)
			}
			res := h.reg.ExecutePreparedCall(context.Background(), nil, prepared.Call)
			if res.IsError {
				t.Fatalf("the sibling update should apply: %s", res.FullOutput)
			}
			if got := taskByID(t, h.store, 1).Status; got != taskpkg.TaskInProgress {
				t.Fatalf("task 1 status = %q, want in_progress", got)
			}
		})
	}
}

// Values that change something keep their own fingerprint and apply:
// reasoning_effort "none" and "null" both turn thinking off.
func TestTaskTool_MeaningfulEffortIsNotAPlaceholder(t *testing.T) {
	t.Parallel()
	for _, effort := range []string{"none", "null", "high"} {
		t.Run(effort, func(t *testing.T) {
			t.Parallel()
			h := newDependentTaskHarness(t)
			if fingerprintsAsOmitted(t, h.reg, "reasoning_effort", effort) {
				t.Errorf("reasoning_effort %q must keep its own fingerprint", effort)
			}
			if res := h.update(t, map[string]any{"id": 1, "reasoning_effort": effort}); res.IsError {
				t.Fatalf("update: %s", res.FullOutput)
			}
			want := effort
			if effort == "null" {
				want = "none"
			}
			if got := taskByID(t, h.store, 1).ReasoningEffort; got != want {
				t.Fatalf("reasoning_effort = %q, want %q", got, want)
			}
		})
	}
}

// thirdCallParked runs a, b, then a again through reg against missing task 99.
// The breaker parks the third call only when
// a and b share a failure fingerprint, so the result says whether they do.
func thirdCallParked(t *testing.T, reg *tool.Registry, name, a, b string) bool {
	t.Helper()
	exec := func(args string) tool.ExecResult {
		return reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{ID: "c", Name: name, Arguments: json.RawMessage(args)})
	}
	for i, args := range []string{a, b} {
		res := exec(args)
		if !res.IsError || res.PrevalOnly || res.BreakerParked || !strings.Contains(res.FullOutput, "99") {
			t.Fatalf("call %d (%s) should fail in the executor for task 99: %s", i+1, args, res.FullOutput)
		}
	}
	return exec(a).BreakerParked
}

// An update made only of placeholders fails in the tool, so the breaker
// records it under the normalized fingerprint: repeating it with different
// placeholders still parks the third call.
func TestTaskTool_RepeatedPlaceholderOnlyUpdateIsParked(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	for i, entry := range []map[string]any{
		{"id": 2, "depends_on": []any{}},
		{"id": 2, "depends_on": nil},
	} {
		res := h.update(t, entry)
		if !res.IsError || res.BreakerParked || !strings.Contains(res.FullOutput, "[0]") {
			t.Fatalf("call %d should fail in the tool and explain [0]: %s", i+1, res.FullOutput)
		}
	}
	if res := h.update(t, map[string]any{"id": 2, "notes": ""}); !res.BreakerParked {
		t.Fatalf("third placeholder-only update should be parked: %s", res.FullOutput)
	}
}

// A present add of the wrong type is not treated as absent: its own type
// error surfaces.
func TestTaskTool_WrongTypedAddSurfacesBesidePlaceholderUpdate(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	res := h.call(t, map[string]any{
		"add":    "oops",
		"update": []any{map[string]any{"id": 2, "depends_on": []any{}}},
	})
	if !res.IsError || !strings.Contains(res.FullOutput, "/add") {
		t.Fatalf("the add type error should surface: %s", res.FullOutput)
	}
}

// Only placeholders fold. [0] clears, add entries have no placeholder
// contract, and a tool without task_list's normalizer folds nothing.
func TestTaskTool_NonPlaceholderFieldsKeepTheirFingerprint(t *testing.T) {
	t.Parallel()
	h := newDependentTaskHarness(t)
	if thirdCallParked(t, h.reg, "task_list",
		`{"update":[{"id":99,"status":"done","depends_on":[0]}]}`,
		`{"update":[{"id":99,"status":"done"}]}`) {
		t.Error("depends_on: [0] must not fingerprint as omitted")
	}
	if thirdCallParked(t, h.reg, "task_list",
		`{"add":[{"type":"fix","description":"a","prompt":"p","depends_on":[99]},{"type":"fix","description":"b","prompt":"p","depends_on":[]}]}`,
		`{"add":[{"type":"fix","description":"a","prompt":"p","depends_on":[99]},{"type":"fix","description":"b","prompt":"p"}]}`) {
		t.Error("an add entry's depends_on: [] must keep its own fingerprint")
	}
	other := *h.reg.Get("task_list")
	other.Definition.Name = "other_tool"
	other.NormalizeArgs = nil
	if err := h.reg.Register(other); err != nil {
		t.Fatalf("register: %v", err)
	}
	if thirdCallParked(t, h.reg, "other_tool",
		`{"update":[{"id":99,"depends_on":[]}]}`,
		`{"update":[{"id":99}]}`) {
		t.Error("another tool's depends_on: [] must not fold")
	}
}
