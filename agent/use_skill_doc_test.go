package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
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
