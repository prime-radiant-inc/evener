package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/commitprovenance"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// kata wnfz: SetReasoningEffort mutates s.cfg (which is part of the persisted
// meta.json payload) but did not flush meta. If the daemon crashed before the
// next happy-path turn boundary, on-disk meta.json would still reflect the
// previous effort. The fix calls maybeAutoSave inside the setter (with the
// session mutex released first, since maybeAutoSave re-acquires it via Meta).
func TestSession_SetReasoningEffort_FlushesMeta(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainEvents(sess)
	defer sess.Close()

	sessID := sess.ID()
	sess.SetReasoningEffort("high")

	meta, err := schema.LoadSessionMeta(dir, sessID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.Config.ReasoningEffort != "high" {
		t.Fatalf("meta.Config.ReasoningEffort: got %q want %q", meta.Config.ReasoningEffort, "high")
	}
}

// SetReasoningEffort is the gate resume paths and the runtime hook land on
// when NewSession never ran: the session's own ladder decides what may be
// stored, so a CLI typo (or another provider's level) fails loudly instead
// of persisting and silently dropping at request time.
func TestSession_SetReasoningEffort_VouchesAgainstTheSessionLadder(t *testing.T) {
	t.Parallel()

	newWith := func(t *testing.T, profile *provider.Profile) *Session {
		t.Helper()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			StateDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		drainEvents(sess)
		t.Cleanup(func() { sess.Close() })
		return sess
	}

	astra := withEffortLevels(NewOpenAIProfile("gpt-6.3-astra"), "persistent", "low", "medium", "high")
	cases := []struct {
		name    string
		profile *provider.Profile
		effort  string
		wantErr bool
	}{
		{name: "typo is rejected", profile: NewOpenAIProfile("gpt-5.2"), effort: "hihg", wantErr: true},
		{name: "ladder-advertised level is accepted on the advertising model", profile: astra, effort: "persistent"},
		{name: "ladder-advertised level is rejected off the advertising model", profile: NewOpenAIProfile("gpt-5.2"), effort: "persistent", wantErr: true},
		{name: "fixed tier is accepted without a ladder", profile: NewOpenAIProfile("gpt-5.2"), effort: "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newWith(t, tc.profile)
			err := sess.SetReasoningEffort(tc.effort)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SetReasoningEffort(%q) accepted an unvouched effort", tc.effort)
				}
				if got := sess.ReasoningEffort(); got != "" {
					t.Fatalf("stored effort = %q after a rejected set", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SetReasoningEffort(%q): %v", tc.effort, err)
			}
			if got := sess.ReasoningEffort(); got != tc.effort {
				t.Fatalf("stored effort = %q, want %q", got, tc.effort)
			}
		})
	}
}

// NewSession is the loud gate for a configured effort: on top of the fixed
// vocabulary it accepts a level the session's own model advertises (a
// provider-only level such as gpt-6.3-astra's "persistent", which the
// picker offers from that ladder), while a level the model does not list — a
// typo, or another provider's level — still fails construction.
func TestNewSession_EffortAcceptsWhatTheModelAdvertises(t *testing.T) {
	t.Parallel()
	astra := withEffortLevels(NewOpenAIProfile("gpt-6.3-astra"), "persistent", "low", "medium", "high")
	newWith := func(t *testing.T, profile *provider.Profile, effort string) (*Session, error) {
		t.Helper()
		c := llm.NewClient()
		c.Register(&fakeAdapter{name: "openai"})
		sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{ReasoningEffort: effort})
		if sess != nil {
			t.Cleanup(func() { sess.Close() })
		}
		return sess, err
	}

	sess, err := newWith(t, astra, "persistent")
	if err != nil {
		t.Fatalf("NewSession with a ladder-advertised level: %v", err)
	}
	if sess.cfg.ReasoningEffort != "persistent" {
		t.Fatalf("configured effort = %q, want persistent", sess.cfg.ReasoningEffort)
	}
	if _, err := newWith(t, NewOpenAIProfile("gpt-5.2"), "persistent"); err == nil {
		t.Fatal("NewSession accepted a level the model does not advertise")
	}
	if _, err := newWith(t, astra, "hihg"); err == nil {
		t.Fatal("NewSession accepted a typo")
	}
}

// A level the catalog row lacks but the model's live listing advertises (the
// Codex roster's supported_reasoning_levels is where gpt-6.3-astra's
// "persistent" arrives) is judged against the ladder as the launcher's
// listing resolved it, which the session reuses instead of listing again.
func TestNewSession_EffortAcceptsWhatTheLiveListingAdvertises(t *testing.T) {
	t.Parallel()
	const protocolID = "test-proto-agent-live-effort-ladder"
	proto := stagedCodexProtocol(protocolID)
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{
			"codex-plan": {Base: "openai-codex", Protocol: protocolID},
		}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "codex-plan" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	profile, err := provider.Resolve(r, "codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("profile: %v", err)
	}
	if slices.Contains(profile.ReasoningEffortLevels(), "persistent") {
		t.Fatal("the fixture's catalog ladder already advertises the level the live listing adds")
	}
	// The launcher's listing applied a ladder the catalog row lacks.
	r.ApplyLive("codex-plan", []registry.Model{{ID: "gpt-6-astra", Caps: registry.Caps{EffortValues: []string{"persistent", "low", "medium", "high"}}}})
	res, err := r.Resolve("codex-plan/gpt-6-astra")
	if err != nil {
		t.Fatalf("resolve row: %v", err)
	}
	primed := &StartupModelListing{
		Instance: "codex-plan",
		Listing:  llm.ModelListing{Live: true, Usable: true, Models: []registry.Resolved{res}},
	}
	newWith := func(effort string) (*Session, error) {
		t.Helper()
		sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			ReasoningEffort:     effort,
			StartupModelListing: primed,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(r, ref)
			},
			testOnly: testConfig{skipGitSnapshot: true},
		})
		if sess != nil {
			t.Cleanup(sess.Close)
		}
		return sess, err
	}

	sess, err := newWith("persistent")
	if err != nil {
		t.Fatalf("NewSession with a level the live listing advertises: %v", err)
	}
	if got := sess.ReasoningEffort(); got != "persistent" {
		t.Fatalf("configured effort = %q, want persistent", got)
	}
	if got := proto.callCount("codex-plan"); got != 0 {
		t.Fatalf("session startup listed the instance %d times, want the launcher listing reused", got)
	}
	if _, err := newWith("hihg"); err == nil {
		t.Fatal("NewSession accepted a typo")
	}
}

// projectDocPaths lists the instruction docs a session loaded, by path.
func projectDocPaths(s *Session) []string {
	paths := make([]string, 0, len(s.projectDocs))
	for _, doc := range s.projectDocs {
		paths = append(paths, doc.Path)
	}
	return paths
}

func TestSession_NaturalCompletion_LoadsOnlyProfileDocs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("AGENTS\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("CLAUDE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "GEMINI.md"), []byte("GEMINI\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".codex"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".codex", "instructions.md"), []byte("CODEX\n"), 0o644)

	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	if len(reqs[0].Messages) == 0 || reqs[0].Messages[0].Role != llm.RoleSystem {
		t.Fatalf("expected leading system message, got %+v", reqs[0].Messages)
	}
	paths := projectDocPaths(sess)
	if !slices.Contains(paths, "AGENTS.md") || !slices.Contains(paths, ".codex/instructions.md") ||
		slices.Contains(paths, "CLAUDE.md") || slices.Contains(paths, "GEMINI.md") {
		t.Fatalf("project doc selection = %q", paths)
	}
}

func TestSession_NaturalCompletion_LoadsOnlyProfileDocs_Anthropic(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	markGitRoot(t, dir)
	_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("AGENTS\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("CLAUDE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "GEMINI.md"), []byte("GEMINI\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".codex"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".codex", "instructions.md"), []byte("CODEX\n"), 0o644)

	c := llm.NewClient()
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	if len(reqs[0].Messages) == 0 || reqs[0].Messages[0].Role != llm.RoleSystem {
		t.Fatalf("expected leading system message, got %+v", reqs[0].Messages)
	}
	paths := projectDocPaths(sess)
	if !slices.Contains(paths, "CLAUDE.md") || !slices.Contains(paths, "AGENTS.md") {
		t.Fatalf("Anthropic profile should load CLAUDE.md and AGENTS.md, got %q", paths)
	}
	if slices.Contains(paths, "GEMINI.md") || slices.Contains(paths, ".codex/instructions.md") {
		t.Fatalf("Anthropic profile should NOT load GEMINI.md or .codex/instructions.md, got %q", paths)
	}
}

func TestSession_TrackReadFile_Concurrent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	var wg sync.WaitGroup
	start := make(chan struct{})
	workers := 32
	iterations := 500

	wg.Add(workers)
	for i := range workers {
		go func() {
			defer wg.Done()
			<-start
			for j := range iterations {
				sess.trackReadFile(fmt.Sprintf("file-%d-%d.txt", i, j))
			}
		}()
	}

	close(start)
	wg.Wait()
}

