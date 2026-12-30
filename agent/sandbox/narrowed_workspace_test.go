//go:build linux || darwin

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// homeRepository makes a repository at base/home that holds evener's state dir and
// a tracked file in each of proj and other. It returns the home and the facts of a
// host whose home and state dir those are.
func homeRepository(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
	t.Helper()
	home := filepath.Join(base, "home")
	state := filepath.Join(home, ".local", "state", "evener")
	for _, dir := range []string{state, filepath.Join(home, "proj", "sub"), filepath.Join(home, "other")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"proj/tracked", "other/tracked"} {
		if err := os.WriteFile(filepath.Join(home, file), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := gitLayout("home repository", func() fstest.MapFS {
		made := t.TempDir()
		if err := os.CopyFS(made, os.DirFS(home)); err != nil {
			t.Fatal(err)
		}
		newRepository(t, made)
		gittest.Run(t, made, "add", "proj", "other")
		gittest.Run(t, made, "commit", "-q", "-m", "init")
		return readTree(t, filepath.Join(made, ".git"), withoutLogs)
	})
	if err := os.CopyFS(filepath.Join(home, ".git"), files); err != nil {
		t.Fatal(err)
	}
	facts.Home, facts.SessionStateDir, facts.EvenerStateRoots = home, state, []string{state}
	return home, facts
}

func narrowTestFacts(goos string) HostFacts {
	if goos == "darwin" {
		return HostFacts{OS: "darwin", SandboxExecPath: "/usr/bin/sandbox-exec"}
	}
	return bwrapFacts("")
}

// forEachSystem runs check with facts, a repository's, on a host of each system.
func forEachSystem(t *testing.T, facts HostFacts, check func(t *testing.T, facts HostFacts)) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			host := narrowTestFacts(goos)
			host.Home, host.SessionStateDir, host.EvenerStateRoots = facts.Home, facts.SessionStateDir, facts.EvenerStateRoots
			check(t, host)
		})
	}
}

// A session in a folder of a repository that holds evener's state gets that folder
// as its workspace, on both platforms, with the git data only where git can use it.
func TestAFolderOfARepositoryHoldingTheStateIsTheWorkspace(t *testing.T) {
	requireGit(t)
	for _, goos := range []string{"linux", "darwin"} {
		for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
			t.Run(goos+"/"+mode.String(), func(t *testing.T) {
				home, facts := homeRepository(t, clean(t.TempDir()), narrowTestFacts(goos))
				proj, commonDir := filepath.Join(home, "proj"), filepath.Join(home, ".git")
				rp := mustResolve(t, SandboxPolicy{Mode: mode}, facts, proj)
				for _, root := range rp.writableRoots() {
					if !identifier.PathUnder(root, proj) && !identifier.PathUnder(root, commonDir) {
						t.Errorf("%s is writable", root)
					}
				}
				if !slices.Contains(rp.FileTool.WriteRoots, proj) || !slices.Contains(rp.Spawned.WriteRoots, proj) {
					t.Errorf("the folder is not writable: %v, %v", rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
				}
				grantsGit := slices.Contains(rp.Spawned.WriteRoots, commonDir)
				if want := mode == ModeWorkspaceWrite; grantsGit != want {
					t.Errorf("git data granted: %t, want %t", grantsGit, want)
				}
				if grantsGit && (!slices.Contains(rp.Git.ProtectedPaths, filepath.Join(commonDir, "config")) ||
					!slices.Contains(rp.Git.ProtectedPaths, filepath.Join(commonDir, "hooks"))) {
					t.Errorf("git config and hooks are not protected: %v", rp.Git.ProtectedPaths)
				}
				line := EnforcementLine(rp)
				if !strings.Contains(line, proj) {
					t.Errorf("the startup line does not name the writable folder: %s", line)
				}
			})
		}
	}
}

// A folder that itself holds the state, by any spelling, stays refused, and a
// repository without the state keeps its whole root.
func TestOnlyAFolderWithoutTheStateIsNarrowedTo(t *testing.T) {
	requireGit(t)
	home, facts := homeRepository(t, clean(t.TempDir()), narrowTestFacts("linux"))
	link := filepath.Join(home, "proj", "to-local")
	symlink(t, filepath.Join(home, ".local"), link)
	for _, cwd := range []string{home, filepath.Join(home, ".local"), link, facts.SessionStateDir} {
		_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, cwd)
		requirePolicyRefusal(t, err)
	}
	facts.SessionStateDir, facts.EvenerStateRoots = "", nil
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, filepath.Join(home, "proj")); rp.Git.WorktreeRoot != home {
		t.Errorf("the workspace is %s, want the repository at %s", rp.Git.WorktreeRoot, home)
	}
}

