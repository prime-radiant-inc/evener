package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
)

// runSteps counts how often a launch reached each step, counting the call that
// failed.
type runSteps struct {
	loaded, attached, provisioned, created, restored, processed, drained int
}

// armRunSteps puts a counting wrapper around every step of a one-shot launch
// and makes failAt fail with the returned error. An empty failAt lets the
// launch finish against a scripted provider.
func armRunSteps(t *testing.T, failAt string) (*runSteps, error) {
	t.Helper()
	installRunScriptedProvider(t, &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return scriptedCommunicate("done") },
	}})
	errStep := errors.New("injected " + failAt + " failure")
	steps := &runSteps{}

	oldEnsure, oldResolve := runEnsureUserConfigDirs, runResolvePlugins
	oldLoad, oldAttach, oldProvision := runLoadClient, runAttachAPILogger, runProvisionSandbox
	oldNew, oldRestore := runNewSession, runRestoreSession
	oldProcess, oldDrain := runProcessInput, runDrainJobTree
	t.Cleanup(func() {
		runEnsureUserConfigDirs, runResolvePlugins = oldEnsure, oldResolve
		runLoadClient, runAttachAPILogger, runProvisionSandbox = oldLoad, oldAttach, oldProvision
		runNewSession, runRestoreSession = oldNew, oldRestore
		runProcessInput, runDrainJobTree = oldProcess, oldDrain
	})
	runEnsureUserConfigDirs = func() error { return nil }
	runResolvePlugins = func(context.Context, []string, *[]string) (plugins.LaunchPluginResolution, error) {
		return plugins.LaunchPluginResolution{}, nil
	}

	runLoadClient = func(dir string) (*llm.Client, error) {
		steps.loaded++
		if failAt == "load" {
			return nil, errStep
		}
		return oldLoad(dir)
	}
	runAttachAPILogger = func(ctx context.Context, c *llm.Client, dir string, w io.Writer, record bool) (func(string) error, func() error, error) {
		steps.attached++
		if failAt == "attach" {
			return nil, nil, errStep
		}
		return oldAttach(ctx, c, dir, w, record)
	}
	runProvisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
		steps.provisioned++
		if failAt == "provision" {
			return errStep
		}
		return oldProvision(env, cfg, cwd)
	}
	runNewSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		steps.created++
		if failAt == "new" {
			return nil, errStep
		}
		return oldNew(c, p, env, cfg)
	}
	runRestoreSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, _ schema.SessionMeta, rc agent.RestoreSessionConfig) (*agent.Session, error) {
		steps.restored++
		if failAt == "restore" {
			return nil, errStep
		}
		return oldNew(c, p, env, agent.SessionConfig{StateDir: rc.StateDir, NonInteractive: true, ResolveProfile: rc.ResolveProfile})
	}
	runProcessInput = func(sess *agent.Session, ctx context.Context, prompt string) (string, error) {
		steps.processed++
		if failAt == "process" {
			return "", errStep
		}
		return oldProcess(sess, ctx, prompt)
	}
	runDrainJobTree = func(sess *agent.Session, ctx context.Context) (string, error) {
		steps.drained++
		if failAt == "drain" {
			return "", errStep
		}
		return oldDrain(sess, ctx)
	}
	return steps, errStep
}

