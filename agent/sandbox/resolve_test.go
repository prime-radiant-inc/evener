package sandbox

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

const testHome = "/fixture-home/tester"

// netStr renders a tri-state network value for test diagnostics.
//
//go:fix inline
func netStr(n *bool) string {
	if n == nil {
		return "default(on)"
	}
	return strconv.FormatBool(*n)
}

func bwrapHost() HostFacts {
	return HostFacts{OS: "linux", Home: testHome, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
}
func bwrapHostNoOverlay() HostFacts {
	return HostFacts{OS: "linux", Home: testHome, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: false}
}
func bareLinuxHost() HostFacts { return HostFacts{OS: "linux", Home: testHome} }
func windowsHost() HostFacts   { return HostFacts{OS: "windows", Home: `C:\Users\tester`} }
func darwinSeatbeltHost() HostFacts {
	return HostFacts{OS: "darwin", Home: "/Users/tester", SandboxExecPath: "/usr/bin/sandbox-exec"}
}
func darwinBareHost() HostFacts { return HostFacts{OS: "darwin", Home: "/Users/tester"} }

// writableMainRepo returns a repository of the test's own.
func writableMainRepo(t *testing.T) string {
	t.Helper()
	root := clean(t.TempDir())
	newRepository(t, root)
	return root
}

// sharedRepo is one empty repository for every test that only resolves against
// a main checkout: starting git for each of them is most of what this package
// costs. Its tree is read-only, so a test that needs to change a repository
// fails here and must ask writableMainRepo for its own.
var sharedRepo struct {
	once sync.Once
	base string
	root string
}

// mainRepo returns sharedRepo, making it on first use.
func mainRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	sharedRepo.once.Do(func() {
		base, err := os.MkdirTemp("", "sandbox-shared-repo-")
		if err != nil {
			t.Fatal(err)
		}
		sharedRepo.base = base
		root := filepath.Join(clean(base), "repo")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, root, "init", "-q")
		if err := setTreeWritable(base, false); err != nil {
			t.Fatal(err)
		}
		sharedRepo.root = root
	})
	if sharedRepo.root == "" {
		t.Fatal("the shared repository could not be made")
	}
	return sharedRepo.root
}

// setTreeWritable grants or removes the owner's write permission on everything
// below root.
func setTreeWritable(root string, writable bool) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() &^ 0o222
		if writable {
			mode |= 0o200
		}
		return os.Chmod(path, mode)
	})
}

// PrepareSandboxTestMain sets the package state TestMain owns before m.Run.
func PrepareSandboxTestMain() {
	// No test looks for scratch in the machine's real user cache dir.
	olderScratchUserCacheDir = func() (string, error) { return "", os.ErrNotExist }
}

// CleanupSandboxTestMain removes the shared repository after m.Run.
func CleanupSandboxTestMain() error {
	if sharedRepo.base == "" {
		return nil
	}
	err := setTreeWritable(sharedRepo.base, true)
	return errors.Join(err, os.RemoveAll(sharedRepo.base))
}

// gitLayouts holds the trees git wrote for the layouts tests start from, by name.
// Git makes each one once and the tests get copies, since running it for every
// test would be a large part of what this package costs.
var gitLayouts sync.Map

// gitLayout returns the named layout, calling write for it when no test has yet.
func gitLayout(name string, write func() fstest.MapFS) fstest.MapFS {
	if made, ok := gitLayouts.Load(name); ok {
		return made.(fstest.MapFS)
	}
	made, _ := gitLayouts.LoadOrStore(name, write())
	return made.(fstest.MapFS)
}

// readTree returns the files and folders below root that keep accepts, without
// git's sample hooks.
func readTree(t *testing.T, root string, keep func(name string) bool) fstest.MapFS {
	t.Helper()
	tree, files := os.DirFS(root), fstest.MapFS{}
	if err := fs.WalkDir(tree, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || strings.HasSuffix(name, ".sample") || !keep(name) {
			return err
		}
		file := &fstest.MapFile{Mode: d.Type() | 0o755}
		if !d.IsDir() {
			file.Mode = 0o644
			file.Data, err = fs.ReadFile(tree, name)
		}
		files[name] = file
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// withoutLogs keeps all of a git dir but its logs, which git makes when it needs
// them.
func withoutLogs(name string) bool { return name != "logs" && !strings.HasPrefix(name, "logs/") }

// newRepository makes dir a repository with one empty commit.
func newRepository(t *testing.T, dir string) {
	t.Helper()
	newGitDir(t, filepath.Join(dir, ".git"))
}

// newGitDir makes the git dir of such a repository at gitDir.
func newGitDir(t *testing.T, gitDir string) {
	t.Helper()
	requireGit(t)
	files := gitLayout("repository", func() fstest.MapFS {
		made := t.TempDir()
		gittest.Run(t, made, "init", "-q")
		gittest.Run(t, made, "commit", "-q", "--allow-empty", "-m", "init")
		return readTree(t, filepath.Join(made, ".git"), withoutLogs)
	})
	if err := os.CopyFS(gitDir, files); err != nil {
		t.Fatal(err)
	}
}

// newWorktree adds a linked worktree at lane to the repository newRepository made
// at main, on a new branch of the same name, as git worktree add does. A repository
// with other commits or tracked files needs git itself.
func newWorktree(t *testing.T, main, lane string) {
	t.Helper()
	const template = "template-worktree"
	added := gitLayout("worktree", func() fstest.MapFS {
		made := filepath.Join(t.TempDir(), "made")
		newRepository(t, made)
		gittest.Run(t, made, "worktree", "add", "-q", filepath.Join(filepath.Dir(made), template))
		return readTree(t, filepath.Join(made, ".git"), func(name string) bool { return strings.Contains(name, template) })
	})
	if err := os.MkdirAll(lane, 0o755); err != nil {
		t.Fatal(err)
	}
	gitDir, lane := clean(filepath.Join(main, ".git")), clean(lane)
	name := filepath.Base(lane)
	files := fstest.MapFS{}
	for path, file := range added {
		files[strings.ReplaceAll(path, template, name)] = file
	}
	entry := "worktrees/" + name
	files[entry+"/HEAD"] = &fstest.MapFile{Mode: 0o644, Data: []byte("ref: refs/heads/" + name + "\n")}
	files[entry+"/gitdir"] = &fstest.MapFile{Mode: 0o644, Data: []byte(filepath.Join(lane, ".git") + "\n")}
	if err := errors.Join(
		os.CopyFS(gitDir, files),
		os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+filepath.Join(gitDir, entry)+"\n"), 0o644),
	); err != nil {
		t.Fatal(err)
	}
}

func linkedWorktreeRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	main := clean(t.TempDir())
	newRepository(t, main)
	wt := filepath.Join(filepath.Dir(main), "wt")
	newWorktree(t, main, wt)
	return clean(wt)
}

func mustResolve(t *testing.T, pol SandboxPolicy, host HostFacts, cwd string) ResolvedPolicy {
	t.Helper()
	rp, err := Resolve(pol, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(%v, net=%v) unexpectedly refused: %v", pol.Mode, netStr(pol.Network), err)
	}
	return rp
}

// TestWorkspaceWriteStopsAtGitCeiling covers #3724 at the resolver: a
// workspace-write policy for a WorkDir nested inside a repository grants only
// that WorkDir when the host facts carry its parent as a git ceiling.
func TestWorkspaceWriteStopsAtGitCeiling(t *testing.T) {
	root := clean(t.TempDir())
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "nested", "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	host := bwrapHost()
	host.GitCeilingDirs = []string{root}
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, host, work)
	if rp.Git.WorktreeRoot != work {
		t.Fatalf("worktree root = %q, want the ceiling-scoped %q", rp.Git.WorktreeRoot, work)
	}
	if want := []string{work}; !slices.Equal(rp.FileTool.WriteRoots, want) {
		t.Fatalf("file-tool write roots = %v, want %v", rp.FileTool.WriteRoots, want)
	}

	// Without the ceiling the enclosing checkout is the workspace.
	rp = mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, bwrapHost(), work)
	if rp.Git.WorktreeRoot != root {
		t.Fatalf("worktree root without the ceiling = %q, want %q", rp.Git.WorktreeRoot, root)
	}
}

func mustRefuse(t *testing.T, pol SandboxPolicy, host HostFacts, cwd, wantBackend string) *RefusalError {
	t.Helper()
	_, err := Resolve(pol, host, cwd)
	if err == nil {
		t.Fatalf("Resolve(%v, net=%v) should have refused on host %s", pol.Mode, netStr(pol.Network), host.OS)
	}
	var ref *RefusalError
	if !errors.As(err, &ref) {
		t.Fatalf("Resolve refusal is not a *RefusalError: %T %v", err, err)
	}
	if wantBackend != "" && ref.RequiredBackend != wantBackend {
		t.Errorf("refusal RequiredBackend = %q, want %q (reason: %s)", ref.RequiredBackend, wantBackend, ref.Reason)
	}
	if ref.Error() == "" {
		t.Error("refusal error message is empty")
	}
	return ref
}

// TestResolveNamed verifies off spellings, unknown-mode rejection, and stored
// mode resolution through the same resolver as typed policies.
func TestResolveNamed(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	t.Run("off needs no host", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"off", " off ", "OFF", ""} {
			if rp, err := ResolveNamed(name, nil, HostFacts{}, dir, nil); err != nil || rp != nil {
				t.Errorf("ResolveNamed(%q) = (%v, %v), want (nil, nil)", name, rp, err)
			}
		}
	})
	t.Run("unknown mode rejected", func(t *testing.T) {
		t.Parallel()
		if rp, err := ResolveNamed("not-a-mode", nil, bwrapHost(), dir, nil); err == nil {
			t.Fatalf("ResolveNamed accepted an unknown mode: %+v", rp)
		}
	})
	t.Run("persisted modes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			mode    Mode
			host    HostFacts
			backend Backend
		}{
			{"restricted", ModeRestricted, darwinSeatbeltHost(), BackendSeatbelt},
			{"read-only", ModeReadOnly, bwrapHost(), BackendBwrap},
			{"workspace-write", ModeWorkspaceWrite, bwrapHost(), BackendBwrap},
		} {
			rp, err := ResolveNamed(tc.name, new(false), tc.host, dir, nil)
			if err != nil || rp == nil {
				t.Fatalf("ResolveNamed(%q) = (%v, %v)", tc.name, rp, err)
			}
			if rp.Mode != tc.mode || rp.Backend != tc.backend || rp.Network {
				t.Errorf("ResolveNamed(%q) = mode %v backend %v network %v, want %v %v false", tc.name, rp.Mode, rp.Backend, rp.Network, tc.mode, tc.backend)
			}
		}
	})
}

