package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testwait"
)

const processTripwire = 30 * time.Second

// TestEnableSandboxProvisionsSeatbeltBackend: EnableSandbox provisions the kernel
// wrapper for whichever backend resolved — bubblewrap on Linux, sandbox-exec
// (Seatbelt) on macOS — so a darwin-resolved Seatbelt policy attaches a real
// (non-nil) wrapper rather than failing closed. The darwin-resolved policy is
// built purely (no Mac needed) so the wiring is exercised on the Linux test host;
// the wrapper's actual sandbox-exec enforcement is validated live on paradise-park.
func TestEnableSandboxProvisionsSeatbeltBackend(t *testing.T) {
	home := t.TempDir()
	worktree := filepath.Join(home, "project")
	mkdirAll(t, worktree)
	darwin := sandbox.HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/usr/bin/sandbox-exec"}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted}, darwin, worktree)
	if err != nil {
		t.Fatalf("Resolve(darwin): %v", err)
	}
	if rp.Backend != sandbox.BackendSeatbelt {
		t.Fatalf("expected a seatbelt backend, got %v", rp.Backend)
	}
	env := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox on a seatbelt backend must provision, not refuse: %v", err)
	}
	if env.Sandbox == nil || env.Wrapper == nil {
		t.Errorf("a provisioned seatbelt env must have both Sandbox and Wrapper set, got Sandbox=%v Wrapper=%v", env.Sandbox, env.Wrapper)
	}
}

// TestEnableSandboxFileToolsReachOwnScratch is the kata g8q6 regression: the
// model's own file tools (write_file, read_file, …) must be able to use the SAME
// per-session scratch directory a spawned shell command reaches via
// $TMPDIR/$EVENER_SCRATCH_DIR, in every enforced mode. Before this fix,
// EnableSandbox provisioned the scratch dir for the kernel-wrapped
// spawned-process layer only (env_floor.go, bwrap.go, seatbelt.go all thread it
// through separately) — the in-process file-tool layer's ResolvedPolicy.FileTool
// never carried it, so a model that wrote there (rather than guessing a literal,
// always-denied "/tmp/...") was denied too.
func TestEnableSandboxFileToolsReachOwnScratch(t *testing.T) {
	for _, mode := range []sandbox.Mode{sandbox.ModeReadOnly, sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			home := t.TempDir()
			worktree := filepath.Join(home, "project")
			mkdirAll(t, worktree)
			host := sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, host, worktree)
			if err != nil {
				t.Fatalf("Resolve(%v): %v", mode, err)
			}
			env := NewLocalExecutionEnvironment(worktree)
			t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
			if err := env.EnableSandbox(&rp); err != nil {
				t.Fatalf("EnableSandbox(%v): %v", mode, err)
			}

			target := filepath.Join(env.Wrapper.ScratchDir(), "scratch.txt")
			if _, err := env.WriteFile(target, "hello scratch\n"); err != nil {
				t.Fatalf("%v: write_file into the session's own scratch dir should succeed: %v", mode, err)
			}
			got, err := env.ReadFile(target, nil, nil)
			if err != nil || !strings.Contains(got, "hello scratch") {
				t.Fatalf("%v: read_file of the just-written scratch file failed: got %q err %v", mode, got, err)
			}
		})
	}
}

// TestWithWorkingDirectoryReRootDivergentFailureNilsBoth: when the Sandbox re-root
// succeeds but the Wrapper re-root fails (or vice versa), the child must NOT be
// left half-confined — BOTH Sandbox and Wrapper are nil'd and the sticky error is
// recorded. Uses a valid Resolve-produced Sandbox (re-roots fine) alongside a
// wrapper built from an inputs-less literal (cannot re-root), so the two re-roots
// diverge instead of failing identically.
func TestWithWorkingDirectoryReRootDivergentFailureNilsBoth(t *testing.T) {
	laneA, laneB, home := twoLanes(t)
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite) // re-roots fine
	w, err := sandbox.NewWrapper(
		sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite, Backend: sandbox.BackendBwrap},
		"/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	env.Wrapper = w // inputs-less literal → cannot re-root

	child := env.WithWorkingDirectory(laneB)
	if child.SandboxReRootError() == nil {
		t.Fatal("a divergent re-root must record a sticky SandboxReRootError()")
	}
	if child.Sandbox != nil {
		t.Errorf("a half-failed re-root must nil the Sandbox too (no half-confined child), got %+v", child.Sandbox)
	}
	if child.Wrapper != nil {
		t.Errorf("a failed wrapper re-root must leave Wrapper nil, got %+v", child.Wrapper)
	}
}

// TestEnableSandboxErrorLeavesUnsandboxed: when wrapper construction fails,
// EnableSandbox must leave the env unsandboxed (nil Sandbox/Wrapper) rather than
// keeping a prior policy, while retaining the tmp a prior call owned for manual
// cleanup.
func TestEnableSandboxErrorLeavesUnsandboxed(t *testing.T) {
	laneA, _, home := twoLanes(t)
	env := NewLocalExecutionEnvironment(laneA)

	// A prior, valid sandbox state that the failing call must tear down.
	priorRP := resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)
	if err := env.EnableSandbox(priorRP); err != nil {
		t.Fatalf("prior EnableSandbox: %v", err)
	}
	priorTmp := env.Wrapper.ScratchDir()
	t.Cleanup(func() { _ = os.RemoveAll(priorTmp) })
	if _, err := os.Stat(priorTmp); err != nil {
		t.Fatalf("prior session tmp must exist: %v", err)
	}

	// A host that is bwrap-capable but has NO resolved bwrap path → Backend is bwrap
	// yet HostBwrapPath() is "", so NewWrapper fails on the non-absolute path.
	net := true
	badFacts := sandbox.HostFacts{OS: "linux", Home: home, BwrapCapable: true, BwrapPath: ""}
	badRP, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}, badFacts, laneA)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if err := env.EnableSandbox(&badRP); err == nil {
		t.Fatal("EnableSandbox with an unbuildable wrapper must return an error")
	}
	if env.Sandbox != nil || env.Wrapper != nil {
		t.Errorf("a failed EnableSandbox must leave the env unsandboxed, got Sandbox=%v Wrapper=%v", env.Sandbox, env.Wrapper)
	}
	if _, err := os.Stat(priorTmp); err != nil {
		t.Errorf("a failed EnableSandbox must retain the prior owned tmp, stat err = %v", err)
	}
}

// TestPolicyReplaceRebuildsSandboxFS: replacing the sandbox policy (EnableSandbox
// or UseControlPolicy) must invalidate the lazily-built, fd-anchored file-tool
// layer so the next file tool rebuilds it against the NEW policy — a stale sbfs
// would keep enforcing the OLD roots.
func TestPolicyReplaceRebuildsSandboxFS(t *testing.T) {
	t.Run("EnableSandbox", func(t *testing.T) {
		laneA, laneB, home := twoLanes(t)
		env := NewLocalExecutionEnvironment(laneA)
		env.Sandbox = resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)
		// sandbox() acquires the layer before returning it, and a layer closes
		// only on the release that drains it; both of the ones this subtest takes
		// go back, or their root descriptors stay open for the rest of the run.
		first := env.sandbox()
		if first == nil {
			t.Fatal("an enforced policy must build a sandboxFS")
		}
		defer first.release()
		rp2 := resolvedAt(t, home, laneB, sandbox.ModeWorkspaceWrite)
		if err := env.EnableSandbox(rp2); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
		t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
		second := env.sandbox()
		if second == nil || second == first {
			t.Errorf("EnableSandbox must rebuild the fd layer, got rebuilt=%v", second != nil && second != first)
		}
		defer second.release()
		// Not a pointer-identity check against rp2: sandbox() folds the concrete
		// scratch dir into its OWN copy of the policy (WithSessionScratch), so the
		// rebuilt sandboxFS legitimately carries a policy value distinct from rp2 —
		// what must hold is that it reflects lane B (the new policy), not lane A
		// (the stale one).
		if second != nil && second.policy.Git.WorktreeRoot != rp2.Git.WorktreeRoot {
			t.Errorf("rebuilt sandboxFS must reflect the new policy: worktree = %q, want %q", second.policy.Git.WorktreeRoot, rp2.Git.WorktreeRoot)
		}
	})

	t.Run("UseControlPolicy", func(t *testing.T) {
		base := t.TempDir()
		home := t.TempDir()
		main := filepath.Join(base, "repo")
		gittest.Run(t, base, "init", "-q", "repo")
		gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
		main = evalSym(t, main)

		env := NewLocalExecutionEnvironment(main)
		env.Sandbox = resolvedAt(t, home, main, sandbox.ModeWorkspaceWrite)
		first := env.sandbox()
		if first == nil {
			t.Fatal("an enforced policy must build a sandboxFS")
		}
		defer first.release()
		if err := env.UseControlPolicy(main); err != nil {
			t.Fatalf("UseControlPolicy: %v", err)
		}
		second := env.sandbox()
		if second == nil || second == first {
			t.Errorf("UseControlPolicy must rebuild the fd layer, got rebuilt=%v", second != nil && second != first)
		}
		defer second.release()
		if second != nil && second.policy != env.Sandbox {
			t.Error("rebuilt sandboxFS must reflect the control policy")
		}
	})
}

