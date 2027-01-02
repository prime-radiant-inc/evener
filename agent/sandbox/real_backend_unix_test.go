//go:build linux || darwin

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// Helpers that run commands through a real backend, whichever this host has.

// safeBuffer is an output sink a command's two streams can share.
type safeBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// confinedScript is `bash -c script` with the sandbox's environment, its
// output collected, not yet confined.
func confinedScript(t *testing.T, w *Wrapper, script string) (*exec.Cmd, *safeBuffer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", script)
	cmd.Env = ApplyEnvFloor(os.Environ(), w.Policy(), w.SessionDirs(), w.Policy().SessionDir)
	out := &safeBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	return cmd, out
}

// startAndAdmit starts a confined command and admits it. Admission runs even when
// the start failed, because it also releases what Confine kept open.
func startAndAdmit(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		_ = Admit(ctx, cmd)
		return err
	}
	return Admit(ctx, cmd)
}

// confineAndRun confines `bash -c script` through w.Confine and Admit, the
// path every spawn site takes, and runs it. A refused confinement returns its
// error and runs nothing.
func confineAndRun(t *testing.T, w *Wrapper, cwd, script string) (string, error) {
	t.Helper()
	cmd, out := confinedScript(t, w, script)
	if err := w.Confine(cmd, cwd); err != nil {
		return "", err
	}
	if err := startAndAdmit(context.Background(), cmd); err != nil {
		_ = cmd.Wait()
		return out.String(), err
	}
	err := cmd.Wait()
	return out.String(), err
}

func grantWrapper(t *testing.T, facts HostFacts, policy SandboxPolicy, cwd string) *Wrapper {
	t.Helper()
	rp, err := Resolve(policy, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, rp.HostBinaryPath(), SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w
}

// varTmpDir returns a fresh directory outside /tmp, which the sandbox replaces
// with a private tmpfs.
func varTmpDir(t *testing.T) string {
	t.Helper()
	return overlayFixtureDir(t)
}

// treeOf returns every path under root with the content of each file, so two
// calls compare equal only when nothing there changed.
func treeOf(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		tree[path] = d.Type().String()
		if d.Type().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			tree[path] += string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func requireSameTree(t *testing.T, root string, before map[string]string, out string) {
	t.Helper()
	after := treeOf(t, root)
	for path, was := range before {
		if after[path] != was {
			t.Errorf("%s changed or disappeared\n%s", path, out)
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			t.Errorf("%s was created\n%s", path, out)
		}
	}
}

// ordinaryGitScript is everyday git work in a workspace: commit, branch, stash,
// rebase, gc and pack-refs. With UPDATE_SUBMODULE set it also moves the
// submodule off its recorded commit and runs a submodule update to put it back.
const ordinaryGitScript = `set -e
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
echo one >> f && git add f && git commit -qm one
git branch side && git checkout -q side
echo two >> g && git add g && git commit -qm two
git checkout -q -
echo three >> f && git stash -q && git stash pop -q && git commit -qam three
git rebase -q side
git gc -q
git pack-refs --all
if [ -n "$UPDATE_SUBMODULE" ]; then git -C sub checkout -q HEAD~1 && git submodule update -q; fi
`

// ordinaryGitFixture builds a repository with a submodule and a linked
// worktree that has the submodule initialized, and returns the main checkout,
// the linked worktree and the submodule's worktree.
func ordinaryGitFixture(t *testing.T) (main, linked, sub string) {
	t.Helper()
	base := varTmpDir(t)
	upstream := filepath.Join(base, "upstream")
	main, linked = filepath.Join(base, "main"), filepath.Join(base, "linked")
	for _, dir := range []string{upstream, main} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, dir, "init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "f"), []byte("start\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, dir, "add", "f")
		gittest.Run(t, dir, "commit", "-qm", "start")
	}
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "second")
	gittest.Run(t, main, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	gittest.Run(t, main, "commit", "-qm", "add sub")
	gittest.Run(t, main, "worktree", "add", "-q", linked, "-b", "feat")
	gittest.Run(t, linked, "-c", "protocol.file.allow=always", "submodule", "update", "-q", "--init")
	return main, linked, filepath.Join(main, "sub")
}

