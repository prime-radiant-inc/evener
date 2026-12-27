package execenv

import (
	"os"
	"path/filepath"
	"testing"
)

// localStructuralMainRoot answers every .git layout directly. Returning
// unhandled would hand the question to the Git binary.
func TestLocalStructuralMainRoot(t *testing.T) {
	cases := []struct {
		name        string
		setup       func(t *testing.T, dir string)
		wantRootDir bool
		wantGit     bool
		wantHandled bool
		wantErr     bool
	}{
		{
			name: "git directory resolves to itself",
			setup: func(t *testing.T, dir string) {
				if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			wantRootDir: true,
			wantGit:     true,
			wantHandled: true,
		},
		{
			name:        "no git entry resolves as non-git",
			setup:       func(*testing.T, string) {},
			wantGit:     false,
			wantHandled: true,
		},
		{
			name: "malformed pointer is refused as git",
			setup: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("not a gitdir pointer"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantGit:     true,
			wantHandled: true,
			wantErr:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			root, isGit, handled, err := localStructuralMainRoot(dir)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error for malformed Git pointer")
				}
			} else if err != nil {
				t.Fatalf("localStructuralMainRoot: %v", err)
			}
			if isGit != tc.wantGit || handled != tc.wantHandled {
				t.Errorf("isGit=%v handled=%v, want %v and %v", isGit, handled, tc.wantGit, tc.wantHandled)
			}
			wantRoot := ""
			if tc.wantRootDir {
				wantRoot = evalSym(t, dir)
			}
			if root != wantRoot {
				t.Errorf("root = %q, want %q", root, wantRoot)
			}
		})
	}
}

// TestLocalStructuralMainRoot_ReadGitFileError covers the ReadFile error path
// (line 127-128): a .git file that cannot be read returns an error.
func TestLocalStructuralMainRoot_ReadGitFileError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root, cannot test permission errors")
	}
	dir := t.TempDir()
	gitFile := filepath.Join(dir, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: /somewhere"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Remove read permission.
	if err := os.Chmod(gitFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(gitFile, 0o644) })
	_, _, _, err := localStructuralMainRoot(dir)
	if err == nil {
		t.Fatal("expected read error for unreadable .git file")
	}
}
