package jobview

import (
	"context"
	"slices"
	"sync"

	"primeradiant.com/evener/agent/internal/foldcache"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// Scan reads a job journal's events from fromOffset, bounded by limits.
// Production passes jobstore.ScanEventsFrom; a fold takes it as a parameter so
// its caller can observe which bytes a read consumed.
type Scan func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error)

// Cache holds one durable fold per distinct journal its owner reads, so a
// repeated read of a growing journal costs the bytes appended since the last
// one rather than the whole file. The owner keeps one cache for as long as it
// reads journals, and chooses how many journals stay resident.
type Cache struct {
	cache *foldcache.Cache[durableFold]
}

// NewCache returns a cache that retains up to entries journals, evicting the
// least recently read.
func NewCache(entries int) *Cache {
	return &Cache{cache: foldcache.New[durableFold](entries)}
}

// Load returns jobsPath's complete, folded history, replaying only what was
// appended since the last call for this path through this cache. The returned
// epoch is the cache's generation counter for jobsPath at the moment of this
// read: it advances when a journal that was not a pure append of what the
// cache held is folded from byte zero, so a continuation minted over the old
// order can be refused. Absent reports that no file was at jobsPath, decided by
// the same stat the fold read through.
func (c *Cache) Load(ctx context.Context, jobsPath string, scan Scan) (*List, uint64, bool, error) {
	result, err := c.cache.Get(ctx, jobsPath, func(ctx context.Context, path string, fromOffset int64, prior durableFold) (durableFold, int64, bool, error) {
		return extendFold(ctx, path, fromOffset, prior, scan)
	})
	if err != nil {
		return nil, 0, false, err
	}
	return result.Value.jobs, result.Epoch, result.Absent, nil
}

// durableFold is jobstore's fold-cache payload: the journal folded
// into the ordered list a page projects. Each appended delta extends it in
// O(delta) instead of refolding the whole history, and a page reads the list
// without copying it, so serving one costs the page, not the history behind
// it.
type durableFold struct {
	jobs *List
	// positions indexes jobs by job ID for the next extension. Readers never
	// see it; see jobIndex for why an extension can trust it.
	positions *jobIndex
	// lastSeq is the highest seq folded. jobstore.FoldOrdered applies events
	// in seq order, so a delta extends the fold only when none of its events
	// is older than lastSeq.
	lastSeq int64
	// orderCount and orderHash fingerprint the ordered job IDs this fold
	// carries. They let a zero-offset refold compare its order with the last
	// fold for the same path, which the value alone cannot do when foldcache
	// hands the refold a zero prior.
	orderCount int
	orderHash  uint64
	// pagingSum accumulates what each row contributes to the order a
	// continuation counts — see pagingContribution. It is a sum rather
	// than a sequential hash so an extension can subtract a row it replaces and
	// add the replacement in O(1), which is what keeps a warm extension linear
	// in the delta. orderCount and orderHash cover the order of the job IDs;
	// this covers the class and owner of those same IDs, which is the other half
	// of "would a continuation's index name the same job".
	pagingSum uint64
}

// jobIndex maps each job ID in list to its index. Extending a
// fold updates the map in place for the extended list, so it describes only
// the list it names: extending a fold whose list is not that one rebuilds
// the map from the fold's own list first. Extensions sharing one map must
// not run at once; foldcache.Cache runs at most one Extend per path at a
// time, and each path's folds have their own map.
type jobIndex struct {
	of   map[string]int
	list *List
}

// orderState fingerprints the ordered job IDs of the last fold for one
// journal path. It lives outside the fold value because foldcache may rebuild
// a path from zero with a zero prior — after eviction, or on a growth whose
// mtime cannot resolve an append — and the fold then has no previous order to
// compare against. It is O(1) per path and, like foldcache's epochState,
// survives eviction.
type orderState struct {
	count int
	hash  uint64
}

// Unbounded in count, like foldcache's epochState: one small entry per journal
// path this process has folded, retained so an eviction cannot hide a reorder.
var orderStates sync.Map // journal path -> orderState

const fnvPrime = 1099511628211

// orderHash folds one ordered job ID into an FNV-1a fingerprint. The
// separator keeps ["ab","c"] distinct from ["a","bc"]. The fingerprint is a
// change detector, not an identity: a 64-bit collision could miss a reorder,
// the same order of residual the cache's own tail probe accepts.
func foldOrderHash(h uint64, jobID string) uint64 {
	for i := 0; i < len(jobID); i++ {
		h ^= uint64(jobID[i])
		h *= fnvPrime
	}
	h ^= 0xff
	h *= fnvPrime
	return h
}

