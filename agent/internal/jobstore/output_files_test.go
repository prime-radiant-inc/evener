package jobstore

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/spf13/afero"
)

// TestOutputRetainedStartReportsPrunedPrefix pins RetainedStart: after the cap
// evicts the head, it reports the lifetime offset of the first retained byte.
func TestOutputRetainedStartReportsPrunedPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutput(path, 6)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, "abcdef")
	appendOutput(t, o, "ghij")
	if got := o.RetainedStart(); got != 4 {
		t.Fatalf("RetainedStart = %d, want 4 evicted head bytes", got)
	}
}

// TestRemoveOutputArtifactsIsIdempotent pins RemoveOutputArtifacts: it deletes
// the log and its metadata sidecar, and a second call over the now-missing
// artifacts is a clean no-op.
func TestRemoveOutputArtifactsIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutput(path, 1<<20)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, "some output\n")
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := os.Stat(outputMetaPath(path)); err != nil {
		t.Fatalf("expected metadata sidecar present: %v", err)
	}

	if err := RemoveOutputArtifacts(path); err != nil {
		t.Fatalf("RemoveOutputArtifacts: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("log stat after remove = %v, want removed", err)
	}
	if _, err := os.Stat(outputMetaPath(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("metadata stat after remove = %v, want removed", err)
	}

	if err := RemoveOutputArtifacts(path); err != nil {
		t.Fatalf("second RemoveOutputArtifacts over missing artifacts = %v, want nil", err)
	}
}

// TestOutputReadsFailAfterUnderlyingFileRemoved pins the stat/open error arms of
// Tail, Head, and Grep: once the backing file is unlinked, each read surfaces
// the filesystem error rather than returning stale bytes.
func TestOutputReadsFailAfterUnderlyingFileRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	o, err := OpenOutput(path, 1<<20)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, "abc\n")
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove backing file: %v", err)
	}

	if _, _, _, err := o.Tail(1024); err == nil {
		t.Fatal("Tail after file removal succeeded, want stat error")
	}
	if _, _, _, err := o.Head(1024); err == nil {
		t.Fatal("Head after file removal succeeded, want stat error")
	}
	if _, err := o.Grep(regexp.MustCompile(`abc`), 1024); err == nil {
		t.Fatal("Grep after file removal succeeded, want open error")
	}
}

// TestOutputFileStatsMissingFileErrors pins the stat-failure arm of the closed
// forensic stats helper.
func TestOutputFileStatsMissingFileErrors(t *testing.T) {
	if _, _, err := OutputFileStats(filepath.Join(t.TempDir(), "nope.log")); err == nil {
		t.Fatal("OutputFileStats on missing file succeeded, want stat error")
	}
}

// TestOutputMetaRejectsNegativeRetainedStart pins the metadata sanity arm: a
// sidecar claiming a negative retained-start is rejected as a mismatch, not
// used to compute a bogus lifetime length.
func TestOutputMetaRejectsNegativeRetainedStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job_A.log")
	if err := os.WriteFile(path, []byte("abc"), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     3,
		RetainedStart:  -1,
		RetainedSHA256: outputBytesSHA256([]byte("abc")),
	}); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	if _, _, err := OutputFileStats(path); err == nil {
		t.Fatal("OutputFileStats with negative retained_start succeeded, want mismatch")
	}
}

// TestWriteOutputMetaFileEmptyPathNoop pins the empty-path fast return of the
// metadata writer: no path means no metadata to persist.
func TestWriteOutputMetaFileEmptyPathNoop(t *testing.T) {
	if err := writeOutputMetaFileFs(afero.NewMemMapFs(), "", outputMeta{TotalBytes: 1}); err != nil {
		t.Fatalf("writeOutputMetaFileFs empty path = %v, want nil", err)
	}
}
