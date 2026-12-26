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

// TestGoToolchainInsideTheWorktreeAddsNoRoot: a toolchain the checkout ships is
// admitted with the worktree. Naming it again as a root would grant whatever
// replaces it.
func TestGoToolchainInsideTheWorktreeAddsNoRoot(t *testing.T) {
	t.Parallel()
	cwd := writableMainRepo(t)
	toolchain := filepath.Join(cwd, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Join(cwd, "vendor")) })

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain inside the worktree must not be a read root of its own: %v", rp.Spawned.ReadRoots)
	}
}

// goRootProbeSystem stands in for a host whose own PATH holds, or does not
// hold, the given go.
type goRootProbeSystem struct {
	stubProbeSystem
	goBin             string
	noGoOnProcessPath bool
	goosValue         string // the platform the fake host reports, when not the stub's
}

func (s goRootProbeSystem) goos() string {
	if s.goosValue != "" {
		return s.goosValue
	}
	return s.stubProbeSystem.goos()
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

	for name, path := range map[string]string{
		"the toolchain's own bin directory": goBin,
		"a link from another bin directory": link,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := probeGoRoot(goRootProbeSystem{goBin: path}); got != root {
				t.Errorf("probeGoRoot(%q) = %q, want %q", path, got, root)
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
			if got := probeGoRoot(goRootProbeSystem{goBin: tc.path}); got != "" {
				t.Errorf("probeGoRoot(%q) = %q, want nothing", tc.path, got)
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
	}{
		{"go is on the command PATH only", direct, goRootProbeSystem{noGoOnProcessPath: true}, root},
		{"the command PATH links to it", linked, goRootProbeSystem{noGoOnProcessPath: true}, root},
		{"the command PATH names a directory called go", directory, goRootProbeSystem{goBin: goBin}, ""},
		{"the command PATH holds no go", empty, goRootProbeSystem{goBin: goBin}, ""},
		{"no command PATH leaves this process's", "", goRootProbeSystem{goBin: goBin}, root},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			facts := (RealProber{system: tc.system, CommandPATH: tc.commandPath}).Probe()
			if facts.GoRoot != tc.wantRoot {
				t.Errorf("probe found the toolchain at %q, want %q", facts.GoRoot, tc.wantRoot)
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
	for name, base := range goRootHosts(toolchain) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			host := base
			inItsWorktree, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneA)
			if err != nil {
				t.Fatalf("Resolve(restricted) in the toolchain's worktree: %v", err)
			}
			if namesToolchain(inItsWorktree.Spawned.ReadRoots, toolchain) {
				t.Errorf("a toolchain inside the worktree became a read root of its own: %v", inItsWorktree.Spawned.ReadRoots)
			}
			elsewhere, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneB)
			if err != nil {
				t.Fatalf("Resolve(restricted) in a sibling worktree: %v", err)
			}
			if namesToolchain(elsewhere.Spawned.ReadRoots, toolchain) {
				t.Errorf("a toolchain kept in another worktree became a read root here: %v", elsewhere.Spawned.ReadRoots)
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

// TestRestrictedGrantsAToolchainUnderAStaleWorktreeRegistration: git's worktree
// registry can still name a directory that is no longer a worktree. A toolchain
// installed there is an ordinary one outside every worktree and is granted;
// what decides is the toolchain's own place, not an old registration.
func TestRestrictedGrantsAToolchainUnderAStaleWorktreeRegistration(t *testing.T) {
	t.Parallel()
	cwd := writableMainRepo(t)
	outside := t.TempDir()
	toolchain := filepath.Join(outside, "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(cwd, ".git", "worktrees", "stale")
	if err := os.MkdirAll(registry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registry, "gitdir"), []byte(filepath.Join(outside, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if !slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain under a directory an old registry entry names was not granted: %v", rp.Spawned.ReadRoots)
	}
}

// TestRestrictedGrantsAToolchainToASessionOutsideAnyRepository: a session in a
// directory that is not a git worktree gets the toolchain grant as usual.
func TestRestrictedGrantsAToolchainToASessionOutsideAnyRepository(t *testing.T) {
	t.Parallel()
	toolchain := goRootDir(t)
	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, t.TempDir())
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if !slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain was not granted to a session outside any repository: %v", rp.Spawned.ReadRoots)
	}
}

// TestRestrictedAdmitsAToolchainInANestedRepositoryOnlyWithItsWorktree: an SDK
// built from a source checkout of its own, kept inside a worktree of the
// session's repository, belongs to that worktree as much as any other directory
// in it. The checkout's own git entry must not hide the worktree around it.
func TestRestrictedAdmitsAToolchainInANestedRepositoryOnlyWithItsWorktree(t *testing.T) {
	t.Parallel()
	_, laneA, laneB := twoLinkedLanes(t)
	nested := filepath.Join(laneA, "go-src")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, nested, "init", "-q")
	toolchain := filepath.Join(nested, "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	inItsWorktree, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneA)
	if err != nil {
		t.Fatalf("Resolve(restricted) in the worktree holding the checkout: %v", err)
	}
	if namesToolchain(inItsWorktree.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain inside the worktree became a read root of its own: %v", inItsWorktree.Spawned.ReadRoots)
	}
	elsewhere, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, laneB)
	if err != nil {
		t.Fatalf("Resolve(restricted) in a sibling worktree: %v", err)
	}
	if namesToolchain(elsewhere.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain in a nested repository inside another worktree became a read root here: %v", elsewhere.Spawned.ReadRoots)
	}
}

// TestProbeGoRootNamesAToolchainBuiltForEitherDarwinArchitecture: macOS runs an
// Intel Go toolchain on Apple Silicon under Rosetta and the other way round, so
// a darwin host accepts a toolchain whose tools sit in either architecture's
// directory. The probe still judges the layout on disk and runs nothing.
func TestProbeGoRootNamesAToolchainBuiltForEitherDarwinArchitecture(t *testing.T) {
	t.Parallel()
	for name, tools := range map[string]string{"arm64": "darwin_arm64", "amd64": "darwin_amd64"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(testfs.CanonicalTempDir(t), "sdk", "go-"+tools)
			if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "bin", "go"), nil, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "pkg", "tool", tools), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "pkg", "tool", tools, "compile"), nil, 0o755); err != nil {
				t.Fatal(err)
			}
			if got := probeGoRoot(goRootProbeSystem{goBin: filepath.Join(root, "bin", "go"), goosValue: "darwin"}); got != root {
				t.Errorf("a darwin toolchain with its tools in %s was not named: got %q, want %q", tools, got, root)
			}
		})
	}
}

