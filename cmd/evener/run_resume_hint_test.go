package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm/registry"
)

// TestRunResumeModelRefusalNamesSavedModel drives the CLI resume path through
// the real restore: an explicit model the instance's live roster does not list
// is refused, and the error carries the saved model an omitted --model reuses.
func TestRunResumeModelRefusalNamesSavedModel(t *testing.T) {
	dir := memoryLaunchFixture(t)
	state := t.TempDir()
	id := identifier.MustNewSessionID()
	saved := cmdutil.ModelRef{Provider: "openai", Model: "saved-model"}
	if err := schema.SaveSessionMeta(state, schema.SessionMeta{ID: id, ProfileID: saved.Provider, Model: saved.Model}); err != nil {
		t.Fatal(err)
	}

	installRunScriptedProvider(t, &scriptedProvider{
		name:    "openai",
		listing: []registry.Model{{ID: saved.Model}},
	})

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
