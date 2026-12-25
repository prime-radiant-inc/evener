package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/appwire"
)

// powerCutFS keeps what a power cut would undo: a rename and a created
// directory stay undoable until the directory that holds their name is synced.
type powerCutFS struct {
	afero.Fs
	mu      sync.Mutex
	undo    map[string]func() error
	syncErr error
}

func newPowerCutFS() *powerCutFS {
	return &powerCutFS{Fs: afero.NewOsFs(), undo: make(map[string]func() error)}
}

func (fs *powerCutFS) noteLocked(path string, undo func() error) {
	if _, noted := fs.undo[path]; !noted {
		fs.undo[path] = undo
	}
}

func (fs *powerCutFS) MkdirAll(path string, perm os.FileMode) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if _, err := fs.Stat(path); errors.Is(err, os.ErrNotExist) {
		fs.noteLocked(path, func() error { return fs.RemoveAll(path) })
	}
	return fs.Fs.MkdirAll(path, perm)
}

func (fs *powerCutFS) Rename(from, to string) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	old, err := afero.ReadFile(fs.Fs, to)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fs.noteLocked(to, func() error { return fs.Remove(to) })
	case err != nil:
		return err
	default:
		fs.noteLocked(to, func() error { return afero.WriteFile(fs.Fs, to, old, 0o600) })
	}
	return fs.Fs.Rename(from, to)
}

func (fs *powerCutFS) Open(name string) (afero.File, error) {
	file, err := fs.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return powerCutFile{File: file, fs: fs}, nil
}

func (fs *powerCutFS) failSync(err error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.syncErr = err
}

// cut loses every name no directory sync made durable, directories last.
func (fs *powerCutFS) cut(t *testing.T) {
	t.Helper()
	fs.mu.Lock()
	defer fs.mu.Unlock()
	paths := make([]string, 0, len(fs.undo))
	for path := range fs.undo {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	slices.Reverse(paths)
	for _, path := range paths {
		if err := fs.undo[path](); err != nil {
			t.Fatalf("undo %s: %v", path, err)
		}
	}
	clear(fs.undo)
}

type powerCutFile struct {
	afero.File
	fs *powerCutFS
}

func (f powerCutFile) Sync() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.fs.syncErr != nil {
		return &os.PathError{Op: "sync", Path: f.Name(), Err: f.fs.syncErr}
	}
	for path := range f.fs.undo {
		if filepath.Dir(path) == f.Name() {
			delete(f.fs.undo, path)
		}
	}
	return f.File.Sync()
}

func newPowerCutSession(t *testing.T) (*Session, *powerCutFS) {
	t.Helper()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(func() { sess.Close() })
	fs := newPowerCutFS()
	sess.clientMutations.fs = fs
	return sess, fs
}

func queueTextParams(id string) appwire.TurnQueueParams {
	return appwire.TurnQueueParams{ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: id}}}
}

func requirePersistedQueue(t *testing.T, sess *Session, want ...string) {
	t.Helper()
	queue, _, err := ReadPersistedClientMutationProjection(context.Background(), sess.stateDir, sess.ID())
	if err != nil {
		t.Fatalf("read the queue the power cut left: %v", err)
	}
	if !slices.Equal(queue.ClientMutationIDs, want) {
		t.Fatalf("queue after the power cut = %q, want %q", queue.ClientMutationIDs, want)
	}
}

// An acknowledged message is on disk under the journal's own name, the
// session's first one included: that one also creates the journal directory.
func TestClientMutationPowerCutKeepsAcknowledgedInput(t *testing.T) {
	t.Parallel()
	sess, fs := newPowerCutSession(t)
	if _, err := sess.AcceptClientMutationQueue(queueTextParams("first")); err != nil {
		t.Fatalf("queue the first message: %v", err)
	}
	fs.cut(t)
	requirePersistedQueue(t, sess, "first")
	if _, err := sess.AcceptClientMutationQueue(queueTextParams("second")); err != nil {
		t.Fatalf("queue the second message: %v", err)
	}
	fs.cut(t)
	requirePersistedQueue(t, sess, "first", "second")
}

// While the journal's directory cannot be synced no answer says that the
// message is accepted, a retry's included, but the daemon keeps it and offers
// it to a turn.
func TestClientMutationUnsyncedJournalAnswersUncertain(t *testing.T) {
	t.Parallel()
	sess, fs := newPowerCutSession(t)
	var wakes atomic.Int64
	sess.SetPendingUserInputWakeFunc(func() { wakes.Add(1) })
	fs.failSync(syscall.EIO)
	for attempt := range 2 {
		_, err := sess.AcceptClientMutationQueue(queueTextParams("queued"))
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("attempt %d error = %v, want the sync failure", attempt, err)
		}
		wire, ok := errors.AsType[appwire.WireError](NormalizeClientMutationError("queued", err))
		if !ok {
			t.Fatalf("attempt %d error has no wire form: %v", attempt, err)
		}
		data, ok := wire.Data.(appwire.ErrorData)
		if !ok || data.MutationOutcome != appwire.MutationOutcomeUnknown {
			t.Fatalf("attempt %d outcome = %+v, want unknown", attempt, wire.Data)
		}
	}
	if wakes.Load() == 0 || sess.queueDepth() != 1 {
		t.Fatalf("wakes = %d, queue depth = %d, want one message offered to a turn", wakes.Load(), sess.queueDepth())
	}

	fs.failSync(nil)
	response, err := sess.AcceptClientMutationQueue(queueTextParams("queued"))
	if err != nil {
		t.Fatalf("retry once the directory syncs: %v", err)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("retry disposition = %q, want replayed", response.Receipt.Disposition)
	}
	fs.cut(t)
	requirePersistedQueue(t, sess, "queued")
}

func TestClientMutationAcceptsInputWhereDirectoriesCannotSync(t *testing.T) {
	t.Parallel()
	sess, fs := newPowerCutSession(t)
	fs.failSync(syscall.ENOTSUP)
	if _, err := sess.AcceptClientMutationQueue(queueTextParams("queued")); err != nil {
		t.Fatalf("queue on a filesystem without directory sync: %v", err)
	}
}

// A Stop that took effect finishes its work whether or not its journal could be
// synced: the claimed message it returned is back in the queue readers see.
func TestClientMutationUnsyncedStopReturnsItsClaimedMessage(t *testing.T) {
	t.Parallel()
	sess, fs := newPowerCutSession(t)
	if _, err := sess.AcceptClientMutationQueue(queueTextParams("queued")); err != nil {
		t.Fatalf("queue: %v", err)
	}
	if claimed, err := sess.popQueueHeadRefusingPoison(); err != nil || claimed.ClientMutationID != "queued" {
		t.Fatalf("claim = %q, %v", claimed.ClientMutationID, err)
	}
	sess.reflectDurableInputQueue()
	fs.failSync(syscall.EIO)
	if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if depth := sess.queueDepth(); depth != 1 {
		t.Fatalf("queue depth after the Stop = %d, want the returned message", depth)
	}
}
