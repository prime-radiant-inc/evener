// Package foldcache caches the result of incrementally folding an
// append-only journal file, so repeated reads of the same file cost O(bytes
// appended since the last read) instead of O(file size).
//
// This mirrors two proven patterns already in this codebase rather than
// inventing a third: jobstore.Store's fileCursor (agent/internal/jobstore/
// store.go) — trust a cached prefix only while the file's (size, mtime)
// still match what was last observed, and fall back to a full reread the
// moment they don't — and cmd/evener-hub's navigationRepresentationCache
// (cmd/evener-hub/navigation_cache.go) — a container/list LRU guarded by one
// mutex, with golang.org/x/sync/singleflight coalescing concurrent callers
// onto a single in-flight build. foldcache's Cache is the same shape as the
// latter, generalized to incremental extension instead of build-from-
// scratch, and using the former's staleness rule to decide when extension is
// safe.
//
// Unlike jobstore.Store's cursor, a foldcache.Cache does not own the file —
// it has no writer to cross-check against, so every Get restats the file
// rather than trusting an append it made itself. That is the right tradeoff
// here: the cache lives in a reader process (the hub, or an agent process
// reading a sibling session's journal) that never writes the journals it
// reads. Because of that, (size, mtime) alone is not quite enough: a
// same-size or coarse-mtime-coincidental rewrite by another process needs a
// cheap tail probe on top (see epochState) to stay detectable — a residual
// jobstore.Store's writer-owned cursor accepts because only a foreign
// process could ever trigger it there, but which is this cache's ordinary,
// designed-for threat model.
package foldcache

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// Extend brings value up to date with path's current contents. fromOffset is
// where to resume reading — 0 for a fresh fold, in which case prior is the
// zero value of T. Extend must return the new folded value and the byte
// offset it has now consumed through. That offset need not be the file's
// full current size: a genuine torn (unterminated) trailing line is never
// safe to treat as consumed, so an Extend that tolerates one should stop
// short of it and let the next call pick it up once it is complete.
//
// ctx is checked by Cache.Get before an Extend call begins, but Extend owns
// checking ctx during its own read (a large delta can still take a while to
// decode). The ctx an Extend call actually runs with is detached from any
// single caller's cancellation (context.WithoutCancel) — see Get's doc
// comment.
//
// restarted reports that the fold could not preserve the prior value's order:
// it rebuilt from byte zero rather than extending prior in place. The cache
// advances the path's generation for it, because a continuation minted over
// the old order cannot safely apply its position to the new one. An ordinary
// append leaves it false, even when the delta needed a full reread of the
// bytes for some other reason.
type Extend[T any] func(ctx context.Context, path string, fromOffset int64, prior T) (value T, toOffset int64, restarted bool, err error)

// Result is what Get returns.
type Result[T any] struct {
	Value  T
	Offset int64
	// Absent reports that there was no file at this path when Get looked,
	// which Epoch cannot say: a path that has never existed and a file
	// folded for the first time both report generation 0. Value is the
	// zero fold. Presence is decided by the same stat the fold reads
	// through, so a caller that asks this instead of stat'ing for itself
	// cannot see the file appear or vanish between the two looks.
	Absent bool
	// Epoch counts how many times this path's cached fold has been
	// DISCARDED and restarted from byte zero because the file was not a
	// pure append of what the cache had — shrunk, rewritten at the same
	// size, grown by a rewrite whose old prefix did not survive (regardless
	// of whether its mtime coincided with the replaced content's or moved
	// forward — mtime moving forward looks identical to an ordinary append
	// and proves nothing by itself; only the tail probe does), or deleted
	// and later recreated under the same path (jobstore.Store's fileCursor
	// documents the same-size/same-mtime residual for its own, writer-owned
	// cursor; this cache's tail probe additionally resolves the cases above
	// that mtime alone cannot). A resumable position derived from one
	// Result (e.g. a count of entries already rendered from Value) stays
	// safe to apply to a LATER Result for the same path for exactly as long
	// as Epoch is unchanged: an ordinary append never reorders or
	// invalidates anything already folded, so Epoch does not move for it,
	// only for a discard. This holds across eviction too: Epoch's
	// bookkeeping (epochState) is retained separately from the (possibly
	// large) folded value, so reclaiming memory for an idle path never
	// resets its epoch back to a value a later, unrelated rewrite could
	// coincidentally match.
	Epoch uint64
}

