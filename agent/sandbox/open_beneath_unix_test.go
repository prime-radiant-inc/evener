//go:build linux || darwin

package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
)

// A workspace beneath a folder the user may enter but not list passes the
// spawn check, as opening its path does.
func TestSpawnCheckPassesBelowAFolderThatCannotBeListed(t *testing.T) {
	requireGit(t)
	closed := filepath.Join(clean(t.TempDir()), "closed")
	work := filepath.Join(closed, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, work, "init", "-q")
	if err := os.Chmod(closed, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	home := clean(t.TempDir())
	for name, facts := range map[string]HostFacts{
		"bubblewrap": bwrapFacts(home),
		"Seatbelt":   {OS: "darwin", Home: home, SandboxExecPath: "/usr/bin/sandbox-exec"},
	} {
		t.Run(name, func(t *testing.T) {
			grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)
		})
	}
}
