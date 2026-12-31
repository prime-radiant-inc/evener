package hubcore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/afero"
	"golang.org/x/text/unicode/norm"
	_ "modernc.org/sqlite" // registers the "sqlite" driver for database/sql
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/identifier"
)

// PastEntry is one indexed past session: its resident row plus the state-dir
// root that locates the session's meta.json for a detail read. The full
// metadata is never retained; PastEntry.MetaFor loads it per request.
type PastEntry struct {
	// The ordered snapshot, ID lookup and file-identity memo share a single
	// immutable row. An update replaces the entry, never the row's fields.
	row      *PastRow
	StateDir string            // the project's state-dir root (parent of `sessions/`)
	promptID [sha256.Size]byte // distinguish prompt tails even when a publisher skips its turn
	derived  *schema.SessionMeta
}

// NewDerivedPastEntry builds the entry of a session whose own metadata file
// cannot be read, from metadata another record proves. It serves the read that
// made it: it is never indexed, and nothing acts on the session through it.
func NewDerivedPastEntry(meta schema.SessionMeta, stateDir string) PastEntry {
	entry := NewPastEntryFromMeta(meta, stateDir)
	entry.derived = &meta
	return entry
}

// Derived reports an entry whose metadata was not read from the session's own
// file, so what it leaves empty is unknown rather than unset.
func (e PastEntry) Derived() bool { return e.derived != nil }

// NewPastEntryFromMeta builds an entry from a session's full metadata. A caller
// that already holds a meta the index has not folded (a session found by an
// unindexed disk probe) needs the same entry shape the index serves.
func NewPastEntryFromMeta(meta schema.SessionMeta, stateDir string) PastEntry {
	return PastEntry{row: rowFromMeta(meta), StateDir: stateDir, promptID: sha256.Sum256([]byte(meta.OriginalPrompt))}
}

// PastIndex globs `<projectsRoot>/<project-id>/sessions/*.meta.json` style paths
// (state_glob points at the projects-root pattern with a trailing wildcard).
// All rows are kept in memory; rebuild is lazy or scheduled.
type PastIndex struct {
	stateGlob string
	dbPath    string
	openDB    func(string, string) (*sql.DB, error)

	// fs mediates the directory-scaffolding, chmod, and sessions-dir scan
	// filesystem ops. It defaults to afero.NewOsFs() (identical to direct os
	// calls). NOTE: the SQLite FTS index (sql.Open on dbPath) opens the file on
	// the real OS filesystem directly and does NOT route through fs — injecting
	// a non-OS filesystem redirects only the surrounding dir/chmod/readdir ops,
	// not the database itself.
	fs afero.Fs

	mu   sync.RWMutex
	all  []PastEntry // sorted by the Hub session ordering contract
	byID map[string]PastEntry
	// fts records that the mirror currently stands for the resident rows: a
	// write committed and no newer edit has superseded it. A write in flight,
	// a failed write, and a fresh process all clear it, so reads answer from
	// the resident rows instead of waiting on the mirror.
	fts bool
	// gen is a monotonic generation bumped under mu by every index-mutating
	// swap (Rebuild, UpdateMeta, foldOne, SeedForTest). A publisher captures the
	// generation of the snapshot it built and abandons its (FTS + fingerprint)
	// write once a newer mutation has superseded it, so an older snapshot can
	// never clobber a fresher one's mirror or lock the mirror into stale data.
	gen uint64
	// ftsGen records that a mirror write has committed a baseline at some
	// point, which a later write extends as a delta. It is left alone by a
	// failed or in-flight write, so it answers "has this mirror ever been
	// built" where fts answers "is it current". A process that has never
	// written one (see RebuildResident) must rewrite the mirror whole, which
	// belongs to the publisher, not to a read.
	ftsGen uint64
	// rebuildGen is bumped only by Rebuild's swap. Find captures it before
	// probing so foldOne does not re-insert a probe when a Rebuild completed in
	// the meantime and did not find the session — the deletion won, and folding
	// the stale probe would resurrect it.
	rebuildGen uint64
	// idGen is a per-session mutation generation, bumped under mu by every
	// operation that changes one id's indexed row: a fold or update that inserts
	// or replaces it, and an eviction — including a confirmed-absence eviction of
	// an id that is not currently indexed, which must still fence that id's
	// in-flight probe. Find captures an id's generation before probing, and evict
	// and foldOne each act only while it is unchanged, so a fold of a session
	// cannot be clobbered by a miss-eviction of that same session and, because it
	// is keyed by id, an eviction of an unrelated session cannot invalidate a
	// fold of another. Whole-index replacement is covered separately by
	// rebuildGen.
	idGen map[string]uint64
	// probePins counts in-flight Find probes per id. It lets unpinProbe drop an
	// id's generation entry only once no probe can still compare against it,
	// keeping idGen bounded by the live index plus active probes rather than
	// growing without bound on every confirmed miss for a nonexistent id.
	probePins map[string]int

	// ftsMu serializes every write to the SQLite FTS mirror so an incremental
	// publish's delta is applied against exactly the snapshot the previous
	// publish left (tracked in published). Serializing here keeps concurrent
	// writers from interleaving table writes; the generation check, not the lock
	// order, decides which snapshot wins (see publishFTS).
	ftsMu sync.Mutex
	// published is the snapshot the FTS mirror currently reflects, or nil when
	// the mirror is absent, unknown, or stale. Guarded by ftsMu; only touched
	// inside publishFTS.
	published []PastEntry
	ftsRowIDs []int64                      // under ftsMu, SQLite rowids in published order
	promptIDs map[string][sha256.Size]byte // under ftsMu, only prompts resolved differently from published
	// ftsOwner is this PastIndex instance's random identity and ftsSeq counts
	// its successful FTS writes; lastSeq is the seq of the most recent one.
	// Together (owner, seq) is the baseline token stored in the dedicated
	// past_sessions_fts_state row: a delta accepts the table only when it
	// carries exactly (ftsOwner, lastSeq), so a restored or foreign index.db —
	// even one with the same row count, or a backup from an earlier run of this
	// binary or another instance, whose owner differs — is detected as stale,
	// while a same-instance restore at the exact last write is identical
	// content and harmless. The token lives in its own table: the FTS mirror
	// has its own file, separate from the durable index.db written by the
	// archive/favorite/pin stores, and the fleet-view migration reserves
	// PRAGMA user_version for schema versioning (see sqlite_dsn.go). Guarded
	// by ftsMu.
	ftsOwner int64
	ftsSeq   int64
	lastSeq  int64

	// readHandle_ is the index's process-lifetime read connection, created by
	// the first FTS read and reused by every later one, so a search pays the
	// connect and the DSN pragmas once per process instead of once per search.
	// Publications do not use it: writeFTSTx opens its own IMMEDIATE connection
	// so a concurrent sibling-store commit cannot fail its write upgrade.
	// The trailing underscore leaves the name readHandle to the accessor.
	readHandle_ keeperHandle

	// skipped maps every path the last Rebuild refused to index to the reason
	// it was refused, so the next Rebuild can report only what is newly
	// unindexable (see reportSkips).
	skipped map[string]string
	// covered reports whether the most recent completed Rebuild replaced the
	// index with a scan that reached every project and skipped nothing (see
	// RebuildCoveredTree). False until the first Rebuild and after any rebuild
	// that swapped nothing or left an entry out, so a caller gating work on a
	// disk digest can tell "the index matches the tree" from "the index is
	// missing something the next scan has to retry".
	covered bool

	// hook, armed via SetOnRootChange, is fired by a publish only when a
	// root's shown fields change or the set of subagents changes (see
	// rootFingerprint).
	hook onChangeHook
	// rootFingerprint is the rootFingerprint hash from the most recent publish,
	// gating onRootChange against no-op rebuilds and non-root writes.
	rootFingerprint uint64
	// metaIdentities memoizes each indexed session meta's decode under the
	// file identity read after it (see scanAll). A rebuild reuses an entry only
	// while the listing's FileInfo matches that identity under sameStat, so an
	// unchanged tree derives every row from disk without decoding anything.
	// Rebuilt by every scan and swapped in with the index; guarded by mu.
	metaIdentities map[pastMetaKey]pastMetaIdentity
	// afterFindProbe, when non-nil, runs in Find after a miss's probe and before
	// foldOne folds the row. Instance-scoped test seam for interleaving a
	// concurrent writer that indexes a newer row first; nil in production.
	afterFindProbe func()
	// afterFindCacheMiss, when non-nil, runs in Find after its top-level
	// findCached miss and before the first probe. Instance-scoped test seam for
	// interleaving a Rebuild swap in that window; nil in production.
	afterFindCacheMiss func()
	// beforeRebuildSwap, when non-nil, runs after Rebuild's unlocked disk scan
	// and before it takes the lock to swap. Instance-scoped test seam for
	// interleaving a mutation with a scan that predates it; nil in production.
	beforeRebuildSwap func()
	// searchProbe, when non-nil, observes each Search call's limit and offset.
	// Instance-scoped test seam so a caller can pin that its fetch stays
	// bounded however the index grows; nil in production.
	searchProbe func(limit, offset int)
	// residentProbe, when non-nil, observes each resident substring comparison
	// a search path runs. Instance-scoped test seam so a caller can pin that a
	// healthy mirror answer runs none and a short-term query still runs them;
	// nil in production.
	residentProbe func()

	// rootIndex caches RootIndex's build for generation rootIndexGen. Guarded
	// by mu.
	rootIndex    *RootIndex
	rootIndexGen uint64
}

// NewPastIndex returns a PastIndex configured to glob projectGlob.
//
// projectGlob is a shell-style glob like
// "/Users/jesse/.local/state/evener/projects/*"
// — each match is treated as a state-dir root containing a `sessions/`
// subdirectory of meta files.
func NewPastIndex(projectGlob string) *PastIndex {
	return &PastIndex{
		stateGlob:      projectGlob,
		fs:             afero.NewOsFs(),
		openDB:         sql.Open,
		byID:           make(map[string]PastEntry),
		metaIdentities: make(map[pastMetaKey]pastMetaIdentity),
		idGen:          make(map[string]uint64),
		probePins:      make(map[string]int),
		ftsOwner:       pastIndexOwner(),
	}
}

// pastIndexOwner returns a process-random identity for the FTS baseline token
// (see PastIndex.ftsOwner). A collision only costs a redundant full rebuild.
func pastIndexOwner() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return int64(binary.LittleEndian.Uint64(b[:]))
	}
	return time.Now().UnixNano()
}

// SetFs overrides the index's filesystem for the dir-scaffolding, chmod, and
// sessions-dir scan ops (see the fs field note about the SQLite boundary).
// Returns the index for call chaining.
func (i *PastIndex) SetFs(fs afero.Fs) *PastIndex {
	i.fs = fs
	return i
}

// NewPastIndexWithDB returns a PastIndex that mirrors rebuilt metadata into a
// SQLite FTS index. Search falls back to the in-memory index if SQLite is not
// available or the FTS index cannot satisfy the query.
func NewPastIndexWithDB(projectGlob, dbPath string) *PastIndex {
	idx := NewPastIndex(projectGlob)
	idx.dbPath = dbPath
	return idx
}

// StateGlob returns the project glob the index scans.
func (i *PastIndex) StateGlob() string {
	return i.stateGlob
}

// SetOnRootChange registers a callback fired by Rebuild/UpdateMeta only when
// what a navigation row shows can have changed: a root's shown fields moved, or
// a subagent appeared or disappeared (nil disables the hook). A running
// subagent's autosave or rename does not fire it, so consumers that read a
// roots-only projection stay quiet through delegate writes.
//
// Ordering hazard: call this after an initial Rebuild, not before. An
// unseeded index's first-ever Rebuild always looks like a delta — even zero
// entries fingerprint to a non-zero FNV constant, never equal to the zero-value
// initial rootFingerprint — so wiring the hook first fires a spurious "change"
// on nothing (hub startup seeds via the initial Rebuild before wiring).
func (i *PastIndex) SetOnRootChange(fn func()) { i.hook.Set(fn) }

// SetSearchProbeForTest installs an observer for the limit and offset of each
// Search call. It is a test-only seam: a caller can pin that its past fetch
// stays bounded (never math.MaxInt32) however the index grows. nil in
// production.
func (i *PastIndex) SetSearchProbeForTest(fn func(limit, offset int)) { i.searchProbe = fn }

// SetResidentScanProbeForTest installs an observer for each resident substring
// comparison a search path performs. It is a test-only seam: a caller can pin
// that a healthy mirror answer runs no resident comparison, and that a
// short-term query or an absent mirror still does. nil in production.
func (i *PastIndex) SetResidentScanProbeForTest(fn func()) { i.residentProbe = fn }

