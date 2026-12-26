//go:build linux || darwin

package execenv

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
)

// A config may include a file by a path through a linked folder. The file tools
// keep the link and the file as they are and write everything else, by the path
// the project was opened at, by a relative path and by the real path.
func TestFileToolsWriteBesideAnIncludeThroughALinkedParent(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			base := realTempDir(t)
			real, parent := filepath.Join(base, "data", "me"), filepath.Join(base, "me")
			if err := os.MkdirAll(filepath.Join(real, "project", "kept"), 0o755); err != nil {
				t.Fatal(err)
			}
			opened := filepath.Join(parent, "project")
			for link, target := range map[string]string{parent: real, filepath.Join(real, "project", "folder"): "kept"} {
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, opened, "init", "-q")
			for _, included := range []string{"shared.cfg", "folder/other.cfg"} {
				if err := os.WriteFile(filepath.Join(opened, included), []byte("[user]\n\tname = x\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				gittest.Run(t, opened, "config", "--add", "include.path", filepath.Join(opened, included))
			}
			env := sbTestEnv(t, sandbox.SandboxPolicy{Mode: mode}, sbTestHost(realTempDir(t)), opened)
			for _, dir := range []string{opened, "", filepath.Join(real, "project")} {
				for _, file := range []string{"main.go", "kept/main.go"} {
					if _, err := env.WriteFile(filepath.Join(dir, file), "package main\n"); err != nil {
						t.Errorf("writing %s: %v", filepath.Join(dir, file), err)
					}
				}
				for _, held := range []string{"shared.cfg", "kept/other.cfg", "folder/other.cfg", "folder", ".git/config"} {
					if _, err := env.WriteFile(filepath.Join(dir, held), "x"); err == nil {
						t.Errorf("wrote %s", filepath.Join(dir, held))
					}
				}
			}
		})
	}
}
