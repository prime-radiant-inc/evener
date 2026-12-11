package agent

import (
	"context"
	"encoding/json"
	"errors"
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
			calls := []llm.ToolCallData{useSkillDocCall("doc-call", skill.UsingCodeModeSkillName, tc.doc)}
			if state := s.skillTurnStateForToolRound(calls, []tool.ExecResult{res}); state != nil {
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

// TestUseSkillDoc_FilesystemMarkdownIsUnnumberedAndNoticeDistinct proves the
// skill-doc content is the companion file's own Markdown: read_file's row
// prefixes are stripped from the whole read, and a selected window's notice
// travels in Notice instead of splitting the rendered body.
func TestUseSkillDoc_FilesystemMarkdownIsUnnumberedAndNoticeDistinct(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	const markdown = "# Title\n\n```go\nfunc main() {}\n```\nline5\nline6\n"
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), markdown)

	s := newSkillDocSession(t, SessionConfig{}, withDir(root))
	res := callUseSkillDoc(s, "alpha", "references/doc.md")
	if res.IsError {
		t.Fatalf("filesystem companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.HasPrefix(doc.Content, "# Title") {
		t.Fatalf("content does not start with the unnumbered heading: %q", doc.Content)
	}
	if strings.Contains(doc.Content, "1\t") || strings.Contains(doc.Content, "1:") {
		t.Fatalf("content carries read_file row prefixes: %q", doc.Content)
	}
	if !strings.Contains(doc.Content, "```go\nfunc main() {}\n```") {
		t.Fatalf("fenced code block was not preserved verbatim: %q", doc.Content)
	}
	if doc.Notice != "" {
		t.Fatalf("whole read produced a notice: %q", doc.Notice)
	}

	t.Run("selected window keeps its notice distinct", func(t *testing.T) {
		s := newSkillDocSession(t, SessionConfig{}, withDir(root))
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
			Matcher: "Read", Type: "command", Timeout: 5,
			Command: `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"limit":2}}}'`,
		})
		s.hookRunner = runner

		res := callUseSkillDoc(s, "alpha", "references/doc.md")
		if res.IsError {
			t.Fatalf("windowed companion read: %s", res.Output)
		}
		doc := decodeSkillDocEnvelope(t, res.FullOutput)
		if doc.Content != "# Title\n" {
			t.Fatalf("windowed content = %q, want only the unnumbered first two lines", doc.Content)
		}
		if doc.Notice == "" || !strings.HasPrefix(doc.Notice, "[") {
			t.Fatalf("window notice was not carried separately: %q", doc.Notice)
		}
	})
}

// TestUseSkillDoc_OutputLimitEnforcesCompleteEnvelope proves a configured
// use_skill output limit can never deliver a partial skill-doc JSON envelope:
// past the limit the call is the typed complete-delivery failure, and within
// the limit the envelope decodes with no activation state.
func TestUseSkillDoc_OutputLimitEnforcesCompleteEnvelope(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	writeSkillMD(t, root, "alpha", "---\nname: alpha\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(root, "skills", "alpha", "references", "doc.md"), strings.Repeat("DOC_CONTENT_4f1d\n", 20))

	configFor := func(t *testing.T, skillName string, maxChars int) SessionConfig {
		t.Helper()
		cfg := SessionConfig{}
		if skillName == skill.UsingCodeModeSkillName {
			cfg = codeModeDocConfig(t)
		}
		cfg.ToolOutputLimits = map[string]schema.ToolOutputLimit{
			"use_skill": {MaxChars: maxChars, Strategy: schema.TruncHeadTail},
		}
		return cfg
	}

	for _, tc := range []struct{ name, skill, doc string }{
		{"bundled", skill.UsingCodeModeSkillName, "references/api-reference.md"},
		{"filesystem", "alpha", "references/doc.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("over limit fails complete delivery", func(t *testing.T) {
				s := newSkillDocSession(t, configFor(t, tc.skill, 64), withDir(root))
				call := useSkillDocCall("doc-call", tc.skill, tc.doc)
				res := s.reg.ExecuteCall(context.Background(), s.currentEnv(), call)
				if !res.IsError || !errors.Is(res.Err, tool.ErrCompleteOutputExceedsLimit) {
					t.Fatalf("over-limit doc read = IsError=%v Err=%v Output=%q", res.IsError, res.Err, res.Output)
				}
				if strings.Contains(res.Output, "<skill-doc>") || strings.Contains(res.FullOutput, "<skill-doc>") {
					t.Fatalf("complete-delivery failure leaked a partial envelope: output=%q full=%q", res.Output, res.FullOutput)
				}
				if state := s.skillTurnStateForToolRound([]llm.ToolCallData{call}, []tool.ExecResult{res}); state != nil {
					t.Fatalf("over-limit companion doc projected Turn.SkillState: %+v", state)
				}
			})

			t.Run("generous limit decodes with no activation state", func(t *testing.T) {
				s := newSkillDocSession(t, configFor(t, tc.skill, 1_000_000), withDir(root))
				call := useSkillDocCall("doc-call", tc.skill, tc.doc)
				res := s.reg.ExecuteCall(context.Background(), s.currentEnv(), call)
				if res.IsError {
					t.Fatalf("generous-limit doc read: %s", res.Output)
				}
				doc := decodeSkillDocEnvelope(t, res.FullOutput)
				if doc.Skill != tc.skill || doc.Doc != tc.doc || doc.Content == "" {
					t.Fatalf("skill-doc envelope = %+v", doc)
				}
				if res.ToolState != nil {
					t.Fatalf("companion doc result carried activation state: %s", res.ToolState)
				}
				if state := s.skillTurnStateForToolRound([]llm.ToolCallData{call}, []tool.ExecResult{res}); state != nil {
					t.Fatalf("companion doc projected Turn.SkillState: %+v", state)
				}
			})
		})
	}
}

