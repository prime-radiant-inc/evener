package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/readhistory"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// newResultToolSession builds a session exactly like newSession but returns
// NewSession's error instead of failing the test, so both a config-validation
// refusal and its passing counterpart can be observed.
func newResultToolSession(t *testing.T, profile *provider.Profile, cfg SessionConfig) (*Session, error) {
	t.Helper()
	return newResultToolSessionOn(t, profile, cfg, execenv.NewLocalExecutionEnvironment(t.TempDir()))
}

// newResultToolSessionOn is newResultToolSession over a caller-supplied
// environment, so a test can carry a sandbox policy.
func newResultToolSessionOn(t *testing.T, profile *provider.Profile, cfg SessionConfig, env execenv.ExecutionEnvironment) (*Session, error) {
	t.Helper()
	if cfg.MaxSubagentDepth == 0 {
		cfg.MaxSubagentDepth = 1
	}
	if cfg.AgentsDocPath == "" {
		cfg.AgentsDocPath = filepath.Join(t.TempDir(), "no-personal-AGENTS.md")
	}
	cfg.testOnly.skipGitSnapshot = true
	cfg.testOnly.minimalSystemPrompt = true
	cfg.testOnly.noSyncJobStore = true
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	if profile.ConfiguredCheapModel() == "" {
		profile = withTestSessionNamer(client, profile)
	}
	return NewSession(client, profile, env, cfg)
}

// resultToolWrapperEnv gives a real local environment a kernel-sandbox wrapper,
// so the session sees a resolved sandbox policy.
type resultToolWrapperEnv struct {
	execenv.ExecutionEnvironment
	wrapper *sandbox.Wrapper
}

func (e resultToolWrapperEnv) KernelWrapper() *sandbox.Wrapper { return e.wrapper }

// resultToolSandboxWrapper builds a kernel wrapper for the given network
// policy, so a test can drive providerWebSearchEnabled's net-off branch.
func resultToolSandboxWrapper(t *testing.T, network bool) *sandbox.Wrapper {
	t.Helper()
	wrapper, err := sandbox.NewWrapper(sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Network: network,
		Backend: sandbox.BackendBwrap,
	}, "/fake/bwrap", sandbox.SessionDirs{Scratch: "/fake/session-tmp"})
	if err != nil {
		t.Fatalf("sandbox.NewWrapper: %v", err)
	}
	return wrapper
}

// requireResultToolRejected asserts NewSession refuses cfg's ResultToolName with
// the collision refusal specifically: an error that names both the flag and the
// offending value. Asserting the message, not merely a non-nil error, keeps a
// probe from passing on an unrelated construction failure.
func requireResultToolRejected(t *testing.T, profile *provider.Profile, cfg SessionConfig) {
	t.Helper()
	sess, err := newResultToolSession(t, profile, cfg)
	if err == nil {
		sess.Close()
		t.Fatalf("NewSession accepted the colliding ResultToolName %q", cfg.ResultToolName)
	}
	if !strings.Contains(err.Error(), "--result-tool-name") {
		t.Fatalf("error %q does not name the --result-tool-name flag", err)
	}
	if !strings.Contains(err.Error(), cfg.ResultToolName) {
		t.Fatalf("error %q does not name the offending value %q", err, cfg.ResultToolName)
	}
}

// requireResultToolShape asserts the tool registered under name is the result
// tool — communicate's parameters survived the rename or adoption.
func requireResultToolShape(t *testing.T, sess *Session, name string) {
	t.Helper()
	reg := sess.reg.Get(name)
	if reg == nil {
		t.Fatalf("result tool %q not registered", name)
	}
	props, _ := reg.Definition.Parameters["properties"].(map[string]any)
	for _, want := range []string{"content", "next"} {
		if _, ok := props[want]; !ok {
			t.Fatalf("result tool %q lacks communicate's %q parameter: %v", name, want, props)
		}
	}
}

// TestNewSessionRejectsResultToolNameCollidingWithNativeTool pins issue #4218:
// a ResultToolName that names one of Evener's own tools must be refused at
// session construction, so no adoption, overwrite, or strip path can leave the
// session without a usable result tool. The cases cover one name from each
// registration group, including the groups that register around the result tool
// (ask_user, use_skill, the transcript and doctor tools) and the memory_ prefix
// that filterUnavailableMemoryTools strips.
func TestNewSessionRejectsResultToolNameCollidingWithNativeTool(t *testing.T) {
	memoryDir := t.TempDir()
	cases := []struct {
		name string
		cfg  SessionConfig
	}{
		{"file tool", SessionConfig{ResultToolName: "read_file"}},
		{"memory tool registered", SessionConfig{ResultToolName: "memory_write", MemoryStateRoot: memoryDir}},
		{"memory tool under disabled memory", SessionConfig{ResultToolName: "memory_write", DisableMemory: true}},
		{"reserved memory prefix, unregistered tool", SessionConfig{ResultToolName: "memory_future", DisableMemory: true}},
		{"job tool", SessionConfig{ResultToolName: "job_list"}},
		{"delegate", SessionConfig{ResultToolName: "delegate"}},
		{"worktree tool", SessionConfig{ResultToolName: "manage_worktree"}},
		{"task tool", SessionConfig{ResultToolName: "task_list"}},
		{"notes tool", SessionConfig{ResultToolName: "notes_read"}},
		{"ask_user on an interactive root", SessionConfig{ResultToolName: "ask_user"}},
		// ask_user's name carries name-keyed dispatch (registry normalization)
		// and restore semantics, so it is unusable even where no question tool
		// is registered.
		{"ask_user with no question tool registered", SessionConfig{ResultToolName: "ask_user", NonInteractive: true}},
		{"skill tool", SessionConfig{ResultToolName: "use_skill"}},
		{"transcript tool", SessionConfig{ResultToolName: "doctor_evener", StateDir: t.TempDir()}},
		{"compact tool", SessionConfig{ResultToolName: "compact_context"}},
		// One-shot runs drop ceremony tools after the result tool's collision
		// check, so their names must still be refused rather than adopted.
		{"one-shot notes_agent_set tool", SessionConfig{ResultToolName: "notes_agent_set", TurnEndsProcess: true}},
		{"one-shot notes_read tool", SessionConfig{ResultToolName: "notes_read", TurnEndsProcess: true}},
		{"one-shot urls_add tool", SessionConfig{ResultToolName: "urls_add", TurnEndsProcess: true}},
		{"one-shot urls_remove tool", SessionConfig{ResultToolName: "urls_remove", TurnEndsProcess: true}},
		{"one-shot manage_worktree tool", SessionConfig{ResultToolName: "manage_worktree", TurnEndsProcess: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireResultToolRejected(t, NewOpenAIProfile("gpt-5.2"), tc.cfg)
		})
	}
}

// TestNewSessionRejectsResultToolNameCollidingWithProviderWireName covers the
// provider-visible wire namespace: a name that exists only as a profile's
// rename of a registered tool (openai's exec_command for shell) is suppressed
// from the advertised list by rebuildToolDefsCache, so the session would have
// no usable result tool at all.
func TestNewSessionRejectsResultToolNameCollidingWithProviderWireName(t *testing.T) {
	cases := []struct {
		name    string
		profile *provider.Profile
		value   string
	}{
		{"openai shell alias", NewOpenAIProfile("gpt-5.2"), "exec_command"},
		{"openai grep alias", NewOpenAIProfile("gpt-5.2"), "grep_files"},
		{"google shell alias", newGeminiProfile("gemini-test"), "run_shell_command"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireResultToolRejected(t, tc.profile, SessionConfig{ResultToolName: tc.value})
		})
	}
}

