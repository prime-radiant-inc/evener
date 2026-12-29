package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/execsupport/valueexpr"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

func TestPrefetchLiveModelsPopulatesHeldRegistry(t *testing.T) {
	tomlPath := refreshGateway(t, `{"data":[{"id":"gpt-live"},{"id":"text-embedding-3-small"}]}`)
	dir := filepath.Dir(tomlPath)
	ctl := newTestInstancesController(t, tomlPath, dir, t.TempDir(), nil)
	if err := ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() {})
	got := entry(t, ctl.List(), "gw")
	if !slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "gpt-live" && !m.Disabled }) {
		t.Fatalf("entry models = %+v, want live gpt-live", got.Models)
	}
	if slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "text-embedding-3-small" }) {
		t.Fatalf("entry models = %+v, want the embedding id filtered out", got.Models)
	}
}

// The hub never executes a credential command (spec §10.1): the prefetch
// pass skips an instance whose credential material is command-backed
// rather than mint for it — no command runs, no request leaves, and the
// holder keeps whatever rows it already has. The agent's own live
// listing is the child's to make and stays untouched.
func TestPrefetchSkipsCommandCredentialedInstances(t *testing.T) {
	var hits int
	ctl, runs := commandCredentialController(t, func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-live"}]}`))
	})
	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() {})
	if *runs != 0 {
		t.Fatalf("the prefetch executed the credential command %d time(s); the hub never runs credential commands", *runs)
	}
	if hits != 0 {
		t.Fatal("the prefetch contacted the endpoint for an instance whose credential it never materializes")
	}
}

// The instance-list RPC mints nothing: its destination fingerprints read
// the transport identity alone, and the hub executes credential commands
// never (spec §10.1) — opening the settings pane must not run a
// password-manager command with no session launched.
func TestInstanceListNeverMintsCommandCredentials(t *testing.T) {
	ctl, runs := commandCredentialController(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	})
	if len(ctl.List().Instances) == 0 {
		t.Fatal("no instances listed")
	}
	if *runs != 0 {
		t.Fatalf("the instance-list RPC executed the credential command %d time(s); the pane displays destinations, the child alone runs credential commands", *runs)
	}
}

// commandCredentialController builds an instance whose key is a credential
// command and serves listing requests through handler. It returns the number
// of times the command ran.
func commandCredentialController(t *testing.T, handler http.HandlerFunc) (*hubInstancesController, *int) {
	t.Helper()
	valueexpr.ResetForTest()
	t.Cleanup(valueexpr.ResetForTest)
	runs := 0
	valueexpr.RunCommand = func(string, []string) (string, error) {
		runs++
		return "token", nil
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	tomlPath := filepath.Join(dir, "providers.toml")
	cfg := "[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \"" + srv.URL + "/v1\"\napi_key = '''$(gw-mint)'''\n"
	if err := os.WriteFile(tomlPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctl := newTestInstancesController(t, tomlPath, dir, t.TempDir(), nil)
	if err := ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return ctl, &runs
}

func TestPrefetchLiveModelsBroadcastsOnCapabilityChange(t *testing.T) {
	// Same id set, different advertised facts: the pass must still
	// broadcast, or the picker's cached descriptors go stale.
	tomlPath := refreshGateway(t, `{"data":[{"id":"gpt-live"}]}`)
	dir := filepath.Dir(tomlPath)
	ctl := newTestInstancesController(t, tomlPath, dir, t.TempDir(), nil)
	if err := ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	announced := 0
	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() { announced++ })
	if announced != 1 {
		t.Fatalf("announced = %d, want 1 after initial pass", announced)
	}
	// Simulate a capability change behind the same id: re-apply live
	// rows with a context window the cache did not have, then run a
	// pass whose endpoint reports the same id. The broadcast must
	// fire on the facts change even though the id set is identical.
	reg := ctl.reg.Get()
	contextWindow := 100
	reg.ApplyLive("gw", []registry.Model{{ID: "gpt-live", Caps: registry.Caps{ContextWindow: &contextWindow}}})
	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() { announced++ })
	if announced != 2 {
		t.Fatalf("announced = %d, want 2 after a capability-only change with identical ids", announced)
	}
}

