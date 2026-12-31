package apptranscript

import (
	"fmt"
	"os"
	"sync"

	"primeradiant.com/evener/appwire"
)

const defaultTurnCacheSize = 32

// TurnCache memoizes full-transcript derived scan results (usage totals,
// failed tool-call counts, and combined derived totals) by path, authoritative
// file metadata, and divergence ordinal.
//
// Full item turn projections are not cached here; callers that need a full
// projection call ItemTurnProjectionFromFile directly.
type TurnCache struct {
	mu      sync.Mutex
	entries map[string]turnCacheEntry
	order   []string // least-recently-used first, for bounded eviction
	max     int
}

type turnCacheEntry struct {
	// usageTotal memoizes UsageTotalFromFile's full-transcript token sum for
	// one file identity and divergence ordinal.
	usageTotal *scanMemo[*appwire.EvenerUsage]
	// failedToolCalls memoizes FailedToolCallsFromFile's full-transcript
	// failure count, on the same terms as usageTotal above.
	failedToolCalls *scanMemo[int]
	// derivedTotals memoizes DerivedTotalsFromFile's combined single-pass scan
	// (usage sum and failure count together), on the same terms as usageTotal
	// and failedToolCalls above.
	derivedTotals *scanMemo[derivedTotals]
}

// NewTurnCache returns a TurnCache bounded to a default number of transcripts.
func NewTurnCache() *TurnCache {
	return &TurnCache{entries: map[string]turnCacheEntry{}, max: defaultTurnCacheSize}
}

// scanMemoKey is the file identity a memoized full-transcript scan (the usage
// total, the failed-tool-call count, or the combined derived totals) is valid
// for. It mirrors the parse-validity gate (object identity, size, mtime,
// platform change time) and adds the divergence ordinal, since two ordinals
// over one file are two different answers. mtime is held as nanos so the key
// stays comparable with == (a time.Time compares its monotonic/location fields
// too, which would spuriously miss).
type scanMemoKey struct {
	size           int64
	modUnixNano    int64
	fileIdentity   string
	changeIdentity string
	fromOrdinal    int
}

// scanMemo is one memoized full-transcript scan value, valid while the file
// identity and divergence ordinal it was computed for still hold. One generic
// type serves all three scans (usage total, failure count, combined derived
// totals), so their validity gate is a single implementation rather than three
// copies that can drift apart.
type scanMemo[T any] struct {
	key   scanMemoKey
	value T
}

// scanMemoIdentity builds the scanMemoKey for one stat result and divergence
// ordinal. All three full-transcript scan memos key on exactly this, so the
// combined memo can never outlive the two it consolidates.
func scanMemoIdentity(info os.FileInfo, fromEntryOrdinal int) scanMemoKey {
	return scanMemoKey{
		size:           info.Size(),
		modUnixNano:    info.ModTime().UnixNano(),
		fileIdentity:   FileIdentity(info),
		changeIdentity: FileChangeIdentity(info),
		fromOrdinal:    fromEntryOrdinal,
	}
}

// memoizeScan is the one implementation behind every memoized full-transcript
// scan: stat the file, key the memo on its identity plus the divergence
// ordinal, serve a matching memo, and otherwise run scan once outside the lock
// and store the result under that key. The callers differ only in which entry
// field holds their memo, how their value is copied for the caller, and the
// scan itself — those are the parameters; the file-identity gate lives here
// once rather than three times over.
//
// clone, when non-nil, hands each caller its own copy so mutating a returned
// value cannot corrupt the memo others share; pass nil when the value is
// trivially copied already (an int).
//
// scan runs outside c.mu so a slow read does not block other sessions, and the
// result is stored into whatever entry c.entries[path] holds by then.
func memoizeScan[T any](
	c *TurnCache,
	path string,
	fromEntryOrdinal int,
	memoOf func(*turnCacheEntry) *scanMemo[T],
	setMemo func(*turnCacheEntry, *scanMemo[T]),
	clone func(T) T,
	scan func() (T, error),
) (T, error) {
	var zero T
	info, err := os.Stat(path)
	if err != nil {
		return zero, fmt.Errorf("stat transcript: %w", err)
	}
	identity := scanMemoIdentity(info, fromEntryOrdinal)
	cloneValue := func(value T) T {
		if clone == nil {
			return value
		}
		return clone(value)
	}

	c.mu.Lock()
	if entry, ok := c.entries[path]; ok {
		if memo := memoOf(&entry); memo != nil && memo.key == identity {
			value := memo.value
			c.touch(path)
			c.mu.Unlock()
			return cloneValue(value), nil
		}
	}
	c.mu.Unlock()

	value, err := scan()
	if err != nil {
		return zero, err
	}

	c.mu.Lock()
	entry := c.entries[path]
	setMemo(&entry, &scanMemo[T]{key: identity, value: value})
	c.entries[path] = entry
	c.touch(path)
	c.evictLocked()
	c.mu.Unlock()
	return cloneValue(value), nil
}

func (c *TurnCache) touch(path string) {
	for i, p := range c.order {
		if p == path {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	c.order = append(c.order, path)
}

func (c *TurnCache) evictLocked() {
	for len(c.order) > c.max {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}
