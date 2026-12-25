package delegatestore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// ErrStoreClosed is returned by operations on a closed Store.
var ErrStoreClosed = errors.New("delegatestore: store is closed")

type fileOps struct {
	write    func(*os.File, []byte) (int, error)
	sync     func(*os.File) error
	truncate func(*os.File, int64) error
}

type Store struct {
	mu   sync.Mutex
	path string
	f    *os.File
	seq  uint64
	ops  fileOps
	// refused is the batch whose rollback failed too, nil when there is none.
	// While it is set the log's bytes past refused.durable are uncertain, and
	// every operation but Close takes them back before it uses the log.
	refused *refusedBatch
	closed  bool
}

// refusedBatch is a batch the disk refused together with its rollback, so the
// log may hold any part of it past the last durable byte.
type refusedBatch struct {
	// durable is the log's length before the batch.
	durable int64
	// record is what the batch may have left there. Only these bytes are the
	// store's to cut; any others are another writer's.
	record []byte
}

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("delegatestore: path is empty")
	}
	if err := fsatomic.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("delegatestore: create parent directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("delegatestore: open %s: %w", path, err)
	}
	store := &Store{path: path, f: file, ops: defaultFileOps()}
	if err := store.initializeOrRecover(); err != nil {
		_ = file.Close()
		return nil, err
	}
	return store, nil
}

// Load strictly decodes the whole log. It does not fold it: a caller folds the
// events for the state it needs, and that fold is what finds a decodable log
// that does not reconstruct.
func (s *Store) Load() ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

// loadLocked is the shared, mutex-held strict decode. Store.Load and
// Store.CheckRetirementReady both call it, so readiness never recursively
// acquires the mutex and never observes a different view than a strict load.
func (s *Store) loadLocked() ([]Event, error) {
	if err := s.ensureUsableLocked(); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("delegatestore: read %s: %w", s.path, err)
	}
	return decodeLog(raw, false)
}

// CheckRetirementReady validates that the primary log is strictly readable and
// reconstructible and that no batch the disk refused still stands in it. It
// reads the original file bytes with the same strict decoder as Store.Load,
// under the same critical section, without closing the store or appending an
// event. A corrupt primary is reported as an error; it is never repaired from an
// in-memory snapshot.
func (s *Store) CheckRetirementReady() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureUsableLocked(); err != nil {
		return err
	}
	events, err := s.loadLocked()
	if err != nil {
		return err
	}
	if _, err := Fold(events); err != nil {
		return fmt.Errorf("delegatestore: fold: %w", err)
	}
	return nil
}

func (s *Store) Append(state State, event Event) (Event, State, error) {
	assigned, accepted, err := s.AppendBatch(state, []Event{event})
	if err != nil {
		return Event{}, nil, err
	}
	return assigned[0], accepted, nil
}

// AppendBatch validates events against state, writes them as one line, and
// returns the state they lead to. The accepted state shares every aggregate the
// events do not reach with the supplied one, so aggregates in both are
// read-only to callers.
func (s *Store) AppendBatch(state State, events []Event) ([]Event, State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureUsableLocked(); err != nil {
		return nil, nil, err
	}
	accepted, err := shareState(state)
	if err != nil {
		return nil, nil, fmt.Errorf("delegatestore: supplied state: %w", err)
	}
	if len(events) == 0 {
		return []Event{}, accepted, nil
	}

	assigned := cloneEvents(events)
	for i := range assigned {
		assigned[i].Seq = s.seq + uint64(i) + 1
		if err := Apply(accepted, assigned[i]); err != nil {
			return nil, nil, fmt.Errorf("delegatestore: preflight event %d: %w", assigned[i].Seq, err)
		}
	}
	record, err := json.Marshal(batchRecord{Events: assigned})
	if err != nil {
		return nil, nil, fmt.Errorf("delegatestore: marshal batch: %w", err)
	}
	record = append(record, '\n')
	offset, err := s.f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, nil, fmt.Errorf("delegatestore: seek append start: %w", err)
	}
	n, err := s.ops.write(s.f, record)
	if err == nil && n != len(record) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return nil, nil, s.rollbackLocked(offset, record, fmt.Errorf("delegatestore: write batch: %w", err))
	}
	if err := s.ops.sync(s.f); err != nil {
		return nil, nil, s.rollbackLocked(offset, record, fmt.Errorf("delegatestore: sync batch: %w", err))
	}
	s.seq += uint64(len(assigned))
	return cloneEvents(assigned), accepted, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.f == nil {
		return nil
	}
	// Whoever opens the log next takes what it finds for records. The batch's
	// caller already has its error, so a disk that still refuses does not keep
	// the store open.
	_ = s.takeBackRefusedLocked()
	if err := s.f.Close(); err != nil {
		return fmt.Errorf("delegatestore: close %s: %w", s.path, err)
	}
	return nil
}