// A launch that fails at one step reports that step's error, and nothing past
// it runs: the model is never asked after a session could not be built, and a
// result never reaches stdout after the turn or the drain failed.
func TestRunStopsAtTheFailedStep(t *testing.T) {
	tests := []struct {
		name   string
		failAt string
		resume bool
		want   runSteps
		// exact means the step's error comes back unwrapped, which is how the
		// turn's own failure reaches the caller.
		exact bool
	}{
		{name: "load the client", failAt: "load", want: runSteps{loaded: 1}},
		{name: "attach the API log", failAt: "attach", want: runSteps{loaded: 1, attached: 1}},
		{name: "provision the sandbox", failAt: "provision", want: runSteps{loaded: 1, attached: 1, provisioned: 1}},
		{name: "create the session", failAt: "new", want: runSteps{loaded: 1, attached: 1, provisioned: 1, created: 1}},
		{name: "restore the session", failAt: "restore", resume: true, want: runSteps{loaded: 1, attached: 1, restored: 1}},
		{name: "process the input", failAt: "process", exact: true, want: runSteps{loaded: 1, attached: 1, provisioned: 1, created: 1, processed: 1}},
		{name: "drain the job tree", failAt: "drain", exact: true, want: runSteps{loaded: 1, attached: 1, provisioned: 1, created: 1, processed: 1, drained: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			steps, errStep := armRunSteps(t, tc.failAt)
			dir := t.TempDir()
			var stdout bytes.Buffer
			cfg := runConfig{
				prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir,
				noDefaultMarketplaces: true, stdout: &stdout, stderr: io.Discard,
			}
			if tc.resume {
				const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
				if err := schema.SaveSessionMeta(dir, schema.SessionMeta{ID: sessionID, ProfileID: "openai", Model: "gpt-test"}); err != nil {
					t.Fatal(err)
				}
				cfg.resume = sessionID
			}

			err := run(context.Background(), cfg)
			if tc.exact {
				if err != errStep { //nolint:errorlint // The turn's own error must come back unwrapped.
					t.Fatalf("run error = %v, want the step's own error", err)
				}
			} else if !errors.Is(err, errStep) {
				t.Fatalf("run error = %v, want the %s failure", err, tc.failAt)
			}
			if *steps != tc.want {
				t.Fatalf("steps reached = %+v, want %+v", *steps, tc.want)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q after a failed launch, want nothing", stdout.String())
			}
		})
	}
}

