package transcriptindex

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// refCount is the cache's bookkeeping for path, for tests that need to see
// past what a handle's own state reveals (Close/Release don't expose it).
func (c *Cache) refCount(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[path]
	if !ok {
		return 0
	}
	return e.refs
}

// openPaths returns count sidecar transcript paths under t's temp dir, each
// with its own header-only transcript so Open succeeds.
func openPaths(t testing.TB, count int) []string {
	t.Helper()
	paths := make([]string, count)
	for i := range paths {
		paths[i] = writeFixture(t, fixture{name: "cache", header: everything().header})
	}
	return paths
}

func isClosed(x *Index) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.lock == nil
}

func TestCacheEvictsTheLeastRecentlyReleasedHandle(t *testing.T) {
	paths := openPaths(t, 3)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	c.Release(a)
	b, err := c.Acquire(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	c.Release(b)

	// Both idle handles fit under capacity 2; acquiring a third evicts a,
	// the least recently released.
	cx, err := c.Acquire(paths[2])
	if err != nil {
		t.Fatal(err)
	}
	if !isClosed(a) {
		t.Fatal("the least recently released handle was not evicted")
	}
	if isClosed(b) {
		t.Fatal("the more recently released handle was evicted instead")
	}
	c.Release(cx)
}

func TestCacheNeverClosesAnAcquiredHandle(t *testing.T) {
	paths := openPaths(t, 3)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.Acquire(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	// Neither a nor b is released: acquiring a third must not evict either,
	// even though it puts the cache over capacity.
	cx, err := c.Acquire(paths[2])
	if err != nil {
		t.Fatal(err)
	}
	if isClosed(a) || isClosed(b) {
		t.Fatal("an acquired handle was closed")
	}
	c.Release(a)
	c.Release(b)
	c.Release(cx)
}

func TestCacheAcquireReturnsTheSameHandleWhileInUse(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if a != again {
		t.Fatal("Acquire opened a second handle for a path already held")
	}
	c.Release(a)
	c.Release(again)
}

func TestCacheForgetClosesAnUnusedHandle(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	c.Release(a)
	c.Forget(paths[0])
	if !isClosed(a) {
		t.Fatal("Forget did not close the unused handle")
	}
}

func TestCacheForgetLeavesAnAcquiredHandleOpenUntilReleased(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	c.Forget(paths[0])
	if isClosed(a) {
		t.Fatal("Forget closed a handle still in use")
	}
	c.Release(a)
}

func TestCacheAcquireAfterCloseErrors(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(2)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Acquire(paths[0]); err == nil {
		t.Fatal("Acquire after Close succeeded")
	}
}

// TestCacheCloseWithAHandleOutClosesItOnRelease requires Close to leave a
// still-acquired handle open and usable, closing it only once its last
// Release comes in; a further Acquire, of the same or another path, errors
// once Close has run.
func TestCacheCloseWithAHandleOutClosesItOnRelease(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(2)

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if isClosed(a) {
		t.Fatal("Close closed a handle still acquired")
	}
	if _, err := a.Latest(1); err != nil {
		t.Fatalf("handle still held after Close is unusable: %v", err)
	}
	if _, err := c.Acquire(paths[0]); err == nil {
		t.Fatal("Acquire after Close succeeded")
	}

	c.Release(a)
	if !isClosed(a) {
		t.Fatal("releasing the last handle after Close did not close it")
	}
}

// TestCacheReleaseWithoutAMatchingAcquirePanics requires a double Release (or
// any Release of a handle the cache did not hand out) to panic loudly rather
// than corrupt the idle list.
func TestCacheReleaseWithoutAMatchingAcquirePanics(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	a, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	c.Release(a)

	defer func() {
		if recover() == nil {
			t.Fatal("a second Release of the same handle did not panic")
		}
	}()
	c.Release(a)
}

// TestCacheAcquireDoesNotBlockOtherPathsDuringOpen requires a cold miss's
// Open call to run outside the cache's lock: another path's Acquire and
// Release must complete while the miss is still inside Open.
func TestCacheAcquireDoesNotBlockOtherPathsDuringOpen(t *testing.T) {
	paths := openPaths(t, 2)
	c := NewCache(4)
	defer c.Close() //nolint:errcheck // test cleanup

	parked := make(chan struct{})
	release := make(chan struct{})
	old := cacheOpenHook
	cacheOpenHook = func(path string) {
		if path == paths[0] {
			close(parked)
			<-release
		}
	}
	defer func() { cacheOpenHook = old }()

	aDone := make(chan error, 1)
	go func() {
		x, err := c.Acquire(paths[0])
		if err == nil {
			c.Release(x)
		}
		aDone <- err
	}()
	<-parked // a's Acquire is now parked inside Open, holding no lock

	bResult := make(chan error, 1)
	go func() {
		x, err := c.Acquire(paths[1])
		if err == nil {
			c.Release(x)
		}
		bResult <- err
	}()
	select {
	case err := <-bResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Acquire of another path blocked while a miss was inside Open")
	}

	close(release)
	if err := <-aDone; err != nil {
		t.Fatal(err)
	}
}

// TestCacheConcurrentAcquireOfOnePathOpensOnce requires two concurrent
// Acquires of the same path to share one Open call and both end up with the
// same handle, refcounted twice.
func TestCacheConcurrentAcquireOfOnePathOpensOnce(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(4)
	defer c.Close() //nolint:errcheck // test cleanup

	var opens atomic.Int32
	old := cacheOpenHook
	cacheOpenHook = func(string) { opens.Add(1) }
	defer func() { cacheOpenHook = old }()

	var wg sync.WaitGroup
	handles := make([]*Index, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			handles[i], errs[i] = c.Acquire(paths[0])
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if handles[0] != handles[1] {
		t.Fatal("concurrent Acquires of one path returned different handles")
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("Open called %d times for one path acquired concurrently, want 1", got)
	}
	if got := c.refCount(paths[0]); got != 2 {
		t.Fatalf("refcount = %d after two Acquires, want 2", got)
	}
	c.Release(handles[0])
	if got := c.refCount(paths[0]); got != 1 {
		t.Fatalf("refcount = %d after one Release of two Acquires, want 1", got)
	}
	c.Release(handles[1])
}

// TestCacheConcurrentAcquireSharesOneOpen checks that two concurrent
// Acquires of the same path share one Open call and both end up with the
// same handle, whichever open policy the cache uses.
func TestCacheConcurrentAcquireSharesOneOpen(t *testing.T) {
	for _, tc := range []struct {
		name           string
		newCache       func(t *testing.T, opens *atomic.Int32) (*Cache, string)
		checkRefCounts bool
	}{
		{
			name: "ordinary open",
			newCache: func(t *testing.T, opens *atomic.Int32) (*Cache, string) {
				path := openPaths(t, 1)[0]
				old := cacheOpenHook
				cacheOpenHook = func(string) { opens.Add(1) }
				t.Cleanup(func() { cacheOpenHook = old })
				c := NewCache(4)
				t.Cleanup(func() { _ = c.Close() })
				return c, path
			},
			checkRefCounts: true,
		},
		{
			name: "injected open",
			newCache: func(t *testing.T, opens *atomic.Int32) (*Cache, string) {
				path := writeFixture(t, fixture{name: "cache", header: everything().header, lines: []fixtureLine{entryLine(user("hello"))}})
				c := NewCacheWithOpen(4, func(path, dir string) (*Index, error) {
					opens.Add(1)
					return OpenRefusing(path, dir)
				})
				t.Cleanup(func() { _ = c.Close() })
				return c, path
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opens atomic.Int32
			c, path := tc.newCache(t, &opens)

			var wg sync.WaitGroup
			handles := make([]*Index, 2)
			errs := make([]error, 2)
			for i := range 2 {
				wg.Go(func() {
					handles[i], errs[i] = c.Acquire(path)
				})
			}
			wg.Wait()
			for _, err := range errs {
				if err != nil {
					t.Fatal(err)
				}
			}
			if handles[0] != handles[1] {
				t.Fatal("concurrent Acquires of one path returned different handles")
			}
			if got := opens.Load(); got != 1 {
				t.Fatalf("Open called %d times for one path acquired concurrently, want 1", got)
			}
			if tc.checkRefCounts {
				if got := c.refCount(path); got != 2 {
					t.Fatalf("refcount = %d after two Acquires, want 2", got)
				}
				c.Release(handles[0])
				if got := c.refCount(path); got != 1 {
					t.Fatalf("refcount = %d after one Release of two Acquires, want 1", got)
				}
				c.Release(handles[1])
				return
			}
			c.Release(handles[0])
			c.Release(handles[1])
		})
	}
}

// TestCacheCloseBetweenOpenAndPublishLeavesNoEntryAndErrorsWaiters forces
// Close to run in the window between a miss's Open call returning and open()
// re-taking the lock to publish it, using the cacheOpenedHook seam. The
// contract: a lost race with Close makes Acquire error (the handle Open
// opened is closed, not handed to the caller), the cache holds no entry for
// the path afterward, and a concurrent waiter on the same path also errors.
func TestCacheCloseBetweenOpenAndPublishLeavesNoEntryAndErrorsWaiters(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(4)

	proceed := make(chan struct{})
	oldOpen := cacheOpenHook
	cacheOpenHook = func(path string) {
		if path == paths[0] {
			<-proceed // park inside Open, with the pending entry installed
		}
	}
	defer func() { cacheOpenHook = oldOpen }()

	closed := make(chan struct{})
	oldOpened := cacheOpenedHook
	cacheOpenedHook = func(path string) {
		if path != paths[0] {
			return
		}
		// Open just returned; Close runs here, before open() re-takes the
		// lock to publish. A successful Close proves the race is possible
		// only if open() has not published yet, which this ordering
		// guarantees.
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		close(closed)
	}
	defer func() { cacheOpenedHook = oldOpened }()

	aDone := make(chan error, 1)
	go func() {
		x, err := c.Acquire(paths[0])
		if err == nil {
			c.Release(x)
		}
		aDone <- err
	}()
	// b waits on a's pending entry: it must see the same outcome as a, via
	// the wait-and-recheck path, not by opening a second time.
	bDone := make(chan error, 1)
	go func() {
		x, err := c.Acquire(paths[0])
		if err == nil {
			c.Release(x)
		}
		bDone <- err
	}()

	close(proceed) // let a's Open return; cacheOpenedHook races Close in
	<-closed

	if err := <-aDone; err == nil {
		t.Fatal("Acquire that lost the race with a concurrent Close did not error")
	}
	if err := <-bDone; err == nil {
		t.Fatal("a waiter on the same path did not see the close")
	}
	if got := c.refCount(paths[0]); got != 0 {
		t.Fatalf("refcount = %d after Close raced the publish, want 0 (no entry left behind)", got)
	}
}

// TestCachePublishDecisionIsMadeOnceUnderTheLock targets the exact window a
// past bug lived in: open() had already decided, under the lock, to publish
// a successful open (the entry is in the map with refs 1, e.x set), then
// unlocked and read c.closed a second time, unsynchronized, to decide
// whether to hand the caller the handle or close it. A Close landing in that
// window made the second read see true while the first (locked) read had
// seen false, so open() closed and discarded a handle it had already
// published into the map: a poisoned entry, permanently refs==1 over a
// closed Index, and a data race on c.closed itself. cachePublishedHook fires
// exactly there. The fix collapses the decision to one locked read, kept in
// a local (published), so nothing read afterward can change the answer: the
// contract is that a handle already published is handed to its caller
// intact, and behaves like any other acquired handle in a since-closed
// cache — usable until Released, closed then.
func TestCachePublishDecisionIsMadeOnceUnderTheLock(t *testing.T) {
	paths := openPaths(t, 1)
	c := NewCache(4)

	old := cachePublishedHook
	cachePublishedHook = func(path string) {
		if path == paths[0] {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}
	}
	defer func() { cachePublishedHook = old }()

	x, err := c.Acquire(paths[0])
	if err != nil {
		t.Fatalf("Acquire lost a race with Close that landed after it had already published under the lock: %v", err)
	}
	if isClosed(x) {
		t.Fatal("the published handle was closed despite already being handed to its caller")
	}
	if got := c.refCount(paths[0]); got != 1 {
		t.Fatalf("refcount = %d for the published handle, want 1", got)
	}
	if _, err := c.Acquire(paths[0]); err == nil {
		t.Fatal("Acquire after Close succeeded")
	}

	c.Release(x)
	if !isClosed(x) {
		t.Fatal("releasing the last reference to a handle published just before Close did not close it")
	}
}

func TestCacheConcurrentAcquireRelease(t *testing.T) {
	paths := openPaths(t, 6)
	c := NewCache(3)
	defer c.Close() //nolint:errcheck // test cleanup

	var wg sync.WaitGroup
	for i := range 20 {
		path := paths[i%len(paths)]
		wg.Go(func() {
			x, err := c.Acquire(path)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := x.Latest(1); err != nil {
				t.Error(err)
			}
			c.Release(x)
		})
	}
	wg.Wait()
}

// Releasing a handle back to the cache drops the record buffers its open
// loaded: the buffering exists for active builds and extensions — appends and
// in-place rewrites become memcpys — and a parked handle holding whole record
// files in memory changes the cache's bound from handles and headers to
// complete sidecars, up to three recordBufferLimit files per handle times the
// cache's capacity when large histories are browsed (#4343 round-33
// medium 2). The parked handle still reads and extends through the files.
func TestAReleasedCacheHandleDropsItsRecordBuffers(t *testing.T) {
	fx := fixture{name: "cache-buffers", header: everything().header, lines: []fixtureLine{
		entryLine(user("hi")),
		entryLine(assistant(call("c1", "read_file", `{}`))),
		entryLine(results(result("c1", "read_file", "body"))),
	}}
	path := writeFixture(t, fx)
	c := NewCache(2)
	defer c.Close() //nolint:errcheck // test cleanup

	x, err := c.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if x.items.buf == nil || x.turns.buf == nil || x.strings.buf == nil {
		t.Fatal("setup: the open loaded no record buffers to drop")
	}
	c.Release(x)
	if x.items.buf != nil || x.turns.buf != nil || x.strings.buf != nil {
		t.Fatal("the released handle kept its record buffers parked in the cache")
	}

	// The parked handle still works through the files: a fresh acquire reads
	// the same transcript, and a grown transcript still extends it — the
	// extension writes through the dropped buffers.
	y, err := c.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if y != x {
		t.Fatal("setup: the cache reopened a handle it still parks")
	}
	appendBytes(t, path, encodeEntry(t, 4, user("more")))
	if err := y.CatchUp(); err != nil {
		t.Fatalf("the re-acquired handle could not extend through the files: %v", err)
	}
	assertAllWindows(t, y, path)
	c.Release(y)
}