// liveClientTestRegistry loads a minimal registry pinned to a state
// root, so LiveRegistryClient concurrency tests can alternate roots
// without any network.
func liveClientTestRegistry(t *testing.T, root string) *registry.Registry {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "providers.toml")
	if err := os.WriteFile(path, []byte("[providers.gw]\nbase = \"openai-compatible\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"k\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithConfigPath(path),
		registry.WithStateRoot(filepath.Join(t.TempDir(), root)),
		registry.WithOffline(true),
		registry.WithoutCache(),
	)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestLiveRegistryClientTouchesNoProcessGlobals(t *testing.T) {
	// LiveRegistryClient must not write process globals: concurrent
	// fetches bind scoped authenticators per request instead. Pin by
	// recording the globals, hammering construction from goroutines
	// with alternating roots, and asserting the globals never move.
	// (Fails if the builder rewrites DefaultCodex.StateDir or
	// ClientVersion per call.)
	r1 := liveClientTestRegistry(t, "root-one")
	r2 := liveClientTestRegistry(t, "root-two")
	beforeRoot, beforeVersion := tokenauth.DefaultCodex.StateDir, tokenauth.ClientVersion
	done := make(chan *llm.Client, 16)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() { defer wg.Done(); done <- LiveRegistryClient(r1) }()
		go func() { defer wg.Done(); done <- LiveRegistryClient(r2) }()
	}
	wg.Wait()
	close(done)
	for c := range done {
		if c == nil {
			t.Fatal("LiveRegistryClient returned nil under concurrency")
		}
	}
	if tokenauth.DefaultCodex.StateDir != beforeRoot || tokenauth.ClientVersion != beforeVersion {
		t.Fatalf(
			"LiveRegistryClient moved process globals: StateDir %q -> %q, version %q -> %q",
			beforeRoot, tokenauth.DefaultCodex.StateDir, beforeVersion, tokenauth.ClientVersion,
		)
	}
}

func TestPrefetchLiveModelsBroadcastsOnlyOnChange(t *testing.T) {
	tomlPath := refreshGateway(t, `{"data":[{"id":"gpt-live"},{"id":"text-embedding-3-small"}]}`)
	dir := filepath.Dir(tomlPath)
	ctl := newTestInstancesController(t, tomlPath, dir, t.TempDir(), nil)
	if err := ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	announced := 0
	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() { announced++ })
	if announced != 1 {
		t.Fatalf("announced = %d, want 1 after a pass that adds live ids", announced)
	}
	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() { announced++ })
	if announced != 1 {
		t.Fatalf("announced = %d, want still 1 after a pass that changes nothing", announced)
	}
}

func TestPrefetchLiveModelsSurvivesUnreachable(t *testing.T) {
	tomlPath := refreshGateway(t, `{"data":[{"id":"gpt-live"}]}`)
	dir := filepath.Dir(tomlPath)
	// A closed-port sibling must not fail or stall the pass.
	cfg, err := os.ReadFile(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg = append(cfg, []byte("[providers.dead]\nbase = \"openai-compatible\"\nbase_url = \"http://127.0.0.1:9/v1\"\napi_key = \"test-key\"\n")...)
	if err := os.WriteFile(tomlPath, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	ctl := newTestInstancesController(t, tomlPath, dir, t.TempDir(), nil)
	if err := ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	prefetchAllLiveModels(context.Background(), ctl.reg, nil, func() {})
	got := entry(t, ctl.List(), "gw")
	if !slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "gpt-live" }) {
		t.Fatalf("entry models = %+v, want live gpt-live despite dead sibling", got.Models)
	}
}

// TestFetchInstanceLiveFallsBackAfterFailedOrUnusableListing pins that a refresh
// that fails or yields an unusable listing restores the static catalog instead
// of keeping stale live rows.
func TestFetchInstanceLiveFallsBackAfterFailedOrUnusableListing(t *testing.T) {
	cases := []struct {
		name         string
		breakListing func(*listingGateway)
		wantErr      bool
		fetchFailure string
		modelFailure string
	}{
		{
			name:         "provider-failure",
			breakListing: func(gw *listingGateway) { gw.status.Store(http.StatusServiceUnavailable) },
			wantErr:      true,
			fetchFailure: "provider failure reported success",
			modelFailure: "entry models after provider failure = %+v, want static fallback without stale live ids",
		},
		{
			name:         "unusable-listing",
			breakListing: func(gw *listingGateway) { gw.noTools.Store(true) },
			fetchFailure: "unusable live fetch: %v",
			modelFailure: "entry models after unusable listing = %+v, want static fallback without filtered live ids",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctl, gw := newListingController(t)
			gw.status.Store(http.StatusOK)
			if err := fetchInstanceLive(context.Background(), ctl.reg, ctl.auth, "gw"); err != nil {
				t.Fatalf("initial live fetch: %v", err)
			}
			tc.breakListing(gw)
			err := fetchInstanceLive(context.Background(), ctl.reg, ctl.auth, "gw")
			if tc.wantErr {
				if err == nil {
					t.Fatal(tc.fetchFailure)
				}
			} else if err != nil {
				t.Fatalf(tc.fetchFailure, err)
			}
			got := entry(t, ctl.List(), "gw")
			if slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "gpt-live" }) ||
				!slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "catalog-fallback" }) {
				t.Fatalf(tc.modelFailure, got.Models)
			}
		})
	}
}

