package apptranscript

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestTurnCacheEvictsBeyondBound(t *testing.T) {
	dir := t.TempDir()
	cache := NewTurnCache()
	paths := make([]string, defaultTurnCacheSize+1)
	for i := range paths {
		p := filepath.Join(dir, fmt.Sprintf("%02d.jsonl", i))
		paths[i] = p
		if err := os.WriteFile(p, []byte(`{"kind":"header","format_version":2}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.FailedToolCallsFromFile(p, testMaxLineBytes, 0); err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.entries) != defaultTurnCacheSize {
		t.Fatalf("cache holds %d entries, want %d (bounded)", len(cache.entries), defaultTurnCacheSize)
	}
	// LRU policy: the first path was loaded first and must be evicted, while
	// the remaining defaultTurnCacheSize paths survive.
	if _, ok := cache.entries[paths[0]]; ok {
		t.Fatalf("oldest path should have been evicted but is still cached")
	}
	if _, ok := cache.entries[paths[1]]; !ok {
		t.Fatalf("second-oldest path should still be cached but was evicted")
	}
	if _, ok := cache.entries[paths[len(paths)-1]]; !ok {
		t.Fatalf("newest path should still be cached but was evicted")
	}
}
