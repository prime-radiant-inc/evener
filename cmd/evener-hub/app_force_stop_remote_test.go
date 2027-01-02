package hub

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// scriptedForceStopHost wires a controller WebConfig with one configured host
// "h1" whose RemoteHubSource forwards to a scripted remote hub (no SSH, no
// network: newScriptedRemoteHub's in-memory AppWire transport). online controls
// the component-05 attachment signal.
func scriptedForceStopHost(t *testing.T, online bool) (hubcore.WebConfig, *appsource.Registry, func() []remoteHubCall) {
	t.Helper()
	hosts, err := hostreg.New([]hostreg.Host{{Name: "h1", SSH: "h1.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	sources, calls := forceStopSources(t, "h1", online, appwire.SessionDelegatesResponse{})
	return hubcore.WebConfig{RemoteHostRegistry: hosts}, sources, calls
}

func forceStopSources(t *testing.T, host string, online bool, page appwire.SessionDelegatesResponse) (*appsource.Registry, func() []remoteHubCall) {
	t.Helper()
	reply := scriptedRemoteHubReplying(appwire.MethodEvenerThreadDelegatesList, page)
	client, calls := newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local", Features: allRemoteThreadFeatures()}
		case appwire.MethodThreadRead:
			return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: page.Context.SessionID, Evener: appwire.EvenerThread{
				Ref: page.Context.Ref, InstanceID: page.Context.SessionID, Capabilities: appwire.ThreadCapabilities{Clear: true, Shutdown: true},
			}}}
		}
		if method == appwire.MethodEvenerThreadDelegatesList && len(page.Delegates) != 0 {
			var params appwire.SessionActivityListParams
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Errorf("decode delegate page: %v", err)
			}
			if params.Cursor == "" {
				return appwire.SessionDelegatesResponse{Context: page.Context, Scope: page.Scope, Page: appwire.SessionActivityPage{NextCursor: "children"}}
			}
		}
		return reply(method, raw)
	})
	source := appsource.NewRemoteHubSource(host, nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)
	return sources, calls
}

func forceStopCalls(t *testing.T, calls []remoteHubCall) []appwire.ThreadForceStopParams {
	t.Helper()
	return scriptedRemoteHubParams[appwire.ThreadForceStopParams](t, calls, appwire.MethodEvenerThreadForceStop)
}

func TestProjectManagerDaemonControlsCheckRemoteSessions(t *testing.T) {
	owner, _, _, caller := managerReadFixture(t)
	ctx := context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller.Ref, InstanceID: caller.InstanceID, BindingID: "manager-binding"})
	nav := managerProjectFixture(t, owner)
	page := appwire.SessionDelegatesResponse{
		Context: appwire.SessionActivityContext{Ref: "local:shared", SessionID: "shared", RootRef: "local:shared", AncestryKnown: true},
		Scope:   appwire.SessionActivityScopeSubtree, Page: appwire.SessionActivityPage{Complete: true},
		Delegates: []appwire.SessionDelegate{{DelegateID: "dlg_child", RootRef: "local:shared", OwnerRef: "local:shared", ChildRef: "local:unknown"}},
	}
	sources, calls := forceStopSources(t, "remote", true, page)
	owner.sources = sources
	forceStop := appwire.SessionOperationRequest{Stop: &appwire.SessionStopRequest{Mode: "force_stop", ForceStop: &appwire.ThreadForceStopParams{Ref: "remote:shared"}}}
	shutdown := appwire.SessionStopRequest{Mode: "shutdown", Shutdown: &appwire.ThreadShutdownParams{Ref: "remote:shared"}}
	clearParams := appwire.ThreadClearParams{Ref: "remote:shared", ClientMutationID: "clear-1", ExpectedInstanceID: "shared"}
	controls := []struct {
		method  string
		request appwire.SessionOperationRequest
	}{
		{appwire.MethodEvenerThreadForceStop, forceStop},
		{appwire.MethodThreadShutdown, appwire.SessionOperationRequest{Stop: &shutdown}},
		{appwire.MethodThreadClear, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "clear", Clear: &clearParams}}},
	}
	project := caller
	project.ProjectManager = true
	assertForwarded := func(t *testing.T, manager appwire.ManagerView, method string, request appwire.SessionOperationRequest) {
		t.Helper()
		before := len(calls())
		if _, err := owner.Invoke(ctx, manager, request); err != nil {
			t.Fatal(err)
		}
		if got := scriptedRemoteHubParams[struct{ Ref string }](t, calls()[before:], method); len(got) != 1 || got[0].Ref != "local:shared" {
			t.Fatalf("%s calls = %+v", method, got)
		}
	}
	for _, control := range controls {
		t.Run(control.method, func(t *testing.T) {
			before := len(calls())
			_, err := owner.Invoke(ctx, project, control.request)
			if got := scriptedRemoteHubParams[struct{ Ref string }](t, calls()[before:], control.method); len(got) != 0 {
				t.Fatalf("unconfirmed child control forwarded: %+v", got)
			}
			assertWireCode(t, err, appwire.CodeInvalidRequest)
			if pages := scriptedRemoteHubParams[appwire.SessionActivityListParams](t, calls()[before:], appwire.MethodEvenerThreadDelegatesList); len(pages) != 2 || pages[1].Cursor != "children" {
				t.Fatalf("remote subtree pages = %+v, err = %v", pages, err)
			}
			assertForwarded(t, caller, control.method, control.request)
		})
	}
	// A stale Clear can only recover its receipt, even if the replacement has an unknown child.
	stale := appwire.ThreadClearParams{Ref: clearParams.Ref, ClientMutationID: "prior-clear", ExpectedInstanceID: "prior"}
	lookup := appwire.SessionControlRequest{Action: "clear", Clear: &stale}
	assertForwarded(t, project, appwire.MethodThreadClear, appwire.SessionOperationRequest{Control: &lookup})
	nav.mu.Lock()
	nav.inputs.OrdinarySubagents = map[string]bool{"remote:unknown": true}
	nav.inputs.SessionProjects["remote:unknown"] = nav.inputs.SessionProjects["remote:shared"]
	nav.revision++
	nav.mu.Unlock()
	for _, control := range controls {
		assertForwarded(t, project, control.method, control.request)
	}
	// A resumed delegate owns a daemon but keeps its historical tree root.
	page.Context.Ref, page.Context.SessionID, page.Context.DelegateID = "local:unknown", "unknown", "dlg_child"
	page.Delegates = nil
	owner.sources, calls = forceStopSources(t, "remote", true, page)
	forceStop.Stop.ForceStop.Ref = "remote:unknown"
	managerInvoke(t, owner, project, forceStop)
	if got := forceStopCalls(t, calls()); len(got) != 1 || got[0].Ref != "local:unknown" {
		t.Fatalf("resumed delegate force stop calls = %+v", got)
	}
}

