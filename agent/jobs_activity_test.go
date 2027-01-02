package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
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
		totalJobs = 3*activityquery.MaxWorkUnits + 1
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

	// PROJECTION still paginates one response at a time (activityquery.MaxWorkUnits
	// per page is a deliberate, separate response-size bound, not a load-time
	// ceiling) — but paginating all the way through must show every job
	// exactly once: no gaps (a job silently dropped), no repeats (a
	// continuation that never advances, looping the same page forever).
	seen := make(map[string]bool, totalJobs)
	params := appwire.JobsListParams{Ref: "local:" + rootID}
	const maxPages = 200 // generous: totalJobs/activityquery.MaxWorkUnits is at most ~100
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
	const shortHistory = 3 * activityquery.MaxWorkUnits
	longHistory := 12 * activityquery.MaxWorkUnits
	if raceDetectorEnabled {
		// Allocation counts are the same under -race; a shorter long history
		// keeps this serial test's one-time write and fold cheap there.
		longHistory = 6 * activityquery.MaxWorkUnits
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
	const total = 3 * activityquery.MaxWorkUnits
	seedLiveShellStarts(t, s, total)
	calls := spyLiveActivityScans(t)

	first, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("first loadLiveActivityBase: %v", err)
	}
	if got := activityJobListLen(first.Snapshot.Jobs); got != total {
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
	if got := activityJobListLen(second.Snapshot.Jobs); got != total {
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
	if got := activityJobListLen(third.Snapshot.Jobs); got != total+1 {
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
	if got := activityJobListLen(base.Snapshot.Jobs); got != 3 {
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
	if got := activityJobListLen(again.Snapshot.Jobs); got != 3 {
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
	if got := activityJobListLen(after.Snapshot.Jobs); got != 4 {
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
	var fold jobstore.LiveFold
	capped, err := fold.Records(context.Background(), final.Path, at(short), nil, scanJobJournal)
	if err != nil {
		t.Fatalf("records at a boundary inside the journal: %v", err)
	}
	var admittedIDs []string
	for rec := range capped.Jobs.Records("", jobstore.Shell, 0) {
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
	for rec := range full.Jobs.Records("", jobstore.Shell, 0) {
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
	if got := activityJobListLen(after.Snapshot.Jobs); got != 3 {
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
	for rec := range base.Snapshot.Jobs.Records(base.Snapshot.SessionID, jobstore.Shell, 0) {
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
	for rec := range stalled.Snapshot.Jobs.Records(stalled.Snapshot.SessionID, jobstore.Shell, 0) {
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
	if got := before.Snapshot.JobsEpoch; got != 0 {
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
	if got := activityJobListLen(after.Snapshot.Jobs); got != 1 {
		t.Fatalf("load after truncation = %d records, want the 1 the file still has", got)
	}
	if after.Snapshot.JobsEpoch == before.Snapshot.JobsEpoch {
		t.Fatalf("epoch = %d after a rebuild that removed rows, want an advance from %d", after.Snapshot.JobsEpoch, before.Snapshot.JobsEpoch)
	}

	// Resuming is fenced on two things: the epochs and, for a live root, the
	// clock's revision. Both tokens below carry the CURRENT revision, so only
	// the epoch separates them.
	revision := s.jobActivityClock.Revision()
	mint := func(jobsEpoch uint64) string {
		raw, err := json.Marshal(activityquery.Continuation{
			Version:   3,
			RootID:    s.ID(),
			SessionID: s.ID(),
			Revision:  revision,
			JobsEpoch: jobsEpoch,
		})
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	beforeTruncation := mint(before.Snapshot.JobsEpoch)
	afterTruncation := mint(after.Snapshot.JobsEpoch)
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
	run := job.NewRun(&jobstore.JobRecord{
		JobID: runningID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
	}, nil, func() {})
	run.DurableStarted = true
	s.jobManager.mu.Lock()
	s.jobManager.runs.Put(run)
	s.jobManager.mu.Unlock()
	t.Cleanup(func() {
		s.jobManager.mu.Lock()
		s.jobManager.runs.Remove(runningID)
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
	for rec := range base.Snapshot.Jobs.Records(base.Snapshot.SessionID, jobstore.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if !slices.Contains(ids, runningID) {
		t.Fatalf("records after truncation = %v, want the still-running %q kept", ids, runningID)
	}
	if got := base.Snapshot.Jobs.Counts(base.Snapshot.SessionID).Shell; got != len(ids) || got != 1 {
		t.Fatalf("shell count = %d over %v, want the running job counted once", got, ids)
	}
	// It pages: the record after skipping the only shell entry is nothing, and
	// the entry itself is reachable at position 0.
	var paged []string
	for rec := range base.Snapshot.Jobs.Records(base.Snapshot.SessionID, jobstore.Shell, 0) {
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
	for rec := range refreshed.Snapshot.Jobs.Records(refreshed.Snapshot.SessionID, jobstore.Shell, 0) {
		afterAppend = append(afterAppend, rec.JobID)
	}
	if !slices.Contains(afterAppend, runningID) {
		t.Fatalf("records after an unrelated append = %v, want the still-running %q still kept", afterAppend, runningID)
	}
	if got, want := refreshed.Snapshot.Jobs.Counts(refreshed.Snapshot.SessionID).Shell, len(afterAppend); got != want {
		t.Fatalf("shell count = %d over %v, want %d: a stranded running job is still counted", got, afterAppend, want)
	}
	// Retirement: once the job is no longer running, the fallback stops keeping
	// it. The durable row is still gone, so nothing should report it.
	s.jobManager.mu.Lock()
	s.jobManager.runs.Remove(runningID)
	s.jobManager.mu.Unlock()
	retired, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("load after the job stopped: %v", err)
	}
	for rec := range retired.Snapshot.Jobs.Records(retired.Snapshot.SessionID, jobstore.Shell, 0) {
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
	run := job.NewRun(&jobstore.JobRecord{
		JobID: runningID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
	}, nil, func() {})
	run.DurableStarted = true
	s.jobManager.mu.Lock()
	s.jobManager.runs.Put(run)
	s.jobManager.mu.Unlock()
	t.Cleanup(func() {
		s.jobManager.mu.Lock()
		s.jobManager.runs.Remove(runningID)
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
	for rec := range base.Snapshot.Jobs.Records(base.Snapshot.SessionID, jobstore.Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if !slices.Contains(ids, runningID) {
		t.Fatalf("shell page after the completion = %v, want the still-running %q rendered as a shell job", ids, runningID)
	}
	// The row the page renders is the manager's live record, not the durable
	// completion: a page that shows a running job as unsupported or as finished
	// would be reporting the truncation rather than the job.
	for rec := range base.Snapshot.Jobs.Records(base.Snapshot.SessionID, jobstore.Shell, 0) {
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
	if got := base.Snapshot.Jobs.Counts(base.Snapshot.SessionID).Shell; got != 1 {
		t.Fatalf("shell count = %d, want 1: the completion must not turn a running shell job into an unsupported record", got)
	}
	if got := base.Snapshot.Jobs.Counts(base.Snapshot.SessionID).Unsupported; got != 0 {
		t.Fatalf("unsupported count = %d, want 0: the same row must not be counted twice", got)
	}
}

// TestLiveActivityBase_WarmRefreshAfterARebuildKeepsTheStrandedJob pins the
// stranded-row fallback through a real session and store. After a rebuild, the
// page must know which running jobs the fold can no longer place: the first
// read reports them, an unchanged refresh reports the same set, and once a
// job regains a durable row the next read places it in the durable order
// exactly once. The zero-walk cost of the warm refresh is jobstore's own claim.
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
	run := job.NewRun(&jobstore.JobRecord{
		JobID: runningID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
	}, nil, func() {})
	run.DurableStarted = true
	s.jobManager.runs.Put(run)
	s.jobManager.mu.Unlock()
	t.Cleanup(func() {
		s.jobManager.mu.Lock()
		s.jobManager.runs.Remove(runningID)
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
	for rec := range warm.Snapshot.Jobs.Records(warm.Snapshot.SessionID, jobstore.Shell, 0) {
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
	for rec := range again.Snapshot.Jobs.Records(again.Snapshot.SessionID, jobstore.Shell, 0) {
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
	for rec := range regained.Snapshot.Jobs.Records(regained.Snapshot.SessionID, jobstore.Shell, 0) {
		if rec.JobID == runningID {
			occurrences++
		}
	}
	if occurrences != 1 {
		t.Fatalf("the running job appears %d times after it regained a durable row, want exactly 1", occurrences)
	}
	// 600 seeded rows plus this job's own start, which the fold now carries:
	// the stranded chunk is gone because its row is back in the durable order.
	if got, want := regained.Snapshot.Jobs.Counts(regained.Snapshot.SessionID).Shell, 601; got != want {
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
// refresh is jobstore's own claim.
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
	if !containsJob(rebuilt.Snapshot.Jobs, rebuilt.Snapshot.SessionID, strandedID) {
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
	for rec := range refreshed.Snapshot.Jobs.Records(refreshed.Snapshot.SessionID, jobstore.Shell, 0) {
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
	if !containsJob(rebuilt.Snapshot.Jobs, rebuilt.Snapshot.SessionID, firstID) {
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
	if !containsJob(later.Snapshot.Jobs, later.Snapshot.SessionID, secondID) {
		t.Fatal("a job that became live after the fold was published lost its stranded row: the memo answered for the wrong live set")
	}
	if !containsJob(later.Snapshot.Jobs, later.Snapshot.SessionID, firstID) {
		t.Fatal("the job both snapshots name lost its stranded row")
	}
}

// markRunningShell registers jobID as a running shell job in the manager, which
// is the live set a page overlays. The durable start record is the caller's to
// write; this only makes the job live.
func markRunningShell(t *testing.T, s *Session, jobID string, started time.Time) {
	t.Helper()
	s.jobManager.mu.Lock()
	run := job.NewRun(&jobstore.JobRecord{
		JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: started,
	}, nil, func() {})
	run.DurableStarted = true
	s.jobManager.runs.Put(run)
	s.jobManager.mu.Unlock()
}

// dropRunningShell retires jobID from the manager's live set.
func dropRunningShell(s *Session, jobID string) {
	s.jobManager.mu.Lock()
	s.jobManager.runs.Remove(jobID)
	s.jobManager.mu.Unlock()
}

// containsJob reports whether the page lists jobID as a shell record.
func containsJob(list *jobstore.List, sessionID, jobID string) bool {
	for rec := range list.Records(sessionID, jobstore.Shell, 0) {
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
	if after.Snapshot.JobsEpoch == before.Snapshot.JobsEpoch {
		t.Fatalf("epoch = %d after a refold that inserted a row ahead of folded ones, want an advance from %d", after.Snapshot.JobsEpoch, before.Snapshot.JobsEpoch)
	}
	// The row is there, and it is ahead of the jobs it precedes in seq order.
	var ids []string
	for rec := range after.Snapshot.Jobs.Records(after.Snapshot.SessionID, jobstore.Shell, 0) {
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
	if got := activityJobListLen(repaired.Snapshot.Jobs); got != 1 {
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
	if folded.Epoch != repaired.Snapshot.JobsEpoch {
		t.Fatalf("stalled read epoch = %d, want the repaired fold's %d", folded.Epoch, repaired.Snapshot.JobsEpoch)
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
	if got := activityJobListLen(base.Snapshot.Jobs); got != 1 {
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
	const total = 2 * activityquery.MaxWorkUnits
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
	if got := activityJobListLen(again.Snapshot.Jobs); got != total {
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
	const total = 3 * activityquery.MaxWorkUnits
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
			recordsReturned += int64(activityJobListLen(loaded.Snapshot.Jobs))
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

func seedWarmLiveChildActivity(t *testing.T, stateDir, delegateID, childID string, started, childStarted time.Time) (*Session, string) {
	t.Helper()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	descriptor := stableReadonlyDescriptor(s, delegateID)
	descriptor.ChildSessionID = childID
	descriptor.TranscriptRef = bucketref.RefFor("", childID)
	seedFinishedActivityDelegate(t, s, delegateID, descriptor, started)

	childJobsPath := s1cov_writeJobLog(t, stateDir, childID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: childStarted, JobID: "job_child",
		Type: jobstore.JobShell, OwnerSessionID: childID, VisibleToSession: childID,
		StartedAt: &childStarted, Description: "child shell",
	})
	savePastActivityMetaWithTreeRevision(t, stateDir, childID, "Child", s.ID(), 0)

	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{}); err != nil {
		t.Fatalf("warm the fold caches: %v", err)
	}
	return s, childJobsPath
}

func liveChildContinuationToken(s *Session, delegateID, childID string, jobsEpoch, delegatesEpoch uint64) string {
	raw, err := json.Marshal(activityquery.Continuation{
		Version:        3,
		RootID:         s.ID(),
		SessionID:      childID,
		Path:           []string{delegateID},
		JobsEpoch:      jobsEpoch,
		DelegatesEpoch: delegatesEpoch,
		Revision:       s.jobActivityClock.Revision(),
	})
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func encodeAgentContinuation(cont activityquery.Continuation) string {
	raw, err := json.Marshal(cont)
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func appendPastDelegateEvents(t *testing.T, stateDir, rootSessionID string, events ...delegatestore.Event) {
	t.Helper()
	store, err := delegatestore.Open(filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl"))
	if err != nil {
		t.Fatalf("open delegate journal: %v", err)
	}
	defer func() { _ = store.Close() }()
	existing, err := store.Load()
	if err != nil {
		t.Fatalf("load delegate journal: %v", err)
	}
	state, err := delegatestore.Fold(existing)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		t.Fatalf("append delegate events: %v", err)
	}
}

func bumpFoldGeneration(t *testing.T, path string, observeAbsence func()) {
	t.Helper()
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove %s: %v", path, err)
	}
	observeAbsence()
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatalf("restore %s: %v", path, err)
	}
}

func seedFinishedActivityDelegate(t *testing.T, s *Session, delegateID string, descriptor delegatestore.Descriptor, started time.Time) {
	t.Helper()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		result:                  "complete",
		communicated:            true,
		structuredResultPresent: true,
		descriptor:              descriptor,
		startedAt:               started,
		latestActivityAt:        started.Add(time.Second),
		endedAt:                 started.Add(2 * time.Second),
	})
	seedStableReadonlyFinish(t, s, delegateID, descriptor, started, finish, true)
}

func seedRetainedActivityDelegate(t *testing.T, s *Session, delegateID string) {
	t.Helper()
	descriptor := stableReadonlyDescriptor(s, delegateID)
	seedFinishedActivityDelegate(t, s, delegateID, descriptor, time.Unix(30, 0).UTC())
}

func pastStableDescriptor(ownerSessionID, childSessionID, task string) delegatestore.Descriptor {
	return delegatestore.Descriptor{
		ChildSessionID:   childSessionID,
		TranscriptRef:    bucketref.RefFor("", childSessionID),
		OwnerSessionID:   ownerSessionID,
		VisibleSessionID: ownerSessionID,
		Task:             task,
		AgentType:        "general",
		ToolNameCeiling:  []string{"communicate"},
		Resumable:        true,
	}
}

func writePastDelegates(t *testing.T, stateDir, rootSessionID string, descriptors ...delegatestore.Descriptor) {
	t.Helper()
	if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, descriptor := range descriptors {
		writer, err := transcript.NewWriter(transcriptPath(stateDir, descriptor.ChildSessionID), transcript.Header{
			SessionID:       descriptor.ChildSessionID,
			ParentSessionID: descriptor.OwnerSessionID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
	}
	store, err := delegatestore.Open(filepath.Join(jobsDir(stateDir, rootSessionID), "delegates.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		t.Fatal(err)
	}
	events := make([]delegatestore.Event, 0, len(descriptors))
	for i, descriptor := range descriptors {
		events = append(events, delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			TS:         time.Unix(int64(i+1), 0).UTC(),
			DelegateID: "dlg_" + strings.TrimPrefix(descriptor.ChildSessionID, "child"),
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
		})
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

func savePastActivityMeta(t *testing.T, stateDir, sessionID, name string) {
	t.Helper()
	savePastActivityMetaWithTreeRevision(t, stateDir, sessionID, name, "", 0)
}

func savePastActivityMetaWithTreeRevision(t *testing.T, stateDir, sessionID, name, rootID string, revision uint64) {
	t.Helper()
	meta := schema.SessionMeta{ID: sessionID, ProfileID: "openai", Model: "gpt-5.2", Name: name, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(1, 0).UTC(), JobTreeRevision: revision}
	if strings.TrimSpace(rootID) != "" {
		meta.JobTreeRootSessionID = rootID
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta(%s): %v", sessionID, err)
	}
}

// TestLiveActivitySessionLabel covers liveActivitySessionLabel including the nil-session guard.
func TestLiveActivitySessionLabel(t *testing.T) {
	t.Parallel()
	// Nil session.
	if got := liveActivitySessionLabel(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	// Real session uses id as label when no name/prompt.
	s := newTestSession(t)
	label := liveActivitySessionLabel(s)
	if label == "" {
		t.Fatal("label should not be empty for a real session")
	}
}

// TestDelegateStatusInfo_PayloadCapMatchesTheRead pins that the pushed
// delegate status drops the usage and worktree the activity read omits when the
// terminal packet's metadata runs past the payload cap. Without the same gate a
// pushed row carries fields a reconciliation read at the same revision removes,
// so the row flickers.
func TestDelegateStatusInfo_PayloadCapMatchesTheRead(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	metadata, err := json.Marshal(delegateTerminalPacketMetadata{
		Task:            strings.Repeat("t", activityquery.MaxDelegatePayloadBytes),
		CumulativeUsage: &schema.CumulativeUsage{InputTokens: 7, OutputTokens: 9, CacheReadTokens: 1, TotalTokens: 17},
		Worktree:        &delegateTerminalWorktreeReport{Path: "/tmp/wt", Branch: "b", HeadSHA: "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata) <= activityquery.MaxDelegatePayloadBytes {
		t.Fatalf("fixture metadata is %d bytes, want it over the %d-byte cap", len(metadata), activityquery.MaxDelegatePayloadBytes)
	}
	row := delegateSnapshot{
		id: "dlg_1",
		descriptor: delegatestore.Descriptor{
			ChildSessionID: "child", TranscriptRef: "local:child",
			OwnerSessionID: "root", Task: "brief",
		},
		lifecycle: delegateLifecycleRunning,
		phase:     delegatestore.PhaseRunning,
		latestPacket: &delegatestore.TerminalPacket{
			Kind: delegatestore.PacketReported, Metadata: metadata,
		},
	}
	info := delegateFrameStatusInfo(at, "root", row)
	if info.Usage != nil {
		t.Fatalf("pushed Usage = %+v, want it omitted over the %d-byte metadata cap", info.Usage, activityquery.MaxDelegatePayloadBytes)
	}
	if info.Worktree != nil {
		t.Fatalf("pushed Worktree = %+v, want it omitted over the %d-byte metadata cap", info.Worktree, activityquery.MaxDelegatePayloadBytes)
	}
	// A diagnostics status is not the frame, so it keeps them: the cap governs
	// push/read parity, not the detailed-status contract.
	diagnostics := delegateStatusInfoFromSnapshot(at, "root", row)
	if diagnostics.Usage == nil || diagnostics.Worktree == nil {
		t.Fatalf("diagnostics status dropped usage/worktree over the metadata cap")
	}
	snap := activityquery.SessionSnapshot{
		SessionID: "root", Ref: "local:root", RootID: "root",
		Delegates: map[string]activityquery.DelegateRow{"dlg_1": delegateRowFromSnapshot(row)},
	}
	tree, err := activityquery.ProjectBoundedTree(snap, "root", 0, 0, 0, at)
	if err != nil {
		t.Fatal(err)
	}
	delegate := tree.Root.Entries[0].Delegate
	if delegate.Usage != nil || delegate.Worktree != nil {
		t.Fatalf("read row carried usage/worktree the push omitted: %+v/%+v", delegate.Usage, delegate.Worktree)
	}
}

// Issue #5012: a nested delegate's OwnerSessionID names the physical root that
// admitted its runtime, while the session that ran its create is
// VisibleSessionID. The live and historical jobs-activity rosters must
// attribute the row to the creator, as job_list/job_status already do, not to
// the root.

func delegateCreatedBySession(delegateID, parentID, ownerSessionID, visibleSessionID, childSessionID string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   childSessionID,
			TranscriptRef:    bucketref.RefFor("", childSessionID),
			ParentDelegateID: parentID,
			OwnerSessionID:   ownerSessionID,
			VisibleSessionID: visibleSessionID,
			Task:             "creator/owner distinction",
			AgentType:        "general",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}},
	}
}

func attachLiveDelegateController(t *testing.T, s *Session) *delegateTreeController {
	t.Helper()
	controller, _ := newDelegateControllerTestHarness(t, 10, 10)
	controller.rootRuntime = s
	s.delegateController = controller
	return controller
}

func appendLiveDelegateEvents(controller *delegateTreeController, events ...delegatestore.Event) error {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	_, err := controller.appendLocked(events...)
	return err
}

func nestedCreatorDelegates(rootID, middleID, leafID string) (delegatestore.Descriptor, delegatestore.Descriptor) {
	middle := pastStableDescriptor(rootID, middleID, "middle task")
	leaf := pastStableDescriptor(rootID, leafID, "leaf task")
	leaf.ParentDelegateID = "dlg_" + strings.TrimPrefix(middleID, "child")
	leaf.VisibleSessionID = middleID
	return middle, leaf
}

func TestLiveActivityBaseAttributesNestedDelegateToCreator(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	controller := attachLiveDelegateController(t, s)
	rootID := s.ID()

	err := appendLiveDelegateEvents(controller,
		delegateCreatedBySession("dlg_middle", "", rootID, rootID, "child-middle"),
		delegateCreatedBySession("dlg_leaf", "dlg_middle", rootID, "child-middle", "child-leaf"),
	)
	if err != nil {
		t.Fatalf("seed delegates: %v", err)
	}

	base, err := loadLiveActivityBase(context.Background(), s)
	if err != nil {
		t.Fatalf("loadLiveActivityBase: %v", err)
	}
	if _, ok := base.Snapshot.Delegates["dlg_middle"]; !ok {
		t.Fatalf("root roster = %v, want the delegate it created", maps.Keys(base.Snapshot.Delegates))
	}
	if _, ok := base.Snapshot.Delegates["dlg_leaf"]; ok {
		t.Fatalf("root roster = %v, want the nested delegate attributed to its creator, not the physical owner",
			maps.Keys(base.Snapshot.Delegates))
	}
}

// A live root seeds the delegate-journal root from its own resolved root
// before visiting children. Without that seed, a first historical child whose
// own meta is missing falls back to its own session ID, scans a nonexistent
// per-child journal, and hides the nested delegates the shared journal
// attributes to it.
func TestLiveActivityTreeKeepsNestedDelegatesWhenFirstHistoricalChildMetaMissing(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)
	rootID := s.ID()
	middleID := "childlivemiddle"
	leafID := "childliveleaf"
	middleDelegateID := "dlg_" + strings.TrimPrefix(middleID, "child")
	leafDelegateID := "dlg_" + strings.TrimPrefix(leafID, "child")
	middle, leaf := nestedCreatorDelegates(rootID, middleID, leafID)
	writePastDelegates(t, stateDir, rootID, middle, leaf)

	started := time.Unix(9_100, 0).UTC()
	s1cov_writeJobLog(t, stateDir, leafID, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_live_leaf", Type: jobstore.JobShell,
		OwnerSessionID: leafID, VisibleToSession: leafID, StartedAt: &started,
	})
	savePastActivityMetaWithTreeRevision(t, stateDir, leafID, "Leaf", rootID, 0)

	controller := attachLiveDelegateController(t, s)
	err := appendLiveDelegateEvents(controller,
		delegateCreatedBySession(middleDelegateID, "", rootID, rootID, middleID),
	)
	if err != nil {
		t.Fatalf("seed live delegate: %v", err)
	}

	snapshot, _, _, err := activityTreeCaches().LoadLiveActivitySnapshot(context.Background(), stateDir, rootID, s.jobActivityClock, liveActivityBaseLoader(s), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("LoadLiveActivitySnapshot: %v", err)
	}
	middleRow, ok := snapshot.Delegates[middleDelegateID]
	if !ok {
		t.Fatalf("live root roster = %v, want the row it created", maps.Keys(snapshot.Delegates))
	}
	childID := middleRow.Descriptor.ChildSessionID
	child := snapshot.Children[childID]
	if child == nil {
		t.Fatal("first historical child is absent: its nested delegates from the shared journal were hidden (#5643)")
	}
	if _, ok := child.Delegates[leafDelegateID]; !ok {
		t.Fatalf("degraded child delegates = %v, want the nested delegate row", maps.Keys(child.Delegates))
	}
	leafChild := child.Children[leafID]
	if leafChild == nil {
		t.Fatal("nested leaf session did not load under the degraded child")
	}
	found := false
	for record := range leafChild.Jobs.Records(leafID, jobstore.Shell, 0) {
		if record != nil && record.JobID == "job_live_leaf" {
			found = true
		}
	}
	if !found {
		t.Fatalf("nested leaf jobs = %+v, want job %q", leafChild.Jobs, "job_live_leaf")
	}
}

// TestJobActivityTree_LiveContinuationRejectedAfterRevisionChanges asserts
// a live root's continuation is rejected on resume once the tree has
// mutated since mint time: a live root's JobsEpoch/DelegatesEpoch are
// always 0 (loadLiveActivityBase reads neither fold cache), so the epoch
// check in loadActivitySnapshotForParams provides no protection
// at all for a live continuation -- 0 == 0 always passes, even across a
// real mutation. This mints a valid live continuation (Path nil, matching
// markActivitySessionTruncated's own shape for the root's own list),
// forces a real mutation on the live tree (bumping jobActivityClock the
// same way an actual job-started/job-finished event would), and asserts
// resuming with the now-stale continuation is rejected -- proving the
// Revision check in loadActivitySnapshotForParams actually
// fires, not just that continuations carry the field.
func TestJobActivityTree_LiveContinuationRejectedAfterRevisionChanges(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)
	if s.jobActivityClock == nil {
		t.Fatal("expected a top-level live session to have a jobActivityClock")
	}
	cont := activityquery.Continuation{
		Version:   3,
		RootID:    s.ID(),
		SessionID: s.ID(),
		Revision:  s.jobActivityClock.Revision(),
	}
	token := encodeAgentContinuation(cont)
	if token == "" {
		t.Fatal("expected a non-empty encoded continuation")
	}

	// A real mutation on the live tree (the shape a job-started/finished
	// event actually produces) bumps the clock's revision, making the
	// continuation minted above stale.
	s.jobActivityClock.NextRevision()

	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token}); err == nil {
		t.Fatal("expected the stale live continuation to be rejected")
	} else if !strings.Contains(err.Error(), "live session changed") {
		t.Fatalf("error = %v, want a live-session-changed staleness error", err)
	}

	// Sanity check the positive case: a continuation minted against the
	// CURRENT revision is accepted.
	fresh := activityquery.Continuation{
		Version:   3,
		RootID:    s.ID(),
		SessionID: s.ID(),
		Revision:  s.jobActivityClock.Revision(),
	}
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: encodeAgentContinuation(fresh)}); err != nil {
		t.Fatalf("continuation minted against the current revision was rejected: %v", err)
	}
}

// TestJobActivityTree_LiveRootChildContinuationSurvivesHistoricalEpochs pins
// that a live root can page into a closed child. A live root reads neither
// fold cache, so every generation it mints is zero; the child it points at is
// read historically and reports the real generation of the journals it
// folded. Comparing the two rejects a continuation minted seconds earlier
// against journals nobody touched, and the branch becomes unreachable.
func TestJobActivityTree_LiveRootChildContinuationSurvivesHistoricalEpochs(t *testing.T) {
	t.Parallel()
	stateDir := realTempDirForTest(t)
	const delegateID = "dlg_live_epoch"
	const childID = "childliveepoch"
	s, _ := seedWarmLiveChildActivity(t, stateDir, delegateID, childID, time.Unix(10, 0).UTC(), time.Unix(20, 0).UTC())
	// Restamp the delegate journal so the child's next historical read
	// reports a nonzero generation.
	bumpFoldGeneration(t, filepath.Join(jobsDir(stateDir, s.ID()), "delegates.jsonl"), func() {
		if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{}); err != nil {
			t.Fatalf("observe the delegate journal gone: %v", err)
		}
	})
	_, delegatesState, _, err := activityTreeCaches().ScanRootDelegateState(context.Background(), stateDir, s.ID())
	if err != nil {
		t.Fatalf("ScanRootDelegateState: %v", err)
	}
	childJobsPath := filepath.Join(jobsDir(stateDir, childID), "jobs.jsonl")
	_, jobsEpoch, _, err := historicalJobFoldCache.Load(context.Background(), childJobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("load child jobs epoch: %v", err)
	}
	if delegatesState.Epoch == 0 {
		t.Fatal("fixture did not move the delegate journal's generation; the mismatch under test cannot occur")
	}

	// What a page under this live root mints for the child: the child's own
	// generations — the session the token targets is the one whose journals
	// a resume folds — and the live revision.
	token := liveChildContinuationToken(s, delegateID, childID, jobsEpoch, delegatesState.Epoch)
	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token}); err != nil {
		t.Fatalf("live root's own continuation into its untouched closed child was rejected: %v", err)
	}
}

// TestJobActivityTree_LiveRootChildContinuationRejectedAfterTheChildIsRewritten
// is the other half: a closed child's journal rewritten between mint and
// resume has to be caught. The live root's revision cannot see it — that clock
// moves for what the daemon does under this root, not for a file rewritten
// out of band — so the generations the token carries are the only evidence,
// and they are the target's own.
func TestJobActivityTree_LiveRootChildContinuationRejectedAfterTheChildIsRewritten(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const delegateID = "dlg_rewritten_child"
	const childID = "childrewritten"
	s, childJobsPath := seedWarmLiveChildActivity(t, stateDir, delegateID, childID, time.Unix(40, 0).UTC(), time.Unix(50, 0).UTC())
	_, delegatesState, _, err := activityTreeCaches().ScanRootDelegateState(context.Background(), stateDir, s.ID())
	if err != nil {
		t.Fatalf("ScanRootDelegateState: %v", err)
	}
	_, jobsEpoch, _, err := historicalJobFoldCache.Load(context.Background(), childJobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("load child jobs epoch: %v", err)
	}
	token := liveChildContinuationToken(s, delegateID, childID, jobsEpoch, delegatesState.Epoch)

	// The child's journal is replaced — the case a ResumeIndex is unsafe to
	// apply across, and the one the root's clock never sees.
	bumpFoldGeneration(t, childJobsPath, func() {
		// Straight at the fold cache: a session load stats a jobs journal and
		// skips it when it is missing, so only this read observes the absence
		// that moves the generation.
		if _, _, _, err := historicalJobFoldCache.Load(context.Background(), childJobsPath, scanJobJournal); err != nil {
			t.Fatalf("observe the child journal gone: %v", err)
		}
	})

	if _, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token}); err == nil {
		t.Fatal("resumed into a closed child whose journal was rewritten; want the continuation refused")
	} else if !strings.Contains(err.Error(), "underlying journal changed") {
		t.Fatalf("error = %v, want a journal-changed staleness error", err)
	}
}

// TestJobActivityTree_LiveContinuationRejectedAfterADelegateAppears pins that
// a live root's revision means "the shape of this tree changed", not only
// "a shell job started or finished". A session's entries are its shell jobs
// followed by its delegates in sorted order, so a delegate created between
// pages inserts into that list and moves every entry after it: a ResumeIndex
// minted before it lands somewhere else entirely, redelivering one entry and
// stepping over another. The continuation has to be refused, the same as for
// any other mutation the live fence exists to catch.
func TestJobActivityTree_LiveContinuationRejectedAfterADelegateAppears(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	seedRetainedActivityDelegate(t, s, "dlg_b")
	page, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(page.Root.Entries) != 1 {
		t.Fatalf("first page entries = %d, want 1", len(page.Root.Entries))
	}
	token := encodeAgentContinuation(activityquery.Continuation{
		Version:     3,
		RootID:      s.ID(),
		SessionID:   s.ID(),
		ResumeIndex: 1,
		Revision:    s.jobActivityClock.Revision(),
	})

	// A delegate created now sorts ahead of dlg_b and shifts it by one.
	seedRetainedActivityDelegate(t, s, "dlg_a")

	resumed, err := s.JobActivityTree(t.Context(), appwire.JobsListParams{Continuation: token})
	if err == nil {
		delivered := make([]string, 0, len(resumed.Root.Entries))
		for _, entry := range resumed.Root.Entries {
			if entry.Delegate != nil {
				delivered = append(delivered, entry.Delegate.DelegateID)
			}
		}
		t.Fatalf("resume delivered %v against a list that shifted under it; want the continuation refused", delivered)
	}
	if !strings.Contains(err.Error(), "live session changed") {
		t.Fatalf("error = %v, want a live-session-changed staleness error", err)
	}
}

// TestJobTreeShapeChange_SurvivesARestart pins that the revision a delegate
// creation moves reaches the session's metadata. The live fence is only worth
// the durability of the number behind it: a restart restores the clock from
// the last saved revision, so a move that never reached disk lets a
// continuation minted against the old delegate list be accepted against the
// new one — the very reordering the fence exists to catch.
func TestJobTreeShapeChange_SurvivesARestart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir}),
	)
	s.maybeAutoSave()
	before := s.jobActivityClock.Revision()

	// What appending a delegate_created event does, and what the commit that
	// appended it does once it is off the delegate tree's lock.
	s.noteJobTreeShapeChange()
	moved := s.jobActivityClock.Revision()
	if moved <= before {
		t.Fatalf("revision = %d, want it past %d", moved, before)
	}
	s.persistJobTreeShapeChange()

	meta, err := schema.LoadSessionMeta(stateDir, s.ID())
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	if meta.JobTreeRevision < moved {
		t.Fatalf("persisted JobTreeRevision = %d, want at least %d -- a restart would restore a revision from before the delegate appeared and accept a continuation minted against the old list", meta.JobTreeRevision, moved)
	}

	// A restore reads that number back, so the continuation minted before the
	// delegate appeared stays refused.
	restored := supervision.NewJobActivityClock(s.ID())
	restored.EnsureAtLeast(meta.JobTreeRevision)
	if restored.Revision() < moved {
		t.Fatalf("restored revision = %d, want at least %d", restored.Revision(), moved)
	}
}

// The journal commits a delegate before its child has a transcript, so a
// process lost in between, or a full disk, leaves a created delegate with no
// transcript file, or with one that has no complete header line. The file of a
// child that ran can be lost later. That delegate owes only what the journal
// queues, and its siblings and the roster stay readable. A transcript that has a
// header and cannot be read is still an error: its attention is unknown, not
// absent.
func TestLoadSessionDelegateStatus_ChildWithoutTranscript(t *testing.T) {
	t.Parallel()
	const (
		rootID      = "attnabsentroot"
		absentID    = "childattnabsent"
		siblingID   = "childattnsibling"
		absentRow   = "dlg_attnabsent"
		siblingRow  = "dlg_attnsibling"
		attentionID = "delegate:owed"
	)
	seed := func(t *testing.T) string {
		t.Helper()
		stateDir := t.TempDir()
		writePastDelegates(t, stateDir, rootID,
			pastStableDescriptor(rootID, absentID, "never started"),
			pastStableDescriptor(rootID, siblingID, "sibling"))
		writer, err := transcript.OpenWriter(transcriptPath(stateDir, siblingID))
		if err != nil {
			t.Fatalf("open sibling transcript: %v", err)
		}
		turn := schema.NewTurn(schema.TurnSteering, llm.User("report"))
		turn.AttentionID = attentionID
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatalf("append sibling attention: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close sibling transcript: %v", err)
		}
		if err := os.Remove(transcriptPath(stateDir, absentID)); err != nil {
			t.Fatalf("remove child transcript: %v", err)
		}
		return stateDir
	}
	load := func(t *testing.T, stateDir string) map[string]bool {
		t.Helper()
		status, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID})
		if err != nil {
			t.Fatalf("load delegate status: %v", err)
		}
		attention := make(map[string]bool, len(status))
		for _, row := range status {
			attention[row.DelegateID] = row.NeedsAttention
		}
		return attention
	}

	for name, content := range map[string][]byte{
		"no transcript":                nil,
		"empty transcript":             {},
		"header cut short":             []byte(`{"kind":"header","format_vers`),
		"blank line, header cut short": []byte("\n" + `{"kind":"header"`),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := seed(t)
			if content != nil {
				if err := os.WriteFile(transcriptPath(stateDir, absentID), content, 0o600); err != nil {
					t.Fatalf("write child transcript: %v", err)
				}
			}
			got := load(t, stateDir)
			want := map[string]bool{absentRow: false, siblingRow: true}
			if !maps.Equal(got, want) {
				t.Fatalf("needs attention by delegate = %v, want %v", got, want)
			}
		})
	}

	for name, ran := range map[string]func(t *testing.T, stateDir string){
		"transcript lost after a report": func(t *testing.T, stateDir string) {
			appendPastDelegateEvents(t, stateDir, rootID,
				delegateControllerRunStartedEvent(absentRow, 1, delegatestore.TriggerInitial, time.Unix(10, 0).UTC()),
				delegatestore.Event{
					Kind:       delegatestore.EventDelegateRunFinished,
					DelegateID: absentRow,
					RunFinished: &delegatestore.RunFinished{
						Generation:  1,
						Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: time.Unix(15, 0).UTC()},
						Disposition: delegatestore.DispositionReported,
						DeliveryID:  absentRow + "/delivery/1",
						Packet:      &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"done"`)},
					},
				})
		},
		"transcript lost after the child was saved": func(t *testing.T, stateDir string) {
			savePastActivityMeta(t, stateDir, absentID, "saved")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := seed(t)
			ran(t, stateDir)
			got := load(t, stateDir)
			want := map[string]bool{absentRow: false, siblingRow: true}
			if !maps.Equal(got, want) {
				t.Fatalf("needs attention by delegate = %v, want %v", got, want)
			}
			status, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID})
			if err != nil {
				t.Fatalf("load delegate status: %v", err)
			}
			for _, row := range status {
				if lost := row.DelegateID == absentRow; lost != (len(row.Diagnostics) > 0) {
					t.Errorf("diagnostics of %s = %q, want some for the lost transcript alone", row.DelegateID, row.Diagnostics)
				}
			}
		})
	}

	t.Run("damaged header before records", func(t *testing.T) {
		t.Parallel()
		stateDir := seed(t)
		records, err := os.ReadFile(transcriptPath(stateDir, siblingID))
		if err != nil {
			t.Fatalf("read sibling transcript: %v", err)
		}
		_, entries, _ := strings.Cut(string(records), "\n")
		if entries == "" {
			t.Fatal("the sibling transcript holds no record behind its header")
		}
		damaged := `{"kind":"header","format_vers` + "\n" + entries
		if err := os.WriteFile(transcriptPath(stateDir, absentID), []byte(damaged), 0o600); err != nil {
			t.Fatalf("damage child transcript: %v", err)
		}
		if _, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID}); err == nil {
			t.Fatal("a damaged transcript that holds records read as no attention owed")
		}
	})

	t.Run("journal still queues attention", func(t *testing.T) {
		t.Parallel()
		stateDir := seed(t)
		appendPastDelegateEvents(t, stateDir, rootID, attentionQueuedEvent(absentRow, attentionID, true))
		if got := load(t, stateDir); !got[absentRow] {
			t.Fatalf("needs attention by delegate = %v, want the queued row raised", got)
		}
	})

	t.Run("unreadable transcript", func(t *testing.T) {
		t.Parallel()
		stateDir := seed(t)
		if err := os.Mkdir(transcriptPath(stateDir, absentID), 0o755); err != nil {
			t.Fatalf("block child transcript: %v", err)
		}
		if _, _, err := LoadSessionDelegateStatus(t.Context(), stateDir, rootID, schema.SessionMeta{ID: rootID}); err == nil {
			t.Fatal("an unreadable transcript read as no attention owed")
		}
	})
}

// addDrainChild registers a live direct child session under root.
func addDrainChild(t *testing.T, root *Session) *Session {
	t.Helper()
	child := newSession(t)
	root.subagents.mu.Lock()
	root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child})
	root.subagents.mu.Unlock()
	return child
}

// stopGateChild records that root's delegate for child was stopped by its
// parent, which is what makes the drain treat child as stop-gated.
func stopGateChild(t *testing.T, root, child *Session) {
	t.Helper()
	const delegateID = "dlg_drain_stop_gate"
	started := agenttest.ClockStart().Add(-time.Second)
	descriptor := stableToolDescriptor(root, delegateID, "")
	descriptor.ChildSessionID = child.ID()
	lease := delegateLease{delegateID: delegateID, generation: 1}
	packet := delegatetree.StoppedTerminalPacket()
	root.delegateController.mu.Lock()
	defer root.delegateController.mu.Unlock()
	if _, err := root.delegateController.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: delegateID, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		delegateControllerRunStartedEvent(delegateID, lease.generation, delegatestore.TriggerInitial, started),
		delegatestore.Event{Kind: delegatestore.EventDelegateSubtreeStopRequested, DelegateID: delegateID, SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: delegateID}},
		delegatetree.RunFinishedEvent(delegateLeaseToCore(lease), delegatestore.OutcomeStopped, delegatestore.DispositionTerminalError, "stopped_by_parent", agenttest.ClockStart(), delegatetree.DeliveryID(delegateID, lease.generation), &packet),
	); err != nil {
		t.Fatal(err)
	}
}

// neverProcess fails the test if the drain runs a notification turn.
func neverProcess(t *testing.T) func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
	return func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		t.Error("drain ran a notification turn")
		return "", nil
	}
}

// Notifying the drain twice before it looks leaves a single queued wake, and a
// notify after it was consumed queues a new one.
func TestDrainWakeCoalescesNotifications(t *testing.T) {
	t.Parallel()
	wake, notify := newDrainWake()
	notify()
	notify()
	if !takeDrainWake(wake) {
		t.Fatal("notify queued no wake")
	}
	if takeDrainWake(wake) {
		t.Fatal("two notifies queued two wakes")
	}
	notify()
	if !takeDrainWake(wake) {
		t.Fatal("notify after the wake was consumed queued no wake")
	}
}

// waitDrainWake says which rail released it, so the drain can carry a consumed
// wake forward, and surfaces cancellation.
func TestWaitDrainWakeReportsWhatReleasedTheWait(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	queuedWake := func() chan struct{} {
		wake := make(chan struct{}, 1)
		wake <- struct{}{}
		return wake
	}
	queuedRecheck := func() chan time.Time {
		recheck := make(chan time.Time, 1)
		recheck <- agenttest.ClockStart()
		return recheck
	}
	for _, tc := range []struct {
		name      string
		ctx       context.Context
		wake      chan struct{}
		recheck   chan time.Time
		wantWoke  bool
		wantError error
	}{
		{name: "wake", ctx: context.Background(), wake: queuedWake(), recheck: make(chan time.Time), wantWoke: true},
		{name: "recheck", ctx: context.Background(), wake: make(chan struct{}), recheck: queuedRecheck()},
		{name: "cancelled", ctx: cancelled, wake: make(chan struct{}), recheck: make(chan time.Time), wantError: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			woke, err := waitDrainWake(tc.ctx, tc.wake, tc.recheck)
			if woke != tc.wantWoke || !errors.Is(err, tc.wantError) {
				t.Fatalf("waitDrainWake = (%v, %v), want (%v, %v)", woke, err, tc.wantWoke, tc.wantError)
			}
		})
	}
}

// A child whose job store cannot be read is reported as an error, not as
// having no outstanding work.
func TestDrainTreeHasOutstandingWorkReturnsChildStoreFault(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := addDrainChild(t, root)
	if err := child.jobManager.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	outstanding, err := root.treeHasOutstandingWork()
	if outstanding || !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("treeHasOutstandingWork = (%v, %v), want (false, ErrStoreClosed)", outstanding, err)
	}
}

// The drain neither returns quiescent nor spins when its own job store cannot
// be read: it ends with the store's error, with or without the real kick.
func TestDrainJobTreeReturnsStoreFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		drain func(*testing.T, *Session) (string, error)
	}{
		{name: "outstanding_scan", drain: func(t *testing.T, s *Session) (string, error) {
			return s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil }, neverProcess(t))
		}},
		{name: "default_kick", drain: func(_ *testing.T, s *Session) (string, error) {
			return s.drainJobTreeWith(context.Background(), make(chan time.Time), s.kickDriveTree, s.ProcessInputKind)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if err := s.jobManager.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			result, err := tc.drain(t, s)
			if result != "" || !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("drain = (%q, %v), want (empty, ErrStoreClosed)", result, err)
			}
		})
	}
}

// A kick failure ends the drain with that failure before any notification turn.
func TestDrainJobTreeReturnsKickFault(t *testing.T) {
	t.Parallel()
	want := errors.New("kick fault")
	s := newSession(t)
	result, err := s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return want }, neverProcess(t))
	if result != "" || !errors.Is(err, want) {
		t.Fatalf("drain = (%q, %v), want (empty, the kick fault)", result, err)
	}
}

