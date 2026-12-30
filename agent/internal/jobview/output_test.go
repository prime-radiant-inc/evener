package jobview

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func writeOutputFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.log")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	return path
}

func TestReadClosedJobOutputChecksTheRecordTotal(t *testing.T) {
	t.Parallel()
	const content = "hello world\n"
	path := writeOutputFixture(t, content)
	rec := &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 999}
	got, err := ReadClosedOutput(path, rec, 1024, false)
	if err == nil || len(got.Content) != 0 || got.TotalBytes != 0 || got.Truncated {
		t.Fatalf("mismatched OutputBytes: got %+v, %v, want an error without output", got, err)
	}
	rec.OutputBytes = int64(len(content))
	if got, err := ReadClosedOutput(path, rec, 1024, false); err != nil || got.TotalBytes != rec.OutputBytes {
		t.Fatalf("matching record: total %d, %v", got.TotalBytes, err)
	}
	running := &jobstore.JobRecord{Status: jobstore.StatusRunning, OutputBytes: 999}
	if _, err := ReadClosedOutput(path, running, 1024, false); err != nil {
		t.Fatalf("non-terminal record should skip the total check: %v", err)
	}
}

func TestCovReadClosedJobOutput(t *testing.T) {
	t.Parallel()
	const content = "line1\nline2\nline3\n"
	path := writeOutputFixture(t, content)
	if _, err := ReadClosedOutput(path, nil, -1, false); !errors.Is(err, jobstore.ErrInvalidLimit) {
		t.Fatalf("negative limit: %v, want ErrInvalidLimit", err)
	}
	if _, err := ReadClosedOutput(filepath.Join(filepath.Dir(path), "missing.log"), nil, 100, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v, want ErrNotExist", err)
	}
	rec := &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 99}
	if _, err := ReadClosedOutput(path, rec, 100, false); err == nil {
		t.Fatal("a total that disagrees with the record should be refused")
	}
	got, err := ReadClosedOutput(path, nil, 100, false)
	if err != nil || string(got.Content) != content || got.TotalBytes != int64(len(content)) || got.Truncated {
		t.Fatalf("whole read = %+v, %v; want the complete content", got, err)
	}
}

// A closed file can hold bytes older than the retention cap. The reader starts
// at the first visible lifetime offset even before compaction.
func TestClosedOutputFileReadersStartAtTheVisibleStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	out, err := jobstore.OpenOutput(path, int64(len("new-1\nnew-2\n")))
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{"old-a\nold-b\n", "new-1\nnew-2\n"} {
		if _, err := out.Append([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	total := int64(len("old-a\nold-b\nnew-1\nnew-2\n"))
	tail, err := ReadClosedOutput(path, nil, 1024, false)
	if err != nil || string(tail.Content) != "new-1\nnew-2\n" || tail.TotalBytes != total || !tail.Truncated {
		t.Fatalf("tail = %+v, %v; want the visible bytes, truncated", tail, err)
	}
	head, err := ReadClosedOutput(path, nil, 6, true)
	if err != nil || string(head.Content) != "new-1\n" || !head.Truncated {
		t.Fatalf("head = %+v, %v; want the first visible line, truncated", head, err)
	}
}
