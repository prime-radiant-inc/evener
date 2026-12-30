package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testswap"
)

// This file holds the six crux tests proving job-activity loading is a pure
// incremental fold: 200k events is a normal Tuesday here, truncating
// legitimate history is unacceptable, so reads must cost O(new events) with
// nothing left to truncate (Jesse's ruling). Crux (d) — an advancing
// continuation, two pages, no re-read from byte zero — lives at the hub
// integration level instead: cmd/evener-hub/app_jobs_test.go's
// TestHubJobsListMidListTruncationMintsAdvancingContinuation.

// writeJobLogFast raw-writes n newline-delimited job_started records for
// sessID directly, bypassing jobstore.Store's Append/AppendBatch per-call
// overhead (a stat and a seek per event) — matching the exact on-disk
// format Store.Append produces (plain JSON per line, no header;
// Store assigns Seq sequentially starting at 1, so this does too). Used
// only where a crux test's own scale (200k+ events) makes
// s1cov_writeJobLog's per-event Store.Append noticeably slower for no
// behavioral difference; everything below that scale still goes through
// s1cov_writeJobLog, the existing, Store-verified helper.
func writeJobLogFast(t *testing.T, stateDir, sessID string, n int) string {
	t.Helper()
	return writeShellJobLogFast(t, stateDir, sessID, n, false)
}

func writeActivityJobLogFast(t *testing.T, stateDir, sessID string, n int) string {
	t.Helper()
	return writeShellJobLogFast(t, stateDir, sessID, n, true)
}

func writeShellJobLogFast(t *testing.T, stateDir, sessID string, n int, background bool) string {
	t.Helper()
	dir := jobsDir(stateDir, sessID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buffered := bufio.NewWriter(f)
	enc := json.NewEncoder(buffered)
	started := time.Unix(1_600_000_000, 0).UTC()
	for i := range n {
		jobID := fmt.Sprintf("job_%06d", i)
		event := jobstore.Event{
			Kind: jobstore.EventJobStarted, Seq: int64(i + 1), TS: started,
			JobID: jobID, Type: jobstore.JobShell,
			OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started, Background: background,
		}
		if err := enc.Encode(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := buffered.Flush(); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadSessionJobActivityTree_TuesdayFullyFoldsAndFullyPaginates is crux
// (a): 200k+ events fold FULLY, with zero truncation at the LOAD layer, and
// paginating all the way through renders every one of them exactly once.
// TestLoadSessionJobActivityTree_BoundsSingleSessionScanAtWorkUnitBudget
// covers the same property at roughly 1% the scale.
func TestLoadSessionJobActivityTree_TuesdayFullyFoldsAndFullyPaginates(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "tuesdayroot"
	totalJobs := 200_000
	if raceDetectorEnabled {
		// Pages cost the page, but writing and decoding 200k events once still
		// takes about 7s of CPU under -race, about 20s of wall time on a
		// developer machine. Three full pages and a partial fourth take every
		// continuation step the walk has, so the race detector sees the same
		// paths, and the uninstrumented run keeps the Tuesday-sized history.
		totalJobs = 3*activityMaxWorkUnits + 1
	}
	jobsPath := writeJobLogFast(t, stateDir, rootID, totalJobs)
	savePastActivityMeta(t, stateDir, rootID, "Root")

	// The LOAD layer itself must fold the complete history — no per-file
	// ceiling degrades or truncates it: historicalJobFoldCache has no size
	// ceiling, only a MaxLineBytes per-line pathology tripwire (see
	// writeJobLogFast, which writes ordinary-sized lines).
	records, _, _, err := historicalJobFoldCache.Load(context.Background(), jobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("loadCachedJobRecords: %v", err)
	}
	if activityJobListLen(records) != totalJobs {
		t.Fatalf("loaded %d records, want the complete %d — a ceiling truncated legitimate history", activityJobListLen(records), totalJobs)
	}

	// PROJECTION still paginates one response at a time (activityMaxWorkUnits
	// per page is a deliberate, separate response-size bound, not a load-time
	// ceiling) — but paginating all the way through must show every job
	// exactly once: no gaps (a job silently dropped), no repeats (a
	// continuation that never advances, looping the same page forever).
	seen := make(map[string]bool, totalJobs)
	params := appwire.JobsListParams{Ref: "local:" + rootID}
	const maxPages = 200 // generous: totalJobs/activityMaxWorkUnits is at most ~100
	pages := 0
	for {
		pages++
		if pages > maxPages {
			t.Fatalf("did not terminate within %d pages (saw %d/%d unique jobs so far)", maxPages, len(seen), totalJobs)
		}
		tree, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, params)
		if err != nil {
			t.Fatalf("LoadSessionJobActivityTree page %d: %v", pages, err)
		}
		for _, entry := range tree.Root.Entries {
			if entry.Job == nil {
				continue
			}
			if seen[entry.Job.JobID] {
				t.Fatalf("job %q rendered on more than one page (page %d) — the continuation did not advance", entry.Job.JobID, pages)
			}
			seen[entry.Job.JobID] = true
		}
		if !tree.Root.Branch.Truncated {
			break
		}
		if tree.Root.Branch.Continuation == "" {
			t.Fatalf("page %d Truncated=true but Continuation is empty", pages)
		}
		params = appwire.JobsListParams{Ref: "local:" + rootID, Continuation: tree.Root.Branch.Continuation}
	}
	if len(seen) != totalJobs {
		t.Fatalf("saw %d unique jobs across %d pages, want all %d", len(seen), pages, totalJobs)
	}
}

// TestLoadSessionJobActivityTree_PageCostDoesNotGrowWithHistory proves
// that serving one page of an unchanged journal costs the page, not the history
// behind it. The same mid-history page is served from a short history and
// from one several times longer; the runtime's own allocation count (no
// instrumentation the code under test could misreport) must stay flat
// between them. Copying, filtering or re-indexing every record per page
// allocates at least once per record, so the longer history would show tens
// of thousands of extra allocations.
//
// Not parallel: testing.AllocsPerRun counts every allocation in the process.
func TestLoadSessionJobActivityTree_PageCostDoesNotGrowWithHistory(t *testing.T) {
	const shortHistory = 3 * activityMaxWorkUnits
	longHistory := 12 * activityMaxWorkUnits
	if raceDetectorEnabled {
		// Allocation counts are the same under -race; a shorter long history
		// keeps this serial test's one-time write and fold cheap there.
		longHistory = 6 * activityMaxWorkUnits
	}
	short := secondPageAllocations(t, "shorthistory", shortHistory)
	long := secondPageAllocations(t, "longhistory", longHistory)
	t.Logf("page allocations: %.0f with %d jobs, %.0f with %d jobs", short, shortHistory, long, longHistory)
	// One allocation per hundred extra records is far below anything that
	// visits each record, and far above run-to-run noise in a fixed page.
	if growth := long - short; growth > float64(longHistory-shortHistory)/100 {
		t.Fatalf("a page of a %d-job history allocated %.0f times, %.0f more than the same page of a %d-job history: page cost grows with history",
			longHistory, long, growth, shortHistory)
	}
}

// secondPageAllocations writes a totalJobs history for rootID and returns
// the allocations one request for its second page makes once the journal is
// folded.
func secondPageAllocations(t *testing.T, rootID string, totalJobs int) float64 {
	t.Helper()
	stateDir := t.TempDir()
	writeJobLogFast(t, stateDir, rootID, totalJobs)
	savePastActivityMeta(t, stateDir, rootID, "Root")
	ref := "local:" + rootID
	first, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{Ref: ref})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if !first.Root.Branch.Truncated || first.Root.Branch.Continuation == "" {
		t.Fatalf("first page of %d jobs did not continue", totalJobs)
	}
	params := appwire.JobsListParams{Ref: ref, Continuation: first.Root.Branch.Continuation}
	var pageErr error
	allocs := testing.AllocsPerRun(5, func() {
		if _, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, params); err != nil {
			pageErr = err
		}
	})
	if pageErr != nil {
		t.Fatalf("second page: %v", pageErr)
	}
	return allocs
}

// TestLoadSessionJobActivityTree_PathologicalLineErrorsLoudlyNotSilently is
// crux (e): a pathological single line still errors loudly with the
// diagnostic, propagated all the way through LoadSessionJobActivityTree —
// never silently caught, degraded to an empty tree, or otherwise swallowed
// anywhere between the scanner and the caller. MaxLineBytes' own
// enforcement (does it actually refuse an oversized line, does it drain the
// reader correctly) is already covered at the jobstore package level
// (TestScanEvents_RefusesSingleOversizedUnterminatedLine et al.); this test
// covers the property those can't: that the error reaches all the way up.
func TestLoadSessionJobActivityTree_PathologicalLineErrorsLoudlyNotSilently(t *testing.T) {
	stateDir := t.TempDir()
	rootID := "pathologicalroot"
	dir := jobsDir(stateDir, rootID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	oversized := `{"kind":"job_started","seq":1,"job_id":"` + strings.Repeat("x", 5000) + `"}` + "\n"
	if err := os.WriteFile(path, []byte(oversized), 0o644); err != nil {
		t.Fatal(err)
	}
	savePastActivityMeta(t, stateDir, rootID, "Root")

	// Inject a small MaxLineBytes so this test's fixture doesn't need to be
	// an actual 128 MiB line to trip jobstore's package default — this test
	// is about the PROPAGATION property, not re-proving the cap fires (that
	// is what the jobstore-level tests already do).
	original := scanJobJournal
	testswap.Swap(t, &scanJobJournal, func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		limits.MaxLineBytes = 100
		return original(ctx, path, fromOffset, limits)
	})

	_, err := LoadSessionJobActivityTree(context.Background(), stateDir, rootID, appwire.JobsListParams{})
	if err == nil {
		t.Fatal("expected an error, got nil — a pathological line must never silently degrade to an empty or partial success")
	}
	if !errors.Is(err, jobstore.ErrLineTooLong) {
		t.Fatalf("error = %v, want ErrLineTooLong", err)
	}
}

// liveActivityScanCalls records one journal scan the live path issued.
type liveActivityScanCall struct {
	fromOffset int64
	endOffset  int64
	eventsRead int
}

// spyLiveActivityScans swaps scanJobJournal for the duration of a test and
// returns the calls it observed. A test that swaps the package variable must
// not run parallel with another that does.
func spyLiveActivityScans(t *testing.T) *[]liveActivityScanCall {
	t.Helper()
	calls := new([]liveActivityScanCall)
	original := scanJobJournal
	testswap.Swap(t, &scanJobJournal, func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		events, toOffset, err := original(ctx, path, fromOffset, limits)
		*calls = append(*calls, liveActivityScanCall{fromOffset: fromOffset, endOffset: limits.EndOffset, eventsRead: len(events)})
		return events, toOffset, err
	})
	return calls
}

