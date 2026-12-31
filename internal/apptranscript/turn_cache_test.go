package apptranscript

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// loadItemProjection is the cache core, split out so tests can supply a
// counting parse function.
func (c *TurnCache) loadItemProjection(path string, parse func() ([]appwire.Turn, error)) ([]appwire.Turn, error) {
	return c.loadItemProjectionContext(context.Background(), path, parse)
}

func TestTurnCacheEvictsBeyondBound(t *testing.T) {
	dir := t.TempDir()
	cache := NewTurnCache()
	paths := make([]string, defaultTurnCacheSize+1)
	for i := range paths {
		p := filepath.Join(dir, fmt.Sprintf("%02d.jsonl", i))
		paths[i] = p
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return nil, nil })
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

func TestTurnCacheReusesNativeItemProjection(t *testing.T) {
	path := writeEntries(t,
		userEntry(1, "question"),
		transcript.Entry{Kind: "entry", Seq: 2, Turn: schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("answer")}},
	)
	cache := NewTurnCache()
	first, err := cache.ItemTurnsFromFile(path, testMaxLineBytes, sequentialTestProjector())
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.ItemTurnsFromFile(path, testMaxLineBytes, sequentialTestProjector())
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("native item turns=%d/%d, want one logical turn", len(first), len(second))
	}
}

