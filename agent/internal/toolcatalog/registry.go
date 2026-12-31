package toolcatalog

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

var (
	profileToolRegistryCacheMu sync.Mutex
	profileToolRegistryCache   = map[string]*tool.Registry{}
)

// NewProfileToolRegistry builds a tool registry seeded with the profile's
// canonical tool definitions and placeholder executors; registerCoreTools wires
// the real executors afterward. The registry is keyed by canonical tool names —
// provider-specific renaming is applied only when advertising tools to the
// model (see rebuildToolDefsCache). A definition the registry rejects returns
// an error rather than leaving its placeholder absent.
func NewProfileToolRegistry(p *provider.Profile) (*tool.Registry, error) {
	if p == nil {
		return tool.NewRegistry(), nil
	}
	return NewProfileToolRegistryForDefs(p.ToolDefinitions())
}

func NewProfileToolRegistryForDefs(defs []llm.ToolDefinition) (*tool.Registry, error) {
	key, cacheable := profileToolRegistryCacheKey(defs)
	if !cacheable {
		return BuildProfileToolRegistry(defs)
	}

	profileToolRegistryCacheMu.Lock()
	defer profileToolRegistryCacheMu.Unlock()
	if cached := profileToolRegistryCache[key]; cached != nil {
		return cached.Clone(), nil
	}
	reg, err := BuildProfileToolRegistry(defs)
	if err != nil {
		return nil, err
	}
	profileToolRegistryCache[key] = reg.Clone()
	return reg, nil
}

func profileToolRegistryCacheKey(defs []llm.ToolDefinition) (string, bool) {
	b, err := json.Marshal(defs)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func BuildProfileToolRegistry(defs []llm.ToolDefinition) (*tool.Registry, error) {
	reg := tool.NewRegistry()
	for _, td := range defs {
		if err := reg.Register(tool.RegisteredTool{
			Definition: td,
			OmitIntent: td.Name == "communicate",
			Exec:       profilePlaceholderExecutor,
		}); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// profilePlaceholderExecutor is the executor BuildProfileToolRegistry installs
// on every profile definition it seeds. registerCoreTools replaces each seeded
// definition with the real handler; a definition still carrying this executor
// was never wired. It is a named function, not a closure, so tests can identify
// it by symbol without invoking a real tool.
func profilePlaceholderExecutor(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
	return nil, errors.New("tool executor not wired")
}
