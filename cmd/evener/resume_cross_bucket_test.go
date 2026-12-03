package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// errCrossBucketStop ends a resume fixture right after the restore boundary,
// before a real session would need a provider conversation.
var errCrossBucketStop = errors.New("cross-bucket fixture reached restore")

// crossBucketHome is a state home whose evener/projects directory holds one
// bucket per project directory, as the runtime itself lays it out.
type crossBucketHome struct {
	projectA   string
	projectAID string
	projectB   string
	projectBID string
	projectC   string
	bucketA    string
	bucketB    string
}

func newCrossBucketHome(t *testing.T) crossBucketHome {
	t.Helper()
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("EVENER_STATE_DIR", "")
	home := crossBucketHome{}
	home.projectA, home.projectB, home.projectC = t.TempDir(), t.TempDir(), t.TempDir()
	a, bucketA, err := agent.RuntimeDirWithStateHome(home.projectA, "", stateHome)
	if err != nil {
		t.Fatalf("resolve project A bucket: %v", err)
	}
	b, bucketB, err := agent.RuntimeDirWithStateHome(home.projectB, "", stateHome)
	if err != nil {
		t.Fatalf("resolve project B bucket: %v", err)
	}
	home.projectAID, home.projectBID = a.ID, b.ID
	home.bucketA, home.bucketB = bucketA, bucketB
	for _, bucket := range []string{home.bucketA, home.bucketB} {
		if err := os.MkdirAll(bucket, 0o755); err != nil {
			t.Fatalf("create bucket %s: %v", bucket, err)
		}
	}
	return home
}

// seedCrossBucketSession writes a resumable session into bucketDir, then lets
// the caller shape its metadata. The transcript must exist for a bare selector
// sweep to see the session, so seedResumableSession writes it first.
func seedCrossBucketSession(t *testing.T, bucketDir, sessionID string, mutate func(*schema.SessionMeta)) {
	t.Helper()
	seedResumableSession(t, bucketDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(bucketDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded meta: %v", err)
	}
	if mutate != nil {
		mutate(&meta)
	}
	if err := schema.SaveSessionMeta(bucketDir, meta); err != nil {
		t.Fatalf("save seeded meta: %v", err)
	}
}

type resumeCapture struct {
	restored   bool
	sessionID  string
	workingDir string
	project    identifier.Project
	stateDir   string
	reclaimed  []string
}

func captureRestore(capture *resumeCapture) func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
	return func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		capture.restored = true
		capture.sessionID = meta.ID
		capture.workingDir = env.WorkingDirectory()
		capture.project = cfg.Project
		capture.stateDir = cfg.StateDir
		return nil, errCrossBucketStop
	}
}

func unreachableRestore(t *testing.T) func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
	return func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
		t.Fatal("restore reached for a resume that must fail before restoring")
		return nil, errCrossBucketStop
	}
}

func runServeCrossBucket(t *testing.T, args []string, cwd string, capture *resumeCapture) error {
	t.Helper()
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	deps.getwd = func() (string, error) { return cwd, nil }
	if capture == nil {
		deps.restoreSession = unreachableRestore(t)
	} else {
		deps.restoreSession = captureRestore(capture)
		deps.reclaimScratch = func(dir string) { capture.reclaimed = append(capture.reclaimed, dir) }
	}
	base := []string{"--model", "openai/gpt-test", "--addr", "127.0.0.1:0", "--run-dir", t.TempDir()}
	return runServeWithDeps(append(base, args...), deps)
}

func runCrossBucket(t *testing.T, cfg runConfig, cwd string, capture *resumeCapture) error {
	t.Helper()
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	oldGetwd, oldEnsure, oldRestore := runGetwd, runEnsureUserConfigDirs, runRestoreSession
	t.Cleanup(func() { runGetwd, runEnsureUserConfigDirs, runRestoreSession = oldGetwd, oldEnsure, oldRestore })
	runGetwd = func() (string, error) { return cwd, nil }
	runEnsureUserConfigDirs = func() error { return nil }
	if capture == nil {
		runRestoreSession = unreachableRestore(t)
	} else {
		runRestoreSession = captureRestore(capture)
		cfg.reclaimScratch = func(dir string) { capture.reclaimed = append(capture.reclaimed, dir) }
	}
	cfg.noDefaultMarketplaces = true
	if cfg.stdout == nil {
		cfg.stdout = &bytes.Buffer{}
	}
	if cfg.stderr == nil {
		cfg.stderr = &bytes.Buffer{}
	}
	return run(context.Background(), cfg)
}