// SetBeforeRebuildSwapForTest installs fn to run after Rebuild's unlocked disk
// scan and before it takes the lock to swap. It is a test-only seam: a caller
// can interleave a mutation with a scan that predates it, deterministically,
// without a second goroutine racing a sleep. nil in production. Set it before
// the Rebuild it should park, never concurrently with one.
func (i *PastIndex) SetBeforeRebuildSwapForTest(fn func()) { i.beforeRebuildSwap = fn }

// Rebuild scans every project under stateGlob and reloads the index. The
// bool return reports whether the reload changed the root fingerprint from
// what was already indexed AND onRootChange fired for it (false on a no-op
// reload, a glob error, or when SetOnRootChange was not called) — so a caller
// relying on that hook to signal the change elsewhere (e.g. a broadcast) can
// tell whether that already happened, or whether it needs to compensate.
//
// The disk scan runs unlocked, so a concurrent fold or rename can leave the
// scan's view stale before it takes the lock to swap. Rebuild captures the
// generation before scanning and, when a mutation moved it, rescans instead of
// swapping — otherwise a slow Rebuild would overwrite a newer in-memory
// snapshot with stale disk state and mark that stale FTS snapshot healthy
// (#724). Bounded so a busy tick cannot spin; after the bound it leaves the
// newer snapshot in place and the next tick re-scans.
//
// Whether the scan covered the tree is reported by RebuildCoveredTree rather
// than by the bool return, which answers a different question (see it): a
// rebuild that swapped nothing, or swapped a scan that dropped a session, must
// not be read as "the index now matches disk". With no state glob there is
// nothing to scan, so an empty index is complete and covered.
//
// The scan writes the search mirror when one has a committed baseline to
// extend (see takesMirrorNow); the first whole-mirror write belongs to
// RebuildContext.
func (i *PastIndex) Rebuild() (bool, error) {
	return i.rebuild(context.Background(), i.takesMirrorNow(true))
}

// RebuildContext is Rebuild with a lifetime, and it always writes the mirror:
// it is the publisher that settles a write a resident rebuild left for it, so
// it must not defer. The write stops at its next row once ctx ends, rolls its
// transaction back, and reports the context's error.
// Shutdown cancels it, so a whole-mirror write cannot hold hub exit and
// hub.lock.
func (i *PastIndex) RebuildContext(ctx context.Context) (bool, error) {
	return i.rebuild(ctx, true)
}

// RebuildResident rescans the tree and installs the rows without writing the
// search mirror. It is the startup path's rebuild: opening the mirror rewrites
// it whole (a fresh process has no published baseline), which is unbounded work
// the hub must not do before it serves. Searches answer from the resident rows
// until a later rebuild publishes the mirror; a read cannot repair a mirror
// that has no committed baseline, so it leaves that write to the publisher.
func (i *PastIndex) RebuildResident() (bool, error) {
	return i.rebuild(context.Background(), false)
}

// rebuild is the scan-and-swap every rebuild shares; publishSearch says whether
// the swap also mirrors the scan's text.
func (i *PastIndex) rebuild(ctx context.Context, publishSearch bool) (bool, error) {
	if i.stateGlob == "" {
		i.setCovered(true)
		return false, nil
	}
	for range pastRebuildAttempts {
		i.mu.RLock()
		startGen := i.gen
		i.mu.RUnlock()

		all, byID, identities, skipped, complete, prompts, err := i.scanAll()
		if err != nil {
			// A scan that could not run left the index where it was; nothing
			// about the tree was verified, so nothing may read as covered.
			i.setCovered(false)
			return false, err
		}

		if i.beforeRebuildSwap != nil {
			i.beforeRebuildSwap()
		}

		i.mu.Lock()
		if i.gen != startGen {
			// A newer mutation superseded this scan; rescan rather than clobber.
			i.mu.Unlock()
			continue
		}
		i.all = all
		i.byID = byID
		// Swap the identities with the index they describe. The map was built
		// by this scan, so no listing that failed this round is represented;
		// pruning keeps only the duplicate id's winning project.
		i.metaIdentities = pruneMetaIdentities(identities, byID)
		// Drop generation fences for ids this scan no longer indexes so idGen stays
		// bounded by the live index rather than by every id ever seen. An in-flight
		// probe for a pruned id is already invalidated by the rebuildGen bump below.
		for id := range i.idGen {
			if _, ok := byID[id]; !ok {
				delete(i.idGen, id)
			}
		}
		i.gen++
		i.rebuildGen++
		i.covered = complete
		gen := i.gen
		i.mu.Unlock()
		// Report skips only for the scan that actually replaced the index; a
		// superseded attempt's stale view must not move the skip baseline or
		// emit a diagnostic for a scan that was discarded.
		i.reportSkips(skipped)
		return i.publishAndSignal(ctx, all, prompts, gen, publishSearch), nil
	}
	// Contended on every attempt: keep the newer in-memory snapshot rather than
	// overwrite it with a scan already known to be stale.
	i.setCovered(false)
	return false, nil
}

// pastRebuildAttempts bounds how many times Rebuild rescans when a mutation
// supersedes its unlocked scan (see Rebuild).
const pastRebuildAttempts = 3

// RebuildCoveredTree reports whether the most recent completed Rebuild left the
// index holding everything that rebuild could have indexed: it swapped a scan
// in, and that scan listed every project's sessions and dropped no session it
// found.
//
// It is how a caller decides whether the disk digest taken alongside that
// rebuild stands for the whole tree, so it is deliberately narrow: it is false
// only where the digest and the index can disagree. Those cases are an abort
// and a session-level drop. An abort is a rebuild superseded on every attempt,
// which swaps nothing and leaves the index exactly as it was. A session-level
// drop is a session-meta listing failure, or a meta the lister returned but
// this index refused, or a meta file the lister did not return while the directory
// read that enumerated it succeeded; the digest folds a sessions dir's entries
// and their stats, so it never sees a per-file read failure underneath a
// successful readdir. Reporting those lets the hub's sweep leave its gate open
// and scan again rather than deciding an unchanged tree has nothing owed to it.
// False before the first Rebuild, and false after any rebuild that did not
// swap.
//
// A directory the projects glob matches but whose name is not a project id is
// NOT a coverage loss: SessionTreeStamp skips it for the same reason this index
// does ("nothing under it can reach either index"), so a rescan could never
// index what this pass refused, and real projects roots hold hundreds of
// pre-identifier directories. Counting those would hold the gate open forever
// and re-scan an idle tree every tick — the cost #6424 removed. They stay in
// skipped so reportSkips still names them.
func (i *PastIndex) RebuildCoveredTree() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.covered
}

// setCovered records RebuildCoveredTree's answer. Guarded by mu, which every
// caller takes separately from the swap it describes.
func (i *PastIndex) setCovered(covered bool) {
	i.mu.Lock()
	i.covered = covered
	i.mu.Unlock()
}

// pastMetaKey names one project's copy of a session meta. The project is part
// of the key because one id can be persisted under several projects and the
// index serves the last project's row, so the cache keeps that winner's
// identity rather than the first project scanned.
type pastMetaKey struct {
	project string
	id      string
}

// pastMetaIdentity is one memoized decode: the entry the meta produced and the
// file identity it had after the read. A later listing must match info under
// sameStat for entry to be reused.
type pastMetaIdentity struct {
	entry PastEntry
	info  os.FileInfo
}

// loadSessionMetaForRebuild is the decode one listed meta runs during Rebuild.
// It is a variable so a test can count or interleave decodes; production
// always runs schema.LoadSessionMeta.
var loadSessionMetaForRebuild = schema.LoadSessionMeta

// scanAll performs Rebuild's unlocked disk scan: it globs stateGlob, lists each
// project's session metas, decodes the ones whose identity moved, and returns
// the entries sorted per the Hub ordering contract, the by-id map, the
// identities behind the decoded entries, the skip reasons for reportSkips,
// whether the scan reached every project (see RebuildCoveredTree), and the full
// prompt text each decoded meta carried.
//
// The prompts are the scan's own decoded text, handed to the mirror before the
// row projection drops all but the title prefix. Keeping that text in flight
// is what lets a publish avoid a second decode of every meta.
func (i *PastIndex) scanAll() ([]PastEntry, map[string]PastEntry, map[pastMetaKey]pastMetaIdentity, map[string]string, bool, map[string]string, error) {
	matches, err := filepath.Glob(i.stateGlob)
	if err != nil {
		return nil, nil, nil, nil, false, nil, err
	}
	byID := make(map[string]PastEntry)
	identities := make(map[pastMetaKey]pastMetaIdentity)
	skipped := make(map[string]string)
	prompts := make(map[string]string, len(matches))
	covered := true
	for _, project := range matches {
		if err := identifier.ValidateProjectID(filepath.Base(project)); err != nil {
			// Not a coverage loss. SessionTreeStamp skips the same directories
			// for the same reason (nothing under one can reach either index),
			// so the digest already treats them as irrelevant and a rescan
			// could never index what this pass refused. Real projects roots
			// hold hundreds of pre-identifier directories, and a projects/*
			// glob also matches dotfiles such as .DS_Store; counting these
			// would keep the sweep's gate open forever.
			skipped[project] = badProjectID(err)
			continue
		}
		files, err := schema.ListSessionMetaFiles(project)
		if err != nil {
			skipped[project] = "list session metas: " + err.Error()
			covered = false
			continue
		}
		indexed := make(map[string]bool, len(files))
		var decodeErrs map[string]error
		for _, file := range files {
			// Ineligible entries are reported to reportUnlistedMetas through
			// the same listing, so the scan never decodes one. Eligibility
			// carries the id validation: an eligible entry's id is valid.
			if !file.Eligible {
				continue
			}
			key := pastMetaKey{project: project, id: file.ID}
			if cached, ok := i.cachedMetaIdentity(key, file.Info); ok {
				byID[file.ID] = cached
				identities[key] = pastMetaIdentity{entry: cached, info: file.Info}
				// A duplicate id keeps its LAST project's row, so the prompt
				// map must forget an earlier project's text for the same id.
				delete(prompts, file.ID)
				indexed[file.ID] = true
				continue
			}
			// Decode one listed meta at a time: the scan holds rows, never a
			// project's decoded batch, so peak memory stays bounded by the
			// resident index.
			entry, identity, prompt, decodeErr := i.decodeListedMeta(project, file.ID, file.Info)
			if decodeErr != nil {
				if decodeErrs == nil {
					decodeErrs = make(map[string]error)
				}
				decodeErrs[file.ID] = decodeErr
				continue
			}
			byID[file.ID] = entry
			prompts[file.ID] = prompt
			indexed[file.ID] = true
			if identity != nil {
				identities[key] = pastMetaIdentity{entry: entry, info: identity}
			}
		}
		if reportUnlistedMetas(project, files, indexed, decodeErrs, skipped) {
			covered = false
		}
	}
	// covered is set by the arms above and never derived from len(skipped): a
	// stray project directory belongs in skipped (so it is reported) but not in
	// this decision, because no rescan can make it indexable.
	// i.all derives from byID (one row per id, the LAST project's row for a
	// session present in several projects) rather than accumulating per
	// project: appending as the loop scanned would keep the FIRST project's
	// row while byID keeps the LAST's, leaving the replace-one-row writers
	// below (UpdateMeta, foldOne) and the next Rebuild fighting over the
	// duplicate forever, firing onRootChange every tick on unchanged disk.
	all := make([]PastEntry, 0, len(byID))
	for _, pe := range byID {
		all = append(all, pe)
	}
	sortPastEntries(all)
	return all, byID, identities, skipped, covered, prompts, nil
}

// cachedMetaIdentity returns the entry memoized for key when the listed file
// is still the one that decode read.
func (i *PastIndex) cachedMetaIdentity(key pastMetaKey, listed os.FileInfo) (PastEntry, bool) {
	i.mu.RLock()
	cached, ok := i.metaIdentities[key]
	i.mu.RUnlock()
	if !ok || !sameStat(cached.info, listed) {
		return PastEntry{}, false
	}
	return cached.entry, true
}

// decodeListedMeta reads one listed meta through the normal decode path and
// returns the identity to record for it. err is non-nil when the read or
// decode failed. identity is nil when the file moved across the read (the
// post-read stat no longer matches the listing): the entry still serves this
// rebuild, but it is not memoized, so the next rebuild re-reads it instead of
// pinning bytes that did not hold still.
func (i *PastIndex) decodeListedMeta(project, id string, listed os.FileInfo) (entry PastEntry, identity os.FileInfo, prompt string, err error) {
	meta, err := loadSessionMetaForRebuild(project, id)
	if err != nil {
		return PastEntry{}, nil, "", err
	}
	entry = NewPastEntryFromMeta(meta, project)
	after, err := statSessionMeta(i.fs, project, id)
	if err != nil || !sameStat(listed, after) {
		return entry, nil, meta.OriginalPrompt, nil //nolint:nilerr // decoded entry remains valid; nil identity skips memoizing it
	}
	return entry, after, meta.OriginalPrompt, nil
}

