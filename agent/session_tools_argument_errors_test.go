package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/tool/repair"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// The ACP server passes a client's arguments to these decoders without a schema
// check, so the decoders refuse the malformed shapes themselves.
func TestDecodeTaskListArgsRejectsMalformedArguments(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"add entry that is not an object":    {"add": []any{"bad"}},
		"update entry that is not an object": {"update": []any{"bad"}},
		"retired action argument":            {"action": "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			if adds, updates, err := DecodeTaskListArgs(args, false); err == nil {
				t.Fatalf("accepted %#v as adds %#v and updates %#v", args, adds, updates)
			}
		})
	}
}

func TestDecodeMemoryEditsRejectsANonBooleanReplaceAll(t *testing.T) {
	args := map[string]any{"edits": []any{map[string]any{"old_string": "a", "new_string": "b", "replace_all": "yes"}}}
	if edits, err := DecodeMemoryEdits(args); err == nil {
		t.Fatalf("accepted a non-boolean replace_all as %#v", edits)
	}
}

func TestFormatTaskUpdatesNamesTheIDOfAnUpdateWithoutAStatus(t *testing.T) {
	if got := formatTaskUpdates([]taskpkg.TaskUpdate{{ID: 7}}); got != "7" {
		t.Fatalf("statusless update = %q, want its id", got)
	}
}

func TestPrepareToolCallForAnUnknownToolSynthesizesAnIDAndReportsTheError(t *testing.T) {
	call := llm.ToolCallData{Arguments: []byte(`{"x":1}`)}
	got := prepareToolCall(call, nil, []string{"known"}, "missing", "communicate", "")
	if got.Call.ID == "" {
		t.Fatal("a call without an id was left without one")
	}
	if got.PrevalErr == "" {
		t.Fatal("an unknown tool produced no error for the model")
	}
}

func TestChangeStringsEncodeKindFieldAndDetail(t *testing.T) {
	got := changeStrings([]repair.Change{{Kind: repair.ChangeKind("fixture"), Field: "x", Detail: "y"}})
	if len(got) != 1 || got[0] != "fixture:x:y" {
		t.Fatalf("changeStrings = %q, want kind:field:detail", got)
	}
}