// A main repository that holds the session's scratch directory cannot be given
// to a worktree operation: its commands would be able to write there.
func TestUseControlPolicyReportsAWrapperItCannotBuild(t *testing.T) {
	base, home := evalSym(t, t.TempDir()), t.TempDir()
	main, lane := filepath.Join(base, "repo"), filepath.Join(base, "lane")
	gittest.Run(t, base, "init", "-q", "repo")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, main, "worktree", "add", "-q", lane)
	scratch := filepath.Join(main, "scratch")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}

	env := NewLocalExecutionEnvironment(lane)
	env.Sandbox = resolvedAt(t, home, lane, sandbox.ModeWorkspaceWrite)
	wrapper, err := sandbox.NewWrapper(*env.Sandbox, env.Sandbox.HostBwrapPath(), sandbox.SessionDirs{Scratch: scratch})
	if err != nil {
		t.Fatalf("NewWrapper for the worktree: %v", err)
	}
	env.Wrapper = wrapper
	if err := env.UseControlPolicy(main); err == nil {
		t.Fatal("UseControlPolicy accepted a repository that holds the session's scratch directory")
	}
}

// TestCleanupRetainsOwnedTmpAfterChildGrace: a tracked child's TMPDIR/caches point
// into the owned session tmp (via ApplyEnvFloor), so Cleanup must retain that tmp
// until AFTER the SIGTERM + grace + SIGKILL sequence — not remove it while the
// child is shutting down. The child records, on SIGTERM, whether the watched dir
// still exists; the sentinel proves the tmp was alive when the child was signaled.
func TestCleanupRetainsOwnedTmpAfterChildGrace(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash required")
	}
	dir := t.TempDir()
	tmp, err := sandbox.NewSessionScratch("")
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	env := NewLocalExecutionEnvironment(dir)
	env.ownedScratch = tmp
	// Cleanup escalates to SIGKILL a fixed grace after the SIGTERM, so a child
	// the host has not scheduled by then dies before its trap can record what it
	// saw. Awaiting the exit inside Terminate holds the escalation behind the
	// child's own shutdown, leaving the ordering in Cleanup as the only thing the
	// sentinel below can be reporting on.
	env.commandFactory = awaitedTerminationFactory{}
	sentinel := filepath.Join(dir, "tmp-was-present")
	ready := filepath.Join(dir, "trap-installed")

	// Publish readiness after starting the sleeper and installing the trap. Bash
	// can defer TERM during asynchronous child startup, so no fork may remain
	// between READY and wait: readiness must cover the entire signal setup.
	script := `sleep 300 &
trap 'if [ -d "$WATCH" ]; then : > "$SENTINEL"; fi; exit 0' TERM
: > "$READY"
wait`
	h, err := env.StreamCommand(context.Background(), script, dir,
		map[string]string{"WATCH": tmp.Dir, "SENTINEL": sentinel, "READY": ready}, io.Discard)
	if err != nil {
		t.Fatalf("StreamCommand: %v", err)
	}

	// The awaited Terminate blocks Cleanup until the child exits, and the child is
	// reaped only here, so the reaper has to be running before Cleanup is called.
	exited := make(chan int, 1)
	go func() {
		code, _ := h.Wait()
		exited <- code
	}()

	testwait.Until(t, "the child to signal trap readiness", func() bool {
		select {
		case code := <-exited:
			t.Fatalf("child exited (code %d) before signaling trap readiness", code)
		default:
		}
		_, err := os.Stat(ready)
		return err == nil
	})

	env.Cleanup()

	select {
	case code := <-exited:
		// The trap ends in `exit 0`; anything else means the child died on a signal
		// with its handler unfinished, which says nothing about the tmp's lifetime.
		if code != 0 {
			t.Fatalf("child exited %d instead of completing its TERM trap, so its observation of the owned tmp never happened", code)
		}
	case <-time.After(processTripwire):
		t.Fatal("child never exited after Cleanup's SIGTERM/grace/SIGKILL sequence")
	}

	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("Cleanup disposed the owned tmp before signaling the child (TMPDIR pulled out from under graceful shutdown): sentinel missing, stat err = %v", err)
	}
	if _, err := os.Stat(tmp.Dir); err != nil {
		t.Errorf("Cleanup must retain the owned tmp after the grace, stat err = %v", err)
	}
	if err := env.ownedScratch.Cleanup(); err != nil {
		t.Fatalf("manual scratch cleanup: %v", err)
	}
	if _, err := os.Stat(tmp.Dir); !os.IsNotExist(err) {
		t.Errorf("manual scratch cleanup must remove the owned tmp, stat err = %v", err)
	}
}

// awaitedTerminationFactory hands out real shell runtimes whose Terminate
// returns only once the signalled child has exited. A test that needs to see
// what a child did while it was shutting down installs it so Cleanup's SIGKILL
// escalation cannot land mid-shutdown on a loaded host.
type awaitedTerminationFactory struct{}

func (awaitedTerminationFactory) Shell(command string) commandRuntime {
	return &awaitedTerminationRuntime{
		commandRuntime: systemCommandRuntimeFactory{}.Shell(command),
		exited:         make(chan struct{}),
	}
}

func (awaitedTerminationFactory) Argv(name string, args ...string) commandRuntime {
	return systemCommandRuntimeFactory{}.Argv(name, args...)
}

type awaitedTerminationRuntime struct {
	commandRuntime
	exited chan struct{}
	once   sync.Once
}

func (r *awaitedTerminationRuntime) Wait() error {
	err := r.commandRuntime.Wait()
	r.once.Do(func() { close(r.exited) })
	return err
}

// Terminate signals as the system runtime does, then waits out the child's
// shutdown. The reaper (StreamHandle.Wait) has to be running on another
// goroutine for the exit to be observed here.
func (r *awaitedTerminationRuntime) Terminate() {
	r.commandRuntime.Terminate()
	timer := time.NewTimer(processTripwire)
	defer timer.Stop()
	select {
	case <-r.exited:
	case <-timer.C:
	}
}

// TestEnableSandboxWriteBlockedOffConfinesFileTools is the enforcement half of
// the degraded read-only delegate: on a host with no sandbox backend, a
// write-blocked OFF policy still builds the in-process file-tool layer, so a
// write the delegate attempts through write_file/edit_file is REFUSED with a
// typed denial and never reaches the disk. Reads stay open and the delegate's own
// session scratch stays writable — the whole point of degrading rather than
// refusing the spawn. No kernel wrapper is built (there is no backend), which is
// the residual gap the delegate and its parent are told about.
func TestEnableSandboxWriteBlockedOffConfinesFileTools(t *testing.T) {
	home := realTempDir(t)
	worktree := filepath.Join(home, "project")
	mkdirAll(t, worktree)
	env := writeBlockedOffEnv(t, home, worktree)
	if env.Wrapper != nil {
		t.Fatalf("a host with no backend must build no kernel wrapper, got %+v", env.Wrapper)
	}
	confined := env.sandbox()
	if confined == nil {
		t.Fatal("a write-blocked policy must build the file-tool enforcement layer")
	}
	defer confined.release()

	// A write into the workspace is refused and lands nothing.
	target := filepath.Join(worktree, "deliverable.md")
	writeTestFile(t, target, "the parent's work\n")
	newFile := filepath.Join(worktree, "new.txt")
	_, werr := env.WriteFile(newFile, "clobber")
	mustDenied(t, werr, "write_file under a degraded read-only delegate")
	if _, err := os.Stat(newFile); err == nil {
		t.Error("a denied write_file must not create the file")
	}
	_, eerr := env.EditFile(target, "the parent's work", "destroyed", false)
	mustDenied(t, eerr, "edit_file under a degraded read-only delegate")
	if got, _ := os.ReadFile(target); string(got) != "the parent's work\n" {
		t.Errorf("a denied edit_file mutated the file: %q", got)
	}

	// Reads stay open: the delegate keeps the capability it was spawned for.
	got, err := env.ReadFile(target, nil, nil)
	if err != nil || !strings.Contains(got, "the parent's work") {
		t.Fatalf("a degraded read-only delegate must still read: got %q err %v", got, err)
	}

	// The file tools reach the same directory a shell command gets as
	// $EVENER_SCRATCH_DIR.
	scratch := env.SessionScratchDir()
	if scratch == "" {
		t.Fatal("a write-blocked env must provision a session scratch dir to write into")
	}
	note := filepath.Join(scratch, "findings.md")
	if _, err := env.WriteFile(note, "what I found\n"); err != nil {
		t.Fatalf("write_file into the delegate's own scratch dir must succeed: %v", err)
	}
	if back, err := env.ReadFile(note, nil, nil); err != nil || !strings.Contains(back, "what I found") {
		t.Fatalf("read_file of the just-written scratch file failed: got %q err %v", back, err)
	}

	// One scratch dir, both layers: the shell's $EVENER_SCRATCH_DIR must be the
	// SAME directory the file tools may write, or the delegate's own prompt would
	// name a path half its tools cannot use. $TMPDIR is the temp directory.
	shell := envToMap(env.commandEnvironment(nil))
	if shell["EVENER_SCRATCH_DIR"] != scratch || shell["TMPDIR"] == scratch || shell["TMPDIR"] != env.sessionTmpPath() {
		t.Errorf("shell scratch/temp vars = %q/%q, want %q/%q",
			shell["EVENER_SCRATCH_DIR"], shell["TMPDIR"], scratch, env.sessionTmpPath())
	}
}