// A failed notification turn ends the drain with that failure.
func TestDrainJobTreeReturnsNotificationTurnFault(t *testing.T) {
	t.Parallel()
	want := errors.New("turn fault")
	s := newSession(t)
	s.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch})
	turns := 0
	result, err := s.drainJobTreeWith(context.Background(), make(chan time.Time), func(context.Context) error { return nil },
		func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
			turns++
			return "", want
		})
	if result != "" || !errors.Is(err, want) || turns != 1 {
		t.Fatalf("drain = (%q, %v) after %d turns, want (empty, the turn fault) after 1", result, err, turns)
	}
}

// The kick reaches this session and every live child, and a failure at either
// level is returned.
func TestDrainKickDriveTreeVisitsEveryLevelAndReturnsItsFaults(t *testing.T) {
	t.Parallel()
	want := errors.New("kick fault")
	root := newSession(t)
	child := addDrainChild(t, root)

	var visited []*Session
	if err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
		visited = append(visited, s)
		return nil
	}); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if len(visited) != 2 || visited[0] != root || visited[1] != child {
		t.Fatalf("kicked sessions = %v, want root then child", visited)
	}

	for name, failing := range map[string]*Session{"root": root, "child": child} {
		err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
			if s == failing {
				return want
			}
			return nil
		})
		if !errors.Is(err, want) {
			t.Fatalf("%s kick fault = %v, want the fault", name, err)
		}
	}
}

