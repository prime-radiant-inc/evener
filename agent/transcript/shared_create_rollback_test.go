package transcript

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/spf13/afero"
)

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
