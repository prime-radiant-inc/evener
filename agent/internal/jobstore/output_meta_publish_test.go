package jobstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
)

// Design (a): Append writes log bytes but publishes the sidecar only at the
// barrier tick, Flush, compaction, or Close. A running job's readers inside the
// process use the live store; readers outside it resolve the published prefix;
// a crash mid-window loses only the tail no barrier published.
func TestOutputRunningJobReadsBetweenPublishes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off
	published := []byte("published\n")
	if _, err := store.Append(published); err != nil {
		t.Fatalf("append published: %v", err)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	window := []byte("in the window\n")
	if _, err := store.Append(window); err != nil {
		t.Fatalf("append in the window: %v", err)
	}

	// The append did not publish: the sidecar still describes the Flush while
	// the log already holds the window.
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(published)) {
		t.Fatalf("sidecar describes %d bytes after an in-window append, want the published %d", meta.TotalBytes, len(published))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat log: %v", err)
	}
	if info.Size() != int64(len(published)+len(window)) {
		t.Fatalf("log holds %d bytes, want the appended %d", info.Size(), len(published)+len(window))
	}

	// Inside the process the live store serves the whole log.
	live, err := store.ReadPage(nil, 1<<20)
	if err != nil {
		t.Fatalf("live page: %v", err)
	}
	if want := append(append([]byte{}, published...), window...); !bytes.Equal(live.Content, want) || live.TotalBytes != int64(len(want)) {
		t.Fatalf("live page = %q/%d, want the whole log %q", live.Content, live.TotalBytes, want)
	}

	// Outside the process the sidecar is the only witness, so a running job's
	// readers see its published prefix without error and without adopting the
	// unpublished suffix.
	snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("path page between publishes: %v", err)
	}
	if !bytes.Equal(snapshot.Content, published) || snapshot.TotalBytes != int64(len(published)) {
		t.Fatalf("path page = %q/%d, want the published prefix %q", snapshot.Content, snapshot.TotalBytes, published)
	}
	total, _, err := OutputFileStats(path)
	if err != nil || total != int64(len(published)) {
		t.Fatalf("OutputFileStats between publishes = %d, %v; want the published %d", total, err, len(published))
	}

	// The crash: the store never reaches its finish barrier. Writable recovery
	// keeps the published bytes and drops the unvouched suffix, so the logs do
	// not build on a tail nothing can vouch for.
	reopened, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("reopen after a mid-window crash: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened: %v", err)
		}
	})
	tail, gotTotal, truncated, err := reopened.Tail(1 << 20)
	if err != nil {
		t.Fatalf("tail after a mid-window crash: %v", err)
	}
	if !bytes.Equal(tail, published) || gotTotal != int64(len(published)) || truncated {
		t.Fatalf("tail after a mid-window crash = %q/%d/%v, want the published %q", tail, gotTotal, truncated, published)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat reopened log: %v", err)
	}
	if info.Size() != int64(len(published)) {
		t.Fatalf("recovered log holds %d bytes, want the published %d", info.Size(), len(published))
	}
}

// The sidecar can name more bytes than the log holds: the pre-batching writer
// published metadata before the log's barrier, and a power loss then dropped
// the log's unsynced tail. Every reader must report the anchored prefix
// instead of refusing the job.
func TestOutputReadersSurviveASidecarAheadOfItsLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	survived := []byte("line one\n")
	imagined := append(append([]byte{}, survived...), []byte("line two did not reach the disk\n")...)
	if err := os.WriteFile(path, survived, 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:      int64(len(imagined)),
		RetainedSHA256:  outputBytesSHA256(imagined),
		DurableFileSize: new(int64(len(survived))),
		DurableSHA256:   outputBytesSHA256(survived),
	}); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats with a sidecar ahead of its log: %v", err)
	}
	if total != int64(len(survived)) || visibleStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want the surviving %d/0", total, visibleStart, len(survived))
	}
	snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot with a sidecar ahead of its log: %v", err)
	}
	if !bytes.Equal(snapshot.Content, survived) || snapshot.TotalBytes != int64(len(survived)) {
		t.Fatalf("page = %q/%d, want the surviving %q", snapshot.Content, snapshot.TotalBytes, survived)
	}
	reopened, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("reopen with a sidecar ahead of its log: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened: %v", err)
		}
	})
	tail, gotTotal, truncated, err := reopened.Tail(1 << 20)
	if err != nil {
		t.Fatalf("tail with a sidecar ahead of its log: %v", err)
	}
	if !bytes.Equal(tail, survived) || gotTotal != int64(len(survived)) || truncated {
		t.Fatalf("tail = %q/%d/%v, want the surviving %q", tail, gotTotal, truncated, survived)
	}
}

