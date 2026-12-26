//go:build linux || darwin

package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// checkRootsKeepTheirPlace checks every folder a session may write: its
// workspace, in a git repository or not, an extra write root, its scratch and
// its temp. A command cannot put a link in the place of one. When something
// outside the sandbox does, there or above the workspace, commands are refused
// until the folder is back. The workspace is opened through a link, which works
// like any other. run runs one command.
func checkRootsKeepTheirPlace(t *testing.T, facts HostFacts, run func(w *Wrapper, cwd, script string) error) {
	t.Helper()
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		for _, c := range []struct {
			git   bool
			moved string
		}{{false, "above/workspace"}, {true, "above/workspace"}, {false, "above"}, {true, "extra"}, {false, "scratch"}, {false, "tmp"}} {
			t.Run(fmt.Sprintf("%s/git=%v/%s", mode, c.git, c.moved), func(t *testing.T) {
				base := varTmpDir(t)
				cwd, other, extra := filepath.Join(base, "above", "workspace"), filepath.Join(base, "other"), filepath.Join(base, "extra")
				dirs := SessionDirs{Scratch: filepath.Join(base, "scratch"), Tmp: filepath.Join(base, "tmp")}
				for _, dir := range []string{cwd, filepath.Join(other, "workspace"), extra, dirs.Scratch, dirs.Tmp} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if c.git {
					gittest.Run(t, cwd, "init", "-q")
				}
				opened := filepath.Join(base, "opened")
				if err := os.Symlink(cwd, opened); err != nil {
					t.Fatal(err)
				}
				rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: []string{extra}}, facts, opened)
				if err != nil {
					t.Fatal(err)
				}
				w, err := NewWrapper(rp, rp.HostBinaryPath(), dirs)
				if err != nil {
					t.Fatal(err)
				}
				place := filepath.Join(base, c.moved)
				if err := run(w, opened, fmt.Sprintf("cd /; mv %[1]s %[1]s.old; rmdir %[1]s; ln -sfn %[2]s %[1]s; true", place, other)); err != nil {
					t.Fatalf("a workspace opened through a link: %v", err)
				}
				if !isRealDir(place) {
					t.Fatalf("a command replaced %s", place)
				}
				writes := fmt.Sprintf("for d in %s %s %s %s; do echo x > $d/file || exit 1; done", cwd, extra, dirs.Scratch, dirs.Tmp)
				if err := run(w, opened, writes); err != nil {
					t.Fatalf("nothing changed: %v", err)
				}

				if err := os.Rename(place, place+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(other, place); err != nil {
					t.Fatal(err)
				}
				err = run(w, opened, writes)
				requirePolicyRefusal(t, err)
				if !strings.Contains(err.Error(), place) {
					t.Errorf("%v does not name %s", err, place)
				}
				for _, file := range []string{filepath.Join(other, "file"), filepath.Join(other, "workspace", "file")} {
					if _, err := os.Lstat(file); err == nil {
						t.Errorf("a command wrote %s", file)
					}
				}

				if err := os.Remove(place); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(place+".old", place); err != nil {
					t.Fatal(err)
				}
				if err := run(w, opened, writes); err != nil {
					t.Errorf("with the folder back: %v", err)
				}
			})
		}
	}
}

// runConfined runs a command under the real sandbox.
func runConfined(t *testing.T) func(w *Wrapper, cwd, script string) error {
	return func(w *Wrapper, cwd, script string) error {
		out, err := confineAndRun(t, w, cwd, script)
		if err != nil {
			t.Logf("output: %s", out)
		}
		return err
	}
}

func TestSeatbeltRefusesAMovedRoot(t *testing.T) {
	checkRootsKeepTheirPlace(t, hostWithHome(t, "darwin"), func(w *Wrapper, _, _ string) error {
		return w.checkSpawn(w.Policy().spawnNames())
	})
}

func TestBwrapRootsKeepTheirPlace(t *testing.T) {
	checkRootsKeepTheirPlace(t, requireRealBwrap(t), runConfined(t))
}

// The profile names each writable root and session directory by the place the
// session recorded, whatever is there when it is built.
func TestSeatbeltProfileGrantsRootsAtTheirRecordedPlace(t *testing.T) {
	base := varTmpDir(t)
	other := filepath.Join(base, "other")
	roots := map[string]string{}
	for _, name := range []string{"workspace", "extra", "scratch", "tmp"} {
		roots[name] = filepath.Join(base, name)
	}
	for _, dir := range []string{other, roots["workspace"], roots["extra"], roots["scratch"], roots["tmp"]} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: []string{roots["extra"]}}, hostWithHome(t, "darwin"), roots["workspace"])
		if err != nil {
			t.Fatal(err)
		}
		dirs := SessionDirs{Scratch: roots["scratch"], Tmp: roots["tmp"]}
		for name, root := range roots {
			if err := os.Rename(root, root+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, root); err != nil {
				t.Fatal(err)
			}
			_, params := SeatbeltPolicy(rp, dirs, identifier.ResolveClean)
			for _, p := range params {
				if p.Path == other {
					t.Errorf("%s, %s replaced by a link: %s names where the link leads", mode, name, p.Key)
				}
			}
			if err := os.Remove(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(root+".old", root); err != nil {
				t.Fatal(err)
			}
		}
	}
}
