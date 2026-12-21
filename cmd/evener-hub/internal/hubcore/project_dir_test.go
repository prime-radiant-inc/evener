package hubcore

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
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

func TestBuildTreeUnindexedLiveEntryGroupsByProjectDirNotRuntimeDir(t *testing.T) {
	now := time.Now().UTC()
	root := t.TempDir()
	projectA := mkExistingDir(t, root, "project-a")
	projectB := mkExistingDir(t, root, "project-b")
	wantA, err := identifier.ResolveProject(projectA)
	if err != nil {
		t.Fatalf("ResolveProject(projectA): %v", err)
	}
	live := []LiveEntry{{
		Entry:      rendezvous.Entry{SessionID: "live-resumed", ThreadID: "live-resumed", WorkingDir: projectB, StartedAt: now},
		SessionID:  "live-resumed",
		ProjectDir: projectA,
		Status:     "idle",
	}}
	decisions := map[ArchiveKey]bool{
		{Kind: "project", ID: mustProjectID(t, projectB)}: true,
	}
	tree := BuildTreeAt(nil, live, decisions, now, ResolveProjectMap(nil, live))
	if len(tree.Projects) != 1 || tree.Projects[0].Key != wantA.ID {
		t.Fatalf("live project grouping = %+v, want only project home %q", projectNames(tree.Projects), wantA.ID)
	}
	sessions := allSessions(tree.Projects[0])
	if len(sessions) != 1 || sessions[0].ID != "live-resumed" {
		t.Fatalf("project home sessions = %+v, want unindexed live session", sessions)
	}
}

func mustProjectID(t *testing.T, dir string) string {
	t.Helper()
	project, err := identifier.ResolveProject(dir)
	if err != nil {
		t.Fatalf("ResolveProject(%s): %v", dir, err)
	}
	return project.ID
}

func TestBuildTreeReplacementLiveMetaCarriesHomeOrigin(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	root := t.TempDir()
	projectA := mkExistingDir(t, root, "project-a")
	projectB := mkExistingDir(t, root, "project-b")
	const origin = "git@github.com:owner/home-a.git"
	metas := []schema.SessionMeta{{
		ID:                  "retired-thread",
		CreatedAt:           now,
		UpdatedAt:           now,
		ProjectDir:          projectA,
		ProjectGitOriginURL: origin,
		EnvInfo:             schema.EnvironmentInfo{WorkingDir: projectB},
	}}
	live := []LiveEntry{{
		Entry: rendezvous.Entry{
			SourceID:     "local",
			SessionID:    "replacement-session",
			ThreadID:     "replacement-session",
			WorkspaceRef: "local:retired-thread",
			WorkingDir:   projectB,
		},
		SessionID: "replacement-session",
		Status:    "idle",
	}}
	effective, _ := treeMetasWithLive(metas, live, now, ResolveProjectMap(metas, live))
	var replacement *schema.SessionMeta
	for i := range effective {
		if effective[i].ID == "replacement-session" {
			replacement = &effective[i]
		}
	}
	if replacement == nil {
		t.Fatalf("replacement live session missing from effective metas: %+v", effective)
	}
	if replacement.ProjectDir != projectA {
		t.Errorf("replacement ProjectDir = %q, want %q", replacement.ProjectDir, projectA)
	}
	if replacement.ProjectGitOriginURL != origin {
		t.Errorf("replacement ProjectGitOriginURL = %q, want %q", replacement.ProjectGitOriginURL, origin)
	}
	if got := replacement.HomeGitOriginURL(); got != origin {
		t.Errorf("replacement HomeGitOriginURL() = %q, want %q", got, origin)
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

func TestPastSearchUsesProjectHomeForResumedSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		fts  bool
	}{
		{name: "memory"},
		{name: "fts", fts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			projectsRoot := filepath.Join(root, "projects")
			stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
			home := mkExistingDir(t, root, "homeonly")
			runtimeDir := mkExistingDir(t, root, "runtimeonly")
			id := hubtest.SessionID(t)
			writeMeta(t, stateDir, schema.SessionMeta{
				ID:             id,
				OriginalPrompt: "resumed search",
				UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
				ProjectDir:     home,
				EnvInfo:        schema.EnvironmentInfo{WorkingDir: runtimeDir},
			})
			var idx *PastIndex
			if tc.fts {
				idx = closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(projectsRoot, "*"), filepath.Join(root, "index.db")))
			} else {
				idx = closeOnCleanup(t, NewPastIndex(filepath.Join(projectsRoot, "*")))
			}
			if _, err := idx.RebuildContext(context.Background()); err != nil {
				t.Fatalf("Rebuild: %v", err)
			}
			if results := idx.Search("homeonly", 10, 0); !containsEntryID(results, id) {
				t.Fatalf("search for project home returned %+v, want %s", results, id)
			}
			if results := idx.Search("runtimeonly", 10, 0); containsEntryID(results, id) {
				t.Fatalf("search for runtime dir matched %s, want home-only match", id)
			}
		})
	}
}

