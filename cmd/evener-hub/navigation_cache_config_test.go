package hub

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
)

func TestLoadConfigNavigationCacheBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(path, []byte("navigation_cache_bytes = 1048576\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NavigationCacheBytes != 1<<20 {
		t.Fatalf("navigation_cache_bytes = %d, want %d", cfg.NavigationCacheBytes, 1<<20)
	}
}

func TestLoadConfigDefaultsNavigationCacheBytes(t *testing.T) {
	cfg, err := LoadConfig(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NavigationCacheBytes != defaultNavigationCacheBytes {
		t.Fatalf("navigation_cache_bytes = %d, want the %d-byte default", cfg.NavigationCacheBytes, defaultNavigationCacheBytes)
	}
}

func TestNavigationServiceAppliesConfiguredCacheBudget(t *testing.T) {
	if !navigationHistoryRetains(t, newTestWebServerWithConfig(t, hubcore.WebConfig{})) {
		t.Fatal("default budget dropped an entry that fits it")
	}
	if navigationHistoryRetains(t, newTestWebServerWithConfig(t, hubcore.WebConfig{NavigationCacheBytes: 1})) {
		t.Fatal("configured budget retained an entry larger than the budget")
	}
}

func TestHubStartupAppliesNavigationCacheBytes(t *testing.T) {
	root, cfg, deps := newTraceMainTestDeps(t)
	configPath := filepath.Join(root, "hub.toml")
	body := fmt.Sprintf("addr = %q\nrun_dir = %q\nstate_glob = %q\npast_index_db = %q\nhub_state_root = %q\nplugin_auto_upgrade = false\nnavigation_cache_bytes = 1\n",
		cfg.Addr, cfg.RunDir, cfg.StateGlob, cfg.PastIndexDB, cfg.HubStateRoot)
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	deps.loadConfig = loadConfigForCommandLine
	var served *WebServer
	deps.afterWeb = func(web *WebServer) { served = web }
	var stderr bytes.Buffer
	if err := runMain([]string{"--config", configPath, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	if served == nil {
		t.Fatal("startup built no web server")
	}
	if navigationHistoryRetains(t, served) {
		t.Fatal("startup ignored navigation_cache_bytes: a 1-byte budget retained a history entry")
	}
}

// navigationHistoryRetains reports whether the server's delta history keeps a
// small live-session entry under the server's configured budget.
func navigationHistoryRetains(t *testing.T, web *WebServer) bool {
	t.Helper()
	view := navigationResourceKey{Kind: navigationResourceLive, Limit: 50}
	snapshot, err := normalizeNavigationResource(view, hubapi.NavigationSectionResource{
		GenerationID: "g",
		Revision:     1,
		Sessions:     hubapi.NavigationArray[hubapi.NavigationSessionSummary]{navigationSchemaSession("local:s1", "s1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := appwire.NavigationReadBase{GenerationID: "g", Revision: 1, ETag: "tag-1"}
	if err := web.navigation.history.Remember(view, base, &snapshot); err != nil {
		t.Fatal(err)
	}
	_, ok := web.navigation.history.Lookup(view, base)
	return ok
}