// A child its parent stopped is never driven and never holds the drain open,
// even while it has attention queued.
func TestDrainStopGatedChildIsNeitherKickedNorOutstanding(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := addDrainChild(t, root)
	stopGateChild(t, root, child)
	child.enqueueJobNotification(delivery.JobNotification{JobID: "gated-attention"})

	if err := root.kickDriveTreeWith(context.Background(), func(s *Session, _ context.Context) error {
		if s == child {
			t.Error("kick drove the stop-gated child")
		}
		return nil
	}); err != nil {
		t.Fatalf("kick: %v", err)
	}
	if outstanding, err := root.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("treeHasOutstandingWork = (%v, %v), want (false, nil)", outstanding, err)
	}
	if live, err := root.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("subtreeHasLiveComponent = (%v, %v), want (false, nil)", live, err)
	}
}

// A session that is being retired refuses the kick's delivery flush, and that
// refusal ends the kick before anything is driven.
func TestDrainKickReturnsRetirementRefusalWithoutDriving(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	retirement := newRetiringRetirementController(t)
	root.retirementController.Store(retirement.retirementController)

	driven := false
	err := root.kickDriveTreeWith(context.Background(), func(*Session, context.Context) error {
		driven = true
		return nil
	})
	if !errors.Is(err, ErrRetirementUnavailable) {
		t.Fatalf("kick = %v, want ErrRetirementUnavailable", err)
	}
	if driven {
		t.Fatal("kick drove the session after its flush was refused")
	}
}