// TestNewSessionRejectsResultToolNameOfProfileDeclaredTool covers a native name
// that only some provider profiles declare: list_dir rides with a google profile.
func TestNewSessionRejectsResultToolNameOfProfileDeclaredTool(t *testing.T) {
	requireResultToolRejected(t, newGeminiProfile("gemini-test"), SessionConfig{ResultToolName: "list_dir", StateDir: t.TempDir()})
}

func TestNewSessionAllowsWebSearchResultToolNameOnGoogle(t *testing.T) {
	sess, err := newResultToolSession(t, withWebSearch(newGeminiProfile("gemini-test"), true), SessionConfig{ResultToolName: "web_search", StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession refused ResultToolName=web_search on Google: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	requireResultToolShape(t, sess, "web_search")
}

// TestNewSessionRejectsResultToolNameOfProviderNativeWebSearch covers the name
// the protocol layer injects itself: a profile that serves provider-native web
// search makes the request carry a server-side web_search tool, and the
// anthropic protocol strips any function tool of that name first
// (llm/providers/anthropic/request.go), so a result tool renamed web_search is
// dropped from the request and the session cannot report.
func TestNewSessionRejectsResultToolNameOfProviderNativeWebSearch(t *testing.T) {
	cases := []struct {
		name    string
		profile *provider.Profile
	}{
		{"anthropic native search", withWebSearch(newAnthropicProfile("claude-test"), true)},
		{"responses native search", withWebSearch(NewOpenAIProfile("gpt-5.2"), true)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireResultToolRejected(t, tc.profile, SessionConfig{ResultToolName: "web_search"})
		})
	}
}

// TestNewSessionAllowsProviderNativeWebSearchNameOnChatCompletions is the
// precision control for the protocol half of the native reservation: chat
// completions injects no server-side web_search, so the name is free even when
// the row reports the capability.
func TestNewSessionAllowsProviderNativeWebSearchNameOnChatCompletions(t *testing.T) {
	profile := withWebSearch(newOpenAICompatProfile("openrouter", "openai/gpt-test", 0), true)
	sess, err := newResultToolSession(t, profile, SessionConfig{ResultToolName: "web_search"})
	if err != nil {
		t.Fatalf("NewSession refused a name on a protocol that injects no native tool: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	requireResultToolShape(t, sess, "web_search")
}

// TestNewSessionAllowsResultToolNameNoToolHolds is the precision control: the
// check is derived from what this session actually uses, so a name whose
// reservation is conditional on this session's configuration stays usable, and
// the accepted result tool is still communicate underneath.
func TestNewSessionAllowsResultToolNameNoToolHolds(t *testing.T) {
	cases := []struct {
		name string
		cfg  SessionConfig
	}{
		// memory_foo is usable while this session has memory.
		{"memory prefix while memory is bound", SessionConfig{ResultToolName: "memory_foo", MemoryStateRoot: t.TempDir()}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), tc.cfg)
			if err != nil {
				t.Fatalf("NewSession refused a name this session does not use: %v", err)
			}
			t.Cleanup(func() { sess.Close() })
			requireResultToolShape(t, sess, tc.cfg.ResultToolName)
		})
	}
}

// TestNewSessionAllowsProviderNativeWebSearchNameWhenNetOff is the precision
// control for the provider-native reservation: with network egress denied,
// providerWebSearchEnabled (session_model_call.go) is false, so no server-side
// web_search is injected and the name is free.
func TestNewSessionAllowsProviderNativeWebSearchNameWhenNetOff(t *testing.T) {
	profile := withWebSearch(NewOpenAIProfile("gpt-5.2"), true)
	env := resultToolWrapperEnv{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
		wrapper:              resultToolSandboxWrapper(t, false),
	}
	sess, err := newResultToolSessionOn(t, profile, SessionConfig{ResultToolName: "web_search"}, env)
	if err != nil {
		t.Fatalf("NewSession refused a name with native web search disabled by net=off: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	requireResultToolShape(t, sess, "web_search")
}

// TestNewSessionAllowsNonNativeResultToolName is the rename positive control: a
// ResultToolName that is not one of Evener's tools still renames the result
// tool, and the native tools stay intact.
func TestNewSessionAllowsNonNativeResultToolName(t *testing.T) {
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		ResultToolName:   "respond",
		MemoryStateRoot:  t.TempDir(),
	}))
	requireResultToolShape(t, s, "respond")
	if s.reg.Get("memory_write") == nil {
		t.Fatal("renaming the result tool removed the native memory_write tool")
	}
}

// TestRestoreRefusesPersistedCollidingResultToolName pins the fail-closed
// restore behavior: a session persisted (before this fix) with a
// ResultToolName that collides is refused rather than resumed into a session
// with no usable result tool.
func TestRestoreRefusesPersistedCollidingResultToolName(t *testing.T) {
	meta := schema.SessionMeta{
		ID:        "restore-colliding-result-tool",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{ResultToolName: "memory_write", MemoryStateRoot: t.TempDir()}).toSnapshot(),
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
	restored, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err == nil {
		restored.Close()
		t.Fatal("restore accepted a persisted colliding ResultToolName")
	}
	if !strings.Contains(err.Error(), "--result-tool-name") || !strings.Contains(err.Error(), "memory_write") {
		t.Fatalf("restore error %q does not name the flag and the offending value", err)
	}
}

// TestNewSessionRefusesEveryNameItsOwnRegistryRegisters is the drift guard. It
// derives the native name set from the real registration path — a session built
// with no override — rather than a hand-maintained list, then proves a session
// carrying each of those names as its ResultToolName is refused with the
// collision refusal. If a future intrinsic tool registers after the result
// tool, the corresponding probe succeeds and this test fails, so the ordering
// the fix relies on cannot rot silently.
func TestNewSessionRefusesEveryNameItsOwnRegistryRegisters(t *testing.T) {
	cases := []struct {
		name    string
		profile *provider.Profile
		memory  bool
	}{
		{"openai with memory", NewOpenAIProfile("gpt-5.2"), true},
		{"google", newGeminiProfile("gemini-test"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := SessionConfig{StateDir: t.TempDir()}
			if tc.memory {
				cfg.MemoryStateRoot = t.TempDir()
			}
			ref, err := newResultToolSession(t, tc.profile, cfg)
			if err != nil {
				t.Fatalf("reference session: %v", err)
			}
			t.Cleanup(func() { ref.Close() })
			names := ref.reg.Names()
			if len(names) < 20 {
				t.Fatalf("reference registry looks too small to be a drift guard: %v", names)
			}
			nameMap := tc.profile.ToolNameMap()
			for _, name := range names {
				if name == tool.DefaultResultToolName {
					continue
				}
				if name == "tool_search" {
					cfg.ResultToolName = name
					sess, err := newResultToolSession(t, tc.profile, cfg)
					if err != nil {
						t.Fatalf("NewSession refused ResultToolName=%q (expected precedence over discovery shim): %v", name, err)
					}
					requireResultToolShape(t, sess, name)
					if sess.hasDeferredToolsLocked() {
						t.Fatalf("ResultToolName=%q left tools deferred without discovery", name)
					}
					sess.Close()
					continue
				}
				cfg.ResultToolName = name
				requireResultToolRejected(t, tc.profile, cfg)
				// A registered tool's provider-visible alias is taken too.
				if wire, ok := nameMap[name]; ok && wire != name {
					cfg.ResultToolName = wire
					requireResultToolRejected(t, tc.profile, cfg)
				}
			}
		})
	}
}