// A session narrowed to a folder can move into it, to a worktree of the
// repository and back, but not to a folder beside it.
func TestReRootFromANarrowedFolder(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	home, facts := homeRepository(t, base, narrowTestFacts("linux"))
	proj, lane := filepath.Join(home, "proj"), filepath.Join(base, "lane")
	gittest.Run(t, home, "worktree", "add", "-q", lane)
	root := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, proj)
	inLane, err := root.ReRoot(lane)
	if err != nil {
		t.Fatalf("to a worktree of the repository: %v", err)
	}
	for from, rp := range map[string]*ResolvedPolicy{"the folder": &root, "the worktree": inLane} {
		for _, cwd := range []string{proj, filepath.Join(proj, "sub")} {
			if _, err := rp.ReRoot(cwd); err != nil {
				t.Errorf("from %s to %s: %v", from, cwd, err)
			}
		}
		for _, cwd := range []string{filepath.Join(home, "other"), home} {
			_, err := rp.ReRoot(cwd)
			requirePolicyRefusal(t, err)
		}
	}
	// A session that began in the worktree has no folder of the main checkout.
	fromLane := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, lane)
	_, err = fromLane.ReRoot(proj)
	requirePolicyRefusal(t, err)
}

// linkedGitDirRepository is homeRepository with a linked worktree, base/lane, and
// with its .git a link to proj/home.git.
func linkedGitDirRepository(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
	t.Helper()
	home, facts := homeRepository(t, base, facts)
	gitDir := filepath.Join(home, "proj", "home.git")
	if err := os.Rename(filepath.Join(home, ".git"), gitDir); err != nil {
		t.Fatal(err)
	}
	symlink(t, gitDir, filepath.Join(home, ".git"))
	gittest.Run(t, home, "config", "extensions.worktreeConfig", "true")
	gittest.Run(t, home, "worktree", "add", "-q", filepath.Join(base, "lane"))
	gittest.Run(t, filepath.Join(base, "lane"), "config", "--worktree", "user.name", "lane")
	return home, facts
}

// A folder that is in the repository's git dir is not narrowed to, in any writable
// mode and by either spelling, whether the session starts there or moves there.
func TestAFolderInTheGitDirIsNotNarrowedTo(t *testing.T) {
	requireGit(t)
	for name, repository := range map[string]func(*testing.T, string, HostFacts) (string, HostFacts){
		"git dir": func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gittest.Run(t, home, "worktree", "add", "-q", filepath.Join(base, "lane"))
			return home, facts
		},
		"linked git dir": linkedGitDirRepository,
	} {
		t.Run(name, func(t *testing.T) {
			home, facts := repository(t, clean(t.TempDir()), HostFacts{})
			forEachSystem(t, facts, func(t *testing.T, facts HostFacts) {
				started := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, filepath.Join(home, "other"))
				for _, gitDir := range slices.Compact([]string{filepath.Join(home, ".git"), clean(filepath.Join(home, ".git"))}) {
					for _, folder := range []string{"", "hooks", "worktrees", "worktrees/lane"} {
						cwd := filepath.Join(gitDir, folder)
						for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
							if _, err := Resolve(SandboxPolicy{Mode: mode}, facts, cwd); err == nil {
								t.Errorf("%s starts in %s", mode, cwd)
							}
						}
						if _, err := started.ReRoot(cwd); err == nil {
							t.Errorf("a session in the folder moves to %s", cwd)
						}
					}
				}
			})
		})
	}
}

// A sandbox's private /tmp would hide the other files of a repository at /tmp
// itself, so a folder of one is narrowed to only without git data.
func TestAFolderOfARepositoryAtTmpGetsNoGitData(t *testing.T) {
	l := newLayout(MainCheckout, "/var/empty", "/tmp/.git", "/tmp/.git")
	l.WorktreeRoot, l.pointer = "/tmp", "/tmp/.git"
	if got := l.narrowedTo("/tmp/folder", ModeWorkspaceWrite); got.WorktreeRoot != "/tmp" {
		t.Errorf("workspace-write: the workspace is %s", got.WorktreeRoot)
	}
	if got := l.narrowedTo("/tmp/folder", ModeRestricted); got.WorktreeRoot != "/tmp/folder" || got.Kind != NonGit {
		t.Errorf("restricted: the workspace is %s, kind %v", got.WorktreeRoot, got.Kind)
	}
}