// The tick bounds staleness: an append inside the interval does not publish,
// and the first append after it publishes the whole log without a Flush.
func TestOutputAppendPublishesOnceTheIntervalElapses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "job.log")
		store, err := OpenOutput(path, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
		store.metaSyncInterval = time.Second
		body := []byte("quiet\n")
		if _, err := store.Append(body); err != nil {
			t.Fatalf("append: %v", err)
		}
		assertPublishedTotal(t, path, 0)

		// The job appends nothing more: the timer alone publishes its window
		// once the interval elapses, so readers outside the process are never
		// more than one interval behind a job that has fallen quiet.
		time.Sleep(2 * time.Second)
		assertPublishedTotal(t, path, int64(len(body)))

		// Nothing is pending after that publish, so the store schedules no
		// further tick and pays no second rewrite or fsync while it stays idle.
		time.Sleep(2 * time.Second)
		store.mu.Lock()
		armed := store.metaTimer != nil
		store.mu.Unlock()
		if armed {
			t.Fatal("a store with nothing pending left a publish timer armed")
		}
		assertPublishedTotal(t, path, int64(len(body)))
	})
}

// A Flush between an append and the timer's fire moves the barrier deadline.
// The timer must wait out the remainder of the new interval instead of paying
// a second barrier shortly after the Flush merely because it was armed first.
func TestOutputTimerKeepsTheBarrierDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "job.log")
		store, err := OpenOutput(path, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
		store.metaSyncInterval = time.Second

		time.Sleep(250 * time.Millisecond)
		if _, err := store.Append([]byte("one")); err != nil {
			t.Fatalf("append one: %v", err)
		}
		time.Sleep(650 * time.Millisecond)
		if err := store.Flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		if _, err := store.Append([]byte("two")); err != nil {
			t.Fatalf("append two: %v", err)
		}

		// The append's timer was armed before the Flush; firing on that old
		// deadline would publish "two" only 350ms after the Flush.
		time.Sleep(350 * time.Millisecond)
		assertPublishedTotal(t, path, int64(len("one")))

		// The next barrier is a full interval after the Flush.
		time.Sleep(800 * time.Millisecond)
		assertPublishedTotal(t, path, int64(len("onetwo")))
	})
}

// A store discarded after a failed Close must not keep publishing in the
// background: an abandoned timer would recreate a sidecar for a log its caller
// already removed.
func TestOutputFailedCloseStopsBackgroundPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "job.log")
		fs := &closeFlushFailFS{Fs: afero.NewOsFs(), metaPath: outputMetaPath(path)}
		store, err := openOutputFs(fs, path, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		store.metaSyncInterval = time.Second
		if _, err := store.Append([]byte("one")); err != nil {
			t.Fatalf("append: %v", err)
		}

		fs.fail = true
		if err := store.Close(); err == nil {
			t.Fatal("close reported success although its metadata barrier failed")
		}
		// The job manager discards an output it could not close, and the
		// filesystem fault clears once space is available again.
		fs.fail = false
		if err := removeOutputArtifactsFs(fs, path); err != nil {
			t.Fatalf("remove artifacts: %v", err)
		}

		time.Sleep(2 * time.Second)
		if _, err := fs.Stat(outputMetaPath(path)); !os.IsNotExist(err) {
			t.Fatalf("an abandoned store recreated its sidecar after removal: stat err = %v", err)
		}
	})
}

// A compaction replaces the log, so it publishes the retained window at once:
// no append's tick has to elapse before readers can resolve the new retained
// start.
func TestOutputCompactionPublishesTheRetainedWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := CreateOutputNoSync(path, 8)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	store.metaSyncInterval = time.Hour // only the compaction may publish
	body := []byte("line-01\nline-02\nline-03\n")
	if _, err := store.Append(body); err != nil {
		t.Fatalf("append: %v", err)
	}
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(body)) || meta.RetainedStart != int64(len(body)-8) {
		t.Fatalf("sidecar after compaction = total %d, retained start %d; want %d/%d",
			meta.TotalBytes, meta.RetainedStart, len(body), len(body)-8)
	}
	snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("path page after compaction: %v", err)
	}
	if snapshot.Start != int64(len(body)-8) || !bytes.Equal(snapshot.Content, body[len(body)-8:]) {
		t.Fatalf("path page after compaction = %q from %d, want %q from %d",
			snapshot.Content, snapshot.Start, body[len(body)-8:], len(body)-8)
	}
}

func assertPublishedTotal(t *testing.T, path string, want int64) {
	t.Helper()
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != want {
		t.Fatalf("sidecar describes %d bytes, want %d", meta.TotalBytes, want)
	}
}