// profilePlaceholderPointer identifies the executor
// toolcatalog.BuildProfileToolRegistry installs for profile definitions it
// seeds. Every placeholder uses that one executor (the named
// profilePlaceholderExecutor), so a registered tool whose
// Exec has this code pointer was never wired.
func profilePlaceholderPointer(t *testing.T) uintptr {
	t.Helper()
	reg, err := toolcatalog.BuildProfileToolRegistry([]llm.ToolDefinition{{Name: "placeholder_probe", Description: "placeholder probe"}})
	if err != nil {
		t.Fatal(err)
	}
	probe := reg.Get("placeholder_probe")
	if probe == nil || probe.Exec == nil {
		t.Fatal("BuildProfileToolRegistry did not seed the probe tool")
	}
	return reflect.ValueOf(probe.Exec).Pointer()
}

// TestResultToolAdvertisementHasNoUnwiredPlaceholder pins issue #4906: renaming
// the result tool must replace the canonical communicate registration, not
// leave it advertised alongside the configured name with the profile registry's
// placeholder executor. The default name keeps its canonical registration.
func TestResultToolAdvertisementHasNoUnwiredPlaceholder(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		cfg          SessionConfig
		wantResult   string
		absentResult string
	}{
		{"empty name keeps communicate", SessionConfig{}, tool.DefaultResultToolName, ""},
		{"explicit default keeps communicate", SessionConfig{ResultToolName: tool.DefaultResultToolName}, tool.DefaultResultToolName, ""},
		{"renamed result tool replaces communicate", SessionConfig{ResultToolName: "respond"}, "respond", tool.DefaultResultToolName},
	}
	placeholder := profilePlaceholderPointer(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), tc.cfg)
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			t.Cleanup(func() { sess.Close() })

			advertised := sess.ToolDefinitions()
			names := make(map[string]bool, len(advertised))
			for _, def := range advertised {
				names[def.Name] = true
			}
			if !names[tc.wantResult] {
				t.Fatalf("advertised tools do not include the configured result tool %q: %v", tc.wantResult, names)
			}
			if tc.absentResult != "" {
				if names[tc.absentResult] {
					t.Errorf("advertised tools include %q alongside the configured result tool %q", tc.absentResult, tc.wantResult)
				}
				if sess.reg.Get(tc.absentResult) != nil {
					t.Errorf("registry still holds %q alongside the configured result tool %q", tc.absentResult, tc.wantResult)
				}
			}
			requireResultToolShape(t, sess, tc.wantResult)
			for _, def := range advertised {
				if def.Name != tc.wantResult {
					continue
				}
				props, _ := def.Parameters["properties"].(map[string]any)
				for _, want := range []string{"content", "next"} {
					if _, ok := props[want]; !ok {
						t.Errorf("advertised result tool %q lacks communicate's %q parameter: %v", tc.wantResult, want, props)
					}
				}
				break
			}

			res := sess.reg.ExecuteCall(context.Background(), sess.currentEnv(), llm.ToolCallData{
				ID:        "result-tool-call",
				Name:      tc.wantResult,
				Arguments: json.RawMessage(`{"content":"advertised result tool","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
			})
			if res.IsError {
				t.Fatalf("dispatching the configured result tool %q failed: %s", tc.wantResult, res.Output)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(res.Output), &body); err != nil {
				t.Fatalf("decode result tool output %q: %v", res.Output, err)
			}
			if body["accepted"] != true {
				t.Fatalf("result tool %q was not accepted: %v", tc.wantResult, body)
			}
			if !sess.communicated() {
				t.Fatalf("dispatching the configured result tool %q did not capture a result", tc.wantResult)
			}

			// The prompt's unavailable-provider-tool list compares profile tools
			// with the advertised set; the renamed result tool must not make the
			// canonical name look unavailable.
			data, _ := sess.buildPromptData(sess.currentEnv())
			if slices.Contains(data.UnavailableProfileToolNames, tool.DefaultResultToolName) {
				t.Errorf("prompt lists %q as an unavailable provider tool although the configured result tool is %q", tool.DefaultResultToolName, tc.wantResult)
			}

			canonicalByWire := make(map[string]string)
			for canonical, wire := range sess.profile.ToolNameMap() {
				canonicalByWire[wire] = canonical
			}
			for _, def := range advertised {
				canonical := def.Name
				if mapped, ok := canonicalByWire[def.Name]; ok {
					canonical = mapped
				}
				registered := sess.reg.Get(canonical)
				if registered == nil || registered.Exec == nil {
					t.Errorf("advertised tool %q has no registered executor", def.Name)
					continue
				}
				if reflect.ValueOf(registered.Exec).Pointer() == placeholder {
					t.Errorf("advertised tool %q keeps the profile registry's placeholder executor", def.Name)
				}
			}
		})
	}
}

// TestInvalidResultToolNameRefusesSession pins the configuration-error half of
// issue #4906's fix: ResultToolName is validated only when the result tool is
// registered, so a failed registration must refuse session construction rather
// than leave a session whose advertised set has no result tool at all.
func TestInvalidResultToolNameRefusesSession(t *testing.T) {
	t.Parallel()
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), SessionConfig{ResultToolName: "respond-result"})
	if err == nil {
		var names []string
		for _, def := range sess.ToolDefinitions() {
			names = append(names, def.Name)
		}
		sess.Close()
		t.Fatalf("NewSession accepted the invalid result tool name %q; advertised tools: %v", "respond-result", names)
	}
	if _, ok := errors.AsType[*llm.ConfigurationError](err); !ok {
		t.Fatalf("NewSession error is %T, want a *llm.ConfigurationError for the invalid tool name", err)
	}
}

// assertResultToolName checks the result tool name selected by a real session.
func assertResultToolName(t *testing.T, cfg SessionConfig, want string) {
	t.Helper()
	sess, err := newResultToolSession(t, NewOpenAIProfile("gpt-5.2"), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	if got := sess.resultToolName(); got != want {
		t.Fatalf("resultToolName = %q, want %q", got, want)
	}
}

func TestResultToolName_Default(t *testing.T) {
	t.Parallel()
	assertResultToolName(t, SessionConfig{}, "communicate")
}

func TestResultToolName_Custom(t *testing.T) {
	t.Parallel()
	assertResultToolName(t, SessionConfig{ResultToolName: "custom_result"}, "custom_result")
}

// TestResultToolName covers the resultToolName helper.
func TestResultToolName(t *testing.T) {
	t.Parallel()
	t.Run("default", func(t *testing.T) {
		assertResultToolName(t, SessionConfig{}, "communicate")
	})
	t.Run("custom", func(t *testing.T) {
		assertResultToolName(t, SessionConfig{ResultToolName: "custom_tool"}, "custom_tool")
	})
}

// TestCommunicate_ProfileOverridesPreservedByResultToolName catches adopting
// the default definition instead of the profile's schema when the tool is renamed.
func TestCommunicate_ProfileOverridesPreservedByResultToolName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		replaceOutput bool
		decisions     []string
		fields        map[string]string
		required      []string
		output        string
		invalidOutput []string
	}{
		{
			name:          "no overrides",
			fields:        map[string]string{"message": "string", "data": "object", "artifacts": "array"},
			output:        `{"message":"structured-sentinel","data":{},"artifacts":[]}`,
			invalidOutput: []string{`{"wrong":true}`, `{"data":false}`},
		},
		{
			name:          "output replacement",
			replaceOutput: true,
			fields:        map[string]string{"plan": "string"},
			required:      []string{"plan"},
			output:        `{"plan":"plan-sentinel"}`,
			invalidOutput: []string{`{}`, `{"plan":42}`, `{"plan":"p","data":{}}`},
		},
		{
			name:          "allowed decisions",
			decisions:     []string{"approved", "rejected"},
			fields:        map[string]string{"message": "string", "data": "object", "artifacts": "array", "decision": "string"},
			required:      []string{"decision"},
			output:        `{"message":"","data":{},"artifacts":[],"decision":"approved"}`,
			invalidOutput: []string{`{"message":"","data":{},"artifacts":[]}`, `{"message":"","data":{},"artifacts":[],"decision":"unknown"}`},
		},
		{
			name:          "replacement and decisions",
			replaceOutput: true,
			decisions:     []string{"approved", "rejected"},
			fields:        map[string]string{"plan": "string", "decision": "string"},
			required:      []string{"plan", "decision"},
			output:        `{"plan":"plan-sentinel","decision":"approved"}`,
			invalidOutput: []string{`{"plan":"p"}`, `{"decision":"approved"}`, `{"plan":"p","decision":"unknown"}`},
		},
	}
	for _, name := range []string{"communicate", "respond"} {
		for _, tc := range cases {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				p := NewOpenAIProfile("gpt-5.2")
				if tc.replaceOutput {
					p = WithCommunicateOutputSchema(p, map[string]any{
						"type":                 "object",
						"additionalProperties": false,
						"properties":           map[string]any{"plan": map[string]any{"type": "string"}},
						"required":             []string{"plan"},
					})
				}
				p = WithAllowedDecisions(p, tc.decisions)
				before := mustJSON(t, p.ToolDefinitions())
				var output map[string]any
				if err := json.Unmarshal([]byte(tc.output), &output); err != nil {
					t.Fatal(err)
				}
				args := map[string]any{"content": "visible-sentinel", "next": "send_and_end_turn", "output": output}
				rawArgs := mustMarshalJSON(t, args)
				f := newFakeAdapter("openai", func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "result-schema", Name: name, Arguments: rawArgs, Type: "function"})
				})
				sess := newSession(t, withAdapter(f), withProfile(p), withConfig(SessionConfig{
					ResultToolName: name,
					AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
					testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
				}))
				registered := sess.reg.Get(name)
				if registered == nil || registered.Definition.Name != name {
					t.Fatalf("result tool %q not registered under its configured name", name)
				}
				assertResultToolOutputSchema(t, registered.Definition, tc.fields, tc.required, tc.decisions)
				if err := registered.Schema.Validate(args); err != nil {
					t.Errorf("valid output rejected: %v", err)
				}
				if err := registered.Schema.Validate(map[string]any{"content": "m", "next": "send_and_end_turn"}); err != nil {
					t.Errorf("wire schema requires optional output: %v", err)
				}
				for _, raw := range tc.invalidOutput {
					var invalid any
					if err := json.Unmarshal([]byte(raw), &invalid); err != nil {
						t.Fatal(err)
					}
					if err := registered.Schema.Validate(map[string]any{"content": "m", "next": "send_and_end_turn", "output": invalid}); err == nil {
						t.Errorf("invalid output accepted: %s", raw)
					}
				}
				// The interactive root uses the same schema as other roles.
				props := registered.Definition.Parameters["properties"].(map[string]any)
				if _, ok := props["end_reason"]; ok {
					t.Error("end_reason is still advertised")
				}
				after := mustJSON(t, p.ToolDefinitions())
				if before != after {
					t.Error("session registration mutated the canonical profile")
				}
				if t.Failed() {
					return
				}
				if _, err := sess.ProcessInput(context.Background(), "input-sentinel", nil); err != nil {
					t.Fatalf("ProcessInput: %v", err)
				}
				if !sess.communicated() || !reflect.DeepEqual(sess.communicateStructured(), output) {
					t.Fatalf("terminal structured output = %#v, want %#v", sess.communicateStructured(), output)
				}
				requests := f.Requests()
				if len(requests) != 1 {
					t.Fatalf("model requests = %d, want one accepted terminal result", len(requests))
				}
				var advertised *llm.ToolDefinition
				for _, def := range requests[0].Tools {
					if def.Name == name {
						if advertised != nil {
							t.Fatalf("result tool %q advertised twice", name)
						}
						advertised = &def
					}
				}
				if advertised == nil {
					t.Fatalf("result tool %q not advertised", name)
				}
				assertResultToolOutputSchema(t, *advertised, tc.fields, tc.required, tc.decisions)
			})
		}
	}
}

func assertResultToolOutputSchema(t *testing.T, def llm.ToolDefinition, fields map[string]string, required, decisions []string) {
	t.Helper()
	if slices.Contains(toStringSlice(def.Parameters["required"]), "output") {
		t.Error("output is required at the wire schema")
	}
	props, _ := def.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	if output["type"] != "object" || output["additionalProperties"] != false {
		t.Errorf("output object constraints changed: %v", output)
	}
	outProps, _ := output["properties"].(map[string]any)
	if len(outProps) != len(fields) {
		t.Errorf("output properties = %v, want fields %v", outProps, fields)
	}
	for field, typ := range fields {
		prop, _ := outProps[field].(map[string]any)
		if prop["type"] != typ {
			t.Errorf("output.%s type = %v, want %s", field, prop["type"], typ)
		}
	}
	gotRequired := slices.Clone(toStringSlice(output["required"]))
	wantRequired := slices.Clone(required)
	slices.Sort(gotRequired)
	slices.Sort(wantRequired)
	if !slices.Equal(gotRequired, wantRequired) {
		t.Errorf("output.required = %v, want %v", gotRequired, wantRequired)
	}
	decision, _ := outProps["decision"].(map[string]any)
	if got := toStringSlice(decision["enum"]); !slices.Equal(got, decisions) {
		t.Errorf("decision enum = %v, want %v", got, decisions)
	}
}

func TestCommunicate_ResultToolNameWithoutProfileDefinition(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"communicate", "respond"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reg := tool.NewRegistry()
			if err := registerCommunicateTool(reg, &toolDeps{resultToolName: func() string { return name }}); err != nil {
				t.Fatal(err)
			}
			registered := reg.Get(name)
			if registered == nil || registered.Definition.Name != name {
				t.Fatalf("fallback result tool %q not registered", name)
			}
			assertResultToolOutputSchema(t, registered.Definition,
				map[string]string{"message": "string", "data": "object", "artifacts": "array"},
				nil, nil)
		})
	}
}

func TestBuiltinReadTools_PopulateStructuredValueAndImageSourcePath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"alpha.go":     "package main\n// needle one\nfunc main() {}\n",
		"sub/beta.go":  "package sub\n// needle two\n// needle three\n",
		"notes.txt":    "line1\nline2\nline3\nline4\nline5\n",
		"ctx/lines.go": "before:10:colon\nneedle match\nafter\n",
		"large.txt":    strings.Repeat("0123456789abcdef\n", 4000),
	}
	for rel, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", rel, err)
		}
	}

	// Write a real valid PNG and a real valid PDF.
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sample.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("WriteFile sample.png: %v", err)
	}
	pdfBytes, _ := readFileMediaPDF(t, 2)
	if err := os.WriteFile(filepath.Join(dir, "sample.pdf"), pdfBytes, 0o644); err != nil {
		t.Fatalf("WriteFile sample.pdf: %v", err)
	}

	env := execenv.NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	reg := tool.NewRegistry()
	deps := &toolDeps{readGuard: filetool.Tracker{TrackRead: func(string) {}, ReadBeforeWriteWarning: func(string) string { return "" }}}
	if err := registerFileTools(reg, deps); err != nil {
		t.Fatalf("registerFileTools: %v", err)
	}
	if err := registerShellTools(reg, nil, deps); err != nil {
		t.Fatalf("registerShellTools: %v", err)
	}
	if err := registerListingTools(reg, nil, deps); err != nil {
		t.Fatalf("registerListingTools: %v", err)
	}

	t.Run("glob populates paths and truncated without changing Output", func(t *testing.T) {
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "glob1",
			Name:      "glob",
			Arguments: json.RawMessage(`{"pattern":"**/*.go"}`),
		})
		if res.IsError {
			t.Fatalf("glob error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("glob StructuredValue = %T (%#v), want map[string]any", res.StructuredValue, res.StructuredValue)
		}
		paths, ok := sv["paths"].([]string)
		if !ok {
			t.Fatalf("glob paths = %T (%#v), want []string", sv["paths"], sv["paths"])
		}
		if truncated, ok := sv["truncated"].(bool); !ok || truncated {
			t.Fatalf("glob truncated = %#v, want false", sv["truncated"])
		}
		wantOutput := strings.Join(paths, "\n")
		if res.Output != wantOutput {
			t.Fatalf("glob Output = %q, want byte-identical %q", res.Output, wantOutput)
		}
		sorted := slices.Clone(paths)
		slices.Sort(sorted)
		wantPaths := []string{
			filepath.Join(dir, "alpha.go"),
			filepath.Join(dir, filepath.FromSlash("ctx/lines.go")),
			filepath.Join(dir, filepath.FromSlash("sub/beta.go")),
		}
		if !slices.Equal(sorted, wantPaths) {
			t.Fatalf("glob paths = %v, want %v", sorted, wantPaths)
		}

		// Zero matches must return a non-nil slice so JSON marshals [] rather than null.
		noMatch := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "glob_empty",
			Name:      "glob",
			Arguments: json.RawMessage(`{"pattern":"**/*.doesnotexist"}`),
		})
		if noMatch.IsError {
			t.Fatalf("glob empty error: %s", noMatch.Output)
		}
		nsv := noMatch.StructuredValue.(map[string]any)
		if npaths, ok := nsv["paths"].([]string); !ok || npaths == nil || len(npaths) != 0 {
			t.Fatalf("glob empty paths = %#v, want non-nil empty []string", nsv["paths"])
		}
	})

	t.Run("list_dir populates entries and truncated without changing Output", func(t *testing.T) {
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls1",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{}`),
		})
		if res.IsError {
			t.Fatalf("list_dir error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("list_dir StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		entries, ok := sv["entries"].([]execenv.DirEntry)
		if !ok || len(entries) == 0 {
			t.Fatalf("list_dir entries = %T (%#v), want non-empty []execenv.DirEntry", sv["entries"], sv["entries"])
		}
		if truncated, ok := sv["truncated"].(bool); !ok || truncated {
			t.Fatalf("list_dir truncated = %#v, want false", sv["truncated"])
		}

		// Paginated list_dir with limit=1 must report truncated=true.
		paged := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls2",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{"limit":1}`),
		})
		if paged.IsError {
			t.Fatalf("list_dir(limit=1) error: %s", paged.Output)
		}
		psv, ok := paged.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("list_dir(limit=1) StructuredValue = %T, want map[string]any", paged.StructuredValue)
		}
		pentries, ok := psv["entries"].([]execenv.DirEntry)
		if !ok || len(pentries) != 1 {
			t.Fatalf("list_dir(limit=1) entries = %#v, want len 1", psv["entries"])
		}
		if truncated, ok := psv["truncated"].(bool); !ok || !truncated {
			t.Fatalf("list_dir(limit=1) truncated = %#v, want true", psv["truncated"])
		}

		// Empty directory must return a non-nil slice so JSON marshals [] rather than null.
		emptySub := filepath.Join(dir, "empty_sub")
		if err := os.MkdirAll(emptySub, 0o755); err != nil {
			t.Fatal(err)
		}
		emptyList := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "ls_empty",
			Name:      "list_dir",
			Arguments: json.RawMessage(`{"path":"empty_sub"}`),
		})
		if emptyList.IsError {
			t.Fatalf("list_dir empty error: %s", emptyList.Output)
		}
		esv := emptyList.StructuredValue.(map[string]any)
		if eentries, ok := esv["entries"].([]execenv.DirEntry); !ok || eentries == nil || len(eentries) != 0 {
			t.Fatalf("list_dir empty entries = %#v, want non-nil empty []execenv.DirEntry", esv["entries"])
		}
	})

	t.Run("grep populates matches and truncated across all output modes", func(t *testing.T) {
		// 1. content mode (multi-file)
		wantRaw, err := env.Grep(t.Context(), "needle", "", "", false, execenv.DefaultGrepMaxResults, "content", 0)
		if err != nil {
			t.Fatalf("env.Grep: %v", err)
		}
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_content",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"content"}`),
		})
		if res.IsError {
			t.Fatalf("grep content error: %s", res.Output)
		}
		if res.Output != wantRaw {
			t.Fatalf("grep content Output = %q, want byte-identical %q", res.Output, wantRaw)
		}
		sv := res.StructuredValue.(map[string]any)
		matches, ok := sv["matches"].([]tool.GrepMatch)
		if !ok {
			t.Fatalf("grep matches = %T, want []tool.GrepMatch", sv["matches"])
		}
		wantMatches := []tool.GrepMatch{
			{Path: "alpha.go", Line: 2, Text: "// needle one"},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 2, Text: "needle match"},
			{Path: filepath.FromSlash("sub/beta.go"), Line: 2, Text: "// needle two"},
			{Path: filepath.FromSlash("sub/beta.go"), Line: 3, Text: "// needle three"},
		}
		if !reflect.DeepEqual(matches, wantMatches) {
			t.Fatalf("grep content matches = %#v, want %#v", matches, wantMatches)
		}
		if sv["truncated"] != false {
			t.Fatalf("grep content truncated = %#v, want false", sv["truncated"])
		}

		// 2. content mode with max_results truncation
		capped := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_cap",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","max_results":2}`),
		})
		csv := capped.StructuredValue.(map[string]any)
		if csv["truncated"] != true {
			t.Fatalf("grep capped truncated = %#v, want true", csv["truncated"])
		}
		if len(csv["matches"].([]tool.GrepMatch)) != 2 {
			t.Fatalf("grep capped len = %d, want 2", len(csv["matches"].([]tool.GrepMatch)))
		}

		// 3. single-file content mode with context_lines
		single := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_single",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"ctx/lines.go","context_lines":1}`),
		})
		ssv := single.StructuredValue.(map[string]any)
		wantSingle := []tool.GrepMatch{
			{Path: "ctx/lines.go", Line: 1, Text: "before:10:colon", IsContext: true},
			{Path: "ctx/lines.go", Line: 2, Text: "needle match"},
			{Path: "ctx/lines.go", Line: 3, Text: "after", IsContext: true},
		}
		if !reflect.DeepEqual(ssv["matches"], wantSingle) {
			t.Fatalf("grep single-file matches = %#v, want %#v", ssv["matches"], wantSingle)
		}

		// 3b. multi-file content mode with context_lines where context text contains ":10:"
		multiCtx := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_multi_ctx",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle match","context_lines":1}`),
		})
		mcsv := multiCtx.StructuredValue.(map[string]any)
		wantMultiCtx := []tool.GrepMatch{
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 1, Text: "before:10:colon", IsContext: true},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 2, Text: "needle match"},
			{Path: filepath.FromSlash("ctx/lines.go"), Line: 3, Text: "after", IsContext: true},
		}
		if !reflect.DeepEqual(mcsv["matches"], wantMultiCtx) {
			t.Fatalf("grep multi-file context matches = %#v, want %#v", mcsv["matches"], wantMultiCtx)
		}

		// 4. files_with_matches mode
		fwm := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_files",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"files_with_matches"}`),
		})
		fsv := fwm.StructuredValue.(map[string]any)
		wantFiles := []tool.GrepMatch{
			{Path: "alpha.go"},
			{Path: filepath.FromSlash("ctx/lines.go")},
			{Path: filepath.FromSlash("sub/beta.go")},
		}
		if !reflect.DeepEqual(fsv["matches"], wantFiles) {
			t.Fatalf("grep files_with_matches = %#v, want %#v", fsv["matches"], wantFiles)
		}

		// 5. count mode (multi-file and single-file)
		cnt := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_count",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","output_mode":"count"}`),
		})
		cntSV := cnt.StructuredValue.(map[string]any)
		wantCounts := []tool.GrepMatch{
			{Path: "alpha.go", Count: 1},
			{Path: filepath.FromSlash("ctx/lines.go"), Count: 1},
			{Path: filepath.FromSlash("sub/beta.go"), Count: 2},
		}
		if !reflect.DeepEqual(cntSV["matches"], wantCounts) {
			t.Fatalf("grep count = %#v, want %#v", cntSV["matches"], wantCounts)
		}

		singleCnt := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "grep_count_single",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"sub/beta.go","output_mode":"count"}`),
		})
		scSV := singleCnt.StructuredValue.(map[string]any)
		wantSingleCnt := []tool.GrepMatch{{Path: "sub/beta.go", Count: 2}}
		if !reflect.DeepEqual(scSV["matches"], wantSingleCnt) {
			t.Fatalf("grep single count = %#v, want %#v", scSV["matches"], wantSingleCnt)
		}
	})

	t.Run("read_file text populates path, content, offset, truncated and preserves Output", func(t *testing.T) {
		wantFull, _, err := env.ReadFileRichCtx(t.Context(), "notes.txt", nil, nil)
		if err != nil {
			t.Fatalf("ReadFileRichCtx: %v", err)
		}
		res := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_full",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"notes.txt"}`),
		})
		if res.IsError {
			t.Fatalf("read_file error: %s", res.Output)
		}
		if res.Output != wantFull {
			t.Fatalf("read_file Output = %q, want byte-identical %q", res.Output, wantFull)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("read_file StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["path"] != "notes.txt" || sv["content"] != wantFull || sv["offset"] != 1 || sv["truncated"] != false || sv["numbered"] != true || sv["start_line"] != 1 || sv["end_line"] != 5 {
			t.Fatalf("read_file full StructuredValue = %#v", sv)
		}

		off, lim := 2, 2
		wantWin, _, err := env.ReadFileRichCtx(t.Context(), "notes.txt", &off, &lim)
		if err != nil {
			t.Fatalf("ReadFileRichCtx window: %v", err)
		}
		win := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_win",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"notes.txt","offset":2,"limit":2}`),
		})
		if win.Output != wantWin {
			t.Fatalf("read_file window Output = %q, want byte-identical %q", win.Output, wantWin)
		}
		wsv := win.StructuredValue.(map[string]any)
		if wsv["path"] != "notes.txt" || wsv["content"] != wantWin || wsv["offset"] != 2 || wsv["truncated"] != false {
			t.Fatalf("read_file window StructuredValue = %#v", wsv)
		}

		wantLarge, _, err := env.ReadFileRichCtx(t.Context(), "large.txt", nil, nil)
		if err != nil {
			t.Fatalf("ReadFileRichCtx large: %v", err)
		}
		large := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_large",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"large.txt"}`),
		})
		if large.Output != wantLarge {
			t.Fatalf("read_file large Output mismatch")
		}
		lsv := large.StructuredValue.(map[string]any)
		if lsv["path"] != "large.txt" || lsv["content"] != wantLarge || lsv["offset"] != 1 || lsv["truncated"] != true {
			t.Fatalf("read_file large StructuredValue truncated=%#v offset=%#v path=%#v", lsv["truncated"], lsv["offset"], lsv["path"])
		}
	})

	t.Run("read_file PNG and PDF populate ImageSourcePath", func(t *testing.T) {
		imgRes := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_png",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"sample.png"}`),
		})
		if imgRes.IsError {
			t.Fatalf("read_file PNG error: %s", imgRes.Output)
		}
		if len(imgRes.ImageData) == 0 || imgRes.ImageMediaType != "image/png" {
			t.Fatalf("PNG image fields = len:%d media:%q", len(imgRes.ImageData), imgRes.ImageMediaType)
		}
		if imgRes.ImageSourcePath != "sample.png" {
			t.Fatalf("PNG ImageSourcePath = %q, want %q", imgRes.ImageSourcePath, "sample.png")
		}

		pdfRes := reg.ExecuteCall(t.Context(), env, llm.ToolCallData{
			ID:        "rf_pdf",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"sample.pdf","pages":"1-2"}`),
		})
		if pdfRes.IsError {
			t.Fatalf("read_file PDF error: %s", pdfRes.Output)
		}
		if len(pdfRes.ImageData) == 0 || pdfRes.ImageMediaType != "application/pdf" {
			t.Fatalf("PDF image fields = len:%d media:%q", len(pdfRes.ImageData), pdfRes.ImageMediaType)
		}
		if pdfRes.ImageSourcePath != "sample.pdf" {
			t.Fatalf("PDF ImageSourcePath = %q, want %q", pdfRes.ImageSourcePath, "sample.pdf")
		}
		if !readhistory.ComparableReadResult(&pdfRes) {
			t.Fatalf("registered PDF read is not comparable: %+v", pdfRes)
		}
		pdfRead := readhistory.ReadFromResult(&pdfRes)
		if pdfRead.Pages != "1-2" {
			t.Fatalf("registered PDF ReadFromResult Pages = %q, want %q", pdfRead.Pages, "1-2")
		}
		if want := sha256.Sum256(pdfRes.ImageData); pdfRead.Content != want {
			t.Fatalf("registered PDF ReadFromResult Content = %x, want sha256 of ImageData %x", pdfRead.Content, want)
		}
	})

	t.Run("grep_search structured rows preserve dated filenames with hyphens and context lines", func(t *testing.T) {
		datedDir := t.TempDir()
		datedBody := "line1\nline2\nbefore-ctx\nneedle-hit\nafter-ctx\nline6\n"
		if err := os.WriteFile(filepath.Join(datedDir, "report-2026-12.txt"), []byte(datedBody), 0o600); err != nil {
			t.Fatalf("write dated file: %v", err)
		}
		datedEnv := execenv.NewLocalExecutionEnvironment(datedDir)
		res := reg.ExecuteCall(t.Context(), datedEnv, llm.ToolCallData{
			ID:        "grep_dated",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle-hit","context_lines":1}`),
		})
		if res.IsError {
			t.Fatalf("grep_search error: %s", res.Output)
		}
		sv := res.StructuredValue.(map[string]any)
		matches := sv["matches"].([]tool.GrepMatch)
		want := []tool.GrepMatch{
			{Path: "report-2026-12.txt", Line: 3, Text: "before-ctx", IsContext: true},
			{Path: "report-2026-12.txt", Line: 4, Text: "needle-hit", IsContext: false},
			{Path: "report-2026-12.txt", Line: 5, Text: "after-ctx", IsContext: true},
		}
		if !reflect.DeepEqual(matches, want) {
			t.Fatalf("grep_search dated filename matches = %#v, want %#v (raw output=%q)", matches, want, res.Output)
		}
	})

	t.Run("grep_search reports truncated=true when an oversized file over 16 MiB is skipped", func(t *testing.T) {
		overDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(overDir, "small.txt"), []byte("nothing here\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		bigPath := filepath.Join(overDir, "huge.log")
		f, err := os.Create(bigPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate((16 << 20) + 4096); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte("secret_only_in_huge_log\n"), 0); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		overEnv := execenv.NewLocalExecutionEnvironment(overDir)
		res := reg.ExecuteCall(t.Context(), overEnv, llm.ToolCallData{
			ID:        "grep_oversized",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"secret_only_in_huge_log"}`),
		})
		if res.IsError {
			t.Fatalf("grep oversized error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep oversized StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep oversized StructuredValue[truncated] = %#v, want true (output=%q)", sv["truncated"], res.Output)
		}
	})

	t.Run("read_file sets truncated=true when long lines are clamped within the window", func(t *testing.T) {
		longDir := t.TempDir()
		longLine := strings.Repeat("a", 2500) + "\n"
		if err := os.WriteFile(filepath.Join(longDir, "minified.js"), []byte(longLine), 0o600); err != nil {
			t.Fatal(err)
		}
		longEnv := execenv.NewLocalExecutionEnvironment(longDir)
		res := reg.ExecuteCall(t.Context(), longEnv, llm.ToolCallData{
			ID:        "rf_clamped_line",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"minified.js"}`),
		})
		if res.IsError {
			t.Fatalf("read_file clamped error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("read_file clamped StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("read_file clamped StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
	})

	t.Run("grep_search bounds single matching line whose JSON encoding exceeds 2 MiB", func(t *testing.T) {
		const maxEncodedBytes = 2 << 20
		escDir := t.TempDir()
		// 400 KiB of '<' fits easily under grep's 16 MiB file cap and 8 MiB
		// retained-output cap, but expands 6x (\u003c) to ~2.4 MiB in json.Marshal.
		body := "needle_big_json " + strings.Repeat("<", 400_000) + "\n"
		if err := os.WriteFile(filepath.Join(escDir, "escaped.txt"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		escEnv := execenv.NewLocalExecutionEnvironment(escDir)
		res := reg.ExecuteCall(t.Context(), escEnv, llm.ToolCallData{
			ID:        "grep_encoded_cap",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle_big_json","output_mode":"content"}`),
		})
		if res.IsError {
			t.Fatalf("grep encoded cap error: %s", res.Output)
		}
		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("grep encoded cap StructuredValue = %T, want map[string]any", res.StructuredValue)
		}
		if sv["truncated"] != true {
			t.Fatalf("grep encoded cap StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}
		matches, ok := sv["matches"].([]tool.GrepMatch)
		if !ok || len(matches) != 1 {
			t.Fatalf("grep encoded cap matches = %#v, want 1 truncated match", sv["matches"])
		}
		if matches[0].Path != "escaped.txt" || matches[0].Line != 1 {
			t.Fatalf("grep encoded cap match meta = path:%q line:%d, want escaped.txt:1", matches[0].Path, matches[0].Line)
		}
		encoded, err := json.Marshal(sv)
		if err != nil {
			t.Fatalf("json.Marshal(sv): %v", err)
		}
		if len(encoded) > maxEncodedBytes {
			t.Fatalf("encoded StructuredValue len = %d, want at most %d", len(encoded), maxEncodedBytes)
		}

		// Oversized leading context line followed by a small matching directive:
		// shortening row 0 must charge the budget and continue collecting row 1.
		bundleDir := t.TempDir()
		bundleBody := strings.Repeat("a", 3<<20) + "\n//# sourceMappingURL=app.js.map\n"
		if err := os.WriteFile(filepath.Join(bundleDir, "bundle.js"), []byte(bundleBody), 0o600); err != nil {
			t.Fatal(err)
		}
		bundleEnv := execenv.NewLocalExecutionEnvironment(bundleDir)
		t.Cleanup(bundleEnv.Cleanup)
		wantBundleRaw, err := bundleEnv.Grep(t.Context(), "sourceMappingURL", "", "", false, execenv.DefaultGrepMaxResults, "content", 1)
		if err != nil {
			t.Fatalf("bundleEnv.Grep: %v", err)
		}
		ctxRes := reg.ExecuteCall(t.Context(), bundleEnv, llm.ToolCallData{
			ID:        "grep_oversized_ctx_then_match",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"sourceMappingURL","output_mode":"content","context_lines":1}`),
		})
		if ctxRes.IsError {
			t.Fatalf("grep oversized context error: %s", ctxRes.Output)
		}
		if ctxRes.FullOutput != wantBundleRaw {
			t.Fatalf("grep oversized context FullOutput mismatch (len=%d, want %d)", len(ctxRes.FullOutput), len(wantBundleRaw))
		}
		ctxSV := ctxRes.StructuredValue.(map[string]any)
		if ctxSV["truncated"] != true {
			t.Fatalf("grep oversized context StructuredValue[truncated] = %#v, want true", ctxSV["truncated"])
		}
		ctxMatches, ok := ctxSV["matches"].([]tool.GrepMatch)
		if !ok || len(ctxMatches) != 2 {
			t.Fatalf("grep oversized context matches len = %d, want 2 (context + directive)", len(ctxMatches))
		}
		if ctxMatches[0].Path != "bundle.js" || ctxMatches[0].Line != 1 || !ctxMatches[0].IsContext {
			t.Fatalf("row 0 = %+v, want bundle.js:1 context", ctxMatches[0])
		}
		wantDirective := tool.GrepMatch{Path: "bundle.js", Line: 2, Text: "//# sourceMappingURL=app.js.map"}
		if ctxMatches[1] != wantDirective {
			t.Fatalf("row 1 = %+v, want %+v", ctxMatches[1], wantDirective)
		}
		ctxEncoded, err := json.Marshal(ctxSV)
		if err != nil {
			t.Fatalf("json.Marshal(ctxSV): %v", err)
		}
		if len(ctxEncoded) > maxEncodedBytes {
			t.Fatalf("encoded ctxSV len = %d, want at most %d", len(ctxEncoded), maxEncodedBytes)
		}
	})

	t.Run("read_file empty and past-EOF reads return empty unnumbered structured content while preserving Output and unnumbered tails", func(t *testing.T) {
		edgeDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(edgeDir, "empty.txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(edgeDir, "short.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// >2 MiB file triggers ReadFileRichCtx's unnumbered backward tail scan on negative offset.
		hugeTailBody := strings.Repeat("tail-line-0123456789abcdef\n", 85_000)
		if err := os.WriteFile(filepath.Join(edgeDir, "huge_tail.txt"), []byte(hugeTailBody), 0o600); err != nil {
			t.Fatal(err)
		}
		edgeEnv := execenv.NewLocalExecutionEnvironment(edgeDir)
		t.Cleanup(edgeEnv.Cleanup)

		// 1. Empty file (unwindowed, windowed, and tail).
		for _, tc := range []struct {
			name   string
			args   string
			offset *int
			limit  *int
		}{
			{name: "empty_default", args: `{"file_path":"empty.txt"}`},
			{name: "empty_windowed", args: `{"file_path":"empty.txt","offset":1,"limit":10}`, offset: new(1), limit: new(10)},
			{name: "empty_tail", args: `{"file_path":"empty.txt","offset":-5}`, offset: new(-5)},
		} {
			wantNotice, _, err := edgeEnv.ReadFileRichCtx(t.Context(), "empty.txt", tc.offset, tc.limit)
			if err != nil {
				t.Fatalf("%s ReadFileRichCtx: %v", tc.name, err)
			}
			if wantNotice == "" {
				t.Fatalf("%s expected non-empty display notice from rich reader", tc.name)
			}
			res := reg.ExecuteCall(t.Context(), edgeEnv, llm.ToolCallData{
				ID:        "rf_" + tc.name,
				Name:      "read_file",
				Arguments: json.RawMessage(tc.args),
			})
			if res.IsError {
				t.Fatalf("%s read_file error: %s", tc.name, res.Output)
			}
			if res.Output != wantNotice {
				t.Fatalf("%s Output = %q, want preserved display notice %q", tc.name, res.Output, wantNotice)
			}
			sv, ok := res.StructuredValue.(map[string]any)
			if !ok {
				t.Fatalf("%s StructuredValue = %T, want map[string]any", tc.name, res.StructuredValue)
			}
			if sv["content"] != "" {
				t.Fatalf("%s StructuredValue[content] = %q, want empty string", tc.name, sv["content"])
			}
			if sv["numbered"] != false {
				t.Fatalf("%s StructuredValue[numbered] = %#v, want false", tc.name, sv["numbered"])
			}
			if _, hasStart := sv["start_line"]; hasStart {
				t.Fatalf("%s unexpected start_line = %#v", tc.name, sv["start_line"])
			}
		}

		// 2. Past EOF (windowed and offset-only).
		for _, tc := range []struct {
			name   string
			args   string
			offset *int
			limit  *int
		}{
			{name: "past_eof_offset", args: `{"file_path":"short.txt","offset":99}`, offset: new(99)},
			{name: "past_eof_window", args: `{"file_path":"short.txt","offset":99,"limit":10}`, offset: new(99), limit: new(10)},
		} {
			wantNotice, _, err := edgeEnv.ReadFileRichCtx(t.Context(), "short.txt", tc.offset, tc.limit)
			if err != nil {
				t.Fatalf("%s ReadFileRichCtx: %v", tc.name, err)
			}
			if wantNotice == "" {
				t.Fatalf("%s expected non-empty past-EOF notice from rich reader", tc.name)
			}
			res := reg.ExecuteCall(t.Context(), edgeEnv, llm.ToolCallData{
				ID:        "rf_" + tc.name,
				Name:      "read_file",
				Arguments: json.RawMessage(tc.args),
			})
			if res.IsError {
				t.Fatalf("%s read_file error: %s", tc.name, res.Output)
			}
			if res.Output != wantNotice {
				t.Fatalf("%s Output = %q, want preserved notice %q", tc.name, res.Output, wantNotice)
			}
			if !res.ReadPastEOF {
				t.Fatalf("%s ReadPastEOF = false, want true", tc.name)
			}
			sv := res.StructuredValue.(map[string]any)
			if sv["content"] != "" {
				t.Fatalf("%s StructuredValue[content] = %q, want empty string", tc.name, sv["content"])
			}
			if sv["numbered"] != false {
				t.Fatalf("%s StructuredValue[numbered] = %#v, want false", tc.name, sv["numbered"])
			}
			if sv["offset"] != 99 {
				t.Fatalf("%s StructuredValue[offset] = %#v, want 99", tc.name, sv["offset"])
			}
		}

		// 3. Unnumbered huge-file tail retains file content and reports numbered=false.
		tailOff := -5
		wantTail, wantMeta, err := edgeEnv.ReadFileRichCtx(t.Context(), "huge_tail.txt", &tailOff, nil)
		if err != nil {
			t.Fatalf("huge_tail ReadFileRichCtx: %v", err)
		}
		if !wantMeta.TailMode || wantMeta.StartLine != 0 || wantMeta.EndLine != 0 {
			t.Fatalf("huge_tail fixture meta = %+v, want unnumbered tail", wantMeta)
		}
		tailRes := reg.ExecuteCall(t.Context(), edgeEnv, llm.ToolCallData{
			ID:        "rf_huge_tail",
			Name:      "read_file",
			Arguments: json.RawMessage(`{"file_path":"huge_tail.txt","offset":-5}`),
		})
		if tailRes.IsError {
			t.Fatalf("huge_tail read_file error: %s", tailRes.Output)
		}
		if tailRes.Output != wantTail {
			t.Fatalf("huge_tail Output mismatch")
		}
		tsv := tailRes.StructuredValue.(map[string]any)
		if tsv["content"] != wantTail || tsv["content"] == "" {
			t.Fatalf("huge_tail StructuredValue[content] mismatch (len=%d, want %d)", len(tsv["content"].(string)), len(wantTail))
		}
		if tsv["numbered"] != false {
			t.Fatalf("huge_tail StructuredValue[numbered] = %#v, want false", tsv["numbered"])
		}
		if !tailRes.ReadUnnumberedTail {
			t.Fatalf("huge_tail ReadUnnumberedTail = false, want true")
		}
	})
}
