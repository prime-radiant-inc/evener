package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/llm"
)

func TestFreshSessionRecordsProjectDir(t *testing.T) {
	t.Parallel()
	projectA := t.TempDir()
	stateDir := t.TempDir()
	sess := newSession(t, withDir(projectA), withStateDir(stateDir))

	if got := sess.Meta().ProjectDir; got != projectA {
		t.Errorf("fresh ProjectDir = %q, want launch directory %q", got, projectA)
	}
	if got := sess.Meta().HomeDir(); got != projectA {
		t.Errorf("fresh HomeDir = %q, want launch directory %q", got, projectA)
	}

	sess.maybeAutoSave()
	saved, err := schema.LoadSessionMeta(stateDir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got := saved.ProjectDir; got != projectA {
		t.Errorf("autosaved ProjectDir = %q, want %q", got, projectA)
	}
	if got := saved.HomeDir(); got != projectA {
		t.Errorf("autosaved HomeDir = %q, want %q", got, projectA)
	}
}

func TestSessionStartCarriesProjectDir(t *testing.T) {
	t.Parallel()
	projectHome := t.TempDir()
	runtimeDir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.ProjectDir = projectHome
	sess := newSession(t, withDir(runtimeDir), withStateDir(t.TempDir()), withConfig(cfg))
	start := queuedSessionStart(t, sess)
	if start.ProjectDir != projectHome {
		t.Errorf("SessionStart ProjectDir = %q, want project home %q", start.ProjectDir, projectHome)
	}
	if start.WorkingDir != runtimeDir {
		t.Errorf("SessionStart WorkingDir = %q, want runtime dir %q", start.WorkingDir, runtimeDir)
	}
}

func TestFreshSessionKeepsProvidedProjectDir(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	runtimeDir := t.TempDir()
	stateDir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.ProjectDir = home
	sess := newSession(t, withDir(runtimeDir), withStateDir(stateDir), withConfig(cfg))

	if got := sess.Meta().ProjectDir; got != home {
		t.Errorf("fresh ProjectDir = %q, want provided home %q", got, home)
	}
	if got := sess.Meta().HomeDir(); got != home {
		t.Errorf("fresh HomeDir = %q, want provided home %q", got, home)
	}
	if got := sess.Meta().EnvInfo.WorkingDir; got != runtimeDir {
		t.Errorf("fresh runtime working dir = %q, want %q", got, runtimeDir)
	}
}

// TestRestoreWithDirKeepsOriginalProjectHome pins issue #8312: resuming a
// session with an explicit runtime working directory must keep the session's
// original project home in its meta across autosave, while tools run in the
// chosen directory and the session's state stays in its original bucket.
func TestRestoreWithDirKeepsOriginalProjectHome(t *testing.T) {
	t.Parallel()
	projectA := t.TempDir()
	projectB := t.TempDir()
	stateDirA := t.TempDir()
	stateDirB := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	seed := schema.SessionMeta{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: projectA},
	}
	if err := schema.SaveSessionMeta(stateDirA, seed); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	client := llm.NewClient()
	sess, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(projectB), seed,
		RestoreSessionConfig{
			StateDir: stateDirA,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if got := sess.StateDir(); got != stateDirA {
		t.Errorf("restored state dir = %q, want %q", got, stateDirA)
	}
	if got := sess.Meta().EnvInfo.WorkingDir; got != projectB {
		t.Errorf("runtime working dir = %q, want --dir %q", got, projectB)
	}
	if got := sess.Meta().HomeDir(); got != projectA {
		t.Errorf("restored HomeDir = %q, want original project home %q", got, projectA)
	}

	sess.maybeAutoSave()
	saved, err := schema.LoadSessionMeta(stateDirA, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got := saved.EnvInfo.WorkingDir; got != projectB {
		t.Errorf("autosaved runtime working dir = %q, want %q", got, projectB)
	}
	if got := saved.HomeDir(); got != projectA {
		t.Errorf("autosaved HomeDir = %q, want original project home %q", got, projectA)
	}
	if got := saved.ProjectDir; got != projectA {
		t.Errorf("autosaved ProjectDir = %q, want original project home %q", got, projectA)
	}
	if _, err := os.Stat(schema.SessionMetaPath(stateDirA, id)); err != nil {
		t.Errorf("session meta missing from its original bucket: %v", err)
	}
	if _, err := os.Stat(schema.SessionMetaPath(stateDirB, id)); !os.IsNotExist(err) {
		t.Errorf("session meta unexpectedly present in the --dir bucket: %v", err)
	}
}

// TestRestoreWithDirPreservesRecordedProjectDir pins that a meta already
// carrying ProjectDir keeps it when a later resume chooses yet another --dir.
func TestRestoreWithDirPreservesRecordedProjectDir(t *testing.T) {
	t.Parallel()
	projectA := t.TempDir()
	runtimeDir := t.TempDir()
	stateDir := t.TempDir()
	const id = "02wMz5Txv2enqVTitaig6F"
	seed := schema.SessionMeta{
		ID:         id,
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		Config:     (SessionConfig{}).toSnapshot(),
		ProjectDir: projectA,
		EnvInfo:    schema.EnvironmentInfo{WorkingDir: projectA},
	}
	if err := schema.SaveSessionMeta(stateDir, seed); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}

	client := llm.NewClient()
	sess, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(runtimeDir), seed,
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if got := sess.Meta().HomeDir(); got != projectA {
		t.Errorf("restored HomeDir = %q, want recorded project dir %q", got, projectA)
	}
	sess.maybeAutoSave()
	saved, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if got := saved.ProjectDir; got != projectA {
		t.Errorf("autosaved ProjectDir = %q, want %q", got, projectA)
	}
	if got := saved.HomeDir(); got != projectA {
		t.Errorf("autosaved HomeDir = %q, want %q", got, projectA)
	}
	if got := saved.EnvInfo.WorkingDir; got != runtimeDir {
		t.Errorf("autosaved runtime working dir = %q, want %q", got, runtimeDir)
	}
}

func TestClearReplacementLaneAdoptionKeepsExplicitProjectHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	lanePath := t.TempDir()
	laneRoot := t.TempDir()
	stateDir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.ProjectDir = home
	cfg.ProjectGitOriginURL = "git@github.com:owner/home.git"
	cfg.AdoptWorktreeLane = &WorktreeLane{Path: lanePath, Managed: true, RestoreRoot: laneRoot}
	sess := newSession(t, withDir(lanePath), withStateDir(stateDir), withConfig(cfg))

	if got := sess.Meta().ProjectDir; got != home {
		t.Errorf("clear replacement ProjectDir = %q, want preserved home %q", got, home)
	}
	if lane := sess.WorktreeLane(); lane.Path == "" {
		t.Errorf("clear replacement lost its worktree lane")
	}
	if got := sess.Meta().ProjectGitOriginURL; got != cfg.ProjectGitOriginURL {
		t.Errorf("clear replacement ProjectGitOriginURL = %q, want %q", got, cfg.ProjectGitOriginURL)
	}
}

