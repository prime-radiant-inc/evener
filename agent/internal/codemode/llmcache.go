package codemode

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"

	"primeradiant.com/evener/llm"
)

const defaultPromptCacheMaxEntries = 512

type promptCacheEntry struct {
	done              chan struct{}
	res               BridgeLLMResult
	leaderCtxCanceled bool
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
	onJoinWait func() // test seam: notified when a caller joins an existing entry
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
// output-affecting fields of req, streaming length-prefixed strings directly
// into the hash to avoid allocating a marshaled copy of large prompts.
func PromptCacheKey(activeRoute string, req BridgeLLMRequest) string {
	h := sha256.New()
	var lenBuf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = io.WriteString(h, s)
	}
	writeStr(activeRoute)
	writeStr(req.Model)
	writeStr(req.ReasoningEffort)
	writeStr(req.System)
	writeStr(req.Prompt)
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(req.MaxTokens))
	_, _ = h.Write(lenBuf[:])
	if req.Schema != nil {
		_, _ = h.Write([]byte{1})
		// Schema repair changes the outbound request: a false policy forbids
		// the one-shot repair resample that an omitted or true policy allows.
		repair := byte(1)
		if req.Repair != nil && !*req.Repair {
			repair = 0
		}
		_, _ = h.Write([]byte{repair})
		rawSchema, _ := json.Marshal(req.Schema)
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(rawSchema)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write(rawSchema)
	} else {
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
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
			onJoin := c.onJoinWait
			c.mu.Unlock()
			if onJoin != nil {
				onJoin()
			}
			select {
			case <-existing.done:
			case <-ctx.Done():
				return BridgeLLMResult{Err: ctx.Err()}, false
			}
			if existing.res.Err != nil {
				// Retry fresh only when the leader aborted because its own
				// caller canceled while this waiter's context is still live.
				// Provider errors (such as rate limits) propagate directly to
				// all waiting callers with zero usage to prevent stampedes.
				if existing.leaderCtxCanceled && ctx.Err() == nil {
					continue
				}
				return cloneFailedLLMResult(existing.res), true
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
	entry.leaderCtxCanceled = ctx.Err() != nil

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
		c.order[0] = ""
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
	if cap(c.order) > 4*c.maxEntries && len(c.order) <= c.maxEntries {
		c.order = append([]string(nil), c.order...)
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

func cloneFailedLLMResult(res BridgeLLMResult) BridgeLLMResult {
	return BridgeLLMResult{
		Text:           res.Text,
		HasSchema:      res.HasSchema,
		RequestedRoute: res.RequestedRoute,
		ActualRoute:    res.ActualRoute,
		AttemptGroupID: res.AttemptGroupID,
		Usage:          llm.Usage{},
		DurationMS:     0,
		Err:            res.Err,
	}
}

func cloneJSONValue(v any) any {
	switch x := v.(type) {
	case nil, string, bool, float64, int, int64, json.Number:
		return v
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneJSONValue(val)
		}
		return out
	default:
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
}