// backoffDrain runs the drain over live watch-send residue with a stub kick
// that counts every pass the schedule allowed to kick. The residue keeps the
// tree outstanding and live, so the loop parks after every pass and each
// recheck tick releases exactly one pass.
type backoffDrain struct {
	recheck chan time.Time
	kicks   *atomic.Int32
	done    chan struct{}
	cancel  context.CancelFunc
}

func startBackoffDrain(t *testing.T, sess *Session) *backoffDrain {
	t.Helper()
	seedWatchSendResidue(t, sess)
	ctx, cancel := context.WithCancel(context.Background())
	d := &backoffDrain{
		recheck: make(chan time.Time),
		kicks:   new(atomic.Int32),
		done:    make(chan struct{}),
		cancel:  cancel,
	}
	kick := func(context.Context) error {
		d.kicks.Add(1)
		return nil
	}
	go func() {
		defer close(d.done)
		_, _ = sess.drainJobTreeWith(ctx, d.recheck, kick, stallProcess)
	}()
	return d
}

func awaitDrainCancel(t *testing.T, cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("drain did not return after context cancel")
	}
}

// waitDrainBackoffKicks blocks until the drain's kick stub has run want times
// (failing if the drain returns first or the deadline passes). A recheck send
// completing proves only that waitDrainWake consumed the tick, not that the
// released pass ran its kick gate — so tests must synchronize on this
// observable count before asserting or cancelling, never straight after the
// send loop.
func waitDrainBackoffKicks(t *testing.T, done <-chan struct{}, kicks *atomic.Int32, want int32, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for kicks.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("%s: kicks = %d, want at least %d after 30s: the loop never ran its kick gate", what, kicks.Load(), want)
		}
		select {
		case <-done:
			t.Fatalf("%s: drain returned early with kicks = %d, want at least %d", what, kicks.Load(), want)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// TestDrainIdleBackoffKickCadence pins the adaptive kick schedule added for
// perf(drain-dirty): a drain that stays quiet (outstanding work remains but
// nothing moves) kicks every pass for the first drainBackoffFullRatePasses
// passes, then throttles to every drainBackoffSlowEvery-th pass, then to
// every drainBackoffDeepEvery-th pass past drainBackoffDeepAfter. The
// watchdog must stay unreachable throughout (live residue suppresses it), so a
// missing kick shows up as a kick-count shortfall, not a verdict change.
func TestDrainIdleBackoffKickCadence(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	d := startBackoffDrain(t, sess)
	defer d.cancel()

	// Drive exactly drainBackoffDeepAfter+2*drainBackoffDeepEvery quiet
	// passes and count the kicks the schedule allowed.
	const passes = drainBackoffDeepAfter + 2*drainBackoffDeepEvery
	// Expected kicks: full-rate prefix (one per pass) + slow tier (passes
	// 16..47 kick when quietPasses%4==0) + deep tier (passes 48..87 kick when
	// quietPasses%20==0). quietPasses equals the pass index (0-based) at the
	// gate, so expected = 16 + (passes 16..47 with i%4==0) + (passes 48..87
	// with i%20==0).
	want := int32(drainBackoffFullRatePasses)
	for i := drainBackoffFullRatePasses; i < passes; i++ {
		every := drainBackoffSlowEvery
		if i >= drainBackoffDeepAfter {
			every = drainBackoffDeepEvery
		}
		if i%every == 0 {
			want++
		}
	}
	for range passes {
		select {
		case d.recheck <- time.Now():
		case <-d.done:
			t.Fatal("drain returned early; want it to keep waiting on live residue")
		}
		// Each send releases exactly one parked pass and the next send blocks
		// until that pass parks again, so the send count equals the completed
		// pass count. A completed send proves only that the tick was consumed,
		// not that the released pass ran its kick gate — the final count is
		// awaited on kicks below instead of assumed here.
	}
	// Synchronize on the observable kick count before cancelling: asserting
	// straight after the send loop can miss the last pass's kick gate.
	waitDrainBackoffKicks(t, d.done, d.kicks, want, "kick cadence")
	awaitDrainCancel(t, d.cancel, d.done)

	if got := d.kicks.Load(); got != want {
		t.Fatalf("kicks over %d quiet passes = %d, want %d (full-rate %d + throttled cadence)", passes, got, want, drainBackoffFullRatePasses)
	}
}

// TestDrainIdleBackoffWakeResetsToFullRate pins the other half of the schedule:
// a wake edge (new work arriving mid-backoff) returns the loop to full-rate
// kicks immediately instead of letting a completion wait out the throttle.
func TestDrainIdleBackoffWakeResetsToFullRate(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	d := startBackoffDrain(t, sess)
	defer d.cancel()

	// Push past the full-rate prefix into the throttled tier. Each send
	// releases one parked pass, so the send count equals the completed pass
	// count — but a completed send proves only that the tick was consumed, not
	// that the released pass ran its kick gate. Wait for the observable count
	// before reading it.
	wantEntering := int32(drainBackoffFullRatePasses) + 1
	for range drainBackoffFullRatePasses + 2 {
		select {
		case d.recheck <- time.Now():
		case <-d.done:
			t.Fatal("drain returned during backoff entry")
		}
	}
	waitDrainBackoffKicks(t, d.done, d.kicks, wantEntering, "backoff entry")
	before := d.kicks.Load()
	if before != wantEntering {
		t.Fatalf("kicks entering backoff = %d, want %d (prefix full-rate plus first slow-tier kick)", before, wantEntering)
	}

	// New work: a wake edge. Fire it with no recheck in flight — the wake
	// channel is buffered, so the edge waits until the loop's next park (or
	// its next top-edge read) instead of racing a concurrent recheck send in
	// waitDrainWake's select. The next pass must kick despite the backoff.
	sess.notify()
	// Release further passes until the wake-triggered full-rate kick is
	// observable. A released pass either consumes the edge at the top (kicking
	// at full rate) or parks into it and carries it to the next pass, so the
	// edge cannot be lost; the deadline only guards a genuine hang.
	wakeDeadline := time.Now().Add(30 * time.Second)
	for d.kicks.Load() < before+1 {
		if time.Now().After(wakeDeadline) {
			t.Fatalf("kicks after wake = %d, want at least %d: a wake must return the loop to full-rate kicks", d.kicks.Load(), before+1)
		}
		select {
		case d.recheck <- time.Now():
		case <-d.done:
			t.Fatal("drain returned after wake; want another pass")
		case <-time.After(10 * time.Millisecond):
		}
	}
	awaitDrainCancel(t, d.cancel, d.done)
	if got := d.kicks.Load(); got < before+1 {
		t.Fatalf("kicks after wake = %d, want at least %d: a wake must return the loop to full-rate kicks", got, before+1)
	}
}

// TestDrainBackoffFinalKickDeliversUnreachableChildPending is the regression
// test for the backoff's skipped-kick hole: the quiescence scan
// (treeHasOutstandingWork) deliberately excludes forwarded terminal/watch
// records for unreachable children, and those surface only via
// renderUnreachableChildPendings inside the kick (kickDriveTree ->
// drainPendingWatchSends -> driveChildrenWithUndeliveredAttention). A pass
// that skipped its kick could therefore return quiescent while such work
// stayed undelivered. The fix runs one final unthrottled kick on the pass
// that would return quiescent, then re-scans.
//
// The fixture pairs that work with long-lived outstanding residue
// (seedWatchSendResidue): the residue holds the drain open through enough
// quiet passes to reach a throttled (skipped-kick) pass, then goes away —
// and the forwarded pending for the unreachable child is already seeded by
// then. The next pass scans quiescent (the scan excludes forwarded copies by
// design) with its kick skipped: without the fix it returns early with the
// work undelivered; with the fix the final kick renders it and the loop runs
// exactly one notification turn for it.
func TestDrainBackoffFinalKickDeliversUnreachableChildPending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testDrainBackoffFinalKickDeliversUnreachableChildPending)
}

