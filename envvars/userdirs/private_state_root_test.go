//go:build linux || darwin

package userdirs

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareStateDirCreatesMissingDirsOwnerOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	defaultRoot := filepath.Join(home, "evener")
	chosen := filepath.Join(t.TempDir(), "chosen", "state")
	for _, dir := range []string{defaultRoot, chosen} {
		PrepareStateDir(dir)
		assertMode(t, dir, 0o700)
	}
}

func TestPrepareStateDirTightensTheDefaultRootAndKeepsItsContents(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	root := filepath.Join(home, "evener")
	bucket := filepath.Join(root, "projects", "project-0123456789")
	mkdirMode(t, bucket, 0o755)
	file := filepath.Join(bucket, "meta.json")
	if err := os.WriteFile(file, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, bucket} {
		if err := os.Chmod(root, 0o775); err != nil {
			t.Fatal(err)
		}
		PrepareStateDir(dir)
		assertMode(t, root, 0o700)
		assertMode(t, bucket, 0o755)
		assertMode(t, file, 0o644)
	}
}

func TestPrepareStateDirKeepsTheModeOfAChosenDir(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := t.TempDir()
	chosen := filepath.Join(base, "state")
	// Laid out like a project bucket, but outside the default state root.
	lookalike := filepath.Join(base, "evener", "projects", "run-1")
	for _, dir := range []string{chosen, filepath.Join(base, "evener"), lookalike} {
		mkdirMode(t, dir, 0o755)
	}
	PrepareStateDir(chosen)
	PrepareStateDir(lookalike)
	for _, dir := range []string{chosen, filepath.Join(base, "evener"), lookalike} {
		assertMode(t, dir, 0o755)
	}
}

// Not parallel: it swaps the default slog handler.
func TestPrepareStateDirLogsAtMostOnceWhenTheDefaultRootCannotBeTightened(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can change the probe directory's mode")
	}
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	home := t.TempDir()
	t.Setenv("XDG_STATE_HOME", home)
	root := filepath.Join(home, "evener")
	// /usr belongs to uid 0 on every supported host.
	if err := os.Symlink("/usr", root); err != nil {
		t.Fatal(err)
	}
	PrepareStateDir(root)
	PrepareStateDir(root)
	if got := strings.Count(logged.String(), "\n"); got > 1 {
		t.Fatalf("logged %d lines, want at most 1:\n%s", got, logged.String())
	}
}

func mkdirMode(t *testing.T, dir string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(dir, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %#o, want %#o", path, got, want)
	}
}
