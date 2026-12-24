//go:build linux || darwin

package userdirs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsurePrivateStateRootCreatesMissingRootOwnerOnly(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "state", "evener")
	if err := EnsurePrivateStateRoot(root); err != nil {
		t.Fatalf("EnsurePrivateStateRoot: %v", err)
	}
	assertMode(t, root, 0o700)
}

func TestEnsurePrivateStateRootTightensLooseRootAndKeepsItsContents(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "evener")
	sub := filepath.Join(root, "projects")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sub, "meta.json")
	if err := os.WriteFile(file, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o775); err != nil {
		t.Fatal(err)
	}

	if err := EnsurePrivateStateRoot(root); err != nil {
		t.Fatalf("EnsurePrivateStateRoot: %v", err)
	}
	assertMode(t, root, 0o700)
	// Only the root is tightened: existing children keep their modes, so the
	// owner's own tools read them exactly as before.
	assertMode(t, sub, 0o755)
	assertMode(t, file, 0o644)
	if _, err := os.ReadFile(file); err != nil {
		t.Fatalf("read existing state after tightening: %v", err)
	}
}

func TestEnsurePrivateStateRootRefusesRootOwnedByAnotherUser(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root owns the probe directory")
	}
	// The filesystem root is owned by uid 0 on every supported host.
	err := EnsurePrivateStateRoot("/")
	if !errors.Is(err, ErrStateRootNotOwned) {
		t.Fatalf("EnsurePrivateStateRoot(/) error = %v, want ErrStateRootNotOwned", err)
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
