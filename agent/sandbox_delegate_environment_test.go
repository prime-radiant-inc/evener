package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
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

func requirePrepareFault(t *testing.T, point, dir string, policy *sandbox.SandboxPolicy) {
	t.Helper()
	s := sbxDelegateSession(t, sbxBwrapFacts(t.TempDir()))
	sbxSetParentEnv(t, s, t.TempDir())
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
	s := sbxDelegateSession(t, sbxBwrapFacts(t.TempDir()))
	sbxSetParentEnv(t, s, t.TempDir())
	env, ownsFresh, err := s.prepareSubagentEnvironment("", nil)
	if err != nil || env == nil || env != s.currentEnv() || ownsFresh {
		t.Fatalf("inherit: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
	}
}

func TestPrepareSubagentEnvironment_WorkingDirSuccess(t *testing.T) {
	t.Parallel()
	s := sbxDelegateSession(t, sbxBwrapFacts(t.TempDir()))
	sbxSetParentEnv(t, s, t.TempDir())
	dir := realTempDirForTest(t)
	env, ownsFresh, err := s.prepareSubagentEnvironment(dir, nil)
	if err != nil || env == nil || env == s.currentEnv() || !ownsFresh {
		t.Fatalf("re-root: env=%T ownsFresh=%v err=%v", env, ownsFresh, err)
	}
	if got := env.WorkingDirectory(); got != dir {
		t.Fatalf("delegate working directory = %q, want %q", got, dir)
	}
}