// A folder that holds the git dir, a link on the way to it, or a git file the
// narrowed layout would not protect is not narrowed to. A folder beside it still is.
func TestAFolderHoldingGitDataIsNotNarrowedTo(t *testing.T) {
	requireGit(t)
	both := []Mode{ModeWorkspaceWrite, ModeRestricted}
	for name, tc := range map[string]struct {
		repository func(*testing.T, string, HostFacts) (string, HostFacts)
		refused    []Mode
	}{
		"the git dir": {linkedGitDirRepository, both},
		"a config include": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gittest.Run(t, home, "config", "include.path", "../proj/included")
			return home, facts
		}, []Mode{ModeRestricted}},
		"a config include of a linked config": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			config, shared := filepath.Join(home, ".git", "config"), filepath.Join(base, "shared.cfg")
			gittest.Run(t, home, "config", "include.path", "../proj/included")
			if err := os.Rename(config, shared); err != nil {
				t.Fatal(err)
			}
			symlink(t, shared, config)
			return home, facts
		}, []Mode{ModeRestricted}},
		"a link on the way to the git dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gitDir := filepath.Join(home, "home.git")
			if err := os.Rename(filepath.Join(home, ".git"), gitDir); err != nil {
				t.Fatal(err)
			}
			symlink(t, gitDir, filepath.Join(home, "proj", "to-git"))
			symlink(t, filepath.Join(home, "proj", "to-git"), filepath.Join(home, ".git"))
			return home, facts
		}, both},
		"a linked worktree's common dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			main := filepath.Join(home, "proj", "main")
			if err := os.Rename(filepath.Join(home, ".git"), filepath.Join(base, "moved.git")); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, base, "init", "-q", main)
			gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
			lane := filepath.Join(base, "lane")
			gittest.Run(t, main, "worktree", "add", "-q", lane)
			if err := os.Rename(filepath.Join(lane, ".git"), filepath.Join(home, ".git")); err != nil {
				t.Fatal(err)
			}
			return home, facts
		}, both},
		"a link on the way to a linked worktree's git dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gittest.Run(t, home, "worktree", "add", "-q", filepath.Join(base, "lane"))
			main := filepath.Join(home, "main.git")
			if err := os.Rename(filepath.Join(home, ".git"), main); err != nil {
				t.Fatal(err)
			}
			symlink(t, main, filepath.Join(home, "proj", "to-git"))
			pointer := filepath.Join(home, "proj", "to-git", "worktrees", "lane")
			if err := os.WriteFile(filepath.Join(home, ".git"), []byte("gitdir: "+pointer+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return home, facts
		}, both},
		"a submodule's git dir": {func(t *testing.T, base string, facts HostFacts) (string, HostFacts) {
			home, facts := homeRepository(t, base, facts)
			gitDir := filepath.Join(home, "proj", "super", ".git", "modules", "home")
			if err := os.MkdirAll(filepath.Dir(gitDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(home, ".git"), gitDir); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return home, facts
		}, both},
	} {
		t.Run(name, func(t *testing.T) {
			home, facts := tc.repository(t, clean(t.TempDir()), HostFacts{})
			forEachSystem(t, facts, func(t *testing.T, facts HostFacts) {
				for _, mode := range both {
					_, err := Resolve(SandboxPolicy{Mode: mode}, facts, filepath.Join(home, "proj"))
					if refused := err != nil; refused != slices.Contains(tc.refused, mode) {
						t.Errorf("%s in the folder that holds it: %v", mode, err)
					}
					mustResolve(t, SandboxPolicy{Mode: mode}, facts, filepath.Join(home, "other"))
				}
			})
		})
	}
}

// testNarrowedFolderCommits runs git in a folder of a repository that holds the
// state: files under the folder commit, the rest of the repository, the state, and
// git's config and hooks stay as they are.
func testNarrowedFolderCommits(t *testing.T, base string, facts HostFacts) {
	home, facts := homeRepository(t, base, facts)
	config, err := os.ReadFile(filepath.Join(home, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, filepath.Join(home, "proj"))
	out, err := confineAndRun(t, w, filepath.Join(home, "proj"), `
		set -e
		echo two > tracked; echo new > added
		git add -A && git -c user.name=t -c user.email=t@example.com commit -q -m two
		set +e
		echo x > ../other/tracked
		echo x > ../added
		echo x > ../.local/state/evener/added
		echo x >> ../.git/config
		echo x > ../.git/hooks/post-commit
		git status --porcelain`)
	if err != nil {
		t.Fatalf("git in the folder failed: %v\n%s", err, out)
	}
	if got := strings.Fields(gittest.Run(t, home, "show", "--name-only", "--format=", "HEAD")); !slices.Equal(got, []string{"proj/added", "proj/tracked"}) {
		t.Errorf("the commit holds %v\n%s", got, out)
	}
	for name, want := range map[string]string{"other/tracked": "one\n", ".git/config": string(config)} {
		if got, err := os.ReadFile(filepath.Join(home, name)); err != nil || string(got) != want {
			t.Errorf("%s changed: %q, %v", name, got, err)
		}
	}
	for _, name := range []string{"added", ".local/state/evener/added", ".git/hooks/post-commit"} {
		if _, err := os.Lstat(filepath.Join(home, name)); !os.IsNotExist(err) {
			t.Errorf("%s was created: %v", name, err)
		}
	}
}
