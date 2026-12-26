package sandbox

import "testing"

func TestBwrapNarrowedFolderCommits(t *testing.T) {
	facts := requireRealBwrap(t)
	testNarrowedFolderCommits(t, varTmpDir(t), facts)
}
