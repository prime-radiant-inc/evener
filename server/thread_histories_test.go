package server

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appoverlay"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func noopHistoryPublish(appwire.HistoryUpdatedParams) error { return nil }
func noopHistoryResync(uint64)                              {}

// writeDelegateTranscript records texts as user-input turns into a fresh
// transcript file for threadID, without wiring any append hook: the
// resulting threadHistory sees nothing recorded in this process and falls
// back to the file, as a delegate whose entries were recorded before the
// registry learned about it would.
func writeDelegateTranscript(t *testing.T, threadID string, texts ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), threadID+".transcript.jsonl")
	writer, err := transcript.NewWriterNoSync(path, transcript.Header{SessionID: threadID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	for _, text := range texts {
		if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User(text)), transcript.RecordOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func newTestThreadHistories(t *testing.T) *threadHistories {
	t.Helper()
	// A history writes beside its transcript until it is closed, so the test's
	// folder has to go after it: cleanups run last in, first out.
	t.TempDir()
	r := newThreadHistories(transcriptindex.DefaultCacheCapacity, appoverlay.DefaultBudgetBytes)
	t.Cleanup(r.close)
	return r
}

// Two delegates' histories are projected over the same *transcriptindex.Cache
// the registry holds, not one each; ensure is idempotent per threadID.
func TestThreadHistoriesShareOneCache(t *testing.T) {
	r := newTestThreadHistories(t)
	pathA := writeDelegateTranscript(t, "delegate_a", "hello a")
	pathB := writeDelegateTranscript(t, "delegate_b", "hello b")

	ha := r.ensure("delegate_a", "local:delegate_a", pathA, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	hb := r.ensure("delegate_b", "local:delegate_b", pathB, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)

	if ha.cache != r.cache || hb.cache != r.cache {
		t.Fatalf("delegate histories do not share the registry's cache")
	}
	if again := r.ensure("delegate_a", "local:delegate_a", pathA, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil); again != ha {
		t.Fatalf("ensure created a second history for an already-registered thread")
	}
	if r.get("delegate_a") != ha || r.get("delegate_b") != hb {
		t.Fatalf("get does not return the registered histories")
	}
}

// A delegate whose entries were all written before the registry attached to
// it (nothing recorded in this process) still projects its whole file on
// read, falling back to the file's size instead of a hook-reported length.
func TestThreadHistoriesReadOfUnhookedDelegateProjectsWholeFile(t *testing.T) {
	r := newTestThreadHistories(t)
	path := writeDelegateTranscript(t, "delegate_x", "first", "second")

	h := r.ensure("delegate_x", "local:delegate_x", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	turns, _, _, _, _, err := h.latest(h.capture(), "local:delegate_x", 10, "")
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("latest returned %d turns, want both entries the file holds", len(turns))
	}
}

// drop closes the dropped thread's overlay, returning its notices' budget
// bytes and clearing its state, and removes it from the registry. Its
// projection goroutine is stopped and waited for by the time drop returns
// (threadHistory.close's guarantee).
func TestThreadHistoriesDropClosesOverlayAndDeregisters(t *testing.T) {
	r := newTestThreadHistories(t)
	path := writeDelegateTranscript(t, "delegate_y", "only")

	h := r.ensure("delegate_y", "local:delegate_y", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	h.overlay.Event(events.New(events.WarningData{Message: "careful"}))
	if len(h.overlay.Snapshot()) == 0 {
		t.Fatal("overlay has no notice to drop")
	}

	r.drop("delegate_y")

	if got := h.overlay.Snapshot(); len(got) != 0 {
		t.Fatalf("overlay not closed by drop: snapshot = %+v", got)
	}
	if r.get("delegate_y") != nil {
		t.Fatal("dropped history is still registered")
	}
}

// Reading 70 delegates in turn, each over its own transcript file, never
// leaves more than the cache's capacity of open index handles: the shared
// cache evicts the least recently released as later delegates are read.
func TestThreadHistoriesSeventyDelegatesLeaveAtMost64OpenHandles(t *testing.T) {
	r := newTestThreadHistories(t)

	for i := range 70 {
		threadID := fmt.Sprintf("delegate_%02d", i)
		ref := "local:" + threadID
		path := writeDelegateTranscript(t, threadID, "only")
		h := r.ensure(threadID, ref, path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
		if _, _, _, _, _, err := h.latest(h.capture(), ref, 10, ""); err != nil {
			t.Fatalf("delegate %d: latest: %v", i, err)
		}
	}

	if open := r.cache.OpenHandles(); open > transcriptindex.DefaultCacheCapacity {
		t.Fatalf("cache holds %d open handles, want at most %d", open, transcriptindex.DefaultCacheCapacity)
	}
}

// detachExcept removes every history but keep's from the registry without
// closing any, so a caller inside a projection commit can defer the closes
// (which wait on projection goroutines) until the commit is released.
func TestThreadHistoriesDetachExceptLeavesTheKeptHistoryAndClosesNothing(t *testing.T) {
	r := newTestThreadHistories(t)
	root := r.ensure("root", "local:root", writeDelegateTranscript(t, "root", "r"), 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	child := r.ensure("child", "local:child", writeDelegateTranscript(t, "child", "c"), 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)

	detached := r.detachExcept("root")
	// Closed on a failure too: the registry's close waits for it.
	t.Cleanup(func() { closeHistories(detached) })
	if len(detached) != 1 || detached[0] != child {
		t.Fatalf("detached %v, want only the child's history", detached)
	}
	if r.get("child") != nil || r.get("root") != root {
		t.Fatal("the registry still holds the child, or lost the root")
	}
	if child.stopping() {
		t.Fatal("detach closed the child's history")
	}
	closeHistories(detached)
	if !child.stopping() {
		t.Fatal("closeHistories left the child's history running")
	}
}

// A history ensured at an epoch starts there: a thread whose served identity
// was replaced under the same ref keeps its epochs increasing.
func TestThreadHistoriesEnsureStartsAtTheGivenEpoch(t *testing.T) {
	r := newTestThreadHistories(t)
	h := r.ensure("root", "local:root", writeDelegateTranscript(t, "root", "r"), 0, 5, "1", noopHistoryPublish, noopHistoryResync, nil)
	if got := h.Epoch(); got != 5 {
		t.Fatalf("epoch = %d, want 5", got)
	}
}

// A descendant's history is ensured only for the tree the registry serves:
// once detachExcept has handed the registry to a new root, a hook of the old
// tree that already read the old root's identity creates nothing.
func TestThreadHistoriesEnsureDescendantOnlyForTheServedTree(t *testing.T) {
	r := newTestThreadHistories(t)
	r.detachExcept("old-root")
	path := writeDelegateTranscript(t, "child", "c")
	if h := r.ensureOwned("old-root", "child", "local:child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil); h == nil {
		t.Fatal("the served tree's descendant got no history")
	}
	closeHistories(r.detachExcept("new-root"))
	if h := r.ensureOwned("old-root", "late-child", "local:late-child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil); h != nil {
		t.Fatal("a replaced tree's descendant got a history")
	}
	if r.get("late-child") != nil {
		t.Fatal("the registry holds a replaced tree's descendant")
	}
}

// A thread's epochs never go backwards: a history recreated for a thread id
// (a released delegate read again) starts at the epoch its predecessor ended
// with.
func TestThreadHistoriesRecreatedHistoryKeepsItsEpoch(t *testing.T) {
	r := newTestThreadHistories(t)
	path := writeDelegateTranscript(t, "child", "c")
	h := r.ensure("child", "local:child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	h.mu.Lock()
	h.epoch = 3
	h.mu.Unlock()
	r.drop("child")
	again := r.ensure("child", "local:child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	if again == h || again.Epoch() < 3 {
		t.Fatalf("recreated history at epoch %d, want at least its predecessor's 3", again.Epoch())
	}
	// A detach (identity replacement, delegate release) keeps it too.
	again.mu.Lock()
	again.epoch = 5
	again.mu.Unlock()
	closeHistories([]*threadHistory{r.detach("child")})
	if third := r.ensureOwned("", "child", "local:child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil); third == nil || third.Epoch() < 5 {
		t.Fatalf("history recreated after a detach = %v", third)
	}
}

// A delegate released while its recovery is failing retires at its epoch:
// the failing recovery neither bumps it nor pushes a resync afterwards, so
// the history recreated for the thread starts at or above every epoch any
// client was sent.
func TestThreadHistoriesReleaseDuringAFailingRecoveryKeepsEpochsMonotonic(t *testing.T) {
	r := newTestThreadHistories(t)
	path := filepath.Join(t.TempDir(), "child.transcript.jsonl")
	writer, err := transcript.NewWriterNoSync(path, transcript.Header{SessionID: "child"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	var sentMu sync.Mutex
	var sent uint64
	resync := func(epoch uint64) {
		sentMu.Lock()
		sent = max(sent, epoch)
		sentMu.Unlock()
	}
	h := r.ensure("child", "local:child", path, 0, 0, "1", noopHistoryPublish, resync, nil)
	writer.OnRecorded(h.recorded)
	parked, release := make(chan struct{}), make(chan struct{})
	rebuilds := 0
	// Parked in the last attempt: nothing after it checks for close.
	breakProjection(t, func() {
		rebuilds++
		if rebuilds == threadHistoryMaxRebuilds {
			close(parked)
			<-release
		}
	})
	if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User("fails to project")), transcript.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitClosed(t, parked, "the last failing rebuild to park")
	released := r.detach("child")
	close(release)
	closeHistories([]*threadHistory{released})

	again := r.ensure("child", "local:child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	sentMu.Lock()
	defer sentMu.Unlock()
	if again.Epoch() < sent {
		t.Fatalf("recreated history at epoch %d, below the %d a client was sent", again.Epoch(), sent)
	}
}

// The same for a read that recovers a failed delegate: released while the
// read's rebuild runs, the history's epoch stays where it retired, and the
// recreated history starts at or above every epoch any client was sent.
func TestThreadHistoriesReleaseDuringAReadRecoveryKeepsEpochsMonotonic(t *testing.T) {
	r := newTestThreadHistories(t)
	path := filepath.Join(t.TempDir(), "child.transcript.jsonl")
	writer, err := transcript.NewWriterNoSync(path, transcript.Header{SessionID: "child"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	var sentMu sync.Mutex
	var sent uint64
	resyncs := make(chan uint64, 16)
	resync := func(epoch uint64) {
		sentMu.Lock()
		sent = max(sent, epoch)
		sentMu.Unlock()
		resyncs <- epoch
	}
	h := r.ensure("child", "local:child", path, 0, 0, "1", noopHistoryPublish, resync, nil)
	writer.OnRecorded(h.recorded)
	parked, release := make(chan struct{}), make(chan struct{})
	rebuilds := 0
	var repair func()
	repair = breakProjection(t, func() {
		rebuilds++
		if rebuilds == threadHistoryMaxRebuilds+1 { // the read's rebuild
			repair()
			close(parked)
			<-release
		}
	})
	if _, err := writer.Record(schema.NewTurn(schema.TurnUserInput, llm.User("fails to project")), transcript.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	<-resyncs
	<-resyncs // failed
	read := make(chan error, 1)
	go func() {
		_, _, _, _, _, err := h.latest(h.capture(), "local:child", 10, "")
		read <- err
	}()
	awaitClosed(t, parked, "the read's rebuild to park")
	released := r.detach("child")
	// Closed on a failure too: the registry's close waits for it.
	t.Cleanup(func() { closeHistories([]*threadHistory{released}) })
	close(release)
	if err := <-read; err != nil {
		t.Fatalf("read of the recovering delegate = %v", err)
	}
	closeHistories([]*threadHistory{released})

	again := r.ensure("child", "local:child", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	sentMu.Lock()
	defer sentMu.Unlock()
	if again.Epoch() < sent {
		t.Fatalf("recreated history at epoch %d, below the %d a client was sent", again.Epoch(), sent)
	}
}

// The registry's close waits for a history a replace or release detached and
// is still closing, before it closes the shared cache: that history's read in
// flight (or projection) can still write its index, and must land before the
// daemon's Server.Close returns (#4064).
func TestThreadHistoriesCloseWaitsForADetachedHistoryStillClosing(t *testing.T) {
	c := closeRegistryWithADetachedReadParked(t)
	select {
	case <-c.registryClosed:
		t.Fatal("the registry closed while a detached history's read still held the index")
	case <-time.After(100 * time.Millisecond):
	}
	c.finish(t)
}

// Once the registry is closing, a replace that lands meanwhile (a
// thread/clear handler outliving the server's HTTP close) registers nothing:
// a history it created would never be closed, and close would wait on it
// forever.
func TestThreadHistoriesRegisterNothingOnceClosing(t *testing.T) {
	c := closeRegistryWithADetachedReadParked(t)
	r := c.r
	// close marks the registry closing almost at once; wait for that flip.
	testwait.Until(t, "the registry to begin closing", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.closing
	})
	// ReplaceAppIdentity's registry steps.
	if detached := r.detachExcept("new-root"); len(detached) != 0 {
		t.Fatalf("a replace during close detached %d histories, want none left", len(detached))
	}
	if created := r.ensure("new-root", "local:new-root", writeDelegateTranscript(t, "new-root", "x"), 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil); created != nil {
		t.Fatal("ensure registered a history while the registry was closing")
	}
	if created := r.ensureOwned("new-root", "child", "local:child", writeDelegateTranscript(t, "child", "c"), 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil); created != nil {
		t.Fatal("ensureDescendant registered a history while the registry was closing")
	}
	c.finish(t)
}

// registryClosingOverAParkedRead is a registry whose close is in flight
// while a history it detached is still closing behind a parked read.
type registryClosingOverAParkedRead struct {
	r              *threadHistories
	releaseRead    func()
	readDone       chan error
	registryClosed chan struct{}
}

// closeRegistryWithADetachedReadParked parks a read on a registered history,
// detaches the history and closes it on its own goroutine (as a replace or
// release does; that close waits for the read), then starts the registry's
// close.
func closeRegistryWithADetachedReadParked(t *testing.T) *registryClosingOverAParkedRead {
	t.Helper()
	r := newThreadHistories(transcriptindex.DefaultCacheCapacity, appoverlay.DefaultBudgetBytes)
	path := writeDelegateTranscript(t, "delegate_d", "hello")
	h := r.ensure("delegate_d", "local:delegate_d", path, 0, 0, "1", noopHistoryPublish, noopHistoryResync, nil)
	inRead, release := make(chan struct{}), make(chan struct{})
	c := &registryClosingOverAParkedRead{
		r:              r,
		releaseRead:    sync.OnceFunc(func() { close(release) }),
		readDone:       make(chan error, 1),
		registryClosed: make(chan struct{}),
	}
	t.Cleanup(c.releaseRead)
	go func() {
		c.readDone <- h.read(func(*transcriptindex.Snapshot) error {
			close(inRead)
			<-release
			return nil
		})
	}()
	awaitClosed(t, inRead, "the read to hold the index")
	// Detached before the registry's close starts, as a replace or release
	// that finished detaching would have; closed on its own goroutine.
	detached := r.detach("delegate_d")
	if detached == nil {
		t.Fatal("the history was not registered to detach")
	}
	go closeHistories([]*threadHistory{detached})
	go func() {
		r.close()
		close(c.registryClosed)
	}()
	return c
}

// finish releases the parked read and waits for the registry's close.
func (c *registryClosingOverAParkedRead) finish(t *testing.T) {
	t.Helper()
	c.releaseRead()
	awaitClosed(t, c.registryClosed, "the registry's close")
	if err := <-c.readDone; err != nil {
		t.Fatalf("the read in flight: %v", err)
	}
}