func TestClearReplacementLaneAdoptionUsesRestoreRootWhenProjectDirIsLane(t *testing.T) {
	t.Parallel()
	lanePath := t.TempDir()
	restoreRoot := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.ProjectDir = lanePath
	cfg.AdoptWorktreeLane = &WorktreeLane{Path: lanePath, Managed: true, RestoreRoot: restoreRoot}
	sess := newSession(t, withDir(lanePath), withStateDir(t.TempDir()), withConfig(cfg))

	if got := sess.Meta().ProjectDir; got != restoreRoot {
		t.Errorf("clear replacement ProjectDir = %q, want restore root %q", got, restoreRoot)
	}
}

func TestFreshLaneLaunchRecordsCanonicalProjectHome(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	lanePath := sr.addManagedLane(t, "lane")
	launched := sr.launchInside(t, lanePath)

	meta := launched.s.Meta()
	if meta.WorktreePath != lanePath {
		t.Fatalf("fresh lane WorktreePath = %q, want %q", meta.WorktreePath, lanePath)
	}
	if meta.ProjectDir != sr.mainRoot {
		t.Errorf("fresh lane ProjectDir = %q, want canonical project home %q", meta.ProjectDir, sr.mainRoot)
	}
	if got := meta.HomeDir(); got != sr.mainRoot {
		t.Errorf("fresh lane HomeDir = %q, want canonical project home %q", got, sr.mainRoot)
	}
}

