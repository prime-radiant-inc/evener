//go:build evenerfuzz

package execenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// FuzzSandboxLifecycleProgram drives environment sandbox provisioning, re-root,
// control-policy replacement, disposal, cleanup, and wrapper configuration using
// only synthetic policies and fixture directories. It never starts the constructed
// exec.Cmd: wrapper assertions inspect its argv/environment before execution. All
// session scratch uses an instance-local fixture base, and the oracle rejects any
// path escaping that base or either synthetic worktree.
func FuzzSandboxLifecycleProgram(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3},
		{0xff, 0x4a},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, program []byte) {
		if len(program) > 32 {
			program = program[:32]
		}
		first := runSandboxLifecycleProgram(t, program)
		second := runSandboxLifecycleProgram(t, program)
		if !reflect.DeepEqual(first, second) {
			t.Fatalf("sandbox lifecycle program is not deterministic:\nfirst=%#v\nsecond=%#v", first, second)
		}
	})
}

type sandboxLifecycleTrace struct {
	Modes       []string
	Worktrees   []string
	ScratchBase string
	Escaped     bool
	WrapperArgv []string
	EscapedArgs string
}

func runSandboxLifecycleProgram(t *testing.T, program []byte) sandboxLifecycleTrace {
	t.Helper()
	base := realTempDir(t)
	home := filepath.Join(base, "home")
	worktree := filepath.Join(home, "worktree")
	lane := filepath.Join(home, "lane")
	tmpBase := filepath.Join(base, "sandbox-tmp")
	// lane is a linked worktree of worktree's repository.
	common := filepath.Join(worktree, ".git")
	entry := filepath.Join(common, "worktrees", "lane")
	for _, dir := range []string{filepath.Join(common, "objects"), filepath.Join(common, "refs"), entry, lane, tmpBase} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("make sandbox fixture %q: %v", dir, err)
		}
	}
	for path, content := range map[string]string{
		filepath.Join(common, "HEAD"):  "ref: refs/heads/main\n",
		filepath.Join(entry, "gitdir"): filepath.Join(lane, ".git") + "\n",
		filepath.Join(lane, ".git"):    "gitdir: " + entry + "\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write sandbox fixture %q: %v", path, err)
		}
	}

	trace := sandboxLifecycleTrace{ScratchBase: "sandbox-tmp"}
	host := sandbox.HostFacts{
		OS: "linux", Home: home, BwrapCapable: true, BwrapPath: "/fixture/bwrap", OverlaySupported: true,
	}
	for _, mode := range []sandbox.Mode{sandbox.ModeRestricted, sandbox.ModeWorkspaceWrite, sandbox.ModeReadOnly} {
		policy := sandboxLifecyclePolicy(t, mode, host, worktree)
		env := NewLocalExecutionEnvironment(worktree)
		env.sandboxTmpBase = tmpBase
		if err := env.EnableSandbox(policy); err != nil {
			t.Fatalf("EnableSandbox(%s): %v", mode, err)
		}
		if env.Sandbox != policy || env.Wrapper == nil || env.ownedScratch == nil {
			t.Fatalf("EnableSandbox(%s) state Sandbox=%p policy=%p Wrapper=%v tmp=%v", mode, env.Sandbox, policy, env.Wrapper != nil, env.ownedScratch != nil)
		}
		sandboxLifecycleAssertWithin(t, tmpBase, env.ownedScratch.Dir)
		// sandbox() acquires the layer before returning it, and a layer closes
		// only on the release that drains it. Every observation below therefore
		// releases what it took; a deferred release would instead hold one
		// layer per loop iteration open until the whole program finished, which
		// is the descriptor leak this loop used to run per fuzz case.
		fs := env.sandbox()
		if fs == nil {
			t.Fatalf("EnableSandbox(%s) did not build an enforced sandbox filesystem", mode)
		}
		fs.release()

		granted := filepath.Join(worktree, "granted.txt")
		grant := env.WithSandboxInvocationGrant(granted, granted)
		grantEnv, ok := grant.(*LocalExecutionEnvironment)
		if !ok || grantEnv == env || grantEnv.sandboxTmpBase != tmpBase {
			t.Fatalf("sandbox invocation grant did not create an isolated fixture clone for %s", mode)
		}
		grantFS := grantEnv.sandbox()
		if grantFS == nil {
			t.Fatalf("sandbox invocation grant clone has no enforced sandbox filesystem for %s", mode)
		}
		grantFS.release()
		grantEnv.Cleanup()

		child := env.WithWorkingDirectory(lane)
		if child.SandboxReRootError() != nil || child.Sandbox == nil || child.Wrapper == nil || child.ownedScratch != nil {
			t.Fatalf("sandbox child re-root failed for %s: err=%v sandbox=%v wrapper=%v owned=%v", mode, child.SandboxReRootError(), child.Sandbox != nil, child.Wrapper != nil, child.ownedScratch != nil)
		}
		if child.Sandbox.Git.WorktreeRoot != lane || child.Wrapper.Policy().Git.WorktreeRoot != lane || child.sandboxTmpBase != tmpBase {
			t.Fatalf("sandbox child did not re-root to lane %q: policy=%q wrapper=%q tmpBase=%q", lane, child.Sandbox.Git.WorktreeRoot, child.Wrapper.Policy().Git.WorktreeRoot, child.sandboxTmpBase)
		}
		child.Cleanup()

		oldFS := env.sandbox()
		if err := env.UseControlPolicy(worktree); err != nil {
			t.Fatalf("UseControlPolicy(%s): %v", mode, err)
		}
		newFS := env.sandbox()
		if env.Sandbox == nil || env.Wrapper == nil || newFS == nil || newFS == oldFS {
			t.Fatalf("UseControlPolicy(%s) did not replace sandbox state", mode)
		}
		// Release the replacement first, then the layer it replaced: the policy
		// change retired oldFS, so this release is the one that drains and
		// closes it.
		newFS.release()
		oldFS.release()
		trace.Modes = append(trace.Modes, mode.String())
		trace.Worktrees = append(trace.Worktrees, sandboxLifecycleRelative(base, env.Sandbox.Git.WorktreeRoot))
		ownedScratch := env.ownedScratch.Dir
		env.Cleanup()
		if _, err := os.Stat(ownedScratch); err != nil {
			t.Fatalf("Cleanup(%s) did not retain the owned scratch for manual cleanup: %v", mode, err)
		}
		if err := env.ownedScratch.Cleanup(); err != nil {
			t.Fatalf("manual Cleanup(%s): %v", mode, err)
		}
	}

	// A nil/off policy must stay inert and never create a scratch directory.
	off := NewLocalExecutionEnvironment(worktree)
	off.sandboxTmpBase = tmpBase
	if err := off.EnableSandbox(nil); err != nil || off.Sandbox != nil || off.Wrapper != nil || off.ownedScratch != nil {
		t.Fatalf("EnableSandbox(nil) state err=%v sandbox=%v wrapper=%v tmp=%v", err, off.Sandbox, off.Wrapper, off.ownedScratch)
	}
	offPolicy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeOff}, host, worktree)
	if err != nil {
		t.Fatalf("resolve off: %v", err)
	}
	if err := off.EnableSandbox(&offPolicy); err != nil || off.Sandbox != &offPolicy || off.Wrapper != nil || off.ownedScratch != nil {
		t.Fatalf("EnableSandbox(off) state err=%v sandbox=%v wrapper=%v tmp=%v", err, off.Sandbox, off.Wrapper, off.ownedScratch)
	}
	off.Cleanup()

	// Both failure branches leave an environment fully unsandboxed and clean the
	// per-call scratch before returning.
	missingBinaryHost := host
	missingBinaryHost.BwrapPath = ""
	missingBinary := sandboxLifecyclePolicy(t, sandbox.ModeRestricted, missingBinaryHost, worktree)
	missingEnv := NewLocalExecutionEnvironment(worktree)
	missingEnv.sandboxTmpBase = tmpBase
	if err := missingEnv.EnableSandbox(missingBinary); err == nil || missingEnv.Sandbox != nil || missingEnv.Wrapper != nil || missingEnv.ownedScratch != nil {
		t.Fatalf("missing backend binary state err=%v sandbox=%v wrapper=%v tmp=%v", err, missingEnv.Sandbox, missingEnv.Wrapper, missingEnv.ownedScratch)
	}
	relativeBinaryHost := host
	relativeBinaryHost.BwrapPath = "relative-bwrap"
	relativeBinary := sandboxLifecyclePolicy(t, sandbox.ModeRestricted, relativeBinaryHost, worktree)
	relativeEnv := NewLocalExecutionEnvironment(worktree)
	relativeEnv.sandboxTmpBase = tmpBase
	if err := relativeEnv.EnableSandbox(relativeBinary); err == nil || relativeEnv.Sandbox != nil || relativeEnv.Wrapper != nil || relativeEnv.ownedScratch != nil {
		t.Fatalf("relative backend binary state err=%v sandbox=%v wrapper=%v tmp=%v", err, relativeEnv.Sandbox, relativeEnv.Wrapper, relativeEnv.ownedScratch)
	}

	// Re-provisioning retains an owned scratch before creating its replacement;
	// failure to create the replacement must likewise leave no half-sandbox state.
	reprovision := NewLocalExecutionEnvironment(worktree)
	reprovision.sandboxTmpBase = tmpBase
	if err := reprovision.EnableSandbox(sandboxLifecyclePolicy(t, sandbox.ModeRestricted, host, worktree)); err != nil {
		t.Fatalf("first reprovision EnableSandbox: %v", err)
	}
	firstScratch := reprovision.ownedScratch.Dir
	if err := reprovision.EnableSandbox(sandboxLifecyclePolicy(t, sandbox.ModeRestricted, host, worktree)); err != nil {
		t.Fatalf("second reprovision EnableSandbox: %v", err)
	}
	if reprovision.ownedScratch == nil || reprovision.ownedScratch.Dir == firstScratch {
		t.Fatalf("reprovision did not replace scratch: first=%q current=%v", firstScratch, reprovision.ownedScratch)
	}
	if _, err := os.Stat(firstScratch); err != nil {
		t.Fatalf("reprovision did not retain old scratch %q for manual cleanup: %v", firstScratch, err)
	}
	if err := os.RemoveAll(firstScratch); err != nil {
		t.Fatalf("manual cleanup of retained scratch %q: %v", firstScratch, err)
	}
	reprovision.Cleanup()

	unusableBase := filepath.Join(base, "not-a-directory")
	if err := os.WriteFile(unusableBase, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Scratch skips an unusable base for the next one. When no base serves, the
	// environment stays unsandboxed and nothing is left behind.
	processTemp := os.Getenv("TMPDIR")
	t.Setenv("TMPDIR", unusableBase)
	restoreBases := sandbox.SetWorldTempBasesForTesting(nil)
	before := sandboxLifecycleTree(t, base)
	tmpFailure := NewLocalExecutionEnvironment(worktree)
	tmpFailure.sandboxTmpBase = unusableBase
	if err := tmpFailure.EnableSandbox(sandboxLifecyclePolicy(t, sandbox.ModeRestricted, host, worktree)); err == nil || tmpFailure.Sandbox != nil || tmpFailure.Wrapper != nil || tmpFailure.ownedScratch != nil {
		t.Fatalf("no usable scratch base state err=%v sandbox=%v wrapper=%v tmp=%v", err, tmpFailure.Sandbox, tmpFailure.Wrapper, tmpFailure.ownedScratch)
	}
	if after := sandboxLifecycleTree(t, base); !slices.Equal(after, before) {
		t.Fatalf("a refused sandbox left something behind: %v, before %v", after, before)
	}
	nextBase := filepath.Join(base, "next-base")
	if err := errors.Join(os.Mkdir(nextBase, 0o700), os.Chmod(nextBase, 0o777|os.ModeSticky)); err != nil {
		t.Fatal(err)
	}
	sandbox.SetWorldTempBasesForTesting([]string{nextBase})
	if err := tmpFailure.EnableSandbox(sandboxLifecyclePolicy(t, sandbox.ModeRestricted, host, worktree)); err != nil {
		t.Fatalf("EnableSandbox with a second usable base: %v", err)
	}
	sandboxLifecycleAssertWithin(t, nextBase, tmpFailure.ownedScratch.Dir)
	sandboxLifecycleAssertWithin(t, nextBase, tmpFailure.Wrapper.TmpDir())
	tmpFailure.DisposeSandboxScratch()
	restoreBases()
	t.Setenv("TMPDIR", processTemp)

	// DisposeSandboxScratch owns both its cached fd layer and its fixture-local
	// scratch without waiting for or signalling any process.
	disposable := NewLocalExecutionEnvironment(worktree)
	disposable.sandboxTmpBase = tmpBase
	policy := sandboxLifecyclePolicy(t, sandbox.ModeRestricted, host, worktree)
	if err := disposable.EnableSandbox(policy); err != nil {
		t.Fatalf("EnableSandbox disposable: %v", err)
	}
	disposePath := disposable.ownedScratch.Dir
	built := disposable.sandbox()
	if built == nil {
		t.Fatal("EnableSandbox disposable did not build a file-tool layer to dispose")
	}
	built.release()
	disposable.DisposeSandboxScratch()
	if disposable.ownedScratch != nil || disposable.sbfs != nil {
		t.Fatal("DisposeSandboxScratch retained owned state")
	}
	if _, err := os.Stat(disposePath); !os.IsNotExist(err) {
		t.Fatalf("DisposeSandboxScratch did not remove %q: %v", disposePath, err)
	}

	// A manually built wrapper without resolver inputs cannot re-root. The child
	// must fail closed as a unit rather than carrying one half of the sandbox.
	divergent := NewLocalExecutionEnvironment(worktree)
	divergent.Sandbox = sandboxLifecyclePolicy(t, sandbox.ModeWorkspaceWrite, host, worktree)
	literal, err := sandbox.NewWrapper(sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite, Backend: sandbox.BackendBwrap}, "/fixture/bwrap", sandbox.SessionDirs{Scratch: filepath.Join(tmpBase, "literal")})
	if err != nil {
		t.Fatalf("NewWrapper literal: %v", err)
	}
	divergent.Wrapper = literal
	failedChild := divergent.WithWorkingDirectory(lane)
	if failedChild.SandboxReRootError() == nil || failedChild.Sandbox != nil || failedChild.Wrapper != nil {
		t.Fatalf("divergent re-root did not fail closed: err=%v sandbox=%v wrapper=%v", failedChild.SandboxReRootError(), failedChild.Sandbox != nil, failedChild.Wrapper != nil)
	}

	// A literal enforced policy cannot be re-rooted or converted to a control
	// policy because it carries no resolver inputs. Both callers must surface that
	// refusal instead of preserving an old worktree's grants.
	unrootable := NewLocalExecutionEnvironment(worktree)
	unrootable.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite}
	if child := unrootable.WithWorkingDirectory(lane); child.SandboxReRootError() == nil || child.Sandbox != nil || child.Wrapper != nil {
		t.Fatalf("literal policy re-root did not fail closed: err=%v sandbox=%v wrapper=%v", child.SandboxReRootError(), child.Sandbox != nil, child.Wrapper != nil)
	}
	if err := unrootable.UseControlPolicy(worktree); err == nil {
		t.Fatal("literal policy UseControlPolicy unexpectedly succeeded")
	}

	// Wrapper configuration is inspected, never executed. It must scrub secrets,
	// clear inherited descriptors, and put the bwrap binary first in argv.
	wrapped := NewLocalExecutionEnvironment(worktree)
	wrapped.sandboxTmpBase = tmpBase
	if err := wrapped.EnableSandbox(sandboxLifecyclePolicy(t, sandbox.ModeWorkspaceWrite, host, worktree)); err != nil {
		t.Fatalf("EnableSandbox wrapped: %v", err)
	}
	scratch := wrapped.ownedScratch.Dir
	sandboxLifecycleAssertWithin(t, tmpBase, scratch)
	fd, err := os.CreateTemp(base, "descriptor")
	if err != nil {
		t.Fatalf("create extra descriptor: %v", err)
	}
	defer fd.Close()                                 //nolint:errcheck
	cmd := exec.Command("/fixture/tool", "argument") //nolint:noctx // configured only, never started
	// ApplyEnvFloor is deliberately layered on the already-secret-scrubbed
	// ExecCommand environment. Exercise the floor's own ssh-agent/cloud drops
	// here; TestCommandEnvironment_CallerExtraLayersOverCachedBase covers the
	// preceding secret scrub.
	cmd.Env = []string{"PATH=/fixture/bin", "SSH_AUTH_SOCK=/fixture/agent.sock", "AWS_ACCESS_KEY_ID=secret"}
	cmd.ExtraFiles = []*os.File{fd}
	if err := wrapCommandForSandbox(cmd, wrapped.Wrapper, worktree); err != nil {
		t.Fatalf("wrapCommandForSandbox: %v", err)
	}
	defer func() { _ = sandbox.Admit(context.Background(), cmd) }()
	if cmd.Path != "/fixture/bwrap" || len(cmd.Args) == 0 || cmd.Args[0] != "/fixture/bwrap" || slices.Contains(cmd.ExtraFiles, fd) {
		t.Fatalf("wrapped command = path=%q args=%v extra=%v", cmd.Path, cmd.Args, cmd.ExtraFiles)
	}
	child := sandboxtest.ConfinedChildEnv(t, cmd)
	_, agentSock := child["SSH_AUTH_SOCK"]
	_, awsKey := child["AWS_ACCESS_KEY_ID"]
	tmp := wrapped.Wrapper.TmpDir()
	if agentSock || awsKey || child["EVENER_SCRATCH_DIR"] != scratch || child["TMPDIR"] != tmp {
		t.Fatalf("wrapped command environment did not enforce sandbox floor: %v", child)
	}
	trace.WrapperArgv = sandboxLifecycleNormalizedArgv(base, scratch, tmp, cmd.Args)
	escaped := ShellEscapeArgs("plain", "", "semi;"+string(program), "quote'x")
	if !strings.Contains(escaped, "''") || !strings.Contains(escaped, "'semi;") || !strings.Contains(escaped, `'\''`) {
		t.Fatalf("ShellEscapeArgs did not preserve shell boundaries: %q", escaped)
	}
	trace.EscapedArgs = escaped
	wrapped.Cleanup()
	if _, err := os.Stat(scratch); err != nil {
		t.Fatalf("wrapped Cleanup did not retain scratch %q: %v", scratch, err)
	}
	wrapped.DisposeSandboxScratch()
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("manual wrapped scratch cleanup did not remove %q: %v", scratch, err)
	}

	trace.Escaped = sandboxLifecycleAnyEscaped(base, trace.Worktrees)
	if trace.Escaped {
		t.Fatalf("sandbox lifecycle trace escaped fixture: %#v", trace)
	}
	return trace
}

