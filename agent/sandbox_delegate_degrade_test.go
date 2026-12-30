package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
)

// sbxNoBackendFacts describes the host the read-only delegate regression was
// measured on: an ordinary unprivileged Linux container where bubblewrap cannot
// namespace, so no backend can enforce any sandboxed mode.
func sbxNoBackendFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home}
}

// TestReadOnlyDelegateSandbox_NoDegradeWhenSecureOpenIsUnavailable catches a
// Linux host being classified from GOOS alone even though its kernel or seccomp
// policy refuses openat2. Such a delegate would launch and then fail every file
// operation, so it must keep the enforced request and refuse before launch.
func TestReadOnlyDelegateSandbox_NoDegradeWhenSecureOpenIsUnavailable(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	parent.cfg.testOnly.fileToolEnforceable = func() bool { return false }
	sbxSetParentEnv(t, parent, lane)

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeReadOnly {
		t.Fatalf("derived scope without secure-open support = %+v, want an unmodified read-only box", policy)
	}
	if _, _, err := parent.prepareSubagentEnvironment("", policy); err == nil {
		t.Fatal("a host without a kernel sandbox or working secure-open primitive must refuse the spawn")
	}
}

// TestExplicitReadOnlyDelegateSandboxStillFailsClosed: only the DERIVED scope
// degrades. A caller that states the contract — sandbox="read-only" — must not
// silently receive a weaker one, so its request keeps ModeReadOnly and the spawn
// fails closed with the resolver's typed refusal.
func TestExplicitReadOnlyDelegateSandboxStillFailsClosed(t *testing.T) {
	lane, home := sbxLane(t)
	facts := sbxNoBackendFacts(home)
	parent := sbxDelegateSession(t, facts)
	sbxSetParentEnv(t, parent, lane)

	requested, err := parent.requestedDelegateSandbox(delegateArgs{Sandbox: "read-only"}, []string{"read_file"})
	if err != nil {
		t.Fatalf("request read-only delegate: %v", err)
	}
	if requested == nil || requested.Mode != sandbox.ModeReadOnly || requested.WriteBlocked {
		t.Fatalf("an explicit read-only request = %+v, want an unmodified read-only box", requested)
	}

	_, _, err = parent.prepareSubagentEnvironment("", requested)
	if err == nil {
		t.Fatal("an explicit read-only request must fail closed where no backend can enforce it")
	}
	if refusal, ok := errors.AsType[*sandbox.RefusalError](err); !ok || refusal.Kind != sandbox.RefusalDefinitive || refusal.Mode != sandbox.ModeReadOnly || !refusal.Net || refusal.RequiredBackend != "" {
		t.Fatalf("explicit refusal = %#v (%v), want a definitive read-only refusal without a backend", refusal, err)
	}
}

// TestDegradedReadOnlyDelegateFileToolsRefuseWrites is the enforcement the
// degrade rests on: a real delegate, spawned from the derived scope on a host
// with no sandbox backend, cannot write the shared workspace through its file
// tools. Its reads work and its own scratch dir is writable, so the delegate is
// useful — it just cannot touch the parent's deliverable.
func TestDegradedReadOnlyDelegateFileToolsRefuseWrites(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	sbxSetParentEnv(t, parent, lane)

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	prepared := prepareWithDelegateSandbox(t, parent, lane, policy)
	child, ok := prepared.sub.sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("child env must be a LocalExecutionEnvironment")
	}
	if child.Sandbox == nil || child.Sandbox.Enforced() || !child.Sandbox.FileToolConfined() {
		t.Fatalf("child box = %+v, want an unenforced but file-tool-confined policy", child.Sandbox)
	}
	if child.KernelWrapper() != nil {
		t.Error("a host with no backend must give the child no kernel wrapper")
	}

	deliverable := filepath.Join(lane, "deliverable.md")
	if err := os.WriteFile(deliverable, []byte("the parent's work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := child.WriteFile(filepath.Join(lane, "new.txt"), "clobber"); err == nil {
		t.Fatal("a read-only delegate must not write the shared workspace")
	} else if _, ok := errors.AsType[*sandbox.DeniedError](err); !ok {
		t.Fatalf("workspace write refusal = %T (%v), want a typed *sandbox.DeniedError", err, err)
	}
	if _, err := child.EditFile(deliverable, "the parent's work", "destroyed", false); err == nil {
		t.Fatal("a read-only delegate must not edit the parent's deliverable")
	}
	if got, _ := os.ReadFile(deliverable); string(got) != "the parent's work\n" {
		t.Fatalf("a denied edit mutated the deliverable: %q", got)
	}

	if got, err := child.ReadFile(deliverable, nil, nil); err != nil || !strings.Contains(got, "the parent's work") {
		t.Fatalf("the delegate must keep reading: got %q err %v", got, err)
	}
	scratch := child.SessionScratchDir()
	if scratch == "" {
		t.Fatal("a degraded read-only delegate must still get a scratch dir to write into")
	}
	if _, err := child.WriteFile(filepath.Join(scratch, "findings.md"), "what I found\n"); err != nil {
		t.Fatalf("the delegate's own scratch dir must stay writable: %v", err)
	}
	// The parent is told about the temp directory too, not only the scratch.
	if advisory := degradedReadOnlyDelegateAdvisory(child); !strings.Contains(advisory, "$"+envvars.TmpDir.Name) {
		t.Fatalf("the parent advisory must name the other writable directory: %q", advisory)
	}
}