// TestResolveRefusesARelativeHome: a home that is not absolute cannot anchor the
// credential denylist, so every sandboxed mode refuses it.
func TestResolveRefusesARelativeHome(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	host := HostFacts{OS: "linux", Home: "relative/home", BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		mustRefuse(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, dir, "")
	}
	if _, err := ResolveNamed("read-only", nil, host, dir, nil); err == nil {
		t.Error("ResolveNamed resolved a sandboxed mode against a relative home")
	}
}

// TestResolveRefusesAnUnresolvableWorkingDirectory: when the session's cwd cannot
// be made absolute the resolver refuses rather than keep a relative root. Only
// an unreadable process working directory fails filepath.Abs, which a test
// cannot arrange portably, so this swaps resolveAbs.
func TestResolveRefusesAnUnresolvableWorkingDirectory(t *testing.T) {
	prev := resolveAbs
	resolveAbs = func(string) (string, error) { return "", errors.New("no working directory") }
	t.Cleanup(func() { resolveAbs = prev })
	mustRefuse(t, SandboxPolicy{Mode: ModeReadOnly}, bwrapHost(), "relative", "")
}

// TestResolveOffIsUnconstrained: off resolves on ANY host (even windows) with no
// backend and no containment — it is the "today's behavior" escape hatch.
func TestResolveOffIsUnconstrained(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	for _, host := range []HostFacts{bwrapHost(), bareLinuxHost(), windowsHost(), darwinBareHost()} {
		rp := mustResolve(t, SandboxPolicy{Mode: ModeOff}, host, dir)
		if rp.Mode != ModeOff || rp.Backend != BackendNone {
			t.Errorf("off on %s: Mode=%v Backend=%v, want off/none", host.OS, rp.Mode, rp.Backend)
		}
		if !rp.Network {
			t.Errorf("off on %s: Network=false, want true (off never denies egress)", host.OS)
		}
		if len(rp.MaskedPaths) != 0 || rp.CacheStrategy != CacheNone {
			t.Errorf("off on %s carries containment it should not: masked=%v cache=%v", host.OS, rp.MaskedPaths, rp.CacheStrategy)
		}
	}
}

// TestResolveBwrapServesAllModes: the bwrap tier runs every mode with net on and
// off. Cache strategy follows the mode (+ overlay availability); restricted is
// always session-private.
func TestResolveBwrapServesAllModes(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)
	for _, net := range []bool{true, false} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(net)}, bwrapHost(), main)
			if rp.Backend != BackendBwrap {
				t.Errorf("mode=%v net=%v: Backend=%v, want bwrap", mode, net, rp.Backend)
			}
			if rp.Network != net {
				t.Errorf("mode=%v: Network=%v, want %v", mode, rp.Network, net)
			}
			assertMaskedContainsDefaults(t, rp, bwrapHost().Home)
			assertNoRootIsMasked(t, rp)
		}
	}

	// Cache strategy: workspace-write overlays when the host supports it, else
	// session-private; restricted is always session-private; read-only none.
	if got := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), main).CacheStrategy; got != CacheOverlay {
		t.Errorf("workspace-write cache = %v, want overlay when host supports it", got)
	}
	if got := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHostNoOverlay(), main).CacheStrategy; got != CacheSessionPrivate {
		t.Errorf("workspace-write cache (no overlay host) = %v, want session-private", got)
	}
	if got := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, bwrapHost(), main).CacheStrategy; got != CacheSessionPrivate {
		t.Errorf("restricted cache = %v, want session-private always", got)
	}
	if got := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, bwrapHost(), main).CacheStrategy; got != CacheNone {
		t.Errorf("read-only cache = %v, want none", got)
	}
}

// TestResolveReadWriteScopesPerMode pins the per-mode, per-layer grants that M2
// (file tools) and M3 (kernel) each satisfy.
func TestResolveReadWriteScopesPerMode(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)

	ro := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, bwrapHost(), main)
	if ro.FileTool.Read != ReadAnywhere || len(ro.FileTool.WriteRoots) != 0 {
		t.Errorf("read-only file tool: read=%v writeRoots=%v, want anywhere/none", ro.FileTool.Read, ro.FileTool.WriteRoots)
	}
	dirs := SessionDirs{Scratch: "/session-scratch", Tmp: "/session-tmp"}
	if env := ApplyEnvFloor(nil, ro, dirs, main); !slices.Contains(env, "TMPDIR="+dirs.Tmp) {
		t.Errorf("a read-only spawn must get the session's temp directory as TMPDIR, got %v", env)
	}

	ww := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), main)
	if ww.FileTool.Read != ReadAnywhere {
		t.Errorf("workspace-write file read = %v, want anywhere", ww.FileTool.Read)
	}
	if !slices.Contains(ww.FileTool.WriteRoots, main) {
		t.Errorf("workspace-write file writeRoots %v must include worktree %q", ww.FileTool.WriteRoots, main)
	}

	rs := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, bwrapHost(), main)
	if rs.FileTool.Read != ReadWorktreeOnly {
		t.Errorf("restricted file read = %v, want worktree-only", rs.FileTool.Read)
	}
	if !slices.Contains(rs.FileTool.ReadRoots, main) {
		t.Errorf("restricted file readRoots %v must include worktree", rs.FileTool.ReadRoots)
	}
	// Spawned procs read system roots that file tools do not.
	if rs.Spawned.Read != ReadWorktreeOnly {
		t.Errorf("restricted spawned read = %v, want roots-only", rs.Spawned.Read)
	}
	if !slices.Contains(rs.Spawned.ReadRoots, "/usr") {
		t.Errorf("restricted spawned readRoots %v must include system read roots like /usr", rs.Spawned.ReadRoots)
	}
	if slices.Contains(rs.FileTool.ReadRoots, "/usr") {
		t.Error("restricted FILE-TOOL reads must NOT include system roots (only the kernel layer does)")
	}
}

// TestResolveRestrictedLinkedReadLayerSplit locks the finding-#3 fix: in a linked
// worktree, the common .git read grant is a SPAWNED need (git must read common
// config) and must live in the spawned layer ONLY — the file tools stay
// worktree-only, or the model could browse the whole main repo's .git via a file
// tool.
func TestResolveRestrictedLinkedReadLayerSplit(t *testing.T) {
	t.Parallel()
	linked := linkedWorktreeRepo(t)
	rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, bwrapHost(), linked)

	layout := rp.Git
	if len(layout.ReadGrantPaths) == 0 {
		t.Fatal("expected a linked worktree to carry a common-.git read grant")
	}
	for _, grant := range layout.ReadGrantPaths {
		if slices.Contains(rp.FileTool.ReadRoots, grant) {
			t.Errorf("common-.git read grant %q leaked into FileTool.ReadRoots %v (file tools must stay worktree-only)", grant, rp.FileTool.ReadRoots)
		}
		if !slices.Contains(rp.Spawned.ReadRoots, grant) {
			t.Errorf("common-.git read grant %q missing from Spawned.ReadRoots %v", grant, rp.Spawned.ReadRoots)
		}
	}
}

// TestResolveNonBwrapLinuxRefusesAllModes: bwrap is the only Linux backend, so a
// Linux host that is not bwrap-capable can enforce no sandboxed mode — every mode,
// with net on or off and in any git layout, refuses with no backend that would
// satisfy it (RequiredBackend ""). Such hosts get only --sandbox off.
func TestResolveNonBwrapLinuxRefusesAllModes(t *testing.T) {
	t.Parallel()
	linked := linkedWorktreeRepo(t)
	main := mainRepo(t)
	plain := clean(t.TempDir())

	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		for _, net := range []bool{true, false} {
			mustRefuse(t, SandboxPolicy{Mode: mode, Network: new(net)}, bareLinuxHost(), linked, "")
			mustRefuse(t, SandboxPolicy{Mode: mode, Network: new(net)}, bareLinuxHost(), main, "")
		}
		mustRefuse(t, SandboxPolicy{Mode: mode, Network: new(true)}, bareLinuxHost(), plain, "")
	}
}

// TestResolveRefusesSandboxedModesOnAnOSWithoutBackend: an OS with neither
// bwrap nor Seatbelt cannot enforce any sandboxed mode.
func TestResolveRefusesSandboxedModesOnAnOSWithoutBackend(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	for _, osName := range []string{"windows", "freebsd"} {
		host := HostFacts{OS: osName, Home: testHome}
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			mustRefuse(t, SandboxPolicy{Mode: mode, Network: new(true)}, host, dir, "")
		}
	}
}

// TestResolveDarwinSeatbeltServesAllModes: darwin+sandbox-exec is full-contract
// (Seatbelt is deny-capable), cache always session-private (no overlay on macOS).
func TestResolveDarwinSeatbeltServesAllModes(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)
	for _, net := range []bool{true, false} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(net)}, darwinSeatbeltHost(), main)
			if rp.Backend != BackendSeatbelt {
				t.Errorf("darwin mode=%v net=%v: Backend=%v, want seatbelt", mode, net, rp.Backend)
			}
			if mode == ModeWorkspaceWrite && rp.CacheStrategy != CacheSessionPrivate {
				t.Errorf("darwin workspace-write cache = %v, want session-private (no overlay on macOS)", rp.CacheStrategy)
			}
		}
	}
	// darwin without sandbox-exec refuses sandboxed modes naming sandbox-exec.
	mustRefuse(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, darwinBareHost(), main, "sandbox-exec")
}

// TestResolveAbsolutizesRelativeCwd is part of the finding-#4 fix: a relative cwd
// must be absolutized so the resolved grant roots are absolute. ResolvedPolicy
// documents absolute roots, and the enforcement layers compare absolute paths — a
// relative root would silently never match.
func TestResolveAbsolutizesRelativeCwd(t *testing.T) {
	t.Parallel()
	abs := clean(t.TempDir())
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	rel, err := filepath.Rel(wd, abs)
	if err != nil {
		t.Skipf("cannot compute a relative path to the temp dir: %v", err)
	}
	if filepath.IsAbs(rel) {
		t.Skipf("relative path %q is unexpectedly absolute", rel)
	}
	rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, bwrapHost(), rel)
	if !filepath.IsAbs(rp.Git.WorktreeRoot) {
		t.Errorf("relative cwd produced a relative worktree root %q", rp.Git.WorktreeRoot)
	}
	for _, r := range slices.Concat(rp.FileTool.ReadRoots, rp.FileTool.WriteRoots, rp.Spawned.ReadRoots, rp.Spawned.WriteRoots) {
		if !filepath.IsAbs(r) {
			t.Errorf("relative cwd produced a relative grant root %q", r)
		}
	}
}

