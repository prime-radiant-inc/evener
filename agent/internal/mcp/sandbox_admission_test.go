//go:build linux

package mcp

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
)

// A stdio server confined by real bubblewrap is admitted as it starts, so it
// answers the client's first message. The server here echoes what it reads.
func TestSandboxedStdioServerAnswersItsFirstMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("real-bwrap integration test skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	facts.Home = t.TempDir()
	cwd := sandboxtest.MaterializeWorkspace(t, sandbox.MainCheckout)
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	cmd := exec.Command("/bin/cat") //nolint:noctx // the transport owns the server's lifetime
	if err := confineCommandUnderSandbox(cmd, mcpconfig.ServerConfig{Name: "echo"}, w, os.Environ); err != nil {
		t.Fatalf("confine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := admittedTransport{&mcpsdk.CommandTransport{Command: cmd}}.Connect(ctx)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = conn.Close() }()
	id, err := jsonrpc.MakeID(float64(7))
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, &jsonrpc.Request{ID: id, Method: "ping"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if req, ok := msg.(*jsonrpc.Request); !ok || req.ID != id || req.Method != "ping" {
		t.Fatalf("the server answered %#v, want its first message echoed", msg)
	}
	if cmd.ExtraFiles != nil {
		t.Errorf("connect left this process's copies of the sandbox's fds open: %v", cmd.ExtraFiles)
	}
}
