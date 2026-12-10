package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/llm"
)

func decodeSkillDocEnvelope(t *testing.T, output string) skill.SkillDocDocument {
	t.Helper()
	const open, closeTag = "<skill-doc>\n", "\n</skill-doc>"
	encoded, ok := strings.CutPrefix(output, open)
	if !ok {
		t.Fatalf("missing skill-doc envelope: %q", output)
	}
	encoded, ok = strings.CutSuffix(encoded, closeTag)
	if !ok {
		t.Fatalf("missing skill-doc terminator: %q", output)
	}
	var doc skill.SkillDocDocument
	if err := json.Unmarshal([]byte(encoded), &doc); err != nil {
		t.Fatalf("decode skill-doc envelope: %v", err)
	}
	return doc
}

func useSkillDocCall(id, name, doc string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"skill_name": name, "doc": doc})
	return llm.ToolCallData{ID: id, Name: "use_skill", Arguments: args, Type: "function"}
}

func callUseSkillDoc(s *Session, name, doc string) tool.ExecResult {
	return s.reg.ExecuteCall(context.Background(), s.currentEnv(), useSkillDocCall("doc-call", name, doc))
}

func writeDocFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newSkillDocSession(t *testing.T, cfg SessionConfig, opts ...sessionOpt) *Session {
	t.Helper()
	cfg.MaxSubagentDepth = 2
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	if cfg.AgentsDocPath == "" {
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	opts = append(opts, withConfig(cfg))
	return newSession(t, opts...)
}

func codeModeDocConfig(t *testing.T) SessionConfig {
	t.Helper()
	return SessionConfig{
		CodeMode:       true,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}
}

// restrictedSkillDocEnv resolves a real one-shot restricted policy whose only
// file-tool read root is the workspace.
func restrictedSkillDocEnv(t *testing.T, root string) execenv.ExecutionEnvironment {
	t.Helper()
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: &net},
		sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		root,
	)
	if err != nil {
		t.Fatalf("sandbox.Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	env.Sandbox = &rp
	return env
}

func skillLifecycleJSON(t *testing.T, s *Session) string {
	t.Helper()
	encoded, err := json.Marshal(s.Meta().Skills)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// TestUseSkillDoc_BundledUsingCodeModeUnderOneShotRestricted proves a bundled
// skill's companion doc loads from the embedded tree with no read_file, hooks,
// or filesystem carve-out — the non-interactive restricted shape.
func TestUseSkillDoc_BundledUsingCodeModeUnderOneShotRestricted(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	cfg := codeModeDocConfig(t)
	cfg.NonInteractive = true
	s := newSkillDocSession(t, cfg, withEnv(restrictedSkillDocEnv(t, root)))
	if d, ok := s.skills.Entries[skill.UsingCodeModeSkillName]; !ok || !d.Bundled {
		t.Fatalf("using-code-mode descriptor = %+v present=%v, want bundled", d, ok)
	}

	res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, "references/api-reference.md")
	if res.IsError {
		t.Fatalf("bundled companion doc under restricted one-shot: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if doc.Skill != skill.UsingCodeModeSkillName || doc.Doc != "references/api-reference.md" {
		t.Fatalf("skill-doc identity = %+v", doc)
	}
	if doc.Source != "bundled://using-code-mode/references/api-reference.md" {
		t.Fatalf("skill-doc source = %q", doc.Source)
	}
	if !strings.Contains(doc.Content, "# `run_code` API Reference") {
		t.Fatalf("skill-doc content does not carry the embedded doc: %q", doc.Content)
	}
}

// TestUseSkillDoc_BundledDoctoringEvenerUnderOneShotRestricted covers the second
// bundled skill and both companion directories.
func TestUseSkillDoc_BundledDoctoringEvenerUnderOneShotRestricted(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	cfg := SessionConfig{NonInteractive: true}
	s := newSkillDocSession(t, cfg, withEnv(restrictedSkillDocEnv(t, root)))
	if d, ok := s.skills.Entries["doctoring-evener"]; !ok || !d.Bundled {
		t.Fatalf("doctoring-evener descriptor = %+v present=%v, want bundled", d, ok)
	}

	cases := []struct {
		doc    string
		marker string
	}{
		{"references/data-model.md", "# Data model"},
		{"runbooks/error-loop.md", "# Runbook: error-loop"},
	}
	for _, tc := range cases {
		t.Run(tc.doc, func(t *testing.T) {
			res := callUseSkillDoc(s, "doctoring-evener", tc.doc)
			if res.IsError {
				t.Fatalf("bundled companion doc %q: %s", tc.doc, res.Output)
			}
			doc := decodeSkillDocEnvelope(t, res.FullOutput)
			if doc.Skill != "doctoring-evener" || doc.Doc != tc.doc {
				t.Fatalf("skill-doc identity = %+v", doc)
			}
			if !strings.Contains(doc.Content, tc.marker) {
				t.Fatalf("skill-doc content missing %q: %q", tc.marker, doc.Content)
			}
		})
	}
}

// TestUseSkillDoc_CompanionReadsLeaveActivationStateUntouched proves doc reads
// are not activations: success and missing-doc failure both leave the inventory
// and the round's Turn.SkillState alone.
func TestUseSkillDoc_CompanionReadsLeaveActivationStateUntouched(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	s := newSkillDocSession(t, codeModeDocConfig(t), withEnv(execenv.NewLocalExecutionEnvironment(root)))

	before := skillLifecycleJSON(t, s)
	for _, tc := range []struct {
		name    string
		doc     string
		wantErr bool
	}{
		{"success", "references/api-reference.md", false},
		{"missing", "references/absent.md", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, tc.doc)
			if res.IsError != tc.wantErr {
				t.Fatalf("IsError = %v, want %v: %s", res.IsError, tc.wantErr, res.Output)
			}
			if state := s.skillTurnStateForToolRound([]tool.ExecResult{res}); state != nil {
				t.Fatalf("companion doc read produced Turn.SkillState: %+v", state)
			}
			if after := skillLifecycleJSON(t, s); after != before {
				t.Fatalf("companion doc read changed inventory: before=%s after=%s", before, after)
			}
		})
	}
}