const crossBucketSessionID = "02wMz5Txv1C3Hut0M8GCeB"

func requireNames(t *testing.T, err error, values ...string) {
	t.Helper()
	for _, value := range values {
		if !strings.Contains(err.Error(), value) {
			t.Errorf("error %q does not name %q", err, value)
		}
	}
}

func requireForeignProject(t *testing.T, capture *resumeCapture) {
	t.Helper()
	want, err := identifier.ResolveProject(capture.workingDir)
	if err != nil {
		t.Fatalf("resolve adopted working directory %q: %v", capture.workingDir, err)
	}
	if capture.project.ID != want.ID {
		t.Errorf("restored project = %q, want %q for adopted directory %q", capture.project.ID, want.ID, capture.workingDir)
	}
}

func TestServeResumeResolvesSessionInSiblingBucket(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	capture := &resumeCapture{}
	err := runServeCrossBucket(t, []string{"--resume", crossBucketSessionID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("serve --resume from a sibling bucket = %v, want the restore fixture", err)
	}
	if !capture.restored {
		t.Fatal("serve --resume did not reach the restored session")
	}
	if capture.stateDir != home.bucketA {
		t.Errorf("resumed state dir = %q, want project A's bucket %q", capture.stateDir, home.bucketA)
	}
	if capture.workingDir != home.projectA {
		t.Errorf("resumed working dir = %q, want the session's home %q", capture.workingDir, home.projectA)
	}
	requireForeignProject(t, capture)
	if len(capture.reclaimed) != 1 || capture.reclaimed[0] != home.projectA {
		t.Errorf("scratch reclaim ran for %v, want exactly the finalized working dir %q", capture.reclaimed, home.projectA)
	}
}

func TestRunResumeResolvesSessionInSiblingBucket(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	capture := &resumeCapture{}
	err := runCrossBucket(t, runConfig{resume: crossBucketSessionID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("run --resume from a sibling bucket = %v, want the restore fixture", err)
	}
	if !capture.restored {
		t.Fatal("run --resume did not reach the restored session")
	}
	if capture.stateDir != home.bucketA {
		t.Errorf("resumed state dir = %q, want project A's bucket %q", capture.stateDir, home.bucketA)
	}
	if capture.workingDir != home.projectA {
		t.Errorf("resumed working dir = %q, want the session's home %q", capture.workingDir, home.projectA)
	}
	requireForeignProject(t, capture)
	if len(capture.reclaimed) != 1 || capture.reclaimed[0] != home.projectA {
		t.Errorf("scratch reclaim ran for %v, want exactly the finalized working dir %q", capture.reclaimed, home.projectA)
	}
}

func TestServeResumeDoesNotEscapeExplicitStateDir(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})
	for _, viaEnv := range []bool{false, true} {
		name := "flag"
		if viaEnv {
			name = "env"
		}
		t.Run(name, func(t *testing.T) {
			isolated := t.TempDir()
			args := []string{"--resume", crossBucketSessionID}
			if viaEnv {
				t.Setenv("EVENER_STATE_DIR", isolated)
			} else {
				args = append(args, "--state-dir", isolated)
			}
			err := runServeCrossBucket(t, args, home.projectB, nil)
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("serve --resume escaped an explicit state dir: %v", err)
			}
		})
	}
}

func TestRunResumeDoesNotEscapeExplicitStateDir(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})
	for _, viaEnv := range []bool{false, true} {
		name := "flag"
		if viaEnv {
			name = "env"
		}
		t.Run(name, func(t *testing.T) {
			isolated := t.TempDir()
			cfg := runConfig{resume: crossBucketSessionID}
			if viaEnv {
				t.Setenv("EVENER_STATE_DIR", isolated)
			} else {
				cfg.stateDir = isolated
			}
			err := runCrossBucket(t, cfg, home.projectB, nil)
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("run --resume escaped an explicit state dir: %v", err)
			}
		})
	}
}

