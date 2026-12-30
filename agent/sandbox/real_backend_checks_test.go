//go:build linux || darwin

package sandbox

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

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