// Stats reports counters for tests and diagnostics.
type Stats struct {
	Entries     int
	Hits        int // confirmed unchanged since the last Get (via (size, mtime) and, when ambiguous, a tail-probe match): no Extend call at all
	Misses      int // this call became the owner of an Extend call (fresh path, growth, or a forced rescan)
	Coalesced   int // this call joined another in-flight owner's Extend call instead of starting its own
	Evictions   int
	FullRescans int // Extend was called with fromOffset 0 for a path this cache had already cached (excludes true first touches)
}

// tailProbeBytes is how many bytes ending at the cached offset are
// fingerprinted to detect a rewrite (size, mtime) alone cannot resolve: a
// same-size + same-mtime rewrite (the classic jobstore.Store fileCursor
// residual, invisible to a (size, mtime) check alone) and a
// larger-but-mtime-unresolvable rewrite (refresh's growth branch has no way
// to confirm safety from size and mtime alone in that case either). Raw
// bytes, not a hash: at this size a hash buys nothing — comparing
// 64 bytes via bytes.Equal costs about the same as comparing a fixed-size
// digest, with zero collision risk and no hash function to pick — so storing
// the bytes themselves is both simpler and strictly more precise. Cost per
// Get: exactly one extra open+seek+read of at most tailProbeBytes bytes,
// paid only when (size, mtime) alone cannot already resolve the comparison
// (an ordinary append that moves mtime forward, the common case, never pays
// it); a confirmed hit still pays it once (Get's own fast path), a
// concurrent pile of confirmed hits on the same path pays it once total
// (coalesced through the same singleflight flight as any other refresh).
//
// Accepted residual: the probe only samples the LAST tailProbeBytes bytes
// ending at the cached offset, not the whole file, so a same-size (or
// same-prefix-length) rewrite that changes only EARLIER bytes while
// reproducing the exact trailing tailProbeBytes byte-for-byte still reads
// as a match. This is deliberately not strengthened to a whole-file hash:
// for real journal content — an append-only sequence of JSON records —
// reproducing 64 bytes of a LATER record exactly while silently rewriting
// an EARLIER one requires the earlier edit to leave every downstream byte,
// including record boundaries, bit-for-bit identical, which is not a
// realistic corruption or rewrite shape for this cache's actual inputs. A
// general-purpose tamper-detection guarantee would need to hash the whole
// file every Get,
// defeating the incremental-cost point of this cache for a threat this
// package's real callers do not face.
const tailProbeBytes = 64

// epochState is a path's staleness bookkeeping: the (size, mtime) pair
// jobstore.Store's fileCursor rule compares against, the tail-probe bytes
// that resolve what that pair alone cannot, and the epoch counter both
// feed. It is held in its OWN map, separately from entries/order, so it
// survives LRU eviction of the (potentially large) folded value — eviction
// only reclaims memory for T's cost, never the O(1) signal a resumable
// continuation's staleness check depends on staying correct across it.
// Resetting epoch to 0 on eviction would be indistinguishable from "never
// seen," silently hiding a rewrite that raced the eviction.
//
// Unbounded in count — one entry per distinct path this process has ever
// Get'd, never actually pruned (removed from the map): drop on ErrNotExist
// (see drop) replaces a path's state with a tombstone rather than deleting
// it, so the count never shrinks either. This is a deliberate, accepted
// tradeoff, not an oversight: at tailProbeBytes+~40 bytes each, even tens
// of thousands of distinct paths cost single-digit megabytes, and actually
// removing an entry on anything — eviction OR deletion — would reopen
// exactly the bug this type exists to close (a forgotten path silently
// starting back at epoch 0, whether that forgetting came from an LRU evict
// or the file disappearing and later reappearing under the same path).
type epochState struct {
	size   int64
	mod    time.Time
	offset int64  // where tail ends; mirrors the entry's offset at the time this was captured
	tail   []byte // last min(tailProbeBytes, offset) bytes ending at offset
	epoch  uint64
	// absent marks this state as a tombstone: the path was gone when it was
	// recorded, and the fields above describe nothing. It is what makes a
	// deletion something that happened once rather than something that
	// happens again on every later look at the same missing path.
	absent bool
}

type entry[T any] struct {
	path       string
	generation string
	value      T
	offset     int64
	valid      bool
}

