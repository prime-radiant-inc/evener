//go:build linux || darwin

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// defaultStateRootWithMode points the default state root at a fresh directory
// with mode, and returns it.
func defaultStateRootWithMode(t *testing.T, mode os.FileMode) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	root := filepath.Join(home, "evener")
	mkdirWithMode(t, root, mode)
	return root
}

func mkdirWithMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
}

func TestSessionTightensTheDefaultStateRootAroundItsBucket(t *testing.T) {
	root := defaultStateRootWithMode(t, 0o755)
	bucket := filepath.Join(root, "projects", "project-0123456789")
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = bucket
	s := newSession(t, withDir(bucket), withConfig(cfg))
	id := s.ID()
	s.Close()
	assertDirMode(t, root, 0o700)

	mkdirWithMode(t, root, 0o755)
	restored := restoreQueuePersistTestSessionWith(t, bucket, id, RestoreSessionConfig{})
	defer restored.Close()
	assertDirMode(t, root, 0o700)
}

// Other accounts may read a state dir the user chose, so starting and resuming
// a session there leaves its mode alone.
func TestSessionKeepsTheModeOfAChosenStateDir(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "override-state")
	mkdirWithMode(t, dir, 0o755)
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	s.Close()
	assertDirMode(t, dir, 0o755)

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	assertDirMode(t, dir, 0o755)
}

func TestNewSessionCreatesAMissingChosenStateDirOwnerOnly(t *testing.T) {
	t.Parallel()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = filepath.Join(t.TempDir(), "override-state")
	s := newSession(t, withConfig(cfg))
	defer s.Close()
	assertDirMode(t, cfg.StateDir, 0o700)
}

// Native memory lives under the default state root whatever state dir the
// session keeps its transcript in, so a session with an explicit state dir
// tightens the default root too.
func TestSessionTightensTheDefaultStateRootItsMemoryLivesUnder(t *testing.T) {
	memoryRoot := defaultStateRootWithMode(t, 0o755)
	dir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.MemoryStateRoot = memoryRoot
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	s.Close()
	assertDirMode(t, memoryRoot, 0o700)

	mkdirWithMode(t, memoryRoot, 0o755)
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{MemoryStateRoot: memoryRoot})
	defer restored.Close()
	assertDirMode(t, memoryRoot, 0o700)
}

// A default state root whose mode cannot be changed leaves the session and its
// memory running.
func TestSessionKeepsMemoryWhenTheDefaultStateRootCannotBeTightened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can change the probe directory's mode")
	}
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	memoryRoot := filepath.Join(home, "evener")
	// /usr belongs to uid 0 on every supported host.
	if err := os.Symlink("/usr", memoryRoot); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.MemoryStateRoot = memoryRoot
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	if memoryNamespaceUnavailable(&s.cfg) {
		t.Fatal("new session lost memory")
	}
	s.Close()

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{MemoryStateRoot: memoryRoot})
	defer restored.Close()
	if memoryNamespaceUnavailable(&restored.cfg) {
		t.Fatal("restored session lost memory")
	}
}

func assertDirMode(t *testing.T, dir string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %#o, want %#o", dir, got, want)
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
