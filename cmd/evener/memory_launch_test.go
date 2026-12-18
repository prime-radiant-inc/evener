package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm"
)

func memoryLaunchFixture(t *testing.T) string {
	t.Helper()
	// Not parallel: launch hooks and all ambient config/state locations are process-wide.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	for _, name := range []string{"EVENER_STATE_DIR", "EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG", "EVENER_MODEL", "EVENER_REASONING_EFFORT"} {
		t.Setenv(name, "")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	return dir
}

// Catches missing CLI flag and binding/handoff before session construction.
func TestMemoryRunAndServeLaunch(t *testing.T) {
	for _, entry := range []string{"run", "serve"} {
		for _, disabled := range []bool{false, true} {
			t.Run(entry+map[bool]string{false: "/enabled", true: "/disabled"}[disabled], func(t *testing.T) {
				dir := memoryLaunchFixture(t)
				project, err := identifier.ResolveProject(dir)
				if err != nil {
					t.Fatal(err)
				}
				state := t.TempDir()
				stop := errors.New("fixture constructor reached")
				captured := false
				capture := func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
					defer env.Cleanup()
					captured = true
					if cfg.MemoryStateRoot != mustStateRoot(t) || cfg.MemoryStateRoot == state || cfg.MemoryProjectID != project.ID || cfg.DisableMemory != disabled {
						t.Errorf("root=%q project=%q disabled=%t, want root=%q project=%q disabled=%t", cfg.MemoryStateRoot, cfg.MemoryProjectID, cfg.DisableMemory, mustStateRoot(t), project.ID, disabled)
					}
					return nil, stop
				}
				args := []string{"--dir", dir, "--state-dir", state, "--model", "openai/gpt-test"}
				if disabled {
					args = append(args, "--disable-memory")
				}
				if entry == "serve" {
					installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
					deps := defaultServeDeps()
					deps.newSession = capture
					err = runServeWithDeps(append(args, "--run-dir", t.TempDir()), deps)
				} else {
					installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
					old := runNewSession
					runNewSession = capture
					t.Cleanup(func() { runNewSession = old })
					deps := defaultMainDeps()
					deps.args = args
					deps.args = append(deps.args, "fixture input")
					deps.stdin, deps.stdout, deps.stderr = strings.NewReader(""), io.Discard, io.Discard
					deps.stdinMode = func() (os.FileMode, error) { return os.ModeCharDevice, nil }
					deps.exit = func(int) {}
					deps.run = func(ctx context.Context, cfg runConfig) error { err = run(ctx, cfg); return err }
					mainWithDeps(deps)
				}
				if !captured || !errors.Is(err, stop) {
					t.Fatalf("constructor captured=%t err=%v", captured, err)
				}
			})
		}
	}
}

// Catches omitted resume runtime host binding or disable override at both real parsers.
func TestMemoryRunAndServeResumeLaunch(t *testing.T) {
	for _, entry := range []string{"run", "serve"} {
		for _, disabled := range []bool{false, true} {
			t.Run(entry+map[bool]string{false: "/omitted", true: "/disable"}[disabled], func(t *testing.T) {
				dir := memoryLaunchFixture(t)
				state := t.TempDir()
				id := identifier.MustNewSessionID()
				if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-test", Config: schema.ConfigSnapshot{MemoryProjectID: "saved-binding"}}); err != nil {
					t.Fatal(err)
				}
				stop := errors.New("fixture resume reached")
				captured := false
				exportPath := filepath.Join(t.TempDir(), "trajectory.json")
				capture := func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
					defer env.Cleanup()
					captured = true
					if cfg.MemoryStateRoot != mustStateRoot(t) || cfg.DisableMemory != disabled || meta.Config.MemoryProjectID != "saved-binding" {
						t.Errorf("resume root=%q disable=%t saved project=%q", cfg.MemoryStateRoot, cfg.DisableMemory, meta.Config.MemoryProjectID)
					}
					if cfg.ExportATIFPath != exportPath || cfg.ExportATIFProviderHandles != "raw-local" {
						t.Errorf("resume export = %q %q, want %q raw-local", cfg.ExportATIFPath, cfg.ExportATIFProviderHandles, exportPath)
					}
					return nil, stop
				}
				args := []string{"--dir", dir, "--state-dir", state, "--resume", id, "--export-atif", exportPath, "--export-atif-provider-handles", "raw-local"}
				if disabled {
					args = append(args, "--disable-memory")
				}
				var err error
				if entry == "serve" {
					installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
					deps := defaultServeDeps()
					deps.restoreSession = capture
					err = runServeWithDeps(append(args, "--run-dir", t.TempDir()), deps)
				} else {
					installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
					old := runRestoreSession
					runRestoreSession = capture
					t.Cleanup(func() { runRestoreSession = old })
					deps := defaultMainDeps()
					deps.args = args
					deps.stdin = strings.NewReader("")
					deps.stdout, deps.stderr = io.Discard, io.Discard
					deps.stdinMode = func() (os.FileMode, error) { return os.ModeCharDevice, nil }
					deps.exit = func(int) {}
					deps.run = func(ctx context.Context, cfg runConfig) error { err = run(ctx, cfg); return err }
					mainWithDeps(deps)
				}
				if !captured || !errors.Is(err, stop) {
					t.Fatalf("resume captured=%t err=%v", captured, err)
				}
			})
		}
	}
}

