package sandbox

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// confinedRun runs one shell script confined by rp in cwd and returns its
// combined output and whether it succeeded.
type confinedRun func(t *testing.T, rp ResolvedPolicy, cwd, script string) (string, bool)

// checkWorkspaceGitDirStays drives a real backend over workspaces created under
// base: the workspace's own .git, and the directories holding it, keep their
// place, while git and ordinary directory moves work as usual.
func checkWorkspaceGitDirStays(t *testing.T, base string, mode Mode, facts HostFacts, run confinedRun) {
	t.Helper()
	base = identifier.ResolveClean(base)
	// Each case gets projects/group/{repo,lane}, with projects writable too.
	setup := func(t *testing.T, workspace string) (ResolvedPolicy, string) {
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
		gittest.Run(t, projects, "clone", "-q", repo, "upstream")
		net := true
		cwd := filepath.Join(projects, "group", workspace)
		rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net, ExtraReadRoots: []string{projects}, ExtraWritableRoots: []string{projects}}, facts, cwd)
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

	for _, workspace := range []string{"repo", "lane"} {
		for _, tc := range []struct{ name, script string }{
			{"git dir", "mv .git aside"},
			{"parent", "mv ../../group ../../aside"},
		} {
			t.Run("keeps/"+workspace+"/"+tc.name, func(t *testing.T) {
				rp, cwd := setup(t, workspace)
				entry := filepath.Join(cwd, ".git")
				before := stat(t, entry)
				if out, ok := run(t, rp, cwd, tc.script); ok {
					t.Fatalf("%q succeeded:\n%s", tc.script, out)
				}
				if !os.SameFile(before, stat(t, entry)) {
					t.Errorf("%s changed identity after %q", entry, tc.script)
				}
			})
		}
	}

	works := []struct{ name, script string }{
		{"project directories", "mkdir -p a/b && mv a c && rmdir c/b c"},
		{"sibling directories", "mkdir -p ../s/b && mv ../s ../../s && rmdir ../../s/b ../../s"},
		{"nested repository", "git init -q n && mv n/.git n/old && mv n/old n/.git && mv n n2"},
		{"add and commit", "echo x > f && git add f && git commit -qm f"},
		{"fetch", "git fetch -q ../../upstream main"},
		{"checkout", "git checkout -qb topic && git checkout -q main"},
		{"stash", "echo x > f && git add f && git stash -q && git stash pop -q"},
		{"rebase", "git checkout -qb topic && git commit -q --allow-empty -m t && git checkout -q main && git commit -q --allow-empty -m m && git rebase -q topic"},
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
	for _, tc := range works {
		t.Run("works/"+tc.name, func(t *testing.T) {
			rp, cwd := setup(t, "repo")
			if out, ok := run(t, rp, cwd, "export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@e GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@e; "+tc.script); !ok {
				t.Errorf("%q failed:\n%s", tc.script, out)
			}
		})
	}
}
