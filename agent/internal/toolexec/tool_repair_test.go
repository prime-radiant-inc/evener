package toolexec

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func editTool(t *testing.T) *tool.RegisteredTool {
	t.Helper()
	return newRepairRegistry(t, tool.DefEditFile()).Get("edit_file")
}

func TestPrepareToolCall_AliasesArgs(t *testing.T) {
	t.Parallel()
	et := editTool(t)
	call := llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path":"/x","old_str":"a","new_string":"b"}`)}
	res := PrepareToolCall(call, et, []string{"edit_file"}, "edit_file", "communicate", "")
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

func TestPrepareToolCall_UnknownTool(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{ID: "c1", Name: "reed_file", Arguments: json.RawMessage(`{}`)}
	res := PrepareToolCall(call, nil, []string{"read_file", "edit_file"}, "reed_file", "communicate", "")
	if res.PrevalErr == "" {
		t.Fatal("expected prevalErr for unknown tool")
	}

	// An unknown call without an ID still gets one synthesized alongside the error.
	idless := PrepareToolCall(llm.ToolCallData{Arguments: json.RawMessage(`{"x":1}`)}, nil, []string{"known"}, "missing", "communicate", "")
	if idless.Call.ID == "" {
		t.Fatal("a call without an id was left without one")
	}
	if idless.PrevalErr == "" {
		t.Fatal("an unknown tool produced no error for the model")
	}
}

func TestPrepareToolCall_EmptyArgsValidForNoRequiredTool(t *testing.T) {
	t.Parallel()
	reg := newRepairRegistry(t, tool.DefListDir())
	res := PrepareToolCall(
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
	res := PrepareToolCall(call, et, []string{"edit_file"}, "edit_file", "communicate", "")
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
	first := PrepareToolCall(llm.ToolCallData{Name: "edit_file", Arguments: args},
		et, []string{"edit_file"}, "edit_file", "communicate", "")
	second := PrepareToolCall(llm.ToolCallData{Name: "edit_file", Arguments: args},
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
	res := PrepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file", Arguments: truncated},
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
	res := PrepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file",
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
	reg := newRepairRegistry(t, tool.DefListDir())
	res := PrepareToolCall(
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
	res := PrepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path":"/x","edits":[{"old_string":"a","new_string":"b"}]}`)},
		et, []string{"edit_file"}, "edit_file", "communicate", llm.FinishReasonLength)
	if res.PrevalErr != "" {
		t.Fatalf("valid args must execute: %q", res.PrevalErr)
	}
}

// Regression guard: drives the REAL DefTaskList/DefAskUser definitions
// end-to-end through PrepareToolCall so a future schema edit that drifts the
// repair package's hand-built fixtures out of sync fails loudly here, not
// silently in the leaf package's tests.
func TestPrepareToolCall_NestedSchemaErrors_NameRealFieldAndContainer(t *testing.T) {
	t.Parallel()
	reg := newRepairRegistry(t, tool.DefTaskList(nil), tool.DefAskUser())

	t.Run("task_list update missing id", func(t *testing.T) {
		call := llm.ToolCallData{ID: "c1", Name: "task_list",
			Arguments: json.RawMessage(`{"update":[{"status":"done","notes":"x"}]}`)}
		res := PrepareToolCall(call, reg.Get("task_list"), []string{"task_list"}, "task_list", "communicate", "")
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
		res := PrepareToolCall(call, reg.Get("ask_user"), []string{"ask_user"}, "ask_user", "communicate", "")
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
		res := PrepareToolCall(call, reg.Get("task_list"), []string{"task_list"}, "task_list", "communicate", "")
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
	res := PrepareToolCall(llm.ToolCallData{ID: "c1", Name: "edit_file",
		Arguments: json.RawMessage(`{"file_path": nope}`)},
		et, []string{"edit_file"}, "edit_file", "communicate", llm.FinishReasonStop)
	if res.PrevalErr == "" || !strings.Contains(res.PrevalErr, "not valid JSON") {
		t.Fatalf("want invalid-JSON error, got: %q", res.PrevalErr)
	}
}

func TestPrepareToolCall_MissingOuterBrace(t *testing.T) {
	t.Parallel()
	reg := newRepairRegistry(t, tool.DefCommunicate())
	raw := `{"next":"send_and_end_turn","content":"OK","output":{"artifacts":[],"data":{},"message":""}`
	for _, tc := range []struct {
		name, args, finish string
		repaired, rejected bool
	}{
		{"completed", raw, "", true, false},
		{"length stopped", raw, llm.FinishReasonLength, false, true},
		{"empty object", `{}`, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := PrepareToolCall(llm.ToolCallData{ID: "c1", Name: "communicate", Arguments: json.RawMessage(tc.args)}, reg.Get("communicate"), []string{"communicate"}, "communicate", "communicate", tc.finish)
			if !tc.repaired {
				if (res.PrevalErr != "") != tc.rejected || len(res.Changes) != 0 || string(res.Call.Arguments) != tc.args {
					t.Fatalf("expected unchanged call (rejected=%t): %+v", tc.rejected, res)
				}
				return
			}
			if res.PrevalErr != "" {
				t.Fatal(res.PrevalErr)
			}
			if len(res.Changes) != 1 || res.Changes[0].Kind != repair.ChangeMissingOuterBrace {
				t.Fatalf("changes: %+v", res.Changes)
			}
			var got, want any
			if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(raw+"}"), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("arguments changed: got %#v want %#v", got, want)
			}
		})
	}
}
