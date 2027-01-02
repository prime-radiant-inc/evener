package toolexec

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/llm"
)

func newRepairRegistry(t *testing.T, defs ...llm.ToolDefinition) *tool.Registry {
	t.Helper()
	reg := tool.NewRegistry()
	for _, def := range defs {
		if err := reg.Register(tool.RegisteredTool{
			Definition: def,
			Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
				return "ok", nil
			},
		}); err != nil {
			t.Fatalf("register %s: %v", def.Name, err)
		}
	}
	return reg
}

func TestChangeStringsEncodeKindFieldAndDetail(t *testing.T) {
	t.Parallel()
	got := ChangeStrings([]repair.Change{{Kind: repair.ChangeKind("fixture"), Field: "x", Detail: "y"}})
	if len(got) != 1 || got[0] != "fixture:x:y" {
		t.Fatalf("ChangeStrings = %q, want kind:field:detail", got)
	}
}
