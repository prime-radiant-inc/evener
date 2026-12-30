//go:build linux

package sandbox

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// onOpen runs after once each no-symlink open has returned, with the path it
// was given.
func onOpen(t *testing.T, after func(path string)) {
	t.Helper()
	orig := openat2
	t.Cleanup(func() { openat2 = orig })
	openat2 = func(dirfd int, path string, how *unix.OpenHow) (int, error) {
		fd, err := orig(dirfd, path, how)
		after(path)
		return fd, err
	}
}

// Before each command evener opens a submodule's git dir twice, however many
// protected names it holds: once to check them and once to record what
// bubblewrap must mount.
func TestSubmoduleCostsAFixedNumberOfOpens(t *testing.T) {
	requireGit(t)
	opens := 0
	onOpen(t, func(string) { opens++ })
	measure := func(submodules ...string) int {
		w, cwd := submoduleWrapper(t, bwrapFacts(t.TempDir()), submodules...)
		cmd := exec.Command("/usr/bin/true")
		opens = 0
		if err := w.Confine(cmd, cwd); err != nil {
			t.Fatal(err)
		}
		_ = Admit(context.Background(), cmd)
		return opens
	}
	if got := measure("a", "b", "c", "d") - measure("a"); got != 3*2 {
		t.Errorf("three more submodules cost %d opens, want %d", got, 3*2)
	}
}

// A submodule whose protected name is a link, or lies behind one, refuses the
// command.
func TestConfineRefusesALinkedSubmoduleName(t *testing.T) {
	requireGit(t)
	for place, opened := range map[string]string{
		"modules":               "modules",
		"modules/second":        "second",
		"modules/second/config": "second",
	} {
		t.Run(place, func(t *testing.T) {
			w, cwd := submoduleWrapper(t, bwrapFacts(t.TempDir()), "first", "second")
			linked := false
			onOpen(t, func(path string) {
				if !linked && filepath.Base(path) == opened {
					linked = true
					replaceWithLink(t, filepath.Join(w.policy.Git.CommonDir, place))
				}
			})
			cmd := exec.Command("/usr/bin/true")
			err := w.Confine(cmd, cwd)
			_ = Admit(context.Background(), cmd)
			if !linked {
				t.Fatalf("the check opened no directory named %s", opened)
			}
			requirePolicyRefusal(t, err)
		})
	}
}
