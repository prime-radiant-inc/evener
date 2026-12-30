package transcriptindex

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/apptranscript"
)

const (
	// formatVersion is the sidecar's layout. projectionID names the projection
	// its records reproduce; either changing rebuilds every index.
	formatVersion = 9
	// Echo attachment targets visible prose rather than trailing whitespace.
	// Outline extraction scopes output-image paths to the tools that produce
	// files, so the stored outlines of every older index would keep paths
	// read_file's result merely mentioned.
	// A settled write_file's summary target comes from its accepted aliases,
	// so a build from before that fold keeps the tool name instead.
	// A file tool whose arguments named no file no longer stores the tool name
	// as its summary target, so an older outline would keep offering it as a
	// path.
	// A failed watch delivery's tone in a stored outline would otherwise stay
	// neutral, so an older outline would keep presenting the missed delivery
	// as routine.
	// A run_code row's stored outline now carries its nested counts and latest
	// phase, so a v20 outline would lose them and read as an unphased cell.
	// A task_list row's stored outline now carries resolved card visibility
	// and folded summary computed before stripping, so a v21 outline would
	// keep the request-shape bit and lose the resolved detail.
	// A use_skill row's stored outline now carries the skill name and optional
	// doc, and a memory_read row carries its scoped page path, so a v22
	// outline would lose them to the tool-name fallback.
	// A shell row's stored outline now keeps its bounded background job
	// receipt so collapsed rows can resolve the job; a v23 outline would keep
	// cleared output and lose the receipt and job id.
	// A reasoning row's stored thought preview now reads Markdown as the web
	// formatter does and clips with an ellipsis, so a v24 outline would keep
	// the old plain preview.
	// A job_send_message row's stored outline now names the agent its stripped
	// state recorded, so a v25 outline would leave the row without one.
	// A call its turn was awaiting when the turn reopened is stored as
	// interrupted by the reopen, so a v26 index would leave it running. A
	// communicate message no result answered stands in the turn that sent it
	// once another turn opens, so a v27 index would keep showing it as the
	// newest item of whatever turn came last.
	// The end of a turn's run interrupts every call the turn left unanswered,
	// not only those of its latest announcement, and the session going on
	// interrupts a legacy call without a result, which a later group's result
	// still completes, so a v28 index would leave such calls running.
	projectionID = "transcript-read-model-v29"

	// tailBytes is how much of the covered prefix's end validation compares,
	// the check the attention fold cursor uses (agent/session_attention.go).
	tailBytes = 4096
)

// updateLogRecords is how many of the newest update log records the index
// keeps: once the log holds more than twice as many, an extension cuts it
// back to them. A reader whose snapshot predates the kept log gets
// ErrUpdateLogTruncated from ChangedSince and replaces its window instead.
// About one record is logged per entry, so this covers the last ten
// thousand entries or so. A variable only so tests can shrink it.
var updateLogRecords = 10_000

// SetUpdateLogRecordsForTest shrinks the kept update log for the duration of
// a test, so a caller in another package can force ErrUpdateLogTruncated
// without writing thousands of entries. Restore undoes it.
func SetUpdateLogRecordsForTest(n int) (restore func()) {
	previous := updateLogRecords
	updateLogRecords = n
	return func() { updateLogRecords = previous }
}

// ErrUpdateLogTruncated reports a ChangedSince for a length older than the
// kept update log: the changes since then are not all known any more.
// LatestSince propagates it rather than answering with the window alone,
// since held items outside the window may have changed with no way for the
// caller to tell; the hub maps it to appwire.TranscriptItemCursorStale() so
// the client re-reads without its held snapshot. A daemon's own ChangedSince
// call (project, in server/thread_history.go) treats it as a failure and
// rebuilds.
var ErrUpdateLogTruncated = errors.New("transcript index update log no longer reaches that length")

// ErrRebuildRequired reports that an operation needed a full rebuild and the
// handle refuses to perform one (see OpenRefusing): the caller registers a
// repair and answers a retryable state instead of waiting on one here.
var ErrRebuildRequired = errors.New("transcript index needs a rebuild this handle refuses to run")

// ErrLockBusy reports that the sidecar's lock is held by another writer and
// the handle refuses to block on it (see OpenRefusing).
var ErrLockBusy = errors.New("transcript index lock is held")

// RebuildRequiredError is ErrRebuildRequired carrying the refused build's own
// facts: the name of the live build the refusal stood on — the revalidation
// key the repair's recipe re-reads the disk against, so a registration that
// lands after another repair already committed a fresh build can adopt that
// outcome instead of rebuilding the healthy sidecar again — and the ordinal
// of the last entry that build had recorded, its committed entry count minus
// one, the ordinal TranscriptHistoryFailed documents. An empty name is the
// no-live-build refusal.
type RebuildRequiredError struct {
	LastEntry uint64
	Build     string
}

func (e *RebuildRequiredError) Error() string {
	return fmt.Sprintf("%v (last recorded entry %d)", ErrRebuildRequired, e.LastEntry)
}

func (e *RebuildRequiredError) Is(target error) bool { return target == ErrRebuildRequired }

// errNoLiveBuild, errIdentityChanged and errAnotherFile name the refresh
// failures a full rebuild fixes, so a refusing handle can refuse on them.
var (
	errNoLiveBuild     = errors.New("transcript index has no live build")
	errIdentityChanged = errors.New("transcript index format, projection, or schema identity changed")
	errAnotherFile     = errors.New("transcript index describes another file")
)

// testKillAfterRecordWrites, when set, runs after an extension's or a
// rebuild's records are flushed to the files and before the update log is
// cut and the meta commit that would count them: it stands for the process
// being killed at exactly that point, leaving the records on disk
// uncounted. An error it returns propagates as writeMeta's own would, so
// the log cut and publish never run. Test seam only; nil in production.
var testKillAfterRecordWrites func() error

// testKillAfterItemUpdateLog, when set, runs in addContributor right after
// its update-log row is written and before the item record's own in-place
// overwrite: it stands for the process being killed at exactly that point,
// leaving the log row on disk (uncommitted, past the committed count) with
// the item slot it names still unmodified. Test seam only; nil in
// production.
var testKillAfterItemUpdateLog func() error

// testKillAtTurnUpdateLog, when set, runs in stampTurn in place of its
// update-log row's write: it stands for that write faulting, so the row
// never lands while the entry's earlier records — the item the same line
// added — are already applied past the committed counts. An interrupted
// scan then leaves no leftover row to name the half-applied line. Test seam
// only; nil in production.
var testKillAtTurnUpdateLog func() error

// testKillBetweenFlushes, when set, runs in writeMeta between its string
// flush and its record flushes: it stands for the process dying with exactly
// one of the two groups durable, which a recovery must reconcile without
// committing a record that names a string the files never held. An error it
// returns propagates as writeMeta's own would, so the meta commit never runs.
// Test seam only; nil in production.
var testKillBetweenFlushes func() error

// The sidecar directory holds a lock file, a pointer to the live build, and one
// directory per build. A rebuild writes a new build and renames the pointer
// over, so a reader never sees a half-built index.
const (
	lockFileName    = "lock"
	currentFileName = "CURRENT"
	metaFile        = "meta.json"
	itemsFile       = "items"
	turnsFile       = "turns"
	updatesFile     = "updates"
	stringsFile     = "strings"
	outlinesFile    = "outlines"
)

