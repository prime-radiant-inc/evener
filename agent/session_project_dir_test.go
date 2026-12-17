package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func TestRestoreExplicitDirKeepsProjectDirAcrossAutosave(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t)
	projectA := scriptedCanonicalDir(t, t.TempDir())
	projectB := scriptedCanonicalDir(t, t.TempDir())
	id := "01RESTOREPROJECTDIR000001"
	meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2", EnvInfo: schema.EnvironmentInfo{WorkingDir: projectA}}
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
	if got.ProjectDir != projectA || got.HomeDir() != projectA || got.EnvInfo.WorkingDir != projectB {
		t.Fatalf("Meta project=%q home=%q dir=%q, want %q/%q/%q", got.ProjectDir, got.HomeDir(), got.EnvInfo.WorkingDir, projectA, projectA, projectB)
	}
	if err := sess.autoSaveMeta(); err != nil {
		t.Fatalf("autoSaveMeta: %v", err)
	}
	persisted, err := schema.LoadSessionMeta(r.stateDir, id)
	if err != nil {
		t.Fatalf("load autosaved meta: %v", err)
	}
	if persisted.ProjectDir != projectA || persisted.HomeDir() != projectA || persisted.EnvInfo.WorkingDir != projectB {
		t.Fatalf("persisted project=%q home=%q dir=%q, want %q/%q/%q", persisted.ProjectDir, persisted.HomeDir(), persisted.EnvInfo.WorkingDir, projectA, projectA, projectB)
	}
}

func TestProjectName_LabelsRecordedHomeNotRuntimeOrigin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	home, runtime := filepath.Join(root, "recorded-home"), filepath.Join(root, "runtime-repo")
	for _, dir := range []string{home, runtime} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	meta := schema.SessionMeta{ProjectDir: home, EnvInfo: schema.EnvironmentInfo{WorkingDir: runtime, GitOriginURL: "git@github.com:owner/runtime-repo.git"}}
	if got := projectName(meta); got != "recorded-home" {
		t.Fatalf("projectName = %q, want the recorded home label", got)
	}
}

func TestProjectName_KeepsRuntimeOriginForSameRepoWorktree(t *testing.T) {
	t.Parallel()
	home, linked := gittest.NewLinkedWorktree(t)
	meta := schema.SessionMeta{
		ProjectDir: home, WorktreePath: linked, WorktreeRestoreRoot: home,
		EnvInfo: schema.EnvironmentInfo{WorkingDir: linked, GitOriginURL: "git@github.com:owner/origin-label.git"},
	}
	if got := projectName(meta); got != "origin-label" {
		t.Fatalf("projectName = %q, want the same-repo origin label", got)
	}
}

func TestRestoreLegacyProjectDirRepairsOriginalHomeFromHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		sameProject bool
		fork        bool
		headerDir   func(projectA, projectB string) string
		wantHome    func(projectA, projectB string) string
	}{
		{name: "header supplies original home", headerDir: func(a, _ string) string { return a }, wantHome: func(a, _ string) string { return a }},
		{name: "header outside bucket keeps saved fallback", headerDir: func(_, b string) string { return b }, wantHome: func(_, b string) string { return b }},
		{name: "same-project subdirectory repairs saved override", sameProject: true, headerDir: func(a, _ string) string { return a }, wantHome: func(a, _ string) string { return a }},
		{name: "fork keeps saved inherited directory", sameProject: true, fork: true, headerDir: func(a, _ string) string { return a }, wantHome: func(_, b string) string { return b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newScriptedLaneRepo(t)
			var projectA, projectB string
			if tc.sameProject {
				main, _ := gittest.NewLinkedWorktree(t)
				projectA = filepath.Join(main, "original")
				projectB = filepath.Join(main, "override")
				for _, dir := range []string{projectA, projectB} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatalf("create subdirectory %q: %v", dir, err)
					}
				}
				projectA, projectB = scriptedCanonicalDir(t, projectA), scriptedCanonicalDir(t, projectB)
			} else {
				projectA = scriptedCanonicalDir(t, t.TempDir())
				projectB = scriptedCanonicalDir(t, t.TempDir())
			}
			projectAInfo, err := identifier.ResolveProject(projectA)
			if err != nil {
				t.Fatalf("resolve project A: %v", err)
			}
			projectBInfo, err := identifier.ResolveProject(projectB)
			if err != nil {
				t.Fatalf("resolve project B: %v", err)
			}
			if !tc.sameProject && projectAInfo.ID == projectBInfo.ID {
				t.Fatalf("fixture projects share ID %q", projectAInfo.ID)
			}
			id := "01RESTORELEGACYHOME000001"
			bucket := filepath.Join(t.TempDir(), "projects", projectAInfo.ID)
			if err := os.MkdirAll(filepath.Dir(schema.SessionTranscriptPath(bucket, id)), 0o755); err != nil {
				t.Fatalf("create bucket sessions dir: %v", err)
			}
			writer, err := transcript.NewWriter(schema.SessionTranscriptPath(bucket, id), transcript.Header{
				SessionID: id, ProfileID: "openai", Model: "gpt-5.2", WorkingDir: tc.headerDir(projectA, projectB),
			})
			if err != nil {
				t.Fatalf("write transcript header: %v", err)
			}
			if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User("legacy")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				t.Fatalf("record legacy turn: %v", err)
			}
			if err := writer.Close(); err != nil {
				t.Fatalf("close transcript: %v", err)
			}
			meta := schema.SessionMeta{
				ID: id, ProfileID: "openai", Model: "gpt-5.2",
				EnvInfo: schema.EnvironmentInfo{WorkingDir: projectB},
			}
			if tc.fork {
				meta.ParentSessionID = "01RESTORELEGACYPARENT001"
			}
			cfg := r.restoreConfig()
			cfg.StateDir = bucket
			cfg.ExplicitWorkingDir = true
			sess, err := r.restoreSessionOn(execenv.NewLocalExecutionEnvironment(projectA), meta, cfg)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			t.Cleanup(func() { sess.Close() })
			wantHome := tc.wantHome(projectA, projectB)
			got := sess.Meta()
			if got.ProjectDir != wantHome || got.HomeDir() != wantHome {
				t.Fatalf("restored project=%q home=%q, want %q", got.ProjectDir, got.HomeDir(), wantHome)
			}
			if err := sess.autoSaveMeta(); err != nil {
				t.Fatalf("autoSaveMeta: %v", err)
			}
			persisted, err := schema.LoadSessionMeta(bucket, id)
			if err != nil {
				t.Fatalf("load autosaved meta: %v", err)
			}
			if persisted.ProjectDir != wantHome || persisted.HomeDir() != wantHome {
				t.Fatalf("persisted project=%q home=%q, want %q", persisted.ProjectDir, persisted.HomeDir(), wantHome)
			}
		})
	}
}