// seedLiveShellStarts appends n shell starts owned by s to its own journal.
func seedLiveShellStarts(t *testing.T, s *Session, n int) {
	t.Helper()
	started := time.Unix(1_600_000_000, 0).UTC()
	seed := make([]jobstore.Event, 0, n)
	for i := range n {
		seed = append(seed, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started,
			JobID: fmt.Sprintf("job_live_%06d", i), Type: jobstore.JobShell,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
		})
	}
	// Pin the journal's modification time BEFORE the seeding append, not after
	// it.
	//
	// The store decides whether its own appends are distinguishable by length
	// and mtime, and it decides that ON the append: an append that changes the
	// length while the filesystem reports the same mtime proves the timestamps
	// here cannot resolve a write, and the store gives metadata-based reuse up
	// for good. On a coarse clock the journal's creation and the seed append can
	// land in one tick, which disables it before any caller can pin anything —
	// and the flag is sticky, so a later pin cannot restore what the append
	// already discarded.
	//
	// Moving the mtime into the past first makes the append's own write
	// unambiguously later on any clock, so the assertion the callers make —
	// "a later append folds only the delta" — measures the delta path rather
	// than the host's timestamp resolution.
	// The journal's location comes from the store's own boundary read, which
	// reports where it is without taking a cursor sample.
	//
	// Re-reading that boundary AFTER the pin books the pinned sample as the
	// writer's own baseline, so the seed append grows from the pinned time rather
	// than the journal's creation time; the second pin below does the same for the
	// caller's append. Without the re-book the seed append can itself land in the
	// creation tick with the length moved, which books the metadata-unreliable
	// flag permanently before any pin can help.
	located, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("locate the journal before seeding: %v", err)
	}
	if info, err := os.Stat(located.Path); err == nil {
		pinned := info.ModTime().Add(-time.Hour)
		if err := os.Chtimes(located.Path, pinned, pinned); err != nil {
			t.Fatalf("pin journal mtime before seeding: %v", err)
		}
		if _, err := s.jobManager.store.CommittedJournal(context.Background()); err != nil {
			t.Fatalf("re-book the pinned journal baseline before seeding: %v", err)
		}
	}
	if err := s.jobManager.store.AppendBatch(seed); err != nil {
		t.Fatalf("seed journal: %v", err)
	}
	// Pin AGAIN after the seed, and re-book the store's baseline against the
	// pinned sample, so the CALLER's later append is unambiguously later too.
	//
	// The pin above only covers the seed append. The tests that use this helper
	// then append one more event and assert that the following read folds only
	// the delta — and that assertion needs the same property for THEIR append.
	// Without this second pin, both appends can land inside one coarse-clock
	// tick, where the length moves and the modification time does not. The store
	// reads exactly that shape as proof the filesystem cannot resolve a write
	// (noteUnresolvableTimestampLocked), records it permanently, and the next
	// read refolds the whole journal rather than extending it. That is the
	// conservative answer to a real observation, so the fixture must not
	// manufacture it: the assertion is about the delta path, not about whether
	// this host's clock advanced between two writes.
	//
	// Re-booking is the half that makes the pin visible to the store: the
	// boundary read books the pinned sample as the writer's own baseline, so the
	// caller's append grows FROM it instead of from the seed's post-sync time.
	if located.Path != "" {
		if info, err := os.Stat(located.Path); err == nil {
			pinned := info.ModTime().Add(-time.Hour)
			if err := os.Chtimes(located.Path, pinned, pinned); err != nil {
				t.Fatalf("pin journal mtime after seeding: %v", err)
			}
			if _, err := s.jobManager.store.CommittedJournal(context.Background()); err != nil {
				t.Fatalf("re-book the pinned journal baseline: %v", err)
			}
		}
	}
}

// TestLiveActivityBase_ReadsOnlyTheAppendedDelta pins the live path's read cost:
// a live session's own job list is folded incrementally, so the first read scans
// the journal once and every later read costs what was appended since — not a
// fresh clone and fold of the whole history, which is what Store.Load does per
// call. The row count proves the fold is still COMPLETE: an incremental read is
// not a truncated one.
func TestLiveActivityBase_ReadsOnlyTheAppendedDelta(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	const total = 3 * activityMaxWorkUnits
	seedLiveShellStarts(t, s, total)
	calls := spyLiveActivityScans(t)

	first, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("first loadLiveActivityBase: %v", err)
	}
	if got := activityJobListLen(first.snapshot.Jobs); got != total {
		t.Fatalf("first load = %d records, want the complete %d", got, total)
	}
	if len(*calls) != 1 || (*calls)[0].fromOffset != 0 || (*calls)[0].eventsRead != total {
		t.Fatalf("calls after first load = %+v, want exactly one scan from offset 0 reading %d events", *calls, total)
	}

	// Nothing appended: the fold is served without reading the journal at all.
	*calls = nil
	second, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("second loadLiveActivityBase: %v", err)
	}
	if got := activityJobListLen(second.snapshot.Jobs); got != total {
		t.Fatalf("second load = %d records, want %d", got, total)
	}
	if len(*calls) != 0 {
		t.Fatalf("an unchanged journal was scanned %d times, want 0: %+v", len(*calls), *calls)
	}

	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: time.Unix(1_600_000_001, 0).UTC(),
		JobID: "job_live_appended", Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(),
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	*calls = nil
	third, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("third loadLiveActivityBase: %v", err)
	}
	if got := activityJobListLen(third.snapshot.Jobs); got != total+1 {
		t.Fatalf("third load = %d records, want %d", got, total+1)
	}
	if len(*calls) != 1 || (*calls)[0].fromOffset == 0 || (*calls)[0].eventsRead != 1 {
		t.Fatalf("calls after appending one event = %+v, want one scan resuming past byte 0 and reading exactly 1 event", *calls)
	}
}

