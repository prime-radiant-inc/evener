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
	leaderStarted := make(chan struct{})
	const n = 4
	joined := make(chan struct{}, n-1)
	cache.onJoinWait = func() {
		select {
		case joined <- struct{}{}:
		default:
		}
	}
	var calls atomic.Int32
	results := make([]BridgeLLMResult, n)
	hits := make([]bool, n)
	var wg sync.WaitGroup
	wg.Go(func() {
		res, hit := cache.Do(context.Background(), key, func(context.Context) BridgeLLMResult {
			calls.Add(1)
			close(leaderStarted)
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
		results[0] = res
		hits[0] = hit
	})
	<-leaderStarted
	for i := 1; i < n; i++ {
		wg.Go(func() {
			res, hit := cache.Do(context.Background(), key, func(context.Context) BridgeLLMResult {
				calls.Add(1)
				return BridgeLLMResult{}
			})
			results[i] = res
			hits[i] = hit
		})
	}
	for range n - 1 {
		<-joined
	}
	cache.onJoinWait = nil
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

	// Concurrent callers waiting on a rate-limited leader all receive the leader's
	// error without stampeding into duplicate provider calls or double-billing usage,
	// while a subsequent query after settlement still retries fresh.
	rlKey := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{Prompt: "rate-limited"})
	rlGate := make(chan struct{})
	rlLeaderStarted := make(chan struct{})
	rlJoined := make(chan struct{}, n-1)
	cache.onJoinWait = func() {
		select {
		case rlJoined <- struct{}{}:
		default:
		}
	}
	var rlCalls atomic.Int32
	rlErr := errors.New("429 rate limited")
	rlRes := make([]BridgeLLMResult, n)
	rlHits := make([]bool, n)
	var rlWG sync.WaitGroup
	rlWG.Go(func() {
		res, hit := cache.Do(context.Background(), rlKey, func(context.Context) BridgeLLMResult {
			rlCalls.Add(1)
			close(rlLeaderStarted)
			<-rlGate
			return BridgeLLMResult{
				Err:            rlErr,
				RequestedRoute: "openai/gpt-mini",
				ActualRoute:    "openai/gpt-mini",
				Usage:          llm.Usage{InputTokens: 10, TotalTokens: 10},
				DurationMS:     50,
			}
		})
		rlRes[0] = res
		rlHits[0] = hit
	})
	<-rlLeaderStarted
	for i := 1; i < n; i++ {
		rlWG.Go(func() {
			res, hit := cache.Do(context.Background(), rlKey, func(context.Context) BridgeLLMResult {
				rlCalls.Add(1)
				return BridgeLLMResult{Err: rlErr}
			})
			rlRes[i] = res
			rlHits[i] = hit
		})
	}
	for range n - 1 {
		<-rlJoined
	}
	cache.onJoinWait = nil
	close(rlGate)
	rlWG.Wait()
	if got := rlCalls.Load(); got != 1 {
		t.Fatalf("concurrent rate-limited callers made %d outbound calls, want 1 (no retry stampede)", got)
	}
	billedCount := 0
	for i := range n {
		if !errors.Is(rlRes[i].Err, rlErr) {
			t.Fatalf("rlRes[%d].Err = %v, want %v", i, rlRes[i].Err, rlErr)
		}
		if rlRes[i].Usage.TotalTokens > 0 {
			billedCount++
		}
	}
	if billedCount != 1 {
		t.Fatalf("billedCount across %d concurrent failed callers = %d, want 1", n, billedCount)
	}
	afterRL, hitAfterRL := cache.Do(context.Background(), rlKey, func(context.Context) BridgeLLMResult {
		rlCalls.Add(1)
		return BridgeLLMResult{Text: "after-rate-limit-ok"}
	})
	if hitAfterRL || afterRL.Err != nil || afterRL.Text != "after-rate-limit-ok" || rlCalls.Load() != 2 {
		t.Fatalf("retry after settled rate-limit = hit:%v text:%q err:%v calls:%d", hitAfterRL, afterRL.Text, afterRL.Err, rlCalls.Load())
	}

	// When ONLY the leader's own context cancels, a live waiter still retries fresh.
	cancelKey := PromptCacheKey("openai/gpt-5.2", BridgeLLMRequest{Prompt: "leader-canceled"})
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	cancelLeaderStarted := make(chan struct{})
	cancelJoined := make(chan struct{}, 1)
	cache.onJoinWait = func() {
		select {
		case cancelJoined <- struct{}{}:
		default:
		}
	}
	var cancelCalls atomic.Int32
	var cancelWG sync.WaitGroup
	var leaderRes, waiterRes BridgeLLMResult
	var waiterHit bool
	cancelWG.Go(func() {
		leaderRes, _ = cache.Do(leaderCtx, cancelKey, func(ctx context.Context) BridgeLLMResult {
			cancelCalls.Add(1)
			close(cancelLeaderStarted)
			<-ctx.Done()
			return BridgeLLMResult{Err: ctx.Err()}
		})
	})
	<-cancelLeaderStarted
	cancelWG.Go(func() {
		waiterRes, waiterHit = cache.Do(context.Background(), cancelKey, func(context.Context) BridgeLLMResult {
			cancelCalls.Add(1)
			return BridgeLLMResult{Text: "waiter-took-over"}
		})
	})
	<-cancelJoined
	cache.onJoinWait = nil
	cancelLeader()
	cancelWG.Wait()
	if !errors.Is(leaderRes.Err, context.Canceled) {
		t.Fatalf("leaderRes.Err = %v, want context.Canceled", leaderRes.Err)
	}
	if waiterHit || waiterRes.Err != nil || waiterRes.Text != "waiter-took-over" || cancelCalls.Load() != 2 {
		t.Fatalf("waiter after leader cancel = hit:%v text:%q err:%v calls:%d", waiterHit, waiterRes.Text, waiterRes.Err, cancelCalls.Load())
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

func TestPromptCacheKey_RepairPolicyShapesSchemaKeys(t *testing.T) {
	t.Parallel()

	bp := func(v bool) *bool { return &v }
	schema := map[string]any{"type": "object"}
	base := BridgeLLMRequest{Prompt: "score", Schema: schema}

	omitted := PromptCacheKey("openai/gpt-5.2", base)
	explicitTrue := base
	explicitTrue.Repair = bp(true)
	if got := PromptCacheKey("openai/gpt-5.2", explicitTrue); got != omitted {
		t.Fatalf("schema repair omitted vs explicit true keys differ: %q vs %q", omitted, got)
	}

	explicitFalse := base
	explicitFalse.Repair = bp(false)
	if got := PromptCacheKey("openai/gpt-5.2", explicitFalse); got == omitted {
		t.Fatalf("schema repair false collided with omitted repair policy: both %q", got)
	}

	text := BridgeLLMRequest{Prompt: "score"}
	textFalse := text
	textFalse.Repair = bp(false)
	if got, want := PromptCacheKey("openai/gpt-5.2", textFalse), PromptCacheKey("openai/gpt-5.2", text); got != want {
		t.Fatalf("non-schema repair false changed the key: %q vs %q", got, want)
	}
}
