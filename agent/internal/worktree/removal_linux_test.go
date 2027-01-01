//go:build linux

package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// Git says what is in a lane, so the check reads no ignored directory: one that
// cannot be read is no obstacle.
func TestLossCheckReadsNoIgnoredDirectory(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	main, lane := newRemovalLane(t)
	commitLaneFile(t, lane, ".gitignore", "cache/\n")
	if err := errors.Join(os.Mkdir(filepath.Join(lane, "cache"), 0o755), os.Mkdir(filepath.Join(lane, "cache", "sealed"), 0)); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	entry := strings.TrimSpace(gittest.Run(t, lane, "rev-parse", "--absolute-git-dir"))
	if err := RequireNothingToLose(makeGitRunner(t, main), lane, entry); err != nil {
		t.Fatalf("a clean lane is not removable: %v", err)
	}
}
