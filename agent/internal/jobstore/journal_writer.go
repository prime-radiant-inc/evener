package jobstore

import (
	"errors"
	"path/filepath"
	"sync"

	"github.com/spf13/afero"
)

// journalWriters maps the path of a journal to its journalWriter. A store
// numbers its own records, so a journal has one store that writes it at any
// time in this process.
var journalWriters sync.Map

// journalWriter names the store that Open last opened on a journal and has not
// closed. Its lock is held while a store opens or closes the journal and while
// WithStore uses it.
type journalWriter struct {
	mu    sync.Mutex
	store *Store
}

func writerOf(path string) *journalWriter {
	writer, _ := journalWriters.LoadOrStore(filepath.Clean(path), new(journalWriter))
	return writer.(*journalWriter)
}

// WithStore runs use with the store that writes the journal at path: the one
// open on it, which the owner cannot close meanwhile, or else one that is open
// for this call and keeps others from opening. use must not open or close a
// store on the same journal.
func WithStore(path string, use func(*Store) error) (err error) {
	writer := writerOf(path)
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.store != nil && writer.store.canWrite() {
		return use(writer.store)
	}
	store, err := openFs(afero.NewOsFs(), path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	return use(store)
}

// handOver leaves the journal to a store that is about to open on it. It takes
// a refused append back first, so that the next store does not read it as a
// record. Where the disk refuses, the bytes are the next store's from then on,
// and this one never cuts them.
func (s *Store) handOver() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.takeBackRefusedLocked() != nil {
		s.refused.wrote = nil
	}
}

// canWrite reports whether the store can go on with its journal. After a
// refused append it can, as soon as the disk lets it take that back; after
// bytes that another writer put in its place it never can.
func (s *Store) canWrite() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !errors.Is(s.ensureWritableLocked(), errJournalChanged)
}
