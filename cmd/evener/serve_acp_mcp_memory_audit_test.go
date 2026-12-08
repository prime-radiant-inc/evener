package main

import (
	"os"
	"path/filepath"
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
