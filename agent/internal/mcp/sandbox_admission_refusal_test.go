//go:build linux

package mcp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// A stdio server whose sandbox does not match its policy is refused: the refusal
// reaches the connect's caller, the server never runs, and its launcher is
// reaped.
func TestServerRefusedAtAdmissionRunsNothingAndReapsTheLauncher(t *testing.T) {
	if testing.Short() {
		t.Skip("real-bwrap integration test skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	facts.Home = t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	extra, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, ExtraWritableRoots: []string{extra}}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	cmd := exec.Command("/bin/sh", "-c", "echo x > "+filepath.Join(extra, "marker")+"; exec cat") //nolint:noctx // the transport owns the server's lifetime
	if err := confineCommandUnderSandbox(cmd, mcpconfig.ServerConfig{Name: "s"}, w, os.Environ); err != nil {
		t.Fatalf("confine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test"}, nil)
	restore := sandboxtest.ReplaceWithLink(t, extra, outside)
	session, err := connectAndAdmit(ctx, client, &mcpsdk.CommandTransport{Command: cmd, TerminateDuration: time.Second})
	restore()
	if session != nil {
		_ = session.Close()
	}
	if _, refused := errors.AsType[*sandbox.RefusalError](err); !refused {
		t.Fatalf("connect = %v, want a sandbox refusal", err)
	}
	if cmd.ProcessState == nil {
		t.Error("the refused launcher was not reaped")
	}
	for _, dir := range []string{extra, outside} {
		if _, err := os.Lstat(filepath.Join(dir, "marker")); err == nil {
			t.Errorf("the refused server wrote into %s", dir)
		}
	}
}

func TestSandboxedAndUnsandboxedStdioServerKeepOnlyAbsolutePathEntries(t *testing.T) {
	t.Parallel()
	facts := sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, "/usr/bin/bwrap", sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	// ConfineTrustedInfra (the default for authorized MCP servers) must strip
	// empty and relative PATH entries so a worktree binary cannot hijack a
	// network-enabled MCP spawn under net=off.
	cmd := exec.Command("sh") //nolint:noctx // unit check
	cfg := mcpconfig.ServerConfig{
		Name:    "trusted",
		Command: "sh",
		Env:     map[string]string{"PATH": ":/usr/bin:.:./node_modules/.bin:/bin:"},
	}
	if err := confineCommandUnderSandbox(cmd, cfg, w, func() []string { return []string{"HOME=" + facts.Home} }); err != nil {
		t.Fatalf("confine: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), cmd) })
	if got := sandboxtest.ConfinedChildEnv(t, cmd)["PATH"]; got != "/usr/bin:/bin" {
		t.Fatalf("confined MCP PATH = %q, want /usr/bin:/bin", got)
	}

	relOnly := exec.Command("sh") //nolint:noctx // unit check
	relCfg := mcpconfig.ServerConfig{
		Name:    "trusted-rel",
		Command: "sh",
		Env:     map[string]string{"PATH": ".:./node_modules/.bin"},
	}
	if err := confineCommandUnderSandbox(relOnly, relCfg, w, func() []string { return []string{"HOME=" + facts.Home} }); err != nil {
		t.Fatalf("confine relOnly: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), relOnly) })
	if !errors.Is(relOnly.Err, exec.ErrNotFound) {
		t.Fatalf("confined MCP cmd.Err with relative-only PATH = %v, want exec.ErrNotFound", relOnly.Err)
	}

	// Unsandboxed stdio transport resolves bare commands against the child's
	// absolute PATH entries, not this process's ambient PATH.
	tr, err := transportForConfigWithEnvAuth(
		mcpconfig.ServerConfig{Name: "plain", Command: "sh", Env: map[string]string{"PATH": "."}},
		func() []string { return []string{"HOME=" + facts.Home} },
		nil,
	)
	if err != nil {
		t.Fatalf("transportForConfigWithEnvAuth: %v", err)
	}
	ct := tr.(*mcpsdk.CommandTransport)
	if !errors.Is(ct.Command.Err, exec.ErrNotFound) {
		t.Fatalf("unsandboxed MCP cmd.Err with relative-only PATH = %v, want exec.ErrNotFound", ct.Command.Err)
	}

	// A bare command that exists only in an absolute dir on the child's PATH
	// (not this process's ambient PATH) fails eager exec.Command lookup with
	// exec.ErrNotFound, and confineCommandUnderSandbox clears that miss while
	// preserving the bare name for the sandbox launcher.
	binDir := t.TempDir()
	const customName = "evener-test-only-stdio-server"
	if err := os.WriteFile(filepath.Join(binDir, customName), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write custom executable: %v", err)
	}
	customCmd := exec.Command(customName) //nolint:noctx // unit check
	if !errors.Is(customCmd.Err, exec.ErrNotFound) {
		t.Fatalf("exec.Command(%q).Err = %v, want exec.ErrNotFound", customName, customCmd.Err)
	}
	customCfg := mcpconfig.ServerConfig{
		Name:    "custom",
		Command: customName,
		Env:     map[string]string{"PATH": binDir},
	}
	if err := confineCommandUnderSandbox(customCmd, customCfg, w, func() []string { return []string{"HOME=" + facts.Home} }); err != nil {
		t.Fatalf("confine custom: %v", err)
	}
	t.Cleanup(func() { _ = sandbox.Admit(context.Background(), customCmd) })
	if customCmd.Err != nil {
		t.Fatalf("confined custom cmd.Err = %v, want nil", customCmd.Err)
	}
	if !slices.Contains(customCmd.Args, customName) {
		t.Fatalf("confined custom cmd.Args = %v, want bare name %q preserved for launcher", customCmd.Args, customName)
	}
}