func (s *Store) initializeOrRecover() error {
	info, err := s.f.Stat()
	if err != nil {
		return fmt.Errorf("delegatestore: stat %s: %w", s.path, err)
	}
	if info.Size() == 0 {
		return s.writeVersionHeader()
	}

	raw, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("delegatestore: read %s: %w", s.path, err)
	}
	committed := raw
	recoverOffset := int64(-1)
	if raw[len(raw)-1] != '\n' {
		lastNewline := bytes.LastIndexByte(raw, '\n')
		if lastNewline < 0 {
			// A file with no newline at all can only be the initial version
			// header write torn by a crash before its sync: every later append
			// lands after a terminated header line. No committed events can
			// exist, so truncating to zero and rewriting the header is lossless.
			if err := s.ops.truncate(s.f, 0); err != nil {
				return fmt.Errorf("delegatestore: truncate torn version header: %w", err)
			}
			return s.writeVersionHeader()
		}
		committed = raw[:lastNewline+1]
		recoverOffset = int64(lastNewline + 1)
	}
	events, err := decodeLog(committed, false)
	if err != nil {
		return err
	}
	if _, err := Fold(events); err != nil {
		return fmt.Errorf("delegatestore: fold: %w", err)
	}
	if recoverOffset >= 0 {
		if err := s.ops.truncate(s.f, recoverOffset); err != nil {
			return fmt.Errorf("delegatestore: truncate unterminated trailing batch: %w", err)
		}
		if err := s.ops.sync(s.f); err != nil {
			return fmt.Errorf("delegatestore: sync trailing-batch recovery: %w", err)
		}
	}
	if _, err := s.f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("delegatestore: seek end: %w", err)
	}
	if len(events) > 0 {
		s.seq = events[len(events)-1].Seq
	}
	return nil
}

// writeVersionHeader writes and syncs a fresh version header and the log's
// name, which is new or was never confirmed when the log is empty. Callers must
// ensure the file is empty with its offset at zero.
func (s *Store) writeVersionHeader() error {
	header, err := json.Marshal(versionRecord{Version: CurrentVersion})
	if err != nil {
		return fmt.Errorf("delegatestore: marshal version header: %w", err)
	}
	header = append(header, '\n')
	n, err := s.ops.write(s.f, header)
	if err == nil && n != len(header) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("delegatestore: write version header: %w", err)
	}
	if err := s.ops.sync(s.f); err != nil {
		return fmt.Errorf("delegatestore: sync version header: %w", err)
	}
	if err := fsatomic.SyncDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("delegatestore: sync log name: %w", err)
	}
	return nil
}

// rollbackLocked takes back record, which failed with operationErr after some
// part of it was written at offset.
func (s *Store) rollbackLocked(offset int64, record []byte, operationErr error) error {
	if err := s.truncateLocked(offset); err != nil {
		s.refused = &refusedBatch{durable: offset, record: record}
		return fmt.Errorf("delegatestore: append failed and rollback failed: %w", errors.Join(operationErr, err))
	}
	return operationErr
}

// truncateLocked makes offset the durable end of the log.
func (s *Store) truncateLocked(offset int64) error {
	if err := s.ops.truncate(s.f, offset); err != nil {
		return fmt.Errorf("delegatestore: rollback truncate: %w", err)
	}
	if _, err := s.f.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("delegatestore: rollback seek: %w", err)
	}
	if err := s.ops.sync(s.f); err != nil {
		return fmt.Errorf("delegatestore: rollback sync: %w", err)
	}
	return nil
}

