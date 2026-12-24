package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	// linked worktree, and a checkout whose .git is a symlink. wide makes
	// projects writable too.
	setup := func(t *testing.T, workspace string, wide bool) (ResolvedPolicy, string) {
		t.Helper()
		projects, err := os.MkdirTemp(base, "projects-")
		if err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(projects, "group", "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "init", "-q", "-b", "main")
		gittest.Run(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
		gittest.Run(t, repo, "worktree", "add", "-q", filepath.Join(projects, "group", "lane"))
		symlinked := filepath.Join(projects, "group", "symlinked")
		gittest.Run(t, repo, "clone", "-q", repo, symlinked)
		if err := os.Rename(filepath.Join(symlinked, ".git"), filepath.Join(symlinked, "real")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(symlinked, ".git")); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, projects, "clone", "-q", repo, "upstream")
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
		{"worktree", "git worktree add -q wt && git worktree move wt wt2 && git worktree remove wt2 && git worktree add -q wt3 && mv wt3 gone && git worktree prune"},
		{"absorb submodule", "git clone -q ../../upstream k && git config -f .gitmodules submodule.k.path k && git config -f .gitmodules submodule.k.url ../../upstream && git add .gitmodules k && git submodule absorbgitdirs k && test -f k/.git"},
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
			t.Run("works/"+workspace+"/"+tc.name, func(t *testing.T) {
				rp, cwd := setup(t, workspace, true)
				if out, ok := run(t, rp, cwd, "export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@e GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@e; branch=$(git branch --show-current); "+tc.script); !ok {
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
}