// TestResolveRefusesRelativeExtraRoots is part of the finding-#4 fix: extra roots
// are folded verbatim into the grants, so a relative entry would emit a relative
// grant root. Resolve refuses fail-closed rather than resolve a leaky policy.
func TestResolveRefusesRelativeExtraRoots(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)
	mustRefuse(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true), ExtraReadRoots: []string{"rel/read/root"}}, bwrapHost(), main, "")
	mustRefuse(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{"rel/write/root"}}, bwrapHost(), main, "")
	// An absolute extra root still resolves — the refusal is specific to relative entries.
	mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true), ExtraReadRoots: []string{"/opt/extra"}}, bwrapHost(), main)
}

// TestResolveSkipsWhitespaceOnlyExtraRoots pins the whitespace-only extra-root
// fix: a "   " entry passes the absolute-path check (it trims to empty and is
// skipped there) but must NOT flow into the resolved grants as a relative root —
// filepath.Clean does not trim whitespace, so an un-skipped "   " would become a
// relative grant root the enforcement layers never match. It is treated as
// empty/skipped, not emitted, and never triggers a refusal.
func TestResolveSkipsWhitespaceOnlyExtraRoots(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)
	rp := mustResolve(t, SandboxPolicy{
		Mode: ModeRestricted, Network: new(true),
		ExtraReadRoots:     []string{"   "},
		ExtraWritableRoots: []string{"\t"},
	}, bwrapHost(), main)
	for _, r := range slices.Concat(rp.FileTool.ReadRoots, rp.FileTool.WriteRoots, rp.Spawned.ReadRoots, rp.Spawned.WriteRoots) {
		if strings.TrimSpace(r) == "" {
			t.Errorf("whitespace-only extra root leaked into grants as %q", r)
		}
		if !filepath.IsAbs(r) {
			t.Errorf("whitespace-only extra root produced a non-absolute grant root %q", r)
		}
	}
}

// TestResolveDoesNotRereadPaths proves one resolution reads a directory's
// identity, and resolves a path through symlinks, a bounded number of times
// however many masks and content roots it judges. The same ancestors were once
// compared or resolved with every mask and every content root, rereading each
// of them per pair, and those reads were the larger part of what resolving a
// policy costs, which is what the test suite's CPU budget measures.
func TestResolveDoesNotRereadPaths(t *testing.T) {
	home := canonicalTempDir(t)
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	skills := filepath.Join(home, ".config", "evener", "skills")
	// A granted read root outside every mask, and a directory the user
	// denylists: both name paths the rest of this fixture does not.
	notes := filepath.Join(home, "notes")
	private := filepath.Join(home, ".private")
	for _, dir := range []string{filepath.Join(cache, "mkt", "plugin", "abc"), filepath.Join(skills, "mine"), notes, private} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	originalStat, originalLstat := identityStat, prefixLstat
	var mu sync.Mutex
	identities, links := map[string]int{}, map[string]int{}
	countReads := func(tally map[string]int, read func(string) (fs.FileInfo, error)) func(string) (fs.FileInfo, error) {
		return func(p string) (fs.FileInfo, error) {
			mu.Lock()
			tally[p]++
			mu.Unlock()
			return read(p)
		}
	}
	identityStat = countReads(identities, originalStat)
	prefixLstat = countReads(links, originalLstat)
	t.Cleanup(func() { identityStat, prefixLstat = originalStat, originalLstat })

	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache, skills}
	facts.EvenerManagedContentRoots = []string{cache}
	policy := SandboxPolicy{
		Mode: ModeRestricted, Network: new(true),
		ExtraReadRoots: []string{notes}, DenylistAdd: []string{".private"},
	}
	rp, err := Resolve(policy, facts, materializeWorkspace(t, MainCheckout))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rp.FileTool.ReadRoots, notes) || !rp.Masks(filepath.Join(private, "token")) {
		t.Fatalf("the fixture must grant the extra read root and mask the denylisted directory: reads %v", rp.FileTool.ReadRoots)
	}

	mu.Lock()
	defer mu.Unlock()
	// A path's identity is read once per resolution. Its symlinks are also
	// resolved once per resolution: every judgment shares one walk. What
	// remains is the walk's own shape. It reads a path before it consults what
	// it resolved above, and a path not created yet is asked for again at its
	// parent, so the home directory is read once more for each missing direct
	// child of it that a mask, cache root or record names (12 here); every
	// other path is read once or twice.
	const mostIdentityReadsAllowed = 1
	const mostLinkReadsAllowed = 12
	for _, kind := range []struct {
		name  string
		tally map[string]int
		most  int
	}{{"the identity of", identities, mostIdentityReadsAllowed}, {"the symlinks above", links, mostLinkReadsAllowed}} {
		for _, p := range slices.Sorted(maps.Keys(kind.tally)) {
			if kind.tally[p] > kind.most {
				t.Errorf("resolution read %s %s %d times, at most %d allowed", kind.name, p, kind.tally[p], kind.most)
			}
		}
	}
}

// TestResolveNetworkDefaultsOnWhenUnset is the finding-#5 regression: the network
// decision is documented as defaulting ON when sandboxed, but a bool zero value
// silently meant OFF, so SandboxPolicy{Mode: ModeRestricted} disabled network.
// An unset (nil) value must resolve to on; an explicit off/on is honored.
func TestResolveNetworkDefaultsOnWhenUnset(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)

	// Unset → on (the documented default when sandboxed).
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted}, bwrapHost(), main); !rp.Network {
		t.Errorf("unset network must resolve to on when sandboxed, got %v", rp.Network)
	}
	// Explicit off is still expressible.
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(false)}, bwrapHost(), main); rp.Network {
		t.Errorf("explicit network=off must resolve to off, got %v", rp.Network)
	}
	// Explicit on.
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, bwrapHost(), main); !rp.Network {
		t.Errorf("explicit network=on must resolve to on, got %v", rp.Network)
	}
}

// TestResolveRefusesUnresolvableConfigInclude is the git-config include fix's
// fail-closed arm: an include path that cannot be resolved to a concrete file
// (a glob) yet could land inside a writable root must refuse the whole session,
// not silently leave a potential writable-root include unprotected.
func TestResolveRefusesUnresolvableConfigInclude(t *testing.T) {
	t.Parallel()
	root := writableMainRepo(t)
	// A glob include path relative to .git → resolves under the worktree, cannot
	// be enumerated. Resolve must fail closed with a *RefusalError.
	appendFile(t, filepath.Join(root, ".git", "config"), "\n[include]\n\tpath = ../*.cfg\n")
	mustRefuse(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), root, "")
}

// TestResolveConfigIncludeOutsideWorktreeResolves: an include of a file OUTSIDE
// any writable root (an absolute path under /etc) is a legitimate read git
// performs and must not refuse or over-protect — only writable-root includes are
// the persistence vector.
func TestResolveConfigIncludeOutsideWorktreeResolves(t *testing.T) {
	t.Parallel()
	root := writableMainRepo(t)
	appendFile(t, filepath.Join(root, ".git", "config"), "\n[include]\n\tpath = /etc/nonexistent-gitconfig\n")
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), root)
	if slices.Contains(rp.Git.ProtectedPaths, "/etc/nonexistent-gitconfig") {
		t.Errorf("an include outside every writable root should not be added to ProtectedPaths: %v", rp.Git.ProtectedPaths)
	}
}

func assertMaskedContainsDefaults(t *testing.T, rp ResolvedPolicy, home string) {
	t.Helper()
	for _, want := range []string{"/proc", "/sys", filepath.Join(home, ".ssh"), filepath.Join(home, ".aws")} {
		if !slices.Contains(rp.MaskedPaths, want) {
			t.Errorf("MaskedPaths missing %q: %v", want, rp.MaskedPaths)
		}
	}
}

func assertNoRootIsMasked(t *testing.T, rp ResolvedPolicy) {
	t.Helper()
	roots := slices.Concat(rp.FileTool.ReadRoots, rp.FileTool.WriteRoots, rp.Spawned.ReadRoots, rp.Spawned.WriteRoots)
	for _, r := range roots {
		for _, m := range rp.MaskedPaths {
			if r == m || identifier.PathUnder(r, m) {
				t.Errorf("granted root %q is at/under masked path %q", r, m)
			}
		}
	}
}

// The overlay serves Go's cache roots where the go command will write: pkg under
// the first GOPATH entry (the default module cache and the checksum database),
// plus a GOMODCACHE or GOCACHE configured elsewhere, so a custom location is
// writable-private rather than read-only (#4188). Relative values, which the go
// command refuses, contribute nothing.
func TestCacheRootsFollowTheHostGoSettings(t *testing.T) {
	home := "/fixture-home/tester"
	sep := string(filepath.ListSeparator)
	for _, tc := range []struct {
		name string
		host HostFacts
		want []string
	}{
		// Go's default stays served too: a spawn whose environment does not carry
		// the custom GOPATH (or the GOENV that set it) falls back to it.
		{"custom GOPATH", HostFacts{Home: home, GoPath: "/custom/gopath" + sep + "/other"}, []string{"/custom/gopath/pkg", filepath.Join(home, "go", "pkg")}},
		{"default GOPATH", HostFacts{Home: home}, []string{filepath.Join(home, "go", "pkg")}},
		{"relative GOPATH", HostFacts{Home: home, GoPath: "relative/gopath"}, []string{filepath.Join(home, "go", "pkg")}},
		{"explicit caches", HostFacts{Home: home, GoModCache: "/custom/modcache", GoCache: "/custom/gocache"}, []string{"/custom/modcache", "/custom/gocache"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots := cacheRootsForSession(ModeWorkspaceWrite, tc.host, "/work/project", "/work/project", &pathReads{})
			for _, want := range tc.want {
				if !slices.Contains(roots, want) {
					t.Errorf("cache roots %v must include %q", roots, want)
				}
			}
		})
	}
	if roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: home, GoModCache: "relative"}, "/work/project", "/work/project", &pathReads{}); slices.Contains(roots, "relative") {
		t.Errorf("a relative GOMODCACHE must not become a cache root: %v", roots)
	}
}

// Go's default GOCACHE is under $XDG_CACHE_HOME when that is set, so the
// overlay serves $XDG_CACHE_HOME in place of ~/.cache.
func TestCacheRootsFollowXDGCacheHome(t *testing.T) {
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: "/fixture-home/tester", XDGCacheHome: "/xdg/cache"}, "/work/project", "/work/project", &pathReads{})
	// ~/.cache stays served too, for tools that write it whatever XDG says.
	if !slices.Contains(roots, "/xdg/cache") || !slices.Contains(roots, "/fixture-home/tester/.cache") {
		t.Errorf("cache roots %v must serve XDG_CACHE_HOME alongside ~/.cache", roots)
	}
}

