package agent

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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

func TestRestoredSubagentSessionStartCarriesRegisteredTools(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		ID: "02wMz5Txv1C3Hut0M8GCeB", ProfileID: "openai", Model: "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(restored.Close)
	start := queuedSessionStart(t, restored)
	if len(start.Tools) == 0 {
		t.Fatalf("restored subagent session start tools = %+v, want its inventory", start.Tools)
	}
}

func TestRootSessionStartOmitsToolInventory(t *testing.T) {
	session := newSession(t)
	start := queuedSessionStart(t, session)
	if start.Tools != nil {
		t.Fatalf("root session start tools = %+v, want nil; roots read the envelope", start.Tools)
	}
}
