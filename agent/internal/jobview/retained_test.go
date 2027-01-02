package jobview

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// TestLocalJobEnvelopeStatus covers the EnvelopeStatus function
// for both terminal and running/nil cases.
func TestLocalJobEnvelopeStatus(t *testing.T) {
	t.Parallel()
	if got := EnvelopeStatus(nil); got != "running" {
		t.Fatalf("nil record: got %q, want running", got)
	}
	rec := &jobstore.JobRecord{Status: jobstore.StatusRunning}
	if got := EnvelopeStatus(rec); got != "running" {
		t.Fatalf("running record: got %q, want running", got)
	}
	rec.Status = jobstore.StatusCompleted
	if got := EnvelopeStatus(rec); got != "terminal" {
		t.Fatalf("terminal record: got %q, want terminal", got)
	}
}

// TestValidateLocalJobRetainedTotal covers validateLocalJobRetainedTotal
// for nil, non-terminal, terminal-match, and terminal-mismatch.
func TestValidateLocalJobRetainedTotal(t *testing.T) {
	t.Parallel()
	// nil record: no error.
	if err := validateLocalJobRetainedTotal(RetainedTarget{}, 100); err != nil {
		t.Fatalf("nil record: unexpected error %v", err)
	}
	// non-terminal: no error.
	rec := &jobstore.JobRecord{Status: jobstore.StatusRunning, OutputBytes: 50}
	target := RetainedTarget{JobID: "job1", Record: rec}
	if err := validateLocalJobRetainedTotal(target, 100); err != nil {
		t.Fatalf("non-terminal: unexpected error %v", err)
	}
	// terminal match: no error.
	rec.Status = jobstore.StatusCompleted
	rec.OutputBytes = 100
	if err := validateLocalJobRetainedTotal(target, 100); err != nil {
		t.Fatalf("terminal match: unexpected error %v", err)
	}
	// terminal mismatch: error.
	rec.OutputBytes = 99
	if err := validateLocalJobRetainedTotal(target, 100); err == nil {
		t.Fatal("terminal mismatch: expected error")
	}
}

// TestLocalJobRetainedErrorHelpers covers the three error constructor helpers.
func TestLocalJobRetainedErrorHelpers(t *testing.T) {
	t.Parallel()
	if got := localJobRetainedMissingError("job1"); got == nil || got.Error() == "" {
		t.Fatal("missing error should be non-empty")
	}
	if got := localJobRetainedUnreadableError("job1"); got == nil || got.Error() == "" {
		t.Fatal("unreadable error should be non-empty")
	}
	if got := localJobRetainedChangedError("job1"); got == nil || got.Error() == "" {
		t.Fatal("changed error should be non-empty")
	}
}

// TestLocalJobRetainedReadError covers all switch cases in
// localJobRetainedReadError.
func TestLocalJobRetainedReadError(t *testing.T) {
	t.Parallel()
	target := RetainedTarget{JobID: "job1", Record: &jobstore.JobRecord{Status: jobstore.StatusCompleted}}
	snap := jobstore.OutputWindowSnapshot{RetainedStart: 10, TotalBytes: 100}

	cases := []struct {
		name string
		err  error
	}{
		{"pruned", jobstore.ErrOutputPruned},
		{"invalid_offset", jobstore.ErrInvalidOffset},
		{"changed", jobstore.ErrOutputChangedDuringRead},
		{"not_exist", os.ErrNotExist},
		{"default", errors.New("some other error")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := localJobRetainedReadError(target, 5, snap, tc.err)
			if got == nil {
				t.Fatal("expected non-nil error")
			}
		})
	}
}

func TestReadLocalJobRetainedMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Success: running job (no terminal byte validation).
	target := RetainedTarget{
		JobID:      "job_ok",
		OutputPath: outputPath,
		Record:     &jobstore.JobRecord{Status: jobstore.StatusRunning},
	}
	snap, err := target.ReadMetadata()
	if err != nil {
		t.Fatalf("success: unexpected error %v", err)
	}
	if snap.TotalBytes != 11 {
		t.Fatalf("totalBytes = %d, want 11", snap.TotalBytes)
	}

	// Not-exist: missing file.
	target = RetainedTarget{JobID: "job_missing", OutputPath: filepath.Join(dir, "nope.log")}
	_, err = target.ReadMetadata()
	if err == nil {
		t.Fatal("not-exist: expected error")
	}
	if err.Error() == "" {
		t.Fatalf("not-exist: error should have text, got %v", err)
	}

	// Terminal mismatch: terminal record with wrong output bytes.
	target = RetainedTarget{
		JobID:      "job_mismatch",
		OutputPath: outputPath,
		Record:     &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 999},
	}
	_, err = target.ReadMetadata()
	if err == nil {
		t.Fatal("terminal mismatch: expected error")
	}

	// Unreadable: output path that causes a read error.
	// Use a path with a null byte which causes stat to fail.
	target = RetainedTarget{
		JobID:      "job_bad",
		OutputPath: filepath.Join(dir, "bad\x00name"), //nolint:gocritic // test needs null byte in path
		Record:     &jobstore.JobRecord{Status: jobstore.StatusRunning},
	}
	_, err = target.ReadMetadata()
	if err == nil {
		t.Fatal("bad path: expected error")
	}
}