// checkOrdinaryGitWork: ordinary git work succeeds in a main checkout, a linked
// worktree and a submodule, in both writable modes.
//
// A submodule update from the main checkout is left out: git rewrites
// core.worktree in .git/modules/<name>/config on every update, and that config
// is a protected surface, so the update fails there by design.
func checkOrdinaryGitWork(t *testing.T, facts HostFacts, shapes ...string) {
	t.Helper()
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		for _, shape := range shapes {
			t.Run(mode.String()+"/"+shape, func(t *testing.T) {
				facts := facts
				facts.Home = t.TempDir()
				main, linked, sub := ordinaryGitFixture(t)
				cwd := map[string]string{"main checkout": main, "linked worktree": linked, "submodule": sub}[shape]
				w := grantWrapper(t, facts, SandboxPolicy{Mode: mode}, cwd)
				script := ordinaryGitScript
				if shape == "linked worktree" {
					script = "export UPDATE_SUBMODULE=1\n" + script
				}
				if out, err := confineAndRun(t, w, cwd, script); err != nil {
					t.Fatalf("ordinary git work failed: %v\n%s", err, out)
				}
				// The last commit made inside the sandbox, rebased onto side.
				if out, err := confineAndRun(t, w, cwd, "GIT_CONFIG_GLOBAL=/dev/null git log -1 --format=%s"); err != nil || strings.TrimSpace(out) != "three" {
					t.Fatalf("the sandboxed commit is not at the tip: %v\n%s", err, out)
				}

				// The git config stays where git reads it.
				path := filepath.Join(w.Policy().Git.CommonDir, "config")
				config, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				out, _ := confineAndRun(t, w, cwd, "mv "+w.Policy().Git.GitDir+" aside; echo x >> "+path)
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, config) {
					t.Errorf("the git config changed or moved (err=%v): %q\n%s", err, got, out)
				}
			})
		}
	}
}

// checkGitWorksThroughALinkedGitDir: ordinary git work succeeds through a .git
// that links to a git dir inside the worktree, or to one outside whose
// core.worktree names the worktree, while the git dir's config and hooks stay as
// they were by either spelling.
func checkGitWorksThroughALinkedGitDir(t *testing.T, facts HostFacts) {
	t.Helper()
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		for _, tc := range []struct {
			shape    string
			store    string
			absolute bool
		}{
			{"inside", "wt/a/store", false},
			{"inside by absolute target", "wt/a/store", true},
			{"outside", "b/store", false},
		} {
			t.Run(mode.String()+"/"+tc.shape, func(t *testing.T) {
				facts := facts
				facts.Home = t.TempDir()
				base := varTmpDir(t)
				store := filepath.Join(base, tc.store)
				target, err := filepath.Rel(filepath.Join(base, "wt"), store)
				if err != nil {
					t.Fatal(err)
				}
				if tc.absolute {
					target = store
				}
				wt := linkedGitCheckout(t, base, store, target)
				if tc.shape == "outside" {
					gittest.Run(t, wt, "config", "core.worktree", wt)
				}
				w := grantWrapper(t, facts, SandboxPolicy{Mode: mode}, wt)

				if out, err := confineAndRun(t, w, wt, ordinaryGitScript+"git status --porcelain"); err != nil {
					t.Fatalf("ordinary git work failed: %v\n%s", err, out)
				}
				if tip := strings.TrimSpace(gittest.Run(t, wt, "log", "-1", "--format=%s")); tip != "three" {
					t.Fatalf("the sandboxed commit is not at the tip: %q", tip)
				}

				config, err := os.ReadFile(filepath.Join(store, "config"))
				if err != nil {
					t.Fatal(err)
				}
				hooks := treeOf(t, filepath.Join(store, "hooks"))
				// Operations the policy does not allow.
				var refused []string
				for _, g := range []string{".git", store} {
					refused = append(refused,
						"echo x >> "+g+"/config", "echo x > "+g+"/hooks/added",
						"mv "+g+"/config "+g+"/moved-config", "mv "+g+"/hooks "+g+"/moved-hooks",
						"rm -f "+g+"/config", "ln -sfn "+wt+" "+g+"/hooks")
				}
				refused = append(refused, "mv "+store+" "+store+".moved", "mv "+filepath.Dir(store)+" "+filepath.Dir(store)+".moved")
				out, err := confineAndRun(t, w, wt, strings.Join(refused, "; ")+"; true")
				if err != nil {
					t.Fatalf("spawn failed: %v\n%s", err, out)
				}
				if got, err := os.ReadFile(filepath.Join(store, "config")); err != nil || !bytes.Equal(got, config) {
					t.Errorf("the git config changed (err=%v): %q\n%s", err, got, out)
				}
				requireSameTree(t, filepath.Join(store, "hooks"), hooks, out)
			})
		}
	}
}

