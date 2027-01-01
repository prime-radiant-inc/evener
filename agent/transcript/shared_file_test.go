package transcript

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/transcript/internal/archivefixture"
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

// afterFirstWriteFs is the real filesystem with a callback after the first
// write through each file it creates: for a new transcript, that write is the
// header. It lets a test put another writer's step exactly between creating
// a transcript's header and the creating writer becoming usable.
type afterFirstWriteFs struct {
	afero.Fs
	afterFirstWrite func()
}

func (fs afterFirstWriteFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &afterFirstWriteFile{File: f, afterFirstWrite: fs.afterFirstWrite}, nil
}

type afterFirstWriteFile struct {
	afero.File
	afterFirstWrite func()
}

func (f *afterFirstWriteFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	if hook := f.afterFirstWrite; hook != nil {
		f.afterFirstWrite = nil
		hook()
	}
	return n, err
}

// A writer that opens a transcript while it is being created — after its
// header is on disk — shares the creating writer's tail, so the creator's
// first append lands after the opener's record instead of over it.
func TestOpeningATranscriptWhileItIsCreatedSharesItsTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	var opener *Writer
	fs := afterFirstWriteFs{Fs: afero.NewOsFs(), afterFirstWrite: func() {
		var err error
		opener, _, err = OpenWriterForSession(path, sharedFileHeader.SessionID)
		if err != nil {
			t.Fatalf("open transcript while it is created: %v", err)
		}
		if _, err := opener.Record(steeringTurn("opener"), RecordOptions{Door: DoorDurable}); err != nil {
			t.Fatalf("opener Record(DoorDurable): %v", err)
		}
	}}
	creator, err := newWriterFS(fs, path, sharedFileHeader, false)
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	defer creator.Close() //nolint:errcheck // assertion fixture
	defer opener.Close()  //nolint:errcheck // assertion fixture
	if _, err := creator.Record(steeringTurn("creator"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("creator Record: %v", err)
	}
	requireOneSequenceInFileOrder(t, path, []string{"opener", "creator"})
}

// Two creates of one transcript racing each other: the one that loses is
// refused without touching the file the winner is writing.
func TestConcurrentCreatesOfOneTranscriptLetOneWin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	fs := afterFirstWriteFs{Fs: afero.NewOsFs(), afterFirstWrite: func() {
		if second, err := NewWriterNoSync(path, sharedFileHeader); err == nil {
			_ = second.Close()
			t.Error("a second create of a transcript being created succeeded")
		}
	}}
	first, err := newWriterFS(fs, path, sharedFileHeader, false)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	defer first.Close() //nolint:errcheck // assertion fixture
	if _, err := first.Record(steeringTurn("first"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("first Record: %v", err)
	}
	requireOneSequenceInFileOrder(t, path, []string{"first"})
}

// syncFailsFile is a real transcript file whose fsync fails, so a durable
// append through it rolls back.
type syncFailsFile struct{ afero.File }

var errInjectedSync = errors.New("injected fsync failure")

func (syncFailsFile) Sync() error { return errInjectedSync }