func TestServeResumeHonorsExplicitDirWithoutStampingItsProject(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	capture := &resumeCapture{}
	err := runServeCrossBucket(t, []string{"--dir", home.projectB, "--resume", crossBucketSessionID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("serve --dir B --resume from a sibling bucket = %v, want the restore fixture", err)
	}
	if capture.stateDir != home.bucketA {
		t.Errorf("resumed state dir = %q, want project A's bucket %q", capture.stateDir, home.bucketA)
	}
	if capture.workingDir != home.projectB {
		t.Errorf("resumed working dir = %q, want the explicit --dir %q", capture.workingDir, home.projectB)
	}
	if capture.project.ID != home.projectAID {
		t.Errorf("restored project = %q, want the session's own project %q, not --dir's", capture.project.ID, home.projectAID)
	}
	if capture.project.ID == home.projectBID {
		t.Errorf("restored project = %q, stamped --dir's unrelated project onto the foreign bucket", capture.project.ID)
	}
}

func TestRunResumeHonorsExplicitDirWithoutStampingItsProject(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	capture := &resumeCapture{}
	err := runCrossBucket(t, runConfig{workDir: home.projectB, resume: crossBucketSessionID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("run --dir B --resume from a sibling bucket = %v, want the restore fixture", err)
	}
	if capture.stateDir != home.bucketA {
		t.Errorf("resumed state dir = %q, want project A's bucket %q", capture.stateDir, home.bucketA)
	}
	if capture.workingDir != home.projectB {
		t.Errorf("resumed working dir = %q, want the explicit --dir %q", capture.workingDir, home.projectB)
	}
	if capture.project.ID != home.projectAID {
		t.Errorf("restored project = %q, want the session's own project %q, not --dir's", capture.project.ID, home.projectAID)
	}
}

func TestResumeWithoutDirFailsWhenRecordedHomeIsGone(t *testing.T) {
	home := newCrossBucketHome(t)
	missing := filepath.Join(t.TempDir(), "removed-home")
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: missing}
	})

	t.Run("serve", func(t *testing.T) {
		err := runServeCrossBucket(t, []string{"--resume", crossBucketSessionID}, home.projectB, nil)
		if err == nil {
			t.Fatal("serve adopted a recorded working directory that no longer exists")
		}
		requireNames(t, err, missing, "--dir")
	})
	t.Run("run", func(t *testing.T) {
		err := runCrossBucket(t, runConfig{resume: crossBucketSessionID}, home.projectB, nil)
		if err == nil {
			t.Fatal("run adopted a recorded working directory that no longer exists")
		}
		requireNames(t, err, missing, "--dir")
	})
}

func TestResumeAdoptsWorktreeRestoreRoot(t *testing.T) {
	home := newCrossBucketHome(t)
	goneWorktree := filepath.Join(t.TempDir(), "removed-worktree")
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: goneWorktree}
		m.WorktreePath = goneWorktree
		m.WorktreeRestoreRoot = home.projectA
	})

	t.Run("serve", func(t *testing.T) {
		capture := &resumeCapture{}
		err := runServeCrossBucket(t, []string{"--resume", crossBucketSessionID}, home.projectB, capture)
		if !errors.Is(err, errCrossBucketStop) {
			t.Fatalf("serve --resume of a worktree session = %v, want the restore fixture", err)
		}
		if capture.workingDir != home.projectA {
			t.Errorf("resumed working dir = %q, want the worktree restore root %q", capture.workingDir, home.projectA)
		}
		if capture.project.ID != home.projectAID {
			t.Errorf("restored project = %q, want the restore root's project %q", capture.project.ID, home.projectAID)
		}
	})
	t.Run("run", func(t *testing.T) {
		capture := &resumeCapture{}
		err := runCrossBucket(t, runConfig{resume: crossBucketSessionID}, home.projectB, capture)
		if !errors.Is(err, errCrossBucketStop) {
			t.Fatalf("run --resume of a worktree session = %v, want the restore fixture", err)
		}
		if capture.workingDir != home.projectA {
			t.Errorf("resumed working dir = %q, want the worktree restore root %q", capture.workingDir, home.projectA)
		}
	})
}