// checkNothingGrantedAtAnUnmatchedLinkedGitDir: a linked git dir outside the
// worktree that does not name it grants nothing there: the session starts and
// works on files, and the git dir is neither writable nor, in restricted mode,
// readable.
func checkNothingGrantedAtAnUnmatchedLinkedGitDir(t *testing.T, facts HostFacts) {
	t.Helper()
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			facts := facts
			facts.Home = t.TempDir()
			base := varTmpDir(t)
			store := filepath.Join(base, "store")
			wt := linkedGitCheckout(t, base, store, "../store")
			if err := os.WriteFile(filepath.Join(store, "note"), []byte("OUTSIDE\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: mode}, wt)
			before := treeOf(t, store)
			out, err := confineAndRun(t, w, wt, strings.Join([]string{
				"echo x > f", "cat .git/note", "echo x > .git/added", "echo x > " + store + "/added",
				"echo x >> .git/HEAD", "GIT_CONFIG_GLOBAL=/dev/null git commit -q --allow-empty -m x", "mv " + store + " " + store + ".moved", "true",
			}, "; "))
			if err != nil {
				t.Fatalf("the session does not start: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(wt, "f")); err != nil {
				t.Errorf("the worktree is not writable: %v\n%s", err, out)
			}
			requireSameTree(t, store, before, out)
			if mode == ModeRestricted && strings.Contains(out, "OUTSIDE") {
				t.Errorf("a restricted session read the git dir outside:\n%s", out)
			}
		})
	}
}

// checkTempBaseInsideTheWorkspaceStays: Evener's per-user directory in a temp
// base inside the workspace holds every session's scratch and temp. It is not
// writable and keeps its place, whether or not it exists yet.
func checkTempBaseInsideTheWorkspaceStays(t *testing.T, facts HostFacts) {
	t.Helper()
	facts.Home = t.TempDir()
	for _, exists := range []bool{true, false} {
		t.Run("exists="+strconv.FormatBool(exists), func(t *testing.T) {
			facts := facts
			work := varTmpDir(t)
			tempBase := filepath.Join(work, "tmpbase")
			facts.TempBases = []string{tempBase}
			userDir := UserTempDir(tempBase)
			made := tempBase
			if exists {
				made = userDir
			}
			if err := os.MkdirAll(made, 0o755); err != nil {
				t.Fatal(err)
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)
			before := treeOf(t, work)

			// Operations the policy does not allow.
			refused := []string{
				"mkdir -p " + filepath.Join(userDir, "tmp"),
				"echo x > " + filepath.Join(userDir, "added"),
				"mv " + userDir + " " + filepath.Join(work, "moved"),
				"mv " + tempBase + " " + filepath.Join(work, "moved-base"),
			}
			out, err := confineAndRun(t, w, work, strings.Join(refused, "; ")+"; true")
			if err != nil {
				t.Fatalf("spawn failed: %v\n%s", err, out)
			}
			requireSameTree(t, work, before, out)
		})
	}
}