// meta is a build's small header. The extender writes it after the
// records, so it never counts a record the tables lack. Records past its
// counts belong to an extension that did not finish; nothing reads them, and
// the next extension writes over them.
type meta struct {
	Format int `json:"format"`
	// Projection is projectionID with schemaID folded in (see
	// currentProjection), not just the base projection name: a build whose
	// entries a different schema.Turn/llm.Message shape validated must not
	// be adopted by a reader with a different one, since window.go
	// re-decodes raw transcript bytes leniently
	// (agent/transcript.DecodeValidatedEntry) and would otherwise drop an
	// unknown field silently. Folding it into the field every reader
	// already checks byte-for-byte — rather than a new field only a
	// schema-aware reader would look at — means a binary that predates
	// this check at all still rejects the mismatch: it fails the exact
	// same "transcript index format or projection changed" comparison it
	// always ran, just against a longer string, and rebuilds.
	Projection string `json:"projection"`
	// Incarnation names what the records describe. It changes only when the
	// transcript stops being an extension of the covered prefix; a rebuild
	// the index needs for itself (errRebuild) keeps it.
	Incarnation  string `json:"incarnation"`
	FileIdentity string `json:"file_identity"`
	// Length is the transcript bytes covered: the header and every complete
	// entry line. Entries counts those entries; the next one's ordinal. Both
	// are published together, with the table counts, in one meta write.
	Length       int64  `json:"length"`
	Entries      uint64 `json:"entries"`
	TailSHA256   string `json:"tail_sha256"`
	HeaderOffset int64  `json:"header_offset"`
	HeaderLength int64  `json:"header_length"` // 0: no header yet
	Items        uint64 `json:"items"`
	Turns        uint64 `json:"turns"`
	// OutlineBytes is how many bytes of the outlines file are committed.
	// Records past the committed counts may name outlines the meta did not
	// cover; a recovery ignores them and re-appends.
	OutlineBytes uint64 `json:"outline_bytes,omitempty"`
	// StringBytes is how many bytes of the strings file are committed. Zero
	// means not counted: a writer that does not know the field leaves it out.
	StringBytes uint64 `json:"string_bytes,omitempty"`
	// LatestExecutionTurnSlot is the one-based turn-table slot of the latest
	// execution summary; zero means the covered transcript has no execution.
	LatestExecutionTurnSlot uint64 `json:"latest_execution_turn_slot,omitempty"`
	// TurnSlotsFile names the turn-slot table in the build and its capacity in
	// buckets. The table maps a turn id to its turn-table slot so a
	// turn-addressed read is a lookup; a build that predates it names none and
	// its readers scan the turn table instead.
	TurnSlotsFile     string `json:"turn_slots_file,omitempty"`
	TurnSlotsCapacity uint64 `json:"turn_slots_capacity,omitempty"`
	Updates           uint64 `json:"updates"`
	// UpdatesFile names the update log's file in the build ("" is the
	// first, updatesFile); a cut writes the kept records to a new file.
	// UpdatesFrom is the offset from which the log holds every update: those
	// caused by entries before it may have been cut (0: nothing was).
	UpdatesFile string `json:"updates_file,omitempty"`
	UpdatesFrom int64  `json:"updates_from,omitempty"`
	// The legacy grouping state, for grouping the next legacy entry: whether
	// a legacy group is open, and its id and summary slot.
	Open       bool   `json:"open"`
	OpenTurnID string `json:"open_turn_id"`
	TurnSlot   uint64 `json:"turn_slot"`
	// PendingCommunicate reports whether the builder's commCalls held any
	// deferred communicate call at the end of the last build/extend: the
	// transcript's tail is a communicate call with no result yet. CommCalls
	// and LastAssistant* below are what restoreBuilder needs to reconstruct
	// that state without a rebuild.
	PendingCommunicate bool `json:"pending_communicate,omitempty"`
	// CommCalls persists the builder's open communicate calls (see
	// builder.commCalls), so an adopting handle's restoreBuilder can rebuild
	// them instead of needing a full rebuild every time it adopts a build
	// with a pending call — the records alone (item/turn tables) don't carry
	// this, since a deferred communicate call projects no item of its own
	// until it is paired or flushed.
	CommCalls []persistedCommCall `json:"comm_calls,omitempty"`
	// LegacyCalls persists the builder's legacy calls without a result (see
	// builder.legacyCalls): the entries that settle them can come in any later
	// extension.
	LegacyCalls []legacyCall `json:"legacy_calls,omitempty"`
	// LastAssistant* persists the builder's sticky last-assistant-text state
	// (builder.lastAssistantText/TurnID/Pos/Known), for the same reason: the
	// healed-communicate echo check needs it, and only a full build or a
	// text-bearing assistant entry scanned since would otherwise supply it.
	LastAssistantText   string       `json:"last_assistant_text,omitempty"`
	LastAssistantTurnID string       `json:"last_assistant_turn_id,omitempty"`
	LastAssistantPos    persistedPos `json:"last_assistant_pos"`
	LastAssistantKnown  bool         `json:"last_assistant_known,omitempty"`
}

// persistedPos is a transcript entry's position: the contributor fields
// restoreBuilder needs from meta, minus Name (always absent for an
// assistant entry, the only kind commState/lastAssistantPos ever hold).
type persistedPos struct {
	Offset  int64  `json:"offset"`
	Ordinal uint64 `json:"ordinal"`
	Length  uint32 `json:"length"`
}

func posOf(c contributor) persistedPos {
	return persistedPos{Offset: c.Offset, Ordinal: c.Ordinal, Length: c.Length}
}

func (p persistedPos) contributor() contributor {
	return contributor{Offset: p.Offset, Ordinal: p.Ordinal, Length: p.Length}
}

// validatePersistedPos bounds a persisted position against the covered
// transcript, the same way adopt bounds meta.HeaderOffset/HeaderLength: a
// self-consistent but fabricated meta.json must not reach reader.entry's
// make([]byte, length) with an enormous or negative length. Length 0 is the
// sentinel for "no position" (see pendingRegistry's add), never read, so it
// always passes.
func validatePersistedPos(m meta, p persistedPos) error {
	if p.Length == 0 {
		return nil
	}
	if p.Offset < 0 || p.Offset > m.Length || int64(p.Length) > m.Length-p.Offset {
		return fmt.Errorf("%w: persisted position outside the covered transcript", errCorrupt)
	}
	return nil
}

// persistedCommCall is one builder.commCalls entry (see commState), persisted
// so restoreBuilder can reconstruct it without a rebuild.
type persistedCommCall struct {
	ID           string                       `json:"id"`
	RawArgs      string                       `json:"raw_args"`
	persistedPos                              // flattened: offset, ordinal, length
	TurnID       string                       `json:"turn_id"`
	Authorship   *schema.TranscriptAuthorship `json:"authorship,omitempty"`
}

// EntryError reports the entry the index could not apply: a decode failure or
// a builder error, at scan or extension time.
type EntryError struct {
	Ordinal uint64
	Err     error
}

func (e *EntryError) Error() string { return fmt.Sprintf("entry %d: %v", e.Ordinal, e.Err) }
func (e *EntryError) Unwrap() error { return e.Err }

// Index is an open transcript index. It is safe for concurrent use, and other
// handles, in this process or another, may share its sidecar directory.
type Index struct {
	mu        sync.Mutex
	path, dir string
	lock      *os.File
	// usedAt is when this handle last stamped its sidecar as used, so a read
	// of a hot session costs at most one stamp an hour (see noteSidecarUse).
	usedAt     time.Time
	transcript transcriptFile
	build      string // the live build's directory name
	items      table
	turns      table
	updates    table
	strings    blob
	// outlines is append-only like strings, but stays unbuffered on idle
	// handles so reads come from the file through the OS page cache.
	outlines blob
	// outlinesEnabled is false on a private fallback replay, whose records
	// are never written back to the sidecar.
	outlinesEnabled bool
	// turnSlots maps turn ids to turn-table slots (see turnslots.go). Nil on a
	// view that holds no table, whose reads scan the turn table instead.
	turnSlots *turnSlotTable
	// turnSlotsNamed is how many turn records the table names.
	turnSlotsNamed uint64
	meta           meta
	prelude        *appwire.Turn
	builder        builder
	// updatesName is the update log file updates has open.
	updatesName string
	// builderStale reports records another handle extended, which the
	// builder's open-turn state does not reflect yet.
	builderStale bool
	// stale marks an index a read found inconsistent with its transcript; the
	// next extension rebuilds it.
	stale bool
	// rebuilds counts full builds by this handle, for tests.
	rebuilds int
	// derivedWalks counts DerivedTotals full walks by this handle's table, for
	// tests. A memo hit does not walk, so a repeated read leaves this alone.
	derivedWalks int
	// refusing marks a handle opened by OpenRefusing: it runs no full
	// rebuild and never blocks on the sidecar's lock, in any operation.
	refusing bool
	// readView borrows the parent's shared lock and transcript handle. Its
	// derived records are private when reconstruction at an older cut is needed.
	readView bool
	// cutView retains only the last exceptional reconstruction, never one per
	// entry or reader. The ordinary current-boundary path releases it.
	cutView   *Index
	cutLength int64
	// derived memoizes the last DerivedTotals walk. A past-thread read asks for
	// the same cut on every request, and the walk sums every turn record, so the
	// answer is kept against the table state it was computed from. Every record
	// change goes through table.write, which bumps the epoch: stampTurn rewrites
	// a turn's own slot in place, so the count alone cannot detect a stale sum.
	derived derivedMemo
	// derivedOwner is the handle whose derived memo this view answers to. A
	// current-boundary read wraps itself in a fresh view per request, so a memo
	// stored on the view would be discarded before the next request could reuse
	// it and every read of a large history would walk every turn again. The view
	// writes its answer to both, and reads through to the owner.
	derivedOwner *Index
	// preludeMemo is whether an indexed turn summary already represents the
	// header prelude, with the table state it describes (see preludeBoundary).
	preludeMemo preludeMemo
	// preludeOwner is the handle whose prelude memo this view answers to, for
	// the reason derivedOwner names one: the view is per request, so a memo kept
	// on it would be recomputed — by a walk of the turn table — on every read.
	preludeOwner *Index
}

// preludeMemo is one preludeBoundary answer with the table state it describes.
// The epoch is the turn table's, because a record append or in-place rewrite is
// what can newly index the prelude's id; the count alone cannot see a rewrite.
type preludeMemo struct {
	valid   bool
	epoch   uint64
	turns   uint64
	indexed bool
}

// preludeStore is where a view keeps its preludeBoundary answer: the handle
// that outlives it. A reconstructed cut view keeps its own, because its table
// is a private prefix with a turn count the handle's memo does not describe.
func (x *Index) preludeStore() *preludeMemo {
	if x.preludeOwner != nil {
		return &x.preludeOwner.preludeMemo
	}
	return &x.preludeMemo
}

// derivedMemo is one DerivedTotals answer with the table state it describes.
type derivedMemo struct {
	valid  bool
	epoch  uint64
	turns  uint64
	from   int
	usage  [4]int64
	failed int
	// unavailable caches a refusal too: a walk that found an unreadable record
	// or an inexact failure count would find it again, and a past-thread read
	// must not repeat that walk per request.
	unavailable bool
}

// derivedStore is where a view keeps its DerivedTotals answer: the handle that
// outlives it, so the next request's view can reuse it. A reconstructed cut
// view keeps its own, because its table is a private replay with an epoch that
// says nothing about the handle's records.
func (x *Index) derivedStore() *derivedMemo {
	if x.derivedOwner != nil {
		return &x.derivedOwner.derived
	}
	return &x.derived
}