// sandboxLifecycleTree lists every path under base.
func sandboxLifecycleTree(t *testing.T, base string) []string {
	t.Helper()
	var paths []string
	if err := filepath.WalkDir(base, func(path string, _ os.DirEntry, err error) error {
		paths = append(paths, path)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return paths
}

func sandboxLifecyclePolicy(t *testing.T, mode sandbox.Mode, host sandbox.HostFacts, worktree string) *sandbox.ResolvedPolicy {
	t.Helper()
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, host, worktree)
	if err != nil {
		t.Fatalf("resolve %s policy: %v", mode, err)
	}
	return &policy
}

func sandboxLifecycleAssertWithin(t *testing.T, base, value string) {
	t.Helper()
	rel, err := filepath.Rel(base, value)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("path %q escaped fixture base %q (rel=%q err=%v)", value, base, rel, err)
	}
}

func sandboxLifecycleRelative(base, value string) string {
	rel, err := filepath.Rel(base, value)
	if err != nil {
		return value
	}
	return rel
}

func sandboxLifecycleRelativeSlice(base string, values []string) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = strings.ReplaceAll(value, base, "$ROOT")
	}
	return result
}

func sandboxLifecycleNormalizedArgv(base, scratch, tmp string, values []string) []string {
	result := make([]string, len(values))
	for i, value := range values {
		value = strings.ReplaceAll(value, scratch, "$SCRATCH")
		value = strings.ReplaceAll(value, tmp, "$SESSION_TMP")
		result[i] = strings.ReplaceAll(value, base, "$ROOT")
	}
	return result
}

func sandboxLifecycleAnyEscaped(base string, values []string) bool {
	for _, value := range values {
		if strings.HasPrefix(value, "$ROOT") || !filepath.IsAbs(value) {
			continue
		}
		rel, err := filepath.Rel(base, value)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