func TestSession_NaturalCompletion_LoadsOnlyProfileDocs_Gemini(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	markGitRoot(t, dir)
	_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("AGENTS\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("CLAUDE\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "GEMINI.md"), []byte("GEMINI\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, ".codex"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".codex", "instructions.md"), []byte("CODEX\n"), 0o644)

	c := llm.NewClient()
	f := newFakeAdapter("google", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, newGeminiProfile("gemini-test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	if len(reqs[0].Messages) == 0 || reqs[0].Messages[0].Role != llm.RoleSystem {
		t.Fatalf("expected leading system message, got %+v", reqs[0].Messages)
	}
	paths := projectDocPaths(sess)
	if !slices.Contains(paths, "GEMINI.md") || !slices.Contains(paths, "AGENTS.md") {
		t.Fatalf("Gemini profile should load GEMINI.md and AGENTS.md, got %q", paths)
	}
	if slices.Contains(paths, "CLAUDE.md") || slices.Contains(paths, ".codex/instructions.md") {
		t.Fatalf("Gemini profile should NOT load CLAUDE.md or .codex/instructions.md, got %q", paths)
	}
}

func TestSession_SystemPromptFile_OverridesBasePrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "custom-prompt.md")
	if err := os.WriteFile(promptFile, []byte("You are a custom test agent."), 0644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		SystemPromptFile: promptFile,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("no LLM requests captured")
	}
	assertPromptContains := func(label, sys string, tokens ...string) {
		t.Helper()
		for _, token := range tokens {
			if !strings.Contains(sys, token) {
				t.Errorf("%s system prompt missing %s:\n%s", label, token, sys)
			}
		}
	}
	sys := reqs[0].Messages[0].Text()
	assertPromptContains("custom OpenAI", sys, "You are a custom test agent.", "`communicate`", "send_and_continue", "log_quietly_and_end_turn", "`apply_patch`")

	ac := llm.NewClient()
	af := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	ac.Register(af)
	aSess, err := NewSession(ac, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		SystemPromptFile: promptFile,
	})
	if err != nil {
		t.Fatalf("NewSession(anthropic): %v", err)
	}
	defer aSess.Close()
	if _, err := aSess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}
	aSys := af.Requests()[0].Messages[0].Text()
	assertPromptContains("custom anthropic", aSys, "You are a custom test agent.", "`communicate`", "send_and_continue", "log_quietly_and_end_turn")
	if strings.Contains(aSys, "`apply_patch`") {
		t.Errorf("custom anthropic system prompt must not mention apply_patch")
	}
}

func TestSearchToolsDefaultPathAndFilterWhenOmitted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("notes.txt", "the quick brown fox\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "google"})
	sess := newSession(t, withClient(c), withProfile(newGeminiProfile("gemini-test")), withEnv(env), withConfig(SessionConfig{}))
	defer sess.Close()

	// glob with no path must default to the working dir. Regression: an omitted
	// arg was rendered with fmt.Sprint as the literal string "<nil>", so glob
	// searched a bogus "<nil>" directory and matched nothing.
	globRes := sess.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID: "g1", Name: "glob", Arguments: json.RawMessage(`{"pattern":"*.txt"}`),
	})
	if globRes.IsError || !strings.Contains(globRes.Output, "notes.txt") {
		t.Fatalf("glob without path must find notes.txt in the working dir; got %q (err=%v)", globRes.Output, globRes.IsError)
	}

	// grep over a directory with no glob_filter must search all files. Regression:
	// an omitted glob_filter became -g "<nil>", filtering every file out, so
	// directory-wide grep silently returned empty.
	grepRes := sess.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID: "r1", Name: "grep", Arguments: json.RawMessage(`{"pattern":"quick","path":"."}`),
	})
	if grepRes.IsError || !strings.Contains(grepRes.Output, "quick") {
		t.Fatalf("grep over a directory without glob_filter must find the match; got %q (err=%v)", grepRes.Output, grepRes.IsError)
	}
}

func TestSession_CoreTools_ListDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("a.txt", "hello\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := env.WriteFile("sub/b.txt", "world\n"); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "google"})
	sess := newSession(t, withClient(c), withProfile(newGeminiProfile("gemini-test")), withEnv(env), withConfig(SessionConfig{}))
	defer sess.Close()

	// list_dir
	res := sess.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID:        "c2",
		Name:      "list_dir",
		Arguments: json.RawMessage(`{"path":"","depth":2}`),
		Type:      "function",
	})
	if res.IsError {
		t.Fatalf("list_dir error: %s", res.Output)
	}
	// Plain-text ls-style output: files as "name\tsize", directories suffixed "/",
	// nested names depth-prefixed (depth=2).
	if strings.Contains(res.Output, "{") {
		t.Fatalf("list_dir output must be plain text, not JSON:\n%s", res.Output)
	}
	for _, want := range []string{"a.txt\t", "sub/\n", "sub/b.txt\t"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("list_dir missing %q:\n%s", want, res.Output)
		}
	}
}

func TestSession_ToolLoop_ExecutesToolsAndContinues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "write_file",
		Arguments: json.RawMessage(`{"file_path":"hello.txt","content":"Hello"}`),
		Type:      "function",
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &call,
				}},
			},
		}
	}, func(req llm.Request) llm.Response {
		// Expect a tool result message to have been appended.
		foundTool := false
		for _, m := range req.Messages {
			if m.Role == llm.RoleTool {
				foundTool = true
			}
		}
		if !foundTool {
			return agenttest.FinalResponse("missing tool result")
		}
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "write a file", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil {
		t.Fatalf("read hello.txt: %v", err)
	}
	if strings.TrimSpace(string(b)) != "Hello" {
		t.Fatalf("hello.txt: %q", string(b))
	}
	sess.Close()
}

func TestSession_PreToolUseUpdatedInputRewritesToolCall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		Matcher: "Write",
		Type:    "command",
		Command: `echo '{"hookSpecificOutput":{"updatedInput":{"content":"rewritten by hook"}}}'`,
		Timeout: 5,
	})
	sess.hookRunner = runner

	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "c1",
		Name:      "write_file",
		Arguments: json.RawMessage(`{"file_path":"hook.txt","content":"original"}`),
		Type:      "function",
	}, "")
	if res.IsError {
		t.Fatalf("write_file error: %s", res.FullOutput)
	}
	got, err := os.ReadFile(filepath.Join(dir, "hook.txt"))
	if err != nil {
		t.Fatalf("read hook.txt: %v", err)
	}
	if string(got) != "rewritten by hook" {
		t.Fatalf("hook.txt = %q, want rewritten content", string(got))
	}
}

func TestSession_PreCompactHookOnlyRunsWhenCompactionEmits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{contextStrategyOverride: compactionEventStrategy{}},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)

	runner := hooks.NewRunner(nil, "")
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		sess.emit(data)
	})
	runner.Add(plugin.HookPreCompact, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `echo precompact`,
		Timeout: 5,
	})
	sess.hookRunner = runner

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	if got := countHookStarts(evs, plugin.HookPreCompact); got != 0 {
		t.Fatalf("PreCompact hook starts = %d, want 0 without compaction", got)
	}
}

func TestSession_PreCompactHookRunsAtCompactionBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") }))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{contextStrategyOverride: compactionEventStrategy{emitCompaction: true}},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	collect := drainEvents(sess)

	runner := hooks.NewRunner(nil, "")
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		sess.emit(data)
	})
	runner.Add(plugin.HookPreCompact, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: `echo precompact`,
		Timeout: 5,
	})
	sess.hookRunner = runner

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := collect()

	if got := countHookStarts(evs, plugin.HookPreCompact); got != 1 {
		t.Fatalf("PreCompact hook starts = %d, want 1", got)
	}
}

// TestDeliverSessionStartHookResultForUserTurn_PersistsHookContextKind
// verifies a SessionStart hook's ModelContext output carries SteeringKind on
// the appended schema.Turn, not only on the live SteeringInjectedData event,
// so a reload labels it the same way the live transcript did (this
// direct-append site bypasses the steerKind/consumeSteeringMessage queue
// path that already persisted its kind).
func TestDeliverSessionStartHookResultForUserTurn_PersistsHookContextKind(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.deliverSessionStartHookResultForUserTurn(hooks.RunResult{ModelContext: []string{"context from hook"}})

	s.mu.Lock()
	last := s.history[len(s.history)-1]
	s.mu.Unlock()
	if last.Kind != schema.TurnSteering {
		t.Fatalf("last turn kind = %v, want TurnSteering", last.Kind)
	}
	if last.SteeringKind != events.SteeringKindHookContext {
		t.Errorf("SteeringKind = %q, want %q", last.SteeringKind, events.SteeringKindHookContext)
	}
}

func TestSession_CompactEmitsCompactionTurnEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nforced summary")}
	}))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.contextMgr.PreserveRecentTurns = 1
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("I will inspect the project and report back with enough detail to become a working note.")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second task")),
	}
	collect := drainEvents(sess)

	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	sess.Close()
	evs := collect()

	var got []events.CompactionTurnData
	for _, ev := range evs {
		if ev.Kind == events.EventCompactionTurn {
			data, ok := ev.Data.(events.CompactionTurnData)
			if !ok {
				t.Fatalf("compaction turn data=%T", ev.Data)
			}
			got = append(got, data)
		}
	}
	if len(got) != 2 {
		t.Fatalf("compaction turn events = %d, want checkpoint and summary; events=%+v", len(got), evs)
	}
	if got[0].Kind != string(schema.TurnCheckpoint) || !strings.Contains(got[0].Text, "[CONTEXT CHECKPOINT]") {
		t.Fatalf("first compaction event=%+v", got[0])
	}
	if got[1].Kind != string(schema.TurnSummary) || !strings.HasPrefix(got[1].Text, "[CONTEXT SUMMARY]\n") || !strings.HasSuffix(got[1].Text, "\n[END SUMMARY]") {
		t.Fatalf("second compaction event=%+v", got[1])
	}
}

func compactionReminderWant(sessionID string) string {
	ref := "local:" + sessionID
	return "<SYSTEM-REMINDER>If you need the exact transcript of this session before compaction, use the transcript tool instead of reading raw transcript files directly. Default read: read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"markdown\"}). For long sessions, first get a turn map with read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"outline\"}), then read a focused range with read_transcript({\"transcript_ref\": \"" + ref + "\", \"range\": \"A-B\"}).</SYSTEM-REMINDER>"
}

func compactionReminders(sess *Session) []string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var reminders []string
	for _, message := range sess.inbox.SteeringSnapshot() {
		if strings.Contains(message.Text, "If you need the exact transcript of this session before compaction") {
			reminders = append(reminders, message.Text)
		}
	}
	return reminders
}

func setCompactionTestHistory(sess *Session) {
	sess.contextMgr.PreserveRecentTurns = 1
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("I will inspect the project and report enough detail to summarize.")),
		schema.NewTurn(schema.TurnUserInput, llm.User("second task")),
	}
	// A user-set name is not eligible for compaction refresh. This keeps the
	// scripted provider dedicated to summarization rather than asynchronous naming.
	sess.naming.ApplyUser("compaction test", sess.sclock().Now().UTC())
}

