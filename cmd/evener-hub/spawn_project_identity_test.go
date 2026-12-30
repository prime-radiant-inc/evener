package hub

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/launchconfig"
)

func TestResolveStateDirForProjectUsesCarriedProjectWithoutResolvingWorkingDir(t *testing.T) {
	stateHome := t.TempDir()
	project := identifier.Project{ID: "carried-project", CanonicalPath: filepath.Join(stateHome, "canonical")}
	workingDir := filepath.Join(stateHome, "does-not-exist")

	got, err := resolveStateDirForProject(project, workingDir, map[string]string{
		"XDG_STATE_HOME": stateHome,
	})
	if err != nil {
		t.Fatalf("resolve carried project: %v", err)
	}
	want := filepath.Join(stateHome, "evener", "projects", project.ID)
	if got != want {
		t.Fatalf("state dir = %q, want %q", got, want)
	}
}

func TestResolveStateDirForProjectPreservesExplicitOverride(t *testing.T) {
	override := filepath.Join(t.TempDir(), "state")
	project := identifier.Project{ID: "carried-project", CanonicalPath: filepath.Join(t.TempDir(), "canonical")}
	got, err := resolveStateDirForProject(project, filepath.Join(t.TempDir(), "missing"), map[string]string{
		"EVENER_STATE_DIR": override,
		"XDG_STATE_HOME":   filepath.Join(t.TempDir(), "unused"),
	})
	if err != nil || got != override {
		t.Fatalf("state dir = %q, err=%v, want explicit override %q", got, err, override)
	}
}

// TestSpawnAndResumeRequestsCarryCanonicalProjectSeparatelyFromWorkingDir
// protects the hub boundary. A linked worktree remains the daemon's active
// working directory, while project identity carries the canonical checkout.
func TestSpawnAndResumeRequestsCarryCanonicalProjectSeparatelyFromWorkingDir(t *testing.T) {
	canonical := t.TempDir()
	active := filepath.Join(t.TempDir(), "linked-worktree")
	project := identifier.Project{ID: "canonical-project", CanonicalPath: canonical}
	resolved := launchconfig.Resolved{Project: project}

	spawn := hubcore.SpawnRequest{Project: project, Resolved: resolved, WorkingDir: active}
	resume := hubcore.ResumeRequest{Project: project, Resolved: resolved, WorkingDir: active}

	for name, got := range map[string]identifier.Project{"spawn": spawn.Project, "resume": resume.Project} {
		if got.CanonicalPath != canonical {
			t.Errorf("%s canonical project = %q, want %q", name, got.CanonicalPath, canonical)
		}
	}
	if spawn.WorkingDir != active || resume.WorkingDir != active {
		t.Fatalf("active working directory was replaced: spawn=%q resume=%q want=%q", spawn.WorkingDir, resume.WorkingDir, active)
	}
}
