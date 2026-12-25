// Package sessionlog provides a structured, append-only log of session actions.
// It is the shared substrate beneath the session-namer (which records advisory
// entries) and the session-log family of context strategies (which build
// compaction checkpoints from logged actions). Its only Evener dependency is the
// leaf runetrim package, so both consumers can share it without a package cycle.
package sessionlog

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/internal/runetrim"
)

// maxRecordBytes is the largest single JSONL record Append will write, and the
// reader ceiling that guarantees every record it writes can be read back. It is
// the writer/reader contract for this package: Append refuses a marshaled
// record above this bound, and loadFromDisk's scanner admits anything up to and
// including it. The bound keeps the log's established ability to carry a large
// summary (the OODA truncation path appends one at ~85 KB) while staying far
// above any realistic one-line record and far below a raw transcript, so a
// corrupt or hostile record cannot force an unbounded allocation.
const maxRecordBytes = 1 << 20 // 1 MiB

// SessionLogEntry is a structured summary of one action.
type SessionLogEntry struct {
	Kind         string   `json:"kind,omitempty"`          // optional category tag (e.g. "advisory")
	Turn         int      `json:"turn"`                    // turn index the action occurred on
	Action       string   `json:"action"`                  // tool name or "assistant"
	Summary      string   `json:"summary"`                 // one-line description of the action
	Outcome      string   `json:"outcome"`                 // "success" or "failure"
	FilesTouched []string `json:"files_touched,omitempty"` // paths created or modified
	Failures     []string `json:"failures,omitempty"`      // failure messages, when Outcome is "failure"
}

// SessionLog manages a structured, append-only log of session actions.
type SessionLog struct {
	path    string
	fs      afero.Fs
	marshal func(any) ([]byte, error)
	mu      sync.RWMutex
	entries []SessionLogEntry
}

// NewSessionLog creates a new SessionLog that persists to the given path.
// If the file exists, loads existing entries. Returns an error if an
// existing log file cannot be read.
func NewSessionLog(path string) (*SessionLog, error) {
	return newSessionLogFS(path, afero.NewOsFs())
}

// newSessionLogFS is the construction seam beneath NewSessionLog: it builds a
// SessionLog over an injected afero.Fs. Production passes afero.NewOsFs(), whose
// methods delegate directly to os, so behavior is byte-identical to using os
// calls; tests and fuzzers inject an in-memory or sandboxed filesystem so
// persistence can be exercised without touching real disk.
func newSessionLogFS(path string, fs afero.Fs) (*SessionLog, error) {
	log := &SessionLog{
		path:    path,
		fs:      fs,
		marshal: json.Marshal,
		entries: []SessionLogEntry{},
	}

	if _, err := fs.Stat(path); err == nil {
		if loadErr := log.loadFromDisk(); loadErr != nil {
			return nil, fmt.Errorf("load session log: %w", loadErr)
		}
	}

	return log, nil
}

// loadFromDisk reads entries from the log file. Malformed lines are skipped to
// tolerate partial writes; a torn final line is also skipped and the next
// append separates itself from it by inspecting the file's final byte.
func (l *SessionLog) loadFromDisk() error {
	f, err := l.fs.Open(l.path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read-only handle; close error is immaterial

	scanner := bufio.NewScanner(f)
	// bufio rejects a token of exactly the configured maximum, so the ceiling
	// sits one byte above the writer's bound: a record of exactly maxRecordBytes
	// scans back, and the framing newline is not part of the token.
	scanner.Buffer(make([]byte, 0, 64*1024), maxRecordBytes+1)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		var entry SessionLogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			// Malformed lines are skipped to tolerate partial writes
			// (e.g., crash mid-append). The scanner.Err() check below
			// catches true I/O errors.
			continue
		}
		l.entries = append(l.entries, entry)
	}

	if err := scanner.Err(); err != nil {
		return err
	}
	return nil
}

// Append appends an entry to the in-memory list and persists to disk.
func (l *SessionLog) Append(entry SessionLogEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	data, err := marshalEntry(entry, l.marshal)
	if err != nil {
		return err
	}

	// Append to in-memory list
	l.entries = append(l.entries, entry)

	// Persist to disk (append-only)
	if err := l.appendToDisk(data); err != nil {
		l.entries = l.entries[:len(l.entries)-1]
		return err
	}
	return nil
}