// derivedCounter is the handle whose walk count this view increments, for the
// same reason derivedStore names one: the view is per request.
func (x *Index) derivedCounter() *Index {
	if x.derivedOwner != nil {
		return x.derivedOwner
	}
	return x
}

// transcriptFile is what the index holds of the transcript file: positioned
// reads, its identity, and a close. An interface, not *os.File, so a test can
// hold a read to the regions it actually touches.
type transcriptFile interface {
	io.ReaderAt
	Stat() (os.FileInfo, error)
	Close() error
}

// Open returns the index for the transcript at path, kept in dir. A missing,
// stale or corrupt index is rebuilt from the transcript. Open catches up to
// the last complete line.
func Open(path, dir string) (*Index, error) {
	x, err := openHandle(path, dir, false)
	if err != nil {
		return nil, err
	}
	if err := x.CatchUp(); err != nil {
		_ = x.Close()
		return nil, err
	}
	return x, nil
}

// OpenRefusing opens a handle that performs no full rebuild and never blocks
// on the sidecar's lock, in any operation: catch-up, extension, window reads
// and repair-builder paths answer ErrRebuildRequired or ErrLockBusy instead
// of running or waiting on one, and a fault on the lock itself answers an
// ordinary error rather than masquerading as contention. It opens without
// catching up; the caller runs CatchUp explicitly.
func OpenRefusing(path, dir string) (*Index, error) {
	return openHandle(path, dir, true)
}

// OpenWithoutCatchUp opens an ordinary handle that has not caught up,
// leaving extending and rebuilding to the caller: the repair path's shape,
// so its own Rebuild is the one rebuild that runs.
func OpenWithoutCatchUp(path, dir string) (*Index, error) {
	return openHandle(path, dir, false)
}

func openHandle(path, dir string, refusing bool) (*Index, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create transcript index dir: %w", err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open transcript index lock: %w", err)
	}
	return &Index{path: path, dir: dir, lock: lock, refusing: refusing}, nil
}

// Close releases the index's files.
func (x *Index) Close() error {
	x.mu.Lock()
	defer x.mu.Unlock()
	err := x.closeBuild()
	if x.lock != nil {
		err = errors.Join(err, x.lock.Close())
		x.lock = nil
	}
	return err
}

// CatchUp indexes every complete line in the transcript.
func (x *Index) CatchUp() error {
	// extend bounds the scan by the logical size under the sidecar lock.
	return x.CatchUpTo(math.MaxInt64)
}

// ReadObserved captures file-stat coverage, catches up and serves its immutable
// view under the same sidecar lock. A replacement cannot inherit the old file's
// observation moment, including when another handle already repaired it.
func (x *Index) ReadObserved(now func() time.Time, fn func(*Snapshot, time.Time) error) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	info, err := transcript.StatHistory(x.path)
	if err != nil {
		return fmt.Errorf("stat transcript: %w", err)
	}
	asOf := now()
	return x.locked(true, func() error {
		if err := x.extend(info.Size()); err != nil {
			return err
		}
		if x.meta.FileIdentity != apptranscript.HistoryIdentity(info) {
			return x.refuseRebuild()
		}
		return x.readAtLocked(info.Size(), func(snapshot *Snapshot) error { return fn(snapshot, asOf) })
	})
}

// CatchUpTo indexes the complete lines that end at or before length: the
// recorded length, for a caller that knows it. A transcript that is no longer
// the covered file grown by appends is rebuilt, under a new incarnation.
func (x *Index) CatchUpTo(length int64) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.locked(true, func() error { return x.extend(length) })
}

// Rebuild discards the current build and indexes the transcript again, up to
// length, under a new incarnation. Unlike the internal rebuild an extension
// falls back to when it cannot apply an entry incrementally (errRebuild),
// which keeps the incarnation because the transcript still extends the
// covered prefix, Rebuild always mints a new one: a reader holding an older
// snapshot must not mistake its items and turns for still-valid history.
func (x *Index) Rebuild(length int64) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.locked(true, func() error { return x.rebuild(length, "") })
}

// RebuildAtLeast repairs a shared sidecar without discarding bytes another
// handle already indexed. Readers still apply their own publication cut.
func (x *Index) RebuildAtLeast(length int64) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.locked(true, func() error { return x.rebuild(max(length, x.meta.Length), "") })
}

// RebuildIfStillRefused rebuilds the sidecar only while the live build is
// still the one the caller's refusal named — the repair path's revalidation.
// A registration can land after another repair already committed a fresh
// build (a delayed refusal, or a refresher ask aged by its lane): rebuilding
// then would re-pay the full cost against a healthy sidecar and rotate an
// incarnation readers hold, so the check adopts that outcome instead. The
// check runs under the exclusive lock in the same step as the rebuild, so
// the build it saw is the build the rebuild replaces. An empty refused name
// is the no-live-build refusal: any committed build answers it. A live
// build that is gone again answers the name it had — the next read re-arms
// with the empty name, and the repair after that one rebuilds. A CURRENT the
// check cannot read is an ordinary error, so the registry counts the repair
// against its budget instead of recording a guess.
func (x *Index) RebuildIfStillRefused(length int64, refused string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.locked(true, func() error {
		live, err := liveBuildName(x.dir)
		if err != nil {
			return err
		}
		if live != refused {
			return nil
		}
		return x.rebuild(length, "")
	})
}

// locked runs fn holding the sidecar lock, shared or exclusive, after taking
// up whatever other handles wrote.
func (x *Index) locked(exclusive bool, fn func() error) error {
	return x.lockedMode(exclusive, false, fn)
}

func (x *Index) lockedMode(exclusive, nonblocking bool, fn func() error) error {
	if x.readView {
		return fn()
	}
	if x.lock == nil {
		return errors.New("transcript index is closed")
	}
	healed := false
	for {
		heal, err := x.lockedOnce(exclusive, nonblocking, healed, fn)
		if !heal || healed {
			return err
		}
		// A shared-lock read found the sidecar it was reading gone: a pruner
		// reclaimed it as superseded, or something else removed it. The index
		// is derived, so the read the caller wanted is answerable — take the
		// exclusive lock, rebuild from the transcript, and answer it, rather
		// than failing a read a rebuild can serve. Once only: a rebuild that
		// leaves the sidecar gone is a real failure, not another heal.
		healed, exclusive, nonblocking = true, true, false
	}
}

// lockedOnce is lockedMode's body: one attempt under the sidecar lock. heal
// reports a failure the caller can answer by rebuilding exclusively — the
// sidecar this handle was reading is gone — which only an ordinary
// shared-lock read may ask for: an exclusive caller rebuilds through its own
// step, and a refusing handle answers a refusal instead.
//
// healing marks the pass a heal: the caller may now block for the exclusive
// lock and pay for a full rebuild from the transcript, so the read body runs
// against a build rather than against the empty state a vanished sidecar
// leaves.
func (x *Index) lockedOnce(exclusive, nonblocking, healing bool, fn func() error) (heal bool, err error) {
	if x.refusing || nonblocking {
		if err := lockFileTry(x.lock, exclusive); err != nil {
			// Only contention is busy: a fault on the lock itself — a dead
			// fd, an exhausted lock table — must surface as itself, or the
			// refresher skips it silently every cycle and the hub answers
			// it as rebuilding-or-transient, and no diagnosis can name it.
			if isLockContention(err) {
				return false, ErrLockBusy
			}
			return false, fmt.Errorf("try lock transcript index: %w", err)
		}
	} else if err := lockFile(x.lock, exclusive); err != nil {
		return false, fmt.Errorf("lock transcript index: %w", err)
	}
	defer func() { _ = unlockFile(x.lock) }()
	err = x.refresh()
	if healing && err != nil {
		// The heal pass owns the exclusive lock precisely to restore the
		// sidecar it found gone. extend rebuilds when no build is adopted,
		// which is what a reclaimed sidecar looks like; a rebuild that fails
		// here is reported as itself.
		if err := x.healSidecar(); err != nil {
			return false, err
		}
	} else if err != nil && (!exclusive || x.refusing) {
		// Only an extender may rebuild; a reader with no usable index has
		// nothing to read. A refusing reader names the sidecar a rebuild
		// would fix as a refusal, so its repair registers immediately — on
		// the exclusive paths it takes as well, whose own step would only
		// refuse anyway: classifying there keeps an access failure an
		// ordinary error instead of a masquerading rebuild refusal.
		if x.refusing && (rebuildFixes(err) || errors.Is(err, transcript.ErrUnsupportedFormat)) {
			return false, x.refuseRebuild()
		}
		// An ordinary handle heals a vanished sidecar by rebuilding, but only
		// from a read that may block for the exclusive lock: a try-lock read
		// answers its caller without waiting, as it always did.
		return !exclusive && !nonblocking && rebuildFixes(err), err
	}
	// A refused fallback rebuild marked this handle's build stale: its
	// memory holds a half-applied scan past the committed counts, and no
	// read — window, changes, or another catch-up — may serve it under the
	// old snapshot length. Refuse everything until refresh adopts the
	// repair's build, the load that clears the mark.
	if x.refusing && x.stale {
		return false, x.refuseRebuild()
	}
	if err := x.reopenSidecars(); err != nil {
		return false, err
	}
	if err := fn(); err != nil {
		// Whatever step met damaged records, this handle's build is unfit:
		// the next extension rebuilds it, and a refusing handle asks for that.
		return false, x.fail(err)
	}
	// The sidecar served an operation, which is what its age measures: a
	// handle still being used keeps its projection's sidecar from looking
	// superseded (see noteSidecarUse).
	x.noteSidecarUse()
	return false, nil
}

