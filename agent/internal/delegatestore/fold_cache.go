package delegatestore

import (
	"context"
	"fmt"
	"maps"

	"primeradiant.com/evener/agent/internal/foldcache"
)

// Scan reads a delegate journal's events from fromOffset, bounded by limits.
// Production passes ScanEventsFrom; a fold takes it as a parameter so its
// caller can observe which bytes a read consumed.
type Scan func(ctx context.Context, path string, fromOffset int64, limits ScanLimits) ([]Event, int64, ReadDiagnostics, error)

// FoldSnapshot is one delegate journal's folded state with the facts the fold
// cache observed alongside it.
type FoldSnapshot struct {
	// State is the folded delegate state. It may be shared with the cache and
	// other readers, so callers treat it as read-only.
	State State
	// Epoch is the cache's generation counter for the journal at the moment of
	// this read. It advances when a journal that was not a pure append of what
	// the cache held is folded from byte zero, so a continuation minted over
	// the old order can be refused.
	Epoch uint64
	// Absent reports that no file was at the journal path when Load looked,
	// which Epoch cannot say: a path that has never existed and a file folded
	// for the first time both report generation 0.
	Absent bool
	// TornTail reports that an unterminated trailing batch was ignored.
	TornTail bool
}

// FoldCache holds one durable fold per distinct journal its owner reads, so a
// repeated read of a growing journal costs the bytes appended since the last
// one rather than the whole file. The owner keeps one cache for as long as it
// reads journals, and chooses how many journals stay resident.
type FoldCache struct {
	cache *foldcache.Cache[historicalFold]
}

// NewFoldCache returns a cache that retains up to entries journals, evicting
// the least recently read.
func NewFoldCache(entries int) *FoldCache {
	return &FoldCache{cache: foldcache.New[historicalFold](entries)}
}

// Load returns path's complete folded history, replaying only what was
// appended since the last call for this path through this cache. Absent
// reports that no file was at path, decided by the same stat the fold read
// through.
func (c *FoldCache) Load(ctx context.Context, path string, scan Scan) (FoldSnapshot, error) {
	result, err := c.cache.Get(ctx, path, func(ctx context.Context, path string, fromOffset int64, prior historicalFold) (historicalFold, int64, bool, error) {
		return extendFold(ctx, path, fromOffset, prior, scan)
	})
	if err != nil {
		return FoldSnapshot{}, err
	}
	return FoldSnapshot{
		State:    result.Value.state,
		Epoch:    result.Epoch,
		Absent:   result.Absent,
		TornTail: result.Value.tornTail,
	}, nil
}

// historicalFold is FoldCache's payload: the folded State itself (not raw
// events), extended incrementally via Apply for each new event, so a request
// folds only the events appended since the cached state instead of re-folding
// a growing root's full event history from scratch.
// eventCount tracks how many events have been applied so far, so a delta can
// still be checked for sequence continuity (event.Seq must equal
// eventCount+1 as each is applied) the same way Fold checks a from-scratch
// scan, even though Fold itself cannot be called on a non-1-based delta (see
// ScanEventsFrom's doc comment).
type historicalFold struct {
	state      State
	eventCount int
	tornTail   bool
}

// extendFold is a FoldCache's foldcache.Extend. maps.Clone(prior.state) before
// Apply is load-bearing, not defensive boilerplate: Apply mutates the map it
// is given in place (fold.go), and foldcache.Cache may still be holding
// prior.state as another caller's already-returned FoldSnapshot.State —
// mutating it in place would race that caller. Apply clones each *Aggregate
// an event touches before writing to it and leaves the rest shared, so a
// SHALLOW maps.Clone here (copying the map's pointers, not each Aggregate)
// is sufficient: the clone becomes Apply's write target, the original
// prior.state and its aggregates are never touched.
func extendFold(ctx context.Context, path string, fromOffset int64, prior historicalFold, scan Scan) (historicalFold, int64, bool, error) {
	delta, toOffset, readDiagnostics, err := scan(ctx, path, fromOffset, ScanLimits{})
	if err != nil {
		return historicalFold{}, 0, false, err
	}
	state := maps.Clone(prior.state)
	if state == nil {
		state = make(State)
	}
	count := prior.eventCount
	for _, event := range delta {
		count++
		if event.Seq != uint64(count) {
			return historicalFold{}, 0, false, fmt.Errorf("delegatestore: delegate event sequence %d, want %d", event.Seq, count)
		}
		if err := Apply(state, event); err != nil {
			return historicalFold{}, 0, false, fmt.Errorf("delegate event %d: %w", event.Seq, err)
		}
	}
	return historicalFold{state: state, eventCount: count, tornTail: readDiagnostics.TornTail}, toOffset, false, nil
}