// TestLiveActivityBase_FoldsOnlyCommittedBytes pins that the live fold reads no
// further than the boundary the store reports, which is the length the store
// acknowledged. Append holds the store's lock across its write, its fsync and
// its rollback, so a reader that respects that length can never fold a start
// whose append is still in flight — and one whose fsync then rolls it back
// leaves no row behind and emits no revision to invalidate a continuation that
// counted one.
//
// The scan itself is what enforces that, so this test also drives it with a
// journal that holds a COMPLETE record past a positive boundary. Checking only
// the offset handed to the scanner cannot distinguish "the fold stops at the
// boundary" from "the fold reads the file and trusts the offset", and only the
// second shape fails when a whole record sits beyond the sampled length: it is
// decodable, so nothing about decoding withholds it. Here the record beyond the
// boundary must be absent, and must appear exactly once when the boundary
// advances past it.
func TestLiveActivityBase_FoldsOnlyCommittedBytes(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 3)

	calls := spyLiveActivityScans(t)
	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("loadLiveActivityBase: %v", err)
	}
	if got := activityJobListLen(base.snapshot.Jobs); got != 3 {
		t.Fatalf("load = %d records, want 3", got)
	}
	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	committed := snapshot.Size
	if len(*calls) != 1 {
		t.Fatalf("scans = %d, want 1", len(*calls))
	}
	if (*calls)[0].endOffset != committed {
		t.Fatalf("scan endOffset = %d, want the store's committed length %d", (*calls)[0].endOffset, committed)
	}

	// A boundary that has not moved folds nothing, so an in-flight append
	// cannot be observed: the page keeps exactly the rows it already had.
	*calls = nil
	again, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("loadLiveActivityBase at an unchanged boundary: %v", err)
	}
	if got := activityJobListLen(again.snapshot.Jobs); got != 3 {
		t.Fatalf("load = %d records at an unchanged boundary, want the same 3", got)
	}
	if len(*calls) != 0 {
		t.Fatalf("an unchanged committed boundary scanned the journal %d times, want 0: %+v", len(*calls), *calls)
	}

	// A committed append moves the boundary, and only the delta is read.
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: time.Unix(1_600_000_002, 0).UTC(),
		JobID: "job_committed", Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(),
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	movedSnapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal after append: %v", err)
	}
	moved := movedSnapshot.Size
	if moved <= committed {
		t.Fatalf("committed length = %d after an append, want it past the previous %d", moved, committed)
	}
	*calls = nil
	after, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("loadLiveActivityBase after a committed append: %v", err)
	}
	if got := activityJobListLen(after.snapshot.Jobs); got != 4 {
		t.Fatalf("load = %d records after a committed append, want 4", got)
	}
	if len(*calls) != 1 || (*calls)[0].fromOffset == 0 || (*calls)[0].eventsRead != 1 || (*calls)[0].endOffset != moved {
		t.Fatalf("scan after a committed append = %+v, want one delta scan to the new boundary %d", *calls, moved)
	}

	// Now the shape the offset check alone cannot catch: a COMPLETE record past a
	// positive boundary. The fold is driven with an explicit committed length that
	// stops after the first record, while the file holds all of them, so nothing
	// about decoding withholds the rest — only respecting the boundary does. That
	// is the append-in-flight case exactly: the bytes are durable and readable,
	// and the store has not acknowledged them.
	final, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal before the boundary check: %v", err)
	}
	raw, err := os.ReadFile(final.Path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	firstEnd := bytes.IndexByte(raw, '\n')
	if firstEnd < 0 || firstEnd+1 >= len(raw) {
		t.Fatalf("fixture journal holds no record beyond the first line")
	}
	short := int64(firstEnd + 1)
	at := func(size int64) jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{Path: final.Path, Size: size, Generation: final.Generation, MetadataResolvesWrites: final.MetadataResolvesWrites}
	}
	var fold jobview.LiveFold
	capped, err := fold.Records(context.Background(), final.Path, at(short), nil, scanJobJournal)
	if err != nil {
		t.Fatalf("records at a boundary inside the journal: %v", err)
	}
	var admittedIDs []string
	for rec := range capped.Jobs.Records("", jobview.Shell, 0) {
		admittedIDs = append(admittedIDs, rec.JobID)
	}
	for _, id := range admittedIDs {
		if id != "job_live_000000" {
			t.Fatalf("a fold bounded at byte %d named %q, whose record starts after it: %v", short, id, admittedIDs)
		}
	}
	if len(admittedIDs) != 1 {
		t.Fatalf("a fold bounded at byte %d named %d records, want the 1 whose record ends there: %v", short, len(admittedIDs), admittedIDs)
	}

	// Advance the boundary past every record and the rows appear, each exactly
	// once: the delta the fold withheld is read now, and nothing is counted twice.
	full, err := fold.Records(context.Background(), final.Path, at(final.Size), nil, scanJobJournal)
	if err != nil {
		t.Fatalf("records at the full boundary: %v", err)
	}
	var fullIDs []string
	for rec := range full.Jobs.Records("", jobview.Shell, 0) {
		fullIDs = append(fullIDs, rec.JobID)
	}
	for _, id := range fullIDs {
		if got := occurrenceCount(fullIDs, id); got != 1 {
			t.Fatalf("%q appears %d times after the boundary advanced past it, want exactly 1", id, got)
		}
	}
	if got := activityJobListLen(full.Jobs); got != 4 {
		t.Fatalf("the advanced fold = %d records, want the 4 the journal holds", got)
	}
}

// TestLiveActivityBase_LastWaiterLeavingStopsTheScan pins the fold's lifetime:
// a caller that abandons a cold read must stop its scan once no other waiter
// remains, rather than paying the whole journal's I/O and allocation for a
// result nobody will read. The scan observes its own cancellation, which is the
// only way it can report that it stopped; a foldcache-style detached flight
// would read the journal to the end instead.
func TestLiveActivityBase_LastWaiterLeavingStopsTheScan(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 3)

	// Only the first scan blocks; every later one reads normally, so the
	// assertion after the abandonment is about a fresh scan finishing, not
	// about this fixture releasing it.
	var scans atomic.Int32
	entered := make(chan struct{}, 1)
	stopped := make(chan struct{})
	original := scanJobJournal
	testswap.Swap(t, &scanJobJournal, func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		if scans.Add(1) == 1 {
			entered <- struct{}{}
			<-ctx.Done()
			close(stopped)
			return nil, 0, ctx.Err()
		}
		return original(ctx, path, fromOffset, limits)
	})

	// One caller on a cold fold: it blocks inside the scan until that scan's
	// own context is canceled, which only the last waiter leaving does.
	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)
	go func() {
		_, err := loadLiveActivityBase(ctx, s)
		abandoned <- err
	}()
	<-entered
	cancel()

	if err := <-abandoned; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned load = %v, want context.Canceled", err)
	}
	// The scan itself stopped, not merely the RPC that was waiting on it.
	<-stopped

	// The abandoned scan is withdrawn, so this read starts a fresh one and
	// succeeds rather than joining a torn-down scan and inheriting its
	// cancellation.
	after, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after abandonment: %v", err)
	}
	if got := activityJobListLen(after.snapshot.Jobs); got != 3 {
		t.Fatalf("load after abandonment = %d records, want the 3 committed ones", got)
	}
	if got := scans.Load(); got != 2 {
		t.Fatalf("scans = %d, want the abandoned one plus one fresh scan", got)
	}
}

