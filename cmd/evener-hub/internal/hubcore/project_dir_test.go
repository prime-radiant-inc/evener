package hubcore

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func TestBuildTreeGroupsResumedSessionByProjectDirNotRuntimeDir(t *testing.T) {
	now := time.Now().UTC()
	root := t.TempDir()
	projectA := filepath.Join(root, "project-a")
	projectB := filepath.Join(root, "project-b")
	for _, dir := range []string{projectA, projectB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wantA, err := identifier.ResolveProject(projectA)
	if err != nil {
		t.Fatalf("ResolveProject(projectA): %v", err)
	}
	wantB, err := identifier.ResolveProject(projectB)
	if err != nil {
		t.Fatalf("ResolveProject(projectB): %v", err)
	}
	metas := []schema.SessionMeta{
		{
			ID:             "resumed-into-b",
			CreatedAt:      now,
			UpdatedAt:      now,
			OriginalPrompt: "resumed",
			ProjectDir:     projectA,
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: projectB},
		},
		{
			ID:             "ordinary-b",
			CreatedAt:      now,
			UpdatedAt:      now,
			OriginalPrompt: "ordinary",
			EnvInfo:        schema.EnvironmentInfo{WorkingDir: projectB},
		},
	}

	tree := buildTree(metas, nil)
	if len(tree.Projects) != 2 {
		t.Fatalf("projects = %d, want two (home A and runtime B): %+v", len(tree.Projects), projectNames(tree.Projects))
	}
	byKey := make(map[string]TreeProject, len(tree.Projects))
	for _, project := range tree.Projects {
		byKey[project.Key] = project
	}
	gotA, ok := byKey[wantA.ID]
	if !ok {
		t.Fatalf("project A (%q) missing from %+v", wantA.ID, projectNames(tree.Projects))
	}
	sessionsA := allSessions(gotA)
	if len(sessionsA) != 1 || sessionsA[0].ID != "resumed-into-b" {
		t.Errorf("project A sessions = %+v, want only the resumed session", sessionsA)
	}
	gotB, ok := byKey[wantB.ID]
	if !ok {
		t.Fatalf("project B (%q) missing from %+v", wantB.ID, projectNames(tree.Projects))
	}
	sessionsB := allSessions(gotB)
	if len(sessionsB) != 1 || sessionsB[0].ID != "ordinary-b" {
		t.Errorf("project B sessions = %+v, want only the ordinary session", sessionsB)
	}
}

func TestPastIndexRecentProjectDirsUsesRecordedProjectDir(t *testing.T) {
	root := t.TempDir()
	home := mkExistingDir(t, root, "home")
	runtimeDir := mkExistingDir(t, root, "runtime")
	idx := closeOnCleanup(t, NewPastIndex(""))
	now := time.Now().UTC()
	idx.SeedForTest([]schema.SessionMeta{
		{
			ID:         "02wMz5Txv1C3Hut0M8GCeB",
			UpdatedAt:  now,
			ProjectDir: home,
			EnvInfo:    schema.EnvironmentInfo{WorkingDir: runtimeDir},
		},
	})
	if got, want := idx.RecentProjectDirs(15), []string{home}; len(got) != 1 || got[0] != want[0] {
		t.Fatalf("RecentProjectDirs(15) = %v, want %v", got, want)
	}
}
