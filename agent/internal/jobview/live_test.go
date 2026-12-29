package jobview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/internal/testwait"
)

// liveJournal stands where the job manager stands in production: it owns one
// jobstore journal a LiveFold extends, appends to it through a real store, and
// reports the store's committed boundary to the fold. session is the owner
// every seeded record carries, where a session's own ID would be.
type liveJournal struct {
	t       *testing.T
	path    string
	store   *jobstore.Store
	session string
}

// newLiveJournal opens an empty journal and seeds it with n shell jobs the
// session owns.
func newLiveJournal(t *testing.T, n int) *liveJournal {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("open jobstore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	j := &liveJournal{t: t, path: path, store: store, session: "session-a"}
	started := time.Unix(1_600_000_000, 0).UTC()
	seed := make([]jobstore.Event, 0, n)
	for i := range n {
		seed = append(seed, jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: started,
			JobID: fmt.Sprintf("job_live_%06d", i), Type: jobstore.JobShell,
			OwnerSessionID: j.session, VisibleToSession: j.session, StartedAt: &started,
		})
	}
	j.pinBeforeAppend()
	if err := store.AppendBatch(seed); err != nil {
		t.Fatalf("seed the journal: %v", err)
	}
	if n > 0 {
		j.pinBeforeAppend()
	}
	return j
}

// Book a distinct timestamp before sampling the fold's baseline. If the next
// append lands in the same filesystem tick, the store must distrust even an
// unchanged length and the read would exercise a full rebuild instead.
func (j *liveJournal) pinBeforeAppend() {
	j.t.Helper()
	pinned := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(j.path, pinned, pinned); err != nil {
		j.t.Fatal(err)
	}
	j.committed(context.Background())
}

// startShell appends a shell job the session owns and returns its record as
// the live set would carry it.
func (j *liveJournal) startShell(jobID string, at time.Time) *jobstore.JobRecord {
	j.t.Helper()
	if err := j.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: j.session, VisibleToSession: j.session, StartedAt: &at,
	}); err != nil {
		j.t.Fatalf("append %s: %v", jobID, err)
	}
	return &jobstore.JobRecord{
		JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: j.session, VisibleToSession: j.session, StartedAt: at,
	}
}

func (j *liveJournal) committed(ctx context.Context) jobstore.CommittedJournalState {
	j.t.Helper()
	committed, err := j.store.CommittedJournal(ctx)
	if err != nil {
		j.t.Fatalf("CommittedJournal: %v", err)
	}
	return committed
}

// readLive reads the journal the way a live session's activity read does:
// it samples the store's committed boundary, extends f to it with the
// boundary re-sampled on f's own schedule, and overlays live on the list.
func (j *liveJournal) readLive(ctx context.Context, f *LiveFold, scan Scan, live map[string]*jobstore.JobRecord) (*List, error) {
	committed := j.committed(ctx)
	folded, err := f.Records(ctx, committed.Path, committed, func(readCtx context.Context) (jobstore.CommittedJournalState, error) {
		return j.store.CommittedJournal(readCtx)
	}, scan)
	if err != nil {
		return nil, err
	}
	return f.OverlayLive(folded, live), nil
}

// shellPage lists the session's shell rows in list order.
func shellPage(jobs *List, session string) []string {
	var ids []string
	for rec := range jobs.Records(session, Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	return ids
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

// appendRaw writes data past the journal's end without the store, the way a
// torn trailing record lands.
func appendRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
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

// TestLiveActivityBase_AbandonedScanStaysRegisteredUntilItExits pins the
// ownership rule that makes the fold safe: while an extension is still running
// it owns the position map, so the fold must not offer a second extension over
// the same base. The abandoned scan therefore keeps its registration until its
// goroutine exits, publishes nothing, and the next caller waits for that exit
// and retries rather than extending beside it.
func TestLiveActivityBase_AbandonedScanStaysRegisteredUntilItExits(t *testing.T) {
	j := newLiveJournal(t, 3)
	var f LiveFold

	// The first scan blocks until the test lets it go, and then finishes as if
	// its cancellation had not arrived yet: the point is the window between
	// the last waiter leaving and the goroutine actually exiting.
	var scans atomic.Int32
	entered := make(chan struct{}, 1)
	finish := make(chan struct{})
	scan := func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		if scans.Add(1) == 1 {
			entered <- struct{}{}
			<-finish
		}
		return jobstore.ScanEventsFrom(ctx, path, fromOffset, limits)
	}

	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)
	go func() {
		_, err := j.readLive(ctx, &f, scan, nil)
		abandoned <- err
	}()
	<-entered
	cancel()
	if err := <-abandoned; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned load = %v, want context.Canceled", err)
	}

	// The goroutine has not exited yet, so the scan is still the registered
	// extension of this fold.
	f.mu.Lock()
	registered := f.scanning != nil
	f.mu.Unlock()
	if !registered {
		t.Fatal("the abandoned scan was deregistered while its goroutine was still running")
	}

	// A caller arriving now waits for that exit instead of extending beside
	// it, then starts its own scan once the fold is free.
	next := make(chan error, 1)
	go func() {
		_, err := j.readLive(context.Background(), &f, scan, nil)
		next <- err
	}()
	// The next caller cannot have started a scan while the first is
	// registered, which is what keeps two extensions off the position map:
	// it has registered as a waiter on that same scan instead.
	testwait.Until(t, "the second caller to wait on the abandoned scan", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.scanning != nil && f.scanning.waiters == 1 && f.scanning.abandoned
	})
	if got := scans.Load(); got != 1 {
		t.Fatalf("scans = %d while the first was still running, want 1", got)
	}

	close(finish)
	if err := <-next; err != nil {
		t.Fatalf("load after the abandoned scan exited: %v", err)
	}

	// The abandoned extend published nothing, so the retry read the journal
	// itself rather than resuming from a base the canceled read half-built.
	var calls []scanCall
	if _, err := j.readLive(context.Background(), &f, countingScan(&calls), nil); err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("the fold was rescanned %d times after the retry completed, want 0: %+v", len(calls), calls)
	}
}

