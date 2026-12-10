package codemode

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

func TestRootCodeBudget_AtomicReservationAndReconciliation(t *testing.T) {
	t.Parallel()

	t.Run("defaults and snapshot", func(t *testing.T) {
		t.Parallel()
		clk := agenttest.NewFakeClockAt(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC))
		deadline := clk.Now().Add(30 * time.Second)
		b := NewRootCodeBudget(BudgetConfig{
			Clock:    clk,
			Deadline: deadline,
		})

		snap := b.Snapshot()
		if snap.MaxLLMQueries != DefaultMaxTreeLLMQueries {
			t.Fatalf("MaxLLMQueries = %d, want %d", snap.MaxLLMQueries, DefaultMaxTreeLLMQueries)
		}
		if snap.MaxAgentRuns != DefaultMaxTreeAgentRuns {
			t.Fatalf("MaxAgentRuns = %d, want %d", snap.MaxAgentRuns, DefaultMaxTreeAgentRuns)
		}
		if snap.MaxTokens != DefaultMaxTreeTokens {
			t.Fatalf("MaxTokens = %d, want %d", snap.MaxTokens, DefaultMaxTreeTokens)
		}
		if snap.LLMQueriesRemaining != DefaultMaxTreeLLMQueries ||
			snap.AgentRunsRemaining != DefaultMaxTreeAgentRuns ||
			snap.TokensRemaining != DefaultMaxTreeTokens {
			t.Fatalf("unexpected initial remaining snapshot: %+v", snap)
		}
		if snap.RemainingMS == nil || *snap.RemainingMS != 30_000 {
			t.Fatalf("RemainingMS = %v, want 30000", snap.RemainingMS)
		}
	})

	t.Run("concurrent token reservation prevents overspend and reconciles", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{
			MaxLLMQueries: 100,
			MaxAgentRuns:  10,
			MaxTokens:     1000,
		})

		const workers = 32
		const estPerCall int64 = 300 // at most 3 concurrent calls fit in 1000 tokens
		var admitted atomic.Int32
		var rejected atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		reconcilers := make(chan func(llm.Usage), workers)
		baseReq := llm.Request{Messages: []llm.Message{llm.User("x")}}
		policy := RouteOutputPolicy{MaxOutput: estPerCall - EstimateLLMRequestTokens(baseReq), HonorsCap: true}

		for range workers {
			wg.Go(func() {
				<-start
				req := baseReq
				rec, err := b.ReserveRequestTokens(&req, policy, true, true)
				if err != nil {
					if !errors.Is(err, ErrBudgetTokensExceeded) || !errors.Is(err, ErrBudgetExceeded) {
						t.Errorf("unexpected error type: %v", err)
					}
					rejected.Add(1)
					return
				}
				admitted.Add(1)
				reconcilers <- rec
			})
		}
		close(start)
		wg.Wait()
		close(reconcilers)

		if got := admitted.Load(); got != 3 {
			t.Fatalf("admitted = %d, want 3 (no concurrent overspend)", got)
		}
		if got := rejected.Load(); got != workers-3 {
			t.Fatalf("rejected = %d, want %d", got, workers-3)
		}

		snapMid := b.Snapshot()
		if snapMid.TokensReserved != 900 || snapMid.TokensUsed != 0 || snapMid.TokensRemaining != 100 {
			t.Fatalf("mid-flight snapshot = %+v, want reserved=900 used=0 remaining=100", snapMid)
		}

		// Reconcile actual usage lower than estimate (150 each -> 450 total) and check idempotency.
		for rec := range reconcilers {
			rec(llm.Usage{TotalTokens: 150})
			rec(llm.Usage{TotalTokens: 9_999}) // second call must be a no-op
		}

		snapAfter := b.Snapshot()
		if snapAfter.TokensReserved != 0 || snapAfter.TokensUsed != 450 || snapAfter.TokensRemaining != 550 {
			t.Fatalf("post-reconcile snapshot = %+v, want reserved=0 used=450 remaining=550", snapAfter)
		}
	})

	t.Run("query cap, agent run cap with refund, and deadline", func(t *testing.T) {
		t.Parallel()
		clk := agenttest.NewFakeClockAt(time.Date(2026, 11, 28, 19, 0, 0, 0, time.UTC))
		b := NewRootCodeBudget(BudgetConfig{
			MaxLLMQueries: 1,
			MaxAgentRuns:  1,
			MaxTokens:     10_000,
			Deadline:      clk.Now().Add(10 * time.Second),
			Clock:         clk,
		})

		req := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		policy := RouteOutputPolicy{MaxOutput: 100, HonorsCap: true}
		_, err := b.ReserveRequestTokens(&req, policy, false, true)
		if err != nil {
			t.Fatalf("first ReserveRequestTokens: %v", err)
		}
		req2 := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		if _, err := b.ReserveRequestTokens(&req2, policy, false, true); !errors.Is(err, ErrBudgetLLMQueriesExceeded) {
			t.Fatalf("second ReserveRequestTokens err = %v, want ErrBudgetLLMQueriesExceeded", err)
		}

		refund, err := b.ReserveAgentRun()
		if err != nil {
			t.Fatalf("first ReserveAgentRun: %v", err)
		}
		if _, err := b.ReserveAgentRun(); !errors.Is(err, ErrBudgetAgentRunsExceeded) {
			t.Fatalf("second ReserveAgentRun err = %v, want ErrBudgetAgentRunsExceeded", err)
		}
		// Refund restores the agent slot idempotently.
		refund()
		refund()
		if _, err := b.ReserveAgentRun(); err != nil {
			t.Fatalf("ReserveAgentRun after refund: %v", err)
		}

		clk.Advance(10 * time.Second)
		deadlineReq := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		if _, err := b.ReserveRequestTokens(&deadlineReq, RouteOutputPolicy{MaxOutput: 1, HonorsCap: true}, false, false); !errors.Is(err, ErrBudgetDeadlineExceeded) {
			t.Fatalf("ReserveRequestTokens after deadline err = %v, want ErrBudgetDeadlineExceeded", err)
		}
	})

	t.Run("context helpers and token estimation", func(t *testing.T) {
		t.Parallel()
		if got := RootBudgetFromContext(context.Background()); got != nil {
			t.Fatalf("expected nil budget from empty context, got %v", got)
		}
		noopReq := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		noopRec, err := ChargeRootBudgetRequest(context.Background(), &noopReq, RouteOutputPolicy{MaxOutput: 50, HonorsCap: true})
		if err != nil {
			t.Fatalf("ChargeRootBudgetRequest on empty context: %v", err)
		}
		noopRec(llm.Usage{TotalTokens: 50})

		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 500})
		ctx := WithRootBudget(context.Background(), b)
		if RootBudgetFromContext(ctx) != b {
			t.Fatal("RootBudgetFromContext did not return attached budget")
		}
		est := EstimateLLMRequestTokens(llm.Request{
			Messages: []llm.Message{llm.User("hello world from code mode")},
		})
		if est <= 0 {
			t.Fatalf("EstimateLLMRequestTokens = %d, want > 0", est)
		}
		budgetReq := llm.Request{Messages: []llm.Message{llm.User("hello world from code mode")}}
		rec, err := ChargeRootBudgetRequest(ctx, &budgetReq, RouteOutputPolicy{MaxOutput: 30, HonorsCap: true})
		if err != nil {
			t.Fatalf("ChargeRootBudgetRequest: %v", err)
		}
		rec(llm.Usage{InputTokens: 20, OutputTokens: 30})
		if got := b.Snapshot().TokensUsed; got != 50 {
			t.Fatalf("TokensUsed = %d, want 50", got)
		}
	})

	t.Run("UsageBudgetTokens discounts cache reads and RecordTokens tracks un-gated spend", func(t *testing.T) {
		t.Parallel()
		cacheRead := 1_657_984
		cacheWrite := 1_000
		cacheWrite1h := 500
		got := UsageBudgetTokens(llm.Usage{
			InputTokens:        276_025,
			OutputTokens:       63_869,
			CacheReadTokens:    &cacheRead,
			CacheWriteTokens:   &cacheWrite,
			CacheWrite1hTokens: &cacheWrite1h,
			TotalTokens:        1_999_378,
		})
		// Expected weighted total is 276025 + 63869 + 1000 + 500 + ceil(1657984/10) = 507193.
		if want := int64(507_193); got != want {
			t.Fatalf("UsageBudgetTokens = %d, want %d", got, want)
		}
		tinyCache := 1
		if got := UsageBudgetTokens(llm.Usage{CacheReadTokens: &tinyCache}); got != 1 {
			t.Fatalf("UsageBudgetTokens(1 cache read) = %d, want 1", got)
		}
		if got := UsageBudgetTokens(llm.Usage{TotalTokens: 750}); got != 750 {
			t.Fatalf("UsageBudgetTokens(TotalTokens fallback) = %d, want 750", got)
		}

		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 500})
		b.RecordTokens(600)
		snap := b.Snapshot()
		if snap.TokensUsed != 600 || snap.TokensRemaining != 0 {
			t.Fatalf("Snapshot after RecordTokens(600) = %+v, want used=600 remaining=0", snap)
		}
		overspendReq := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		if _, err := b.ReserveRequestTokens(&overspendReq, RouteOutputPolicy{MaxOutput: 1, HonorsCap: true}, false, false); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("ReserveRequestTokens after RecordTokens overspend = %v, want ErrBudgetTokensExceeded", err)
		}
	})
}