// statSessionMeta stats a meta path with the listing's Lstat semantics, so a
// leaf swapped for a symlink compares against the entry the listing saw rather
// than the link's target.
func statSessionMeta(fs afero.Fs, project, id string) (os.FileInfo, error) {
	path := schema.SessionMetaPath(project, id)
	if lstater, ok := fs.(afero.Lstater); ok {
		info, _, err := lstater.LstatIfPossible(path)
		return info, err
	}
	return fs.Stat(path)
}

// pruneMetaIdentities keeps only identities whose row is the one byID serves.
// The map is rebuilt by each scan, so a project whose listing failed
// contributes nothing; this drops a duplicate id's losing project so the cache
// keys to the same winner the index does.
func pruneMetaIdentities(identities map[pastMetaKey]pastMetaIdentity, byID map[string]PastEntry) map[pastMetaKey]pastMetaIdentity {
	for key := range identities {
		if winner, ok := byID[key.id]; !ok || winner.StateDir != key.project {
			delete(identities, key)
		}
	}
	return identities
}

// maxReportedSkips bounds how many individual unindexable paths one Rebuild
// names, so a projects root full of pre-identifier directories reports a sample
// and a count rather than hundreds of lines.
const maxReportedSkips = 5

// The identifier validators report the rule an id broke ("invalid UUID
// payload") but not the shape to write instead, which is the fact whoever
// seeded the entry actually needs. A skip report carries both.
const (
	sessionIDShape = "want a 22-character base62 UUIDv7 payload"
	projectIDShape = "want <readable>-<10 base62>"
)

// badSessionID renders the reason a session id was rejected.
func badSessionID(err error) string {
	return "invalid session id (" + sessionIDShape + "): " + err.Error()
}

// badProjectID renders the reason a project directory name was rejected.
func badProjectID(err error) string {
	return "invalid project id (" + projectIDShape + "): " + err.Error()
}

// sessionMetaPath renders the on-disk location a session's meta was read from,
// for naming it in a skip report.
func sessionMetaPath(project, id string) string {
	return schema.SessionMetaPath(project, id)
}

// isDeterministicMetaError reports decode errors that cannot clear while the
// meta file's SessionTreeStamp identity is unchanged: malformed JSON.
// Symlink refusals on eligible regular files stay retryable because replacing
// a symlinked sessions directory with its target preserves every meta file's
// stamp identity; symlinked meta files rejected by listing (!file.Eligible)
// remain covered through the stamp. OS read errors and unknown injected errors
// also stay retryable.
func isDeterministicMetaError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*json.SyntaxError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return true
	}
	return false
}

// reportUnlistedMetas records every entry in a project's meta listing that
// this Rebuild did not index — an id that fails validation, a meta that is not
// a regular file, or a file it could not decode.
//
// Those drops happen a layer below this index, inside the schema session-meta
// listing and decode (ListSessionMetaFiles, LoadSessionMeta), and they are the
// actual reason a hand-seeded session with a plausible-looking id never
// appears: the index's own session-id guard can only reject a meta the lister
// already refused to hand it. Re-deriving the difference here is what puts the
// seeded path and its rejection in front of whoever seeded it.
//
// It reports whether any refusal was non-deterministic (for example a transient
// I/O failure reading an eligible regular file). Invalid ids, non-regular
// entries (symlinks, FIFOs, sockets), and deterministically invalid meta files
// are folded into SessionTreeStamp by name, mode, size, mtime, inode, and
// ctime, so keeping covered true stops an unchanged tree from forcing a full
// rebuild every tick while any fix or replacement moves the digest and re-scans.
func reportUnlistedMetas(project string, files []schema.SessionMetaFile, indexed map[string]bool, decodeErrs map[string]error, skipped map[string]string) bool {
	sessionsDir := schema.SessionsDir(project)
	transient := false
	for _, file := range files {
		if file.Eligible && indexed[file.ID] {
			continue
		}
		reason := "unreadable session meta, or its id disagrees with its filename"
		if !file.Eligible {
			if err := identifier.ValidateSessionID(file.ID); err != nil {
				reason = badSessionID(err)
			}
		} else if !isDeterministicMetaError(decodeErrs[file.ID]) {
			transient = true
		}
		skipped[filepath.Join(sessionsDir, file.Info.Name())] = reason
	}
	return transient
}

// reportSkips names the entries this Rebuild refused to index that the previous
// Rebuild did not, and records the full set as the baseline for the next one.
//
// Skipping is the right behavior — a stray directory must not fail the scan —
// but a silent skip puts the symptom nowhere near the cause: the session simply
// does not exist as far as every reader is concerned, and the only way back to
// the id encoding is to read this file. Reporting just the newly-unindexable
// keeps a steady-state rebuild tick quiet while still pinning a freshly seeded
// session or project to the exact path and validation that rejected it.
func (i *PastIndex) reportSkips(skipped map[string]string) {
	i.mu.Lock()
	previous := i.skipped
	i.skipped = skipped
	i.mu.Unlock()

	fresh := make([]string, 0, len(skipped))
	for path := range skipped {
		if _, seen := previous[path]; !seen {
			fresh = append(fresh, path)
		}
	}
	if len(fresh) == 0 {
		return
	}
	slices.Sort(fresh)
	named := fresh
	if len(named) > maxReportedSkips {
		named = named[:maxReportedSkips]
	}
	for _, path := range named {
		componentlog.New("hub").Warn("past index: skipped", "path", path, "reason", skipped[path])
	}
	if len(fresh) > len(named) {
		componentlog.New("hub").Warn("past index: skipped more unindexable entries", "count", len(fresh)-len(named))
	}
}

// UpdateMeta targets one existing entry: it replaces the meta, re-inserts the
// entry at its new sorted position (the title is a sort-key component), and
// publishes just the changed row to the FTS mirror. Search takes its order
// from the in-memory index, so shifted rows keep their stored sort_rank.
// StateDir is preserved (rename never moves the files). No-op when the id
// is not already indexed.
//
// The reordered index is built into a freshly-allocated slice and only then
// swapped into i.all under the lock — mirroring Rebuild's own
// allocate-then-swap discipline — rather than mutated in place. Rebuild
// publishes i.all and then, after releasing the lock, keeps reading that same
// slice's backing array (for publishFTS/rootFingerprint). An in-place
// append/copy here would write into a backing array a concurrent, unlocked
// Rebuild may still be reading, which is a data race. The installed slice is
// published as-is, so the FTS baseline shares its rows instead of holding a
// second copy of every one.
//
// The bool return reports whether the edit changed the root fingerprint from
// what was already indexed AND onRootChange fired for it (false on the
// untracked-id no-op, a no-op edit, or when SetOnRootChange was not
// registered) — see Rebuild's return for why a caller needs this.
func (i *PastIndex) UpdateMeta(id string, meta schema.SessionMeta) bool {
	return i.updateMeta(map[string]PastEntry{id: NewPastEntryFromMeta(meta, "")}, map[string]string{id: meta.OriginalPrompt})
}

// updateMeta installs all current replacements together. Roster refreshes omit
// searchPrompts so they never wait for the search writer.
func (i *PastIndex) updateMeta(updates map[string]PastEntry, searchPrompts map[string]string) bool {
	changed := make([]PastEntry, 0, len(updates))
	// Check membership without copying a whole PastEntry for every old row.
	replaced := make(map[string]bool, len(updates))
	i.mu.Lock()
	for id, entry := range updates {
		// A concurrent rebuild or fold can remove, relocate or advance a row
		// while the roster reads the other files. Keep its newer facts.
		old, ok := i.byID[id]
		if !ok || (entry.StateDir != "" && entry.StateDir != old.StateDir) || metaNewer(old.row.Meta(), entry.row.Meta()) {
			continue
		}
		entry.StateDir = old.StateDir
		i.byID[id] = entry
		i.idGen[id]++
		replaced[id] = true
		changed = append(changed, entry)
	}
	if len(changed) == 0 {
		i.mu.Unlock()
		return false
	}

	// Only the replacements need sorting. Binary search skips whole runs of
	// unchanged rows without building an ordering title for each one.
	sortPastEntries(changed)
	rest := i.all
	fresh := make([]PastEntry, 0, len(i.all))
	copyUnchanged := func(n int) {
		start := 0
		for j := range n {
			if replaced[rest[j].row.ID] {
				fresh = append(fresh, rest[start:j]...)
				start = j + 1
			}
		}
		fresh = append(fresh, rest[start:n]...)
		rest = rest[n:]
	}
	for _, entry := range changed {
		pos, _ := slices.BinarySearchFunc(rest, entry, sessionRowCompare)
		copyUnchanged(pos)
		fresh = append(fresh, entry)
	}
	copyUnchanged(len(rest))
	i.all = fresh
	i.gen++
	gen := i.gen
	i.mu.Unlock()
	return i.publishAndSignal(context.Background(), fresh, searchPrompts, gen, i.takesMirrorNow(searchPrompts != nil))
}

// sortPastEntries orders entries by the rail's order, the rule the live rail
// and the web tree share.
func sortPastEntries(entries []PastEntry) {
	slices.SortStableFunc(entries, sessionRowCompare)
}

// sessionRowCompare is the three-way form of sessionRowLess over past entries
// for slices.SortFunc and slices.BinarySearchFunc.
func sessionRowCompare(a, b PastEntry) int { return compareFromLess(a.Row(), b.Row(), sessionRowLess) }

// insertSorted returns a new slice with pe inserted at its sorted position
// (per sessionRowCompare). Callers own the lock; the input slice must not be
// aliased by anything a concurrent reader still holds (allocate-then-swap,
// see UpdateMeta's doc).
func insertSorted(entries []PastEntry, pe PastEntry) []PastEntry {
	pos, _ := slices.BinarySearchFunc(entries, pe, sessionRowCompare)
	return slices.Insert(entries, pos, pe)
}

// publishAndSignal optionally mirrors a freshly-swapped snapshot into the FTS
// index and always checks rootFingerprint, firing onRootChange when the fingerprint
// changed. all must be an immutable snapshot of i.all taken under the lock
// (publishFTS and rootFingerprint run unlocked), and gen the generation that
// snapshot belongs to (see PastIndex.gen). The bool is Rebuild/UpdateMeta's
// contract: whether the root fingerprint changed AND onRootChange fired for it.
//
// A newer mutation (a fold or update landing after this snapshot was taken)
// bumps i.gen. This publisher then abandons its tail entirely: the newer
// publisher owns both the FTS mirror and rootFingerprint, so writing this
// stale snapshot would regress rootFingerprint (a spurious onRootChange on
// unchanged disk) and could lock stale rows into the mirror.
func (i *PastIndex) publishAndSignal(ctx context.Context, all []PastEntry, prompts map[string]string, gen uint64, publishSearch bool) bool {
	if publishSearch && i.dbPath != "" {
		_ = i.publishFTS(ctx, all, prompts, gen)
	}
	rootFP := rootFingerprint(all)
	i.mu.Lock()
	if i.gen != gen {
		i.mu.Unlock()
		return false
	}
	rootChanged := rootFP != i.rootFingerprint
	i.rootFingerprint = rootFP
	i.mu.Unlock()
	return rootChanged && i.hook.Fire()
}