// TestLiveActivityBase_ExtendsToTheCallersOwnBoundary pins the other half of
// sharing: a caller may join a scan that started before an append its own
// boundary includes. That scan's fold is short of what the caller asked for, so
// the caller's read must extend the remaining delta before returning. Serving
// the short fold under the caller's newer revision is what lets a continuation
// skip the job it never saw — or repeat a delegate, once the missing row shifts
// the paging positions.
//
// The journal starts EMPTY, so the shared scan reaches byte zero and folds
// nothing: zero byte progress, from a boundary that is not this caller's. "The
// scan stopped here" is not "there is nothing beyond here", and this fixture is
// the case that tells them apart.
func TestLiveActivityBase_ExtendsToTheCallersOwnBoundary(t *testing.T) {
	j := newLiveJournal(t, 0)
	var f LiveFold

	// The first scan blocks after its boundary (zero, on an empty journal) is
	// fixed, which is the window the first append lands in.
	var scans atomic.Int32
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	scan := func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		scans.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
		return jobstore.ScanEventsFrom(ctx, path, fromOffset, limits)
	}

	first := make(chan *List, 1)
	go func() {
		jobs, err := j.readLive(context.Background(), &f, scan, nil)
		if err != nil {
			first <- nil
			return
		}
		first <- jobs
	}()
	<-entered

	// The session's first shell job commits while that scan is still in flight,
	// so the second caller samples a boundary the running scan's own does not
	// reach — and the running scan will fold nothing at all.
	j.startShell("job_first", time.Unix(1_600_000_001, 0).UTC())

	second := make(chan *List, 1)
	go func() {
		jobs, err := j.readLive(context.Background(), &f, scan, nil)
		if err != nil {
			second <- nil
			return
		}
		second <- jobs
	}()
	// The second caller joins the running scan rather than starting its own.
	testwait.Until(t, "the second caller to join the running scan", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.scanning != nil && f.scanning.waiters == 2
	})

	close(release)
	// The first caller sampled an empty boundary before the append, so its own
	// page need not carry the job.
	if jobs := <-first; jobs == nil {
		t.Fatal("first load failed")
	}
	// The second sampled a boundary that includes the append, so its page must
	// carry the job even though the scan it joined folded nothing.
	jobs := <-second
	if jobs == nil {
		t.Fatal("second load failed")
	}
	if got := jobs.len(); got != 1 {
		t.Fatalf("second load = %d records, want the 1 job its boundary covers", got)
	}
	for rec := range jobs.all() {
		if rec.JobID != "job_first" {
			t.Fatalf("second load carried %q, want job_first", rec.JobID)
		}
	}
	// One shared scan, then the delta the second caller was still missing.
	if got := scans.Load(); got != 2 {
		t.Fatalf("scans = %d, want the shared scan plus the extension to the later boundary", got)
	}
}

// TestLiveActivityBase_CanceledRebuildLeavesTheFoldInvalid pins the reason the
// fold's cache key is a generation rather than a "this shrank" flag. A
// truncation invalidates the fold, but the request that notices it can be
// canceled before its rebuild publishes anything. A flag is consumed by that
// first sight: every later request compares against a store that has already
// recorded the shorter length, sees "no shrink", and serves the fold holding
// rows the file no longer has. A generation cannot be consumed — the store
// keeps reporting the new one until a fold is actually built for it.
func TestLiveActivityBase_CanceledRebuildLeavesTheFoldInvalid(t *testing.T) {
	j := newLiveJournal(t, 3)
	var f LiveFold
	if _, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, nil); err != nil {
		t.Fatalf("first load: %v", err)
	}

	// Truncate to the first record behind the store's back.
	snapshot := j.committed(context.Background())
	raw := mustReadCurrentJournal(t, snapshot.Path)
	firstLine := bytes.IndexByte(raw, '\n') + 1
	if firstLine <= 0 {
		t.Fatal("journal has no first line")
	}
	if err := os.Truncate(snapshot.Path, int64(firstLine)); err != nil {
		t.Fatalf("truncate: %v", err)
	}

	// The rebuild starts and is then abandoned: the caller that noticed the
	// truncation goes away before the new fold is published.
	entered := make(chan struct{}, 1)
	finish := make(chan struct{})
	scan := func(scanCtx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		select {
		case entered <- struct{}{}:
			<-finish
		default:
		}
		return jobstore.ScanEventsFrom(scanCtx, path, fromOffset, limits)
	}

	ctx, cancel := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)
	go func() {
		_, err := j.readLive(ctx, &f, scan, nil)
		abandoned <- err
	}()
	<-entered
	cancel()
	if err := <-abandoned; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned load = %v, want context.Canceled", err)
	}
	close(finish)
	testwait.Until(t, "the abandoned rebuild to exit", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.scanning == nil
	})

	// The truncated journal still holds one record. The next reader must fold
	// it, not serve the three-row fold the canceled rebuild left behind.
	jobs, err := j.readLive(context.Background(), &f, scan, nil)
	if err != nil {
		t.Fatalf("load after the canceled rebuild: %v", err)
	}
	if got := jobs.len(); got != 1 {
		t.Fatalf("load after the canceled rebuild = %d records, want the 1 the file still has", got)
	}
}

