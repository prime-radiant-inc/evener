//go:build unix

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestMCPMemoryAuditWriterSyncsParentOnFirstCreation pins that the append which
// creates the audit journal syncs the journal's parent directory, and that a
// later append to the existing journal does not.
func TestMCPMemoryAuditWriterSyncsParentOnFirstCreation(t *testing.T) {
	t.Parallel()
	journal := filepath.Join(t.TempDir(), "session", mcpMemoryAuditName)
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatalf("create the session directory: %v", err)
	}
	var synced []string
	writer := newMCPMemoryAuditWriter()
	writer.syncDir = func(dir string) error {
		synced = append(synced, dir)
		return nil
	}

	if err := writer.append(journal, map[string]any{"phase": "attempt"}); err != nil {
		t.Fatalf("append the first audit record: %v", err)
	}
	if want := filepath.Dir(journal); len(synced) != 1 || synced[0] != want {
		t.Fatalf("first append synced dirs = %v, want [%s]", synced, want)
	}

	if err := writer.append(journal, map[string]any{"phase": "result"}); err != nil {
		t.Fatalf("append the second audit record: %v", err)
	}
	if len(synced) != 1 {
		t.Fatalf("second append synced dirs = %v, want only the first-creation sync", synced)
	}
}

// TestMCPMemoryAuditWriterFailsClosedOnRealDirSyncError pins the failure side
// of the first-creation tolerance: only an unsupported directory sync may be
// ignored. A real I/O error must fail the append, so a mutation never proceeds
// without a durable attempt record.
func TestMCPMemoryAuditWriterFailsClosedOnRealDirSyncError(t *testing.T) {
	t.Parallel()
	journal := filepath.Join(t.TempDir(), "session", mcpMemoryAuditName)
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatalf("create the session directory: %v", err)
	}
	writer := newMCPMemoryAuditWriter()
	writer.syncDir = func(dir string) error {
		return &fs.PathError{Op: "fsync", Path: dir, Err: syscall.EIO}
	}

	err := writer.append(journal, map[string]any{"phase": "attempt"})
	if err == nil {
		t.Fatal("first append whose directory sync fails with EIO = nil, want the sync error")
	}
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("first append error = %v, want it to match syscall.EIO", err)
	}
}

// TestMCPMemoryAuditWriterToleratesUnsupportedDirSync pins the durability
// contract's tolerance: a first-creation append whose parent sync the
// filesystem refuses to perform still succeeds, because a filesystem with no
// directory sync must not turn the journal into a hard outage. A real
// filesystem cannot be made to fail one sync of several deterministically, so
// the injected seam fails it the way the syscall arrives.
func TestMCPMemoryAuditWriterToleratesUnsupportedDirSync(t *testing.T) {
	t.Parallel()
	journal := filepath.Join(t.TempDir(), "session", mcpMemoryAuditName)
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatalf("create the session directory: %v", err)
	}
	writer := newMCPMemoryAuditWriter()
	writer.syncDir = func(dir string) error {
		return &fs.PathError{Op: "fsync", Path: dir, Err: syscall.ENOTSUP}
	}

	if err := writer.append(journal, map[string]any{"phase": "attempt"}); err != nil {
		t.Fatalf("first append on a filesystem that cannot sync directories = %v, want nil", err)
	}
	contents, err := os.ReadFile(journal)
	if err != nil {
		t.Fatalf("read the journal back: %v", err)
	}
	if len(contents) == 0 {
		t.Fatalf("journal contents are empty, want the appended attempt record")
	}
}