func TestRootCodeBudget_ReserveRequestTokens(t *testing.T) {
	t.Parallel()

	t.Run("clamps completion allowance to remaining room", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 1_000})
		b.RecordTokens(900)
		maxOut := 500
		req := llm.Request{
			Messages:  []llm.Message{llm.User("hello world")},
			MaxTokens: &maxOut,
		}
		promptEst := EstimateLLMRequestTokens(req)
		reconcile, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: true}, false, false)
		if err != nil {
			t.Fatalf("ReserveRequestTokens: %v", err)
		}
		want := 100 - promptEst
		if req.MaxTokens == nil || int64(*req.MaxTokens) != want {
			t.Fatalf("req.MaxTokens = %v, want clamped %d", req.MaxTokens, want)
		}
		reconcile(llm.Usage{InputTokens: 20, OutputTokens: 30, TotalTokens: 50})
		if got := b.Snapshot().TokensUsed; got != 950 {
			t.Fatalf("TokensUsed = %d, want 950", got)
		}
	})

	t.Run("keeps a cap already below the admitted room", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 1_000})
		maxOut := 10
		req := llm.Request{Messages: []llm.Message{llm.User("hi")}, MaxTokens: &maxOut}
		if _, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: true}, false, false); err != nil {
			t.Fatalf("ReserveRequestTokens: %v", err)
		}
		if req.MaxTokens == nil || *req.MaxTokens != 10 {
			t.Fatalf("req.MaxTokens = %v, want untouched 10", req.MaxTokens)
		}
	})

	t.Run("rejects when input alone leaves no completion room", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 10})
		b.RecordTokens(10)
		req := llm.Request{Messages: []llm.Message{llm.User("hello world")}}
		if _, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: true}, false, false); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("ReserveRequestTokens err = %v, want ErrBudgetTokensExceeded", err)
		}
		if req.MaxTokens != nil {
			t.Fatalf("req.MaxTokens after refusal = %v, want untouched nil", req.MaxTokens)
		}
	})

	t.Run("reserves a query slot when asked", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxLLMQueries: 1, MaxTokens: 10_000})
		req := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		if _, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 100, HonorsCap: true}, false, true); err != nil {
			t.Fatalf("first ReserveRequestTokens: %v", err)
		}
		req2 := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		if _, err := b.ReserveRequestTokens(&req2, RouteOutputPolicy{MaxOutput: 100, HonorsCap: true}, false, true); !errors.Is(err, ErrBudgetLLMQueriesExceeded) {
			t.Fatalf("second ReserveRequestTokens err = %v, want ErrBudgetLLMQueriesExceeded", err)
		}
	})

	t.Run("nil budget and empty context are no-ops", func(t *testing.T) {
		t.Parallel()
		var b *RootCodeBudget
		req := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		reconcile, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: true}, false, false)
		if err != nil {
			t.Fatalf("nil ReserveRequestTokens: %v", err)
		}
		reconcile(llm.Usage{TotalTokens: 50})
		if req.MaxTokens != nil {
			t.Fatalf("nil budget set req.MaxTokens = %v", *req.MaxTokens)
		}

		ctxReq := llm.Request{Messages: []llm.Message{llm.User("hi")}}
		ctxReconcile, err := ChargeRootBudgetRequest(context.Background(), &ctxReq, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: true})
		if err != nil {
			t.Fatalf("ChargeRootBudgetRequest on empty context: %v", err)
		}
		ctxReconcile(llm.Usage{TotalTokens: 50})

		budgeted := NewRootCodeBudget(BudgetConfig{MaxTokens: 1_000})
		budgeted.RecordTokens(900)
		ctx := WithRootBudget(context.Background(), budgeted)
		ctxReq2 := llm.Request{Messages: []llm.Message{llm.User("hello")}}
		ctxReconcile2, err := ChargeRootBudgetRequest(ctx, &ctxReq2, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: true})
		if err != nil {
			t.Fatalf("ChargeRootBudgetRequest: %v", err)
		}
		if ctxReq2.MaxTokens == nil || *ctxReq2.MaxTokens <= 0 || int64(*ctxReq2.MaxTokens) >= 100 {
			t.Fatalf("ChargeRootBudgetRequest MaxTokens = %v, want clamped into (0,100)", ctxReq2.MaxTokens)
		}
		ctxReconcile2(llm.Usage{TotalTokens: 50})
		if got := budgeted.Snapshot().TokensUsed; got != 950 {
			t.Fatalf("TokensUsed = %d, want 950", got)
		}
	})
}

