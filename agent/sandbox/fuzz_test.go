//go:build evenerfuzz

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/identifier"
)

// structuralFixture is a complete Git metadata shape made directly under a test
// root. It deliberately never invokes Git: ClassifyWorkspace is specified to
// understand these on-disk forms without a subprocess, and the fuzzers must not
// depend on an ambient Git installation.
type structuralFixture struct {
	root      string
	main      string
	linked    string
	submodule string
	nonGit    string
	malformed string
	symlinked string
}

func newStructuralFixture(t testing.TB, includeVariant byte) structuralFixture {
	t.Helper()
	root := identifier.ResolveClean(t.TempDir())
	fixture := structuralFixture{
		root:      root,
		main:      filepath.Join(root, "main"),
		linked:    filepath.Join(root, "linked"),
		submodule: filepath.Join(root, "submodule"),
		nonGit:    filepath.Join(root, "plain"),
		malformed: filepath.Join(root, "malformed"),
		symlinked: filepath.Join(root, "symlinked"),
	}

	mainGit := filepath.Join(fixture.main, ".git")
	linkedGit := filepath.Join(mainGit, "worktrees", "lane")
	submoduleGit := filepath.Join(mainGit, "modules", "libs", "nested")
	for _, dir := range []string{
		fixture.main,
		fixture.linked,
		fixture.submodule,
		fixture.nonGit,
		fixture.malformed,
		fixture.symlinked,
		filepath.Join(mainGit, "objects"),
		filepath.Join(mainGit, "refs"),
		filepath.Join(mainGit, "logs"),
		filepath.Join(mainGit, "hooks"),
		linkedGit,
		submoduleGit,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir structural fixture %q: %v", dir, err)
		}
	}

	include := "../included.conf"
	if includeVariant%3 == 1 {
		include = "../outside.conf"
	}
	if includeVariant%3 == 2 {
		// This glob's literal base is the writable main checkout. The resolver
		// must refuse it rather than attempt a host filesystem glob.
		include = "../*.conf"
	}
	writeStructuralFile(t, filepath.Join(mainGit, "HEAD"), "ref: refs/heads/main\n")
	writeStructuralFile(t, filepath.Join(mainGit, "config"), "[include]\npath = "+include+"\n")
	writeStructuralFile(t, filepath.Join(mainGit, "config.worktree"), "[core]\nrepositoryformatversion = 0\n")
	writeStructuralFile(t, filepath.Join(fixture.main, "included.conf"), "[includeIf \"gitdir:*\"]\npath = nested.conf\n")
	writeStructuralFile(t, filepath.Join(fixture.main, "nested.conf"), "[core]\nhooksPath = hooks\n")
	writeStructuralFile(t, filepath.Join(fixture.root, "outside.conf"), "[core]\neditor = true\n")
	writeStructuralFile(t, filepath.Join(submoduleGit, "config"), "[core]\nrepositoryformatversion = 0\n")
	writeStructuralFile(t, filepath.Join(fixture.linked, ".git"), "gitdir: "+linkedGit+"\n")
	writeStructuralFile(t, filepath.Join(linkedGit, "gitdir"), filepath.Join(fixture.linked, ".git")+"\n")
	writeStructuralFile(t, filepath.Join(fixture.submodule, ".git"), "gitdir: "+submoduleGit+"\n")
	writeStructuralFile(t, filepath.Join(fixture.malformed, ".git"), "not a gitdir pointer\n")
	if err := os.Symlink(mainGit, filepath.Join(fixture.symlinked, ".git")); err != nil {
		t.Fatalf("symlink structural git dir: %v", err)
	}
	return fixture
}

func writeStructuralFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write structural fixture %q: %v", path, err)
	}
}