// The control for the table above: with no failure every step runs once and the
// answer is printed.
func TestRunReachesEveryStepWhenNothingFails(t *testing.T) {
	steps, _ := armRunSteps(t, "")
	dir := t.TempDir()
	var stdout bytes.Buffer
	err := run(context.Background(), runConfig{
		prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir,
		noDefaultMarketplaces: true, stdout: &stdout, stderr: io.Discard,
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := (runSteps{loaded: 1, attached: 1, provisioned: 1, created: 1, processed: 1, drained: 1}); *steps != want {
		t.Fatalf("steps reached = %+v, want %+v", *steps, want)
	}
	if stdout.Len() == 0 {
		t.Fatal("a finished run printed no answer")
	}
}

// Input the launch cannot use is rejected before a session exists.
func TestRunRejectsUnusableInputBeforeBuildingASession(t *testing.T) {
	errGetwd := errors.New("getwd failed")
	notADirectory := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADirectory, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		cfg     func(dir string) runConfig
		getwd   func() (string, error)
		wantErr error
	}{
		{name: "reasoning effort the models do not offer", cfg: func(dir string) runConfig {
			return runConfig{prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir, reasoningEffort: "bogus"}
		}},
		{name: "sandbox mode that does not exist", cfg: func(dir string) runConfig {
			return runConfig{prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir, sandboxMode: "invalid"}
		}},
		{name: "network setting that does not exist", cfg: func(dir string) runConfig {
			return runConfig{prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir, sandboxMode: "read-only", sandboxNet: "maybe"}
		}},
		{
			name:    "working directory that cannot be read",
			cfg:     func(string) runConfig { return runConfig{prompt: "ping", model: "openai/gpt-test"} },
			getwd:   func() (string, error) { return "", errGetwd },
			wantErr: errGetwd,
		},
		{name: "state directory that cannot be listed", cfg: func(string) runConfig {
			return runConfig{listSessions: true, workDir: notADirectory, stateDir: notADirectory}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			steps, _ := armRunSteps(t, "")
			if tc.getwd != nil {
				old := runGetwd
				t.Cleanup(func() { runGetwd = old })
				runGetwd = tc.getwd
			}
			cfg := tc.cfg(t.TempDir())
			var stdout bytes.Buffer
			cfg.noDefaultMarketplaces, cfg.stdout, cfg.stderr = true, &stdout, io.Discard
			err := run(context.Background(), cfg)
			if err == nil {
				t.Fatal("run accepted input it cannot use")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("run error = %v, want %v", err, tc.wantErr)
			}
			if steps.created != 0 || steps.restored != 0 || steps.processed != 0 || steps.drained != 0 || steps.provisioned != 0 {
				t.Fatalf("steps reached = %+v, want no session built", *steps)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q for rejected input", stdout.String())
			}
		})
	}
}

// --reasoning-effort reaches a fresh session's configuration, for a fixed tier
// and for a level the chosen model advertises, and is applied to a resumed one.
func TestRunAppliesReasoningEffortToFreshAndResumedSessions(t *testing.T) {
	fresh := []struct {
		name   string
		effort string
		// ladder is what the model advertises; nil leaves its catalog row.
		ladder []string
	}{
		{name: "a fixed tier", effort: "low"},
		{name: "a level the model advertises", effort: "persistent", ladder: []string{"low", "medium", "high", "persistent"}},
	}
	for _, tc := range fresh {
		t.Run(tc.name, func(t *testing.T) {
			armRunSteps(t, "")
			if tc.ladder != nil {
				installRunScriptedProvider(t, &scriptedProvider{name: "openai", ladder: tc.ladder, steps: []func(llm.Request) llm.Response{
					func(llm.Request) llm.Response { return scriptedCommunicate("done") },
				}})
			}
			var got string
			inner := runNewSession
			runNewSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
				got = cfg.ReasoningEffort
				return inner(c, p, env, cfg)
			}
			dir := t.TempDir()
			err := run(context.Background(), runConfig{
				prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir, reasoningEffort: tc.effort,
				noDefaultMarketplaces: true, stdout: io.Discard, stderr: io.Discard,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.effort {
				t.Fatalf("session configured with reasoning effort %q, want %q", got, tc.effort)
			}
		})
	}

	t.Run("resumed", func(t *testing.T) {
		armRunSteps(t, "")
		var restored *agent.Session
		inner := runRestoreSession
		runRestoreSession = func(c *llm.Client, p *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, rc agent.RestoreSessionConfig) (*agent.Session, error) {
			sess, err := inner(c, p, env, meta, rc)
			restored = sess
			return sess, err
		}
		dir := t.TempDir()
		const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
		if err := schema.SaveSessionMeta(dir, schema.SessionMeta{ID: sessionID, ProfileID: "openai", Model: "gpt-test"}); err != nil {
			t.Fatal(err)
		}
		err := run(context.Background(), runConfig{
			prompt: "ping", resume: sessionID, workDir: dir, stateDir: dir, reasoningEffort: "low",
			noDefaultMarketplaces: true, stdout: io.Discard, stderr: io.Discard,
		})
		if err != nil {
			t.Fatal(err)
		}
		if restored == nil {
			t.Fatal("the session was never restored")
		}
		if got := restored.ReasoningEffort(); got != "low" {
			t.Fatalf("resumed session reasoning effort = %q, want low", got)
		}
	})
}

// A sandboxed launch announces what its environment enforces on stderr, before
// the turn; an unsandboxed launch announces nothing.
func TestRunAnnouncesWhatTheSandboxEnforces(t *testing.T) {
	runLaunch := func(t *testing.T, sandboxMode string) (announced, stderr string) {
		t.Helper()
		armRunSteps(t, "")
		home := t.TempDir()
		host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/bin/true", BwrapCapable: true}
		inner := runProvisionSandbox
		var provisioned *execenv.LocalExecutionEnvironment
		runProvisionSandbox = func(env *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, cwd string) error {
			provisioned = env
			if sandbox.ModeIsOff(cfg.Sandbox) {
				return inner(env, cfg, cwd)
			}
			return cmdutil.ProvisionSandboxWithHost(env, cfg, cwd, host)
		}
		dir := t.TempDir()
		var errOut bytes.Buffer
		err := run(context.Background(), runConfig{
			prompt: "ping", model: "openai/gpt-test", workDir: dir, stateDir: dir, sandboxMode: sandboxMode,
			noDefaultMarketplaces: true, stdout: io.Discard, stderr: &errOut,
		})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		return sandboxEnforcementLine(provisioned), errOut.String()
	}

	line, stderr := runLaunch(t, "read-only")
	if line == "" {
		t.Fatal("the read-only environment has no enforcement line to announce")
	}
	if !strings.Contains(stderr, line) {
		t.Errorf("stderr = %q, want the enforcement line %q", stderr, line)
	}

	if line, _ := runLaunch(t, ""); line != "" {
		t.Errorf("an unsandboxed environment has the line %q", line)
	}
}
