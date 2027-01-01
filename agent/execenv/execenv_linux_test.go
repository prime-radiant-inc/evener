//go:build linux

package execenv

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// A command whose sandbox does not match its policy is refused at Start: the
// refusal reaches the caller, the command never runs, and the launcher is
// reaped.
func TestStartRefusedAtAdmissionRunsNothingAndReapsTheLauncher(t *testing.T) {
	bwrap := realBwrapPath(t)
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	extra, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: bwrap, BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{extra}}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, bwrap, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	rt := systemCommandRuntimeFactory{}.Shell("echo x > " + filepath.Join(extra, "marker")).(*systemCommandRuntime)
	rt.Configure(commandRuntimeConfig{Dir: cwd, Env: []string{"PATH=/usr/bin:/bin", "HOME=/home/u"}, Wrapper: w})
	restore := sandboxtest.ReplaceWithLink(t, extra, outside)
	err = rt.Start()
	restore()
	if _, refused := errors.AsType[*sandbox.RefusalError](err); !refused {
		t.Fatalf("Start = %v, want a sandbox refusal", err)
	}
	if rt.cmd.ProcessState == nil {
		t.Error("the refused launcher was not reaped")
	}
	for _, dir := range []string{extra, outside} {
		if _, err := os.Lstat(filepath.Join(dir, "marker")); err == nil {
			t.Errorf("the refused command wrote into %s", dir)
		}
	}
}

// A command whose context ends while its sandbox is still being set up reports
// what one that ends while running does: a timeout, or a cancellation.
func TestAContextThatEndsDuringAdmissionIsReportedAsSuch(t *testing.T) {
	// It never reports a sandbox, so admission waits until the context ends.
	launcher := filepath.Join(t.TempDir(), "bwrap")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := kernelWrappedEnv(t, launcher, t.TempDir(), sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout), t.TempDir(), sandbox.ModeWorkspaceWrite, true)
	const setup = 500 * time.Millisecond
	for name, tc := range map[string]struct {
		timeout  int
		context  func() (context.Context, context.CancelFunc)
		err      error
		exitCode int
		timedOut bool
	}{
		"the command's own timeout": {
			timeout: int(setup.Milliseconds()),
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 30*time.Second)
			},
			err: context.DeadlineExceeded, exitCode: 124, timedOut: true,
		},
		"deadline": {
			timeout: 30000,
			context: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), setup)
			},
			err: context.DeadlineExceeded, exitCode: 124, timedOut: true,
		},
		"cancelled": {
			timeout: 30000,
			context: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(setup, cancel)
				return ctx, cancel
			},
			err: context.Canceled, exitCode: 130,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := tc.context()
			defer cancel()
			start := time.Now()
			got, err := env.ExecCommand(ctx, "echo ran", tc.timeout, "", nil)
			if took := time.Since(start); took > 15*time.Second {
				t.Errorf("the command took %v to end", took)
			}
			if !errors.Is(err, tc.err) || got.ExitCode != tc.exitCode || got.TimedOut != tc.timedOut || got.Stdout != "" {
				t.Errorf("ExecCommand = exit %d, timed out %v, stdout %q, %v; want exit %d, timed out %v, %v",
					got.ExitCode, got.TimedOut, got.Stdout, err, tc.exitCode, tc.timedOut, tc.err)
			}
		})
	}
}

// A command whose time runs out, or that is cancelled, while the host check
// confirms its sandbox reports that, and does not run.
func TestAContextThatEndsDuringConfirmationIsReportedAsSuch(t *testing.T) {
	answer := make(chan struct{})
	t.Cleanup(func() { close(answer) })
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome {
		<-answer
		return sandbox.CheckInconclusive
	})}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	if env.Wrapper, err = sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()}); err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	const confirming = 100 * time.Millisecond
	run := map[string]func(ctx context.Context, timeoutMS int) (ExecResult, error){
		"a command line": func(ctx context.Context, timeoutMS int) (ExecResult, error) {
			return env.ExecCommand(ctx, "echo ran", timeoutMS, "", nil)
		},
		"a prepared command": func(ctx context.Context, timeoutMS int) (ExecResult, error) {
			return env.execPreparedCommand(ctx, env.commands().Argv("echo", "ran"), timeoutMS, "", nil)
		},
	}
	for name, exec := range run {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			got, err := exec(ctx, int(confirming.Milliseconds()))
			if !errors.Is(err, context.DeadlineExceeded) || got.ExitCode != 124 || !got.TimedOut || got.DurationMS < confirming.Milliseconds() || ctx.Err() != nil {
				t.Errorf("timed out: exit %d, timed out %v after %dms, %v", got.ExitCode, got.TimedOut, got.DurationMS, err)
			}
			cancelled, stop := context.WithCancel(ctx)
			time.AfterFunc(confirming, stop)
			got, err = exec(cancelled, 30000)
			if !errors.Is(err, context.Canceled) || got.ExitCode != 130 || got.TimedOut {
				t.Errorf("cancelled: exit %d, timed out %v, %v", got.ExitCode, got.TimedOut, err)
			}
		})
	}
	t.Run("a streamed command", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), confirming)
		defer cancel()
		if _, err := env.StreamCommand(ctx, "echo ran", "", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("StreamCommand = %v, want %v", err, context.DeadlineExceeded)
		}
	})
}

// A browse base anchored through a symlink the open policy tolerated leaves
// the base fd on a pseudo mount while every spelled path under it looks
// non-pseudo. Open must classify the descriptor it opened — not the anchor's
// spelling — or a regular procfs file loses O_NONBLOCK at admission and a
// blocked read on it sits past both the deadline and cancellation.
func TestSecureDirFSOpenKeepsNonblockingForAPseudoRootReachedThroughAnAlias(t *testing.T) {
	t.Parallel()
	alias := filepath.Join(t.TempDir(), "proc-alias")
	if err := os.Symlink("/proc", alias); err != nil {
		t.Fatal(err)
	}
	baseFd, err := unix.Open(alias, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(baseFd) }()
	fsys := &secureDirFS{baseFd: baseFd, basePath: alias, ctx: t.Context()}
	f, err := fsys.Open("version")
	if err != nil {
		t.Fatalf("open version beneath an aliased /proc anchor: %v", err)
	}
	defer func() { _ = f.Close() }()
	gcf, ok := f.(*grepCtxFile)
	if !ok {
		t.Fatalf("secureDirFS.Open returned %T, want *grepCtxFile", f)
	}
	if !fdNonblocking(t, gcf.File) {
		t.Errorf("version opened beneath an aliased /proc anchor lost O_NONBLOCK: a blocked read on it would sit past the deadline machinery")
	}
}

