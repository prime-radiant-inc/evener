package cmdutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureUserConfigDirsCreatesExtensionRoots(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	// checkLegacyDataDirs also compares the home state root and the XDG state
	// root; isolate both from the developer's real environment so this test
	// exercises a clean-install fixture rather than the host machine's
	// actual home directory (see TestEnsureUserConfigDirsRefusesStranded* in
	// legacymigration_test.go for the guard's own coverage).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("EVENER_STATE_DIR", "")

	if err := EnsureUserConfigDirs(); err != nil {
		t.Fatalf("EnsureUserConfigDirs: %v", err)
	}

	for _, dir := range []string{
		filepath.Join(root, "evener"),
		filepath.Join(root, "evener", "skills"),
		filepath.Join(root, "evener", "plugins"),
	} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
	}
}

// Without an absolute config root startup creates no config directories, and
// in particular none under the working directory.
func TestEnsureUserConfigDirsWithoutConfigRootCreatesNothing(t *testing.T) {
	t.Setenv("HOME", "home")
	t.Setenv("XDG_CONFIG_HOME", "xdg")
	t.Setenv("XDG_STATE_HOME", "state")
	t.Setenv("EVENER_STATE_DIR", "")
	cwd := t.TempDir()
	t.Chdir(cwd)

	if err := EnsureUserConfigDirs(); err != nil {
		t.Fatalf("EnsureUserConfigDirs: %v", err)
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("EnsureUserConfigDirs created %v under the working directory", entries)
	}
}
