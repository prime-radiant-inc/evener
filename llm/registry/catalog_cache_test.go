package registry

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const catalogCacheChildEnv = "EVENER_REGISTRY_CATALOG_CACHE_CHILD"

// TestLoad_CacheReplacesEmbeddedCatalog proves that a load which adopts a newer
// runtime cache materializes one catalog, not two: the embedded snapshot is
// only read when no newer runtime cache answers. The child process writes the
// same catalog body to the cache and compares its post-load retained heap with
// a load that has to fall back to the embedded snapshot.
func TestLoad_CacheReplacesEmbeddedCatalog(t *testing.T) {
	withCache := catalogRetentionChild(t, "with-cache")
	withoutCache := catalogRetentionChild(t, "without-cache")
	if withCache > withoutCache+(1<<20) {
		t.Fatalf("retained heap with a newer cache = %d bytes, without a cache = %d bytes: the embedded catalog was materialized alongside the cache", withCache, withoutCache)
	}
}

func catalogRetentionChild(t *testing.T, mode string) uint64 {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "-test.run=^TestCatalogCacheChild$", "-test.v")
	cmd.Env = append(os.Environ(), catalogCacheChildEnv+"="+mode)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("catalog retention child (%s) failed: %v\n%s", mode, err, out)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if value, ok := strings.CutPrefix(line, "retained_bytes="); ok {
			var n uint64
			if _, err := fmt.Sscanf(value, "%d", &n); err != nil {
				t.Fatalf("catalog retention child (%s) reported %q: %v", mode, value, err)
			}
			return n
		}
	}
	t.Fatalf("catalog retention child (%s) reported no retained heap\n%s", mode, out)
	return 0
}

// TestCatalogCacheChild is the helper process for
// TestLoad_CacheReplacesEmbeddedCatalog.
func TestCatalogCacheChild(t *testing.T) {
	mode := os.Getenv(catalogCacheChildEnv)
	if mode == "" {
		t.Skip("helper process for TestLoad_CacheReplacesEmbeddedCatalog")
	}
	raw, _, err := EmbeddedSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	stateRoot := t.TempDir()
	if mode == "with-cache" {
		dir := filepath.Join(stateRoot, "catalog")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "models.dev.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		meta := []byte(`{"fetched_at":"2999-01-01T00:00:00Z"}`)
		if err := os.WriteFile(filepath.Join(dir, "models.dev.meta.json"), meta, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	r, err := Load(WithStateRoot(stateRoot), WithNoUserLayer(), WithOffline(true), WithEnv(mapEnv(nil)))
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if mode == "with-cache" && r.catalogTag != LayerCache {
		t.Fatalf("catalog tag = %q, want the runtime cache", r.catalogTag)
	}
	if mode == "without-cache" && r.catalogTag != LayerSnapshot {
		t.Fatalf("catalog tag = %q, want the embedded snapshot", r.catalogTag)
	}
	fmt.Printf("retained_bytes=%d\n", after.HeapAlloc-before.HeapAlloc)
	runtime.KeepAlive(r)
}
