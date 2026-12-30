//go:build linux || darwin

package execenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMakeEmptyDirBelow(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	elsewhere := t.TempDir()
	if err := os.Symlink(base, filepath.Join(elsewhere, "alias")); err != nil {
		t.Skipf("symlink: %v", err)
	}

	// Symlinks in the base are the user's own layout.
	for _, wantMade := range []bool{true, false} {
		dir, made, err := MakeEmptyDirBelow(filepath.Join(elsewhere, "alias"), "a/b")
		if err != nil || made != wantMade || dir != filepath.Join(base, "a", "b") {
			t.Fatalf("MakeEmptyDirBelow = %q, %v, %v; want %q, made %v", dir, made, err, filepath.Join(base, "a", "b"), wantMade)
		}
	}

	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(base, "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "a", "b", "held"), nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, rel := range []string{"linked", "linked/below", "a/b"} {
		if dir, _, err := MakeEmptyDirBelow(base, rel); err == nil {
			t.Errorf("MakeEmptyDirBelow(%q) = %q, want a refusal", rel, dir)
		}
	}
	if held, err := os.ReadDir(target); err != nil || len(held) != 0 {
		t.Fatalf("the symlink's target was written: %v (err %v)", held, err)
	}
}
