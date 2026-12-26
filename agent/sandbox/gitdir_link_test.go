package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// linkedGitCheckout makes a committed checkout at <base>/wt, moves its git dir
// to store and leaves .git a link to it, written as target.
func linkedGitCheckout(t *testing.T, base, store, target string) (wt string) {
	t.Helper()
	wt = filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, wt, "init", "-q")
	gittest.Run(t, wt, "commit", "-q", "--allow-empty", "-m", "init")
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(wt, ".git"), store); err != nil {
		t.Fatal(err)
	}
	replaceGitEntry(t, wt, func(entry string) error { return os.Symlink(target, entry) })
	return wt
}

// replaceGitEntry removes wt's .git and runs put, when not nil, to make another.
func replaceGitEntry(t *testing.T, wt string, put func(entry string) error) {
	t.Helper()
	entry := filepath.Join(wt, ".git")
	if err := os.RemoveAll(entry); err != nil {
		t.Fatal(err)
	}
	if put == nil {
		return
	}
	if err := put(entry); err != nil {
		t.Fatal(err)
	}
}

// A git dir outside the worktree reached through a linked .git is granted only
// when the link names it directly, it is a repository, and its core.worktree
// names this worktree.
func TestClassifyGrantsALinkedGitDirOutsideOnlyWhenItNamesTheWorktree(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, wt, store string)
		granted bool
	}{
		{"names the worktree", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", wt)
		}, true},
		{"names no worktree", func(*testing.T, string, string) {}, false},
		{"names another worktree", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", filepath.Dir(wt))
		}, false},
		{"reached through another link", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", wt)
			hop := filepath.Join(filepath.Dir(wt), "hop")
			if err := os.Symlink(store, hop); err != nil {
				t.Fatal(err)
			}
			replaceGitEntry(t, wt, func(entry string) error { return os.Symlink(hop, entry) })
		}, false},
		{"not a repository", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", wt)
			if err := os.RemoveAll(filepath.Join(store, "objects")); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := clean(t.TempDir())
			store := filepath.Join(base, "store")
			wt := linkedGitCheckout(t, base, store, "../store")
			tc.prepare(t, wt, store)
			l := classify(t, wt)
			if got := grantsOutside(l); got != tc.granted || l.OutsideRefused == tc.granted {
				t.Fatalf("granted = %v, refused = %v, want granted %v: %+v", got, l.OutsideRefused, tc.granted, l)
			}
			if tc.granted && !slices.Contains(l.ReadGrantPaths, store) {
				t.Fatalf("the accepted git dir is not readable: %v", l.ReadGrantPaths)
			}
			for _, surface := range []string{filepath.Join(wt, ".git"), filepath.Join(store, "config"), filepath.Join(store, "hooks")} {
				mustContain(t, l.ProtectedPaths, surface, "ProtectedPaths")
			}
		})
	}
}

// The startup line of a session whose linked git dir outside was not granted
// names the git dir and the worktree its core.worktree must name.
func TestEnforcementLineNamesTheWorktreeALinkedGitDirMustName(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	store := filepath.Join(base, "store")
	wt := linkedGitCheckout(t, base, store, "../store")
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, wt)); !strings.Contains(line, store) || !strings.Contains(line, wt) {
		t.Errorf("the line does not say what to set: %q", line)
	}
	gittest.Run(t, wt, "config", "core.worktree", wt)
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, wt)); strings.Contains(line, store) {
		t.Errorf("the line reports an accepted git dir as refused: %q", line)
	}
}

// linkedGitInsideWorktree is a checkout whose .git links to <wt>/a/store, with
// a second repository at <wt>/second.
func linkedGitInsideWorktree(t *testing.T) (wt, store string) {
	t.Helper()
	base := clean(t.TempDir())
	store = filepath.Join(base, "wt", "a", "store")
	wt = linkedGitCheckout(t, base, store, "a/store")
	gittest.Run(t, wt, "init", "-q", "second")
	return wt, store
}

// changedGitLinks are the things a linked .git can be replaced with.
var changedGitLinks = map[string]func(entry string) error{
	"another link": func(entry string) error { return os.Symlink("second/.git", entry) },
	"a directory":  func(entry string) error { return os.Mkdir(entry, 0o755) },
	"a file":       func(entry string) error { return os.WriteFile(entry, []byte("gitdir: second/.git\n"), 0o644) },
	"nothing":      nil,
}