// TestLiveActivityBase_MixedFoldIsNeverPublishedForTheOldGeneration pins the
// ordering that makes a scan's result safe to cache.
//
// A rewrite during an incremental scan replaces the prefix the fold already
// holds. The extension composes that cached prefix with the rewritten bytes — a
// list that never existed as one file — and would label it with the generation
// it started from. The caller that ran the scan resamples afterwards and
// retries, so it is safe. The hazard is any request holding that same
// generation: the mixed fold is labelled with it, so the cache answers that
// request with rows for content the store has disowned.
//
// The generation therefore has to be checked BEFORE the result is installed.
// This drives one extension with a validator that reports a newer generation,
// which is exactly the state a rewrite leaves behind, and asserts the
// publication did not happen: the last validated fold is untouched and the scan
// is marked stale so its waiter resamples instead of reading the untouched fold
// as its answer.
func TestLiveActivityBase_MixedFoldIsNeverPublishedForTheOldGeneration(t *testing.T) {
	j := newLiveJournal(t, 3)
	var f LiveFold
	if _, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, nil); err != nil {
		t.Fatalf("first load: %v", err)
	}
	snapshot := j.committed(context.Background())

	// An append that the extension will fold. An ordinary append keeps the
	// generation, so the fold and this boundary still agree on it.
	delta := time.Unix(1_600_000_400, 0).UTC()
	j.startShell("job_before_mixed", delta)
	grown := j.committed(context.Background())
	if grown.Generation != snapshot.Generation {
		t.Fatalf("an ordinary append moved the generation %d -> %d, so the fixture would not be testing a mixed fold", snapshot.Generation, grown.Generation)
	}

	f.mu.Lock()
	before := f.resultLocked()
	f.mu.Unlock()

	// One extension whose validator reports the content changed under it.
	extension := &liveScan{
		done: make(chan struct{}), cancel: func() {}, attempted: grown.Size,
		gen: grown.Generation, scan: jobstore.ScanEventsFrom,
		validate: func(context.Context) (jobstore.CommittedJournalState, error) {
			changed := grown
			changed.Generation = grown.Generation + 1
			return changed, nil
		},
	}
	f.mu.Lock()
	f.scanning = extension
	f.mu.Unlock()
	f.run(context.Background(), extension, grown.Path)

	f.mu.Lock()
	after := f.resultLocked()
	published := f.published
	f.mu.Unlock()
	if !extension.stale {
		t.Fatal("the extension did not record that the content changed under it")
	}
	if after.Jobs != before.Jobs || published != before.published {
		t.Fatal("an extension whose bytes the store disowned was published as cache-visible")
	}
	var ids []string
	for rec := range after.Jobs.Records(j.session, Shell, 0) {
		ids = append(ids, rec.JobID)
	}
	if slices.Contains(ids, "job_before_mixed") {
		t.Fatalf("the disowned extension's row is in the published fold: %v", ids)
	}
}

// TestLiveActivityBase_KeepsTheScanForARemainingWaiter pins the other half of
// the fold's lifetime: one caller leaving must not cancel a scan another caller
// still needs. Only the last waiter leaving stops the read.
func TestLiveActivityBase_KeepsTheScanForARemainingWaiter(t *testing.T) {
	j := newLiveJournal(t, 3)
	var f LiveFold

	// Every scan blocks until the test releases it, so both callers are inside
	// the same read when the first one is canceled.
	var scans atomic.Int32
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	scan := func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		scans.Add(1)
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
		return jobstore.ScanEventsFrom(ctx, path, fromOffset, limits)
	}

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := j.readLive(firstCtx, &f, scan, nil)
		first <- err
	}()
	<-entered

	// A second caller joins the same cold fold rather than starting another.
	survivor := make(chan error, 1)
	go func() {
		_, err := j.readLive(context.Background(), &f, scan, nil)
		survivor <- err
	}()
	// Wait until the survivor has registered as a waiter on that same scan:
	// canceling the first caller before it does would leave the scan with no
	// waiters and legitimately stop it. Parking is the event under test, so
	// read it rather than guessing at a delay.
	testwait.Until(t, "the second caller to join the shared scan", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.scanning != nil && f.scanning.waiters == 2
	})

	cancelFirst()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller = %v, want context.Canceled", err)
	}

	// The survivor's scan is still alive: releasing it lets that caller finish
	// with the full result instead of inheriting the canceled caller's fate.
	close(release)
	if err := <-survivor; err != nil {
		t.Fatalf("surviving caller = %v, want the shared scan's result", err)
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("scans = %d, want the one read both callers shared", got)
	}
}