// npm and cargo move their caches with $npm_config_cache and $CARGO_HOME. A host
// that sets them keeps the real cache outside every overlay root unless the probe
// resolves them the way it resolves Go's, so a cold build that writes the real
// cache fails read-only (#4225). The $HOME defaults stay served alongside, for
// tools that write them whatever the environment says, as ~/.cache stays beside
// $XDG_CACHE_HOME. A relative value, which npm and cargo resolve against their
// own cwd, contributes nothing — the go command's rule for its cache settings.
func TestCacheRootsFollowNpmAndCargoSettings(t *testing.T) {
	home := "/fixture-home/tester"
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: home, CargoHome: "/custom/cargo", NpmConfigCache: "/custom/npm"}, "/work/project", "/work/project", &pathReads{})
	for _, want := range []string{"/custom/cargo", "/custom/npm", filepath.Join(home, ".cargo"), filepath.Join(home, ".npm")} {
		if !slices.Contains(roots, want) {
			t.Errorf("cache roots %v must include %q", roots, want)
		}
	}
	// Control: unset values leave the $HOME defaults as the only npm/cargo roots.
	plain := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: home}, "/work/project", "/work/project", &pathReads{})
	for _, want := range []string{filepath.Join(home, ".cargo"), filepath.Join(home, ".npm")} {
		if !slices.Contains(plain, want) {
			t.Errorf("cache roots %v must include the $HOME default %q", plain, want)
		}
	}
	rel := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: home, CargoHome: "relative/cargo", NpmConfigCache: "relative/npm"}, "/work/project", "/work/project", &pathReads{})
	if !slices.Equal(rel, plain) {
		t.Errorf("a relative npm_config_cache or CARGO_HOME must add no cache root: %v, want %v", rel, plain)
	}
}