// takeBackRefusedLocked repeats the rollback the disk refused, if one is owed,
// and returns the disk's error while it cannot be done.
func (s *Store) takeBackRefusedLocked() error {
	if s.refused == nil {
		return nil
	}
	durable, record := s.refused.durable, s.refused.record
	info, err := s.f.Stat()
	if err != nil {
		return fmt.Errorf("delegatestore: measure the refused batch: %w", err)
	}
	if info.Size() > durable {
		// One byte more than the batch wrote is enough to tell it from what
		// another writer left.
		left := make([]byte, min(info.Size()-durable, int64(len(record))+1))
		if _, err := io.ReadFull(io.NewSectionReader(s.f, durable, int64(len(left))), left); err != nil {
			return fmt.Errorf("delegatestore: read the refused batch: %w", err)
		}
		if !bytes.HasPrefix(record, left) {
			return fmt.Errorf("delegatestore: another writer changed %s after a refused batch", s.path)
		}
	}
	// A log cut below its durable end must not be padded back to it.
	if err := s.truncateLocked(min(info.Size(), durable)); err != nil {
		return fmt.Errorf("delegatestore: take back the refused batch: %w", err)
	}
	s.refused = nil
	return nil
}

// ensureUsableLocked reports why the log cannot be used: the store is closed,
// or the disk still refuses to take its last batch back.
func (s *Store) ensureUsableLocked() error {
	if s.closed {
		return ErrStoreClosed
	}
	if s.f == nil {
		return errors.New("delegatestore: store has no file")
	}
	return s.takeBackRefusedLocked()
}

// RefuseSyncsForTesting makes the disk refuse with err to sync the log, so that
// an append and its rollback fail together, until restore runs. Nothing outside
// this package can make a rollback fail otherwise.
func (s *Store) RefuseSyncsForTesting(err error) (restore func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.ops.sync
	s.ops.sync = func(*os.File) error { return err }
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.ops.sync = previous
	}
}

func defaultFileOps() fileOps {
	return fileOps{
		write:    func(file *os.File, data []byte) (int, error) { return file.Write(data) },
		sync:     func(file *os.File) error { return file.Sync() },
		truncate: func(file *os.File, size int64) error { return file.Truncate(size) },
	}
}

// decodeLog decodes a whole, in-memory version-header-plus-batch-lines log.
// It has exactly one caller-facing shape: Store.Load/Store.Open's own
// buffer, never a context or an event ceiling — ScanEvents (read_events.go)
// is the actual context-aware, bounded read path, and does its own inline,
// line-by-line decoding rather than calling this. decodeLog takes no
// ctx/maxEvents parameters: its only caller always hands it a fully
// buffered, already-read log with no cancellation point or event-count
// boundary to enforce, so bounding parameters here would carry dead
// branches nothing exercises.
func decodeLog(raw []byte, tolerateUnterminatedTail bool) ([]Event, error) {
	if len(raw) == 0 {
		return nil, errors.New("delegatestore: missing version header")
	}
	if raw[len(raw)-1] != '\n' {
		if !tolerateUnterminatedTail {
			return nil, errors.New("delegatestore: unterminated trailing batch")
		}
		lastNewline := bytes.LastIndexByte(raw, '\n')
		if lastNewline < 0 {
			return nil, errors.New("delegatestore: unterminated version header")
		}
		raw = raw[:lastNewline+1]
	}
	lines := bytes.Split(raw, []byte{'\n'})
	lines = lines[:len(lines)-1]
	if len(lines) == 0 {
		return nil, errors.New("delegatestore: missing version header")
	}
	var header versionRecord
	if err := decodeJSONLine(lines[0], &header); err != nil {
		return nil, fmt.Errorf("delegatestore: decode version header: %w", err)
	}
	if header.Version != CurrentVersion {
		return nil, fmt.Errorf("delegatestore: unsupported version %d", header.Version)
	}

	var events []Event
	for i, line := range lines[1:] {
		var batch batchRecord
		if err := decodeJSONLine(line, &batch); err != nil {
			return nil, fmt.Errorf("delegatestore: decode batch line %d: %w", i+2, err)
		}
		if len(batch.Events) == 0 {
			return nil, fmt.Errorf("delegatestore: batch line %d has no events", i+2)
		}
		events = append(events, batch.Events...)
	}
	return events, nil
}

func decodeJSONLine(line []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func cloneEvents(events []Event) []Event {
	clones := make([]Event, len(events))
	for i := range events {
		cloneEventInto(&clones[i], &events[i])
	}
	return clones
}

func cloneEvent(event Event) Event {
	var clone Event
	cloneEventInto(&clone, &event)
	return clone
}

// cloneEventInto replaces dst with a deep copy of src. Callers that already own
// both values pass their addresses, so the journal read and write paths do not
// allocate a fresh Event for each cloned event.
func cloneEventInto(dst, src *Event) {
	*dst = *src
	for _, spec := range eventKindSpecs {
		spec.clone(dst, src)
	}
}
