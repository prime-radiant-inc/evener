package agent

import (
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
)

// TestRestoreExplicitDirKeepsProjectDirAcrossAutosave drives the real restore
// constructor and autosave path: --dir moves the runtime working directory,
// while the session's project/home directory stays the one it was saved with.
func TestRestoreExplicitDirKeepsProjectDirAcrossAutosave(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	projectA := scriptedCanonicalDir(t, t.TempDir())
	projectB := scriptedCanonicalDir(t, t.TempDir())
	id := "01RESTOREPROJECTDIR000001"
	meta := schema.SessionMeta{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: projectA},
	}
	cfg := r.restoreConfig()
	cfg.ExplicitWorkingDir = true

	sess, err := r.restoreSessionOn(execenv.NewLocalExecutionEnvironment(projectB), meta, cfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	if got := sess.currentEnv().WorkingDirectory(); got != projectB {
		t.Fatalf("currentEnv WorkingDirectory = %q, want explicit --dir %q", got, projectB)
	}
	got := sess.Meta()
	if got.ProjectDir != projectA || got.HomeDir() != projectA {
		t.Fatalf("Meta project dir = %q (HomeDir %q), want recorded project %q", got.ProjectDir, got.HomeDir(), projectA)
	}
	if got.EnvInfo.WorkingDir != projectB {
		t.Fatalf("Meta EnvInfo.WorkingDir = %q, want runtime dir %q", got.EnvInfo.WorkingDir, projectB)
	}

	if err := sess.autoSaveMeta(); err != nil {
		t.Fatalf("autoSaveMeta: %v", err)
	}
	persisted, err := schema.LoadSessionMeta(r.stateDir, id)
	if err != nil {
		t.Fatalf("load autosaved meta: %v", err)
	}
	if persisted.ProjectDir != projectA || persisted.HomeDir() != projectA {
		t.Fatalf("persisted project dir = %q (HomeDir %q), want %q", persisted.ProjectDir, persisted.HomeDir(), projectA)
	}
	if persisted.EnvInfo.WorkingDir != projectB {
		t.Fatalf("persisted EnvInfo.WorkingDir = %q, want %q", persisted.EnvInfo.WorkingDir, projectB)
	}
}