// npm also resolves its cache from .npmrc files. The probe reads the user and
// global ones; the project file lives in the worktree, so cacheRootsForSession
// reads it here (#4542).
func TestCacheRootsFollowTheProjectNpmrc(t *testing.T) {
	worktree := t.TempDir()
	cacheDir := overlayFixtureDir(t)
	if err := os.WriteFile(filepath.Join(worktree, ".npmrc"), []byte("cache="+cacheDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: "/fixture-home/tester"}, worktree, worktree, &pathReads{})
	if !slices.Contains(roots, cacheDir) {
		t.Errorf("cache roots %v must serve the project .npmrc cache", roots)
	}
	// An untrusted project file never makes resolution create a host directory.
	missing := cacheDir + "-missing"
	if err := os.WriteFile(filepath.Join(worktree, ".npmrc"), []byte("cache="+missing+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	roots = cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: "/fixture-home/tester"}, worktree, worktree, &pathReads{})
	if slices.Contains(roots, missing) {
		t.Errorf("a project .npmrc cache that does not exist must not be served: %v", roots)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("resolution created %q from worktree content: %v", missing, err)
	}
	// A relative project cache is workspace-relative and contributes nothing.
	if err := os.WriteFile(filepath.Join(worktree, ".npmrc"), []byte("cache=./.npm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: "/fixture-home/tester"}, worktree, worktree, &pathReads{})
	if slices.Contains(plain, "./.npm") || slices.Contains(plain, filepath.Join(worktree, ".npm")) {
		t.Errorf("a relative project npmrc cache must add no root: %v", plain)
	}
}

// The same nested-package choice through the real Resolve path, where the Git
// worktree is the repository root but the session started in the package.
func TestResolveFollowsANestedPackageNpmrc(t *testing.T) {
	repo := writableMainRepo(t)
	rootCache := filepath.Join(overlayFixtureDir(t), "root-npm")
	packageCache := filepath.Join(overlayFixtureDir(t), "package-npm")
	for _, dir := range []string{rootCache, packageCache} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, ".npmrc"), []byte("cache="+rootCache+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	packageDir := filepath.Join(repo, "packages", "foo")
	if err := os.MkdirAll(packageDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "package.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, ".npmrc"), []byte("cache="+packageCache+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, bwrapHost(), packageDir)
	if !slices.Contains(rp.CacheRoots, packageCache) {
		t.Errorf("resolved cache roots %v must serve the nested package npmrc cache", rp.CacheRoots)
	}
	if slices.Contains(rp.CacheRoots, rootCache) {
		t.Errorf("resolved cache roots %v must not serve the repository-root npmrc cache", rp.CacheRoots)
	}
}

// The probe's npmrc values are served alongside the environment value, since
// npm's precedence decides which one is in effect but every candidate cache
// directory must be writable where npm may write it.
func TestCacheRootsFollowProbedNpmrcCaches(t *testing.T) {
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{
		Home:           "/fixture-home/tester",
		NpmConfigCache: "/from/env/npm",
		NpmrcCaches:    []string{"/from/user/npm", "/from/global/npm"},
	}, "/work/project", "/work/project", &pathReads{})
	for _, want := range []string{"/from/env/npm", "/from/user/npm", "/from/global/npm"} {
		if !slices.Contains(roots, want) {
			t.Errorf("cache roots %v must include %q", roots, want)
		}
	}
}

// A cache root derived from worktree content must not escape the mask: the
// overlay would sit on a credential directory and a missing root is created on
// the host at wrapper creation (#4542 review).
func TestResolvedCacheRootsExcludeMaskedPaths(t *testing.T) {
	home := overlayFixtureDir(t)
	maskedCache := filepath.Join(home, ".ssh", "npm-cache")
	if err := os.MkdirAll(maskedCache, 0o755); err != nil {
		t.Fatal(err)
	}
	worktree := writableMainRepo(t)
	if err := os.WriteFile(filepath.Join(worktree, ".npmrc"), []byte("cache="+maskedCache+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	host := bwrapHost()
	host.Home = home
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite}, host, worktree)
	for _, root := range rp.CacheRoots {
		if identifier.PathUnder(root, filepath.Join(home, ".ssh")) {
			t.Errorf("resolved cache root %q is under the masked .ssh directory", root)
		}
	}
}

// An overlay over a directory that holds the worktree would hide the real
// worktree behind a discarded upper layer, so edits would vanish at session end.
// A cache root at, above or inside the worktree (or at or above home, or a
// temp root) is dropped.
func TestCacheRootsNeverCoverTheWorktree(t *testing.T) {
	const worktree = "/fixture-home/tester/src/project"
	for _, host := range []HostFacts{
		{Home: "/fixture-home/tester", GoModCache: "/fixture-home/tester/src"},
		{Home: "/fixture-home/tester", GoCache: worktree},
		{Home: "/fixture-home/tester", GoPath: "/fixture-home/tester/src/project/..", GoModCache: "/fixture-home/tester"},
		{Home: "/fixture-home/tester", XDGCacheHome: "/fixture-home/tester/src"},
		{Home: "/fixture-home/tester", CargoHome: "/fixture-home/tester/src"},
		{Home: "/fixture-home/tester", NpmConfigCache: worktree + "/.npm"},
		// A cache inside the worktree is workspace the session writes for good;
		// an overlay there would discard those writes too.
		{Home: "/fixture-home/tester", GoModCache: worktree + "/.cache/mod"},
		{Home: "/fixture-home/tester", GoPath: worktree + "/gopath"},
	} {
		for _, r := range cacheRootsForSession(ModeWorkspaceWrite, host, worktree, worktree, &pathReads{}) {
			if identifier.PathUnder(worktree, r) || identifier.PathUnder(r, worktree) || r == host.Home {
				t.Errorf("cache root %q covers the worktree %q or home (host %+v)", r, worktree, host)
			}
		}
	}
}

// --- session infrastructure (hook + MCP-server) roots ----------------------

// --- spawned-only read grants -----------------------------------------------

// readGrantSource is one grant source's fixtures: the hosts and policies with
// and without the grant, the roots the grant adds, the spawned read surface the
// non-granting modes keep, and the shared-tree and denylist cases.
type readGrantSource struct {
	bareHost            HostFacts
	grantHost           HostFacts
	barePolicy          func(Mode) SandboxPolicy
	grantPolicy         func(Mode) SandboxPolicy
	roots               []string
	unrestrictedSpawned []string
	sharedTreeHost      HostFacts
	sharedTreePolicy    SandboxPolicy
	sharedTreeRefused   []string
	sharedTreeGranted   []string
	denied              []readGrantDeniedCase
}

// readGrantDeniedCase is one denylist-precedence fixture: a grant configured to
// name paths the denylist (or default credential mask) covers.
type readGrantDeniedCase struct {
	host   HostFacts
	policy func(Mode) SandboxPolicy
	modes  []Mode
	denied []string
}

// TestSpawnedOnlyReadGrants pins the resolver half of the 2026-08-06 and
// 2026-08-07 rulings for the developer-tool and global-git-config grants: each
// row resolves its policy without and with the grant and checks the read-only
// surface, restricted-mode read roots, shared-tree refusal and denylist
// precedence.
func TestSpawnedOnlyReadGrants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		layouts []func(*testing.T) string
		setup   func(t *testing.T, cwd string) readGrantSource
	}{
		{
			// The resolver half of the 2026-08-06 ruling: a restricted session's SPAWNED
			// processes may read the developer toolchain (macOS ships git as an xcrun shim
			// that execs the real binary out of it), while the model's file tools stay
			// confined to the worktree.
			//
			// This row pins the READ-ONLY half of the ruling: adding developer roots must
			// leave both layers' write roots byte-identical.
			//
			// The other modes' spawned layer already reads anywhere-minus-the-denylist, so
			// this grant must add nothing there (a stray root list would turn ReadAnywhere
			// into a roots-only surface for a backend that consults ReadRoots). The list is
			// not empty by mode alone: the session's InfraReadRoots (#6208) ride in
			// Spawned.ReadRoots in these modes too, but this policy configures none, so it
			// must still resolve empty.
			//
			// This row proves the grant reuses the RootGuard: a developer directory that
			// names the home directory, an ancestor of it, the worktree, a temp root, or a
			// one-component path is refused outright. Such a value would hand a spawned
			// process a whole multi-tenant tree, and the denylist could not catch it —
			// filterMasked drops roots at or BENEATH a masked path, and these sit ABOVE
			// them.
			//
			// The value is host-derived but not host-fixed: `xcode-select -p` honours
			// $DEVELOPER_DIR, so it is treated as untrusted input like any other configured
			// root.
			//
			// Resolve's filterMasked must drop a developer root that is at or beneath a
			// user-added secret directory.
			name:    "developer tools grant stays on the spawned layer",
			layouts: []func(*testing.T) string{mainRepo},
			setup: func(t *testing.T, cwd string) readGrantSource {
				xcode, clt := developerToolDirs(t)
				home := filepath.Dir(cwd) // make the worktree sit under the resolved home
				sharedHost := darwinHostWithDeveloperTools(
					"/",
					"/Applications",
					home,
					filepath.Dir(home),
					cwd,
					os.TempDir(),
					"relative/not/absolute",
				)
				sharedHost.Home = home
				secretDir := t.TempDir()
				inSecret := filepath.Join(secretDir, "Xcode.app")
				if err := os.MkdirAll(inSecret, 0o755); err != nil {
					t.Fatal(err)
				}
				return readGrantSource{
					bareHost:   darwinSeatbeltHost(),
					grantHost:  darwinHostWithDeveloperTools(xcode, clt),
					barePolicy: func(mode Mode) SandboxPolicy { return SandboxPolicy{Mode: mode} },
					grantPolicy: func(mode Mode) SandboxPolicy {
						return SandboxPolicy{Mode: mode}
					},
					roots:               []string{xcode, clt},
					unrestrictedSpawned: nil,
					sharedTreeHost:      sharedHost,
					sharedTreePolicy:    SandboxPolicy{Mode: ModeRestricted},
					sharedTreeRefused:   []string{"/", "/Applications", home, filepath.Dir(home), os.TempDir(), "relative/not/absolute"},
					sharedTreeGranted:   []string{cwd},
					denied: []readGrantDeniedCase{{
						host: darwinHostWithDeveloperTools(inSecret),
						policy: func(mode Mode) SandboxPolicy {
							return SandboxPolicy{
								Mode:        mode,
								DenylistAdd: []string{secretDir},
							}
						},
						modes:  []Mode{ModeRestricted},
						denied: []string{inSecret},
					}},
				}
			},
		},
		{
			// The resolver half of the 2026-08-07 ruling: a restricted session's SPAWNED
			// processes may read the user's global git config (git fatals on a
			// present-but-unreadable one), while the model's file tools stay confined to
			// the worktree — the model gains no browse grant over anything in the home
			// directory.
			//
			// This row pins the resolver half of the GIT_CONFIG_GLOBAL/GIT_CONFIG_SYSTEM
			// fix: both overrides reach the spawned layer (git must read the file the
			// environment names) and neither reaches the file tools, which stay confined
			// to the worktree.
			//
			// This row pins the READ-ONLY half of the ruling: the grant must leave both
			// layers' write roots and the protected git surfaces byte-identical. The
			// anti-hook-planting argument in docs/internals/sandbox-internals.md
			// rests on config being unWRITABLE, not on it being unreadable.
			//
			// The other modes' spawned layer already reads anywhere-minus-the-denylist, so
			// this grant must add nothing there (a stray root list would turn ReadAnywhere
			// into a roots-only surface for a backend that consults ReadRoots). The list is
			// not empty by mode alone: the session's InfraReadRoots (#6208) ride in
			// Spawned.ReadRoots in these modes too, but this policy configures none, so it
			// must still resolve empty.
			//
			// This row proves the grant reuses the RootGuard: a configured config path
			// that names the home directory, an ancestor of it, or a one-component path
			// is refused outright rather than granted. Such a value would hand a spawned
			// process a whole multi-tenant tree, and the denylist could not catch it —
			// filterMasked drops roots at or BENEATH a masked path, and these sit ABOVE
			// them.
			//
			// This row pins the precedence that keeps the grant safe: a global config file
			// the denylist covers never survives as a read root. The live counterpart
			// (TestSeatbeltLiveGitCredentialsStayMasked) proves the same thing against the
			// real kernel for ~/.git-credentials, the file a readable `credential.helper`
			// line points at.
			//
			// This case pins that the env-named system file is subject to the same
			// denylist precedence as the global files: a denylisted entry never survives
			// as a spawned read root.
			name:    "global git configuration grant stays on the spawned layer",
			layouts: []func(*testing.T) string{mainRepo},
			setup: func(t *testing.T, cwd string) readGrantSource {
				home, dotfile, xdgFile := gitGlobalConfigFiles(t)
				systemConfig := filepath.Join(home, "gitconfig-system")
				if err := os.WriteFile(systemConfig, []byte("[user]\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				bareHost := darwinSeatbeltHost()
				bareHost.Home = home
				grantHost := darwinHostWithGitGlobalConfig(xdgFile, dotfile)
				grantHost.Home = home
				grantHost.GitSystemConfigPaths = []string{systemConfig}
				sharedHost := darwinHostWithGitGlobalConfig(home, filepath.Dir(home), "/etc", dotfile)
				sharedHost.Home = home
				deniedGlobalHost := darwinHostWithGitGlobalConfig(dotfile)
				deniedGlobalHost.Home = home
				deniedSystemHost := darwinHostWithGitGlobalConfig(dotfile)
				deniedSystemHost.Home = home
				deniedSystemHost.GitSystemConfigPaths = []string{systemConfig}
				return readGrantSource{
					bareHost:   bareHost,
					grantHost:  grantHost,
					barePolicy: func(mode Mode) SandboxPolicy { return SandboxPolicy{Mode: mode} },
					grantPolicy: func(mode Mode) SandboxPolicy {
						return SandboxPolicy{Mode: mode}
					},
					roots:               []string{xdgFile, dotfile, systemConfig},
					unrestrictedSpawned: nil,
					sharedTreeHost:      sharedHost,
					sharedTreePolicy:    SandboxPolicy{Mode: ModeRestricted},
					sharedTreeRefused:   []string{home, filepath.Dir(home)},
					sharedTreeGranted:   []string{dotfile},
					denied: []readGrantDeniedCase{
						{
							host: deniedGlobalHost,
							policy: func(mode Mode) SandboxPolicy {
								return SandboxPolicy{Mode: mode, DenylistAdd: []string{dotfile}}
							},
							modes:  []Mode{ModeRestricted},
							denied: []string{dotfile},
						},
						{
							host: deniedSystemHost,
							policy: func(mode Mode) SandboxPolicy {
								return SandboxPolicy{Mode: mode, DenylistAdd: []string{systemConfig}}
							},
							modes:  []Mode{ModeRestricted},
							denied: []string{systemConfig},
						},
					},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, layout := range tc.layouts {
				cwd := layout(t)
				src := tc.setup(t, cwd)

				for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite} {
					without := mustResolve(t, src.barePolicy(mode), src.bareHost, cwd)
					with := mustResolve(t, src.grantPolicy(mode), src.grantHost, cwd)
					assertReadGrantChangesNoSurface(t, mode, without, with)
					assertReadGrantOnlyOnSpawned(t, mode.String(), with, src.roots)
					if !slices.Equal(with.Spawned.ReadRoots, src.unrestrictedSpawned) {
						t.Errorf("%v spawned read roots must be %v (ReadAnywhere), got %v", mode, src.unrestrictedSpawned, with.Spawned.ReadRoots)
					}
				}

				without := mustResolve(t, src.barePolicy(ModeRestricted), src.bareHost, cwd)
				with := mustResolve(t, src.grantPolicy(ModeRestricted), src.grantHost, cwd)
				assertReadGrantChangesNoSurface(t, ModeRestricted, without, with)
				assertReadGrantOnlyOnSpawned(t, ModeRestricted.String(), with, src.roots)
				for _, root := range src.roots {
					if !slices.Contains(with.Spawned.ReadRoots, root) {
						t.Errorf("restricted spawned read roots must include grant root %q, got %v", root, with.Spawned.ReadRoots)
					}
				}

				shared := mustResolve(t, src.sharedTreePolicy, src.sharedTreeHost, cwd)
				for _, refused := range src.sharedTreeRefused {
					if slices.Contains(shared.Spawned.ReadRoots, refused) {
						t.Errorf("the guard must refuse shared tree %q, got read roots %v", refused, shared.Spawned.ReadRoots)
					}
				}
				for _, granted := range src.sharedTreeGranted {
					if !slices.Contains(shared.Spawned.ReadRoots, granted) {
						t.Errorf("the legitimate root %q must still be granted: %v", granted, shared.Spawned.ReadRoots)
					}
				}
				// The worktree is granted on its own merits (it is the session's lane), never
				// as a developer root — so its presence here is not a guard failure. What must
				// not happen is any root ABOVE it appearing.
				for _, root := range shared.Spawned.ReadRoots {
					if root != cwd && identifier.PathUnder(cwd, root) {
						t.Errorf("a granted root %q is an ancestor of the worktree %q", root, cwd)
					}
				}

				for _, dc := range src.denied {
					for _, mode := range dc.modes {
						denied := mustResolve(t, dc.policy(mode), dc.host, cwd)
						for _, root := range dc.denied {
							if slices.Contains(denied.Spawned.ReadRoots, root) {
								t.Errorf("%v: masked grant root %q must be dropped, got roots %v", mode, root, denied.Spawned.ReadRoots)
							}
						}
					}
				}
			}
		})
	}
}

// TestDeveloperToolRootsLoseToTheDenylist pins denylist precedence over the new
// grant, in both halves: the non-removable pseudo-filesystem floor and a
// user-added secret directory. Resolve's filterMasked must drop a developer root
// that is at or beneath either.
func TestDeveloperToolRootsLoseToTheDenylist(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	secretDir := t.TempDir()
	inSecret := filepath.Join(secretDir, "Xcode.app")
	if err := os.MkdirAll(inSecret, 0o755); err != nil {
		t.Fatal(err)
	}

	// "/proc" is on the non-removable floor; DenylistRemove must not free it.
	host := darwinHostWithDeveloperTools("/proc", "/proc/self", inSecret)
	policy := SandboxPolicy{
		Mode:           ModeRestricted,
		DenylistAdd:    []string{secretDir},
		DenylistRemove: []string{"/proc"},
	}
	rp, err := Resolve(policy, host, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !slices.Contains(rp.MaskedPaths, "/proc") {
		t.Fatalf("the pseudo-filesystem floor must be non-removable; masked = %v", rp.MaskedPaths)
	}
	for _, denied := range []string{"/proc", "/proc/self", inSecret} {
		if slices.Contains(rp.Spawned.ReadRoots, denied) {
			t.Errorf("masked developer root %q must be dropped, got roots %v", denied, rp.Spawned.ReadRoots)
		}
	}
}

// assertReadGrantChangesNoSurface checks that adding a read grant leaves both
// layers' write roots, the protected git surfaces, the file-tool read surface
// and the denylist byte-identical.
func assertReadGrantChangesNoSurface(t *testing.T, mode Mode, without, with ResolvedPolicy) {
	t.Helper()
	if !slices.Equal(without.Spawned.WriteRoots, with.Spawned.WriteRoots) {
		t.Errorf("%v: the grant changed the spawned write surface:\n without: %v\n with:    %v", mode, without.Spawned.WriteRoots, with.Spawned.WriteRoots)
	}
	if !slices.Equal(without.FileTool.WriteRoots, with.FileTool.WriteRoots) {
		t.Errorf("%v: the grant changed the file-tool write surface:\n without: %v\n with:    %v", mode, without.FileTool.WriteRoots, with.FileTool.WriteRoots)
	}
	if !slices.Equal(without.FileTool.ReadRoots, with.FileTool.ReadRoots) {
		t.Errorf("%v: the grant changed the file-tool read surface:\n without: %v\n with:    %v", mode, without.FileTool.ReadRoots, with.FileTool.ReadRoots)
	}
	if !slices.Equal(without.Git.ProtectedPaths, with.Git.ProtectedPaths) {
		t.Errorf("%v: the grant changed the protected git surfaces:\n without: %v\n with:    %v", mode, without.Git.ProtectedPaths, with.Git.ProtectedPaths)
	}
	if !slices.Equal(without.MaskedPaths, with.MaskedPaths) {
		t.Errorf("%v: the grant changed the denylist:\n without: %v\n with:    %v", mode, without.MaskedPaths, with.MaskedPaths)
	}
}

// assertReadGrantOnlyOnSpawned checks that no grant root reached the file-tool
// layer and none became a write root.
func assertReadGrantOnlyOnSpawned(t *testing.T, label string, rp ResolvedPolicy, roots []string) {
	t.Helper()
	for _, root := range roots {
		if slices.Contains(rp.FileTool.ReadRoots, root) {
			t.Errorf("%s: grant root %q must NOT reach the file-tool layer: %v", label, root, rp.FileTool.ReadRoots)
		}
		for _, w := range slices.Concat(rp.FileTool.WriteRoots, rp.Spawned.WriteRoots) {
			if w == root {
				t.Errorf("%s: grant root %q must never become a write root: %v / %v", label, root, rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
			}
		}
	}
}

// TestGlobalGitConfigGrantStaysFileExact pins that the global git config grant
// is the config FILES, never the directories holding them — a home read (or a
// whole ~/.config read) is exactly what the ruling did not authorize.
func TestGlobalGitConfigGrantStaysFileExact(t *testing.T) {
	t.Parallel()
	home, dotfile, xdgFile := gitGlobalConfigFiles(t)
	cwd := mainRepo(t)
	host := darwinHostWithGitGlobalConfig(xdgFile, dotfile)
	host.Home = home
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for _, dir := range []string{home, filepath.Join(home, ".config"), filepath.Dir(xdgFile)} {
		if slices.Contains(rp.Spawned.ReadRoots, dir) {
			t.Errorf("the grant must stay file-exact, but directory %q became a read root: %v", dir, rp.Spawned.ReadRoots)
		}
	}
}

// TestResolveWithoutOptionalReadGrantsStillStarts: resolving a restricted policy
// against a host with no optional read-grant paths set succeeds and still
// carries the default system read roots.
func TestResolveWithoutOptionalReadGrantsStillStarts(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, darwinSeatbeltHost(), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for _, want := range defaultSystemReadRoots {
		if !slices.Contains(rp.Spawned.ReadRoots, want) {
			t.Fatalf("system read root %q missing: %v", want, rp.Spawned.ReadRoots)
		}
	}
}

// TestInfraReadRootsJoinTheSpawnedReadLayerOnly pins the shape of the
// 2026-08-06 ruling's grant: the session's hook/MCP paths join the SPAWNED read
// surface (which is what execs a hook script), and nothing else. They never
// reach the file-tool layer — the model must not gain a browse grant over the
// plugin cache just because a hook lives there — and never a write root in any
// mode.
//
// This test is the write-surface proof for the ruling: adding the session's
// hook/MCP paths changes NOTHING about what a session may write, in any mode or
// layout.
//
// This test pins the floor: a hook or MCP server configured to live at (or
// under) a denylisted path does not get that path back. The credential denylist
// is authoritative over the infrastructure grant, not the other way round.
func TestInfraReadRootsJoinTheSpawnedReadLayerOnly(t *testing.T) {
	root := mainRepo(t)
	infra := clean(t.TempDir())
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			pol := SandboxPolicy{Mode: mode, Network: new(true), InfraReadRoots: []string{infra}}
			rp := mustResolve(t, pol, bwrapHost(), root)

			if slices.Contains(rp.FileTool.ReadRoots, infra) {
				t.Errorf("a hook/MCP path must not become a FILE-TOOL read root: %v", rp.FileTool.ReadRoots)
			}
			for _, w := range slices.Concat(rp.FileTool.WriteRoots, rp.Spawned.WriteRoots) {
				if w == infra {
					t.Errorf("a hook/MCP path must never become a write root: %v / %v", rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
				}
			}
			// The spawned layer must carry the root explicitly in EVERY mode:
			// reading anywhere is not enough, because the bwrap backends mount
			// a private /tmp that shadows infra roots living there (#6208).
			if !slices.Contains(rp.Spawned.ReadRoots, infra) {
				t.Errorf("a hook/MCP path must be a spawned read root in every mode (reading anywhere does not survive the private /tmp), got roots %v", rp.Spawned.ReadRoots)
			}
		})
	}

	infra = clean(t.TempDir())
	for _, layout := range []func(*testing.T) string{mainRepo, linkedWorktreeRepo} {
		root := layout(t)
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			base := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, bwrapHost(), root)
			with := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true), InfraReadRoots: []string{infra}}, bwrapHost(), root)
			if !slices.Equal(base.FileTool.WriteRoots, with.FileTool.WriteRoots) {
				t.Errorf("%v: file-tool write roots changed: %v -> %v", mode, base.FileTool.WriteRoots, with.FileTool.WriteRoots)
			}
			if !slices.Equal(base.Spawned.WriteRoots, with.Spawned.WriteRoots) {
				t.Errorf("%v: spawned write roots changed: %v -> %v", mode, base.Spawned.WriteRoots, with.Spawned.WriteRoots)
			}
			if !slices.Equal(base.Git.ProtectedPaths, with.Git.ProtectedPaths) {
				t.Errorf("%v: git protected paths changed: %v -> %v", mode, base.Git.ProtectedPaths, with.Git.ProtectedPaths)
			}
		}
	}

	root = mainRepo(t)
	host := bwrapHost()
	for _, masked := range []string{
		filepath.Join(host.Home, ".ssh"),           // a default credential dir
		filepath.Join(host.Home, ".ssh", "nested"), // beneath one
		"/proc", // the non-removable pseudo-fs floor
		"/proc/self",
	} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			pol := SandboxPolicy{Mode: mode, Network: new(true), InfraReadRoots: []string{masked}}
			rp := mustResolve(t, pol, host, root)
			if slices.Contains(rp.Spawned.ReadRoots, masked) {
				t.Errorf("%v: denylisted path %q was granted as a hook/MCP root: %v", mode, masked, rp.Spawned.ReadRoots)
			}
		}
	}
}