func TestResumeAmbiguousAcrossBuckets(t *testing.T) {
	home := newCrossBucketHome(t)
	seed := func(bucket string) {
		seedCrossBucketSession(t, bucket, crossBucketSessionID, func(m *schema.SessionMeta) {
			m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
		})
	}
	seed(home.bucketA)
	seed(home.bucketB)

	t.Run("serve", func(t *testing.T) {
		err := runServeCrossBucket(t, []string{"--resume", crossBucketSessionID}, home.projectC, nil)
		if err == nil {
			t.Fatal("serve --resume guessed between two sibling buckets")
		}
		requireNames(t, err, home.bucketA, home.bucketB, "--state-dir")
		if strings.Contains(err.Error(), "proj:") {
			t.Errorf("ambiguity error surfaces doctor's unsupported proj: selector: %v", err)
		}
	})
	t.Run("run", func(t *testing.T) {
		err := runCrossBucket(t, runConfig{resume: crossBucketSessionID}, home.projectC, nil)
		if err == nil {
			t.Fatal("run --resume guessed between two sibling buckets")
		}
		requireNames(t, err, home.bucketA, home.bucketB, "--state-dir")
		if strings.Contains(err.Error(), "proj:") {
			t.Errorf("ambiguity error surfaces doctor's unsupported proj: selector: %v", err)
		}
	})
}

func TestResumeLastStaysInCallerBucket(t *testing.T) {
	home := newCrossBucketHome(t)
	const foreignID = "02wMz5Txv2enqVTitaig6F"
	localID := identifier.MustNewSessionID()
	// The foreign session is newer, so a resume-last that leaves the caller's
	// bucket would pick it.
	seedCrossBucketSession(t, home.bucketA, foreignID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
		m.UpdatedAt = time.Unix(2000, 0).UTC()
	})
	seedCrossBucketSession(t, home.bucketB, localID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectB}
		m.UpdatedAt = time.Unix(1000, 0).UTC()
	})

	t.Run("serve", func(t *testing.T) {
		capture := &resumeCapture{}
		err := runServeCrossBucket(t, []string{"--resume-last"}, home.projectB, capture)
		if !errors.Is(err, errCrossBucketStop) {
			t.Fatalf("serve --resume-last = %v, want the restore fixture", err)
		}
		if capture.sessionID != localID {
			t.Errorf("serve --resume-last resumed %q, want caller's bucket session %q", capture.sessionID, localID)
		}
	})
	t.Run("run", func(t *testing.T) {
		capture := &resumeCapture{}
		err := runCrossBucket(t, runConfig{resumeLast: true}, home.projectB, capture)
		if !errors.Is(err, errCrossBucketStop) {
			t.Fatalf("run --resume-last = %v, want the restore fixture", err)
		}
		if capture.sessionID != localID {
			t.Errorf("run --resume-last resumed %q, want caller's bucket session %q", capture.sessionID, localID)
		}
	})
}

func TestResumeWithStaysInCallerBucket(t *testing.T) {
	home := newCrossBucketHome(t)
	const foreignID = "02wMz5Txv2enqVTitaig6F"
	seedCrossBucketSession(t, home.bucketA, foreignID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})
	before, err := schema.ListSessionMetas(home.bucketA)
	if err != nil {
		t.Fatalf("list project A sessions: %v", err)
	}

	err = runCrossBucket(t, runConfig{resumeWith: foreignID}, home.projectB, nil)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run --resume-with escaped the caller's bucket: %v", err)
	}
	after, err := schema.ListSessionMetas(home.bucketA)
	if err != nil {
		t.Fatalf("list project A sessions: %v", err)
	}
	if len(after) != len(before) {
		t.Errorf("project A sessions = %d, want %d: --resume-with wrote into a foreign bucket", len(after), len(before))
	}
}