func FuzzSandboxStructuralContract(f *testing.F) {
	for _, seed := range []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 255} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, variant byte) {
		fixture := newStructuralFixture(t, variant)
		cwd := []string{fixture.main, fixture.linked, fixture.submodule, fixture.nonGit, fixture.malformed, fixture.symlinked}[(int(variant)/3)%6]
		layout, err := ClassifyWorkspace(cwd, nil)
		if cwd == fixture.malformed {
			if err == nil {
				t.Fatalf("malformed .git pointer %q resolved as %+v", cwd, layout)
			}
			return
		}
		// The symlinked checkout is granted nothing at its git dir outside, so
		// the glob beside that git dir reaches nothing writable from there.
		if variant%3 == 2 && (cwd == fixture.main || cwd == fixture.linked) {
			if err == nil {
				t.Fatalf("writable include glob %q resolved as %+v", cwd, layout)
			}
			return
		}
		if err != nil {
			t.Fatalf("ClassifyWorkspace(%q): %v", cwd, err)
		}
		for _, protected := range layout.ProtectedPaths {
			for _, writable := range layout.WritablePaths {
				if protected == writable || identifier.PathUnder(writable, protected) {
					t.Fatalf("layout grants protected path %q through writable root %q", protected, writable)
				}
			}
		}

		net := variant&1 == 0
		mode := []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted}[int(variant)%3]
		rp, rerr := Resolve(SandboxPolicy{Mode: mode, Network: &net}, HostFacts{
			OS: "linux", Home: filepath.Join(fixture.root, "home"), BwrapPath: "/fixture/bwrap", BwrapCapable: true,
		}, cwd)
		if rerr != nil {
			var refusal *RefusalError
			if !errors.As(rerr, &refusal) {
				t.Fatalf("Resolve returned non-refusal error %T: %v", rerr, rerr)
			}
			return
		}
		for _, root := range slices.Concat(rp.FileTool.ReadRoots, rp.FileTool.WriteRoots, rp.Spawned.ReadRoots, rp.Spawned.WriteRoots) {
			if rp.Masks(root) {
				t.Fatalf("Resolve granted masked path %q through %q", rp.MaskedPaths, root)
			}
		}
	})
}

// FuzzSandboxProbe covers capability discovery through a scripted host boundary.
// It exercises success and failure outcomes without consulting the real OS,
// filesystem, PATH, kernel, or any executable.
func FuzzSandboxProbe(f *testing.F) {
	for _, seed := range []byte{0, 1, 2, 3, 7, 255} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, variant byte) {
		fake := scriptedProbeSystem{
			osName:          []string{"linux", "darwin", "windows"}[int(variant)%3],
			home:            "/fixture/home",
			bwrapPath:       "/fixture/bwrap",
			bwrapFound:      variant&1 == 0,
			bwrapRunErr:     nil,
			bwrapHelp:       []byte("usage --overlay-src\n"),
			kernel:          []byte("fixture-kernel\r\n"),
			seatbeltPresent: variant&2 == 0,
		}
		if variant&4 != 0 {
			fake.homeErr = errors.New("home unavailable")
		}
		if variant&8 != 0 {
			fake.bwrapRunErr = errors.New("user namespace unavailable")
		}
		if variant&16 != 0 {
			fake.bwrapHelp = []byte("usage without overlays\n")
		}
		if variant&32 != 0 {
			fake.bwrapHelpErr = errors.New("help unavailable")
		}
		if variant&64 != 0 {
			fake.kernelErr = errors.New("uname unavailable")
		}

		facts := (RealProber{system: fake}).Probe()
		if facts.OS != fake.osName {
			t.Fatalf("probe OS = %q, want %q", facts.OS, fake.osName)
		}
		if fake.homeErr != nil && facts.Home != "" {
			t.Fatalf("failed home lookup leaked %q", facts.Home)
		}
		if fake.homeErr == nil && facts.Home != fake.home {
			t.Fatalf("probe home = %q, want %q", facts.Home, fake.home)
		}
		if fake.bwrapFound {
			if facts.BwrapPath != fake.bwrapPath {
				t.Fatalf("bwrap path = %q, want %q", facts.BwrapPath, fake.bwrapPath)
			}
			if facts.BwrapCapable != (fake.bwrapRunErr == nil) {
				t.Fatalf("bwrap capability = %v, run error = %v", facts.BwrapCapable, fake.bwrapRunErr)
			}
			if facts.OverlaySupported != (fake.bwrapHelpErr == nil && string(fake.bwrapHelp) == "usage --overlay-src\n") {
				t.Fatalf("overlay capability = %v, help = %q err = %v", facts.OverlaySupported, fake.bwrapHelp, fake.bwrapHelpErr)
			}
		} else if facts.BwrapPath != "" || facts.BwrapCapable || facts.OverlaySupported {
			t.Fatalf("missing bwrap produced facts %+v", facts)
		}
		if fake.kernelErr != nil && facts.KernelVersion != "" {
			t.Fatalf("failed uname leaked %q", facts.KernelVersion)
		}
		if fake.kernelErr == nil && facts.KernelVersion != "fixture-kernel" {
			t.Fatalf("kernel version = %q", facts.KernelVersion)
		}
		if fake.osName == "darwin" && fake.seatbeltPresent {
			if facts.SandboxExecPath != "/usr/bin/sandbox-exec" {
				t.Fatalf("darwin seatbelt path = %q", facts.SandboxExecPath)
			}
		} else if facts.SandboxExecPath != "" {
			t.Fatalf("non-darwin/unavailable seatbelt path = %q", facts.SandboxExecPath)
		}
		fuzzHostProbeAdapterNoProcess(t)
	})
}

