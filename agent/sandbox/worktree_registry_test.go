//go:build linux

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

// A bubblewrap command gets the same number of arguments, mount checks, walked
// names and opened sources however many linked worktrees the repository has and
// wherever they are, in the main checkout and in a linked worktree, whether or not
// git reads per-worktree config files.
func TestBwrapSpawnDoesNotScaleWithWorktrees(t *testing.T) {
	t.Parallel()
	type cost struct{ args, checks, walked, opened int }
	type repository struct {
		hub   string
		lanes []string
	}
	build := func(t *testing.T, n int, inside, worktreeConfig bool) repository {
		hub, lanes := materializeWorktrees(t, n, inside)
		if worktreeConfig {
			gittest.Run(t, hub, "config", "extensions.worktreeConfig", "true")
			for _, lane := range lanes {
				config := filepath.Join(hub, ".git", "worktrees", filepath.Base(lane), "config.worktree")
				if err := os.WriteFile(config, []byte("[probe]\n\tvalue = x\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		return repository{hub, lanes}
	}
	measure := func(t *testing.T, mode Mode, r repository, linked bool) cost {
		n, cwd := len(r.lanes), r.hub
		if linked {
			cwd = r.lanes[0]
		}
		net := true
		rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, bwrapFacts(t.TempDir()), cwd)
		if err != nil {
			t.Fatalf("Resolve(n=%d): %v", n, err)
		}
		w := &Wrapper{policy: rp, binaryPath: "/usr/bin/bwrap"}
		if err := w.checkSpawn(rp.spawnNames()); err != nil {
			t.Fatalf("checkSpawn(n=%d): %v", n, err)
		}
		argv := buildBwrapArgv(rp, SessionDirs{}, cwd)
		ids, err := openBindSources(rp, argv)
		if err != nil {
			t.Fatalf("openBindSources(n=%d): %v", n, err)
		}
		return cost{args: len(argv), checks: len(mountChecks(argv, ids)), walked: walkedNames(rp), opened: len(ids)}
	}
	for place, inside := range worktreePlaces {
		for _, worktreeConfig := range []bool{false, true} {
			few, many := build(t, 2, inside, worktreeConfig), build(t, 9, inside, worktreeConfig)
			for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
				for name, linked := range map[string]bool{"main checkout": false, "linked worktree": true} {
					t.Run(fmt.Sprintf("%s/%s/%s/worktree config %v", mode, name, place, worktreeConfig), func(t *testing.T) {
						if small, large := measure(t, mode, few, linked), measure(t, mode, many, linked); small != large {
							t.Errorf("2 worktrees cost %+v, 9 cost %+v", small, large)
						}
					})
				}
			}
		}
	}
}

// registryFixture is a repository with two linked worktrees, one inside the main
// checkout and one beside it.
type registryFixture struct {
	facts                HostFacts
	main, inside, beside string
}

func newRegistryFixture(t *testing.T) registryFixture {
	t.Helper()
	f := registryFixture{facts: requireRealBwrap(t)}
	f.facts.Home = t.TempDir()
	base := varTmpDir(t)
	f.main = filepath.Join(base, "main")
	if err := os.Mkdir(f.main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.main, "init", "-q")
	for name, content := range map[string]string{"f": "start\n", ".gitignore": ".worktrees/\n"} {
		if err := os.WriteFile(filepath.Join(f.main, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, f.main, "add", "f", ".gitignore")
	gittest.Run(t, f.main, "commit", "-qm", "start")
	f.inside, f.beside = filepath.Join(f.main, ".worktrees", "inside"), filepath.Join(base, "beside")
	gittest.Run(t, f.main, "worktree", "add", "-q", f.inside, "-b", "inside")
	gittest.Run(t, f.main, "worktree", "add", "-q", f.beside, "-b", "beside")
	return f
}

func (f registryFixture) registry() string { return filepath.Join(f.main, ".git", "worktrees") }

func (f registryFixture) entry(lane string) string {
	return filepath.Join(f.registry(), filepath.Base(lane))
}

func (f registryFixture) wrapper(t *testing.T, cwd string, writable ...string) *Wrapper {
	t.Helper()
	return grantWrapper(t, f.facts, SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: writable}, cwd)
}

const gitIdentity = `export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
`

func requireRuns(t *testing.T, w *Wrapper, cwd, script string) {
	t.Helper()
	if out, err := confineAndRun(t, w, cwd, "set -e\n"+gitIdentity+script); err != nil {
		t.Fatalf("the command failed: %v\n%s", err, out)
	}
}

func requireFails(t *testing.T, w *Wrapper, cwd, script string) {
	t.Helper()
	if out, err := confineAndRun(t, w, cwd, gitIdentity+script); err == nil {
		t.Errorf("%q succeeded\n%s", script, out)
	}
}

// From the main checkout, a command does its own git work and works on files in
// other worktrees, but changes nothing git keeps about those worktrees.
func TestBwrapMainCheckoutLeavesOtherWorktreesEntriesAlone(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.main)
	requireRuns(t, w, f.main, `
git checkout -qb topic
echo one >> f && git commit -qam one
git checkout -q -
echo two > g && git add g && git commit -qm two
git rebase -q topic
git branch -qD topic
test "$(git worktree list | wc -l)" = 3
git gc -q --auto
cd .worktrees/inside
git status --short && git log --oneline
echo edited >> f
git diff --stat | grep -q f
`)
	before := treeOf(t, f.registry())
	for _, lane := range []string{f.inside, f.beside} {
		entry := f.entry(lane)
		for _, name := range []string{"config", "config.worktree", "commondir", "gitdir", "HEAD", "index", "locked"} {
			requireFails(t, w, f.main, "echo x > "+filepath.Join(entry, name))
		}
		requireFails(t, w, f.main, "rm -f "+filepath.Join(entry, "commondir"))
		requireFails(t, w, f.main, "mv "+entry+" aside")
	}
	requireFails(t, w, f.main, "ln -s /nowhere "+filepath.Join(f.registry(), "added"))
	requireFails(t, w, f.main, "mv "+f.registry()+" aside")
	requireSameTree(t, f.registry(), before, "after the refused writes")
}

// In a linked worktree a command commits and rebases through its own entry,
// whose config and pointer files stay read-only, as every other entry does.
func TestBwrapLinkedWorktreeWritesOnlyItsOwnEntry(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.inside)
	requireRuns(t, w, f.inside, `
echo one >> f && git commit -qam one
git checkout -qb topic
echo two > g && git add g && git commit -qm two
git checkout -q inside
echo three > h && git add h && git commit -qm three
git rebase -q topic
test "$(git log --oneline | wc -l)" = 4
`)
	own, other := f.entry(f.inside), f.entry(f.beside)
	for _, name := range []string{"config", "config.worktree", "commondir", "gitdir", "hooks/pre-commit"} {
		requireFails(t, w, f.inside, "echo x > "+filepath.Join(own, name))
	}
	requireFails(t, w, f.inside, "mv "+own+" "+own+"-moved")
	for _, name := range []string{"HEAD", "commondir"} {
		requireFails(t, w, f.inside, "echo x > "+filepath.Join(other, name))
	}
}

// Git's cleanup works in both kinds of checkout: the automatic one a commit
// starts packs the repository and prints nothing, and a full one succeeds. Git
// settings the command's environment already carries still apply.
func TestBwrapGitCleansUpBesideAReadOnlyRegistry(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "probe.value")
	t.Setenv("GIT_CONFIG_VALUE_0", "kept")
	const packs = `ls "$(git rev-parse --git-common-dir)/objects/pack" | grep -c 'pack$'`
	for _, name := range []string{"main checkout", "linked worktree"} {
		t.Run(name, func(t *testing.T) {
			f := newRegistryFixture(t)
			cwd := f.main
			if name == "linked worktree" {
				cwd = f.inside
			}
			// Git also prunes entries whose worktree has been gone for months.
			entry := filepath.Join(f.main, ".git", "worktrees", filepath.Base(f.beside))
			longAgo := time.Now().AddDate(-1, 0, 0)
			if err := errors.Join(os.Rename(f.beside, f.beside+"-gone"),
				os.Chtimes(filepath.Join(entry, "gitdir"), longAgo, longAgo),
				os.Chtimes(filepath.Join(entry, "index"), longAgo, longAgo)); err != nil {
				t.Fatal(err)
			}
			w := f.wrapper(t, cwd)
			requireRuns(t, w, cwd, `
for i in 1 2 3; do echo $i >> f; git commit -qam $i; git repack -dq; done
test "$(`+packs+`)" -gt 1
echo auto >> f
said=$(git -c gc.autoPackLimit=1 -c gc.autoDetach=false commit -qam auto 2>&1)
test -z "$said" || { echo "$said"; exit 1; }
test "$(`+packs+`)" = 1
git gc -q
test "$(git config probe.value)" = kept
`)
		})
	}
}