// Catches launch identity following a linked cwd rather than its main Git checkout.
func TestMemoryLaunchLinkedBinding(t *testing.T) {
	main := memoryLaunchFixture(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", main}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "fixture")
	linked := filepath.Join(t.TempDir(), "linked")
	git("worktree", "add", "-b", "fixture-linked", linked)
	mainProject, err := identifier.ResolveProject(main)
	if err != nil {
		t.Fatal(err)
	}
	linkedProject, err := identifier.ResolveProject(linked)
	if err != nil {
		t.Fatal(err)
	}
	if mainProject.ID != linkedProject.ID {
		t.Fatalf("linked identity=%q main=%q", linkedProject.ID, mainProject.ID)
	}
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	old := runNewSession
	t.Cleanup(func() { runNewSession = old })
	stop := errors.New("linked launch reached")
	runNewSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		defer env.Cleanup()
		if cfg.MemoryProjectID != mainProject.ID || env.WorkingDirectory() != linked {
			t.Errorf("linked launch project=%q cwd=%q", cfg.MemoryProjectID, env.WorkingDirectory())
		}
		return nil, stop
	}
	if err := run(context.Background(), runConfig{workDir: linked, stateDir: t.TempDir(), model: "openai/gpt-test", prompt: "fixture", stdout: io.Discard, stderr: io.Discard}); !errors.Is(err, stop) {
		t.Fatal(err)
	}
}

// A strict Git-resolution failure must not stop ordinary work or personal memory.
func TestMemoryLaunchBindingFailure(t *testing.T) {
	_ = memoryLaunchFixture(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("broken git pointer\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return scriptedToolCalls(scriptedWriteFileCall("ordinary-write", "ordinary.txt", "opaque-ordinary-46"))
		},
		func(llm.Request) llm.Response {
			return scriptedToolCalls(llm.ToolCallData{ID: "personal-write", Name: "memory_write", Type: "function", Arguments: []byte(`{"scope":"personal","file_path":"topic.txt","when":"w","content":"opaque-personal-58"}`)})
		},
		func(llm.Request) llm.Response { return scriptedCommunicate("fixture complete") },
	}}
	installRunScriptedProvider(t, adapter)
	old := runNewSession
	t.Cleanup(func() { runNewSession = old })
	constructed := false
	runNewSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		constructed = true
		if cfg.MemoryProjectID != "" || cfg.MemoryStateRoot != mustStateRoot(t) {
			t.Errorf("failure binding=%q root=%q", cfg.MemoryProjectID, cfg.MemoryStateRoot)
		}
		return old(client, profile, env, cfg)
	}
	if err := run(context.Background(), runConfig{workDir: dir, stateDir: t.TempDir(), model: "openai/gpt-test", prompt: "fixture", stdout: io.Discard, stderr: io.Discard}); err != nil {
		t.Fatal(err)
	}
	if !constructed {
		t.Fatal("ordinary session not constructed")
	}
	for path, want := range map[string]string{filepath.Join(dir, "ordinary.txt"): "opaque-ordinary-46", filepath.Join(mustStateRoot(t), "memory", "topic.txt"): "---\nwhen: w\n---\n\nopaque-personal-58"} {
		bytes, err := os.ReadFile(path)
		if err != nil || string(bytes) != want {
			t.Fatalf("path=%s bytes=%q err=%v", path, bytes, err)
		}
	}
}