// TestExtractSkillDocContent_Shapes covers the read_file result shapes the
// companion-doc extraction must rewrite beyond the ordinary numbered window:
// an unnumbered huge-file tail, a past-EOF or notice-only read, and an output
// the registry truncated.
func TestExtractSkillDocContent_Shapes(t *testing.T) {
	t.Parallel()
	t.Run("unnumbered tail", func(t *testing.T) {
		res := tool.ExecResult{
			Output:             "[tail huge.jsonl: 2 lines from -2 (>2 MiB, unnumbered)]\n{\"id\":1}\n{\"id\":2}\n[10 more tail lines; offset=-10]\n",
			ReadUnnumberedTail: true,
			StructuredValue:    map[string]any{"numbered": false, "header_lines": 1, "shown_lines": 2},
		}
		content, notice := extractSkillDocContent(res)
		if content != "{\"id\":1}\n{\"id\":2}" {
			t.Fatalf("unnumbered tail content = %q", content)
		}
		if !strings.Contains(notice, "tail huge.jsonl") || !strings.Contains(notice, "10 more tail lines") {
			t.Fatalf("unnumbered tail notice = %q", notice)
		}
	})

	t.Run("past EOF notice only", func(t *testing.T) {
		res := tool.ExecResult{
			Output:          "[offset=5 past EOF (3 lines)]",
			ReadPastEOF:     true,
			StructuredValue: map[string]any{"numbered": false},
		}
		content, notice := extractSkillDocContent(res)
		if content != "" || notice != "[offset=5 past EOF (3 lines)]" {
			t.Fatalf("past EOF content=%q notice=%q", content, notice)
		}
	})

	t.Run("plain unnumbered output passes through", func(t *testing.T) {
		res := tool.ExecResult{Output: "hello\n", StructuredValue: map[string]any{"numbered": false}}
		content, notice := extractSkillDocContent(res)
		if content != "hello\n" || notice != "" {
			t.Fatalf("plain content=%q notice=%q", content, notice)
		}
	})

	t.Run("registry-truncated output", func(t *testing.T) {
		res := tool.ExecResult{
			Output:          "1\t# Title\n2\t\n\n[Output truncated: 4000 characters removed from the middle.]\n\n48\tlast\n[Tool output was truncated.]\n[Lines 3-47 were cut; read_file with offset=3 limit=45 returns them.]\n",
			Truncated:       true,
			StructuredValue: map[string]any{"numbered": true},
		}
		content, notice := extractSkillDocContent(res)
		if !strings.Contains(content, "# Title") || !strings.Contains(content, "last") {
			t.Fatalf("truncated content lost its body: %q", content)
		}
		if strings.Contains(content, "\t") || strings.Contains(content, "[") {
			t.Fatalf("truncated content kept prefixes or notices: %q", content)
		}
		if strings.Count(notice, "\n") != 2 || !strings.Contains(notice, "were cut") {
			t.Fatalf("truncated notice = %q", notice)
		}
	})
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

// writeExternalSkillDocFixture places an ordinary filesystem skill outside the
// workspace root, with one existing companion, one subdirectory, and no file
// at references/missing.md.
func writeExternalSkillDocFixture(t *testing.T) (skillsDir, skillDir string) {
	t.Helper()
	outside := skillFixtureRoot(t)
	skillsDir = filepath.Join(outside, "skills")
	skillDir = filepath.Join(skillsDir, "ext-skill")
	writeDocFile(t, filepath.Join(skillDir, "SKILL.md"), "---\nname: ext-skill\ndescription: fixture\n---\nBODY\n")
	writeDocFile(t, filepath.Join(skillDir, "references", "exists.md"), "EXISTS_be31\n")
	if err := os.MkdirAll(filepath.Join(skillDir, "references", "subdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	return skillsDir, skillDir
}

// TestUseSkillDoc_RestrictedOutsideRootsNoExistenceOracle proves a companion
// read of a skill outside the restricted read roots reaches read_file's sandbox
// containment denial for every target shape, so an unprivileged model learns
// nothing about whether a path outside its roots exists or what type it is.
func TestUseSkillDoc_RestrictedOutsideRootsNoExistenceOracle(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	skillsDir, skillDir := writeExternalSkillDocFixture(t)
	docs := []string{"references/exists.md", "references/missing.md", "references/subdir"}

	s := newSkillDocSession(t, SessionConfig{NonInteractive: true, SkillsDirs: []string{skillsDir}},
		withDir(root), withEnv(restrictedSkillDocEnv(t, root)))
	if d, ok := s.skills.Entries["ext-skill"]; !ok || d.Bundled {
		t.Fatalf("ext-skill descriptor = %+v present=%v, want a discovered filesystem skill", d, ok)
	}

	var wantShape *sandbox.DeniedError
	for _, doc := range docs {
		res := callUseSkillDoc(s, "ext-skill", doc)
		if !res.IsError {
			t.Fatalf("%s: outside-root companion read succeeded: %q", doc, res.FullOutput)
		}
		denied, ok := sandbox.AsDenied(res.Err)
		if !ok {
			t.Fatalf("%s: want a sandbox denial, got %v (output %q)", doc, res.Err, res.Output)
		}
		if res.Output != denied.Error() {
			t.Fatalf("%s: model-facing output %q is not the sandbox denial %q", doc, res.Output, denied.Error())
		}
		if wantShape == nil {
			wantShape = denied
			continue
		}
		if denied.Tool != wantShape.Tool || denied.Mode != wantShape.Mode ||
			denied.Reason != wantShape.Reason || denied.ReasonKind != wantShape.ReasonKind {
			t.Fatalf("%s: denial shape = %+v, want the same shape as %+v", doc, denied, wantShape)
		}
	}
	if wantShape.ReasonKind != sandbox.DenialOutsideReadRoots {
		t.Fatalf("denial reason kind = %v, want outside read roots", wantShape.ReasonKind)
	}
	if !strings.Contains(wantShape.Path, skillDir) {
		t.Fatalf("denial path = %q, want the requested companion path beneath %q", wantShape.Path, skillDir)
	}

	t.Run("PreToolUse read hook runs before missing handling", func(t *testing.T) {
		capture := filepath.Join(t.TempDir(), "hook-input.json")
		command := fmt.Sprintf(`cat >> %q; echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"DENY_MISSING_6c2d"}}'`, capture)
		s := newSkillDocSession(t, SessionConfig{NonInteractive: true, SkillsDirs: []string{skillsDir}},
			withDir(root), withEnv(restrictedSkillDocEnv(t, root)))
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Read", Type: "command", Command: command, Timeout: 5})
		s.hookRunner = runner

		res := callUseSkillDoc(s, "ext-skill", "references/missing.md")
		if !res.IsError || !strings.Contains(res.FullOutput, "DENY_MISSING_6c2d") {
			t.Fatalf("read hook denial did not reach the missing companion read: %+v", res)
		}
		input, err := os.ReadFile(capture)
		if err != nil {
			t.Fatalf("read hook input capture: %v", err)
		}
		if !strings.Contains(string(input), "missing.md") {
			t.Fatalf("read hook did not see the missing companion path: %s", input)
		}
	})
}

// TestUseSkillDoc_RestrictedOutsideRootsEscalationApproval proves an interactive
// session can approve reading a companion doc outside the restricted roots, and
// that the denial is the same curable read_file denial an approval can cure.
func TestUseSkillDoc_RestrictedOutsideRootsEscalationApproval(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	skillsDir, _ := writeExternalSkillDocFixture(t)
	s := newSkillDocSession(t, SessionConfig{SkillsDirs: []string{skillsDir}},
		withDir(root), withEnv(restrictedSkillDocEnv(t, root)))
	s.SetSubscriberCountFunc(func() int { return 1 })

	done := make(chan tool.ExecResult, 1)
	go func() { done <- callUseSkillDoc(s, "ext-skill", "references/exists.md") }()

	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve approve: %v", err)
	}
	res := <-done
	if res.IsError {
		t.Fatalf("approved outside-root companion read: %s", res.Output)
	}
	doc := decodeSkillDocEnvelope(t, res.FullOutput)
	if !strings.Contains(doc.Content, "EXISTS_be31") {
		t.Fatalf("approved companion content = %q", doc.Content)
	}
}

// toolResultsSkillState returns the SkillTurnState the round carrying callID
// persisted (nil when it recorded none) and whether that result is an error.
func toolResultsSkillState(t *testing.T, s *Session, callID string) (*schema.SkillTurnState, bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.history {
		turn := &s.history[i]
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return turn.SkillState, part.ToolResult.IsError
			}
		}
	}
	t.Fatalf("no tool-results turn recorded for call %s", callID)
	return nil, false
}