func TestTurnCacheParseReuse(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       func(dir string) string
		setup      func(t *testing.T, path string)
		rewrite    func(t *testing.T, path string)
		result     []appwire.Turn
		loads      []int
		wantParses []int
	}{
		{
			name: "reuses_parse_until_file_changes",
			path: func(dir string) string { return filepath.Join(dir, "t.jsonl") },
			setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("a\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			rewrite: func(t *testing.T, path string) {
				t.Helper()
				if err := os.WriteFile(path, []byte("a\nb\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			loads:      []int{3, 2},
			result:     []appwire.Turn{{ID: "turn_1"}},
			wantParses: []int{1, 2},
		},
		{
			name:       "missing_file_parses_uncached",
			path:       func(dir string) string { return filepath.Join(dir, "nope.jsonl") },
			loads:      []int{2},
			wantParses: []int{2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := tc.path(dir)
			if tc.setup != nil {
				tc.setup(t, path)
			}
			cache := NewTurnCache()
			parses := 0
			parse := func() ([]appwire.Turn, error) {
				parses++
				return tc.result, nil
			}
			for phase, loads := range tc.loads {
				if phase > 0 && tc.rewrite != nil {
					tc.rewrite(t, path)
				}
				for range loads {
					_, _ = cache.loadItemProjection(path, parse)
				}
				if parses != tc.wantParses[phase] {
					t.Fatalf("phase %d parses=%d, want %d", phase, parses, tc.wantParses[phase])
				}
			}
		})
	}
}

func makeSizedTurns(id string, payloadBytes int) []appwire.Turn {
	return []appwire.Turn{{
		ID: id,
		Items: []appwire.ThreadItem{{
			Type: "agentMessage",
			ID:   id + "-item",
			Text: strings.Repeat("x", payloadBytes),
		}},
	}}
}

func sumTurnCacheBytes(c *TurnCache) int {
	total := 0
	for _, entry := range c.entries {
		total += entry.turnsBytes
	}
	return total
}

func TestTurnCacheEvictsByByteBudget(t *testing.T) {
	dir := t.TempDir()
	entryTurns := makeSizedTurns("t", 1024)
	entryBytes := estimateTurnsBytes(entryTurns)
	cache := newTurnCacheWithBudget(16, entryBytes*2+entryBytes/2)

	paths := make([]string, 3)
	for i := range paths {
		p := filepath.Join(dir, fmt.Sprintf("%02d.jsonl", i))
		paths[i] = p
		if err := os.WriteFile(p, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) {
			return makeSizedTurns("t", 1024), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := cache.entries[paths[0]]; ok {
		t.Fatal("oldest entry should have been evicted under byte budget")
	}
	if _, ok := cache.entries[paths[1]]; !ok {
		t.Fatal("middle entry should still be cached")
	}
	if _, ok := cache.entries[paths[2]]; !ok {
		t.Fatal("newest entry should still be cached")
	}
	if cache.totalBytes > cache.maxBytes {
		t.Fatalf("totalBytes=%d exceeds maxBytes=%d", cache.totalBytes, cache.maxBytes)
	}
	if got := sumTurnCacheBytes(cache); cache.totalBytes != got {
		t.Fatalf("totalBytes=%d does not match sum of entries=%d", cache.totalBytes, got)
	}
}

func TestTurnCacheSkipsOversizedTurnsAndUpdatesAccounting(t *testing.T) {
	dir := t.TempDir()
	small := makeSizedTurns("small", 256)
	smallBytes := estimateTurnsBytes(small)
	medium := makeSizedTurns("med", 768)
	mediumBytes := estimateTurnsBytes(medium)
	maxBytes := mediumBytes + 64
	cache := newTurnCacheWithBudget(16, maxBytes)

	p := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(p, []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Oversized turns are returned uncached and leave no empty cache entry.
	big := makeSizedTurns("big", maxBytes+512)
	got, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return big, nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "big" {
		t.Fatalf("oversized load returned %+v, want uncached turns", got)
	}
	if len(cache.entries) != 0 || cache.totalBytes != 0 {
		t.Fatalf("oversized load polluted cache: entries=%d totalBytes=%d", len(cache.entries), cache.totalBytes)
	}

	// Cache a small entry, then replace it with a medium entry on file change.
	if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return small, nil }); err != nil {
		t.Fatal(err)
	}
	if cache.totalBytes != smallBytes {
		t.Fatalf("totalBytes after small=%d, want %d", cache.totalBytes, smallBytes)
	}
	if err := os.WriteFile(p, []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return medium, nil }); err != nil {
		t.Fatal(err)
	}
	if cache.totalBytes != mediumBytes || sumTurnCacheBytes(cache) != mediumBytes {
		t.Fatalf("totalBytes after replace=%d sum=%d, want %d", cache.totalBytes, sumTurnCacheBytes(cache), mediumBytes)
	}

	// Attach a scanMemo and verify replacing with oversized turns drops turns
	// and totalBytes while keeping the scanMemo intact.
	entry := cache.entries[p]
	entry.failedToolCalls = &scanMemo[int]{value: 3}
	cache.entries[p] = entry
	if err := os.WriteFile(p, []byte("a\nb\nc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return big, nil }); err != nil {
		t.Fatal(err)
	}
	updated, ok := cache.entries[p]
	if !ok {
		t.Fatal("entry with scanMemo was dropped when turns were oversized")
	}
	if updated.full || updated.turns != nil || updated.turnsBytes != 0 || cache.totalBytes != 0 {
		t.Fatalf("oversized replace left turns cached: full=%v turnsBytes=%d totalBytes=%d", updated.full, updated.turnsBytes, cache.totalBytes)
	}
	if updated.failedToolCalls == nil || updated.failedToolCalls.value != 3 {
		t.Fatalf("scanMemo was lost on oversized replace: %+v", updated.failedToolCalls)
	}

	// Restore small turns and confirm invalidate subtracts totalBytes back to 0.
	if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return small, nil }); err != nil {
		t.Fatal(err)
	}
	if cache.totalBytes != smallBytes {
		t.Fatalf("totalBytes before invalidate=%d, want %d", cache.totalBytes, smallBytes)
	}
	cache.invalidate(p)
	if cache.totalBytes != 0 || len(cache.entries) != 0 {
		t.Fatalf("after invalidate: entries=%d totalBytes=%d, want 0/0", len(cache.entries), cache.totalBytes)
	}

	// Oversized replace without a scanMemo (both metadata-changed and
	// metadata-matched) must subtract totalBytes once rather than twice, so
	// subsequent budget eviction still triggers accurately.
	for _, changeMetadata := range []bool{true, false} {
		if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return medium, nil }); err != nil {
			t.Fatal(err)
		}
		if cache.totalBytes != mediumBytes {
			t.Fatalf("totalBytes before oversized replace (changeMetadata=%t)=%d, want %d", changeMetadata, cache.totalBytes, mediumBytes)
		}
		if changeMetadata {
			if err := os.WriteFile(p, []byte("a\nb\nc\nd\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return big, nil }); err != nil {
				t.Fatal(err)
			}
		} else {
			// Bypass the cache-hit fast path to exercise the post-parse replace
			// path with identical file metadata and no scanMemo.
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			entry := cache.entries[p]
			entry.full = false
			entry.size = fi.Size()
			entry.mod = fi.ModTime()
			entry.fileIdentity = FileIdentity(fi)
			entry.changeIdentity = FileChangeIdentity(fi)
			cache.entries[p] = entry
			if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return big, nil }); err != nil {
				t.Fatal(err)
			}
		}
		if cache.totalBytes != 0 || len(cache.entries) != 0 {
			t.Fatalf("oversized replace without scanMemo (changeMetadata=%t): entries=%d totalBytes=%d, want 0/0", changeMetadata, len(cache.entries), cache.totalBytes)
		}
	}

	// Verify byte-budget eviction still fires after those oversized replaces.
	p2 := filepath.Join(dir, "second.jsonl")
	if err := os.WriteFile(p2, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.loadItemProjection(p, func() ([]appwire.Turn, error) { return medium, nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.loadItemProjection(p2, func() ([]appwire.Turn, error) { return medium, nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.entries[p]; ok {
		t.Fatal("oldest entry survived past byte budget after oversized replaces")
	}
	if cache.totalBytes != mediumBytes {
		t.Fatalf("totalBytes after eviction=%d, want %d", cache.totalBytes, mediumBytes)
	}
}