// TestForceStopRemoteHostTranslatesRefAndForwards drives forceStopThread with a
// host-namespaced ref and asserts it resolves the host through the registry,
// translates the ref into the host's own "local:" spelling, and issues
// evener/thread/forceStop on that host's client — never through
// evener/host/request.
func TestForceStopRemoteHostTranslatesRefAndForwards(t *testing.T) {
	cfg, sources, calls := scriptedForceStopHost(t, true)

	if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, sources); err != nil {
		t.Fatalf("remote force stop: %v", err)
	}

	got := forceStopCalls(t, calls())
	if len(got) != 1 {
		t.Fatalf("forceStop calls = %+v, want exactly one on the host's client", calls())
	}
	if got[0].Ref != "local:t1" {
		t.Fatalf("forwarded ref = %q, want %q", got[0].Ref, "local:t1")
	}
	for _, call := range calls() {
		if call.method == appwire.MethodEvenerHostRequest {
			t.Fatalf("force stop went through evener/host/request: %+v", call)
		}
	}
}

// TestForceStopRemoteHostRefusals pins the two typed refusals the spec names:
// an unknown host is InvalidParams, and a configured-but-unattached host is
// Unavailable — neither forwards anything.
func TestForceStopRemoteHostRefusals(t *testing.T) {
	t.Run("unknown host is invalid params", func(t *testing.T) {
		cfg, sources, calls := scriptedForceStopHost(t, true)

		err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "nope:t1"}, sources)
		assertWireCode(t, err, appwire.CodeInvalidParams)
		if got := forceStopCalls(t, calls()); len(got) != 0 {
			t.Fatalf("unknown host forwarded: %+v", got)
		}
	})

	t.Run("unattached host is unavailable", func(t *testing.T) {
		cfg, sources, calls := scriptedForceStopHost(t, false)

		err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, sources)
		assertWireCode(t, err, appwire.CodeUnavailable)
		if got := forceStopCalls(t, calls()); len(got) != 0 {
			t.Fatalf("unattached host forwarded: %+v", got)
		}
	})

	t.Run("host with no source is unavailable", func(t *testing.T) {
		hosts, err := hostreg.New([]hostreg.Host{{Name: "h1", SSH: "h1.example"}})
		if err != nil {
			t.Fatalf("hostreg.New: %v", err)
		}
		cfg := hubcore.WebConfig{RemoteHostRegistry: hosts}

		err = forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, appsource.NewRegistry())
		assertWireCode(t, err, appwire.CodeUnavailable)
	})
}

// TestForceStopRemoteHostOriginGuardRefusesBeforeForwarding asserts the
// shared host-routing origin guard refuses a remote-originated force-stop typed
// before any request reaches the host's client.
func TestForceStopRemoteHostOriginGuardRefusesBeforeForwarding(t *testing.T) {
	cfg, sources, calls := scriptedForceStopHost(t, true)
	ctx := withHostRoutingOrigin(t.Context(), hostRoutingOriginBridge)

	err := forceStopThread(ctx, cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, sources)
	assertWireCode(t, err, appwire.CodeInvalidParams)
	if got := forceStopCalls(t, calls()); len(got) != 0 {
		t.Fatalf("remote-originated force stop forwarded: %+v", got)
	}
}

// TestForceStopLocalRefNeverRoutesToRemoteHost proves the local path is
// unchanged: a local ref follows the shipped local ownership path and never
// consults the host registry or forwards to a remote client.
func TestForceStopLocalRefNeverRoutesToRemoteHost(t *testing.T) {
	cfg, sources, calls := scriptedForceStopHost(t, true)

	err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:owner"}, sources)
	// No local ownership configured: the shipped local path refuses Unavailable.
	assertWireCode(t, err, appwire.CodeUnavailable)
	if got := forceStopCalls(t, calls()); len(got) != 0 {
		t.Fatalf("local ref forwarded to a remote host: %+v", got)
	}
}
