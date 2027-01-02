package hub

// An auth mutation from a client that names itself must come back to every
// connected client carrying that same id, so the originator can recognise its
// own echo by id instead of by provider plus timing. These two tests pin that
// round trip at the level where it is a wire fact: a real hub, a real RPC
// client, evener/auth/apiKey/set through the registered handler, and the
// evener/auth/updated notification the client receives off the socket.
//
// The second test is the control for the first: the same mutation with no
// OriginClientId must produce a broadcast with no id at all, which is what
// proves the id in the first test is the caller's own value echoed back rather
// than something the hub invents or leaves behind.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// newAuthOriginTestClient stands up a hub of its own - registry and credential
// store both rooted in this test's temp dirs - and returns a connected,
// initialised RPC client for it. One client per hub means the single client
// connection is both the originator of the mutation and the recipient of the
// broadcast, so the notification read below can only have come from this
// client's own call.
func newAuthOriginTestClient(t *testing.T) *appwire.Client {
	t.Helper()
	client, _, _ := newAuthOriginTestHub(t, nil)
	return client
}

// newAuthOriginTestHub is newAuthOriginTestClient plus the serving hub's own
// WebServer and state root, for tests that script the OAuth HTTP boundary.
func newAuthOriginTestHub(t *testing.T, authHTTPClient *http.Client) (*appwire.Client, *WebServer, string) {
	t.Helper()
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	stateDir := t.TempDir()
	tomlPath := filepath.Join(dir, "providers.toml")
	writeMinimalProvidersToml(t, tomlPath)
	credsStore := newTestCredentialsStore(t)
	hub, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            newTestRegistry(t, stateDir, tomlPath, credsStore, nil),
		ProvidersConfigPath: tomlPath,
		HubStateRoot:        dir,
		CredsStore:          credsStore,
		AuthHTTPClient:      authHTTPClient,
	})
	t.Cleanup(hub.Close)
	client := dialHubRPC(t, hub)
	t.Cleanup(func() { client.Close() })

	mustInitializeHubClient(t, client)
	return client, web, stateDir
}

// waitForAuthUpdatedRaw reads notifications until evener/auth/updated arrives
// and returns its raw params. The hub is free to emit other notifications, so
// anything else is skipped and named in the failure message rather than
// mistaken for the broadcast under test; a mutation that broadcasts nothing
// at all still fails here on the timeout.
func waitForAuthUpdatedRaw(t *testing.T, client *appwire.Client) json.RawMessage {
	t.Helper()
	var skipped []string
	timeout := time.After(2 * time.Second)
	for {
		select {
		case got, ok := <-client.Notifications():
			if !ok {
				t.Fatalf("notification channel closed after seeing %v; want an %s broadcast", skipped, appwire.NotifyEvenerAuthUpdated)
			}
			if got.Method != appwire.NotifyEvenerAuthUpdated {
				skipped = append(skipped, got.Method)
				continue
			}
			if len(skipped) > 0 {
				t.Logf("skipped %v while waiting for %s", skipped, appwire.NotifyEvenerAuthUpdated)
			}
			return got.Params
		case <-timeout:
			t.Fatalf("timed out waiting for an %s broadcast after the auth mutation (saw: %v)", appwire.NotifyEvenerAuthUpdated, skipped)
		}
	}
}

// waitForAuthUpdated is waitForAuthUpdatedRaw plus decoding, for a caller that
// wants the typed params rather than the raw bytes.
func waitForAuthUpdated(t *testing.T, client *appwire.Client) appwire.EvenerAuthUpdatedParams {
	t.Helper()
	raw := waitForAuthUpdatedRaw(t, client)
	var params appwire.EvenerAuthUpdatedParams
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("decode %s params %s: %v", appwire.NotifyEvenerAuthUpdated, raw, err)
	}
	return params
}

// TestAuthApiKeySetBroadcastEchoesOriginClientId drives evener/auth/apiKey/set
// with OriginClientId "tab-a" through the registered RPC handler and requires
// the evener/auth/updated broadcast it triggers to carry that same id.
func TestAuthApiKeySetBroadcastEchoesOriginClientId(t *testing.T) {
	client := newAuthOriginTestClient(t)

	var resp appwire.AuthStatusResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerAuthApiKeySet,
		appwire.AuthApiKeySetParams{Provider: "anthropic", Value: "sk-tab-a", OriginClientId: "tab-a"}, &resp); err != nil {
		t.Fatalf("evener/auth/apiKey/set: %v", err)
	}
	// A write that did not land still answers 200-ish, and only a landed write
	// proves the broadcast below belongs to this mutation.
	if resp.ActiveSource != "store" {
		t.Fatalf("evener/auth/apiKey/set answered activeSource=%q, want %q: the key never resolved from the store the handler wrote", resp.ActiveSource, "store")
	}

	params := waitForAuthUpdated(t, client)
	if params.OriginClientId != "tab-a" {
		t.Errorf("%s params=%+v: originClientId=%q, want %q (the caller's own id echoed back)",
			appwire.NotifyEvenerAuthUpdated, params, params.OriginClientId, "tab-a")
	}
}

