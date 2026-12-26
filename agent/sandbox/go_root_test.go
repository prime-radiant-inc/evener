package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

// goRootDir materializes a directory standing in for a Go toolchain installed
// under the home directory, with the go binary a PATH entry names. It exists on
// disk because the probe reads the layout and RootGuard stats a grant, and its
// path is symlink-resolved because a grant is compared in canonical form.
func goRootDir(t *testing.T) string {
	t.Helper()
	root := filepath.Join(testfs.CanonicalTempDir(t), "sdk", "go1.27.5")
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "go"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	// The toolchain's own tools, which the probe requires before granting, for
	// the platform the fake host reports.
	tool := filepath.Join(root, "pkg", "tool", (goRootProbeSystem{}).goos()+"_"+runtime.GOARCH)
	if err := os.MkdirAll(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tool, "compile"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// goLink returns a path standing in for a go that PATH names through a link
// from a bin directory outside the toolchain (Homebrew's, ~/.local/bin).
func goLink(t *testing.T, target, dir string) string {
	t.Helper()
	link := filepath.Join(dir, "go")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

// goRootHosts are the host facts of each backend restricted mode runs on. The
// Go toolchain grant is not a macOS concern, so neither backend may skip it.
func goRootHosts(goRoot string) map[string]HostFacts {
	darwin := darwinSeatbeltHost()
	darwin.GoRoot = goRoot
	linux := bwrapHost()
	linux.GoRoot = goRoot
	return map[string]HostFacts{"seatbelt": darwin, "bwrap": linux}
}

// TestGoRootGrantByMode: a restricted session's SPAWNED processes may read
// the Go toolchain the go on PATH runs from, while the model's file tools stay
// confined to the worktree. The other modes' spawned layer already reads
// anywhere minus the denylist, so the grant must add nothing there (a stray
// root list would turn ReadAnywhere into a roots-only surface for a backend
// that consults ReadRoots).
func TestGoRootGrantByMode(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	cwd := mainRepo(t)

	for name, host := range goRootHosts(root) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
			if err != nil {
				t.Fatalf("Resolve(restricted): %v", err)
			}
			if !slices.Contains(rp.Spawned.ReadRoots, root) {
				t.Errorf("restricted spawned read roots must include the Go toolchain root %q, got %v", root, rp.Spawned.ReadRoots)
			}
			if slices.Contains(rp.FileTool.ReadRoots, root) {
				t.Errorf("the Go toolchain root %q must NOT reach the file-tool layer: %v", root, rp.FileTool.ReadRoots)
			}

			for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite} {
				rp, err := Resolve(SandboxPolicy{Mode: mode}, host, cwd)
				if err != nil {
					t.Fatalf("Resolve(%v): %v", mode, err)
				}
				if slices.Contains(rp.Spawned.ReadRoots, root) {
					t.Errorf("%v spawned read roots must not gain the Go toolchain root %q: %v", mode, root, rp.Spawned.ReadRoots)
				}
			}
		})
	}
}

// TestGoRootRefusesSharedTrees proves the grant reuses the RootGuard. The root
// is derived from a PATH entry, so it is untrusted input like every other
// configured root: one that names the home directory, an ancestor of it, or a
// temp root would hand a spawned process a whole multi-tenant tree, and the
// denylist could not catch it because that tree sits above every masked path.
func TestGoRootRefusesSharedTrees(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	home := filepath.Dir(cwd) // make the worktree sit under the resolved home

	for _, tc := range []struct{ name, goRoot string }{
		{"the home directory", home},
		{"an ancestor of the home directory", filepath.Dir(home)},
		{"a temp root", os.TempDir()},
		{"a relative path", "relative/go"},
		{"nothing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for name, base := range goRootHosts(tc.goRoot) {
				host := base
				host.Home = home
				host.GoLinkPath = tc.goRoot
				rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
				if err != nil {
					t.Fatalf("Resolve(%s): %v", name, err)
				}
				for _, granted := range rp.Spawned.ReadRoots {
					if granted == tc.goRoot {
						t.Errorf("%s granted the Go toolchain root %q, got roots %v", name, tc.goRoot, rp.Spawned.ReadRoots)
					}
					if granted != cwd && identifier.PathUnder(cwd, granted) {
						t.Errorf("%s granted %q, an ancestor of the worktree %q", name, granted, cwd)
					}
				}
			}
		})
	}
}