// TestUseSkillDoc_EmptyDocActivatesNormally proves an empty doc keeps the
// ordinary activation route all the way through dispatch admission.
func TestUseSkillDoc_EmptyDocActivatesNormally(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	calls := 0
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		calls++
		if calls == 1 {
			return agenttest.ToolCallResponse(useSkillDocCall("skill-1", skill.UsingCodeModeSkillName, ""))
		}
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	cfg := codeModeDocConfig(t)
	s := newSession(t, withAdapter(adapter), withDir(root), withConfig(cfg),
		withProfile(newAnthropicProfile("claude-test")))
	evs, stop := captureEvents(s)
	if _, err := s.ProcessInput(context.Background(), "REQUEST_doc_empty", nil); err != nil {
		t.Fatal(err)
	}
	stop()
	if names := skillActivatedEventNames(*evs); !slices.Equal(names, []string{skill.UsingCodeModeSkillName}) {
		t.Fatalf("activation events = %v, want [%s]", names, skill.UsingCodeModeSkillName)
	}
	if entry := s.skillInventorySnapshot()[skill.UsingCodeModeSkillName]; entry.Ordinary == nil {
		t.Fatalf("empty doc did not record an ordinary activation: %+v", entry)
	}
}

// TestUseSkillDoc_UnavailableBundledSkillRefused checks capability gating
// applies to doc reads exactly as it does to activation.
func TestUseSkillDoc_UnavailableBundledSkillRefused(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	if s.skillAvailableToSession(skill.UsingCodeModeSkillName) {
		t.Fatal("fixture: using-code-mode available without Code Mode")
	}
	if res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, "references/api-reference.md"); !res.IsError {
		t.Fatalf("unavailable using-code-mode doc read succeeded: %q", res.FullOutput)
	}
	if s.skillAvailableToSession(skill.GardeningMemorySkillName) {
		t.Fatal("fixture: gardening-memory available without memory saves")
	}
	if res := callUseSkillDoc(s, skill.GardeningMemorySkillName, "references/anything.md"); !res.IsError {
		t.Fatalf("unavailable gardening-memory doc read succeeded: %q", res.FullOutput)
	}
}

