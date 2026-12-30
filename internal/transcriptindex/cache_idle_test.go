package transcriptindex

import (
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
)

// TestCacheIdleHandleDropsAndReopensItsSidecars pins the memory bound the cache
// names: a released handle keeps no sidecar open, and the handle that
// re-acquires it reads from the table again rather than scanning the turn
// table for the rest of its life.
func TestCacheIdleHandleDropsAndReopensItsSidecars(t *testing.T) {
	lines := make([]fixtureLine, 0, 40)
	for i := range 20 {
		id := fmt.Sprintf("turn_%d", i)
		lines = append(lines,
			entryLine(opens(id, schema.TurnSpanExecution, user(fmt.Sprintf("question %d", i)))),
			entryLine(completion(id, schema.TurnCompleted, i, 1)),
		)
	}
	path := writeFixture(t, fixture{header: transcript.Header{SessionID: "cache_sidecars"}, lines: lines})
	c := NewCache(2)
	t.Cleanup(func() { _ = c.Close() })

	x, err := c.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	if x.turnSlots == nil {
		t.Fatal("a fresh build holds no slot table")
	}
	c.Release(x)

	// Idle: the file is closed, and nothing borrows it.
	if x.turnSlots != nil {
		t.Fatal("a released handle kept its slot table open")
	}
	if x.cutView != nil {
		t.Fatal("a released handle kept a cut view that borrows the sidecar")
	}

	// Re-acquired: the next read reopens it, so the read is served from the
	// table rather than from a walk of every turn summary.
	again, err := c.Acquire(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Release(again) })
	if _, err := again.ResolveTurnWindow(appwire.ThreadTurnWindow{Turn: "turn_10"}); err != nil {
		t.Fatalf("ResolveTurnWindow: %v", err)
	}
	if again.turnSlots == nil {
		t.Fatal("a read after re-acquire did not reopen the slot table")
	}
	if again.turnSlotsNamed != again.turns.n {
		t.Fatalf("reopened table names %d turns, table holds %d", again.turnSlotsNamed, again.turns.n)
	}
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
