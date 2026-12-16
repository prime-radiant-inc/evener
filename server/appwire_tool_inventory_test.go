package server

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func toolNames(tools []appwire.EvenerToolInfo) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func TestMCPRecoveryRefreshesRootAboutToolsAndResyncs(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	prepared, err := PrepareAppIdentityForRef("local", "root", "local:workspace", "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)

	initial := []ToolInfo{{Name: "read_file", Source: "core"}}
	recovered := []ToolInfo{{Name: "read_file", Source: "core"}, {Name: "svc__echo", Source: "mcp:svc"}}
	src := publishEnvelope(srv, &stubThreadEnvelopeSource{detailedStatus: DetailedStatus{Tools: initial}})
	cursor := srv.appNotifier.CurrentSequence()
	src.detailedStatus.Tools = recovered
	feedBridge(srv, threadEvent("root", events.ToolInventoryData{Tools: []appwire.EvenerToolInfo{
		{Name: "read_file", Source: "core"},
		{Name: "svc__echo", Source: "mcp:svc"},
	}}))

	thread, ok := srv.appThreadForID("root")
	if !ok {
		t.Fatal("root thread not found")
	}
	if thread.Evener.Diagnostics == nil || !slices.Equal(toolNames(thread.Evener.Diagnostics.Tools), []string{"read_file", "svc__echo"}) {
		t.Fatalf("root diagnostics tools = %+v, want recovered inventory", thread.Evener.Diagnostics)
	}
	var resync *appwire.ThreadResyncParams
	for _, n := range srv.AppNotificationsAfter(cursor, "local:workspace") {
		if n.Notification.Method == appwire.NotifyEvenerThreadResync {
			params := notificationParams[appwire.ThreadResyncParams](t, n)
			resync = &params
		}
	}
	if resync == nil || resync.ThreadID != "root" || resync.Ref != "local:workspace" {
		t.Fatalf("root resync = %+v, want the root thread resync", resync)
	}
}

func TestMCPRecoveryRefreshesDescendantAboutToolsAndResyncs(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	prepared, err := PrepareAppIdentityForRef("local", "root", "local:workspace", "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)

	start := events.New(events.SessionStartData{
		Profile: "child",
		Tools:   []appwire.EvenerToolInfo{{Name: "read_file", Source: "core"}},
	})
	start.SessionID = "child"
	srv.RecordDescendantAppEvent("root", start)
	cursor := srv.appNotifier.CurrentSequence()

	update := events.New(events.ToolInventoryData{Tools: []appwire.EvenerToolInfo{
		{Name: "read_file", Source: "core"},
		{Name: "svc__echo", Source: "mcp:svc"},
	}})
	update.SessionID = "child"
	srv.RecordDescendantAppEvent("root", update)

	thread, ok := srv.appThreadForID("child")
	if !ok {
		t.Fatal("child thread not found")
	}
	if thread.Evener.Diagnostics == nil || !slices.Equal(toolNames(thread.Evener.Diagnostics.Tools), []string{"read_file", "svc__echo"}) {
		t.Fatalf("child diagnostics tools = %+v, want recovered inventory", thread.Evener.Diagnostics)
	}
	var resync *appwire.ThreadResyncParams
	for _, n := range srv.AppNotificationsAfter(cursor, "child") {
		if n.Notification.Method == appwire.NotifyEvenerThreadResync {
			params := notificationParams[appwire.ThreadResyncParams](t, n)
			resync = &params
		}
	}
	if resync == nil || resync.ThreadID != "child" || resync.Ref != "local:child" {
		t.Fatalf("descendant resync = %+v, want the child thread resync", resync)
	}
}

func TestMCPRecoveryReplacesDescendantDiagnosticsSnapshot(t *testing.T) {
	srv := NewServer(ServerConfig{})
	t.Cleanup(srv.Close)
	prepared, err := PrepareAppIdentityForRef("local", "root", "local:workspace", "")
	if err != nil {
		t.Fatal(err)
	}
	srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)

	start := events.New(events.SessionStartData{
		Profile: "child",
		Tools:   []appwire.EvenerToolInfo{{Name: "read_file", Source: "core"}},
	})
	start.SessionID = "child"
	srv.RecordDescendantAppEvent("root", start)
	before, ok := srv.appThreadForID("child")
	if !ok {
		t.Fatal("child thread not found before recovery")
	}

	update := events.New(events.ToolInventoryData{Tools: []appwire.EvenerToolInfo{
		{Name: "read_file", Source: "core"},
		{Name: "svc__echo", Source: "mcp:svc"},
	}})
	update.SessionID = "child"
	srv.RecordDescendantAppEvent("root", update)

	if before.Evener.Diagnostics == nil || !slices.Equal(toolNames(before.Evener.Diagnostics.Tools), []string{"read_file"}) {
		t.Fatalf("captured child diagnostics tools = %+v, want pre-recovery inventory", before.Evener.Diagnostics)
	}
	after, ok := srv.appThreadForID("child")
	if !ok {
		t.Fatal("child thread not found after recovery")
	}
	if after.Evener.Diagnostics == nil || !slices.Equal(toolNames(after.Evener.Diagnostics.Tools), []string{"read_file", "svc__echo"}) {
		t.Fatalf("current child diagnostics tools = %+v, want recovered inventory", after.Evener.Diagnostics)
	}
}