// fuzzHostProbeAdapterNoProcess touches only test-owned paths. The attempted
// command names do not exist, so exec.CommandContext fails before a child can
// start; this covers the real adapter's construction path without a host probe.
func fuzzHostProbeAdapterNoProcess(t *testing.T) {
	t.Helper()
	host := hostProbeSystem{}
	if host.goos() == "" {
		t.Fatal("host probe adapter returned an empty OS")
	}
	root := t.TempDir()
	file := filepath.Join(root, "present-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write probe adapter fixture: %v", err)
	}
	if !host.nonDirectoryFile(file) || host.nonDirectoryFile(root) {
		t.Fatal("host probe adapter misclassified test-owned file/directory")
	}
	missing := filepath.Join(root, "missing-command")
	if _, err := host.lookPath(missing); err == nil {
		t.Fatal("host probe adapter resolved a missing absolute executable")
	}
	ctx := context.Background()
	if err := host.run(ctx, missing); err == nil {
		t.Fatal("host probe adapter started a missing executable")
	}
	if _, err := host.combinedOutput(ctx, missing); err == nil {
		t.Fatal("host probe adapter collected output from a missing executable")
	}
	if _, err := host.output(ctx, missing); err == nil {
		t.Fatal("host probe adapter collected stdout from a missing executable")
	}
}

type scriptedProbeSystem struct {
	stubProbeSystem
	osName          string
	home            string
	homeErr         error
	bwrapPath       string
	bwrapFound      bool
	bwrapRunErr     error
	bwrapHelp       []byte
	bwrapHelpErr    error
	kernel          []byte
	kernelErr       error
	seatbeltPresent bool
}

func (s scriptedProbeSystem) goos() string { return s.osName }

func (s scriptedProbeSystem) userHomeDir() (string, error) { return s.home, s.homeErr }

func (s scriptedProbeSystem) lookPath(name string) (string, error) {
	if name == "bwrap" && s.bwrapFound {
		return s.bwrapPath, nil
	}
	return "", errors.New("not found")
}

func (s scriptedProbeSystem) nonDirectoryFile(path string) bool {
	return path == "/usr/bin/sandbox-exec" && s.seatbeltPresent
}

func (s scriptedProbeSystem) run(_ context.Context, _ string, _ ...string) error {
	return s.bwrapRunErr
}

func (s scriptedProbeSystem) combinedOutput(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return s.bwrapHelp, s.bwrapHelpErr
}

func (s scriptedProbeSystem) output(_ context.Context, _ string, _ ...string) ([]byte, error) {
	return s.kernel, s.kernelErr
}

type fuzzResolveFixture struct {
	root       string
	workspace  string
	cwd        string
	home       string
	denyAdd    string
	extraRead  string
	extraWrite string
}

// newFuzzResolveFixture gives Resolve a structurally valid main checkout and a
// fake home beneath one temp root. cwd is derived from fuzz bytes but never uses
// them as a host path, because ClassifyWorkspace walks parent directories.
func newFuzzResolveFixture(t testing.TB, cwdHint string) fuzzResolveFixture {
	t.Helper()
	root := identifier.ResolveClean(t.TempDir())
	fixture := fuzzResolveFixture{
		root:       root,
		workspace:  filepath.Join(root, "workspace"),
		home:       filepath.Join(root, "home"),
		denyAdd:    filepath.Join(root, "extra", "secret"),
		extraRead:  filepath.Join(root, "extra", "read"),
		extraWrite: filepath.Join(root, "extra", "write"),
	}
	for _, dir := range []string{
		filepath.Join(fixture.workspace, ".git"),
		fixture.home,
		filepath.Dir(fixture.denyAdd),
		fixture.extraRead,
		fixture.extraWrite,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir resolver fixture %q: %v", dir, err)
		}
	}
	if len(cwdHint)%2 == 0 {
		fixture.cwd = fixture.workspace
		return fixture
	}
	digest := sha256.Sum256([]byte(cwdHint))
	fixture.cwd = filepath.Join(fixture.workspace, "fuzz", hex.EncodeToString(digest[:8]))
	return fixture
}

func (fixture fuzzResolveFixture) homeFor(homeHint string) string {
	if filepath.IsAbs(homeHint) {
		return fixture.home
	}
	return homeHint
}

