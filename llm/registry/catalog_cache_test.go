package registry

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const catalogCacheChildEnv = "EVENER_REGISTRY_CATALOG_CACHE_CHILD"

// TestLoad_CacheReplacesEmbeddedCatalog proves that a load which adopts a newer
// runtime cache materializes one catalog, not two: the embedded snapshot is
// only read when no newer runtime cache answers. The child process compares the
// retained heap of a newer cache load with an eager WithSnapshot load of the
// same body and checks that the embedded raw snapshot was never decompressed.
func TestLoad_CacheReplacesEmbeddedCatalog(t *testing.T) {
	withCache := catalogRetentionChild(t, "with-cache")
	withSnapshot := catalogRetentionChild(t, "with-snapshot")
	if withCache > withSnapshot+(1<<20) {
		t.Fatalf("retained heap with a newer cache = %d bytes, with snapshot = %d bytes: the embedded catalog was materialized alongside the cache", withCache, withSnapshot)
	}
}

func catalogRetentionChild(t *testing.T, mode string) int64 {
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
			var n int64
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
	opts := []Option{WithStateRoot(stateRoot), WithNoUserLayer(), WithOffline(true), WithEnv(mapEnv(nil))}
	if mode == "with-snapshot" {
		opts = append(opts, WithSnapshot(raw), WithoutCache())
	}
	r, err := Load(opts...)
	if err != nil {
		t.Fatal(err)
	}
	if mode == "with-cache" && embeddedRawWeak.Value() != nil {
		t.Fatal("embedded snapshot was decompressed even though a newer runtime cache answered")
	}
	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if mode == "with-cache" && r.catalogTag != LayerCache {
		t.Fatalf("catalog tag = %q, want the runtime cache", r.catalogTag)
	}
	if mode == "with-snapshot" && r.catalogTag != LayerSnapshot {
		t.Fatalf("catalog tag = %q, want the snapshot", r.catalogTag)
	}
	fmt.Printf("retained_bytes=%d\n", int64(after.HeapAlloc)-int64(before.HeapAlloc))
	runtime.KeepAlive(raw)
	runtime.KeepAlive(r)
}

