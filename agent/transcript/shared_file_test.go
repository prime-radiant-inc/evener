package transcript

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
)

// Several writers can be open on one transcript file in one process: a
// session's own writer plus the short-lived writers the delegate-attention
// paths open to append one record and close. These tests pin that every
// append to the file goes through one sequence and one append position,
// whichever writer makes it. A real transcript carried seq 9390, 9391, 9390,
// 9391 after a resumed session's writer appended behind two such cold writes.

var sharedFileHeader = Header{SessionID: "shared-file", CreatedAt: time.Unix(0, 0).UTC()}

func openSharedFileWriter(t *testing.T, path string) *Writer {
	t.Helper()
	w, _, err := OpenWriterForSession(path, "shared-file")
	if err != nil {
		t.Fatalf("OpenWriterForSession: %v", err)
	}
	return w
}

// requireOneSequenceInFileOrder decodes every entry in file order and fails
// unless each seq is exactly one more than the last and every wanted text is
// present once: a duplicate, a gap, or an overwritten record all fail it.
func requireOneSequenceInFileOrder(t *testing.T, path string, wantTexts []string) {
	t.Helper()
	entries := readEntries(t, afero.NewOsFs(), path)
	seen := make(map[string]int)
	for i, entry := range entries {
		if entry.Seq != i {
			t.Fatalf("entry %d in file order has seq %d, want %d", i, entry.Seq, i)
		}
		seen[entry.Turn.Message.Text()]++
	}
	for _, text := range wantTexts {
		if seen[text] != 1 {
			t.Fatalf("record %q appears %d times, want once", text, seen[text])
		}
	}
}