// TestDegradedDelegateSpawnFailureReleasesItsScratchLease: the degraded box
// provisions a scratch dir like any other per-delegate sandbox, so a spawn that
// fails after provisioning must release it. The scratch holds a flock lease
// until it is retained or cleaned, and the crashed-scratch sweeper only
// reclaims candidates whose lease it can acquire — so a leaked lease survives
// the sweeper for the daemon's whole uptime. Driven through the real abort path
// (a nil child client fails NewSession after the environment is prepared). Not
// parallel: it isolates TMPDIR to observe the scratch base.
func TestDegradedDelegateSpawnFailureReleasesItsScratchLease(t *testing.T) {
	isolated := t.TempDir()
	t.Setenv("TMPDIR", isolated)

	lane, home := sbxLane(t)
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	s := newSession(t, withClient(client), withDir(lane), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, "sbx-degrade-leak-*"),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       sandboxtest.FakeProber{Facts: sbxNoBackendFacts(home)},
			childClientFactory:  func() *llm.Client { return nil },
		},
	}))
	if before := sandboxScratchDirs(t, isolated); len(before) != 0 {
		t.Fatalf("isolated tmp base must start free of sandbox scratch, got %v", before)
	}

	// A read-only agent type derives the degraded box on its own.
	res := s.createDelegate(context.Background(), delegateArgs{Task: "child task", AgentType: "explorer"})
	if res.Err == nil {
		t.Fatal("expected NewSession to fail with a nil child client")
	}
	kept := sandboxScratchDirs(t, isolated)
	if len(kept) == 0 {
		t.Fatal("the failed start kept no scratch, so the lease check below would prove nothing")
	}
	for _, dir := range kept {
		if scratchLeaseHeld(t, filepath.Join(sandbox.UserTempDir(isolated), dir)) {
			t.Errorf("degraded delegate scratch %s still holds its lease after the failed start", dir)
		}
	}
}

// TestDegradedReadOnlyBoundaryDisclosesUnsandboxedShellCapabilities protects the
// structured facts both parent- and delegate-facing renderers consume. It catches
// a disclosure that narrows the residual gap to writes while omitting host reads
// or network access, without pinning model-facing prose.
func TestDegradedReadOnlyBoundaryDisclosesUnsandboxedShellCapabilities(t *testing.T) {
	t.Parallel()
	boundary, ok := degradedReadOnlyBoundaryFor(sandbox.ModeOff, true)
	if !ok {
		t.Fatal("write-blocked off must report the degraded read-only boundary")
	}
	if boundary.ShellSandboxed {
		t.Error("the degraded delegate must not report its shell as sandboxed")
	}
	if !boundary.ShellMayReadHostFiles || !boundary.ShellMayWriteHostFiles {
		t.Errorf("degraded shell host file access = read:%v write:%v, want both allowed",
			boundary.ShellMayReadHostFiles, boundary.ShellMayWriteHostFiles)
	}
	if !boundary.ShellNetworkUnrestricted {
		t.Error("the degraded delegate must report unrestricted shell network access")
	}
	for _, tc := range []struct {
		mode         sandbox.Mode
		writeBlocked bool
	}{
		{mode: sandbox.ModeOff},
		{mode: sandbox.ModeReadOnly, writeBlocked: true},
	} {
		if _, ok := degradedReadOnlyBoundaryFor(tc.mode, tc.writeBlocked); ok {
			t.Errorf("mode=%v writeBlocked=%v reported a degraded boundary", tc.mode, tc.writeBlocked)
		}
	}
}