// A repository without linked worktrees, or whose last one is removed while the
// session runs, starts its next command, and that command cannot add an entry.
func TestBwrapCommandsRunWithoutAWorktreeRegistry(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.main)
	requireRuns(t, w, f.main, "git status --short")
	gittest.Run(t, f.main, "worktree", "remove", "--force", f.inside)
	gittest.Run(t, f.main, "worktree", "remove", "--force", f.beside)
	if _, err := os.Lstat(f.registry()); !os.IsNotExist(err) {
		t.Fatalf("git kept the registry after the last worktree: %v", err)
	}
	for _, w := range []*Wrapper{w, f.wrapper(t, f.main)} {
		requireRuns(t, w, f.main, "echo x >> f && git commit -qam next")
		requireFails(t, w, f.main, "mkdir -p "+filepath.Join(f.registry(), "added"))
		if err := os.Remove(f.registry()); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

// A registry that disappears after the check is still held as an empty
// read-only directory, never as a file.
func TestBwrapHoldsTheNameOfAMissingRegistry(t *testing.T) {
	t.Parallel()
	hub, _ := materializeWorktreeHub(t, 0)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, bwrapFacts(t.TempDir()), hub)
	if err != nil {
		t.Fatal(err)
	}
	registry := worktreeRegistry(rp.Git.CommonDir)
	if pathExists(registry) {
		t.Fatalf("%s exists", registry)
	}
	if argv := buildBwrapArgv(rp, SessionDirs{}, hub); !hasSeq(argv, "--tmpfs", registry, "--remount-ro", registry) {
		t.Errorf("the missing registry is not held: %q", argv)
	}
}

