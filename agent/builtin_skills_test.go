package agent

import (
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/internal/bundled"
	"primeradiant.com/evener/llm"
)

const embeddedDoctoringSkill = "doctoring-evener"

func TestBundledSkills_HasSkillDirectories(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(bundled.Skills(), ".")
	if err != nil {
		t.Fatalf("ReadDir bundled skills: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected at least one skill directory, got 0")
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := fs.Stat(bundled.Skills(), entry.Name()+"/SKILL.md"); err != nil {
			t.Fatalf("bundled skill directory %q has no SKILL.md: %v", entry.Name(), err)
		}
	}
}

func TestBundledSkills_IncludesDoctoringSkill(t *testing.T) {
	t.Parallel()
	catalog := skill.Discover(nil, skill.DiscoverOptions{HomeDir: t.TempDir()})
	descriptor, ok := catalog.Entries[embeddedDoctoringSkill]
	if !ok || !descriptor.Bundled {
		t.Fatalf("expected bundled %q skill, got %+v", embeddedDoctoringSkill, descriptor)
	}
	if !strings.Contains(strings.ToLower(descriptor.Meta.Description), "evener") {
		t.Fatalf("embedded %q description = %q, want evener-specific description", embeddedDoctoringSkill, descriptor.Meta.Description)
	}
	body, err := loadSkillBody(descriptor.Meta)
	if err != nil {
		t.Fatalf("loadSkillBody(%q): %v", embeddedDoctoringSkill, err)
	}
	if strings.TrimSpace(body) == "" {
		t.Fatalf("embedded %q has an empty body", embeddedDoctoringSkill)
	}
}

func TestDiscover_IncludesEmbeddedSkills(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	catalog := skill.Discover(execenv.NewLocalExecutionEnvironment(root), skill.DiscoverOptions{})
	if _, ok := catalog.Entries[embeddedDoctoringSkill]; !ok {
		t.Fatalf("expected embedded %q skill in the catalog", embeddedDoctoringSkill)
	}
}

func TestEmbeddedSkills_InSystemPrompt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	sess := newSession(t, withAdapter(&fakeAdapter{name: "anthropic"}), withProfile(newAnthropicProfile("claude-test")), withDir(root))

	data, _ := sess.buildPromptData(sess.currentEnv())
	if !data.HasUseSkill {
		t.Fatal("HasUseSkill = false, want true")
	}
	if !slices.ContainsFunc(data.Skills, func(s skillEntry) bool { return s.CatalogNameOrName() == "doctoring-evener" }) {
		t.Fatalf("prompt skills = %+v, want the embedded doctoring-evener skill", data.Skills)
	}
}

func TestEmbeddedSkills_ProjectShadowsEmbedded(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Project has a custom doctoring skill that should shadow the embedded one.
	writeSkillMD(t, root, embeddedDoctoringSkill,
		"---\nname: doctoring-evener\ndescription: \"Custom project doctoring\"\n---\nCustom doctoring body.\n")

	c := llm.NewClient()
	comm := communicateCall("c1", "done")

	var capturedSystem string
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		if len(req.Messages) > 0 && req.Messages[0].Role == llm.RoleSystem {
			capturedSystem = req.Messages[0].Text()
		}
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	// Anthropic profile renders skills in system prompt, so we can verify shadowing.
	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, _ = sess.ProcessInput(ctx, "hi", nil)
	sess.Close()

	if !strings.Contains(capturedSystem, "Custom project doctoring") {
		t.Error("system prompt should show project doctoring description, not embedded")
	}
}

func TestEmbeddedSkills_UseSkillWithProjectSkill(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	// Create a project skill to test use_skill with.
	writeSkillMD(t, root, "my-skill",
		"---\nname: my-skill\ndescription: \"Test skill\"\n---\nSkill body content.\n")

	c := llm.NewClient()

	skill := useSkillCall("s1", "my-skill")
	comm := communicateCall("c1", "done")

	var skillResultContent string
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(skill) }, func(req llm.Request) llm.Response {
		if tr := findToolResult(req, "s1"); tr != nil {
			if content, ok := tr.Content.(string); ok && strings.Contains(content, "Skill body content") {
				skillResultContent = content
			}
		}
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "use my skill", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if skillResultContent == "" {
		t.Fatal("use_skill('my-skill') did not return the skill body")
	}
}

