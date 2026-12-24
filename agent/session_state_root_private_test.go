//go:build linux || darwin

package agent

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
			assertOwnerOnlyDir(t, tc.root)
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
	assertOwnerOnlyDir(t, dir)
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

// A memory root that cannot be made owner-only leaves memory unavailable and
// logs a warning for the session; the session itself still starts and resumes.
// Not parallel: it swaps the default slog handler.
func TestSessionStartsWithMemoryUnavailableWhenItsMemoryRootIsForeign(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if os.Geteuid() == 0 {
		t.Skip("root owns the probe directory")
	}
	// The filesystem root is owned by uid 0 on every supported host.
	const foreignRoot = "/"
	dir := t.TempDir()
	cfg := minimalTestSessionConfig(t)
	cfg.StateDir = dir
	cfg.MemoryStateRoot = foreignRoot
	s := newSession(t, withDir(dir), withConfig(cfg))
	id := s.ID()
	if !memoryNamespaceUnavailable(s.cfg) {
		t.Fatal("new session kept memory on a foreign-owned memory root")
	}
	s.Close()

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{MemoryStateRoot: foreignRoot})
	defer restored.Close()
	if !memoryNamespaceUnavailable(restored.cfg) {
		t.Fatal("restored session kept memory on a foreign-owned memory root")
	}
	warnings := 0
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "session="+id) {
			warnings++
		}
	}
	if got := warnings; got != 2 {
		t.Fatalf("session warnings = %d, want one each for start and resume; log:\n%s", got, logged.String())
	}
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