// TestLiveActivityBase_RewritesInPlaceInvalidateTheFold pins the other half of
// the generation: a journal rewritten to the SAME length is still a different
// file. The store cannot see that in a length, so it compares the modification
// time it last accounted for and moves the generation when the file changed
// without growing. Without that, a fold keeps serving rows the rewrite removed
// and the page reports jobs that are no longer in the journal.
func TestLiveActivityBase_RewritesInPlaceInvalidateTheFold(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 3)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}

	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	raw := mustReadCurrentJournal(t, snapshot.Path)
	// Same length, different content: the last job is renamed in place.
	was := []byte("job_live_000002")
	now := []byte("job_live_999999")
	if len(was) != len(now) || !bytes.Contains(raw, was) {
		t.Fatalf("fixture does not contain %q", was)
	}
	rewritten := bytes.ReplaceAll(raw, was, now)
	if len(rewritten) != len(raw) {
		t.Fatalf("rewrite changed the journal length from %d to %d", len(raw), len(rewritten))
	}
	f, err := os.OpenFile(snapshot.Path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open for rewrite: %v", err)
	}
	if _, err := f.WriteAt(rewritten, 0); err != nil {
		_ = f.Close()
		t.Fatalf("rewrite in place: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close after rewrite: %v", err)
	}
	// A foreign writer leaves the file looking touched; say so explicitly so
	// the fixture does not depend on how many nanoseconds an append took.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(snapshot.Path, later, later); err != nil {
		t.Fatalf("touch rewritten journal: %v", err)
	}

	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after an in-place rewrite: %v", err)
	}
	var ids []string
	for rec := range base.snapshot.Jobs.Records(base.snapshot.SessionID, jobview.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if len(ids) != 3 {
		t.Fatalf("load after a same-length rewrite = %d records, want the 3 the file has", len(ids))
	}
	if slices.Contains(ids, "job_live_000002") {
		t.Fatalf("load after a same-length rewrite still reports the replaced id: %v", ids)
	}
	if !slices.Contains(ids, "job_live_999999") {
		t.Fatalf("load after a same-length rewrite does not report the new id: %v", ids)
	}

	// The ordering the reader cannot see for itself: the boundary is sampled,
	// and THEN a same-length rewrite replaces the prefix the fold already holds
	// while an append lands past it. A scan started on that sample composes the
	// old prefix with the rewritten suffix and publishes a list that never
	// existed as one file. Rewriting from inside the scan is what puts the change
	// strictly between the boundary read and the bytes read, which is the window
	// the store's generation has to be consulted about.
	//
	// The append below is what makes the load scan at all: with the fold already
	// at the committed boundary there is nothing to read, and no scan window to
	// race.
	delta := time.Unix(1_600_000_400, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: delta, JobID: "job_before_rewrite", Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &delta,
	}); err != nil {
		t.Fatalf("append before the rewrite: %v", err)
	}
	original := scanJobJournal
	var rewrote sync.Once
	testswap.Swap(t, &scanJobJournal, func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		rewrote.Do(func() {
			raw := mustReadCurrentJournal(t, path)
			wasFirst := []byte("job_live_000000")
			nowFirst := []byte("job_live_888888")
			if len(wasFirst) != len(nowFirst) || !bytes.Contains(raw, wasFirst) {
				t.Errorf("fixture does not contain %q", wasFirst)
				return
			}
			rewritten := append(bytes.ReplaceAll(raw, wasFirst, nowFirst),
				[]byte(`{"kind":"job_started","seq":900,"ts":"2026-01-01T00:00:00Z","job_id":"job_after_rewrite","type":"shell"}`+"\n")...)
			if err := os.WriteFile(path, rewritten, 0o644); err != nil {
				t.Errorf("rewrite and append: %v", err)
				return
			}
			if err := os.Chtimes(path, later.Add(time.Minute), later.Add(time.Minute)); err != nil {
				t.Errorf("touch rewritten journal: %v", err)
			}
		})
		return original(ctx, path, fromOffset, limits)
	})
	stalled, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after a rewrite and append: %v", err)
	}
	var stalledIDs []string
	for rec := range stalled.snapshot.Jobs.Records(stalled.snapshot.SessionID, jobview.Shell, 0) {
		stalledIDs = append(stalledIDs, rec.JobID)
	}
	if slices.Contains(stalledIDs, "job_live_000000") {
		t.Fatalf("load after a rewrite and append still reports the replaced id: %v", stalledIDs)
	}
	if !slices.Contains(stalledIDs, "job_live_888888") {
		t.Fatalf("load after a rewrite and append does not report the rewritten id: %v", stalledIDs)
	}
	if !slices.Contains(stalledIDs, "job_after_rewrite") {
		t.Fatalf("load after a rewrite and append does not report the appended id: %v", stalledIDs)
	}
}

// TestLiveActivityBase_TruncationRenumbersAPagePinsTheEpoch pins why the live
// fold's epoch belongs in the snapshot. Truncating a journal removes rows, and
// the rows after the cut move toward the front, so every position a page
// counted past the cut now names a different job. The live tree's revision does
// not move for that — no job started or finished — so a continuation minted
// before the truncation would resume at an index into a list that renumbered
// under it and skip the jobs the cut pulled forward.
//
// A published rebuild therefore advances the epoch, and the snapshot carries it
// so the mint records it. The proof here is the pair: a token holding the
// pre-truncation epoch is refused, and one holding the rebuilt epoch resumes
// against the SAME revision. Only the epoch differs between them, so the epoch
// is what decides.
func TestLiveActivityBase_TruncationRenumbersAPagePinsTheEpoch(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 3)
	before, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if got := before.snapshot.JobsEpoch; got != 0 {
		t.Fatalf("first fold reports epoch %d, want 0: nothing was rebuilt yet", got)
	}

	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	raw := mustReadCurrentJournal(t, snapshot.Path)
	firstLine := bytes.IndexByte(raw, '\n') + 1
	if firstLine <= 0 {
		t.Fatal("journal has no first line")
	}
	if err := os.Truncate(snapshot.Path, int64(firstLine)); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	after, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if got := activityJobListLen(after.snapshot.Jobs); got != 1 {
		t.Fatalf("load after truncation = %d records, want the 1 the file still has", got)
	}
	if after.snapshot.JobsEpoch == before.snapshot.JobsEpoch {
		t.Fatalf("epoch = %d after a rebuild that removed rows, want an advance from %d", after.snapshot.JobsEpoch, before.snapshot.JobsEpoch)
	}

	// Resuming is fenced on two things: the epochs and, for a live root, the
	// clock's revision. Both tokens below carry the CURRENT revision, so only
	// the epoch separates them.
	revision := activityCurrentRootRevision(s.jobActivityClock)
	mint := func(jobsEpoch uint64) string {
		return encodeActivityContinuation(activityContinuation{
			Version:   activityContinuationVersion,
			RootID:    s.ID(),
			SessionID: s.ID(),
			Revision:  revision,
			JobsEpoch: jobsEpoch,
		})
	}
	beforeTruncation := mint(before.snapshot.JobsEpoch)
	afterTruncation := mint(after.snapshot.JobsEpoch)
	if beforeTruncation == afterTruncation {
		t.Fatal("the two tokens are identical, so the fixture never moved the epoch")
	}
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: beforeTruncation}); err == nil {
		t.Fatal("a continuation minted before the truncation was accepted; its ResumeIndex now names jobs that moved")
	}
	resumed, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: afterTruncation})
	if err != nil {
		t.Fatalf("a continuation minted after the rebuild was refused: %v", err)
	}
	// Resuming at index 0 renders the session it names, so the branch must not
	// hand back another continuation over the same list.
	if got := resumed.Root.Branch; got.Error != "" || got.Continuation != "" {
		t.Fatalf("the resumed tree branch = %+v, want the session rendered", got)
	}
}

