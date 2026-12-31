package jobview

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
)

// writeJobLog appends events to sessionID's jobs.jsonl under stateDir through
// a real store and returns the journal's path.
func writeJobLog(t *testing.T, stateDir, sessionID string, events ...jobstore.Event) string {
	t.Helper()
	dir := schema.SessionWorkDir(stateDir, sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("open jobstore: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatalf("append %s: %v", event.Kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close jobstore: %v", err)
	}
	return path
}

// countingScan wraps jobstore's scan and records every call's offset and
// decoded count, so a test can prove what a load read rather than assume it.
type scanCall struct {
	fromOffset int64
	eventsRead int
}

func countingScan(calls *[]scanCall) Scan {
	return func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		events, toOffset, err := jobstore.ScanEventsFrom(ctx, path, fromOffset, limits)
		*calls = append(*calls, scanCall{fromOffset: fromOffset, eventsRead: len(events)})
		return events, toOffset, err
	}
}

// TestLoadCachedJobRecords_SecondRequestReadsOnlyTheAppendedDelta is crux
// (b): incrementality proven via an instrumented scan seam, not assumed —
// the second request after an append must read ONLY the delta (a nonzero
// fromOffset, and a decoded count matching exactly what was appended), not
// re-read the file from byte zero.
func TestLoadCachedJobRecords_SecondRequestReadsOnlyTheAppendedDelta(t *testing.T) {
	stateDir := t.TempDir()
	sessID := "deltaroot"
	started := time.Unix(2_000_000_000, 0).UTC()
	writeJobLog(t, stateDir, sessID,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_a", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_b", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started},
	)
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessID), "jobs.jsonl")
	cache := NewCache(16)

	var calls []scanCall
	scan := countingScan(&calls)

	first, _, _, err := cache.Load(context.Background(), jobsPath, scan)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if first.len() != 2 {
		t.Fatalf("first load = %d records, want 2", first.len())
	}
	if len(calls) != 1 || calls[0].fromOffset != 0 || calls[0].eventsRead != 2 {
		t.Fatalf("calls after first load = %+v, want exactly one call reading from offset 0 with 2 events", calls)
	}

	// mtime resolution on some filesystems is coarse (1s), so pin the
	// appended file's mtime strictly ahead of the one the cache recorded
	// rather than waiting for the clock to move.
	before, err := os.Stat(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	writeJobLog(t, stateDir, sessID,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started.Add(time.Second), JobID: "job_c", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started},
	)
	later := before.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(jobsPath, later, later); err != nil {
		t.Fatal(err)
	}

	second, _, _, err := cache.Load(context.Background(), jobsPath, scan)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if second.len() != 3 {
		t.Fatalf("second load = %d records, want 3 (2 old + 1 new)", second.len())
	}
	if len(calls) != 2 {
		t.Fatalf("the scan ran %d times total, want exactly 2", len(calls))
	}
	if calls[1].fromOffset == 0 {
		t.Fatalf("second call fromOffset = 0, want nonzero — a full rescan from byte zero is not incremental")
	}
	if calls[1].eventsRead != 1 {
		t.Fatalf("second call read %d events, want exactly 1 (only the newly appended job, not all 3)", calls[1].eventsRead)
	}
}

// TestLoadCachedJobRecords_RewrittenJournalForcesFullRescanWithCorrectResult
// is crux (c): a rewritten/shrunk journal forces a full rescan and produces
// the correct result for the NEW content — not a stale view, and not a
// broken merge of old and new.
func TestLoadCachedJobRecords_RewrittenJournalForcesFullRescanWithCorrectResult(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessID := "rewriteroot"
	started := time.Unix(3_000_000_000, 0).UTC()
	writeJobLog(t, stateDir, sessID,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_old_a", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_old_b", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job_old_c", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started},
	)
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessID), "jobs.jsonl")
	cache := NewCache(16)

	first, firstEpoch, _, err := cache.Load(context.Background(), jobsPath, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if first.len() != 3 {
		t.Fatalf("first load = %d records, want 3", first.len())
	}

	before, err := os.Stat(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	// A genuine rewrite: remove and recreate rather than append, so this is
	// not the same Store instance's own further writes — a repair tool or a
	// different process replacing the file entirely.
	if err := os.Remove(jobsPath); err != nil {
		t.Fatal(err)
	}
	newStarted := started.Add(time.Hour)
	writeJobLog(t, stateDir, sessID,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: newStarted, JobID: "job_new_x", Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &newStarted},
	)
	later := before.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(jobsPath, later, later); err != nil {
		t.Fatal(err)
	}

	second, secondEpoch, _, err := cache.Load(context.Background(), jobsPath, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if !reflect.DeepEqual(recordIDs(slices.Collect(second.all())), []string{"job_new_x"}) {
		t.Fatalf("second load = %v, want exactly the 1 new job and none of the 3 old ones", recordIDs(slices.Collect(second.all())))
	}
	if secondEpoch == firstEpoch {
		t.Fatalf("epoch unchanged (%d) across a rewrite, want it bumped so an in-flight continuation is detectably stale", firstEpoch)
	}
}

// TestLoadCachedJobRecords_ConcurrentRequestsShareOneFullScan is crux (f):
// concurrent requests for the same journal, race-detector clean, must
// coalesce onto one full scan, not N redundant ones.
func TestLoadCachedJobRecords_ConcurrentRequestsShareOneFullScan(t *testing.T) {
	stateDir := t.TempDir()
	sessID := "raceroot"
	started := time.Unix(4_000_000_000, 0).UTC()
	events := make([]jobstore.Event, 0, 50)
	for i := range 50 {
		jobID := fmt.Sprintf("job_race_%d", i)
		events = append(events, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
			OwnerSessionID: sessID, VisibleToSession: sessID, StartedAt: &started,
		})
	}
	writeJobLog(t, stateDir, sessID, events...)
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessID), "jobs.jsonl")
	cache := NewCache(16)

	var scanCalls atomic.Int32
	scan := func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		scanCalls.Add(1)
		return jobstore.ScanEventsFrom(ctx, path, fromOffset, limits)
	}

	const n = 20
	var wg sync.WaitGroup
	results := make([]*List, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _, _, errs[i] = cache.Load(context.Background(), jobsPath, scan)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("load[%d]: %v", i, err)
		}
		if results[i].len() != 50 {
			t.Fatalf("results[%d] = %d records, want 50", i, results[i].len())
		}
	}
	if got := scanCalls.Load(); got != 1 {
		t.Fatalf("the scan ran %d times for %d concurrent requests on the same journal, want exactly 1", got, n)
	}
}

