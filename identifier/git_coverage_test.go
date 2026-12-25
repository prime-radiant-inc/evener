package identifier

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestMainCheckoutLocal_RealGitRepo covers the gitBinaryMainRootLocal path
// where git rev-parse succeeds. This exercises the common-dir resolution,
// candidate check, and the toplevel fallback.
func TestMainCheckoutLocal_RealGitRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := mustMkdir(t, filepath.Join(t.TempDir(), "repo"))
	runGit(t, root, "init")
	runGit(t, root, "config", "user.email", "t@t")
	runGit(t, root, "config", "user.name", "t")

	gotRoot, isGit, err := mainCheckoutLocal(root)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !isGit {
		t.Fatal("expected isGit=true for a real git repo")
	}
	// mainCheckoutLocal returns the main checkout root. For a non-worktree
	// repo, that's the repo directory itself (possibly resolved through git
	// rev-parse --show-toplevel).
	if gotRoot == "" {
		t.Fatal("expected non-empty root")
	}
}

// TestRunGitCmd_Failure covers the branch in runGitCmd where the git command
// fails (non-zero exit).
func TestRunGitCmd_Failure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Run a git command that will fail (rev-parse in a non-git directory).
	_, ok := runGitCmd(context.Background(), t.TempDir(), "rev-parse", "--git-common-dir")
	if ok {
		t.Fatal("expected runGitCmd to return ok=false in a non-git directory")
	}
}

func TestValidateLinkedWorktreePointer_TargetNotDir(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "file")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLinkedWorktreePointer("gitdir: "+target, dir, dir); err == nil {
		t.Fatal("expected error for a pointer whose target is a file")
	}
}