// takesMirrorNow reports whether request-side work should write the mirror now.
// A mirror with no committed baseline can only be written whole, and the
// publisher that owns the first write (see RebuildResident) mirrors the rows
// this work installs, so the request answers from the resident rows instead of
// paying for that rewrite. Once a baseline exists this work extends it.
func (i *PastIndex) takesMirrorNow(want bool) bool {
	if !want {
		return false
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.ftsGen != 0
}

// RefreshOne re-reads one already-indexed session's on-disk meta and folds it
// into the index via UpdateMeta (the cheap reorder-without-rescan path),
// without waiting for the next full Rebuild. It exists because a session's
// meta.json can be rewritten out-of-process (the daemon's own periodic
// autosave) between Rebuild ticks, leaving the row view stale for up to a full
// rebuild interval.
//
// A no-op, not an error, in both edge cases a caller cannot prevent: an id
// RefreshOne has never indexed (mirrors UpdateMeta's own untracked-ID no-op),
// and a meta file that has been removed or renamed out from under an indexed
// id (e.g. racing session cleanup) — LoadSessionMeta's failure is logged and
// swallowed, leaving the existing entry untouched, rather than panicking or
// erroring the caller.
func (i *PastIndex) RefreshOne(id string) { i.refreshMeta([]string{id}, true) }

// RefreshStatus publishes one roster scan's completions together, independently
// of the search writer.
func (i *PastIndex) RefreshStatus(ids ...string) { i.refreshMeta(ids, false) }

func (i *PastIndex) refreshMeta(ids []string, publishSearch bool) {
	updates := make(map[string]PastEntry, len(ids))
	var prompts map[string]string
	if publishSearch {
		prompts = make(map[string]string, len(ids))
	}
	for _, id := range ids {
		entry, ok := i.FindIndexed(id)
		if !ok {
			continue
		}
		meta, err := entry.MetaFor()
		if err != nil {
			componentlog.New("hub").Error("refresh past metadata", "session", id, "err", err)
			continue
		}
		updates[id] = NewPastEntryFromMeta(meta, entry.StateDir)
		if publishSearch {
			prompts[id] = meta.OriginalPrompt
		}
	}
	if len(updates) != 0 {
		i.updateMeta(updates, prompts)
	}
}

// All returns the full index sorted by the Hub session ordering contract.
func (i *PastIndex) All() []PastEntry {
	all, _ := i.snapshot()
	return all
}

// Installed returns the row slice the index serves and the generation it was
// installed at, without copying. Every mutation installs a fresh slice, so the
// result is immutable and a reader that only reads may share it; the capacity
// is clipped to the length so an append by a reader allocates instead of
// writing into the index's backing array.
func (i *PastIndex) Installed() ([]PastEntry, uint64) {
	all, gen := i.installedSnapshot()
	return slices.Clip(all), gen
}

// snapshot returns a copy of i.all together with the generation it was taken
// at, under a single lock, so a caller can publish exactly the state it saw.
// installedSnapshot returns the row slice the index serves and its generation
// without copying. publishFTS retains the slice it is handed as the delta
// baseline, so a repair publishes the installed slice itself; a copy would
// keep a second full row slice resident until the next publish. Callers treat
// the slice as immutable, as every mutation installs a fresh one.
func (i *PastIndex) installedSnapshot() ([]PastEntry, uint64) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.all, i.gen
}

func (i *PastIndex) snapshot() ([]PastEntry, uint64) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]PastEntry, len(i.all))
	copy(out, i.all)
	return out, i.gen
}

// Search returns the limit results starting at offset whose indexed text
// matches q. The SQLite trigram mirror answers every query it can tokenize,
// matching text the resident rows no longer carry. A query with a word too
// short for the mirror, or one asked while the mirror is unavailable, falls
// back to the resident fields.
func (i *PastIndex) Search(q string, limit, offset int) []PastEntry {
	i.searchProbeNotify(limit, offset)
	if strings.TrimSpace(q) != "" {
		i.ensureFTSFresh()
		if fts, ok := i.searchFTS(q); ok {
			return paginatePastEntries(fts, limit, offset)
		}
	}
	return i.searchMemory(q, limit, offset)
}

// SearchAdmitted returns the newest up-to-limit entries that match q and
// satisfy admit, in the Hub session ordering. Unlike Search it applies admit
// before the limit cuts, so the whole match set never lands in the caller's
// hands: hubSearch uses it so the Past group's scope filter runs over the whole
// index while the returned page stays bounded to limit entries (#2873).
//
// A successful FTS answer is authoritative, as it is for Search: the page is
// the mirror's match set admitted in index order, and the resident fields are
// compared only when the mirror cannot answer (a term too short to tokenize, or
// an unavailable mirror). A nil admit admits everything. admit runs under the
// index's read lock and must not call back into the index; it may collect its
// own side effects.
func (i *PastIndex) SearchAdmitted(q string, limit int, admit func(PastEntry) bool) []PastEntry {
	if limit <= 0 {
		return nil
	}
	if admit == nil {
		admit = func(PastEntry) bool { return true }
	}
	i.searchProbeNotify(limit, 0)
	if strings.TrimSpace(q) != "" {
		i.ensureFTSFresh()
		if fts, ok := i.searchFTS(q); ok {
			i.mu.RLock()
			defer i.mu.RUnlock()
			out := make([]PastEntry, 0, limit)
			for _, e := range fts {
				if len(out) == limit {
					break
				}
				if admit(e) {
					out = append(out, e)
				}
			}
			return out
		}
	}
	lower := strings.ToLower(strings.TrimSpace(q))
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]PastEntry, 0, limit)
	for _, e := range i.all {
		if len(out) == limit {
			break
		}
		i.residentProbeNotify()
		if (lower == "" || matches(e.Row(), lower)) && admit(e) {
			out = append(out, e)
		}
	}
	return out
}

// searchProbeNotify reports a query bound to the test probe, if installed.
func (i *PastIndex) searchProbeNotify(limit, offset int) {
	if i.searchProbe != nil {
		i.searchProbe(limit, offset)
	}
}

// residentProbeNotify reports a resident substring comparison to the test
// probe, if installed.
func (i *PastIndex) residentProbeNotify() {
	if i.residentProbe != nil {
		i.residentProbe()
	}
}

func (i *PastIndex) ftsCurrentLocked() bool {
	return i.fts && i.ftsGen == i.gen
}