// Cache incrementally folds append-only files, keyed by path, bounded to a
// fixed number of entries evicted least-recently-used.
//
// What it checks, and what it tolerates. Every mutation of the journals it
// folds is an append or an in-place truncate on the writer's own handle:
// jobstore repairs a torn trailing line and rolls a failed append back
// (agent/internal/jobstore/store.go, recoverTrailingLineLocked and
// rollbackAppendLocked), and delegatestore does the same for a torn version
// header, an unterminated trailing batch, and a failed append
// (agent/internal/delegatestore/store.go, repair and rollbackLocked).
// Nothing renames a replacement over either path and nothing compacts them,
// so a rewrite always shrinks the file before it regrows. Per Get this
// cache compares the recorded length and mtime against the file, re-reads
// the trailing bytes it recorded, and — wherever it would otherwise return
// the cached fold without reading anything — takes the length from the same
// handle that probe read through, never from a stat that may predate a
// write. A same-size ambiguity is settled by a second stat, and growth
// reported by that stat is probed again.
//
// One shape still slips through: a change landing between two of those
// reads that leaves the file at the recorded length with the recorded
// trailing bytes intact — a truncate followed by an append back to the same
// length whose last tailProbeBytes match, inside the window between a
// handle's fstat and its ReadAt. No writer above produces that, and no
// further probing would close it, because every check is itself two reads
// and so opens a window of its own. Locking is not available either: the
// writers are separate processes holding nothing a reader could take. The
// cost is bounded and worth stating plainly — a fold whose generation does
// not move, so an outstanding continuation is accepted and its position
// applied to content that changed underneath it.
type Cache[T any] struct {
	mu         sync.Mutex
	entries    map[string]*list.Element
	order      *list.List // most-recently-used at the front
	maxEntries int

	// epochStates is intentionally NOT bounded alongside entries/order —
	// see epochState's doc comment.
	epochStates map[string]*epochState

	// flights maps a path to the file size its in-flight Extend's owner
	// observed when it started. A Get that joins the flight keeps that number:
	// if its own, later stat saw a longer file, the joined fold cannot have
	// read the bytes that stat named, and the waiter must not accept it.
	flights map[string]int64
	group   singleflight.Group

	// stat is os.Stat, indirected so a test can pin what happens to the
	// file between the looks this cache takes at it — orderings no fixture
	// can produce from the outside, because nothing else runs in those
	// windows. Read it through statFile, never directly: a zero-value
	// Cache is a usable, caching-disabled cache and leaves this nil.
	stat func(string) (os.FileInfo, error)

	hits, misses, coalesced, evictions, fullRescans int
}

// New returns a Cache bounded to maxEntries paths. maxEntries <= 0 disables
// caching (every Get reads from byte zero and nothing is retained) rather
// than panicking or growing unboundedly — a safe, inert default.
func New[T any](maxEntries int) *Cache[T] {
	return &Cache[T]{
		entries:     make(map[string]*list.Element),
		order:       list.New(),
		maxEntries:  maxEntries,
		epochStates: make(map[string]*epochState),
		flights:     make(map[string]int64),
		stat:        os.Stat,
	}
}

// Get returns the up-to-date folded value for path, calling extend to read
// only what changed since the last successful Get for this path (or the
// whole file, on first touch or a detected rewrite). Concurrent Get calls
// for the same path share one Extend call, coalesced via singleflight — but
// the shared call itself runs on a context detached from every individual
// caller (context.WithoutCancel): canceling any ONE caller — owner or
// waiter — must never poison the shared result for every OTHER, still-live
// caller. Each caller still races its own ctx against that shared result
// independently, and a tie is settled toward cancellation: once a caller is
// waiting on the shared flight, its own cancellation or expiry returns its
// ctx.Err() even when the result is ready at the same moment, rather than
// depending on which select case the runtime happens to pick.
//
// A waiter whose own stat saw a longer file than the flight it joined began
// with does not accept that flight's older snapshot: after the shared call
// returns, it re-runs once against a fold that started after its observation.
// Without that, a reader that had already seen a complete new record could be
// served a view from before its own stat.
func (c *Cache[T]) Get(ctx context.Context, path string, extend Extend[T]) (Result[T], error) {
	return c.get(ctx, path, extend, 1)
}

