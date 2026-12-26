package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

// goRootDirs materializes two directories standing in for a Go toolchain
// installed under the home directory: the one on PATH, and a newer toolchain
// the go command downloaded into its module cache. Each carries a bin/go so the
// probe's shape check admits it, and both exist on disk because the probe and
// RootGuard stat a candidate. Paths are symlink-resolved because a grant is
// compared in canonical form.
func goRootDirs(t *testing.T) (onPath, switched string) {
	t.Helper()
	base := testfs.CanonicalTempDir(t)
	onPath = filepath.Join(base, "sdk", "go1.27.5")
	switched = filepath.Join(base, "go", "pkg", "mod", "golang.org", "toolchain")
	for _, root := range []string{onPath, switched} {
		if err := os.MkdirAll(filepath.Join(root, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "bin", "go"), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return onPath, switched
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
	root, _ := goRootDirs(t)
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
// comes from a binary PATH resolves, so it is untrusted input like every other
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

// goRootProbeSystem stands in for a host with a go on PATH. Asked for its
// GOROOT outside any module it names the toolchain it was started from; asked
// inside a module whose go.mod wants a newer Go, it names the newer toolchain
// the go command switched to in its module cache, the way the real one does.
type goRootProbeSystem struct {
	stubProbeSystem
	goBin             string
	noGoOnProcessPath bool      // this process's PATH holds no go
	goEnvErr          error     //
	goEnv             *[]string // receives the environment the probe hands go, when set
	outsideModule     string    // GOROOT as answered from a directory with no go.mod
	insideModule      string    // GOROOT as answered from inside the evener module
	goBinaryPresent   bool
}

func (s goRootProbeSystem) lookPath(name string) (string, error) {
	if name == "go" && s.goBin != "" && !s.noGoOnProcessPath {
		return s.goBin, nil
	}
	return "", errors.New("not found")
}

func (s goRootProbeSystem) output(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != s.goBin {
		return s.stubProbeSystem.output(ctx, name, args...)
	}
	if s.goEnvErr != nil {
		return nil, s.goEnvErr
	}
	// -C names the directory the go command runs from. Only this host's root
	// holds no go.mod; started from any other directory the command switches.
	if slices.Equal(args, []string{"env", "-C", "/", "GOROOT"}) {
		return []byte(s.outsideModule + "\n"), nil
	}
	return []byte(s.insideModule + "\n"), nil
}

func (s goRootProbeSystem) nonDirectoryFile(path string) bool {
	return s.goBinaryPresent && (path == filepath.Join(s.outsideModule, "bin", "go") || path == filepath.Join(s.insideModule, "bin", "go"))
}

// outputEnv hands the probe's environment to the slice goEnv names, then answers
// as output.
func (s goRootProbeSystem) outputEnv(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	if s.goEnv != nil {
		*s.goEnv = env
	}
	return s.output(ctx, name, args...)
}

// TestProbeGoRootNamesTheToolchainOnPath: the probe asks the go on PATH for its
// GOROOT from outside any module. Run from the session's checkout instead, the
// same command names a toolchain the go command downloaded for that module,
// which is not the one a go test in a smaller module runs.
func TestProbeGoRootNamesTheToolchainOnPath(t *testing.T) {
	t.Parallel()
	onPath, switched := goRootDirs(t)
	system := goRootProbeSystem{
		goBin:           filepath.Join(onPath, "bin", "go"),
		outsideModule:   onPath,
		insideModule:    switched,
		goBinaryPresent: true,
	}

	if got := probeGoRoot(system); got != onPath {
		t.Errorf("probeGoRoot = %q, want the toolchain on PATH %q (the switched toolchain is %q)", got, onPath, switched)
	}
}

// TestProbeGoRootContributesNothing: a host with no go on PATH, a go that
// cannot answer, or an answer that is not a Go toolchain directory must leave
// the fact empty rather than emit a bogus root. A session never fails to start
// over it.
func TestProbeGoRootContributesNothing(t *testing.T) {
	t.Parallel()
	onPath, _ := goRootDirs(t)
	goBin := filepath.Join(onPath, "bin", "go")
	for _, tc := range []struct {
		name   string
		system goRootProbeSystem
	}{
		{"no go on PATH", goRootProbeSystem{}},
		{"go fails to answer", goRootProbeSystem{goBin: goBin, goEnvErr: errors.New("exit status 2")}},
		{"go is silent", goRootProbeSystem{goBin: goBin, outsideModule: "  ", goBinaryPresent: true}},
		{"the named directory is absent", goRootProbeSystem{goBin: goBin, outsideModule: "/nonexistent/go", goBinaryPresent: true}},
		{"the named directory holds no go binary", goRootProbeSystem{goBin: goBin, outsideModule: onPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeGoRoot(tc.system); got != "" {
				t.Errorf("probeGoRoot = %q, want nothing", got)
			}
		})
	}
}

// TestProbeGoRootRunsGoWithoutAConfigDirectory: go records telemetry under the
// user's configuration directory, from a child that outlives the command, so a
// caller that redirected that directory and removes it afterwards races the
// writer. The probe hands go no such directory and passes everything else
// through.
func TestProbeGoRootRunsGoWithoutAConfigDirectory(t *testing.T) {
	t.Parallel()
	onPath, _ := goRootDirs(t)
	var goEnv []string
	stub := stubProbeSystem{env: map[string]string{
		"HOME":            "/Users/tester/session-home",
		"XDG_CONFIG_HOME": "/Users/tester/session-config",
		"GOROOT":          onPath,
		"PATH":            "/usr/bin:/bin",
	}}
	system := goRootProbeSystem{
		stubProbeSystem: stub,
		goBin:           filepath.Join(onPath, "bin", "go"),
		goEnv:           &goEnv,
		outsideModule:   onPath,
		goBinaryPresent: true,
	}
	if got := probeGoRoot(system); got != onPath {
		t.Fatalf("probeGoRoot = %q, want %q", got, onPath)
	}
	if len(goEnv) == 0 {
		t.Fatal("the probe handed go no environment")
	}
	for _, kv := range goEnv {
		if strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			t.Errorf("the probe handed go the caller's configuration directory: %s", kv)
		}
	}
	if !slices.Contains(goEnv, "GOROOT="+onPath) {
		t.Errorf("the probe dropped the rest of the environment: %v", goEnv)
	}
}

// TestProbeGoRootResolvesGoOnTheCommandPath: a daemon started outside the login
// shell (launchd, systemd, a GUI app) inherits a PATH without the developer
// tool directories, so the probe resolves go where a spawned command does, on
// the PATH commands are given, and falls back to this process's PATH only when
// that one holds no go.
func TestProbeGoRootResolvesGoOnTheCommandPath(t *testing.T) {
	t.Parallel()
	onPath, _ := goRootDirs(t)
	withGo, withoutGo, withGoDirectory := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Symlink(filepath.Join(onPath, "bin", "go"), filepath.Join(withGo, "go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(withGoDirectory, "go"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name        string
		commandPath string
		system      goRootProbeSystem
		want        string
	}{
		{
			name:        "go is on the command PATH only",
			commandPath: withGo,
			system:      goRootProbeSystem{goBin: filepath.Join(withGo, "go"), noGoOnProcessPath: true, outsideModule: onPath, goBinaryPresent: true},
			want:        onPath,
		},
		{
			name:        "the command PATH holds no go",
			commandPath: withoutGo,
			system:      goRootProbeSystem{goBin: filepath.Join(onPath, "bin", "go"), outsideModule: onPath, goBinaryPresent: true},
			want:        onPath,
		},
		{
			name:        "the command PATH names a directory called go",
			commandPath: withGoDirectory,
			system:      goRootProbeSystem{goBin: filepath.Join(onPath, "bin", "go"), outsideModule: onPath, goBinaryPresent: true},
			want:        onPath,
		},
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