func TestResumeDelegateRefusedAcrossBuckets(t *testing.T) {
	home := newCrossBucketHome(t)
	delegateID := identifier.MustNewSessionID()
	seedCrossBucketSession(t, home.bucketA, delegateID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
		m.IsSubagent = true
		m.ParentSessionID = identifier.MustNewSessionID()
	})

	t.Run("serve", func(t *testing.T) {
		err := runServeCrossBucket(t, []string{"--resume", delegateID}, home.projectB, nil)
		if !errors.Is(err, errBareDelegateResume) {
			t.Fatalf("serve --resume of a cross-bucket delegate = %v, want errBareDelegateResume", err)
		}
	})
	t.Run("run", func(t *testing.T) {
		err := runCrossBucket(t, runConfig{resume: delegateID}, home.projectB, nil)
		if !errors.Is(err, errBareDelegateResume) {
			t.Fatalf("run --resume of a cross-bucket delegate = %v, want errBareDelegateResume", err)
		}
	})
}

// TestResumeNotFoundAcrossBuckets pins the sweep's miss: an id no bucket holds
// keeps the caller bucket's not-found result instead of resuming something
// else or surfacing a project-qualified selector.
func TestResumeNotFoundAcrossBuckets(t *testing.T) {
	home := newCrossBucketHome(t)
	absentID := identifier.MustNewSessionID()

	t.Run("serve", func(t *testing.T) {
		requireCrossBucketNotFound(t, runServeCrossBucket(t, []string{"--resume", absentID}, home.projectB, nil))
	})
	t.Run("run", func(t *testing.T) {
		requireCrossBucketNotFound(t, runCrossBucket(t, runConfig{resume: absentID}, home.projectB, nil))
	})
}

func requireCrossBucketNotFound(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume of a session no bucket holds = %v, want os.ErrNotExist", err)
	}
	if strings.Contains(err.Error(), "proj:") {
		t.Errorf("not-found error %q surfaced a project-qualified selector", err)
	}
}

// TestResumeDoesNotExpandOnCorruptCallerBucket pins the sweep's error gate: an
// unreadable caller-bucket metadata file is the answer, not a reason to resume
// the sibling bucket's copy of the same id.
func TestResumeDoesNotExpandOnCorruptCallerBucket(t *testing.T) {
	home := newCrossBucketHome(t)
	duplicateID := identifier.MustNewSessionID()
	seedCrossBucketSession(t, home.bucketA, duplicateID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})
	seedCrossBucketSession(t, home.bucketB, duplicateID, nil)
	metaPath := filepath.Join(home.bucketB, "sessions", duplicateID+".meta.json")
	if err := os.WriteFile(metaPath, []byte("{"), 0o644); err != nil {
		t.Fatalf("corrupt caller bucket metadata: %v", err)
	}

	err := runServeCrossBucket(t, []string{"--resume", duplicateID}, home.projectB, nil)
	if err == nil {
		t.Fatal("serve --resume resumed across a corrupt caller-bucket metadata file")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Errorf("resume error = %v, want the unreadable metadata error, not a cross-bucket not-found", err)
	}
}

// TestServeResumeReclaimsScratchWhenResumeFails pins that a resume that fails
// still reclaims crash scratch for the directory serve was started in.
func TestServeResumeReclaimsScratchWhenResumeFails(t *testing.T) {
	home := newCrossBucketHome(t)
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	deps.getwd = func() (string, error) { return home.projectB, nil }
	deps.restoreSession = unreachableRestore(t)
	var reclaimed []string
	deps.reclaimScratch = func(dir string) { reclaimed = append(reclaimed, dir) }
	base := []string{"--model", "openai/gpt-test", "--addr", "127.0.0.1:0", "--run-dir", t.TempDir()}

	err := runServeWithDeps(append(base, "--resume", identifier.MustNewSessionID()), deps)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("serve --resume for an unsaved session = %v, want os.ErrNotExist", err)
	}
	if len(reclaimed) != 1 || reclaimed[0] != home.projectB {
		t.Errorf("scratch reclaim ran for %v, want the caller directory %q even though resume failed", reclaimed, home.projectB)
	}
}

