package codemode

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

const (
	// DefaultMaxTreeLLMQueries caps single-shot llm.query calls across a root
	// session tree.
	DefaultMaxTreeLLMQueries = 256

	// DefaultMaxTreeAgentRuns caps nested agent runs across a root session tree.
	DefaultMaxTreeAgentRuns = 128

	// DefaultMaxTreeTokens caps aggregate cost-weighted billed + reserved tokens
	// (uncached input + cache writes + output + 0.1x cache reads) across nested
	// llm.query, child delegate, and auxiliary calls in a root session tree.
	DefaultMaxTreeTokens int64 = 2_000_000

	defaultRequestMaxOutputTokens int64 = 4096
)

var (
	// ErrBudgetExceeded is the base sentinel for all RootCodeBudget limit failures.
	ErrBudgetExceeded = errors.New("codemode: root code budget exceeded")
	// ErrBudgetLLMQueriesExceeded reports exhaustion of the tree-wide LLM query cap.
	ErrBudgetLLMQueriesExceeded = errors.New("codemode: tree llm query budget exceeded")
	// ErrBudgetAgentRunsExceeded reports exhaustion of the tree-wide agent run cap.
	ErrBudgetAgentRunsExceeded = errors.New("codemode: tree agent run budget exceeded")
	// ErrBudgetTokensExceeded reports exhaustion of the tree-wide token cap.
	ErrBudgetTokensExceeded = errors.New("codemode: tree token budget exceeded")
	// ErrBudgetDeadlineExceeded reports expiration of the tree-wide wall-clock deadline.
	ErrBudgetDeadlineExceeded = errors.New("codemode: tree deadline exceeded")
)

// BudgetError is a structured limit error returned when RootCodeBudget refuses
// an atomic reservation.
type BudgetError struct {
	Resource string // "llm_queries" | "agent_runs" | "tokens" | "deadline"
	Limit    int64
	Used     int64
	Sentinel error
}

func (e *BudgetError) Error() string {
	if e == nil {
		return ""
	}
	if e.Resource == "deadline" {
		return e.Sentinel.Error()
	}
	return fmt.Sprintf("%s (resource=%s used=%d limit=%d)", e.Sentinel.Error(), e.Resource, e.Used, e.Limit)
}

func (e *BudgetError) Unwrap() []error {
	if e == nil {
		return nil
	}
	return []error{ErrBudgetExceeded, e.Sentinel}
}

// Provider, StatusCode, ErrorCode, Retryable, RetryAfter, and Raw satisfy
// llm.Error with Retryable()==false so llm.Retry and llm.RetryStream classify
// local budget exhaustion as permanent instead of retrying with backoff.
func (*BudgetError) Provider() string           { return "" }
func (*BudgetError) StatusCode() int            { return 0 }
func (*BudgetError) ErrorCode() string          { return "root_code_budget_exceeded" }
func (*BudgetError) Retryable() bool            { return false }
func (*BudgetError) RetryAfter() *time.Duration { return nil }
func (*BudgetError) Raw() any                   { return nil }

// BudgetConfig configures a tree-wide RootCodeBudget. Zero limit fields fall
// back to DefaultMaxTree* values.
type BudgetConfig struct {
	MaxLLMQueries int
	MaxAgentRuns  int
	MaxTokens     int64
	Deadline      time.Time
	Clock         clock.Clock
}

// BudgetSnapshot is a point-in-time JSON-serializable view of a RootCodeBudget
// exposed to JS via workspace.budget().
type BudgetSnapshot struct {
	LLMQueriesUsed      int    `json:"llm_queries_used"`
	LLMQueriesRemaining int    `json:"llm_queries_remaining"`
	MaxLLMQueries       int    `json:"max_llm_queries"`
	AgentRunsUsed       int    `json:"agent_runs_used"`
	AgentRunsRemaining  int    `json:"agent_runs_remaining"`
	MaxAgentRuns        int    `json:"max_agent_runs"`
	TokensUsed          int64  `json:"tokens_used"`
	TokensReserved      int64  `json:"tokens_reserved"`
	TokensRemaining     int64  `json:"tokens_remaining"`
	MaxTokens           int64  `json:"max_tokens"`
	DeadlineUnixMS      int64  `json:"deadline_unix_ms,omitempty"`
	RemainingMS         *int64 `json:"remaining_ms,omitempty"`
}