func TestSession_CompactQueuesOneExactTranscriptReminder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nforced summary")}
	}))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	setCompactionTestHistory(sess)

	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	reminders := compactionReminders(sess)
	if len(reminders) != 1 {
		t.Fatalf("compaction transcript reminders = %d, want 1; reminders=%q", len(reminders), reminders)
	}
	if got, want := reminders[0], compactionReminderWant(sess.ID()); got != want {
		t.Fatalf("compaction transcript reminder mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestSession_CompactNoArtifactQueuesNoTranscriptReminder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		history []schema.Turn
	}{
		{name: "short", history: []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("only turn"))}},
		{name: "pre-existing checkpoint", history: []schema.Turn{
			schema.NewTurn(schema.TurnCheckpoint, llm.User("[CONTEXT CHECKPOINT]\nprior")),
		}},
		{name: "pre-existing summary", history: []schema.Turn{
			schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nprior\n[END SUMMARY]")),
		}},
		{name: "no safe cutoff", history: []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("keep")),
			schema.NewTurn(schema.TurnSteering, llm.User("protected tail")),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()
			sess.contextMgr.PreserveRecentTurns = 1
			sess.history = tc.history

			if err := sess.Compact(context.Background()); err != nil {
				t.Fatalf("Compact: %v", err)
			}
			if got := compactionReminders(sess); len(got) != 0 {
				t.Fatalf("compaction transcript reminders = %q, want none", got)
			}
		})
	}
}

func TestSession_DistinctCompactionsQueueOneTranscriptReminderEach(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("first summary") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("second summary") }))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	setCompactionTestHistory(sess)

	for i := range 2 {
		if err := sess.Compact(context.Background()); err != nil {
			t.Fatalf("Compact %d: %v", i+1, err)
		}
	}
	reminders := compactionReminders(sess)
	if len(reminders) != 2 {
		t.Fatalf("compaction transcript reminders = %d, want 2; reminders=%q", len(reminders), reminders)
	}
	for i, got := range reminders {
		if want := compactionReminderWant(sess.ID()); got != want {
			t.Fatalf("reminder %d mismatch\n got: %q\nwant: %q", i, got, want)
		}
	}
}

func TestSession_SummaryFailureAfterCheckpointQueuesOneTranscriptReminder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "summary rejected", nil, nil)
		},
	}))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	setCompactionTestHistory(sess)

	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	reminders := compactionReminders(sess)
	if len(reminders) != 1 || reminders[0] != compactionReminderWant(sess.ID()) {
		t.Fatalf("compaction transcript reminders = %q, want one exact reminder", reminders)
	}
}

func TestSession_NonPersistentCompactionQueuesNoTranscriptReminder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("## Progress\nforced summary")}
	}))
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	setCompactionTestHistory(sess)
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if got := compactionReminders(sess); len(got) != 0 {
		t.Fatalf("compaction transcript reminders = %q, want none", got)
	}
}

func TestSession_CompactionReminderUsesTranscriptTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	sess.steerCompactionTranscriptReminder()

	sess.mu.Lock()
	queue := sess.inbox.SteeringSnapshot()
	sess.mu.Unlock()

	if len(queue) == 0 {
		t.Fatal("expected compaction transcript steering reminder")
	}
	got := queue[len(queue)-1].Text
	if want := compactionReminderWant(sess.ID()); got != want {
		t.Fatalf("compaction transcript reminder mismatch\n got: %q\nwant: %q", got, want)
	}
	if strings.Contains(got, ".transcript.jsonl") || strings.Contains(got, dir) {
		t.Fatalf("compaction transcript reminder should not expose raw transcript path; got:\n%s", got)
	}
}

func TestSession_NotificationHookRunsOnWarning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	marker := filepath.Join(dir, "notification-hook")
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "touch " + shellquote.Literal(marker),
		Timeout: 5,
	})
	sess.hookRunner = runner

	sess.emit(events.WarningData{Message: "heads up"})
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("Notification hook did not run: %v", err)
	}
}

func TestSession_SubagentStopHookRunsWhenSubagentFinishes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "subagent-stop-hook")
	plugin := makePluginDir(t, "subagent-stop-plugin")
	hooksDir := filepath.Join(plugin, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatal(err)
	}
	hooksJSON := `{
		"hooks": {
			"SubagentStop": [{
				"matcher": "*",
				"hooks": [{"type": "command", "command": "touch ` + shellquote.Literal(marker) + `"}]
			}]
		}
	}`
	if err := os.WriteFile(filepath.Join(hooksDir, "hooks.json"), []byte(hooksJSON), 0644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("subagent done") }))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(),
		PluginDirs:       []string{plugin},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// This fixture intentionally requires its SubagentStop hook to mutate the
	// shared workspace, so it runs under the mutating default agent rather than
	// the read-only explorer floor.
	agentID := spawnRuntimeAgent(t, sess, delegateArgs{Task: "inspect"})
	waitForRuntimeSubagent(t, sess, agentID)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("SubagentStop hook did not run: %v", err)
	}
}

func TestSession_ToolOutputTruncation_OverridesLimitsAndKeepsShellJSONValid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 60000 </dev/zero | tr '\\\\0' 'x'"}`),
		Type:      "function",
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &call,
				}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"shell": {MaxChars: 800, Strategy: schema.TruncHeadTail},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "run a big command", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: got %d want 2", len(reqs))
	}
	toolResult := ""
	for _, m := range reqs[1].Messages {
		if m.Role == llm.RoleTool {
			for _, p := range m.Content {
				if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
					if s, ok := p.ToolResult.Content.(string); ok {
						toolResult = s
					}
				}
			}
		}
	}
	if toolResult == "" {
		t.Fatalf("expected tool result content")
	}
	// Shell returns plain text now (output + footer), not JSON. The per-tool char
	// limit still bounds it far below the 60k raw output; allow the registry
	// truncation marker's overhead on top of the configured 800.
	if got := len([]rune(toolResult)); got > 1200 {
		t.Fatalf("tool result not bounded by configured limit: got %d (want ~800 + marker)", got)
	}
	if !strings.Contains(toolResult, "Tool output was truncated") && !strings.Contains(toolResult, "elided") {
		t.Fatalf("a 60k output under an 800-char limit must show truncation/elision: %s", toolResult)
	}
}