// TestUseSkillDoc_PreToolUseSkillHookDenialDoesNotProjectFailedActivation
// proves a companion-doc call refused before dispatch is still classified from
// its effective arguments, while an ordinary activation refused the same way
// keeps its failed activation outcome.
func TestUseSkillDoc_PreToolUseSkillHookDenialDoesNotProjectFailedActivation(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	deny := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"SKILL_DENY_2f81"}}'`
	addDoc := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"doc":"references/api-reference.md"}}}'`
	clearDoc := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","updatedInput":{"doc":""}}}'`
	cases := []struct {
		name      string
		command   string
		call      llm.ToolCallData
		wantError bool
		wantState bool
	}{
		{"doc call denied", deny, useSkillDocCall("skill-doc-1", skill.UsingCodeModeSkillName, "references/api-reference.md"), true, false},
		{"activation denied", deny, useSkillDocCall("skill-act-1", skill.UsingCodeModeSkillName, ""), true, true},
		{"updatedInput adds doc", addDoc, useSkillDocCall("skill-add-1", skill.UsingCodeModeSkillName, ""), false, false},
		{"updatedInput clears doc", clearDoc, useSkillDocCall("skill-clear-1", skill.UsingCodeModeSkillName, "references/api-reference.md"), false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
				calls++
				if calls == 1 {
					return agenttest.ToolCallResponse(tc.call)
				}
				return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
			}}
			s := newSession(t, withAdapter(adapter), withDir(root), withConfig(codeModeDocConfig(t)),
				withProfile(newAnthropicProfile("claude-test")))
			runner := hooks.NewRunner(nil, "")
			runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "Skill", Type: "command", Command: tc.command, Timeout: 5})
			s.hookRunner = runner

			if _, err := s.ProcessInput(context.Background(), "REQUEST_skill_doc_hook", nil); err != nil {
				t.Fatal(err)
			}
			state, isErr := toolResultsSkillState(t, s, tc.call.ID)
			if isErr != tc.wantError {
				t.Fatalf("tool result IsError = %v, want %v", isErr, tc.wantError)
			}
			if tc.wantState {
				if state == nil || len(state.Outcomes) == 0 {
					t.Fatalf("activation call projected no SkillTurnState: %+v", state)
				}
				return
			}
			if state != nil {
				t.Fatalf("companion-doc call projected SkillTurnState: %+v", state)
			}
		})
	}
}
