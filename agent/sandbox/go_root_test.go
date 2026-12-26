package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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

// TestProbeGoRootNamesTheToolchainOnPath: PATH names go through the toolchain's
// own bin directory, or through a link from another bin directory. Either way
// the grant is the toolchain the binary lives in.
func TestProbeGoRootNamesTheToolchainOnPath(t *testing.T) {
	t.Parallel()
	root := goRootDir(t)
	goBin := filepath.Join(root, "bin", "go")

	for name, path := range map[string]string{
		"the toolchain's own bin directory": goBin,
		"a link from another bin directory": goLink(t, goBin, t.TempDir()),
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

	for _, tc := range []struct{ name, path string }{
		{"no go on PATH", ""},
		{"a version manager's shim", filepath.Join(shims, "go")},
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
		want        string
	}{
		{"go is on the command PATH only", direct, goRootProbeSystem{noGoOnProcessPath: true}, root},
		{"the command PATH links to it", linked, goRootProbeSystem{noGoOnProcessPath: true}, root},
		{"the command PATH names a directory called go", directory, goRootProbeSystem{goBin: goBin}, ""},
		{"the command PATH holds no go", empty, goRootProbeSystem{goBin: goBin}, ""},
		{"no command PATH leaves this process's", "", goRootProbeSystem{goBin: goBin}, root},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := (RealProber{system: tc.system, CommandPATH: tc.commandPath}).Probe().GoRoot
			if got != tc.want {
				t.Errorf("GoRoot = %q, want %q", got, tc.want)
			}
		})
	}
}
