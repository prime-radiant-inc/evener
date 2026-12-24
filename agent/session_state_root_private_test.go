//go:build linux || darwin

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

func TestNewSessionTightensItsStateRootToOwnerOnly(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	evenerRoot := filepath.Join(base, "state", "evener")
	bucket := filepath.Join(evenerRoot, "projects", "project-0123456789")
	override := filepath.Join(base, "override-state")
	for _, tc := range []struct {
		name     string
		stateDir string
		root     string
	}{
		{name: "project bucket", stateDir: bucket, root: evenerRoot},
		{name: "explicit state dir", stateDir: override, root: override},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(tc.stateDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(tc.root, 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := minimalTestSessionConfig(t)
			cfg.StateDir = tc.stateDir
			s := newSession(t, withConfig(cfg))
			defer s.Close()
			info, err := os.Stat(tc.root)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o700 {
				t.Fatalf("state root %s mode = %#o, want 0700", tc.root, got)
			}
		})
	}
}

func TestRestoredSessionTightensItsStateRootToOwnerOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	id := sess.ID()
	sess.Close()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("state root mode after restore = %#o, want 0700", got)
	}
}

// Native memory lives under the default state root whatever state dir the
// session keeps its transcript in, so a session with an explicit state dir
// makes the memory root owner-only too.
func TestNewSessionTightensItsMemoryStateRootToOwnerOnly(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	memoryRoot := filepath.Join(base, "state", "evener")
	if err := os.MkdirAll(memoryRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(memoryRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = filepath.Join(base, "override-state")
	cfg.MemoryStateRoot = memoryRoot
	s := newSession(t, withConfig(cfg))
	defer s.Close()
	assertOwnerOnlyDir(t, memoryRoot)
}

func TestRestoredSessionTightensItsMemoryStateRootToOwnerOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	memoryRoot := filepath.Join(t.TempDir(), "evener")
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	id := sess.ID()
	sess.Close()
	if err := os.MkdirAll(memoryRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(memoryRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{MemoryStateRoot: memoryRoot})
	defer restored.Close()
	assertOwnerOnlyDir(t, memoryRoot)
}

func assertOwnerOnlyDir(t *testing.T, dir string) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("%s mode = %#o, want 0700", dir, got)
	}
}

func TestUnpersistedSessionRemovesItsWorkDirOnClose(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	dir := schema.SessionWorkDir("", s.ID())
	if _, err := os.Stat(filepath.Join(dir, "jobs.jsonl")); err != nil {
		t.Fatalf("unpersisted session has no job journal in its work dir: %v", err)
	}
	s.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("work dir after close: stat error = %v, want not exist", err)
	}
}

func TestUnpersistedSessionKeepsItsWorkDirWhileADelegateLaneRemains(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	dir := schema.SessionWorkDir("", s.ID())
	kept := filepath.Join(dir, "worktrees", "delegate-kept", "uncommitted.txt")
	if err := os.MkdirAll(filepath.Dir(kept), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, []byte("work"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("kept delegate lane after close: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}