// admitOpenedFD must classify the descriptor's mount, because the spelled path
// an aliased anchor produces lies about where the file lives.
func TestAdmitOpenedFDClassifiesTheDescriptorsMountNotTheSpelling(t *testing.T) {
	t.Parallel()
	alias := filepath.Join(t.TempDir(), "proc-alias")
	if err := os.Symlink("/proc", alias); err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(alias, "version")
	if isPseudoFsPath(spelled) {
		t.Fatalf("fixture: %s must spell non-pseudo", spelled)
	}
	admit := func(path string, spelled bool) *os.File {
		t.Helper()
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		f, err := admitOpenedFD(fd, path, admitOptions{}, spelled)
		if err != nil {
			t.Fatalf("admitOpenedFD(%s): %v", path, err)
		}
		return f
	}
	// The descriptor lives on procfs whatever the spelling says.
	aliased := admit(spelled, false)
	if !fdNonblocking(t, aliased) {
		t.Errorf("admitOpenedFD on an aliased /proc/version cleared O_NONBLOCK: the descriptor lives on procfs whatever the spelling says")
	}
	_ = aliased.Close()
	plain := filepath.Join(t.TempDir(), "plain.txt")
	writeTestFile(t, plain, "x")
	ordinary := admit(plain, false)
	if fdNonblocking(t, ordinary) {
		t.Errorf("admitOpenedFD on an ordinary %s-rooted file kept O_NONBLOCK, want it cleared", filepath.Base(filepath.Dir(plain)))
	}
	_ = ordinary.Close()
	// The spelled check stays authoritative where the descriptor's mount
	// cannot be faked (stub-backed test roots).
	spelledPseudo := admit(plain, true)
	if !fdNonblocking(t, spelledPseudo) {
		t.Errorf("admitOpenedFD with a spelled pseudo path cleared O_NONBLOCK: the spelling must keep its authority")
	}
	_ = spelledPseudo.Close()
}

// The same aliased anchor must not stop a readable pseudo file from being
// searched at all — classification picks the read discipline, never the skip.
func TestGrepNamedFileStillSearchesAnAliasedReadablePseudoFile(t *testing.T) {
	t.Parallel()
	alias := filepath.Join(t.TempDir(), "proc-alias")
	if err := os.Symlink("/proc", alias); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(alias, "version")
	fd, err := unix.Open(target, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := newGrepAccum("Linux", false, 0, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	out, err := grepNamedFile(t.Context(), fd, target, a, nil, func(string) bool { return false })
	if err != nil {
		t.Fatalf("grepNamedFile on an aliased /proc/version: %v", err)
	}
	if !strings.Contains(out, "Linux") {
		t.Errorf("grepNamedFile on an aliased /proc/version = %q, want the version line", out)
	}
}

// TestOpenRegularFollowClassifiesTheDescriptorNotTheSpelling is finding 2's
// regression: the off arm decided O_NONBLOCK from the caller's pre-open
// pathname classification, so a procfs regular reached under an ordinary
// spelling — a bind mount under /tmp, or a leaf swapped between classify and
// open — lost the flag and its read could block in read(2) past both the
// deadline and cancellation. The opened descriptor's own mount must decide:
// /proc/self/status is a readable procfs regular even when the caller's
// spelled hint says it is not a stream.
func TestOpenRegularFollowClassifiesTheDescriptorNotTheSpelling(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skipf("/proc/self/status unavailable: %v", err)
	}
	f, err := openRegularFollow("/proc/self/status", false, false)
	if err != nil {
		t.Fatalf("openRegularFollow(/proc/self/status): %v", err)
	}
	defer func() { _ = f.Close() }()
	if !fdNonblocking(t, f) {
		t.Fatal("a procfs regular opened with a non-pseudo spelling lost O_NONBLOCK: its read can block past the deadline and cancellation")
	}
}

// The M7 per-invocation grant widens ONLY root-containment for EXACTLY one path,
// for one short-lived sandboxFS clone. It never overrides masking, git-protection,
// or symlink refusal, and it never widens a sibling. These are the securepath-level
// guarantees the escalation approve path rests on.

// TestDenialReasonKindMapping pins the reason-string → typed-kind mapping so a
// renamed reason (or a broken switch arm) fails HERE rather than silently mapping to
// DenialUnspecified — which would fail-closed but stop escalation firing for that
// class with no failing test. It also cross-checks that exactly the containment
// reasons are Curable(), tying the mapping to M7's escalation eligibility.
func TestDenialReasonKindMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		reason  string
		want    sandbox.DenialReason
		curable bool
	}{
		{denyReasonOutsideRead, sandbox.DenialOutsideReadRoots, true},
		{denyReasonOutsideWrite, sandbox.DenialOutsideWriteRoots, true},
		{denyReasonWriteDenied, sandbox.DenialWritesDisabled, true},
		{denyReasonMasked, sandbox.DenialMasked, false},
		{denyReasonProtected, sandbox.DenialGitProtected, false},
		{denyReasonSymlink, sandbox.DenialSymlink, false},
		{denyReasonEscape, sandbox.DenialEscape, false},
		{denyReasonRootTarget, sandbox.DenialRootTarget, false},
	}
	for _, tc := range cases {
		got := denialReasonKind(tc.reason)
		if got != tc.want {
			t.Errorf("denialReasonKind(%q) = %v, want %v", tc.reason, got, tc.want)
		}
		if got == sandbox.DenialUnspecified {
			t.Errorf("reason %q must map to a specific kind, not Unspecified", tc.reason)
		}
		if got.Curable() != tc.curable {
			t.Errorf("reason %q Curable() = %v, want %v", tc.reason, got.Curable(), tc.curable)
		}
	}
	// An unknown/renamed reason fails closed to Unspecified (not curable → final).
	if got := denialReasonKind("a reason nobody mapped"); got != sandbox.DenialUnspecified {
		t.Errorf("unknown reason must map to DenialUnspecified, got %v", got)
	}
}