// TestLiveActivityBase_SharedScanValidationOutlivesTheCanceledFirstCaller pins
// the context a shared scan validates with.
//
// A scan belongs to every request waiting on it, not to the one that started
// it: the first caller can be canceled while a second still holds the fold
// request open, and the scan's own context — detached from that first request —
// stays live until the last waiter leaves. Prepublication validation runs on
// the scan, so it must use the scan's context. Closing over the starting
// caller's context instead makes a canceled request decide a surviving one's
// answer, and only in the case validation does real work: a journal that gained
// a torn tail during the scan enters tail recovery, which stops on a canceled
// context, so the surviving caller is handed the canceled caller's error.
//
// The fixture forces exactly that window. The shared scan blocks mid-read; the
// starting caller is canceled; a partial record is appended behind the store's
// back; then the scan is released to validate. The surviving request must
// succeed with the complete fold, the shared scan must record that the content
// changed under it, and the store's tail repair must have removed the fragment.
func TestLiveActivityBase_SharedScanValidationOutlivesTheCanceledFirstCaller(t *testing.T) {
	j := newLiveJournal(t, 3)
	var f LiveFold
	if _, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, nil); err != nil {
		t.Fatalf("first load: %v", err)
	}
	journal := j.committed(context.Background())

	// One committed append for the shared scan to fold, so the scan has work to
	// do and its boundary sits past the fold the first load published.
	j.startShell("job_shared_delta", time.Unix(1_600_000_900, 0).UTC())
	prefix := j.committed(context.Background())

	var scans atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	scan := func(ctx context.Context, path string, fromOffset int64, limits jobstore.ScanLimits) ([]jobstore.Event, int64, error) {
		if scans.Add(1) == 1 {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, 0, ctx.Err()
			}
		}
		return jobstore.ScanEventsFrom(ctx, path, fromOffset, limits)
	}

	firstCtx, cancelFirst := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := j.readLive(firstCtx, &f, scan, nil)
		first <- err
	}()
	<-entered

	// A second caller joins that same read rather than starting another, and is
	// still waiting when the first one leaves.
	survivor := make(chan error, 1)
	go func() {
		_, err := j.readLive(context.Background(), &f, scan, nil)
		survivor <- err
	}()
	testwait.Until(t, "the second caller to join the shared scan", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.scanning != nil && f.scanning.waiters == 2
	})
	f.mu.Lock()
	shared := f.scanning
	f.mu.Unlock()

	cancelFirst()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller = %v, want context.Canceled", err)
	}

	// A torn trailing record lands on the journal while the shared scan is in
	// flight and past its boundary, so the scan itself never reads it. The
	// prepublication boundary read is the next thing to touch the file, and it
	// has to repair the tail — the part of the read that stops on a canceled
	// context.
	torn := []byte(`{"kind":"job_started","seq":99,`)
	appendRaw(t, journal.Path, torn)
	if got := scans.Load(); got != 1 {
		t.Fatalf("scans = %d before the shared scan was released, want the one blocked read", got)
	}

	close(release)
	if err := <-survivor; err != nil {
		t.Fatalf("surviving caller = %v, want the shared scan's result validated on the scan's own context", err)
	}
	// Validation is the first boundary read after the fragment landed: the
	// survivor cannot pass the scan's completion, so nothing else can have
	// touched the tail before it. A canceled context makes that read fail
	// outright, which is the error this test did not get.
	if shared.err != nil {
		t.Fatalf("shared scan recorded %v, want validation to complete on the scan's own context", shared.err)
	}
	if !shared.stale {
		t.Fatal("the shared scan published a fold without recording the content change validation saw")
	}

	// Read the journal BEFORE any later load can touch it: validation is the
	// first boundary read after the fragment landed, the survivor cannot pass
	// the scan's completion until it returned, and it is back to the committed
	// prefix with the fragment and nothing else cut.
	raw := mustReadCurrentJournal(t, journal.Path)
	if bytes.Contains(raw, torn) {
		t.Fatalf("the journal still holds the torn trailing record %q: validation never reached tail recovery on a live context", torn)
	}
	if len(raw) != int(prefix.Size) {
		t.Fatalf("journal is %d bytes after the repair, want the committed prefix %d: the tail repair must cut the fragment and nothing else", len(raw), prefix.Size)
	}

	// The surviving request answered for the repaired content: every seeded row
	// plus the delta.
	repaired, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, nil)
	if err != nil {
		t.Fatalf("load after the shared scan: %v", err)
	}
	if got, want := repaired.len(), 3+1; got != want {
		t.Fatalf("records after the shared scan = %d, want the complete %d", got, want)
	}
}

// TestLiveActivityBase_DoesNotReadTheIndexWhileAnExtensionOwnsIt pins H1.
//
// An extension mutates the fold's position map in place — that is what makes it
// cost the delta instead of the history — and it does so outside f.mu. A request
// that resolved the memo's indexed lookups against that map while an extension
// was running was therefore reading and writing the same map from two
// goroutines, which in Go terminates the process rather than returning an error.
// An ordinary activity read must not be able to crash the daemon.
//
// The observable property is the rule that removes the race: while an extension
// owns the index, lookups go to the immutable list instead. The list answers the
// same questions, so the rows are identical — what changes is that nothing reads
// the map the extension is writing.
func TestLiveActivityBase_DoesNotReadTheIndexWhileAnExtensionOwnsIt(t *testing.T) {
	started := time.Unix(1_600_000_000, 0).UTC()
	list := newList([]*jobstore.JobRecord{
		{JobID: "job_000001", Type: jobstore.JobShell, StartedAt: started},
		{JobID: "job_000002", Type: jobstore.JobShell, StartedAt: started},
	})
	live := map[string]*jobstore.JobRecord{
		"job_000001": {JobID: "job_000001", Type: jobstore.JobShell, StartedAt: started},
		"job_000002": {JobID: "job_000002", Type: jobstore.JobShell, StartedAt: started},
	}

	var f LiveFold
	index := &jobIndex{
		of:   map[string]int{"job_000001": 0, "job_000002": 1},
		list: list,
	}
	result := LiveFoldResult{Jobs: list, positions: index, published: 1}
	// Warm the memo with no extension running: the indexed path answers it.
	warm := f.liveRows(result, live)
	if len(warm) != 2 {
		t.Fatalf("warm live rows = %d answers, want 2", len(warm))
	}

	// A distinct live set, so the memo cannot answer from the warm call, and an
	// extension that owns the index while this request resolves its lookups.
	held := map[string]*jobstore.JobRecord{
		"job_000001": {JobID: "job_000001", Type: jobstore.JobShell, StartedAt: started},
	}
	f.scanning = &liveScan{done: make(chan struct{})}
	visitedBefore := durableVisits.Load()
	rows := f.liveRows(result, held)
	if visited := durableVisits.Load() - visitedBefore; visited == 0 {
		t.Fatal("a lookup was answered from the position index while an extension owned it; that read races the extension's in-place write to the same map")
	}
	// The answer is still the list's, so the rule costs correctness nothing.
	row, ok := rows["job_000001"]
	if !ok || !row.row {
		t.Fatalf("live rows while an extension owned the index = %+v, want job_000001 placed in the list", rows)
	}
}

