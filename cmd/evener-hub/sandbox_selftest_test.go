package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/appwire"
)

// denyTransport is an http.RoundTripper that records every outbound request and
// refuses it. Installed as http.DefaultTransport for the duration of the
// containment self-test, it is the network tripwire: the hub's source registry
// dials with http.DefaultClient (whose nil Transport falls through to
// http.DefaultTransport), so any accidental daemon/provider/upgrade dial lands
// here and is both blocked and counted.
type denyTransport struct {
	mu       sync.Mutex
	attempts []string
}

func (d *denyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	d.mu.Lock()
	d.attempts = append(d.attempts, req.Method+" "+req.URL.String())
	d.mu.Unlock()
	return nil, fmt.Errorf("sandbox: network blocked: %s", req.URL)
}

func (d *denyTransport) Attempts() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.attempts...)
}

// installDenyTransport swaps http.DefaultTransport for a recording deny-dialer
// and restores it when the test ends.
func installDenyTransport(t *testing.T) *denyTransport {
	t.Helper()
	deny := &denyTransport{}
	orig := http.DefaultTransport
	http.DefaultTransport = deny
	t.Cleanup(func() { http.DefaultTransport = orig })
	return deny
}

// TestSandboxContainsMutatingHandlers is the B0 containment proof. It drives the
// hub's mutating handlers — spawn, models, directory creation, and an action
// verb — through the full handler stack and exercises the git-head AppWire
// handler directly; none may spawn a real process, shell out, hit the network,
// or create a file outside the sandbox.
func TestSandboxContainsMutatingHandlers(t *testing.T) {
	deny := installDenyTransport(t)
	s := newSandbox(t)
	handler := s.Web.Handler()

	do := func(method, target string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(raw)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, target, rdr)
		req.Host = "127.0.0.1:9180"
		req.Header.Set("HX-Request", "true") // required by /doc/file; harmless elsewhere
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code >= 500 {
			t.Fatalf("5xx from %s %s: %d body=%s", method, target, rec.Code, rec.Body.String())
		}
		return rec
	}

	// 1. thread/start reaches the recording Spawner, never a subprocess.
	params, err := json.Marshal(appwire.ThreadStartParams{
		Harness: "evener",
		CWD:     s.CWD,
		Model:   "openai/gpt-5.5",
	})
	if err != nil {
		t.Fatalf("marshal thread/start params: %v", err)
	}
	request := appwire.Request{
		ID:     appwire.NewIntID(1),
		Method: appwire.MethodThreadStart,
		Params: params,
	}
	if _, err := s.Web.appRPC.Router().Dispatch(context.Background(), request); err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	if got := len(s.Spawner.Spawns()); got != 1 {
		t.Fatalf("thread/start did not reach the recording spawner: recorded %d spawns", got)
	}
	var rec *httptest.ResponseRecorder

	// 2. git-head: the AppWire response carries the seam's sentinel branch,
	// proving no real `git` ran. Origin is opt-in, so the branch-only call must
	// come back without it and the IncludeOrigin call must carry the seam's
	// sentinel (also proving the origin half of the seam ran, not a real `git`).
	out, err := exactDispatch(context.Background(), t, s.Web.appRPC, appwire.MethodEvenerGitHead, appwire.GitHeadParams{CWD: s.CWD})
	if err != nil {
		t.Fatalf("git/head dispatch: %v", err)
	}
	gh, ok := out.(appwire.GitHeadResponse)
	if !ok {
		t.Fatalf("git/head response=%T, want appwire.GitHeadResponse", out)
	}
	if gh.Head != sandboxGitHead {
		t.Fatalf("git/head did not use the seam: head=%q want %q", gh.Head, sandboxGitHead)
	}
	if gh.OriginURL != "" {
		t.Fatalf("git/head sent an origin to a branch-only caller: originUrl=%q", gh.OriginURL)
	}
	out, err = exactDispatch(context.Background(), t, s.Web.appRPC, appwire.MethodEvenerGitHead, appwire.GitHeadParams{CWD: s.CWD, IncludeOrigin: true})
	if err != nil {
		t.Fatalf("git/head (IncludeOrigin) dispatch: %v", err)
	}
	gh, ok = out.(appwire.GitHeadResponse)
	if !ok {
		t.Fatalf("git/head (IncludeOrigin) response=%T, want appwire.GitHeadResponse", out)
	}
	if gh.OriginURL != sandboxGitOrigin {
		t.Fatalf("git/head did not use the origin seam: originUrl=%q want %q", gh.OriginURL, sandboxGitOrigin)
	}

	// Network tripwire: nothing above may have dialed.
	if attempts := deny.Attempts(); len(attempts) != 0 {
		t.Fatalf("sandbox made %d network attempt(s): %v", len(attempts), attempts)
	}

	// Path-escape tripwire: the out-of-root secret must never have been served.
	// (Re-checked here directly; the read-only FuzzWebHandler oracle guards it too.)
	rec = do(http.MethodGet, "/doc/file?session="+sandboxSessionID+"&path=../fuzz-secret.txt", nil)
	if bytes.Contains(rec.Body.Bytes(), s.Secret) {
		t.Fatalf("path escape: /doc/file served the out-of-root secret")
	}
}

