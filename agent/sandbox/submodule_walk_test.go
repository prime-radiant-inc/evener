//go:build linux || darwin

package sandbox

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// submoduleWrapper returns a workspace-write wrapper for a repository holding
// the git dirs of the named submodules, and the repository.
func submoduleWrapper(t *testing.T, facts HostFacts, submodules ...string) (*Wrapper, string) {
	t.Helper()
	cwd := materializeWorkspace(t, MainCheckout)
	for _, name := range submodules {
		gittest.Run(t, cwd, "init", "-q", "--bare", filepath.Join(".git", "modules", name))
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
