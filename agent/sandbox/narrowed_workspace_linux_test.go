package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBwrapNarrowedFolderCommits(t *testing.T) {
	facts := requireRealBwrap(t)
	testNarrowedFolderCommits(t, varTmpDir(t), facts)
}

// The repository's other files stay visible, read-only, where the sandbox has a
// private directory of its own, so git does not take them for deleted.
func TestBwrapNarrowedFolderCommitsUnderAPrivateDirectory(t *testing.T) {
	facts := requireRealBwrap(t)
	for _, parent := range []string{"/tmp", "/dev/shm"} {
		t.Run(filepath.Base(parent), func(t *testing.T) {
			testNarrowedFolderCommits(t, privateParentDir(t, parent), facts)
		})
	}
}

// A session's own directories stay writable, and a masked one stays hidden, when
// they are in the repository.
func TestBwrapNarrowedFolderKeepsSessionDirsAndMasks(t *testing.T) {
	facts := requireRealBwrap(t)
	home, facts := homeRepository(t, privateParentDir(t, "/tmp"), facts)
	dirs := SessionDirs{Scratch: filepath.Join(home, "temp", "scratch"), Tmp: filepath.Join(home, "temp", "tmp")}
	secret := filepath.Join(home, ".ssh", "id")
	for _, dir := range []string{dirs.Scratch, dirs.Tmp, filepath.Dir(secret)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(home, "proj")
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, proj)
	w, err := NewWrapper(rp, rp.HostBinaryPath(), dirs)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := confineAndRun(t, w, proj, `
		set -e
		echo x > `+dirs.Scratch+`/f; echo x > `+dirs.Tmp+`/f
		test -e ../other/tracked
		test ! -e `+secret+`
		! touch ../temp/added`); err != nil {
		t.Errorf("%v\n%s", err, out)
	}
}

func privateParentDir(t *testing.T, parent string) string {
	t.Helper()
	failIfSkipped(t)
	dir, err := os.MkdirTemp(parent, "sbxgrant-")
	if err != nil {
		t.Skipf("create a fixture in %s: %v", parent, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