// TestRestrictedGrantsGoLinkToSpawnedOnly: when PATH reaches go through a link
// outside the toolchain, the sandbox presents that link's path as a link to the
// toolchain's own go. The pair names the admitted file, so a host link repointed
// between spawns leads nowhere new, and the link is never a read root of its own.
func TestRestrictedGrantsGoLinkToSpawnedOnly(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	link := goLink(t, filepath.Join(root, "bin", "go"), t.TempDir())
	cwd := mainRepo(t)

	for name, base := range goRootHosts(root) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := base
			host.GoLinkPath = link
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
			if err != nil {
				t.Fatalf("Resolve(restricted): %v", err)
			}
			want := []PathLink{{Path: link, Target: filepath.Join(root, "bin", "go")}}
			if !slices.Equal(rp.SpawnedLinks, want) {
				t.Errorf("restricted spawned links = %+v, want %+v", rp.SpawnedLinks, want)
			}
			if slices.Contains(rp.Spawned.ReadRoots, link) || slices.Contains(rp.FileTool.ReadRoots, link) {
				t.Errorf("the go link %q must not be a read root: spawned %v, file tool %v", link, rp.Spawned.ReadRoots, rp.FileTool.ReadRoots)
			}
		})
	}
}

// TestGoToolchainInsideTheWorktreeAddsNoRoot: a toolchain the checkout ships is
// admitted with the worktree. Naming it again as a root would grant whatever
// replaces it, so only a launcher link outside the worktree is still recorded.
func TestGoToolchainInsideTheWorktreeAddsNoRoot(t *testing.T) {
	t.Parallel()
	cwd := writableMainRepo(t)
	toolchain := filepath.Join(cwd, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(cwd, "vendor")) })
	link := goLink(t, filepath.Join(toolchain, "bin", "go"), t.TempDir())

	host := darwinSeatbeltHost()
	host.GoRoot, host.GoLinkPath = toolchain, link
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain inside the worktree must not be a read root of its own: %v", rp.Spawned.ReadRoots)
	}
	if want := []PathLink{{Path: link, Target: filepath.Join(toolchain, "bin", "go")}}; !slices.Equal(rp.SpawnedLinks, want) {
		t.Errorf("spawned links = %+v, want %+v", rp.SpawnedLinks, want)
	}
}

// goRootProbeSystem stands in for a host whose own PATH holds, or does not
// hold, the given go.
type goRootProbeSystem struct {
	stubProbeSystem
	goBin             string
	noGoOnProcessPath bool
}

func (s goRootProbeSystem) lookPath(name string) (string, error) {
	if name == "go" && s.goBin != "" && !s.noGoOnProcessPath {
		return s.goBin, nil
	}
	return "", errors.New("not found")
}

// nonDirectoryFile answers from the real filesystem: the probe reads the
// toolchain layout around the path lookPath named.
func (s goRootProbeSystem) nonDirectoryFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// TestProbeGoRootNamesTheToolchainOnPath: PATH names go through the toolchain's
// own bin directory, or through a link from another bin directory. Either way
// the grant is the toolchain the binary lives in.
func TestProbeGoRootNamesTheToolchainOnPath(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	goBin := filepath.Join(root, "bin", "go")
	link := goLink(t, goBin, t.TempDir())

	// PATH reaches go through the toolchain's own bin directory, or through a
	// link from another bin directory. Either way the grant is the toolchain
	// the binary lives in; a link outside it is reported too, because that is
	// the spelling a spawned command runs.
	for name, tc := range map[string]struct{ path, wantLink string }{
		"the toolchain's own bin directory": {goBin, ""},
		"a link from another bin directory": {link, link},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, gotLink := probeGoRoot(goRootProbeSystem{goBin: tc.path})
			if got != root || gotLink != tc.wantLink {
				t.Errorf("probeGoRoot(%q) = (%q, %q), want (%q, %q)", tc.path, got, gotLink, root, tc.wantLink)
			}
		})
	}
}