// TestCreateExplorerDelegateDegradesInsteadOfRefusing drives the reported
// regression end to end: delegate(agent_type="explorer") with NO sandbox argument,
// on a host where no backend can enforce read-only. It must launch — the caller
// asked for an agent type, not for an OS sandbox.
func TestCreateExplorerDelegateDegradesInsteadOfRefusing(t *testing.T) {
	root := newNoBackendDelegateSession(t)

	result := root.createDelegate(context.Background(), delegateArgs{
		Task:      "investigate the failing test",
		AgentType: "explorer",
	})
	if result.Err != nil {
		t.Fatalf("an explorer delegate must launch on a host with no sandbox backend, got %v", result.Err)
	}
	if result.DelegateID == "" {
		t.Fatalf("degraded explorer delegate returned no delegate_id: %+v", result)
	}
}

// TestDegradedWorktreeIsolationDoesNotAddKernelConfinement proves a worktree lane
// changes where the delegate works but cannot add the missing host sandbox.
func TestDegradedWorktreeIsolationDoesNotAddKernelConfinement(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	sbxSetParentEnv(t, parent, lane)

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	// The isolation path (an explicit working dir) is what the advisory would be
	// pointing at. It confines nothing more: no backend, so no kernel wrapper.
	isolated, _, err := parent.prepareSubagentEnvironment(lane, policy)
	if err != nil {
		t.Fatalf("prepareSubagentEnvironment(isolated): %v", err)
	}
	le, ok := isolated.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("isolated env must be a LocalExecutionEnvironment")
	}
	t.Cleanup(le.DisposeSandboxScratch)
	if le.KernelWrapper() != nil {
		t.Fatal("this host has no backend; an isolated delegate must be no more confined than a shared one")
	}
}

// TestInheritedDegradedWorktreeProvisionsScratchBeforeFileToolUse catches an
// isolated child inheriting a wrapperless write block without re-running
// EnableSandbox. The child must own its scratch before its first file tool builds
// the cached enforcement layer, or the later shell scratch never becomes writable
// through that cache.
func TestInheritedDegradedWorktreeProvisionsScratchBeforeFileToolUse(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	sbxSetParentEnv(t, parent, lane)
	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	degraded, _, err := parent.prepareSubagentEnvironment("", policy)
	if err != nil {
		t.Fatalf("prepare degraded parent environment: %v", err)
	}
	parent.mu.Lock()
	parent.env = degraded
	parent.mu.Unlock()

	childLane := filepath.Join(filepath.Dir(lane), "isolated-child")
	if err := os.MkdirAll(childLane, 0o755); err != nil {
		t.Fatal(err)
	}
	childEnv, ownsFresh, err := parent.prepareSubagentEnvironment(childLane, nil)
	if err != nil {
		t.Fatalf("prepare inherited child environment: %v", err)
	}
	child, ok := childEnv.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("inherited child env must be a LocalExecutionEnvironment")
	}
	if !ownsFresh {
		t.Fatal("an isolated inherited child must own its fresh environment")
	}
	t.Cleanup(child.DisposeSandboxScratch)

	scratch := child.SessionScratchDir()
	if scratch == "" {
		t.Fatal("an inherited wrapperless write block must provision scratch before file-tool use")
	}
	if _, err := child.WriteFile(filepath.Join(scratch, "findings.md"), "ready\n"); err != nil {
		t.Fatalf("the first file-tool use must write the inherited child's scratch: %v", err)
	}
	if _, ok := degradedReadOnlyBoundaryFromEnv(child); !ok {
		t.Fatal("the inherited child's effective environment must report its degraded boundary")
	}
}

// TestDegradedParentPropagatesItsWriteBlock: WriteBlocked is a FLOOR, built so a
// child can never drop it. A degraded parent's block is real — its file tools deny
// every workspace write — so it must reach its own children too, both as the
// floor an explicit child request is checked against and as the box a restoring
// child inherits. Reading that axis through the OS-sandbox predicate reported
// false and silently dropped the floor.
func TestDegradedParentPropagatesItsWriteBlock(t *testing.T) {
	t.Parallel()
	_, home := sbxLane(t)
	parent := sbxDelegateSession(t, sbxNoBackendFacts(home))
	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	env, _, err := parent.prepareSubagentEnvironment("", policy)
	if err != nil {
		t.Fatalf("prepareSubagentEnvironment: %v", err)
	}
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("degraded env must be a LocalExecutionEnvironment")
	}
	t.Cleanup(le.DisposeSandboxScratch)

	floor := delegatebox.Parent(le)
	if !floor.WriteBlocked {
		t.Errorf("a degraded parent must report its write block to its children, got %+v", floor)
	}

	// The floor is what an explicitly write-capable child request is refused
	// against, and what a child with no request of its own inherits.
	sub := sbxDelegateSession(t, sbxNoBackendFacts(home))
	sub.mu.Lock()
	sub.env = le
	sub.mu.Unlock()
	if _, err := sub.requestedDelegateSandbox(delegateArgs{Sandbox: sandbox.ModeWorkspaceWrite.String()}, nil); err == nil {
		t.Error("a write-capable child under a write-blocked parent must be refused")
	}
	descriptor := delegatestore.Descriptor{ToolNameCeiling: []string{"read_file", "shell"}}
	inherited, err := delegatebox.Restore(&descriptor, sub.currentEnv, sub.delegateSandboxHost, sub.delegateFileToolEnforceable)
	if err != nil {
		t.Fatalf("a child restoring under a degraded parent must inherit its box, not fail: %v", err)
	}
	if inherited == nil || !inherited.WriteBlocked {
		t.Fatalf("restored child floor = %+v, want the parent's write block", inherited)
	}
}