// pagingContribution fingerprints what one record contributes to the
// order a continuation counts: its job ID, its projection class, and its owner.
//
// The class and owner belong here because a session's resume index is an
// ordinal among the SHELL rows it OWNS, not among all rows. A rewrite that keeps
// every job ID in place, in the same order, while turning an earlier row from a
// shell job into an unsupported one — or handing it to a different owner — moves
// every index after it. A fingerprint of the job IDs alone reads that as no
// change, leaves the epoch alone, and lets a continuation resume at an index
// that now names a different job, skipping one it never rendered.
func pagingContribution(rec *jobstore.JobRecord) uint64 {
	h := foldOrderHash(0, rec.JobID)
	h ^= uint64(classify(rec)) + 1
	h *= fnvPrime
	for i := 0; i < len(rec.OwnerSessionID); i++ {
		h ^= uint64(rec.OwnerSessionID[i])
		h *= fnvPrime
	}
	h ^= 0xff
	h *= fnvPrime
	return h
}

func storeOrder(path string, fold durableFold) {
	orderStates.Store(path, orderState{count: fold.orderCount, hash: fold.orderHash})
}

// stripUnusedForActivityView drops fields that job activity projections and
// list filtering never read so cached folds do not retain causal lineages or
// structured result payloads.
func stripUnusedForActivityView(rec *jobstore.JobRecord) {
	rec.Provenance = nil
	rec.NotificationProvenance = nil
	rec.StructuredResult = nil
	rec.StructuredResultValid = nil
	rec.StructuredResultReason = ""
}

// zeroOffsetReordered records next's order and reports whether a
// zero-offset refold moved job IDs the previous fold carried. A new fold whose
// first prev.count IDs hash to prev.hash is a pure append (or an in-place
// update), so an outstanding continuation is still valid; anything else moved
// existing positions and must advance the generation.
func zeroOffsetReordered(path string, next durableFold) (restarted bool) {
	previous, ok := orderStates.Load(path)
	storeOrder(path, next)
	if !ok {
		return false
	}
	prev := previous.(orderState)
	if prev.count == 0 {
		return false
	}
	if next.orderCount < prev.count {
		return true
	}
	hash := uint64(0)
	seen := 0
	for rec := range next.jobs.all() {
		if seen == prev.count {
			break
		}
		hash = foldOrderHash(hash, rec.JobID)
		seen++
	}
	return seen != prev.count || hash != prev.hash
}

// extendFold is a Cache's foldcache.Extend: it reads only the events appended
// since fromOffset through scan and folds them onto prior
// without changing anything a reader of prior can see, since
// foldcache.Cache may still be handing prior to other callers. A delta holding an event older than one already folded
// belongs earlier in a full fold, so that delta refolds the journal from
// byte zero instead.
func extendFold(ctx context.Context, path string, fromOffset int64, prior durableFold, scan Scan) (durableFold, int64, bool, error) {
	return extendFoldAt(ctx, path, fromOffset, prior, jobstore.ScanLimits{}, scan)
}

// extendFoldAt is extendFold for a caller that knows the last byte it may
// fold. limits.EndOffset is a committed boundary — see
// jobstore.Store.CommittedJournal — and limits.Bounded makes an empty committed
// prefix EOF rather than an unbounded read. A journal being appended to is
// folded through that boundary so an append still in flight, and one whose
// fsync then rolls it back, cannot enter the fold or move a position a page
// counted.
func extendFoldAt(ctx context.Context, path string, fromOffset int64, prior durableFold, limits jobstore.ScanLimits, scan Scan) (durableFold, int64, bool, error) {
	delta, toOffset, err := scan(ctx, path, fromOffset, limits)
	if err != nil {
		return durableFold{}, 0, false, err
	}
	// The scan checks ctx between records, so reaching here with a cancellation
	// already observed means the decode finished just as the request was
	// abandoned: stop before ordering or folding a delta nobody will read.
	if err := ctx.Err(); err != nil {
		return durableFold{}, 0, false, err
	}
	if err := sortBySeq(ctx, delta); err != nil {
		return durableFold{}, 0, false, err
	}
	if len(delta) > 0 && delta[0].Seq < prior.lastSeq {
		all, toOffset, err := scan(ctx, path, 0, limits)
		if err != nil {
			return durableFold{}, 0, false, err
		}
		if err := sortBySeq(ctx, all); err != nil {
			return durableFold{}, 0, false, err
		}
		// The older event belongs ahead of records already folded, so the
		// rebuilt list reorders what an earlier page rendered. Report the
		// restart so foldcache advances the generation and refuses a
		// continuation whose ResumeIndex was counted over the old order.
		next, err := durableFold{}.extend(ctx, all)
		if err != nil {
			return durableFold{}, 0, false, err
		}
		storeOrder(path, next)
		return next, toOffset, true, nil
	}
	next, err := prior.extend(ctx, delta)
	if err != nil {
		return durableFold{}, 0, false, err
	}
	if fromOffset == 0 {
		// foldcache rebuilt this path from zero (first touch, eviction, or an
		// mtime-unresolvable growth). Compare the rebuilt order with the last
		// fold for the path rather than assuming the zero prior means no
		// reorder.
		return next, toOffset, zeroOffsetReordered(path, next), nil
	}
	storeOrder(path, next)
	return next, toOffset, false, nil
}