// A policy derived at the session's own worktree root, from there or from a
// worktree of its repository, is refused once .git is not the link the session
// recorded, and accepted again once that link is back.
func TestDerivedPoliciesRefuseAChangedGitLink(t *testing.T) {
	requireGit(t)
	for name, put := range changedGitLinks {
		t.Run(name, func(t *testing.T) {
			wt, _ := linkedGitInsideWorktree(t)
			lane := filepath.Join(filepath.Dir(wt), "lane")
			gittest.Run(t, wt, "worktree", "add", "-q", lane)
			root := acceptFixturePolicy(t, ModeWorkspaceWrite, wt)
			inLane, err := root.ReRoot(lane)
			if err != nil {
				t.Fatalf("re-root to a worktree of the linked repository: %v", err)
			}
			derived := func() []error {
				var errs []error
				for _, from := range []*ResolvedPolicy{&root, inLane} {
					_, rerooted := from.ReRoot(wt)
					_, control := from.ControlPolicy(wt)
					errs = append(errs, rerooted, control)
				}
				return errs
			}
			replaceGitEntry(t, wt, put)
			for _, err := range derived() {
				requirePolicyRefusal(t, err)
			}
			replaceGitEntry(t, wt, func(entry string) error { return os.Symlink("a/store", entry) })
			for _, err := range derived() {
				if err != nil {
					t.Fatalf("the recorded link is back, yet a derived policy is refused: %v", err)
				}
			}
		})
	}
}

// A policy derived for a directory inside the workspace keeps the workspace's
// own git surfaces protected, whatever git layout that directory has now.
func TestDerivedPoliciesKeepTheWorkspacesGitSurfacesProtected(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T) (wt, gitDir, dir string)
		change  func(t *testing.T, wt, dir string)
	}{
		{"a repository above the linked git dir", func(t *testing.T) (string, string, string) {
			wt, store := linkedGitInsideWorktree(t)
			return wt, store, filepath.Dir(store)
		}, func(t *testing.T, wt, dir string) { gittest.Run(t, dir, "init", "-q") }},
		{"the link removed", func(t *testing.T) (string, string, string) {
			wt, store := linkedGitInsideWorktree(t)
			return wt, store, filepath.Dir(store)
		}, func(t *testing.T, wt, dir string) { replaceGitEntry(t, wt, nil) }},
		{"a repository in a real git dir", func(t *testing.T) (string, string, string) {
			wt := materializeWorkspace(t, MainCheckout)
			return wt, filepath.Join(wt, ".git"), filepath.Join(wt, ".git")
		}, func(t *testing.T, wt, dir string) {
			if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, gitDir, dir := tc.prepare(t)
			root := acceptFixturePolicy(t, ModeWorkspaceWrite, wt)
			tc.change(t, wt, dir)
			child, err := root.ReRoot(dir)
			if err != nil {
				requirePolicyRefusal(t, err)
				return // a refusal grants nothing
			}
			argv := buildBwrapArgv(*child, SessionDirs{}, dir)
			for _, surface := range []string{filepath.Join(gitDir, "config"), filepath.Join(gitDir, "hooks")} {
				mustContain(t, child.Git.ProtectedPaths, surface, "ProtectedPaths")
				if !hasSeq(argv, "--ro-bind", surface, surface) {
					t.Errorf("%s is not bound read-only: %v", surface, argv)
				}
			}
		})
	}
}

// writeDenied reports whether the Seatbelt profile denies writing path and
// everything beneath it.
func writeDenied(text string, params []DirParam, path string) bool {
	return slices.ContainsFunc(params, func(p DirParam) bool {
		return p.Path == path && strings.Contains(text, "(deny file-write* "+literalAndSubpath(p.Key)+")")
	})
}

// The Seatbelt profile denies writing a linked .git at the link's own place and
// the git dir's config and hooks at theirs, pins the directories above them,
// and leaves the git dir itself writable so git can commit.
func TestSeatbeltProtectsALinkedGitDir(t *testing.T) {
	requireGit(t)
	wt, store := linkedGitInsideWorktree(t)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, seatbeltHost(), wt)
	if err != nil {
		t.Fatal(err)
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{}, identifier.ResolveClean)
	for _, path := range []string{filepath.Join(wt, ".git"), filepath.Join(store, "config"), filepath.Join(store, "hooks")} {
		if !writeDenied(text, params, path) || !writeDenied(text, params, firmlinkAlias(path)) {
			t.Errorf("%s is not write-denied in both firmlink spellings", path)
		}
	}
	if writeDenied(text, params, store) {
		t.Error("the whole git dir is write-denied, so git cannot commit")
	}
	for _, dir := range []string{store, filepath.Dir(store)} {
		if !unlinkDenied(text, params, dir) {
			t.Errorf("%s is not pinned", dir)
		}
	}
}