// TestRunResumeReclaimsScratchWhenResumeFails pins the same fallback for the
// one-shot entry point.
func TestRunResumeReclaimsScratchWhenResumeFails(t *testing.T) {
	home := newCrossBucketHome(t)
	capture := &resumeCapture{}
	err := runCrossBucket(t, runConfig{resume: identifier.MustNewSessionID()}, home.projectB, capture)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run --resume for an unsaved session = %v, want os.ErrNotExist", err)
	}
	if len(capture.reclaimed) != 1 || capture.reclaimed[0] != home.projectB {
		t.Errorf("scratch reclaim ran for %v, want the caller directory %q even though resume failed", capture.reclaimed, home.projectB)
	}
}

// TestResumeFindsSessionUnderStateHomeWithGlobMetachars pins the sweep's
// literal path handling: a state home named like a glob pattern must be
// listed as the directory it is, not matched as a pattern.
func TestResumeFindsSessionUnderStateHomeWithGlobMetachars(t *testing.T) {
	stateHome := filepath.Join(t.TempDir(), "Evener [local]")
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("EVENER_STATE_DIR", "")
	projectA, projectB := t.TempDir(), t.TempDir()
	_, bucketA, err := agent.RuntimeDirWithStateHome(projectA, "", stateHome)
	if err != nil {
		t.Fatalf("resolve project A bucket: %v", err)
	}
	_, bucketB, err := agent.RuntimeDirWithStateHome(projectB, "", stateHome)
	if err != nil {
		t.Fatalf("resolve project B bucket: %v", err)
	}
	for _, bucket := range []string{bucketA, bucketB} {
		if err := os.MkdirAll(bucket, 0o755); err != nil {
			t.Fatalf("create bucket %s: %v", bucket, err)
		}
	}
	globbedID := identifier.MustNewSessionID()
	seedCrossBucketSession(t, bucketA, globbedID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: projectA}
	})

	capture := &resumeCapture{}
	err = runServeCrossBucket(t, []string{"--resume", globbedID}, projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("serve --resume under a glob-metachar state home = %v, want the restore fixture", err)
	}
	if capture.workingDir != projectA {
		t.Errorf("resumed working dir = %q, want the session's home %q", capture.workingDir, projectA)
	}
}

// TestResumeResolvesSessionWithOnlyMetadata pins the sweep's session marker:
// restore recreates a missing transcript, so surviving metadata alone must
// make a cross-bucket session resumable.
func TestResumeResolvesSessionWithOnlyMetadata(t *testing.T) {
	home := newCrossBucketHome(t)
	metaOnlyID := identifier.MustNewSessionID()
	seedCrossBucketSession(t, home.bucketA, metaOnlyID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})
	if err := os.Remove(schema.SessionTranscriptPath(home.bucketA, metaOnlyID)); err != nil {
		t.Fatalf("remove session transcript: %v", err)
	}

	t.Run("serve", func(t *testing.T) {
		capture := &resumeCapture{}
		err := runServeCrossBucket(t, []string{"--resume", metaOnlyID}, home.projectB, capture)
		if !errors.Is(err, errCrossBucketStop) {
			t.Fatalf("serve --resume of a metadata-only session = %v, want the restore fixture", err)
		}
		if capture.workingDir != home.projectA {
			t.Errorf("resumed working dir = %q, want the session's home %q", capture.workingDir, home.projectA)
		}
	})
	t.Run("run", func(t *testing.T) {
		capture := &resumeCapture{}
		err := runCrossBucket(t, runConfig{resume: metaOnlyID}, home.projectB, capture)
		if !errors.Is(err, errCrossBucketStop) {
			t.Fatalf("run --resume of a metadata-only session = %v, want the restore fixture", err)
		}
		if capture.workingDir != home.projectA {
			t.Errorf("resumed working dir = %q, want the session's home %q", capture.workingDir, home.projectA)
		}
	})
}