func TestFTSRebuildsPreviousProjectHomeSchema(t *testing.T) {
	root := t.TempDir()
	projectsRoot := filepath.Join(root, "projects")
	stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
	home := mkExistingDir(t, root, "homeonly")
	runtimeDir := mkExistingDir(t, root, "runtimeonly")
	id := hubtest.SessionID(t)
	writeMeta(t, stateDir, schema.SessionMeta{
		ID:             id,
		OriginalPrompt: "resumed schema migration",
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
		ProjectDir:     home,
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: runtimeDir},
	})
	dbPath := filepath.Join(root, "index.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open old mirror: %v", err)
	}
	const oldDDL = `CREATE VIRTUAL TABLE past_sessions_fts USING fts5(
id,
name,
original_prompt,
working_dir,
state_dir UNINDEXED,
sort_rank UNINDEXED,
tokenize='trigram remove_diacritics 1'
)`
	if _, err := db.Exec(oldDDL); err != nil {
		_ = db.Close()
		t.Fatalf("create old mirror: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO past_sessions_fts(id, name, original_prompt, working_dir, state_dir, sort_rank) VALUES (?, '', '', '', '', 0)`, id); err != nil {
		_ = db.Close()
		t.Fatalf("seed old mirror: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close old mirror: %v", err)
	}
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(projectsRoot, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("Rebuild: %v", err)
	}
	if results := idx.Search("homeonly", 10, 0); !containsEntryID(results, id) {
		t.Fatalf("search after old schema rebuild returned %+v, want %s", results, id)
	}
}

func TestFTSDeltaRewritesWhenProjectDirChanges(t *testing.T) {
	root := t.TempDir()
	projectsRoot := filepath.Join(root, "projects")
	stateDir := hubtest.ProjectDir(t, projectsRoot, "alpha")
	homeA := mkExistingDir(t, root, "homebefore")
	homeC := mkExistingDir(t, root, "homeafter")
	runtimeDir := mkExistingDir(t, root, "runtimeonly")
	id := hubtest.SessionID(t)
	meta := schema.SessionMeta{
		ID:             id,
		OriginalPrompt: "delta home",
		UpdatedAt:      time.Unix(1_700_000_000, 0).UTC(),
		ProjectDir:     homeA,
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: runtimeDir},
	}
	writeMeta(t, stateDir, meta)
	dbPath := filepath.Join(root, "index.db")
	idx := closeOnCleanup(t, NewPastIndexWithDB(filepath.Join(projectsRoot, "*"), dbPath))
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("initial Rebuild: %v", err)
	}
	if results := idx.Search("homebefore", 10, 0); !containsEntryID(results, id) {
		t.Fatalf("initial search returned %+v, want %s", results, id)
	}
	meta.ProjectDir = homeC
	meta.UpdatedAt = meta.UpdatedAt.Add(time.Minute)
	writeMeta(t, stateDir, meta)
	if _, err := idx.RebuildContext(context.Background()); err != nil {
		t.Fatalf("delta Rebuild: %v", err)
	}
	if results := idx.Search("homeafter", 10, 0); !containsEntryID(results, id) {
		t.Fatalf("search after ProjectDir change returned %+v, want %s", results, id)
	}
	if results := idx.Search("homebefore", 10, 0); containsEntryID(results, id) {
		t.Fatalf("search still matched old ProjectDir after change")
	}
}

func TestBuildTreeRepositoryUsesProjectHomeOriginAfterResume(t *testing.T) {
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
	tree := BuildTreeAt([]schema.SessionMeta{{
		ID:                  "resumed-into-b",
		CreatedAt:           now,
		UpdatedAt:           now,
		ProjectDir:          projectA,
		ProjectGitOriginURL: "git@github.com:owner/repo-a.git",
		EnvInfo:             schema.EnvironmentInfo{WorkingDir: projectB, GitOriginURL: "git@github.com:owner/repo-b.git"},
	}}, nil, nil, now, map[string]identifier.Project{projectA: wantA})
	if len(tree.Projects) != 1 {
		t.Fatalf("projects = %d, want one", len(tree.Projects))
	}
	if got := tree.Projects[0].Repository; got != "github.com/owner/repo-a" {
		t.Fatalf("project repository = %q, want home repository", got)
	}
}
