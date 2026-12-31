package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// faultTestHeader returns a minimal valid header. newWriterFS overwrites Kind and
// FormatVersion, so those are left unset here.
func faultTestHeader() Header {
	return Header{
		SessionID: "fault-cov",
		CreatedAt: time.Unix(0, 0).UTC(),
		ProfileID: "openai",
		Model:     "gpt-5.5",
	}
}

// faultPlan builds a 128-byte fault plan that trips faults on exactly the
// listed filesystem operation indices and lets every other op succeed. Plan
// byte 0x01 (1 % 4 != 0) means "no fault"; 0x00 (0 % 4 == 0) means "fault",
// drawing injectable[0] == fault.ErrInjected.
func faultPlan(ops ...int) []byte {
	plan := bytes.Repeat([]byte{0x01}, 128)
	for _, op := range ops {
		plan[op] = 0x00
	}
	return plan
}

// readEntries strictly reads a whole transcript from fs: the header must
// decode, every complete line must be a valid entry, and an unterminated tail
// is a failure, not something to skip.
func readEntries(t *testing.T, fs afero.Fs, path string) []Entry {
	t.Helper()
	f, err := fs.Open(path)
	if err != nil {
		t.Fatalf("open transcript %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	entries := make([]Entry, 0)
	result, err := Scan(context.Background(), f, DefaultMaxLineBytes, func(_ []byte, entry Entry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		t.Fatalf("scan transcript %s: %v", path, err)
	}
	if result.TornTail {
		t.Fatalf("transcript %s ends with an unterminated final line", path)
	}
	return entries
}

func newSharedFileTranscript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriterNoSync(path, sharedFileHeader)
	if err != nil {
		t.Fatalf("NewWriterNoSync: %v", err)
	}
	if _, err := w.Record(steeringTurn("before resume"), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("seed append: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close seed writer: %v", err)
	}
	return path
}

func steeringTurn(text string) schema.Turn {
	return schema.NewTurn(schema.TurnSteering, llm.User(text))
}

func toolResultTurn(results ...llm.ToolResultData) schema.Turn {
	parts := make([]llm.ContentPart, 0, len(results))
	for i := range results {
		parts = append(parts, llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &results[i]})
	}
	return schema.Turn{Message: llm.Message{Content: parts}}
}

func newRecordWriter(t *testing.T) (*Writer, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	w, err := NewWriterNoSync(path, sharedFileHeader)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w, path
}

func corpusLine(t *testing.T, seq int, turn schema.Turn) string {
	t.Helper()
	encoded, err := json.Marshal(Entry{Kind: "entry", MachineryFlagged: true, Seq: seq, Turn: turn})
	if err != nil {
		t.Fatalf("marshal corpus entry: %v", err)
	}
	return string(encoded) + "\n"
}

// partialWriteFS fails one Write after letting it transfer a chosen number of
// bytes, and can fail the rollback truncate that answers it. The two together
// are the shape no rollback can undo: bytes at the tail that are not a record.
type partialWriteFS struct {
	afero.Fs
	file *partialWriteFile
}

func (fs *partialWriteFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	fs.file = &partialWriteFile{File: file}
	return fs.file, nil
}

type partialWriteFile struct {
	afero.File
	transferBeforeFailure int
	writeFailure          error
	truncateFailure       error
	syncs                 int
}

func (f *partialWriteFile) Sync() error {
	f.syncs++
	return f.File.Sync()
}

func (f *partialWriteFile) Write(p []byte) (int, error) {
	if f.writeFailure == nil {
		return f.File.Write(p)
	}
	failure := f.writeFailure
	f.writeFailure = nil
	transfer := min(f.transferBeforeFailure, len(p))
	n, err := f.File.Write(p[:transfer])
	if err != nil {
		return n, err
	}
	return n, failure
}

func (f *partialWriteFile) Truncate(size int64) error {
	if f.truncateFailure == nil {
		return f.File.Truncate(size)
	}
	failure := f.truncateFailure
	f.truncateFailure = nil
	return failure
}

// armPartialWriteFailure returns a writer whose next entry write transfers
// transferBytes and then fails, with the rollback truncate failing behind it.
func armPartialWriteFailure(t *testing.T, transferBytes int) (*Writer, *partialWriteFS) {
	t.Helper()
	fs := &partialWriteFS{Fs: afero.NewMemMapFs()}
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.TrackFailures(nil, 0)
	fs.file.transferBeforeFailure = transferBytes
	fs.file.writeFailure = errors.New("injected transcript write failure")
	fs.file.truncateFailure = errors.New("injected transcript rollback failure")
	return w, fs
}