// rebuildFixes reports whether a refresh failure describes a sidecar a full
// rebuild can make readable again: no live build, an identity this binary
// cannot adopt, another transcript's file identity, or corruption. I/O errors
// stay ordinary failures.
func rebuildFixes(err error) bool {
	return errors.Is(err, errNoLiveBuild) || errors.Is(err, errIdentityChanged) ||
		errors.Is(err, errAnotherFile) || errors.Is(err, errCorrupt)
}

// healSidecar restores the sidecar a read found gone, running under the
// exclusive lock: it rebuilds the projection from the transcript, which is
// what makes an index reclaimed as superseded readable again by the binary
// that still wanted it. A sidecar that is merely unusable — a projection
// change, another file's identity, corruption — is replaced the same way,
// since a rebuild is what rebuildFixes names for all of them.
func (x *Index) healSidecar() error {
	if x.refusing {
		return x.refuseRebuild()
	}
	info, err := transcript.StatHistory(x.path)
	if err != nil {
		return fmt.Errorf("stat transcript: %w", err)
	}
	return x.rebuild(info.Size(), "")
}

// isNotExist keeps a vanished build classified as no-live-build through
// whatever wrapping a load site added.
func isNotExist(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

// refresh takes up the sidecar as it is on disk: another build reopens,
// and a changed covered state (another handle extended) is adopted.
func (x *Index) refresh() error {
	current, err := os.ReadFile(filepath.Join(x.dir, currentFileName))
	if err != nil {
		_ = x.closeBuild()
		// Only a CURRENT that is not there says no build exists. One that
		// cannot be read is an access problem: keep it ordinary, so a
		// refusing reader reports it as transient instead of a rebuild a
		// permission change cannot fix.
		if os.IsNotExist(err) {
			return errNoLiveBuild
		}
		return fmt.Errorf("read current build: %w", err)
	}
	name := strings.TrimSpace(string(current))
	if !validSidecarName(name) {
		_ = x.closeBuild()
		return fmt.Errorf("%w: current build name %q", errCorrupt, name)
	}
	if name != x.build {
		_ = x.closeBuild()
		if err := x.load(name); err != nil {
			_ = x.closeBuild()
			// A CURRENT naming a build whose files are gone is no live
			// build either — a rebuild recreates them — while other load
			// failures keep their own class.
			if isNotExist(err) {
				return errNoLiveBuild
			}
			return err
		}
		// Stale marks belong to the build they were set on, not to the handle:
		// this build was committed by another handle — a repair or any foreign
		// writer — so the marks naming the abandoned build go with it. The
		// only other clear site is a successful rebuild on this handle, which
		// a refusing handle never performs; without clearing here, a cached
		// refusing handle keeps refusing after its repair commits, each read
		// re-refusing and re-registering, and never converges.
		x.stale = false
		return nil
	}
	if err := x.checkFileIdentity(); err != nil {
		_ = x.closeBuild()
		return err
	}
	m, err := x.readMeta()
	if err != nil {
		_ = x.closeBuild()
		if isNotExist(err) {
			return errNoLiveBuild
		}
		return err
	}
	if !reflect.DeepEqual(m, x.meta) {
		if err := x.adopt(m); err != nil {
			_ = x.closeBuild()
			return err
		}
	}
	return nil
}

func (x *Index) readMeta() (meta, error) {
	var m meta
	data, err := os.ReadFile(filepath.Join(x.dir, x.build, metaFile))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("%w: parse meta.json: %w", errCorrupt, err)
	}
	if m.Format != formatVersion || m.Projection != currentProjection() {
		return m, errIdentityChanged
	}
	return m, nil
}

// adopt takes m as the covered state. The builder's open-turn state is
// restored from records before the next extension.
func (x *Index) adopt(m meta) error {
	updatesName := m.updatesFileName()
	if !validSidecarName(updatesName) {
		return fmt.Errorf("%w: updates file name %q", errCorrupt, updatesName)
	}
	if m.TurnSlotsFile != "" && !validSidecarName(m.TurnSlotsFile) {
		return fmt.Errorf("%w: turn slot file name %q", errCorrupt, m.TurnSlotsFile)
	}
	if err := x.openUpdates(updatesName); err != nil {
		return err
	}
	items, err := x.items.available()
	if err != nil {
		return err
	}
	turns, err := x.turns.available()
	if err != nil {
		return err
	}
	updates, err := x.updates.available()
	if err != nil {
		return err
	}
	if m.Items > items || m.Turns > turns || m.Updates > updates {
		return fmt.Errorf("%w: meta counts records the tables lack", errCorrupt)
	}
	transcriptInfo, err := x.transcript.Stat()
	if err != nil {
		return err
	}
	// Bound every persisted offset/length against the real transcript before
	// readHeader allocates from them: a self-consistent but fabricated or
	// stale-build meta.json (Length itself unchecked) would otherwise pass
	// the header_offset+header_length<=Length inequality and still panic
	// make([]byte, ...) with an enormous or negative HeaderLength.
	if m.Length < 0 || m.Length > transcriptInfo.Size() {
		return fmt.Errorf("%w: length exceeds the transcript", errCorrupt)
	}
	if m.HeaderLength < 0 || m.HeaderOffset < 0 ||
		m.HeaderOffset > m.Length || m.HeaderLength > m.Length-m.HeaderOffset {
		return fmt.Errorf("%w: header_offset/header_length outside the covered transcript", errCorrupt)
	}
	// Bound CommCalls[].persistedPos and LastAssistantPos the same way, before
	// restoreBuilder's reader.entry allocates from them (see writeMeta):
	// otherwise a self-consistent but fabricated meta.json could name a
	// multi-gigabyte length and OOM the process on read.
	if m.PendingCommunicate != (len(m.CommCalls) > 0) {
		return fmt.Errorf("%w: pending_communicate disagrees with comm_calls", errCorrupt)
	}
	for _, c := range m.CommCalls {
		if err := validatePersistedPos(m, c.persistedPos); err != nil {
			return err
		}
	}
	for _, call := range m.LegacyCalls {
		if call.Slot >= m.Items {
			return fmt.Errorf("%w: legacy_calls names an item the records lack", errCorrupt)
		}
	}
	if err := validatePersistedPos(m, m.LastAssistantPos); err != nil {
		return err
	}
	info, err := x.strings.file.Stat()
	if err != nil {
		return err
	}
	if m.StringBytes > uint64(info.Size()) {
		// Taken as it is, the next extension would write other strings where
		// the records name the lost ones.
		return fmt.Errorf("%w: meta counts string bytes the strings file lacks", errCorrupt)
	}
	outlinesInfo, err := x.outlines.file.Stat()
	if err != nil {
		return err
	}
	if m.OutlineBytes > uint64(outlinesInfo.Size()) {
		return fmt.Errorf("%w: meta counts outline bytes the outlines file lacks", errCorrupt)
	}
	x.meta, x.items.n, x.turns.n, x.updates.n, x.strings.n = m, m.Items, m.Turns, m.Updates, uint64(info.Size())
	// The outlines file is append-only, so a crashed extension can leave
	// bytes past the committed count. Adopt only the counted prefix: a later
	// append overwrites the leftovers instead of publishing them.
	x.outlines.n = m.OutlineBytes
	// Reads of an idle handle must go through the OS page cache, never a
	// multi-gigabyte in-memory copy of the outlines file.
	x.outlines.buf, x.outlines.flushed = nil, 0
	x.builderStale = true
	// The records this handle can now see changed without a table.write of its
	// own: another handle extended the sidecar and this one adopted its counts.
	// A derived memo built from the shorter table must not outlive that.
	x.turns.epoch++
	// The adopting handle's buffered copies of the record files end where its
	// own last build left them, below the counts just taken up from another
	// handle's meta: reload them, or every read past that point would slice a
	// buffer that ends short of the records it names. Nothing of this handle's
	// own can be mid-flight here — adopt runs at lock time, before the scan
	// whose writes it would drop.
	if err := x.items.load(); err != nil {
		return err
	}
	if err := x.turns.load(); err != nil {
		return err
	}
	if err := x.strings.load(); err != nil {
		return err
	}
	// The turn-slot file is borrowed from the build, not loaded:
	// a parked handle drops them (see releaseRecordBuffers) and the next read
	// reopens them (see reopenSidecars).
	if err := x.openTurnSlots(m); err != nil {
		return err
	}
	// A record table that loaded past the buffer limit writes through from
	// here on, so the strings its records name must not sit in this handle's
	// buffer. They are fresh from the load — everything the buffer holds is
	// already on the file — so the blob drops straight into write-through.
	if x.items.buf == nil || x.turns.buf == nil {
		if err := x.stopBufferingStrings(); err != nil {
			return err
		}
	}
	if _, err := x.latestExecutionTurnID(); err != nil {
		return fmt.Errorf("%w: invalid latest execution locator: %w", errCorrupt, err)
	}
	return x.readHeader()
}

// load opens build name, which must describe the transcript at path.
func (x *Index) load(name string) error {
	if !validSidecarName(name) {
		return fmt.Errorf("%w: build name %q", errCorrupt, name)
	}
	x.build = name
	if err := x.openFiles(false); err != nil {
		return err
	}
	m, err := x.readMeta()
	if err != nil {
		return err
	}
	info, err := x.transcript.Stat()
	if err != nil {
		return err
	}
	if apptranscript.HistoryIdentity(info) != m.FileIdentity {
		return errAnotherFile
	}
	return x.adopt(m)
}