// FuzzResolve drives the resolver with arbitrary policy/host/cwd hints against a
// structural temp-root checkout. The fuzzer never hands a raw path to
// ClassifyWorkspace, so seed replay cannot inspect the developer's filesystem.
// It enforces its three total-correctness invariants, no matter how adversarial
// the input:
//
//  1. It never panics.
//  2. Every error it returns is a typed *RefusalError (the fail-closed floor is
//     never a bare/undifferentiated error).
//  3. A successfully-resolved policy NEVER lists a masked (denylisted/pseudo-fs)
//     path as a readable or writable root — the containment floor can't be
//     resolved away. And any enforced (non-off) policy always masks the pseudo-fs
//     set (at minimum /proc), so evener's own /proc/<pid>/environ stays unreadable.
func FuzzResolve(f *testing.F) {
	// Seeds spanning the floor matrix: each host tier × representative modes. The
	// trailing string is a fuzzed DenylistRemove entry; cwd is a safe path hint.
	f.Add(0, true, "linux", "/fixture-home/u", true, true, "", "/work", "")                  // off, bwrap
	f.Add(1, true, "linux", "/fixture-home/u", true, false, "", "/work", ".aws")             // read-only, bwrap; remove a credential
	f.Add(2, false, "linux", "/fixture-home/u", true, true, "", "/work", "/proc")            // workspace-write net=off; try to remove /proc
	f.Add(3, true, "linux", "/fixture-home/u", false, false, "", "/work", "")                // restricted, non-bwrap linux
	f.Add(3, false, "linux", "/fixture-home/u", false, false, "", "/work", "")               // restricted net=off, non-bwrap linux
	f.Add(2, true, "windows", "C:/u", false, false, "", "C:/work", "")                       // workspace-write, windows
	f.Add(1, true, "darwin", "/Users/u", false, false, "/usr/bin/sandbox-exec", "/work", "") // read-only, seatbelt
	f.Add(3, true, "darwin", "/Users/u", false, false, "", "/work", "")                      // restricted, darwin bare
	f.Add(2, true, "linux", "relative/home", true, true, "", "/work", "")                    // bwrap, NON-absolute home → must refuse
	f.Add(2, true, "", "", false, false, "", "", "")                                         // degenerate: empty everything

	f.Fuzz(func(t *testing.T,
		modeSel int, network bool, osName, homeHint string,
		bwrapCapable, overlay bool, sandboxExec, cwdHint, denyRemove string,
	) {
		fixture := newFuzzResolveFixture(t, cwdHint)
		mode := Mode(((modeSel % len(AllModes())) + len(AllModes())) % len(AllModes()))
		policy := SandboxPolicy{
			Mode:               mode,
			Network:            &network,
			DenylistAdd:        []string{fixture.denyAdd, "~/.custom"},
			DenylistRemove:     []string{denyRemove, "/proc"}, // /proc removal must be ignored (floor)
			ExtraWritableRoots: []string{"/proc", fixture.extraWrite},
			ExtraReadRoots:     []string{"/sys/kernel", fixture.extraRead},
		}
		host := HostFacts{
			OS: osName, Home: fixture.homeFor(homeHint), BwrapCapable: bwrapCapable,
			OverlaySupported: overlay, SandboxExecPath: sandboxExec,
		}

		rp, err := Resolve(policy, host, fixture.cwd)
		if err != nil {
			var ref *RefusalError
			if !errors.As(err, &ref) {
				t.Fatalf("Resolve returned a non-RefusalError: %T %v", err, err)
			}
			return
		}
		if rp.Enforced() && !identifier.PathUnder(rp.Git.WorktreeRoot, fixture.root) {
			t.Fatalf("resolved worktree %q escapes fuzz fixture %q", rp.Git.WorktreeRoot, fixture.root)
		}

		// Invariant 3a: no granted root is at/under a masked path.
		roots := slices.Concat(rp.FileTool.ReadRoots, rp.FileTool.WriteRoots, rp.Spawned.ReadRoots, rp.Spawned.WriteRoots)
		for _, r := range roots {
			if rp.Masks(r) {
				t.Fatalf("resolved policy grants root %q at/under masked path %q (mode=%v)", r, rp.MaskedPaths, mode)
			}
		}

		// Invariant 3b: an enforced policy always masks the pseudo-fs floor.
		if rp.Enforced() && !slices.Contains(rp.MaskedPaths, "/proc") {
			t.Fatalf("enforced policy (mode=%v) does not mask /proc: %v", mode, rp.MaskedPaths)
		}
		// off never carries containment.
		if !rp.Enforced() && len(rp.MaskedPaths) != 0 {
			t.Fatalf("off policy carries masked paths: %v", rp.MaskedPaths)
		}
	})
}
