package jobstore

// Ownership and invalidation guards for the fold cache.
//
// noteFoldedJobsLocked caches the fold a cache miss just computed. Fold's
// records share ExitCode, EndedAt, StructuredResult and StructuredResultValid
// with the events they were built from (see readEventsLocked), and the cache
// may keep those records directly because the only memory they alias is the
// cursor's decoded events, which nothing mutates after decode. What the cache
// may NOT do is reach a caller: every load hands out a deep copy, so a caller
// writing through a loaded record cannot corrupt the snapshot later loads
// clone. The cache is keyed on the cursor's generation, so any journal change
// the store observes rebuilds it rather than serving the rows folded from the
// bytes it replaced.
//
// These tests pin that arrangement from both sides. The allocation guard fails
// if the note starts deep-copying its own fold again; the ownership cases fail
// if the cache record escapes to a caller or survives a journal change. The
// fixture is store_fold_input_test.go's: one job whose terminal event carries
// every field Fold installs by reference.

import (
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

// foldCacheCloneProbeItems sizes each probe record's structured result. One
// deep copy of the probe fold is multiple megabytes, so the bytes
// noteFoldedJobsLocked allocates separate one clone per note from two.
const foldCacheCloneProbeItems = 1 << 17

// foldCacheCloneProbe builds a folded map shaped like the records Fold returns:
// payload-heavy, with the reference fields it shares with its input events.
func foldCacheCloneProbe() map[string]*JobRecord {
	recs := make(map[string]*JobRecord, 2)
	for _, id := range []string{"job_a", "job_b"} {
		items := make([]any, foldCacheCloneProbeItems)
		for i := range items {
			items[i] = float64(i)
		}
		exitCode := 0
		ended := time.Unix(1700000000, 0).UTC()
		valid := true
		recs[id] = &JobRecord{
			JobID:                 id,
			Status:                StatusCompleted,
			ExitCode:              &exitCode,
			EndedAt:               &ended,
			StructuredResult:      map[string]any{"items": items},
			StructuredResultValid: &valid,
		}
	}
	return recs
}

// TestFoldCacheNoteHandsCallerOneCopy is the red/green allocation guard. A
// miss folds the journal once, and the note's job is to keep that one fold and
// give the caller one deep copy of it; deep-copying into the cache as well
// spends a second full copy of every record for nothing.
//
// The measured quantity is the bytes noteFoldedJobsLocked alone allocates. The
// budget is a literal between the one-copy and two-copy shapes, not a value
// derived from the implementation under test: on this probe one copy measured
// 4,196,400 bytes and two measured 8,392,784. Serial: it measures
// process-global TotalAlloc, so allocations from tests running concurrently
// would land inside its window.
func TestFoldCacheNoteHandsCallerOneCopy(t *testing.T) {
	const budget int64 = 6_000_000

	s, err := OpenNoSync(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	folded := foldCacheCloneProbe()
	var before, after runtime.MemStats
	s.mu.Lock()
	runtime.ReadMemStats(&before)
	got := s.noteFoldedJobsLocked(folded)
	runtime.ReadMemStats(&after)
	cached := s.folds.jobs
	cacheGen, storeGen := s.folds.gen, s.foldGen
	cacheOK := s.folds.jobsOK
	s.mu.Unlock()

	alloc := int64(after.TotalAlloc - before.TotalAlloc)
	t.Logf("bytes per noteFoldedJobsLocked: %d, budget %d", alloc, budget)

	if !cacheOK || cacheGen != storeGen {
		t.Fatalf("note left no current cached fold: jobsOK=%v gen=%d foldGen=%d", cacheOK, cacheGen, storeGen)
	}
	if len(cached) != len(folded) || len(got) != len(folded) {
		t.Fatalf("note cached %d and returned %d records, want the fold's %d", len(cached), len(got), len(folded))
	}
	if got["job_a"] == cached["job_a"] {
		t.Fatalf("note returned the cache's own record: the caller and the cache would share every field")
	}
	if !reflect.DeepEqual(got["job_a"].StructuredResult, folded["job_a"].StructuredResult) {
		t.Fatalf("returned record's structured result differs from the fold's:\n got %+v\nwant %+v",
			got["job_a"].StructuredResult, folded["job_a"].StructuredResult)
	}

	mutateJobRecordDeeply(got["job_a"])
	if cached["job_a"].ExitCode == nil || *cached["job_a"].ExitCode != 0 {
		t.Fatalf("caller wrote through the returned exit code into the cache: %v", cached["job_a"].ExitCode)
	}
	if !reflect.DeepEqual(cached["job_a"].StructuredResult, folded["job_a"].StructuredResult) {
		t.Fatalf("caller wrote through the returned structured result into the cache")
	}

	if alloc >= budget {
		t.Fatalf("one note allocated %d bytes, budget %d: the cache is still deep-copying the fold it just computed",
			alloc, budget)
	}
}

// TestFoldCacheNeverAliasesCallerResults pins the hit path. The journal is
// quiet, so Load is served from the fold cached by the priming load; the
// record it returns must be a deep copy, and a caller writing through it must
// leave the cached snapshot - the thing every later hit clones - untouched.
func TestFoldCacheNeverAliasesCallerResults(t *testing.T) {
	s := newFoldInputStore(t)

	s.mu.Lock()
	cacheOK, cacheGen, storeGen := s.folds.jobsOK, s.folds.gen, s.foldGen
	cached := s.folds.jobs["job_probe"]
	s.mu.Unlock()
	if !cacheOK || cacheGen != storeGen {
		t.Fatalf("priming load left no current cached fold: jobsOK=%v gen=%d foldGen=%d", cacheOK, cacheGen, storeGen)
	}
	if cached == nil {
		t.Fatalf("priming load cached no record for the fixture's job")
	}

	recs, err := s.Load()
	if err != nil {
		t.Fatalf("cache-hit load: %v", err)
	}
	requireFoldInputRecord(t, recs, "cache-hit load")
	if recs["job_probe"] == cached {
		t.Fatalf("cache hit handed the caller the cached record")
	}
	mutateJobRecordDeeply(recs["job_probe"])

	// The cached snapshot still describes the journal, not the caller's writes.
	requireFoldInputRecord(t, map[string]*JobRecord{"job_probe": cached}, "cache after a caller wrote through a load result")
	if payload, ok := cached.StructuredResult.(map[string]any); ok && payload["mutated"] != nil {
		t.Fatalf("caller's structured-result write reached the cached fold")
	}

	again, err := s.Load()
	if err != nil {
		t.Fatalf("load after caller mutation: %v", err)
	}
	requireFoldInputRecord(t, again, "load after a caller wrote through a cached result")
}

// TestFoldCacheDoesNotOutliveItsJournal pins the invalidation half of the
// contract: the cache may hold Fold's records directly only while its
// generation still describes the journal they were folded from. An own append
// moves the generation and clears the slots; an out-of-band rewrite drops the
// cursor and the cached fold with it. Either way the next load must report the
// fold of the bytes on disk, never the rows folded from the bytes they
// replaced.
func TestFoldCacheDoesNotOutliveItsJournal(t *testing.T) {
	s := newFoldInputStore(t)

	// A quiet journal is a hit, and a hit reuses the cached snapshot.
	s.mu.Lock()
	cachedBefore := s.folds.jobs["job_probe"]
	s.mu.Unlock()
	if _, err := s.Load(); err != nil {
		t.Fatalf("quiet load: %v", err)
	}
	s.mu.Lock()
	cachedAfter := s.folds.jobs["job_probe"]
	s.mu.Unlock()
	if cachedAfter != cachedBefore {
		t.Fatalf("a quiet load replaced the cached fold it should have hit")
	}

	// The store's own append changes the accounted-for bytes: the generation
	// moves and the slots clear before the next fold.
	if err := s.Append(foldInputNotificationEvent(10_001)); err != nil {
		t.Fatalf("append: %v", err)
	}
	s.mu.Lock()
	stale := s.folds.jobsOK
	s.mu.Unlock()
	if stale {
		t.Fatalf("an append left a fold cached at the generation it replaced")
	}
	afterAppend, err := s.Load()
	if err != nil {
		t.Fatalf("load after append: %v", err)
	}
	requireFoldInputRecord(t, afterAppend, "load after an own append")

	// A foreign rewrite with the same event count and different payloads: the
	// cursor is dropped, so the cached fold must not be served either.
	journal, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load events before rewrite: %v", err)
	}
	rewritten := make([]Event, len(journal))
	copy(rewritten, journal)
	finished := -1
	for i := range rewritten {
		if rewritten[i].Kind == EventJobFinished {
			finished = i
			break
		}
	}
	if finished < 0 {
		t.Fatalf("journal holds no job_finished event to rewrite")
	}
	exitCode := 7
	ended := time.Unix(1700000123, 0).UTC()
	valid := false
	rewritten[0].Command = "false"
	rewritten[finished].ExitCode = &exitCode
	rewritten[finished].EndedAt = &ended
	rewritten[finished].StructuredResult = map[string]any{"summary": "rewritten"}
	rewritten[finished].StructuredResultValid = &valid
	rewriteLog(t, s.path, rewritten)

	afterRewrite, err := s.Load()
	if err != nil {
		t.Fatalf("load after rewrite: %v", err)
	}
	rec := afterRewrite["job_probe"]
	if rec == nil {
		t.Fatalf("load after rewrite dropped the fixture's job")
	}
	if rec.Command != "false" || rec.ExitCode == nil || *rec.ExitCode != 7 ||
		rec.EndedAt == nil || !rec.EndedAt.Equal(ended) || rec.StructuredResultValid == nil || *rec.StructuredResultValid ||
		!reflect.DeepEqual(rec.StructuredResult, map[string]any{"summary": "rewritten"}) {
		t.Fatalf("load after an out-of-band rewrite served the replaced fold: %+v", rec)
	}

	// The cached snapshot is the fold of the file the store just read. A later
	// hit clones exactly this map, so it has to agree with folding the bytes.
	s.mu.Lock()
	cached := cloneFoldJobs(s.folds.jobs)
	cacheGen, storeGen := s.folds.gen, s.foldGen
	s.mu.Unlock()
	if cacheGen != storeGen {
		t.Fatalf("cache generation %d does not describe the current journal generation %d", cacheGen, storeGen)
	}
	want := Fold(freshFullRead(t, s.path))
	if !reflect.DeepEqual(cached, want) {
		t.Fatalf("cached fold differs from folding the journal it keys on:\n got %+v\nwant %+v", cached, want)
	}
}

// TestFoldCacheAliasesOnlyImmutableDecodedEvents pins the premise the single
// clone rests on: a cached record's reference fields are the cursor's decoded
// event payloads, and nothing mutates those payloads after decode. It checks
// the alias exists - otherwise the cache is copying and the allocation guard
// would fail - and that a quiet hit and an own append leave the aliased values
// at what the journal authored.
func TestFoldCacheAliasesOnlyImmutableDecodedEvents(t *testing.T) {
	s := newFoldInputStore(t)

	s.mu.Lock()
	cached := s.folds.jobs["job_probe"]
	var terminal *Event
	for i := range s.cursor.events {
		if s.cursor.events[i].Kind == EventJobFinished {
			terminal = &s.cursor.events[i]
			break
		}
	}
	s.mu.Unlock()
	if cached == nil || terminal == nil {
		t.Fatalf("priming load left no cached record or no decoded terminal event (cached=%v, terminal=%v)", cached != nil, terminal != nil)
	}
	alias := cached.ExitCode
	if alias == nil || alias != terminal.ExitCode {
		t.Fatalf("cached record does not alias the decoded terminal event's exit code")
	}

	if _, err := s.Load(); err != nil {
		t.Fatalf("quiet load: %v", err)
	}
	if err := s.Append(foldInputNotificationEvent(10_002)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("load after append: %v", err)
	}

	s.mu.Lock()
	var live *Event
	for i := range s.cursor.events {
		if s.cursor.events[i].Kind == EventJobFinished {
			live = &s.cursor.events[i]
			break
		}
	}
	cached = s.folds.jobs["job_probe"]
	s.mu.Unlock()
	if live == nil || live.ExitCode != alias || cached == nil || cached.ExitCode != alias {
		t.Fatalf("a later load replaced the decoded terminal event the cache aliases")
	}
	if *alias != 0 {
		t.Fatalf("the aliased exit code changed from the journal's 0 to %d", *alias)
	}
	if cached == nil || !reflect.DeepEqual(cached.StructuredResult, foldInputResult()) ||
		!reflect.DeepEqual(live.StructuredResult, foldInputResult()) {
		t.Fatalf("the aliased structured result no longer holds the journal's payload")
	}
}
