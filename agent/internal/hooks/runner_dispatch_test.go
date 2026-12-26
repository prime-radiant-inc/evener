package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
)

// scriptedCommandRuntime answers command hooks by program name without starting
// a process, and records every invocation it was asked to run.
type scriptedCommandRuntime struct {
	env     []string
	results map[string]hookResult

	mu          sync.Mutex
	invocations []commandHookInvocation
}

func (r *scriptedCommandRuntime) Environ() []string { return r.env }

func (r *scriptedCommandRuntime) Run(_ context.Context, invocation commandHookInvocation) (hookResult, error) {
	r.mu.Lock()
	r.invocations = append(r.invocations, invocation)
	r.mu.Unlock()
	result, ok := r.results[invocation.Program]
	if !ok {
		return hookResult{}, errors.New("no scripted result for " + invocation.Program)
	}
	return result, nil
}

func (r *scriptedCommandRuntime) invocationCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.invocations)
}

// scriptedExecHook is a command hook in exec form, so its Program is the
// command name the scripted runtime keys on.
func scriptedExecHook(matcher, program string) plugin.RegisteredHook {
	return plugin.RegisteredHook{
		Matcher: matcher, Type: "command", Command: program,
		Args: []string{"--scripted"}, Timeout: 5, PluginName: "scripted-plugin",
	}
}

func scriptedRunner(results map[string]hookResult) (*Runner, *scriptedCommandRuntime) {
	runtime := &scriptedCommandRuntime{results: results}
	runner := newRunner(nil, "")
	runner.commandHookRuntime = runtime
	return runner, runtime
}

func envEntries(t *testing.T, env []string) map[string]string {
	t.Helper()
	values := make(map[string]string, len(env))
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed environment entry %q", entry)
		}
		if _, duplicate := values[name]; duplicate {
			t.Fatalf("environment names %q twice: %v", name, env)
		}
		values[name] = value
	}
	return values
}

func TestPrepareCommandHookInvocation_ExecFormPlan(t *testing.T) {
	inherited := []string{
		"PATH=/inherited/bin",
		"SAFE=kept",
		"API_KEY=must-not-leak",
		"PRIVATE_TOKEN=must-not-leak",
		"CLAUDE_EFFORT=parent-value",
	}
	hook := plugin.RegisteredHook{
		Type: "command", Command: "/plugin/bin/check", Args: []string{"--pre", "literal"},
		Timeout: 17, PluginDir: "/plugin",
	}
	input := Input{
		SessionID: "session-1", CWD: "/session/dir", HookEventName: "PreToolUse",
		ToolName: "write_file", ToolInput: map[string]any{"path": "a.txt"},
		Effort: &Effort{Level: "high"},
	}

	invocation, err := prepareCommandHookInvocation(hook, input, inherited, nil)
	if err != nil {
		t.Fatalf("prepareCommandHookInvocation: %v", err)
	}

	if invocation.Program != "/plugin/bin/check" || !reflect.DeepEqual(invocation.Args, []string{"--pre", "literal"}) {
		t.Fatalf("command = %q %q, want the exec form unchanged", invocation.Program, invocation.Args)
	}
	if invocation.Timeout != 17*time.Second {
		t.Fatalf("Timeout = %v, want the configured 17s", invocation.Timeout)
	}
	if invocation.Dir != "/session/dir" {
		t.Fatalf("Dir = %q, want the session directory", invocation.Dir)
	}
	var stdin Input
	if err := json.Unmarshal(invocation.InputJSON, &stdin); err != nil {
		t.Fatalf("stdin JSON: %v", err)
	}
	if !reflect.DeepEqual(stdin, input) {
		t.Fatalf("stdin input = %#v, want %#v", stdin, input)
	}

	env := envEntries(t, invocation.Env)
	want := map[string]string{
		"PATH": "/inherited/bin", "SAFE": "kept",
		"CLAUDE_PLUGIN_ROOT": "/plugin", "PLUGIN_ROOT": "/plugin",
		"CLAUDE_PROJECT_DIR": "/session/dir", "CLAUDE_EFFORT": "high",
	}
	if !reflect.DeepEqual(env, want) {
		t.Fatalf("environment = %v, want %v", env, want)
	}
}

