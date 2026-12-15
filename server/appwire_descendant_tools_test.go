package server

import (
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

func TestThreadListStatusOnlyStripsDescendantToolInventory(t *testing.T) {
	s := NewServer(ServerConfig{})
	t.Cleanup(s.Close)
	prepared, err := PrepareAppIdentityForRef("local", "root", "local:workspace", "")
	if err != nil {
		t.Fatal(err)
	}
	s.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
	event := events.New(events.SessionStartData{
		Profile: "child",
		Tools:   []appwire.EvenerToolInfo{{Name: "read_file", Source: "core"}},
	})
	event.SessionID = "child"
	s.RecordDescendantAppEvent("root", event)

	childRow := func(t *testing.T, resp appwire.ThreadListResponse) appwire.Thread {
		t.Helper()
		for _, thread := range resp.Data {
			if thread.ID == "child" {
				return thread
			}
		}
		t.Fatal("child row missing from thread/list")
		return appwire.Thread{}
	}

	full, err := s.handleAppThreadList(t.Context(), appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil {
		t.Fatalf("full thread/list: %v", err)
	}
	if diag := childRow(t, full).Evener.Diagnostics; diag == nil || len(diag.Tools) != 1 {
		t.Fatalf("full child diagnostics = %+v, want tool inventory", diag)
	}

	slim, err := s.handleAppThreadList(t.Context(), appwire.ThreadListParams{IncludeSubagents: true, StatusOnly: true})
	if err != nil {
		t.Fatalf("statusOnly thread/list: %v", err)
	}
	if diag := childRow(t, slim).Evener.Diagnostics; diag != nil {
		t.Fatalf("statusOnly child diagnostics = %+v, want none", diag)
	}
}

func TestDescendantReadCarriesSessionStartTools(t *testing.T) {
	s := NewServer(ServerConfig{})
	t.Cleanup(s.Close)
	prepared, err := PrepareAppIdentityForRef("local", "root", "local:workspace", "")
	if err != nil {
		t.Fatal(err)
	}
	s.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)

	tools := []appwire.EvenerToolInfo{
		{Name: "read_file", Source: "core"},
		{Name: "linear__search", Source: "mcp:linear"},
	}
	emit := func(child string, data events.SessionStartData) {
		t.Helper()
		event := events.New(data)
		event.SessionID = child
		s.RecordDescendantAppEvent("root", event)
	}
	emit("child-with-tools", events.SessionStartData{Profile: "child", Tools: tools})
	emit("child-without-tools", events.SessionStartData{Profile: "child"})

	withTools, ok := s.appThreadForID("child-with-tools")
	if !ok {
		t.Fatal("child-with-tools not found")
	}
	if withTools.Evener.Diagnostics == nil || !reflect.DeepEqual(withTools.Evener.Diagnostics.Tools, tools) {
		t.Fatalf("child diagnostics = %+v, want tools %+v", withTools.Evener.Diagnostics, tools)
	}

	withoutTools, ok := s.appThreadForID("child-without-tools")
	if !ok {
		t.Fatal("child-without-tools not found")
	}
	if withoutTools.Evener.Diagnostics != nil {
		t.Fatalf("child diagnostics = %+v, want nil for an event with no inventory", withoutTools.Evener.Diagnostics)
	}
}
