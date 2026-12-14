package agent

import (
	"path/filepath"
	"testing"
)

func TestSubagentSessionStartCarriesRegisteredTools(t *testing.T) {
	session := newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
		spawn:            spawnConfig{parentSessionID: "parent-session"},
	}))
	start := queuedSessionStart(t, session)

	registered := session.reg.Names()
	if len(start.Tools) != len(registered) {
		t.Fatalf("session start tools = %d, want %d: %+v", len(start.Tools), len(registered), start.Tools)
	}
	got := make(map[string]string, len(start.Tools))
	for _, tool := range start.Tools {
		if tool.Name == "" || tool.Source == "" {
			t.Fatalf("session start tool = %+v, want name and source", tool)
		}
		got[tool.Name] = tool.Source
	}
	for _, name := range registered {
		source, ok := got[name]
		if !ok {
			t.Fatalf("session start tools missing %q: %+v", name, start.Tools)
		}
		if session.coreToolNames[name] && source != "core" {
			t.Fatalf("core tool %q source = %q, want core", name, source)
		}
	}
}

func TestRootSessionStartOmitsToolInventory(t *testing.T) {
	session := newSession(t)
	start := queuedSessionStart(t, session)
	if start.Tools != nil {
		t.Fatalf("root session start tools = %+v, want nil; roots read the envelope", start.Tools)
	}
}