// One writer's durable append fails and rolls back while another writer is
// open on the file: the rolled-back record is gone, its sequence number stays
// spent (a reader in another process may have seen the line), and both
// writers keep appending at the file's end.
func TestRollbackThenAnotherWriterAppendsKeepsOneSequence(t *testing.T) {
	path := newSharedFileTranscript(t)
	failing := openSharedFileWriter(t, path)
	defer failing.Close() //nolint:errcheck // assertion fixture
	other := openSharedFileWriter(t, path)
	defer other.Close() //nolint:errcheck // assertion fixture

	if _, err := failing.Record(steeringTurn("failing before"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("failing Record: %v", err)
	}
	if _, err := other.Record(steeringTurn("other before"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("other Record: %v", err)
	}
	realFile := failing.file
	failing.file = syncFailsFile{realFile}
	if _, err := failing.Record(steeringTurn("rolled back"), RecordOptions{Door: DoorDurable}); !errors.Is(err, errInjectedSync) {
		t.Fatalf("Record(DoorDurable) with failing fsync = %v, want the injected failure", err)
	}
	failing.file = realFile
	if _, err := other.Record(steeringTurn("other after"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("other Record after rollback: %v", err)
	}
	if _, err := failing.Record(steeringTurn("failing after"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("failing Record after rollback: %v", err)
	}
	var got []string
	for _, entry := range readSharedFileEntries(t, path) {
		got = append(got, fmt.Sprintf("%d:%s", entry.Seq, entry.Turn.Message.Text()))
	}
	if want := []string{"0:before resume", "1:failing before", "2:other before", "4:other after", "5:failing after"}; !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
}

// afterOpenFs is the real filesystem with a callback after each OpenFile: for
// a resume, that is the moment between opening the transcript and registering
// its tail.
type afterOpenFs struct {
	afero.Fs
	afterOpen func()
}

func (fs afterOpenFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err == nil && fs.afterOpen != nil {
		fs.afterOpen()
	}
	return f, err
}

// A create of a transcript that a resume has opened but not yet registered
// must not truncate it: the resume and the create are serialized, so the
// resume reads every record and a create after it is refused. The callback
// runs a create only when one could run at that moment — the create lock is
// free — exactly as a racing goroutine could; if the lock is held, a racing
// create would wait, which is the guarantee under test.
func TestCreateCannotTruncateATranscriptBeingResumed(t *testing.T) {
	path := newSharedFileTranscript(t)
	fs := afterOpenFs{Fs: afero.NewOsFs(), afterOpen: func() {
		if !attachMu.TryLock() {
			return
		}
		attachMu.Unlock()
		if created, err := NewWriterNoSync(path, sharedFileHeader); err == nil {
			_ = created.Close()
		}
	}}
	resumed, entries, err := OpenWriterForSessionWithFS(fs, path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer resumed.Close() //nolint:errcheck // assertion fixture
	if len(entries) != 1 {
		t.Fatalf("resume read %d entries, want the 1 record written before it", len(entries))
	}
	if created, err := NewWriterNoSync(path, sharedFileHeader); err == nil {
		_ = created.Close()
		t.Fatal("a create of a resumed transcript succeeded")
	}
	requireOneSequenceInFileOrder(t, path, []string{"before resume"})
}

// A writer whose append leaves part of a line at the end of the file poisons
// the file's tail, not only itself: another writer on the same tail refuses to
// append rather than run its record onto the broken bytes, which would make
// the whole transcript unreadable. A resume truncates the broken bytes and
// clears the poison for writers that did not leave them.
func TestPartialLineFromOneWriterPoisonsEveryWriterOnTheFile(t *testing.T) {
	path := newSharedFileTranscript(t)
	broken := openSharedFileWriter(t, path)
	defer broken.Close() //nolint:errcheck // assertion fixture
	other := openSharedFileWriter(t, path)
	defer other.Close() //nolint:errcheck // assertion fixture

	realFile := broken.file
	broken.file = &partialWriteFile{File: realFile, transferBeforeFailure: 10, writeFailure: errors.New("injected short write")}
	if _, err := broken.Record(steeringTurn("partial"), RecordOptions{Door: DoorBuffered}); err == nil {
		t.Fatal("Record with a short write succeeded")
	}
	broken.file = realFile
	if _, err := other.Record(steeringTurn("after the broken bytes"), RecordOptions{Door: DoorBuffered}); !errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("other writer's Record after a partial line = %v, want ErrWriterPoisoned", err)
	}
	if !other.Poisoned() {
		t.Fatal("other writer does not report the file's poison")
	}

	resumed := openSharedFileWriter(t, path)
	defer resumed.Close() //nolint:errcheck // assertion fixture
	if _, err := other.Record(steeringTurn("after resume"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("other writer's Record after a resume truncated the broken bytes: %v", err)
	}
	if _, err := broken.Record(steeringTurn("never"), RecordOptions{Door: DoorBuffered}); !errors.Is(err, ErrWriterPoisoned) {
		t.Fatalf("the writer that left the broken bytes = %v, want it to stay poisoned", err)
	}
	// The partial append consumed seq 1 though it recorded nothing, so the
	// record after the resume takes seq 2 and the next entry ordinal.
	var got []string
	for _, entry := range readSharedFileEntries(t, path) {
		got = append(got, fmt.Sprintf("%d:%s", entry.Seq, entry.Turn.Message.Text()))
	}
	if want := []string{"0:before resume", "2:after resume"}; !slices.Equal(got, want) {
		t.Fatalf("entries = %v, want %v", got, want)
	}
}

func TestHistoryGeneration(t *testing.T) {
	w, path := newRecordWriter(t)
	if _, err := w.Record(steeringTurn(strings.Repeat("a", 4<<20)), RecordOptions{Door: DoorSynced}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	original, err := plain.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stage, err := os.CreateTemp(filepath.Dir(path), "stage-*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stage.Write(archivefixture.Encode(t, raw)); err != nil {
		t.Fatal(err)
	}
	if err := stage.Close(); err != nil {
		t.Fatal(err)
	}
	replace := func(src string) {
		t.Helper()
		if err := os.Chtimes(src, original.ModTime(), original.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(src, path); err != nil {
			t.Fatal(err)
		}
	}
	replace(stage.Name())
	archived, err := OpenHistoryFile(os.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	info, err := StatHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if disk.Size() >= original.Size() || info.Size() != original.Size() || !info.ModTime().Equal(original.ModTime()) {
		t.Fatalf("logical size=%d physical=%d original=%d mtime=%v", info.Size(), disk.Size(), original.Size(), info.ModTime())
	}
	if disk.Sys() == nil || !reflect.DeepEqual(info.Sys(), disk.Sys()) || os.SameFile(original, disk) {
		t.Fatal("stat lost the archive's physical identity")
	}
	updated := bytes.Replace(raw, bytes.Repeat([]byte{'a'}, 32), bytes.Repeat([]byte{'b'}, 32), 1)
	if bytes.Equal(raw, updated) {
		t.Fatal("replacement must change the content")
	}
	if err := os.WriteFile(stage.Name(), updated, 0600); err != nil {
		t.Fatal(err)
	}
	replace(stage.Name())
	current, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	for _, check := range []struct {
		h    History
		data []byte
	}{{plain, raw}, {archived, raw}, {current, updated}} {
		const off = 4<<20 - 8
		var sample [32]byte
		if n, err := check.h.ReadAt(sample[:], off); err != nil || n != len(sample) || !bytes.Equal(sample[:], check.data[off:off+len(sample)]) {
			t.Fatalf("boundary read: %d, %v", n, err)
		}
		if got, err := io.ReadAll(check.h); err != nil || !bytes.Equal(got, check.data) {
			t.Fatalf("read generation: %d bytes, %v", len(got), err)
		}
		end := int64(len(check.data))
		if pos, err := check.h.Seek(-1, io.SeekEnd); pos != end-1 || err != nil {
			t.Fatalf("end seek: %d, %v", pos, err)
		}
		if n, err := check.h.ReadAt(sample[:], end-1); n != 1 || sample[0] != '\n' || !errors.Is(err, io.EOF) {
			t.Fatalf("short read: %d, %v", n, err)
		}
	}
	if err := archived.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := archived.ReadAt(make([]byte, 1), original.Size()-1); n != 0 || err == nil {
		t.Fatalf("closed reader returned cached history: %d, %v", n, err)
	}
}

func TestHistoryChecksArchiveSessionOnPinnedDescriptor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.transcript.jsonl")
	other := []byte("{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"b\"}\n")
	if err := os.WriteFile(path, archivefixture.Encode(t, other), 0600); err != nil {
		t.Fatal(err)
	}
	if info, err := StatHistory(path); err != nil || info.Size() != int64(len(other)) {
		t.Fatalf("stat misplaced archive: %v, %v", info, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// A path re-open would see the correct replacement and admit the wrong bytes.
	if err := os.Rename(path, path+".probe"); err != nil {
		t.Fatal(err)
	}
	current := []byte("{\"kind\":\"header\",\"format_version\":2,\"session_id\":\"a\"}\n")
	if err := os.WriteFile(path, archivefixture.Encode(t, current), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := OpenHistoryFile(f, nil)
	mismatch, ok := errors.AsType[*SessionIDMismatchError](err)
	if h != nil || !ok || mismatch.HeaderSessionID != "b" || mismatch.RequestedSessionID != "a" || !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("open pinned archive: %T, %v", h, err)
	}
	if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("rejected descriptor still open: %v", err)
	}
	h, err = OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if data, err := io.ReadAll(h); err != nil || !bytes.Equal(data, current) {
		t.Fatalf("replacement read: %q, %v", data, err)
	}
}

func TestHistoryIdentification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	for _, tc := range []struct {
		data string
		want error
	}{
		{"", ErrUnsupportedFormat}, {"not a transcript\n", ErrUnsupportedFormat},
		{"P*", ErrArchiveRead}, {"P*M\x18", ErrArchiveRead}, {"{*M\x18\x00", ErrArchiveRead},
		{" \t{\"kind\":\"header\",\"format_version\":1}\n", nil},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		info, err := StatHistory(path)
		if errors.Is(tc.want, ErrArchiveRead) {
			if !errors.Is(err, ErrArchiveRead) {
				t.Errorf("stat damaged archive %q: %v", tc.data, err)
			}
		} else if err != nil || info.Size() != int64(len(tc.data)) {
			t.Errorf("stat plain history %q: %v, %v", tc.data, info, err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := OpenHistoryFile(f, nil)
		if !errors.Is(err, tc.want) {
			t.Fatalf("open %q: %v, want %v", tc.data, err, tc.want)
		}
		if errors.Is(err, ErrMissingHeader) != (tc.data == "") {
			t.Fatalf("missing header classification for %q: %v", tc.data, err)
		}
		if err != nil {
			if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("descriptor still open: %v", err)
			}
			continue
		}
		if got, err := io.ReadAll(h); err != nil || string(got) != tc.data {
			t.Fatalf("plain read: %q, %v", got, err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