// TestARestrictedSessionsToolchainIsNotGrantedToSandboxesInsideItsWorkspace: a
// sandbox for a folder or repository inside a restricted session's workspace gets
// no read root for a toolchain the session can write, however far it is derived.
// One outside the workspace is granted to each of them.
func TestARestrictedSessionsToolchainIsNotGrantedToSandboxesInsideItsWorkspace(t *testing.T) {
	t.Parallel()
	workspace := testfs.CanonicalTempDir(t)
	folder := filepath.Join(workspace, "folder")
	deeper := filepath.Join(folder, "deeper")
	inside, outside := filepath.Join(workspace, "sdk", "go"), goRootDir(t)
	for _, dir := range []string{deeper, filepath.Join(inside, "bin")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for toolchain, granted := range map[string]bool{inside: false, outside: true} {
		for name, host := range goRootHosts(toolchain) {
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, workspace)
			if err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{folder, deeper} {
				own, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, dir)
				if err != nil {
					t.Fatal(err)
				}
				child, err := rp.AcceptDerived(own)
				if err != nil {
					t.Fatal(err)
				}
				if got := namesToolchain(child.Spawned.ReadRoots, toolchain); got != granted {
					t.Errorf("%s: toolchain %s granted in %s = %v, want %v", name, toolchain, dir, got, granted)
				}
				rp = child
			}
		}
	}
}

// TestSandboxesRefuseAToolchainThatMovedAfterTheSessionStarted: the toolchain is
// recorded like every read root, so a sandbox derived once its path leads
// elsewhere is refused.
func TestSandboxesRefuseAToolchainThatMovedAfterTheSessionStarted(t *testing.T) {
	t.Parallel()
	for name, host := range goRootHosts(goRootDir(t)) {
		cwd := mainRepo(t)
		rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
		if err != nil {
			t.Fatal(err)
		}
		moved := host.GoRoot + "-" + name
		if err := os.Rename(host.GoRoot, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, host.GoRoot); err != nil {
			t.Fatal(err)
		}
		if _, err := rp.ReRoot(cwd); err == nil {
			t.Errorf("%s: a sandbox was derived with the toolchain at another place", name)
		}
		if err := os.Remove(host.GoRoot); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(moved, host.GoRoot); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRestrictedKeepsAMaskedToolchainHidden: a toolchain in a masked place is
// not granted, and a mask inside a granted one stays.
func TestRestrictedKeepsAMaskedToolchainHidden(t *testing.T) {
	t.Parallel()
	for name, host := range goRootHosts(goRootDir(t)) {
		for masked, granted := range map[string]bool{filepath.Dir(host.GoRoot): false, filepath.Join(host.GoRoot, "private"): true} {
			rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, DenylistAdd: []string{masked}}, host, mainRepo(t))
			if err != nil {
				t.Fatal(err)
			}
			if got := namesToolchain(rp.Spawned.ReadRoots, host.GoRoot); got != granted {
				t.Errorf("%s: toolchain granted with %s masked = %v, want %v", name, masked, got, granted)
			}
			if !slices.Contains(rp.MaskedPaths, masked) {
				t.Errorf("%s: %s is not masked", name, masked)
			}
		}
	}
}