// TestLiveActivityBase_KeepsARunningJobWhoseStartWasTruncatedAway pins the
// visibility half of a rebuild, which is not a generation question at all.
// Truncating a journal past a still-running shell job's start removes that
// job's durable row, but the job did not stop: it is in the manager's live
// snapshot and in the manager's own listing. An overlay that only substitutes
// existing rows would drop it from activity, so the page would report a live
// job as gone. The stranded live record is appended after the durable rows and
// counted, so it appears and pages like any other running job.
func TestLiveActivityBase_KeepsARunningJobWhoseStartWasTruncatedAway(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 2)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}

	// A third shell job starts and stays running: its start record is durable,
	// and the manager holds it as a live job.
	const runningID = "job_still_running"
	started := time.Unix(1_600_000_500, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: runningID, Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
	}); err != nil {
		t.Fatalf("append running job: %v", err)
	}
	run := &runningJob{
		rec: &jobstore.JobRecord{
			JobID: runningID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
		},
		done:           make(chan struct{}),
		signal:         func() {},
		durableStarted: true,
	}
	s.jobManager.mu.Lock()
	s.jobManager.running[runningID] = run
	s.jobManager.mu.Unlock()
	t.Cleanup(func() {
		s.jobManager.mu.Lock()
		delete(s.jobManager.running, runningID)
		s.jobManager.mu.Unlock()
	})
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("load with the running job staged: %v", err)
	}

	// Truncate the journal past everything, which removes the running job's own
	// durable start record as well as the two earlier jobs.
	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	if err := os.Truncate(snapshot.Path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	var ids []string
	for rec := range base.snapshot.Jobs.Records(base.snapshot.SessionID, jobview.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if !slices.Contains(ids, runningID) {
		t.Fatalf("records after truncation = %v, want the still-running %q kept", ids, runningID)
	}
	if got := base.snapshot.Jobs.Counts(base.snapshot.SessionID).Shell; got != len(ids) || got != 1 {
		t.Fatalf("shell count = %d over %v, want the running job counted once", got, ids)
	}
	// It pages: the record after skipping the only shell entry is nothing, and
	// the entry itself is reachable at position 0.
	var paged []string
	for rec := range base.snapshot.Jobs.Records(base.snapshot.SessionID, jobview.Shell, 0) {
		paged = append(paged, rec.JobID)
	}
	if len(paged) != 1 || paged[0] != runningID {
		t.Fatalf("first page = %v, want the running job alone", paged)
	}

	// An unrelated job starts AFTER the rebuild. The rebuilt fold is extended by
	// that append rather than replaced by a new one, and the extension restores
	// no start record for the running job — so the fallback must survive it. This
	// is the case a `rebuilt` flag cleared on publication gets wrong: the first
	// page keeps the running job and every page after the append loses it, while
	// its process is still alive.
	later := time.Unix(1_600_000_900, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: later, JobID: "job_unrelated", Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &later,
	}); err != nil {
		t.Fatalf("append unrelated job: %v", err)
	}
	refreshed, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the unrelated append: %v", err)
	}
	var afterAppend []string
	for rec := range refreshed.snapshot.Jobs.Records(refreshed.snapshot.SessionID, jobview.Shell, 0) {
		afterAppend = append(afterAppend, rec.JobID)
	}
	if !slices.Contains(afterAppend, runningID) {
		t.Fatalf("records after an unrelated append = %v, want the still-running %q still kept", afterAppend, runningID)
	}
	if got, want := refreshed.snapshot.Jobs.Counts(refreshed.snapshot.SessionID).Shell, len(afterAppend); got != want {
		t.Fatalf("shell count = %d over %v, want %d: a stranded running job is still counted", got, afterAppend, want)
	}
	// Retirement: once the job is no longer running, the fallback stops keeping
	// it. The durable row is still gone, so nothing should report it.
	s.jobManager.mu.Lock()
	delete(s.jobManager.running, runningID)
	s.jobManager.mu.Unlock()
	retired, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the job stopped: %v", err)
	}
	for rec := range retired.snapshot.Jobs.Records(retired.snapshot.SessionID, jobview.Shell, 0) {
		if rec.JobID == runningID {
			t.Fatalf("records after the job stopped = %v, want %q retired", afterAppend, runningID)
		}
	}
}

// TestLiveActivityBase_CompletionAfterATruncatedStartStillPagesAsShell pins the
// overlay's second obligation after a rebuild.
//
// Truncating a journal past a running job's start removes the row that said what
// the job is. A later completion for the same job appends a row that names the
// ID and nothing else about the projection: no shell type, no owner. The manager
// still holds the live record, so the page must render the job as the shell job
// it is and count it as one — the old merge substituted the live record before
// classifying, and an overlay that only appends rows the fold lacks gets this
// wrong twice: the stranded fallback skips a job the fold DOES name, and the
// page then classifies the durable completion as an unsupported record.
func TestLiveActivityBase_CompletionAfterATruncatedStartStillPagesAsShell(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}

	const runningID = "job_truncated_then_finished"
	started := time.Unix(1_600_000_500, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: runningID, Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
	}); err != nil {
		t.Fatalf("append the running job: %v", err)
	}
	run := &runningJob{
		rec: &jobstore.JobRecord{
			JobID: runningID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
		},
		done:           make(chan struct{}),
		signal:         func() {},
		durableStarted: true,
	}
	s.jobManager.mu.Lock()
	s.jobManager.running[runningID] = run
	s.jobManager.mu.Unlock()
	t.Cleanup(func() {
		s.jobManager.mu.Lock()
		delete(s.jobManager.running, runningID)
		s.jobManager.mu.Unlock()
	})

	// Truncate past the start, then commit the completion. The durable fold now
	// names the job through a row that carries no type and no owner.
	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	if err := os.Truncate(snapshot.Path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	finished := started.Add(time.Minute)
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: finished, JobID: runningID,
		Status: jobstore.StatusCompleted, EndedAt: &finished,
	}); err != nil {
		t.Fatalf("append the completion: %v", err)
	}

	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the completion: %v", err)
	}
	var ids []string
	for rec := range base.snapshot.Jobs.Records(base.snapshot.SessionID, jobview.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if !slices.Contains(ids, runningID) {
		t.Fatalf("shell page after the completion = %v, want the still-running %q rendered as a shell job", ids, runningID)
	}
	// The row the page renders is the manager's live record, not the durable
	// completion: a page that shows a running job as unsupported or as finished
	// would be reporting the truncation rather than the job.
	for rec := range base.snapshot.Jobs.Records(base.snapshot.SessionID, jobview.Shell, 0) {
		if rec.JobID != runningID {
			continue
		}
		if rec.Status != jobstore.StatusRunning {
			t.Fatalf("rendered status = %q, want the live %q", rec.Status, jobstore.StatusRunning)
		}
		if rec.Type != jobstore.JobShell {
			t.Fatalf("rendered type = %q, want %q", rec.Type, jobstore.JobShell)
		}
	}
	if got := base.snapshot.Jobs.Counts(base.snapshot.SessionID).Shell; got != 1 {
		t.Fatalf("shell count = %d, want 1: the completion must not turn a running shell job into an unsupported record", got)
	}
	if got := base.snapshot.Jobs.Counts(base.snapshot.SessionID).Unsupported; got != 0 {
		t.Fatalf("unsupported count = %d, want 0: the same row must not be counted twice", got)
	}
}

// TestLiveActivityBase_WarmRefreshAfterARebuildKeepsTheStrandedJob pins the
// stranded-row fallback through a real session and store. After a rebuild, the
// page must know which running jobs the fold can no longer place: the first
// read reports them, an unchanged refresh reports the same set, and once a
// job regains a durable row the next read places it in the durable order
// exactly once. The zero-walk cost of the warm refresh is jobview's own claim.
func TestLiveActivityBase_WarmRefreshAfterARebuildKeepsTheStrandedJob(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	// Long enough that a per-refresh walk would be visible in the count.
	seedLiveShellStarts(t, s, 600)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}
	// The length the 600 seeded records occupy. The running job's record is
	// appended after it and truncated away below, so the rebuilt fold keeps the
	// whole history and still cannot place the running job — which is the case
	// where a per-refresh membership walk costs the history.
	seeded, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}

	const runningID = "job_warm_running"
	started := time.Unix(1_600_000_500, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: runningID, Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
	}); err != nil {
		t.Fatalf("append running job: %v", err)
	}
	s.jobManager.mu.Lock()
	s.jobManager.running[runningID] = &runningJob{
		rec: &jobstore.JobRecord{
			JobID: runningID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
		},
		done: make(chan struct{}), signal: func() {}, durableStarted: true,
	}
	s.jobManager.mu.Unlock()
	t.Cleanup(func() {
		s.jobManager.mu.Lock()
		delete(s.jobManager.running, runningID)
		s.jobManager.mu.Unlock()
	})

	// Cut the running job's own start record. The rebuild that follows strands it
	// while keeping every seeded row, and the first read after it is the one that
	// has to establish that.
	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	if err := os.Truncate(snapshot.Path, seeded.Size); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	warm, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	var ids []string
	for rec := range warm.snapshot.Jobs.Records(warm.snapshot.SessionID, jobview.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if len(ids) != 601 || !slices.Contains(ids, runningID) {
		t.Fatalf("records after the rebuild = %d of them, want the 600 seeded rows plus the stranded %q", len(ids), runningID)
	}

	// The warm refresh: nothing changed, so nothing publishes, and the stranded
	// set is the one already computed.
	again, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	var againIDs []string
	for rec := range again.snapshot.Jobs.Records(again.snapshot.SessionID, jobview.Shell, 0) {
		againIDs = append(againIDs, rec.JobID)
	}
	if len(againIDs) != 601 || !slices.Contains(againIDs, runningID) {
		t.Fatalf("records on the warm refresh = %d of them, want the same 601 as the first read", len(againIDs))
	}
	// The memo is only correct if a publication can retire it. Re-append the
	// running job's start record: the fold gains a durable row for it, so the
	// next read must place it in the durable order and stop reporting it as
	// stranded. A memo that answered from the previous revision would keep
	// treating it as missing and render it twice — once from the fold, once from
	// the stranded chunk.
	againStarted := time.Unix(1_600_000_700, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: againStarted, JobID: runningID, Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &againStarted,
	}); err != nil {
		t.Fatalf("re-append the running job: %v", err)
	}
	regained, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the job regained a durable row: %v", err)
	}
	occurrences := 0
	for rec := range regained.snapshot.Jobs.Records(regained.snapshot.SessionID, jobview.Shell, 0) {
		if rec.JobID == runningID {
			occurrences++
		}
	}
	if occurrences != 1 {
		t.Fatalf("the running job appears %d times after it regained a durable row, want exactly 1", occurrences)
	}
	// 600 seeded rows plus this job's own start, which the fold now carries:
	// the stranded chunk is gone because its row is back in the durable order.
	if got, want := regained.snapshot.Jobs.Counts(regained.snapshot.SessionID).Shell, 601; got != want {
		t.Fatalf("shell count = %d after the job regained a durable row, want %d", got, want)
	}
}