// RootCodeBudget atomically tracks and enforces tree-wide single-shot LLM
// queries, nested agent runs, aggregate outbound model tokens (including
// simultaneous in-flight reservations), and an optional wall-clock deadline
// across a root session and all its descendants.
type RootCodeBudget struct {
	maxLLMQueries int
	maxAgentRuns  int
	maxTokens     int64
	deadline      time.Time
	clk           clock.Clock

	mu             sync.Mutex
	llmQueriesUsed int
	agentRunsUsed  int
	tokensSpent    int64
	tokensReserved int64
}

// NewRootCodeBudget constructs a RootCodeBudget with defaults applied.
func NewRootCodeBudget(cfg BudgetConfig) *RootCodeBudget {
	maxQueries := cfg.MaxLLMQueries
	if maxQueries <= 0 {
		maxQueries = DefaultMaxTreeLLMQueries
	}
	maxAgents := cfg.MaxAgentRuns
	if maxAgents <= 0 {
		maxAgents = DefaultMaxTreeAgentRuns
	}
	maxTokens := cfg.MaxTokens
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTreeTokens
	}
	clk := cfg.Clock
	if clk == nil {
		clk = clock.Real()
	}
	return &RootCodeBudget{
		maxLLMQueries: maxQueries,
		maxAgentRuns:  maxAgents,
		maxTokens:     maxTokens,
		deadline:      cfg.Deadline,
		clk:           clk,
	}
}

func (b *RootCodeBudget) checkDeadlineLocked() error {
	if !b.deadline.IsZero() && !b.clk.Now().Before(b.deadline) {
		return &BudgetError{
			Resource: "deadline",
			Sentinel: ErrBudgetDeadlineExceeded,
		}
	}
	return nil
}

// ReserveTokensCapped atomically reserves promptEst + completion tokens against
// the tree budget. When clampCompletion is true, maxCompletion is reduced to
// the remaining budget after promptEst (requiring at least 1 completion token
// when maxCompletion > 0) so defaulted wire caps neither starve tight remaining
// budgets nor let providers exceed them. When countQuery is true, one LLM query
// slot is reserved alongside the tokens.
func (b *RootCodeBudget) ReserveTokensCapped(promptEst, maxCompletion int64, clampCompletion, countQuery bool) (int64, func(actualTokens int64), error) {
	maxCompletion = max(maxCompletion, 0)
	if b == nil {
		return maxCompletion, func(int64) {}, nil
	}
	promptEst = max(promptEst, 0)

	b.mu.Lock()
	if err := b.checkDeadlineLocked(); err != nil {
		b.mu.Unlock()
		return 0, nil, err
	}
	if countQuery && b.maxLLMQueries > 0 && b.llmQueriesUsed+1 > b.maxLLMQueries {
		used := int64(b.llmQueriesUsed)
		limit := int64(b.maxLLMQueries)
		b.mu.Unlock()
		return 0, nil, &BudgetError{
			Resource: "llm_queries",
			Limit:    limit,
			Used:     used,
			Sentinel: ErrBudgetLLMQueriesExceeded,
		}
	}
	admittedCompletion := maxCompletion
	if b.maxTokens > 0 {
		used := b.tokensSpent + b.tokensReserved
		avail := b.maxTokens - used
		if clampCompletion && maxCompletion > 0 {
			room := avail - promptEst
			if room < 1 {
				limit := b.maxTokens
				b.mu.Unlock()
				return 0, nil, &BudgetError{
					Resource: "tokens",
					Limit:    limit,
					Used:     used,
					Sentinel: ErrBudgetTokensExceeded,
				}
			}
			admittedCompletion = min(maxCompletion, room)
		}
		if used+promptEst+admittedCompletion > b.maxTokens {
			limit := b.maxTokens
			b.mu.Unlock()
			return 0, nil, &BudgetError{
				Resource: "tokens",
				Limit:    limit,
				Used:     used,
				Sentinel: ErrBudgetTokensExceeded,
			}
		}
	}
	estTokens := promptEst + admittedCompletion
	if countQuery {
		b.llmQueriesUsed++
	}
	b.tokensReserved += estTokens
	b.mu.Unlock()

	var once sync.Once
	return admittedCompletion, func(actualTokens int64) {
		once.Do(func() {
			actualTokens = max(actualTokens, 0)
			b.mu.Lock()
			b.tokensReserved = max(b.tokensReserved-estTokens, 0)
			b.tokensSpent += actualTokens
			b.mu.Unlock()
		})
	}, nil
}

