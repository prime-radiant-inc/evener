package filecheck

import (
	"fmt"
	"os"
	"path/filepath"
)

// SymlinkErrorDeep returns an error if path or any of its existing path
// components between root (exclusive) and path (inclusive) is a symlink, nil
// otherwise. A non-existent path returns nil — the caller's own existence
// check (os.Stat) handles missing files. Symlinked buckets, sessions/
// directories, and transcript files are rejected on the agent-side read
// paths: a symlink can point outside the state root and expose transcripts
// from elsewhere. enumerateBuckets already skips symlinked bucket dirs;
// this guards the explicit proj: branch (which resolves the bucket dir
// directly, bypassing enumeration), the current-session fast-path, and the
// transcript files (including symlinked intermediate sessions/ dirs).
//
// The walk is bounded by root: components at or above root are NOT checked.
// root is the trusted ancestor — the state home (for sibling-bucket paths)
// or the current bucket dir (for current-bucket paths). Checking ancestors
// above the state root is a functional regression on hosts where the state
// root lives under a symlinked path (macOS /var → /private/var, symlinked
// $HOME or $XDG_STATE_HOME): every read would fail even though nothing
// under the state root is a symlink. The threat model covers symlinks
// *within* the state root, not ancestors of a runtime-configured path.
//
// os.Lstat on the final path reports whether that path itself is a symlink,
// but does not detect a symlinked intermediate directory: Lstat follows every
// path element except the last. A component walk that Lstats each prefix
// catches symlinked sessions/ and other intermediate dirs.
func SymlinkErrorDeep(path, root string) error {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	// Walk from the longest prefix downward, Lstat each existing component
	// between root (exclusive) and the final path (exclusive). This catches
	// symlinked parent dirs (e.g. sessions/) before the final file.
	dir := filepath.Dir(path)
	for dir != root && dir != "" && dir != string(filepath.Separator) && dir != "." {
		info, _ := os.Lstat(dir)
		if info != nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path %q traverses a symlink (%q): symlinks are not allowed here", path, dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	// Lstat the final path itself.
	info, _ := os.Lstat(path)
	if info != nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("path %q is a symlink: symlinks are not allowed here", path)
	}
	return nil
}
