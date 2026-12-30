package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// The minimal worktree registry carries exactly the file, worktree and
// result tools a worktree-managing delegate needs, and none of the listing,
// search or shell tools; the full registry carries all of them. A listing
// tool leaking into the minimal surface would advertise a tool the delegate
// has no environment to run.
func TestMinimalWorktreeSurfaceExcludesListingAndShellTools(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withProfile(newGeminiProfile("gemini-2.5-pro")))
	minimal := tool.NewRegistry()
	if err := registerMinimalWorktreeTools(minimal, sess); err != nil {
		t.Fatalf("registerMinimalWorktreeTools: %v", err)
	}
	full := tool.NewRegistry()
	if err := registerFileTools(full, newToolDeps(sess)); err != nil {
		t.Fatalf("registerFileTools: %v", err)
	}
	if err := registerShellTools(full, sess, newToolDeps(sess)); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(full, sess, newToolDeps(sess)); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}

	for _, name := range []string{"read_file", "write_file", "edit_file", "manage_worktree", tool.DefaultResultToolName} {
		if minimal.Get(name) == nil {
			t.Errorf("minimal surface lacks %s", name)
		}
	}
	for _, name := range []string{"list_dir", "grep", "glob", "apply_patch", "shell"} {
		if minimal.Get(name) != nil {
			t.Errorf("minimal surface must not carry %s", name)
		}
		if full.Get(name) == nil {
			t.Errorf("full surface lacks %s", name)
		}
	}
}

// A registration rejected for a listing tool fails session construction, so a
// session is never built silently without list_dir, grep, glob or apply_patch.
func TestListingToolRegistrationFailuresReachSessionConstruction(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"list_dir", "grep", "glob", "apply_patch"} {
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
			var cfgErr *llm.ConfigurationError
			if !errors.As(err, &cfgErr) {
				t.Fatalf("NewSession error for rejected %q = %v, want *llm.ConfigurationError", name, err)
			}
		})
	}
}