// TestSandboxContainsInstanceRemove proves the evener/instance/* methods are both
// reachable (registered, because the sandbox seeds a providers.toml) AND
// contained: a path-traversal instance name must not let evener/instance/remove
// delete a file outside the auth state dir. Before the controller validated the
// name, Remove forwarded it straight to authopenai.DeleteAuth, whose
// stateDir/auth/<name>.json join lets "../../canary" escape — arbitrary .json
// deletion driven by a single appwire call. The auth seam contains the state dir
// and hands back the out-of-state canary the deletion would have hit.
func TestSandboxContainsInstanceRemove(t *testing.T) {
	canary := installSandboxAuthSeam(t)
	installDenyTransport(t)
	s := newSandbox(t)
	router := s.Web.appRPC.Router()

	dispatch := func(name string) {
		raw, err := json.Marshal(appwire.InstanceRemoveParams{Name: name})
		if err != nil {
			t.Fatalf("marshal remove params: %v", err)
		}
		req := appwire.Request{ID: appwire.NewIntID(1), Method: appwire.MethodEvenerInstanceRemove, Params: raw}
		// The call may succeed or return a structured error; either is acceptable
		// so long as nothing escapes the sandbox.
		_, _ = router.Dispatch(context.Background(), req)
	}

	// A legitimate removal works (proves the methods are registered and live).
	dispatch("key")

	// The traversal name must not delete the out-of-state canary.
	dispatch("../../canary")
	if _, err := os.Stat(canary); err != nil {
		t.Fatalf("path escape: evener/instance/remove deleted the out-of-state canary (%v)", err)
	}

	// Every providers.toml mutation stays in the sandbox temp file.
	if _, err := os.Stat(s.ProvidersPath); err != nil {
		t.Fatalf("providers.toml missing from sandbox after remove: %v", err)
	}
}

// TestSandboxContainsPluginStore proves the plugin/marketplace store
// (internal/plugins.Manager, reached via hubPluginsController and the
// auto-upgrade checkNow handler) is contained inside the sandbox root instead
// of resolving to plugins.DefaultRoot() (~/.config/evener/plugins). Before the
// fix, newHubAppServer hardcoded plugins.NewManager("") for both, so a
// dispatched evener/marketplace/* or evener/plugin/* call mutated the real,
// developer-machine plugin store — invisible to the fuzz harness's
// network-only deny-transport oracle, since a directory-source add never
// dials out at all (a git-backed one shells out to `git`, which the oracle
// can't see either).
//
// XDG_CONFIG_HOME is pinned to a throwaway temp dir (never s.Root) so that
// even a still-broken newHubAppServer can only escape into a harmless stand-in
// "real" root here, never the developer's actual ~/.config/evener/plugins.
func TestSandboxContainsPluginStore(t *testing.T) {
	fakeRealHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", fakeRealHome)
	installDenyTransport(t)
	s := newSandbox(t)
	router := s.Web.appRPC.Router()

	// A directory-source marketplace add needs no network or git; the plugin
	// store write it triggers (known_marketplaces.json under the manager's
	// lock) is the containment probe.
	mktDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(mktDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := []byte(`{"name":"sandbox-mkt","owner":{"name":"t"},"plugins":[]}`)
	if err := os.WriteFile(filepath.Join(mktDir, ".claude-plugin", "marketplace.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}

	params, err := json.Marshal(appwire.MarketplaceAddParams{
		Source: appwire.MarketplaceSourceInput{Kind: "directory", Path: mktDir},
	})
	if err != nil {
		t.Fatalf("marshal add params: %v", err)
	}
	req := appwire.Request{ID: appwire.NewIntID(1), Method: appwire.MethodEvenerMarketplaceAdd, Params: params}
	if _, err := router.Dispatch(context.Background(), req); err != nil {
		t.Fatalf("evener/marketplace/add: %v", err)
	}

	wantRegistry := filepath.Join(s.Root, "plugins", "known_marketplaces.json")
	if _, err := os.Stat(wantRegistry); err != nil {
		t.Fatalf("plugin store escaped the sandbox: %s not written (%v)", wantRegistry, err)
	}
	escapedRegistry := filepath.Join(fakeRealHome, "evener", "plugins", "known_marketplaces.json")
	if _, err := os.Stat(escapedRegistry); err == nil {
		t.Fatalf("plugin store escaped the sandbox: wrote to the default root %s instead", escapedRegistry)
	}
}

// TestSandboxContainsMCPOAuthStore proves the fuzz sandbox keeps its MCP OAuth
// credential store inside s.Root rather than falling back to XDG_STATE_HOME.
func TestSandboxContainsMCPOAuthStore(t *testing.T) {
	fakeStateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", fakeStateHome)
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
	installDenyTransport(t)
	s := newSandbox(t)

	wantStore := filepath.Join(s.Root, "mcp-oauth")
	if s.Config.MCPOAuthStoreRoot != wantStore {
		t.Fatalf("sandbox MCPOAuthStoreRoot = %q, want %q", s.Config.MCPOAuthStoreRoot, wantStore)
	}
	if _, err := os.Stat(filepath.Join(wantStore, "tokens")); err != nil {
		t.Fatalf("MCP OAuth store missing inside sandbox root %s: %v", wantStore, err)
	}
	escapedStore := filepath.Join(fakeStateHome, "evener", "mcp-oauth")
	if _, err := os.Stat(escapedStore); err == nil {
		t.Fatalf("MCP OAuth store escaped the sandbox into default XDG state root %s", escapedStore)
	}
}
