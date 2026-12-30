package jobstore

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/spf13/afero"
)

// Opening, reading and closing a log report what the filesystem reported.

func TestOpenOutputSurfacesStatFailure(t *testing.T) {
	errStat := errors.New("stat failed")
	if _, err := openOutputFsNoSync(badWriteFs{Fs: afero.NewMemMapFs(), statErr: errStat}, outputFaultPath, 0); !errors.Is(err, errStat) {
		t.Fatalf("openOutputFsNoSync = %v, want the stat error", err)
	}
}

func TestOpenStoreSurfacesStatFailure(t *testing.T) {
	errStat := errors.New("stat failed")
	if _, err := openFs(badWriteFs{Fs: afero.NewMemMapFs(), statErr: errStat}, "/jobs.jsonl"); !errors.Is(err, errStat) {
		t.Fatalf("openFs = %v, want the stat error", err)
	}
}

func TestOpenNoSyncSurfacesUnopenablePath(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("a file, not a directory"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	if _, err := OpenNoSync(filepath.Join(blocker, "jobs.jsonl")); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("OpenNoSync under a file = %v, want ENOTDIR", err)
	}
}

func TestStoreCloseSurfacesCloseFailure(t *testing.T) {
	s := openMemStore(t)
	errClose := errors.New("close failed")
	s.f = &badWriteFile{File: s.f, closeErr: errClose}
	if err := s.Close(); !errors.Is(err, errClose) {
		t.Fatalf("Close = %v, want the close error", err)
	}
}

func TestStoreReadSurfacesCloseFailure(t *testing.T) {
	s := openMemStore(t)
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	errClose := errors.New("close failed")
	s.fs = badWriteFs{Fs: s.fs, closeErr: errClose}
	// Force a read of the journal rather than an answer from the cursor.
	s.resetCursorLocked()
	if _, err := s.LoadEvents(); !errors.Is(err, errClose) {
		t.Fatalf("LoadEvents = %v, want the close error", err)
	}
}

func TestRemoveOutputArtifactsSurfacesFailure(t *testing.T) {
	nonEmpty := filepath.Join(t.TempDir(), "job.log")
	if err := os.MkdirAll(nonEmpty, 0o755); err != nil {
		t.Fatalf("make directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "child"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed child: %v", err)
	}
	if err := RemoveOutputArtifacts(nonEmpty); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("RemoveOutputArtifacts over a non-empty directory = %v, want ENOTEMPTY", err)
	}
}

func TestReadEventsSurfacesReadFailure(t *testing.T) {
	if _, err := ReadEvents(t.TempDir()); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("ReadEvents of a directory = %v, want EISDIR", err)
	}
}