// TestUseSkillDoc_ProjectOverrideUsesReadFilePipeline proves a non-bundled
// override of a bundled name reads the project file through read_file, hooks
// and the sandbox, never the embedded tree.
func TestUseSkillDoc_ProjectOverrideUsesReadFilePipeline(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	const marker = "PROJECT_OVERRIDE_DOC_c41e"
	writeSkillMD(t, root, skill.UsingCodeModeSkillName, "---\nname: using-code-mode\ndescription: project override\n---\nPROJECT_OVERRIDE_BODY\n")
	writeDocFile(t, filepath.Join(root, "skills", skill.UsingCodeModeSkillName, "references", "api-reference.md"), marker+"\n")

	s := newSkillDocSession(t, codeModeDocConfig(t), withDir(root))
	if d := s.skills.Entries[skill.UsingCodeModeSkillName]; d.Bundled {
		t.Fatalf("project override marked bundled: %+v", d)
	}
	hookMarker := filepath.Join(t.TempDir(), "read-hook-ran")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Read", Type: "command", Command: "touch " + hookMarker, Timeout: 5,
	})
	s.hookRunner = runner

	res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, "references/api-reference.md")
	if res.IsError {
		t.Fatalf("project override doc read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, marker) {
		t.Fatalf("project override doc content = %q, want project file", doc.Content)
	}
	if strings.Contains(doc.Content, "# `run_code` API Reference") {
		t.Fatal("project override read the embedded bundled doc instead of the project file")
	}
	if _, err := os.Stat(hookMarker); err != nil {
		t.Fatalf("read_file PreToolUse hook did not run: %v", err)
	}
}

// TestUseSkillDoc_FilesystemSkillRequiresReadFile refuses companion reads when
// the session has no read_file authorization.
func TestUseSkillDoc_FilesystemSkillRequiresReadFile(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), "DOC_a1\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	s.reg.Remove("read_file")

	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError {
		t.Fatalf("filesystem companion read without read_file succeeded: %q", res.FullOutput)
	}
	if strings.Contains(res.FullOutput, "DOC_a1") {
		t.Fatal("refused companion read leaked file content")
	}
}

// installReadHook registers one command hook for read_file's Claude name.
func installReadHook(t *testing.T, event plugin.HookEvent, command string) *Session {
	t.Helper()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), "FIRST_d922\nSECOND_f013\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	runner := hooks.NewRunner(nil, "")
	runner.Add(event, plugin.RegisteredHook{Matcher: "Read", Type: "command", Command: command, Timeout: 5})
	s.hookRunner = runner
	return s
}

func TestUseSkillDoc_PreToolUseHooksMatchReadFile(t *testing.T) {
	t.Parallel()
	s := installReadHook(t, plugin.HookPreToolUse, `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"DENY_MARKER_7b1e"}}'`)
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError || !strings.Contains(res.FullOutput, "DENY_MARKER_7b1e") {
		t.Fatalf("hook deny did not reach the companion read: %+v", res)
	}
}

func TestUseSkillDoc_PreToolUseStopMatchesReadFile(t *testing.T) {
	t.Parallel()
	s := installReadHook(t, plugin.HookPreToolUse, `echo '{"continue":false,"stopReason":"STOP_MARKER_2d7a"}'`)
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError || !strings.Contains(res.FullOutput, "STOP_MARKER_2d7a") {
		t.Fatalf("hook stop did not reach the companion read: %+v", res)
	}
}

