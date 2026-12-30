//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
)

// A linked .git that changed, or a changed link its target goes through, refuses
// the next command, and the identical link lets commands run again. In between,
// a command already running and a session started then are granted nothing
// outside the worktree.
func TestBwrapRefusesAChangedGitLink(t *testing.T) {
	facts := requireRealBwrap(t)
	for _, tc := range []struct {
		name, entry string
		put         func(entry string) error
	}{
		{"another link", ".git", func(entry string) error { return os.Symlink("../other/.git", entry) }},
		{"a directory", ".git", func(entry string) error { return os.Mkdir(entry, 0o755) }},
		{"a file", ".git", func(entry string) error { return os.WriteFile(entry, []byte("gitdir: ../other/.git\n"), 0o644) }},
		{"nothing", ".git", func(string) error { return nil }},
		{"a link on the way", "hop", func(entry string) error { return os.Symlink("../other", entry) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := facts
			facts.Home = t.TempDir()
			base := varTmpDir(t)
			other := filepath.Join(base, "other")
			if err := os.Mkdir(other, 0o755); err != nil {
				t.Fatal(err)
			}
			gittest.Run(t, other, "init", "-q")
			// The changed hop reaches the git dir by this name.
			if err := os.Symlink(".git", filepath.Join(other, "store")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(other, ".git", "note"), []byte("OUTSIDE\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			wt := linkedGitCheckout(t, base, filepath.Join(base, "wt", "a", "store"), "hop/store")
			links := map[string]string{".git": "hop/store", "hop": "a"}
			if err := os.Symlink("a", filepath.Join(wt, "hop")); err != nil {
				t.Fatal(err)
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted}, wt)
			before := treeOf(t, other)
			reach := "cat .git/note ../other/.git/note; echo x > .git/added; echo x >> ../other/.git/config; true"

			// This command runs from before the change until its input ends.
			running, output := confinedScript(t, w, "read -r _; "+reach)
			input, err := running.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := w.Confine(running, wt); err != nil {
				t.Fatal(err)
			}
			if err := startAndAdmit(context.Background(), running); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(wt, tc.entry)
			if err := errors.Join(os.Remove(entry), tc.put(entry), input.Close()); err != nil {
				t.Fatal(err)
			}
			if err := running.Wait(); err != nil {
				t.Fatalf("the running command failed: %v\n%s", err, output.String())
			}
			out := output.String()
			_, err = confineAndRun(t, w, wt, "echo x > ran")
			requirePolicyRefusal(t, err)
			requireAbsent(t, filepath.Join(wt, "ran"))

			if rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, facts, wt); err == nil {
				if grantsOutsideWorktree(rp.Git) || slices.ContainsFunc(bwrapWriteRoots(rp), func(r string) bool { return r != wt }) {
					t.Errorf("a later session is granted a path outside the worktree: %+v", rp.Git)
				}
				if later, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()}); err == nil {
					more, _ := confineAndRun(t, later, wt, reach)
					out += more
				}
			}
			if strings.Contains(out, "OUTSIDE") {
				t.Errorf("a command read another repository:\n%s", out)
			}
			requireSameTree(t, other, before, out)

			if err := os.RemoveAll(entry); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(links[tc.entry], entry); err != nil {
				t.Fatal(err)
			}
			if out, err := confineAndRun(t, w, wt, "git status"); err != nil {
				t.Fatalf("the identical link is back, yet commands are refused: %v\n%s", err, out)
			}
		})
	}
}

// The config of the workspace's git dir stays read-only for a delegate whose
// directory became a repository of its own.
func TestBwrapDerivedPolicyKeepsTheLinkedGitDirProtected(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	store := filepath.Join(base, "wt", "a", "store")
	wt := linkedGitCheckout(t, base, store, "a/store")
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, wt)
	before := treeOf(t, filepath.Join(store, "hooks"))
	config, err := os.ReadFile(filepath.Join(store, "config"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(store)
	if out, err := confineAndRun(t, w, dir, "GIT_CONFIG_GLOBAL=/dev/null git init -q ."); err != nil {
		t.Fatalf("git init in the workspace: %v\n%s", err, out)
	}
	child, err := w.ReRoot(dir)
	if err != nil {
		t.Fatalf("re-root to a repository inside the workspace: %v", err)
	}
	out, err := confineAndRun(t, child, dir, "echo x > f; echo x >> store/config; echo x > store/hooks/added; mv store moved; true")
	if err != nil {
		t.Fatalf("spawn failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "f")); err != nil {
		t.Fatalf("the delegate's directory is not writable: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(store, "config")); err != nil || !bytes.Equal(got, config) {
		t.Errorf("the workspace's git config changed (err=%v): %q\n%s", err, got, out)
	}
	requireSameTree(t, filepath.Join(store, "hooks"), before, out)
}

func TestBwrapGitWorksThroughALinkedGitDir(t *testing.T) {
	checkGitWorksThroughALinkedGitDir(t, requireRealBwrap(t))
}

func TestBwrapGrantsNothingAtALinkedGitDirOutsideThatDoesNotNameTheWorktree(t *testing.T) {
	checkNothingGrantedAtAnUnmatchedLinkedGitDir(t, requireRealBwrap(t))
}

func TestBwrapOrdinaryGitWorkSucceedsInEveryWorkspaceShape(t *testing.T) {
	checkOrdinaryGitWork(t, requireRealBwrap(t), "main checkout", "linked worktree", "submodule")
}