func TestPrepareCommandHookInvocation_NoEffortDropsTheInheritedOne(t *testing.T) {
	invocation, err := prepareCommandHookInvocation(
		plugin.RegisteredHook{Type: "command", Command: "check", Args: []string{"x"}},
		Input{CWD: "/session/dir"},
		[]string{"CLAUDE_EFFORT=parent-value"}, nil)
	if err != nil {
		t.Fatalf("prepareCommandHookInvocation: %v", err)
	}
	if _, present := envEntries(t, invocation.Env)["CLAUDE_EFFORT"]; present {
		t.Fatalf("a session without effort inherited the parent's: %v", invocation.Env)
	}
}

func TestPrepareCommandHookInvocation_ShellForm(t *testing.T) {
	for _, shell := range []string{"", "bash"} {
		invocation, err := prepareCommandHookInvocation(
			plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: shell}, Input{}, nil, nil)
		if err != nil {
			t.Fatalf("shell %q: %v", shell, err)
		}
		if invocation.Program != "bash" || !reflect.DeepEqual(invocation.Args, []string{"-c", "echo hi"}) {
			t.Fatalf("shell %q command = %q %q, want bash -c", shell, invocation.Program, invocation.Args)
		}
	}
	for _, shell := range []string{"powershell", "zsh"} {
		if _, err := prepareCommandHookInvocation(
			plugin.RegisteredHook{Type: "command", Command: "echo hi", Shell: shell}, Input{}, nil, nil); err == nil {
			t.Fatalf("shell %q was accepted", shell)
		}
	}
}

// A tool input that cannot be marshaled must stop the hook before it runs:
// launching it with no stdin would let a guard hook judge nothing.
func TestExecuteCommandHook_UnmarshalableToolInputRunsNothing(t *testing.T) {
	runtime := &scriptedCommandRuntime{results: map[string]hookResult{"check": {}}}
	_, err := executeCommandHook(context.Background(),
		plugin.RegisteredHook{Type: "command", Command: "check", Args: []string{"x"}},
		Input{ToolInput: map[string]any{"unsupported": func() {}}}, runtime)
	if err == nil {
		t.Fatal("a tool input that cannot be marshaled prepared a command")
	}
	if runtime.invocationCount() != 0 {
		t.Fatalf("the hook ran %d times despite the marshal failure", runtime.invocationCount())
	}
}

// A hook whose context is already canceled must not start its command.
func TestRunPostToolUse_CanceledContextStartsNoCommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	runner := newRunner(nil, "")
	runner.Add(plugin.HookPostToolUse, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5, Command: "touch " + marker,
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	result := runner.RunPostToolUse(ctx, Input{CWD: t.TempDir(), HookEventName: "PostToolUse", ToolName: "Edit"})

	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the hook command ran under a canceled context")
	}
	if len(result.ModelContext) != 1 {
		t.Fatalf("a canceled hook must report one failure to the model, got %q", result.ModelContext)
	}
}

func TestExecuteCommandHook_NilRuntimeRunsThroughTheSystemRuntime(t *testing.T) {
	result, err := executeCommandHook(context.Background(),
		plugin.RegisteredHook{Type: "command", Command: "printf", Args: []string{"%s", "ran"}, Timeout: 5},
		Input{CWD: t.TempDir()}, nil)
	if err != nil {
		t.Fatalf("executeCommandHook: %v", err)
	}
	if result.Stdout != "ran" {
		t.Fatalf("stdout = %q, want the command's output", result.Stdout)
	}
}

type exitCodeError int

func (e exitCodeError) Error() string { return "scripted exit" }
func (e exitCodeError) ExitCode() int { return int(e) }

func TestSystemCommandHookRuntime_RunOutcomes(t *testing.T) {
	t.Setenv("RUNTIME_ENVIRON_PROBE", "inherited")
	if !strings.Contains(strings.Join(systemCommandHookRuntime{}.Environ(), "\n"), "RUNTIME_ENVIRON_PROBE=inherited") {
		t.Fatal("a runtime without an environ override must report the process environment")
	}

	recheck := sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckPassed })
	host := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: recheck}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, t.TempDir())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	wrapper, err := sandbox.NewWrapper(rp, host.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	for name, sandboxWrapper := range map[string]*sandbox.Wrapper{"unconfined": nil, "confined": wrapper} {
		t.Run(name, func(t *testing.T) {
			processErr := error(nil)
			runtime := systemCommandHookRuntime{run: func(_ context.Context, _ commandHookInvocation, cmd *exec.Cmd) error {
				_, _ = cmd.Stdout.Write([]byte("captured"))
				return processErr
			}}
			invocation := commandHookInvocation{Program: "scripted-hook", Timeout: time.Second, SandboxWrapper: sandboxWrapper}

			result, err := runtime.Run(context.Background(), invocation)
			if err != nil || result.Stdout != "captured" || result.ExitCode != 0 {
				t.Fatalf("clean exit = %#v, %v", result, err)
			}

			processErr = exitCodeError(2)
			result, err = runtime.Run(context.Background(), invocation)
			if err != nil || result.ExitCode != 2 {
				t.Fatalf("a nonzero exit is a result, not an error: %#v, %v", result, err)
			}

			processErr = errors.New("scripted process failure")
			if _, err = runtime.Run(context.Background(), invocation); !errors.Is(err, processErr) {
				t.Fatalf("a process that could not run must surface its error, got %v", err)
			}
		})
	}
}

