package transcript

import (
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

// appendTail is the one sequence allocator and append point of a transcript
// file within this process. A session's writer and the short-lived writers the
// delegate-attention paths open on the same file share it, so appends from any
// of them take the next sequence number and land at the file's end: two writers
// each counting from what they saw at open duplicated sequence numbers, and a
// buffered append from a handle whose position predated another writer's record
// wrote over it.
//
// mu is held across a whole append — sequence allocation, write, fsync, and any
// rollback — and across a resume scan, so no writer observes a sequence number a
// rollback later returns, and no resume truncates another writer's record as a
// crash tail.
//
// A native tail owns the file across processes. Only handles sharing this
// sequence allocator may append while it is registered.
type appendTail struct {
	mu sync.Mutex
	// nextSeq is the sequence number the next appended entry takes.
	nextSeq int
	// nextOrdinal is the entry ordinal the next recorded entry takes, and
	// recordedLength the length of the file's recorded prefix: the header and
	// every recorded entry line.
	nextOrdinal    uint64
	recordedLength int64
	// turns is the file's turn placement state: the running execution, the
	// open gap turn and the prelude. See Placement.
	turns turnPlacement
	// onRecorded, when set, is called for each recorded entry; see
	// Writer.OnRecorded.
	onRecorded func(Record)
	// move counts the times a writer positioned its handle at the file's end
	// to append (or opened the file). A writer whose last recorded move is
	// not the current one may have a handle position behind the end.
	move uint64
	// poisoned records a partial line some writer left at the file's end and
	// could not roll back. Every writer on the tail refuses to append after
	// it until a resume's scan cuts it off. It changes only under mu; it is
	// atomic so a writer can report it without waiting out another's append.
	poisoned atomic.Bool

	// info identifies the file and refs counts the open writers sharing this
	// tail; both are guarded by openTails.mu. pin is the tail's own handle on
	// the file: while it is open the filesystem cannot give the file's inode to
	// another file, so a registered tail never matches a different file — even
	// after a writer dropped without Close has had its handle closed by the
	// runtime and the file has been removed.
	info os.FileInfo
	pin  *os.File
	refs int
}

// openTails holds the tail of every transcript file some writer in this
// process has open, matched by os.SameFile so every name of a file (symlinked
// directory, relative path, hard link) finds the same tail. A process holds
// few transcripts open at once, so a linear scan on open is cheap.
var openTails struct {
	mu    sync.Mutex
	tails []*appendTail
}

// acquireAppendTail returns the tail shared by every open writer on this file,
// creating it for the first. Only the in-memory filesystem needs no pin.
func acquireAppendTail(name string, info os.FileInfo) (*appendTail, error) {
	openTails.mu.Lock()
	defer openTails.mu.Unlock()
	if tail := findTailLocked(info); tail != nil {
		tail.refs++
		return tail, nil
	}
	pin, err := pinFile(name, info)
	if err != nil {
		return nil, fmt.Errorf("claim transcript file: %w", err)
	}
	if pin == nil {
		return &appendTail{}, nil
	}
	tail := &appendTail{info: info, pin: pin, refs: 1}
	openTails.tails = append(openTails.tails, tail)
	return tail, nil
}

// attachMu keeps local registration indivisible with creation and failed
// header cleanup. Restore and waits for a publisher happen before taking it.
var attachMu sync.Mutex

// createAppendTail creates the transcript at path through create and registers
// its tail, refusing if a writer in this process has the file open.
func createAppendTail(path string, create func() (afero.File, error)) (afero.File, *appendTail, error) {
	return registerCreation(path, func() (afero.File, *appendTail, error) {
		return attachLocked(create, "create transcript file")
	})
}

func registerCreation(path string, create func() (afero.File, *appendTail, error)) (afero.File, *appendTail, error) {
	attachMu.Lock()
	defer attachMu.Unlock()
	if openInProcess(path) {
		return nil, nil, fmt.Errorf("create transcript file %s: %w", path, os.ErrExist)
	}
	f, tail, err := create()
	if err != nil {
		return nil, nil, err
	}
	// The transcript is fresh, so its startup entries form the prelude until
	// the first execution begins. Decided here, before attachMu lets another
	// writer onto the tail: one that opens the file once its header lands
	// scans it, and the creating writer can no longer tell it is fresh.
	tail.mu.Lock()
	tail.turns.prelude = openTurn{id: appwire.SystemPreludeTurnID, fresh: true}
	tail.mu.Unlock()
	return f, tail, nil
}

// attachLocked opens a file through open and registers its tail. Callers hold
// attachMu; what names the step in an open error.
func attachLocked(open func() (afero.File, error), what string) (afero.File, *appendTail, error) {
	f, err := open()
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", what, err)
	}
	tail, err := attachFile(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, tail, nil
}

func attachFile(f afero.File) (*appendTail, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat transcript file: %w", err)
	}
	return acquireAppendTail(f.Name(), info)
}

// openInProcess reports whether a writer in this process has the file at path
// open. Only a file the os package can name is ever registered (see pinFile),
// so the lookup goes to the operating system whatever filesystem the caller
// writes through.
func openInProcess(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	openTails.mu.Lock()
	defer openTails.mu.Unlock()
	return findTailLocked(info) != nil
}

// findTailLocked returns the registered tail of the file info describes, or
// nil. Callers hold openTails.mu.
func findTailLocked(info os.FileInfo) *appendTail {
	for _, tail := range openTails.tails {
		if os.SameFile(tail.info, info) {
			return tail
		}
	}
	return nil
}

// moved records a writer taking the file's end and returns the new move.
// Callers hold t.mu.
func (t *appendTail) moved() uint64 {
	t.move++
	return t.move
}

// release drops one writer's hold on the tail, forgetting it and closing its
// pin after the last.
func (t *appendTail) release() {
	if t.pin == nil {
		return
	}
	openTails.mu.Lock()
	defer openTails.mu.Unlock()
	t.refs--
	if t.refs == 0 {
		openTails.tails = slices.DeleteFunc(openTails.tails, func(other *appendTail) bool { return other == t })
		releasePin(t.pin)
	}
}

// AtRecordedBoundary runs fn under the append lock of the transcript at path,
// with its recorded length and the ordinal the next recorded entry takes,
// when a writer in this process has the file open; it reports whether one
// does. No append records while fn runs, so a caller
// that also takes the lock its recorded-entry hook takes (a projection
// queue's mutex) sees the recorded length and what the hook has handed it as
// one snapshot: every entry up to the length already reached the hook, and
// every later one reaches it afterwards.
//
// The append lock comes first in that order: fn may take only locks the
// recorded-entry hook may take, and AtRecordedBoundary must never be called
// from a recorded-entry hook or while holding any lock an appender or a hook
// takes. It does no I/O under the lock; the stat that finds the file's tail
// happens before.
func AtRecordedBoundary(path string, fn func(recordedLength int64, nextOrdinal uint64)) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("stat transcript: %w", err)
	}
	openTails.mu.Lock()
	tail := findTailLocked(info)
	openTails.mu.Unlock()
	if tail == nil {
		return false, nil
	}
	tail.mu.Lock()
	defer tail.mu.Unlock()
	fn(tail.recordedLength, tail.nextOrdinal)
	return true, nil
}
