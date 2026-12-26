package cmdutil

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars"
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

func TestEnsureUserConfigDirsCases(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) string
		wantErr  bool
		wantDirs bool
		checkCwd bool
	}{
		{
			name: "creates extension roots",
			setup: func(t *testing.T) string {
				root := t.TempDir()
				t.Setenv(envvars.XDGConfigHome.Name, root)
				t.Setenv("HOME", t.TempDir())
				t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
				t.Setenv(envvars.EVENERStateDir.Name, "")
				return root
			},
			wantDirs: true,
		},
		{
			name: "surfaces mkdir error",
			setup: func(t *testing.T) string {
				base := filepath.Join(t.TempDir(), "afile")
				if err := os.WriteFile(base, []byte("x"), 0o600); err != nil {
					t.Fatalf("seed: %v", err)
				}
				t.Setenv(envvars.XDGConfigHome.Name, base)
				t.Setenv("HOME", t.TempDir())
				t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
				t.Setenv(envvars.EVENERStateDir.Name, "")
				return base
			},
			wantErr: true,
		},
		{
			name: "without config root creates nothing",
			setup: func(t *testing.T) string {
				t.Setenv("HOME", "home")
				t.Setenv(envvars.XDGConfigHome.Name, "xdg")
				t.Setenv(envvars.XDGStateHome.Name, "state")
				t.Setenv(envvars.EVENERStateDir.Name, "")
				cwd := t.TempDir()
				t.Chdir(cwd)
				return cwd
			},
			checkCwd: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tt.setup(t)
			err := EnsureUserConfigDirs()
			if (err != nil) != tt.wantErr {
				t.Fatalf("EnsureUserConfigDirs error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if tt.wantDirs {
				for _, d := range []string{
					filepath.Join(dir, "evener"),
					filepath.Join(dir, "evener", "skills"),
					filepath.Join(dir, "evener", "plugins"),
				} {
					info, err := os.Stat(d)
					if err != nil {
						t.Fatalf("expected dir %q to exist: err=%v", d, err)
					}
					if !info.IsDir() {
						t.Fatalf("%s is not a directory", d)
					}
				}
			}
			if tt.checkCwd {
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 0 {
					t.Fatalf("EnsureUserConfigDirs created %v under the working directory", entries)
				}
			}
		})
	}
}