// eventsOrdered reports whether events are already in ascending seq order,
// which is the order every journal scan produces.
func eventsOrdered(events []jobstore.Event) bool {
	for i := 1; i < len(events); i++ {
		if events[i].Seq < events[i-1].Seq {
			return false
		}
	}
	return true
}

// sortBySeq orders events by seq, checking ctx before and after the
// ordering so an abandoned request does not pay for a sort it will discard. A
// delta already in seq order — what a journal scan produces — is left alone
// rather than permuted and reallocated for nothing.
func sortBySeq(ctx context.Context, events []jobstore.Event) error {
	if eventsOrdered(events) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	slices.SortStableFunc(events, jobstore.EventSeqCompare)
	return ctx.Err()
}

// extend folds events, in seq order and none older than f.lastSeq, into a
// new fold that shares every chunk of f.jobs the events leave alone. A
// record already in f.jobs is cloned before its first change, since f may
// still be serving it. The list matches jobstore.FoldOrdered over the whole
// history, less records without a job ID, which no page shows, and with
// unused Provenance, NotificationProvenance, StructuredResult,
// StructuredResultValid, and StructuredResultReason cleared.
//
// A canceled ctx stops the fold between chunks of events and reports it. f
// itself stays published and unchanged, but its position index does not: the
// pushes below write into that shared map in place, so an abandoned fold leaves
// entries naming positions in a list nobody will publish. The index is
// therefore detached from the list it claims to describe before the error
// returns, and the next extension rebuilds it from the fold it actually has.
// Leaving it attached is the durable damage — a later extension trusts it and
// replaces a slot that does not exist in the published list.
func (f durableFold) extend(ctx context.Context, events []jobstore.Event) (durableFold, error) {
	positions := f.positions
	orderCount, orderHash, pagingSum := f.orderCount, f.orderHash, f.pagingSum
	if positions == nil || positions.list != f.jobs {
		positions = &jobIndex{of: make(map[string]int, f.jobs.len())}
		orderCount, orderHash, pagingSum = 0, 0, 0
		for rec := range f.jobs.all() {
			positions.of[rec.JobID] = len(positions.of)
			orderCount++
			orderHash = foldOrderHash(orderHash, rec.JobID)
			pagingSum += pagingContribution(rec)
		}
	}
	b := newListBuilder(f.jobs, positions.of)
	created := make(map[string]bool)
	lastSeq := f.lastSeq
	for i, event := range events {
		// Between chunks, so an abandoned fold gives up within one chunk of
		// work instead of reducing a whole journal first.
		if i > 0 && i%chunkRecords == 0 {
			if err := ctx.Err(); err != nil {
				positions.list = nil
				return durableFold{}, err
			}
		}
		lastSeq = max(lastSeq, event.Seq)
		if event.JobID == "" || !jobstore.IsJobRecordEvent(event.Kind) {
			continue
		}
		at, known := positions.of[event.JobID]
		if !known {
			rec := jobstore.ApplyJob(nil, event)
			stripUnusedForActivityView(rec)
			b.push(rec)
			created[event.JobID] = true
			orderCount++
			orderHash = foldOrderHash(orderHash, event.JobID)
			pagingSum += pagingContribution(rec)
			continue
		}
		b.replace(at, func(rec *jobstore.JobRecord) *jobstore.JobRecord {
			if !created[event.JobID] {
				rec = rec.Clone()
				created[event.JobID] = true
			}
			// The row's own contribution moves with its class and owner. It is
			// subtracted and re-added here so a warm extension stays O(delta)
			// yet still notices a change a continuation would feel.
			//
			// ApplyJob updates the record IN PLACE and returns the same pointer,
			// so its contribution has to be read before the event is applied.
			// Reading it afterwards reads the new value twice, the difference is
			// always zero, and a row that changes class — a shell job that
			// finishes, an owner that starts running — leaves the paging sum
			// describing the row it used to be. A continuation minted from that
			// sum then lands a page off.
			before := pagingContribution(rec)
			next := jobstore.ApplyJob(rec, event)
			stripUnusedForActivityView(next)
			pagingSum += pagingContribution(next) - before
			return next
		})
	}
	if err := ctx.Err(); err != nil {
		positions.list = nil
		return durableFold{}, err
	}
	positions.list = b.list()
	return durableFold{jobs: positions.list, positions: positions, lastSeq: lastSeq, orderCount: orderCount, orderHash: orderHash, pagingSum: pagingSum}, nil
}
