package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

func TestUseSkillDoc_LoadsCompanionDocAndEnforcesAdmissionAndBounds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Normal skill with companion reference doc, YAML frontmatter, symlink escape, and oversize file.
	skillDir := filepath.Join(dir, ".agents", "skills", "proto-spec")
	refDir := filepath.Join(skillDir, "references")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatalf("mkdir refDir: %v", err)
	}
	skillMD := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillMD, []byte("---\nname: proto-spec\ndescription: Protocol skill.\n---\nSee references/spec.md.\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	specPath := filepath.Join(refDir, "spec.md")
	if err := os.WriteFile(specPath, []byte("---\ntitle: Wire Spec\n---\n# Wire Spec\nMAGIC_CONST=0xCAFE\n"), 0o644); err != nil {
		t.Fatalf("write spec.md: %v", err)
	}
	outsideFile := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET_OUTSIDE\n"), 0o644); err != nil {
		t.Fatalf("write outside.txt: %v", err)
	}
	escapeLink := filepath.Join(refDir, "escape.md")
	if err := os.Symlink(outsideFile, escapeLink); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}
	hugePath := filepath.Join(refDir, "huge.md")
	if err := os.WriteFile(hugePath, []byte(strings.Repeat("x", maxSkillCompanionDocBytes+16)), 0o644); err != nil {
		t.Fatalf("write huge.md: %v", err)
	}

	// User-only skill with disable-model-invocation: true.
	lockedDir := filepath.Join(dir, ".agents", "skills", "user-only")
	if err := os.MkdirAll(filepath.Join(lockedDir, "references"), 0o755); err != nil {
		t.Fatalf("mkdir lockedDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "SKILL.md"), []byte("---\nname: user-only\ndescription: User-only skill.\ndisable-model-invocation: true\n---\nLocked.\n"), 0o644); err != nil {
		t.Fatalf("write locked SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "references", "secret.md"), []byte("LOCKED_SECRET=999\n"), 0o644); err != nil {
		t.Fatalf("write locked secret.md: %v", err)
	}

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Tool schema exposes optional doc alongside required skill_name.
	def := tool.DefUseSkill()
	props, _ := def.Parameters["properties"].(map[string]any)
	if _, ok := props["doc"]; !ok {
		t.Fatalf("DefUseSkill missing optional doc property: %#v", props)
	}

	runCall := func(id string, args map[string]any) tool.ExecResult {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		return sess.dispatchToolCall(tripwireCtx(t), llm.ToolCallData{
			ID:        id,
			Name:      "use_skill",
			Type:      "function",
			Arguments: raw,
		}, false)
	}

	// 1. Companion doc loads in one step with frontmatter stripped and <skill-doc> wrapper,
	// without minting a durable skill operation ID.
	sess.mu.Lock()
	genBefore := sess.skillLifecycle.NextOperationGen
	sess.mu.Unlock()
	res := runCall("c_doc", map[string]any{"skill_name": "proto-spec", "doc": "references/spec.md", "intent": "Read spec"})
	if res.IsError {
		t.Fatalf("companion doc failed: %s", res.Output)
	}
	sess.mu.Lock()
	genAfter := sess.skillLifecycle.NextOperationGen
	sess.mu.Unlock()
	if genAfter != genBefore {
		t.Fatalf("companion doc read incremented NextOperationGen from %d to %d, want unchanged", genBefore, genAfter)
	}
	if !strings.Contains(res.Output, `<skill-doc name="proto-spec" path="references/spec.md">`) || !strings.Contains(res.Output, "MAGIC_CONST=0xCAFE") {
		t.Fatalf("companion doc output unexpected: %q", res.Output)
	}
	if strings.Contains(res.Output, "title: Wire Spec") {
		t.Fatalf("companion doc did not strip YAML frontmatter: %q", res.Output)
	}

	// 2. Absolute path inside skill base_directory normalizes safely and succeeds;
	// an absolute path to SKILL.md delegates to ordinary activation.
	absRes := runCall("c_abs", map[string]any{"skill_name": "proto-spec", "doc": specPath, "intent": "Read spec by abs path"})
	if absRes.IsError || !strings.Contains(absRes.Output, "MAGIC_CONST=0xCAFE") {
		t.Fatalf("in-base absolute doc path failed: isErr=%v out=%q", absRes.IsError, absRes.Output)
	}
	absRootRes := runCall("c_abs_root", map[string]any{"skill_name": "proto-spec", "doc": skillMD, "intent": "Load root skill by abs path"})
	if absRootRes.IsError || len(absRootRes.ToolState) == 0 || !strings.Contains(absRootRes.Output, "See references/spec.md.") {
		t.Fatalf("in-base absolute SKILL.md did not delegate to ordinary activation: isErr=%v stateLen=%d out=%q", absRootRes.IsError, len(absRootRes.ToolState), absRootRes.Output)
	}

	// 3. doc="SKILL.md" delegates to ordinary skill activation (returns ToolState).
	rootRes := runCall("c_root", map[string]any{"skill_name": "proto-spec", "doc": "SKILL.md", "intent": "Load root skill"})
	if rootRes.IsError || len(rootRes.ToolState) == 0 || !strings.Contains(rootRes.Output, "See references/spec.md.") {
		t.Fatalf("SKILL.md alias did not delegate to ordinary activation: isErr=%v stateLen=%d out=%q", rootRes.IsError, len(rootRes.ToolState), rootRes.Output)
	}

	// 4. A non-string doc is refused as invalid input, never coerced.
	nonStringDoc := runCall("c_bad_doc", map[string]any{"skill_name": "proto-spec", "doc": 123, "intent": "Test doc type guard"})
	if !nonStringDoc.IsError {
		t.Fatalf("non-string doc unexpectedly succeeded: %q", nonStringDoc.Output)
	}

	// 5. Security & boundary checks must all fail without leaking content.
	for _, tc := range []struct {
		name      string
		skillName string
		doc       string
		forbidden string
	}{
		{name: "traversal", skillName: "proto-spec", doc: "../../outside.txt", forbidden: "TOP_SECRET_OUTSIDE"},
		{name: "abs_outside", skillName: "proto-spec", doc: outsideFile, forbidden: "TOP_SECRET_OUTSIDE"},
		{name: "symlink_escape", skillName: "proto-spec", doc: "references/escape.md", forbidden: "TOP_SECRET_OUTSIDE"},
		{name: "directory", skillName: "proto-spec", doc: "references"},
		{name: "missing", skillName: "proto-spec", doc: "references/missing.md"},
		{name: "oversize", skillName: "proto-spec", doc: "references/huge.md"},
		{name: "disable_model_invocation", skillName: "user-only", doc: "references/secret.md", forbidden: "LOCKED_SECRET=999"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runCall("c_"+tc.name, map[string]any{"skill_name": tc.skillName, "doc": tc.doc, "intent": "Test guard"})
			if !r.IsError {
				t.Fatalf("%s unexpectedly succeeded: %q", tc.name, r.Output)
			}
			if tc.forbidden != "" && strings.Contains(r.Output, tc.forbidden) {
				t.Fatalf("%s leaked forbidden bytes: %q", tc.name, r.Output)
			}
		})
	}

	// 6. Live source control reload: editing SKILL.md after discovery to add disable-model-invocation: true blocks companion doc reads.
	if err := os.WriteFile(skillMD, []byte("---\nname: proto-spec\ndescription: Protocol skill.\ndisable-model-invocation: true\n---\nLocked now.\n"), 0o644); err != nil {
		t.Fatalf("rewrite SKILL.md: %v", err)
	}
	lockedAfterEdit := runCall("c_live_lock", map[string]any{"skill_name": "proto-spec", "doc": "references/spec.md", "intent": "Read after live lock"})
	if !lockedAfterEdit.IsError || strings.Contains(lockedAfterEdit.Output, "MAGIC_CONST=0xCAFE") {
		t.Fatalf("companion doc bypassed live disable-model-invocation edit: isErr=%v out=%q", lockedAfterEdit.IsError, lockedAfterEdit.Output)
	}
}