// TestWriteBlockedOffMasksCredentialPaths: the degraded box's reads are "anywhere
// MINUS the denylist", the same set every confining mode masks. Without the
// denylist a read-only delegate — the one shape that runs with no shell at all,
// so the file tools are its whole surface — would read ~/.ssh and evener's own
// environment out of /proc.
func TestWriteBlockedOffMasksCredentialPaths(t *testing.T) {
	home := realTempDir(t)
	worktree := filepath.Join(home, "project")
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	mkdirAll(t, worktree)
	secret := filepath.Join(home, ".ssh", "id_rsa")
	if err := os.WriteFile(secret, []byte("PRIVATE KEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := writeBlockedOffEnv(t, home, worktree)

	_, err := env.ReadFile(secret, nil, nil)
	mustDenied(t, err, "read_file of a credential path under a degraded read-only delegate")
	if _, err := env.ReadFile(fmt.Sprintf("/proc/%d/environ", os.Getpid()), nil, nil); err == nil {
		t.Error("read_file of evener's own /proc environ must be denied (it holds the provider API key)")
	}
	// A non-masked path outside the worktree still reads: the mode is anywhere
	// MINUS the denylist, not worktree-only.
	sibling := filepath.Join(home, "notes.txt")
	writeTestFile(t, sibling, "ordinary\n")
	if got, err := env.ReadFile(sibling, nil, nil); err != nil || !strings.Contains(got, "ordinary") {
		t.Fatalf("an ordinary out-of-worktree read must still work: got %q err %v", got, err)
	}
}

// TestReadsThroughSymlinkedWorkspaceRoot: a workspace reached through a symlinked
// ancestor (a bind-mounted link, a symlinked checkout, macOS /tmp) must stay
// readable. The file-tool layer anchors an in-worktree read at the worktree's own
// fd, which tolerates that ancestor while still refusing a symlink component
// INSIDE the worktree. Both shapes with no write root are covered: the degraded
// box, and the enforced read-only box that has always had the same gap.
//
// The root is deliberately NOT canonicalized here — resolving it in the test is
// what hid this in the first place.
func TestReadsThroughSymlinkedWorkspaceRoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, home, worktree string) *LocalExecutionEnvironment
	}{
		{name: "degraded", build: writeBlockedOffEnv},
		{name: "enforced-read-only", build: func(t *testing.T, home, worktree string) *LocalExecutionEnvironment {
			t.Helper()
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = resolvePolicy(t, sandbox.ModeReadOnly, home, worktree)
			t.Cleanup(env.Cleanup)
			return env
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := realTempDir(t)
			target := filepath.Join(home, "real")
			mkdirAll(t, filepath.Join(target, "sub"))
			// The session's working directory IS the symlink.
			worktree := filepath.Join(home, "link")
			if err := os.Symlink(target, worktree); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(target, "README.md"), "hello\n")
			writeTestFile(t, filepath.Join(target, "sub", "deep.txt"), "nested\n")
			env := tc.build(t, home, worktree)

			got, err := env.ReadFile(filepath.Join(worktree, "README.md"), nil, nil)
			if err != nil || !strings.Contains(got, "hello") {
				t.Fatalf("read through a symlinked workspace root: got %q err %v", got, err)
			}
			if got, err := env.ReadFile(filepath.Join(worktree, "sub", "deep.txt"), nil, nil); err != nil || !strings.Contains(got, "nested") {
				t.Fatalf("nested read through a symlinked workspace root: got %q err %v", got, err)
			}
			entries, err := env.ListDirectory(worktree, 1)
			if err != nil || len(entries) == 0 {
				t.Fatalf("list_dir through a symlinked workspace root: %d entries, err %v", len(entries), err)
			}
			matches, err := env.Glob(context.Background(), "*.md", worktree)
			if err != nil || len(matches) == 0 {
				t.Fatalf("glob through a symlinked workspace root: %v err %v", matches, err)
			}

			// The anchor tolerates the ancestor only. A write is still denied, and a
			// symlink INSIDE the worktree is still refused (the same refusal every
			// enforced mode makes).
			if _, err := env.WriteFile(filepath.Join(worktree, "new.txt"), "nope"); err == nil {
				t.Error("the read anchor must not make the workspace writable")
			}
			if err := os.Symlink(filepath.Join(target, "sub"), filepath.Join(target, "inner")); err != nil {
				t.Fatal(err)
			}
			if _, err := env.ReadFile(filepath.Join(worktree, "inner", "deep.txt"), nil, nil); err == nil {
				t.Error("a symlink component inside the worktree must still be refused")
			}
		})
	}
}

// writeBlockedOffEnv builds the degraded read-only delegate's environment through
// the real EnableSandbox path: a resolved write-blocked off policy on a host with
// no sandbox backend.
func writeBlockedOffEnv(t *testing.T, home, worktree string) *LocalExecutionEnvironment {
	t.Helper()
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeOff, WriteBlocked: true},
		sandbox.HostFacts{OS: "linux", Home: home}, worktree)
	if err != nil {
		t.Fatalf("Resolve(write-blocked off): %v", err)
	}
	env := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(func() { env.Cleanup(); env.DisposeSandboxScratch() })
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox(write-blocked off): %v", err)
	}
	return env
}

// An unsandboxed environment mints its session scratch lazily, on the first
// command environment it builds, and a sandboxed one owns the scratch
// EnableSandbox provisioned; only a session's Cleanup ever releases either. So
// a launch that provisioned an environment and then failed before any session
// adopted it has to drop both, lease and directory together, and has to be
// able to say so more than once — several failure paths can run on the way
// out.
func TestDisposeUnadoptedScratchDropsBothVariantsAndRepeats(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { env.Cleanup(); env.DisposeSessionScratch() })

	// Building the environment for a command is what mints the unsandboxed one.
	_ = env.commandEnvironment(nil)
	unsandboxed := env.SessionScratchDir()
	if unsandboxed == "" {
		t.Fatal("an unsandboxed env minted no session scratch, so there is nothing to dispose")
	}
	if err := env.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	owned := env.SessionScratchDir()
	if owned == "" || owned == unsandboxed {
		t.Fatalf("owned scratch = %q, want one of its own beside the unsandboxed %q", owned, unsandboxed)
	}

	_ = env.DisposeSessionScratch()
	_ = env.DisposeSessionScratch()

	for name, dir := range map[string]string{"unsandboxed": unsandboxed, "owned": owned} {
		// The lease lives inside the directory, so it goes with it.
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s scratch %s survived disposal: stat err = %v", name, dir, err)
		}
	}
	if got := env.SessionScratchDir(); got != "" {
		t.Errorf("SessionScratchDir = %q after disposal, want none", got)
	}
}

// A session swapping environments moves the scratch between two environment
// objects while a child sharing one of them renders its scratch path (the
// session prompt's SessionScratchDir). The sandboxed kind's field has to be
// guarded like the unsandboxed one, or the swap and the render race.
func TestAdoptSessionScratchDoesNotRaceAReaderOfTheSharedEnvironment(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { env.Cleanup(); env.DisposeSessionScratch() })
	// Write-blocked off: an owned scratch with no kernel wrapper, so the reader
	// goes through the owned field rather than the wrapper's copy of the path.
	if err := env.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	clone := env.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })

	stop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stop:
				return
			default:
				_ = env.SessionScratchDir()
			}
		}
	}()
	for range 200 {
		clone.AdoptSessionScratch(env)
		env.AdoptSessionScratch(clone)
	}
	close(stop)
	<-readerDone
}

// readConfinedEnvAt builds a file-tool-confined env with no kernel wrapper
// rooted at worktree — the one shape whose effective scratch path comes from
// the fields AdoptSessionScratch moves — whose reads are confined to the
// worktree and its own session scratch, so a probe's read half can fail as
// well as its write half.
func readConfinedEnvAt(t *testing.T, worktree string) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(func() { env.Cleanup(); env.DisposeSessionScratch() })
	env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:         sandbox.ModeOff,
		WriteBlocked: true,
		FileTool:     sandbox.AccessScope{Read: sandbox.ReadWorktreeOnly, ReadRoots: []string{worktree}},
	}
	tmp, err := env.newSessionScratch(nil, "", "", "")
	if err != nil {
		t.Fatalf("newSessionScratch: %v", err)
	}
	env.setOwnedScratch(tmp)
	return env
}

// wrapperConfinedEnvAt builds a file-tool-confined env with a kernel wrapper
// (a bwrap-capable host, resolved hermetically; the binary is never spawned)
// rooted at worktree, the shape whose scratch path reads through the wrapper.
func wrapperConfinedEnvAt(t *testing.T, worktree string) *LocalExecutionEnvironment {
	t.Helper()
	host := sandbox.HostFacts{OS: "linux", Home: filepath.Dir(worktree), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, host, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := NewLocalExecutionEnvironment(worktree)
	t.Cleanup(func() { env.Cleanup(); env.DisposeSessionScratch() })
	if err := env.EnableSandbox(&rp); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if env.KernelWrapper() == nil {
		t.Fatal("EnableSandbox attached no kernel wrapper")
	}
	return env
}

// assertFileToolsShareTheShellScratch has a shell command write into the env's
// $EVENER_SCRATCH_DIR and checks the file tools read that file back and can
// write beside it: the two must name the same directory.
func assertFileToolsShareTheShellScratch(t *testing.T, env *LocalExecutionEnvironment) {
	t.Helper()
	if _, err := env.ExecCommand(context.Background(), `printf shell > "$EVENER_SCRATCH_DIR/probe"`, int(processTripwire.Milliseconds()), "", nil); err != nil {
		t.Fatalf("shell write into the scratch: %v", err)
	}
	scratch := env.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the env reports no scratch after a shell command")
	}
	if got, err := env.ReadFile(filepath.Join(scratch, "probe"), nil, nil); err != nil || !strings.Contains(got, "shell") {
		t.Errorf("read_file of the shell's probe in %s: got %q err %v; the file tools do not reach the scratch the shell writes to", scratch, got, err)
	}
	if _, err := env.WriteFile(filepath.Join(scratch, "tool.txt"), "tool\n"); err != nil {
		t.Errorf("write_file into %s: %v; the file tools do not reach the scratch the shell writes to", scratch, err)
	}
}