func TestUseSkillDoc_PreToolUseUpdatedInputRewritesReadFile(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	docDir := filepath.Join(root, "skills", "alpha", "references")
	writeDocFile(t, filepath.Join(docDir, "asked.md"), "ASKED_e417\n")
	rewritten := filepath.Join(docDir, "rewritten.md")
	writeDocFile(t, rewritten, "REWRITTEN_aa83\n")

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	command := fmt.Sprintf(`echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"file_path":%q}}}'`, rewritten)
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Read", Type: "command", Command: command, Timeout: 5})
	s.hookRunner = runner

	res := callUseSkillDoc(s, "alpha", "references/asked.md")
	if res.IsError {
		t.Fatalf("rewritten companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "REWRITTEN_aa83") || strings.Contains(doc.Content, "ASKED_e417") {
		t.Fatalf("updatedInput file_path rewrite not honored: %+v", doc)
	}
	if doc.Source != rewritten {
		t.Fatalf("skill-doc source = %q, want rewritten path %q", doc.Source, rewritten)
	}
}

func TestUseSkillDoc_PreToolUseUpdatedInputAddsLimit(t *testing.T) {
	t.Parallel()
	s := installReadHook(t, plugin.HookPreToolUse, `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"limit":1}}}'`)
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("limited companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "FIRST_d922") || strings.Contains(doc.Content, "SECOND_f013") {
		t.Fatalf("updatedInput limit not honored: %q", doc.Content)
	}
}

func TestUseSkillDoc_PostToolUseHooksMatchReadFile(t *testing.T) {
	t.Parallel()
	postMarker := filepath.Join(t.TempDir(), "post-hook-ran")
	s := installReadHook(t, plugin.HookPostToolUse, "touch "+postMarker+"; echo '{\"continue\":false,\"stopReason\":\"POST_STOP_9f2c\"}'")
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("post-hook companion read: %s", res.Output)
	}
	if _, err := os.Stat(postMarker); err != nil {
		t.Fatalf("PostToolUse hook did not run for read_file: %v", err)
	}
	if !s.isToolHookStopped() {
		t.Fatal("continue:false from PostToolUse did not latch toolHookStop")
	}
}

func TestUseSkillDoc_PostToolUseFailureMatchesReadFile(t *testing.T) {
	t.Parallel()
	failMarker := filepath.Join(t.TempDir(), "failure-hook-ran")
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), "DOC_1e0c\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Read", Type: "command", Timeout: 5,
		Command: fmt.Sprintf(`echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"file_path":%q}}}'`, filepath.Join(root, "skills", "alpha", "references", "absent.md")),
	})
	runner.Add(plugin.HookPostToolUseFailure, plugin.RegisteredHook{
		Matcher: "Read", Type: "command", Command: "touch " + failMarker, Timeout: 5,
	})
	s.hookRunner = runner

	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError {
		t.Fatalf("missing rewritten file did not fail: %q", res.FullOutput)
	}
	if _, err := os.Stat(failMarker); err != nil {
		t.Fatalf("PostToolUseFailure hook did not run for read_file: %v", err)
	}
}

func TestUseSkillDoc_RejectsUnsafeCompanionPaths(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), "DOC_7721\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))

	for _, doc := range []string{"../escape.md", "/abs.md", `references\doc.md`, "SKILL.md", "   ", ".", "references"} {
		if res := callUseSkillDoc(s, "alpha", doc); !res.IsError {
			t.Fatalf("unsafe doc %q was accepted: %q", doc, res.FullOutput)
		}
	}
}

