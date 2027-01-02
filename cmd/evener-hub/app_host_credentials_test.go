package hub

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/credentials"
)

// resultFor returns the one result for instance, or fails.
func resultFor(t *testing.T, resp appwire.HostPushCredentialsResponse, instance string) appwire.HostCredentialPushResult {
	t.Helper()
	var found []appwire.HostCredentialPushResult
	for _, result := range resp.Results {
		if result.Instance == instance {
			found = append(found, result)
		}
	}
	if len(found) != 1 {
		t.Fatalf("results = %+v, want exactly one for %q", resp.Results, instance)
	}
	return found[0]
}

// countedMethod returns how many recorded remote calls used method, and their
// decoded params.
func countedMethod(t *testing.T, calls []hostAdminCall, method string) []json.RawMessage {
	t.Helper()
	var out []json.RawMessage
	for _, call := range calls {
		if call.method == method {
			out = append(out, call.params)
		}
	}
	return out
}

// credentialHost scripts the remote host's answers to the credential pusher's
// three calls: the instance/list listing the local keys join against, the
// auth/status read whose source and revision fence the conditional set, and
// the conditional set's own outcome. A nil status or set leaves that method to
// the empty response a test that scripts only the listing used.
type credentialHost struct {
	instances []appwire.InstanceEntry
	available []appwire.ProviderDescriptor
	status    *appwire.AuthStatusResponse
	set       *appwire.ApiKeyConditionalSetResponse
}

// handle answers one request from the scripted remote host.
func (h credentialHost) handle(method string, _ json.RawMessage) hostAdminReply {
	switch method {
	case appwire.MethodEvenerInstanceList:
		return hostAdminReply{result: appwire.InstanceListResponse{
			Instances:          h.instances,
			AvailableProviders: h.available,
		}}
	case appwire.MethodEvenerAuthStatus:
		if h.status != nil {
			return hostAdminReply{result: *h.status}
		}
	case appwire.MethodEvenerAuthApiKeyConditionalSet:
		if h.set != nil {
			return hostAdminReply{result: *h.set}
		}
	}
	return hostAdminReply{result: appwire.EmptyResponse{}}
}

// credentialStatus is the auth/status answer a scripted host returns: the
// source and revision the pusher echoes into the conditional set's fence.
func credentialStatus(source, revision string) *appwire.AuthStatusResponse {
	return &appwire.AuthStatusResponse{
		Provider:       "x",
		Supported:      true,
		ActiveSource:   source,
		ConfigRevision: revision,
	}
}

// TestHostPushCredentials_ServedOverHubRPC proves the method is registered and
// reachable over the real hub RPC edge with its declared wire shape.
func TestHostPushCredentials_ServedOverHubRPC(t *testing.T) {
	stateDir := t.TempDir()
	store := newTestCredentialsStore(t)
	if err := store.Set("openai", "sk-openai-local"); err != nil {
		t.Fatal(err)
	}
	reg := newTestRegistry(t, stateDir, "", store, nil)

	client, calls, _ := newScriptedAdminClient(t, credentialHost{
		instances: []appwire.InstanceEntry{{Name: "openai"}},
		status:    credentialStatus("none", "rev-openai"),
		set: &appwire.ApiKeyConditionalSetResponse{
			Action: appwire.ApiKeyConditionalSetActionAdded,
			Status: appwire.AuthStatusResponse{Provider: "openai", ActiveSource: "store"},
		},
	}.handle)
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return true })

	hosts, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	srv, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		HubStateRoot:        stateDir,
		RemoteHostRegistry:  hosts,
		CredsStore:          store,
		Registry:            reg,
		ProvidersConfigPath: filepath.Join(t.TempDir(), "providers.toml"),
	})
	defer srv.Close()
	web.sources.Add(source)

	rpc := dialHubRPCInitialized(t, srv)

	var resp appwire.HostPushCredentialsResponse
	if err := rpc.Request(context.Background(), appwire.MethodEvenerHostPushCredentials, appwire.HostPushCredentialsParams{Host: "m4"}, &resp); err != nil {
		t.Fatalf("evener/host/pushCredentials: %v", err)
	}
	if resp.Host != "m4" || len(resp.Results) != 1 || resp.Results[0].Instance != "openai" || resp.Results[0].Action != appwire.HostCredentialPushAdded {
		t.Fatalf("response = %+v, want one added result for openai", resp)
	}
	if n := len(countedMethod(t, calls(), appwire.MethodEvenerAuthApiKeyConditionalSet)); n != 1 {
		t.Fatalf("conditionalSet calls = %d, want 1", n)
	}
}

