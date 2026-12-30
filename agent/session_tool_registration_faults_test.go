package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// A registration rejected for a built-in tool must fail session construction
// rather than leaving the session silently without that tool.
func TestCoreToolRegistrationFailuresReachSessionConstruction(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"edit_file", "list_dir", "apply_patch",
		"job_status", "read_transcript",
		"ask_user", "use_skill", "compact_context", "update_goal",
		"notes_agent_set", "urls_add", "urls_remove", "notes_read",
		"task_list", "web_fetch", "doctor_evener", "manage_worktree",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := minimalTestSessionConfig(t)
			seen := false
			cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
				if rt.Definition.Name == name {
					seen = true
					rt.Definition.Name = "invalid tool name"
				}
				return reg.Register(rt)
			}
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
			if sess != nil {
				sess.Close()
			}
			if !seen {
				t.Fatalf("registration of %q did not reach the session's registration seam", name)
			}
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
				t.Fatalf("NewSession error for rejected %q = %v, want *llm.ConfigurationError", name, err)
			}
		})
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

// A failed dispose-only manage_worktree replacement fails session construction
// rather than leaving the full worktree surface in place.
func TestDisposeOnlyWorktreeRegistrationFailureReachesSessionConstruction(t *testing.T) {
	t.Parallel()
	bin := intg_buildMCPServer(t)
	marker := filepath.Join(t.TempDir(), "exited.marker")
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.isolation = "worktree"
	cfg.spawn.delegationAllowance = 1
	cfg.MCPInline = []string{"intgsvc:" + bin + " " + marker}
	registrations := 0
	cfg.testOnly.registerTool = func(reg *tool.Registry, rt tool.RegisteredTool) error {
		if rt.Definition.Name == "manage_worktree" {
			registrations++
			if registrations == 2 {
				rt.Definition.Name = "invalid tool name"
			}
		}
		return reg.Register(rt)
	}
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
	if sess != nil {
		sess.Close()
	}
	if registrations != 2 {
		t.Fatalf("manage_worktree registered %d times, want the dispose-only replacement to be attempted", registrations)
	}
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("NewSession error for rejected dispose-only manage_worktree = %v, want *llm.ConfigurationError", err)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("MCP server exit marker %s missing after synchronous cleanup: %v", marker, statErr)
	}
}