func testDrainBackoffFinalKickDeliversUnreachableChildPending(t *testing.T) {
	sess := newSession(t)
	seedWatchSendResidue(t, sess)
	jm := sess.jobManager
	if outstanding, err := sess.treeHasOutstandingWork(); err != nil || !outstanding {
		t.Fatalf("precondition: residue must hold the drain open, got outstanding=%v err=%v", outstanding, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recheck := make(chan time.Time)
	var kicks atomic.Int32
	var turns atomic.Int32
	kick := func(ctx context.Context) error {
		kicks.Add(1)
		return sess.kickDriveTree(ctx)
	}
	// The process stub consumes the rendered pending (as a notification
	// turn's accept path would) and settles its durable copy, so the pass
	// after the final kick sees genuine quiescence.
	process := func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		turns.Add(1)
		for _, n := range sess.drainJobNotifications() {
			if n.TerminalGen == "" {
				continue
			}
			if err := jm.appendEvent(jobstore.Event{
				Kind: jobstore.EventJobNotificationDelivered, TS: jm.now(),
				JobID: n.JobID, TerminalGen: n.TerminalGen,
			}); err != nil {
				t.Errorf("settle rendered pending: %v", err)
			}
		}
		return "", nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sess.drainJobTreeWith(ctx, recheck, kick, process)
	}()

	// Phase 1: finish the full-rate prefix and one skipped-kick pass.
	// The drain runs its first pass (pass 0) before parking, so 17 sends
	// release passes 1..17: passes 0..16 kick at full rate (17 kicks) and
	// pass 17 (quietPasses=17, 17%4!=0) is the first pass that SKIPS its
	// kick. A completed send proves only that the tick was consumed, not
	// that the released pass ran its kick gate — so the streak below is
	// pinned on the observable kick count, not the send count.
	for range drainBackoffFullRatePasses + 1 {
		select {
		case recheck <- time.Now():
		case <-done:
			t.Fatal("drain returned before reaching a skipped-kick pass")
		}
	}
	// The last recheck send only releases the pass. Wait until that pass has
	// parked so it cannot inspect the fixture halfway through seeding.
	synctest.Wait()
	if got, want := kicks.Load(), int32(drainBackoffFullRatePasses)+1; got != want {
		t.Fatalf("full-rate prefix kicks = %d, want %d", got, want)
	}
	// Phase 2: while the loop is parked awaiting pass 18, seed a forwarded
	// terminal pending owned by a child that is nowhere in the live tree —
	// not a live direct subagent, no delegate descriptor, so childResumable
	// is false and the next kick renders it onto this session's rail — and
	// clear the residue. Both are pure store/flag writes (appendEvent is
	// store.Append: no enqueue, no wake), so the wake edge stays clear and
	// pass 18 still skips its kick deterministically.
	const childID = "child-gone"
	now := jm.now()
	gen := "gen-job_unreachable_tail"
	for _, event := range []jobstore.Event{
		{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_unreachable_tail",
			Type: jobstore.JobShell, OwnerSessionID: childID, VisibleToSession: jm.sessionID,
			StartedAt: &now, Command: "true", Description: "unreachable child shell",
		},
		{Kind: jobstore.EventJobFinished, TS: now, JobID: "job_unreachable_tail", Status: jobstore.StatusCompleted, Reason: "completed", EndedAt: &now, TerminalGen: gen},
		{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: "job_unreachable_tail", TerminalGen: gen},
	} {
		if err := jm.appendEvent(event); err != nil {
			t.Fatalf("seed unreachable-child pending: %v", err)
		}
	}
	jm.mu.Lock()
	jm.watchSends.FinishRetry()
	jm.mu.Unlock()
	// The parked drain cannot change the fixture. Clearing the residue is
	// synchronous, and the scan excludes the forwarded copy by design.
	if outstanding, err := sess.treeHasOutstandingWork(); err != nil || outstanding {
		t.Fatalf("precondition: tree must read quiescent after residue clear, got outstanding=%v err=%v", outstanding, err)
	}
	// Phase 3: release pass 18. Without the fix it returns quiescent with
	// the pending undelivered (turns stays 0 and done closes); with the fix
	// the final kick renders it onto the rail and the loop runs exactly one
	// notification turn for it.
	//
	// The render itself raises no wake (enqueueJobNotification queues
	// without notifying), so after a skipped pass's re-kick the loop parks
	// with the work queued but no edge set. A recheck tick is what releases
	// the confirming pass that runs the turn — and a test tick sent while
	// the loop is still inside the re-kick waits for that park instead of
	// racing it (the recheck channel is unbuffered). Keep sending until the
	// turn is observable; the turn count, not the send count, is the signal.
	// If done closes first with turns==0, that IS the bug under test: the
	// drain returned quiescent on a skipped kick without rendering.
	deadline := time.Now().Add(30 * time.Second)
	for turns.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("notification turns = %d, want 1: the final kick must surface the unreachable child's pending before the drain may return", turns.Load())
		}
		select {
		case recheck <- time.Now():
		case <-done:
			if turns.Load() != 1 {
				t.Fatalf("drain returned quiescent with notification turns = %d, want 1: a throttled pass stranded the unreachable child's pending", turns.Load())
			}
		case <-time.After(10 * time.Millisecond):
		}
	}
	awaitDrainCancel(t, cancel, done)
	if got := turns.Load(); got != 1 {
		t.Fatalf("notification turns = %d, want exactly 1", got)
	}
	if got := sess.peekNotifications(); got != 0 {
		t.Fatalf("queued notifications after drain = %d, want 0: the turn must have consumed the render", got)
	}
	// At least the full-rate prefix (17) plus the skipped pass's re-kick ran:
	// without the fix the drain returns quiescent with turns==0 and exactly
	// the prefix count, so a shortfall here and the turn assertion above both
	// fail. No exact upper bound: release ticks sent while the loop parks
	// each run one more pass, so the confirming turn pass and any further
	// re-kicks only add kicks past this floor.
	if got, want := kicks.Load(), int32(drainBackoffFullRatePasses)+2; got < want {
		t.Fatalf("kicks = %d, want at least %d (full-rate prefix plus the skipped pass's re-kick)", got, want)
	}
}

