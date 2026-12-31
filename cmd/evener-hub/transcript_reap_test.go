//go:build linux || darwin

package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/testfs"
)

func TestTranscriptReapAfterDelete(t *testing.T) {
	f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
		stateInProject: true, hubStateRoot: true, memoryPast: true, noStores: true,
	}, webTestSessionID)
	path := schema.SessionTranscriptPath(f.stateDir, webTestSessionID)
	stage := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".idle-stage")
	stager, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer stager.Close()
	if err := syscall.Flock(int(stager.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	res, err := f.web.sessionDelete(t.Context(), appwire.SessionDeleteParams{Ref: localAppRef(webTestSessionID)})
	if err != nil || len(res.Deleted) != 1 || len(res.Skipped) != 0 {
		t.Fatalf("delete during staging: %+v, %v", res, err)
	}
	if _, err := os.Lstat(stage); err != nil {
		t.Fatalf("live stage: %v", err)
	}
	if err := stager.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.past.RebuildResident(); err != nil {
		t.Fatal(err)
	}
	if rows, _ := f.past.Installed(); len(rows) != 0 {
		t.Fatalf("resident rows after deletion: %d", len(rows))
	}
	var reaper transcriptStageReaper
	defer reaper.close()
	root, err := filepath.EvalSymlinks(filepath.Dir(f.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if tried, err := reaper.step(t.Context(), root, 128); !tried || err != nil {
		t.Fatalf("reap after delete: tried=%t, err=%v", tried, err)
	}
	for _, name := range []string{stage, path, schema.SessionMetaPath(f.stateDir, webTestSessionID)} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected file after deletion and recovery: %s, %v", name, err)
		}
	}
}

func stageReapFixture(t *testing.T) (root, project, stage string) {
	t.Helper()
	root = testfs.CanonicalTempDir(t)
	project = hubtest.ProjectDir(t, root, "orphaned")
	dir := schema.SessionsDir(project)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	stage = filepath.Join(dir, "."+hubtest.SessionID(t)+schema.SessionTranscriptSuffix+".restore-stage")
	if err := os.WriteFile(stage, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return root, project, stage
}

func TestTranscriptReapStorage(t *testing.T) {
	root, project, stage := stageReapFixture(t)
	var probeErr error
	reaper := transcriptStageReaper{inspect: func(dir *os.File) (string, bool, error) {
		if dir.Name() == schema.SessionsDir(project) {
			return "NFS", true, probeErr
		}
		return "local", false, nil
	}}
	defer reaper.close()
	if tried, err := reaper.step(t.Context(), root, 128); tried || err != nil {
		t.Fatalf("nonlocal bucket: tried=%t, err=%v", tried, err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
	probeErr = syscall.EIO
	if tried, err := reaper.step(t.Context(), root, 128); tried || !errors.Is(err, syscall.EIO) {
		t.Fatalf("failed inspection: tried=%t, err=%v", tried, err)
	}
}

func TestTranscriptReapBudgets(t *testing.T) {
	root, _, busy := stageReapFixture(t)
	stager, err := os.Open(busy)
	if err != nil {
		t.Fatal(err)
	}
	defer stager.Close()
	if err := syscall.Flock(int(stager.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	var reaper transcriptStageReaper
	defer reaper.close()
	step := func(budget int, want bool) {
		t.Helper()
		if tried, err := reaper.step(t.Context(), root, budget); err != nil || tried != want {
			t.Fatalf("budget %d: tried=%t, want %t, err=%v", budget, tried, want, err)
		}
	}
	step(1, false) // project only
	step(0, false)
	step(1, true)  // live stage
	step(1, false) // end of pass
	if _, err := os.Stat(busy); err != nil {
		t.Fatal(err)
	}
	other := hubtest.ProjectDir(t, root, "other")
	if err := os.Mkdir(schema.SessionsDir(other), 0700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(schema.SessionsDir(other), filepath.Base(busy))
	if err := os.WriteFile(stage, nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(filepath.Dir(busy), "."+hubtest.SessionID(t)+schema.SessionTranscriptSuffix+".idle-stage")
	if err := os.Symlink(stage, alias); err != nil {
		t.Fatal(err)
	}
	for range 3 { // One attempted stage per wake, even when locked or ambiguous.
		step(128, true)
	}
	step(128, false)
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inactive stage: %v", err)
	}
	if _, err := os.Lstat(alias); err != nil {
		t.Fatal(err)
	}
	if err := stager.Close(); err != nil {
		t.Fatal(err)
	}
	step(128, true)
	step(128, true)
	if _, err := os.Stat(busy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage after wrap: %v", err)
	}
}

func TestTranscriptReapRejectsAliases(t *testing.T) {
	root, project, stage := stageReapFixture(t)
	var reaper transcriptStageReaper
	defer reaper.close()
	if tried, err := reaper.step(t.Context(), root, 1); tried || err != nil {
		t.Fatalf("first project: tried=%t, err=%v", tried, err)
	}
	moved := filepath.Join(root, "invalid")
	if err := os.Rename(project, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, project); err != nil {
		t.Fatal(err)
	}
	if _, err := reaper.step(t.Context(), root, 1); err != nil {
		t.Fatal(err)
	}
	reaper.close()
	empty := hubtest.ProjectDir(t, root, "empty")
	alias := hubtest.ProjectDir(t, root, "alias")
	if err := os.Symlink(schema.SessionsDir(moved), schema.SessionsDir(alias)); err != nil {
		t.Fatal(err)
	}
	if tried, err := reaper.step(t.Context(), root, 128); tried || err != nil {
		t.Fatalf("unowned entries: tried=%t, err=%v", tried, err)
	}
	if _, err := os.Lstat(stage); err != nil {
		t.Fatalf("stage outside the authorized tree: %v", err)
	}
	if _, err := os.Lstat(schema.SessionsDir(empty)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent sessions directory: %v", err)
	}
}

func TestTranscriptReapCancellation(t *testing.T) {
	root, _, stage := stageReapFixture(t)
	var reaper transcriptStageReaper
	defer reaper.close()
	if tried, err := reaper.step(t.Context(), root, 1); tried || err != nil {
		t.Fatalf("first project: tried=%t, err=%v", tried, err)
	}
	projects, sessions := reaper.projects, reaper.sessions
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if tried, err := reaper.step(ctx, root, 1); tried || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled reap: tried=%t, err=%v", tried, err)
	}
	for _, dir := range []*os.File{projects, sessions} {
		if _, err := dir.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("cursor %v: %v", dir, err)
		}
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal(err)
	}
}
