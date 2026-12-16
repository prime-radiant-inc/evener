//go:build linux || darwin

package acpbridge

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

// TestOpenRefusesTombstonedSessionWithIntactJournalWithoutRecreatingFiles
// arranges the deletion tombstone to appear after Open read the intact owner
// journal. Open must observe the marker under the session-meta write lock
// before recreating the session's boot counter or transcript.
func TestOpenRefusesTombstonedSessionWithIntactJournalWithoutRecreatingFiles(t *testing.T) {
	const (
		id  = "intact-tombstone-thread"
		cwd = "/work"
	)
	dir := t.TempDir()
	store, err := Open(dir, id, "pi", cwd)
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close seeded session: %v", err)
	}
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	transcriptPath := schema.SessionTranscriptPath(dir, id)
	bootPath := schema.BootGenerationPath(dir, id)
	for _, path := range []string{transcriptPath, bootPath} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	metaPath := schema.SessionMetaPath(dir, id)
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(metaPath, 0o600); err != nil {
		t.Fatalf("mkfifo meta: %v", err)
	}

	openDone := make(chan error, 1)
	go func() {
		_, err := Open(dir, id, "pi", cwd)
		openDone <- err
	}()
	type writerResult struct {
		file *os.File
		err  error
	}
	writerOpened := make(chan writerResult, 1)
	go func() {
		f, err := os.OpenFile(metaPath, os.O_WRONLY, 0)
		writerOpened <- writerResult{file: f, err: err}
	}()
	var writer *os.File
	select {
	case result := <-writerOpened:
		if result.err != nil {
			t.Fatalf("open metadata FIFO writer: %v", result.err)
		}
		writer = result.file
	case err := <-openDone:
		t.Fatalf("Open finished before reading intact journal metadata: %v", err)
	}
	// Open is now blocked reading the FIFO after its initial journal read.
	// Plant the tombstone under the session-meta write lock while Open waits
	// for that lock, then let the journal read finish.
	if err := schema.WithSessionMetaWriteLock(dir, id, func() error {
		if err := os.Remove(metaPath); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(schema.SessionsDir(dir), id+schema.SessionMetaTombstoneSuffix), nil, 0o600); err != nil {
			return err
		}
		if _, err := writer.Write(metaJSON); err != nil {
			return err
		}
		return writer.Close()
	}); err != nil {
		t.Fatalf("plant tombstone under meta write lock: %v", err)
	}

	if err := <-openDone; !errors.Is(err, schema.ErrSessionDeleted) {
		t.Fatalf("Open with intact journal after tombstone = %v, want ErrSessionDeleted", err)
	}
	if _, err := os.Stat(bootPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open recreated boot counter under tombstone: %v", err)
	}
	if _, err := os.Stat(transcriptPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open recreated transcript under tombstone: %v", err)
	}
}