// TestAuthLoginCompleteFailedStatusReadBroadcastsNoData verifies that when an
// applied auth write reports a failed post-write status read
// (hubcore.WriteApplied), the hub broadcasts the no-data form of
// evener/auth/updated with no provider, activeSource, or originClientId keys.
// The controller half (LoginComplete wrapping a failed post-save status read
// with hubcore.WriteApplied) is covered by
// TestAuth_LoginCompleteWhoseStatusReadFailsIsStillApplied.
func TestAuthLoginCompleteFailedStatusReadBroadcastsNoData(t *testing.T) {
	client, web, _ := newAuthOriginTestHub(t, nil)

	notifyAuthWrite(
		web.appRPC,
		hubcore.WriteApplied(errors.New("the auth record could not be read")),
		appwire.AuthStatusResponse{Provider: "openai-codex"},
		"tab-a",
	)

	raw := waitForAuthUpdatedRaw(t, client)
	if strings.Contains(string(raw), "provider") || strings.Contains(string(raw), "activeSource") {
		t.Fatalf("broadcast params = %s, want the no-data form (neither key present): a failed status read must never announce a fabricated activeSource", raw)
	}
	if strings.Contains(string(raw), "originClientId") {
		t.Fatalf("broadcast params = %s, want no originClientId: the no-data form must not be attributable as a provider-instance echo", raw)
	}
}

// TestAuthLoginCompleteRestartBroadcastsNothing drives evener/auth/loginComplete
// for a flow the hub cannot check because its fingerprint key was lost
// mid-flow. The completion saved nothing and answers restart, so it owes no
// evener/auth/updated: the next broadcast a client sees is the one a later
// write sends, not an empty one that would send every client re-reading a
// listing nothing changed.
func TestAuthLoginCompleteRestartBroadcastsNothing(t *testing.T) {
	var stateDir string
	authClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/oauth/token" {
			return nil, errors.New("unexpected OAuth request path: " + req.URL.Path)
		}
		if err := os.Remove(filepath.Join(stateDir, endpointFingerprintKeyFile)); err != nil {
			t.Errorf("remove fingerprint key: %v", err)
		}
		unkeyableStateRoot(t, stateDir)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"access-token","refresh_token":"refresh-token","token_type":"Bearer","expires_in":3600}`)),
			Request:    req,
		}, nil
	})}
	client, _, resolvedStateDir := newAuthOriginTestHub(t, authClient)
	stateDir = resolvedStateDir

	var start appwire.AuthLoginStartResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerAuthLoginStart,
		appwire.AuthLoginStartParams{Provider: "openai-codex"}, &start); err != nil {
		t.Fatalf("evener/auth/loginStart: %v", err)
	}
	state := mustAuthorizeState(t, start.URL)

	var resp appwire.AuthLoginCompleteResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerAuthLoginComplete,
		appwire.AuthLoginCompleteParams{
			Provider: "openai-codex", FlowID: start.FlowID, OriginClientId: "tab-a",
			RedirectURL: "http://localhost:1455/auth/callback?code=auth-code&state=" + url.QueryEscape(state),
		}, &resp); err != nil {
		t.Fatalf("evener/auth/loginComplete: %v", err)
	}
	if !resp.Restart {
		t.Fatalf("evener/auth/loginComplete = %+v, want Restart", resp)
	}

	// The state root can be keyed again, so a write goes through.
	if err := os.RemoveAll(filepath.Join(stateDir, endpointFingerprintKeyFile)); err != nil {
		t.Fatalf("clear the key obstacle: %v", err)
	}
	var status appwire.AuthStatusResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerAuthApiKeySet,
		appwire.AuthApiKeySetParams{Provider: "anthropic", Value: "sk-after-restart", OriginClientId: "tab-b"}, &status); err != nil {
		t.Fatalf("evener/auth/apiKey/set: %v", err)
	}
	params := waitForAuthUpdated(t, client)
	if params.OriginClientId != "tab-b" || params.Provider != "anthropic" {
		t.Fatalf("first broadcast = %+v, want the later write's: the restart answer owes none", params)
	}
}

// TestAuthApiKeySetBroadcastWithoutOriginClientIdHasNone is the control for
// TestAuthApiKeySetBroadcastEchoesOriginClientId: the identical mutation with no
// OriginClientId must broadcast an id that is empty, so the id the first test
// observes is the caller's value and not one the hub supplies on its own. The
// broadcast itself is still required, so an empty id cannot come from a missing
// notification.
func TestAuthApiKeySetBroadcastWithoutOriginClientIdHasNone(t *testing.T) {
	client := newAuthOriginTestClient(t)

	var resp appwire.AuthStatusResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerAuthApiKeySet,
		appwire.AuthApiKeySetParams{Provider: "anthropic", Value: "sk-no-origin"}, &resp); err != nil {
		t.Fatalf("evener/auth/apiKey/set: %v", err)
	}
	if resp.ActiveSource != "store" {
		t.Fatalf("evener/auth/apiKey/set answered activeSource=%q, want %q: the key never resolved from the store the handler wrote", resp.ActiveSource, "store")
	}

	params := waitForAuthUpdated(t, client)
	if params.OriginClientId != "" {
		t.Errorf("%s params=%+v: originClientId=%q, want empty: this caller sent none, so the broadcast must not name one",
			appwire.NotifyEvenerAuthUpdated, params, params.OriginClientId)
	}
}