// TestLiveActivityBase_RewriteThatChangesACountedRowAdvancesTheEpoch pins
// medium 2.
//
// A continuation's resume index is an ordinal among the SHELL rows a session
// owns, not among all rows. A rewrite can keep every job ID in place and in the
// same order while turning an earlier row from a shell job into an unsupported
// one, or handing it to a different owner. Every index after that row moves, so
// resuming at the old index names a different job and skips one the reader never
// saw.
//
// A fingerprint of the job IDs alone reads that rewrite as no change at all and
// leaves the epoch alone. The epoch has to cover what paging counts.
func TestLiveActivityBase_RewriteThatChangesACountedRowAdvancesTheEpoch(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "jobs.jsonl")
	const session = "session-a"
	original := `{"seq":1,"kind":"job_started","job_id":"job_000001","type":"shell","owner_session_id":"session-a"}` + "\n" +
		`{"seq":2,"kind":"job_started","job_id":"job_000002","type":"shell","owner_session_id":"session-a"}` + "\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	state := func(size int64, gen uint64) jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{
			Path: target, Size: size, Generation: gen,
			MetadataResolvesWrites: true,
		}
	}

	var f LiveFold
	first, err := f.Records(context.Background(), target, state(int64(len(original)), 1), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if got := first.Jobs.Counts(session).Shell; got != 2 {
		t.Fatalf("first read has %d owned shell rows, want the 2 the journal carries", got)
	}

	// The rewrite keeps both job IDs, in order and at the same length, and
	// changes the FIRST row's class. The resume index counts one fewer row
	// before job_000002, so any continuation past it now names the wrong job.
	rewritten := `{"seq":1,"kind":"job_started","job_id":"job_000001","type":"other","owner_session_id":"session-a"}` + "\n" +
		`{"seq":2,"kind":"job_started","job_id":"job_000002","type":"shell","owner_session_id":"session-a"}` + "\n"
	if len(rewritten) != len(original) {
		t.Fatalf("fixture rewrite is %d bytes, want the %d that keeps the length unchanged", len(rewritten), len(original))
	}
	if err := os.WriteFile(target, []byte(rewritten), 0o644); err != nil {
		t.Fatalf("write rewrite: %v", err)
	}

	second, err := f.Records(context.Background(), target, state(int64(len(rewritten)), 2), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read after the rewrite: %v", err)
	}
	if got := second.Jobs.Counts(session).Shell; got != 1 {
		t.Fatalf("after the rewrite there are %d owned shell rows, want the 1 the rewrite leaves", got)
	}
	if second.Epoch == first.Epoch {
		t.Fatalf("epoch = %d after a rewrite that changed a row the resume index counts, want it above the %d the previous page was minted over: resuming would skip an unread job", second.Epoch, first.Epoch)
	}
}

// TestLiveActivityBase_AppendThatChangesACountedRowKeepsThePagingEpoch pins
// Medium 4.
//
// A warm extension accumulates each row's paging contribution, subtracting the
// old value and adding the new one so it stays O(delta). ApplyJob updates the
// record IN PLACE and returns the same pointer, so reading the contribution
// after it reads the new value twice: the difference is zero and the fold's sum
// keeps describing the row the event replaced.
//
// That sum is what a later verification rebuild is compared against. On a
// filesystem whose timestamps cannot vouch for the content, a read at an
// unchanged length refolds to be sure the bytes are the same, and the epoch
// moves only if the rows or their contributions moved. A sum left describing
// the old row makes a rebuild that found NOTHING changed look like a change, so
// the epoch advances and every outstanding continuation is refused — the
// continuation is invalidated by a read that proved nothing moved.
//
// So the assertion is the continuation's: after an append that changes a
// counted row, a verification read at an unchanged boundary must not advance
// the epoch.
func TestLiveActivityBase_AppendThatChangesACountedRowKeepsThePagingEpoch(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "jobs.jsonl")
	const session = "session-a"
	original := `{"seq":1,"kind":"job_started","job_id":"job_000001","type":"shell","owner_session_id":"session-a"}` + "\n" +
		`{"seq":2,"kind":"job_started","job_id":"job_000002","type":"shell","owner_session_id":"session-a"}` + "\n"
	if err := os.WriteFile(target, []byte(original), 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	state := func(size int64, gen uint64, vouched bool) jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{
			Path: target, Size: size, Generation: gen,
			MetadataResolvesWrites: vouched,
		}
	}

	var f LiveFold
	first, err := f.Records(context.Background(), target, state(int64(len(original)), 1, true), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if got := first.Jobs.Counts(session).Shell; got != 2 {
		t.Fatalf("first read has %d owned shell rows, want the 2 the journal carries", got)
	}

	// An append that changes job_000001's class. Nothing is removed and the
	// order is untouched: every row stays where it was, and only the row's own
	// contribution moves.
	delta := `{"seq":3,"kind":"job_started","job_id":"job_000001","type":"other","owner_session_id":"session-a"}` + "\n"
	appendRaw(t, target, []byte(delta))

	extended, err := f.Records(context.Background(), target, state(int64(len(original)+len(delta)), 1, true), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read after the append: %v", err)
	}
	if got := extended.Jobs.Counts(session).Shell; got != 1 {
		t.Fatalf("after the append there are %d owned shell rows, want the 1 the append leaves", got)
	}

	// The verification read: this store cannot vouch for an unchanged length, so
	// it refolds, finds the same rows, and must keep the epoch every outstanding
	// continuation was minted over.
	verified, err := f.Records(context.Background(), target, state(int64(len(original)+len(delta)), 1, false), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("verification read: %v", err)
	}
	if got := verified.Jobs.Counts(session).Shell; got != 1 {
		t.Fatalf("the verification read has %d owned shell rows, want 1", got)
	}
	if verified.Epoch != extended.Epoch {
		t.Fatalf("epoch moved from %d to %d on a read that found nothing changed: every outstanding continuation is refused", extended.Epoch, verified.Epoch)
	}

	// A rewrite of the same length that puts the row back in its first class moves
	// the rows a page counts, though not their order, so the epoch must advance.
	rewritten := original + strings.Replace(delta, `"type":"other"`, `"type":"shell"`, 1)
	if err := os.WriteFile(target, []byte(rewritten), 0o644); err != nil {
		t.Fatalf("rewrite journal: %v", err)
	}
	reclassified, err := f.Records(context.Background(), target, state(int64(len(rewritten)), 1, false), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read after the rewrite: %v", err)
	}
	if got := reclassified.Jobs.Counts(session).Shell; got != 2 {
		t.Fatalf("after the rewrite there are %d owned shell rows, want 2", got)
	}
	if reclassified.Epoch == verified.Epoch {
		t.Fatalf("epoch stayed at %d over a rewrite that moved rows between classes: an outstanding continuation resumes at the wrong job", verified.Epoch)
	}
}