// enqueueLeftoverNotification puts an in-memory notification for jobID on the
// session's own rail, mirroring what a job that finalized during the final
// round leaves behind when the model ends the turn anyway.
func enqueueLeftoverNotification(t *testing.T, sess *Session, jobID string) {
	t.Helper()
	rec, err := sess.jobManager.loadStoredJob(jobID)
	if err != nil {
		t.Fatalf("load job store: %v", err)
	}
	if rec == nil {
		t.Fatalf("job %s not in store", jobID)
	}
	sess.enqueueJobNotification(delivery.FromRecord(rec))
}

// seedWatchSendResidue leaves the job manager in the wedged-settlement state
// the #329 hang trials showed around delegate-lane (dlg_*) watches: a stable
// watch settlement claim that nothing in this process will ever finish. It
// keeps hasPendingWatchSends true, which counts as BOTH outstanding work
// (treeHasOutstandingWork) and a live/deliverable component
// (subtreeHasLiveComponent) — so the drain neither quiesces nor ever reaches
// the stall watchdog's verdict.
func seedWatchSendResidue(t *testing.T, sess *Session) {
	t.Helper()
	jm := sess.jobManager
	// A claimed batch whose retry was settled in memory leaves the claim
	// alone: the drain's retry pass then stands down without settling it.
	residue := watch.Settlement[*watchConfig]{Config: &watchConfig{}, State: jobstore.WatchSendState{DeliveryID: "wd_drain_residue"}}
	jm.mu.Lock()
	jm.watchSends.RememberRetry(residue)
	if _, owned := jm.watchSends.ClaimRetries(); !owned {
		jm.mu.Unlock()
		t.Fatal("setup: the residue settlement claim must be taken")
	}
	jm.mu.Unlock()
	jm.forgetStableWatchSettlementRetry(residue.State)

	outstanding, err := sess.treeHasOutstandingWork()
	if err != nil || !outstanding {
		t.Fatalf("precondition: residue must count as outstanding work, got %v err=%v", outstanding, err)
	}
	live, err := sess.subtreeHasLiveComponent()
	if err != nil || !live {
		t.Fatalf("precondition: residue must suppress the stall watchdog, got live=%v err=%v", live, err)
	}
	stalled, err := sess.drainSubtreeIsStalled()
	if err != nil || stalled {
		t.Fatalf("precondition: residue must NOT read as a genuine stall, got stalled=%v err=%v", stalled, err)
	}
}

