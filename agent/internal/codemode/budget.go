package codemode

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"primeradiant.com/evener/llm"
)

const (
	// DefaultMaxTreeLLMQueries caps single-shot llm.query calls across a root
	// session tree.
	DefaultMaxTreeLLMQueries = 256

	// DefaultMaxTreeAgentRuns caps nested agent runs across a root session tree.
	DefaultMaxTreeAgentRuns = 128
)

var (
	// ErrBudgetExceeded is the base sentinel for all RootCodeBudget limit failures.
	ErrBudgetExceeded = errors.New("codemode: root code budget exceeded")
	// ErrBudgetLLMQueriesExceeded reports exhaustion of the tree-wide LLM query cap.
	ErrBudgetLLMQueriesExceeded = errors.New("codemode: tree llm query budget exceeded")
	// ErrBudgetAgentRunsExceeded reports exhaustion of the tree-wide agent run cap.
	ErrBudgetAgentRunsExceeded = errors.New("codemode: tree agent run budget exceeded")
)

// BudgetError is a structured limit error returned when RootCodeBudget refuses
// admission.
type BudgetError struct {
	Resource string // "llm_queries" | "agent_runs"
	Limit    int64
	Used     int64
	Sentinel error
}

func (e *BudgetError) Error() string {
	if e == nil {
		return ""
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
}

// BudgetSnapshot is a point-in-time JSON-serializable view of a RootCodeBudget
// exposed to JS via workspace.budget().
type BudgetSnapshot struct {
	LLMQueriesUsed      int `json:"llm_queries_used"`
	LLMQueriesRemaining int `json:"llm_queries_remaining"`
	MaxLLMQueries       int `json:"max_llm_queries"`
	AgentRunsUsed       int `json:"agent_runs_used"`
	AgentRunsRemaining  int `json:"agent_runs_remaining"`
	MaxAgentRuns        int `json:"max_agent_runs"`
}

// RootCodeBudget atomically tracks and enforces tree-wide single-shot LLM
// queries and nested agent runs across a root session and all its descendants.
type RootCodeBudget struct {
	maxLLMQueries int
	maxAgentRuns  int

	mu             sync.Mutex
	llmQueriesUsed int
	agentRunsUsed  int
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
	return &RootCodeBudget{
		maxLLMQueries: maxQueries,
		maxAgentRuns:  maxAgents,
	}
}

// ResetTurn zeroes the per-turn query and agent-run counters so a new root user
// turn starts from a fresh budget. Configured limits survive: they are
// tree-scoped, not turn-scoped. Safe on a nil receiver.
func (b *RootCodeBudget) ResetTurn() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.llmQueriesUsed = 0
	b.agentRunsUsed = 0
	b.mu.Unlock()
}

// AdmitLLMQuery admits one logical llm.query against the tree budget and marks
// it used. A schema-repair follow-up shares the admitted query's slot and does
// not consume another one.
func (b *RootCodeBudget) AdmitLLMQuery() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.maxLLMQueries > 0 && b.llmQueriesUsed+1 > b.maxLLMQueries {
		return &BudgetError{
			Resource: "llm_queries",
			Limit:    int64(b.maxLLMQueries),
			Used:     int64(b.llmQueriesUsed),
			Sentinel: ErrBudgetLLMQueriesExceeded,
		}
	}
	b.llmQueriesUsed++
	return nil
}

// ReserveAgentRun atomically reserves one descendant agent run slot. The
// returned refund closure is idempotent and restores the slot if spawn fails
// before launch.
func (b *RootCodeBudget) ReserveAgentRun() (func(), error) {
	if b == nil {
		return func() {}, nil
	}

	b.mu.Lock()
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

// Snapshot returns a consistent point-in-time view of effective budget usage
// and remaining limits.
func (b *RootCodeBudget) Snapshot() BudgetSnapshot {
	if b == nil {
		return BudgetSnapshot{}
	}
	b.mu.Lock()
	queriesUsed := b.llmQueriesUsed
	agentsUsed := b.agentRunsUsed
	b.mu.Unlock()

	snap := BudgetSnapshot{
		LLMQueriesUsed: queriesUsed,
		MaxLLMQueries:  b.maxLLMQueries,
		AgentRunsUsed:  agentsUsed,
		MaxAgentRuns:   b.maxAgentRuns,
	}
	if b.maxLLMQueries > 0 {
		snap.LLMQueriesRemaining = max(b.maxLLMQueries-queriesUsed, 0)
	}
	if b.maxAgentRuns > 0 {
		snap.AgentRunsRemaining = max(b.maxAgentRuns-agentsUsed, 0)
	}
	return snap
}

type rootBudgetContextKey struct{}

// WithRootBudget attaches budget to ctx for propagation to nested tool and
// delegate paths. Passing nil returns ctx unchanged.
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
