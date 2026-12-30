package hubcore

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

func TestBuildProjectTreeAt_LazyLookupRollsUpCrossDirectorySubagent(t *testing.T) {
	now := time.Date(2026, 7, 14, 12, 0, 0, 0, time.UTC)
	root := t.TempDir()
	projectDir := filepath.Join(root, "projects", "evener")
	isolationDir := filepath.Join(root, "worktrees", "isolated-child")
	for _, dir := range []string{projectDir, isolationDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	proj, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{
		{ID: "parent", UpdatedAt: now, EnvInfo: schema.EnvironmentInfo{WorkingDir: projectDir}},
		{ID: "isolated-child", ParentSessionID: "parent", IsSubagent: true, UpdatedAt: now,
			EnvInfo: schema.EnvironmentInfo{WorkingDir: isolationDir}},
	}
	live := []LiveEntry{
		{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle, RunningSubagentIDs: []string{"isolated-child"}},
		{PID: 2, SessionID: "isolated-child", Status: appwire.ThreadStatusActive},
	}
	project, ok := BuildProjectTreeAt(metas, live, nil, now, proj.ID)
	if !ok || len(project.Current) != 1 || len(project.Current[0].Children) != 0 {
		t.Fatalf("lazy project = %#v, found=%v; want the parent alone", project, ok)
	}
	if project.RollupState != "active" || project.RollupLive != 1 {
		t.Fatalf("lazy project rollup = %q live=%d, want the cross-directory child to keep it working", project.RollupState, project.RollupLive)
	}
}