func TestEmbeddedSkills_UseSkillUnknownReturnsError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	c := llm.NewClient()

	// Calling use_skill with a skill that doesn't exist should return an error.
	skill := useSkillCall("s1", "nonexistent-skill")
	comm := communicateCall("c1", "done")

	var skillResultIsError bool
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(skill) }, func(req llm.Request) llm.Response {
		if tr := findToolResult(req, "s1"); tr != nil {
			skillResultIsError = tr.IsError
		}
		return agenttest.ToolCallResponse(comm)
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{}))
	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "check my work", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	if !skillResultIsError {
		t.Error("use_skill with unknown skill should return an error result")
	}
}

func TestEmbeddedSkills_AllSkillsLoadable(t *testing.T) {
	t.Parallel()
	// Verify every bundled skill can be discovered and its body loaded from the
	// embedded bundle.
	catalog := skill.Discover(nil, skill.DiscoverOptions{HomeDir: t.TempDir()})
	loadedCount := 0
	for name, descriptor := range catalog.Entries {
		if !descriptor.Bundled {
			continue
		}
		loadedCount++
		loaded, diagnostics, err := skill.Load(descriptor)
		if err != nil {
			t.Fatalf("Load(%s): %v, diagnostics = %+v", name, err, diagnostics)
		}
		if strings.TrimSpace(loaded.Body) == "" {
			t.Fatalf("bundled skill %q has empty body", name)
		}
	}
	if loadedCount == 0 {
		t.Fatal("expected at least one embedded skill")
	}
}

func TestBundledGuideSkills_LoadedAndUserHidden(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)

	catalog := skill.Discover(execenv.NewLocalExecutionEnvironment(root), skill.DiscoverOptions{})
	wantSkills := []string{
		skill.RunningJobsSkillName,
		skill.UsingWorktreesSkillName,
		skill.ReadingTranscriptsSkillName,
	}
	for _, name := range wantSkills {
		desc, ok := catalog.Entries[name]
		if !ok {
			t.Fatalf("missing bundled guide skill %q in catalog", name)
		}
		if desc.Unavailable {
			t.Fatalf("bundled guide skill %q is marked unavailable", name)
		}
		if desc.Controls.DisableModelInvocation {
			t.Fatalf("bundled guide skill %q must allow model invocation", name)
		}
		if desc.Controls.UserInvocable {
			t.Fatalf("bundled guide skill %q must set user-invocable: false", name)
		}
		body, err := loadSkillBody(desc.Meta)
		if err != nil {
			t.Fatalf("loadSkillBody(%q): %v", name, err)
		}
		if strings.TrimSpace(body) == "" {
			t.Fatalf("bundled guide skill %q has empty body", name)
		}
	}
}