// TestLiveActivityBase_SameLengthRewriteThenAppendOnUnreliableMetadata pins
// medium 6.
//
// A same-length rewrite is invisible to a store whose timestamps cannot resolve
// writes: nothing moved, so nothing says the bytes moved either. The rewrite
// leaves the pre-write sample untouched, and an ordinary append afterwards books
// a LARGER length under the SAME generation. That is enough for a length-based
// rule to call the extension ordinary: the boundary grew, and the fold's
// recorded length differs from the caller's — so the extension resumes from the
// cached prefix.
//
// But that prefix was decoded from the file the rewrite replaced. Extending it
// serves rows the rewrite removed alongside the append that followed. On this
// filesystem nothing available can vouch for the prefix, so the only honest
// answer is to rebuild it.
func TestLiveActivityBase_SameLengthRewriteThenAppendOnUnreliableMetadata(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "jobs.jsonl")
	first := []byte(`{"seq":1,"kind":"job_started","job_id":"job_000001"}` + "\n")
	if err := os.WriteFile(target, first, 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	state := func(size int64) jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{
			Path: target, Size: size, Generation: 0,
			// This filesystem cannot tell one of the store's own writes from no
			// write at all, so a length is not evidence the prefix is intact.
			MetadataResolvesWrites: false,
		}
	}

	var f LiveFold
	if _, err := f.Records(context.Background(), target, state(int64(len(first))), nil, jobstore.ScanEventsFrom); err != nil {
		t.Fatalf("first read: %v", err)
	}

	// Rewrite the prefix to a different job of exactly the same length, then
	// append: the store's generation does not move, only the length does.
	rewritten := []byte(`{"seq":1,"kind":"job_started","job_id":"job_999999"}` + "\n")
	if len(rewritten) != len(first) {
		t.Fatalf("fixture rewritten line is %d bytes, want the %d that keeps the length unchanged", len(rewritten), len(first))
	}
	appended := []byte(`{"seq":2,"kind":"job_started","job_id":"job_000002"}` + "\n")
	body := append(append([]byte(nil), rewritten...), appended...)
	if err := os.WriteFile(target, body, 0o644); err != nil {
		t.Fatalf("write rewritten journal: %v", err)
	}

	result, err := f.Records(context.Background(), target, state(int64(len(body))), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read after a same-length rewrite and an append: %v", err)
	}
	var ids []string
	for rec := range result.Jobs.all() {
		ids = append(ids, rec.JobID)
	}
	if len(ids) != 2 || ids[0] != "job_999999" || ids[1] != "job_000002" {
		t.Fatalf("rows after the rewrite and append = %v, want [job_999999 job_000002]: the page must not keep the row the rewrite removed", ids)
	}
}

// TestLiveActivityBase_VerificationRebuildKeepsThePagingEpoch pins M5.
//
// On a filesystem whose timestamps cannot vouch for the content, a read at an
// unchanged length refolds the bytes to be sure they are the same bytes. That
// rebuild proves nothing moved — and the epoch is what a continuation is fenced
// on. Advancing it there means fetching the next page performs the same
// verification that refuses the previous page's token, so every page after the
// first is rejected for as long as the filesystem stays unreliable.
//
// The epoch moves for the PAGING consequence of a rebuild, so a rebuild that
// reproduces the same rows in the same order must leave it alone.
func TestLiveActivityBase_VerificationRebuildKeepsThePagingEpoch(t *testing.T) {
	const gen = uint64(7)
	dir := t.TempDir()
	target := filepath.Join(dir, "jobs.jsonl")
	body := []byte(`{"seq":1,"kind":"job_started","job_id":"job_000001"}` + "\n" +
		`{"seq":2,"kind":"job_started","job_id":"job_000002"}` + "\n")
	if err := os.WriteFile(target, body, 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	state := func() jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{
			Path: target, Size: int64(len(body)), Generation: gen,
			// This store has proven its own appends cannot move the mtime, so
			// an unchanged length is not evidence the bytes are unchanged.
			MetadataResolvesWrites: false,
		}
	}

	var f LiveFold
	first, err := f.Records(context.Background(), target, state(), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	// The second read at the same boundary cannot reuse the fold it inherited,
	// so it refolds those bytes. The rebuild must reproduce the same order.
	second, err := f.Records(context.Background(), target, state(), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("second read: %v", err)
	}
	if second.Epoch != first.Epoch {
		t.Fatalf("epoch = %d after a verification rebuild over unchanged bytes, want the %d it had: advancing it refuses the continuation minted by the page before it", second.Epoch, first.Epoch)
	}
	if got := second.Jobs.len(); got != 2 {
		t.Fatalf("the verification rebuild produced %d rows, want the 2 on disk", got)
	}
}

// TestLiveActivityBase_SameLengthRewriteAtGenerationZero pins M3.
//
// The store's first published content is generation zero, and the fold's record
// of "the generation I refolded myself" started at zero too. Testing that value
// alone therefore treated a fold this request INHERITED as one it had built —
// and on an unreliable-timestamp store that is exactly the same-length rewrite
// blind spot. The bytes changed, nothing moved to say so, and the inherited rows
// were served as though this call had just read them.
//
// The rewrite below happens at generation zero, which is the case the value
// alone cannot tell apart from "never refolded".
func TestLiveActivityBase_SameLengthRewriteAtGenerationZero(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "jobs.jsonl")
	first := []byte(`{"seq":1,"kind":"job_started","job_id":"job_000001"}` + "\n")
	if err := os.WriteFile(target, first, 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	// Generation zero: the store's initial content.
	unreliable := func(size int64) jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{
			Path: target, Size: size, Generation: 0,
			MetadataResolvesWrites: false,
		}
	}

	var f LiveFold
	if _, err := f.Records(context.Background(), target, unreliable(int64(len(first))), nil, jobstore.ScanEventsFrom); err != nil {
		t.Fatalf("first read: %v", err)
	}
	second := []byte(`{"seq":1,"kind":"job_started","job_id":"job_999999"}` + "\n")
	if len(second) != len(first) {
		t.Fatalf("fixture rewrite changed the length (%d -> %d)", len(first), len(second))
	}
	if err := os.WriteFile(target, second, 0o644); err != nil {
		t.Fatalf("rewrite journal: %v", err)
	}
	got, err := f.Records(context.Background(), target, unreliable(int64(len(second))), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read after the rewrite: %v", err)
	}
	var ids []string
	for _, chunk := range got.Jobs.chunks {
		for _, rec := range chunk.records {
			if rec != nil {
				ids = append(ids, rec.JobID)
			}
		}
	}
	if len(ids) != 1 || ids[0] != "job_999999" {
		t.Fatalf("records after a same-length rewrite at generation zero = %v, want only job_999999: an inherited fold was treated as this request's own rebuild", ids)
	}
}