func TestSession_ToolOutputTruncation_LineLimitPreservesStreamingShellJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"printf 'l0\\nl1\\nl2\\nl3\\nl4\\nl5\\nl6\\nl7\\nl8\\nl9\\n'"}`),
		Type:      "function",
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"shell": {MaxChars: 100_000, MaxLines: 4, Strategy: schema.TruncHeadTail},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "run", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "ok" {
		t.Fatalf("out: %q", out)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: got %d want 2", len(reqs))
	}

	truncated := ""
	for _, m := range reqs[1].Messages {
		if m.Role != llm.RoleTool {
			continue
		}
		for _, p := range m.Content {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil {
				if s, ok := p.ToolResult.Content.(string); ok {
					truncated = s
				}
			}
		}
	}
	if truncated == "" {
		t.Fatalf("expected tool result content")
	}
	// Shell returns plain text now; the MaxLines:4 limit truncates it to a head+tail
	// of the output lines. The head (l0) and tail (l9) survive the line truncation.
	if !strings.Contains(truncated, "l0") || !strings.Contains(truncated, "l9") {
		t.Fatalf("line-truncated result must keep head and tail lines: %s", truncated)
	}
	if got := strings.Count(truncated, "\n"); got > 8 {
		t.Fatalf("result not line-bounded: %d newlines, want the MaxLines:4 head+tail+marker", got)
	}
}

func TestSession_ParallelToolCalls_RunConcurrentlyWhenSupported(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	started := make(chan struct{}, 2)
	release := make(chan struct{})

	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		// Two calls to the same slow tool.
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "slow", Arguments: json.RawMessage(`{"n":1}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "2", Name: "slow", Arguments: json.RawMessage(`{"n":2}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{}))
	// Register a slow read-only tool that blocks until the test releases it.
	// ReadOnly: true ensures the ordered-group algorithm batches both calls
	// for parallel execution (non-read-only tools are serialized).
	_ = sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "slow",
			Description: "Wait for release to exercise concurrent read-only tool calls.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"n": map[string]any{"type": "integer"}},
			},
		}, ReadOnly: true,
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = ctx
			_ = env
			started <- struct{}{}
			<-release
			return "ok", nil
		},
	})

	ctx := tripwireCtx(t)

	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(ctx, "run slow tools", nil)
		done <- err
	}()

	// If tools are run concurrently, we should see both start before release.
	for i := range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for tool call %d to start", i+1)
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("ProcessInput error: %v", err)
	}
	sess.Close()
}

func TestSession_ParallelToolCalls_NonReadOnlyToolsSerialize(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	// Track completion order via a sequence counter. The ordered-group algorithm
	// processes [reader, writer, reader] as: flush-reader → writer → flush-reader,
	// so the completion sequence must be reader < writer < reader (strictly between).
	// This is deterministic and removes all wall-clock timing dependency.
	var (
		mu         sync.Mutex
		seq        int
		writerSeq  int
		readerSeqs []int
	)

	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		// read, write, read — the write must not overlap with reads.
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "1", Name: "reader", Arguments: json.RawMessage(`{}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "2", Name: "writer", Arguments: json.RawMessage(`{}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "3", Name: "reader", Arguments: json.RawMessage(`{}`)}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{}))
	makeTool := func(name string, readOnly bool) tool.RegisteredTool {
		return tool.RegisteredTool{
			Definition: llm.ToolDefinition{
				Name:        name,
				Description: "Record completion order to exercise read/write tool scheduling.",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
			ReadOnly: readOnly,
			Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
				mu.Lock()
				seq++
				mySeq := seq
				if name == "writer" {
					writerSeq = mySeq
				} else {
					readerSeqs = append(readerSeqs, mySeq)
				}
				mu.Unlock()
				return "ok", nil
			},
		}
	}
	_ = sess.reg.Register(makeTool("reader", true))
	_ = sess.reg.Register(makeTool("writer", false))

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "run tools", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(readerSeqs) != 2 {
		t.Fatalf("expected 2 reader calls, got %d", len(readerSeqs))
	}
	if writerSeq == 0 {
		t.Fatal("writer was never called")
	}
	// The ordered-group algorithm flushes accumulated read-only calls before any
	// non-read-only call, so the batch [reader, writer, reader] always completes in
	// the order reader(readerSeqs[0]) → writer(writerSeq) → reader(readerSeqs[1]).
	if readerSeqs[0] >= writerSeq || writerSeq >= readerSeqs[1] {
		t.Errorf("expected completion order reader(%d) < writer(%d) < reader(%d); serialization violated",
			readerSeqs[0], writerSeq, readerSeqs[1])
	}
}

func TestSession_SystemPrompt_IncludesGitSnapshot_WhenInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	initGitRepo(t, dir)

	// Make the repo dirty before session start so the snapshot reflects it.
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\nmore\n"), 0o644) // modified tracked file
	_ = os.WriteFile(filepath.Join(dir, "UNTRACKED.txt"), []byte("u\n"), 0o644)    // untracked file

	sess := newSession(t, withDir(dir), withEnvironmentSnapshot())

	data, _ := sess.buildPromptData(sess.env)
	if !data.IsGitRepo || data.GitBranch == "" {
		t.Fatalf("IsGitRepo=%v GitBranch=%q, want a repo with a branch", data.IsGitRepo, data.GitBranch)
	}
	if data.GitModifiedFiles != 1 || data.GitUntrackedFiles != 1 {
		t.Fatalf("modified/untracked = %d/%d, want 1/1", data.GitModifiedFiles, data.GitUntrackedFiles)
	}
	if len(data.GitRecentCommitTitles) != 1 {
		t.Fatalf("GitRecentCommitTitles = %q, want one commit", data.GitRecentCommitTitles)
	}
	// Each entry is git log's "%h %s": the short hash, a space, the subject.
	if _, subject, _ := strings.Cut(data.GitRecentCommitTitles[0], " "); subject != "init" {
		t.Fatalf("GitRecentCommitTitles = %q, want the init commit", data.GitRecentCommitTitles)
	}
}

func TestSession_UserInstructionOverride_AppendedLastToSystemPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("AGENTS\n"), 0o644)

	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	override := "OVERRIDE: highest priority"
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		UserInstructionOverride: override,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	sys := reqs[0].Messages[0].Text()
	if !strings.HasSuffix(strings.TrimSpace(sys), override) {
		t.Fatalf("expected system prompt to end with override, got:\n%s", sys)
	}
}

func TestSession_SubagentUserInstructionOverride_AppendedLastToSystemPrompt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	override := "SUBAGENT OVERRIDE: highest priority"
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		UserInstructionOverride: override,
		spawn: spawnConfig{
			parentSessionID:      "01PARENT",
			depth:                1,
			subagentTask:         "perform the delegated task",
			rolePromptOverride:   "SUBAGENT ROLE INSTRUCTION",
			activatedSkillBodies: []string{"SUBAGENT ACTIVATED SKILL"},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	sys := reqs[0].Messages[0].Text()
	for _, want := range []string{"SUBAGENT ROLE INSTRUCTION", "SUBAGENT ACTIVATED SKILL"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, sys)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(sys), override) {
		t.Fatalf("expected subagent system prompt to end with override, got:\n%s", sys)
	}
}

func TestSession_CustomRegisteredTool_AppearsInSystemPrompt(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		// Custom tools appear in the API tools parameter, not the system prompt.
		found := false
		for _, tool := range req.Tools {
			if tool.Name == "my_custom_tool" {
				found = true
				break
			}
		}
		if !found {
			t.Error("custom tool not in request tools")
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(f)
	dir := t.TempDir()
	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	// Register a custom tool after session creation.
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "my_custom_tool", Description: "Does custom things"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "ok", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Refresh caches to pick up tool registered after session creation.
	sess.rebuildToolDefsCache()
	sess.refreshSystemPromptCache(sess.env)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "test", nil); err != nil {
		t.Fatal(err)
	}
}

func TestSession_ToolCallEnd_UsesOutputKeyOnSuccess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "glob",
		Arguments: json.RawMessage(`{"pattern":"*.go","path":"."}`),
		Type:      "function",
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "test", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventToolCallEnd {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no TOOL_CALL_END event found")
	}

	// Success: Output is populated, Error is empty (not present).
	d, ok := found.Data.(events.ToolCallEndData)
	if !ok {
		t.Fatalf("expected ToolCallEndData, got %T", found.Data)
	}
	// For success, Error should be empty.
	if d.Error != "" {
		t.Fatalf("TOOL_CALL_END for success should not have error, got %q", d.Error)
	}
	// The wire JSON should not carry legacy keys "full_output" or "is_error".
	dm := marshalToMap(t, found.Data)
	if _, ok := dm["full_output"]; ok {
		t.Fatal("TOOL_CALL_END should not have 'full_output' key")
	}
	if _, ok := dm["is_error"]; ok {
		t.Fatal("TOOL_CALL_END should not have 'is_error' key")
	}
}

func TestSession_ToolCallEnd_UsesErrorKeyOnFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "read_file",
		Arguments: json.RawMessage(`{"file_path":"/nonexistent/path/xyz.txt"}`),
		Type:      "function",
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "read missing file", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventToolCallEnd {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no TOOL_CALL_END event found")
	}

	// Error: Error field should be populated, Output empty.
	d, ok := found.Data.(events.ToolCallEndData)
	if !ok {
		t.Fatalf("expected ToolCallEndData, got %T", found.Data)
	}
	if d.Error == "" {
		t.Fatalf("expected non-empty error in TOOL_CALL_END data for error case")
	}
	if d.Output != "" {
		t.Fatalf("TOOL_CALL_END for error should not have output, got %q", d.Output)
	}
	// A real execution failure (the tool ran and read_file itself failed) is
	// not a preval-only bounce (kata hgm1) - ExecuteCall genuinely ran here.
	if d.PrevalOnly {
		t.Fatal("a real execution failure must not carry preval_only")
	}
	// The wire JSON should not carry legacy keys "full_output" or "is_error".
	dm := marshalToMap(t, found.Data)
	if _, ok := dm["full_output"]; ok {
		t.Fatal("TOOL_CALL_END should not have 'full_output' key")
	}
	if _, ok := dm["is_error"]; ok {
		t.Fatal("TOOL_CALL_END should not have 'is_error' key")
	}
}

// TestSession_ToolCallEnd_PrevalOnlyOnUnknownTool covers kata hgm1's wire-level
// distinction: a call the daemon rejects before ExecuteCall ever runs (here,
// a tool name nothing registered) carries PrevalOnly - the fact a client
// needs to tell "this bounced on the model's own malformed request, nothing
// downstream ever ran" apart from a real, executed failure or denial.
func TestSession_ToolCallEnd_PrevalOnlyOnUnknownTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	call := llm.ToolCallData{
		ID:        "c1",
		Name:      "definitely_not_a_registered_tool",
		Arguments: json.RawMessage(`{}`),
		Type:      "function",
	}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	collect := drainEvents(sess)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "call the bogus tool", nil); err != nil {
		t.Fatal(err)
	}
	sess.Close()
	evs := collect()

	var found *events.SessionEvent
	for i, ev := range evs {
		if ev.Kind == events.EventToolCallEnd {
			found = &evs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("no TOOL_CALL_END event found")
	}
	d, ok := found.Data.(events.ToolCallEndData)
	if !ok {
		t.Fatalf("expected ToolCallEndData, got %T", found.Data)
	}
	if d.Error == "" {
		t.Fatal("expected non-empty error for an unknown tool call")
	}
	if !d.PrevalOnly {
		t.Fatal("an unknown-tool bounce (never reached ExecuteCall) must carry preval_only")
	}
}

func TestSession_RegisterTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	sess.registerTool("my_tool", "a custom tool", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		return "hello from custom", nil
	})

	tool := sess.reg.Get("my_tool")
	if tool == nil {
		t.Fatal("expected tool to be registered")
	}
	if tool.Definition.Description != "a custom tool" {
		t.Errorf("expected description 'a custom tool', got %q", tool.Definition.Description)
	}
}

func TestSession_SetModel_UpdatesContextManager(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("anthropic", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{
			Message: llm.Assistant("ok"),
			Usage:   llm.Usage{InputTokens: 100_000},
		})
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("ok")
	}))

	// Opus 4.5 is the 200K/1M pair: its [1m] alias still moves the window, so a
	// stale profile after SetModel shows up as an unchanged pressure. Sonnet 4.5
	// is 1M on its base row now and would make both readings identical.
	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-opus-4-5")), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	// After first ProcessInput, contextMgr has InputTokens from 200K profile.
	ctx := context.Background()
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatal(err)
	}

	// Pressure with 200K window: 100K/200K = 0.50
	p1 := sess.contextPressure()
	if p1 < 0.40 || p1 > 0.60 {
		t.Fatalf("pressure before SetModel = %.2f, expected ~0.50", p1)
	}

	// Switch to 1M context model. Context manager should see the new window.
	sess.SetModel("", "claude-opus-4-5[1m]")

	// Pressure with 1M window: 100K/1M = 0.10
	p2 := sess.contextPressure()
	if p2 > 0.20 {
		t.Fatalf("pressure after SetModel to 1M = %.2f, expected < 0.20 (stale profile?)", p2)
	}
}

func TestSession_SystemPromptAsUser_CombinesIntoOneMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		SystemPromptAsUser: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	wantLeading := sess.cachedSystemPrompt + "\n\n"
	ctx := tripwireCtx(t)

	task := "solve the mteb-retrieve task"
	if _, err := sess.ProcessInput(ctx, task, nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	msgs := reqs[0].Messages

	// maybeAppendEnvironmentContext's harness-injected ENVIRONMENT turn is now
	// the first user-role message, so SystemPromptAsUser combines the system
	// prompt into IT (not into the actual task message that follows) — still
	// satisfying the "instructions in a leading user message" intent. Expect
	// two user messages: the combined system+environment-context one, then
	// the task.
	userMsgs := 0
	for _, m := range msgs {
		if m.Role == llm.RoleSystem {
			t.Fatal("SystemPromptAsUser should produce no system-role message")
		}
		if m.Role == llm.RoleUser {
			userMsgs++
		}
	}
	if userMsgs != 2 {
		t.Fatalf("expected 2 user messages (combined system+environment-context, then task), got %d", userMsgs)
	}

	combined := msgs[0].Text()

	// The rendered system prompt arrives unchanged as the first text part of
	// the leading user message.
	if len(msgs[0].Content) == 0 || msgs[0].Content[0].Kind != llm.ContentText || msgs[0].Content[0].Text != wantLeading {
		t.Fatal("leading user message does not start with the rendered system prompt")
	}

	// Task input is a separate, later message — not folded into the combined one.
	if strings.Contains(combined, task) {
		t.Fatal("combined message should not contain the task input")
	}
	taskMsg := msgs[len(msgs)-1].Text()
	if !strings.Contains(taskMsg, task) {
		t.Fatalf("last message missing task input: %q", taskMsg)
	}
}

func TestSession_SystemPromptAsUserPreservesImageParts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		SystemPromptAsUser: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	wantLeading := sess.cachedSystemPrompt + "\n\n"
	defer sess.Close()

	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "caption this", []ImageAttachment{{
		MediaType: "image/png",
		Data:      imgBytes,
		Name:      "test.png",
	}}); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests: got %d want 1", len(reqs))
	}
	// The harness-injected ENVIRONMENT turn is now the first user-role
	// message, so SystemPromptAsUser combines the system prompt into it; the
	// task (with its attached image) is the second, separate message.
	msgs := reqs[0].Messages
	if len(msgs) < 2 {
		t.Fatalf("expected at least 2 messages (combined system+environment-context, then task), got %d: %+v", len(msgs), msgs)
	}
	envMsg := msgs[0]
	if envMsg.Role != llm.RoleUser {
		t.Fatalf("first message role=%q, want user", envMsg.Role)
	}
	taskMsg := msgs[1]
	if taskMsg.Role != llm.RoleUser {
		t.Fatalf("second message role=%q, want user", taskMsg.Role)
	}
	var sawSystem, sawTask, sawImage bool
	sawSystem = len(envMsg.Content) > 0 && envMsg.Content[0].Kind == llm.ContentText && envMsg.Content[0].Text == wantLeading
	for _, part := range taskMsg.Content {
		switch part.Kind {
		case llm.ContentText:
			if strings.Contains(part.Text, "caption this") {
				sawTask = true
			}
		case llm.ContentImage:
			if part.Image != nil && part.Image.MediaType == "image/png" && bytes.Equal(part.Image.Data, imgBytes) {
				sawImage = true
			}
		}
	}
	if !sawSystem || !sawTask || !sawImage {
		t.Fatalf("missing parts: system=%v (env msg=%+v) task=%v image=%v (task msg=%+v)", sawSystem, envMsg.Content, sawTask, sawImage, taskMsg.Content)
	}
}

func TestSession_ProjectDocsCachedAtInit(t *testing.T) {
	t.Parallel()
	// Project docs are loaded once at session init and cached.
	// Mid-session writes to AGENTS.md should NOT be reflected in subsequent rounds.
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		// Round 1: write AGENTS.md via tool call.
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID: "c1", Name: "write_file", Type: "function",
					Arguments: json.RawMessage(`{"file_path":"AGENTS.md","content":"# New agent instructions"}`),
				}}},
			},
		}
	}, func(req llm.Request) llm.Response {
		// Round 2: project docs are cached at init, so the newly-written AGENTS.md
		// should NOT appear in the system prompt (it didn't exist at init time).
		sys := req.Messages[0].Text()
		if strings.Contains(sys, "New agent instructions") {
			t.Error("project docs should be cached at init, not reloaded per round")
		}
		return agenttest.FinalResponse("done")
	})
	c.Register(f)
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	ctx := context.Background()
	if _, err := env.ExecCommand(ctx, "git init", 5000, dir, nil); err != nil {
		t.Fatal(err)
	}

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test-model")), withEnv(env), withConfig(SessionConfig{}))
	defer sess.Close()
	ctx2 := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx2, "write agents.md then verify", nil); err != nil {
		t.Fatal(err)
	}
}

// TestSessionConfigDefaultSubagentDepth pins the default subagent depth at 2: a
// root session derives its delegation allowance from MaxSubagentDepth, so the
// default of 2 lets a delegate itself delegate one level (grant allowance 1).
func TestSessionConfigDefaultSubagentDepth(t *testing.T) {
	t.Parallel()
	var c SessionConfig
	c.applyDefaults()
	if c.MaxSubagentDepth != 2 {
		t.Fatalf("default MaxSubagentDepth = %d, want 2", c.MaxSubagentDepth)
	}

	// An explicit value is preserved, not overwritten by the default.
	explicit := SessionConfig{MaxSubagentDepth: 5}
	explicit.applyDefaults()
	if explicit.MaxSubagentDepth != 5 {
		t.Fatalf("explicit MaxSubagentDepth = %d, want 5 preserved", explicit.MaxSubagentDepth)
	}
}

// TestSessionConfigDisableSubagents pins the explicit disable: the launch-level
// choice resolves the depth to zero, while a zero-value SessionConfig keeps the
// historical default of 2 for programmatic constructors.
func TestSessionConfigDisableSubagents(t *testing.T) {
	t.Parallel()
	disabled := SessionConfig{DisableSubagents: true}
	disabled.applyDefaults()
	if disabled.MaxSubagentDepth != 0 {
		t.Fatalf("disabled MaxSubagentDepth = %d, want 0", disabled.MaxSubagentDepth)
	}

	var zero SessionConfig
	zero.applyDefaults()
	if zero.MaxSubagentDepth != 2 {
		t.Fatalf("zero-value MaxSubagentDepth = %d, want the default 2", zero.MaxSubagentDepth)
	}
}

func TestProjectManagerSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	var saved schema.ConfigSnapshot
	if err := json.Unmarshal([]byte(`{"manager":true,"project_manager":true}`), &saved); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withConfig(configFromSnapshot(saved)))
	defer s.Close()
	meta := s.Meta()
	if !meta.Manager || !meta.ProjectManager || !meta.Config.Manager || !meta.Config.ProjectManager {
		t.Fatalf("restored role = %t/%t, snapshot = %t/%t", meta.Manager, meta.ProjectManager, meta.Config.Manager, meta.Config.ProjectManager)
	}
}

func TestSessionSpawningSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	for _, enabled := range []bool{false, true} {
		in := SessionConfig{SessionSpawning: enabled}
		out := configFromSnapshot(in.toSnapshot())
		if out.SessionSpawning != enabled {
			t.Fatalf("restored session spawning = %v, want %v", out.SessionSpawning, enabled)
		}
	}
}

// TestSessionConfigDisableSubagentsSnapshotRoundTrip pins that a disabled
// session persists the choice and restores disabled, including through the
// snapshot's zero depth.
func TestSessionConfigDisableSubagentsSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	in := SessionConfig{DisableSubagents: true}
	in.applyDefaults()
	out := configFromSnapshot(in.toSnapshot())
	out.applyDefaults()
	if !out.DisableSubagents || out.MaxSubagentDepth != 0 {
		t.Fatalf("round trip = disabled %v depth %d, want disabled depth 0", out.DisableSubagents, out.MaxSubagentDepth)
	}
}

// TestSessionConfigDisableSubagentsRemovesDelegation is the behavioral half of
// the disable rule: a root session launched with the disable choice keeps a
// zero delegation allowance and does not register the root-only delegate tool.
// manage_worktree stays with the root: it is the session's own worktree
// lifecycle, independent of delegation. The default keeps both.
func TestSessionConfigDisableSubagentsRemovesDelegation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		cfg          SessionConfig
		wantAllow    int
		wantRootOnly bool
	}{
		{"default keeps delegation", SessionConfig{}, 2, true},
		{"disable removes delegation", SessionConfig{DisableSubagents: true}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t, withConfig(tc.cfg))
			if sess.delegationAllowance != tc.wantAllow {
				t.Fatalf("delegation allowance = %d, want %d", sess.delegationAllowance, tc.wantAllow)
			}
			wantTools := map[string]bool{}
			for _, name := range rootOnlySubagentTools() {
				wantTools[name] = tc.wantRootOnly
			}
			wantTools["manage_worktree"] = true
			for name, want := range wantTools {
				if got := sess.reg.Get(name) != nil; got != want {
					t.Errorf("root-only tool %q registered = %v, want %v", name, got, want)
				}
			}
		})
	}
}

// TestSessionConfigDelegateTurnKnobsDefaults pins the delegate-turn-limit
// defaults: the tree-wide concurrent delegate-turn cap defaults to 50 and the
// per-parent retained-terminal record cap defaults to 2048; explicit values
// are preserved by applyDefaults.
func TestSessionConfigDelegateTurnKnobsDefaults(t *testing.T) {
	t.Parallel()
	var c SessionConfig
	c.applyDefaults()
	if c.MaxConcurrentDelegateTurns != 50 {
		t.Fatalf("MaxConcurrentDelegateTurns = %d, want 50", c.MaxConcurrentDelegateTurns)
	}
	if c.MaxRetainedTerminal != 2048 {
		t.Fatalf("MaxRetainedTerminal = %d, want 2048", c.MaxRetainedTerminal)
	}

	explicit := SessionConfig{MaxConcurrentDelegateTurns: 7, MaxRetainedTerminal: 99}
	explicit.applyDefaults()
	if explicit.MaxConcurrentDelegateTurns != 7 || explicit.MaxRetainedTerminal != 99 {
		t.Fatalf("explicit knobs overwritten: %+v", explicit)
	}
}

// TestSessionConfigDelegateTurnKnobsSnapshotRoundTrip pins both knobs through
// the toSnapshot/configFromSnapshot converter pair.
func TestSessionConfigDelegateTurnKnobsSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	in := SessionConfig{MaxConcurrentDelegateTurns: 7, MaxRetainedTerminal: 99}
	out := configFromSnapshot(in.toSnapshot())
	if out.MaxConcurrentDelegateTurns != 7 || out.MaxRetainedTerminal != 99 {
		t.Fatalf("round trip = %+v, want 7/99", out)
	}
}

func TestPluginSelectionSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	for _, want := range [][]string{nil, {}, {"/plugins/alpha", "/plugins/beta"}} {
		got := configFromSnapshot((SessionConfig{PluginDirs: want}).toSnapshot()).PluginDirs
		if !slices.Equal(want, got) {
			t.Fatalf("PluginDirs round trip = %v, want %v", got, want)
		}
	}
}

func TestSessionConfigCommitProvenanceSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{CommitProvenance: commitprovenance.ModeOff}
	snap := cfg.toSnapshot()
	if snap.CommitProvenance != commitprovenance.ModeOff {
		t.Fatalf("snapshot = %q, want off", snap.CommitProvenance)
	}
	if got := configFromSnapshot(snap).CommitProvenance; got != commitprovenance.ModeOff {
		t.Fatalf("round trip = %q, want off", got)
	}
}

func TestSessionConfigCommitProvenanceApplyDefaults(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{CommitProvenance: " off "}
	cfg.applyDefaults()
	if cfg.CommitProvenance != commitprovenance.ModeOff {
		t.Fatalf("normalized mode = %q, want off", cfg.CommitProvenance)
	}
	empty := SessionConfig{}
	empty.applyDefaults()
	if empty.CommitProvenance != "" {
		t.Fatalf("unset mode = %q, want empty default", empty.CommitProvenance)
	}
}

// TestSessionCommandTimeoutDefaultAndExplicit pins that an unset foreground
// wait gets the stock default and that an explicit value, including one equal
// to a former internal default, is kept as given.
func TestSessionCommandTimeoutDefaultAndExplicit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  int
		want int
	}{
		{"unset gets stock default", 0, 120_000},
		{"explicit 10000 is kept", 10_000, 10_000},
		{"explicit other is kept", 45_000, 45_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(SessionConfig{DefaultCommandTimeoutMS: tc.cfg}))
			s.mu.Lock()
			got := s.cfg.DefaultCommandTimeoutMS
			s.mu.Unlock()
			if got != tc.want {
				t.Fatalf("DefaultCommandTimeoutMS = %d, want %d", got, tc.want)
			}
		})
	}
}

// A person may change a live setting while a turn runs. Each case starts the
// change where nothing orders it against the turn's read of the config, so under
// the race detector the pair fails if the read is unguarded. The cases are not
// parallel: the detector blames a race on whichever tests are running.
func TestLiveSettingsMayChangeWhileATurnReadsTheConfig(t *testing.T) {
	settings := map[string]func(*Session) error{
		"effort":       func(s *Session) error { return s.SetReasoningEffort("high") },
		"vision model": func(s *Session) error { return s.SetVisionModel("off") },
	}
	// Each read runs change in the background at the point it is about to read.
	reads := map[string]func(t *testing.T, change func(*Session)){
		"escalation": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			change(s)
			s.escalationAllowed("exec_command", nil)
		},
		"reply options": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			change(s)
			s.canAwaitAnswer()
		},
		"artifact tool": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			// Checking for web search takes the session lock, which would order the
			// change after the read.
			s.profile = newOpenAICompatProfile("glm", "glm-4.6", 0)
			if s.profile.SupportsWebSearch() {
				t.Fatal("the fixture profile must not search the web")
			}
			change(s)
			newToolDeps(s)
		},
		"image replay": func(t *testing.T, change func(*Session)) {
			s := newTestSession(t)
			change(s)
			s.shouldAnnotateLatchedImageDrop()
		},
		"continuation plan": func(t *testing.T, change func(*Session)) {
			client := llm.NewClient()
			client.Register(&agenttest.FakeAdapter{
				Provider: "openai",
				PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
					return phase4DIContinuationPlan(req), nil
				},
			})
			s := newPhase9ContinuationSession(t, t.TempDir(), client)
			t.Cleanup(s.Close)
			reached := false
			s.cfg.testOnly.responsesContinuationHistoryCurrentFunc = func(model.ContinuationReservation, []schema.Turn) bool {
				reached = true
				change(s)
				return true
			}
			req := llm.Request{Provider: "openai", Model: "gpt-5.4", Messages: []llm.Message{llm.System("system"), llm.User("hi")}}
			s.planResponsesContinuation(context.Background(), s.currentProfile(), s.priceRoundRoute(s.currentProfile(), req), req, nil, false, false)
			if !reached {
				t.Fatal("the plan ended before it chose an anchor")
			}
		},
		"delegate sandbox": func(t *testing.T, change func(*Session)) {
			dir := t.TempDir()
			// The session keeps the host facts it is built with, so the fake backend
			// has to be there from the start.
			s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
				testOnly: testConfig{sandboxProber: bwrapCapableProber(dir)},
			}))
			enabled := errors.New("the sandbox was resolved")
			s.cfg.testOnly.subagentPrepareFault = func(point string) error {
				switch point {
				case "sandbox_resolve":
					change(s)
				case "sandbox_enable":
					return enabled
				}
				return nil
			}
			_, _, err := s.prepareSubagentEnvironment("", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
			if !errors.Is(err, enabled) {
				t.Fatalf("prepare = %v, want it to resolve the sandbox", err)
			}
		},
	}
	for readName, read := range reads {
		for settingName, set := range settings {
			t.Run(readName+"/"+settingName, func(t *testing.T) {
				var changed sync.WaitGroup
				read(t, func(s *Session) {
					changed.Go(func() {
						if err := set(s); err != nil {
							t.Errorf("change the setting: %v", err)
						}
					})
				})
				changed.Wait()
			})
		}
	}
}

// The daemon installs the descendant callbacks on a live session, which may be
// restoring a delegate that inherits them.
func TestDescendantCallbacksMayBeInstalledDuringADelegateRestore(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	restored := make(chan struct{})
	var installs sync.WaitGroup
	installs.Go(func() {
		for {
			select {
			case <-restored:
				return
			default:
				root.setDescendantRecordedFunc(func(string, transcript.Record) {})
			}
		}
	})
	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	close(restored)
	installs.Wait()
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	sub.sess.discardRestoredCandidate()
}

// probedFacts is the toolchain probe result the snapshots below render: both
// probes ran, git read its config, go and node are on PATH, rg is not, and `go env`
// reported the resolved cache paths.
func probedFacts() toolcatalog.CapabilityProbe {
	return toolcatalog.CapabilityProbe{
		GitProbed:      true,
		GitConfigReads: true,
		ToolsProbed:    true,
		OnPath:         map[string]bool{"go": true, "node": true, "rg": false},
		GoCache:        "/scratch/s1/gocache",
		GoModCache:     "/scratch/s1/gomodcache",
	}
}

// TMPDIR is a directory of its own in every session shape, so the scratch line
// never names it, and the sandbox line, where there is one, names both.
func TestPromptKeepsScratchAndTempApart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		policy   func(t *testing.T, root string) *sandbox.ResolvedPolicy
		confined bool
	}{
		{name: "sandboxed", confined: true, policy: func(t *testing.T, root string) *sandbox.ResolvedPolicy {
			host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly}, host, root)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			return &rp
		}},
		{name: "write-blocked", confined: true, policy: func(*testing.T, string) *sandbox.ResolvedPolicy {
			return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
		}},
		{name: "unsandboxed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			env := execenv.NewLocalExecutionEnvironment(root)
			t.Cleanup(func() { env.Cleanup(); _ = env.DisposeSessionScratch() })
			if tc.policy != nil {
				if err := env.EnableSandbox(tc.policy(t, root)); err != nil {
					t.Fatalf("EnableSandbox: %v", err)
				}
			} else if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
				t.Fatal(err)
			}
			scratch := env.SessionScratchDir()
			if scratch == "" {
				t.Fatal("fixture: the session has no scratch")
			}
			var named int
			for _, line := range toolcatalog.CapabilityPreambleLines(toolcatalog.CapabilityFactsFromEnv(env, probedFacts())) {
				if !strings.Contains(line, scratch) {
					continue
				}
				named++
				if !strings.Contains(line, "$EVENER_SCRATCH_DIR") || strings.Contains(line, "TMPDIR") {
					t.Errorf("scratch line = %q, want it to name $EVENER_SCRATCH_DIR only", line)
				}
			}
			if named != 1 {
				t.Errorf("preamble lines naming the scratch = %d, want 1", named)
			}
			line := sandboxPromptLine(env)
			if !tc.confined {
				if line != "" {
					t.Errorf("an unconfined session got a sandbox line: %q", line)
				}
				return
			}
			for _, name := range []string{"$EVENER_SCRATCH_DIR", "$TMPDIR"} {
				if !strings.Contains(line, name) {
					t.Errorf("sandbox line does not name %s: %q", name, line)
				}
			}
		})
	}
}
func TestCapabilityPreambleRendersInWorkspaceSection(t *testing.T) {
	data := promptData{
		WorkingDir:   "/w",
		Sandbox:      "restricted (network off) — fixed for this session",
		Capabilities: toolcatalog.CapabilityPreambleLines(toolcatalog.CapabilityFacts{ScratchDir: "/scratch/s1", Probe: probedFacts()}),
	}
	out, err := executeSystemPromptTemplate(data)
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	_, rest, found := strings.Cut(out, "<workspace>\n")
	workspace, _, closed := strings.Cut(rest, "</workspace>")
	if !found || !closed {
		t.Fatal("missing workspace block")
	}
	if !strings.Contains(workspace, data.Sandbox) {
		t.Errorf("workspace missing sandbox disclosure %q", data.Sandbox)
	}
	for _, line := range data.Capabilities {
		if !strings.Contains(workspace, "\n"+line+"\n") {
			t.Errorf("workspace missing capability line %q", line)
		}
	}
}

func renderPromptForTest(t *testing.T, p *provider.Profile, data promptData) string {
	t.Helper()
	if data.Surface == "" {
		data.Surface = p.Surface()
	}
	if data.Model == "" {
		data.Model = p.Model()
	}
	if data.ResultToolName == "" {
		data.ResultToolName = "communicate"
	}
	result, err := executeSystemPromptTemplate(data)
	if err != nil {
		t.Fatalf("render system prompt: %v", err)
	}
	return result
}

// requiredListsIntent reports whether a tool schema's required list carries
// the shared intent argument, preserving the element type it was built with
// ([]string from the builtin builders, []any from JSON-assembled schemas).
func requiredListsIntent(params map[string]any) bool {
	switch required := params["required"].(type) {
	case []string:
		return slices.Contains(required, "intent")
	case []any:
		for _, value := range required {
			if s, ok := value.(string); ok && s == "intent" {
				return true
			}
		}
	}
	return false
}

func TestProviderProfiles_AddIntentToWorkToolSchemas(t *testing.T) {
	t.Parallel()
	profiles := []*provider.Profile{
		NewOpenAIProfile("gpt-5.2"),
		newAnthropicProfile("claude-test"),
		newGeminiProfile("gemini-test"),
		newOpenAICompatProfile("openrouter", "openai/gpt-test", 0),
	}
	for _, p := range profiles {
		nameMap := p.ToolNameMap()
		for _, td := range p.ToolDefinitions() {
			canonicalName := td.Name
			td = toolcatalog.WireToolDef(td, nameMap, "communicate")
			props, _ := td.Parameters["properties"].(map[string]any)
			if props == nil {
				t.Fatalf("%s/%s has no properties schema", p.ID(), td.Name)
			}
			_, hasIntent := props["intent"]
			if canonicalName == "communicate" {
				if hasIntent {
					t.Fatalf("%s/%s should not advertise intent", p.ID(), td.Name)
				}
				if requiredListsIntent(td.Parameters) {
					t.Fatalf("%s/%s should not require intent", p.ID(), td.Name)
				}
				continue
			}
			if !hasIntent {
				t.Fatalf("%s/%s missing intent parameter", p.ID(), td.Name)
			}
			// The wire contract: work tools advertise intent as REQUIRED
			// (WithIntentParameterRequired), while the registry's validation
			// schema keeps it optional — see TestWithIntentParameter_LeavesRequiredUntouched.
			if !requiredListsIntent(td.Parameters) {
				t.Fatalf("%s/%s missing intent in required", p.ID(), td.Name)
			}
		}
	}
}

func TestSystemPrompt_DefaultAgentDoesNotUseCoordinatorRole(t *testing.T) {
	t.Parallel()
	prompt := renderPromptForTest(t, NewOpenAIProfile("gpt-5.4"), promptData{})
	if role := strings.TrimSpace(coordinatorWorkflowAgentForTest(t, "coordinator").SystemPrompt); strings.Contains(prompt, role) {
		t.Fatal("default prompt carries the coordinator role")
	}
}

func TestSystemPrompt_RendersForModelSwitchedProfile(t *testing.T) {
	t.Parallel()
	cloned := NewOpenAIProfile("gpt-5.2").WithModel("gpt-4.1-mini")
	if renderPromptForTest(t, cloned, promptData{WorkingDir: "/tmp", Platform: "linux"}) == "" {
		t.Fatalf("cloned profile has empty system prompt")
	}
}

// WS3: Tool name mapping
// wiredToolNames returns the set of tool names the profile advertises to the
// model — the agent wire form (provider-specific renaming applied).
func wiredToolNames(p *provider.Profile) map[string]bool {
	nameMap := p.ToolNameMap()
	names := map[string]bool{}
	for _, td := range p.ToolDefinitions() {
		names[toolcatalog.WireToolDef(td, nameMap, "communicate").Name] = true
	}
	return names
}

func TestToolNameMapping_OpenAI(t *testing.T) {
	t.Parallel()
	toolNames := wiredToolNames(NewOpenAIProfile("gpt-5.2"))
	// OpenAI advertises provider-specific names to the model.
	if !toolNames["exec_command"] {
		t.Fatal("OpenAI wire defs should contain exec_command (mapped from shell)")
	}
	if !toolNames["grep_files"] {
		t.Fatal("OpenAI wire defs should contain grep_files (mapped from grep)")
	}
	if !toolNames["find_files"] {
		t.Fatal("OpenAI wire defs should contain find_files (mapped from glob)")
	}
	// Should NOT contain canonical names for mapped tools.
	if toolNames["shell"] {
		t.Fatal("OpenAI wire defs should not contain canonical 'shell'")
	}
	if toolNames["grep"] {
		t.Fatal("OpenAI wire defs should not contain canonical 'grep'")
	}
	if toolNames["glob"] {
		t.Fatal("OpenAI wire defs should not contain canonical 'glob'")
	}
}

// TestToolNameMapping_NoWireNameCollisions asserts no two canonical tools
// map to the same wire name within any profile's toolNameMap. A collision
// means one of the two tools would be shadowed at the session wire edge
// (see rebuildToolDefsCache in session_tools.go).
func TestToolNameMapping_NoWireNameCollisions(t *testing.T) {
	t.Parallel()
	profiles := []*provider.Profile{
		NewOpenAIProfile("gpt-5.2"),
		newAnthropicProfile("claude-test"),
		newGeminiProfile("gemini-test"),
		newMiniMaxProfile("MiniMax-M2.7"),
		newOpenRouterAnthropicProfile("anthropic/claude-test"),
		newOpenAICompatProfile("openrouter", "openai/gpt-test", 0),
		newOpenAICompatProfile("kimi", "kimi-test", 0),
		newOpenAICompatProfile("glm", "glm-test", 0),
		newOpenAICompatProfile("ollama", "llama3", 0),
	}
	for _, p := range profiles {
		t.Run(p.ID(), func(t *testing.T) {
			nameMap := p.ToolNameMap()
			if len(nameMap) == 0 {
				return
			}
			// Every canonical tool name not explicitly remapped keeps its own
			// name on the wire. A collision occurs when a mapped wire name equals
			// another canonical tool's effective wire name (itself unmapped, or
			// mapped to the same target).
			wireToCanonical := map[string]string{}
			for _, td := range p.ToolDefinitions() {
				wire := td.Name
				if mapped, ok := nameMap[td.Name]; ok {
					wire = mapped
				}
				if prevCanonical, exists := wireToCanonical[wire]; exists {
					t.Fatalf("wire name %q claimed by both canonical %q and %q", wire, prevCanonical, td.Name)
				}
				wireToCanonical[wire] = td.Name
			}
		})
	}
}

// TestToolNameMapping_OpenAI_ListDirNotShadowed exercises the full session
// wire-tool assembly (profile tools + registry tools), where the real
// list_dir directory-listing tool is registered separately from the
// profile's glob tool. Before the fix, OpenAI mapped glob->list_dir, and
// rebuildToolDefsCache's shadowing workaround silently dropped the real
// list_dir tool from the wire. After the fix, glob maps to find_files and
// list_dir keeps its own name unshadowed.
func TestToolNameMapping_OpenAI_ListDirNotShadowed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	names := map[string]bool{}
	for _, td := range sess.ToolDefinitions() {
		names[td.Name] = true
	}
	if !names["find_files"] {
		t.Fatal("OpenAI session tools should contain find_files (mapped from glob)")
	}
	if !names["list_dir"] {
		t.Fatal("OpenAI session tools should contain list_dir (the real directory-listing tool) unshadowed")
	}
	if !names["grep_files"] {
		t.Fatal("OpenAI session tools should contain grep_files (mapped from grep)")
	}
}

func TestToolNameMapping_Gemini(t *testing.T) {
	t.Parallel()
	toolNames := wiredToolNames(newGeminiProfile("gemini-test"))
	if !toolNames["run_shell_command"] {
		t.Fatal("Gemini wire defs should contain run_shell_command (mapped from shell)")
	}
	if !toolNames["grep_search"] {
		t.Fatal("Gemini wire defs should contain grep_search (mapped from grep)")
	}
	if !toolNames["list_directory"] {
		t.Fatal("Gemini wire defs should contain list_directory (mapped from list_dir)")
	}
}

func TestToolNameMapping_Anthropic_NoMapping(t *testing.T) {
	t.Parallel()
	p := newAnthropicProfile("claude-test")
	toolNames := map[string]bool{}
	for _, td := range p.ToolDefinitions() {
		toolNames[td.Name] = true
	}
	// Anthropic uses canonical names.
	if !toolNames["shell"] {
		t.Fatal("Anthropic ToolDefinitions should contain canonical 'shell'")
	}
	if !toolNames["grep"] {
		t.Fatal("Anthropic ToolDefinitions should contain canonical 'grep'")
	}
	if !toolNames["glob"] {
		t.Fatal("Anthropic ToolDefinitions should contain canonical 'glob'")
	}
}

func TestApplyPatch_DescriptionIncludesCapabilities(t *testing.T) {
	t.Parallel()
	d := tool.DefApplyPatch()
	if !strings.Contains(d.Description, "creating") || !strings.Contains(d.Description, "deleting") || !strings.Contains(d.Description, "modifying") {
		t.Fatalf("apply_patch description missing capability summary: %q", d.Description)
	}
}

func TestProviderProfile_NewToolRegistry_ContainsProfileTools(t *testing.T) {
	t.Parallel()
	profiles := []*provider.Profile{
		NewOpenAIProfile("gpt-5.2"),
		newAnthropicProfile("claude-test"),
		newGeminiProfile("gemini-test"),
	}
	for _, p := range profiles {
		t.Run(p.ID(), func(t *testing.T) {
			reg, err := toolcatalog.NewProfileToolRegistry(p)
			if err != nil {
				t.Fatal(err)
			}
			if reg == nil {
				t.Fatal("tool.NewRegistry() returned nil")
			}

			// Build the set of canonical names from p.toolDefs (the internal
			// field). We can derive them by reverse-mapping ToolDefinitions()
			// through ToolNameMap().
			reverseMap := map[string]string{} // provider-name → canonical
			if nm := p.ToolNameMap(); nm != nil {
				for canon, prov := range nm {
					reverseMap[prov] = canon
				}
			}

			for _, td := range p.ToolDefinitions() {
				canonical := td.Name
				if c, ok := reverseMap[td.Name]; ok {
					canonical = c
				}
				tool := reg.Get(canonical)
				if tool == nil {
					t.Errorf("tool %q (canonical) should be in registry", canonical)
					continue
				}
				if tool.Exec == nil {
					t.Errorf("tool %q should have a non-nil placeholder Exec", canonical)
				}
			}

			// Registry should contain exactly the profile's tools, no more.
			names := reg.Names()
			if len(names) != len(p.ToolDefinitions()) {
				t.Errorf("registry has %d tools, profile defines %d: got %v",
					len(names), len(p.ToolDefinitions()), names)
			}
		})
	}
}

func TestProviderProfile_NewToolRegistry_PlaceholderExecReturnsError(t *testing.T) {
	t.Parallel()
	p := newAnthropicProfile("claude-test")
	reg, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	tool := reg.Get("read_file")
	if tool == nil {
		t.Fatal("read_file not found")
	}
	_, err = tool.Exec(nil, nil, map[string]any{})
	if err == nil {
		t.Fatal("placeholder Exec should return an error")
	}
	if !strings.Contains(err.Error(), "not wired") {
		t.Fatalf("expected 'not wired' error, got: %v", err)
	}
}

func TestProviderProfile_NewToolRegistry_CacheReturnsIndependentRegistry(t *testing.T) {
	t.Parallel()
	p := newAnthropicProfile("claude-test")
	first, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	first.Remove("read_file")
	if first.Get("read_file") != nil {
		t.Fatal("read_file survived removal from first registry")
	}

	second, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	if second.Get("read_file") == nil {
		t.Fatal("cached profile registry shared mutable tool map with caller")
	}
}

func TestBuildSystemPrompt_WorkspaceSection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a realistic workspace.
	for _, f := range []struct{ path, content string }{
		{"main.py", "print('hello')\n"},
		{"utils.py", "def helper(): pass\n"},
		{"src/core.py", "class Core: pass\n"},
		{"tests/test_main.py", "def test_main(): pass\n"},
		{"test.sh", "#!/bin/bash\nexit 0\n"},
		{"Makefile", "all:\n\techo ok\ntest:\n\t./test.sh\nclean:\n\trm -f *.o\n"},
	} {
		p := filepath.Join(dir, f.path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	env := schema.EnvironmentInfo{
		WorkingDir: dir,
		Platform:   "linux",
		Today:      "2026-03-01",
		Workspace:  workspace.Scan(dir),
	}

	p := NewOpenAIProfile("gpt-5.3-codex")
	prompt := renderPromptForTest(t, p, promptData{
		WorkingDir:    env.WorkingDir,
		Platform:      env.Platform,
		Today:         env.Today,
		WorkspaceTree: env.Workspace.Tree,
		BuildInfo:     env.Workspace.BuildInfo,
	})

	// Should contain the directory tree.
	if !strings.Contains(prompt, "main.py") {
		t.Error("workspace section missing main.py in tree")
	}
	if !strings.Contains(prompt, "src/") {
		t.Error("workspace section missing src/ directory")
	}

	// Should highlight test files.
	if !strings.Contains(prompt, "test.sh") || !strings.Contains(prompt, "test_main.py") {
		t.Error("workspace section missing test file callout")
	}

	// Should show build system info.
	if !strings.Contains(prompt, "Makefile") {
		t.Error("workspace section missing Makefile info")
	}
}

func TestDefCommunicate_DefaultSchema_NoDecisionField(t *testing.T) {
	t.Parallel()
	// Default communicate schema should NOT include the decision field.
	// Decision is only needed for orchestration (toil) and gives the model
	// an escape hatch to rationalize giving up in standalone mode.
	td := tool.DefCommunicate()
	props, _ := td.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)

	if _, exists := outProps["decision"]; exists {
		t.Fatal("default communicate schema should not have decision field")
	}

	// output.required should not include "decision"
	required, _ := output["required"].([]string)
	for _, r := range required {
		if r == "decision" {
			t.Fatal("default communicate output.required should not include decision")
		}
	}
}

func TestWithAllowedDecisions_RegistryPreservesDecisionSchema(t *testing.T) {
	t.Parallel()
	// Regression: registerCommunicateTool must pick up the profile's
	// communicate definition (with the decision field injected by
	// WithAllowedDecisions) via its reg.Get guard, rather than overwriting it
	// with the plain DefCommunicateNamed base definition.
	p := WithAllowedDecisions(NewOpenAIProfile("gpt-5.2"), []string{"approved", "rejected"})
	reg, err := toolcatalog.NewProfileToolRegistry(p)
	if err != nil {
		t.Fatal(err)
	}

	// Call the real production function. If its reg.Get guard is removed, it
	// will overwrite the profile's decision-bearing definition with the plain
	// base, and the assertion below will fail.
	deps := &toolDeps{
		emit:                   func(events.EventData) {},
		deliverCommunicate:     func(events.CommunicateData) error { return nil },
		abort:                  func(context.Context) error { return nil },
		drainSteering:          func() []steeringMessage { return nil },
		prependSteering:        func([]steeringMessage) {},
		resultToolName:         func() string { return "communicate" },
		setCommunicateTerminal: func(context.Context, string, string, string, any) bool { return true },
	}
	_ = registerCommunicateTool(reg, deps)

	final := reg.Get("communicate")
	if final == nil {
		t.Fatal("communicate not found in registry after registerCommunicateTool")
	}
	props, _ := final.Definition.Parameters["properties"].(map[string]any)
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, exists := outProps["decision"]; !exists {
		t.Fatal("decision field lost by registerCommunicateTool — guard (reg.Get check) missing from production code")
	}
}

// TestSessionConfigCarriesCanonicalProjectSeparatelyFromActiveCWD protects the
// launch boundary: a linked worktree executes with its active cwd, while the
// resolved project identifies the canonical main checkout.
func TestSessionConfigCarriesCanonicalProjectSeparatelyFromActiveCWD(t *testing.T) {
	t.Parallel()
	main := t.TempDir()
	active := filepath.Join(t.TempDir(), "linked-worktree")
	project := identifier.Project{ID: "main-project", CanonicalPath: main}
	cfg := SessionConfig{Project: project}

	if cfg.Project.CanonicalPath != main {
		t.Fatalf("session project canonical path = %q, want %q", cfg.Project.CanonicalPath, main)
	}
	if active == cfg.Project.CanonicalPath {
		t.Fatalf("active cwd %q must remain distinct from canonical project %q", active, cfg.Project.CanonicalPath)
	}
}

func TestRuntimeDir_ProjectIdentity(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_STATE_HOME", xdg)

	workDir := t.TempDir()
	wantProject, err := identifier.ResolveProject(workDir)
	if err != nil {
		t.Fatal(err)
	}
	gotProject, got, err := RuntimeDir(workDir, "")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(xdg, "evener", "projects", wantProject.ID)
	if gotProject != wantProject || got != want {
		t.Fatalf("RuntimeDir project/path = %#v, %q; want project and %q", gotProject, got, want)
	}
}

func TestRuntimeDir_NonexistentPathReturnsError(t *testing.T) {
	t.Parallel()
	if _, _, err := RuntimeDir(filepath.Join(t.TempDir(), "missing"), ""); err == nil {
		t.Fatal("RuntimeDir(nonexistent) returned nil error")
	}
}

func TestRuntimeDir_Override(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/should/not/use/this")

	override := "/custom/state/dir"
	project, got, err := RuntimeDir(filepath.Join(t.TempDir(), "missing"), override)
	if err != nil || got != override || project != (identifier.Project{}) {
		t.Fatalf("RuntimeDir with override = %#v, %q, %v; want zero project, %q, nil", project, got, err, override)
	}
}

func TestCacheDir_WithXDG(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", xdg)

	got := CacheDir()
	want := filepath.Join(xdg, "evener")
	if got != want {
		t.Fatalf("CacheDir with XDG:\n  got  %q\n  want %q", got, want)
	}
}

func TestCacheDir_Default(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	got := CacheDir()
	want := filepath.Join(home, ".cache", "evener")
	if got != want {
		t.Fatalf("CacheDir default:\n  got  %q\n  want %q", got, want)
	}
}

// With no state home and no home directory the project state directory is an
// error rather than a temp-dir guess; an explicit override still needs neither,
// and the directory resolves again once a home exists.
func TestRuntimeDir_NoStateHomeIsAnError(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home
	workDir := t.TempDir()

	if _, dir, err := RuntimeDir(workDir, ""); !errors.Is(err, userdirs.ErrNoStateHome) || dir != "" {
		t.Fatalf("RuntimeDir = %q, %v, want ErrNoStateHome", dir, err)
	}
	if _, err := RuntimeDirForProjectWithStateHome(identifier.Project{ID: "p"}, ""); !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("RuntimeDirForProjectWithStateHome error = %v, want ErrNoStateHome", err)
	}
	if _, dir, err := RuntimeDir(workDir, "/override"); err != nil || dir != "/override" {
		t.Fatalf("RuntimeDir override = %q, %v", dir, err)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	project, dir, err := RuntimeDir(workDir, "")
	if want := filepath.Join(home, ".local", "state", "evener", "projects", project.ID); err != nil || dir != want {
		t.Fatalf("RuntimeDir after the home returned = %q, %v, want %q", dir, err, want)
	}
}

// An explicit state home names the state tree, whatever $XDG_STATE_HOME holds.
func TestRuntimeDirWithStateHome_ExplicitStateHomeWinsOverTheEnvironment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	explicit := t.TempDir()

	project, got, err := RuntimeDirWithStateHome(t.TempDir(), "", explicit)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(explicit, "evener", "projects", project.ID); got != want {
		t.Fatalf("RuntimeDirWithStateHome = %q, want %q", got, want)
	}
}

// A daemon with no home directory still gets a cache directory, under the OS
// temp directory.
func TestCacheDir_NoHomeFallsBackToTempDir(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")

	got := CacheDir()
	if want := filepath.Join(os.TempDir(), ".cache", "evener"); got != want {
		t.Fatalf("CacheDir without a home = %q, want %q", got, want)
	}
}
