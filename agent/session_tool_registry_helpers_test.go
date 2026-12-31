package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// Every registry built for one set of definitions is its own copy, whether it
// was the first (which fills the cache) or came from the cache.
func TestProfileToolRegistriesForTheSameDefinitionsAreIndependent(t *testing.T) {
	defs := []llm.ToolDefinition{{Name: "registry_isolation_probe", Parameters: map[string]any{"type": "object"}}}
	for i := range 3 {
		reg, err := newProfileToolRegistryForDefs(defs)
		if err != nil {
			t.Fatal(err)
		}
		if reg.Get("registry_isolation_probe") == nil {
			t.Fatalf("registry %d lost the tool an earlier registry removed", i)
		}
		reg.Remove("registry_isolation_probe")
	}
}

// A malformed profile tool definition fails profile registry construction
// rather than silently omitting the placeholder tool.
func TestProfileToolRegistryRejectsInvalidDefinition(t *testing.T) {
	t.Parallel()
	_, err := newProfileToolRegistryForDefs([]llm.ToolDefinition{{
		Name:        "invalid tool name",
		Description: "invalid profile definition",
		Parameters:  map[string]any{"type": "object"},
	}})
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("newProfileToolRegistryForDefs error = %v, want *llm.ConfigurationError", err)
	}
}

func TestSkippedToolResultCarriesTheReasonAndIdentity(t *testing.T) {
	call := llm.ToolCallData{ID: "skipped", Name: "probe"}
	reason := errors.New("injected-skip-reason")
	got := skippedToolResult(call, reason)
	if !got.IsError || got.CallID != call.ID || got.ToolName != call.Name || !strings.Contains(got.Output, reason.Error()) {
		t.Fatalf("skipped result = %#v, want an error for the call naming its reason", got)
	}
}

// A hook's updatedInput overlays the call's own arguments; the rest are kept.
func TestApplyUpdatedToolInputMergesIntoTheOriginalArguments(t *testing.T) {
	call := llm.ToolCallData{Arguments: json.RawMessage(`{"before":"kept","both":"old"}`)}
	if err := applyUpdatedToolInput(&call, tool.RegisteredTool{}, map[string]any{"after": "added", "both": "new"}); err != nil {
		t.Fatal(err)
	}
	var merged map[string]any
	if err := json.Unmarshal(call.Arguments, &merged); err != nil || merged["before"] != "kept" || merged["after"] != "added" || merged["both"] != "new" {
		t.Fatalf("merged arguments = %s (%v)", call.Arguments, err)
	}
}

func TestChildSessionSharesItsSpawnedTaskStore(t *testing.T) {
	dir := t.TempDir()
	shared := taskpkg.NewTaskStore(dir, "owner")
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.spawn.sharedTaskStore = shared
	child := newSession(t, withConfig(cfg))
	if child.getOrCreateTaskStore() != shared {
		t.Fatal("the child created its own task store instead of using the shared one")
	}
	if _, err := shared.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "shared", Prompt: "shared"}}); err != nil {
		t.Fatal(err)
	}
	if tasks := child.Tasks(); len(tasks) != 1 || tasks[0].Description != "shared" {
		t.Fatalf("child tasks = %#v, want the shared store's task", tasks)
	}
}

// regTool builds a RegisteredTool with a no-op executor so registration succeeds.
func regTool(def llm.ToolDefinition) tool.RegisteredTool {
	return tool.RegisteredTool{
		Definition: def,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}
}

// prepareNamedCall prepares call against its own registered tool under the
// session's ordinary result tool and empty finish reason.
func prepareNamedCall(call llm.ToolCallData, registered *tool.RegisteredTool) toolexec.PrepareResult {
	return toolexec.PrepareToolCall(call, registered, []string{call.Name}, call.Name, "communicate", "")
}