// ReserveAgentRun atomically reserves one descendant agent run slot. The
// returned refund closure is idempotent and restores the slot if spawn fails
// before launch.
func (b *RootCodeBudget) ReserveAgentRun() (func(), error) {
	if b == nil {
		return func() {}, nil
	}

	b.mu.Lock()
	if err := b.checkDeadlineLocked(); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	if b.maxAgentRuns > 0 && b.agentRunsUsed+1 > b.maxAgentRuns {
		used := int64(b.agentRunsUsed)
		limit := int64(b.maxAgentRuns)
		b.mu.Unlock()
		return nil, &BudgetError{
			Resource: "agent_runs",
			Limit:    limit,
			Used:     used,
			Sentinel: ErrBudgetAgentRunsExceeded,
		}
	}
	b.agentRunsUsed++
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if b.agentRunsUsed > 0 {
				b.agentRunsUsed--
			}
			b.mu.Unlock()
		})
	}, nil
}

// ReserveRequestTokens atomically reserves one outbound request's estimated
// prompt tokens plus its completion allowance against the tree budget. A route
// whose wire adapter honors req.MaxTokens can be clamped to the remaining room:
// admittedCompletion is tightened when !explicitMaxTokens and req.MaxTokens
// carries that admitted cap to the wire. A route that drops the cap cannot be
// bounded by lowering req.MaxTokens, so its full output ceiling is reserved and
// the call is refused when even that does not fit. countQuery reserves one
// logical LLM query slot alongside the tokens.
func (b *RootCodeBudget) ReserveRequestTokens(req *llm.Request, policy RouteOutputPolicy, explicitMaxTokens, countQuery bool) (func(llm.Usage), error) {
	if b == nil {
		return func(llm.Usage) {}, nil
	}
	promptEst := EstimateLLMRequestTokens(*req)
	maxOutput := policy.MaxOutput
	if maxOutput <= 0 {
		maxOutput = defaultRequestMaxOutputTokens
	}
	if !policy.HonorsCap {
		_, reconcile, err := b.ReserveTokensCapped(promptEst, maxOutput, false, countQuery)
		if err != nil {
			return nil, err
		}
		return func(u llm.Usage) {
			reconcile(UsageBudgetTokens(u))
		}, nil
	}
	maxComp := maxOutput
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxComp = int64(*req.MaxTokens)
		if !explicitMaxTokens {
			maxComp = minPositiveInt64(maxComp, maxOutput)
		}
	}
	admittedComp, reconcile, err := b.ReserveTokensCapped(promptEst, maxComp, !explicitMaxTokens, countQuery)
	if err != nil {
		return nil, err
	}
	if !explicitMaxTokens && admittedComp > 0 &&
		(req.MaxTokens == nil || int64(*req.MaxTokens) > admittedComp) {
		clamped := int(admittedComp)
		req.MaxTokens = &clamped
	}
	return func(u llm.Usage) {
		reconcile(UsageBudgetTokens(u))
	}, nil
}

// RecordTokens adds actualTokens spent by an un-gated caller (such as the
// root session's own outer synthesis turn) to tokensSpent without failing when
// maxTokens is already reached. That spend still counts against subsequent
// child delegate, llm.query, and auxiliary reservations.
func (b *RootCodeBudget) RecordTokens(actualTokens int64) {
	if b == nil || actualTokens <= 0 {
		return
	}
	b.mu.Lock()
	b.tokensSpent += actualTokens
	b.mu.Unlock()
}