// TestHostPushCredentials_ResolvesTheAuthControllersOwnStore pins the one-store
// rule: a hub built with no explicit CredsStore — the shape these constructors
// tolerate, and the one an embedder reaches through newHubAppServer* rather than
// main.go — must resolve the on-disk store once and hand the same one to the
// auth controller and to the credential push. Resolving it inside the auth
// controller alone supported evener/auth/apiKey/set on such a hub while the push
// answered InternalError "credential push requires a local credentials store":
// one hub, two answers to "which store is mine".
//
// startHubRPCTestServer, not newHubRPCTestServerWithWeb: the latter mints a
// store whenever CredsStore is nil, which is exactly the resolution under test.
func TestHostPushCredentials_ResolvesTheAuthControllersOwnStore(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	// The store a nil CredsStore already resolves to: credentials.toml beside
	// the state root the auth controller keeps its OAuth records under
	// (newHubAuthControllerWithStore's fallback).
	credentialsPath := filepath.Join(root, "credentials.toml")
	store, err := credentials.LoadStore(credentialsPath)
	if err != nil {
		t.Fatalf("LoadStore(%s): %v", credentialsPath, err)
	}
	providersToml := writeProvidersToml(t, root, bearerInstanceToml)
	reg := newTestRegistry(t, stateDir, providersToml, store, nil)

	client, calls, _ := newScriptedAdminClient(t, credentialHost{
		instances: []appwire.InstanceEntry{{Name: "work-ant"}},
		status:    credentialStatus("none", "rev-work-ant"),
		set: &appwire.ApiKeyConditionalSetResponse{
			Action: appwire.ApiKeyConditionalSetActionAdded,
			Status: appwire.AuthStatusResponse{Provider: "work-ant", ActiveSource: "store"},
		},
	}.handle)
	source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return true })
	hosts, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}

	srv, web := startHubRPCTestServer(t, hubcore.WebConfig{
		HubStateRoot:        stateDir,
		RemoteHostRegistry:  hosts,
		Registry:            reg,
		CredentialsPath:     credentialsPath,
		ProvidersConfigPath: providersToml,
		// CredsStore deliberately unset: this is the nil-store hub whose two
		// credential surfaces have to agree.
	})
	defer srv.Close()
	web.sources.Add(source)

	rpc := dialHubRPCInitialized(t, srv)

	// The key enters through the auth surface, so the row the push reports
	// exists only because both surfaces resolved the same store.
	var status appwire.AuthStatusResponse
	if err := rpc.Request(context.Background(), appwire.MethodEvenerAuthApiKeySet, appwire.AuthApiKeySetParams{Provider: "work-ant", Value: "sk-work-ant"}, &status); err != nil {
		t.Fatalf("evener/auth/apiKey/set: %v", err)
	}
	seeded, err := credentials.LoadStore(credentialsPath)
	if err != nil {
		t.Fatalf("LoadStore(%s): %v", credentialsPath, err)
	}
	if value, ok := seeded.Get("work-ant"); !ok || value != "sk-work-ant" {
		t.Fatalf("credentials.toml[work-ant] = %q/%v, want the key the auth surface just wrote: the auth controller did not resolve %s", value, ok, credentialsPath)
	}

	var resp appwire.HostPushCredentialsResponse
	if err := rpc.Request(context.Background(), appwire.MethodEvenerHostPushCredentials, appwire.HostPushCredentialsParams{Host: "m4"}, &resp); err != nil {
		t.Fatalf("evener/host/pushCredentials: %v", err)
	}
	result := resultFor(t, resp, "work-ant")
	if result.Action != appwire.HostCredentialPushAdded {
		t.Fatalf("result = %+v, want the added result for the key the auth surface wrote", result)
	}
	if n := len(countedMethod(t, calls(), appwire.MethodEvenerAuthApiKeyConditionalSet)); n != 1 {
		t.Fatalf("conditionalSet calls = %d, want 1", n)
	}
}