// The recorded incident: a resumed session's writer is open, two cold writers
// each append one durable record and close, then the session writer appends —
// once durably, once through the buffered door.
func TestWritersOnOneFileShareOneSequenceAndAppendPosition(t *testing.T) {
	path := newSharedFileTranscript(t)
	session := openSharedFileWriter(t, path)
	defer session.Close() //nolint:errcheck // assertion fixture

	for _, text := range []string{"cold one", "cold two"} {
		cold := openSharedFileWriter(t, path)
		if _, err := cold.Record(steeringTurn(text), RecordOptions{Door: DoorSynced}); err != nil {
			t.Fatalf("cold Record(DoorSynced): %v", err)
		}
		if err := cold.Close(); err != nil {
			t.Fatalf("close cold writer: %v", err)
		}
	}
	if _, err := session.Record(steeringTurn("session durable"), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("session Record(DoorDurable): %v", err)
	}
	if _, err := session.Record(steeringTurn("session buffered"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("session Record(DoorBuffered): %v", err)
	}
	requireOneSequenceInFileOrder(t, path, []string{"before resume", "cold one", "cold two", "session durable", "session buffered"})
}

// The buffered door writes wherever its handle's position is. A writer whose
// first append after a cold write is buffered must not write at the position
// it held before that cold write, over the cold record.
func TestBufferedAppendAfterAnotherWriterDoesNotOverwriteIt(t *testing.T) {
	path := newSharedFileTranscript(t)
	session := openSharedFileWriter(t, path)
	defer session.Close() //nolint:errcheck // assertion fixture

	cold := openSharedFileWriter(t, path)
	if _, err := cold.Record(steeringTurn("cold record that is longer than the next one"), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatalf("cold Record(DoorSynced): %v", err)
	}
	if err := cold.Close(); err != nil {
		t.Fatalf("close cold writer: %v", err)
	}
	if _, err := session.Record(steeringTurn("short"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("session Record(DoorBuffered): %v", err)
	}
	requireOneSequenceInFileOrder(t, path, []string{"before resume", "cold record that is longer than the next one", "short"})
}

// A writer reopened while another is still open on the file (the session's
// mid-session durability recovery) continues above every sequence any writer
// on the file has used, and so does the old writer until it closes.
func TestReopenWhileAnotherWriterIsOpenContinuesTheSequence(t *testing.T) {
	path := newSharedFileTranscript(t)
	old := openSharedFileWriter(t, path)
	if _, err := old.Record(steeringTurn("old one"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("old Record: %v", err)
	}
	reopened := openSharedFileWriter(t, path)
	defer reopened.Close() //nolint:errcheck // assertion fixture
	if _, err := old.Record(steeringTurn("old two"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("old Record after reopen: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatalf("close old writer: %v", err)
	}
	if _, err := reopened.Record(steeringTurn("reopened"), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("reopened Record(DoorDurable): %v", err)
	}
	requireOneSequenceInFileOrder(t, path, []string{"before resume", "old one", "old two", "reopened"})
}

// Writers appending concurrently through every door interleave only whole
// records, in one sequence. Run under -race.
func TestConcurrentWritersOnOneFileKeepOneSequence(t *testing.T) {
	path := newSharedFileTranscript(t)
	const writers, appendsEach = 3, 20
	var texts []string
	var wg sync.WaitGroup
	for i := range writers {
		w := openSharedFileWriter(t, path)
		t.Cleanup(func() { _ = w.Close() })
		for j := range appendsEach {
			texts = append(texts, fmt.Sprintf("writer %d append %d", i, j))
		}
		wg.Go(func() {
			for j := range appendsEach {
				turn := steeringTurn(fmt.Sprintf("writer %d append %d", i, j))
				var err error
				switch j % 3 {
				case 0:
					_, err = w.Record(turn, RecordOptions{Door: DoorBuffered})
				case 1:
					_, err = w.Record(turn, RecordOptions{Door: DoorDurable})
				default:
					_, err = w.Record(turn, RecordOptions{Door: DoorSynced})
				}
				if err != nil {
					t.Errorf("writer %d append %d: %v", i, j, err)
					return
				}
			}
		})
	}
	wg.Wait()
	requireOneSequenceInFileOrder(t, path, texts)
}

// A writer that is dropped without Close — its handle closed by the runtime
// instead — leaves its tail registered until it is collected. Once its file is
// gone the filesystem would be free to hand the same inode to the next
// transcript created, which must not inherit the dead file's sequence. The
// handle is closed directly here, as the os.File finalizer would. Before tails
// pinned their files this failed wherever the filesystem reused the inode, at
// the dropped file's path and at another.
func TestNewTranscriptDoesNotInheritADroppedWritersTail(t *testing.T) {
	for _, freshName := range []string{"dropped.jsonl", "fresh.jsonl"} {
		t.Run(freshName, func(t *testing.T) {
			dir := t.TempDir()
			dropped := filepath.Join(dir, "dropped.jsonl")
			w, err := NewWriterNoSync(dropped, Header{SessionID: "dropped", CreatedAt: time.Unix(0, 0).UTC()})
			if err != nil {
				t.Fatalf("NewWriterNoSync: %v", err)
			}
			for range 3 {
				if _, err := w.Record(steeringTurn("dropped record"), RecordOptions{Door: DoorBuffered}); err != nil {
					t.Fatalf("Record: %v", err)
				}
			}
			if err := w.file.Close(); err != nil {
				t.Fatalf("close dropped handle: %v", err)
			}
			if err := os.Remove(dropped); err != nil {
				t.Fatalf("remove dropped transcript: %v", err)
			}

			fresh := filepath.Join(dir, freshName)
			created, err := NewWriterNoSync(fresh, sharedFileHeader)
			if err != nil {
				t.Fatalf("NewWriterNoSync fresh: %v", err)
			}
			defer created.Close() //nolint:errcheck // assertion fixture
			if _, err := created.Record(steeringTurn("fresh record"), RecordOptions{Door: DoorBuffered}); err != nil {
				t.Fatalf("fresh Record: %v", err)
			}
			requireOneSequenceInFileOrder(t, fresh, []string{"fresh record"})
		})
	}
}

// Writers reach one transcript by different names — through a symlinked
// directory, relative to the working directory, or by a hard link — and still
// share its tail.
func TestWritersOnOneFileByAliasedPathsShareOneSequence(t *testing.T) {
	path := newSharedFileTranscript(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(path), link); err != nil {
		t.Fatalf("symlink transcript dir: %v", err)
	}
	hardLink := filepath.Join(t.TempDir(), "hard.jsonl")
	if err := os.Link(path, hardLink); err != nil {
		t.Fatalf("hard link transcript: %v", err)
	}
	t.Chdir(filepath.Dir(path))
	aliases := []string{filepath.Join(link, filepath.Base(path)), filepath.Base(path), hardLink}

	session := openSharedFileWriter(t, path)
	defer session.Close() //nolint:errcheck // assertion fixture
	var texts []string
	for _, alias := range aliases {
		cold := openSharedFileWriter(t, alias)
		text := "cold via " + alias
		if _, err := cold.Record(steeringTurn(text), RecordOptions{Door: DoorSynced}); err != nil {
			t.Fatalf("cold Record(DoorSynced) via %s: %v", alias, err)
		}
		if err := cold.Close(); err != nil {
			t.Fatalf("close cold writer: %v", err)
		}
		texts = append(texts, text)
	}
	if _, err := session.Record(steeringTurn("session buffered"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("session Record: %v", err)
	}
	requireOneSequenceInFileOrder(t, path, append(texts, "before resume", "session buffered"))
}

// A writer dropped without Close gives its hold on the tail back when it is
// collected, so its tail does not outlive it in the registry.
func TestDroppedWriterReleasesItsTail(t *testing.T) {
	path := newSharedFileTranscript(t)
	func() {
		w := openSharedFileWriter(t, path)
		if _, err := w.Record(steeringTurn("dropped"), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}()
	// A cleanup runs on the runtime's cleanup goroutine some time after a
	// collection finds the writer unreachable, and nothing signals that it
	// ran, so this watches for its effect. The deadline is a tripwire for a
	// cleanup that never runs, not the mechanism.
	deadline := time.Now().Add(time.Minute)
	for openInProcess(path) {
		if time.Now().After(deadline) {
			t.Fatal("the dropped writer's tail is still registered a minute after it was dropped")
		}
		runtime.GC()
		runtime.Gosched()
	}
}

// Creating a transcript truncates the file. No caller creates over a
// transcript this process has open, and one that did would cut the records out
// from under the open writer, so the create is refused and the file is left
// as it was.
func TestCreatingOverAnOpenTranscriptIsRefused(t *testing.T) {
	path := newSharedFileTranscript(t)
	open := openSharedFileWriter(t, path)
	defer open.Close() //nolint:errcheck // assertion fixture
	if _, err := open.Record(steeringTurn("open before create"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("open Record: %v", err)
	}
	if created, err := NewWriterNoSync(path, sharedFileHeader); err == nil {
		_ = created.Close()
		t.Fatal("NewWriterNoSync over a transcript this process has open succeeded")
	}
	if _, err := open.Record(steeringTurn("open after create"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("open Record after refused create: %v", err)
	}
	requireOneSequenceInFileOrder(t, path, []string{"before resume", "open before create", "open after create"})
}

// tailNextSeq reads the next sequence number under the tail's own lock.
func tailNextSeq(w *Writer) int {
	w.tail.mu.Lock()
	defer w.tail.mu.Unlock()
	return w.tail.nextSeq
}

// readSharedFileEntries strictly decodes every entry of the transcript at path
// in file order.
func readSharedFileEntries(t *testing.T, path string) []Entry {
	t.Helper()
	return readEntries(t, afero.NewOsFs(), path)
}

// One Writer shared by several goroutines serializes its own appends: every
// record lands once, whole, in one gapless sequence. This is the writer's own
// lock; several writers on one file are covered separately.
func TestOneWriterSharedByGoroutinesKeepsOneSequence(t *testing.T) {
	// With the long interval no append syncs; with the short one some appends
	// sync while others wait for the lock.
	for name, syncInterval := range map[string]time.Duration{"no syncs": time.Hour, "periodic syncs": 5 * time.Millisecond} {
		t.Run(name, func(t *testing.T) { requireSharedWriterKeepsOneSequence(t, syncInterval) })
	}
}

func requireSharedWriterKeepsOneSequence(t *testing.T, syncInterval time.Duration) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "sess-shared-writer", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	w.SyncInterval = syncInterval

	const goroutines, appendsEach = 8, 25
	var texts []string
	var wg sync.WaitGroup
	for i := range goroutines {
		for j := range appendsEach {
			texts = append(texts, fmt.Sprintf("goroutine %d append %d", i, j))
		}
		wg.Go(func() {
			for j := range appendsEach {
				if _, err := w.Record(steeringTurn(fmt.Sprintf("goroutine %d append %d", i, j)), RecordOptions{Door: DoorBuffered}); err != nil {
					t.Errorf("goroutine %d append %d: %v", i, j, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	requireOneSequenceInFileOrder(t, path, texts)
}