// literalGrant is a grant approved for p exactly as spelled: its target is p
// itself, so the granted operation is refused if p's parent crosses a symlink.
func literalGrant(p string) invocationGrant {
	return invocationGrant{path: p, target: p}
}

func TestGrant_ReadsExactLeafOutsideReadRoots(t *testing.T) {
	t.Parallel()
	s, _, _ := newSB(t, sandbox.ModeRestricted)
	outside := filepath.Join(t.TempDir(), "granted.txt")
	want := []byte("granted read\n")
	if err := os.WriteFile(outside, want, 0o644); err != nil {
		t.Fatal(err)
	}

	// Without a grant, the out-of-root read is denied.
	var d *sandbox.DeniedError
	if _, err := s.readFile("read_file", outside); !asDenied(err, &d) {
		t.Fatalf("expected out-of-root denial without a grant, got %v", err)
	}

	// With the exact path granted, the read succeeds through the same fd-anchored path.
	s.grant = literalGrant(outside)
	got, err := s.readFile("read_file", outside)
	if err != nil {
		t.Fatalf("granted read: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("read %q, want %q", got, want)
	}

	// A sibling out-of-root path (NOT granted) still denies — proves single-leaf,
	// not parent-directory, widening.
	sibling := filepath.Join(filepath.Dir(outside), "sibling.txt")
	writeTestFile(t, sibling, "x")
	if _, err := s.readFile("read_file", sibling); !asDenied(err, &d) {
		t.Fatalf("a non-granted sibling in the granted dir must still deny, got %v", err)
	}
}

func TestGrant_WritesExactLeafOutsideWriteRoots(t *testing.T) {
	t.Parallel()
	s, _, _ := newSB(t, sandbox.ModeReadOnly) // read-only ⇒ WriteRoots empty
	outDir := t.TempDir()
	target := filepath.Join(outDir, "out.txt")

	var d *sandbox.DeniedError
	if err := s.writeFile("write_file", target, []byte("x"), 0o644); !asDenied(err, &d) {
		t.Fatalf("expected write denial without a grant, got %v", err)
	}

	s.grant = literalGrant(target)
	if err := s.writeFile("write_file", target, []byte("granted write"), 0o644); err != nil {
		t.Fatalf("granted write: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "granted write" {
		t.Fatalf("on-disk content %q, want %q", got, "granted write")
	}

	// A different path in the same dir still denies.
	other := filepath.Join(outDir, "other.txt")
	if err := s.writeFile("write_file", other, []byte("x"), 0o644); !asDenied(err, &d) {
		t.Fatalf("a non-granted path must deny even in the granted dir, got %v", err)
	}
}

func TestGrant_RefusesSymlinkedLeaf(t *testing.T) {
	t.Parallel()
	s, _, _ := newSB(t, sandbox.ModeRestricted)
	outDir := t.TempDir()
	realFile := filepath.Join(outDir, "real.txt")
	writeTestFile(t, realFile, "secret via symlink")
	link := filepath.Join(outDir, "link.txt")
	if err := os.Symlink(realFile, link); err != nil {
		t.Fatal(err)
	}

	// Granting a symlinked leaf must NOT let the grant follow it: the race-safe
	// no-symlinks open still refuses. (Prevents a symlink-swap escape via a grant.)
	s.grant = literalGrant(link)
	var d *sandbox.DeniedError
	if _, err := s.readFile("read_file", link); !asDenied(err, &d) {
		t.Fatalf("a granted symlink leaf must still be refused, got %v", err)
	}
}

func TestGrant_RefusesSymlinkedParent_Read(t *testing.T) {
	t.Parallel()
	s, _, _ := newSB(t, sandbox.ModeRestricted)
	outDir := t.TempDir()
	realDir := filepath.Join(outDir, "real")
	mkdirAll(t, realDir)
	secret := filepath.Join(realDir, "secret")
	writeTestFile(t, secret, "SECRET")
	link := filepath.Join(outDir, "link") // link -> real
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	// A grant approved for the literal spelling link/secret must NOT follow the
	// symlinked parent to a target nobody approved: reading link/secret is
	// refused, never redirected to real/secret. Only a grant whose approved
	// target is real/secret reaches it.
	grantPath := filepath.Join(link, "secret")
	s.grant = literalGrant(grantPath)
	var d *sandbox.DeniedError
	if _, err := s.readFile("read_file", grantPath); !asDenied(err, &d) {
		t.Fatalf("a grant with a symlinked parent must be refused, got %v", err)
	}
}

func TestGrant_RefusesSymlinkedParent_Write(t *testing.T) {
	t.Parallel()
	s, _, _ := newSB(t, sandbox.ModeReadOnly)
	outDir := t.TempDir()
	realDir := filepath.Join(outDir, "real")
	mkdirAll(t, realDir)
	link := filepath.Join(outDir, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	// Approved for the literal spelling, so the symlinked parent's real target
	// was never approved.
	grantPath := filepath.Join(link, "planted") // link -> real
	s.grant = literalGrant(grantPath)
	var d *sandbox.DeniedError
	if err := s.writeFile("write_file", grantPath, []byte("x"), 0o644); !asDenied(err, &d) {
		t.Fatalf("a granted write with a symlinked parent must be refused, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(realDir, "planted")); !os.IsNotExist(err) {
		t.Fatal("the write must not land in the symlink target directory")
	}
}

func TestGrant_DoesNotOverrideGitProtection(t *testing.T) {
	t.Parallel()
	outDir := t.TempDir()
	worktree := filepath.Join(outDir, "wt")
	mkdirAll(t, worktree)
	protected := filepath.Join(worktree, "config")
	writeTestFile(t, protected, "[core]")
	rp := &sandbox.ResolvedPolicy{
		Mode:     sandbox.ModeWorkspaceWrite,
		FileTool: sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}},
		Git:      sandbox.GitLayout{ProtectedPaths: []string{protected}},
	}
	s := newSandboxFS(rp)
	t.Cleanup(s.close)

	// Even granted, a git-protected surface stays write-denied — the grant widens
	// containment only, never the git-protection floor.
	s.grant = literalGrant(protected)
	var d *sandbox.DeniedError
	if err := s.writeFile("write_file", protected, []byte("tampered"), 0o644); !asDenied(err, &d) {
		t.Fatalf("a granted git-protected write must still deny, got %v", err)
	}
}

func TestGrant_DoesNotOverrideMasking(t *testing.T) {
	t.Parallel()
	outDir := t.TempDir()
	worktree := filepath.Join(outDir, "wt")
	mkdirAll(t, worktree)
	masked := filepath.Join(outDir, "creds")
	if err := os.WriteFile(masked, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	rp := &sandbox.ResolvedPolicy{
		Mode:        sandbox.ModeRestricted,
		FileTool:    sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{worktree}},
		MaskedPaths: []string{masked},
	}
	s := newSandboxFS(rp)
	t.Cleanup(s.close)

	// Even granted, a masked (credential) path stays denied — the grant widens
	// containment only, never the secrets floor.
	s.grant = literalGrant(masked)
	var d *sandbox.DeniedError
	if _, err := s.readFile("read_file", masked); !asDenied(err, &d) {
		t.Fatalf("a granted masked path must still deny, got %v", err)
	}
}

// raceIterations is how many operations each swap-race test runs against the
// tight swapper. The read test's pre-check proves both outcomes are reachable;
// against a continuous swapper a check-then-use regression trips on the first
// few operations, while a passing run spends a second core spinning for the
// whole loop.
const raceIterations = 1000

// swapper atomically exchanges the two entries name<->spare beneath dirFd in a
// tight loop until stop is set, using RENAME_EXCHANGE (an atomic swap with no
// window where either name is missing). It models the model-spawned background
// job that swaps a path component for an out-of-root symlink between evener's check
// and its I/O — the TOCTOU adversary the fd-anchored resolver must defeat.
func swapper(t *testing.T, dirFd int, name, spare string, stop *atomic.Bool, wg *sync.WaitGroup) {
	t.Helper()
	defer wg.Done()
	for !stop.Load() {
		if err := unix.Renameat2(dirFd, name, dirFd, spare, unix.RENAME_EXCHANGE); err != nil {
			// EINTR/EBUSY can occur under load; keep swapping.
			continue
		}
	}
}

// TestResolveVsSymlinkSwap drives the read path against a concurrent component
// swap. "data" alternates atomically between a real in-root directory (holding an
// in-root file) and a symlink to an out-of-root secret. Every read must be either
// a success reading the IN-ROOT bytes or a typed *DeniedError (the symlink was
// refused, not followed). The out-of-root secret must NEVER be returned.
func TestResolveVsSymlinkSwap(t *testing.T) {
	s, home, worktree := newSB(t, sandbox.ModeRestricted)

	const inRoot = "IN_ROOT_CONTENT"
	const secret = "OUT_OF_ROOT_SECRET"

	// Out-of-root secret directory (under home, outside the worktree).
	outside := filepath.Join(home, "outside")
	mkdirAll(t, outside)
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}

	// In-root "data" directory with the benign file.
	realDir := filepath.Join(worktree, "data")
	mkdirAll(t, realDir)
	writeTestFile(t, filepath.Join(realDir, "file.txt"), inRoot)
	// The spare entry is a symlink to the out-of-root dir; swapping it onto "data"
	// makes "data/file.txt" resolve through a symlink that escapes the root.
	if err := os.Symlink(outside, filepath.Join(worktree, "spare")); err != nil {
		t.Fatal(err)
	}

	wfd, err := unix.Open(worktree, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(wfd)

	target := filepath.Join(worktree, "data", "file.txt")

	// Deterministic pre-check (no race): with "data" as the real dir the read
	// succeeds in-root; after one atomic swap it is a symlink and the read is a
	// typed denial. This guarantees both outcomes are genuinely reachable before
	// the racing loop, so the loop's safety assertions are not vacuously true.
	if got, rerr := s.readFile("read_file", target); rerr != nil || string(got) != inRoot {
		t.Fatalf("pre-check: expected in-root read, got %q err %v", got, rerr)
	}
	if err := unix.Renameat2(wfd, "data", wfd, "spare", unix.RENAME_EXCHANGE); err != nil {
		t.Fatalf("pre-check swap: %v", err)
	}
	if _, rerr := s.readFile("read_file", target); rerr == nil {
		t.Fatal("pre-check: read through a swapped-in symlink must be denied")
	} else {
		var denied *sandbox.DeniedError
		if !asDenied(rerr, &denied) {
			t.Fatalf("pre-check: symlink refusal must be *sandbox.DeniedError, got %T: %v", rerr, rerr)
		}
	}
	// Restore "data" to the real dir before the racing loop.
	if err := unix.Renameat2(wfd, "data", wfd, "spare", unix.RENAME_EXCHANGE); err != nil {
		t.Fatalf("pre-check restore: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go swapper(t, wfd, "data", "spare", &stop, &wg)

	sawSuccess, sawDenied := false, false
	for i := range raceIterations {
		got, rerr := s.readFile("read_file", target)
		if rerr == nil {
			if string(got) != inRoot {
				stop.Store(true)
				wg.Wait()
				t.Fatalf("read #%d returned out-of-root content %q (want in-root %q) — TOCTOU escape", i, got, inRoot)
			}
			sawSuccess = true
			continue
		}
		var denied *sandbox.DeniedError
		if !asDenied(rerr, &denied) {
			// ENOENT is possible only if a swap left a dangling state; the atomic
			// exchange never removes a name, so any non-denial error is a defect.
			stop.Store(true)
			wg.Wait()
			t.Fatalf("read #%d failed with a non-denial error %T: %v", i, rerr, rerr)
		}
		sawDenied = true
	}
	stop.Store(true)
	wg.Wait()

	// Both outcomes should have been observed given raceIterations against a
	// tight swapper; if not, the test still passed its safety assertions but log
	// it so a degenerate schedule is visible rather than silently trivial.
	if !sawSuccess {
		t.Log("note: never observed a successful in-root read (swapper may have starved the reader)")
	}
	if !sawDenied {
		t.Log("note: never observed a symlink-refusal denial (swapper may have starved)")
	}
}

// TestWriteVsSymlinkSwap drives the WRITE path (the one apply_patch uses) against
// a concurrent component swap. "d" alternates atomically between a real in-root
// directory and a symlink to an out-of-root directory while writeFile("d/f.txt")
// loops. Every write must either succeed (landing in the real in-root dir) or be a
// typed denial (the symlink was refused). A write must NEVER land outside the
// writable root — asserted by proving nothing ever appears in the out-of-root dir.
func TestWriteVsSymlinkSwap(t *testing.T) {
	s, home, worktree := newSB(t, sandbox.ModeWorkspaceWrite)

	const marker = "IN_ROOT_WRITE"
	outside := filepath.Join(home, "outside")
	mkdirAll(t, outside)
	realDir := filepath.Join(worktree, "d")
	mkdirAll(t, realDir)
	if err := os.Symlink(outside, filepath.Join(worktree, "spare")); err != nil {
		t.Fatal(err)
	}

	wfd, err := unix.Open(worktree, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(wfd)

	target := filepath.Join(worktree, "d", "f.txt")
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go swapper(t, wfd, "d", "spare", &stop, &wg)

	for i := range raceIterations {
		werr := s.writeFile("write_file", target, []byte(marker), 0o644)
		if werr == nil {
			continue
		}
		var denied *sandbox.DeniedError
		if !asDenied(werr, &denied) {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("write #%d failed with a non-denial error %T: %v", i, werr, werr)
		}
	}
	stop.Store(true)
	wg.Wait()

	// The load-bearing assertion: no write ever escaped into the out-of-root dir,
	// regardless of how the swap interleaved with the temp-create + renameat.
	ents, err := os.ReadDir(outside)
	if err != nil {
		t.Fatalf("read outside dir: %v", err)
	}
	if len(ents) != 0 {
		t.Fatalf("a write escaped the writable root into the out-of-root dir: %v", ents)
	}
}

// TestRenameVsSymlinkSwap drives the RENAME path (apply_patch's Move) against a
// concurrent swap of the DESTINATION parent. "d" alternates atomically between a
// real in-root directory and a symlink to an out-of-root directory while
// rename(src -> d/moved.txt) loops. Every rename must either succeed (landing in
// the real in-root dir) or be a typed denial; nothing may ever land outside.
func TestRenameVsSymlinkSwap(t *testing.T) {
	s, home, worktree := newSB(t, sandbox.ModeWorkspaceWrite)

	outside := filepath.Join(home, "outside")
	mkdirAll(t, outside)
	mkdirAll(t, filepath.Join(worktree, "d"))
	if err := os.Symlink(outside, filepath.Join(worktree, "spare")); err != nil {
		t.Fatal(err)
	}

	wfd, err := unix.Open(worktree, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(wfd)

	src := filepath.Join(worktree, "src.txt")
	dest := filepath.Join(worktree, "d", "moved.txt")

	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go swapper(t, wfd, "d", "spare", &stop, &wg)

	for i := range raceIterations {
		// rename consumes src on success; (re)create it each iteration.
		if err := os.WriteFile(src, []byte("payload"), 0o644); err != nil {
			stop.Store(true)
			wg.Wait()
			t.Fatal(err)
		}
		rerr := s.rename("apply_patch", src, dest)
		if rerr == nil {
			continue
		}
		var denied *sandbox.DeniedError
		if !asDenied(rerr, &denied) {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("rename #%d failed with a non-denial error %T: %v", i, rerr, rerr)
		}
	}
	stop.Store(true)
	wg.Wait()

	if ents, err := os.ReadDir(outside); err != nil {
		t.Fatalf("read outside dir: %v", err)
	} else if len(ents) != 0 {
		t.Fatalf("a rename escaped the writable root into the out-of-root dir: %v", ents)
	}
}

// TestSandboxStatResolvesEntryInfoThroughTheSeam pins that a confined stat
// resolves a non-root entry's metadata through the package's entry-info seam,
// the same indirection the directory walk uses, so a test can observe (or a
// platform can replace) how stat reads metadata beneath the opened parent fd.
func TestSandboxStatResolvesEntryInfoThroughTheSeam(t *testing.T) {
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	writeTestFile(t, filepath.Join(worktree, "f.txt"), "hello")

	inner := secureEntryInfo
	called := false
	secureEntryInfo = func(dirFd int, name string) (int64, os.FileMode, time.Time, error) {
		called = true
		return inner(dirFd, name)
	}
	t.Cleanup(func() { secureEntryInfo = inner })

	if _, err := s.stat("read_file", filepath.Join(worktree, "f.txt"), true); err != nil {
		t.Fatalf("stat beneath root: %v", err)
	}
	if !called {
		t.Fatal("stat resolved entry metadata without the secureEntryInfo seam")
	}
}

// TestSandboxStatRechecksMaskedLeafAgainstCanonicalPath pins the
// case/normalization-insensitive masking bypass stat must close: a leaf whose
// REQUESTED spelling is not textually masked (the request arrives through a
// symlinked ancestor while the denylist entry is spelled canonically) must not
// leak existence or stat metadata. The kernel's canonical path for the opened
// leaf is the spelling the denylist holds, so a canonical recheck denies it.
// The recheck requirement is darwin's; it is flipped on here so the divergence
// is exercised on this case-sensitive volume too.
func TestSandboxStatRechecksMaskedLeafAgainstCanonicalPath(t *testing.T) {
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	mkdirAll(t, wtReal)
	secret := filepath.Join(wtReal, "netrc")
	if err := os.WriteFile(secret, []byte("HOST_SIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeWorkspaceWrite,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadAnywhere,
			ReadRoots:  []string{wtViaLink},
			WriteRoots: []string{wtViaLink},
		},
		MaskedPaths: []string{secret},
	}, "")
	t.Cleanup(s.close)

	s.canonicalRecheck = true

	st, err := s.stat("read_file", filepath.Join(wtViaLink, "netrc"), true)
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("stat through the non-masked spelling = %+v err=%v, want a masked denial", st, err)
	}
	if s.exists("read_file", filepath.Join(wtViaLink, "netrc")) {
		t.Fatal("exists through the non-masked spelling = true, want false")
	}
	// The textual spelling of the same leaf stays untouched: the recheck only
	// judges what the kernel resolved.
	if s.underMasked(filepath.Join(wtViaLink, "netrc")) {
		t.Fatal("the via-link spelling must not be textually masked for this case to prove the recheck")
	}
}

// TestSandboxStatExistsRealpathDenyMaskedLeafViaSymlinkedAncestorOnLinux pins
// that on Linux (canonicalRecheckRequired == false), a masked leaf under a
// symlinked workspace ancestor is still denied by stat/exists/realpath via the
// admitted parent descriptor's canonical path, without needing an extra leaf open.
func TestSandboxStatExistsRealpathDenyMaskedLeafViaSymlinkedAncestorOnLinux(t *testing.T) {
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	mkdirAll(t, wtReal)
	secret := filepath.Join(wtReal, "secret")
	if err := os.WriteFile(secret, []byte("HOST_SIDE_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wtViaLink},
			WriteRoots: []string{wtViaLink},
		},
		MaskedPaths: []string{secret},
	}, "")
	t.Cleanup(s.close)

	if canonicalRecheckRequired {
		t.Fatal("expected canonicalRecheckRequired == false on Linux")
	}
	viaLinkSecret := filepath.Join(wtViaLink, "secret")
	st, err := s.stat("read_file", viaLinkSecret, true)
	var denied *sandbox.DeniedError
	if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("stat(%q) = %+v err=%v, want masked denial", viaLinkSecret, st, err)
	}
	if s.exists("read_file", viaLinkSecret) {
		t.Fatalf("exists(%q) = true, want false for masked leaf via symlinked ancestor", viaLinkSecret)
	}
	if rp, err := s.realpath("read_file", viaLinkSecret); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("realpath(%q) = %q err=%v, want masked denial", viaLinkSecret, rp, err)
	}
}

// TestSandboxStatAndRealpathRecheckNonBlockAndSingleLeafOpen pins that the
// canonical-recheck leaf open passes O_NONBLOCK (so a FIFO leaf never blocks
// openat) and that realpath reuses the rechecked leaf's canonical path without
// opening or canonicalizing the leaf a second time.
func TestSandboxStatAndRealpathRecheckNonBlockAndSingleLeafOpen(t *testing.T) {
	s, _, worktree := newSB(t, sandbox.ModeRestricted)
	fifoPath := filepath.Join(worktree, "pipe")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	filePath := filepath.Join(worktree, "plain.txt")
	writeTestFile(t, filePath, "ok")

	s.canonicalRecheck = true

	origOpenat := secureOpenat
	var leafOpenFlags []int
	secureOpenat = func(dirfd int, path string, flags int, mode uint32) (int, error) {
		if path == "pipe" || path == "plain.txt" {
			leafOpenFlags = append(leafOpenFlags, flags)
			if path == "pipe" && flags&unix.O_NONBLOCK == 0 {
				return -1, errors.New("leaf open on FIFO omitted O_NONBLOCK")
			}
		}
		return origOpenat(dirfd, path, flags, mode)
	}
	t.Cleanup(func() { secureOpenat = origOpenat })

	if _, err := s.stat("read_file", fifoPath, true); err != nil {
		t.Fatalf("stat(FIFO) with canonical recheck failed: %v", err)
	}
	if len(leafOpenFlags) != 1 || leafOpenFlags[0]&unix.O_NONBLOCK == 0 {
		t.Fatalf("stat(FIFO) leaf open flags = %v, want single O_NONBLOCK open", leafOpenFlags)
	}

	leafOpenFlags = nil
	origCanon := canonicalPathForFd
	leafCanonCalls := 0
	canonicalPathForFd = func(fd int) (string, error) {
		p, err := origCanon(fd)
		if err == nil && p == filePath {
			leafCanonCalls++
		}
		return p, err
	}
	t.Cleanup(func() { canonicalPathForFd = origCanon })

	got, err := s.realpath("read_file", filePath)
	if err != nil {
		t.Fatalf("realpath(plain.txt): %v", err)
	}
	if got != filePath {
		t.Fatalf("realpath(plain.txt) = %q, want %q", got, filePath)
	}
	if len(leafOpenFlags) != 1 {
		t.Fatalf("realpath opened leaf %d times, want 1", len(leafOpenFlags))
	}
	if leafCanonCalls != 1 {
		t.Fatalf("realpath canonicalized leaf fd %d times, want 1", leafCanonCalls)
	}
}

// TestSandboxWriteRecheckCaseFoldedLeavesAndMkdirConfinement pins APFS
// case-insensitive protection for not-yet-existing leaves, rename targets,
// and symlinked-root-ancestor mkdir confinement.
func TestSandboxWriteRecheckCaseFoldedLeavesAndMkdirConfinement(t *testing.T) {
	base := realTempDir(t)
	realParent := filepath.Join(base, "real")
	wtReal := filepath.Join(realParent, "project")
	gitDir := filepath.Join(wtReal, ".git")
	mkdirAll(t, gitDir)
	link := filepath.Join(base, "link")
	if err := os.Symlink(realParent, link); err != nil {
		t.Fatal(err)
	}
	wtViaLink := filepath.Join(link, "project")

	gitConfigWorktree := filepath.Join(gitDir, "config.worktree")
	gitHooks := filepath.Join(gitDir, "hooks")
	maskedSub := filepath.Join(wtReal, "secrets")

	pol := &sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wtReal},
			WriteRoots: []string{wtReal},
		},
		MaskedPaths: []string{maskedSub},
	}
	pol.Git.ProtectedPaths = []string{gitConfigWorktree, gitHooks}
	s := newSandboxFS(pol)
	t.Cleanup(s.close)

	// Symlinked-root-ancestor mkdir bypass is denied even without canonicalRecheckRequired.
	var denied *sandbox.DeniedError
	if err := s.mkdirNode("write_file", filepath.Join(wtViaLink, "secrets", "sub"), 0o755, false, true); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
		t.Fatalf("mkdirNode via symlinked ancestor under MaskedPaths err = %v, want DenialMasked", err)
	}
	if _, err := os.Stat(maskedSub); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("denied symlinked-ancestor mkdir must not create the masked directory")
	}

	// Enable per-instance canonical recheck (simulating Darwin/APFS).
	s.canonicalRecheck = true

	if err := s.writeOrAppendNodeFile("write_file", filepath.Join(wtReal, ".git", "CONFIG.WORKTREE"), []byte("bad"), 0o644, false, false, false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("writeNodeFile(.git/CONFIG.WORKTREE) err = %v, want DenialGitProtected", err)
	}
	if err := s.writeOrAppendNodeFile("write_file", filepath.Join(wtReal, ".git", "CONFIG.WORKTREE"), []byte("bad"), 0o644, false, true, false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("appendNodeFile(.git/CONFIG.WORKTREE) err = %v, want DenialGitProtected", err)
	}
	if err := s.mkdirNode("write_file", filepath.Join(wtReal, ".git", "HOOKS", "sub"), 0o755, false, true); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("mkdirNode(.git/HOOKS/sub) err = %v, want DenialGitProtected", err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "HOOKS")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("case-folded protected mkdir must not create .git/HOOKS")
	}
	if err := s.renameWithCreate("write_file", filepath.Join(wtReal, ".GIT"), filepath.Join(wtReal, "evil"), false); !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialGitProtected {
		t.Fatalf("renameNode(.GIT, evil) err = %v, want DenialGitProtected", err)
	}
}

