package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func TestS3Cov_ToolDefinitions(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	defs := s.ToolDefinitions()
	if len(defs) == 0 {
		t.Fatal("expected some advertised tool definitions")
	}
	// The returned slice must be a copy — mutating it must not affect the cache.
	defs[0] = llm.ToolDefinition{Name: "clobbered"}
	again := s.ToolDefinitions()
	if again[0].Name == "clobbered" {
		t.Fatal("ToolDefinitions must return a defensive copy")
	}
}

func TestS3Cov_JobToolResultMaxChars(t *testing.T) {
	t.Parallel()
	if got := jobToolResultMaxChars(nil, "job_status"); got != jobToolResultDefaultMaxChar {
		t.Fatalf("nil reg => %d", got)
	}
	reg := tool.NewRegistry()
	// Unregistered tool → default.
	if got := jobToolResultMaxChars(reg, "nope"); got != jobToolResultDefaultMaxChar {
		t.Fatalf("unregistered => %d", got)
	}
}

func TestS3Cov_ShellToolResultMaxChars(t *testing.T) {
	t.Parallel()
	if got := shellToolResultMaxChars(nil); got != shellToolResultDefaultMaxChars {
		t.Fatalf("nil reg => %d", got)
	}
	reg := tool.NewRegistry()
	if got := shellToolResultMaxChars(reg); got != shellToolResultDefaultMaxChars {
		t.Fatalf("unregistered => %d", got)
	}
}

func TestS3Cov_SessionJobManager_Nil(t *testing.T) {
	t.Parallel()
	if _, err := sessionJobManager(nil); err == nil {
		t.Fatal("expected error for nil session")
	}
	if _, err := sessionJobManager(&Session{}); err == nil {
		t.Fatal("expected error for session without job manager")
	}
}