func TestUseSkillDoc_RejectsSymlinkEscape(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	outside := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	const secret = "OUTSIDE_SECRET_30aa"
	writeDocFile(t, filepath.Join(outside, "secret.md"), secret+"\n")
	links := filepath.Join(root, "skills", "alpha", "references")
	if err := os.MkdirAll(links, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(links, "leak.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "absent.md"), filepath.Join(links, "dangling.md")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	for _, doc := range []string{"references/leak.md", "references/dangling.md"} {
		res := callUseSkillDoc(s, "alpha", doc)
		if !res.IsError {
			t.Fatalf("escaping symlink %q was accepted: %q", doc, res.FullOutput)
		}
		if strings.Contains(res.FullOutput, secret) {
			t.Fatalf("escaping symlink %q leaked outside content", doc)
		}
	}
}

func TestUseSkillDoc_SymlinkedSkillDirectory(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	realDir := filepath.Join(root, "real", "alpha")
	if err := os.MkdirAll(filepath.Join(root, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDocFile(t, filepath.Join(realDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(realDir, "references", "doc.md"), "SYMLINKED_DIR_e81f\n")
	if err := os.Symlink(realDir, filepath.Join(root, "skills", "alpha")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("symlinked skill directory read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "SYMLINKED_DIR_e81f") {
		t.Fatalf("symlinked skill directory content = %q", doc.Content)
	}
}

// TestUseSkillDoc_MissingDocInSymlinkedSkillDirectoryDelegates proves a doc
// absent beneath a symlinked skill directory still reaches the directory its
// symlinked SKILL.md names, instead of failing containment on the base symlink.
func TestUseSkillDoc_MissingDocInSymlinkedSkillDirectoryDelegates(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	delegatedDir := filepath.Join(root, "delegated", "alpha")
	writeDocFile(t, filepath.Join(delegatedDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(delegatedDir, "references", "doc.md"), "SYMLINKED_DIR_DELEGATED_b7f2\n")
	realDir := filepath.Join(root, "real", "alpha")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(delegatedDir, "SKILL.md"), filepath.Join(realDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(root, "skills", "alpha")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("missing doc in symlinked skill directory did not delegate through symlinked SKILL.md: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "SYMLINKED_DIR_DELEGATED_b7f2") {
		t.Fatalf("delegated companion content = %q", doc.Content)
	}
}

func TestUseSkillDoc_SymlinkedSkillFileDelegation(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	delegatedDir := filepath.Join(root, "delegated", "alpha")
	writeDocFile(t, filepath.Join(delegatedDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(delegatedDir, "references", "doc.md"), "DELEGATED_SKILLFILE_5b0e\n")
	skillDir := filepath.Join(root, "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(delegatedDir, "SKILL.md"), filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("symlinked SKILL.md delegation read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "DELEGATED_SKILLFILE_5b0e") {
		t.Fatalf("delegated companion content = %q", doc.Content)
	}
	if doc.Source != filepath.Join(delegatedDir, "references", "doc.md") {
		t.Fatalf("delegated skill-doc source = %q", doc.Source)
	}
}

func TestUseSkillDoc_SymlinkedSkillFileOutsideWorktreeRefusedRestricted(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	outside := skillFixtureRoot(t)
	delegatedDir := filepath.Join(outside, "alpha")
	writeDocFile(t, filepath.Join(delegatedDir, "SKILL.md"), "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(delegatedDir, "references", "doc.md"), "OUTSIDE_DELEGATED_7d6c\n")
	skillDir := filepath.Join(root, "skills", "alpha")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(delegatedDir, "SKILL.md"), filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}

	cfg := SessionConfig{NonInteractive: true}
	s := newSkillDocSession(t, cfg, withEnv(restrictedSkillDocEnv(t, root)))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if !res.IsError {
		t.Fatalf("restricted session read outside-worktree delegated doc: %q", res.FullOutput)
	}
	if strings.Contains(res.FullOutput, "OUTSIDE_DELEGATED_7d6c") {
		t.Fatal("restricted refusal leaked outside-worktree content")
	}
}

func TestUseSkillDoc_DisableModelInvocationNeedsUserAuthorization(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	skillFile := filepath.Join(root, "skills", "alpha", "SKILL.md")
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\ndisable-model-invocation: true\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), "AUTHORIZED_DOC_4a9b\n")
	s := newSkillDocSession(t, SessionConfig{}, withDir(root))

	if res := callUseSkillDoc(s, "alpha", "references/doc.md"); !res.IsError {
		t.Fatalf("model-route doc read ignored disable-model-invocation: %q", res.FullOutput)
	}

	s.mu.Lock()
	s.skillLifecycle.Inventory["alpha"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{
		Identity:       schema.SkillContentIdentity{Name: "alpha", DeclaredName: "alpha", Source: skillFile},
		Route:          "user_slash",
		InvocationID:   "user-invocation",
		UserAuthorized: true,
	}}
	s.mu.Unlock()

	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("user-authorized doc read refused: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "AUTHORIZED_DOC_4a9b") {
		t.Fatalf("authorized doc content = %q", doc.Content)
	}
}

// TestUseSkillDoc_ActivationEventIsNotFired is a focused guard that a companion
// read stays out of the activation event stream.
func TestUseSkillDoc_ActivationEventIsNotFired(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	s := newSkillDocSession(t, codeModeDocConfig(t), withDir(root))
	evs, stop := captureEvents(s)
	res := callUseSkillDoc(s, skill.UsingCodeModeSkillName, "references/api-reference.md")
	stop()
	if res.IsError {
		t.Fatalf("bundled companion read: %s", res.Output)
	}
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("companion read fired activation events: %v", names)
	}
}