// GetPinned memoizes a complete fold of an already-open generation. The
// caller supplies its identity and revision, or an empty generation to skip
// caching. The probe and fold must use the same reader: path can be replaced
// and its physical bytes need not match the logical bytes the fold consumes.
func (c *Cache[T]) GetPinned(path, generation string, f io.ReaderAt, size int64, fold func() (T, int64, error)) (T, error) {
	if c.maxEntries <= 0 || generation == "" {
		value, _, err := fold()
		return value, err
	}
	tail := make([]byte, min(size, tailProbeBytes))
	if _, err := f.ReadAt(tail, size-int64(len(tail))); err != nil {
		if err == io.EOF {
			// A repair may have trimmed a torn line since the size check.
			value, _, err := fold()
			return value, err
		}
		var zero T
		return zero, err
	}
	generation = fmt.Sprintf("%s:%d:%s", generation, size, tail)
	result, err, _ := c.group.Do(path+"\x00"+generation, func() (any, error) {
		c.mu.Lock()
		if el := c.entries[path]; el != nil && el.Value.(*entry[T]).generation == generation {
			c.hits++
			c.order.MoveToFront(el)
			cached := *el.Value.(*entry[T])
			c.mu.Unlock()
			return cached, nil
		}
		c.misses++
		c.mu.Unlock()
		value, consumed, err := fold()
		e := entry[T]{path: path, generation: generation, value: value, offset: consumed}
		if err == nil && consumed == size {
			c.mu.Lock()
			c.publishLocked(path, e)
			c.mu.Unlock()
		}
		return e, err
	})
	return result.(entry[T]).value, err
}

// get is Get with the number of coalesced-snapshot retries left. One retry is
// enough to cover an observation the joined flight predates; the retry's own
// flight starts after that observation, so it cannot be stale the same way.
func (c *Cache[T]) get(ctx context.Context, path string, extend Extend[T], retries int) (Result[T], error) {
	if err := ctx.Err(); err != nil {
		var zero Result[T]
		return zero, err
	}
	if c.maxEntries <= 0 {
		return c.readUncached(ctx, path, extend)
	}

	info, statErr := c.statFile(path)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return Result[T]{Absent: true, Epoch: c.drop(path)}, nil
		}
		var zero Result[T]
		return zero, statErr
	}

	if result, ok, err := c.tryFastHit(path, info); err != nil {
		var zero Result[T]
		return zero, err
	} else if ok {
		return result, nil
	}

	c.mu.Lock()
	flightKey := path
	observed := info.Size()
	flightStartSize, inflight := c.flights[flightKey]
	if inflight {
		c.coalesced++
	} else {
		flightStartSize = observed
		c.flights[flightKey] = observed
		c.misses++
	}
	detached := context.WithoutCancel(ctx)
	resultCh := c.group.DoChan(flightKey, func() (any, error) {
		result, err := c.refresh(detached, path, info, extend)
		c.finishFlight(flightKey)
		if err != nil {
			return nil, err
		}
		return result, nil
	})
	c.mu.Unlock()

	select {
	case <-ctx.Done():
		var zero Result[T]
		return zero, ctx.Err()
	case res := <-resultCh:
		// Select picks at random when both cases are ready, so a caller
		// canceled while its flight finished could land here with its
		// result in hand. Settle that tie toward cancellation, as Get
		// promises a canceled caller its own ctx.Err().
		if err := ctx.Err(); err != nil {
			var zero Result[T]
			return zero, err
		}
		if res.Err != nil {
			var zero Result[T]
			return zero, res.Err
		}
		result := res.Val.(Result[T])
		if retries > 0 && flightStartSize < observed && result.Offset < observed {
			// The flight we joined started before our stat observed these
			// bytes, and its fold did not consume them. Read again now that
			// the old flight has finished.
			return c.get(ctx, path, extend, retries-1)
		}
		return result, nil
	}
}

