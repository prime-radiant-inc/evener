package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/internal/bundled"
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
			if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
				t.Fatalf("NewSession error for rejected %q = %v, want *llm.ConfigurationError", name, err)
			}
		})
	}
}

// Read_file-only sessions are told to load a bundled skill by reading its
// advertised bundled:// SKILL.md path. That path has no filesystem location, so
// read_file must serve the embedded file with ordinary read_file semantics.
func TestReadFileServesAdvertisedBundledSkill(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")
	if s.reg.Get("use_skill") != nil {
		t.Fatal("use_skill is still registered")
	}

	const source = "bundled://building-js-workbenches/SKILL.md"
	wantBytes, err := fs.ReadFile(bundled.Skills(), "building-js-workbenches/SKILL.md")
	if err != nil {
		t.Fatalf("reading embedded skill: %v", err)
	}
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if want, _, err := execenv.RenderTextReadRich(source, wantBytes, nil, nil); err != nil {
		t.Fatalf("rendering embedded skill: %v", err)
	} else if res.Output != want {
		t.Fatalf("read_file(%s) output = %q, want %q", source, res.Output, want)
	}

	offset, limit := 1, 5
	window := s3cov_exec(t, s, "read_file", fmt.Sprintf(`{"file_path":%q,"offset":%d,"limit":%d}`, source, offset, limit))
	if window.IsError {
		t.Fatalf("read_file(%s, offset=%d, limit=%d): %s", source, offset, limit, window.Output)
	}
	wantWindow, wantMeta, err := execenv.RenderTextReadRich(source, wantBytes, &offset, &limit)
	if err != nil {
		t.Fatalf("rendering embedded skill window: %v", err)
	}
	if window.Output != wantWindow {
		t.Fatalf("read_file(%s, offset=%d, limit=%d) output = %q, want %q", source, offset, limit, window.Output, wantWindow)
	}
	if window.ReadStartLine != 1 || window.ReadEndLine != 5 {
		t.Fatalf("read_file(%s) lines = %d-%d, want 1-5", source, window.ReadStartLine, window.ReadEndLine)
	}
	if window.ReadStartLine != wantMeta.StartLine || window.ReadEndLine != wantMeta.EndLine {
		t.Fatalf("read_file(%s) lines = %d-%d, renderer lines = %d-%d", source, window.ReadStartLine, window.ReadEndLine, wantMeta.StartLine, wantMeta.EndLine)
	}
	sv, ok := window.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("read_file(%s) StructuredValue = %T, want map[string]any", source, window.StructuredValue)
	}
	if sv["start_line"] != 1 || sv["end_line"] != 5 {
		t.Fatalf("read_file(%s) structured lines = %v-%v, want 1-5", source, sv["start_line"], sv["end_line"])
	}

	// The launch prompt omits auto-disclosed guide skills, so their paths are
	// not advertised and stay outside read_file's bundled source access.
	guide := s3cov_exec(t, s, "read_file", `{"file_path":"bundled://using-code-mode/SKILL.md"}`)
	if !guide.IsError {
		t.Fatalf("read_file served an unadvertised bundled guide: %q", guide.Output)
	}
}

// A bundled skill's advertised directory also covers its companion docs. A
// read_file-only session cannot call use_skill, so the same fallback serves
// those embedded files and still rejects paths outside the skill directory.
func TestReadFileServesAdvertisedBundledCompanionDoc(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.reg.Remove("use_skill")

	const source = "bundled://doctoring-evener/references/data-model.md"
	wantBytes, err := fs.ReadFile(bundled.Skills(), "doctoring-evener/references/data-model.md")
	if err != nil {
		t.Fatalf("reading embedded companion doc: %v", err)
	}
	res := s3cov_exec(t, s, "read_file", `{"file_path":"`+source+`"}`)
	if res.IsError {
		t.Fatalf("read_file(%s): %s", source, res.Output)
	}
	if want, _, err := execenv.RenderTextReadRich(source, wantBytes, nil, nil); err != nil {
		t.Fatalf("rendering embedded companion doc: %v", err)
	} else if res.Output != want {
		t.Fatalf("read_file(%s) output = %q, want %q", source, res.Output, want)
	}

	for _, bad := range []string{
		"bundled://doctoring-evener/../using-code-mode/SKILL.md",
		"bundled://doctoring-evener/references/../../using-code-mode/SKILL.md",
		"bundled://doctoring-evener/references",
		"bundled://doctoring-evener/references/missing.md",
	} {
		res := s3cov_exec(t, s, "read_file", fmt.Sprintf(`{"file_path":%q}`, bad))
		if !res.IsError {
			t.Fatalf("read_file(%s) served a rejected path: %q", bad, res.Output)
		}
	}
}
