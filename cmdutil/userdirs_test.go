package cmdutil

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars"
)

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