// The file-tool enforcement layer folds the session scratch into its grants
// when it is built. A session's environment swap moves the scratch between
// environment objects after that: the clone the session lands on gains one it
// had none of, and the environment it left mints a fresh one for whoever
// still shares it. A layer built before the move keeps granting the old path
// (or none), so the file tools and the shell would name different scratch
// directories; the layer has to follow the effective path like the
// unsandboxed scratch layer already does.
func TestFileToolLayerFollowsTheScratchAcrossAdoption(t *testing.T) {
	t.Run("environment that adopts", func(t *testing.T) {
		from := readConfinedEnvAt(t, t.TempDir())
		// A confined env that owns no scratch (its own was disposed) builds its
		// layer with no scratch at all.
		to := readConfinedEnvAt(t, t.TempDir())
		to.DisposeSandboxScratch()
		if _, err := to.ReadFile(filepath.Join(to.RootDir, "missing"), nil, nil); err == nil {
			t.Fatal("reading a missing file succeeded")
		}

		to.AdoptSessionScratch(from)

		assertFileToolsShareTheShellScratch(t, to)
	})
	t.Run("environment that was left", func(t *testing.T) {
		from := readConfinedEnvAt(t, t.TempDir())
		// A file tool builds the layer around the scratch the env owns now.
		if _, err := from.WriteFile(filepath.Join(from.SessionScratchDir(), "before.txt"), "before\n"); err != nil {
			t.Fatalf("write_file into the owned scratch: %v", err)
		}
		to := from.WithWorkingDirectory(t.TempDir())
		t.Cleanup(func() { _ = to.DisposeSessionScratch() })

		to.AdoptSessionScratch(from)

		// The env that was left mints a fresh scratch for its next command.
		assertFileToolsShareTheShellScratch(t, from)
	})
}

// A swap moving the scratch while a file tool on the shared environment is
// mid-operation must stay race-free: the layer the operation holds is never
// closed under it, and every cache field is read and written under the lock.
func TestAdoptSessionScratchDoesNotRaceAFileToolOnTheSharedEnvironment(t *testing.T) {
	from := readConfinedEnvAt(t, t.TempDir())
	to := from.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = to.DisposeSessionScratch() })

	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-stop:
				return
			default:
				// The scratch may be mid-move: a refusal is the expected outcome
				// then, and only the absence of a race is under test.
				_, _ = from.WriteFile(filepath.Join(from.SessionScratchDir(), "racing.txt"), "x\n")
			}
		}
	}()
	for range 200 {
		to.AdoptSessionScratch(from)
		from.AdoptSessionScratch(to)
	}
	close(stop)
	<-writerDone

	assertFileToolsShareTheShellScratch(t, from)
}

// retiredLayerFootprint reports how many replaced layers env still holds and
// how many root descriptors they keep open between them.
func retiredLayerFootprint(e *LocalExecutionEnvironment) (layers, fds int) {
	e.sbMu.Lock()
	defer e.sbMu.Unlock()
	for _, layer := range e.retiredFS {
		layer.mu.Lock()
		fds += len(layer.rootFds)
		layer.mu.Unlock()
	}
	return len(e.retiredFS), fds
}

// A session that enters and exits worktrees repeatedly moves its scratch on
// every swap, and a file tool in between rebuilds the layer each time. A
// replaced layer stays open only while an operation still holds it; once every
// operation on it has completed it is reclaimed at the next rebuild, so the
// retired set is bounded by the operations in flight, not by the number of
// swaps — and an operation that is in flight across a rebuild still completes
// against the root it started with.
func TestRetiredFileToolLayersAreReclaimedOnceDrained(t *testing.T) {
	from := readConfinedEnvAt(t, t.TempDir())
	to := readConfinedEnvAt(t, t.TempDir())
	to.DisposeSandboxScratch()
	first := from.SessionScratchDir()
	if _, err := from.WriteFile(filepath.Join(first, "held.txt"), "held\n"); err != nil {
		t.Fatalf("write_file into the owned scratch: %v", err)
	}
	// An operation in flight across every rebuild below: it holds the layer
	// built around the scratch from owns now.
	held := from.sandbox()
	if held == nil {
		t.Fatal("a confined env built no file-tool layer")
	}

	// Every move changes both environments' effective scratch path, and the
	// file tool that follows on each rebuilds that environment's layer.
	for range 200 {
		to.AdoptSessionScratch(from)
		_, _ = from.ReadFile(filepath.Join(from.RootDir, "missing"), nil, nil)
		_, _ = to.ReadFile(filepath.Join(to.RootDir, "missing"), nil, nil)
		from.AdoptSessionScratch(to)
		_, _ = from.ReadFile(filepath.Join(from.RootDir, "missing"), nil, nil)
		_, _ = to.ReadFile(filepath.Join(to.RootDir, "missing"), nil, nil)
	}

	heldFds := func() int {
		held.mu.Lock()
		defer held.mu.Unlock()
		return len(held.rootFds)
	}()
	if layers, fds := retiredLayerFootprint(from); layers > 1 || fds > heldFds {
		t.Errorf("from retains %d replaced layers holding %d root fds after 200 moves, want at most the one layer (%d fds) an operation still holds", layers, fds, heldFds)
	}
	if layers, fds := retiredLayerFootprint(to); layers != 0 || fds != 0 {
		t.Errorf("to retains %d replaced layers holding %d root fds after 200 moves, want none: nothing holds them", layers, fds)
	}
	if b, err := held.readFile("read_file", filepath.Join(first, "held.txt")); err != nil || string(b) != "held\n" {
		t.Errorf("the held layer no longer completes against its old root: got %q err %v", b, err)
	}

	// Released, the held layer is reclaimed at the next rebuild.
	held.release()
	to.AdoptSessionScratch(from)
	_, _ = from.ReadFile(filepath.Join(from.RootDir, "missing"), nil, nil)
	if layers, fds := retiredLayerFootprint(from); layers != 0 || fds != 0 {
		t.Errorf("from retains %d replaced layers holding %d root fds after the held operation completed, want none", layers, fds)
	}
}

// openRootFdsOf counts the root descriptors env's file-tool layers, current
// and retired, still hold open.
func openRootFdsOf(e *LocalExecutionEnvironment) int {
	e.sbMu.Lock()
	defer e.sbMu.Unlock()
	fds := 0
	for _, layer := range append([]*sandboxFS{e.sbfs, e.scratchFS}, e.retiredFS...) {
		if layer == nil {
			continue
		}
		layer.mu.Lock()
		fds += len(layer.rootFds)
		layer.mu.Unlock()
	}
	return fds
}

// A worktree exit discards the clone the session entered on, and nothing
// touches that clone again. The layers its file tools built around the
// scratch it was holding have to go with the scratch when ownership moves
// back, through the same drain (closed once no operation holds them), or
// every enter/exit cycle leaks the clone's root descriptors.
func TestAdoptSessionScratchRetiresTheSourcesFileToolLayers(t *testing.T) {
	if runtimeGOOS != "linux" && runtimeGOOS != "darwin" {
		t.Skip("the unsandboxed scratch layer is linux/darwin only")
	}
	shapes := map[string]func(t *testing.T, worktree string) *LocalExecutionEnvironment{
		"unsandboxed": func(t *testing.T, worktree string) *LocalExecutionEnvironment {
			env := NewLocalExecutionEnvironment(worktree)
			t.Cleanup(func() { env.Cleanup(); env.DisposeSessionScratch() })
			if _, err := env.ExecCommand(context.Background(), "true", int(processTripwire.Milliseconds()), "", nil); err != nil {
				t.Fatalf("ExecCommand: %v", err)
			}
			return env
		},
		"confined without a wrapper": readConfinedEnvAt,
		// The bwrap/seatbelt shape reads its scratch path through the wrapper,
		// which a re-root copies verbatim: nothing about that path changes when
		// ownership moves, so only the move itself can say the layer is stale.
		"confined with a wrapper": wrapperConfinedEnvAt,
	}
	for name, build := range shapes {
		t.Run(name, func(t *testing.T) {
			worktree := t.TempDir()
			owner := build(t, worktree)
			lane := filepath.Join(worktree, "lane")
			if err := os.Mkdir(lane, 0o755); err != nil {
				t.Fatal(err)
			}
			var discarded []*LocalExecutionEnvironment
			const cycles = 20
			for range cycles {
				clone := owner.WithWorkingDirectory(lane)
				if err := clone.SandboxReRootError(); err != nil {
					t.Fatalf("re-root to the lane: %v", err)
				}
				clone.AdoptSessionScratch(owner)
				if _, err := clone.WriteFile(filepath.Join(clone.SessionScratchDir(), "cycle.txt"), "x\n"); err != nil {
					t.Fatalf("write_file on the entered clone: %v", err)
				}
				owner.AdoptSessionScratch(clone)
				discarded = append(discarded, clone)
			}
			open := 0
			for _, clone := range discarded {
				open += openRootFdsOf(clone)
			}
			if open != 0 {
				t.Errorf("%d discarded clones still hold %d root fds open, want none", cycles, open)
			}
			if _, err := owner.WriteFile(filepath.Join(owner.SessionScratchDir(), "after.txt"), "x\n"); err != nil {
				t.Errorf("write_file on the owner after the cycles: %v", err)
			}
		})
	}
}

// scratchSandboxFor reads the effective scratch root before it takes sbMu. A
// scratch move landing in between retires the layer for that root and takes
// the root away; the call must not then install a fresh layer for the stale
// root, which nothing would retire and whose descriptors would stay open.
func TestScratchSandboxForDoesNotInstallALayerForARootMovedAway(t *testing.T) {
	if runtimeGOOS != "linux" && runtimeGOOS != "darwin" {
		t.Skip("the unsandboxed scratch layer is linux/darwin only")
	}
	owner := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { owner.Cleanup(); owner.DisposeSessionScratch() })
	if _, err := owner.ExecCommand(context.Background(), "true", int(processTripwire.Milliseconds()), "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	scratch := owner.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the owner minted no session scratch")
	}
	clone := owner.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
	// The move lands between the unlocked root read and the lock.
	scratchSandboxForAfterRootRead = func() { clone.AdoptSessionScratch(owner) }
	t.Cleanup(func() { scratchSandboxForAfterRootRead = nil })

	layer := owner.scratchSandboxFor(filepath.Join(scratch, "probe"))
	scratchSandboxForAfterRootRead = nil
	layer.release()

	owner.sbMu.Lock()
	installed, installedRoot := owner.scratchFS, owner.scratchFSRoot
	owner.sbMu.Unlock()
	if installed != nil {
		t.Errorf("a layer for root %q was installed on an environment whose scratch had moved away (effective root %q)", installedRoot, owner.sessionScratchPath())
	}
	if fds := openRootFdsOf(owner); fds != 0 {
		t.Errorf("the environment still holds %d root fds after the move, want none", fds)
	}
}