// mustStateRoot is the Evener state root of the test's isolated environment.
func mustStateRoot(t *testing.T) string {
	t.Helper()
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// With no state home a launch still starts: memory is unavailable (an empty
// root) and the user is told why, unless memory was opted out anyway.
func TestMemoryLaunchWithoutStateHome(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "enabled", true: "disabled"}[disabled], func(t *testing.T) {
			dir := memoryLaunchFixture(t)
			t.Setenv("HOME", "")
			t.Setenv("XDG_STATE_HOME", "")
			stop := errors.New("fixture constructor reached")
			captured := false
			old := runNewSession
			t.Cleanup(func() { runNewSession = old })
			runNewSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
				defer env.Cleanup()
				captured = true
				if cfg.MemoryStateRoot != "" {
					t.Errorf("MemoryStateRoot = %q, want empty", cfg.MemoryStateRoot)
				}
				return nil, stop
			}
			installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
			var stderr bytes.Buffer
			err := run(context.Background(), runConfig{workDir: dir, stateDir: t.TempDir(), model: "openai/gpt-test", prompt: "fixture", disableMemory: disabled, stdout: io.Discard, stderr: &stderr})
			if !errors.Is(err, stop) || !captured {
				t.Fatalf("run = %v captured=%t, want the constructor reached", err, captured)
			}
			if told := stderr.Len() > 0; told == disabled {
				t.Fatalf("warned=%t with memory disabled=%t; stderr: %s", told, disabled, stderr.String())
			}
		})
	}
}

// A serve launch with no state home and no explicit run dir fails before any
// session exists (so there is nothing to unwind), while an explicit run dir
// starts without a home.
func TestServeWithoutStateHomeFailsBeforeConstructingASession(t *testing.T) {
	dir := memoryLaunchFixture(t)
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("EVENER_RUN_DIR", "")
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})

	stop := errors.New("fixture constructor reached")
	constructed := false
	deps := defaultServeDeps()
	deps.newSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, agent.SessionConfig) (*agent.Session, error) {
		constructed = true
		return nil, stop
	}
	args := []string{"--dir", dir, "--state-dir", t.TempDir(), "--model", "openai/gpt-test", "--disable-memory"}

	if err := runServeWithDeps(args, deps); !errors.Is(err, userdirs.ErrNoStateHome) || constructed {
		t.Fatalf("serve = %v constructed=%t, want ErrNoStateHome before a session is constructed", err, constructed)
	}
	if err := runServeWithDeps(append(args, "--run-dir", t.TempDir()), deps); !errors.Is(err, stop) || !constructed {
		t.Fatalf("serve with --run-dir = %v constructed=%t, want the constructor reached", err, constructed)
	}
}

// Resuming a session that was saved with memory opted out needs no memory
// warning when there is no state home, whether or not the flag is repeated.
func TestResumeOfOptedOutSessionWithoutStateHomeDoesNotWarn(t *testing.T) {
	dir := memoryLaunchFixture(t)
	state := t.TempDir()
	id := identifier.MustNewSessionID()
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-test", Config: schema.ConfigSnapshot{DisableMemory: true}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	stop := errors.New("fixture resume reached")
	old := runRestoreSession
	t.Cleanup(func() { runRestoreSession = old })
	runRestoreSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, _ schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
		defer env.Cleanup()
		return nil, stop
	}
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	var stderr bytes.Buffer
	err := run(context.Background(), runConfig{workDir: dir, stateDir: state, model: "openai/gpt-test", resume: id, stdout: io.Discard, stderr: &stderr})
	if !errors.Is(err, stop) {
		t.Fatalf("run = %v, want the restore reached", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("warned about memory for an opted-out session: %s", stderr.String())
	}
}

