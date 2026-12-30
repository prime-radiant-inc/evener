package cmdutil

import (
	"errors"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

// TestParseSandboxNet: on/off/empty map correctly (case- and space-insensitive);
// anything else errors.
func TestParseSandboxNet(t *testing.T) {
	cases := []struct {
		in   string
		want bool
		err  bool
	}{
		{"on", true, false},
		{"off", false, false},
		{"", true, false},
		{"ON", true, false},
		{" off ", false, false},
		{"yes", false, true},
	}
	for _, tc := range cases {
		got, err := ParseSandboxNet(tc.in)
		if tc.err {
			if err == nil {
				t.Errorf("ParseSandboxNet(%q) should error", tc.in)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ParseSandboxNet(%q) = %v, %v; want %v, nil", tc.in, got, err, tc.want)
		}
	}
}

// ProvisionSandbox picks the session's ID itself, for the off short-circuit as
// much as for an enforced mode, so every caller hands the sandbox a session ID
// to mint its scratch under.
func TestProvisionSandboxPicksAFreshSessionIDBeforeProvisioning(t *testing.T) {
	cfg := agent.SessionConfig{}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	if err := ProvisionSandbox(env, &cfg, env.WorkingDirectory(), nil); err != nil {
		t.Fatalf("ProvisionSandbox: %v", err)
	}
	if cfg.SessionID == "" {
		t.Fatal("ProvisionSandbox left the session without an ID")
	}
}

func pendingBwrapCheck() *sandbox.BackendRecheck {
	return sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckInconclusive })
}

func sandboxTestEnvironment(t *testing.T, recheck *sandbox.BackendRecheck) (*execenv.LocalExecutionEnvironment, sandbox.HostFacts) {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	return env, sandbox.HostFacts{
		OS:           "linux",
		Home:         t.TempDir(),
		BwrapPath:    "/usr/bin/bwrap",
		BwrapRecheck: recheck,
	}
}

func TestProvisionSandboxWithHostMasksSessionMCPOAuthStoreRootAlongsideEnvPath(t *testing.T) {
	t.Parallel()
	env, host := sandboxTestEnvironment(t, pendingBwrapCheck())
	net := true
	envRoot := filepath.Join(t.TempDir(), "env-state", "mcp-oauth")
	sessionRoot := filepath.Join(t.TempDir(), "session-state", "mcp-oauth")
	host.AddSessionCredentialDirs(envRoot, "")
	cfg := agent.SessionConfig{
		Sandbox:           sandbox.ModeWorkspaceWrite.String(),
		SandboxNet:        &net,
		MCPOAuthStoreRoot: sessionRoot,
	}
	if err := ProvisionSandboxWithHost(env, &cfg, env.WorkingDirectory(), host); err != nil {
		t.Fatalf("ProvisionSandboxWithHost: %v", err)
	}
	for _, dir := range []string{envRoot, sessionRoot} {
		record := filepath.Join(dir, "tokens", "credential.json")
		if env.Sandbox == nil || env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
			t.Fatalf("ProvisionSandboxWithHost failed to mask %q alongside env/session root: sandbox=%+v", dir, env.Sandbox)
		}
	}
}

// A sandboxed session whose workspace contains its own state dir refuses to
// start.
func TestProvisionSandboxWithHostRefusesAWorkspaceContainingTheStateDir(t *testing.T) {
	t.Parallel()
	env, host := sandboxTestEnvironment(t, pendingBwrapCheck())
	workspace := env.WorkingDirectory()
	net := true
	cfg := agent.SessionConfig{
		Sandbox:    sandbox.ModeWorkspaceWrite.String(),
		SandboxNet: &net,
		StateDir:   filepath.Join(workspace, ".evener-state"),
	}
	err := ProvisionSandboxWithHost(env, &cfg, workspace, host)
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Fatalf("a workspace containing the state dir was not refused: %v", err)
	}
	if env.Sandbox != nil {
		t.Fatalf("a refused session was left with a sandbox: %+v", env.Sandbox)
	}
}

// A session whose host bwrap check has not answered starts with its sandbox
// unconfirmed; a host that answered "no" still refuses to start sandboxed.
func TestProvisionSandboxStartsUnconfirmedOnlyWhileTheHostCheckHasNotAnswered(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		recheck     *sandbox.BackendRecheck
		wantRefusal bool
	}{
		{"check has not answered", pendingBwrapCheck(), false},
		{"check answered no", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, host := sandboxTestEnvironment(t, tc.recheck)
			cfg := agent.SessionConfig{Sandbox: sandbox.ModeWorkspaceWrite.String()}

			err := ProvisionSandboxWithHost(env, &cfg, env.WorkingDirectory(), host)
			if tc.wantRefusal {
				var refusal *sandbox.RefusalError
				if !errors.As(err, &refusal) || refusal.Kind != sandbox.RefusalDefinitive {
					t.Fatalf("a definitive no must refuse the session, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("an unanswered check must not refuse the session: %v", err)
			}
			if env.Sandbox == nil || !env.Sandbox.Enforced() || !env.Sandbox.Unconfirmed() {
				t.Fatalf("the session must start with its sandbox enforced but unconfirmed, got %+v", env.Sandbox)
			}
		})
	}
}