// TestInfraReadRootsMustBeAbsolute: a relative infrastructure root would emit a
// relative grant the absolute-path enforcement layers never match — a silent
// grant loss that would make hooks fail exactly as before. Refuse instead.
func TestInfraReadRootsMustBeAbsolute(t *testing.T) {
	root := mainRepo(t)
	pol := SandboxPolicy{Mode: ModeRestricted, Network: new(true), InfraReadRoots: []string{"relative/hooks"}}
	ref := mustRefuse(t, pol, bwrapHost(), root, "")
	if ref.Kind != RefusalDefinitive || ref.Mode != ModeRestricted || !ref.Net {
		t.Errorf("refusal kind=%v mode=%v net=%v, want definitive restricted refusal with net on", ref.Kind, ref.Mode, ref.Net)
	}
	if want := `extra sandbox root "relative/hooks" must be an absolute path`; ref.Reason != want {
		t.Errorf("refusal reason = %q, want %q", ref.Reason, want)
	}
}

// TestResolveWriteBlockedOffConfinesFileTools pins the degraded read-only
// delegate scope: on a host with no sandbox backend the derived read-only box
// resolves as write-blocked OFF instead of refusing, so the delegate keeps its
// capability while the in-process file tools carry the whole write boundary.
// Enforced() stays false — there is no OS sandbox — while FileToolConfined() is
// true, the separate question the file-tool layer asks.
//
// The grants must be the ones the file tools will actually enforce, not a
// hand-built shell of them: the same credential/pseudo-fs denylist every
// sandboxed mode masks, the worktree as a read anchor, and no write root at all.
func TestResolveWriteBlockedOffConfinesFileTools(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)
	for _, host := range []HostFacts{bareLinuxHost(), darwinBareHost(), bwrapHost()} {
		rp := mustResolve(t, SandboxPolicy{Mode: ModeOff, WriteBlocked: true}, host, main)
		if rp.Mode != ModeOff || rp.Backend != BackendNone {
			t.Errorf("write-blocked off on %s: Mode=%v Backend=%v, want off/none", host.OS, rp.Mode, rp.Backend)
		}
		if rp.Enforced() {
			t.Errorf("write-blocked off on %s reports an OS sandbox in force", host.OS)
		}
		if !rp.FileToolConfined() || !rp.WriteBlocked {
			t.Errorf("write-blocked off on %s lost its file-tool confinement: confined=%v blocked=%v", host.OS, rp.FileToolConfined(), rp.WriteBlocked)
		}
		if len(rp.FileTool.WriteRoots) != 0 || len(rp.Spawned.WriteRoots) != 0 {
			t.Errorf("write-blocked off on %s granted a write root: file=%v spawned=%v", host.OS, rp.FileTool.WriteRoots, rp.Spawned.WriteRoots)
		}
		if !rp.Network {
			t.Errorf("write-blocked off on %s denied egress; off applies no network confinement", host.OS)
		}
		// The denylist is the whole point of "reads anywhere MINUS the masked set".
		// Without it the file tools would read ~/.ssh and /proc/<evener-pid>/environ,
		// which every other confining mode denies.
		assertMaskedContainsDefaults(t, rp, host.Home)
		assertNoRootIsMasked(t, rp)
		// The worktree is the read ANCHOR (see openRead): without it a workspace
		// reached through a symlinked ancestor is unreadable.
		if !slices.Contains(rp.FileTool.ReadRoots, main) {
			t.Errorf("write-blocked off on %s: FileTool.ReadRoots=%v, want the worktree %q as a read anchor", host.OS, rp.FileTool.ReadRoots, main)
		}
		if rp.Git.WorktreeRoot != main {
			t.Errorf("write-blocked off on %s did not resolve its git layout: WorktreeRoot=%q, want %q", host.OS, rp.Git.WorktreeRoot, main)
		}
	}
}

