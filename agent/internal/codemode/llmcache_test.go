package codemode

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/llm"
)

func TestPromptCache_SingleflightDedupDeleteOnErrorAndCloneIsolation(t *testing.T) {
	t.Parallel()

	cache := NewPromptCache(16)
	req := BridgeLLMRequest{
		Prompt: "classify sentiment",
		System: "be concise",
		Model:  "fast",
		Schema: map[string]any{"type": "object", "properties": map[string]any{"mood": map[string]any{"type": "string"}}},
	}
	key := PromptCacheKey("openai/gpt-5.2", req)
	key2 := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{
		Prompt: "classify sentiment",
		System: "be concise",
		Model:  "fast",
		Schema: map[string]any{"properties": map[string]any{"mood": map[string]any{"type": "string"}}, "type": "object"},
	})
	if key != key2 {
		t.Fatalf("canonical key mismatch for equivalent schemas: %q != %q", key, key2)
	}

	// Concurrent identical calls share a single in-flight execution.
	gate := make(chan struct{})
	var calls atomic.Int32
	const n = 4
	results := make([]BridgeLLMResult, n)
	hits := make([]bool, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			res, hit := cache.Do(context.Background(), key, func(context.Context) BridgeLLMResult {
				calls.Add(1)
				<-gate
				return BridgeLLMResult{
					Text:           `{"mood":"pos"}`,
					Data:           map[string]any{"mood": "pos"},
					HasSchema:      true,
					RequestedRoute: "openai/gpt-4o-mini",
					ActualRoute:    "openai/gpt-4o-mini",
					Usage:          llm.Usage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50},
					DurationMS:     120,
				}
			})
			results[i] = res
			hits[i] = hit
		})
	}
	close(gate)
	wg.Wait()

	if got := calls.Load(); got != 1 {
		t.Fatalf("outbound calls = %d, want 1 (in-flight singleflight dedup)", got)
	}
	hitCount := 0
	for i := range n {
		if hits[i] {
			hitCount++
			if results[i].Usage.TotalTokens != 0 {
				t.Fatalf("cache hit[%d] billed %d tokens, want 0", i, results[i].Usage.TotalTokens)
			}
		}
		m, ok := results[i].Data.(map[string]any)
		if !ok || m["mood"] != "pos" {
			t.Fatalf("results[%d].Data = %#v, want {mood:pos}", i, results[i].Data)
		}
	}
	if hitCount != n-1 {
		t.Fatalf("hitCount = %d, want %d", hitCount, n-1)
	}

	// Mutating one caller's returned Data map must not corrupt subsequent hits.
	results[0].Data.(map[string]any)["mood"] = "corrupted"
	resAfter, hitAfter := cache.Do(context.Background(), key, func(context.Context) BridgeLLMResult {
		t.Fatal("unexpected miss after cached entry")
		return BridgeLLMResult{}
	})
	if !hitAfter || resAfter.Data.(map[string]any)["mood"] != "pos" {
		t.Fatalf("cache hit after mutation = hit:%v data:%#v, want pos", hitAfter, resAfter.Data)
	}

	// Failed entries are deleted immediately so subsequent callers retry.
	errKey := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{Prompt: "flaky"})
	var flakyCalls atomic.Int32
	r1, h1 := cache.Do(context.Background(), errKey, func(context.Context) BridgeLLMResult {
		flakyCalls.Add(1)
		return BridgeLLMResult{Err: errors.New("transient 503")}
	})
	if h1 || r1.Err == nil {
		t.Fatalf("first flaky call = hit:%v err:%v, want miss+err", h1, r1.Err)
	}
	r2, h2 := cache.Do(context.Background(), errKey, func(context.Context) BridgeLLMResult {
		flakyCalls.Add(1)
		return BridgeLLMResult{Text: "recovered"}
	})
	if h2 || r2.Err != nil || r2.Text != "recovered" || flakyCalls.Load() != 2 {
		t.Fatalf("retry after failed entry = hit:%v text:%q err:%v calls:%d", h2, r2.Text, r2.Err, flakyCalls.Load())
	}

	// Panicking leader cleans up its entry and never deadlocks subsequent callers.
	panicKey := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{Prompt: "panic-key"})
	func() {
		defer func() { _ = recover() }()
		_, _ = cache.Do(context.Background(), panicKey, func(context.Context) BridgeLLMResult {
			panic("boom")
		})
	}()
	afterPanic, hitAfterPanic := cache.Do(context.Background(), panicKey, func(context.Context) BridgeLLMResult {
		return BridgeLLMResult{Text: "after-panic-ok"}
	})
	if hitAfterPanic || afterPanic.Err != nil || afterPanic.Text != "after-panic-ok" {
		t.Fatalf("after panic = hit:%v text:%q err:%v, want miss+after-panic-ok", hitAfterPanic, afterPanic.Text, afterPanic.Err)
	}
}

func TestPromptCacheKey_DistinguishesMissingVsEmptySchema(t *testing.T) {
	t.Parallel()

	textKey := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{
		Prompt: "return json",
		Schema: nil,
	})
	emptySchemaKey := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{
		Prompt: "return json",
		Schema: map[string]any{},
	})
	if textKey == emptySchemaKey {
		t.Fatalf("PromptCacheKey collided between nil schema and empty schema {}: both %q", textKey)
	}
	emptySchemaKey2 := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{
		Prompt: "return json",
		Schema: map[string]any{},
	})
	if emptySchemaKey != emptySchemaKey2 {
		t.Fatalf("identical empty schemas produced different keys: %q vs %q", emptySchemaKey, emptySchemaKey2)
	}
}