// extend covers complete lines up to length, rebuilding when the covered
// prefix is no longer the transcript's.
func (x *Index) extend(length int64) error {
	info, err := transcript.StatHistory(x.path)
	if err != nil {
		// A truncated or overwritten plain header also invalidates an
		// already adopted build. Archive damage and I/O errors surface as-is.
		if x.refusing && errors.Is(err, transcript.ErrUnsupportedFormat) {
			return x.refuseRebuild()
		}
		return fmt.Errorf("stat transcript: %w", err)
	}
	length = min(length, info.Size())
	grown, err := x.grownByAppends(info)
	if err != nil {
		return err
	}
	if !grown {
		return x.rebuild(length, "")
	}
	if err := x.repairBuilder(length); err != nil {
		return err
	}
	if length <= x.meta.Length {
		return nil
	}
	// An extension interrupted after writing its records but before
	// committing meta can leave update-log rows past the committed count:
	// truncating them away and re-scanning only up to this call's length
	// assumes the scan will re-derive everything they held. That holds for
	// a row logging a new record's own update (the scan recreates the
	// record itself, so its later update comes back too, or the record
	// stays new and uncommitted either way), but not for a row logging an
	// in-place update to an already-committed record: its slot precedes the
	// committed counts, so truncate never touches it, and the update may
	// already be on disk from an entry this scan does not reach. Collect
	// such rows' offsets before truncating them away, so they can be
	// checked against where the scan below actually lands.
	unsafeOffsets, turnAdvanced, err := x.leftoverUpdatesToCommittedSlots()
	if err != nil {
		return x.fail(err)
	}
	// The leftover-rows rebuild trigger, refused before the truncation and
	// rescan that would serve it: a refusal here writes nothing, where
	// refusing after the scan would leave the tables already truncated. It
	// can refuse where a completed scan would have healed; the repair
	// converges either way.
	if x.refusing && len(unsafeOffsets) > 0 {
		// The same crash discipline as the refused fallback rebuild: the
		// rows prove a writer died mid-update, and the loaded build's
		// committed slots already carry whatever it flushed — a turn
		// completion past the committed snapshot. No read — window,
		// changes, or another catch-up — may serve that memory; refuse
		// everything until refresh adopts the repair's committed build.
		x.stale = true
		return x.refuseRebuild()
	}
	if turnAdvanced {
		// A committed turn summary rewritten in place carries the item count
		// the interrupted extension reached. Replaying those entries would
		// start their ordinals from that advanced count, and stampTurn skips
		// the already-accounted versions, so the replayed items would keep
		// wrong ordinals. Recover the per-turn count from the committed item
		// records instead, which the replay extends from the same place the
		// interrupted extension did.
		counts, err := x.committedItemCountsByTurn()
		if errors.Is(err, errCorrupt) {
			return x.rebuild(length, "")
		}
		if err != nil {
			return err
		}
		x.builder.replayOrdinals = counts
	} else {
		x.builder.replayOrdinals = nil
	}
	// Whatever an extension that did not finish left past the counts goes
	// before this one appends.
	for _, t := range []*table{&x.items, &x.turns, &x.updates} {
		if err := t.truncate(t.n); err != nil {
			return err
		}
	}
	// A committed record that extension rewrote in place names strings it
	// left, and the scan below keeps such a record: then they stay.
	if count := x.meta.StringBytes; count > 0 && len(unsafeOffsets) == 0 && x.strings.n > count {
		if err := x.strings.truncate(count); err != nil {
			return err
		}
	}
	// Outlines never buffer, so an interrupted or refused extension can have
	// written bytes past the committed count. Drop them before this scan
	// appends: the commit below counts only what it publishes.
	if err := x.resetOutlines(); err != nil {
		return err
	}
	if err := x.scan(length); err != nil {
		// The records may hold part of this scan; only a full build is
		// known to be consistent. The transcript still extends the covered
		// prefix when the index only needed the whole file's tool names.
		incarnation := ""
		if errors.Is(err, errRebuild) {
			incarnation = x.meta.Incarnation
		}
		if resetErr := x.resetOutlines(); resetErr != nil {
			return resetErr
		}
		return x.rebuild(length, incarnation)
	}
	// A scan only advances x.meta.Length past a line once that whole line is
	// read and applied, in order, so x.meta.Length landing past one of the
	// offsets collected above proves the entry there was a complete line
	// within this scan's bound and so was fully redone; landing at or before
	// it proves the scan stopped no later than the entry's own start,
	// meaning it never reprocessed it, leaving whatever the truncated row
	// announced already on disk from before this call with nothing left to
	// say so. Rebuild instead of trusting that: it recomputes every record
	// from scratch up to length, so it cannot leave such a leftover behind.
	// The transcript still extends the covered prefix, so the incarnation
	// is kept, as errRebuild's rebuild above does.
	for _, offset := range unsafeOffsets {
		if x.meta.Length <= offset {
			return x.rebuild(length, x.meta.Incarnation)
		}
	}
	// Release the failure counter's call names, as buildNew does at the end of
	// a full build: an extension that kept them would retain one entry per tool
	// call for the handle's whole life. A later extension then resolves only
	// what it sees itself and marks a turn inexact when a name it needs is gone.
	x.builder.failures.Reset()
	x.builder.replayOrdinals = nil
	x.meta.PendingCommunicate = len(x.builder.commCalls) > 0
	if x.meta.PendingCommunicate && !x.builder.lastAssistantKnown {
		// A communicate call is pending with lastAssistantText unknown, and the
		// echo check pendingFlush relies on needs it. Only an adopted build
		// whose own full build never recorded the text gets here; the rebuild
		// records it, so the next extension does not ask again.
		if err := x.resetOutlines(); err != nil {
			return err
		}
		return x.rebuild(length, x.meta.Incarnation)
	}
	// Cutting the update log reads committed records back, and those can be
	// damaged. Nothing else would rebuild them: Open closes a handle that
	// cannot catch up, and its stale mark goes with it.
	if err := x.writeMeta(); !errors.Is(err, errCorrupt) {
		return err
	}
	if err := x.resetOutlines(); err != nil {
		return err
	}
	return x.rebuild(length, "")
}

// repairBuilder brings x.builder up to date with the covered records when
// another handle's extension left it stale: adopt updates the covered
// counts/meta but never touches x.builder, so a caller that consults it
// directly (pendingFlush's commCalls/lastAssistant* state) would otherwise
// see the state from before that extension. restoreBuilder recovers it,
// including a pending communicate call, from the meta fields persisted for
// that purpose (CommCalls/LastAssistant*). A builder that is not stale is
// left untouched, so a caller re-checking the same length repeatedly (a
// pending communicate call outliving several reads, or another handle
// adopting it) costs nothing once repaired: it never mints a new build, so
// it never gives another handle something new to adopt in turn.
func (x *Index) repairBuilder(length int64) error {
	if !x.builderStale {
		return nil
	}
	if err := x.restoreBuilder(); err != nil {
		return x.rebuild(length, "")
	}
	return nil
}

// leftoverUpdatesToCommittedSlots returns the causing Offset of every
// leftover update-log row (past its committed count, the signature of an
// extension that wrote its records but was interrupted before the meta
// commit that would count them) that logs an in-place update to an
// already-committed item or turn record: one whose slot precedes
// items.n/turns.n. Only rows of a kind real code appends (updatedItem,
// updatedTurn) count: garbage bytes written straight to the file (as a test
// fault-injects to simulate leftovers, bypassing logUpdate) decode to
// neither and name no slot at all.
//
// The boolean reports whether any of those rows rewrote a turn summary. Such a
// summary already counts the items the interrupted entries appended, and replay
// cannot recompute their ordinals from the entry alone, so the caller recovers
// each touched turn's committed count from the item records the replay extends.
func (x *Index) leftoverUpdatesToCommittedSlots() ([]int64, bool, error) {
	available, err := x.updates.available()
	if err != nil {
		return nil, false, err
	}
	var offsets []int64
	turnAdvanced := false
	for slot := x.updates.n; slot < available; slot++ {
		buf := make([]byte, x.updates.size)
		if _, err := x.updates.file.ReadAt(buf, int64(slot)*x.updates.size); err != nil {
			return nil, false, fmt.Errorf("%w: read leftover update record: %w", errCorrupt, err)
		}
		row := decodeUpdate(buf)
		var committed uint64
		switch row.Kind {
		case updatedItem:
			committed = x.items.n
		case updatedTurn:
			committed = x.turns.n
		default:
			continue
		}
		if row.Slot < committed {
			offsets = append(offsets, row.Offset)
			if row.Kind == updatedTurn {
				turnAdvanced = true
			}
		}
	}
	return offsets, turnAdvanced, nil
}

// committedItemCountsByTurn counts the committed item records per turn slot,
// zero for a committed turn with no items. A replayed entry's ordinal therefore
// starts where the committed items end, not where an interrupted extension's
// rewritten summary says they end.
func (x *Index) committedItemCountsByTurn() (map[uint32]uint32, error) {
	counts := make(map[uint32]uint32, int(x.turns.n))
	for slot := uint64(0); slot < x.turns.n; slot++ {
		counts[uint32(slot)] = 0
	}
	if x.items.n > 0 {
		buf, err := x.items.read(0, int(x.items.n))
		if err != nil {
			return nil, err
		}
		for slot := uint64(0); slot < x.items.n; slot++ {
			counts[decodeItem(buf[slot*itemRecordSize:]).Turn]++
		}
	}
	return counts, nil
}