// TestProbeGoRootContributesNothing: no go on PATH, a link whose target is
// gone, a version manager's shim (a program of its own, not a link into a
// toolchain), or a relative entry must report nothing rather than emit a
// bogus root. A session never fails to start over it.
func TestProbeGoRootContributesNothing(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	shims := t.TempDir()
	if err := os.WriteFile(filepath.Join(shims, "go"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	// A wrapper script named go in a bin directory of its own, with no toolchain
	// tools beside it.
	wrapper := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(wrapper, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrapper, "go"), nil, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, path string }{
		{"no go on PATH", ""},
		{"a version manager's shim", filepath.Join(shims, "go")},
		{"a wrapper script in a bin directory", filepath.Join(wrapper, "go")},
		{"a link whose target is gone", goLink(t, filepath.Join(root, "bin", "missing"), t.TempDir())},
		{"a relative PATH entry", "relative/bin/go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, link := probeGoRoot(goRootProbeSystem{goBin: tc.path}); got != "" || link != "" {
				t.Errorf("probeGoRoot(%q) = (%q, %q), want nothing", tc.path, got, link)
			}
		})
	}
}

// TestProbeGoRootResolvesGoOnTheCommandPath: a daemon started outside the login
// shell (launchd, systemd, a GUI app) inherits a PATH without the developer
// tool directories, so the probe resolves go where a spawned command does, on
// the PATH commands are given. When that PATH is set it is the only one
// consulted: a go only the daemon's own PATH holds is not one a spawned
// command can run.
func TestProbeGoRootResolvesGoOnTheCommandPath(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	goBin := filepath.Join(root, "bin", "go")
	direct, linked, directory, empty := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(goBin, filepath.Join(direct, "go")); err != nil {
		t.Fatal(err)
	}
	goLink(t, goBin, linked)
	if err := os.Mkdir(filepath.Join(directory, "go"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		commandPath string
		system      goRootProbeSystem
		wantRoot    string
		wantLink    string
	}{
		{"go is on the command PATH only", direct, goRootProbeSystem{noGoOnProcessPath: true}, root, filepath.Join(direct, "go")},
		{"the command PATH links to it", linked, goRootProbeSystem{noGoOnProcessPath: true}, root, filepath.Join(linked, "go")},
		{"the command PATH names a directory called go", directory, goRootProbeSystem{goBin: goBin}, "", ""},
		{"the command PATH holds no go", empty, goRootProbeSystem{goBin: goBin}, "", ""},
		{"no command PATH leaves this process's", "", goRootProbeSystem{goBin: goBin}, root, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := (RealProber{system: tc.system, CommandPATH: tc.commandPath}).Probe()
			if facts.GoRoot != tc.wantRoot || facts.GoLinkPath != tc.wantLink {
				t.Errorf("probe = (%q, %q), want (%q, %q)", facts.GoRoot, facts.GoLinkPath, tc.wantRoot, tc.wantLink)
			}
		})
	}
}

// TestGoToolchainInsideTheWorktreeIsKnownByIdentity: on a case-insensitive
// filesystem (macOS) PATH may spell the checkout with another capitalisation. A
// toolchain that is inside the worktree by file identity must not become a read
// root of its own whatever its spelling: the worktree already admits it, and a
// separate root would grant whatever a task replaces it with.
func TestGoToolchainInsideTheWorktreeIsKnownByIdentity(t *testing.T) {
	t.Parallel()
	// A checkout whose own name has letters, so another capitalisation of it
	// names the same directory only where the filesystem ignores case.
	cwd := filepath.Join(testfs.CanonicalTempDir(t), "Project")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, cwd, "init", "-q")
	gittest.Run(t, cwd, "commit", "-q", "--allow-empty", "-m", "init")
	toolchain := filepath.Join(cwd, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(cwd, "vendor")) })

	spelled := filepath.Join(filepath.Dir(cwd), strings.ToUpper(filepath.Base(cwd)), "vendor", "go")
	if !sameFile(spelled, toolchain) {
		t.Skip("the filesystem distinguishes capitalisation")
	}

	host := darwinSeatbeltHost()
	host.GoRoot = spelled
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	for _, root := range rp.Spawned.ReadRoots {
		if root != cwd && sameFile(root, toolchain) {
			t.Errorf("a toolchain inside the worktree became a separate read root, spelled %q: %v", root, rp.Spawned.ReadRoots)
		}
	}
}

