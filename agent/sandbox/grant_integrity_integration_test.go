//go:build linux

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// These tests run real bubblewrap and assert on the host files outside the
// sandbox: what a sandboxed command can change must stay fixed by the policy
// the user chose.

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err == nil {
		t.Fatalf("%s was created outside the policy's writable roots", path)
	}
}

// A writable root that is now a link is not bound: the spawn is refused and the
// link's target stays untouched. That holds for a root inside another one, which
// has no bind of its own.
func TestBwrapRefusesAWritableRootThatIsNowALink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for name, rel := range map[string]string{"the workspace": "work", "a root inside it": "work/extra"} {
		t.Run(name, func(t *testing.T) {
			base := varTmpDir(t)
			work, outside, root := filepath.Join(base, "work"), filepath.Join(base, "outside"), filepath.Join(base, rel)
			for _, d := range []string{root, outside} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{root}}, work)

			if err := os.Rename(root, root+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, root); err != nil {
				t.Fatal(err)
			}
			_, err := confineAndRun(t, w, "/", "echo x > "+filepath.Join(root, "made"))
			requireAbsent(t, filepath.Join(outside, "made"))
			requirePolicyRefusal(t, err)
		})
	}
}

// A read root that resolves into the workspace (a dotfiles ~/.gitconfig) is
// bound from where it resolved when the policy was built. One that is elsewhere
// now refuses the spawn.
func TestBwrapBindsAReadRootInsideTheWorkspaceFromItsRecordedPlace(t *testing.T) {
	facts := requireRealBwrap(t)
	base := varTmpDir(t)
	home, work := filepath.Join(base, "home"), filepath.Join(base, "work")
	for _, d := range []string{home, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(work, "gitconfig")
	if err := os.WriteFile(config, []byte("[user]\n\tname = dotfiles\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(base, "note")
	if err := os.WriteFile(note, []byte("OUTSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	globalConfig := filepath.Join(home, ".gitconfig")
	if err := os.Symlink(config, globalConfig); err != nil {
		t.Fatal(err)
	}
	facts.Home = home
	facts.GitGlobalConfigPaths = []string{globalConfig}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted}, work)

	out, err := confineAndRun(t, w, work, "cat "+globalConfig)
	if err != nil || !strings.Contains(out, "dotfiles") {
		t.Fatalf("the global git config must stay readable through its link (err=%v):\n%s", err, out)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(note, config); err != nil {
		t.Fatal(err)
	}
	out, err = confineAndRun(t, w, work, "cat "+globalConfig)
	if strings.Contains(out, "OUTSIDE") {
		t.Fatalf("the command read a file outside the policy:\n%s", out)
	}
	requirePolicyRefusal(t, err)
}

// A protected git surface whose parent is a link is not pinned through the
// link: nothing is created at the link's target.
func TestBwrapRefusesAProtectedSurfaceBehindALinkedParent(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	work, outside := filepath.Join(base, "work"), filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, work, "init", "-q")
	gittest.Run(t, work, "config", "include.path", "sub/inc.cfg")
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)

	sub := filepath.Join(work, ".git", "sub")
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, sub); err != nil {
		t.Fatal(err)
	}
	_, err := confineAndRun(t, w, work, "true")
	requireAbsent(t, filepath.Join(outside, "inc.cfg"))
	requirePolicyRefusal(t, err)
}

// A masked path whose parent became a link refuses the spawn.
func TestBwrapRefusesAMaskBehindALinkedParent(t *testing.T) {
	facts := requireRealBwrap(t)
	work := varTmpDir(t)
	facts.Home = t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "note"), []byte("OUTSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mask := filepath.Join(work, "keys", "note")
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, DenylistAdd: []string{mask}}, work)

	if err := os.Symlink(outside, filepath.Join(work, "keys")); err != nil {
		t.Fatal(err)
	}
	out, err := confineAndRun(t, w, work, "cat "+mask)
	if strings.Contains(out, "OUTSIDE") {
		t.Fatalf("a masked path was readable through a linked parent:\n%s", out)
	}
	requirePolicyRefusal(t, err)
}