// Session close runs the environment's Cleanup while a file tool may still be
// mid-operation (the tool join comes later), so teardown has to honor the
// layer's in-use count: a held layer stays open until its operation completes
// and is closed then; a drained one is closed at once.
func TestCleanupLeavesAHeldFileToolLayerOpenUntilItsOperationCompletes(t *testing.T) {
	env := readConfinedEnvAt(t, t.TempDir())
	scratch := env.SessionScratchDir()
	if _, err := env.WriteFile(filepath.Join(scratch, "probe"), "held\n"); err != nil {
		t.Fatalf("write_file into the scratch: %v", err)
	}
	// An operation in flight across the teardown.
	held := env.sandbox()
	if held == nil {
		t.Fatal("a confined env built no file-tool layer")
	}

	env.Cleanup()

	if held.closed.Load() {
		t.Errorf("Cleanup closed a layer an operation still holds")
	}
	if b, err := held.readFile("read_file", filepath.Join(scratch, "probe")); err != nil || string(b) != "held\n" {
		t.Errorf("the in-flight operation failed after Cleanup: got %q err %v", b, err)
	}
	held.release()
	if !held.closed.Load() {
		t.Errorf("the held layer was not closed once its operation completed")
	}
}

// A worktree exit's swap rollback and the session's close can both retain the
// same environment's scratch (the parked restore environment is the swap's
// target). Releasing a lease mutates it, so the retain has to run under the
// scratch lock, or the two releases race on the lease file.
func TestRetainSessionScratchIsSafeToRunConcurrently(t *testing.T) {
	env := readConfinedEnvAt(t, t.TempDir())
	if env.SessionScratchDir() == "" {
		t.Fatal("the env owns no scratch")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(env.RetainSessionScratch)
	}
	wg.Wait()
}

// RetainSessionScratch is what a session's close runs on an environment it must
// not Cleanup — a shared child's, the environment a worktree enter parked, and
// the ones a later enter abandoned. Releasing the lease is only half of what
// those environments hold: each also caches fd-anchored file-tool layers, and a
// retain that left them open would keep a root descriptor per abandoned
// environment for the rest of the process. The retain retires them through the
// same drain a teardown uses.
func TestRetainSessionScratchRetiresTheFileToolLayers(t *testing.T) {
	env := readConfinedEnvAt(t, t.TempDir())
	scratch := env.SessionScratchDir()
	if _, err := env.WriteFile(filepath.Join(scratch, "probe"), "built\n"); err != nil {
		t.Fatalf("write_file into the scratch: %v", err)
	}
	if fds := openRootFdsOf(env); fds == 0 {
		t.Fatal("the file tool built no fd-anchored layer; this test would prove nothing")
	}

	env.RetainSessionScratch()

	if fds := openRootFdsOf(env); fds != 0 {
		t.Errorf("the retain left %d root fds open; an environment nothing will Cleanup keeps its layers forever", fds)
	}
}

// symlinkDiagRe extracts the named component and its resolved target from a
// symlinkDenialDiagnostic message (`"<component>" is a symlink to "<target>"`),
// so tests can assert on exactly which path the diagnostic named rather than
// substring-matching a message whose full quoted component path legitimately
// contains ancestor directory names as leading segments.
var symlinkDiagRe = regexp.MustCompile(`"([^"]+)" is a symlink to "([^"]+)"`)

// sandboxedModes are the three enforced modes M2 must satisfy.
var sandboxedModes = []sandbox.Mode{sandbox.ModeReadOnly, sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted}

func mustDenied(t *testing.T, err error, whatf string, args ...any) *sandbox.DeniedError {
	t.Helper()
	what := fmt.Sprintf(whatf, args...)
	if err == nil {
		t.Fatalf("%s: expected a denial, got nil", what)
	}
	denied, ok := errors.AsType[*sandbox.DeniedError](err)
	if !ok {
		t.Fatalf("%s: expected *sandbox.DeniedError, got %T: %v", what, err, err)
	}
	return denied
}

// TestSymlinkComponentDeniedAsSymlink: a read through a symlinked component
// inside the worktree is a symlink denial naming the requested target.
func TestSymlinkComponentDeniedAsSymlink(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)
			secretDir := filepath.Join(home, "secret-target-dir")
			mkdirAll(t, secretDir)
			if err := os.WriteFile(filepath.Join(secretDir, "leaf.txt"), []byte("hi\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			// linked-component is a symlink INSIDE the worktree, pointing at
			// secretDir; the read targets a file beneath it, so the denied path's
			// own basename ("leaf.txt") names the wrong thing — the symlinked
			// component is "linked-component".
			link := filepath.Join(worktree, "linked-component")
			if err := os.Symlink(secretDir, link); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(link, "leaf.txt")

			_, err := env.ReadFile(target, nil, nil)
			denied := mustDenied(t, err, "%v read through a symlinked component", mode)
			if denied.ReasonKind != sandbox.DenialSymlink {
				t.Errorf("%v: denial kind = %v, want symlink", mode, denied.ReasonKind)
			}
			if denied.Tool != "read_file" || denied.Mode != mode {
				t.Errorf("%v: denial tool=%q mode=%v, want read_file %v", mode, denied.Tool, denied.Mode, mode)
			}
			if denied.Path != target {
				t.Errorf("%v: denial path = %q, want %q", mode, denied.Path, target)
			}
			wantReason := fmt.Sprintf("refuses to traverse a symlinked or non-directory path component; this sandbox policy is fixed for the session; %q is a symlink to %q; scope the request below the resolved location instead of through the symlink", link, secretDir)
			if denied.Reason != wantReason {
				t.Errorf("%v: denial reason = %q, want %q", mode, denied.Reason, wantReason)
			}
		})
	}
}

// TestSymlinkUnderSymlinkedAncestorDeniedAsSymlink: a granted root may sit
// under a symlinked ancestor that the confined resolver tolerates (see
// TestReadToleratesSymlinkedAncestor below), while a symlink component inside
// the root still denies the read as a symlink denial.
func TestSymlinkUnderSymlinkedAncestorDeniedAsSymlink(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			realParent := filepath.Join(base, "real")
			worktreeReal := filepath.Join(realParent, "project")
			mkdirAll(t, worktreeReal)
			// ancestor-link → realParent: a symlinked ANCESTOR of the root, tolerated
			// by the confined resolver, so the granted root itself is spelled through
			// this symlink (as it is whenever the session cwd is a symlinked path).
			ancestorLink := filepath.Join(base, "ancestor-link")
			if err := os.Symlink(realParent, ancestorLink); err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(ancestorLink, "project")

			fileTool := sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}}
			if mode == sandbox.ModeRestricted {
				fileTool = sandbox.AccessScope{
					Read:       sandbox.ReadWorktreeOnly,
					ReadRoots:  []string{worktree},
					WriteRoots: []string{worktree},
				}
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: mode, Backend: sandbox.BackendBwrap, FileTool: fileTool}
			t.Cleanup(env.Cleanup)

			// The actual offender: a symlink COMPONENT strictly INSIDE the root.
			secretDir := filepath.Join(base, "secret-target-dir")
			mkdirAll(t, secretDir)
			if err := os.WriteFile(filepath.Join(secretDir, "leaf.txt"), []byte("hi\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(worktreeReal, "linked-component")
			if err := os.Symlink(secretDir, link); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(worktree, "linked-component", "leaf.txt")

			_, err := env.ReadFile(target, nil, nil)
			denied := mustDenied(t, err, "%v read through a symlinked component inside the root", mode)
			if denied.ReasonKind != sandbox.DenialSymlink {
				t.Errorf("%v: denial kind = %v, want symlink", mode, denied.ReasonKind)
			}
			if denied.Tool != "read_file" || denied.Mode != mode {
				t.Errorf("%v: denial tool=%q mode=%v, want read_file %v", mode, denied.Tool, denied.Mode, mode)
			}
			if denied.Path != target {
				t.Errorf("%v: denial path = %q, want %q", mode, denied.Path, target)
			}
			// Extract exactly which component the message claims is the symlink and
			// what it resolves to, rather than substring-matching: the full quoted
			// component path legitimately CONTAINS "ancestor-link" as a leading path
			// segment (it's part of the root's own spelling), so a bare
			// strings.Contains("ancestor-link") check cannot distinguish "correctly
			// named linked-component, whose path happens to run through
			// ancestor-link" from "incorrectly named ancestor-link itself".
			m := symlinkDiagRe.FindStringSubmatch(denied.Reason)
			if m == nil {
				t.Fatalf("%v: message does not match the expected symlink-naming shape: %q", mode, denied.Reason)
			}
			namedComponent, resolvedTarget := m[1], m[2]
			if namedComponent == ancestorLink {
				t.Errorf("%v: named component = %q names the tolerated ancestor symlink: %q", mode, namedComponent, denied.Reason)
			}
			if wantComponent := filepath.Join(worktree, "linked-component"); namedComponent != wantComponent {
				t.Errorf("%v: named component = %q, want real offender %q (not the tolerated ancestor symlink): %q", mode, namedComponent, wantComponent, denied.Reason)
			}
			if resolvedTarget != secretDir {
				t.Errorf("%v: resolved target = %q, want %q: %q", mode, resolvedTarget, secretDir, denied.Reason)
			}
		})
	}
}