func TestLoad_RuntimeCatalogCacheReusesAndInvalidates(t *testing.T) {
	// Not parallel: swaps package-level parseRuntimeCatalog and mergeRuntimeCatalog.
	oldParse := parseRuntimeCatalog
	oldMerge := mergeRuntimeCatalog
	t.Cleanup(func() {
		parseRuntimeCatalog = oldParse
		mergeRuntimeCatalog = oldMerge
	})

	var parses, merges int
	parseRuntimeCatalog = func(raw []byte) ([]Provider, error) {
		parses++
		return oldParse(raw)
	}
	mergeRuntimeCatalog = func(upstream []Provider, tag string, ov *Layer) (*Registry, error) {
		merges++
		return oldMerge(upstream, tag, ov)
	}

	sampleA, err := os.ReadFile("testdata/models.dev.sample.json")
	if err != nil {
		t.Fatal(err)
	}
	stateRoot := t.TempDir()
	cacheDir := filepath.Join(stateRoot, "catalog")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jsonPath := filepath.Join(cacheDir, "models.dev.json")
	metaPath := filepath.Join(cacheDir, "models.dev.meta.json")
	if err := os.WriteFile(jsonPath, sampleA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte(`{"fetched_at":"2999-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	load := func(extra ...Option) *Registry {
		t.Helper()
		opts := append([]Option{WithStateRoot(stateRoot), WithNoUserLayer(), WithOffline(true), WithEnv(mapEnv(nil))}, extra...)
		r, err := Load(opts...)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return r
	}

	// First load parses and merges once.
	r1 := load()
	if tag, _ := r1.Catalog(); tag != LayerCache {
		t.Fatalf("first catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 1 || merges != 1 {
		t.Fatalf("after first load: parses=%d merges=%d, want (1, 1)", parses, merges)
	}

	// Second load on unchanged cache reuses both parsed providers and merged registry.
	r2 := load()
	if tag, _ := r2.Catalog(); tag != LayerCache {
		t.Fatalf("second catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 1 || merges != 1 {
		t.Fatalf("after second load: parses=%d merges=%d, want (1, 1)", parses, merges)
	}

	// Mutating values returned from a cached load must not affect subsequent loads.
	mutationOpts := WithInstances(map[string]Provider{
		"openai":    {APIKey: "k"},
		"anthropic": {APIKey: "k"},
		"mine": {
			Base: "openai", APIKey: "k", Headers: map[string]string{"X-Mine": "1"},
			Transport: Transport{Vars: map[string]string{"MINE": "1"}, Body: map[string]any{"mine": true}},
		},
		"few": {Base: "openrouter", APIKey: "k", InheritModelsMatching: []string{"anthropic/*"}},
	})
	wantJSON := encodeAll(t, handedOut(t, load(mutationOpts)))
	for _, v := range handedOut(t, load(mutationOpts)) {
		overwrite(reflect.ValueOf(v))
	}
	if gotJSON := encodeAll(t, handedOut(t, load(mutationOpts))); !slices.Equal(gotJSON, wantJSON) {
		t.Fatal("mutating values from a cached registry altered a subsequent load")
	}
	if parses != 1 || merges != 1 {
		t.Fatalf("after mutation-check load: parses=%d merges=%d, want (1, 1)", parses, merges)
	}

	// Loading with a custom overlay reuses parsed providers without re-parsing JSON.
	rCustom := load(WithOverlay(EmbeddedOverlay()))
	if tag, _ := rCustom.Catalog(); tag != LayerCache {
		t.Fatalf("custom overlay catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 1 || merges != 2 {
		t.Fatalf("after custom overlay load: parses=%d merges=%d, want (1, 2)", parses, merges)
	}

	// Atomic rename with identical bytes (new inode) invalidates the cache.
	tmpPath := filepath.Join(cacheDir, "models.dev.json.tmp")
	if err := os.WriteFile(tmpPath, sampleA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpPath, jsonPath); err != nil {
		t.Fatal(err)
	}
	r4 := load()
	if tag, _ := r4.Catalog(); tag != LayerCache {
		t.Fatalf("after atomic rename catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 2 || merges != 3 {
		t.Fatalf("after atomic rename: parses=%d merges=%d, want (2, 3)", parses, merges)
	}

	// In-place update with changed content/mtime invalidates the cache.
	sampleB := append([]byte("\n"), sampleA...)
	if err := os.WriteFile(jsonPath, sampleB, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(jsonPath, future, future); err != nil {
		t.Fatal(err)
	}
	r5 := load()
	if tag, _ := r5.Catalog(); tag != LayerCache {
		t.Fatalf("after in-place update catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 3 || merges != 4 {
		t.Fatalf("after in-place update: parses=%d merges=%d, want (3, 4)", parses, merges)
	}

	// Same-inode, same-size, same-mtime rewrite still invalidates via change identity (ctime).
	prevInfo, err := os.Stat(jsonPath)
	if err != nil {
		t.Fatal(err)
	}
	prevCSec, prevCNsec, prevCOK := fileChangeTimeStamp(prevInfo)
	if !prevCOK {
		t.Fatal("expected platform file change time (ctime) support")
	}
	sameSizeSample := append([]byte(" "), sampleA...)
	if len(sameSizeSample) != len(sampleB) {
		t.Fatalf("fixture size mismatch: %d != %d", len(sameSizeSample), len(sampleB))
	}
	for range 1000 {
		if err := os.WriteFile(jsonPath, sameSizeSample, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(jsonPath, prevInfo.ModTime(), prevInfo.ModTime()); err != nil {
			t.Fatal(err)
		}
		curInfo, err := os.Stat(jsonPath)
		if err != nil {
			t.Fatal(err)
		}
		if sec, nsec, ok := fileChangeTimeStamp(curInfo); ok && (sec != prevCSec || nsec != prevCNsec) {
			break
		}
	}
	r5b := load()
	if tag, _ := r5b.Catalog(); tag != LayerCache {
		t.Fatalf("after same-mtime in-place rewrite catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 4 || merges != 5 {
		t.Fatalf("after same-mtime in-place rewrite: parses=%d merges=%d, want (4, 5)", parses, merges)
	}

	// Corrupt replacement evicts the cache and falls back to the embedded snapshot.
	if err := os.WriteFile(jsonPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rCorrupt := load()
	if tag, _ := rCorrupt.Catalog(); tag != LayerSnapshot {
		t.Fatalf("after corrupt replacement catalog tag = %q, want %q", tag, LayerSnapshot)
	}
	if len(rCorrupt.Warnings()) == 0 {
		t.Fatal("expected warning for corrupt catalog cache")
	}
	if parses != 5 {
		t.Fatalf("after corrupt replacement: parses=%d, want 5", parses)
	}

	// Restoring a valid cache after corruption re-parses and repopulates cleanly.
	if err := os.WriteFile(jsonPath, sampleA, 0o600); err != nil {
		t.Fatal(err)
	}
	rRecovered := load()
	if tag, _ := rRecovered.Catalog(); tag != LayerCache {
		t.Fatalf("after restore catalog tag = %q, want %q", tag, LayerCache)
	}
	if parses != 6 || merges != 6 {
		t.Fatalf("after restore: parses=%d merges=%d, want (6, 6)", parses, merges)
	}
	_ = load()
	if parses != 6 || merges != 6 {
		t.Fatalf("after post-restore cache hit: parses=%d merges=%d, want (6, 6)", parses, merges)
	}
}
