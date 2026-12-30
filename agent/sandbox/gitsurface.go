package sandbox

import (
	"path/filepath"
	"strings"
)

// inertContent returns what evener creates at an absent protected surface of l
// before bubblewrap pins it read-only, and whether that is a directory.
//
// bubblewrap grants and denies by mounting, and a mount needs a target, so a
// missing protected name must exist before it can be pinned. Evener creates it
// itself, beneath its writable root's descriptor without following links
// (checkSpawn), rather than let bwrap create the mountpoint by path. The
// result survives the session, so each surface gets content git reads as
// carrying no directive:
//
//   - hooks, and Evener's per-user temp directory, are directories; an empty
//     hooks directory is what git expects of a repository with no hooks.
//   - commondir holds "../.." in this worktree's own entry
//     (<common>/worktrees/<id>) and "." in a git dir that is its own common dir,
//     the only content git accepts in each. An empty commondir is fatal to git.
//   - config, config.worktree and include targets are empty files: an empty git
//     config carries no directive.
func (l GitLayout) inertContent(path string) (content string, dir bool) {
	base := filepath.Base(path)
	switch {
	case base == "hooks" || isUserTempDirName(base):
		return "", true
	case base == "commondir" && l.GitDir != l.CommonDir && filepath.Dir(path) == l.GitDir:
		return "../..\n", false
	case base == "commondir":
		return ".\n", false
	default:
		return "", false
	}
}

// isUserTempDirName reports whether name is a per-user temp directory's name
// (UserTempDir).
func isUserTempDirName(name string) bool {
	uid, ok := strings.CutPrefix(name, userTempDirPrefix)
	return ok && uid != "" && strings.Trim(uid, "0123456789") == ""
}