// checkDirectoriesAboveProtectedNamesStay: the writable root and the directories
// above a protected name keep their place, while what they hold stays writable
// and moves freely across them. The masks and read-only git surfaces below them
// are what a command sees there.
func checkDirectoriesAboveProtectedNamesStay(t *testing.T, facts HostFacts) {
	t.Helper()
	facts.Home = t.TempDir()
	for _, tc := range []struct {
		name string
		wide bool // the workspace's parent is writable too
	}{{"workspace writable", false}, {"parent writable", true}} {
		t.Run(tc.name, func(t *testing.T) {
			base := varTmpDir(t)
			group := filepath.Join(base, "group")
			work := filepath.Join(group, "work")
			deep, vault := filepath.Join(work, "conf", "deep"), filepath.Join(work, "conf", "vault")
			for _, d := range []string{deep, vault} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			gittest.Run(t, work, "init", "-q")
			secret := filepath.Join(deep, "secret")
			for _, p := range []string{secret, filepath.Join(vault, "key")} {
				if err := os.WriteFile(p, []byte("MASKED-CONTENT\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			policy := SandboxPolicy{Mode: ModeWorkspaceWrite, DenylistAdd: []string{secret, vault}}
			if tc.wide {
				policy.ExtraWritableRoots = []string{base}
			}
			w := grantWrapper(t, facts, policy, work)
			before := treeOf(t, base)

			// Operations the policy does not allow. Each fails and leaves the
			// host as it was.
			refused := []string{
				"cat conf/deep/secret",
				"cat conf/vault/key",
				"mv conf aside",
				"mv conf/deep aside",
				"mv conf/deep conf/aside",
				"mv .git aside",
				"mv ../work ../aside",
				"mv ../../group ../../aside",
				"echo x >> conf/deep/secret",
				"echo x > conf/vault/key; false", // lands in the mask's own empty directory
				"echo x >> .git/config",
				"echo x > .git/hooks/pre-commit",
			}
			for _, script := range refused {
				out, err := confineAndRun(t, w, work, script)
				if _, notRun := errors.AsType[*RefusalError](err); notRun {
					t.Fatalf("%q was refused rather than run: %v", script, err)
				}
				if err == nil || strings.Contains(out, "MASKED-CONTENT") {
					t.Errorf("%q succeeded:\n%s", script, out)
				}
			}
			after := treeOf(t, base)
			for path, v := range before {
				if after[path] != v {
					t.Errorf("%s changed", path)
				}
			}

			// A hard link fails across two mounts, where mv would copy.
			script := "echo x > f && ln f conf/f && ln conf/f conf/deep/f && ln conf/f .git/f && mkdir -p a/b && mv a conf/a && mv conf/a/b b"
			if out, err := confineAndRun(t, w, work, script); err != nil {
				t.Errorf("%q failed: %v\n%s", script, err, out)
			}
		})
	}
}

// A workspace beneath a folder the user may enter but not list passes the
// spawn check, as opening its path does.
func TestSpawnCheckPassesBelowAFolderThatCannotBeListed(t *testing.T) {
	requireGit(t)
	closed := filepath.Join(clean(t.TempDir()), "closed")
	work := filepath.Join(closed, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, work, "init", "-q")
	if err := os.Chmod(closed, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o755) })
	home := clean(t.TempDir())
	for name, facts := range map[string]HostFacts{
		"bubblewrap": bwrapFacts(home),
		"Seatbelt":   {OS: "darwin", Home: home, SandboxExecPath: "/usr/bin/sandbox-exec"},
	} {
		t.Run(name, func(t *testing.T) {
			grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)
		})
	}
}