// In restricted mode a read root that is granted writable stays writable: the
// worktree inside an extra writable parent, and a linked worktree's common dir
// inside the main checkout given as an extra writable root.
func TestBwrapRestrictedKeepsReadRootsGrantedWritableWritable(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	t.Run("worktree inside an extra writable parent", func(t *testing.T) {
		base := varTmpDir(t)
		repo := filepath.Join(base, "repo")
		if err := os.Mkdir(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "init", "-q")
		w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted, ExtraWritableRoots: []string{base}}, repo)
		if out, err := confineAndRun(t, w, repo, "echo x > written"); err != nil {
			t.Fatalf("a write in the worktree failed: %v\n%s", err, out)
		}
	})
	t.Run("common dir inside the main checkout as an extra writable root", func(t *testing.T) {
		main, linked, _ := ordinaryGitFixture(t)
		w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted, ExtraWritableRoots: []string{main}}, linked)
		script := "export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com\n" +
			"git commit -q --allow-empty -m inside"
		if out, err := confineAndRun(t, w, linked, script); err != nil {
			t.Fatalf("a commit in the linked worktree failed: %v\n%s", err, out)
		}
	})
}

// In restricted mode an extra writable root configured through an absolute
// link is writable through that spelling, whether the link sits inside the
// worktree (visible in the sandbox) or outside every bound directory.
func TestBwrapRestrictedExtraRootThroughAnAbsoluteLink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for name, linkIn := range map[string]func(base, ws string) string{
		"inside the worktree":      func(_, ws string) string { return filepath.Join(ws, "datalink") },
		"outside every bound root": func(base, _ string) string { return filepath.Join(base, "datalink") },
	} {
		t.Run(name, func(t *testing.T) {
			base := varTmpDir(t)
			ws, data := filepath.Join(base, "ws"), filepath.Join(base, "data")
			for _, d := range []string{ws, data} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, ws, "init", "-q")
			link := linkIn(base, ws)
			if err := os.Symlink(data, link); err != nil {
				t.Fatal(err)
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted, ExtraWritableRoots: []string{link}}, ws)
			if out, err := confineAndRun(t, w, ws, "echo x > "+filepath.Join(link, "written")); err != nil {
				t.Fatalf("a write through the extra root's link failed: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(data, "written")); err != nil {
				t.Fatalf("the write did not land in the extra root: %v", err)
			}
		})
	}
}

