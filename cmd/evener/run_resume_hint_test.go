package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// TestRunResumeModelRefusalNamesSavedModel drives the CLI resume path: a
// refusal raised while the session restores carries the saved model an omitted
// --model reuses, so the hint depends on the saved metadata reaching it.
func TestRunResumeModelRefusalNamesSavedModel(t *testing.T) {
	dir := memoryLaunchFixture(t)
	state := t.TempDir()
	id := identifier.MustNewSessionID()
	saved := cmdutil.ModelRef{Provider: "openai", Model: "saved-model"}
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id, ProfileID: saved.Provider, Model: saved.Model}); err != nil {
		t.Fatal(err)
	}

	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	stop := &llm.ModelNotAvailableError{
		Instance: "openai", Model: "other-model",
	}
	old := runRestoreSession
	runRestoreSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, _ schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
		defer env.Cleanup()
		return nil, stop
	}
	t.Cleanup(func() { runRestoreSession = old })

	var got error
	deps := defaultMainDeps()
	deps.args = []string{"--dir", dir, "--state-dir", state, "--resume", id, "--model", "openai/other-model"}
	deps.stdin = strings.NewReader("")
	deps.stdout, deps.stderr = io.Discard, io.Discard
	deps.stdinMode = func() (os.FileMode, error) { return os.ModeCharDevice, nil }
	deps.exit = func(int) {}
	deps.run = func(ctx context.Context, cfg runConfig) error {
		got = run(ctx, cfg)
		return got
	}
	mainWithDeps(deps)

	var hinted *resumeModelHintError
	if !errors.As(got, &hinted) {
		t.Fatalf("resume refusal = %v, want the saved-model hint", got)
	}
	if hinted.saved != saved {
		t.Fatalf("hinted saved model = %+v, want %+v", hinted.saved, saved)
	}
}
