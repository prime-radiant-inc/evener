//go:build linux

package mcp

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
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