// broadcastInstancesToml declares two key-capable instances the conditional
// set classifies differently: "addable" has no credential (a push is added),
// and "headerful" resolves from authored credential headers (a push is
// skipped).
const broadcastInstancesToml = `[providers.addable]
base = "openai-compatible"
base_url = "http://127.0.0.1:9/v1"

[providers.headerful]
base = "openai-compatible"
base_url = "http://127.0.0.1:9/v1"

[providers.headerful.credential_headers]
Authorization = "Bearer $HDR_KEY"
`

// TestAuthApiKeyConditionalSetBroadcastsOnlyOnALandedWrite pins the broadcast
// branch in the evener/auth/apiKey/conditionalSet handler (app_rpc.go): a
// landed write owes the same evener/auth/updated every other credential write
// broadcasts, and a skipped classification - which wrote nothing - must not
// make clients refetch. The push handler itself registers the pusher directly
// and deliberately broadcasts nothing: it writes the HOST's store, so the
// browser learns of it through the host-notification fan-out, not a
// controller-side auth/updated.
func TestAuthApiKeyConditionalSetBroadcastsOnlyOnALandedWrite(t *testing.T) {
	stateDir := t.TempDir()
	dir := t.TempDir()
	tomlPath := writeProvidersToml(t, dir, broadcastInstancesToml)
	store := newTestCredentialsStore(t)
	reg := newTestRegistry(t, stateDir, tomlPath, store, map[string]string{"HDR_KEY": "sk-hdr"})

	hub := newHubRPCTestServer(t, hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            reg,
		ProvidersConfigPath: tomlPath,
		HubStateRoot:        stateDir,
		CredsStore:          store,
	})
	defer hub.Close()
	rpc := dialHubRPCInitialized(t, hub)

	// A landed write broadcasts evener/auth/updated naming the instance and the
	// source it now resolves from.
	var added appwire.ApiKeyConditionalSetResponse
	if err := rpc.Request(context.Background(), appwire.MethodEvenerAuthApiKeyConditionalSet,
		appwire.ApiKeyConditionalSetParams{Provider: "addable", Value: "sk-pushed"}, &added); err != nil {
		t.Fatalf("evener/auth/apiKey/conditionalSet: %v", err)
	}
	if added.Action != appwire.ApiKeyConditionalSetActionAdded {
		t.Fatalf("action = %q, want added", added.Action)
	}
	params := waitForAuthUpdated(t, rpc)
	if params.Provider != "addable" || params.ActiveSource != "store" {
		t.Fatalf("broadcast params = %+v, want the pushed instance addable resolving from store", params)
	}

	// A skipped classification writes nothing and broadcasts nothing.
	var skipped appwire.ApiKeyConditionalSetResponse
	if err := rpc.Request(context.Background(), appwire.MethodEvenerAuthApiKeyConditionalSet,
		appwire.ApiKeyConditionalSetParams{Provider: "headerful", Value: "sk-pushed"}, &skipped); err != nil {
		t.Fatalf("evener/auth/apiKey/conditionalSet (skip): %v", err)
	}
	if skipped.Action != appwire.ApiKeyConditionalSetActionSkipped {
		t.Fatalf("action = %q, want skipped", skipped.Action)
	}
	deadline := time.After(300 * time.Millisecond)
	for {
		select {
		case note, ok := <-rpc.Notifications():
			if !ok {
				t.Fatal("notification channel closed before the negative window ended")
			}
			if note.Method == appwire.NotifyEvenerAuthUpdated {
				t.Fatalf("a skipped conditional set broadcast %s; a skip writes nothing and must not make clients refetch", appwire.NotifyEvenerAuthUpdated)
			}
		case <-deadline:
			return
		}
	}
}