// TestTerminalDrainExitsDespiteWatchSendResidue is the #329 dead-hang
// regression (train-fasttext, count-dataset-tokens, filter-js-from-html): the
// model ended the process-ending turn, no live work remains anywhere, but
// watch-send residue keeps the drain outstanding AND keeps the stall watchdog
// suppressed — a livelock that previously held the process open until the
// harness killed it. Once the terminal communicate is accepted, residue with
// no live work behind it must be abandoned so the process can exit.
func TestTerminalDrainExitsDespiteWatchSendResidue(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("all done") })
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))

	ctx, cancel := context.WithTimeout(context.Background(), testwait.Budget(t))
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "do the task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	seedWatchSendResidue(t, sess)

	drained, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree must exit cleanly past terminal residue, got: %v", err)
	}
	if drained != "" {
		t.Fatalf("drain result = %q, want empty (no drain turn ran)", drained)
	}
	if ctx.Err() != nil {
		t.Fatal("drain only returned because the context expired: this is the #329 hang")
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
}

// TestTerminalDrainKeepsFinalizingDelegateLive pins the finalize window the
// #3531 drain flakes fall through. A delegate's run clears its own
// running/finalizing flags (subagents.go, before announceFinishedGeneration)
// while the controller still holds the generation finalizing until its tail
// has announced the result. In that window the child is live work — its
// completion is about to be delivered — so the terminal-residue verdict must
// not read it as undeliverable residue and let the drain exit before the
// result is announced. holdDelegateTail pins exactly that window with no
// timing; the old inline predicate (running||finalizing||driving) reported the
// child dead and the drain abandoned the still-owed completion, printing the
// pre-drain "waiting" turn instead of the delegate's result.
func TestTerminalDrainKeepsFinalizingDelegateLive(t *testing.T) {
	held := holdDelegateTail(t, holdBeforeAnnouncement)
	held.s.acceptTerminalCommunicate()

	live, err := held.s.subtreeHasLiveTerminalDrainWork()
	if err != nil {
		t.Fatalf("subtreeHasLiveTerminalDrainWork: %v", err)
	}
	if !live {
		t.Fatal("a delegate whose run ended but whose generation is still finalizing must keep the terminal drain live: its result has not been announced yet, so reading it as residue abandons the completion and exits before it is drained (issue #3531)")
	}
}

