package registry

import (
	"runtime"
	"testing"
)

// Every process that loads a registry keeps it, so a load may add little to the
// parsed catalog that its layers share.
func TestLoad_MergedRecordsRetainLittleBesideTheCatalog(t *testing.T) {
	// Not parallel: it reads process-global heap statistics.
	load := func() *Registry {
		r, err := Load(WithStateRoot(t.TempDir()), WithNoUserLayer(), WithOffline(true), WithEnv(mapEnv(nil)))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := load() // parses and caches the embedded catalog
	const loads = 4
	var held [loads]*Registry
	before := liveHeap()
	for i := range held {
		held[i] = load()
	}
	perLoad := (liveHeap() - before) / loads
	runtime.KeepAlive(first)
	runtime.KeepAlive(held)
	if limit := int64(5 << 19); perLoad > limit {
		t.Errorf("a load retains %d bytes beside the catalog, want at most %d", perLoad, limit)
	}
}

func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}