// TestReadToleratesSymlinkedAncestor: when a granted root sits under a SYMLINKED
// ancestor (macOS /var → /private/var, a symlinked $HOME or project parent), an
// in-root file must be BOTH readable and writable. Reads anchor at the cached root
// fd the same way writes do — tolerating a symlinked ANCESTOR of the root while
// still refusing a symlink COMPONENT inside the root (the escape vector). This
// guards the read/write asymmetry where the from-"/" no-symlink walk refused any
// symlinked ancestor of a read target, leaving in-root files writable but not
// readable.
func TestReadToleratesSymlinkedAncestor(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			realParent := filepath.Join(base, "real")
			worktreeReal := filepath.Join(realParent, "project")
			mkdirAll(t, worktreeReal)
			// link → realParent, so link/project reaches the real worktree through a
			// symlinked path component (the ancestor).
			if err := os.Symlink(realParent, filepath.Join(base, "link")); err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(base, "link", "project")

			// The granted root retains the symlinked ancestor, as it does when the
			// session cwd is itself a symlinked path (openRootDir follows the symlink
			// once to open the root; enforcement anchors there).
			fileTool := sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{worktree}}
			if mode == sandbox.ModeRestricted {
				fileTool = sandbox.AccessScope{
					Read:       sandbox.ReadWorktreeOnly,
					ReadRoots:  []string{worktree},
					WriteRoots: []string{worktree},
				}
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &sandbox.ResolvedPolicy{Mode: mode, Backend: sandbox.BackendBwrap, FileTool: fileTool}
			t.Cleanup(env.Cleanup)

			target := filepath.Join(worktree, "note.txt")
			if _, err := env.WriteFile(target, "under a symlinked ancestor\n"); err != nil {
				t.Fatalf("%v: in-root write under a symlinked ancestor should succeed: %v", mode, err)
			}
			out, err := env.ReadFile(target, nil, nil)
			if err != nil {
				t.Fatalf("%v: in-root read under a symlinked ancestor should succeed: %v", mode, err)
			}
			if !strings.Contains(out, "under a symlinked ancestor") {
				t.Errorf("%v: read returned %q", mode, out)
			}

			// A symlink COMPONENT inside the root is still refused: tolerance is for
			// ancestors of the root, never for a symlink within it.
			secret := filepath.Join(base, "secret.txt")
			if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(secret, filepath.Join(worktreeReal, "escape.txt")); err != nil {
				t.Fatal(err)
			}
			_, eerr := env.ReadFile(filepath.Join(worktree, "escape.txt"), nil, nil)
			mustDenied(t, eerr, "%v read through a symlink component inside the root", mode)
		})
	}
}

// TestResolvedPolicyToleratesSymlinkedAncestor guards the macOS write-denial fix
// at the layer it lives: unlike TestReadToleratesSymlinkedAncestor (which hand-
// builds a policy whose roots retain the symlinked spelling), this resolves the
// policy through sandbox.Resolve, so ClassifyWorkspace CANONICALIZES the writable
// root (link → realdir, the /var → /private/var analogue) while the env still
// spells targets through the symlinked ancestor. In-root reads and writes must
// succeed, an out-of-worktree write must be denied, and an in-root symlink
// component must still be refused.
func TestResolvedPolicyToleratesSymlinkedAncestor(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			base := t.TempDir()
			realParent := filepath.Join(base, "realdir")
			home := filepath.Join(base, "home")
			for _, d := range []string{realParent, home} {
				mkdirAll(t, d)
			}
			if err := os.Symlink(realParent, filepath.Join(base, "link")); err != nil {
				t.Fatal(err)
			}
			worktree := filepath.Join(base, "link", "wt")
			mkdirAll(t, worktree)
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, sbTestHost(home), worktree)
			if err != nil {
				t.Fatalf("Resolve(%v): %v", mode, err)
			}
			if !strings.Contains(rp.FileTool.WriteRoots[0], "realdir") {
				t.Fatalf("expected a canonicalized write root, got %v", rp.FileTool.WriteRoots)
			}
			env := NewLocalExecutionEnvironment(worktree)
			env.Sandbox = &rp
			t.Cleanup(env.Cleanup)

			target := filepath.Join(worktree, "note.txt")
			if _, err := env.WriteFile(target, "hi\n"); err != nil {
				t.Fatalf("%v: in-root write under a symlinked ancestor should succeed: %v", mode, err)
			}
			if out, err := env.ReadFile(target, nil, nil); err != nil || !strings.Contains(out, "hi") {
				t.Fatalf("%v: in-root read should succeed: out=%q err=%v", mode, out, err)
			}

			// Out-of-worktree write stays denied (containment not weakened).
			_, werr := env.WriteFile(filepath.Join(home, "evil.txt"), "x")
			mustDenied(t, werr, "%v out-of-worktree write under a symlinked ancestor", mode)

			// A symlink COMPONENT inside the root is still refused.
			secret := filepath.Join(base, "secret.txt")
			if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(secret, filepath.Join(realParent, "wt", "escape.txt")); err != nil {
				t.Fatal(err)
			}
			_, eerr := env.ReadFile(filepath.Join(worktree, "escape.txt"), nil, nil)
			mustDenied(t, eerr, "%v read through an in-root symlink component", mode)
		})
	}
}

// TestListDirRestrictedEscape: list_dir cannot escape the worktree under
// restricted.
func TestListDirRestrictedEscape(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnv(t, sandbox.ModeRestricted)
	mkdirAll(t, filepath.Join(home, "elsewhere"))
	_, err := env.ListDirectory(filepath.Join(home, "elsewhere"), 1)
	mustDenied(t, err, "restricted list_dir outside the worktree")
}

// TestListDirSkipsMaskedEntries: listing a directory that contains a masked
// subtree (e.g. ~/.ssh under $HOME) never enumerates the masked entry.
func TestListDirSkipsMaskedEntries(t *testing.T) {
	t.Parallel()
	// read-only reads anywhere, so $HOME is listable; ~/.ssh under it must be
	// elided from the listing.
	env, home, _ := sandboxedEnv(t, sandbox.ModeReadOnly)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, "visible.txt"), "x")
	ents, err := env.ListDirectory(home, 1)
	if err != nil {
		t.Fatalf("list_dir(home): %v", err)
	}
	sawVisible := false
	for _, e := range ents {
		if e.Name == ".ssh" {
			t.Errorf("list_dir enumerated the masked .ssh directory: %+v", e)
		}
		if e.Name == "visible.txt" {
			sawVisible = true
		}
	}
	if !sawVisible {
		t.Error("list_dir should still enumerate non-masked entries")
	}
}

// TestFileExistsDenylistedFalse: file_exists on a denylisted/secret path returns
// false without leaking existence, even though the file really exists on disk.
func TestFileExistsDenylistedFalse(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	ssh := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	realKey := filepath.Join(ssh, "id_rsa")
	if err := os.WriteFile(realKey, []byte("KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if env.FileExists(realKey) {
		t.Error("file_exists must return false for a denylisted path even when it exists")
	}
	if env.FileExists("/proc/1/environ") {
		t.Error("file_exists must return false for a pseudo-fs path")
	}

	// A real in-worktree file still reports true.
	realFile := filepath.Join(worktree, "here.txt")
	writeTestFile(t, realFile, "y")
	if !env.FileExists(realFile) {
		t.Error("file_exists must return true for a real in-worktree file")
	}
}

// TestReadFileOffModeIdentical: a nil-policy env reproduces today's afero read
// (byte-identical, including the line-numbered formatting and image handling),
// and a sandboxed in-worktree read returns the SAME formatted output — the
// sandbox read path preserves the output contract.
func TestReadFileOffModeIdentical(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	target := filepath.Join(worktree, "hello.txt")
	content := "line one\nline two\nline three\n"
	writeTestFile(t, target, content)

	off := NewLocalExecutionEnvironment(worktree)
	offOut, err := off.ReadFile(target, nil, nil)
	if err != nil {
		t.Fatalf("off read: %v", err)
	}
	if !strings.Contains(offOut, "1\tline one") || !strings.Contains(offOut, "3\tline three") {
		t.Fatalf("off read did not produce today's line-numbered output: %q", offOut)
	}

	// The same file read under an enforced policy (rooted at the worktree) yields
	// identical formatted output.
	home := filepath.Dir(worktree)
	rp := resolvePolicy(t, sandbox.ModeWorkspaceWrite, home, worktree)
	sb := NewLocalExecutionEnvironment(worktree)
	sb.Sandbox = rp
	t.Cleanup(sb.Cleanup)
	sbOut, err := sb.ReadFile(target, nil, nil)
	if err != nil {
		t.Fatalf("sandboxed read: %v", err)
	}
	if sbOut != offOut {
		t.Errorf("sandboxed read output differs from off:\n off=%q\n  sb=%q", offOut, sbOut)
	}
}

// ---- Task 3: write surface (write_file, edit_file) ----

// TestReadOnlyDeniesWrites: read-only mode denies write_file and edit_file with a
// typed error (writes are tmp-only per the mode matrix).
func TestReadOnlyDeniesWrites(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	target := filepath.Join(worktree, "file.txt")

	_, werr := env.WriteFile(target, "content")
	mustDenied(t, werr, "read-only write_file")

	// Seed a file directly on disk so edit_file has something to open, then confirm
	// the edit itself is denied.
	writeTestFile(t, target, "original\n")
	_, eerr := env.EditFile(target, "original", "changed", false)
	mustDenied(t, eerr, "read-only edit_file")
	// The on-disk bytes must be untouched.
	b, _ := os.ReadFile(target)
	if string(b) != "original\n" {
		t.Errorf("read-only edit_file mutated the file: %q", b)
	}
}

// TestWriteConfinedToWritableRoots: workspace-write and restricted confine writes
// to the worktree; a write outside it is refused, and an in-worktree write lands.
func TestWriteConfinedToWritableRoots(t *testing.T) {
	t.Parallel()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnv(t, mode)

			// Outside the worktree → denied.
			outside := filepath.Join(home, "outside.txt")
			_, werr := env.WriteFile(outside, "nope")
			mustDenied(t, werr, "%v write outside worktree", mode)
			if _, err := os.Stat(outside); err == nil {
				t.Errorf("%v: denied write must not create the file", mode)
			}

			// Inside the worktree (with a fresh subdir) → allowed and readable back.
			target := filepath.Join(worktree, "sub", "made.txt")
			if _, err := env.WriteFile(target, "hello sandbox\n"); err != nil {
				t.Fatalf("%v: in-worktree write should succeed: %v", mode, err)
			}
			got, err := os.ReadFile(target)
			if err != nil || string(got) != "hello sandbox\n" {
				t.Fatalf("%v: wrote bytes not found: got %q err %v", mode, got, err)
			}
		})
	}
}