// Hooks run in parallel, but their updatedInput merges in registration order:
// a later hook extends the earlier one's change and wins a shared key. A hook
// that denies the call still contributes its change.
func TestRunPreToolUse_MergesUpdatedInputAcrossHooks(t *testing.T) {
	runner, _ := scriptedRunner(map[string]hookResult{
		"first":  {Stdout: `{"hookSpecificOutput":{"permissionDecision":"deny","updatedInput":{"source":"first","shared":"first"}}}`},
		"second": {Stdout: `{"hookSpecificOutput":{"updatedInput":{"shared":"second","answer":"yes"}}}`},
	})
	runner.Add(plugin.HookPreToolUse, scriptedExecHook("*", "first"), scriptedExecHook("*", "second"))

	result := runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", HookEventName: "PreToolUse", ToolName: "Bash"})

	if !result.Denied {
		t.Fatal("the first hook's deny was lost")
	}
	want := map[string]any{"source": "first", "shared": "second", "answer": "yes"}
	if !reflect.DeepEqual(result.UpdatedInput, want) {
		t.Fatalf("UpdatedInput = %v, want %v", result.UpdatedInput, want)
	}
}

// Every event that reports terminal sequences delivers each hook's, in
// registration order, and skips a hook that sent none.
func TestTerminalSequencesAreCollectedOnEveryReportingEvent(t *testing.T) {
	ctx := context.Background()
	input := Input{CWD: "/tmp", ToolName: "Bash"}
	cases := map[string]struct {
		event plugin.HookEvent
		run   func(*Runner) []string
	}{
		"PreToolUse":   {plugin.HookPreToolUse, func(r *Runner) []string { return r.RunPreToolUse(ctx, input).TerminalSequences }},
		"PostToolUse":  {plugin.HookPostToolUse, func(r *Runner) []string { return r.RunPostToolUse(ctx, input).TerminalSequences }},
		"Stop":         {plugin.HookStop, func(r *Runner) []string { return r.RunStop(ctx, input).TerminalSequences }},
		"SubagentStop": {plugin.HookSubagentStop, func(r *Runner) []string { return r.RunSubagentStopFor(ctx, input, "agent").TerminalSequences }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			runner, _ := scriptedRunner(map[string]hookResult{
				"a":    {Stdout: `{"terminalSequence":"seq-a"}`},
				"none": {Stdout: `{}`},
				"b":    {Stdout: `{"terminalSequence":"seq-b"}`},
			})
			runner.Add(tc.event, scriptedExecHook("*", "a"), scriptedExecHook("*", "none"), scriptedExecHook("*", "b"))

			if got := tc.run(runner); !reflect.DeepEqual(got, []string{"seq-a", "seq-b"}) {
				t.Fatalf("terminal sequences = %q, want [seq-a seq-b]", got)
			}
		})
	}
}

func TestRunStop_JSONBlockDecisionBlocksWithItsReason(t *testing.T) {
	ctx := context.Background()
	input := Input{CWD: "/tmp"}
	runner, _ := scriptedRunner(map[string]hookResult{
		"block":   {Stdout: `{"decision":"block","reason":"keep going"}`},
		"approve": {Stdout: `{"decision":"approve","reason":"fine"}`},
	})
	runner.Add(plugin.HookStop, scriptedExecHook("*", "block"))
	runner.Add(plugin.HookSubagentStop, scriptedExecHook("*", "approve"))

	if stop := runner.RunStop(ctx, input); !stop.Blocked || stop.BlockReason != "keep going" {
		t.Fatalf("RunStop = %#v, want blocked with the hook's reason", stop)
	}
	if stop := runner.RunSubagentStopFor(ctx, input, "agent"); stop.Blocked {
		t.Fatalf("RunSubagentStopFor blocked on an approval: %#v", stop)
	}
}