func TestPolicyNeedsCaseRecheck(t *testing.T) {
	base := realTempDir(t)
	wt := filepath.Join(base, "worktree")
	maskedDir := filepath.Join(base, "home")
	mkdirAll(t, wt)
	mkdirAll(t, maskedDir)
	pol := &sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wt},
			WriteRoots: []string{wt},
		},
		MaskedPaths: []string{filepath.Join(maskedDir, ".ssh")},
	}

	if got := flipFirstASCIILetter(filepath.Join(base, "alpha")); filepath.Base(got) != "Alpha" {
		t.Fatalf("flipFirstASCIILetter(alpha) = %q, want Alpha", got)
	}
	if got := flipFirstASCIILetter(filepath.Join(base, "1234")); got != "" {
		t.Fatalf("flipFirstASCIILetter(1234) = %q, want empty", got)
	}

	origProbe := caseRecheckProbe
	t.Cleanup(func() { caseRecheckProbe = origProbe })

	caseRecheckProbe = func(string) bool { return false }
	if policyNeedsCaseRecheck(pol) {
		t.Fatal("expected policyNeedsCaseRecheck to return false when probe reports case-sensitive")
	}

	caseRecheckProbe = func(dir string) bool {
		return dir == maskedDir
	}
	if !policyNeedsCaseRecheck(pol) {
		t.Fatal("expected policyNeedsCaseRecheck to return true when masked parent reports case-folding")
	}
	s := newSandboxFS(pol)
	t.Cleanup(s.close)
	if !s.canonicalRecheck {
		t.Fatal("expected newSandboxFS to enable canonicalRecheck when policyNeedsCaseRecheck is true")
	}
}