// TestLocalJobSearchSource_ReadWindow covers the ReadWindow method error paths
// (success, pruned, invalid-offset, and validation failure).
func TestLocalJobSearchSource_ReadWindow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Success with running job.
	src := RetainedTarget{
		JobID:      "job1",
		OutputPath: outputPath,
		Record:     &jobstore.JobRecord{Status: jobstore.StatusRunning},
	}
	snap, err := src.ReadWindow(0, 5)
	if err != nil {
		t.Fatalf("success: unexpected error %v", err)
	}
	if snap.TotalBytes != 5 {
		t.Fatalf("totalBytes = %d, want 5", snap.TotalBytes)
	}

	// Error: missing file.
	src = RetainedTarget{
		JobID:      "job2",
		OutputPath: filepath.Join(dir, "missing.log"),
	}
	_, err = src.ReadWindow(0, 5)
	if err == nil {
		t.Fatal("missing file: expected error")
	}

	// Validation failure: terminal record with mismatch.
	src = RetainedTarget{
		JobID:      "job3",
		OutputPath: outputPath,
		Record:     &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 999},
	}
	_, err = src.ReadWindow(0, 5)
	if err == nil {
		t.Fatal("terminal mismatch: expected error")
	}
}

// TestReadLocalJobSnapshot_MissingOutput covers the not-exist error path
// in ReadLocalSnapshot.
func TestReadLocalJobSnapshot_MissingOutput(t *testing.T) {
	t.Parallel()
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, flat, owner, jobID, "/nonexistent/path.log", "", false)
	derivedOutputPath := filepath.Join(schema.SessionWorkDir(flat, owner), "jobs", jobID+".log")
	if err := os.Remove(derivedOutputPath); err != nil {
		t.Fatal(err)
	}

	_, err := ReadLocalSnapshot(flat, jobID, 1024)
	if err == nil {
		t.Fatal("expected error for missing output")
	}
}