// occurrenceCount reports how many times want appears in ids.
func occurrenceCount(ids []string, want string) int {
	count := 0
	for _, id := range ids {
		if id == want {
			count++
		}
	}
	return count
}

// TestLiveActivityBase_RefreshAfterAnOrdinaryAppendPlacesTheAppendedJobOnce
// pins the stranded-row fallback after an ordinary append rather than nothing:
// the appended job is durable, so the page lists it exactly once, and the job
// whose start was truncated away is still reported. The zero-walk cost of the
// refresh is jobview's own claim.
func TestLiveActivityBase_RefreshAfterAnOrdinaryAppendPlacesTheAppendedJobOnce(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 600)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}
	seeded, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	// A rebuild, so the fold is in the stranded-aware mode where the memo is
	// consulted at all.
	const strandedID = "job_stranded_before_append"
	strandedAt := time.Unix(1_600_000_500, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: strandedAt, JobID: strandedID, Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &strandedAt,
	}); err != nil {
		t.Fatalf("append the job to strand: %v", err)
	}
	markRunningShell(t, s, strandedID, strandedAt)
	t.Cleanup(func() { dropRunningShell(s, strandedID) })
	if err := os.Truncate(seeded.Path, seeded.Size); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	rebuilt, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if !containsJob(rebuilt.snapshot.Jobs, rebuilt.snapshot.SessionID, strandedID) {
		t.Fatal("the rebuilt page did not strand the running job")
	}

	// An ordinary append: a new shell job starts and stays running, so the next
	// live snapshot holds an ID the memo has never been asked about.
	const appendedID = "job_running_after_append"
	appendedAt := time.Unix(1_600_000_800, 0).UTC()
	if err := s.jobManager.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: appendedAt, JobID: appendedID, Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &appendedAt,
	}); err != nil {
		t.Fatalf("append the new running job: %v", err)
	}
	markRunningShell(t, s, appendedID, appendedAt)
	t.Cleanup(func() { dropRunningShell(s, appendedID) })

	refreshed, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the ordinary append: %v", err)
	}
	// Correctness with it: the appended job is durable, so it is placed in the
	// durable order exactly once, and the stranded one is still reported.
	var ids []string
	for rec := range refreshed.snapshot.Jobs.Records(refreshed.snapshot.SessionID, jobview.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if count := occurrenceCount(ids, appendedID); count != 1 {
		t.Fatalf("shell page = %d rows with %q counted %d times, want it exactly once", len(ids), appendedID, count)
	}
	if !slices.Contains(ids, strandedID) {
		t.Fatalf("shell page lost the stranded %q after an ordinary append: %v", strandedID, ids)
	}
}

// TestLiveActivityBase_EachLiveSnapshotKeepsItsOwnStrandedJobs pins the answer
// the stranded memo has to give when two requests hold different live sets over
// one published fold.
//
// A running job whose start was truncated away is stranded: the fold cannot
// place it, so the page must still show it. Two requests sample the live set at
// different moments, and the job sets differ — a job that started between them
// is in the later snapshot and not the earlier one. A memo keyed on the fold's
// publication answers the second request from the first request's IDs, so the
// job only the second request knows about is never asked about and never
// reported as stranded. Keyed per job ID, each request gets answers about its
// own set.
func TestLiveActivityBase_EachLiveSnapshotKeepsItsOwnStrandedJobs(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 4)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}
	seeded, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	// Two running jobs, both with their start records cut away below. They join
	// the live set one at a time, so the two loads sample different snapshots
	// over the same published fold.
	const firstID, secondID = "job_stranded_first", "job_stranded_second"
	firstAt := time.Unix(1_600_000_600, 0).UTC()
	secondAt := time.Unix(1_600_000_700, 0).UTC()
	for _, want := range []struct {
		id string
		at time.Time
	}{{firstID, firstAt}, {secondID, secondAt}} {
		if err := s.jobManager.store.Append(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: want.at, JobID: want.id, Type: jobstore.JobShell,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &want.at,
		}); err != nil {
			t.Fatalf("append %s: %v", want.id, err)
		}
	}
	markRunningShell(t, s, firstID, firstAt)
	t.Cleanup(func() { dropRunningShell(s, firstID) })
	t.Cleanup(func() { dropRunningShell(s, secondID) })

	// Remove both starts, then rebuild: one fold, published once, cannot place
	// either job.
	if err := os.Truncate(seeded.Path, seeded.Size); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	rebuilt, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if !containsJob(rebuilt.snapshot.Jobs, rebuilt.snapshot.SessionID, firstID) {
		t.Fatal("the rebuilt page did not strand the running job")
	}

	// A second job becomes live WITHOUT the journal changing, so the fold is not
	// published again: the next load holds the same published fold but a larger
	// live set. Its own start was truncated away with the first one, so it has no
	// durable row and must be stranded too. A memo keyed on the publication alone
	// believes it has already answered for this fold and never asks about the ID
	// the earlier snapshot never had, so this job silently disappears.
	markRunningShell(t, s, secondID, secondAt)
	later, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if !containsJob(later.snapshot.Jobs, later.snapshot.SessionID, secondID) {
		t.Fatal("a job that became live after the fold was published lost its stranded row: the memo answered for the wrong live set")
	}
	if !containsJob(later.snapshot.Jobs, later.snapshot.SessionID, firstID) {
		t.Fatal("the job both snapshots name lost its stranded row")
	}
}

// markRunningShell registers jobID as a running shell job in the manager, which
// is the live set a page overlays. The durable start record is the caller's to
// write; this only makes the job live.
func markRunningShell(t *testing.T, s *Session, jobID string, started time.Time) {
	t.Helper()
	s.jobManager.mu.Lock()
	s.jobManager.running[jobID] = &runningJob{
		rec: &jobstore.JobRecord{
			JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
		},
		done: make(chan struct{}), signal: func() {}, durableStarted: true,
	}
	s.jobManager.mu.Unlock()
}

// dropRunningShell retires jobID from the manager's live set.
func dropRunningShell(s *Session, jobID string) {
	s.jobManager.mu.Lock()
	delete(s.jobManager.running, jobID)
	s.jobManager.mu.Unlock()
}

// containsJob reports whether the page lists jobID as a shell record.
func containsJob(list *jobview.List, sessionID, jobID string) bool {
	for rec := range list.Records(sessionID, jobview.Shell, 0) {
		if rec.JobID == jobID {
			return true
		}
	}
	return false
}

// TestLiveActivityBase_OutOfOrderAppendAdvancesTheEpoch pins the other way a
// page's positions can move: not a truncation, but a start whose seq is older
// than one already folded. The journal scan returns it in file order, so the
// fold detects it belongs earlier and refolds from zero, inserting that row
// ahead of rows an earlier page already rendered. The caller used to discard
// that restart flag, so neither the epoch nor the revision moved and a
// continuation counted over the old order could repeat or skip a row.
func TestLiveActivityBase_OutOfOrderAppendAdvancesTheEpoch(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 2)
	before, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}

	// Append a start carrying an OLDER seq than the folded ones, which is what a
	// second writer to this journal looks like on disk. It goes through the raw
	// writer because the store assigns the next seq itself.
	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	started := time.Unix(1_600_000_000, 0).UTC()
	event := jobstore.Event{
		Kind: jobstore.EventJobStarted, Seq: 0, TS: started,
		JobID: "job_out_of_order", Type: jobstore.JobShell,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
	}
	line, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	f, err := os.OpenFile(snapshot.Path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open for append: %v", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		t.Fatalf("append out-of-order event: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	after, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the out-of-order append: %v", err)
	}
	if after.snapshot.JobsEpoch == before.snapshot.JobsEpoch {
		t.Fatalf("epoch = %d after a refold that inserted a row ahead of folded ones, want an advance from %d", after.snapshot.JobsEpoch, before.snapshot.JobsEpoch)
	}
	// The row is there, and it is ahead of the jobs it precedes in seq order.
	var ids []string
	for rec := range after.snapshot.Jobs.Records(after.snapshot.SessionID, jobview.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if len(ids) != 3 || ids[0] != "job_out_of_order" {
		t.Fatalf("records after the out-of-order append = %v, want job_out_of_order first of 3", ids)
	}
}

