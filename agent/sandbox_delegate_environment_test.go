package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

func TestProvisionRestoredSandbox_Off(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{Sandbox: "off"}
	if err := provisionRestoredSandbox(cfg, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestProvisionRestoredSandbox_NonLocalWithMode(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{Sandbox: "read-only"}
	err := provisionRestoredSandbox(cfg, nil)
	if err == nil {
		t.Fatal("expected error for non-local env with non-off mode")
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); ok {
		t.Fatalf("non-local environment reached sandbox resolution: %v", err)
	}
}

func unsandboxedDelegateParent(t *testing.T) *Session {
	t.Helper()
	s := sbxDelegateSession(t, sbxBwrapFacts(t.TempDir()))
	sbxSetParentEnv(t, s, t.TempDir())
	return s
}

func requirePrepareFault(t *testing.T, point, dir string, policy *sandbox.SandboxPolicy) {
	t.Helper()
	s := unsandboxedDelegateParent(t)
	fault := errors.New(point)
	var reached bool
	s.cfg.testOnly.subagentPrepareFault = func(step string) error {
		if step == point {
			reached = true
			return fault
		}
		return nil
	}
	env, ownsFresh, err := s.prepareSubagentEnvironment(dir, policy)
	if !reached || err == nil || env != nil || ownsFresh {
		t.Fatalf("prepare at %s: reached=%v env=%T ownsFresh=%v err=%v", point, reached, env, ownsFresh, err)
	}
	// The two environment type checks reject an unsupported operation outright.
	// Re-rooting, resolving and enabling instead wrap the underlying cause.
	if point != "working_dir_env" && point != "sandbox_env" && !errors.Is(err, fault) {
		t.Fatalf("prepare at %s lost its cause: %v", point, err)
	}
}

func TestPrepareSubagentEnvironment_WorkingDirEnvFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "working_dir_env", "/some/dir", nil)
}

func TestPrepareSubagentEnvironment_SandboxRerootFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_reroot", t.TempDir(), nil)
}

func TestPrepareSubagentEnvironment_SandboxEnvFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_env", "", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
}

func TestPrepareSubagentEnvironment_SandboxResolveFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_resolve", "", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
}

func TestPrepareSubagentEnvironment_SandboxEnableFault(t *testing.T) {
	t.Parallel()
	requirePrepareFault(t, "sandbox_enable", "", &sandbox.SandboxPolicy{Mode: sandbox.ModeReadOnly})
}

func TestPrepareSubagentEnvironment_NoWorkingDirNoSandbox(t *testing.T) {
	t.Parallel()
	s := unsandboxedDelegateParent(t)
	env, ownsFresh, err := s.prepareSubagentEnvironment("", nil)
	if err != nil || env == nil || env != s.currentEnv() || ownsFresh {
		t.Fatalf("inherit: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
	}
}

func TestPrepareSubagentEnvironment_WorkingDirSuccess(t *testing.T) {
	t.Parallel()
	s := unsandboxedDelegateParent(t)
	dir := realTempDirForTest(t)
	env, ownsFresh, err := s.prepareSubagentEnvironment(dir, nil)
	if err != nil || env == nil || env == s.currentEnv() || !ownsFresh {
		t.Fatalf("re-root: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
	}
	if got := env.WorkingDirectory(); got != dir {
		t.Fatalf("delegate working directory = %q, want %q", got, dir)
	}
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

// TestRestoreOnAnUnconfirmedHostResumesWithTheSandboxPending: a session
// persisted sandboxed resumes on a host whose bwrap check has not answered,
// with its box enforced but unconfirmed, instead of failing the resume.
func TestRestoreOnAnUnconfirmedHostResumesWithTheSandboxPending(t *testing.T) {
	t.Parallel()
	env, err := restoreWithSandbox(t, "workspace-write", sandboxtest.FakeProber{Facts: sbxUnconfirmedBwrapFacts(t.TempDir())})
	if err != nil {
		t.Fatalf("an unanswered host check must not fail the resume: %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() || !env.Sandbox.Unconfirmed() {
		t.Fatalf("the resumed sandbox must be enforced and unconfirmed, got %+v", env.Sandbox)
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