// A retained descriptor can outlive a replacement at path. Before serving
// another request or publishing its work, check that it still owns the path.
func (x *Index) checkFileIdentity() error {
	info, err := transcript.StatHistory(x.path)
	if err != nil {
		return fmt.Errorf("stat transcript: %w", err)
	}
	if apptranscript.HistoryIdentity(info) != x.meta.FileIdentity {
		return errAnotherFile
	}
	return nil
}

// grownByAppends reports whether the transcript at path is still the file the
// index covers: the same file, at least as long, with the same bytes before
// the covered end.
func (x *Index) grownByAppends(info os.FileInfo) (bool, error) {
	if x.build == "" || x.stale {
		return false, nil
	}
	if x.transcript == nil || x.meta.FileIdentity == "" || apptranscript.HistoryIdentity(info) != x.meta.FileIdentity || info.Size() < x.meta.Length {
		return false, nil
	}
	sum, err := x.tailSum(x.meta.Length)
	return sum == x.meta.TailSHA256, err
}

func (x *Index) tailSum(end int64) (string, error) {
	start := max(0, end-tailBytes)
	buf := make([]byte, end-start)
	if _, err := x.transcript.ReadAt(buf, start); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:]), nil
}

// restoreBuilder recovers the builder's state from meta and records: the open
// legacy group's calls, and the new-format turns that can still take entries.
func (x *Index) restoreBuilder() error {
	b := newBuilder(x)
	b.grouper = apptranscript.TurnGrouper{Open: x.meta.Open, TurnID: x.meta.OpenTurnID}
	restoreDeferredState(&b, x.meta, ^uint64(0))
	b.legacyCalls = slices.Clone(x.meta.LegacyCalls)
	if x.meta.Open {
		b.turnSlot = x.meta.TurnSlot
		// The open legacy group's items are the newest records: any
		// new-format entry would have closed it.
		for slot := x.items.n; slot > 0; slot-- {
			buf, err := x.items.read(slot-1, 1)
			if err != nil {
				return err
			}
			record := decodeItem(buf)
			if uint64(record.Turn) != b.turnSlot {
				break
			}
			if record.Call.Len > 0 {
				call, err := x.strings.text(record.Call)
				if err != nil {
					return err
				}
				b.calls[call] = slot - 1
			}
		}
	}
	if err := b.restoreOpenTurns(); err != nil {
		return err
	}
	x.builder = b
	x.builderStale = false
	return nil
}

// restoreDeferredState rebuilds the builder's deferred-communicate and sticky
// last-assistant state from persisted meta — the shared mapping an adopted
// build's restoreBuilder and a cut reconstruction's derived view both need,
// so a future persisted field cannot be restored in one place and missed in
// the other. below is the first entry ordinal the restored state may not
// name; ^uint64(0) keeps every persisted call.
func restoreDeferredState(b *builder, m meta, below uint64) {
	for _, c := range m.CommCalls {
		if c.Ordinal < below {
			b.commCalls[c.ID] = commState{rawArgs: c.RawArgs, pos: c.contributor(), turnID: c.TurnID, authorship: c.Authorship.Clone()}
		}
	}
	b.lastAssistantText, b.lastAssistantTurnID, b.lastAssistantKnown = m.LastAssistantText, m.LastAssistantTurnID, m.LastAssistantKnown
	b.lastAssistantPos = m.LastAssistantPos.contributor()
}

// restoreOpenTurns fills the open map from the summaries: every open
// execution, the latest gap turn and the prelude.
func (b *builder) restoreOpenTurns() error {
	const chunk = 256
	var open []uint64
	gap, prelude := -1, -1
	for start := uint64(0); start < b.x.turns.n; start += chunk {
		count := min(chunk, b.x.turns.n-start)
		buf, err := b.x.turns.read(start, int(count))
		if err != nil {
			return err
		}
		for i := range count {
			record := decodeTurn(buf[i*turnRecordSize:])
			switch {
			case record.Kind == turnKindExecution && record.Status == statusOpen:
				open = append(open, start+i)
			case record.Kind == turnKindGap:
				gap = int(start + i)
			case record.Kind == turnKindPrelude:
				prelude = int(start + i)
			}
		}
	}
	for _, slot := range []int{gap, prelude} {
		if slot >= 0 {
			open = append(open, uint64(slot))
		}
	}
	for _, slot := range open {
		buf, err := b.x.turns.read(slot, 1)
		if err != nil {
			return err
		}
		id, err := b.x.strings.text(decodeTurn(buf).ID)
		if err != nil {
			return err
		}
		b.open[id] = slot
		if gap >= 0 && slot == uint64(gap) {
			b.gap = id
		}
	}
	return nil
}

func (x *Index) readHeader() error {
	x.prelude = nil
	if x.meta.HeaderLength == 0 {
		return nil
	}
	line := make([]byte, x.meta.HeaderLength)
	if _, err := x.transcript.ReadAt(line, x.meta.HeaderOffset); err != nil {
		return err
	}
	header, err := transcript.DecodeHeader(bytes.TrimSpace(line))
	if err != nil {
		// A header the stored offsets cannot decode is sidecar corruption —
		// a rebuild recomputes them from the transcript — while the ReadAt
		// above stays the transcript I/O it is. Without the classification a
		// self-consistent but corrupt header_length fails every read as an
		// ordinary error no rebuild trigger ever answers.
		return fmt.Errorf("%w: decode stored header: %w", errCorrupt, err)
	}
	// A fork that starts with an empty header saved the prompt it rendered to
	// the meta beside the transcript; the prelude is computed once here, at
	// open, from both.
	launchPrompt := ""
	if strings.TrimSpace(header.SystemPrompt) == "" {
		launchPrompt = schema.LaunchSystemPromptBesideTranscript(x.path)
	}
	x.prelude = apptranscript.PreludeTurn(header, launchPrompt)
	return nil
}

// rebuild indexes the transcript from its start into a new build, then makes
// it the live one. incarnation carries the covered records' incarnation over
// when the transcript still extends them; "" mints a new one. A build that
// fails is removed, and the live build stays as it was.
func (x *Index) rebuild(length int64, incarnation string) error {
	if x.refusing {
		// The caller may have partially applied state before falling back
		// here — an append scan interrupted mid-entry leaves items past the
		// committed meta with the in-memory counts advanced. The refusal
		// answers this call, but that state must never be trusted by a
		// later append: its truncate-to-count would keep the half-applied
		// rows and replay the entry into duplicate positions. Mark the
		// build stale so every later attempt takes this same refusing
		// rebuild until the repair's build lands; refresh clears the mark
		// with the load that replaces the abandoned one.
		x.stale = true
		return x.refuseRebuild()
	}
	err := x.buildNew(length, incarnation)
	if err != nil && x.build != "" {
		failed := filepath.Join(x.dir, x.build)
		err = errors.Join(err, x.closeBuild(), os.RemoveAll(failed))
	}
	return err
}

// refuseRebuild answers a refusing handle's rebuild trigger: the
// ErrRebuildRequired refusal carrying the refused build's name and the
// ordinal of the last entry it had recorded. Read off the disk at refusal
// time — the meta.json the atomic rename published, the only source left
// after a failed adoption discarded the parsed copy — so the values are
// tear-safe and hold the committed count even when a discarded mid-scan had
// advanced the in-memory one. Zero entries and an empty name when there is
// no live build.
func (x *Index) refuseRebuild() error {
	last := uint64(0)
	build, err := liveBuildName(x.dir)
	if err == nil && build != "" && validSidecarName(build) {
		if data, err := os.ReadFile(filepath.Join(x.dir, build, metaFile)); err == nil {
			var m meta
			if json.Unmarshal(data, &m) == nil && m.Entries > 0 {
				last = m.Entries - 1
			}
		}
	}
	return &RebuildRequiredError{LastEntry: last, Build: build}
}

// liveBuildName reads the sidecar's committed build name: empty when no
// CURRENT exists — no live build — and the ordinary read error otherwise, so
// callers can tell "nothing is committed" from "the pointer cannot be read".
func liveBuildName(dir string) (string, error) {
	current, err := os.ReadFile(filepath.Join(dir, currentFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read current build: %w", err)
	}
	return string(bytes.TrimSpace(current)), nil
}

func (x *Index) buildNew(length int64, incarnation string) error {
	previousIdentity := x.meta.FileIdentity
	if err := x.closeBuild(); err != nil {
		return err
	}
	name, err := randomName()
	if err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(x.dir, name), 0o755); err != nil {
		return fmt.Errorf("create transcript index build: %w", err)
	}
	x.build = name
	if err := x.openFiles(true); err != nil {
		return err
	}
	info, err := x.transcript.Stat()
	if err != nil {
		return err
	}
	identity := apptranscript.HistoryIdentity(info)
	if incarnation == "" || identity != previousIdentity {
		if incarnation, err = randomName(); err != nil {
			return err
		}
	}
	length = min(length, info.Size())
	x.meta = meta{Format: formatVersion, Projection: currentProjection(), Incarnation: incarnation, FileIdentity: identity}
	x.prelude = nil
	x.stale, x.builderStale = false, false
	x.builder = newBuilder(x)
	x.builder.global = map[string]string{}
	// A build from the first entry knows the sticky text: none yet.
	x.builder.lastAssistantKnown = true
	x.rebuilds++
	if err := x.scan(length); err != nil {
		return err
	}
	if err := x.buildTurnSlots(); err != nil {
		return err
	}
	// Only the open turn's names are kept past a build: memory stays bounded
	// by the open turn, and errRebuild covers the rest.
	x.builder.global = nil
	// The failure counter's call names follow the same rule: released at the
	// end of the build, so a long-lived index does not retain one entry per
	// tool call. A later extension resolves only the calls it sees itself and
	// marks a turn's count inexact when a nameless result's call is gone.
	x.builder.failures.Reset()
	x.meta.PendingCommunicate = len(x.builder.commCalls) > 0
	// Read before the commit: only candidates known now are covered by the
	// durability the commit below establishes.
	pruneCandidates := x.supersededPruneCandidates()
	// The kill seam lives inside writeMeta, after the record flushes: killing
	// here instead would exit before anything reached the files.
	if err := x.writeMeta(); err != nil {
		return err
	}
	// A rebuild is the one commit that lets another sidecar be reclaimed (see
	// pruneSupersededSidecars), so this build and the pointer naming it are
	// made durable first: a crash after the prune must leave a complete build
	// behind, not an empty sidecar and a reclaimed one. Extensions keep the
	// derived-data rule and skip the fsyncs — they reclaim nothing.
	if err := x.syncBuild(); err != nil {
		return err
	}
	if err := x.checkFileIdentity(); err != nil {
		return err
	}
	if err := writeFileDurably(filepath.Join(x.dir, currentFileName), []byte(name+"\n")); err != nil {
		return err
	}
	x.removeOtherBuilds()
	x.pruneSupersededSidecars(pruneCandidates)
	return nil
}