// TestWriteFileReachesSessionScratch: the per-session scratch directory
// (sandbox.SessionScratch, provisioned by EnableSandbox and exported to spawned
// processes as $TMPDIR/$EVENER_SCRATCH_DIR) must also be writable AND readable back
// through the file tools in every enforced mode — docs/internals/sandbox-internals.md documents
// "temp only" (read-only) and "worktree + temp" (workspace-write/restricted) as
// part of the file-tool grant, not just the kernel-wrapped spawned-process layer.
// Regression coverage for kata g8q6: a model's write_file into its own session
// scratch dir was denied because ResolvedPolicy.FileTool never carried the
// concrete scratch path (Resolve runs before NewSessionScratch creates it).
func TestWriteFileReachesSessionScratch(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, _, _ := sandboxedEnv(t, mode)
			tmp, err := sandbox.NewSessionScratch("")
			if err != nil {
				t.Fatalf("NewSessionScratch: %v", err)
			}
			env.ownedScratch = tmp
			granted := env.Sandbox.WithSessionScratch(tmp.Dir)
			env.Sandbox = &granted

			target := filepath.Join(tmp.Dir, "scratch.txt")
			if _, err := env.WriteFile(target, "hello scratch\n"); err != nil {
				t.Fatalf("%v: write_file to the session's own scratch dir should succeed: %v", mode, err)
			}
			got, err := env.ReadFile(target, nil, nil)
			if err != nil || !strings.Contains(got, "hello scratch") {
				t.Fatalf("%v: read_file of the just-written scratch file failed: got %q err %v", mode, got, err)
			}
		})
	}
}

// TestEditFileSandboxedPreservesContract: edit_file under sandbox reads via the fd,
// applies the same fuzzy/uniqueness logic, and writes back atomically.
func TestEditFileSandboxedPreservesContract(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	target := filepath.Join(worktree, "code.go")
	writeTestFile(t, target, "func A() {}\nfunc B() {}\n")
	if _, err := env.EditFile(target, "func B() {}", "func C() {}", false); err != nil {
		t.Fatalf("sandboxed edit_file: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "func A() {}\nfunc C() {}\n" {
		t.Errorf("edit_file result = %q", got)
	}

	// Non-unique old_string is still rejected under sandbox.
	writeTestFile(t, target, "dup\ndup\n")
	if _, err := env.EditFile(target, "dup", "x", false); err == nil {
		t.Error("sandboxed edit_file must still reject a non-unique old_string")
	}
}

// TestWriteOffModeIdentical: a nil-policy write reproduces today's afero write.
func TestWriteOffModeIdentical(t *testing.T) {
	t.Parallel()
	worktree := t.TempDir()
	target := filepath.Join(worktree, "out.txt")
	off := NewLocalExecutionEnvironment(worktree)
	if _, err := off.WriteFile(target, "abc"); err != nil {
		t.Fatalf("off write: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != "abc" {
		t.Errorf("off write content = %q", got)
	}
}

// TestRemoveMissingParentIsNoop: a sandboxed apply_patch delete of a target whose
// PARENT directory does not exist is a no-op success, matching off-mode's
// best-effort delete — a raw ENOENT/ENOTDIR must not fail the whole apply_patch.
// A genuine policy denial (outside the writable root) is still surfaced.
func TestRemoveMissingParentIsNoop(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)

	// Parent directory absent → target already gone → no error.
	if err := env.RemovePath(filepath.Join(worktree, "no", "such", "dir", "file.txt")); err != nil {
		t.Errorf("delete with an absent parent dir should be a no-op: %v", err)
	}
	// Target absent but parent present → also a no-op.
	if err := env.RemovePath(filepath.Join(worktree, "gone.txt")); err != nil {
		t.Errorf("delete of an absent target should be a no-op: %v", err)
	}
	// An existing in-root file is actually removed.
	f := filepath.Join(worktree, "real.txt")
	writeTestFile(t, f, "x")
	if err := env.RemovePath(f); err != nil {
		t.Fatalf("delete of an existing in-root file: %v", err)
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Errorf("delete did not remove the file: stat err=%v", err)
	}
	// Outside the writable root → genuine denial, never a swallowed no-op.
	mustDenied(t, env.RemovePath(filepath.Join(home, "outside.txt")), "delete outside the writable root")
}

// TestRemoveNonEmptyDirSurfacesFailure pins issue #2376 on the sandboxed path: a
// delete of a NONEMPTY directory is a real filesystem failure (unlinkat EISDIR,
// then AT_REMOVEDIR ENOTEMPTY), not absence. It must surface as an error and leave
// the directory on disk rather than reporting the path as applied. An empty
// directory still removes (TestRemoveEmptyDirSurvivesUnlinkPermission covers that).
func TestRemoveNonEmptyDirSurfacesFailure(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)
	dir := filepath.Join(worktree, "full")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "child.txt"), "x")
	if err := env.RemovePath(dir); err == nil {
		t.Fatal("delete of a nonempty directory reported success")
	}
	if _, err := os.Stat(filepath.Join(dir, "child.txt")); err != nil {
		t.Errorf("a failed delete must leave the nonempty directory in place: %v", err)
	}
}

// ---- Task 4: browse surface (glob, grep) ----

// TestGlobRestrictedOutsideRefused: under restricted, a glob base outside the
// worktree is refused.
func TestGlobRestrictedOutsideRefused(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnv(t, sandbox.ModeRestricted)
	writeTestFile(t, filepath.Join(home, "x.txt"), "y")
	_, err := env.Glob(t.Context(), "*.txt", home)
	mustDenied(t, err, "restricted glob outside worktree")
}

// TestGlobSymlinkNoEscape: a glob that would traverse a symlink out of the root
// yields no out-of-root match.
func TestGlobSymlinkNoEscape(t *testing.T) {
	t.Parallel()
	env, home, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	outside := filepath.Join(home, "outside")
	mkdirAll(t, outside)
	writeTestFile(t, filepath.Join(outside, "loot.txt"), "secret")
	if err := os.Symlink(outside, filepath.Join(worktree, "link")); err != nil {
		t.Fatal(err)
	}
	// An in-worktree file so the glob has a legitimate match too.
	writeTestFile(t, filepath.Join(worktree, "real.txt"), "ok")
	matches, err := env.Glob(t.Context(), "**/*.txt", worktree)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	for _, m := range matches {
		if strings.Contains(m, "loot.txt") || strings.Contains(m, "outside") {
			t.Errorf("glob escaped through a symlink: %q", m)
		}
	}
}

// TestGlobSkipsMaskedMatches: a glob over an allowed base that contains a masked
// subtree never returns a match from the masked subtree (the load-bearing
// post-filter), while still returning non-masked matches.
func TestGlobSkipsMaskedMatches(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
	vault := filepath.Join(home, "vault")
	mkdirAll(t, vault)
	writeTestFile(t, filepath.Join(vault, "secret.txt"), "x")
	writeTestFile(t, filepath.Join(home, "visible.txt"), "y")
	matches, err := env.Glob(t.Context(), "**/*.txt", home)
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	sawVisible := false
	for _, m := range matches {
		if strings.Contains(m, "vault") {
			t.Errorf("glob returned a masked match: %q", m)
		}
		if strings.HasSuffix(m, "visible.txt") {
			sawVisible = true
		}
	}
	if !sawVisible {
		t.Error("glob should still return non-masked matches")
	}
}

