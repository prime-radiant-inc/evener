package agent

import (
	"testing"
)

// TestNewSubagentManager_DefaultLimit covers the default limit.
func TestNewSubagentManager_DefaultLimit(t *testing.T) {
	t.Parallel()
	var cfg SessionConfig
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != defaultMaxRetainedTerminal {
		t.Fatalf("limit = %d, want %d", cfg.MaxRetainedTerminal, defaultMaxRetainedTerminal)
	}
}

// TestNewSubagentManager_CustomLimit covers the custom limit.
func TestNewSubagentManager_CustomLimit(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{MaxRetainedTerminal: 100}
	cfg.applyDefaults()
	if cfg.MaxRetainedTerminal != 100 {
		t.Fatalf("limit = %d, want 100", cfg.MaxRetainedTerminal)
	}
}

// TestSubagentManager_HasRunningChildren covers every liveness state the
// idle-release pre-gate probes: a restored-idle record has no runner channel
// and must read as quiet (nil done is the steady state, not liveness), an
// open runner is busy, a closed runner is quiet, the running/driving/finalizing
// flags are busy even with a closed channel, and a pending reconstruction is
// busy even with no records at all.
func TestSubagentManager_HasRunningChildren(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	if m.hasRunningChildren() {
		t.Fatal("empty manager reported busy")
	}

	// A restored-idle record: no runner channel ever assigned.
	m.track(&subagent{id: "restored-idle"})
	if m.hasRunningChildren() {
		t.Fatal("restored-idle record (nil done) reported busy; nil done is the steady state, not liveness")
	}

	// A finished runner reads quiet.
	closed := make(chan struct{})
	close(closed)
	m.track(&subagent{id: "finished", done: closed})
	if m.hasRunningChildren() {
		t.Fatal("closed runner reported busy")
	}

	// An executing runner reads busy.
	m.track(&subagent{id: "running", done: make(chan struct{})})
	if !m.hasRunningChildren() {
		t.Fatal("open runner reported quiet")
	}
	m.remove("running")

	// Drive and finalization flags read busy even with the runner closed.
	m.track(&subagent{id: "driving", done: closed, driving: true})
	if !m.hasRunningChildren() {
		t.Fatal("driving record reported quiet")
	}
	m.remove("driving")
	m.track(&subagent{id: "finalizing", done: closed, finalizing: true})
	if !m.hasRunningChildren() {
		t.Fatal("finalizing record reported quiet")
	}
	m.remove("finalizing")

	// A pending reconstruction reads busy even with no records at all.
	if _, _, leader, err := m.beginReconstruction("being-restored"); !leader || err != nil {
		t.Fatalf("beginReconstruction = leader:%v err:%v", leader, err)
	}
	if !m.hasRunningChildren() {
		t.Fatal("pending reconstruction reported quiet")
	}
}

// TestSubagentManager_Sessions covers the sessions accessor.
func TestSubagentManager_Sessions_Empty(t *testing.T) {
	t.Parallel()
	m := newSubagentManager(nil)
	sessions := m.sessions()
	if len(sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %d", len(sessions))
	}
}
