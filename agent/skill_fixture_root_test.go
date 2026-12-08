package agent

import (
	"testing"

	"primeradiant.com/evener/internal/testfs"
)

// skillFixtureRoot is t.TempDir() with symlinks resolved, for fixtures whose
// expectations are built from the directory they hand the session.
//
// Skill discovery reports the paths it scanned, and it scans resolved
// directories: projectSkillDirs runs filepath.EvalSymlinks over the working
// directory, and plugin.SkillSources does the same for each plugin directory,
// because a symlinked plugin and its target have to collide under one name
// rather than load twice. So every skill source that comes back — an
// envelope's Source and BaseDirectory, a diagnostic's Source — is the
// resolved spelling. The macOS symlink mechanics live in
// testfs.CanonicalTempDir's doc.
func skillFixtureRoot(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}
