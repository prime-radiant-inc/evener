package main

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

func TestCLIMCPOAuthStoreRootResolution(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
	t.Setenv("EVENER_HUB_SPAWNED", "")
	stateDir := filepath.Join(t.TempDir(), "session-state")

	if got, err := resolveMCPOAuthStoreRoot(stateDir, true); err != nil || got != filepath.Join(stateDir, "mcp-oauth") {
		t.Fatalf("explicit --state-dir root = (%q, %v), want %q", got, err, filepath.Join(stateDir, "mcp-oauth"))
	}
	defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
	if got, err := resolveMCPOAuthStoreRoot(stateDir, false); err != nil || got != defaultRoot {
		t.Fatalf("default root = (%q, %v), want %q", got, err, defaultRoot)
	}

	carried := filepath.Join(t.TempDir(), "carried", "mcp-oauth")
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", carried)
	if got, err := resolveMCPOAuthStoreRoot(stateDir, true); err != nil || got != filepath.Join(stateDir, "mcp-oauth") {
		t.Fatalf("non-hub explicit state-dir root = (%q, %v), want explicit state-dir root", got, err)
	}
	t.Setenv("EVENER_HUB_SPAWNED", "1")
	if got, err := resolveMCPOAuthStoreRoot(stateDir, true); err != nil || got != carried {
		t.Fatalf("hub-spawned daemon carried root = (%q, %v), want %q", got, err, carried)
	}
	if got, err := resolveMCPCLIStoreRoot(stateDir, true); err != nil || got != filepath.Join(stateDir, "mcp-oauth") {
		t.Fatalf("hub-spawned CLI explicit state-dir root = (%q, %v), want %q", got, err, filepath.Join(stateDir, "mcp-oauth"))
	}
	if got, err := resolveMCPCLIStoreRoot(stateDir, false); err != nil || got != carried {
		t.Fatalf("hub-spawned CLI carried root = (%q, %v), want %q", got, err, carried)
	}
	t.Setenv("EVENER_HUB_SPAWNED", "")

	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", filepath.Join("relative", "mcp-oauth"))
	if got, err := resolveMCPOAuthStoreRoot(stateDir, true); err != nil || got != filepath.Join(stateDir, "mcp-oauth") {
		t.Fatalf("relative-carrier daemon root = (%q, %v), want explicit state-dir root", got, err)
	}
	if got, err := resolveMCPCLIStoreRoot(stateDir, true); err != nil || got != filepath.Join(stateDir, "mcp-oauth") {
		t.Fatalf("relative-carrier CLI root = (%q, %v), want explicit state-dir root", got, err)
	}

	relativeStateDir := filepath.Join("relative", "session-state")
	absoluteStateDir, err := filepath.Abs(relativeStateDir)
	if err != nil {
		t.Fatalf("filepath.Abs(%q): %v", relativeStateDir, err)
	}
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
	if got, err := resolveMCPOAuthStoreRoot(relativeStateDir, true); err != nil || got != filepath.Join(absoluteStateDir, "mcp-oauth") {
		t.Fatalf("relative --state-dir root = (%q, %v), want absolute %q", got, err, filepath.Join(absoluteStateDir, "mcp-oauth"))
	}
}

func TestCLIStateDirSandboxedSessionMasksMCPOAuthStore(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "custom-state")
	storeRoot, err := resolveMCPOAuthStoreRoot(stateDir, true)
	if err != nil {
		t.Fatalf("resolveMCPOAuthStoreRoot: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	net := true
	cfg := agent.SessionConfig{
		Sandbox:           sandbox.ModeWorkspaceWrite.String(),
		SandboxNet:        &net,
		MCPOAuthStoreRoot: storeRoot,
	}
	host := sandbox.HostFacts{
		OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap",
		BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckInconclusive }),
	}
	oldProbe := probeSandboxHost
	probeSandboxHost = func() sandbox.HostFacts { return host }
	defer func() { probeSandboxHost = oldProbe }()

	if err := provisionSandbox(env, &cfg, env.WorkingDirectory()); err != nil {
		t.Fatalf("provisionSandbox: %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() {
		t.Fatalf("sandbox not enforced: %+v", env.Sandbox)
	}
	record := filepath.Join(storeRoot, "tokens", "credential.json")
	if env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
		t.Fatalf("--state-dir MCP OAuth store %q not masked: read=%v masks=%v writeMasked=%v masked=%v",
			storeRoot, env.Sandbox.FileToolCanRead(record), env.Sandbox.Masks(record), env.Sandbox.MasksWrite(record), env.Sandbox.MaskedPaths)
	}
}