// AppendEntry appends one entry directly to the JSONL log at path in a single
// O_APPEND write without loading or parsing existing entries. It enforces the
// same record-size bound and torn-tail separator as SessionLog.Append.
func AppendEntry(path string, entry SessionLogEntry) error {
	data, err := marshalEntry(entry, json.Marshal)
	if err != nil {
		return err
	}
	return writeRecord(afero.NewOsFs(), path, data)
}

// writeRecord appends one marshaled entry to path. It is the single disk
// writer for SessionLog.Append and AppendEntry: it opens the file with
// O_APPEND, inspects the final byte on that handle to separate any torn tail,
// and writes one length-bounded record.
func writeRecord(fs afero.Fs, path string, data []byte) error {
	if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}
	f, err := fs.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // best-effort observability log; the write error below is what matters

	tornTail, err := fileEndsMidLine(f)
	if err != nil {
		return err
	}
	_, err = f.Write(encodeRecord(data, tornTail))
	return err
}

func marshalEntry(entry SessionLogEntry, marshal func(any) ([]byte, error)) ([]byte, error) {
	data, err := marshal(entry)
	if err != nil {
		return nil, err
	}
	if len(data) > maxRecordBytes {
		return nil, fmt.Errorf("session log record too large: %d bytes exceeds %d-byte limit", len(data), maxRecordBytes)
	}
	return data, nil
}

func encodeRecord(data []byte, tornTail bool) []byte {
	record := make([]byte, 0, len(data)+2)
	if tornTail {
		// Terminate the torn tail so the new record starts on its own line.
		// The torn bytes stay on disk as a malformed line, which load tolerates
		// — consistent with the existing skip-malformed behavior.
		record = append(record, '\n')
	}
	record = append(record, data...)
	record = append(record, '\n')
	return record
}

// fileEndsMidLine reports whether the file has bytes and its final byte is not
// a newline, the residue of an interrupted append. It reads only that byte.
func fileEndsMidLine(f afero.File) (bool, error) {
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() == 0 {
		return false, nil
	}
	if _, err := f.Seek(-1, io.SeekEnd); err != nil {
		return false, err
	}
	var last [1]byte
	if _, err := io.ReadFull(f, last[:]); err != nil {
		return false, err
	}
	return last[0] != '\n', nil
}

// appendToDisk writes one marshaled entry to the log file.
func (l *SessionLog) appendToDisk(data []byte) error {
	return writeRecord(l.fs, l.path, data)
}

// Entries returns a copy of all entries.
func (l *SessionLog) Entries() []SessionLogEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()

	// Return a copy to prevent external modification
	result := make([]SessionLogEntry, len(l.entries))
	copy(result, l.entries)
	return result
}

// EntriesRange returns entries in [start, end) range with bounds clamping.
func (l *SessionLog) EntriesRange(start, end int) []SessionLogEntry {
	l.mu.RLock()
	defer l.mu.RUnlock()

	// Clamp to valid bounds
	if start < 0 {
		start = 0
	}
	if end > len(l.entries) {
		end = len(l.entries)
	}
	if start >= end {
		return []SessionLogEntry{}
	}

	// Return a copy
	result := make([]SessionLogEntry, end-start)
	copy(result, l.entries[start:end])
	return result
}

// String returns a human-readable rendering of the log for injection into
// context, excluding advisory entries. Each entry renders as exactly one line:
// its fields are model-written, so a line break in one is flattened rather
// than starting a line of its own in the text the log is injected into.
func (l *SessionLog) String() string {
	l.mu.RLock()
	defer l.mu.RUnlock()

	if len(l.entries) == 0 {
		return ""
	}

	var sb strings.Builder
	wrote := false
	for _, entry := range l.entries {
		if entry.Kind == "advisory" {
			continue
		}
		if wrote {
			sb.WriteString("\n")
		}
		// Format: "Turn 47 [edit_file] success: Modified auth middleware..."
		fmt.Fprintf(&sb, "Turn %d [%s] %s: %s",
			entry.Turn,
			runetrim.OneLine(entry.Action),
			runetrim.OneLine(entry.Outcome),
			runetrim.OneLine(entry.Summary))
		wrote = true
	}

	return sb.String()
}

// Len returns the number of entries.
func (l *SessionLog) Len() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return len(l.entries)
}
