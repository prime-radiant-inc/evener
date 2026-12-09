package codemode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"

	"primeradiant.com/evener/llm"
)

const defaultPromptCacheMaxEntries = 512

type promptCacheEntry struct {
	done chan struct{}
	res  BridgeLLMResult
}

// PromptCache deduplicates identical in-flight and completed single-shot
// llm.query requests within a session. Pending entries share one outbound call
// across concurrent callers; failed calls delete their entry so retries run
// fresh; hits return a deep-cloned Data value with zero billed Usage.
type PromptCache struct {
	maxEntries int
	mu         sync.Mutex
	entries    map[string]*promptCacheEntry
	order      []string
}

// NewPromptCache constructs a bounded PromptCache. Non-positive maxEntries
// falls back to defaultPromptCacheMaxEntries.
func NewPromptCache(maxEntries int) *PromptCache {
	if maxEntries <= 0 {
		maxEntries = defaultPromptCacheMaxEntries
	}
	return &PromptCache{
		maxEntries: maxEntries,
		entries:    make(map[string]*promptCacheEntry),
	}
}

// PromptCacheKey computes a canonical SHA-256 key over activeRoute and all
// output-affecting fields of req. encoding/json sorts map keys canonically.
func PromptCacheKey(activeRoute string, req BridgeLLMRequest) string {
	type keyPayload struct {
		ActiveRoute     string         `json:"active_route"`
		Model           string         `json:"model"`
		ReasoningEffort string         `json:"reasoning_effort"`
		System          string         `json:"system"`
		Prompt          string         `json:"prompt"`
		MaxTokens       int            `json:"max_tokens"`
		HasSchema       bool           `json:"has_schema"`
		Schema          map[string]any `json:"schema,omitempty"`
	}
	raw, _ := json.Marshal(keyPayload{
		ActiveRoute:     activeRoute,
		Model:           req.Model,
		ReasoningEffort: req.ReasoningEffort,
		System:          req.System,
		Prompt:          req.Prompt,
		MaxTokens:       req.MaxTokens,
		HasSchema:       req.Schema != nil,
		Schema:          req.Schema,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Do returns a cached or shared in-flight BridgeLLMResult for key, or executes
// fn as the leader when absent. On cache hits, hit is true, Usage is zeroed,
// DurationMS is 0, and Data is deep-cloned so callers cannot alias mutable maps.
func (c *PromptCache) Do(ctx context.Context, key string, fn func(context.Context) BridgeLLMResult) (BridgeLLMResult, bool) {
	if c == nil || key == "" {
		return fn(ctx), false
	}
	for {
		c.mu.Lock()
		existing, ok := c.entries[key]
		if ok {
			c.mu.Unlock()
			select {
			case <-existing.done:
			case <-ctx.Done():
				return BridgeLLMResult{Err: ctx.Err()}, false
			}
			if existing.res.Err != nil {
				// Leader failed and removed its entry; retry as a fresh leader.
				continue
			}
			return cloneCachedLLMResult(existing.res), true
		}

		entry := &promptCacheEntry{done: make(chan struct{})}
		c.entries[key] = entry
		c.mu.Unlock()

		return c.executeLeader(ctx, key, entry, fn), false
	}
}

func (c *PromptCache) executeLeader(ctx context.Context, key string, entry *promptCacheEntry, fn func(context.Context) BridgeLLMResult) BridgeLLMResult {
	settled := false
	defer func() {
		if settled {
			return
		}
		entry.res = BridgeLLMResult{Err: errors.New("codemode: prompt cache leader panicked")}
		c.mu.Lock()
		if c.entries[key] == entry {
			delete(c.entries, key)
		}
		close(entry.done)
		c.mu.Unlock()
	}()

	res := fn(ctx)
	entry.res = res

	c.mu.Lock()
	if res.Err != nil {
		if c.entries[key] == entry {
			delete(c.entries, key)
		}
	} else {
		c.order = append(c.order, key)
		c.evictLocked()
	}
	settled = true
	close(entry.done)
	c.mu.Unlock()

	if res.Err != nil {
		return res
	}
	out := res
	out.Data = cloneJSONValue(res.Data)
	return out
}

func (c *PromptCache) evictLocked() {
	for len(c.entries) > c.maxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if ent, ok := c.entries[oldest]; ok {
			select {
			case <-ent.done:
				delete(c.entries, oldest)
			default:
				// Never evict an in-flight entry; keep scanning.
			}
		}
	}
}

func cloneCachedLLMResult(res BridgeLLMResult) BridgeLLMResult {
	return BridgeLLMResult{
		Text:           res.Text,
		Data:           cloneJSONValue(res.Data),
		HasSchema:      res.HasSchema,
		RequestedRoute: res.RequestedRoute,
		ActualRoute:    res.ActualRoute,
		AttemptGroupID: res.AttemptGroupID,
		Usage:          llm.Usage{},
		DurationMS:     0,
	}
}

func cloneJSONValue(v any) any {
	if v == nil {
		return nil
	}
	switch v.(type) {
	case string, bool, float64, int, int64:
		return v
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v
	}
	return out
}
