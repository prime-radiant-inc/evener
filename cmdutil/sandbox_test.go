package cmdutil

import (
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

func TestProvisionSandboxWithHostFallsBackOnRelativeMCPOAuthStoreRoot(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	net := true
	root := filepath.Join(t.TempDir(), "custom-state", "mcp-oauth")
	host := sandbox.HostFacts{
		OS:                      "linux",
		Home:                    t.TempDir(),
		BwrapPath:               "/usr/bin/bwrap",
		BwrapRecheck:            sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckInconclusive }),
		EvenerMCPOAuthStoreRoot: "relative/mcp-oauth",
	}
	cfg := agent.SessionConfig{
		Sandbox:           sandbox.ModeWorkspaceWrite.String(),
		SandboxNet:        &net,
		MCPOAuthStoreRoot: root,
	}
	if err := ProvisionSandboxWithHost(env, &cfg, env.WorkingDirectory(), host); err != nil {
		t.Fatalf("ProvisionSandboxWithHost: %v", err)
	}
	record := filepath.Join(root, "tokens", "credential.json")
	if env.Sandbox == nil || env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
		t.Fatalf("ProvisionSandboxWithHost did not mask cfg.MCPOAuthStoreRoot %q when host carried relative path: sandbox=%+v", root, env.Sandbox)
	}
}

func TestProvisionSandboxWithHostMasksSessionMCPOAuthStoreRootAlongsideEnvPath(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	net := true
	envRoot := filepath.Join(t.TempDir(), "env-state", "mcp-oauth")
	sessionRoot := filepath.Join(t.TempDir(), "session-state", "mcp-oauth")
	host := sandbox.HostFacts{
		OS:                      "linux",
		Home:                    t.TempDir(),
		BwrapPath:               "/usr/bin/bwrap",
		BwrapRecheck:            sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckInconclusive }),
		EvenerMCPOAuthStoreRoot: envRoot,
	}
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