// TestResumeRefusesRelativeRecordedHomeWithoutDir pins that a recorded
// relative working directory can never silently become the caller's current
// directory when a session is resumed from another project.
func TestResumeRefusesRelativeRecordedHomeWithoutDir(t *testing.T) {
	home := newCrossBucketHome(t)
	relativeID := identifier.MustNewSessionID()
	seedCrossBucketSession(t, home.bucketA, relativeID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: "."}
	})

	t.Run("serve", func(t *testing.T) {
		err := runServeCrossBucket(t, []string{"--resume", relativeID}, home.projectB, nil)
		if err == nil {
			t.Fatal("serve --resume adopted a relative recorded working directory")
		}
		requireNames(t, err, `"."`, "--dir")
	})
	t.Run("run", func(t *testing.T) {
		err := runCrossBucket(t, runConfig{resume: relativeID}, home.projectB, nil)
		if err == nil {
			t.Fatal("run --resume adopted a relative recorded working directory")
		}
		requireNames(t, err, `"."`, "--dir")
	})
}

// TestResumeKeepsZeroProjectForRelativeRecordedHomeWithDir pins that an
// explicit --dir wins the working directory while the untrustworthy relative
// home contributes no project identity at all.
func TestResumeKeepsZeroProjectForRelativeRecordedHomeWithDir(t *testing.T) {
	home := newCrossBucketHome(t)
	relativeID := identifier.MustNewSessionID()
	seedCrossBucketSession(t, home.bucketA, relativeID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: "."}
	})

	capture := &resumeCapture{}
	err := runServeCrossBucket(t, []string{"--dir", home.projectB, "--resume", relativeID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("serve --dir B --resume of a relative-home session = %v, want the restore fixture", err)
	}
	if capture.workingDir != home.projectB {
		t.Errorf("resumed working dir = %q, want the explicit --dir %q", capture.workingDir, home.projectB)
	}
	if capture.project.ID != "" {
		t.Errorf("restored project = %q, want zero: a relative recorded home cannot name a project", capture.project.ID)
	}
}

// A relative --dir is resolved against the launch directory before the
// execution environment is built, so the saved session records an absolute
// home a later bare cross-bucket resume can adopt.
func TestServeRelativeDirResolvesAgainstLaunchDirectory(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	capture := &resumeCapture{}
	err := runServeCrossBucket(t, []string{"--resume", crossBucketSessionID, "--dir", "."}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("serve --resume with a relative --dir = %v, want the restore fixture", err)
	}
	if capture.workingDir != home.projectB {
		t.Errorf("restored working dir = %q, want the launch directory %q", capture.workingDir, home.projectB)
	}
}

func TestRunRelativeDirResolvesAgainstLaunchDirectory(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	capture := &resumeCapture{}
	err := runCrossBucket(t, runConfig{resume: crossBucketSessionID, workDir: "."}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("run --resume with a relative --dir = %v, want the restore fixture", err)
	}
	if capture.workingDir != home.projectB {
		t.Errorf("restored working dir = %q, want the launch directory %q", capture.workingDir, home.projectB)
	}
}

// seedWorktreeSessionForGoneHome seeds a session that started in a subdirectory
// and later entered a worktree, then deletes the subdirectory. The worktree
// itself still exists, so restore would re-enter it; the pre-worktree root is
// only the directory adoption used to insist on.
func seedWorktreeSessionForGoneHome(t *testing.T, home crossBucketHome) string {
	t.Helper()
	goneHome := filepath.Join(home.projectA, "deleted-subdir")
	worktree := filepath.Join(home.projectA, "wt-lane")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("create worktree directory: %v", err)
	}
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: goneHome}
		m.WorktreePath = worktree
		m.WorktreeManaged = true
		m.WorktreeRestoreRoot = goneHome
	})
	return worktree
}

