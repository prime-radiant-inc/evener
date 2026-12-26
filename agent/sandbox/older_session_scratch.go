package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Evener once kept a root session's scratch tree directly in the temp base, or in
// the user cache dir when the workspace contained the temp dir:
// <base>/evener-scratch-<rootID>/<sessionID>. A session that has its scratch there
// reopens it in place, so the paths in its transcript stay valid. New scratch
// never goes there. This file and its callers can go once no session is left with
// scratch in an older tree.
const olderScratchTreePrefix = "evener-scratch-"

// olderScratchUserCacheDir is os.UserCacheDir. Tests swap it to keep to fixtures.
var olderScratchUserCacheDir = os.UserCacheDir

// isOlderScratchTree reports whether dir is named as an older scratch tree.
func isOlderScratchTree(dir string) bool {
	return strings.HasPrefix(filepath.Base(dir), olderScratchTreePrefix)
}

// olderSessionScratchDirPath is SessionScratchDirPath in an older tree.
func olderSessionScratchDirPath(base, rootID, sessionID string) string {
	if !safeScratchName(rootID) || !safeScratchName(sessionID) {
		return ""
	}
	return filepath.Join(base, olderScratchTreePrefix+rootID, sessionID)
}

// olderScratchBases are the bases an older tree may be in: those scratch lives in
// now, and the user cache dir.
func olderScratchBases(extra ...string) []string {
	bases := SessionScratchTreeBases(extra...)
	if cache, err := olderScratchUserCacheDir(); err == nil {
		bases = appendUnique(bases, resolvedPlace(cache))
	}
	return bases
}

// rootScratchTrees returns the trees in one base that can hold the scratch of the
// root session scratchDir belongs to, its own first. A root whose scratch is in an
// older tree and its new delegates have theirs in different trees. The other tree
// is listed only if this user owns it. Nil for a disposable scratch.
func rootScratchTrees(scratchDir string) []string {
	tree := scratchTreeOf(scratchDir)
	if tree == "" {
		return nil
	}
	base, rootID := SessionScratchBaseOf(scratchDir), SessionScratchTreeRootOf(scratchDir)
	trees := []string{tree}
	for _, other := range []string{
		filepath.Join(UserTempDir(base), scratchTreeName, rootID),
		filepath.Join(base, olderScratchTreePrefix+rootID),
	} {
		if !slices.Contains(trees, other) && ownedDirs(scratchTreeDirs(other)...) {
			trees = append(trees, other)
		}
	}
	return trees
}