func (x *Index) removeOtherBuilds() {
	entries, err := os.ReadDir(x.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != x.build {
			_ = os.RemoveAll(filepath.Join(x.dir, entry.Name()))
		}
	}
}

// scan covers the recorded lines from the covered end up to length: the
// complete ones, without those of a compaction commit a crash cut short, which
// the next resume takes out of the file.
func (x *Index) scan(length int64) error {
	if length <= x.meta.Length {
		return nil
	}
	length, err := transcript.SettledLength(x.transcript, length)
	if err != nil {
		return err
	}
	if length <= x.meta.Length {
		return nil
	}
	// Size the reader to the unread section, not a fixed 1 MiB: a small
	// catch-up would otherwise pay a megabyte of scratch for a few bytes.
	// Keep a small floor so ReadLine's fragment accumulation still gets a
	// reasonable first read, and the existing 1 MiB ceiling. Clamp in int64
	// before the conversion to int.
	unread := length - x.meta.Length
	bufSize := max(min(unread, 1<<20), 4<<10)
	reader := bufio.NewReaderSize(io.NewSectionReader(x.transcript, x.meta.Length, unread), int(bufSize))
	offset := x.meta.Length
	// One buffer for the whole scan: every line's own allocation would otherwise
	// be paid per entry, which a cold rebuild pays for the entire transcript.
	var lines transcript.LineBuffer
	for {
		line, complete, n, err := lines.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			return err
		}
		if !complete {
			break
		}
		start := offset
		offset += n
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			x.meta.Length = offset
			continue
		}
		if x.meta.HeaderLength == 0 {
			if _, err := transcript.DecodeHeader(trimmed); err != nil {
				return fmt.Errorf("parse transcript header: %w", err)
			}
			x.meta.HeaderOffset, x.meta.HeaderLength = start, int64(len(line))
			if err := x.readHeader(); err != nil {
				return err
			}
		} else {
			entry, err := transcript.DecodeEntry(trimmed)
			if err != nil {
				// A line that does not decode never will: it is quarantined
				// as one visible item, and the history goes on past it.
				err = x.builder.quarantine(x.meta.Entries, start, uint32(len(line)))
			} else {
				err = x.builder.apply(x.meta.Entries, start, uint32(len(line)), &entry.Turn)
			}
			if err != nil {
				return &EntryError{Ordinal: x.meta.Entries, Err: err}
			}
			x.meta.Entries++
		}
		x.meta.Length = offset
	}
	return nil
}

// validSidecarName reports whether a persisted name from CURRENT or
// meta.json is one clean path component. These names are joined into sidecar
// paths, so a separator, volume, "." or ".." would let a writer of the
// sidecar directory redirect opens outside the build being read.
func validSidecarName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, "/\\\x00") &&
		filepath.Base(name) == name && filepath.VolumeName(name) == ""
}

// updatesFileName is the update log file m names.
func (m meta) updatesFileName() string {
	if m.UpdatesFile == "" {
		return updatesFile
	}
	return m.UpdatesFile
}

// openUpdates makes name the open update log file, if it is not already.
func (x *Index) openUpdates(name string) error {
	if x.updates.file != nil && x.updatesName == name {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(x.dir, x.build, name), os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if x.updates.file != nil {
		_ = x.updates.file.Close()
	}
	x.updates.file, x.updates.size, x.updatesName = f, updateRecordSize, name
	return nil
}

// cutUpdateLog keeps only the newest updateLogRecords of an update log that
// has grown past twice as many: it writes them to a new file, which the next
// meta names. The old file stays until that meta is written (writeMeta), so
// a crash before it leaves the old log in force; a file no meta names is
// removed at the next cut.
func (x *Index) cutUpdateLog() (old string, err error) {
	keep := uint64(updateLogRecords)
	if x.updates.n <= 2*keep {
		return "", nil
	}
	drop := x.updates.n - keep
	last, err := x.updates.read(drop-1, 1)
	if err != nil {
		return "", err
	}
	kept, err := x.updates.read(drop, int(keep))
	if err != nil {
		return "", err
	}
	name, err := randomName()
	if err != nil {
		return "", err
	}
	name = updatesFile + "." + name
	f, err := os.OpenFile(filepath.Join(x.dir, x.build, name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create transcript index update log: %w", err)
	}
	if _, err := f.Write(kept); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("write transcript index update log: %w", err)
	}
	old = x.updatesName
	_ = x.updates.file.Close()
	x.updates.file, x.updates.n, x.updatesName = f, keep, name
	x.meta.UpdatesFile = name
	x.meta.UpdatesFrom = max(x.meta.UpdatesFrom, decodeUpdate(last).Offset+1)
	return old, nil
}

// removeOtherUpdateLogs deletes every update log file in the build but the
// live one.
func (x *Index) removeOtherUpdateLogs() {
	entries, err := os.ReadDir(filepath.Join(x.dir, x.build))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if name := entry.Name(); (name == updatesFile || strings.HasPrefix(name, updatesFile+".")) && name != x.updatesName {
			_ = os.Remove(filepath.Join(x.dir, x.build, name))
		}
	}
}

// writeMeta publishes the covered state, after the records it counts,
// cutting the update log first when it has grown past its bound. A meta that
// fails to publish a cut leaves the index to rebuild.
func (x *Index) writeMeta() error {
	// The strings the buffered records reference flush before the records
	// that name them, and the records before the meta that counts them — all
	// after the update log's rows, which never buffer: a recovery replays an
	// entry only while the record on disk is older than it, so a record must
	// never reach the file naming a string the files cannot answer yet.
	if err := x.strings.flush(); err != nil {
		return err
	}
	// Outlines flush with the strings they sit beside: both are referenced
	// by item records that must never reach the file ahead of their bytes.
	if err := x.outlines.flush(); err != nil {
		return err
	}
	if testKillBetweenFlushes != nil {
		if err := testKillBetweenFlushes(); err != nil {
			return err
		}
	}
	for _, t := range []*table{&x.items, &x.turns} {
		if err := t.flush(); err != nil {
			return err
		}
	}
	// The turn-slot table takes up the same boundary and the same rule: it
	// names only records the commit below counts.
	if x.turnSlots == nil && x.turns.n > 0 {
		if err := x.buildTurnSlots(); err != nil {
			return err
		}
	}
	if err := x.extendTurnSlots(x.turnSlotsNamed); err != nil {
		return err
	}
	if testKillAfterRecordWrites != nil {
		if err := testKillAfterRecordWrites(); err != nil {
			return err
		}
	}
	cut, err := x.cutUpdateLog()
	if err != nil {
		return err
	}
	if err := x.publishMeta(); err != nil {
		if cut != "" {
			x.stale = true
		}
		return err
	}
	if cut != "" {
		x.removeOtherUpdateLogs()
	}
	return nil
}

// resetOutlines drops outline bytes past the committed count. The outlines
// file is append-only and never buffered (see openFiles), so an extension
// that writes outlines and then refuses or fails leaves them on disk with no
// record counting them; truncating restores the committed prefix without
// rewriting it.
func (x *Index) resetOutlines() error {
	if !x.outlinesEnabled || x.outlines.file == nil {
		return nil
	}
	if err := x.outlines.file.Truncate(int64(x.meta.OutlineBytes)); err != nil {
		return fmt.Errorf("truncate index outlines: %w", err)
	}
	x.outlines.n = x.meta.OutlineBytes
	x.outlines.buf, x.outlines.flushed = nil, 0
	return nil
}

// stopBufferingStrings puts the strings blob into write-through, flushing
// what it holds first: a record table in write-through can land a record
// naming a string that is still only buffered, and once the record is out no
// flush ordering can recover. Runs when a record table stops buffering, at
// adopt or at its own limit flip.
func (x *Index) stopBufferingStrings() error {
	if err := x.strings.flush(); err != nil {
		return err
	}
	x.strings.buf, x.strings.flushed = nil, 0
	if err := x.outlines.flush(); err != nil {
		return err
	}
	x.outlines.buf, x.outlines.flushed = nil, 0
	return nil
}

