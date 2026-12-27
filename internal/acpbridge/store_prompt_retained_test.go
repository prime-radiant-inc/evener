package acpbridge

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// retainedBarrierFs makes the next appended entry whose line contains marker
// a retained record: its own fsync fails and the rollback that would take it
// back out fails too, so the whole line stays in the file. Every
// EstablishDurability barrier call that follows -- the one recordSynced makes
// inline, and any later retry -- fails as long as remaining > 0, decrementing
// it each time; once remaining reaches 0 a barrier call succeeds. The same
// injection lives in agent/session_fail_closed_test.go; test helpers do not
// cross package boundaries.
type retainedBarrierFs struct {
	afero.Fs
	mu         sync.Mutex
	marker     []byte
	pending    bool // the marked line's own sync (and then rollback) still owed
	rollback   bool // the marked line's rollback still owed, after its sync failed
	armed      bool // the marked line is now retained; barrier calls start counting
	remaining  int
	barrierErr error
}

func (fs *retainedBarrierFs) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	return &retainedBarrierFile{File: f, fs: fs}, nil
}

type retainedBarrierFile struct {
	afero.File
	fs *retainedBarrierFs
}

func (file *retainedBarrierFile) Write(p []byte) (int, error) {
	file.fs.mu.Lock()
	if bytes.Contains(p, file.fs.marker) {
		file.fs.pending = true
	}
	file.fs.mu.Unlock()
	return file.File.Write(p)
}

func (file *retainedBarrierFile) Sync() error {
	file.fs.mu.Lock()
	if file.fs.pending {
		file.fs.pending = false
		file.fs.rollback = true
		file.fs.mu.Unlock()
		return errors.New("injected marked-entry sync failure")
	}
	if file.fs.armed && file.fs.remaining > 0 {
		file.fs.remaining--
		err := file.fs.barrierErr
		file.fs.mu.Unlock()
		return err
	}
	file.fs.mu.Unlock()
	return file.File.Sync()
}

func (file *retainedBarrierFile) Truncate(size int64) error {
	file.fs.mu.Lock()
	if file.fs.rollback {
		file.fs.rollback = false
		file.fs.armed = true
		file.fs.mu.Unlock()
		return errors.New("injected marked-entry rollback failure")
	}
	file.fs.mu.Unlock()
	return file.File.Truncate(size)
}

// attachStoreRetainedBarrierWrite swaps s's transcript writer for one whose
// next write of an entry of kind is retained (its own sync and rollback
// fail), then fails the durability barrier barrierFailures times before a
// barrier call succeeds.
func attachStoreRetainedBarrierWrite(t *testing.T, s *Store, kind schema.TurnKind, barrierFailures int) *retainedBarrierFs {
	t.Helper()
	fs := &retainedBarrierFs{Fs: afero.NewOsFs(), marker: []byte(`"kind":"` + string(kind) + `"`), remaining: barrierFailures, barrierErr: errors.New("injected barrier failure")}
	w, _, err := transcript.OpenWriterForSessionWithFS(fs, s.path, "thread")
	if err != nil {
		t.Fatal(err)
	}
	w.SyncInterval = time.Hour
	s.mu.Lock()
	previous := s.writer
	s.writer = w
	s.mu.Unlock()
	t.Cleanup(func() { _ = previous.Close() })
	return fs
}

// A user row whose fsync and rollback both fail is retained: the whole line
// reached the file, so it is a record every returning reader finds, and the
// writer's synced door requires its caller to adopt it rather than re-append.
// The prompt store adopts it like a synced row: the prompt turn it opened
// still runs to its completion row, the store does not latch a fault, and the
// reopen index still names the mutation as recorded.
func TestRecordPromptTurnAdoptsRetainedUnsyncedRow(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	attachStoreRetainedBarrierWrite(t, s, schema.TurnUserInput, 1)

	if err := s.BeginPromptTurn("turn_retained"); err != nil {
		t.Fatalf("BeginPromptTurn: %v", err)
	}
	user := schema.NewTurn(schema.TurnUserInput, llm.User("hello"))
	user.ClientMutationID = "start-retained"
	user.StableTurnID = "turn_retained"
	if err := s.RecordPromptTurn(user); err != nil {
		t.Fatalf("RecordPromptTurn adopts the retained row: %v", err)
	}
	// The retained row must not latch the store's fault: the turn completes,
	// and the completion write's own fsync settles the retained debt.
	if err := s.FinishPromptTurn("turn_retained", StatusCompleted, "end_turn"); err != nil {
		t.Fatalf("FinishPromptTurn after a retained user row: %v", err)
	}
	mark, ok := s.TranscriptMutationIndex().Turns["start-retained"]
	if !ok || !mark.User {
		t.Fatalf("retained user row index mark = %+v ok=%t", mark, ok)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openStore(t, dir)
	index := reopened.TranscriptMutationIndex()
	if mark, ok := index.Turns["start-retained"]; !ok || !mark.User || mark.StableTurnID != "turn_retained" {
		t.Fatalf("reopened retained user row mark = %+v ok=%t", mark, ok)
	}
	if _, ok := index.Completions["turn_retained"]; !ok {
		t.Fatal("reopened transcript is missing the completion row")
	}
}
