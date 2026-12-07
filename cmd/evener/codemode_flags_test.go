package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
)

func TestCLI_CodeModeFlagsReachSessionConfig(t *testing.T) {
	t.Run("run_flags_and_default_worker_command", func(t *testing.T) {
		installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
		oldEnsure := runEnsureUserConfigDirs
		oldResolve := runResolvePlugins
		oldNew := runNewSession
		oldExe := codeWorkerExecutable
		t.Cleanup(func() {
			runEnsureUserConfigDirs = oldEnsure
			runResolvePlugins = oldResolve
			runNewSession = oldNew
			codeWorkerExecutable = oldExe
		})
		runEnsureUserConfigDirs = func() error { return nil }
		runResolvePlugins = func(context.Context, []string, *[]string) (plugins.LaunchPluginResolution, error) {
			return plugins.LaunchPluginResolution{}, nil
		}
		codeWorkerExecutable = func() (string, error) { return "/opt/evener/bin/evener", nil }

		stopCreate := errors.New("stop-after-capture")
		var got agent.SessionConfig
		runNewSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
			got = cfg
			return nil, stopCreate
		}

		// --tool-mode=code_mode_only automatically enables CodeMode and defaults CodeWorkerCommand.
		fs, flags := newRunFlagSet(&bytes.Buffer{})
		if err := fs.Parse([]string{
			"--model", "openai/gpt-test",
			"--tool-mode", "code_mode_only",
			"--code-llm-model", "openai/gpt-mini",
			"hello",
		}); err != nil {
			t.Fatalf("parse run flags: %v", err)
		}
		err := run(context.Background(), runConfig{
			prompt:                "hello",
			model:                 *flags.model,
			workDir:               t.TempDir(),
			stateDir:              t.TempDir(),
			codeMode:              *flags.codeMode,
			toolMode:              *flags.toolMode,
			codeLLMModel:          *flags.codeLLMModel,
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		})
		if !errors.Is(err, stopCreate) {
			t.Fatalf("run error = %v, want %v", err, stopCreate)
		}
		if !got.CodeMode || got.ToolMode != agent.ToolModeCodeModeOnly || got.CodeLLMModel != "openai/gpt-mini" {
			t.Fatalf("run SessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, code_mode_only, openai/gpt-mini)",
				got.CodeMode, got.ToolMode, got.CodeLLMModel)
		}
		if len(got.CodeWorkerCommand) != 2 || got.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || got.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("run CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", got.CodeWorkerCommand)
		}

		// Invalid --tool-mode is rejected before session construction.
		got = agent.SessionConfig{}
		err = run(context.Background(), runConfig{
			prompt:                "hello",
			model:                 "openai/gpt-test",
			workDir:               t.TempDir(),
			stateDir:              t.TempDir(),
			toolMode:              "invalid_mode",
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		})
		if err == nil || errors.Is(err, stopCreate) {
			t.Fatalf("invalid --tool-mode error = %v, want validation error before NewSession", err)
		}
	})

	t.Run("serve_flags_and_resume_worker_command", func(t *testing.T) {
		installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
		oldExe := codeWorkerExecutable
		t.Cleanup(func() { codeWorkerExecutable = oldExe })
		codeWorkerExecutable = func() (string, error) { return "/opt/evener/bin/evener", nil }

		errStop := errors.New("stop-serve")
		deps := defaultServeDeps()
		deps.ensureConfigDirs = func() error { return nil }
		deps.seedMarketplaces = func(context.Context) error { return nil }
		var got agent.SessionConfig
		deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
			got = cfg
			return nil, errStop
		}

		args := []string{
			"--model", "openai/gpt-test",
			"--dir", t.TempDir(),
			"--state-dir", t.TempDir(),
			"--run-dir", t.TempDir(),
			"--code-mode",
			"--tool-mode", "hybrid",
			"--code-llm-model", "anthropic/claude-haiku",
		}
		if err := runServeWithDeps(args, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve error = %v, want %v", err, errStop)
		}
		if !got.CodeMode || got.ToolMode != agent.ToolModeHybrid || got.CodeLLMModel != "anthropic/claude-haiku" {
			t.Fatalf("serve SessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, hybrid, anthropic/claude-haiku)",
				got.CodeMode, got.ToolMode, got.CodeLLMModel)
		}
		if len(got.CodeWorkerCommand) != 2 || got.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || got.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("serve CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", got.CodeWorkerCommand)
		}

		// Resume passes CodeWorkerCommand on RestoreSessionConfig.
		stateDir := t.TempDir()
		const sessionID = "02wMz5Txv1C3Hut0M8GCeC"
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "openai",
			Model:     "gpt-test",
			Config:    schema.ConfigSnapshot{CodeMode: true, ToolMode: agent.ToolModeCodeModeOnly},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		var gotRestore agent.RestoreSessionConfig
		deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
			gotRestore = restoreCfg
			return nil, errStop
		}
		if err := runServeWithDeps([]string{
			"--resume", sessionID,
			"--dir", filepath.Clean(stateDir),
			"--state-dir", stateDir,
			"--run-dir", t.TempDir(),
		}, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve resume error = %v, want %v", err, errStop)
		}
		if len(gotRestore.CodeWorkerCommand) != 2 || gotRestore.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || gotRestore.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("serve RestoreSessionConfig.CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", gotRestore.CodeWorkerCommand)
		}
	})
}