// TestLiveActivityBase_UnreliableTimestampsRefoldASameLengthJournal pins the one
// case a length and a generation cannot decide.
//
// The store calibrates itself for a filesystem whose appends do not move the
// modification time, and answers its own reads by re-reading (see
// fileCursor.disabled). A reader outside the store has no cursor to disable. It
// compares a byte length and a content generation, and on such a filesystem a
// same-length in-place rewrite moves neither: appends there never moved the
// time, so the rewrite's time is the same frozen value the fold already
// recorded. Reusing the fold would keep serving the rows the rewrite removed for
// as long as the session stays idle.
//
// The counterweight is deliberate and asserted too: an ordinary append still
// extends the fold rather than refolding it. A different length is a change an
// append explains, so it is not this blind spot.
func TestLiveActivityBase_UnreliableTimestampsRefoldASameLengthJournal(t *testing.T) {
	const (
		path = "jobs.jsonl"
		gen  = uint64(7)
	)
	dir := t.TempDir()
	target := filepath.Join(dir, path)
	first := []byte(`{"seq":1,"kind":"job_started","job_id":"job_000001"}` + "\n")
	if err := os.WriteFile(target, first, 0o644); err != nil {
		t.Fatalf("write journal: %v", err)
	}

	var f LiveFold
	unreliable := func(size int64) jobstore.CommittedJournalState {
		return jobstore.CommittedJournalState{
			Path: target, Size: size, Generation: gen,
			// The store has proven its own appends cannot move the mtime here.
			MetadataResolvesWrites: false,
		}
	}
	trusting := func(size int64) jobstore.CommittedJournalState {
		state := unreliable(size)
		state.MetadataResolvesWrites = true
		return state
	}
	ids := func(result LiveFoldResult) []string {
		var out []string
		if result.Jobs == nil {
			return out
		}
		for _, chunk := range result.Jobs.chunks {
			for _, rec := range chunk.records {
				if rec != nil {
					out = append(out, rec.JobID)
				}
			}
		}
		return out
	}

	// A first read at an unreliable-metadata store builds the fold from what is
	// on disk. Nothing is inherited here, so it is allowed to.
	if _, err := f.Records(context.Background(), target, unreliable(int64(len(first))), nil, jobstore.ScanEventsFrom); err != nil {
		t.Fatalf("first read: %v", err)
	}
	// The rewrite: same length, different job.
	second := []byte(`{"seq":1,"kind":"job_started","job_id":"job_999999"}` + "\n")
	if len(second) != len(first) {
		t.Fatalf("fixture rewrite changed the length (%d -> %d)", len(first), len(second))
	}
	if err := os.WriteFile(target, second, 0o644); err != nil {
		t.Fatalf("rewrite journal: %v", err)
	}
	got, err := f.Records(context.Background(), target, unreliable(int64(len(second))), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read after the rewrite: %v", err)
	}
	if ids := ids(got); len(ids) != 1 || ids[0] != "job_999999" {
		t.Fatalf("records after a same-length rewrite at an unreliable-metadata store = %v, want only job_999999: the fold was reused at an unchanged length", ids)
	}

	// The counterweight: the very same reuse, at a length an append explains, is
	// still a cache hit. Build a fold over a longer journal and ask for a
	// shorter boundary, which is the ordinary append shape seen from the other
	// side (a caller that sampled before the append).
	longer := append(slices.Clone(second), []byte(`{"seq":2,"kind":"job_started","job_id":"job_000002"}`+"\n")...)
	if err := os.WriteFile(target, longer, 0o644); err != nil {
		t.Fatalf("extend journal: %v", err)
	}
	if _, err := f.Records(context.Background(), target, unreliable(int64(len(longer))), nil, jobstore.ScanEventsFrom); err != nil {
		t.Fatalf("read after the append: %v", err)
	}
	behind, err := f.Records(context.Background(), target, unreliable(int64(len(second))), nil, jobstore.ScanEventsFrom)
	if err != nil {
		t.Fatalf("read behind the append: %v", err)
	}
	if ids := ids(behind); len(ids) != 2 {
		t.Fatalf("records at a shorter boundary = %v, want the 2 the fold already holds: a differing length is not the blind spot and must stay a cache hit", ids)
	}

	// And on a store whose metadata can resolve a write, the unchanged length is
	// evidence: the same rewrite without touching the size is caught by the
	// generation, so no refold is needed here and the fold is reused as before.
	var trustingFold LiveFold
	var calls []scanCall
	counting := countingScan(&calls)
	trusted, err := trustingFold.Records(context.Background(), target, trusting(int64(len(longer))), nil, counting)
	if err != nil {
		t.Fatalf("trusting first read: %v", err)
	}
	scanned := len(calls)
	reused, err := trustingFold.Records(context.Background(), target, trusting(int64(len(longer))), nil, counting)
	if err != nil {
		t.Fatalf("trusting second read: %v", err)
	}
	if got, want := ids(reused), ids(trusted); len(want) != 2 || !slices.Equal(got, want) || reused.Epoch != trusted.Epoch {
		t.Fatalf("trusting second read = %v at epoch %d, want the first read's %v at %d", got, reused.Epoch, want, trusted.Epoch)
	}
	if got := len(calls) - scanned; got != 0 {
		t.Fatalf("trusting second read scanned %d times, want the fold reused", got)
	}
}

