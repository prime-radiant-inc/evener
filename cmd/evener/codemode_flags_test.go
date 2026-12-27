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
		oldRestore := runRestoreSession
		oldExe := codeWorkerExecutable
		t.Cleanup(func() {
			runEnsureUserConfigDirs = oldEnsure
			runResolvePlugins = oldResolve
			runNewSession = oldNew
			runRestoreSession = oldRestore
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
			codeModeExplicit:      explicitBoolFlag(fs, "code-mode", *flags.codeMode),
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
			t.Fatalf("run SessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, code_mode_only, openai/gpt-mini)", got.CodeMode, got.ToolMode, got.CodeLLMModel)
		}
		if len(got.CodeWorkerCommand) != 2 || got.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || got.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("run CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", got.CodeWorkerCommand)
		}

		// Invalid --tool-mode is rejected before session construction.
		if badErr := run(context.Background(), runConfig{
			prompt:                "hello",
			model:                 "openai/gpt-test",
			workDir:               t.TempDir(),
			stateDir:              t.TempDir(),
			toolMode:              "bogus_mode",
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		}); badErr == nil || errors.Is(badErr, stopCreate) {
			t.Fatalf("expected invalid --tool-mode error, got %v", badErr)
		}

		// Resume with explicit --code-mode propagates RestoreSessionConfig.CodeMode=&true
		// and --tool-mode propagates RestoreSessionConfig.ToolMode.
		fsResume, flagsResume := newRunFlagSet(&bytes.Buffer{})
		if err := fsResume.Parse([]string{
			"--code-mode",
			"--tool-mode", "hybrid",
			"--code-llm-model", "anthropic/claude-haiku",
			"hello",
		}); err != nil {
			t.Fatalf("parse resume flags: %v", err)
		}
		stateDir := t.TempDir()
		const sessionID = "02wMz5Txv1C3Hut0M8GCeD"
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "openai",
			Model:     "gpt-test",
			Config:    schema.ConfigSnapshot{CodeMode: false},
			CreatedAt: time.Unix(1, 0).UTC(),
			UpdatedAt: time.Unix(2, 0).UTC(),
		}); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}
		var gotRestore agent.RestoreSessionConfig
		runRestoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
			gotRestore = restoreCfg
			return nil, stopCreate
		}
		err = run(context.Background(), runConfig{
			prompt:                "hello",
			resume:                sessionID,
			workDir:               t.TempDir(),
			stateDir:              stateDir,
			codeMode:              *flagsResume.codeMode,
			codeModeExplicit:      explicitBoolFlag(fsResume, "code-mode", *flagsResume.codeMode),
			toolMode:              *flagsResume.toolMode,
			codeLLMModel:          *flagsResume.codeLLMModel,
			noDefaultMarketplaces: true,
			stdout:                &bytes.Buffer{},
			stderr:                &bytes.Buffer{},
		})
		if !errors.Is(err, stopCreate) {
			t.Fatalf("run resume error = %v, want %v", err, stopCreate)
		}
		if gotRestore.CodeMode == nil || !*gotRestore.CodeMode || gotRestore.ToolMode != agent.ToolModeHybrid || gotRestore.CodeLLMModel != "anthropic/claude-haiku" {
			t.Fatalf("run resume RestoreSessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (&true, hybrid, anthropic/claude-haiku)", gotRestore.CodeMode, gotRestore.ToolMode, gotRestore.CodeLLMModel)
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
			"--tool-mode", "code_mode_only",
			"--code-llm-model", "anthropic/claude-haiku",
		}
		if err := runServeWithDeps(args, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve error = %v, want %v", err, errStop)
		}
		if !got.CodeMode || got.ToolMode != agent.ToolModeCodeModeOnly || got.CodeLLMModel != "anthropic/claude-haiku" {
			t.Fatalf("serve SessionConfig = (CodeMode=%v, ToolMode=%q, CodeLLMModel=%q), want (true, code_mode_only, anthropic/claude-haiku)", got.CodeMode, got.ToolMode, got.CodeLLMModel)
		}
		if len(got.CodeWorkerCommand) != 2 || got.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || got.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("serve CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", got.CodeWorkerCommand)
		}

		// Resume without --code-mode leaves RestoreSessionConfig.CodeMode nil
		// (preserving saved metadata) and still passes CodeWorkerCommand.
		stateDir := t.TempDir()
		const sessionID = "02wMz5Txv1C3Hut0M8GCeC"
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "openai",
			Model:     "gpt-test",
			Config:    schema.ConfigSnapshot{CodeMode: true},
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
		if gotRestore.CodeMode != nil {
			t.Fatalf("serve resume without --code-mode set CodeMode=%v, want nil", *gotRestore.CodeMode)
		}
		if len(gotRestore.CodeWorkerCommand) != 2 || gotRestore.CodeWorkerCommand[0] != "/opt/evener/bin/evener" || gotRestore.CodeWorkerCommand[1] != "_code-worker" {
			t.Fatalf("serve RestoreSessionConfig.CodeWorkerCommand = %v, want [/opt/evener/bin/evener _code-worker]", gotRestore.CodeWorkerCommand)
		}

		// Resume WITH explicit --code-mode passes CodeMode=&true.
		gotRestore = agent.RestoreSessionConfig{}
		if err := runServeWithDeps([]string{
			"--resume", sessionID,
			"--code-mode",
			"--dir", filepath.Clean(stateDir),
			"--state-dir", stateDir,
			"--run-dir", t.TempDir(),
		}, deps); !errors.Is(err, errStop) {
			t.Fatalf("serve resume --code-mode error = %v, want %v", err, errStop)
		}
		if gotRestore.CodeMode == nil || !*gotRestore.CodeMode {
			t.Fatalf("serve resume --code-mode CodeMode = %v, want &true", gotRestore.CodeMode)
		}
	})
}