func TestReadLocalJobSnapshotIgnoresPersistedAbsoluteOutputPath(t *testing.T) {
	t.Parallel()
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	decoy := filepath.Join(t.TempDir(), "decoy.log")
	if err := os.WriteFile(decoy, []byte("DECOY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	jobtest.Seed(t, flat, owner, jobID, decoy, "REAL\n", true)

	snapshot, err := ReadLocalSnapshot(flat, jobID, 1024)
	if err != nil {
		t.Fatalf("read local snapshot: %v", err)
	}
	if snapshot.Content != "REAL\n" || strings.Contains(snapshot.Content, "DECOY") {
		t.Fatalf("snapshot content = %q, want derived output", snapshot.Content)
	}
	if snapshot.TotalBytes != 5 || snapshot.DroppedBytes != 0 || snapshot.Record.JobID != jobID {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

func TestReadLocalJobSnapshotRejectsTerminalByteMismatch(t *testing.T) {
	t.Parallel()
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.SeedRecord(t, flat, owner, jobID, "/decoy", "bytes\n", 8<<20, true, 99, nil)

	_, err := ReadLocalSnapshot(flat, jobID, 1024)
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("terminal byte mismatch error = %v", err)
	}
}

func TestReadLocalJobSnapshotReportsRetainedMetadata(t *testing.T) {
	t.Parallel()
	flat := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	const output = "DROP_ME:RETAINED"
	jobtest.SeedRecord(t, flat, owner, jobID, "/decoy", output, int64(len("RETAINED")), true, int64(len(output)), nil)

	snapshot, err := ReadLocalSnapshot(flat, jobID, 1024)
	if err != nil {
		t.Fatalf("read retained snapshot: %v", err)
	}
	if snapshot.Content != "RETAINED" || snapshot.TotalBytes != 16 || snapshot.DroppedBytes != 8 || !snapshot.Truncated {
		t.Fatalf("snapshot = %+v, want retained tail with lifetime metadata", snapshot)
	}
}

func TestReadLocalJobSnapshot_ChangedDuringRead(t *testing.T) {
	checkRetainedReadFailure(t, jobstore.ErrOutputChangedDuringRead, "output_changed_during_read")
}

func TestReadLocalJobSnapshot_NotExist(t *testing.T) {
	checkRetainedReadFailure(t, os.ErrNotExist, "output_unavailable")
}

func TestReadLocalJobSnapshot_GenericError(t *testing.T) {
	t.Run("open failure", func(t *testing.T) {
		checkRetainedReadFailure(t, &os.PathError{Op: "open", Path: "/sentinel/job.log", Err: os.ErrPermission}, "output_unavailable")
	})
	t.Run("read failure", func(t *testing.T) {
		checkRetainedReadFailure(t, &os.PathError{Op: "read", Path: "/sentinel/job.log", Err: io.ErrUnexpectedEOF}, "output_unavailable")
	})
}

func checkRetainedReadFailure(t *testing.T, cause error, code string) {
	t.Helper()
	bucket := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, bucket, owner, jobID, "/decoy", "bytes", true)
	target, err := LocateRetainedTarget(bucket, jobID)
	if err != nil {
		t.Fatal(err)
	}
	open := openJobOutputFile
	t.Cleanup(func() { openJobOutputFile = open })
	openJobOutputFile = func(string) (*os.File, error) { return nil, cause }
	_, snapshotErr := ReadLocalSnapshot(bucket, jobID, 1024)
	_, metadataErr := target.ReadMetadata()
	_, windowErr := target.ReadWindow(0, 1024)
	for op, err := range map[string]error{"snapshot": snapshotErr, "metadata": metadataErr, "window": windowErr} {
		if err == nil || !strings.HasPrefix(err.Error(), code+":") || !strings.Contains(err.Error(), jobID) || strings.Contains(err.Error(), "/") {
			t.Errorf("%s: want path-free %s for %s, got %v", op, code, jobID, err)
		}
	}
}

func TestLocalJobRetainedReadsRefusePostLocateLeafSwap(t *testing.T) {
	for _, replacement := range []string{"symlink", "fifo", "directory"} {
		for _, reader := range []string{"metadata", "window"} {
			t.Run(replacement+"/"+reader, func(t *testing.T) {
				bucket := jobtest.Bucket(t, t.TempDir(), jobtest.CurrentProject)
				owner := identifier.MustNewSessionID()
				jobID := identifier.MustNewJobID(owner)
				jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "ORIGINAL\n", false)

				target, err := LocateRetainedTarget(bucket, jobID)
				if err != nil {
					t.Fatalf("locate retained target: %v", err)
				}
				if err := os.Remove(target.OutputPath); err != nil {
					t.Fatalf("remove located output: %v", err)
				}
				switch replacement {
				case "symlink":
					swapped := filepath.Join(filepath.Dir(target.OutputPath), "swapped.log")
					writeAttackerOutputFixture(t, swapped, "SWAPPED CONTENT\n")
					copyOutputMetadata(t, swapped, target.OutputPath)
					if err := os.Symlink(swapped, target.OutputPath); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				case "fifo":
					if _, err := exec.LookPath("mkfifo"); err != nil {
						t.Skip("mkfifo unavailable")
					}
					metadataSource := filepath.Join(filepath.Dir(target.OutputPath), "fifo-metadata-source.log")
					writeAttackerOutputFixture(t, metadataSource, "")
					copyOutputMetadata(t, metadataSource, target.OutputPath)
					if out, err := exec.Command("mkfifo", target.OutputPath).CombinedOutput(); err != nil {
						t.Skipf("mkfifo unavailable: %v (%s)", err, out)
					}
				case "directory":
					if err := os.Mkdir(target.OutputPath, 0o700); err != nil {
						t.Fatalf("create swapped directory: %v", err)
					}
				}

				type result struct {
					content []byte
					err     error
				}
				done := make(chan result, 1)
				go func() {
					if reader == "metadata" {
						got, err := target.ReadMetadata()
						done <- result{content: got.Content, err: err}
						return
					}
					got, err := (target).ReadWindow(0, 1024)
					done <- result{content: got.Content, err: err}
				}()

				select {
				case got := <-done:
					if got.err == nil {
						t.Fatalf("post-locate %s swap was read: %q", replacement, got.content)
					}
					if strings.Contains(string(got.content), "SWAPPED") {
						t.Fatalf("read swapped content: %q (error %v)", got.content, got.err)
					}
					if !strings.Contains(got.err.Error(), "output_unavailable") {
						t.Fatalf("error = %v, want output_unavailable refusal", got.err)
					}
				case <-time.After(3 * time.Second):
					if replacement == "fifo" {
						unblock, err := os.OpenFile(target.OutputPath, os.O_RDWR, 0)
						if err == nil {
							_ = unblock.Close()
						}
					}
					t.Fatal("retained read blocked after post-locate leaf swap")
				}
			})
		}
	}
}

func TestLocalJobRetainedReadsRefusePostLocateIntermediateSymlinkSwap(t *testing.T) {
	for _, reader := range []string{"metadata", "window"} {
		t.Run(reader, func(t *testing.T) {
			bucket := jobtest.Bucket(t, t.TempDir(), jobtest.CurrentProject)
			owner := identifier.MustNewSessionID()
			jobID := identifier.MustNewJobID(owner)
			jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "ORIGINAL\n", false)

			target, err := LocateRetainedTarget(bucket, jobID)
			if err != nil {
				t.Fatalf("locate retained target: %v", err)
			}
			attackerJobs := filepath.Join(t.TempDir(), "jobs")
			if err := os.MkdirAll(attackerJobs, 0o700); err != nil {
				t.Fatalf("create attacker jobs dir: %v", err)
			}
			writeAttackerOutputFixture(t, filepath.Join(attackerJobs, filepath.Base(target.OutputPath)), "FAKE INTERMEDIATE CONTENT\n")

			jobsDir := filepath.Dir(target.OutputPath)
			if err := os.Rename(jobsDir, jobsDir+".honest"); err != nil {
				t.Fatalf("move honest jobs dir: %v", err)
			}
			if err := os.Symlink(attackerJobs, jobsDir); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}

			type result struct {
				content []byte
				err     error
			}
			done := make(chan result, 1)
			go func() {
				if reader == "metadata" {
					got, err := target.ReadMetadata()
					done <- result{content: got.Content, err: err}
					return
				}
				got, err := (target).ReadWindow(0, 1024)
				done <- result{content: got.Content, err: err}
			}()

			select {
			case got := <-done:
				if got.err == nil {
					t.Fatalf("post-locate intermediate symlink swap was read: %q", got.content)
				}
				if strings.Contains(string(got.content), "FAKE INTERMEDIATE") {
					t.Fatalf("read fake intermediate content: %q (error %v)", got.content, got.err)
				}
				if !strings.Contains(got.err.Error(), "output_unavailable") {
					t.Fatalf("error = %v, want output_unavailable refusal", got.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("retained read blocked after post-locate intermediate symlink swap")
			}
		})
	}
}

func writeAttackerOutputFixture(t *testing.T, path, content string) {
	t.Helper()
	output, err := jobstore.OpenOutputNoSync(path, 1024)
	if err != nil {
		t.Fatalf("open attacker output fixture: %v", err)
	}
	if content != "" {
		if _, err := output.Append([]byte(content)); err != nil {
			_ = output.Close()
			t.Fatalf("append attacker output fixture: %v", err)
		}
	}
	if err := output.Close(); err != nil {
		t.Fatalf("close attacker output fixture: %v", err)
	}
}

func copyOutputMetadata(t *testing.T, sourceOutputPath, destinationOutputPath string) {
	t.Helper()
	metadata, err := os.ReadFile(sourceOutputPath + ".meta.json")
	if err != nil {
		t.Fatalf("read attacker output metadata: %v", err)
	}
	if err := os.WriteFile(destinationOutputPath+".meta.json", metadata, 0o600); err != nil {
		t.Fatalf("replace output metadata: %v", err)
	}
}

func TestReadLocalJobSnapshotUsesOutputReadSeam(t *testing.T) {
	bucket := jobtest.Bucket(t, t.TempDir(), jobtest.CurrentProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	jobtest.Seed(t, bucket, owner, jobID, "/dev/null", "original\n", false)
	open := openJobOutputFile
	t.Cleanup(func() { openJobOutputFile = open })
	var opened string
	openJobOutputFile = func(path string) (*os.File, error) {
		opened = path
		return open(path)
	}
	got, err := ReadLocalSnapshot(bucket, jobID, 4)
	if err != nil {
		t.Fatal(err)
	}
	if opened != filepath.Join(schema.SessionWorkDir(bucket, owner), "jobs", jobID+".log") || got.Content != "nal\n" || !got.Truncated || got.TotalBytes != 9 {
		t.Fatalf("opened %q, snapshot=%+v", opened, got)
	}
}