// TestResolveWriteBlockedOffNeedsAnAbsoluteHome: the write-blocked box leans
// entirely on the file-tool denylist, which is home-relative. A non-absolute home
// would join to relative entries the enforcement layer never matches — a silent
// unmask of every credential directory — so it refuses, exactly as every
// sandboxed mode does. Plain off is unaffected: it masks nothing and confines
// nothing.
func TestResolveWriteBlockedOffNeedsAnAbsoluteHome(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	homeless := HostFacts{OS: "linux", Home: ""}
	ref := mustRefuse(t, SandboxPolicy{Mode: ModeOff, WriteBlocked: true}, homeless, dir, "")
	if ref.Kind != RefusalDefinitive || ref.Mode != ModeOff || !ref.Net {
		t.Errorf("refusal kind=%v mode=%v net=%v, want definitive off refusal with net on", ref.Kind, ref.Mode, ref.Net)
	}
	if want := `cannot anchor the credential denylist: the session's home directory is not an absolute path; sandboxing without a resolvable home would silently unmask credential directories`; ref.Reason != want {
		t.Errorf("refusal reason = %q, want %q", ref.Reason, want)
	}
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeOff}, homeless, dir); rp.FileToolConfined() {
		t.Error("plain off must still resolve on a host with no home; it confines nothing")
	}
}

// TestResolveWriteBlockedOffRefusesWhereFileToolsCannotEnforce: the degraded box
// has no backend behind it, so the in-process file tools ARE the enforcement. On a
// platform whose file-tool primitives do not exist, every operation would fail
// closed instead — a delegate with broken file tools rather than a confined one.
// Refuse at the resolver so no caller can produce that env, whatever it asks for.
func TestResolveWriteBlockedOffRefusesWhereFileToolsCannotEnforce(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	ref := mustRefuse(t, SandboxPolicy{Mode: ModeOff, WriteBlocked: true}, windowsHost(), dir, "")
	if ref.Kind != RefusalDefinitive || ref.Mode != ModeOff || !ref.Net {
		t.Errorf("refusal kind=%v mode=%v net=%v, want definitive off refusal with net on", ref.Kind, ref.Mode, ref.Net)
	}
	if want := `a write-blocked sandbox is enforced by the in-process file tools, which have no race-safe primitives on windows; only an unconfined --sandbox off is available there`; ref.Reason != want {
		t.Errorf("refusal reason = %q, want %q", ref.Reason, want)
	}
	// Plain off still resolves everywhere, including Windows: it is today's
	// behavior with no containment and no enforcement to be missing.
	if rp := mustResolve(t, SandboxPolicy{Mode: ModeOff}, windowsHost(), dir); rp.FileToolConfined() {
		t.Error("plain off on windows must stay unconfined, not refuse")
	}
}

// TestFileToolConfinedSeparatesFromEnforced: the two predicates answer different
// questions. Every enforced mode confines the file tools, a plain off policy
// confines nothing (today's os path, byte-identical), and only the write-blocked
// off policy separates them.
func TestFileToolConfinedSeparatesFromEnforced(t *testing.T) {
	t.Parallel()
	main := mainRepo(t)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp := mustResolve(t, SandboxPolicy{Mode: mode, Network: new(true)}, bwrapHost(), main)
		if !rp.Enforced() || !rp.FileToolConfined() {
			t.Errorf("mode %v: Enforced=%v FileToolConfined=%v, want both true", mode, rp.Enforced(), rp.FileToolConfined())
		}
	}
	plain := mustResolve(t, SandboxPolicy{Mode: ModeOff}, bareLinuxHost(), main)
	if plain.Enforced() || plain.FileToolConfined() {
		t.Errorf("plain off: Enforced=%v FileToolConfined=%v, want both false", plain.Enforced(), plain.FileToolConfined())
	}

	// A third question: whether the file-tool layer can enforce ANYTHING on this
	// host. Its race-safe primitives exist on linux and darwin only, and the
	// stand-ins elsewhere fail closed on every operation — so a policy that leans
	// on file-tool enforcement alone must never be derived off those two.
	for _, host := range []HostFacts{bwrapHost(), bareLinuxHost(), darwinSeatbeltHost(), darwinBareHost()} {
		if !FileToolEnforceable(host) {
			t.Errorf("FileToolEnforceable(%s) = false, want true", host.OS)
		}
	}
	if FileToolEnforceable(windowsHost()) {
		t.Error("FileToolEnforceable(windows) = true, but every file-tool operation there fails closed")
	}
}

// TestWriteBlockedOffGrantsSessionScratch: WriteBlocked promises the separately
// provisioned session scratch stays writable (SandboxPolicy.WriteBlocked's
// contract), so the late-bound scratch grant must reach a degraded policy — the
// question WithSessionScratch asks is file-tool confinement, not OS enforcement.
func TestWriteBlockedOffGrantsSessionScratch(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	scratch := clean(t.TempDir())
	rp := mustResolve(t, SandboxPolicy{Mode: ModeOff, WriteBlocked: true}, bareLinuxHost(), dir)
	granted := rp.WithSessionScratch(scratch)
	if !slices.Contains(granted.FileTool.WriteRoots, scratch) {
		t.Fatalf("degraded policy must keep its session scratch writable: %v", granted.FileTool.WriteRoots)
	}
	if slices.Contains(granted.FileTool.WriteRoots, dir) {
		t.Fatalf("the scratch grant must not widen to the workspace: %v", granted.FileTool.WriteRoots)
	}
	// A plain off policy is untouched: its file tools never build an enforcement
	// layer, so a scratch grant would be a meaningless (and misleading) root.
	if plain := mustResolve(t, SandboxPolicy{Mode: ModeOff}, bareLinuxHost(), dir).WithSessionScratch(scratch); len(plain.FileTool.WriteRoots) != 0 {
		t.Fatalf("plain off gained a file-tool write root: %v", plain.FileTool.WriteRoots)
	}
}

// A cache root spelled through a symlink that resolves inside the worktree is
// dropped too: the overlay would land on worktree data all the same.
func TestCacheRootsNeverCoverTheWorktreeThroughASymlink(t *testing.T) {
	worktree := clean(t.TempDir())
	link := filepath.Join(clean(t.TempDir()), "link")
	if err := os.Symlink(worktree, link); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, "mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: "/fixture-home/tester", GoModCache: filepath.Join(link, "mod")}, worktree, worktree, &pathReads{})
	if slices.Contains(roots, filepath.Join(link, "mod")) {
		t.Errorf("a cache root resolving inside the worktree must be dropped: %v", roots)
	}
}

// A cache root that does not exist yet, under a symlinked parent that resolves
// inside the worktree, is dropped as well: the wrapper would otherwise create it
// through the link inside the worktree and overlay it there.
func TestCacheRootsNeverCoverTheWorktreeThroughAMissingPathsSymlinkedParent(t *testing.T) {
	worktree := clean(t.TempDir())
	link := filepath.Join(clean(t.TempDir()), "link")
	if err := os.Symlink(worktree, link); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(link, "not", "yet", "modcache")
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{Home: "/fixture-home/tester", GoModCache: missing}, worktree, worktree, &pathReads{})
	if slices.Contains(roots, missing) {
		t.Errorf("a missing cache root whose parent resolves inside the worktree must be dropped: %v", roots)
	}
}

// A cache root that is a file, or a dangling symlink (a drive not mounted at
// session start), is not overlaid while it is so, but stays in the policy:
// once it is a directory (the drive mounted), the next spawn serves it.
func TestCacheRootsUnavailableAtResolutionAreServedOnceAvailable(t *testing.T) {
	dir := overlayFixtureDir(t)
	file := filepath.Join(dir, "gocache-is-a-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	drive := filepath.Join(dir, "unmounted", "drive")
	link := filepath.Join(dir, "modcache")
	if err := os.Symlink(drive, link); err != nil {
		t.Fatal(err)
	}
	host := HostFacts{OS: "linux", Home: clean(t.TempDir()), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: file, GoModCache: link}
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, host, mainRepo(t))
	live := liveCacheRoots(rp)
	if slices.Contains(live, file) || slices.Contains(live, link) {
		t.Errorf("a file or dangling-symlink cache root must not be overlaid: %v", live)
	}
	out := ApplyEnvFloor([]string{"HOME=" + host.Home, "GOENV=off", "GOCACHE=" + file, "GOMODCACHE=" + link}, rp, SessionDirs{Scratch: "/session-scratch", Tmp: "/tmp/s"}, rp.SessionDir)
	for _, name := range []string{"GOCACHE", "GOMODCACHE"} {
		if v, _ := envValue(out, name); !strings.HasPrefix(v, "/tmp/s/") {
			t.Errorf("a %s naming an unavailable root must move into the session scratch, got %q", name, v)
		}
	}
	if err := os.MkdirAll(drive, 0o755); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(liveCacheRoots(rp), link) {
		t.Errorf("a cache root whose drive is now mounted must be overlaid: %v (policy %v)", liveCacheRoots(rp), rp.CacheRoots)
	}
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, rp.SessionDir); !hasSeq(args, "--overlay-src", drive, "--tmp-overlay", link) {
		t.Errorf("want the overlay of %s from the mounted drive %s: %v", link, drive, args)
	}
}

// An overlay at or inside a persistent write root (an extra writable root)
// would discard writes the user granted for good, so such a cache root is
// dropped, like one inside the worktree, and so is one holding a write root
// (TestBuildBwrapArgvDoesNotOverlayACacheHoldingAWriteRoot).
func TestCacheRootsNeverLieInsideAPersistentWriteRoot(t *testing.T) {
	shared := clean(t.TempDir())
	gocache := filepath.Join(shared, "gocache")
	if err := os.MkdirAll(gocache, 0o755); err != nil {
		t.Fatal(err)
	}
	host := HostFacts{OS: "linux", Home: clean(t.TempDir()), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: gocache}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{shared}}, host, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rp.CacheRoots, gocache) {
		t.Errorf("a cache root inside an extra writable root must be dropped: %v", rp.CacheRoots)
	}
}

// bwrap mounts a private /tmp and /dev before the overlays, so a cache root
// spelled there through a symlink would be overlaid at the link's path inside
// the private mount, not at the storage the link names. Such a root is never
// overlaid.
func TestCacheRootsLeaveOutALinkSpelledInsideAPrivateMount(t *testing.T) {
	store := overlayFixtureDir(t)
	linkDir, err := os.MkdirTemp("/tmp", "evener-cache-link-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(linkDir) })
	link := filepath.Join(linkDir, "cache")
	if err := os.Symlink(store, link); err != nil {
		t.Fatal(err)
	}
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{OS: "linux", Home: "/fixture-home/tester", XDGCacheHome: link}, "/work/project", "/work/project", &pathReads{})
	if slices.Contains(roots, link) {
		t.Errorf("a cache root reached through a link under /tmp must not be overlaid: %v", roots)
	}
}