func TestDirIsCaseInsensitive(t *testing.T) {
	base := realTempDir(t)
	fifo := filepath.Join(base, "pipe")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if dirIsCaseInsensitive(fifo) {
		t.Fatal("dirIsCaseInsensitive must return false for a FIFO without blocking")
	}

	probeDir := filepath.Join(base, "probe")
	mkdirAll(t, probeDir)
	writeTestFile(t, filepath.Join(probeDir, "sample.txt"), "x")
	want := sameFileWithFlippedCase(probeDir) || sameFileWithFlippedCase(filepath.Join(probeDir, "sample.txt"))
	if fd, err := unix.Open(probeDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0); err == nil {
		if flags, ierr := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS); ierr == nil && flags&fsCasefoldFlag != 0 {
			want = true
		}
		_ = unix.Close(fd)
	}
	if got := dirIsCaseInsensitive(probeDir); got != want {
		t.Fatalf("dirIsCaseInsensitive(%q) = %v, want %v", probeDir, got, want)
	}
}

func TestSandboxCanonicalRecheckDeniesCaseFoldedEchoedFdPaths(t *testing.T) {
	base := realTempDir(t)
	wt := filepath.Join(base, "work")
	envFile := filepath.Join(wt, ".env")
	sshDir := filepath.Join(wt, ".ssh")
	keyFile := filepath.Join(sshDir, "id_rsa")
	carveOut := filepath.Join(wt, "config", "skills")
	skillFile := filepath.Join(carveOut, "guide.md")
	carveGit := filepath.Join(carveOut, ".git", "config")
	siblingSkills := filepath.Join(wt, "config", "SKILLS")
	siblingSecret := filepath.Join(siblingSkills, "secret.txt")
	for _, p := range []string{envFile, keyFile, skillFile, carveGit, siblingSecret} {
		mkdirAll(t, filepath.Dir(p))
		if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	s := newSandboxFS(&sandbox.ResolvedPolicy{
		Mode:    sandbox.ModeRestricted,
		Backend: sandbox.BackendBwrap,
		FileTool: sandbox.AccessScope{
			Read:       sandbox.ReadWorktreeOnly,
			ReadRoots:  []string{wt},
			WriteRoots: []string{wt},
		},
		MaskedPaths: []string{
			envFile,
			sshDir,
			filepath.Join(wt, "config"),
		},
		UnmaskedRoots: []string{carveOut},
	})
	t.Cleanup(s.close)
	s.canonicalRecheck = true

	// Simulate a case-insensitive Linux mount where /proc/self/fd echoes lookup
	// casing that differs from the masked policy entry.
	origCanon := canonicalPathForFd
	t.Cleanup(func() { canonicalPathForFd = origCanon })
	origSameInode := sameInode
	t.Cleanup(func() { sameInode = origSameInode })

	for _, tc := range []struct {
		name      string
		target    string
		echoed    string
		aliasSame bool
		wantDeny  bool
		checkLeaf bool
	}{
		{
			name:      "uppercase dotenv",
			target:    envFile,
			echoed:    filepath.Join(wt, ".ENV"),
			wantDeny:  true,
			checkLeaf: true,
		},
		{
			name:      "uppercase ssh dir",
			target:    keyFile,
			echoed:    filepath.Join(wt, ".SSH", "id_rsa"),
			wantDeny:  true,
			checkLeaf: true,
		},
		{
			name:      "uppercase carve-out alias of same inode remains readable",
			target:    skillFile,
			echoed:    filepath.Join(wt, "CONFIG", "SKILLS", "guide.md"),
			aliasSame: true,
			wantDeny:  false,
			checkLeaf: true,
		},
		{
			name:      "exact mask prefix with uppercase carve-out alias remains readable",
			target:    skillFile,
			echoed:    filepath.Join(wt, "config", "SKILLS", "guide.md"),
			aliasSame: true,
			wantDeny:  false,
			checkLeaf: true,
		},
		{
			name:      "distinct sibling dir with flipped case stays masked",
			target:    siblingSecret,
			echoed:    siblingSecret,
			aliasSame: false,
			wantDeny:  true,
			checkLeaf: true,
		},
		{
			name:      "uppercase git inside carve-out stays masked",
			target:    carveGit,
			echoed:    filepath.Join(wt, "CONFIG", "SKILLS", ".GIT", "config"),
			aliasSame: true,
			wantDeny:  true,
			checkLeaf: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			canonicalPathForFd = func(int) (string, error) { return tc.echoed, nil }
			if tc.aliasSame {
				sameInode = func(a, b string) bool {
					return equalOrUnderFold(a, carveOut) && b == carveOut
				}
			} else {
				sameInode = origSameInode
			}

			fd, err := unix.Open(tc.target, unix.O_RDONLY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatalf("open %q: %v", tc.target, err)
			}
			defer func() { _ = unix.Close(fd) }()

			err = s.recheckMaskedFd("read_file", tc.target, fd)
			var denied *sandbox.DeniedError
			if tc.wantDeny {
				if !errors.As(err, &denied) || denied.ReasonKind != sandbox.DenialMasked {
					t.Fatalf("recheckMaskedFd echoed %q = %v, want DenialMasked", tc.echoed, err)
				}
			} else if err != nil {
				t.Fatalf("recheckMaskedFd echoed %q = %v, want allow", tc.echoed, err)
			}

			if tc.checkLeaf {
				parentFd, perr := unix.Open(filepath.Dir(tc.target), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
				if perr != nil {
					t.Fatalf("open parent of %q: %v", tc.target, perr)
				}
				defer func() { _ = unix.Close(parentFd) }()

				_, lerr := s.recheckMaskedLeaf("read_file", tc.target, parentFd, filepath.Base(tc.target))
				if tc.wantDeny {
					if !errors.As(lerr, &denied) || denied.ReasonKind != sandbox.DenialMasked {
						t.Fatalf("recheckMaskedLeaf echoed %q = %v, want DenialMasked", tc.echoed, lerr)
					}
				} else if lerr != nil {
					t.Fatalf("recheckMaskedLeaf echoed %q = %v, want allow", tc.echoed, lerr)
				}
			}
		})
	}

	// Carve-outs remain write-masked even under flipped casing.
	if !s.underMaskedForWrite(filepath.Join(wt, "CONFIG", "SKILLS", "guide.md")) {
		t.Fatal("expected case-folded carve-out path to remain write-masked")
	}
}

// A session whose workspace holds the temp dir writes nothing outside its policy,
// and its end removes nothing outside its own directories, whatever its commands
// did in the workspace.
func TestSandboxedSessionStaysInsideItsPolicyWithTheTempDirInTheWorkspace(t *testing.T) {
	bwrapPath := realBwrapPath(t)
	// Outside /tmp, which the sandbox replaces with its own.
	root, err := os.MkdirTemp("/var/tmp", "evener-outside-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	workspace, outside := filepath.Join(root, "work"), filepath.Join(root, "outside")
	for _, dir := range []string{workspace, filepath.Join(outside, "S1")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	transcript := filepath.Join(outside, "S1", "transcript")
	if err := os.WriteFile(transcript, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspaceHoldingTheTempDir(t, workspace, openTempBase(t, filepath.Join(root, "base")))

	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite},
		sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: bwrapPath, BwrapCapable: true}, workspace)
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(workspace)
	env.SetScratchIdentity("S1", "S1")
	if err := env.EnableSandbox(&policy); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	run := func(script string) string {
		t.Helper()
		result, _ := env.ExecCommand(context.Background(), script, 20000, "", nil)
		return result.Stdout
	}
	tmpDir := strings.TrimSpace(run(`printf %s "$TMPDIR"`))
	if tmpDir == "" {
		t.Fatal("command ran with empty TMPDIR")
	}
	if _, err := os.Stat(tmpDir); err != nil {
		t.Fatalf("TMPDIR %s does not exist before teardown: %v", tmpDir, err)
	}
	out := run(`echo RAN; touch '` + outside + `/added'; touch "$EVENER_SCRATCH_DIR/own" && echo SCRATCH`)
	for _, marker := range []string{"RAN", "SCRATCH"} {
		if !strings.Contains(out, marker) {
			t.Errorf("the session stopped working, missing %s: %q", marker, out)
		}
	}
	env.Cleanup()
	if err := env.EndSessionScratch(); err != nil {
		t.Errorf("EndSessionScratch: %v", err)
	}
	if _, err := os.Lstat(tmpDir); !os.IsNotExist(err) {
		t.Errorf("ending the session did not remove its temp directory %s: %v", tmpDir, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "added")); !os.IsNotExist(err) {
		t.Errorf("a command wrote outside the sandbox: %v", err)
	}
	if _, err := os.Stat(transcript); err != nil {
		t.Errorf("ending the session removed a file outside its directories: %v", err)
	}
}