// newNoBackendDelegateSession builds a delegate-capable root session on a host
// where no sandbox backend can enforce any mode — the ordinary unprivileged
// container the regression was measured on.
func newNoBackendDelegateSession(t *testing.T) *Session {
	t.Helper()
	workspace := realTempDirForTest(t)
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       sandboxtest.FakeProber{Facts: sbxNoBackendFacts(t.TempDir())},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

func failedRecheckHost(home string) sandbox.HostFacts {
	return sandbox.HostFacts{
		OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap",
		BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckFailed }),
	}
}

// TestARecheckThatAnswersNoRestoresTheNoBackendDelegateBehavior: once the
// host's recheck answers no, delegates see the host exactly as one that
// answered no at probe time: no sandbox modes on offer, and a derived
// read-only scope degrades to confined file tools.
func TestARecheckThatAnswersNoRestoresTheNoBackendDelegateBehavior(t *testing.T) {
	t.Parallel()
	facts := failedRecheckHost(t.TempDir())
	parent := sbxDelegateSession(t, facts)
	facts.BwrapRecheck.Outcome(context.Background())

	if schema := parent.delegateSandboxSchemaForEnv(parent.env); schema.Available {
		t.Fatalf("a host whose recheck answered no must offer no sandbox modes: %+v", schema)
	}
	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeOff || !policy.WriteBlocked {
		t.Fatalf("read-only delegate after a definitive recheck = %+v, want the degraded off/write-blocked scope", policy)
	}
}

// TestASandboxedParentNeverDegradesItsDelegatesAfterARecheckAnswersNo: a
// parent that started sandboxed while its host check had not answered keeps
// its delegates inside a sandbox when the check later answers no. The degraded
// scope would hand the delegate an unconfined shell, wider than the box the
// user selected for the parent.
func TestASandboxedParentNeverDegradesItsDelegatesAfterARecheckAnswersNo(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := failedRecheckHost(home)
	parent := sbxDelegateSession(t, facts)
	sbxSandboxedParent(t, parent, facts, lane)
	facts.BwrapRecheck.Outcome(context.Background())

	policy, _ := parent.readOnlyDelegateSandbox()
	if policy != nil && policy.Mode == sandbox.ModeOff {
		t.Fatalf("a sandboxed parent's delegate degraded to %+v, an unconfined shell", policy)
	}
}

// TestUnconfirmedHostKeepsDelegateSandboxesAndNeverDegrades: a host whose bwrap
// check has not answered is not a host without a backend. The delegate tool
// keeps offering its modes, and a derived read-only scope stays a real
// read-only box that waits for confirmation rather than falling back to
// confined file tools with an unconfined shell.
func TestUnconfirmedHostKeepsDelegateSandboxesAndNeverDegrades(t *testing.T) {
	t.Parallel()
	lane, home := sbxLane(t)
	facts := sbxUnconfirmedBwrapFacts(home)
	parent := sbxDelegateSession(t, facts)

	if schema := parent.delegateSandboxSchemaForEnv(parent.env); !schema.Available || len(schema.Modes) == 0 {
		t.Fatalf("the delegate tool must keep offering sandbox modes while the check is inconclusive: %+v", schema)
	}

	policy, err := parent.readOnlyDelegateSandbox()
	if err != nil {
		t.Fatalf("readOnlyDelegateSandbox: %v", err)
	}
	if policy == nil || policy.Mode != sandbox.ModeReadOnly {
		t.Fatalf("read-only delegate on an unconfirmed host = %+v, want a read-only box, never the degraded fallback", policy)
	}
	rp, err := sandbox.Resolve(*policy, facts, lane)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !rp.Unconfirmed() {
		t.Fatal("the delegate's box must wait for the host check before any command runs")
	}
}