// newRestrictedUseSkillSession builds a session whose file tools enforce a
// restricted sandbox over workspace, with deny added to the masked set.
func newRestrictedUseSkillSession(t *testing.T, workspace string, deny []string, cfg SessionConfig) *Session {
	t.Helper()
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	resolved, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, DenylistAdd: deny}, facts, workspace)
	if err != nil {
		t.Fatalf("sandbox.Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(workspace)
	env.Sandbox = &resolved
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	if cfg.AgentsDocPath == "" {
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func runUseSkillDocCall(t *testing.T, sess *Session, id string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return sess.dispatchToolCall(tripwireCtx(t), llm.ToolCallData{
		ID:        id,
		Name:      "use_skill",
		Type:      "function",
		Arguments: raw,
	}, false)
}

// TestUseSkillDoc_RestrictedSandboxEnforcesReadGrantsAndMasks proves companion
// docs are read through the session's execution environment: a symlinked skill
// directory that leaves the worktree, and a masked file inside a worktree
// skill, must both be refused without leaking their contents.
func TestUseSkillDoc_RestrictedSandboxEnforcesReadGrantsAndMasks(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	skillsDir := filepath.Join(workspace, ".agents", "skills")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatalf("mkdir skills dir: %v", err)
	}

	// A skill directory outside the worktree, linked into it.
	outsideSkill := filepath.Join(t.TempDir(), "linked-skill")
	if err := os.MkdirAll(filepath.Join(outsideSkill, "references"), 0o755); err != nil {
		t.Fatalf("mkdir outside skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideSkill, "SKILL.md"), []byte("---\nname: linked-skill\ndescription: Linked skill.\n---\nLinked.\n"), 0o644); err != nil {
		t.Fatalf("write linked SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outsideSkill, "references", "secret.md"), []byte("EXTERNAL_SECRET=0xDEAD\n"), 0o644); err != nil {
		t.Fatalf("write external secret: %v", err)
	}
	if err := os.Symlink(outsideSkill, filepath.Join(skillsDir, "linked-skill")); err != nil {
		t.Fatalf("symlink linked skill: %v", err)
	}

	// A worktree skill whose companion doc the session masks.
	protoDir := filepath.Join(skillsDir, "proto-spec")
	if err := os.MkdirAll(filepath.Join(protoDir, "references"), 0o755); err != nil {
		t.Fatalf("mkdir proto skill: %v", err)
	}
	if err := os.WriteFile(filepath.Join(protoDir, "SKILL.md"), []byte("---\nname: proto-spec\ndescription: Protocol skill.\n---\nProto.\n"), 0o644); err != nil {
		t.Fatalf("write proto SKILL.md: %v", err)
	}
	if err := os.WriteFile(filepath.Join(protoDir, "references", "visible.md"), []byte("VISIBLE_DOC=0xBEEF\n"), 0o644); err != nil {
		t.Fatalf("write visible doc: %v", err)
	}
	maskedPath := filepath.Join(protoDir, "references", "masked.md")
	if err := os.WriteFile(maskedPath, []byte("MASKED_SECRET=0xF00D\n"), 0o644); err != nil {
		t.Fatalf("write masked doc: %v", err)
	}

	sess := newRestrictedUseSkillSession(t, workspace, []string{maskedPath}, SessionConfig{})

	res := runUseSkillDocCall(t, sess, "c_linked", map[string]any{
		"skill_name": "linked-skill", "doc": "references/secret.md", "intent": "Read linked companion doc",
	})
	if !res.IsError {
		t.Errorf("restricted symlinked skill companion doc unexpectedly succeeded: %q", res.Output)
	}
	if strings.Contains(res.Output, "EXTERNAL_SECRET") {
		t.Errorf("restricted symlinked skill leaked external companion bytes: %q", res.Output)
	}

	res = runUseSkillDocCall(t, sess, "c_masked", map[string]any{
		"skill_name": "proto-spec", "doc": "references/masked.md", "intent": "Read masked companion doc",
	})
	if !res.IsError {
		t.Errorf("restricted masked companion doc unexpectedly succeeded: %q", res.Output)
	}
	if strings.Contains(res.Output, "MASKED_SECRET") {
		t.Errorf("restricted masked companion doc leaked bytes: %q", res.Output)
	}

	// The same session must still read a granted companion doc.
	res = runUseSkillDocCall(t, sess, "c_visible", map[string]any{
		"skill_name": "proto-spec", "doc": "references/visible.md", "intent": "Read visible companion doc",
	})
	if res.IsError || !strings.Contains(res.Output, "VISIBLE_DOC=0xBEEF") {
		t.Fatalf("restricted granted companion doc failed: isErr=%v out=%q", res.IsError, res.Output)
	}
}

// TestUseSkillDoc_RestrictedSandboxServesBundledCompanionDoc proves trusted
// bundled docs still load in a restricted session, where their extracted cache
// directory sits outside the worktree read grants.
func TestUseSkillDoc_RestrictedSandboxServesBundledCompanionDoc(t *testing.T) {
	t.Parallel()
	sess := newRestrictedUseSkillSession(t, t.TempDir(), nil, SessionConfig{
		CodeMode:       true,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	})
	res := runUseSkillDocCall(t, sess, "c_bundled", map[string]any{
		"skill_name": skill.UsingCodeModeSkillName,
		"doc":        "references/api-reference.md",
		"intent":     "Read bundled API reference",
	})
	if res.IsError {
		t.Fatalf("restricted bundled companion doc failed: %s", res.Output)
	}
	if !strings.Contains(res.Output, `<skill-doc name="`+skill.UsingCodeModeSkillName+`"`) || !strings.Contains(res.Output, "run_code") {
		t.Fatalf("restricted bundled companion doc output unexpected: %q", res.Output)
	}
}

// TestUseSkillDoc_SymlinkedSkillEntryDelegatesToOrdinaryActivation proves the
// advertised absolute SKILL.md path is recognized as the entry point even when
// SKILL.md is a file symlink, so it activates the skill instead of reading the
// target as a companion doc (or refusing an external target).
func TestUseSkillDoc_SymlinkedSkillEntryDelegatesToOrdinaryActivation(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	skillsDir := filepath.Join(workspace, ".agents", "skills")

	externalTarget := filepath.Join(t.TempDir(), "external_entry.md")
	if err := os.WriteFile(externalTarget, []byte("---\nname: ext-linked\ndescription: External entry skill.\n---\nEXTERNAL_ENTRY_BODY\n"), 0o644); err != nil {
		t.Fatalf("write external entry: %v", err)
	}
	extDir := filepath.Join(skillsDir, "ext-linked")
	if err := os.MkdirAll(extDir, 0o755); err != nil {
		t.Fatalf("mkdir ext skill: %v", err)
	}
	if err := os.Symlink(externalTarget, filepath.Join(extDir, "SKILL.md")); err != nil {
		t.Fatalf("symlink external SKILL.md: %v", err)
	}

	intDir := filepath.Join(skillsDir, "int-linked")
	if err := os.MkdirAll(intDir, 0o755); err != nil {
		t.Fatalf("mkdir int skill: %v", err)
	}
	internalTarget := filepath.Join(intDir, "entry_body.md")
	if err := os.WriteFile(internalTarget, []byte("---\nname: int-linked\ndescription: Internal entry skill.\n---\nINTERNAL_ENTRY_BODY\n"), 0o644); err != nil {
		t.Fatalf("write internal entry: %v", err)
	}
	if err := os.Symlink(internalTarget, filepath.Join(intDir, "SKILL.md")); err != nil {
		t.Fatalf("symlink internal SKILL.md: %v", err)
	}

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "ext-linked", body: "EXTERNAL_ENTRY_BODY"},
		{name: "int-linked", body: "INTERNAL_ENTRY_BODY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			descriptor, err := sess.skills.Resolve(tc.name)
			if err != nil {
				t.Fatalf("resolve %q: %v", tc.name, err)
			}
			if descriptor.Meta.SkillFile == "" {
				t.Fatalf("%q has no advertised source path", tc.name)
			}
			res := runUseSkillDocCall(t, sess, "c_"+tc.name, map[string]any{
				"skill_name": tc.name, "doc": descriptor.Meta.SkillFile, "intent": "Activate by advertised entry path",
			})
			if res.IsError || len(res.ToolState) == 0 {
				t.Fatalf("%q advertised SKILL.md path did not delegate to ordinary activation: isErr=%v stateLen=%d out=%q", tc.name, res.IsError, len(res.ToolState), res.Output)
			}
			if !strings.Contains(res.Output, tc.body) {
				t.Fatalf("%q activation output missing entry body: %q", tc.name, res.Output)
			}
		})
	}
}

func TestUseSkill_ProjectOverrideOfCodeModeSkillWorksWithoutCodeMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"using-code-mode", "writing-code-workflows"} {
		skillDir := filepath.Join(dir, ".agents", "skills", name)
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		content := "---\nname: " + name + "\ndescription: Project override for " + name + ".\n---\nPROJECT_OVERRIDE_" + name + "\n"
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s SKILL.md: %v", name, err)
		}
	}

	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		CodeMode:      false,
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	prompt, _, _ := sess.renderSystemPrompt(sess.currentEnv())
	for _, name := range []string{"using-code-mode", "writing-code-workflows"} {
		if !strings.Contains(prompt, "- "+name+": Project override for "+name+".") {
			t.Fatalf("CodeMode=false prompt omitted project override %q", name)
		}
		res := runUseSkillDocCall(t, sess, "c_override_"+name, map[string]any{
			"skill_name": name, "intent": "Load project skill override",
		})
		if res.IsError || !strings.Contains(res.Output, "PROJECT_OVERRIDE_"+name) {
			t.Fatalf("project override %q failed in CodeMode=false session: isErr=%v out=%q", name, res.IsError, res.Output)
		}
	}

	// Verify dropUnavailableSkillPreloads also preserves a non-bundled project
	// preload under CodeMode=false.
	sess.cfg.spawn.activatedSkillNames = []string{"using-code-mode"}
	sess.cfg.spawn.activatedSkillBodies = []string{"PROJECT_OVERRIDE_using-code-mode"}
	sess.dropUnavailableSkillPreloads()
	if len(sess.cfg.spawn.activatedSkillNames) != 1 || sess.cfg.spawn.activatedSkillNames[0] != "using-code-mode" {
		t.Fatalf("dropUnavailableSkillPreloads dropped project override preload: %v", sess.cfg.spawn.activatedSkillNames)
	}
}