func TestFetchInstanceLiveCancellationPreservesLastLiveSnapshot(t *testing.T) {
	tomlPath := refreshGateway(t, `{"data":[{"id":"gpt-live"}]}`)
	dir := filepath.Dir(tomlPath)
	ctl := newTestInstancesController(t, tomlPath, dir, t.TempDir(), nil)
	if err := fetchInstanceLive(context.Background(), ctl.reg, ctl.auth, "gw"); err != nil {
		t.Fatalf("initial live fetch: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := fetchInstanceLive(ctx, ctl.reg, ctl.auth, "gw"); err == nil {
		t.Fatal("cancelled fetch reported success")
	}
	got := entry(t, ctl.List(), "gw")
	if !slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "gpt-live" }) {
		t.Fatalf("entry models after cancellation = %+v, want the last live snapshot preserved", got.Models)
	}
}

// The hub lists providers once at startup and never again on a timer: a
// provider is polled only when someone asks (Jesse, 2026-09-30).
func TestLiveModelsPrefetchRunsOnceAtStartup(t *testing.T) {
	ctl, gw := newListingController(t)
	gw.status.Store(http.StatusOK)
	runs := runStartupPrefetch(t, func(startBackground func(func())) {
		startLiveModelsPrefetch(t.Context(), ctl.reg, ctl.auth, startBackground, func() {})
	})
	if runs != 1 {
		t.Fatalf("the prefetch started %d background runs, want 1", runs)
	}
	if got := gw.hits.Load(); got != 1 {
		t.Fatalf("the provider was listed %d times, want once", got)
	}
}

// runStartupPrefetch hands start a synchronous background runner and returns
// how many runs it started. A startup pass returns; a prefetch that polled on
// a timer would never return, so the wait is bounded.
func runStartupPrefetch(t *testing.T, start func(startBackground func(func()))) int {
	t.Helper()
	runs := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		start(func(fn func()) { runs++; fn() })
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the prefetch never returned: it is still running after its startup pass")
	}
	return runs
}

