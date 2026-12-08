package hub

import (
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
	retained := func(web *WebServer) bool {
		t.Helper()
		if err := web.navigation.history.Remember(view, base, &snapshot); err != nil {
			t.Fatal(err)
		}
		_, ok := web.navigation.history.Lookup(view, base)
		return ok
	}
	if !retained(newTestWebServerWithConfig(t, hubcore.WebConfig{})) {
		t.Fatal("default budget dropped an entry that fits it")
	}
	if retained(newTestWebServerWithConfig(t, hubcore.WebConfig{NavigationCacheBytes: 1})) {
		t.Fatal("configured budget retained an entry larger than the budget")
	}
}