// tryFastHit attempts the "nothing changed" shortcut without ever
// registering a singleflight flight: if the cached entry is still valid and
// both (size, mtime) AND a tail probe (see epochState) confirm nothing
// changed, it returns the cached value directly. Any inconclusive outcome —
// no cached entry, (size, mtime) differ, or the probe itself finds a
// mismatch — returns ok=false so Get falls through to the ordinary
// singleflight+refresh path, which is the single authoritative
// decision-maker for every other case (including one that reaches the same
// (size, mtime)-match-but-tail-probe-needed state a different way, e.g. no
// entry resident at all post-eviction — see refresh).
func (c *Cache[T]) tryFastHit(path string, info os.FileInfo) (Result[T], bool, error) {
	c.mu.Lock()
	element, hasElement := c.entries[path]
	st := c.epochStates[path]
	if !hasElement || st == nil {
		c.mu.Unlock()
		return Result[T]{}, false, nil
	}
	e := element.Value.(*entry[T])
	if !e.valid || st.size != info.Size() || !st.mod.Equal(info.ModTime()) {
		c.mu.Unlock()
		return Result[T]{}, false, nil
	}
	value, offset, epoch, tail := e.value, e.offset, st.epoch, st.tail
	size, mod := st.size, st.mod
	c.mu.Unlock()

	// info above is Get's own stat, taken before this probe opens the file;
	// it is worth checking first because it costs nothing, but it cannot be
	// what decides a hit — a rewrite landing between that stat and this
	// open would leave the length coming from the old file and the bytes
	// from the new one. Both come from the probe's handle instead.
	match, probed, err := probeTailFromHandle(path, offset, tail)
	if err != nil {
		return Result[T]{}, false, err
	}
	if !match || probed == nil || probed.Size() != size || !mod.Equal(probed.ModTime()) {
		return Result[T]{}, false, nil
	}

	c.mu.Lock()
	// Re-verify this is still the live entry for path: a concurrent
	// refresh could have replaced or evicted it while the tail-probe read
	// above ran without the lock held.
	if el2, ok2 := c.entries[path]; ok2 && el2 == element {
		c.order.MoveToFront(element)
		c.hits++
		c.mu.Unlock()
		return Result[T]{Value: value, Offset: offset, Epoch: epoch}, true, nil
	}
	c.mu.Unlock()
	return Result[T]{}, false, nil
}