// A blank SessionStart kind is an ordinary startup, so a hook aimed at startup
// runs and one aimed at another kind does not.
func TestRunSessionStartFor_BlankKindMeansStartup(t *testing.T) {
	runner, _ := scriptedRunner(map[string]hookResult{
		"startup": {Stdout: "startup context"},
		"resume":  {Stdout: "resume context"},
	})
	runner.Add(plugin.HookSessionStart, scriptedExecHook("startup", "startup"), scriptedExecHook("resume", "resume"))
	ctx := context.Background()
	input := Input{CWD: "/tmp", HookEventName: "SessionStart"}

	startup := runner.RunSessionStartFor(ctx, input, plugin.SessionStartKindStartup)
	for _, blank := range []plugin.SessionStartKind{"", "  "} {
		if got := runner.RunSessionStartFor(ctx, input, blank); !reflect.DeepEqual(got, startup) {
			t.Fatalf("kind %q = %#v, want the startup result %#v", blank, got, startup)
		}
	}
	if !reflect.DeepEqual(startup.ModelContext, []string{"startup context"}) {
		t.Fatalf("startup model context = %q, want only the startup hook's", startup.ModelContext)
	}
}

func TestHookLifecycleEventsCarryTheCommandExitCode(t *testing.T) {
	runner, _ := scriptedRunner(map[string]hookResult{
		"deny": {ExitCode: 2, Stderr: "no"},
		"pass": {},
	})
	runner.Add(plugin.HookPreToolUse, scriptedExecHook("Bash", "deny"), scriptedExecHook("Bash|Read", "pass"))
	var mu sync.Mutex
	starts := 0
	exitCodes := map[string]int{}
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, data events.EventData) {
		mu.Lock()
		defer mu.Unlock()
		switch kind {
		case events.EventHookStart:
			starts++
		case events.EventHookEnd:
			end := data.(events.HookEndData)
			exitCodes[end.Matcher] = end.ExitCode
		}
	})

	runner.RunPreToolUse(context.Background(), Input{CWD: "/tmp", ToolName: "Bash"})

	if starts != 2 {
		t.Fatalf("hook starts = %d, want 2", starts)
	}
	if want := map[string]int{"Bash": 2, "Bash|Read": 0}; !reflect.DeepEqual(exitCodes, want) {
		t.Fatalf("HookEnd exit codes by matcher = %v, want %v", exitCodes, want)
	}
}

func TestNewRunner_PromptHookThroughTheClient(t *testing.T) {
	calls := 0
	client := llm.NewClient()
	client.Register(&fakeProviderAdapter{
		name: "fake",
		completeFn: func(_ context.Context, req llm.Request) (llm.Response, error) {
			calls++
			return llm.Response{Message: llm.Assistant("client output")}, nil
		},
	})
	runner := NewRunner(client, "any-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"})

	result := runner.RunNotification(context.Background(), Input{CWD: "/tmp", HookEventName: "Notification"})

	if calls != 1 || !reflect.DeepEqual(result.UserMessages, []string{"client output"}) {
		t.Fatalf("prompt hook through the client = %#v after %d calls", result, calls)
	}
}

func TestNewRunner_NilClientSkipsPromptHooks(t *testing.T) {
	runner := NewRunner(nil, "unused")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"})

	result := runner.RunNotification(context.Background(), Input{CWD: "/tmp", HookEventName: "Notification"})

	if len(result.UserMessages) != 1 || len(result.ModelContext) != 0 {
		t.Fatalf("a prompt hook without a client must be skipped with one notice to the user: %#v", result)
	}
}

func TestPromptHookClientFailureReachesTheModel(t *testing.T) {
	failure := errors.New("scripted client failure")
	client := &mockPromptHookClient{err: failure}
	hook := plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "check"}

	if _, err := executePromptHook(context.Background(), client, "model", hook, Input{}); !errors.Is(err, failure) {
		t.Fatalf("executePromptHook error = %v, want the client's failure", err)
	}

	runner := newRunner(client, "model")
	runner.Add(plugin.HookPostToolUse, hook)
	result := runner.RunPostToolUse(context.Background(), Input{CWD: "/tmp", ToolName: "Bash"})
	if len(result.ModelContext) != 1 || len(result.UserMessages) != 0 {
		t.Fatalf("a failed prompt hook must report once to the model only: %#v", result)
	}
}