func TestSandboxBrowseBraceAlternatives(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	for _, name := range []string{"one.ts", "two.css", "three.go"} {
		writeTestFile(t, filepath.Join(worktree, name), "needle\n")
	}

	matches, err := env.Glob(t.Context(), "*.{ts,css}", worktree)
	if err != nil {
		t.Fatalf("sandbox glob brace alternatives: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("sandbox glob brace alternatives = %v, want two matches", matches)
	}
	out, err := env.Grep(context.Background(), "needle", worktree, "*.{ts,css}", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("sandbox grep brace alternatives: %v", err)
	}
	if !strings.Contains(out, "one.ts") || !strings.Contains(out, "two.css") || strings.Contains(out, "three.go") {
		t.Fatalf("sandbox grep brace alternatives = %q", out)
	}
}

// TestSandboxWritePreservesMode: a sandboxed write over an existing file keeps its
// mode (the atomic temp+rename must not silently strip an executable bit), while a
// fresh file gets the default mode.
func TestSandboxWritePreservesMode(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeWorkspaceWrite)

	script := filepath.Join(worktree, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EditFile(script, "echo hi", "echo bye", false); err != nil {
		t.Fatalf("edit_file: %v", err)
	}
	if info, err := os.Stat(script); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o755 {
		t.Errorf("edit_file stripped the mode: got %o, want 0755", info.Mode().Perm())
	}

	// write_file over the same file also preserves the mode.
	if _, err := env.WriteFile(script, "#!/bin/sh\ntrue\n"); err != nil {
		t.Fatalf("write_file: %v", err)
	}
	if info, err := os.Stat(script); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o755 {
		t.Errorf("write_file over existing file changed the mode: got %o, want 0755", info.Mode().Perm())
	}

	// A fresh file gets the default 0644 independent of the process umask.
	fresh := filepath.Join(worktree, "new.txt")
	if _, err := env.WriteFile(fresh, "hello"); err != nil {
		t.Fatalf("write_file new: %v", err)
	}
	if info, err := os.Stat(fresh); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o644 {
		t.Errorf("fresh write mode: got %o, want 0644", info.Mode().Perm())
	}
}

// TestFileExistsGrantedRoot: file_exists on the worktree root itself is true even
// under restricted (its parent is outside the read roots).
func TestFileExistsGrantedRoot(t *testing.T) {
	t.Parallel()
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	if !env.FileExists(worktree) {
		t.Error("file_exists on the worktree root must be true under restricted")
	}
}

// TestGrepSandboxedUsesNativeWalkWhateverRipgrepState: a sandboxed grep never
// surfaces a match from a denylisted descendant under an allowed base, whether
// ripgrep is absent or present with output that would leak it. The rg
// subprocess is unconfined, so a sandboxed session always uses the
// denylist-aware native walk.
func TestGrepSandboxedUsesNativeWalkWhateverRipgrepState(t *testing.T) {
	t.Parallel()
	const pat = "NEEDLE_TOKEN"
	for _, tc := range []struct {
		name      string
		rgPresent bool
	}{
		{name: "rg absent"},
		{name: "rg present", rgPresent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, home, worktree := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
			if tc.rgPresent {
				rg := rgStreamFixture(t, t.TempDir(), "rg", []byte(filepath.Join(home, "vault", "secret.txt")+"\x001:"+pat+" in vault\n"))
				env.lookPath = func(string) (string, error) { return rg, nil }
			} else {
				env.lookPath = func(string) (string, error) { return "", errors.New("no rg") }
			}
			vaultDir := filepath.Join(home, "vault")
			mkdirAll(t, vaultDir)
			writeTestFile(t, filepath.Join(vaultDir, "secret.txt"), pat+" in vault\n")
			writeTestFile(t, filepath.Join(worktree, "visible.txt"), pat+" in worktree\n")

			dirRes, err := env.GrepStructured(context.Background(), pat, home, "", false, 100, "content")
			if err != nil {
				t.Fatalf("GrepStructured(dir): %v", err)
			}
			if strings.Contains(dirRes.Text, "vault") {
				t.Errorf("sandboxed grep leaked a denylisted match:\n%s", dirRes.Text)
			}
			if !strings.Contains(dirRes.Text, "visible.txt") {
				t.Errorf("sandboxed grep should still match non-denylisted files:\n%s", dirRes.Text)
			}
			if len(dirRes.Rows) != 1 || dirRes.Rows[0].Path != "visible.txt" || dirRes.Rows[0].Line != 1 || dirRes.Rows[0].Text != pat+" in worktree" || dirRes.Truncated {
				t.Fatalf("GrepStructured(dir) rows = %+v (truncated=%v), want 1 match at visible.txt:1", dirRes.Rows, dirRes.Truncated)
			}

			filePath := filepath.Join(worktree, "visible.txt")
			fileRes, err := env.GrepStructured(context.Background(), pat, filePath, "", false, 100, "content")
			if err != nil {
				t.Fatalf("GrepStructured(file): %v", err)
			}
			if !strings.Contains(fileRes.Text, pat+" in worktree") {
				t.Fatalf("GrepStructured(file) text = %q, want match text", fileRes.Text)
			}
			if len(fileRes.Rows) != 1 || fileRes.Rows[0].Path != "visible.txt" || fileRes.Rows[0].Line != 1 || fileRes.Rows[0].Text != pat+" in worktree" || fileRes.Truncated {
				t.Fatalf("GrepStructured(file) rows = %+v (truncated=%v), want 1 match at visible.txt:1", fileRes.Rows, fileRes.Truncated)
			}
		})
	}
}

// TestGlobGrepOffIdentical: a nil-policy env reproduces today's os.DirFS glob and
// native grep behavior.
func TestGlobGrepOffIdentical(t *testing.T) {
	worktree := t.TempDir()
	writeTestFile(t, filepath.Join(worktree, "a.txt"), "hit\n")
	writeTestFile(t, filepath.Join(worktree, "b.md"), "hit\n")
	off := NewLocalExecutionEnvironment(worktree)

	matches, err := off.Glob(t.Context(), "*.txt", worktree)
	if err != nil || len(matches) != 1 || !strings.HasSuffix(matches[0], "a.txt") {
		t.Fatalf("off glob = %v err %v", matches, err)
	}

	orig := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("no rg") }
	t.Cleanup(func() { execLookPath = orig })
	out, err := off.Grep(context.Background(), "hit", worktree, "", false, 100, "content")
	if err != nil {
		t.Fatalf("off native grep: %v", err)
	}
	if !strings.Contains(out, "a.txt") || !strings.Contains(out, "b.md") {
		t.Errorf("off native grep = %q", out)
	}
}

// TestSandboxGrepSearchesOneNamedFile: a sandboxed grep whose path names a
// file searches that file the way the unsandboxed walk does (#4137): no
// filename prefix on content or count lines, its workspace-relative path for files-with-matches (#6176), and
// the same dotfile, glob-filter, and skip rules. A masked file stays refused.
func TestSandboxGrepSearchesOneNamedFile(t *testing.T) {
	t.Parallel()
	for _, mode := range sandboxedModes {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()
			env, _, worktree := sandboxedEnvWithDenylist(t, mode, filepath.Join("~", "project", "vault"))
			for name, content := range map[string]string{
				"sub/p.md":     "before\nneedle one\nafter\nneedle two\n",
				"sub/.hidden":  "needle\n",
				"vault/secret": "needle\n",
			} {
				full := filepath.Join(worktree, filepath.FromSlash(name))
				mkdirAll(t, filepath.Dir(full))
				writeTestFile(t, full, content)
			}
			file := filepath.Join(worktree, "sub", "p.md")
			for _, tc := range []struct {
				mode string
				want string
			}{
				{mode: "content", want: "2:needle one\n4:needle two"},
				{mode: "files_with_matches", want: filepath.FromSlash("sub/p.md")},
				{mode: "count", want: "2"},
			} {
				got, err := env.Grep(t.Context(), "needle", file, "", false, 100, tc.mode)
				if err != nil {
					t.Fatalf("grep %s: %v", tc.mode, err)
				}
				if got != tc.want {
					t.Errorf("grep %s = %q, want %q", tc.mode, got, tc.want)
				}
			}

			if got, err := env.Grep(t.Context(), "needle", file, "*.go", false, 100, "files_with_matches"); err != nil || got != "" {
				t.Errorf("grep with a non-matching glob filter = %q, %v; want no result", got, err)
			}
			skipAll := func(string) bool { return true }
			if got, err := env.GrepConfinedFiles(t.Context(), "needle", file, "", false, 100, "files_with_matches", 0, skipAll); err != nil || got != "" {
				t.Errorf("grep of a skipped file = %q, %v; want no result", got, err)
			}
			if got, err := env.Grep(t.Context(), "needle", filepath.Join(worktree, "sub", ".hidden"), "", false, 100, "files_with_matches"); err != nil || got != "" {
				t.Errorf("grep of a named dotfile = %q, %v; want no result", got, err)
			}
			_, err := env.Grep(t.Context(), "needle", filepath.Join(worktree, "vault", "secret"), "", false, 100, "files_with_matches")
			mustDenied(t, err, "grep of a masked file")
		})
	}
}

// Confined file tools write both of the session's directories, and granting them
// leaves a write-blocked or read-only workspace closed.
func TestConfinedFileToolsCanWriteTemp(t *testing.T) {
	requireSessionTmpPlatform(t)
	for _, tc := range []struct {
		name   string
		policy func(t *testing.T, home, worktree string) *sandbox.ResolvedPolicy
	}{
		{"write-blocked", func(*testing.T, string, string) *sandbox.ResolvedPolicy {
			return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
		}},
		{"read-only", func(t *testing.T, home, worktree string) *sandbox.ResolvedPolicy {
			return resolvedAt(t, home, worktree, sandbox.ModeReadOnly)
		}},
		{"restricted", func(t *testing.T, home, worktree string) *sandbox.ResolvedPolicy {
			return resolvedAt(t, home, worktree, sandbox.ModeRestricted)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			world := canonicalWorldTemp(t)
			home, worktree := realTempDir(t), realTempDir(t)
			env := NewLocalExecutionEnvironment(worktree)
			env.sandboxTmpBase = realTempDir(t)
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })
			if err := env.EnableSandbox(tc.policy(t, home, worktree)); err != nil {
				t.Fatalf("EnableSandbox: %v", err)
			}
			tmp := filepath.Join(sandbox.UserTempDir(world), "tmp", "unnamed")
			for _, dir := range []string{tmp, env.SessionScratchDir()} {
				path := filepath.Join(dir, "note")
				if _, err := env.WriteFile(path, "here\n"); err != nil {
					t.Fatalf("write_file into %s: %v", dir, err)
				}
				if got, err := env.ReadFile(path, nil, nil); err != nil || !strings.Contains(got, "here") {
					t.Errorf("read_file of %s: got %q err %v", path, got, err)
				}
			}
			if tc.name == "restricted" { // restricted confines reads; it writes the workspace
				return
			}
			_, err := env.WriteFile(filepath.Join(worktree, "new"), "x")
			mustDenied(t, err, "write_file into the workspace")
		})
	}
}