// TestRestrictedPresentsEachLauncherHopOutsideAdmittedTrees: a launcher
// inside an admitted tree is the host's own link and the sandbox follows it to
// its next hop. When that hop lies outside every admitted tree the sandbox has
// nothing there, so the resolver presents that spelling as a link to the
// toolchain's go and leaves the hop inside the admitted tree as it is.
func TestRestrictedPresentsEachLauncherHopOutsideAdmittedTrees(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	target := filepath.Join(root, "bin", "go")
	next := goLink(t, target, t.TempDir())
	cwd := writableMainRepo(t)
	if err := os.MkdirAll(filepath.Join(cwd, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(cwd, "bin")) })
	visible := filepath.Join(cwd, "bin", "go")
	if err := os.Symlink(next, visible); err != nil {
		t.Fatal(err)
	}

	host := darwinSeatbeltHost()
	host.GoRoot, host.GoLinkPath = root, visible
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	want := []PathLink{{Path: next, Target: target}}
	if !slices.Equal(rp.SpawnedLinks, want) {
		t.Errorf("restricted spawned links = %+v, want the hop outside the admitted trees alone, %+v", rp.SpawnedLinks, want)
	}
}

// namesToolchain reports whether any granted root is the toolchain directory
// or lies inside it: the toolchain granted as a root of its own.
func namesToolchain(roots []string, toolchain string) bool {
	return slices.ContainsFunc(roots, func(root string) bool { return underByIdentity(root, toolchain) })
}

// TestRestrictedAdmitsAToolchainInAnotherWorktreeOnlyThere: a toolchain kept
// in a worktree of the same repository is admitted with that worktree and no
// other. A session in a different worktree gets no root for it: that tree is
// writable by the session working in it, so a task there could replace the
// toolchain with a link and have this session read wherever the link leads.
// The rule holds however the policy was resolved, from a fresh probe or a
// re-rooted one.
func TestRestrictedAdmitsAToolchainInAnotherWorktreeOnlyThere(t *testing.T) {
	t.Parallel()
	_, laneA, laneB := twoLinkedLanes(t)
	toolchain := filepath.Join(laneA, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := goLink(t, filepath.Join(toolchain, "bin", "go"), t.TempDir())

	for name, base := range goRootHosts(toolchain) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := base
			host.GoLinkPath = link
			inItsWorktree, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneA)
			if err != nil {
				t.Fatalf("Resolve(restricted) in the toolchain's worktree: %v", err)
			}
			if namesToolchain(inItsWorktree.Spawned.ReadRoots, toolchain) {
				t.Errorf("a toolchain inside the worktree became a read root of its own: %v", inItsWorktree.Spawned.ReadRoots)
			}
			if len(inItsWorktree.SpawnedLinks) != 1 {
				t.Errorf("the launcher outside the worktree must still be presented: %+v", inItsWorktree.SpawnedLinks)
			}

			elsewhere, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneB)
			if err != nil {
				t.Fatalf("Resolve(restricted) in a sibling worktree: %v", err)
			}
			if namesToolchain(elsewhere.Spawned.ReadRoots, toolchain) {
				t.Errorf("a toolchain kept in another worktree became a read root here: %v", elsewhere.Spawned.ReadRoots)
			}
			if len(elsewhere.SpawnedLinks) != 0 {
				t.Errorf("a launcher for a toolchain kept in another worktree must not be presented: %+v", elsewhere.SpawnedLinks)
			}
			moved, err := elsewhere.ReRoot(laneA)
			if err != nil {
				t.Fatalf("ReRoot into the toolchain's worktree: %v", err)
			}
			if namesToolchain(moved.Spawned.ReadRoots, toolchain) {
				t.Errorf("after moving into the toolchain's worktree it became a read root of its own: %v", moved.Spawned.ReadRoots)
			}
			moved, err = inItsWorktree.ReRoot(laneB)
			if err != nil {
				t.Fatalf("ReRoot out of the toolchain's worktree: %v", err)
			}
			if namesToolchain(moved.Spawned.ReadRoots, toolchain) {
				t.Errorf("after moving out of the toolchain's worktree it became a read root of its own: %v", moved.Spawned.ReadRoots)
			}
		})
	}
}