// Snapshot returns a consistent point-in-time view of effective budget usage
// and remaining limits.
func (b *RootCodeBudget) Snapshot() BudgetSnapshot {
	if b == nil {
		return BudgetSnapshot{}
	}
	b.mu.Lock()
	queriesUsed := b.llmQueriesUsed
	agentsUsed := b.agentRunsUsed
	tokensSpent := b.tokensSpent
	tokensReserved := b.tokensReserved
	b.mu.Unlock()

	snap := BudgetSnapshot{
		LLMQueriesUsed: queriesUsed,
		MaxLLMQueries:  b.maxLLMQueries,
		AgentRunsUsed:  agentsUsed,
		MaxAgentRuns:   b.maxAgentRuns,
		TokensUsed:     tokensSpent,
		TokensReserved: tokensReserved,
		MaxTokens:      b.maxTokens,
	}
	if b.maxLLMQueries > 0 {
		snap.LLMQueriesRemaining = max(b.maxLLMQueries-queriesUsed, 0)
	}
	if b.maxAgentRuns > 0 {
		snap.AgentRunsRemaining = max(b.maxAgentRuns-agentsUsed, 0)
	}
	if b.maxTokens > 0 {
		snap.TokensRemaining = max(b.maxTokens-tokensSpent-tokensReserved, 0)
	}
	if !b.deadline.IsZero() {
		snap.DeadlineUnixMS = b.deadline.UnixMilli()
		rem := max(b.deadline.Sub(b.clk.Now()).Milliseconds(), 0)
		snap.RemainingMS = &rem
	}
	return snap
}

type rootBudgetContextKey struct{}

// WithRootBudget attaches budget to ctx for propagation across outbound LLM
// request paths (singlecall, model rounds, web_fetch, and contextmgr
// summarization). Passing nil returns ctx unchanged.
func WithRootBudget(ctx context.Context, budget *RootCodeBudget) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if budget == nil {
		return ctx
	}
	return context.WithValue(ctx, rootBudgetContextKey{}, budget)
}

// RootBudgetFromContext returns the active RootCodeBudget carried on ctx, or
// nil when none is attached.
func RootBudgetFromContext(ctx context.Context) *RootCodeBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(rootBudgetContextKey{}).(*RootCodeBudget)
	return b
}

// RouteOutputPolicy states a route's effective output ceiling and whether its
// wire adapter honors req.MaxTokens. A route that drops the field can still
// produce up to MaxOutput, so budget admission must reserve that whole ceiling.
type RouteOutputPolicy struct {
	MaxOutput int64
	HonorsCap bool
}

// ResolveRouteOutputPolicy reads a route's catalog capabilities. sameAsFallback
// names the case where targetProvider/targetModel is the session route whose
// fallbackCap is already on hand; an unresolved or cap-less row then uses that
// known cap instead of the generic default.
func ResolveRouteOutputPolicy(client *llm.Client, targetProvider, targetModel string, sameAsFallback bool, fallbackCap int) RouteOutputPolicy {
	policy := RouteOutputPolicy{MaxOutput: defaultRequestMaxOutputTokens, HonorsCap: true}
	var res registry.Resolved
	resolved := false
	if client != nil && targetProvider != "" && targetModel != "" {
		if r, err := client.Resolve(targetProvider + "/" + targetModel); err == nil {
			res, resolved = r, true
		}
	}
	switch {
	case resolved && res.Caps.MaxOutputTokens != nil && *res.Caps.MaxOutputTokens > 0:
		policy.MaxOutput = int64(*res.Caps.MaxOutputTokens)
	case sameAsFallback && fallbackCap > 0:
		policy.MaxOutput = int64(fallbackCap)
	}
	if resolved {
		policy.HonorsCap = routeHonorsOutputCap(res)
	}
	return policy
}

// routeHonorsOutputCap applies each protocol adapter's own field rules: a route
// whose output-token field is explicitly disabled drops req.MaxTokens at the
// wire and therefore cannot be cap-clamped.
func routeHonorsOutputCap(res registry.Resolved) bool {
	disabled := func(field string) bool {
		enabled, set := res.Caps.Fields[field]
		return set && !enabled
	}
	switch res.Protocol {
	case registry.ProtocolOpenAIResponses:
		return !disabled("max_output_tokens")
	case registry.ProtocolOpenAIChat:
		if disabled(registry.FieldMaxTokens) {
			return false
		}
		if res.Caps.MaxTokensField != nil && *res.Caps.MaxTokensField != "" && disabled(*res.Caps.MaxTokensField) {
			return false
		}
		return true
	case registry.ProtocolAnthropic:
		return !disabled("max_tokens")
	case registry.ProtocolGoogle:
		return !disabled("generation_config.max_output_tokens")
	default:
		return true
	}
}

