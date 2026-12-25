package agent

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The PATH reorder must never change WHICH git the suite runs, only how fast it
// starts. Same version before and after is the whole safety property.
func TestFastGitPathKeepsTheSameGitVersion(t *testing.T) {
	t.Parallel()
	before, err := exec.Command("git", "--version").Output()
	if err != nil {
		t.Skip("git not available")
	}
	// TestMain already applied the reorder, so this asserts the post-state
	// against a git resolved without the injected directory.
	dir := fastGitDirForTest
	if dir == "" {
		t.Skip("no fast-git directory was injected on this platform/toolchain")
	}
	stripped := removePathEntry(os.Getenv("PATH"), dir)
	cmd := exec.Command("git", "--version")
	cmd.Env = append(os.Environ(), "PATH="+stripped)
	after, err := cmd.Output()
	if err != nil {
		t.Fatalf("git --version without the fast dir: %v", err)
	}
	if strings.TrimSpace(string(before)) != strings.TrimSpace(string(after)) {
		t.Fatalf("PATH reorder changed the git version: with=%q without=%q",
			strings.TrimSpace(string(before)), strings.TrimSpace(string(after)))
	}
}

// removePathEntry drops every occurrence of dir from a PATH value.
func removePathEntry(path, dir string) string {
	parts := strings.Split(path, string(os.PathListSeparator))
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != dir {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, string(os.PathListSeparator))
}