// submoduleWrapper returns a workspace-write wrapper for a repository holding
// the git dirs of the named submodules, and the repository.
func submoduleWrapper(t *testing.T, facts HostFacts, submodules ...string) (*Wrapper, string) {
	t.Helper()
	cwd := materializeWorkspace(t, MainCheckout)
	for _, name := range submodules {
		newGitDir(t, filepath.Join(cwd, ".git", "modules", name))
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(rp, "/usr/bin/sandbox", SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return w, cwd
}

// replaceWithLink moves what is at path aside and leaves a link to it there.
func replaceWithLink(t *testing.T, path string) {
	t.Helper()
	if err := os.Rename(path, path+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+"-moved", path); err != nil {
		t.Fatal(err)
	}
}

// A link at any place on the way to a submodule's protected name refuses the
// command and is the one the refusal names, whichever names were checked
// before it.
func TestSpawnCheckRefusesALinkOnTheWayToASubmodule(t *testing.T) {
	requireGit(t)
	for backend, facts := range map[string]HostFacts{"bubblewrap": bwrapFacts(t.TempDir()), "Seatbelt": seatbeltHost()} {
		for _, place := range []string{"modules", "modules/second", "modules/second/config"} {
			t.Run(backend+"/"+place, func(t *testing.T) {
				w, _ := submoduleWrapper(t, facts, "first", "second", "third")
				if err := w.checkSpawn(w.policy.spawnNames()); err != nil {
					t.Fatal(err)
				}
				at := filepath.Join(w.policy.Git.CommonDir, place)
				replaceWithLink(t, at)
				err := w.checkSpawn(w.policy.spawnNames())
				requirePolicyRefusal(t, err)
				if want := linkRefusal(w.policy, at); err.Error() != want.Error() {
					t.Errorf("refused with %q, want %q", err, want)
				}
			})
		}
	}
}

// Resolving the paths of a Seatbelt profile costs a submodule eight lookups:
// its four names, its git dir as their parent and for its own place, and its
// git dir again for each of the two names a new one does not have.
func TestSubmoduleCostsAFixedNumberOfLookups(t *testing.T) {
	requireGit(t)
	measure := func(submodules ...string) int {
		w, _ := submoduleWrapper(t, seatbeltHost(), submodules...)
		lookups := 0
		eval := evalSymlinksSharingParents(func(p string) (fs.FileInfo, error) {
			lookups++
			return os.Lstat(p)
		})
		SeatbeltPolicy(w.policy, w.dirs, func(p string) string { return canonicalizeLongestPrefix(p, eval) })
		return lookups
	}
	if got := measure("a", "b", "c", "d") - measure("a"); got != 3*8 {
		t.Errorf("three more submodules cost %d lookups, want %d", got, 3*8)
	}
}

// Sharing the resolved parents gives what filepath.EvalSymlinks gives, in
// whichever order the paths come.
func TestEvalSymlinksSharingParentsMatchesEvalSymlinks(t *testing.T) {
	t.Parallel()
	base := identifier.ResolveClean(t.TempDir())
	in := func(p string) string { return filepath.Join(base, p) }
	if err := os.MkdirAll(in("dir/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in("dir/sub/file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"to-dir": "dir", "dir/up": "../to-dir/sub", "dir/sub/to-file": "file", "dangling": "missing", "loop": "loop",
	} {
		if err := os.Symlink(target, in(link)); err != nil {
			t.Fatal(err)
		}
	}
	paths := []string{"/", base}
	for _, p := range []string{
		"dir/sub/file", "dir/sub/to-file", "dir/sub", "dir/sub/missing", "dir/sub/file/below",
		"to-dir", "to-dir/sub/file", "to-dir/up/file", "to-dir/up/to-file", "dangling", "dangling/below", "loop", "loop/below",
	} {
		paths = append(paths, in(p))
	}
	for range 2 {
		eval := evalSymlinksSharingParents(os.Lstat)
		for _, p := range paths {
			want, wantErr := filepath.EvalSymlinks(p)
			if got, err := eval(p); got != want || (err == nil) != (wantErr == nil) {
				t.Errorf("%s resolves to %q, %v, want %q, %v", p, got, err, want, wantErr)
			}
		}
		slices.Reverse(paths)
	}
}

// walkedNames counts the names the check before a command walks: those under a
// writable root.
func walkedNames(rp ResolvedPolicy) int {
	n := 0
	for _, name := range rp.spawnNames() {
		if holdingRoot(name, bwrapWriteRoots(rp)) != "" {
			n++
		}
	}
	return n
}

// worktreePlaces says for each place managed worktrees can be kept whether it is
// inside the main checkout.
var worktreePlaces = map[string]bool{"outside the checkout": false, "inside the checkout": true}

// materializeWorktrees creates a main checkout with n linked worktrees, all in one
// directory inside or outside it.
func materializeWorktrees(t *testing.T, n int, inside bool) (hub string, lanes []string) {
	t.Helper()
	hub, _ = materializeWorktreeHub(t, 0)
	dir := filepath.Join(filepath.Dir(hub), "worktrees")
	if inside {
		dir = filepath.Join(hub, ".evener", "worktrees")
	}
	for i := range n {
		lane := filepath.Join(dir, "lane"+strconv.Itoa(i))
		newWorktree(t, hub, lane)
		lanes = append(lanes, lane)
	}
	return hub, lanes
}

// spawnCheckWalks returns how many paths the check before a command walks in the
// main checkout of a repository with n linked worktrees.
func spawnCheckWalks(t *testing.T, n int, inside bool, facts HostFacts) int {
	t.Helper()
	hub, _ := materializeWorktrees(t, n, inside)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, hub)
	if err != nil {
		t.Fatalf("Resolve(workspace-write, n=%d): %v", n, err)
	}
	if err := (&Wrapper{policy: rp}).checkSpawn(rp.spawnNames()); err != nil {
		t.Fatalf("checkSpawn(n=%d): %v", n, err)
	}
	return walkedNames(rp)
}

// A Seatbelt command walks the same paths before it starts however many linked
// worktrees the repository has: the profile's root-scoped rule covers them all.
func TestSeatbeltSpawnCheckDoesNotScaleWithWorktrees(t *testing.T) {
	t.Parallel()
	for place, inside := range worktreePlaces {
		small, large := spawnCheckWalks(t, 2, inside, seatbeltHost()), spawnCheckWalks(t, 9, inside, seatbeltHost())
		if small == 0 {
			t.Fatalf("%s: the spawn check walked nothing", place)
		}
		if small != large {
			t.Errorf("%s: paths walked scale with the worktree count: %d with 2 worktrees, %d with 9", place, small, large)
		}
	}
}

// Skipping the entries leaves the rest of the walk: a Seatbelt command is still
// refused once the worktrees directory, or the session's own entry in it, is a
// link, and a wrapper is refused while any worktree's config is one.
func TestSeatbeltSpawnCheckStillRefusesLinksAroundTheEntries(t *testing.T) {
	t.Parallel()
	net := true
	resolve := func(cwd string) *Wrapper {
		rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), cwd)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		return &Wrapper{policy: rp}
	}
	relink := func(dir string) {
		if err := os.Rename(dir, dir+"-moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir+"-moved", dir); err != nil {
			t.Fatal(err)
		}
	}

	hub, _ := materializeWorktreeHub(t, 2)
	w := resolve(hub)
	relink(filepath.Join(hub, ".git", "worktrees"))
	requirePolicyRefusal(t, w.checkSpawn(w.policy.spawnNames()))

	_, lanes := materializeWorktreeHub(t, 2)
	w = resolve(lanes[0])
	relink(w.policy.Git.GitDir)
	requirePolicyRefusal(t, w.checkSpawn(w.policy.spawnNames()))

	hub, _ = materializeWorktreeHub(t, 2)
	w = resolve(hub)
	entries, err := os.ReadDir(filepath.Join(hub, ".git", "worktrees"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(hub, "elsewhere"), filepath.Join(hub, ".git", "worktrees", entries[0].Name(), "config.worktree")); err != nil {
		t.Fatal(err)
	}
	_, err = NewWrapper(w.policy, "/usr/bin/sandbox-exec", SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	requirePolicyRefusal(t, err)
}

// Building the Seatbelt profile resolves the same number of paths however many
// linked worktrees there are, as long as none of their configs is a link.
func TestSeatbeltPolicyResolvesNoPathPerWorktree(t *testing.T) {
	t.Parallel()
	resolved := func(n int, inside bool) int {
		hub, _ := materializeWorktrees(t, n, inside)
		net := true
		rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), hub)
		if err != nil {
			t.Fatalf("Resolve(n=%d): %v", n, err)
		}
		calls := 0
		SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-scratch"}, func(p string) string {
			calls++
			return p
		})
		return calls
	}
	for place, inside := range worktreePlaces {
		if small, large := resolved(2, inside), resolved(9, inside); small != large {
			t.Errorf("%s: paths resolved scale with the worktree count: %d with 2 worktrees, %d with 9", place, small, large)
		}
	}
}

