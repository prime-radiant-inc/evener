package agent

import (
	"context"
	"slices"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/appwire"
)

func TestRetryFailedMCPEmitsToolInventoryChange(t *testing.T) {
	t.Parallel()

	const serverName = "svc"
	dial, _ := firstConnectFailsDial(t, serverName, "echo")
	mgr, outcomes := mcp.NewManager(context.Background(),
		[]mcpconfig.ServerConfig{{Name: serverName, Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want one failed first connect", outcomes)
	}
	t.Cleanup(mgr.Close)

	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}))
	s.mcpMgr = mgr
	for len(s.Events()) > 0 {
		<-s.Events()
	}
	s.retryFailedMCP(context.Background())

	var got []appwire.EvenerToolInfo
	found := false
	for len(s.Events()) > 0 {
		ev := <-s.Events()
		data, ok := ev.Data.(events.ToolInventoryData)
		if !ok || ev.Kind != events.EventToolInventoryChanged {
			continue
		}
		found = true
		got = data.Tools
	}
	if !found {
		t.Fatal("retryFailedMCP emitted no tool inventory change event")
	}
	if !slices.Contains(got, appwire.EvenerToolInfo{Name: "svc__echo", Source: "mcp:svc"}) {
		t.Fatalf("tool inventory = %+v, want recovered svc__echo", got)
	}
}