func TestResumedLaneSessionNormalizesProjectHome(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	lanePath := sr.addManagedLane(t, "lane")
	meta := schema.SessionMeta{
		ID:              "01RESUMELANEHOME000001",
		WorktreePath:    lanePath,
		WorktreeManaged: true,
		EnvInfo:         schema.EnvironmentInfo{WorkingDir: lanePath},
	}
	sess := sr.restoreSession(t, meta, sr.mainRoot)

	if got := sess.Meta().ProjectDir; got != sr.mainRoot {
		t.Errorf("resumed lane ProjectDir = %q, want canonical project home %q", got, sr.mainRoot)
	}
	if got := sess.Meta().HomeDir(); got != sr.mainRoot {
		t.Errorf("resumed lane HomeDir = %q, want canonical project home %q", got, sr.mainRoot)
	}
}

func TestResumedSessionKeepsHomeRepositoryIdentity(t *testing.T) {
	t.Parallel()
	repoA := t.TempDir()
	repoB := t.TempDir()
	initRepo := func(dir, origin string) {
		gittest.Run(t, dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, dir, "add", "README.md")
		gittest.Run(t, dir, "commit", "-q", "-m", "initial")
		gittest.Run(t, dir, "remote", "add", "origin", origin)
	}
	initRepo(repoA, "git@github.com:owner/repo-a.git")
	initRepo(repoB, "git@github.com:owner/repo-b.git")
	stateDir := t.TempDir()
	sess := newSession(t, withDir(repoA), withStateDir(stateDir), withEnvironmentSnapshot())
	meta := sess.Meta()
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	sess.Close()

	restored, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(repoB), meta,
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()
	restoredMeta := restored.Meta()
	if got := restoredMeta.EnvInfo.GitOriginURL; got != "git@github.com:owner/repo-b.git" {
		t.Fatalf("restored runtime origin = %q, want repo-b origin", got)
	}
	if got := newProjectNameResolver().projectName(restoredMeta, stateDir); got != "repo-a" {
		t.Fatalf("find project label = %q, want home repository label repo-a", got)
	}
	if got := restoredMeta.ProjectGitOriginURL; got != "git@github.com:owner/repo-a.git" {
		t.Fatalf("restored recorded project origin = %q, want saved home origin repo-a", got)
	}
}

func TestResumedSessionRefreshesProjectOriginWhenSameCheckoutRemoteMoves(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "README.md")
	gittest.Run(t, repo, "commit", "-q", "-m", "initial")
	gittest.Run(t, repo, "remote", "add", "origin", "git@github.com:old-org/repo.git")

	stateDir := t.TempDir()
	sess := newSession(t, withDir(repo), withStateDir(stateDir), withEnvironmentSnapshot())
	meta := sess.Meta()
	if got := meta.ProjectGitOriginURL; got != "git@github.com:old-org/repo.git" {
		t.Fatalf("fresh recorded project origin = %q, want old origin", got)
	}
	sess.Close()

	gittest.Run(t, repo, "remote", "set-url", "origin", "git@github.com:new-org/repo.git")
	restored, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(repo), meta,
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()
	if got := restored.Meta().ProjectGitOriginURL; got != "git@github.com:new-org/repo.git" {
		t.Fatalf("resumed recorded project origin = %q, want refreshed origin", got)
	}
}

// failingOriginProbeEnv delegates every command to the real local environment
// except the origin lookup, which fails as an unavailable probe would.
type failingOriginProbeEnv struct {
	execenv.ExecutionEnvironment
}

func (e failingOriginProbeEnv) ExecCommand(ctx context.Context, command string, timeoutMS int, workingDir string, env map[string]string) (execenv.ExecResult, error) {
	if strings.Contains(command, "remote get-url origin") {
		return execenv.ExecResult{}, errors.New("origin probe failed")
	}
	return e.ExecutionEnvironment.ExecCommand(ctx, command, timeoutMS, workingDir, env)
}

func TestResumedSessionKeepsProjectOriginWhenSameCheckoutProbeFails(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gittest.Run(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "README.md")
	gittest.Run(t, repo, "commit", "-q", "-m", "initial")
	gittest.Run(t, repo, "remote", "add", "origin", "git@github.com:owner/repo.git")

	stateDir := t.TempDir()
	sess := newSession(t, withDir(repo), withStateDir(stateDir), withEnvironmentSnapshot())
	meta := sess.Meta()
	sess.Close()

	env := failingOriginProbeEnv{execenv.NewLocalExecutionEnvironment(repo)}
	restored, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(), NewOpenAIProfile("gpt-5.2"), env, meta,
		RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()
	if got := restored.Meta().ProjectGitOriginURL; got != "git@github.com:owner/repo.git" {
		t.Fatalf("recorded project origin after failed probe = %q, want saved origin", got)
	}
}
