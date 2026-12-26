package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func TestNewProfileToolRegistryWithoutAProfileIsAnEmptyRegistry(t *testing.T) {
	reg := newProfileToolRegistry(nil)
	if reg == nil {
		t.Fatal("registry for a missing profile is nil")
	}
	if names := reg.Names(); len(names) != 0 {
		t.Fatalf("registry for a missing profile holds %v", names)
	}
}

// A definition that cannot be marshaled has no cache key, so building its
// registry leaves the shared cache untouched.
func TestProfileToolRegistryForUnmarshalableDefinitionsIsNotCached(t *testing.T) {
	defs := []llm.ToolDefinition{{Name: "bad", Parameters: map[string]any{"bad": func() {}}}}
	if _, cacheable := profileToolRegistryCacheKey(defs); cacheable {
		t.Fatal("an unmarshalable definition produced a cache key")
	}
	cacheSize := func() int {
		profileToolRegistryCacheMu.Lock()
		defer profileToolRegistryCacheMu.Unlock()
		return len(profileToolRegistryCache)
	}
	before := cacheSize()
	if reg := newProfileToolRegistryForDefs(defs); reg == nil {
		t.Fatal("no registry built for an uncacheable definition")
	}
	if after := cacheSize(); after != before {
		t.Fatalf("shared registry cache grew from %d to %d entries", before, after)
	}
}

// Every registry built for one set of definitions is its own copy, whether it
// was the first (which fills the cache) or came from the cache.
func TestProfileToolRegistriesForTheSameDefinitionsAreIndependent(t *testing.T) {
	defs := []llm.ToolDefinition{{Name: "registry_isolation_probe", Parameters: map[string]any{"type": "object"}}}
	for i := range 3 {
		reg := newProfileToolRegistryForDefs(defs)
		if reg.Get("registry_isolation_probe") == nil {
			t.Fatalf("registry %d lost the tool an earlier registry removed", i)
		}
		reg.Remove("registry_isolation_probe")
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

func TestApplyUpdatedToolInput(t *testing.T) {
	registered := tool.RegisteredTool{}
	t.Run("nothing to apply", func(t *testing.T) {
		call := llm.ToolCallData{Arguments: json.RawMessage(`{"kept":1}`)}
		if err := applyUpdatedToolInput(nil, registered, map[string]any{"x": 1}); err != nil {
			t.Fatal(err)
		}
		if err := applyUpdatedToolInput(&call, registered, nil); err != nil {
			t.Fatal(err)
		}
		if string(call.Arguments) != `{"kept":1}` {
			t.Fatalf("arguments changed without an update: %s", call.Arguments)
		}
	})
	t.Run("merges into the original arguments", func(t *testing.T) {
		call := llm.ToolCallData{Arguments: json.RawMessage(`{"before":"kept"}`)}
		if err := applyUpdatedToolInput(&call, registered, map[string]any{"after": "added"}); err != nil {
			t.Fatal(err)
		}
		var merged map[string]any
		if err := json.Unmarshal(call.Arguments, &merged); err != nil || merged["before"] != "kept" || merged["after"] != "added" {
			t.Fatalf("merged arguments = %s (%v)", call.Arguments, err)
		}
	})
	for _, tc := range []struct {
		name    string
		args    string
		updated map[string]any
	}{
		{"malformed original arguments", `{`, map[string]any{"after": "added"}},
		{"update that cannot be marshaled", `{"before":"kept"}`, map[string]any{"after": func() {}}},
	} {
		t.Run(tc.name+" are rejected unchanged", func(t *testing.T) {
			call := llm.ToolCallData{Arguments: json.RawMessage(tc.args)}
			if err := applyUpdatedToolInput(&call, registered, tc.updated); err == nil {
				t.Fatal("update was accepted")
			}
			if string(call.Arguments) != tc.args {
				t.Fatalf("a rejected update changed the arguments to %s", call.Arguments)
			}
		})
	}
}

func TestAppendCanceledToolResults(t *testing.T) {
	t.Run("no calls records nothing", func(t *testing.T) {
		s := newSession(t)
		before := len(sessionHistory(s))
		s.appendCanceledToolResults(nil, nil, nil)
		if after := len(sessionHistory(s)); after != before {
			t.Fatalf("history grew by %d turns for an empty round", after-before)
		}
	})
	t.Run("a missing error is a cancellation", func(t *testing.T) {
		s := newSession(t)
		s.appendCanceledToolResults([]llm.ToolCallData{{ID: "c", Name: "x"}}, nil, nil)
		if r := lastToolResults(t, s)["c"]; r == nil || !r.IsError {
			t.Fatalf("canceled call result = %#v, want a recorded error", r)
		}
	})
}

func TestNormalizeRegistryToolDefinitionTypesPartialSchemas(t *testing.T) {
	partial := normalizeRegistryToolDefinition(llm.ToolDefinition{Parameters: map[string]any{"properties": map[string]any{"a": 1}}})
	if partial.Parameters["type"] != "object" {
		t.Fatalf("partial schema = %#v, want an object type", partial.Parameters)
	}
	if _, ok := partial.Parameters["properties"]; !ok {
		t.Fatalf("partial schema = %#v, want a properties member", partial.Parameters)
	}
	typed := llm.ToolDefinition{Parameters: map[string]any{"type": "array"}}
	if got := normalizeRegistryToolDefinition(typed); got.Parameters["type"] != "array" {
		t.Fatalf("typed schema = %#v, want it kept", got.Parameters)
	}
	if got := normalizeRegistryToolDefinition(llm.ToolDefinition{}); got.Parameters != nil {
		t.Fatalf("definition without parameters = %#v, want none added", got.Parameters)
	}
}

func TestToolDepsSkillLookupMissesUnknownSkills(t *testing.T) {
	s := newSession(t)
	if _, ok := newToolDeps(s).skill("no-such-skill"); ok {
		t.Fatal("an unknown skill was found")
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