// SearchMirrorCurrent reports whether the mirror holds the installed rows. A
// caller that just rebuilt uses it to tell a publish that landed from one that
// failed and still owes a retry. An index without a mirror path has nothing to
// publish and always reports current.
func (i *PastIndex) SearchMirrorCurrent() bool {
	if i == nil || i.dbPath == "" {
		return true
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.ftsCurrentLocked()
}

// ensureFTSFresh catches up deferred edits and repairs failed publications.
// A read runs it, so it never waits: a mirror that has never committed a
// baseline (see RebuildResident) leaves its first write to the publisher, and
// a write another goroutine is running makes this attempt a no-op rather than
// a wait. Either way the query answers from the resident rows.
func (i *PastIndex) ensureFTSFresh() {
	i.mu.RLock()
	ftsStale := i.dbPath != "" && !i.ftsCurrentLocked()
	baseline := i.ftsGen != 0
	i.mu.RUnlock()
	if !ftsStale || !baseline {
		return
	}
	all, gen := i.installedSnapshot()
	i.publishFTSIfIdle(context.Background(), all, nil, gen)
}

func (i *PastIndex) searchMemory(q string, limit, offset int) []PastEntry {
	return paginatePastEntries(i.searchMemoryMatches(q), limit, offset)
}

func (i *PastIndex) searchMemoryMatches(q string) []PastEntry {
	i.mu.RLock()
	defer i.mu.RUnlock()

	q = strings.ToLower(strings.TrimSpace(q))
	out := []PastEntry{}
	for _, e := range i.all {
		i.residentProbeNotify()
		if matches(e.Row(), q) {
			out = append(out, e)
		}
	}
	return out
}

func paginatePastEntries(entries []PastEntry, limit, offset int) []PastEntry {
	if limit <= 0 || offset >= len(entries) {
		return nil
	}
	end := min(offset+limit, len(entries))
	return entries[offset:end]
}

// Join under the index read lock: rank-only shifts leave SQLite's sort_rank stale.
func (i *PastIndex) pastEntriesInIndexOrder(ids map[string]struct{}) []PastEntry {
	if len(ids) == 0 {
		return nil
	}

	out := make([]PastEntry, 0, len(ids))
	for _, entry := range i.all {
		if _, ok := ids[entry.row.ID]; ok {
			out = append(out, entry)
		}
	}
	return out
}

const createPastSessionsFTS = `CREATE VIRTUAL TABLE IF NOT EXISTS past_sessions_fts USING fts5(
id,
name,
original_prompt,
working_dir,
state_dir UNINDEXED,
sort_rank UNINDEXED,
tokenize='trigram remove_diacritics 1'
)`

// dropForeignFTSTokenizer drops a mirror built with any other tokenizer.
// SQLite keeps a virtual table's tokenizer in the table's schema, so changing
// createPastSessionsFTS alone would leave an existing install on the old
// token-prefix contract forever. The match names the whole tokenizer setting,
// not just trigram, so a mirror built before diacritic folding is replaced
// too. Dropping is safe whenever the table's DDL is not the one above: the
// first write after startup is a full rebuild from the scan (the
// in-memory baseline starts empty), so no delta can reach a table this
// function dropped.
func dropForeignFTSTokenizer(db *sql.DB) error {
	var ddl string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'past_sessions_fts'`).Scan(&ddl) //nolint:noctx
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.Contains(ddl, "trigram remove_diacritics 1") {
		return nil
	}
	_, err = db.Exec(`DROP TABLE past_sessions_fts`) //nolint:noctx
	return err
}

const insertPastSessionsFTS = `INSERT INTO past_sessions_fts(id, name, original_prompt, working_dir, state_dir, sort_rank) VALUES (?, ?, ?, ?, ?, ?)`

// FTS5's default columnsize setting stores one small docsize row per document.
// SQLite can count that B-tree without walking the virtual table's prompts.
const countPastSessionsFTS = `SELECT COUNT(*) FROM past_sessions_fts_docsize`
const selectPastSessionsFTS = `SELECT id FROM past_sessions_fts WHERE `
const pastFTSMatchPredicate = `past_sessions_fts MATCH ?`
const matchPastSessionsFTS = selectPastSessionsFTS + pastFTSMatchPredicate

func deletePastSessionsFTS(n int) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", n), ",")
	return `DELETE FROM past_sessions_fts WHERE rowid IN (` + placeholders + `)`
}

// createPastSessionsFTSState is the FTS baseline-token table: exactly one row
// carrying the (owner, seq) of the last successful FTS write. It is a dedicated
// table, not PRAGMA user_version, because index.db's header is shared with the
// archive/favorite/pin stores and reserved for schema versioning.
const createPastSessionsFTSState = `CREATE TABLE IF NOT EXISTS past_sessions_fts_state(
owner INTEGER NOT NULL,
seq INTEGER NOT NULL
)`

// publishFTS mirrors a freshly-swapped snapshot into the SQLite FTS index.
//
// It writes only the rows that differ from the last published snapshot (an
// incremental upsert) instead of rewriting the whole table: a single-session
// fold or rename touches O(changed) rows rather than O(index), which is what
// held the per-publish cost at ~275-437ms for a 13.5k-entry index. The delta is
// applied under ftsMu against the tracked published snapshot, so two concurrent
// publishers cannot interleave one snapshot's delta onto another's table — the
// last publish to take the lock still wins, the same last-writer-wins semantics
// the transaction-per-publish whole-table rewrite provided.
//
// The mirror is marked stale (i.fts=false) for the duration of the write, so a
// failed publish stays visible to Search's staleness gate; only a successful
// write flips it back true. When no usable prior snapshot exists (the first
// publish, or a previous failure left the mirror stale) this falls back to a
// full rebuildFTS.
//
// The delta's baseline (i.published) is read under ftsMu, so it is always the
// table's actual current content: every delta transforms between adjacent
// snapshots and the table can never end up a non-snapshot mix.
//
// Skip a superseded snapshot before writing. If superseded during the write,
// retain the commit as a baseline; readers require ftsGen to match gen.
//
// It returns the write's error so a caller publishing off the serving path can
// report the mirror's state; the mirror is marked stale either way.
func (i *PastIndex) publishFTS(ctx context.Context, all []PastEntry, prompts map[string]string, gen uint64) error {
	i.beforePublishSeam()
	i.ftsMu.Lock()
	defer i.ftsMu.Unlock()
	return i.publishFTSLocked(ctx, all, prompts, gen)
}

// publishFTSIfIdle publishes only when no other writer holds the mirror, and
// reports whether it ran. A read uses it so that a mirror write already in
// flight — minutes on a large index — never becomes the read's wait.
func (i *PastIndex) publishFTSIfIdle(ctx context.Context, all []PastEntry, prompts map[string]string, gen uint64) bool {
	i.beforePublishSeam()
	if !i.ftsMu.TryLock() {
		return false
	}
	defer i.ftsMu.Unlock()
	_ = i.publishFTSLocked(ctx, all, prompts, gen)
	return true
}

// beforePublishSeam runs pastBeforePublishFTS, which must run before the
// publisher takes ftsMu: it interleaves a newer mutation between an older
// publisher's snapshot capture and its write, and a test that publishes from
// inside it must not find the mirror lock already held.
func (i *PastIndex) beforePublishSeam() {
	if pastBeforePublishFTS != nil {
		pastBeforePublishFTS()
	}
}

// publishFTSLocked is publishFTS with ftsMu held by the caller. It reports the
// mirror write's error so a caller running the write off the serving path can
// say the mirror stays unavailable; the mirror is marked stale either way.
func (i *PastIndex) publishFTSLocked(ctx context.Context, all []PastEntry, prompts map[string]string, gen uint64) error {
	i.mu.Lock()
	if i.gen != gen {
		// A newer mutation superseded this snapshot before we could write; the
		// newer publisher owns the mirror. Abandon without touching it.
		i.mu.Unlock()
		return nil
	}
	// A waiter can supply a full prompt or recover one that a racing search
	// resolved only to its prefix. Reuse only an exact match.
	if prompts == nil && i.ftsCurrentLocked() && len(i.promptIDs) == 0 {
		i.mu.Unlock()
		return nil
	}
	healthy := i.fts
	i.fts = false
	i.mu.Unlock()

	var err error
	if healthy && i.published != nil {
		err = i.rewriteFTSDelta(ctx, i.published, all, prompts)
		if errors.Is(err, errFTSBaselineStale) {
			// The mirror no longer holds the snapshot the delta was computed
			// against (its DB file was deleted or replaced); rebuild it whole.
			err = i.rebuildFTS(ctx, all, prompts)
		}
	} else {
		err = i.rebuildFTS(ctx, all, prompts)
	}
	if err != nil {
		// The table may now reflect neither snapshot, so drop the baseline and
		// let the next publish (or Search's repair) do a full rewrite.
		i.published = nil
		i.ftsRowIDs = nil
		return err
	}
	i.published = all
	i.mu.Lock()
	i.fts, i.ftsGen = true, gen
	i.mu.Unlock()
	return nil
}

// pastBeforePublishFTS, when non-nil, runs at the top of publishFTS just before
// it takes ftsMu. It is a deterministic test seam for interleaving a newer
// mutation between an older publisher's snapshot capture and its write; nil in
// production.
var pastBeforePublishFTS func()

// pastAfterFTSRow, when non-nil, runs after each mirror row is written inside a
// publish. It is a deterministic test seam for ending a write between its rows;
// nil in production.
var pastAfterFTSRow func()

// ftsRowEqual reports whether two entries write identical content to
// past_sessions_fts. Search joins matches in resident order, so a change
// to sort_rank alone never requires rewriting the shifted rows.
func (i *PastIndex) ftsRowEqual(a, b PastEntry) bool {
	ar, br := a.row, b.row
	if id, ok := i.promptIDs[ar.ID]; ok {
		a.promptID = id
	}
	return ar.ID == br.ID &&
		ar.Name == br.Name &&
		ar.PromptPrefix == br.PromptPrefix &&
		a.promptID == b.promptID &&
		ar.WorkingDir == br.WorkingDir &&
		a.StateDir == b.StateDir
}

// ftsDeleteChunk keeps IN lists below SQLite's bound-parameter limit.
const ftsDeleteChunk = 500

// errFTSBaselineStale signals that the mirror no longer matches the snapshot the
// delta was computed against: its DB file was deleted or replaced outside the
// index. The delta cannot repair that (it would insert only the changed rows and
// leave the rest missing or foreign), so publishFTS falls back to a full
// rebuildFTS, which is what made the old whole-table rewrite self-healing here.
var errFTSBaselineStale = errors.New("fts mirror does not match the published snapshot")

// rewriteFTSDelta transforms the FTS table from prev to next by touching only
// the rows that differ: removed ids are deleted, and new or content-changed ids
// are (re)inserted at their next-snapshot rank. Rows unchanged in both id and
// mirrored content — including rows that merely shifted rank — are left alone.
//
// It assumes the table currently reflects prev, which publishFTS guarantees by
// serializing on ftsMu, and verifies that inside the transaction two ways: the
// row count must equal len(prev), and the DB must carry the
// past_sessions_fts_state (owner, seq) token writeFTSTx stamped on the last
// successful write. The token is what catches a replaced or restored index.db
// whose row count happens to match but whose rows/ids differ — a count-only
// check would accept it, skip the "unchanged" ids, and leave foreign text in a
// mirror marked healthy. Either mismatch returns errFTSBaselineStale for
// publishFTS to repair with a rewrite.
func (i *PastIndex) rewriteFTSDelta(ctx context.Context, prev, next []PastEntry, prompts map[string]string) error {
	prevIdx := make(map[string]int, len(prev))
	for k, e := range prev {
		prevIdx[e.row.ID] = k
	}
	nextRowIDs := make([]int64, len(next))
	var removals []any
	var inserts []int
	for rank, e := range next {
		if k, ok := prevIdx[e.row.ID]; ok {
			delete(prevIdx, e.row.ID)
			if i.ftsRowEqual(prev[k], e) {
				nextRowIDs[rank] = i.ftsRowIDs[k]
				continue
			}
			removals = append(removals, i.ftsRowIDs[k])
		}
		inserts = append(inserts, rank)
	}
	for _, k := range prevIdx {
		removals = append(removals, i.ftsRowIDs[k])
	}
	return i.writeFTSTx(ctx, func(tx *sql.Tx) error {
		var rows int
		if err := tx.QueryRowContext(ctx, countPastSessionsFTS).Scan(&rows); err != nil {
			return err
		}
		if rows != len(prev) {
			return errFTSBaselineStale
		}
		var owner, seq int64
		if err := tx.QueryRowContext(ctx, `SELECT owner, seq FROM past_sessions_fts_state`).Scan(&owner, &seq); err != nil {
			// No state row means a fresh, empty, or foreign DB: treat as stale
			// (a genuine read error will resurface on the rebuild fallback).
			if errors.Is(err, sql.ErrNoRows) {
				return errFTSBaselineStale
			}
			return err
		}
		if owner != i.ftsOwner || seq != i.lastSeq {
			return errFTSBaselineStale
		}
		i.ftsRowIDs = nextRowIDs
		i.promptIDs = make(map[string][sha256.Size]byte)
		for chunk := range slices.Chunk(removals, ftsDeleteChunk) {
			if _, err := tx.ExecContext(ctx, deletePastSessionsFTS(len(chunk)), chunk...); err != nil {
				return err
			}
		}
		if len(inserts) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, insertPastSessionsFTS)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, rank := range inserts {
			entry := next[rank]
			if err := i.execInsertPastSessionsFTS(ctx, stmt, entry, resolveFTSPrompt(entry, prompts), rank); err != nil {
				return err
			}
			i.afterFTSRow()
		}
		return nil
	})
}

// writeFTSTx prepares the FTS index owner-only, opens it, ensures its schema,
// runs fn inside one transaction, and commits and closes before returning.
// Both the full rewrite and the incremental delta go through it so they share
// the prepare/open/schema/commit/close discipline.
//
// Every statement in the transaction, fn's included, must take ctx. Ending that
// lifetime interrupts the running statement or fails the next one, and the
// write rolls back before it returns. SQLite itself rolls back when it
// interrupts a write, so a later statement without ctx would commit on its own.
// Once the last statement has run, the write commits.
func (i *PastIndex) writeFTSTx(ctx context.Context, fn func(*sql.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := prepareSQLiteIndexFS(i.fs, i.dbPath); err != nil {
		return err
	}
	// Immediate transaction: the delta reads (row count, baseline token) before
	// its first write, and a concurrent FTS writer can commit in that window.
	// Under the default deferred begin that invalidates our read snapshot and
	// the write upgrade fails with SQLITE_BUSY_SNAPSHOT (which busy_timeout does
	// not cover); taking the write lock up front avoids it.
	db, err := i.openDB("sqlite", sqliteDSNImmediate(i.dbPath))
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = db.Close()
		}
	}()
	// Schema setup runs before the transaction, so it is not covered by the
	// rollback: it only creates the tables a fresh mirror needs. (noctx)
	if err := dropForeignFTSTokenizer(db); err != nil {
		return err
	}
	if _, err := db.Exec(createPastSessionsFTS); err != nil { //nolint:noctx
		return err
	}
	if _, err := db.Exec(createPastSessionsFTSState); err != nil { //nolint:noctx
		return err
	}
	// database/sql rolls a transaction back on a goroutine of its own when the
	// context that began it ends, and db.Close does not wait for that: the
	// connection and its write-ahead log would outlive this write.
	tx, err := db.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	// best-effort rollback; the Commit/Close path below owns the real error
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	// Stamp this instance's identity token into the state table so the next
	// delta can tell the FTS table is still the one this index wrote: a
	// replaced/restored file, or one written by another instance/run, carries a
	// different owner or an older seq. Bump the seq before the write so a failed
	// commit never leaves lastSeq claiming a token the file does not have.
	i.ftsSeq++
	if _, err := tx.ExecContext(ctx, `DELETE FROM past_sessions_fts_state`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO past_sessions_fts_state(owner, seq) VALUES (?, ?)`, i.ftsOwner, i.ftsSeq); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	i.lastSeq = i.ftsSeq
	if err := db.Close(); err != nil {
		return err
	}
	closed = true
	return nil
}

// readHandle returns the index's shared read handle, creating it on first use.
// The DDL the FTS writers install is not repeated here: a read only ever runs
// after a publish created the tables, and a search on a database without them
// fails the same way it did per call, falling back to the in-memory scan.
func (i *PastIndex) readHandle() (*sql.DB, error) {
	return i.readHandle_.get(i.dbPath, i.fs, func() (*sql.DB, error) {
		return i.openDB("sqlite", sqliteDSN(i.dbPath))
	})
}

// Close releases the index's shared read handle and forgets it, so a later
// read reopens instead of using a closed handle. The hub calls it on shutdown;
// an index that never read closes nothing.
func (i *PastIndex) Close() error {
	if i == nil {
		return nil
	}
	return i.readHandle_.close()
}