// linkWorktreeConfig puts a link at name in the worktrees directory of hub
// ("entry" for a whole entry, else a config file of the first one) that leads to
// the workspace, and returns the config file git then reads there and a neighbor
// of it that git does not.
func linkWorktreeConfig(t *testing.T, hub, name string) (config, neighbor string) {
	t.Helper()
	registry := filepath.Join(hub, ".git", "worktrees")
	elsewhere := filepath.Join(hub, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	link, target := filepath.Join(registry, "linked"), elsewhere
	config = filepath.Join(elsewhere, "config.worktree")
	if name != "entry" {
		entries, err := os.ReadDir(registry)
		if err != nil || len(entries) == 0 {
			t.Fatalf("reading %s: %v (entries=%d)", registry, err, len(entries))
		}
		config = filepath.Join(elsewhere, "settings")
		link, target = filepath.Join(registry, entries[0].Name(), name), config
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return config, filepath.Join(elsewhere, "notes")
}

// A worktree entry, or a config file in one, that becomes a link after the
// policy was resolved has the file it leads to denied in the next profile.
func TestSeatbeltDeniesAWorktreeConfigLinkedAfterResolve(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"entry", "config", "config.worktree"} {
		t.Run(name, func(t *testing.T) {
			hub, _ := materializeWorktreeHub(t, 2)
			net := true
			rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, seatbeltHost(), hub)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			config, neighbor := linkWorktreeConfig(t, hub, name)
			text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: "/evener-session-scratch"}, identifier.ResolveClean)
			for _, spelling := range []string{config, firmlinkAlias(config)} {
				if !writeDenied(text, params, spelling) {
					t.Errorf("%s, which git reads through the link, is not write-denied", spelling)
				}
			}
			if writeDenied(text, params, neighbor) {
				t.Errorf("%s, which git does not read, is write-denied", neighbor)
			}
		})
	}
}