// A drain waits out a delegate whose finished generation hasn't announced
// its result yet: the child has stopped finalizing locally, but its result
// still has to reach the parent, so the tree is not quiet.
func TestDrainCountsADelegateWhoseResultIsUnannouncedAsOutstanding(t *testing.T) {
	t.Parallel()
	held := holdDelegateTail(t, holdBeforeAnnouncement)
	defer held.release()
	outstanding, err := held.s.treeHasOutstandingWork()
	if err != nil {
		t.Fatalf("treeHasOutstandingWork: %v", err)
	}
	if !outstanding {
		t.Fatal("the tree read quiet while a finished generation's result was still unannounced")
	}
}

// TestPostTerminalNotificationTurnEmptyResponseFinishesIdle is the other half
// of the #329 sanitize-git-repo regression. A notification turn that
// legitimately runs after the terminal communicate (a live job finished during
// the drain) can meet a model that has nothing left to say — an empty
// response. The empty-response retry path must not inject "please continue"
// and resurrect a run the model already declared over: the turn finishes idle
// on the first empty response, with no retry provider call.
func TestPostTerminalNotificationTurnEmptyResponseFinishesIdle(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("the answer") }, func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	})
	sess := newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "do the task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// A fresh completion arriving AFTER the terminal communicate (live-work
	// shape): durable pending plus its queued notification.
	seedOwnedDurablePending(t, sess.jobManager, "job-late", jobstore.JobShell)
	enqueueLeftoverNotification(t, sess, "job-late")

	out, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if out != "" {
		t.Fatalf("notification turn result = %q, want empty", out)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider calls = %d, want 2: an empty post-terminal response must finish idle, not retry", got)
	}
}

// TestNormalDrainStillWaitsOnWatchSendResidue pins the #329 design boundary:
// WITHOUT a terminal communicate (the turn ended some other way), residue is
// treated exactly as before — the drain keeps waiting for the machinery to
// convert it, and only the caller's context bounds the wait. The discard rule
// is gated on the model having explicitly ended the process-ending turn.
func TestNormalDrainStillWaitsOnWatchSendResidue(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	seedWatchSendResidue(t, sess)

	ctx, cancel := context.WithCancel(context.Background())
	recheck := make(chan time.Time)
	firstKick := make(chan struct{})
	secondKick := make(chan struct{})
	releaseKick := make(chan struct{})
	var kickCount atomic.Int32
	kick := func(context.Context) error {
		switch kickCount.Add(1) {
		case 1:
			close(firstKick)
		case 2:
			close(secondKick)
			<-releaseKick
		}
		return nil
	}
	type drainResult struct {
		out string
		err error
	}
	done := make(chan drainResult, 1)
	go func() {
		out, err := sess.drainJobTreeWith(ctx, recheck, kick, sess.ProcessInputKind)
		done <- drainResult{out: out, err: err}
	}()

	<-firstKick
	// An unbuffered recheck send completes only when waitDrainWake is actually
	// parked on the drain's production select. The second kick proves the drain
	// woke and began another pass without returning.
	recheck <- agenttest.ClockStart()
	<-secondKick
	select {
	case got := <-done:
		t.Fatalf("normal drain returned after a real park while residue remained: %+v", got)
	default:
	}

	// Release every test-owned waiter, then await deterministic cleanup.
	cancel()
	close(releaseKick)
	got := <-done
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("drain error after cancellation = %v, want context canceled", got.err)
	}
	if got.out != "" {
		t.Fatalf("drain result after cancellation = %q, want empty", got.out)
	}
}