func TestResolveRouteOutputPolicy(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()

	t.Run("codex route drops max_output_tokens but still reports its ceiling", func(t *testing.T) {
		t.Parallel()
		res, err := client.Resolve("openai-codex/gpt-5.6")
		if err != nil {
			t.Fatalf("Resolve openai-codex/gpt-5.6: %v", err)
		}
		policy := ResolveRouteOutputPolicy(client, "openai-codex", "gpt-5.6", false, 0)
		if policy.HonorsCap {
			t.Fatalf("HonorsCap = true, want false for fields.max_output_tokens = false")
		}
		if res.Caps.MaxOutputTokens == nil || policy.MaxOutput != int64(*res.Caps.MaxOutputTokens) {
			t.Fatalf("MaxOutput = %d, want catalog ceiling %v", policy.MaxOutput, res.Caps.MaxOutputTokens)
		}
		if policy.MaxOutput <= 0 {
			t.Fatalf("MaxOutput = %d, want a positive ceiling", policy.MaxOutput)
		}
	})

	t.Run("native responses route honors the cap", func(t *testing.T) {
		t.Parallel()
		res, err := client.Resolve("openai/gpt-5.2")
		if err != nil {
			t.Fatalf("Resolve openai/gpt-5.2: %v", err)
		}
		policy := ResolveRouteOutputPolicy(client, "openai", "gpt-5.2", true, 0)
		if !policy.HonorsCap {
			t.Fatal("HonorsCap = false, want true for openai/gpt-5.2")
		}
		if res.Caps.MaxOutputTokens == nil || policy.MaxOutput != int64(*res.Caps.MaxOutputTokens) {
			t.Fatalf("MaxOutput = %d, want catalog ceiling %v", policy.MaxOutput, res.Caps.MaxOutputTokens)
		}
	})

	t.Run("openai-chat fallback route with max_tokens enabled honors the cap", func(t *testing.T) {
		t.Parallel()
		policy := ResolveRouteOutputPolicy(client, "moonshotai", "kimi-k3", false, 0)
		if !policy.HonorsCap {
			t.Fatal("HonorsCap = false, want true when fields.max_tokens is enabled")
		}
		if policy.MaxOutput <= 0 {
			t.Fatalf("MaxOutput = %d, want a positive ceiling", policy.MaxOutput)
		}
	})

	t.Run("unresolved route uses the fallback cap or the default", func(t *testing.T) {
		t.Parallel()
		fallback := ResolveRouteOutputPolicy(client, "unknown-instance", "unknown-model", true, 2_048)
		if !fallback.HonorsCap {
			t.Fatal("HonorsCap = false, want true for an unresolved route")
		}
		if fallback.MaxOutput != 2_048 {
			t.Fatalf("MaxOutput = %d, want fallback cap 2048", fallback.MaxOutput)
		}
		plain := ResolveRouteOutputPolicy(client, "unknown-instance", "unknown-model", false, 0)
		if plain.MaxOutput != defaultRequestMaxOutputTokens {
			t.Fatalf("MaxOutput = %d, want default %d", plain.MaxOutput, defaultRequestMaxOutputTokens)
		}
	})
}

