package skill

import (
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

// fixtureRoot is t.TempDir() with symlinks resolved, for a fixture whose
// expectations are built from a directory discovery reports back.
//
// projectSkillDirs resolves the working directory before it scans it, so a
// skill found under the project root comes back with the resolved spelling.
//
// The directories discovery takes as given -- a home, a user skills
// directory, an extra directory, a plugin's own directory -- are reported
// back as they were passed, and fixtures for those keep using t.TempDir().
// The step itself is internal/testfs.CanonicalTempDir, whose doc carries the
// macOS symlink mechanics; this name only keeps the package's existing
// fixtures readable.
func fixtureRoot(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}