// TestLiveActivityBase_WarmRefreshAfterARebuildCostsTheLiveSet is the cost half of a
// refresh after a rebuild. The fold's stranded-job answers are memoized per
// publication and live set, so a refresh in which nothing publishes and the
// live set is unchanged must resolve its overlay from that memo and visit no
// fold record: a per-refresh membership walk would cost the history.
func TestLiveActivityBase_WarmRefreshAfterARebuildCostsTheLiveSet(t *testing.T) {
	j := newLiveJournal(t, 600)
	var f LiveFold
	seeded := j.committed(context.Background())

	// The running job's record is appended after the seeded rows and truncated
	// away below, so the rebuilt fold keeps the whole history and still cannot
	// place the running job — the case where a membership walk costs the history.
	const runningID = "job_warm_running"
	running := j.startShell(runningID, time.Unix(1_600_000_500, 0).UTC())
	live := map[string]*jobstore.JobRecord{runningID: running}
	if err := os.Truncate(seeded.Path, seeded.Size); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	j.pinBeforeAppend()
	warm, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, live)
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if ids := shellPage(warm, j.session); len(ids) != 601 || !slices.Contains(ids, runningID) {
		t.Fatalf("records after the rebuild = %d of them, want the 600 seeded rows plus the stranded %q", len(ids), runningID)
	}

	// The warm refresh: nothing changed, so nothing publishes, and the stranded
	// set is the one already computed. Reading it must not touch the fold.
	var calls []scanCall
	visitedBefore := durableVisits.Load()
	again, err := j.readLive(context.Background(), &f, countingScan(&calls), live)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if len(calls) != 0 {
		t.Fatalf("warm refresh rescanned the journal: %+v", calls)
	}
	if visited := durableVisits.Load() - visitedBefore; visited != 0 {
		t.Fatalf("an unchanged refresh visited %d fold records, want 0", visited)
	}
	if ids := shellPage(again, j.session); len(ids) != 601 || !slices.Contains(ids, runningID) {
		t.Fatalf("records on the warm refresh = %d of them, want the same 601 as the first read", len(ids))
	}

	// The memo is only correct if a publication can retire it. Re-append the
	// running job's start record: the fold gains a durable row for it, so the
	// next read must place it in the durable order and stop reporting it as
	// stranded.
	j.startShell(runningID, time.Unix(1_600_000_700, 0).UTC())
	regained, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, live)
	if err != nil {
		t.Fatalf("load after the job regained a durable row: %v", err)
	}
	ids := shellPage(regained, j.session)
	if count := occurrenceCount(ids, runningID); count != 1 {
		t.Fatalf("the running job appears %d times after it regained a durable row, want exactly 1", count)
	}
	if got, want := len(ids), 601; got != want {
		t.Fatalf("shell page = %d rows after the job regained a durable row, want %d", got, want)
	}
}

// TestLiveActivityBase_RefreshAfterAnOrdinaryAppendCostsTheLiveSet is the cost half of
// a refresh after an ordinary append. The next live snapshot holds an ID the
// memo has never been asked about, and placing that one new row must still visit
// no fold record: the index answers the new ID, and the memo answers the rest.
func TestLiveActivityBase_RefreshAfterAnOrdinaryAppendCostsTheLiveSet(t *testing.T) {
	j := newLiveJournal(t, 600)
	var f LiveFold
	if _, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, nil); err != nil {
		t.Fatalf("first load: %v", err)
	}
	seeded := j.committed(context.Background())

	// A rebuild, so the fold is in the stranded-aware mode where the memo is
	// consulted at all.
	const strandedID = "job_stranded_before_append"
	stranded := j.startShell(strandedID, time.Unix(1_600_000_500, 0).UTC())
	if err := os.Truncate(seeded.Path, seeded.Size); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	j.pinBeforeAppend()
	rebuilt, err := j.readLive(context.Background(), &f, jobstore.ScanEventsFrom, map[string]*jobstore.JobRecord{strandedID: stranded})
	if err != nil {
		t.Fatalf("load after truncation: %v", err)
	}
	if ids := shellPage(rebuilt, j.session); !slices.Contains(ids, strandedID) {
		t.Fatal("the rebuilt page did not strand the running job")
	}

	// An ordinary append: a new shell job starts and stays running, so the next
	// live snapshot holds an ID the memo has never been asked about.
	const appendedID = "job_running_after_append"
	appended := j.startShell(appendedID, time.Unix(1_600_000_800, 0).UTC())
	live := map[string]*jobstore.JobRecord{strandedID: stranded, appendedID: appended}

	var calls []scanCall
	visitedBefore := durableVisits.Load()
	refreshed, err := j.readLive(context.Background(), &f, countingScan(&calls), live)
	if err != nil {
		t.Fatalf("load after the ordinary append: %v", err)
	}
	if len(calls) != 1 || calls[0].fromOffset != seeded.Size || calls[0].eventsRead != 1 {
		t.Fatalf("ordinary append scans = %+v, want one event from offset %d", calls, seeded.Size)
	}
	if visited := durableVisits.Load() - visitedBefore; visited != 0 {
		t.Fatalf("a refresh after an ordinary append visited %d fold records to place one new row, want 0", visited)
	}
	// Correctness with it: the appended job is durable, so it is placed in the
	// durable order exactly once, and the stranded one is still reported.
	ids := shellPage(refreshed, j.session)
	if count := occurrenceCount(ids, appendedID); count != 1 {
		t.Fatalf("shell page = %d rows with %q counted %d times, want it exactly once", len(ids), appendedID, count)
	}
	if !slices.Contains(ids, strandedID) {
		t.Fatalf("shell page lost the stranded %q after an ordinary append: %v", strandedID, ids)
	}
}