// refresh does the actual (possibly incremental) read. It runs inside the
// singleflight-owned closure, so exactly one goroutine executes it per path
// at a time; mu is NOT held while it runs (Extend may take a while).
func (c *Cache[T]) refresh(ctx context.Context, path string, info os.FileInfo, extend Extend[T]) (Result[T], error) {
	c.mu.Lock()
	st := c.epochStates[path]
	epoch := uint64(0)
	if st != nil {
		epoch = st.epoch
	}
	var element *list.Element
	if el, ok := c.entries[path]; ok {
		element = el
	}
	c.mu.Unlock()

	var prior T
	fromOffset := int64(0)
	sameSizeAmbiguous := false
	sameSizeMtimeAgrees := false
	growthAmbiguous := false
	// A tombstone records that the path was gone; its size, mtime and tail
	// describe nothing, so none of the comparisons below can be asked of
	// it. An empty file appearing at a tombstoned path is the trap: its
	// length matches the tombstone's zero and only the mtime disagrees,
	// which reads as a same-size rewrite and would bump a generation the
	// deletion already moved. A tombstoned path folds from zero, keeping
	// the generation the deletion gave it.
	describesContent := st != nil && !st.absent
	if describesContent {
		switch {
		case info.Size() < st.size:
			// Shrunk: definitely not a pure append. Discard and bump epoch
			// so an outstanding continuation keyed to the old content is
			// detectably stale.
			epoch++
		case info.Size() == st.size:
			// Same length, whatever the mtime says. A rewrite that happens to
			// match the old size looks identical here to a stat taken while
			// something appended: os.Stat reads size and mtime separately, so
			// it can report the size from before a write with the mtime from
			// after it. mtime settles neither case (the classic
			// jobstore.Store fileCursor residual is the same shape) — the
			// tail probe and, when the tail survives but the mtime moved, a
			// second stat below do.
			sameSizeAmbiguous = true
			sameSizeMtimeAgrees = st.mod.Equal(info.ModTime())
		default: // info.Size() > st.size
			if st.mod.Equal(info.ModTime()) {
				// Grew, but mtime gives no signal either way: could be a
				// pure append (mtime just didn't move) or a
				// truncate-and-rewrite-larger that coincidentally landed
				// in the same mtime bucket. Needs the tail probe below —
				// unlike the same-size case, SOMETHING must still be read
				// (the file is genuinely larger), so this can never
				// short-circuit to a cached value the way sameSizeAmbiguous
				// can; the probe here only decides the epoch signal.
				growthAmbiguous = true
			} else {
				// Grew AND mtime moved forward — looks like an ordinary
				// append, but "mtime moved forward" is exactly what a
				// truncate-and-rewrite-larger with different content also
				// produces: nothing about (size, mtime) alone
				// distinguishes them, so this cannot be trusted without
				// verification, the same as the same-mtime sibling
				// above. Verify the tail probe against the cached
				// offset before trusting an incremental resume from it,
				// mirroring sameSizeAmbiguous's own probe-then-branch
				// shape below.
				match, tailErr := tailProbeMatches(path, st.offset, st.tail)
				if tailErr != nil {
					var zero Result[T]
					return zero, tailErr
				}
				if !match {
					// The old prefix did not survive: a rewrite, not an
					// append. Discard and bump epoch exactly like a
					// shrink or a same-size rewrite; fromOffset stays 0
					// so extend performs a full rescan of the new
					// content.
					epoch++
				} else if element != nil {
					if e := element.Value.(*entry[T]); e.valid && e.offset == st.offset {
						prior, fromOffset = e.value, e.offset
					}
				}
			}
		}
	}

	if sameSizeAmbiguous {
		// Probed through the handle, because the branch below can return
		// the cached value without reading anything: info is Get's stat,
		// taken before this probe opens the file, so a decision to read
		// nothing must rest on the length the probe's own handle reports
		// rather than on a length that may predate an append.
		match, probed, tailErr := probeTailFromHandle(path, st.offset, st.tail)
		if tailErr != nil {
			var zero Result[T]
			return zero, tailErr
		}
		probeAgreesWithState := probed != nil && probed.Size() == st.size && probed.ModTime().Equal(st.mod)
		switch {
		case !match:
			epoch++
		case sameSizeMtimeAgrees && probeAgreesWithState:
			if element != nil {
				if e := element.Value.(*entry[T]); e.valid && e.offset == st.offset {
					// Confirmed unchanged, and the cached value is still
					// resident: a true hit reached via refresh instead of
					// Get's own fast path (e.g. a concurrent evict/replace
					// raced tryFastHit's own probe). Nothing to extend.
					c.mu.Lock()
					c.hits++
					c.mu.Unlock()
					return Result[T]{Value: e.value, Offset: e.offset, Epoch: epoch}, nil
				}
			}
			// The prefix survived and the mtime agrees, so the content is
			// intact; only the cached value is gone (evicted or replaced).
			// Reread it from zero without moving the generation.
		default:
			// The prefix survived, but either the mtime moved or the
			// handle reported a file that is not the one the recorded
			// state describes. Both leave two candidates the first stat
			// cannot separate: a torn or racing append (the stat's size
			// predates the write) and a rewrite that landed on the same
			// length and kept the bytes the probe reads — a journal rewritten with
			// the same trailing record is exactly that, and accepting it
			// would let an outstanding continuation resume into content that
			// changed underneath its index. Stat again: the append that tore
			// the first stat has completed by now and reports the larger
			// size, while a rewrite still reports the same one.
			fresh, statErr := c.statFile(path)
			if statErr != nil {
				var zero Result[T]
				return zero, statErr
			}
			if fresh.Size() <= st.size {
				epoch++
				break
			}
			// Growth, so the first stat was torn rather than a rewrite —
			// as of that second stat. The window between the two is wide
			// enough for a rewrite AND an append to land in it, which
			// leaves the file longer than the recorded size while the
			// recorded prefix is gone, so ask the probe again before
			// keeping the generation on the strength of a length.
			regrown, tailErr := tailProbeMatches(path, st.offset, st.tail)
			if tailErr != nil {
				var zero Result[T]
				return zero, tailErr
			}
			if !regrown {
				epoch++
			}
		}
		// fromOffset stays 0 however this branch exits: whatever the
		// generation ends up being, the value has to be refolded from zero.
	} else if growthAmbiguous {
		match, tailErr := tailProbeMatches(path, st.offset, st.tail)
		if tailErr != nil {
			var zero Result[T]
			return zero, tailErr
		}
		if !match {
			epoch++
		}
		// fromOffset stays 0 regardless of match: unlike the same-size
		// case, the file is genuinely larger, so there is always new data
		// to read via extend — the probe only decides whether the OLD
		// prefix is trustworthy enough that epoch should stay put,
		// matching the existing, deliberate choice to always fall back to
		// a full reread here rather than resume incrementally off an
		// mtime-unresolvable growth.
	}

	// A tombstone is not a cached fold: reading a path that has just come
	// back is a first touch, not a rescan of something this cache held.
	wasCached := describesContent
	if wasCached && fromOffset == 0 {
		c.mu.Lock()
		c.fullRescans++
		c.mu.Unlock()
	}

	value, offset, restarted, err := extend(ctx, path, fromOffset, prior)
	if err != nil {
		return Result[T]{}, err
	}
	if restarted {
		// The fold rebuilt its order from zero. A resumable position counted
		// over the value it replaced is no longer safe to apply.
		epoch++
	}

	tail, tailErr := captureTailProbe(path, offset)
	if tailErr != nil {
		return Result[T]{}, tailErr
	}

	// The recorded state describes the content this fold consumed, which is
	// why neither number can simply be the stat's. The fold can read past
	// what the stat reported -- a torn stat gives the size from before an
	// append, and an append can also land after the stat and before the
	// read -- and recording that smaller number leaves offset ahead of
	// size, a state no honest file produces and one the next stat reads as
	// growth, resuming from an offset the file has already reached and
	// never seeing a rewrite underneath it.
	//
	// So the size is the larger of the two. Keeping the stat's own number
	// wherever it is the bigger one is what makes a file that grew AFTER
	// the fold still read as growth on the next look instead of as an
	// unchanged length.
	//
	// The mtime has to move with it. Whatever made the file longer than the
	// stat said also stamped it, so pairing the consumed size with the
	// stat's older mtime describes a file that never existed: the next
	// lookup sees the size it expects with an mtime it does not, reads that
	// as a same-size rewrite, and discards a fold nothing invalidated. Only
	// this branch re-stats, because only here is the stat's mtime known to
	// predate the content.
	recordedSize := info.Size()
	recordedMod := info.ModTime()
	if offset > recordedSize {
		recordedSize = offset
		fresh, statErr := c.statFile(path)
		if statErr != nil {
			return Result[T]{}, statErr
		}
		recordedMod = fresh.ModTime()
	}

	c.mu.Lock()
	c.epochStates[path] = &epochState{size: recordedSize, mod: recordedMod, offset: offset, tail: tail, epoch: epoch}
	c.publishLocked(path, entry[T]{path: path, value: value, offset: offset, valid: true})
	c.mu.Unlock()
	return Result[T]{Value: value, Offset: offset, Epoch: epoch}, nil
}

