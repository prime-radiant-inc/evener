// Package jobview folds a session's job journal into the ordered, immutable
// list a job activity page projects, and overlays a live session's running
// jobs on it. It reads stored facts and an optional live snapshot; it never
// touches a session, and its callers own every effect.
package jobview

import (
	"cmp"
	"iter"
	"maps"
	"slices"
	"sync/atomic"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// durableVisits counts the fold records a durable-membership walk
// examined. It exists so a test can assert that a refresh which publishes
// nothing does not walk the history, which is a cost claim a duration cannot
// state reliably. Production only increments it.
var durableVisits atomic.Int64

// DisplayLabel identifies a job in a listing: the record's description,
// falling back to its command, then its task.
func DisplayLabel(rec *jobstore.JobRecord) string {
	description := rec.Description
	if description == "" {
		description = rec.Command
	}
	if description == "" {
		description = rec.Task
	}
	return description
}

// chunkRecords is how many records one List chunk
// holds. A page skips whole chunks by their counts and scans within at most
// one, and extending a list copies the chunk list plus each chunk the delta
// changes, so both stay near the page or delta size at any history length.
const chunkRecords = 512

// List is a session's job records in durable order: each job at
// the position of its first appearance, a later record for the same job
// replacing it in place. A list never changes once built, so a fold-cache
// entry hands the same list to every concurrent page, and extending it
// shares every chunk the extension does not touch.
type List struct {
	chunks []*listChunk
	// live overlays the in-memory records of running jobs on the entries
	// above, keyed by job ID. A live record replaces the durable record with
	// the same ID as the list is read, so an overlay costs the live set: the
	// folded history stays shared, unread and uncopied.
	//
	// Sharing the chunks instead of replacing the records is only equivalent
	// to substituting them when the substitution moves nothing a page filters
	// or counts by: a chunk's owner counts and each record's classification
	// are the DURABLE ones, so a page skips and filters by them.
	//
	// On the ordinary path a live entry exists only once its job_started event
	// is durable, so the fold the overlay sits on carries a row for the same
	// job ID and that row's projection class (Type) and owner are the ones the
	// event set — the same ones the live record carries. That is what lets
	// withLive share every chunk.
	//
	// A rebuild can break the premise, and when it does the shared counts are
	// wrong rather than merely stale: truncating a journal past a running job's
	// start leaves its completion as the only durable row, which classifies as
	// an unsupported record owned by nobody while the live record is a shell job
	// owned by its session. withLiveRebuilt substitutes exactly those rows; the
	// caller decides which ones by comparing the two, so nothing here has to
	// scan for them.
	live map[string]*jobstore.JobRecord
}

// withLive returns the list with live overlaid on it. The receiver is
// unchanged, so a fold-cache list can keep being handed to other readers. See
// the live field's doc comment for the invariant that makes sharing the chunks
// equivalent to substituting the records.
//
// The overlay replaces a durable row; it does not add one. That is exact while
// the fold still holds every start record the live set names, which is the
// normal case: the live set a caller hands it only contains jobs whose start is durable, so the
// fold it overlays carries a row for each. A rebuild can break that premise —
// truncating the journal past a running job's start removes the row while the
// job keeps running — and only the caller knows that happened. It says so by
// calling withLiveStranded instead.
func (l *List) withLive(live map[string]*jobstore.JobRecord) *List {
	if l == nil || len(live) == 0 {
		return l
	}
	return &List{chunks: l.chunks, live: live}
}

// withLiveRebuilt is withLive for a list a rebuild produced, which may have lost
// rows and may hold rows that are no longer the ones the live set describes.
//
// Two questions, both answered by the caller against the fold's own bytes and
// passed in, because establishing either one reads the whole history and a
// refresh that publishes nothing must not pay that twice (see
// LiveFold.OverlayLive):
//
//   - stranded holds the live IDs the list does not name at all. Those records
//     are kept — the job is still running, its process is alive, and the
//     manager's own listing still shows it, so dropping it would report a
//     running job as gone — appended after the durable ones, filling their last
//     chunk when it is partial. The row that placed them earlier is exactly what
//     the rebuild took, so there is no position left to put them back at.
//   - changed holds the rows whose projection the live record alters: a class or
//     an owner that differs from the durable row's. A truncation past a running
//     job's start can leave its completion as the only durable row, and that row
//     classifies as an unsupported record under no owner while the live record
//     is a shell job under one. Sharing that chunk would count and filter the
//     wrong row, so the row is substituted in place and the chunk's counts are
//     corrected with it.
//
// Chunks neither list touches stay shared, so the cost is the live set plus the
// chunks it actually changes.
func (l *List) withLiveRebuilt(live map[string]*jobstore.JobRecord, stranded map[string]struct{}, changed map[string]durableRow) *List {
	if l == nil || len(live) == 0 {
		return l
	}
	next := &List{chunks: l.chunks, live: live}
	if len(changed) > 0 {
		// Copy the chunk list and each chunk a substitution writes, and nothing
		// else: the rest keep being shared with the fold's own list.
		//
		// The copy is a real one, not slices.Clip: Clip only caps the length and
		// keeps the same backing array, so writing a chunk pointer through it
		// would write INTO the published fold's own slice. That is two defects at
		// once — the fold every other reader is holding silently changes under
		// them, and two overlays writing at the same index race. A caller that
		// replaces one entry must not be able to change the list it was given.
		chunks := make([]*listChunk, len(l.chunks))
		copy(chunks, l.chunks)
		written := make(map[int]bool, len(changed))
		for jobID, row := range changed {
			if !row.row || jobID == "" {
				continue
			}
			rec := live[jobID]
			if rec == nil {
				continue
			}
			// A row describes a slot in ONE list. A caller that resolved it
			// against a different publication can name a slot this list does not
			// have — including a whole chunk it does not have. Callers scope their
			// lookups to the list they carry (see LiveFoldResult.durableRowAt),
			// so this is a second lock on a door that is already shut; but the
			// failure it prevents is an out-of-range panic in the middle of
			// rendering a page, which is not a cost worth paying to discover a
			// caller bug. A row that does not fit is skipped, and the live record
			// still overlays through the stranded path.
			if row.chunk < 0 || row.chunk >= len(chunks) {
				continue
			}
			if row.slot < 0 || row.slot >= len(chunks[row.chunk].records) {
				continue
			}
			if !written[row.chunk] {
				base := chunks[row.chunk]
				records := make([]*jobstore.JobRecord, len(base.records))
				copy(records, base.records)
				chunks[row.chunk] = &listChunk{records: records, owners: maps.Clone(base.owners)}
				written[row.chunk] = true
			}
			chunk := chunks[row.chunk]
			chunk.count(chunk.records[row.slot], -1)
			chunk.records[row.slot] = rec
			chunk.count(rec, 1)
		}
		next.chunks = chunks
	}
	if len(stranded) == 0 {
		return next
	}
	kept := make([]*jobstore.JobRecord, 0, len(stranded))
	for jobID, rec := range live {
		if rec == nil || jobID == "" {
			continue
		}
		if _, missing := stranded[jobID]; !missing {
			continue
		}
		kept = append(kept, rec)
	}
	if len(kept) == 0 {
		return next
	}
	// Map iteration is randomized, so order by start time then ID: a page that
	// renders these must render the same order twice, and a continuation's
	// index is only meaningful over a stable sequence.
	slices.SortFunc(kept, CompareOldestFirst)
	// Append through the builder: it fills the last chunk when it is partial,
	// so "every chunk but the last is full" holds and len() stays exact and
	// constant-time.
	b := newListBuilder(next, nil)
	for _, rec := range kept {
		b.push(rec)
	}
	next.chunks = b.chunks
	return next
}

func CompareOldestFirst(a, b *jobstore.JobRecord) int {
	if c := a.StartedAt.Compare(b.StartedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.JobID, b.JobID)
}

// durableRow is what the fold itself says about one live job ID: no
// row at all, or the row's own projection class and owner plus where it sits.
//
// The class and owner are here because a live overlay is only equivalent to
// substituting a record when it moves nothing a page filters or counts by. A
// rebuild can leave a row that is NOT the start record — truncating the journal
// past a running job's start leaves its completion behind — and that row
// classifies as unsupported under an empty owner while the live record is a
// shell job under a real one. The caller compares the two and substitutes the
// rows that disagree.
type durableRow struct {
	row   bool
	chunk int
	slot  int
	class Class
	owner string
}

// durableRows reports what the list's own bytes say, per id in want. It reads
// the fold, never the overlay, so it answers for the journal. Every asked id is
// present in the result, including the ones with no row: "this fold does not
// name it" is an answer a caller memoizes, so it must not be indistinguishable
// from "not asked".
func (l *List) durableRows(want map[string]struct{}) map[string]durableRow {
	found := make(map[string]durableRow, len(want))
	if l == nil || len(want) == 0 {
		return found
	}
	for jobID := range want {
		found[jobID] = durableRow{}
	}
	remaining := len(want)
	for chunkIndex, chunk := range l.chunks {
		for slot, rec := range chunk.records {
			durableVisits.Add(1)
			if rec == nil || rec.JobID == "" {
				continue
			}
			if _, asked := want[rec.JobID]; !asked {
				continue
			}
			if found[rec.JobID].row {
				continue
			}
			found[rec.JobID] = durableRow{
				row: true, chunk: chunkIndex, slot: slot,
				class: classify(rec), owner: rec.OwnerSessionID,
			}
			remaining--
			if remaining == 0 {
				return found
			}
		}
	}
	return found
}

// record returns the record to report for a durable record: the live one when
// a running job with the same ID overlays it.
func (l *List) record(rec *jobstore.JobRecord) *jobstore.JobRecord {
	if len(l.live) == 0 || rec == nil {
		return rec
	}
	if live := l.live[rec.JobID]; live != nil {
		return live
	}
	return rec
}

type listChunk struct {
	records []*jobstore.JobRecord
	// owners counts the chunk's shell and unsupported records by
	// OwnerSessionID, so a page finds where its entries start, and how many
	// unsupported records it reports, without visiting any record.
	owners map[string]Counts
}

type Counts struct {
	Shell       int
	Unsupported int
}

// Class is how a session's projection treats a job record:
// rendered as a shell entry, reported as unsupported, or ignored.
type Class int

const (
	Ignored Class = iota
	Shell
	Unsupported
)

// delegateResourceType is the job type a delegate's resource row carries in
// the journal, the same value the agent writes. Retired delegate rows are
// ignored state kept in the journal, not unsupported records.
const delegateResourceType = "delegate"

// classify sorts a record for projection. Retired delegate rows
// are ignored state kept in the journal, not unsupported records.
func classify(rec *jobstore.JobRecord) Class {
	switch {
	case rec == nil || string(rec.Type) == delegateResourceType:
		return Ignored
	case rec.Type == jobstore.JobShell:
		return Shell
	default:
		return Unsupported
	}
}

func (c Counts) Of(class Class) int {
	switch class {
	case Shell:
		return c.Shell
	case Unsupported:
		return c.Unsupported
	default:
		return 0
	}
}

// OwnedBy reports whether sessionID's projection shows a record
// owned by owner: every record when sessionID is empty, and otherwise the
// session's own records plus records naming no owner.
func OwnedBy(sessionID, owner string) bool {
	return sessionID == "" || owner == "" || owner == sessionID
}

// Counts totals sessionID's shell and unsupported records.
func (l *List) Counts(sessionID string) Counts {
	var total Counts
	if l == nil {
		return total
	}
	for _, chunk := range l.chunks {
		owned := chunk.ownedCounts(sessionID)
		total.Shell += owned.Shell
		total.Unsupported += owned.Unsupported
	}
	return total
}

// records yields sessionID's records of class in list order, after skipping
// the first skip of them. Whole chunks are skipped by their counts, so a
// late page visits only the records it renders and the rest of one chunk.
func (l *List) Records(sessionID string, class Class, skip int) iter.Seq[*jobstore.JobRecord] {
	return func(yield func(*jobstore.JobRecord) bool) {
		if l == nil {
			return
		}
		for _, chunk := range l.chunks {
			if inChunk := chunk.ownedCounts(sessionID).Of(class); skip >= inChunk {
				skip -= inChunk
				continue
			}
			for _, rec := range chunk.records {
				if classify(rec) != class || !OwnedBy(sessionID, rec.OwnerSessionID) {
					continue
				}
				if skip > 0 {
					skip--
					continue
				}
				if !yield(l.record(rec)) {
					return
				}
			}
		}
	}
}

// all yields every record in list order.
func (l *List) all() iter.Seq[*jobstore.JobRecord] {
	return func(yield func(*jobstore.JobRecord) bool) {
		if l == nil {
			return
		}
		for _, chunk := range l.chunks {
			for _, rec := range chunk.records {
				if !yield(l.record(rec)) {
					return
				}
			}
		}
	}
}

func (c *listChunk) ownedCounts(sessionID string) Counts {
	if sessionID == "" {
		var total Counts
		for _, counts := range c.owners {
			total.Shell += counts.Shell
			total.Unsupported += counts.Unsupported
		}
		return total
	}
	own, unowned := c.owners[sessionID], c.owners[""]
	return Counts{Shell: own.Shell + unowned.Shell, Unsupported: own.Unsupported + unowned.Unsupported}
}

// count adds delta to rec's tally in the chunk's owner counts.
func (c *listChunk) count(rec *jobstore.JobRecord, delta int) {
	class := classify(rec)
	if class == Ignored {
		return
	}
	counts := c.owners[rec.OwnerSessionID]
	switch class {
	case Shell:
		counts.Shell += delta
	case Unsupported:
		counts.Unsupported += delta
	}
	if counts == (Counts{}) {
		delete(c.owners, rec.OwnerSessionID)
		return
	}
	c.owners[rec.OwnerSessionID] = counts
}

// listBuilder derives a new list from a base list without
// changing the base: it copies the chunk list once and a chunk the first
// time it writes to it. positions, when not nil, maps each job ID to its
// index and is updated in place, so it must describe the base list and
// belong to this builder alone.
type listBuilder struct {
	chunks    []*listChunk
	written   map[int]bool // chunks this builder copied or created
	positions map[string]int
	length    int
}

func newListBuilder(base *List, positions map[string]int) *listBuilder {
	b := &listBuilder{written: make(map[int]bool), positions: positions}
	if base != nil {
		b.chunks = append([]*listChunk(nil), base.chunks...)
		b.length = base.len()
	}
	return b
}

func (l *List) len() int {
	if l == nil || len(l.chunks) == 0 {
		return 0
	}
	last := len(l.chunks) - 1
	return last*chunkRecords + len(l.chunks[last].records)
}

func (b *listBuilder) list() *List {
	return &List{chunks: b.chunks}
}

func (b *listBuilder) writable(chunkIndex int) *listChunk {
	if !b.written[chunkIndex] {
		base := b.chunks[chunkIndex]
		records := make([]*jobstore.JobRecord, len(base.records), chunkRecords)
		copy(records, base.records)
		b.chunks[chunkIndex] = &listChunk{records: records, owners: maps.Clone(base.owners)}
		b.written[chunkIndex] = true
	}
	return b.chunks[chunkIndex]
}

// push appends rec, a job not yet in the list.
func (b *listBuilder) push(rec *jobstore.JobRecord) {
	if b.length%chunkRecords == 0 {
		b.chunks = append(b.chunks, &listChunk{
			records: make([]*jobstore.JobRecord, 0, chunkRecords),
			owners:  make(map[string]Counts),
		})
		b.written[len(b.chunks)-1] = true
	}
	chunk := b.writable(len(b.chunks) - 1)
	chunk.records = append(chunk.records, rec)
	chunk.count(rec, 1)
	if b.positions != nil {
		b.positions[rec.JobID] = b.length
	}
	b.length++
}

// replace stores update(current) at position at. update may change the
// record it is given only when this builder created that record, since the
// base list may still be serving it.
func (b *listBuilder) replace(at int, update func(*jobstore.JobRecord) *jobstore.JobRecord) {
	chunk := b.writable(at / chunkRecords)
	slot := at % chunkRecords
	chunk.count(chunk.records[slot], -1)
	chunk.records[slot] = update(chunk.records[slot])
	chunk.count(chunk.records[slot], 1)
}