func TestServeResumeAdoptsWorktreeCheckoutWhenPreWorktreeHomeIsGone(t *testing.T) {
	home := newCrossBucketHome(t)
	worktree := seedWorktreeSessionForGoneHome(t, home)

	wantProject, err := identifier.ResolveProject(worktree)
	if err != nil {
		t.Fatalf("resolve worktree project: %v", err)
	}
	capture := &resumeCapture{}
	err = runServeCrossBucket(t, []string{"--resume", crossBucketSessionID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("serve --resume of a gone pre-worktree home = %v, want the restore fixture", err)
	}
	if capture.workingDir != worktree {
		t.Errorf("resumed working dir = %q, want the intact worktree checkout %q", capture.workingDir, worktree)
	}
	if capture.project.ID != wantProject.ID {
		t.Errorf("restored project = %q, want the worktree checkout project %q", capture.project.ID, wantProject.ID)
	}
	if capture.stateDir != home.bucketA {
		t.Errorf("resumed state dir = %q, want project A's bucket %q", capture.stateDir, home.bucketA)
	}
}

func TestRunResumeAdoptsWorktreeCheckoutWhenPreWorktreeHomeIsGone(t *testing.T) {
	home := newCrossBucketHome(t)
	worktree := seedWorktreeSessionForGoneHome(t, home)

	wantProject, err := identifier.ResolveProject(worktree)
	if err != nil {
		t.Fatalf("resolve worktree project: %v", err)
	}
	capture := &resumeCapture{}
	err = runCrossBucket(t, runConfig{resume: crossBucketSessionID}, home.projectB, capture)
	if !errors.Is(err, errCrossBucketStop) {
		t.Fatalf("run --resume of a gone pre-worktree home = %v, want the restore fixture", err)
	}
	if capture.workingDir != worktree {
		t.Errorf("resumed working dir = %q, want the intact worktree checkout %q", capture.workingDir, worktree)
	}
	if capture.project.ID != wantProject.ID {
		t.Errorf("restored project = %q, want the worktree checkout project %q", capture.project.ID, wantProject.ID)
	}
	if capture.stateDir != home.bucketA {
		t.Errorf("resumed state dir = %q, want project A's bucket %q", capture.stateDir, home.bucketA)
	}
}

// The cross-bucket success path must survive the real restore constructor, not
// only the CLI's arguments to the restore boundary: the resumed session keeps
// the saved history, runs in its recorded home, and autosaves into its bucket.
func TestRunResumeInSiblingBucketUsesTheRealRestore(t *testing.T) {
	home := newCrossBucketHome(t)
	seedCrossBucketSession(t, home.bucketA, crossBucketSessionID, func(m *schema.SessionMeta) {
		m.EnvInfo = schema.EnvironmentInfo{WorkingDir: home.projectA}
	})

	oldRestore := runRestoreSession
	t.Cleanup(func() { runRestoreSession = oldRestore })
	oldGetwd := runGetwd
	t.Cleanup(func() { runGetwd = oldGetwd })
	runGetwd = func() (string, error) { return home.projectB, nil }
	var restored *agent.Session
	runRestoreSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		sess, err := oldRestore(client, profile, env, meta, cfg)
		restored = sess
		return sess, err
	}
	requests := 0
	history := ""
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{func(req llm.Request) llm.Response {
		requests++
		history = fmt.Sprintf("%+v", req.Messages)
		return scriptedCommunicate("done")
	}}}
	installRunScriptedProvider(t, adapter)

	var stdout, stderr bytes.Buffer
	err := run(context.Background(), runConfig{
		resume:                crossBucketSessionID,
		prompt:                "followup",
		model:                 "openai/gpt-test",
		noDefaultMarketplaces: true,
		stdout:                &stdout,
		stderr:                &stderr,
	})
	if err != nil {
		t.Fatalf("cross-bucket resume through the real restore = %v (stderr %s)", err, stderr.String())
	}
	if restored == nil {
		t.Fatal("cross-bucket resume never reached the real restore constructor")
	}
	if got := restored.Meta().ID; got != crossBucketSessionID {
		t.Errorf("restored session id = %q, want %q", got, crossBucketSessionID)
	}
	if got := restored.StateDir(); got != home.bucketA {
		t.Errorf("restored state dir = %q, want project A's bucket %q", got, home.bucketA)
	}
	if got := restored.Meta().EnvInfo.WorkingDir; got != home.projectA {
		t.Errorf("restored working dir = %q, want the session's home %q", got, home.projectA)
	}
	if requests != 1 {
		t.Fatalf("provider requests = %d, want one resumed turn", requests)
	}
	if !strings.Contains(history, "second turn") {
		t.Errorf("provider request did not carry the saved transcript: %s", history)
	}
}