// tailProbeMatches reports whether the tailProbeBytes bytes ending at
// offset in the file at path still equal want (see epochState). A file
// shorter than expected is treated as a mismatch, not an error: something
// about the file changed underneath regardless of exactly how, and the
// caller's job either way is "force a full rescan." A match is not a
// whole-file guarantee — see tailProbeBytes' doc comment for the accepted,
// deliberately un-strengthened residual: a rewrite of only the bytes
// BEFORE this window, reproducing the trailing tailProbeBytes exactly,
// reads as a match.
func tailProbeMatches(path string, offset int64, want []byte) (bool, error) {
	if len(want) == 0 {
		// Nothing was ever read from this path before (offset 0) -- there
		// is no prior content to compare against, so there is nothing to
		// contradict.
		return true, nil
	}
	match, _, err := probeTailFromHandle(path, offset, want)
	return match, err
}

// probeTailFromHandle opens path once and answers from that single handle
// both questions a reader asks of the file: how long it is, and whether the
// bytes this cache recorded are still where it left them. Taking the length
// from the handle rather than from an earlier os.Stat is what keeps the two
// answers describing the same file — a stat taken before the open can
// describe a length the probed bytes never belonged to. A missing file is a
// mismatch, not an error, for the same reason tailProbeMatches gives.
func probeTailFromHandle(path string, offset int64, want []byte) (bool, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil, nil
		}
		return false, nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, nil, err
	}
	if len(want) == 0 {
		return true, info, nil
	}
	start := offset - int64(len(want))
	if start < 0 {
		return false, info, nil
	}
	got := make([]byte, len(want))
	if _, err := f.ReadAt(got, start); err != nil {
		return false, info, nil // shorter than expected: file changed underneath
	}
	return bytes.Equal(got, want), info, nil
}