// Adding a worktree by hand in a sandboxed command fails and leaves the
// repository as usable as before.
func TestBwrapAddingAWorktreeByHandLeavesTheRepositoryUsable(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.main)
	requireFails(t, w, f.main, "git worktree add -q -b byhand .worktrees/byhand")
	requireRuns(t, w, f.main, `test "$(git worktree list | wc -l)" = 3
echo x >> f && git commit -qam next
git fsck --no-dangling`)
	gittest.Run(t, f.main, "worktree", "add", "-q", filepath.Join(f.main, ".worktrees", "later"), "-b", "later")
	requireRuns(t, w, f.main, `test "$(git worktree list | wc -l)" = 4`)
}

// The control policy, which evener's own worktree operations run under, keeps
// the registry writable and the config files of each entry read-only.
func TestBwrapControlPolicyKeepsTheRegistryWritable(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.inside)
	rp := w.Policy()
	control, err := rp.ControlPolicy(f.main)
	if err != nil {
		t.Fatal(err)
	}
	cw, err := w.WithPolicy(*control)
	if err != nil {
		t.Fatal(err)
	}
	requireRuns(t, cw, f.main, `
git worktree add -q --lock -b made .worktrees/made
git worktree unlock .worktrees/made
git worktree lock .worktrees/inside
git worktree unlock .worktrees/inside
`)
	for _, name := range []string{"config", "config.worktree"} {
		requireFails(t, cw, f.main, "echo x > "+filepath.Join(f.entry(f.beside), name))
	}
}

// A writable root the user chose inside the registry stays writable, and
// choosing the registry itself keeps all of it so.
func TestBwrapKeepsRegistryRootsTheUserChoseWritable(t *testing.T) {
	f := newRegistryFixture(t)
	commit := "echo x >> .worktrees/inside/f && git -C .worktrees/inside commit -qam next"
	requireFails(t, f.wrapper(t, f.main), f.main, commit)

	w := f.wrapper(t, f.main, f.entry(f.inside))
	requireRuns(t, w, f.main, commit)
	requireFails(t, w, f.main, "echo x > "+filepath.Join(f.entry(f.beside), "HEAD"))

	w = f.wrapper(t, f.main, f.registry())
	requireRuns(t, w, f.main, commit)
	requireFails(t, w, f.main, "echo x > "+filepath.Join(f.entry(f.beside), "config"))
}

// A policy derived for a repository inside the workspace keeps the registry of
// the repository it came from read-only, however it is reached.
func TestBwrapNestedRepositoryInheritsTheReadOnlyRegistry(t *testing.T) {
	f := newRegistryFixture(t)
	nested := filepath.Join(f.main, "nested")
	gittest.Run(t, f.main, "clone", "-q", f.main, nested)
	w, err := f.wrapper(t, f.main, f.main).ReRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	requireRuns(t, w, nested, "echo x >> f && git commit -qam next")
	requireFails(t, w, nested, "echo x > "+filepath.Join(f.entry(f.inside), "HEAD"))
	requireFails(t, w, nested, "mkdir "+filepath.Join(nested, ".git", "worktrees", "added"))
}
