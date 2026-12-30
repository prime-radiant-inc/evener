package schematest

import (
	"path/filepath"
	"testing"
)

// ResolvedPath is EvalSymlinks over a fixture path that must exist, for
// building expectations that must match what the session records:
// schema.CanonicalStateDir resolves the state dir to its physical path, and on
// macOS t.TempDir() is reached through /var or /tmp symlinks, so a raw fixture
// path and the canonical spelling are two names for one file there, and only
// the resolved spelling matches. On Linux the two spellings are identical and
// this is a no-op, which is why CI never sees it (skillFixtureRoot documents
// the same trap for skill discovery).
func ResolvedPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", path, err)
	}
	return resolved
}