// publishMeta writes the covered state.
func (x *Index) publishMeta() error {
	if _, err := x.latestExecutionTurnID(); err != nil {
		return fmt.Errorf("publish invalid latest execution locator: %w", err)
	}
	sum, err := x.tailSum(x.meta.Length)
	if err != nil {
		return err
	}
	b := &x.builder
	x.meta.TailSHA256 = sum
	x.meta.Items, x.meta.Turns, x.meta.Updates = x.items.n, x.turns.n, x.updates.n
	x.meta.OutlineBytes, x.meta.StringBytes = x.outlines.n, x.strings.n
	if x.turnSlots != nil {
		x.meta.TurnSlotsFile, x.meta.TurnSlotsCapacity = x.turnSlots.name, x.turnSlots.capacity
	}
	x.meta.Open, x.meta.OpenTurnID = b.grouper.Open, b.grouper.TurnID
	x.meta.TurnSlot = b.turnSlot
	x.meta.CommCalls = persistCommCalls(b.commCalls)
	x.meta.LegacyCalls = slices.Clone(b.legacyCalls)
	x.meta.LastAssistantText, x.meta.LastAssistantTurnID, x.meta.LastAssistantKnown = b.lastAssistantText, b.lastAssistantTurnID, b.lastAssistantKnown
	x.meta.LastAssistantPos = posOf(b.lastAssistantPos)
	data, err := json.Marshal(x.meta)
	if err != nil {
		return err
	}
	if err := x.checkFileIdentity(); err != nil {
		return err
	}
	if err := writeFileAtomically(filepath.Join(x.dir, x.build, metaFile), data); err != nil {
		return err
	}
	x.removeOtherTurnSlotTables()
	return nil
}

// persistCommCalls converts the builder's open communicate calls to their
// persisted form (see meta.CommCalls), sorted by call id for a stable
// meta.json across writes of the same state.
func persistCommCalls(m map[string]commState) []persistedCommCall {
	if len(m) == 0 {
		return nil
	}
	list := make([]persistedCommCall, 0, len(m))
	for id, state := range m {
		list = append(list, persistedCommCall{ID: id, RawArgs: state.rawArgs, persistedPos: posOf(state.pos), TurnID: state.turnID, Authorship: state.authorship.Clone()})
	}
	slices.SortFunc(list, func(a, b persistedCommCall) int { return cmp.Compare(a.ID, b.ID) })
	return list
}

// writeFileAtomically replaces path by rename. There is no fsync: the index is
// derived, and whatever a crash loses rebuilds or replays.
func writeFileAtomically(path string, data []byte) error {
	if err := fsatomic.WriteWithoutSync(path, data, 0o600); err != nil {
		return fmt.Errorf("publish transcript index: %w", err)
	}
	return nil
}

// writeFileDurably replaces path by rename and syncs the parent directory, so
// the file survives a crash. A sidecar is derived data and rebuilds from the
// transcript, so this is used only where something else is about to be deleted
// on the strength of it: reclaiming a superseded sidecar must not be the reason
// the only remaining index disappears with the power.
//
// Once this returns the new contents survive a crash, which is the durability
// anchor the pruner needs — the same guarantee fsatomic.Write gives the job
// store's durable_sha256 record of its own output (*agent/internal/jobstore*,
// see writeOutputMetaFileFsSyncDir), and the same helper it is built on.
func writeFileDurably(path string, data []byte) error {
	if err := fsatomic.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("publish transcript index durably: %w", err)
	}
	return nil
}

// syncBuild makes the live build's files durable: every record file is fsynced
// and the build's directory is synced so their names reach the disk. A rebuild
// runs it before it claims the build is durable, so a crash after that point
// finds a complete build rather than an empty one.
func (x *Index) syncBuild() error {
	if x.build == "" {
		return nil
	}
	for _, f := range []recordFile{x.items.file, x.turns.file, x.updates.file, x.strings.file, x.outlines.file, x.turnSlotsFile()} {
		if f == nil {
			continue
		}
		if err := f.Sync(); err != nil && !fsatomic.SyncUnsupported(err) {
			return fmt.Errorf("sync transcript index build: %w", err)
		}
	}
	return fsatomic.SyncDir(filepath.Join(x.dir, x.build))
}

func (x *Index) openFiles(create bool) error {
	var err error
	if x.transcript, err = transcript.OpenHistory(x.path); err != nil {
		return fmt.Errorf("open transcript: %w", err)
	}
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	open := func(name string) (recordFile, error) {
		f, err := os.OpenFile(filepath.Join(x.dir, x.build, name), flags, 0o600)
		if err != nil {
			return nil, err
		}
		return f, nil
	}
	if x.items.file, err = open(itemsFile); err != nil {
		return err
	}
	x.items.size = itemRecordSize
	if x.turns.file, err = open(turnsFile); err != nil {
		return err
	}
	x.turns.size = turnRecordSize
	// The strings the records name stop buffering the moment a record table
	// does (see stopBufferingStrings), so a limit flip mid-extension cannot
	// leave buffered strings behind write-through records.
	x.items.onWriteThrough = x.stopBufferingStrings
	x.turns.onWriteThrough = x.stopBufferingStrings
	x.items.blank = func(record []byte) bool { return decodeItem(record).Entry == 0 }
	x.turns.blank = func(record []byte) bool { return decodeTurn(record).ID.Len == 0 }
	x.updates.blank = func(record []byte) bool { return decodeUpdate(record).Kind == 0 }
	if create {
		if x.updates.file, err = open(updatesFile); err != nil {
			return err
		}
		x.updates.size, x.updatesName = updateRecordSize, updatesFile
	}
	x.strings.file, err = open(stringsFile)
	if err != nil {
		return err
	}
	x.outlines.file, err = open(outlinesFile)
	if err != nil {
		return err
	}
	x.outlines.buf, x.outlines.flushed = nil, 0
	x.outlinesEnabled = true
	// The record files buffer their content in memory (see table and blob):
	// a build's appends and in-place rewrites become memcpys, flushed once
	// before the meta that counts them publishes. The update log does not:
	// its rows are the crash evidence a recovery must find on disk.
	if err := x.items.load(); err != nil {
		return err
	}
	if err := x.turns.load(); err != nil {
		return err
	}
	if err := x.strings.load(); err != nil {
		return err
	}
	return nil
}

// closeBuild drops the open build and its view of the transcript.
func (x *Index) closeBuild() error {
	var errs []error
	if x.transcript != nil {
		errs = append(errs, x.transcript.Close())
		x.transcript = nil
	}
	x.closeTurnSlots()
	for _, f := range []*recordFile{&x.items.file, &x.turns.file, &x.updates.file, &x.strings.file, &x.outlines.file} {
		if *f != nil {
			errs = append(errs, (*f).Close())
			*f = nil
		}
	}
	x.build = ""
	x.updatesName = ""
	// A cached cut view borrows this build's strings handle; keep none of it.
	x.cutView, x.cutLength = nil, 0
	x.meta = meta{}
	x.prelude = nil
	x.items.n, x.turns.n, x.updates.n, x.strings.n, x.outlines.n = 0, 0, 0, 0, 0
	// The table is empty now; a memo built from the previous records describes
	// a build that no longer exists.
	x.turns.epoch++
	x.items.buf, x.turns.buf, x.strings.buf = nil, nil, nil
	return errors.Join(errs...)
}

// releaseRecordBuffers drops the in-memory record buffers an open loaded:
// they exist for active builds and extensions — appends and in-place
// rewrites become memcpys — and a handle parked in a cache must not keep
// whole record files resident, or browsing large histories changes the
// cache's memory bound from handles and headers to complete sidecars (one
// recordBufferLimit file per table, three tables, times the cache's
// capacity). Reads fall back to the file, and a later extension writes
// through — the pre-buffering behavior. Only call this where no other
// operation can hold the index: the cache's Release at zero references,
// whose lock excludes every Acquire while it runs.
func (x *Index) releaseRecordBuffers() {
	transcript.ReleaseArchiveBuffers(x.transcript)
	x.items.buf, x.items.flushed = nil, 0
	x.turns.buf, x.turns.flushed = nil, 0
	x.strings.buf, x.strings.flushed = nil, 0
	// The sidecars are held to the same rule: idle retention is the memory the
	// cache's capacity bound was never meant to carry.
	x.closeTurnSlots()
	// A cached cut view borrows the slot table, so it goes with it.
	x.cutView, x.cutLength = nil, 0
}

// reopenSidecars reopens the sidecar files an idle handle dropped, so a read
// after a parked period answers from them instead of scanning. refresh adopts
// only a changed covered state, so without this a handle that was released and
// re-acquired would read as a tableless view for the rest of its life.
func (x *Index) reopenSidecars() error {
	if x.readView || x.build == "" {
		return nil
	}
	if x.turnSlots == nil {
		if err := x.openTurnSlots(x.meta); err != nil {
			return err
		}
	}
	return nil
}

func randomName() (string, error) {
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

// HoldSidecarLockForTest takes the sidecar directory's exclusive lock and
// holds it until the returned release runs, so a test can stand for the
// writer or repair whose hold a refusing handle must answer without
// blocking. Test seam only.
func HoldSidecarLockForTest(dir string) (func(), error) {
	lock, err := os.OpenFile(filepath.Join(dir, lockFileName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(lock, true); err != nil {
		_ = lock.Close()
		return nil, err
	}
	return func() {
		_ = unlockFile(lock)
		_ = lock.Close()
	}, nil
}
