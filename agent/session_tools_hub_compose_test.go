package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// A Manager session composes its job_watch wrapper once per tool-set rebuild.
// The wrapper's ordinary-branch availability must be decided at that compose
// time, like the read and input tools beside it, so a concurrent registry or
// profile rebuild cannot flip a tool call's branch after the model has
// resolved it.
func TestManagerJobWatchOrdinaryBranchDecidedAtCompose(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter()
	adapter.script("root", func(llm.Request) llm.Response { return agenttest.FinalResponse("idle") })
	root := newManagerPromptRoot(t, adapter, func(cfg *SessionConfig) { cfg.Manager = true })

	stub := tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "job_watch",
			Description: "stub ordinary job_watch",
			Parameters:  map[string]any{"properties": map[string]any{}},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return "stub ordinary job_watch ran", nil
		},
	}
	root.mu.Lock()
	root.reg.Remove("job_watch")
	if err := root.reg.Register(stub); err != nil {
		root.mu.Unlock()
		t.Fatal(err)
	}
	stubCopy := stub
	root.hubOrdinary = map[string]*tool.RegisteredTool{"job_watch": &stubCopy}
	root.rebuildToolDefsCache()
	held := *root.reg.Get("job_watch")
	// The runtime mutation the compose/execution gap exposes: the ordinary
	// tool disappears while the previously composed wrapper is still callable.
	root.reg.Remove("job_watch")
	root.hubOrdinary = nil
	root.rebuildToolDefsCache()
	root.mu.Unlock()

	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	got, err := held.Exec(context.Background(), env, map[string]any{})
	if err != nil {
		t.Fatalf("held wrapper should dispatch to its composed ordinary tool, got error: %v", err)
	}
	if got != "stub ordinary job_watch ran" {
		t.Fatalf("held wrapper result = %v, want the composed ordinary tool's result", got)
	}
}

// cloneToolParams copies a registered tool's parameter schema into a plain
// map the composed definition can edit without aliasing the registration, and
// a schema that cannot survive the copy round-trip is reported rather than
// silently composed as an empty one.
func TestCloneToolParams(t *testing.T) {
	t.Parallel()
	base := map[string]any{
		"type":       "object",
		"properties": map[string]any{"ref": map[string]any{"type": "string"}},
		"required":   []string{"ref"},
	}
	clone, err := cloneToolParams(base)
	if err != nil {
		t.Fatalf("cloneToolParams: %v", err)
	}
	// The clone is deep: editing it leaves the registered schema untouched.
	props := clone["properties"].(map[string]any)
	props["hub"] = map[string]any{"type": "object"}
	if _, alias := base["properties"].(map[string]any)["hub"]; alias {
		t.Fatal("editing the clone changed the registered schema")
	}
	if _, err := cloneToolParams(map[string]any{"unmarshalable": make(chan int)}); err == nil {
		t.Fatal("a schema holding a value json cannot encode cloned without error")
	}
	if _, err := cloneToolParams([]string{"not", "an", "object"}); err == nil {
		t.Fatal("a non-object schema cloned without error")
	}
}

// withStrictOff pins the composed adapters' contract: the Manager schema's
// optional and mutually exclusive branches must not be strictified.
func TestWithStrictOff(t *testing.T) {
	t.Parallel()
	def := withStrictOff(llm.ToolDefinition{Name: "hub_branch_tool", Parameters: map[string]any{"type": "object"}})
	if def.Name != "hub_branch_tool" {
		t.Fatalf("withStrictOff lost the definition: %+v", def)
	}
	if def.Strict == nil || *def.Strict {
		t.Fatal("composed definition must carry an explicit non-strict flag")
	}
}