// TestPrefetchKeepsAuthoritativeEmptyRoster pins the account-owned catalog
// through the hub's publish path and a reload: the subscription answered with
// no supported rows, so no bundled Copilot row may appear, before or after the
// snapshot is carried onto a fresh registry.
func TestPrefetchKeepsAuthoritativeEmptyRoster(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"empty", `{"data":[]}`},
		{"no tools", `{"data":[{"id":"no-tools","capabilities":{"supports":{"tool_calls":false}}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := &atomic.Int32{}
			status.Store(http.StatusOK)
			ctl := copilotListingController(t, status, tc.body)
			prefetchAllLiveModels(t.Context(), ctl.reg, nil, func() {})
			if got := entry(t, ctl.List(), "work"); len(got.Models) != 0 {
				t.Fatalf("models = %+v, want none from an authoritative empty roster", got.Models)
			}
			if err := ctl.reg.Reload(); err != nil {
				t.Fatalf("Reload: %v", err)
			}
			if got := entry(t, ctl.List(), "work"); len(got.Models) != 0 {
				t.Fatalf("models after reload = %+v, want the empty roster carried", got.Models)
			}
		})
	}
}

func TestRefreshKeepsLocallyDisabledCopilotModels(t *testing.T) {
	status := &atomic.Int32{}
	status.Store(http.StatusOK)
	ctl := copilotListingController(t, status, `{"data":[
	 {"id":"account-live-row","supported_endpoints":["/responses"],"capabilities":{"family":"gpt","supports":{"tool_calls":true}}}
	]}`)
	installRealProbeLoader(ctl.auth, filepath.Join(filepath.Dir(ctl.providersConfigPath), "credentials.toml"), nil)
	prefetchAllLiveModels(t.Context(), ctl.reg, nil, func() {})
	toggle := appwire.InstanceSetModelDisabledParams{Name: "work", Model: "account-live-row", Disabled: true}
	checkSwitch := func(disabled bool) {
		t.Helper()
		models := entry(t, ctl.List(), "work").Models
		if len(models) != 1 || models[0].ID != toggle.Model || models[0].Disabled != disabled {
			t.Fatalf("models = %+v, want only %s with disabled=%t", models, toggle.Model, disabled)
		}
	}
	checkSwitch(false)
	if err := ctl.SetModelDisabled(toggle); err != nil {
		t.Fatal(err)
	}
	checkSwitch(true)
	if err := ctl.RefreshModels(t.Context(), appwire.InstanceRefreshModelsParams{Name: "work"}); err != nil {
		t.Fatal(err)
	}
	checkSwitch(true)
	if ids, err := ctl.reg.Get().ModelIDs("work"); err != nil || len(ids) != 0 {
		t.Fatalf("picker IDs = %v, err = %v, want none", ids, err)
	}
	if resp, err := ctl.auth.TestCredentials(t.Context(), appwire.AuthTestParams{Provider: "work"}); err != nil || resp.Status != appwire.AuthTestStatusNoUsableModels {
		t.Fatalf("credential status = %q, err = %v, want no usable models", resp.Status, err)
	}
	toggle.Disabled = false
	if err := ctl.SetModelDisabled(toggle); err != nil {
		t.Fatal(err)
	}
	checkSwitch(false)
	if ids, err := ctl.reg.Get().ModelIDs("work"); err != nil || !slices.Equal(ids, []string{toggle.Model}) {
		t.Fatalf("picker IDs = %v, err = %v, want only %s", ids, err, toggle.Model)
	}
	if resp, err := ctl.auth.TestCredentials(t.Context(), appwire.AuthTestParams{Provider: "work"}); err != nil || resp.Status != appwire.AuthTestStatusSuccess {
		t.Fatalf("credential status = %q, err = %v, want success", resp.Status, err)
	}
}

// copilotListingController serves one mutable /models status for a Copilot
// instance whose stored credential makes its listing authoritative.
func copilotListingController(t *testing.T, status *atomic.Int32, body string) *hubInstancesController {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(status.Load()))
		if status.Load() == http.StatusOK {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	dir, stateDir := t.TempDir(), t.TempDir()
	if err := githubcopilot.SaveAuth(stateDir, "work", githubcopilot.AuthRecord{
		Instance: "work", Scheme: githubcopilot.AuthScheme, Version: 1,
		AccessToken: "access", CopilotToken: "copilot", AccountID: "account-1",
		ObtainedAt: time.Now().Add(-time.Hour), CopilotExpiry: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	tomlPath := filepath.Join(dir, "providers.toml")
	cfg := "[providers.work]\nbase = \"github-copilot\"\nbase_url = \"" + srv.URL + "/v1\"\n"
	if err := os.WriteFile(tomlPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	ctl := newTestInstancesController(t, tomlPath, dir, stateDir, nil)
	if err := ctl.reg.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return ctl
}

// TestFetchInstanceLiveInitialFailureKeepsStaticCatalog pins that a fetch that
// never succeeded publishes the preexisting non-authoritative fallback: the
// bundled Copilot catalog stays visible, and no authoritative empty roster is
// recorded for reloads to restore.
func TestFetchInstanceLiveInitialFailureKeepsStaticCatalog(t *testing.T) {
	status := &atomic.Int32{}
	status.Store(http.StatusServiceUnavailable)
	ctl := copilotListingController(t, status, `{"data":[]}`)
	if err := fetchInstanceLive(context.Background(), ctl.reg, ctl.auth, "work"); err == nil {
		t.Fatal("a provider failure reported success")
	}
	got := entry(t, ctl.List(), "work")
	if len(got.Models) == 0 {
		t.Fatal("models = none, want the bundled catalog after an initial fetch failure")
	}
	if listing, ok := ctl.reg.Get().LiveListingFor("work"); ok && listing.Authoritative {
		t.Fatalf("a failed fetch recorded an authoritative listing: %+v", listing)
	}
}

// TestFetchInstanceLiveFailureAfterRosterRestoresStaticCatalog pins that a
// transient failure after a good account roster keeps the preexisting failure
// fallback: the bundled catalog returns and the failed result is not recorded
// as an authoritative empty roster for a later reload to restore.
func TestFetchInstanceLiveFailureAfterRosterRestoresStaticCatalog(t *testing.T) {
	status := &atomic.Int32{}
	status.Store(http.StatusOK)
	ctl := copilotListingController(t, status, `{"data":[
	 {"id":"account-live-row","supported_endpoints":["/responses"],"capabilities":{"family":"gpt"}}
	]}`)
	if err := fetchInstanceLive(context.Background(), ctl.reg, ctl.auth, "work"); err != nil {
		t.Fatalf("initial live fetch: %v", err)
	}
	got := entry(t, ctl.List(), "work")
	if !slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "account-live-row" }) {
		t.Fatalf("entry models = %+v, want the account roster first", got.Models)
	}
	status.Store(http.StatusServiceUnavailable)
	if err := fetchInstanceLive(context.Background(), ctl.reg, ctl.auth, "work"); err == nil {
		t.Fatal("provider failure reported success")
	}
	got = entry(t, ctl.List(), "work")
	if slices.ContainsFunc(got.Models, func(m appwire.InstanceModelEntry) bool { return m.ID == "account-live-row" }) {
		t.Fatalf("entry models = %+v, want the stale account row gone", got.Models)
	}
	if len(got.Models) == 0 {
		t.Fatal("models = none, want the bundled catalog after the failed refresh")
	}
	if listing, ok := ctl.reg.Get().LiveListingFor("work"); ok && listing.Authoritative {
		t.Fatalf("a failed refresh recorded an authoritative listing: %+v", listing)
	}
}