func (i *PastIndex) rebuildFTS(ctx context.Context, entries []PastEntry, prompts map[string]string) error {
	i.ftsRowIDs = make([]int64, len(entries))
	i.promptIDs = make(map[string][sha256.Size]byte)
	return i.writeFTSTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM past_sessions_fts`); err != nil {
			return err
		}
		return i.insertFTSEntries(ctx, tx, entries, prompts)
	})
}

// insertFTSEntries writes every entry with the prompt prompts holds for it. The
// statement takes ctx, so a canceled rebuild stops there and rolls its
// transaction back instead of holding hub exit for the whole mirror write.
func (i *PastIndex) insertFTSEntries(ctx context.Context, tx *sql.Tx, entries []PastEntry, prompts map[string]string) error {
	stmt, err := tx.PrepareContext(ctx, insertPastSessionsFTS)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for rank, entry := range entries {
		if err := i.execInsertPastSessionsFTS(ctx, stmt, entry, resolveFTSPrompt(entry, prompts), rank); err != nil {
			return err
		}
		i.afterFTSRow()
	}
	return nil
}

// afterFTSRow runs pastAfterFTSRow, which must see each row only once its
// insert has landed inside the write's transaction.
func (i *PastIndex) afterFTSRow() {
	if pastAfterFTSRow != nil {
		pastAfterFTSRow()
	}
}

// execInsertPastSessionsFTS writes one mirror row. The full rebuild and the
// delta share it so their folding cannot drift: every searchable text column
// carries searchFold's result, matching the query side. The id stays verbatim
// because Search joins match ids back to the resident rows, and the state
// directory stays verbatim because it is UNINDEXED.
func (i *PastIndex) execInsertPastSessionsFTS(ctx context.Context, stmt *sql.Stmt, entry PastEntry, prompt string, rank int) error {
	row := entry.row
	if id := sha256.Sum256([]byte(prompt)); id != entry.promptID {
		i.promptIDs[row.ID] = id
	}
	result, err := stmt.ExecContext(ctx, row.ID, searchFold(row.Name), searchFold(prompt), searchFold(row.WorkingDir), entry.StateDir, rank)
	if err != nil {
		return err
	}
	i.ftsRowIDs[rank], err = result.LastInsertId()
	return err
}

// resolveFTSPrompt returns the full prompt to mirror for an entry the current
// scan did not decode. The session metadata is the authority: compaction can
// rewrite OriginalPrompt after the last scan, so a repair never trusts the
// mirror's stored copy. A decode failure falls back to the title prefix the row
// retains rather than failing the whole publish.
func resolveFTSPrompt(entry PastEntry, prompts map[string]string) string {
	if prompt, ok := prompts[entry.row.ID]; ok {
		return prompt
	}
	if entry.row.PromptPrefix == "" {
		return ""
	}
	meta, err := loadSessionMetaForRebuild(entry.StateDir, entry.row.ID)
	if err != nil {
		// A repair keeps serving the title projection rather than failing the
		// whole publish on one unreadable meta.
		return entry.row.PromptPrefix
	}
	return meta.OriginalPrompt
}

func (i *PastIndex) searchFTS(q string) ([]PastEntry, bool) {
	where, args, ok := pastSearchMirrorPredicate(q)
	if !ok {
		return nil, false
	}
	return i.searchFTSWhere(where, args)
}

// searchFTSWhere runs one mirror predicate and joins its ids to entries in
// index order.
func (i *PastIndex) searchFTSWhere(where string, args []any) ([]PastEntry, bool) {
	i.mu.RLock()
	gen, available := i.gen, i.ftsCurrentLocked()
	i.mu.RUnlock()
	if !available || i.dbPath == "" {
		return nil, false
	}
	db, err := i.readHandle()
	if err != nil {
		return nil, false
	}
	// local in-process SQLite query; PastIndex.Search is a context-free API. (noctx)
	rows, err := db.Query(selectPastSessionsFTS+where, args...) //nolint:noctx
	if err != nil {
		return nil, false
	}
	defer func() { _ = rows.Close() }()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false
		}
		ids[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.gen != gen || !i.ftsCurrentLocked() {
		return nil, false
	}
	return i.pastEntriesInIndexOrder(ids), true
}

// pastSearchMirrorTerms returns q's folded, normalized terms.
func pastSearchMirrorTerms(q string) []string {
	return pastSearchTerms(searchFold(strings.TrimSpace(q)))
}

// pastSearchMirrorWhere builds a bounded instr predicate requiring every term
// to appear in one of the mirror's searchable columns.
func pastSearchMirrorWhere(terms []string) (string, []any) {
	clauses := make([]string, 0, len(terms))
	args := make([]any, 0, len(terms)*4)
	for _, term := range terms {
		clauses = append(clauses, `(instr(name, ?) > 0 OR instr(original_prompt, ?) > 0 OR instr(working_dir, ?) > 0 OR instr(lower(id), ?) > 0)`)
		args = append(args, term, term, term, term)
	}
	return strings.Join(clauses, " AND "), args
}

// pastSearchMirrorPredicate selects the one mirror predicate for q. Trigram
// queries use MATCH; a normalized short code literal (such as "f#", or one a
// trailing-punctuation trim shortened below the trigram minimum) uses the
// mirror substring predicate so it searches the same fields with or without
// that punctuation. Ordinary short queries return ok=false for the resident
// fallback.
func pastSearchMirrorPredicate(q string) (string, []any, bool) {
	if query := pastFTSQuery(q); query != "" {
		return pastFTSMatchPredicate, []any{query}, true
	}
	terms := pastSearchMirrorTerms(q)
	if pastFTSQueryUntrimmed(q) == "" && !pastSearchHasShortCodeLiteral(terms) {
		return "", nil, false
	}
	where, args := pastSearchMirrorWhere(terms)
	if where == "" {
		return "", nil, false
	}
	return where, args, true
}

// pastSearchHasShortCodeLiteral reports whether any normalized term is a
// mixed-token code literal below the trigram minimum, such as "f#" or "c#",
// which the mirror can still match against its folded text.
func pastSearchHasShortCodeLiteral(terms []string) bool {
	for _, term := range terms {
		if utf8.RuneCountInString(term) >= 3 {
			continue
		}
		tokens := pastSearchTokens(term)
		if len(tokens) > 0 && pastSearchKeepsLiteral(term, tokens) {
			return true
		}
	}
	return false
}

// IsIndexWordRune reports whether r is a word rune: a letter or a digit, the
// boundary the FTS5 unicode61 tokenizers of the past_sessions and messages
// indexes draw in practice. Everything else, "_" included, separates words.
// SearchTokens and the search snippet's word split share this one rule, so the
// words a query looks for are exactly the words the snippet can mark.
func IsIndexWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// SearchTokens splits a search into the lowercased words it looks for: the
// runs of letters and digits the index tokenizer keeps. Everything else, "_"
// and FTS5's own query syntax included, separates words, so no search can be
// read as an FTS5 operator.
func SearchTokens(q string) []string {
	return strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !IsIndexWordRune(r)
	})
}

// quotedSpans are q's spans between paired double quotes, in order: the text
// between the first and second quote, the third and fourth, and so on.
func quotedSpans(q string) []string {
	var spans []string
	for i, span := range strings.Split(q, `"`) {
		if i%2 == 1 {
			spans = append(spans, span)
		}
	}
	return spans
}

// SearchPhrase is the words of q's first quoted span, as SearchTokens reads
// them, or nil when q quotes no word. ftsQuery matches them as one phrase, so
// a hit's snippet anchors on them rather than on an earlier word that merely
// shares a prefix with one of them.
func SearchPhrase(q string) []string {
	for _, span := range quotedSpans(q) {
		if tokens := SearchTokens(span); len(tokens) > 0 {
			return tokens
		}
	}
	return nil
}

// pastSearchTokens splits a past-session search into words the way the trigram
// mirror indexes them: SearchTokens' letter/digit runs, with every Unicode mark
// — nonspacing and spacing alike — kept attached to the letter it modifies.
// Splitting at a mark would leave a Thai or Devanagari word as fragments too
// short to reach the mirror.
func pastSearchTokens(q string) []string {
	split := strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !IsIndexWordRune(r) && !unicode.IsMark(r)
	})
	// A run of marks with no letter or digit to modify is not a word: the
	// variation selector in "☀️" must not become a search term, or every emoji
	// query would match every row that carries a selector.
	words := split[:0]
	for _, token := range split {
		for _, r := range token {
			if IsIndexWordRune(r) {
				words = append(words, token)
				break
			}
		}
	}
	return words
}

// pastSearchTerms splits folded query text into the terms a search requires.
// Both the trigram query and the resident scan use it, so the two paths cannot
// disagree about word boundaries: "auth-service" and "auth service" ask the
// same question, and the resident scan no longer insists on the literal
// hyphenated string the mirror already split. A term containing a slash names
// a path fragment and stays whole apart from trailing sentence punctuation,
// so "work/repo" cannot match "/work/monorepo". Punctuation-only text stays
// one literal term with its spaces kept: "{ }" describes an empty block, not
// two brace terms, and standalone punctuation such as "..." stays whole.
// Trailing sentence punctuation trims only after a word or code-token ending.
func pastSearchTerms(folded string) []string {
	return pastSearchTermsSplit(folded, true)
}

// pastSearchTermsUntrimmed is pastSearchTerms without trailing sentence
// punctuation trimming, matching what the trigram mirror indexed before the
// trim was introduced.
func pastSearchTermsUntrimmed(folded string) []string {
	return pastSearchTermsSplit(folded, false)
}

func pastSearchTermsSplit(folded string, trimTrailing bool) []string {
	if len(pastSearchTokens(folded)) == 0 {
		if trimTrailing {
			if trimmed := trimPastSearchTrailingPunctuation(folded); trimmed != "" {
				folded = trimmed
			}
		}
		return []string{folded}
	}
	terms := []string{}
	for term := range strings.FieldsSeq(folded) {
		if strings.ContainsRune(term, '/') {
			if trimTrailing {
				term = trimPastSearchTrailingPunctuation(term)
			}
			terms = append(terms, term)
			continue
		}
		for _, piece := range strings.FieldsFunc(term, isPastSearchListSeparator) {
			// Trailing sentence punctuation is stripped from each piece when
			// it follows a word or code-token ending, so "C++. Rust" yields
			// "C++" while ".+?" and "src/file.?" stay literal.
			if trimTrailing {
				piece = trimPastSearchTrailingPunctuation(piece)
			}
			tokens := pastSearchTokens(piece)
			if len(tokens) == 0 {
				// Standalone punctuation between words separates them; requiring
				// it literally would make "UI - flicker" miss "UI rendering
				// flicker". A punctuation-only query is handled above as one
				// literal term, so this only drops internal separators.
				continue
			}
			if pastSearchKeepsLiteral(piece, tokens) {
				terms = append(terms, piece)
				continue
			}
			terms = append(terms, tokens...)
		}
	}
	return terms
}

// trimPastSearchTrailingPunctuation strips trailing sentence punctuation from
// a term only when the text before it ends in a word character or a recognized
// code-token ending ("++", "#", "%"); otherwise the punctuation is part of the
// literal. Punctuation separated from the literal by whitespace is standalone
// sentence punctuation and is dropped with that whitespace.
func trimPastSearchTrailingPunctuation(term string) string {
	for len(term) > 0 {
		// An attached ellipsis is one sentence ending when the text before it
		// ends in an eligible word or code-token ending.
		if base := strings.TrimRight(term, "."); len(term)-len(base) >= 3 {
			if trimmed := strings.TrimRightFunc(base, unicode.IsSpace); trimmed != base {
				return trimmed
			}
			if pastSearchTokenEnding(base) {
				term = base
				continue
			}
		}
		// A run of exclamation/question marks is sentence punctuation when
		// the text before it ends in an eligible word or code-token ending.
		if base := strings.TrimRight(term, "!?"); base != term {
			if trimmed := strings.TrimRightFunc(base, unicode.IsSpace); trimmed != base {
				return trimmed
			}
			if !pastSearchTokenEnding(base) {
				return term
			}
			term = base
			continue
		}
		if term[len(term)-1] != '.' {
			return term
		}
		base := term[:len(term)-1]
		if trimmed := strings.TrimRightFunc(base, unicode.IsSpace); trimmed != base {
			return trimmed
		}
		if !pastSearchTokenEnding(base) {
			return term
		}
		term = base
	}
	return term
}

func pastSearchTokenEnding(s string) bool {
	if s == "" {
		return false
	}
	last, _ := utf8.DecodeLastRuneInString(s)
	return IsIndexWordRune(last) || strings.HasSuffix(s, "++") || last == '#' || last == '%'
}

// isPastSearchListSeparator reports the punctuation that ends a search term
// even when operator punctuation precedes it: "C++, Rust" asks for C++ and
// Rust. The tokenizer already treats every one as a word boundary; splitting
// the field here keeps the literal branch from swallowing the boundary.
func isPastSearchListSeparator(r rune) bool {
	return r == ',' || r == ';' || r == ':'
}

// pastSearchKeepsLiteral reports whether term stays one literal: letter runs
// all shorter than a trigram joined by operator punctuation ("c++", "f#") name
// a token of their own, and splitting would search the bare letter instead.
// Word-separating punctuation (the comma in "UI, settings") still splits.
func pastSearchKeepsLiteral(term string, tokens []string) bool {
	for _, token := range tokens {
		if utf8.RuneCountInString(token) >= 3 {
			return false
		}
	}
	for _, r := range term {
		if IsIndexWordRune(r) {
			continue
		}
		if unicode.IsSymbol(r) || strings.ContainsRune("#&%@", r) {
			return true
		}
	}
	return false
}

// ftsQuery is q as an FTS5 match for a unicode61-tokenized index (the messages
// mirror): every word of it, all required. A word outside quotes matches as a
// prefix. Words inside quotes match as one phrase: whole words, together, in
// order. A quote left open runs to the end of q.
func ftsQuery(q string) string {
	var parts []string
	// Split hands the quoted spans odd indexes: text between the first and
	// second quote, the third and fourth, and so on.
	for i, span := range strings.Split(q, `"`) {
		tokens := SearchTokens(span)
		if len(tokens) == 0 {
			continue
		}
		if i%2 == 1 {
			parts = append(parts, `"`+strings.Join(tokens, " ")+`"`)
			continue
		}
		for _, token := range tokens {
			parts = append(parts, token+"*")
		}
	}
	return strings.Join(parts, " AND ")
}

// pastFTSQuery is q as a match over the trigram-tokenized past mirror: every
// word of it as a quoted phrase, all required, so each word matches anywhere
// inside a field. A term containing a slash names a path fragment, so it stays
// one literal phrase: splitting "work/repo" into words would let it match
// "/work/monorepo". A word shorter than a trigram produces no token at all, and
// dropping it would silently turn an AND into a narrower search of the other
// words, so the whole query is left to the resident-row scan instead ("").
func pastFTSQuery(q string) string {
	folded := searchFold(strings.TrimSpace(q))
	return pastFTSQueryForTerms(pastSearchTerms(folded))
}

// pastFTSQueryUntrimmed is the mirror query for q before trailing sentence
// punctuation is trimmed.
func pastFTSQueryUntrimmed(q string) string {
	folded := searchFold(strings.TrimSpace(q))
	return pastFTSQueryForTerms(pastSearchTermsUntrimmed(folded))
}

