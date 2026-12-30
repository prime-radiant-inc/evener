//go:build unix

package jobview

import (
	"path/filepath"
	"testing"
)

// TestOpenJobOutputFileRefusesSymlinkedBucketRoot proves the projects-dir root
// keeps the project bucket a no-followed walked component: a bucket directory
// swapped for a symlink after the locate is refused at open, not followed.
// Rooting the walk at the bucket itself would open the symlink as the walk
// root and read through it.
//
// Unix-only: the refusal is the descriptor walk's openat(O_NOFOLLOW) on the
// first walked component. The portable fallback has no openat and only refuses
// a symlinked root, so it follows a symlinked bucket and this invariant does not
// hold there — hence the build tag rather than a runtime skip.
func TestOpenJobOutputFileRefusesSymlinkedBucketRoot(t *testing.T) {
	t.Parallel()
	// The honest bucket lives under a foreign state home; the layout bucket
	// name is a symlink to it.
	attackerBucket := filepath.Join(t.TempDir(), "evener", "projects", outputTestProject)
	layoutBucket := filepath.Join(t.TempDir(), "evener", "projects", outputTestProject)
	checkSymlinkedOutputDir(t, layoutBucket, attackerBucket, filepath.Join("sessions", "owner", "jobs", "output.log"))
}
