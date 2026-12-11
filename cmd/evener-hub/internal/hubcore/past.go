package hubcore

import (
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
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
	row      PastRow
	StateDir string // the project's state-dir root (parent of `sessions/`)
}

// NewPastEntryFromMeta builds an entry from a session's full metadata. A caller
// that already holds a meta the index has not folded (a session found by an
// unindexed disk probe) needs the same entry shape the index serves.
func NewPastEntryFromMeta(meta schema.SessionMeta, stateDir string) PastEntry {
	return PastEntry{row: rowFromMeta(meta), StateDir: stateDir}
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
	fts  bool
	// gen is a monotonic generation bumped under mu by every index-mutating
	// swap (Rebuild, UpdateMeta, foldOne, SeedForTest). A publisher captures the
	// generation of the snapshot it built and abandons its (FTS + fingerprint)
	// write once a newer mutation has superseded it, so an older snapshot can
	// never clobber a fresher one's mirror or lock the mirror into stale data.
	gen uint64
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
	// failedPrompts holds prompt text a publish read but could not write. The
	// scan decoded those metas before the failure and memoized their file
	// identities, so no later scan re-reads that text; every following publish
	// merges this map (fresh scan prompts win on conflict) until one succeeds.
	// Without it the mirror keeps the pre-rewrite prompt and search answers with
	// text the session no longer has. Guarded by ftsMu; only touched inside
	// publishFTS.
	failedPrompts map[string]string
	// ftsOwner is this PastIndex instance's random identity and ftsSeq counts
	// its successful FTS writes; lastSeq is the seq of the most recent one.
	// Together (owner, seq) is the baseline token stored in the dedicated
	// past_sessions_fts_state row: a delta accepts the table only when it
	// carries exactly (ftsOwner, lastSeq), so a restored or foreign index.db —
	// even one with the same row count, or a backup from an earlier run of this
	// binary or another instance, whose owner differs — is detected as stale,
	// while a same-instance restore at the exact last write is identical
	// content and harmless. The token lives in its own table, not the shared
	// DB header: index.db is also written by the archive/favorite/pin stores
	// and the fleet-view migration reserves PRAGMA user_version for schema
	// versioning (see sqlite_dsn.go). Guarded by ftsMu.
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
func (i *PastIndex) Rebuild() (bool, error) {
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
		return i.publishAndSignal(all, prompts, gen), nil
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
// identities behind the decoded entries, the skip reasons for reportSkips, and
// whether the scan reached every project (see RebuildCoveredTree). It also
// returns, keyed by session id, the full prompt of the row it serves: the
// stored row keeps only the title projection, so the FTS publish needs the
// decode's prompt to mirror the whole text, and this is the only decode that
// pays for it.
func (i *PastIndex) scanAll() ([]PastEntry, map[string]PastEntry, map[pastMetaKey]pastMetaIdentity, map[string]string, bool, map[string]string, error) {
	matches, err := filepath.Glob(i.stateGlob)
	if err != nil {
		return nil, nil, nil, nil, false, nil, err
	}
	byID := make(map[string]PastEntry)
	identities := make(map[pastMetaKey]pastMetaIdentity)
	skipped := make(map[string]string)
	prompts := make(map[string]string)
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
				// The winning project's prompt was recorded below; this row
				// serves the id now, so the earlier project's copy must not.
				delete(prompts, file.ID)
				identities[key] = pastMetaIdentity{entry: cached, info: file.Info}
				indexed[file.ID] = true
				continue
			}
			// Decode one listed meta at a time: the scan holds rows, never a
			// project's decoded batch, so peak memory stays bounded by the
			// resident index.
			entry, identity, decoded, prompt := i.decodeListedMeta(project, file.ID, file.Info)
			if !decoded {
				continue
			}
			byID[file.ID] = entry
			indexed[file.ID] = true
			prompts[file.ID] = prompt
			if identity != nil {
				identities[key] = pastMetaIdentity{entry: entry, info: identity}
			}
		}
		if reportUnlistedMetas(project, files, indexed, skipped) {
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
// returns the identity to record for it. decoded is false when the read or
// decode failed. identity is nil when the file moved across the read (the
// post-read stat no longer matches the listing): the entry still serves this
// rebuild, but it is not memoized, so the next rebuild re-reads it instead of
// pinning bytes that did not hold still. prompt is the decode's full
// OriginalPrompt, returned alongside the entry so neither the index nor its
// identity cache retains it.
func (i *PastIndex) decodeListedMeta(project, id string, listed os.FileInfo) (entry PastEntry, identity os.FileInfo, decoded bool, prompt string) {
	meta, err := loadSessionMetaForRebuild(project, id)
	if err != nil {
		return PastEntry{}, nil, false, ""
	}
	entry = NewPastEntryFromMeta(meta, project)
	after, err := statSessionMeta(i.fs, project, id)
	if err != nil || !sameStat(listed, after) {
		return entry, nil, true, meta.OriginalPrompt
	}
	return entry, after, true, meta.OriginalPrompt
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
// It reports whether it refused anything. A refusal is a session the index now
// lacks, so RebuildCoveredTree must count it against coverage: the lister read
// the directory the stamp also read and still could not produce the meta, which
// is precisely a failure the digest does not record.
func reportUnlistedMetas(project string, files []schema.SessionMetaFile, indexed map[string]bool, skipped map[string]string) bool {
	sessionsDir := schema.SessionsDir(project)
	dropped := false
	for _, file := range files {
		if file.Eligible && indexed[file.ID] {
			continue
		}
		reason := "unreadable session meta, or its id disagrees with its filename"
		if !file.Eligible {
			if err := identifier.ValidateSessionID(file.ID); err != nil {
				reason = badSessionID(err)
			}
		}
		skipped[filepath.Join(sessionsDir, file.Info.Name())] = reason
		dropped = true
	}
	return dropped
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
// publishes the change to the FTS mirror incrementally — only the renamed row
// is rewritten, while every other row keeps its stored sort_rank (search
// re-sorts the FTS ∪ memory union from the in-memory index, so a shifted row's
// stale rank is not observable). That keeps the rename response off the full
// disk Rebuild it cannot afford (round-2 A5/B1, round-3 H3). StateDir is
// preserved (rename never moves the files). No-op when the id is not already
// indexed.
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
	i.mu.Lock()
	old, ok := i.byID[id]
	if !ok {
		i.mu.Unlock()
		return false
	}
	if metaNewer(old.row.Meta(), meta) {
		// The indexed row is strictly newer than this update — a concurrent
		// Rebuild, fold, or refresh advanced it — so keep it rather than let a
		// stale rename/refresh overwrite newer metadata.
		i.mu.Unlock()
		return false
	}
	pe := NewPastEntryFromMeta(meta, old.StateDir)
	i.byID[id] = pe
	fresh := make([]PastEntry, 0, len(i.all))
	for _, e := range i.all {
		if e.row.ID != id {
			fresh = append(fresh, e)
		}
	}
	fresh = insertSorted(fresh, pe)
	i.all = fresh
	all := i.all
	i.idGen[id]++
	i.gen++
	gen := i.gen
	i.mu.Unlock()
	return i.publishAndSignal(all, map[string]string{id: meta.OriginalPrompt}, gen)
}

// sortPastEntries orders entries by the rail's order, the rule the live rail
// and the web tree share.
func sortPastEntries(entries []PastEntry) {
	slices.SortStableFunc(entries, sessionRowCompare)
}

// sessionRowCompare is the three-way form of sessionRowLess over past entries
// for slices.SortFunc.
func sessionRowCompare(a, b PastEntry) int { return compareFromLess(a.row, b.row, sessionRowLess) }

// insertSorted returns a new slice with pe inserted at its sorted position
// (per sessionMetaLess). Callers own the lock; the input slice must not be
// aliased by anything a concurrent reader still holds (allocate-then-swap,
// see UpdateMeta's doc).
func insertSorted(entries []PastEntry, pe PastEntry) []PastEntry {
	pos := sort.Search(len(entries), func(k int) bool { return !sessionRowLess(entries[k].row, pe.row) })
	entries = append(entries, PastEntry{})
	copy(entries[pos+1:], entries[pos:])
	entries[pos] = pe
	return entries
}

// publishAndSignal mirrors a freshly-swapped index snapshot into the FTS
// index and rootFingerprint, firing onRootChange when the root fingerprint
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
//
// prompts carries the full prompt of every entry this snapshot decoded or
// loaded, keyed by id. The stored rows hold only a title prefix, so the FTS
// write takes the full text from here; an id absent from prompts keeps the
// text its mirror row already holds (see rebuildFTS and rewriteFTSDelta).
func (i *PastIndex) publishAndSignal(all []PastEntry, prompts map[string]string, gen uint64) bool {
	if i.dbPath != "" {
		i.publishFTS(all, prompts, gen)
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
func (i *PastIndex) RefreshOne(id string) {
	i.mu.RLock()
	entry, ok := i.byID[id]
	i.mu.RUnlock()
	if !ok {
		return
	}
	meta, err := schema.LoadSessionMeta(entry.StateDir, id)
	if err != nil {
		componentlog.New("hub").Error("RefreshOne: load meta", "session", id, "err", err)
		return
	}
	i.UpdateMeta(id, meta)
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
// matches q. The SQLite FTS mirror is the search index: it holds every indexed
// session's full text (trigram-tokenized, so a word matches anywhere inside a
// field), and its answer is served as-is. The resident-row scan is the fallback
// for a query the mirror cannot express — a word shorter than a trigram — and
// for an unavailable mirror; it matches the row's retained fields (name, title
// prefix, id, working dir).
func (i *PastIndex) Search(q string, limit, offset int) []PastEntry {
	i.searchProbeNotify(limit, offset)
	if strings.TrimSpace(q) != "" {
		i.ensureFTSFresh()
		if fts, ok := i.searchFTS(q); ok {
			return i.pastEntriesInIndexOrder(fts, limit, offset)
		}
	}
	return i.searchMemory(q, limit, offset)
}

// SearchAdmitted returns the newest up-to-limit entries that match q and
// satisfy admit, in the Hub session ordering. Unlike Search it applies admit
// before the limit cuts, so the whole match set never lands in the caller's
// hands: hubSearch uses it so the Past group's scope filter runs over the whole
// index while the returned page stays bounded to limit entries (#2873). The FTS
// path resolves the mirror's match id set and re-checks each non-matching row's
// retained fields while streaming, so a repairing mirror does not hide a row
// its name or id still matches; fully bounding that last set is the
// indexed-query design pass #2873 calls for. A nil admit admits everything.
// admit runs under the index's read lock and must not call back into the index;
// it may collect its own side effects.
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
			ftsIDs := make(map[string]struct{}, len(fts))
			for _, e := range fts {
				ftsIDs[e.row.ID] = struct{}{}
			}
			i.mu.RLock()
			defer i.mu.RUnlock()
			out := make([]PastEntry, 0, limit)
			for _, e := range i.all {
				if len(out) == limit {
					break
				}
				if _, ok := ftsIDs[e.row.ID]; ok && admit(e) {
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
		if (lower == "" || matches(e.row, lower)) && admit(e) {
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

// ensureFTSFresh re-publishes the FTS mirror from the current snapshot when it
// is stale (or was never published). The FTS path's readers (Search,
// SearchAdmitted, MatchIDs) call this before querying it. A stale mirror (a
// fold's or rebuild's rebuildFTS lost its SQLITE_BUSY race, or the db was
// briefly unwritable) is repaired here so the FTS path serves every indexed id
// again. While the mirror stays broken every caller re-attempts the full FTS
// write; the first success flips i.fts and the repair stops. The rootFingerprint
// gate keeps the redundant publish from firing onRootChange.
func (i *PastIndex) ensureFTSFresh() {
	i.mu.RLock()
	ftsStale := i.dbPath != "" && !i.fts
	i.mu.RUnlock()
	if ftsStale {
		all, gen := i.installedSnapshot()
		i.publishAndSignal(all, nil, gen)
	}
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
		if matches(e.row, q) {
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

// pastEntriesInIndexOrder returns the entries among matches in the index's
// session ordering, paginated. The mirror orders its hits by its own stored
// rank; a search answer follows the installed order, so this resolves ids
// against the resident index rather than trusting the mirror's order.
func (i *PastIndex) pastEntriesInIndexOrder(matches []PastEntry, limit, offset int) []PastEntry {
	ids := make(map[string]struct{}, len(matches))
	for _, entry := range matches {
		ids[entry.row.ID] = struct{}{}
	}
	if len(ids) == 0 {
		return nil
	}

	i.mu.RLock()
	out := make([]PastEntry, 0, len(ids))
	for _, entry := range i.all {
		if _, ok := ids[entry.row.ID]; ok {
			out = append(out, entry)
		}
	}
	i.mu.RUnlock()
	return paginatePastEntries(out, limit, offset)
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
// next write is a full rebuild from the scan's prompts (the in-memory baseline
// starts empty on every process, so no delta can reach a table this function
// dropped).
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
// ftsMu only orders writes; it does not decide which snapshot may win. Before
// writing, and again before calling the mirror healthy, this checks that gen is
// still the newest mutation (i.gen). A publisher whose snapshot a concurrent
// fold or rename superseded abandons its write outright rather than rewriting
// the mirror back to stale content; the newer publisher owns the mirror and
// Search's repair gate. This is the fold-vs-Rebuild stale-publish race (#724).
func (i *PastIndex) publishFTS(all []PastEntry, prompts map[string]string, gen uint64) {
	if pastBeforePublishFTS != nil {
		pastBeforePublishFTS()
	}
	i.ftsMu.Lock()
	defer i.ftsMu.Unlock()

	i.mu.Lock()
	if i.gen != gen {
		// A newer mutation superseded this snapshot before we could write; the
		// newer publisher owns the mirror. Abandon without touching it.
		i.mu.Unlock()
		return
	}
	// Prompts a failed publish read outlive that attempt: their metas are in the
	// identity cache, so the scan will not decode them again. Publish them with
	// this attempt, with fresh scan text winning on conflict, or the mirror
	// keeps the old text.
	if len(i.failedPrompts) > 0 {
		merged := make(map[string]string, len(i.failedPrompts)+len(prompts))
		maps.Copy(merged, i.failedPrompts)
		maps.Copy(merged, prompts)
		prompts = merged
	}
	healthy := i.fts
	i.fts = false
	i.mu.Unlock()

	var err error
	if healthy && i.published != nil {
		err = i.rewriteFTSDelta(i.published, all, prompts)
		if errors.Is(err, errFTSBaselineStale) {
			// The mirror no longer holds the snapshot the delta was computed
			// against (its DB file was deleted or replaced); rebuild it whole.
			err = i.rebuildFTS(all, prompts)
		}
	} else {
		err = i.rebuildFTS(all, prompts)
	}
	if err != nil {
		// The table may now reflect neither snapshot, so drop the baseline and
		// let the next publish (or Search's repair) do a full rewrite. Keep the
		// prompts this attempt read so that repair writes the new text.
		if len(prompts) > 0 {
			if i.failedPrompts == nil {
				i.failedPrompts = make(map[string]string, len(prompts))
			}
			maps.Copy(i.failedPrompts, prompts)
		}
		i.published = nil
		return
	}
	i.published = all
	i.failedPrompts = nil
	i.mu.Lock()
	// Only call the mirror healthy while this snapshot is still the newest: a
	// mutation that landed during the write leaves a newer snapshot unpublished,
	// so flag the mirror stale for Search to repair.
	i.fts = i.gen == gen
	i.mu.Unlock()
}

// pastBeforePublishFTS, when non-nil, runs at the top of publishFTS just before
// it takes ftsMu. It is a deterministic test seam for interleaving a newer
// mutation between an older publisher's snapshot capture and its write; nil in
// production.
var pastBeforePublishFTS func()

// ftsRowEqual reports whether two entries write identical row content to
// past_sessions_fts. The prompt column is checked separately: a scan decode can
// carry text the projection does not show, so rewriteFTSDelta compares that
// text with the mirror before deciding a row is unchanged. sort_rank is
// deliberately not compared: a row whose only change is its sorted position
// keeps its stored rank. The mirror's internal ORDER BY (searchFTS) is not
// load-bearing — Search resolves the hits against the installed index order
// (pastEntriesInIndexOrder) — so leaving a shifted row untouched is what keeps
// a front insert or a delete from rewriting the tail.
func ftsRowEqual(a, b PastEntry) bool {
	ar, br := a.row, b.row
	return ar.ID == br.ID &&
		ar.Name == br.Name &&
		ar.PromptPrefix == br.PromptPrefix &&
		ar.WorkingDir == br.WorkingDir &&
		a.StateDir == b.StateDir
}

// ftsDeleteChunk bounds how many ids a single IN (...) delete names, staying
// well under SQLite's bound-parameter limit while collapsing many removals into
// one table scan.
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
func (i *PastIndex) rewriteFTSDelta(prev, next []PastEntry, prompts map[string]string) error {
	prevIdx := make(map[string]int, len(prev))
	for k, e := range prev {
		prevIdx[e.row.ID] = k
	}
	nextIDs := make(map[string]struct{}, len(next))
	var removals []string
	type insert struct {
		entry PastEntry
		rank  int
	}
	var inserts []insert
	for rank, e := range next {
		nextIDs[e.row.ID] = struct{}{}
		if k, ok := prevIdx[e.row.ID]; ok {
			if ftsRowEqual(prev[k], e) {
				continue
			}
			removals = append(removals, e.row.ID) // dropped and re-inserted with its new content
		}
		inserts = append(inserts, insert{entry: e, rank: rank})
	}
	for _, e := range prev {
		if _, ok := nextIDs[e.row.ID]; !ok {
			removals = append(removals, e.row.ID)
		}
	}
	return i.writeFTSTx(func(tx *sql.Tx) error {
		var rows int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM past_sessions_fts`).Scan(&rows); err != nil { //nolint:noctx
			return err
		}
		if rows != len(prev) {
			return errFTSBaselineStale
		}
		var owner, seq int64
		if err := tx.QueryRow(`SELECT owner, seq FROM past_sessions_fts_state`).Scan(&owner, &seq); err != nil { //nolint:noctx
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
		// The projection can be equal while the prompt changed: compaction
		// rewrites OriginalPrompt, and its first 200 runes can stay identical.
		// Treat a scan decode as the authority for its id. Repair and eviction
		// publish no fresh text for unchanged rows, so they keep reusing the
		// stored prompt below.
		for rank, e := range next {
			fresh, decoded := prompts[e.row.ID]
			if !decoded {
				continue
			}
			prevEntry, known := prevIdx[e.row.ID]
			if !known || !ftsRowEqual(prev[prevEntry], e) {
				continue // already re-inserted for its row projection
			}
			var stored string
			err := tx.QueryRow(`SELECT original_prompt FROM past_sessions_fts WHERE id = ?`, e.row.ID).Scan(&stored) //nolint:noctx
			if errors.Is(err, sql.ErrNoRows) {
				return errFTSBaselineStale
			}
			if err != nil {
				return err
			}
			if stored != fresh {
				removals = append(removals, e.row.ID)
				inserts = append(inserts, insert{entry: e, rank: rank})
			}
		}
		if len(removals) == 0 && len(inserts) == 0 {
			return nil
		}
		// Resolve every insert's full prompt before a removal deletes the row
		// that currently holds it: a content-changed id is dropped and
		// re-inserted, and an unchanged prompt must survive that cycle.
		promptByID := make(map[string]string, len(inserts))
		for _, in := range inserts {
			prompt, err := resolveFTSPrompt(tx, in.entry, prompts)
			if err != nil {
				return err
			}
			promptByID[in.entry.row.ID] = prompt
		}
		for start := 0; start < len(removals); start += ftsDeleteChunk {
			end := min(start+ftsDeleteChunk, len(removals))
			chunk := removals[start:end]
			args := make([]any, len(chunk))
			for k, id := range chunk {
				args[k] = id
			}
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			if _, err := tx.Exec(`DELETE FROM past_sessions_fts WHERE id IN (`+placeholders+`)`, args...); err != nil { //nolint:noctx
				return err
			}
		}
		if len(inserts) == 0 {
			return nil
		}
		stmt, err := tx.Prepare(insertPastSessionsFTS) //nolint:noctx
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, in := range inserts {
			row := in.entry.row
			if _, err := stmt.Exec(row.ID, row.Name, promptByID[row.ID], row.WorkingDir, in.entry.StateDir, in.rank); err != nil { //nolint:noctx
				return err
			}
		}
		return nil
	})
}

// writeFTSTx opens the FTS index, ensures its schema, runs fn inside one
// transaction, and commits and closes (then chmods the index files) before
// returning. Both the full rewrite and the incremental delta go through it so
// they share the open/schema/commit/close/chmod discipline.
func (i *PastIndex) writeFTSTx(fn func(*sql.Tx) error) error {
	dbDir := filepath.Dir(i.dbPath)
	if err := i.fs.MkdirAll(dbDir, 0o700); err != nil {
		return err
	}
	// Immediate transaction: the delta reads (row count, baseline token) before
	// its first write, and index.db is also written by the archive/favorite/pin
	// stores. Under the default deferred begin a writer committing in that
	// window invalidates our read snapshot and the write upgrade fails with
	// SQLITE_BUSY_SNAPSHOT (which busy_timeout does not cover); taking the write
	// lock up front avoids it.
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
	// These are local, in-process SQLite file operations (modernc.org/sqlite);
	// PastIndex.Rebuild is a context-free API, so the non-Context variants are
	// used deliberately. (noctx)
	if err := dropForeignFTSTokenizer(db); err != nil {
		return err
	}
	if _, err := db.Exec(createPastSessionsFTS); err != nil { //nolint:noctx
		return err
	}
	if _, err := db.Exec(createPastSessionsFTSState); err != nil { //nolint:noctx
		return err
	}
	tx, err := db.Begin() //nolint:noctx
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
	if _, err := tx.Exec(`DELETE FROM past_sessions_fts_state`); err != nil { //nolint:noctx
		return err
	}
	if _, err := tx.Exec(`INSERT INTO past_sessions_fts_state(owner, seq) VALUES (?, ?)`, i.ftsOwner, i.ftsSeq); err != nil { //nolint:noctx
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
	return chmodSQLiteIndexFilesFS(i.fs, i.dbPath)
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

// rebuildFTS rewrites the mirror from entries. prompts carries the full prompt
// of every entry a decode in this publish produced; an id absent from it keeps
// the text its mirror row already holds, which is what lets a repair or an
// eviction rebuild the mirror without decoding unchanged sessions whose
// prompts are no longer resident. An id the mirror does not hold is decoded,
// and a decode failure falls back to the row's title prefix, so a repair never
// fails on a missing or corrupt meta.
func (i *PastIndex) rebuildFTS(entries []PastEntry, prompts map[string]string) error {
	return i.writeFTSTx(func(tx *sql.Tx) error {
		if len(prompts) != len(entries) {
			// A repair or eviction has fresh text for only some rows. Collect
			// the mirrored text in one pass before the whole-table delete, so
			// every unchanged row keeps its prompt without a per-row read or a
			// decode; an id the mirror does not hold is decoded now.
			stored, err := ftsPrompts(tx)
			if err != nil {
				return err
			}
			merged := make(map[string]string, len(entries))
			for _, entry := range entries {
				if prompt, ok := prompts[entry.row.ID]; ok {
					merged[entry.row.ID] = prompt
				} else if prompt, ok := stored[entry.row.ID]; ok {
					merged[entry.row.ID] = prompt
				}
			}
			for _, entry := range entries {
				if _, ok := merged[entry.row.ID]; ok {
					continue
				}
				prompt, err := resolveFTSPrompt(tx, entry, merged)
				if err != nil {
					return err
				}
				merged[entry.row.ID] = prompt
			}
			prompts = merged
		}
		if _, err := tx.Exec(`DELETE FROM past_sessions_fts`); err != nil { //nolint:noctx
			return err
		}
		return insertFTSEntries(tx, entries, prompts)
	})
}

// insertFTSEntries writes every entry with the prompt prompts holds for it.
func insertFTSEntries(tx *sql.Tx, entries []PastEntry, prompts map[string]string) error {
	stmt, err := tx.Prepare(insertPastSessionsFTS) //nolint:noctx
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for rank, entry := range entries {
		row := entry.row
		if _, err := stmt.Exec(row.ID, row.Name, prompts[row.ID], row.WorkingDir, entry.StateDir, rank); err != nil { //nolint:noctx
			return err
		}
	}
	return nil
}

// ftsPrompts reads the prompt text the mirror currently holds, keyed by id, in
// one pass. A whole-table repair uses it to keep unchanged prompts before the
// rewrite deletes the rows that hold them.
func ftsPrompts(tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.Query(`SELECT id, original_prompt FROM past_sessions_fts`) //nolint:noctx
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	prompts := make(map[string]string)
	for rows.Next() {
		var id, prompt string
		if err := rows.Scan(&id, &prompt); err != nil {
			return nil, err
		}
		prompts[id] = prompt
	}
	return prompts, rows.Err()
}

// resolveFTSPrompt returns the full prompt to mirror for entry. prompts carries
// one a decode just read — the authority when the meta was re-read, because
// compaction can rewrite OriginalPrompt under an unchanged title prefix.
// Otherwise the mirror's row holds the last text written for the id: a scan
// refreshes every meta whose identity moved, so a row whose meta did not move
// has no newer text to find, and a warm repair or eviction reuses the stored
// text rather than paying another decode. An id the mirror lacks is decoded,
// and a decode failure falls back to the title prefix the row retains rather
// than failing the whole publish.
func resolveFTSPrompt(tx *sql.Tx, entry PastEntry, prompts map[string]string) (string, error) {
	if prompt, ok := prompts[entry.row.ID]; ok {
		return prompt, nil
	}
	var stored string
	err := tx.QueryRow(`SELECT original_prompt FROM past_sessions_fts WHERE id = ?`, entry.row.ID).Scan(&stored) //nolint:noctx
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if entry.row.PromptPrefix == "" {
		return "", nil
	}
	meta, err := loadSessionMetaForRebuild(entry.StateDir, entry.row.ID)
	if err != nil {
		// A repair keeps serving the title projection rather than failing the
		// whole publish on one unreadable meta.
		return entry.row.PromptPrefix, nil //nolint:nilerr // the fallback is the repair contract
	}
	return meta.OriginalPrompt, nil
}

// chmodSQLiteIndexFiles chmods the SQLite index file and its sidecars on the OS
// filesystem. It is the direct-os entry point; chmodSQLiteIndexFilesFS is the
// filesystem-seam variant that production (rebuildFTS) drives through the
// index's injected fs.
func chmodSQLiteIndexFiles(dbPath string) error {
	return chmodSQLiteIndexFilesFS(afero.NewOsFs(), dbPath)
}

func chmodSQLiteIndexFilesFS(fs afero.Fs, dbPath string) error {
	for _, path := range []string{dbPath, dbPath + "-journal", dbPath + "-wal", dbPath + "-shm"} {
		if err := fs.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (i *PastIndex) searchFTS(q string) ([]PastEntry, bool) {
	query := pastFTSQuery(q)
	if query == "" {
		return nil, false
	}
	i.mu.RLock()
	available := i.fts
	i.mu.RUnlock()
	if !available || i.dbPath == "" {
		return nil, false
	}
	db, err := i.readHandle()
	if err != nil {
		return nil, false
	}
	// local in-process SQLite query; PastIndex.Search is a context-free API. (noctx)
	rows, err := db.Query(`SELECT id FROM past_sessions_fts WHERE past_sessions_fts MATCH ? ORDER BY CAST(sort_rank AS INTEGER) ASC`, query) //nolint:noctx
	if err != nil {
		return nil, false
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, false
	}
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]PastEntry, 0, len(ids))
	for _, id := range ids {
		if entry, ok := i.byID[id]; ok {
			out = append(out, entry)
		}
	}
	return out, true
}

// IsIndexWordRune reports whether r is a word rune: a letter or a digit, the
// boundary the messages index's FTS5 unicode61 tokenizer draws in practice.
// Everything else, "_" included, separates words. SearchTokens and the search
// snippet's word split share this one rule, so the words a query looks for are
// exactly the words the snippet can mark.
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

// ftsQuery is q as an FTS5 match for a unicode61-tokenized index (the messages
// mirror): every word of it as a prefix, all required.
func ftsQuery(q string) string {
	tokens := SearchTokens(q)
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tokens))
	for _, token := range tokens {
		parts = append(parts, token+"*")
	}
	return strings.Join(parts, " AND ")
}

// pastSearchTokens splits a past-session search into words the way the trigram
// mirror indexes them: SearchTokens' letter/digit runs, with every Unicode mark
// — nonspacing and spacing alike — kept attached to the letter it modifies.
// Splitting at a mark would leave a Thai or Devanagari word as fragments too
// short to reach the mirror.
func pastSearchTokens(q string) []string {
	return strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !IsIndexWordRune(r) && !unicode.IsMark(r)
	})
}

// pastFTSQuery is q as a match over the trigram-tokenized past mirror: every
// word of it as a quoted phrase, all required, so each word matches anywhere
// inside a field. A word shorter than a trigram produces no token at all, and
// dropping it would silently turn an AND into a narrower search of the other
// words, so the whole query is left to the resident-row scan instead ("").
func pastFTSQuery(q string) string {
	trimmed := strings.TrimSpace(q)
	tokens := pastSearchTokens(trimmed)
	if len(tokens) == 0 {
		// Punctuation-only text still has trigrams, and the full-prompt scan
		// this replaced matched it; send it as one escaped literal. A one- or
		// two-rune query has no trigram and stays with the resident scan.
		if utf8.RuneCountInString(trimmed) < 3 {
			return ""
		}
		return `"` + strings.ReplaceAll(trimmed, `"`, `""`) + `"`
	}
	parts := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if utf8.RuneCountInString(token) < 3 {
			return ""
		}
		parts = append(parts, `"`+token+`"`)
	}
	return strings.Join(parts, " AND ")
}

// matches reports whether every word of a multi-word lowerQ appears in one of
// the row's retained fields, in any order, the same AND the trigram query
// applies to the mirror. Both the query and the fields are diacritic-folded, so
// a short query keeps the mirror's folding. Words split on the same punctuation
// the index uses, so "UI, settings" is two words. A query that is a single run
// — a path, an id, a hyphenated identifier — stays one substring, so the
// punctuation that distinguishes "/work/a" from "/work/b" keeps its meaning.
// A comma joins terms with or without a following space, so "UI,settings" asks
// for both words.
func matches(row PastRow, lowerQ string) bool {
	q := searchFold(lowerQ)
	if len(strings.Fields(q)) <= 1 && !strings.Contains(q, ",") {
		return residentTextContains(row, q)
	}
	tokens := pastSearchTokens(q)
	if len(tokens) == 0 {
		return residentTextContains(row, q)
	}
	for _, token := range tokens {
		if !residentTextContains(row, token) {
			return false
		}
	}
	return true
}

// residentTextContains reports whether foldedText, already lowercased and
// diacritic-folded, is a substring of any field the resident row still carries.
func residentTextContains(row PastRow, foldedText string) bool {
	return strings.Contains(searchFold(row.Name), foldedText) ||
		strings.Contains(searchFold(row.PromptPrefix), foldedText) ||
		strings.Contains(searchFold(row.ID), foldedText) ||
		strings.Contains(searchFold(row.WorkingDir), foldedText)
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

// MatchIDs returns the subset of ids whose indexed entry matches q by the same
// rules Search applies — the resident-row scan unioned with SQLite FTS, the
// latter holding the full prompt text — resolved for all ids in one pass.
// hubSearch uses it to answer every live
// session's own prompt match with a single lookup, rather than fetching the
// whole match set or querying once per session (#2873). An id absent from the
// index cannot appear in Search's results, so it never matches. A nil index
// matches nothing.
func (i *PastIndex) MatchIDs(ids []string, q string) map[string]bool {
	out := map[string]bool{}
	if i == nil || len(ids) == 0 {
		return out
	}
	lower := strings.ToLower(strings.TrimSpace(q))
	var live []string
	for _, id := range ids {
		if _, ok := i.Find(id); !ok {
			continue
		}
		if lower == "" {
			out[id] = true
			continue
		}
		live = append(live, id)
	}
	if ftsIDs, ok := i.ftsMatchIDs(lower, live); ok {
		for _, id := range ftsIDs {
			out[id] = true
		}
		return out
	}
	for _, id := range live {
		if e, ok := i.Find(id); ok && matches(e.row, lower) {
			out[id] = true
		}
	}
	return out
}

// ftsMatchIDs returns the ids among ids the FTS mirror holds as matches for q,
// the same trigram rule Search's FTS path applies. It chunks the id list
// the way writeFTSTx chunks deletes, so a large live roster cannot exceed
// SQLite's bound-parameter ceiling. A partial read is not authoritative — it
// would silently drop live sessions whose match is discoverable only through
// FTS — so any error reports ok=false and MatchIDs falls back to the substring
// scan alone.
func (i *PastIndex) ftsMatchIDs(q string, ids []string) ([]string, bool) {
	query := pastFTSQuery(q)
	if query == "" || len(ids) == 0 {
		return nil, false
	}
	i.ensureFTSFresh()
	i.mu.RLock()
	available := i.fts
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
		args := make([]any, 0, len(chunk)+1)
		args = append(args, query)
		for _, id := range chunk {
			args = append(args, id)
		}
		// local in-process SQLite query; PastIndex.Search is a context-free API. (noctx)
		rows, err := db.Query(`SELECT id FROM past_sessions_fts WHERE past_sessions_fts MATCH ? AND id IN (`+placeholders+`)`, args...) //nolint:noctx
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
	return out, true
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
			if !i.evict(sessionID, probeRebuildGen, probeIDGen) {
				continue
			}
			return PastEntry{}, false
		}
		if i.afterFindProbe != nil {
			i.afterFindProbe()
		}
		if !i.foldOne(entry, prompt, probeRebuildGen, probeIDGen) {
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
func (i *PastIndex) evict(id string, expectedRebuildGen, expectedIDGen uint64) bool {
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
	i.publishAndSignal(all, nil, gen)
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
// probeOne reads the session's meta from every project that holds it and
// returns the last project's entry (the row the index serves) along with that
// meta's full OriginalPrompt, which only the mirrored FTS column retains.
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
	var prompt string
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
		prompt = meta.OriginalPrompt
	}
	return found, prompt, found.row.ID != "", determinate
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
func (i *PastIndex) foldOne(entry PastEntry, prompt string, probeRebuildGen, probeIDGen uint64) bool {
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
	i.publishAndSignal(all, map[string]string{entry.row.ID: prompt}, gen)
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
