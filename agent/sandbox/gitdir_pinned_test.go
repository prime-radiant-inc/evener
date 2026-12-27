package sandbox

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// confinedRun runs one shell script confined by rp in cwd and returns its
// combined output and whether it succeeded.
type confinedRun func(t *testing.T, rp ResolvedPolicy, cwd, script string) (string, bool)

// checkWorkspaceGitDirStays drives a real backend over workspaces created under
// base: the workspace's own .git, a linked worktree's git dir in the main
// repository, and the directories holding them keep their place, while git and
// ordinary directory moves work as usual.
func checkWorkspaceGitDirStays(t *testing.T, base string, mode Mode, facts HostFacts, run confinedRun) {
	t.Helper()
	base = identifier.ResolveClean(base)
	// Each case gets projects/group/{repo,lane,symlinked}: a main checkout, its
	// linked worktree, and a checkout whose .git is a symlink to real, with
	// upstream a clone of repo beside the group. Git writes that tree once and
	// every case gets a copy, as gitLayout does for the other layouts.
	const templateRoot, gitLink = "/workspace-tree-template", "group/symlinked/.git"
	tree := gitLayout("workspace tree", func() fstest.MapFS {
		made := clean(t.TempDir())
		repo := filepath.Join(made, "group", "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "init", "-q", "-b", "main")
		gittest.Run(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
		gittest.Run(t, repo, "worktree", "add", "-q", filepath.Join(made, "group", "lane"))
		symlinked := filepath.Join(made, "group", "symlinked")
		gittest.Run(t, repo, "clone", "-q", repo, symlinked)
		if err := os.Rename(filepath.Join(symlinked, ".git"), filepath.Join(symlinked, "real")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(symlinked, ".git")); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, made, "clone", "-q", repo, "upstream")
		// Git records the directory it wrote the tree in; each copy replaces
		// it. readTree cannot carry the .git link, so setup makes it again.
		files := readTree(t, made, func(name string) bool { return name != gitLink })
		for _, file := range files {
			file.Data = bytes.ReplaceAll(file.Data, []byte(made), []byte(templateRoot))
		}
		return files
	})
	// wide makes projects writable too.
	setup := func(t *testing.T, workspace string, wide bool) (ResolvedPolicy, string) {
		t.Helper()
		projects, err := os.MkdirTemp(base, "projects-")
		if err != nil {
			t.Fatal(err)
		}
		files := make(fstest.MapFS, len(tree))
		for path, file := range tree {
			files[path] = &fstest.MapFile{Mode: file.Mode, Data: bytes.ReplaceAll(file.Data, []byte(templateRoot), []byte(projects))}
		}
		if err := errors.Join(
			os.CopyFS(projects, files),
			os.Symlink("real", filepath.Join(projects, gitLink)),
		); err != nil {
			t.Fatal(err)
		}
		net := true
		cwd := filepath.Join(projects, "group", workspace)
		policy := SandboxPolicy{Mode: mode, Network: &net, ExtraReadRoots: []string{projects}}
		if wide {
			policy.ExtraWritableRoots = []string{projects}
		}
		rp, err := Resolve(policy, facts, cwd)
		if err != nil {
			t.Fatal(err)
		}
		return rp, cwd
	}
	stat := func(t *testing.T, path string) os.FileInfo {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}

	// Each path is tried with the grant that would let its parent directory
	// change: wide where that parent is outside the workspace's own grant.
	type place struct {
		workspace, path string
		wide            bool
	}
	keeps := []place{
		{"repo", ".git", false},
		{"repo", ".git", true},
		{"repo", "../../group", true},
		{"lane", ".git", false},
		{"lane", "../../group", true},
		{"lane", "../repo/.git/worktrees/lane", false},
		{"lane", "../repo/.git/worktrees/lane", true},
		{"lane", "../repo/.git/worktrees", false},
		{"lane", "../repo/.git/worktrees", true},
		{"lane", "../repo/.git", true},
		{"symlinked", "real", false},
	}
	if facts.OS == "darwin" {
		// A symlink cannot be a mountpoint, so bubblewrap cannot hold one.
		keeps = append(keeps, place{"symlinked", ".git", false})
	}
	for _, tc := range keeps {
		grant := "workspace"
		if tc.wide {
			grant = "parent"
		}
		t.Run("keeps/"+tc.workspace+"/"+grant+" writable/"+tc.path, func(t *testing.T) {
			rp, cwd := setup(t, tc.workspace, tc.wide)
			kept := filepath.Join(cwd, tc.path)
			before := stat(t, kept)
			// Beside itself, then into the workspace: which of the two
			// directories is writable differs between the backends.
			script := "mv " + tc.path + " " + tc.path + "-aside || mv " + tc.path + " aside"
			if out, ok := run(t, rp, cwd, script); ok {
				t.Fatalf("%q succeeded:\n%s", script, out)
			}
			if !os.SameFile(before, stat(t, kept)) {
				t.Errorf("%s changed identity after %q", kept, script)
			}
		})
	}

	const gitEnv = "export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@e GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@e; branch=$(git branch --show-current); "
	const addWorktrees, absorbSubmodule = "worktree", "absorb submodule"
	const absorb = "git clone -q ../../upstream k && git config -f .gitmodules submodule.k.path k && git config -f .gitmodules submodule.k.url ../../upstream && git add .gitmodules k && git submodule absorbgitdirs k"
	works := []struct{ name, script string }{
		{"project directories", "mkdir -p a/b && mv a c && rmdir c/b c"},
		{"sibling directories", "mkdir -p ../s/b && mv ../s ../../s && rmdir ../../s/b ../../s"},
		{"nested repository", "git init -q n && mv n/.git n/old && mv n/old n/.git && mv n n2"},
		{"add and commit", "echo x > f && git add f && git commit -qm f"},
		{"fetch", "git fetch -q ../../upstream main"},
		{"checkout", "git checkout -qb topic && git checkout -q $branch"},
		{"stash", "echo x > f && git add f && git stash -q && git stash pop -q"},
		{"rebase", "git checkout -qb topic && git commit -q --allow-empty -m t && git checkout -q $branch && git commit -q --allow-empty -m m && git rebase -q topic"},
		{"gc", "git gc -q --prune=now"},
		{addWorktrees, "git worktree add -q wt && git worktree move wt wt2 && git worktree remove wt2 && git worktree add -q wt3 && mv wt3 gone && git worktree prune"},
		{absorbSubmodule, absorb + " && test -f k/.git"},
	}
	if facts.OS == "darwin" {
		// Bubblewrap mounts the existing worktree's config files, so the kernel
		// refuses to remove them there.
		works = append(works, struct{ name, script string }{
			"existing worktree", "git worktree move ../lane ../lane2 && git worktree remove ../lane2",
		})
	}
	for _, workspace := range []string{"repo", "lane"} {
		for _, tc := range works {
			if workspace == "lane" && tc.name == "existing worktree" {
				continue // the lane is the workspace itself
			}
			if facts.OS == "linux" && tc.name == addWorktrees {
				continue // refused there, see below
			}
			if facts.OS == "linux" && workspace == "lane" && tc.name == absorbSubmodule {
				continue // refused there, see below
			}
			t.Run("works/"+workspace+"/"+tc.name, func(t *testing.T) {
				rp, cwd := setup(t, workspace, true)
				if out, ok := run(t, rp, cwd, gitEnv+tc.script); !ok {
					t.Errorf("%q failed:\n%s", tc.script, out)
				}
			})
		}
	}
	// With the workspace's own grant alone, the shared git dir's existing files
	// are still git's to replace.
	t.Run("works/lane/workspace writable/pack refs", func(t *testing.T) {
		rp, cwd := setup(t, "lane", false)
		gittest.Run(t, cwd, "pack-refs", "--all")
		gittest.Run(t, cwd, "branch", "later")
		if out, ok := run(t, rp, cwd, "GIT_CONFIG_GLOBAL=/dev/null git pack-refs --all"); !ok {
			t.Errorf("git pack-refs failed:\n%s", out)
		}
		packed, err := os.ReadFile(filepath.Join(rp.Git.CommonDir, "packed-refs"))
		if err != nil || !strings.Contains(string(packed), "refs/heads/later") {
			t.Errorf("packed-refs was not replaced: %v\n%s", err, packed)
		}
	})

	if facts.OS != "linux" {
		return
	}
	// Bubblewrap shows a command the worktree registry read-only, so git refuses
	// to add, remove or move a worktree. The repository keeps working, and what
	// git had done before it was refused is put right outside the sandbox.
	refused := func(t *testing.T, rp ResolvedPolicy, cwd, script string) {
		t.Helper()
		if out, ok := run(t, rp, cwd, gitEnv+script); ok {
			t.Errorf("%q succeeded:\n%s", script, out)
		}
		if out, ok := run(t, rp, cwd, gitEnv+"echo x > after && git add after && git commit -qm after && git status --short"); !ok {
			t.Errorf("git stopped working after %q:\n%s", script, out)
		}
	}
	recorded := func(t *testing.T, cwd, path string) (there, prunable bool) {
		t.Helper()
		for entry := range strings.SplitSeq(gittest.Run(t, cwd, "worktree", "list", "--porcelain"), "\n\n") {
			if strings.HasPrefix(entry, "worktree "+path+"\n") {
				return true, strings.Contains(entry, "\nprunable")
			}
		}
		return false, false
	}
	// What git leaves behind is git's own order of work, the same whatever the
	// mode; the workspace-write run of each shape checks it, and every other run
	// checks that the operation is refused and the repository keeps working.
	leftBehind := mode == ModeWorkspaceWrite
	for _, workspace := range []string{"repo", "lane"} {
		t.Run("refused/"+workspace+"/worktree add", func(t *testing.T) {
			rp, cwd := setup(t, workspace, true)
			refused(t, rp, cwd, "git worktree add -q wt")
			if !leftBehind {
				return
			}
			if pathExists(filepath.Join(cwd, "wt")) {
				t.Error("a refused add left a checkout")
			}
			if there, _ := recorded(t, cwd, filepath.Join(cwd, "wt")); there {
				t.Error("a refused add left a registry entry")
			}
			// Git creates the branch first and leaves it.
			gittest.Run(t, cwd, "rev-parse", "--verify", "-q", "refs/heads/wt")
		})
		t.Run("refused/"+workspace+"/worktree remove", func(t *testing.T) {
			rp, cwd := setup(t, workspace, true)
			other := filepath.Join(filepath.Dir(cwd), "other")
			gittest.Run(t, cwd, "worktree", "add", "-q", other)
			refused(t, rp, cwd, "git worktree remove ../other")
			if !leftBehind {
				return
			}
			if pathExists(other) {
				t.Error("git kept the checkout, which it deletes before the registry entry")
			}
			if there, prunable := recorded(t, cwd, other); !there || !prunable {
				t.Errorf("recorded %v, prunable %v; want the entry left for prune", there, prunable)
			}
			gittest.Run(t, cwd, "worktree", "prune")
			if there, _ := recorded(t, cwd, other); there {
				t.Error("prune outside the sandbox left the entry")
			}
		})
		t.Run("refused/"+workspace+"/worktree move", func(t *testing.T) {
			rp, cwd := setup(t, workspace, true)
			other, moved := filepath.Join(filepath.Dir(cwd), "other"), filepath.Join(filepath.Dir(cwd), "moved")
			gittest.Run(t, cwd, "worktree", "add", "-q", other)
			refused(t, rp, cwd, "git worktree move ../other ../moved")
			if !leftBehind {
				return
			}
			// Git moves the checkout before it updates the registry entry.
			if !pathExists(moved) || pathExists(other) {
				t.Error("the checkout is not at its new place")
			}
			if there, _ := recorded(t, cwd, other); !there {
				t.Error("the registry entry no longer names the old place")
			}
			gittest.Run(t, cwd, "worktree", "repair", moved)
			if there, prunable := recorded(t, cwd, moved); !there || prunable {
				t.Errorf("recorded %v, prunable %v; want the entry repaired", there, prunable)
			}
		})
	}
	// The lane's own registry entry is a mount of its own, and git moves a
	// submodule's git dir there by a rename, which cannot cross mounts.
	t.Run("refused/lane/"+absorbSubmodule, func(t *testing.T) {
		rp, cwd := setup(t, "lane", true)
		refused(t, rp, cwd, absorb)
		if leftBehind {
			if !isRealDir(filepath.Join(cwd, "k", ".git")) {
				t.Error("the submodule's git dir left its place")
			}
			if pathExists(filepath.Join(rp.Git.GitDir, "modules", "k")) {
				t.Error("part of the submodule's git dir was moved")
			}
		}
		if out, ok := run(t, rp, cwd, gitEnv+"cd k && echo x > f && git add f && git commit -qm f && git fsck --no-dangling"); !ok {
			t.Errorf("the submodule stopped working:\n%s", out)
		}
	})
}