// A cache root spelled outside /tmp whose resolution passes through a link in
// /tmp (/var/tmp/front -> /tmp/router -> store) would also be overlaid at a
// path bwrap's private /tmp hides, so it is left out too.
func TestCacheRootsLeaveOutALinkChainThroughAPrivateMount(t *testing.T) {
	store := overlayFixtureDir(t)
	routerDir, err := os.MkdirTemp("/tmp", "evener-cache-router-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(routerDir) })
	router := filepath.Join(routerDir, "router")
	if err := os.Symlink(store, router); err != nil {
		t.Fatal(err)
	}
	front := filepath.Join(store+"-front", "front")
	if err := os.MkdirAll(filepath.Dir(front), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(front)) })
	if err := os.Symlink(router, front); err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(front, "cache")
	roots := cacheRootsForSession(ModeWorkspaceWrite, HostFacts{OS: "linux", Home: "/fixture-home/tester", XDGCacheHome: xdg}, "/work/project", "/work/project", &pathReads{})
	if slices.Contains(roots, xdg) {
		t.Errorf("a cache root whose resolution passes through a link in /tmp must not be overlaid: %v", roots)
	}
}

// A ".." in a link target climbs from where the previous link resolved, as
// the kernel follows it: /var/tmp/d/front -> hop/../../r with hop -> /tmp/x/in
// resolves inside /tmp even though the target reads as /var/tmp/r lexically.
func TestLinksThroughPrivateMountFollowsDotDotPhysically(t *testing.T) {
	d := overlayFixtureDir(t)
	x, err := os.MkdirTemp("/tmp", "evener-dotdot-x-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(x) })
	if err := os.MkdirAll(filepath.Join(x, "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(x, "r"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(x, "in"), filepath.Join(d, "hop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("hop/../r", filepath.Join(d, "front")); err != nil {
		t.Fatal(err)
	}
	if !linksThroughPrivateMount(filepath.Join(d, "front", "cache")) {
		t.Error("a link whose target climbs out of a link into /tmp must count as passing through /tmp")
	}
}

// FileToolCanRead answers whether the in-process file tools may read a path.
func TestFileToolCanRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		rp   ResolvedPolicy
		path string
		want bool
	}{
		{"unconfined allows any", ResolvedPolicy{}, "/anything/at/all.png", true},
		{"write-blocked off allows reads", ResolvedPolicy{WriteBlocked: true, FileTool: AccessScope{Read: ReadAnywhere}}, "/state/sessions/s1/attachments/a.png", true},
		{"restricted in root", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work"}}}, "/work/file.png", true},
		{"restricted nested", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work"}}}, "/work/sub/dir/file.png", true},
		{"restricted root itself", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work"}}}, "/work", true},
		{"restricted outside root", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work"}}}, "/state/sessions/s1/attachments/file.png", false},
		{"restricted prefix boundary", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work"}}}, "/workbook/file.png", false},
		{"restricted relative fails closed", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work"}}}, "relative.png", false},
		{"restricted extra read root", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/work", "/state"}}}, "/state/sessions/s1/attachments/a.png", true},
		{"masked denies in read-anywhere", ResolvedPolicy{Mode: ModeReadOnly, FileTool: AccessScope{Read: ReadAnywhere}, MaskedPaths: []string{"/fixture-home/me/.ssh"}}, "/fixture-home/me/.ssh/id_rsa", false},
		{"mask prefix boundary", ResolvedPolicy{Mode: ModeReadOnly, FileTool: AccessScope{Read: ReadAnywhere}, MaskedPaths: []string{"/fixture-home/me/.ssh"}}, "/fixture-home/me/.sshx/not-under-the-mask", true},
		{"masked denies inside read root", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/fixture-home/me"}}, MaskedPaths: []string{"/fixture-home/me/.ssh"}}, "/fixture-home/me/.ssh/id_rsa", false},
		{"root slash contains all", ResolvedPolicy{Mode: ModeRestricted, FileTool: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{"/"}}}, "/x/y.png", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.rp.FileToolCanRead(tc.path); got != tc.want {
				t.Errorf("FileToolCanRead(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// A sandboxed session refuses to start when a writable root contains evener's
// state: the session's state dir, the state root, or the hub state root.
func TestResolveRefusesAWritableRootContainingEvenerState(t *testing.T) {
	workspace := clean(t.TempDir())
	elsewhere := clean(t.TempDir())
	net := true
	probed := func(env func(string) map[string]string) func(*HostFacts, string) {
		return func(h *HostFacts, p string) {
			h.EvenerStateRoots = probeHost(stubProbeSystem{env: env(p)}).EvenerStateRoots
		}
	}
	for name, set := range map[string]func(*HostFacts, string){
		"session state dir": func(h *HostFacts, p string) { h.SessionStateDir = p },
		"state root":        probed(func(p string) map[string]string { return map[string]string{"XDG_STATE_HOME": filepath.Dir(p)} }),
		"hub state root":    probed(func(p string) map[string]string { return map[string]string{"EVENER_HUB_STATE_ROOT": p} }),
	} {
		t.Run(name, func(t *testing.T) {
			host := bwrapFacts(clean(t.TempDir()))
			set(&host, filepath.Join(workspace, "state", "evener"))
			_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace)
			requirePolicyRefusal(t, err)

			extra := SandboxPolicy{Mode: ModeRestricted, Network: &net, ExtraWritableRoots: []string{workspace}}
			_, err = Resolve(extra, host, elsewhere)
			requirePolicyRefusal(t, err)

			if _, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, host, workspace); err != nil {
				t.Errorf("a read-only session over evener's state was refused: %v", err)
			}
			set(&host, filepath.Join(elsewhere, "state"))
			if _, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace); err != nil {
				t.Errorf("a workspace that does not contain evener's state was refused: %v", err)
			}
		})
	}
	t.Run("relative session state dir", func(t *testing.T) {
		t.Chdir(workspace)
		host := bwrapFacts(clean(t.TempDir()))
		host.SessionStateDir = "state"
		_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace)
		requirePolicyRefusal(t, err)
	})
}

// A state dir reached through a link is judged by where it lands, whether or not
// it exists yet, and by the place of each link on the way.
func TestResolveRefusesAStateDirReachedThroughALinkIntoTheWorkspace(t *testing.T) {
	net := true
	for name, stateDir := range map[string]func(t *testing.T, workspace, outside string) string{
		"missing below a link to the workspace": func(t *testing.T, workspace, outside string) string {
			symlink(t, workspace, filepath.Join(outside, "link"))
			return filepath.Join(outside, "link", "state", "evener")
		},
		"a dangling link into the workspace": func(t *testing.T, workspace, outside string) string {
			symlink(t, filepath.Join(workspace, "state"), filepath.Join(outside, "link"))
			return filepath.Join(outside, "link")
		},
		"through a link kept in the workspace": func(t *testing.T, workspace, outside string) string {
			if err := os.Mkdir(filepath.Join(outside, "state"), 0o700); err != nil {
				t.Fatal(err)
			}
			symlink(t, outside, filepath.Join(workspace, "link"))
			return filepath.Join(workspace, "link", "state")
		},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, outside := clean(t.TempDir()), clean(t.TempDir())
			host := bwrapFacts(clean(t.TempDir()))
			host.SessionStateDir = stateDir(t, workspace, outside)
			_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, host, workspace)
			requirePolicyRefusal(t, err)
		})
	}
}

// A writable root that does not exist yet is judged where creating it would put
// it, whatever its spelling.
func TestResolveRefusesAMissingWritableRootThatWouldHoldTheState(t *testing.T) {
	net := true
	for name, link := range map[string]func(t *testing.T, outside, link string) string{
		"below a link": func(t *testing.T, outside, link string) string {
			symlink(t, outside, link)
			return filepath.Join(link, "root")
		},
		"a dangling link": func(t *testing.T, outside, link string) string {
			symlink(t, filepath.Join(outside, "root"), link)
			return link
		},
	} {
		t.Run(name, func(t *testing.T) {
			outside := clean(t.TempDir())
			host := bwrapFacts(clean(t.TempDir()))
			host.SessionStateDir = filepath.Join(outside, "root", "state")
			root := link(t, outside, filepath.Join(clean(t.TempDir()), "link"))
			_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net, ExtraWritableRoots: []string{root}}, host, clean(t.TempDir()))
			requirePolicyRefusal(t, err)
		})
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// A temp base that does not exist yet is listed where creating it would put it,
// so Evener's per-user directory there is protected inside a writable root.
func TestSessionScratchTreeBasesPlaceAMissingBaseWhereItLands(t *testing.T) {
	workspace, outside := clean(t.TempDir()), clean(t.TempDir())
	symlink(t, workspace, filepath.Join(outside, "link"))
	bases := SessionScratchTreeBases(filepath.Join(outside, "link", "tmp"))
	if want := filepath.Join(workspace, "tmp"); bases[0] != want {
		t.Errorf("base = %s, want %s", bases[0], want)
	}
}

// TestDiskSpellingReportsTheFilesystemsOwnCase pins that a directory spelled in
// another letter case is reported as the filesystem stores it. A
// case-insensitive volume (ext4 casefold, vfat) resolves the path while the
// kernel reports the stored name; without this a mask or carve-out pinned to
// the configured spelling never matches the canonical path a backend sees.
// The test skips on a case-sensitive volume, where no path can differ.
func TestDiskSpellingReportsTheFilesystemsOwnCase(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("letter-case spelling is implemented only for linux and darwin")
	}
	parent := clean(t.TempDir())
	stored := filepath.Join(parent, "casehome")
	if err := os.MkdirAll(stored, 0o755); err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(parent, "CASEHOME")
	if _, err := os.Stat(spelled); err != nil {
		t.Skip("this volume is case-sensitive")
	}
	got, ok := diskSpelling(spelled)
	if !ok {
		t.Fatalf("diskSpelling(%q) reported no spelling", spelled)
	}
	if got != stored {
		t.Errorf("diskSpelling(%q) = %q, want the stored spelling %q", spelled, got, stored)
	}
}

// TestDiskSpellingOnACaseSensitiveVolume pins the walk's contracts that need no
// second casing: an existing directory reports itself, while a missing,
// relative or symlinked path reports no spelling. It runs on every Linux and
// macOS test volume, including case-sensitive CI.
func TestDiskSpellingOnACaseSensitiveVolume(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("letter-case spelling is implemented only for linux and darwin")
	}
	dir := clean(t.TempDir())
	if got, ok := diskSpelling(dir); !ok || got != dir {
		t.Errorf("diskSpelling(%q) = %q, %v, want itself", dir, got, ok)
	}
	if _, ok := diskSpelling(filepath.Join(dir, "missing")); ok {
		t.Errorf("a missing path must report no spelling")
	}
	if _, ok := diskSpelling("relative/path"); ok {
		t.Errorf("a relative path must report no spelling")
	}
	if err := os.Symlink(dir, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, ok := diskSpelling(filepath.Join(dir, "link")); ok {
		t.Errorf("a path through a symlink must report no spelling")
	}
}