func TestCombineFallbackOutputPolicy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		primary  RouteOutputPolicy
		fallback RouteOutputPolicy
		want     RouteOutputPolicy
	}{
		{
			name:     "both honor caps takes the smaller ceiling",
			primary:  RouteOutputPolicy{MaxOutput: 16_384, HonorsCap: true},
			fallback: RouteOutputPolicy{MaxOutput: 32_768, HonorsCap: true},
			want:     RouteOutputPolicy{MaxOutput: 16_384, HonorsCap: true},
		},
		{
			name:     "uncapped fallback makes the pair unclampable at its ceiling",
			primary:  RouteOutputPolicy{MaxOutput: 16_384, HonorsCap: true},
			fallback: RouteOutputPolicy{MaxOutput: 128_000, HonorsCap: false},
			want:     RouteOutputPolicy{MaxOutput: 128_000, HonorsCap: false},
		},
		{
			name:     "uncapped primary makes the pair unclampable at its ceiling",
			primary:  RouteOutputPolicy{MaxOutput: 128_000, HonorsCap: false},
			fallback: RouteOutputPolicy{MaxOutput: 16_384, HonorsCap: true},
			want:     RouteOutputPolicy{MaxOutput: 128_000, HonorsCap: false},
		},
		{
			name:     "both uncapped keeps the larger ceiling",
			primary:  RouteOutputPolicy{MaxOutput: 8_192, HonorsCap: false},
			fallback: RouteOutputPolicy{MaxOutput: 128_000, HonorsCap: false},
			want:     RouteOutputPolicy{MaxOutput: 128_000, HonorsCap: false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CombineFallbackOutputPolicy(tc.primary, tc.fallback); got != tc.want {
				t.Fatalf("CombineFallbackOutputPolicy = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRootCodeBudget_ReserveRequestTokensUncappedRoute(t *testing.T) {
	t.Parallel()

	t.Run("refuses without lowering MaxTokens when the ceiling does not fit", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 1_000})
		b.RecordTokens(900)
		maxOut := 16_384
		req := llm.Request{Messages: []llm.Message{llm.User("hello")}, MaxTokens: &maxOut}
		if _, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: false}, false, false); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("ReserveRequestTokens err = %v, want ErrBudgetTokensExceeded", err)
		}
		if req.MaxTokens == nil || *req.MaxTokens != maxOut {
			t.Fatalf("req.MaxTokens after refusal = %v, want untouched %d", req.MaxTokens, maxOut)
		}
	})

	t.Run("admits the full ceiling without clamping MaxTokens and reconciles actual spend", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 10_000})
		maxOut := 16_384
		req := llm.Request{Messages: []llm.Message{llm.User("hello")}, MaxTokens: &maxOut}
		reconcile, err := b.ReserveRequestTokens(&req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: false}, false, false)
		if err != nil {
			t.Fatalf("ReserveRequestTokens: %v", err)
		}
		if req.MaxTokens == nil || *req.MaxTokens != maxOut {
			t.Fatalf("req.MaxTokens = %v, want untouched %d", req.MaxTokens, maxOut)
		}
		if snap := b.Snapshot(); snap.TokensReserved != EstimateLLMRequestTokens(req)+4_096 {
			t.Fatalf("reserved = %d, want prompt+ceiling", snap.TokensReserved)
		}
		reconcile(llm.Usage{TotalTokens: 50})
		if got := b.Snapshot().TokensUsed; got != 50 {
			t.Fatalf("TokensUsed = %d, want 50", got)
		}
	})

	t.Run("context helper applies the uncapped ceiling", func(t *testing.T) {
		t.Parallel()
		b := NewRootCodeBudget(BudgetConfig{MaxTokens: 1_000})
		ctx := WithRootBudget(context.Background(), b)
		req := llm.Request{Messages: []llm.Message{llm.User("hello")}}
		if _, err := ChargeRootBudgetRequest(ctx, &req, RouteOutputPolicy{MaxOutput: 4_096, HonorsCap: false}); !errors.Is(err, ErrBudgetTokensExceeded) {
			t.Fatalf("ChargeRootBudgetRequest err = %v, want ErrBudgetTokensExceeded", err)
		}
	})
}