func pastFTSQueryForTerms(terms []string) string {
	parts := []string{}
	for _, term := range terms {
		// A term shorter than a trigram produces no token at all, and dropping
		// it would silently turn an AND into a narrower search of the other
		// terms, so the whole query is left to the resident-row scan instead.
		if utf8.RuneCountInString(term) < 3 {
			return ""
		}
		parts = append(parts, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " AND ")
}

// searchFold lowercases s and strips combining marks that follow a Latin
// letter, matching the diacritic folding the trigram mirror applies through
// remove_diacritics. The resident fallback answers short queries the mirror
// cannot tokenize, so without it a query such as "re" would stop finding a
// title saved as "Réconciliation". Marks after other scripts' letters stay:
// in kana they distinguish letters, and stripping them would make "パン"
// match "ハンバーガー". The result is recomposed to NFC so a decomposed
// syllable is not a substring prefix of a longer one (의사 inside 의상).
func searchFold(s string) string {
	lower := strings.ToLower(s)
	if isASCII(lower) {
		return lower
	}
	var b strings.Builder
	b.Grow(len(lower))
	latin := false
	for _, r := range norm.NFD.String(lower) {
		if unicode.Is(unicode.Mn, r) {
			if latin {
				continue
			}
		} else {
			latin = unicode.Is(unicode.Latin, r)
		}
		b.WriteRune(r)
	}
	return norm.NFC.String(b.String())
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// matches applies the same folded, per-term substring test the mirror uses:
// every term pastSearchTerms yields must appear in some searchable field. The
// resident scan answers queries with a word too short for the trigram mirror,
// and the mirror ANDs words, so requiring the whole query as one contiguous
// string would make "ui flicker" miss "UI rendering flicker". Using the same
// splitter as the mirror keeps "ui-flicker" finding the same rows. A path-like
// "/work/a" stays one term, so a stray "a" inside another row's text cannot
// pull it into the results.
// Folding matches the mirror too, so "re" still finds "Réconciliation" and a
// decomposed syllable is not a prefix of a longer one.
func matches(row PastRow, query string) bool {
	folded := searchFold(strings.TrimSpace(query))
	terms := pastSearchTerms(folded)
	fields := [...]string{
		searchFold(row.Name),
		searchFold(row.PromptPrefix),
		searchFold(row.ID),
		searchFold(row.WorkingDir),
	}
	for _, term := range terms {
		found := false
		for _, field := range fields {
			if strings.Contains(field, term) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// MatchIDs returns the subset of ids whose indexed entry matches q by the same
// rules Search applies: a successful FTS answer is authoritative, and the
// resident substring scan answers only when the mirror cannot (a term too short
// to tokenize, an unavailable mirror, or an empty query). It resolves all ids
// in one pass; hubSearch uses it to answer every live session's own prompt
// match with a single lookup, rather than fetching the whole match set or
// querying once per session (#2873). An id absent from the index cannot appear
// in Search's results, so it never matches. A nil index matches nothing.
func (i *PastIndex) MatchIDs(ids []string, q string) map[string]bool {
	out := map[string]bool{}
	if i == nil || len(ids) == 0 {
		return out
	}
	lower := strings.ToLower(strings.TrimSpace(q))
	candidateIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		_, ok := i.FindForRead(id)
		if !ok {
			continue
		}
		candidateIDs = append(candidateIDs, id)
	}
	if ftsIDs, ok := i.ftsMatchIDs(lower, candidateIDs); ok {
		for _, id := range ftsIDs {
			out[id] = true
		}
		return out
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	for _, id := range candidateIDs {
		i.residentProbeNotify()
		if e, ok := i.byID[id]; ok && (lower == "" || matches(e.Row(), lower)) {
			out[e.row.ID] = true
		}
	}
	return out
}

// ftsMatchIDs returns the ids among ids the FTS mirror holds as matches for q,
// the same query rule Search's FTS path applies. It chunks the id list
// the way writeFTSTx chunks deletes, so a large live roster cannot exceed
// SQLite's bound-parameter ceiling. A partial read is not authoritative — it
// would silently drop live sessions whose match is discoverable only through
// FTS — so any error reports ok=false and MatchIDs falls back to the substring
// scan alone.
func (i *PastIndex) ftsMatchIDs(q string, ids []string) ([]string, bool) {
	if len(ids) == 0 {
		return nil, false
	}
	where, args, ok := pastSearchMirrorPredicate(q)
	if !ok {
		return nil, false
	}
	return i.ftsMatchIDsWhere(where, args, ids)
}

func (i *PastIndex) ftsMatchIDsWhere(where string, whereArgs []any, ids []string) ([]string, bool) {
	i.ensureFTSFresh()
	i.mu.RLock()
	gen, available := i.gen, i.ftsCurrentLocked()
	i.mu.RUnlock()
	if !available || i.dbPath == "" {
		return nil, false
	}
	db, err := i.readHandle()
	if err != nil {
		return nil, false
	}
	var out []string
	for start := 0; start < len(ids); start += ftsDeleteChunk {
		end := min(start+ftsDeleteChunk, len(ids))
		chunk := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(whereArgs)+len(chunk))
		args = append(args, whereArgs...)
		for _, id := range chunk {
			args = append(args, id)
		}
		// local in-process SQLite query; PastIndex.Search is a context-free API. (noctx)
		rows, err := db.Query(selectPastSessionsFTS+where+` AND id IN (`+placeholders+`)`, args...) //nolint:noctx
		if err != nil {
			return nil, false
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, false
			}
			out = append(out, id)
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return nil, false
		}
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	return out, i.gen == gen && i.ftsCurrentLocked()
}

// SeedForTest replaces the in-memory index with the given metas (StateDir left
// blank). Test-only seam; production always goes through Rebuild.
func (i *PastIndex) SeedForTest(metas []schema.SessionMeta) {
	i.mu.Lock()
	defer i.mu.Unlock()
	// A fresh backing array, like every other install: a reader may still hold
	// the slice the index published before this seed, and that slice must not
	// change under it.
	i.all = nil
	i.byID = map[string]PastEntry{}
	i.gen++
	for _, m := range metas {
		pe := NewPastEntryFromMeta(m, "")
		i.all = append(i.all, pe)
		i.byID[m.ID] = pe
	}
	sortPastEntries(i.all)
}

// RecentModels returns up to limit distinct (provider, model) pairs for the
// model picker's "Recent" group, ordered by global recency — the same
// most-recently-updated-first order the rest of the index uses
// (session_order.go's sessionMetaLess) — not scoped to any one project or
// harness. ProfileID is the provider instance name (mirrors
// appwire.ModelDescriptor.Provider); entries with a blank ProfileID or Model
// are skipped, as are delegate sessions (IsSubagent): a delegate's model is
// inherited or overridden at spawn, never chosen in the picker, so its pair
// is machinery noise rather than a recents signal — the same delegate
// exclusion RecentProjectDirs applies. Deduped on the pair's first (most
// recent) occurrence.
func (i *PastIndex) RecentModels(limit int) []appwire.ModelDescriptor {
	if limit <= 0 {
		return nil
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	seen := make(map[string]bool, limit)
	var out []appwire.ModelDescriptor
	for _, e := range i.all {
		row := e.row
		if row.IsSubagent {
			continue
		}
		provider := strings.TrimSpace(row.ProfileID)
		model := strings.TrimSpace(row.Model)
		if provider == "" || model == "" {
			continue
		}
		key := provider + "/" + model
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, appwire.ModelDescriptor{Provider: provider, Model: model})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// RecentProjectDirs returns up to limit distinct project working directories
// for the session creation flows' path dropdown (issue #35), ordered by
// actual recency of use: the index's most-recently-updated-first session
// order (session_order.go's sessionMetaLess — a session's UpdatedAt is its
// last activity moment), not directory mtime. Entries with a blank WorkingDir
// are skipped, as are entries whose WorkingDir no longer exists on disk
// (issue #50) — a deleted project directory would otherwise linger in the
// dropdown until it failed later at spawn/submit validation. Session
// machinery is excluded: an evener-managed worktree lane (WorktreeManaged —
// the delegate isolation and manage_worktree task lanes) has its WorkingDir
// replaced by the project it was entered from (WorktreeRestoreRoot, following
// EffectiveWorkingDir in tree.go, the spec §7 shared mechanism) when that is
// known, and is skipped when it is not; a delegate session (IsSubagent) is
// skipped too, because its dir is either its parent's project — which the
// parent session's own row already surfaces — or an isolation lane. That
// leaves one deliberate divergence from EffectiveWorkingDir: a worktree
// entered by path but not managed (WorktreePath set, WorktreeManaged false)
// keeps its raw path here, since recents answers "which dirs would you spawn
// into next" and that worktree is the user's own checkout, while §7's
// grouping/resume remaps it to its restore root. Deduped on the dir's first
// (most recent) occurrence.
func (i *PastIndex) RecentProjectDirs(limit int) []string {
	if limit <= 0 {
		return nil
	}
	// Collect every distinct candidate dir under the lock, then stat after
	// releasing it: os.Stat on a hung network mount can block indefinitely,
	// and holding even the read lock through that would wedge every index
	// writer. Collection cannot stop at limit dirs because the cap applies
	// after the existence filter — a deleted dir must not consume a slot.
	i.mu.RLock()
	seen := make(map[string]bool, len(i.all))
	candidates := make([]string, 0, len(i.all))
	for _, e := range i.all {
		row := e.row
		dir := strings.TrimSpace(row.WorkingDir)
		if row.IsSubagent {
			continue
		}
		if row.WorktreeManaged {
			dir = strings.TrimSpace(row.WorktreeRestoreRoot)
		}
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		candidates = append(candidates, dir)
	}
	i.mu.RUnlock()

	var out []string
	for _, dir := range candidates {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			continue
		}
		out = append(out, dir)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// pastFindProbeAttempts bounds how many times Find re-probes when a Rebuild
// swaps the index during its probe (see foldOne): after the bound it reports a
// miss rather than a stale probe.
const pastFindProbeAttempts = 3

// Lookup returns the indexed entry for sessionID. Unlike Find it is a pure map
// read: it never probes the disk on a miss and never changes the index, so an
// id that is on disk but not yet folded in is reported absent.
func (i *PastIndex) Lookup(sessionID string) (PastEntry, bool) {
	return i.findCached(sessionID)
}

// RootIndex returns the lineage index over the current entries, rebuilt only
// when the index has changed since the last call.
func (i *PastIndex) RootIndex() *RootIndex {
	i.mu.RLock()
	if i.rootIndex != nil && i.rootIndexGen == i.gen {
		cached := i.rootIndex
		i.mu.RUnlock()
		return cached
	}
	metas := make([]schema.SessionMeta, 0, len(i.all))
	for _, e := range i.all {
		metas = append(metas, e.row.Meta())
	}
	gen := i.gen
	i.mu.RUnlock()

	built := NewRootIndex(metas)
	i.mu.Lock()
	if i.gen == gen {
		i.rootIndex, i.rootIndexGen = built, gen
	}
	i.mu.Unlock()
	return built
}

// CurrentSession names the session that answers for the conversation id belongs
// to, from the saved record alone (see RootIndex.CurrentSession).
func (i *PastIndex) CurrentSession(id string) string {
	return i.RootIndex().CurrentSession(id)
}

// RefSession names the session a ref with the thread ID id stands for. The ID
// that opened a conversation stands for whichever session answers for it now; a
// replacement's ID is no conversation's ref and names that session, whose
// history stays readable under it after the next thread/clear.
func (i *PastIndex) RefSession(id string) string {
	if entry, ok := i.Lookup(id); ok {
		if _, replacement := takenOverRef(id, entry.row.WorkspaceRef); replacement {
			return id
		}
	}
	return i.CurrentSession(id)
}

// FindConversation is Find for a ref's thread ID (see RefSession).
func (i *PastIndex) FindConversation(id string) (PastEntry, bool) {
	return i.Find(i.RefSession(id))
}

// ConfirmAbsent reports whether a fresh disk probe establishes that no project
// holds this session's metadata. A Find miss alone cannot establish absence:
// unreadable or corrupt metadata also produces a miss.
func (i *PastIndex) ConfirmAbsent(sessionID string) bool {
	if identifier.ValidateSessionID(sessionID) != nil || i.stateGlob == "" {
		return false
	}
	_, _, found, determinate := i.probeOne(sessionID)
	return !found && determinate
}

// Find returns the entry for a given session_id.
func (i *PastIndex) Find(sessionID string) (PastEntry, bool) {
	return i.find(sessionID, true)
}

// FindForRead folds a saved history miss without waiting for search to catch up.
func (i *PastIndex) FindForRead(sessionID string) (PastEntry, bool) {
	return i.find(sessionID, false)
}

func (i *PastIndex) find(sessionID string, publishSearch bool) (PastEntry, bool) {
	if identifier.ValidateSessionID(sessionID) != nil {
		return PastEntry{}, false
	}
	if e, ok := i.findCached(sessionID); ok {
		return e, true
	}
	if sessionID == "" || i.stateGlob == "" {
		return PastEntry{}, false
	}
	if i.afterFindCacheMiss != nil {
		i.afterFindCacheMiss()
	}
	// Hold a pin for the whole probe loop so unpinProbe cannot prune this id's
	// generation entry while a value captured below may still be compared.
	i.pinProbe(sessionID)
	defer i.unpinProbe(sessionID)
	for range pastFindProbeAttempts {
		i.mu.RLock()
		probeRebuildGen := i.rebuildGen
		probeIDGen := i.idGen[sessionID]
		i.mu.RUnlock()
		entry, prompt, found, determinate := i.probeOne(sessionID)
		if !found {
			if !determinate {
				// An indeterminate miss (corrupt meta, unlistable dir) is not
				// proof of deletion; never evict a valid cached row for it. A
				// concurrent fold or Rebuild may have indexed this id between the
				// top-level cache miss and this probe, so consult the index once
				// more and return a row it now holds: that only reads the cache,
				// it never evicts, so the indeterminate guarantee is untouched.
				if live, ok := i.findCached(sessionID); ok {
					return live, true
				}
				return PastEntry{}, false
			}
			// Evict only if this id's index state still matches what the probe
			// observed; a Rebuild swap, a concurrent fold, or another eviction may
			// have published a row the probe never saw (a session deleted and
			// recreated, or one a racing lookup just indexed), which deleting
			// would drop. Re-probe instead.
			if !i.evict(sessionID, probeRebuildGen, probeIDGen, publishSearch) {
				continue
			}
			return PastEntry{}, false
		}
		if i.afterFindProbe != nil {
			i.afterFindProbe()
		}
		if !i.foldOne(entry, prompt, probeRebuildGen, probeIDGen, publishSearch) {
			// A Rebuild swapped in a new index during the probe; its view is newer
			// than ours, so re-probe against it rather than guess deletion vs
			// creation.
			continue
		}
		// foldOne may have kept a strictly newer indexed row — a concurrent Rebuild
		// swapped it in after this Find's cache lookup missed, or another fold won
		// the id — so return what the index actually holds.
		if live, ok := i.findCached(sessionID); ok {
			return live, true
		}
		return PastEntry{}, false
	}
	// Contended on every attempt: report a miss rather than a stale probe.
	return PastEntry{}, false
}

// pinProbe marks an in-flight probe for id so its per-id generation fence cannot
// be pruned while a captured value may still be compared. The count lets
// concurrent probes for the same id coexist; the last one to unpin prunes.
func (i *PastIndex) pinProbe(id string) {
	i.mu.Lock()
	i.probePins[id]++
	i.mu.Unlock()
}

// unpinProbe releases a probe's pin. When it was the last in-flight probe for an
// id that is no longer indexed, the id's generation entry is dropped: with no
// probe left to compare against it the entry can never be observed again, and a
// future probe starts from a fresh generation. The id cannot be re-fenced
// incorrectly after pruning: an entry is dropped only when no probe remains to
// compare against it, and while any probe is in flight the entry survives
// untouched by pruning, so every captured value is compared against the very
// entry it was read from.
func (i *PastIndex) unpinProbe(id string) {
	i.mu.Lock()
	if i.probePins[id] <= 1 {
		delete(i.probePins, id)
		if _, ok := i.byID[id]; !ok {
			delete(i.idGen, id)
		}
	} else {
		i.probePins[id]--
	}
	i.mu.Unlock()
}

// evict removes an id the disk no longer holds, but only while this id's index
// state still matches what the caller's probe observed: a Rebuild swap or any
// other mutation of this id's row (a concurrent fold or update, or a prior
// eviction) between the check and this call means the row may be one the probe
// never saw, so it declines and the caller re-probes. Returns whether it acted.
func (i *PastIndex) evict(id string, expectedRebuildGen, expectedIDGen uint64, publishSearch bool) bool {
	i.mu.Lock()
	if i.rebuildGen != expectedRebuildGen || i.idGen[id] != expectedIDGen {
		i.mu.Unlock()
		return false
	}
	// Bump unconditionally, even when the row is absent: a cache-miss Find
	// reaches eviction with the row absent from byID, yet its invalidation must
	// still fence in-flight probes for this id.
	i.idGen[id]++
	if _, ok := i.byID[id]; !ok {
		i.mu.Unlock()
		return true
	}
	delete(i.byID, id)
	fresh := make([]PastEntry, 0, len(i.all))
	for _, e := range i.all {
		if e.row.ID != id {
			fresh = append(fresh, e)
		}
	}
	i.all = fresh
	i.gen++ // supersede any in-flight publisher (FTS + fingerprint)
	gen := i.gen
	all := i.all
	i.mu.Unlock()
	i.publishAndSignal(context.Background(), all, nil, gen, i.takesMirrorNow(publishSearch))
	return true
}

// FindIndexed returns the entry the index already holds for sessionID. Unlike
// Find it never probes the disk, so a caller that may be asked about unknown ids
// repeatedly (a navigation read) does no I/O on a miss.
func (i *PastIndex) FindIndexed(sessionID string) (PastEntry, bool) {
	return i.findCached(sessionID)
}

func (i *PastIndex) findCached(sessionID string) (PastEntry, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	e, ok := i.byID[sessionID]
	return e, ok
}

// StateDirs returns the project state directories the indexed sessions live in,
// without listing any directory.
func (i *PastIndex) StateDirs() []string {
	seen := map[string]bool{}
	var dirs []string
	for _, entry := range i.All() {
		if !seen[entry.StateDir] {
			seen[entry.StateDir] = true
			dirs = append(dirs, entry.StateDir)
		}
	}
	return dirs
}

// globBaseDir returns the directory portion of pattern before its first
// wildcard, or the pattern's own directory when it has none.
func globBaseDir(pattern string) string {
	if i := strings.IndexAny(pattern, "*?["); i >= 0 {
		return filepath.Dir(pattern[:i])
	}
	return filepath.Dir(pattern)
}

// probeOne looks for one session's meta across every project the glob
// matches, reading only that session's meta.json per project — the same file
// and decode Rebuild's list path reads — instead of decoding every meta on
// disk. Like Rebuild's byID map, a session present in several projects
// resolves to the LAST project in glob order.
//
// The bool pair distinguishes an authoritative absence (every matched project
// was listable and its meta read as not-exist) from an indeterminate miss (a
// corrupt meta file, an unlistable sessions dir, or an invalid project id was
// skipped) — the same paths Rebuild skips and reports. Find may evict a cached
// row on the former but must not on the latter, so a transient read error cannot
// drop a valid session.
func (i *PastIndex) probeOne(sessionID string) (PastEntry, string, bool, bool) {
	matches, err := filepath.Glob(i.stateGlob)
	if err != nil {
		return PastEntry{}, "", false, false
	}
	determinate := true
	// filepath.Glob swallows directory read errors and returns no matches, which
	// would otherwise look like an authoritative "no such session". Verify the
	// glob's base directory is readable so a transiently inaccessible projects
	// root is treated as indeterminate rather than evicting valid cached rows.
	// A base that does not exist is a definite absence, not an indeterminate
	// one: only a non-IsNotExist read error (EACCES, EIO) is indeterminate.
	if base := globBaseDir(i.stateGlob); base != "" {
		if _, err := os.ReadDir(base); err != nil && !os.IsNotExist(err) {
			determinate = false
		}
	}
	var found PastEntry
	var foundPrompt string
	for _, project := range matches {
		if identifier.ValidateProjectID(filepath.Base(project)) != nil {
			determinate = false
			continue
		}
		// Rebuild's gate, shared rather than copied: ListSessionMetas skips
		// a project whose sessions dir cannot be listed (a traversable but
		// unlistable dir fails the list while reading a meta by its known
		// path still succeeds — without the gate, Find would fold a session
		// Rebuild keeps dropping, flapping the index every cycle). The
		// OS fs matches the filesystem LoadSessionMeta below reads through;
		// PastIndex.fs is a different seam (FTS scaffolding).
		if !schema.SessionsDirListable(afero.NewOsFs(), project) {
			determinate = false
			continue
		}
		meta, err := schema.LoadSessionMeta(project, sessionID)
		if err != nil {
			// A missing meta is a conclusive "absent here"; any other read or
			// decode error leaves the project's contribution unknown.
			if !errors.Is(err, os.ErrNotExist) {
				determinate = false
			}
			continue
		}
		found = NewPastEntryFromMeta(meta, project)
		foundPrompt = meta.OriginalPrompt
	}
	return found, foundPrompt, found.Row().ID != "", determinate
}

// foldOne inserts a probed entry into the in-memory index with the same
// allocate-then-swap discipline and publish tail as UpdateMeta (the sorted
// slice Rebuild may still be reading must not be mutated in place); the one
// difference is that it inserts an id the index has never seen, where
// UpdateMeta replaces an existing one.
//
// probeRebuildGen and probeIDGen are the index's rebuildGen and the probed id's
// idGen when the probe read the session. A Rebuild that swapped in a new index
// since that read leaves the probe's view ambiguous (the swap either dropped the
// session or listed its project before the session existed), and a mutation of
// this id since the read — an eviction proving the disk no longer holds it, or a
// concurrent fold/update that already indexed it — means the probe's view is
// superseded; either way foldOne declines (returns false) and the caller
// re-probes the disk. Checking both under this same lock keeps the decision
// atomic with the insert. Returns true when the entry was folded or an
// at-least-as-fresh indexed row was kept.
func (i *PastIndex) foldOne(entry PastEntry, prompt string, probeRebuildGen, probeIDGen uint64, publishSearch bool) bool {
	i.mu.Lock()
	if i.rebuildGen != probeRebuildGen || i.idGen[entry.row.ID] != probeIDGen {
		i.mu.Unlock()
		return false
	}
	old, ok := i.byID[entry.row.ID]
	if ok && !metaNewer(entry.row.Meta(), old.row.Meta()) {
		// A concurrent Rebuild indexed it first and its row is at least as fresh
		// as the probe's; keep it. The reverse — the scan read v1, an external
		// writer then bumped the meta to v2, and the probe read v2 — must not keep
		// the stale scanned row, so the freshness check falls through to replace.
		i.mu.Unlock()
		return true
	}
	i.byID[entry.row.ID] = entry
	fresh := make([]PastEntry, 0, len(i.all)+1)
	for _, e := range i.all {
		if e.row.ID != entry.row.ID {
			fresh = append(fresh, e)
		}
	}
	fresh = insertSorted(fresh, entry)
	i.all = fresh
	all := i.all
	i.idGen[entry.row.ID]++
	i.gen++
	gen := i.gen
	i.mu.Unlock()
	i.publishAndSignal(context.Background(), all, map[string]string{entry.row.ID: prompt}, gen, i.takesMirrorNow(publishSearch))
	return true
}

// metaNewer reports whether a is a newer revision of the same session than b.
// Revision, bumped on every save by schema.saveSessionMetaLocked, is the
// authoritative order: a fork tag (ForkLabel) or an ObservedBy append re-saves
// without advancing UpdatedAt or NameUpdatedAt, so timestamps alone cannot
// order those. Timestamps remain the fallback for metas written before Revision
// existed, and an undecidable tie returns false so foldOne keeps the indexed row
// rather than clobbering it with a probe whose order cannot be established.
func metaNewer(a, b schema.SessionMeta) bool {
	// Revision orders two revisioned rows. A row written before the field
	// existed has Revision 0 and no revision order, so it must fall back to
	// timestamps rather than lose to every revisioned row.
	if a.Revision != 0 && b.Revision != 0 && a.Revision != b.Revision {
		return a.Revision > b.Revision
	}
	if a.UpdatedAt.After(b.UpdatedAt) {
		return true
	}
	if b.UpdatedAt.After(a.UpdatedAt) {
		return false
	}
	if a.NameUpdatedAt.After(b.NameUpdatedAt) {
		return true
	}
	if b.NameUpdatedAt.After(a.NameUpdatedAt) {
		return false
	}
	// Timestamps tie. A mixed pair (Revision 0 vs nonzero) is a legacy row and
	// its first re-save — the revisioned side is the newer version. Any other
	// tie carries no order, so keep the indexed row rather than clobber it.
	if a.Revision != b.Revision {
		return a.Revision != 0
	}
	return false
}
