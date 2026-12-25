package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func TestUpdateGoalRejectsAnUnknownStatusAndLeavesTheGoalActive(t *testing.T) {
	sess := testGoalSession(t)
	sess.getOrCreateGoalStore().Set("write a test", testGoalNow())
	if _, err := sess.reg.Get("update_goal").Exec(context.Background(), nil, map[string]any{"status": "invalid"}); err == nil {
		t.Fatal("an unknown goal status was accepted")
	}
	snap, ok := sess.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive {
		t.Fatalf("goal after a rejected update = %#v (present %v), want it still active", snap, ok)
	}
}

func TestTaskListRejectsMalformedArgumentsWithoutChangingTheList(t *testing.T) {
	for name, args := range map[string]map[string]any{
		"add entry that is not an object":    {"add": []any{"bad"}},
		"update entry that is not an object": {"update": []any{"bad"}},
		"retired action argument":            {"action": "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSession(t)
			reg := tool.NewRegistry()
			registerTaskTools(reg, newToolDeps(s))
			if _, err := reg.Get("task_list").Exec(context.Background(), nil, args); err == nil {
				t.Fatalf("task_list accepted %#v", args)
			}
			if tasks := s.Tasks(); len(tasks) != 0 {
				t.Fatalf("a rejected task_list call left tasks %#v", tasks)
			}
		})
	}
}

func TestFormatTaskUpdatesNamesTheIDOfAnUpdateWithoutAStatus(t *testing.T) {
	if got := formatTaskUpdates([]taskpkg.TaskUpdate{{ID: 7}}); got != "7" {
		t.Fatalf("statusless update = %q, want its id", got)
	}
}

func TestOffendingFieldIsEmptyForErrorsThatAreNotSchemaViolations(t *testing.T) {
	if got := offendingField(errors.New("plain")); got != "" {
		t.Fatalf("offendingField(non-schema error) = %q, want none", got)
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

func TestCanonicalNodeOutputTextFallsBackToAnEmptyObjectWhenMarshalingFails(t *testing.T) {
	got := canonicalNodeOutputTextWithMarshal(nil, func(any) ([]byte, error) { return nil, errors.New("marshal") })
	if got != "{}" {
		t.Fatalf("canonical output after a marshal failure = %q", got)
	}
}
