package main

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
)

func TestServeResumeHandsTheSessionTheMessageItWasStartedFor(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	t.Setenv(envvars.EVENERResumedForMutation.Name, "cm-woke")
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeC"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-test",
		CreatedAt: time.Unix(1, 0).UTC(),
		UpdatedAt: time.Unix(2, 0).UTC(),
	}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	stop := errors.New("the restore ends here")
	var got string
	deps := defaultServeDeps()
	deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, _ schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		defer env.Cleanup()
		got = cfg.ResumedForMutation
		return nil, stop
	}
	if err := runServeWithDeps([]string{
		"--resume", sessionID,
		"--dir", filepath.Clean(stateDir),
		"--state-dir", stateDir,
		"--run-dir", t.TempDir(),
	}, deps); !errors.Is(err, stop) {
		t.Fatalf("serve = %v, want %v", err, stop)
	}
	if got != "cm-woke" {
		t.Fatalf("the session was restored for %q, want the message the hub named", got)
	}
}