// captureTailProbe reads the last min(tailProbeBytes, offset) bytes ending
// at offset, for storage in epochState — called right after a successful
// extend, while the file is known to be at least offset bytes long (extend
// just read through it).
func captureTailProbe(path string, offset int64) ([]byte, error) {
	if offset <= 0 {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()
	n := int64(tailProbeBytes)
	start := offset - n
	if start < 0 {
		start = 0
		n = offset
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// readUncached is New(0)'s degenerate path: always a full read, nothing
// retained. Kept simple and separate rather than threading a "disabled"
// flag through the cached path's locking and eviction logic. It never
// coalesces concurrent callers (each gets its own extend call, with its own
// ctx), so the leader-cancellation isolation Get documents for the cached
// path does not apply here — there is no shared flight for one caller's
// cancellation to poison in the first place.
func (c *Cache[T]) readUncached(ctx context.Context, path string, extend Extend[T]) (Result[T], error) {
	if _, err := c.statFile(path); err != nil {
		if os.IsNotExist(err) {
			return Result[T]{Absent: true}, nil
		}
		var zero Result[T]
		return zero, err
	}
	var zero T
	value, offset, _, err := extend(ctx, path, 0, zero)
	if err != nil {
		var zeroResult Result[T]
		return zeroResult, err
	}
	return Result[T]{Value: value, Offset: offset}, nil
}

// statFile is how this cache looks at a file. New fills stat in; a
// zero-value Cache does not, and that configuration is supported (see
// New's doc comment on maxEntries <= 0), so fall back rather than
// depending on a constructor nobody is required to call.
func (c *Cache[T]) statFile(path string) (os.FileInfo, error) {
	if c.stat != nil {
		return c.stat(path)
	}
	return os.Stat(path)
}

func (c *Cache[T]) publishLocked(path string, e entry[T]) {
	if element, ok := c.entries[path]; ok {
		*element.Value.(*entry[T]) = e
		c.order.MoveToFront(element)
		return
	}
	for c.order.Len() >= c.maxEntries {
		oldest := c.order.Back()
		if oldest == nil {
			break
		}
		old := oldest.Value.(*entry[T])
		delete(c.entries, old.path)
		c.order.Remove(oldest)
		c.evictions++
	}
	element := c.order.PushFront(&e)
	c.entries[path] = element
}

// drop removes path's entry and tombstones its epochState (if any) — used
// when the file no longer exists, so a later Get for a path that reappears
// starts completely clean content-wise (nothing resumable, nothing
// tail-probed against pre-deletion bytes) rather than comparing against
// bytes that may no longer be the same file at all. The epoch itself
// survives the tombstone and is bumped, rather than being deleted outright:
// deleting epochState entirely would let a path that reappears start back
// at epoch 0 — indistinguishable from "never seen" — silently accepting a
// continuation minted before the deletion against the unrelated new
// content that replaced it. A path with no epochState yet
// was never cached in the first place, so there is no epoch to preserve —
// drop leaves epochStates untouched for it rather than fabricating one.
// Unlike the *Locked methods above, drop manages its own locking: its only
// caller (Get, on ErrNotExist) does not hold mu.
// drop records that path is gone and returns the generation that absence is
// judged by, which the caller reports so a page minted over a missing file
// and the request that resumes it compare the same number.
//
// Losing a fold advances the generation exactly once. Every later look at
// the same missing path is the same absence and returns the same number:
// advancing again would describe a change nobody made, and since a client
// must re-read to page, each request would refuse the continuation the
// previous one just minted and the rest of the tree would be unreachable.
func (c *Cache[T]) drop(path string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if element, ok := c.entries[path]; ok {
		delete(c.entries, path)
		c.order.Remove(element)
	}
	st, ok := c.epochStates[path]
	if !ok {
		// Never folded: absence is the first thing known about this path,
		// and generation 0 is what a first fold would report too. No state
		// is recorded, so a path that never existed costs nothing.
		return 0
	}
	if st.absent {
		return st.epoch
	}
	next := st.epoch + 1
	c.epochStates[path] = &epochState{epoch: next, absent: true}
	return next
}

func (c *Cache[T]) finishFlight(flightKey string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Forget before releasing the lock, same reasoning as
	// navigationRepresentationCache.finishFlight: this closes the gap
	// between the owner returning and singleflight dropping its call so a
	// subsequent Get cannot join a call that already finished.
	c.group.Forget(flightKey)
	delete(c.flights, flightKey)
}

// Stats returns a snapshot of this cache's counters.
func (c *Cache[T]) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Stats{
		Entries:     c.order.Len(),
		Hits:        c.hits,
		Misses:      c.misses,
		Coalesced:   c.coalesced,
		Evictions:   c.evictions,
		FullRescans: c.fullRescans,
	}
}