// TestServeHubLaunchMemoryPreloadDefault drives the real hub spawn argv
// (launchconfig.ToArgs -> runServeWithDeps -> agent.NewSession) and verifies
// that interactive hub sessions advertise full URL tool schemas upfront,
// advertise full memory tool schemas upfront when memory is enabled (omitting
// them when memory is disabled), and non-interactive hub sessions keep both
// deferred behind tool_search.
func TestServeHubLaunchMemoryPreloadDefault(t *testing.T) {
	memoryTools := []string{"memory_read", "memory_write", "memory_edit", "memory_search", "memory_delete"}
	urlTools := []string{"urls_add", "urls_remove"}
	cases := []struct {
		name             string
		layer            launchconfig.Layer
		wantMemPreloaded bool
		wantMemDeferred  bool
		wantURLPreloaded bool
		wantURLDeferred  bool
	}{
		{
			name:             "interactive_default_memory",
			layer:            launchconfig.Layer{Model: "openai/gpt-test"},
			wantMemPreloaded: true,
			wantURLPreloaded: true,
		},
		{
			name:             "interactive_explicit_memory_on",
			layer:            launchconfig.Layer{Model: "openai/gpt-test", MemoryEnabled: new(true)},
			wantMemPreloaded: true,
			wantURLPreloaded: true,
		},
		{
			name:             "interactive_memory_disabled",
			layer:            launchconfig.Layer{Model: "openai/gpt-test", MemoryEnabled: new(false)},
			wantURLPreloaded: true,
		},
		{
			name:            "non_interactive_memory_enabled",
			layer:           launchconfig.Layer{Model: "openai/gpt-test", NonInteractive: new(true)},
			wantMemDeferred: true,
			wantURLDeferred: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := memoryLaunchFixture(t)
			installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
			stop := errors.New("session inspected")
			var defs []llm.ToolDefinition
			deps := defaultServeDeps()
			deps.newSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
				sess, err := agent.NewSession(client, profile, env, cfg)
				if err != nil {
					return nil, err
				}
				defs = sess.ToolDefinitions()
				sess.Close()
				return nil, stop
			}
			args := append(
				[]string{"--dir", dir, "--state-dir", t.TempDir(), "--run-dir", t.TempDir()},
				launchconfig.ToArgs(launchconfig.Resolved{Effective: tc.layer})...,
			)
			if err := runServeWithDeps(args, deps); !errors.Is(err, stop) {
				t.Fatalf("runServeWithDeps = %v, want %v", err, stop)
			}
			byName := make(map[string]llm.ToolDefinition, len(defs))
			for _, td := range defs {
				byName[td.Name] = td
			}
			for _, name := range memoryTools {
				td, ok := byName[name]
				switch {
				case tc.wantMemPreloaded:
					if !ok {
						t.Fatalf("ToolDefinitions missing preloaded %q", name)
					}
					props, _ := td.Parameters["properties"].(map[string]any)
					if _, hasScope := props["scope"]; !hasScope {
						t.Fatalf("preloaded %q missing scope property: %#v", name, td.Parameters)
					}
					req, _ := td.Parameters["required"].([]string)
					if !slices.Contains(req, "scope") || !slices.Contains(req, "intent") {
						t.Fatalf("preloaded %q required = %v, want scope and intent", name, req)
					}
				case tc.wantMemDeferred:
					if !ok {
						t.Fatalf("ToolDefinitions missing deferred %q", name)
					}
					props, _ := td.Parameters["properties"].(map[string]any)
					req, _ := td.Parameters["required"].([]string)
					_, hasScope := props["scope"]
					if len(props) == 0 || td.Description != "" || td.Parameters["additionalProperties"] != true || !hasScope || !slices.Contains(req, "scope") || !slices.Contains(req, "intent") {
						t.Fatalf("deferred %q did not get minimal projected schema: desc=%q params=%#v", name, td.Description, td.Parameters)
					}
				default:
					if ok {
						t.Fatalf("memory-disabled ToolDefinitions unexpectedly advertised %q", name)
					}
				}
			}
			for _, name := range urlTools {
				td, ok := byName[name]
				switch {
				case tc.wantURLPreloaded:
					if !ok {
						t.Fatalf("ToolDefinitions missing preloaded %q", name)
					}
					wantKey := "url"
					if name == "urls_remove" {
						wantKey = "id"
					}
					req, _ := td.Parameters["required"].([]string)
					if !slices.Contains(req, wantKey) || !slices.Contains(req, "intent") {
						t.Fatalf("preloaded %q required = %v, want %s and intent", name, req, wantKey)
					}
				case tc.wantURLDeferred:
					if !ok {
						t.Fatalf("ToolDefinitions missing deferred %q", name)
					}
					wantKey := "url"
					if name == "urls_remove" {
						wantKey = "id"
					}
					props, _ := td.Parameters["properties"].(map[string]any)
					req, _ := td.Parameters["required"].([]string)
					_, hasKey := props[wantKey]
					if len(props) == 0 || td.Description != "" || td.Parameters["additionalProperties"] != true || !hasKey || !slices.Contains(req, wantKey) || !slices.Contains(req, "intent") {
						t.Fatalf("deferred %q did not get minimal projected schema: desc=%q params=%#v", name, td.Description, td.Parameters)
					}
				}
			}
		})
	}
}