// TestLiveActivityBase_ObsoleteSnapshotIsResampledBeforeScanning pins what a
// stale boundary is: a boundary for content that no longer exists. A request
// samples a snapshot, stalls, and by the time it scans another request has
// repaired the journal and published a fold for the new content. The stalled
// request's own length describes the OLD file, so it must ask the store again
// rather than scan to a limit nothing backs any more.
//
// The assertion is the boundary the fold actually consumed, because that is
// what the damage is: with the obsolete limit, the scan reads to the length of
// a file that has been truncated and reports a generation that is not the
// file's.
func TestLiveActivityBase_ObsoleteSnapshotIsResampledBeforeScanning(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 3)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}
	stale, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}

	// Truncate to one record and let a normal read publish the repaired fold, so
	// the store's committed generation moves past the one the stalled request
	// sampled.
	raw := mustReadCurrentJournal(t, stale.Path)
	firstLine := bytes.IndexByte(raw, '\n') + 1
	if firstLine <= 0 {
		t.Fatal("journal has no first line")
	}
	if err := os.Truncate(stale.Path, int64(firstLine)); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	repaired, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if got := activityJobListLen(repaired.snapshot.Jobs); got != 1 {
		t.Fatalf("repaired load = %d records, want the 1 the file still has", got)
	}
	committed, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal after repair: %v", err)
	}
	if committed.Size >= stale.Size {
		t.Fatalf("committed length %d did not fall below the sampled %d; the fixture never made the snapshot obsolete", committed.Size, stale.Size)
	}

	// The stalled request resumes with its obsolete snapshot. Its scan must run
	// to the store's current boundary, not the length it remembered.
	calls := spyLiveActivityScans(t)
	folded, err := s.jobManager.liveActivityFold.Records(context.Background(), stale.Path, stale, func(ctx context.Context) (jobstore.CommittedJournalState, error) {
		return s.jobManager.store.CommittedJournal(ctx)
	}, scanJobJournal)
	if err != nil {
		t.Fatalf("stalled read: %v", err)
	}
	if got := activityJobListLen(folded.Jobs); got != 1 {
		t.Fatalf("stalled read = %d records, want the repaired 1", got)
	}
	for _, call := range *calls {
		if call.endOffset != committed.Size {
			t.Fatalf("stalled read scanned to %d, want the store's current committed boundary %d", call.endOffset, committed.Size)
		}
	}
	// The repaired fold already covers that boundary. A store whose metadata
	// cannot vouch for an unchanged length may still scan it again.
	if committed.MetadataResolvesWrites && len(*calls) != 0 {
		t.Fatalf("stalled read scanned %d times, want the repaired fold reused", len(*calls))
	}
	// The epoch is the published fold's: the stale request answered for the
	// current content, so it must not hand a page an epoch from before the
	// repair it did not perform.
	if folded.Epoch != repaired.snapshot.JobsEpoch {
		t.Fatalf("stalled read epoch = %d, want the repaired fold's %d", folded.Epoch, repaired.snapshot.JobsEpoch)
	}
}

// TestLiveActivityBase_RebuildsAfterAConfirmedTruncation pins the one case
// where a smaller committed boundary must NOT be served from the fold: the
// journal was truncated in place, so the rows the fold holds came from bytes the
// file no longer has. The store confirms it against the largest length it ever
// reported, and the read refolds from zero.
//
// The complementary case — a caller that merely sampled an older boundary
// during a normal append — must still hit the fold, and this test checks that
// too, because a fix that invalidated on every smaller sample would rescan the
// whole journal per racing request.
func TestLiveActivityBase_RebuildsAfterAConfirmedTruncation(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	seedLiveShellStarts(t, s, 3)
	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first load: %v", err)
	}

	// A caller that samples an older boundary than the fold already consumed
	// during a normal append is served the fold, not a rescan.
	snapshot, err := s.jobManager.store.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	stale := snapshot
	stale.Size = snapshot.Size - 1
	calls := spyLiveActivityScans(t)
	if _, err := s.jobManager.liveActivityFold.Records(context.Background(), stale.Path, stale, func(ctx context.Context) (jobstore.CommittedJournalState, error) {
		return s.jobManager.store.CommittedJournal(ctx)
	}, scanJobJournal); err != nil {
		t.Fatalf("records at an older boundary: %v", err)
	}
	if len(*calls) != 0 {
		t.Fatalf("an older sampled boundary during a normal append scanned %d times, want 0: %+v", len(*calls), *calls)
	}

	// Now truncate the journal behind the store's back, removing the last two
	// jobs, and read again. The fold must not report rows the file has lost.
	path := snapshot.Path
	raw := mustReadCurrentJournal(t, path)
	firstLine := bytes.IndexByte(raw, '\n') + 1
	if firstLine <= 0 {
		t.Fatal("journal has no first line")
	}
	if err := os.Truncate(path, int64(firstLine)); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	*calls = nil
	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if got := activityJobListLen(base.snapshot.Jobs); got != 1 {
		t.Fatalf("load after truncation = %d records, want the 1 the file still has", got)
	}
	// It rebuilt, so the scan started at byte zero rather than resuming past
	// content the file no longer holds.
	if len(*calls) == 0 {
		t.Fatal("the truncation was not rescanned")
	}
	for _, call := range *calls {
		if call.fromOffset != 0 {
			t.Fatalf("scan after truncation = %+v, want a rebuild from byte zero", call)
		}
	}
}

// mustReadCurrentJournal reads path as it is on disk now.
func mustReadCurrentJournal(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

// TestLiveActivityBase_RetainsItsFoldAcrossManyJournals pins the fold's
// retention: a live tree reads every descendant's journal through the process
// LRU, so a root fold held in that LRU is evicted by a descendant-heavy tree and
// rescanned whole on the next refresh. The root's fold lives on its job manager
// instead, so reading many other journals leaves it intact.
func TestLiveActivityBase_RetainsItsFoldAcrossManyJournals(t *testing.T) {
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	if s.jobManager == nil || s.jobManager.store == nil {
		t.Fatal("test session has no job store")
	}
	const total = 2 * activityMaxWorkUnits
	seedLiveShellStarts(t, s, total)

	if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
		t.Fatalf("first loadLiveActivityBase: %v", err)
	}

	// Visit more distinct journals than the shared cache holds entries, the way
	// a deep live tree does, then return to the root.
	for i := range historicalJobFoldCacheEntries + 16 {
		path := filepath.Join(stateDir, fmt.Sprintf("descendant-%03d", i), "jobs.jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		// A real journal, not an absent path: an absent path is a tombstone
		// the cache does not store, so it could never evict anything.
		line, err := json.Marshal(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: time.Unix(1_600_000_000, 0).UTC(),
			JobID: fmt.Sprintf("job_desc_%03d", i), Type: jobstore.JobShell,
			OwnerSessionID:   fmt.Sprintf("descendant-%03d", i),
			VisibleToSession: fmt.Sprintf("descendant-%03d", i),
		})
		if err != nil {
			t.Fatalf("marshal descendant event: %v", err)
		}
		if err := os.WriteFile(path, append(line, '\n'), 0o644); err != nil {
			t.Fatalf("write descendant journal: %v", err)
		}
		if _, _, _, err := historicalJobFoldCache.Load(context.Background(), path, scanJobJournal); err != nil {
			t.Fatalf("descendant fold %d: %v", i, err)
		}
	}

	calls := spyLiveActivityScans(t)
	again, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("loadLiveActivityBase after visiting descendants: %v", err)
	}
	if got := activityJobListLen(again.snapshot.Jobs); got != total {
		t.Fatalf("load = %d records, want the complete %d", got, total)
	}
	if len(*calls) != 0 {
		t.Fatalf("the root journal was rescanned %d times after descendant reads, want 0: %+v", len(*calls), *calls)
	}
}