func TestCacheDropsProvenanceAndStructuredResult(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessID := "striproot"
	started := time.Unix(5_000_000_000, 0).UTC()
	invalid := false
	lineage := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
		Chain:     []provenance.Entry{{Kind: "watch", WatchID: "w1", WatchGeneration: "g1", DeliveryID: "d1"}},
	}
	writeJobLog(t, stateDir, sessID,
		jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started, JobID: "job_strip",
			Type: jobstore.JobShell, OwnerSessionID: sessID, VisibleToSession: sessID,
			StartedAt: &started, Command: "echo hi", Provenance: lineage,
		},
	)
	jobsPath := filepath.Join(schema.SessionWorkDir(stateDir, sessID), "jobs.jsonl")
	cache := NewCache(4)
	runningList, _, _, err := cache.Load(context.Background(), jobsPath, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("load running: %v", err)
	}
	running := slices.Collect(runningList.Records(sessID, Shell, 0))
	if len(running) != 1 {
		t.Fatalf("running load got %d records, want 1", len(running))
	}
	if running[0].JobID != "job_strip" || running[0].Command != "echo hi" || running[0].Status != jobstore.StatusRunning {
		t.Fatalf("unexpected running projected fields: %+v", running[0])
	}
	if running[0].Provenance != nil || running[0].NotificationProvenance != nil {
		t.Fatalf("cached running jobview record retained provenance: %+v / %+v", running[0].Provenance, running[0].NotificationProvenance)
	}

	before, err := os.Stat(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	writeJobLog(t, stateDir, sessID,
		jobstore.Event{
			Kind: jobstore.EventJobFinished, TS: started.Add(time.Second), JobID: "job_strip",
			Status: jobstore.StatusCompleted, TerminalGen: "t1",
			StructuredResult: map[string]any{"ok": true}, StructuredResultValid: &invalid,
			StructuredResultReason: "unused", Provenance: lineage,
		},
		jobstore.Event{
			Kind: jobstore.EventJobNotificationPending, TS: started.Add(2 * time.Second), JobID: "job_strip",
			TerminalGen: "t1", Provenance: lineage,
		},
		jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started.Add(3 * time.Second), JobID: "job_delegate",
			Type: jobstore.JobType("delegate"), OwnerSessionID: sessID, VisibleToSession: sessID,
			StartedAt: &started, Provenance: lineage,
		},
		jobstore.Event{
			Kind: jobstore.EventJobFinished, TS: started.Add(4 * time.Second), JobID: "job_delegate",
			Status: jobstore.StatusCompleted, TerminalGen: "td1",
			StructuredResult: map[string]any{"ok": false}, StructuredResultValid: &invalid,
			StructuredResultReason: "schema_mismatch", Provenance: lineage,
		},
	)
	later := before.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(jobsPath, later, later); err != nil {
		t.Fatal(err)
	}
	list, _, _, err := cache.Load(context.Background(), jobsPath, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("load terminal: %v", err)
	}
	records := slices.Collect(list.Records(sessID, Shell, 0))
	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	rec := records[0]
	if rec.JobID != "job_strip" || rec.Command != "echo hi" || rec.Status != jobstore.StatusCompleted {
		t.Fatalf("unexpected projected fields: %+v", rec)
	}
	if rec.Provenance != nil || rec.NotificationProvenance != nil {
		t.Fatalf("cached jobview record retained provenance: %+v / %+v", rec.Provenance, rec.NotificationProvenance)
	}
	if rec.StructuredResult != nil || rec.StructuredResultValid != nil || rec.StructuredResultReason != "" {
		t.Fatalf("cached jobview record retained structured result: %+v", rec)
	}

	var delegateRec *jobstore.JobRecord
	for r := range list.all() {
		if r.JobID == "job_delegate" {
			delegateRec = r
		}
	}
	if delegateRec == nil {
		t.Fatal("cached jobview list missing legacy delegate record")
	}
	if delegateRec.Provenance != nil || delegateRec.NotificationProvenance != nil {
		t.Fatalf("cached delegate record retained provenance: %+v / %+v", delegateRec.Provenance, delegateRec.NotificationProvenance)
	}
	if delegateRec.StructuredResult != nil || delegateRec.StructuredResultValid != nil || delegateRec.StructuredResultReason != "" {
		t.Fatalf("cached delegate record retained structured result: %+v", delegateRec)
	}
}