func TestBundledGuideSkills_CapabilityGatedInPromptAndUseSkill(t *testing.T) {
	t.Parallel()
	hasPromptSkill := func(s *Session, name string) bool {
		data, _ := s.buildPromptData(s.currentEnv())
		return slices.ContainsFunc(data.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == name })
	}
	for _, tc := range []struct {
		skillName      string
		revokeTool     []string
		wantBodyMarker string
	}{
		{skill.RunningJobsSkillName, []string{"delegate", "job_watch", "job_list"}, "# Running jobs and delegates"},
		{skill.UsingWorktreesSkillName, []string{"manage_worktree"}, "# Using worktrees"},
		{skill.ReadingTranscriptsSkillName, []string{"read_transcript", "find_session_transcripts"}, "# Reading transcripts"},
	} {
		t.Run(tc.skillName, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			markGitRoot(t, root)
			capableClient := llm.NewClient()
			capableCall := useSkillCall("cap-s1", tc.skillName)
			capableComm := communicateCall("cap-c1", "done")
			var capableSawError bool
			var capableBody string
			capableClient.Register(newFakeAdapter("anthropic",
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(capableCall) },
				func(req llm.Request) llm.Response {
					if tr := findToolResult(req, "cap-s1"); tr != nil {
						capableSawError = tr.IsError
						if s, ok := tr.Content.(string); ok {
							capableBody = s
						}
					}
					return agenttest.ToolCallResponse(capableComm)
				},
			))
			capableSess := newSession(t, withClient(capableClient), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				StateDir:         t.TempDir(),
			}))
			if hasPromptSkill(capableSess, tc.skillName) {
				t.Fatalf("capable root session still advertises auto-disclosed %q in <skill-catalog>", tc.skillName)
			}
			if _, err := capableSess.ProcessInput(tripwireCtx(t), "activate", nil); err != nil {
				t.Fatalf("capable ProcessInput: %v", err)
			}
			if capableSawError || !strings.Contains(capableBody, tc.wantBodyMarker) {
				t.Fatalf("capable use_skill(%q) err=%v body=%q, want marker %q", tc.skillName, capableSawError, capableBody, tc.wantBodyMarker)
			}

			c := llm.NewClient()
			call := useSkillCall("s1", tc.skillName)
			comm := communicateCall("c1", "done")
			var sawError bool
			f := newFakeAdapter("anthropic",
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
				func(req llm.Request) llm.Response {
					if tr := findToolResult(req, "s1"); tr != nil {
						sawError = tr.IsError
					}
					return agenttest.ToolCallResponse(comm)
				},
			)
			c.Register(f)
			sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				StateDir:         t.TempDir(),
			}))
			for _, toolName := range tc.revokeTool {
				sess.reg.Remove(toolName)
			}
			refreshModelFacingCaches(sess)
			if hasPromptSkill(sess, tc.skillName) {
				t.Fatalf("session lacking %v still advertises %q in <skill-catalog>", tc.revokeTool, tc.skillName)
			}
			if _, err := sess.ProcessInput(tripwireCtx(t), "test", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			if !sawError {
				t.Fatalf("use_skill(%q) succeeded despite lacking %v", tc.skillName, tc.revokeTool)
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

func TestBundledGuideSkills_DisposeOnlyWorktreeExcludesUsingWorktrees(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	markGitRoot(t, root)
	c := llm.NewClient()
	call := useSkillCall("s1", skill.UsingWorktreesSkillName)
	comm := communicateCall("c1", "done")
	var sawError bool
	f := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(call) },
		func(req llm.Request) llm.Response {
			if tr := findToolResult(req, "s1"); tr != nil {
				sawError = tr.IsError
			}
			return agenttest.ToolCallResponse(comm)
		},
	)
	c.Register(f)
	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(root), withConfig(SessionConfig{
		MaxSubagentDepth: 3,
		StateDir:         t.TempDir(),
		spawn: spawnConfig{
			parentSessionID:     "parent-session",
			depth:               1,
			delegationAllowance: 1,
			isolation:           "worktree",
		},
	}))
	if !sess.worktreeDisposeOnlySurface() || sess.reg.Get("manage_worktree") == nil {
		t.Fatalf("expected dispose-only manage_worktree surface on isolated coordinator")
	}
	data, _ := sess.buildPromptData(sess.currentEnv())
	if !data.WorktreeDisposeOnly {
		t.Fatal("expected WorktreeDisposeOnly prompt input to be true")
	}
	if slices.ContainsFunc(data.Skills, func(e skillEntry) bool { return e.CatalogNameOrName() == skill.UsingWorktreesSkillName }) {
		t.Fatalf("dispose-only coordinator still advertises %q in <skill-catalog>", skill.UsingWorktreesSkillName)
	}
	prompt, warning, _ := sess.renderSystemPrompt(sess.env)
	if warning != "" {
		t.Fatalf("renderSystemPrompt: %s", warning)
	}
	if strings.Contains(prompt, skill.UsingWorktreesSkillName) {
		t.Fatalf("dispose-only coordinator prompt still points to %q", skill.UsingWorktreesSkillName)
	}
	if _, err := sess.ProcessInput(tripwireCtx(t), "test", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !sawError {
		t.Fatalf("use_skill(%q) succeeded on dispose-only coordinator", skill.UsingWorktreesSkillName)
	}
}