// In restricted mode an extra root configured through a link shows the same
// masks and read-only git surfaces at that spelling as at its own path.
func TestBwrapRestrictedExtraRootKeepsItsProtectionsThroughItsLink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	data := filepath.Join(base, "data")
	ws := filepath.Join(data, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, ws, "init", "-q")
	secret := filepath.Join(data, "secret")
	if err := os.WriteFile(secret, []byte("MASKED-CONTENT\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, base)
	for name, policy := range map[string]SandboxPolicy{
		"writable":  {ExtraWritableRoots: []string{link}},
		"read-only": {ExtraReadRoots: []string{link}},
	} {
		t.Run(name, func(t *testing.T) {
			policy.Mode, policy.DenylistAdd = ModeRestricted, []string{secret}
			w := grantWrapper(t, facts, policy, ws)
			script := "ls " + link + "/ws/.git/HEAD && { cat " + link + "/secret; echo x >> " + link + "/ws/.git/config; }"
			out, err := confineAndRun(t, w, ws, script)
			if _, refused := errors.AsType[*RefusalError](err); refused || !strings.Contains(out, "HEAD") {
				t.Fatalf("the extra root is not reachable through its link (err=%v):\n%s", err, out)
			}
			if strings.Contains(out, "MASKED-CONTENT") {
				t.Errorf("a masked file is readable through the extra root's link:\n%s", out)
			}
			config := filepath.Join(ws, ".git", "config")
			if treeOf(t, base)[config] != before[config] {
				t.Errorf("the git config is writable through the extra root's link")
			}
		})
	}
}

// In a read-anywhere mode an extra root configured through a link kept under
// /tmp or /dev/shm, which the sandbox replaces with its own, is still reachable
// at that spelling, with the masks of its own path.
func TestBwrapExtraRootIsReachableThroughALinkInAPrivateDirectory(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for _, private := range []string{"/tmp", "/dev/shm"} {
		for kind, writable := range map[string]bool{"writable": true, "read-only": false} {
			t.Run(private+" "+kind, func(t *testing.T) {
				failIfSkipped(t)
				links, err := os.MkdirTemp(private, "sbxgrant-")
				if err != nil {
					t.Skipf("create a fixture in %s: %v", private, err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(links) })
				base := varTmpDir(t)
				ws, data := filepath.Join(base, "ws"), filepath.Join(base, "data")
				for _, d := range []string{ws, data} {
					if err := os.Mkdir(d, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				secret := filepath.Join(data, "secret")
				for path, content := range map[string]string{secret: "MASKED-CONTENT\n", filepath.Join(data, "note"): "READABLE\n"} {
					if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(links, "link")
				if err := os.Symlink(data, link); err != nil {
					t.Fatal(err)
				}
				policy := SandboxPolicy{Mode: ModeWorkspaceWrite, DenylistAdd: []string{secret}, ExtraReadRoots: []string{link}}
				if writable {
					policy.ExtraReadRoots, policy.ExtraWritableRoots = nil, []string{link}
				}
				w := grantWrapper(t, facts, policy, ws)
				out, err := confineAndRun(t, w, ws, "cat "+link+"/note "+link+"/secret; echo x > "+link+"/made")
				if !strings.Contains(out, "READABLE") {
					t.Errorf("the extra root is not reachable through its link (err=%v):\n%s", err, out)
				}
				if strings.Contains(out, "MASKED-CONTENT") {
					t.Errorf("a masked file is readable through the extra root's link:\n%s", out)
				}
				if _, err := os.Lstat(filepath.Join(data, "made")); (err == nil) != writable {
					t.Errorf("a file written through the link: %v, want it kept only for a writable root", err)
				}
			})
		}
	}
}

// A read-only session in a checkout whose .git is a link to a git dir beside
// it runs its commands, and its git config stays unwritable.
func TestBwrapReadOnlyCheckoutWithALinkedGitDirRunsCommands(t *testing.T) {
	facts := requireRealBwrap(t)
	base := varTmpDir(t)
	facts.Home = filepath.Join(base, "home")
	store := filepath.Join(base, "wt", "store.git")
	wt := filepath.Join(base, "wt", "repo")
	for _, d := range []string{facts.Home, filepath.Join(store, "objects"), filepath.Join(store, "refs"), wt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(store, "config")
	for name, content := range map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\n\trepositoryformatversion = 0\n"} {
		if err := os.WriteFile(filepath.Join(store, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../store.git", filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeReadOnly}, wt)
	marker := filepath.Join(w.ScratchDir(), "ran")
	out, err := confineAndRun(t, w, wt, "echo x >> "+filepath.Join(wt, ".git", "config")+"; echo x > "+marker)
	if _, refused := errors.AsType[*RefusalError](err); refused {
		t.Fatalf("the command was refused: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("the command did not run (err=%v):\n%s", err, out)
	}
	if got, _ := os.ReadFile(config); strings.Contains(string(got), "x\n") {
		t.Fatalf("a read-only session wrote the git config:\n%s", got)
	}
}

func TestBwrapPinsATempBaseInsideTheWorkspace(t *testing.T) {
	checkTempBaseInsideTheWorkspaceStays(t, requireRealBwrap(t))
}

func TestBwrapDirectoriesAboveProtectedNamesStayAndTheProtectionsShow(t *testing.T) {
	checkDirectoriesAboveProtectedNamesStay(t, requireRealBwrap(t))
}

// The sandbox's own /tmp and /dev/shm lack the host's links, so a workspace, or
// a command's directory, that is reached through one there runs at the directory
// the link leads to.
func TestBwrapRunsAtADirectoryReachedThroughALink(t *testing.T) {
	facts := requireRealBwrap(t)
	for base, checkout := range map[string]func(*testing.T) string{"tmp": tmpMainCheckout, "dev shm": devShmMainCheckout} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			t.Run(base+"/"+mode.String(), func(t *testing.T) {
				facts := facts
				facts.Home = t.TempDir()
				beside := checkout(t)
				elsewhere := filepath.Join(varTmpDir(t), "main")
				gittest.Run(t, "", "init", "-q", elsewhere)
				for _, workspace := range []string{beside, elsewhere} {
					link := checkout(t) + "/link"
					if err := os.Symlink(workspace, link); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(filepath.Join(workspace, "sub"), 0o755); err != nil {
						t.Fatal(err)
					}
					for opened, cwd := range map[string]string{link: link, link + "/sub": link + "/sub", workspace: link} {
						w := grantWrapper(t, facts, SandboxPolicy{Mode: mode}, opened)
						script := "pwd -P"
						if mode != ModeReadOnly {
							script += "; echo x > written && rm written"
						}
						out, err := confineAndRun(t, w, cwd, script)
						if want := identifier.ResolveClean(cwd); err != nil || strings.TrimSpace(out) != want {
							t.Errorf("session at %s, command at %s: %v, ran at %q, want %q", opened, cwd, err, out, want)
						}
					}
				}
			})
		}
	}
}