// CombineFallbackOutputPolicy folds the primary dispatch route and the route a
// cheap caller may fall back to onto one policy. Only a pair that both honor the
// cap can be clamped to the smaller ceiling; if either drops it, the combined
// worst case is the larger ceiling and cannot be clamped.
func CombineFallbackOutputPolicy(primary, fallback RouteOutputPolicy) RouteOutputPolicy {
	if primary.HonorsCap && fallback.HonorsCap {
		return RouteOutputPolicy{MaxOutput: minPositiveInt64(primary.MaxOutput, fallback.MaxOutput), HonorsCap: true}
	}
	return RouteOutputPolicy{MaxOutput: max(primary.MaxOutput, fallback.MaxOutput), HonorsCap: false}
}

func minPositiveInt64(a, b int64) int64 {
	switch {
	case a <= 0:
		return max(b, 0)
	case b <= 0:
		return a
	default:
		return min(a, b)
	}
}

// ChargeRootBudgetRequest atomically reserves one outbound request's prompt
// estimate plus completion allowance against any RootCodeBudget carried on
// ctx, clamping req.MaxTokens to the admitted completion room when the route
// honors it. Descendant summarization and auxiliary calls use it so they cannot
// overspend the remaining tree budget through an unconstrained output allowance.
func ChargeRootBudgetRequest(ctx context.Context, req *llm.Request, policy RouteOutputPolicy) (func(llm.Usage), error) {
	b := RootBudgetFromContext(ctx)
	if b == nil {
		return func(llm.Usage) {}, nil
	}
	return b.ReserveRequestTokens(req, policy, false, false)
}

// EstimateLLMRequestTokens estimates input tokens for an outbound llm.Request
// before dispatch so concurrent requests cannot race past MaxTokens.
func EstimateLLMRequestTokens(req llm.Request) int64 {
	return max(int64(llm.EstimateInputTokens(req).Tokens), 1)
}

// UsageTotalTokens extracts total wire tokens from llm.Usage consistently
// with evalCollector and TurnToolResults rollups.
func UsageTotalTokens(u llm.Usage) int64 {
	if u.TotalTokens > 0 {
		return int64(u.TotalTokens)
	}
	total := u.InputTokens + u.OutputTokens
	if total < 0 {
		return 0
	}
	return int64(total)
}

// UsageBudgetTokens computes effective cost-weighted tokens for RootCodeBudget
// enforcement from normalized llm.Usage: uncached InputTokens, CacheWriteTokens,
// CacheWrite1hTokens, and OutputTokens bill at 1.0x, while CacheReadTokens bill
// at 0.1x (ceiling when positive) so normal prompt-cached multi-child runs stay
// within budget while runaway cache-hitting loops remain bounded. When only
// TotalTokens is populated, falls back to TotalTokens.
func UsageBudgetTokens(u llm.Usage) int64 {
	var cacheRead, cacheWrite int64
	if u.CacheReadTokens != nil && *u.CacheReadTokens > 0 {
		cacheRead = int64(*u.CacheReadTokens)
	}
	if u.CacheWriteTokens != nil && *u.CacheWriteTokens > 0 {
		cacheWrite += int64(*u.CacheWriteTokens)
	}
	if u.CacheWrite1hTokens != nil && *u.CacheWrite1hTokens > 0 {
		cacheWrite += int64(*u.CacheWrite1hTokens)
	}
	if u.InputTokens == 0 && u.OutputTokens == 0 && cacheRead == 0 && cacheWrite == 0 {
		if u.TotalTokens > 0 {
			return int64(u.TotalTokens)
		}
		return 0
	}
	var billed int64
	if u.InputTokens > 0 {
		billed += int64(u.InputTokens)
	}
	if u.OutputTokens > 0 {
		billed += int64(u.OutputTokens)
	}
	billed += cacheWrite
	if cacheRead > 0 {
		billed += (cacheRead + 9) / 10
	}
	return billed
}
