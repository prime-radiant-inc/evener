//go:build linux || darwin

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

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
// directory inside or outside it. Git makes the first; the others are copies of what
// it wrote, since a git command for each would be most of these tests' time.
func materializeWorktrees(t *testing.T, n int, inside bool) (hub string, lanes []string) {
	t.Helper()
	hub, _ = materializeWorktreeHub(t, 0)
	dir := filepath.Join(filepath.Dir(hub), "worktrees")
	if inside {
		dir = filepath.Join(hub, ".evener", "worktrees")
	}
	registry := filepath.Join(hub, ".git", "worktrees")
	for i := range n {
		name := "lane" + strconv.Itoa(i)
		lane, entry := filepath.Join(dir, name), filepath.Join(registry, name)
		lanes = append(lanes, lane)
		if i == 0 {
			gittest.Run(t, hub, "worktree", "add", "-q", lane)
			continue
		}
		if err := errors.Join(
			os.CopyFS(entry, os.DirFS(filepath.Join(registry, "lane0"))),
			os.WriteFile(filepath.Join(entry, "gitdir"), []byte(filepath.Join(lane, ".git")+"\n"), 0o644),
			os.Mkdir(lane, 0o755),
			os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+entry+"\n"), 0o644),
		); err != nil {
			t.Fatal(err)
		}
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