// BenchmarkLiveActivityBase_RefreshRowsRead measures the cost this issue is
// about: how many journal rows one refresh of a live session's own activity
// reads, and what that costs.
//
// Two lanes, side by side on the SAME journal, because the comparison is the
// point and a single number would not show it:
//
//   - before: Store.Load, the cached whole-history read, which decodes nothing
//     on an unchanged journal but still clones every record on each call.
//   - after: the incremental fold, which reads only what was appended since the
//     previous refresh.
//
// The lanes are the two refresh shapes a subscription actually repeats: a poll
// that finds the journal unchanged, and a poll that finds one appended event
// and then keeps polling at the new, stable boundary. The single-event delta
// read is asserted rather than benchmarked — repeated appends inside one
// benchmark iteration land in the same clock tick on a fast host, which the
// store correctly reads as "this filesystem cannot resolve a write" and answers
// by refolding; TestLiveActivityBase_ReadsOnlyTheAppendedDelta and
// TestLiveActivityBase_FoldsOnlyCommittedBytes pin that shape exactly, at one
// row read against a whole history.
//
// Rows read are counted at the scan seam — the events actually decoded out of
// the journal — rather than inferred from the list a page rendered, and they
// are reported through b.ReportMetric so the numbers land on the benchmark
// line. The append that moves the boundary is performed with the timer
// STOPPED: its fsync costs milliseconds and would otherwise be charged to the
// refresh, which would make the two lanes look alike for a reason that has
// nothing to do with either read.
func BenchmarkLiveActivityBase_RefreshRowsRead(b *testing.B) {
	const total = 3 * activityMaxWorkUnits
	for _, shape := range []string{"unchanged-journal", "after-one-append"} {
		b.Run("store-load/"+shape, func(b *testing.B) {
			benchRefresh(b, total, shape, false)
		})
		b.Run("incremental-fold/"+shape, func(b *testing.B) {
			benchRefresh(b, total, shape, true)
		})
	}
}

// benchRefresh seeds a session of total shell starts and then, per iteration,
// refreshes its live activity base either through Store.Load (fold == false)
// or through the incremental fold (fold == true).
//
// shape "unchanged-journal" appends nothing between refreshes.
// shape "after-one-append" appends exactly one event during setup, before the
// timer starts, and then measures the refreshes that follow it at the new
// boundary.
func benchRefresh(b *testing.B, total int, shape string, fold bool) {
	b.Helper()
	stateDir := b.TempDir()
	s := newBenchSession(b, stateDir)
	seedBenchShellStarts(b, s, total)

	// Count the events each refresh actually decodes, in BOTH lanes, and never
	// the records it returns.
	//
	// Those are different numbers for the baseline. Store.Load serves its
	// cached fold once the journal is unchanged, so it decodes nothing and
	// returns the whole history: a "rows" metric built from the returned slice
	// would report the baseline at 6000 rows per refresh no matter what it cost,
	// and comparing the incremental path against that number would be comparing
	// a decode count against a record count. The seams below are where each lane
	// really parses a line, so they count the work and the two metrics can be
	// read side by side.
	// scannedRows counts the events the incremental lane's scanner returns, and is
	// used only to check that lane's own resume behaviour. It is NOT a decode
	// count and must never be added to one: those events were decoded by the
	// scanner, and decodedRead already counts them at the store seam.
	var scannedRows int64
	original := scanJobJournal
	testswap.Swap(b, &scanJobJournal, func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		events, toOffset, err := original(ctx, path, fromOffset, limits)
		scannedRows += int64(len(events))
		return events, toOffset, err
	})
	var storeDecodedRows int64
	originalDecode := jobstore.DecodeJournalEvent
	testswap.Swap(b, &jobstore.DecodeJournalEvent, func(data []byte, v any) error {
		storeDecodedRows++
		return originalDecode(data, v)
	})

	// Prime BOTH lanes so every measured iteration is the refresh shape a
	// subscription actually repeats, not a first cold read.
	//
	// The baseline must be primed for the comparison to mean anything. Its store
	// keeps a fold cache, so a repeat Store.Load returns the cached records
	// without decoding a line; leaving the first, cold decode inside the timed
	// loop would put the baseline's one-off read into an average of twenty and
	// report a cost per refresh that no steady-state reader pays. Priming makes
	// the two lanes answer the same question: what does one more refresh cost.
	if fold {
		if _, err := loadLiveActivityBase(context.Background(), s); err != nil {
			b.Fatalf("prime fold: %v", err)
		}
	} else {
		if _, err := s.jobManager.store.Load(); err != nil {
			b.Fatalf("prime store.Load: %v", err)
		}
	}
	if shape == "after-one-append" {
		if err := s.jobManager.store.Append(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: time.Unix(1_600_000_001, 0).UTC(),
			JobID: "job_bench_append", Type: jobstore.JobShell,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(),
		}); err != nil {
			b.Fatalf("append: %v", err)
		}
	}

	// decodedRead counts journal records PARSED, through the one seam every lane
	// reaches: the fold's scanner decodes what it reads, Store.Load decodes
	// what it reads, and both are counted here rather than in the caller's own
	// bookkeeping. Counting per-lane is how the earlier version came to report a
	// full incremental rescan as zero decodes while counting the baseline's
	// returned records as reads.
	var decodedRead int64
	// recordsReturned counts records handed to the caller, which is the cloning
	// cost and not a read. Both lanes report it the same way, so the metric means
	// the same thing in both rows.
	var recordsReturned int64
	refresh := func() {
		atDecoded := storeDecodedRows
		defer func() { decodedRead += storeDecodedRows - atDecoded }()
		if fold {
			loaded, err := loadLiveActivityBase(context.Background(), s)
			if err != nil {
				b.Fatalf("loadLiveActivityBase: %v", err)
			}
			recordsReturned += int64(activityJobListLen(loaded.snapshot.Jobs))
			return
		}
		records, err := s.jobManager.store.Load()
		if err != nil {
			b.Fatalf("store.Load: %v", err)
		}
		recordsReturned += int64(len(records))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		refresh()
	}
	b.StopTimer()
	// Two different numbers, and neither substitutes for the other:
	//
	//   records-returned/refresh — records the caller receives. It is NOT a count of
	//   copies: the fold hands back a published list, the baseline deep-copies one,
	//   and that difference shows in B/op rather than here. Named for what it
	//   counts so it cannot be read as either.
	//   decoded/refresh — journal records actually parsed, which is the read cost
	//   itself.
	//
	// The baseline (Store.Load) now reports 0 decoded per refresh and still pays
	// the records/refresh clone, which is the honest shape of the defect: the live
	// path's cost per refresh was never the decode alone.
	b.ReportMetric(float64(recordsReturned)/float64(b.N), "records-returned/refresh")
	b.ReportMetric(float64(decodedRead)/float64(b.N), "decoded/refresh")
	// The journal's event count is what "whole history" means here, so a reader
	// can see the ratio rather than infer it.
	journalRows := int64(total)
	if shape == "after-one-append" {
		journalRows++
	}
	b.ReportMetric(float64(journalRows), "journal-rows")
}

// newBenchSession builds the session these benchmarks drive. It mirrors
// newSession's zero-option fixture, which takes a *testing.T and so cannot be
// called from a benchmark.
func newBenchSession(b *testing.B, stateDir string) *Session {
	b.Helper()
	s, err := NewSession(benchClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(b.TempDir()), SessionConfig{
		StateDir:         stateDir,
		AgentsDocPath:    filepath.Join(b.TempDir(), "no-personal-AGENTS.md"),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(s.Close)
	return s
}

func seedBenchShellStarts(b *testing.B, s *Session, n int) {
	b.Helper()
	started := time.Unix(1_600_000_000, 0).UTC()
	seed := make([]jobstore.Event, 0, n)
	for i := range n {
		seed = append(seed, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started,
			JobID: fmt.Sprintf("job_bench_%06d", i), Type: jobstore.JobShell,
			OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
		})
	}
	if err := s.jobManager.store.AppendBatch(seed); err != nil {
		b.Fatalf("seed journal: %v", err)
	}
}
