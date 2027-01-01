package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
)

// journalFinishedJob records a finished shell job whose output lives at path
// and which the record says holds recordedBytes bytes of it.
func journalFinishedJob(t *testing.T, jm *jobManager, jobID, path string, recordedBytes int64) {
	t.Helper()
	started := agenttest.ClockStart()
	if err := jm.appendJobEvents([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started, OutputPath: path},
		{Kind: jobstore.EventJobFinished, TS: started, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &started, OutputBytes: recordedBytes, TerminalGen: "tg-" + jobID},
	}); err != nil {
		t.Fatal(err)
	}
}

// Every way of reading a job's output refuses to serve output the job record
// does not vouch for, and says plainly when the job or the store is gone.
func TestReadJobOutputRefusesUnreadableOrUnvouchedOutput(t *testing.T) {
	t.Parallel()
	const written = "abc"
	readers := map[string]func(*jobManager, string) (string, error){
		"tail": func(jm *jobManager, id string) (string, error) {
			content, _, _, err := jm.readOutput(id, 10)
			return content, err
		},
		"head": func(jm *jobManager, id string) (string, error) {
			content, _, _, err := jm.readOutputFromHead(id, 10)
			return content, err
		},
		"head_and_tail": func(jm *jobManager, id string) (string, error) {
			parts, err := jm.readOutputHeadTail(id, 10, 5, 5)
			return parts.Head, err
		},
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			vouched := filepath.Join(t.TempDir(), "vouched.log")
			unvouched := filepath.Join(t.TempDir(), "unvouched.log")
			for _, path := range []string{vouched, unvouched} {
				if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			journalFinishedJob(t, jm, "vouched", vouched, int64(len(written)))
			journalFinishedJob(t, jm, "unvouched", unvouched, 99)

			if got, err := read(jm, "vouched"); err != nil || got != written {
				t.Fatalf("read of a vouched job = (%q, %v), want (%q, nil)", got, err, written)
			}
			if got, err := read(jm, "unvouched"); err == nil || errors.Is(err, jobview.ErrNotFound) || got != "" {
				t.Fatalf("read of output the record does not vouch for = (%q, %v), want an error and no content", got, err)
			}
			if _, err := read(jm, "missing"); !errors.Is(err, jobview.ErrNotFound) {
				t.Fatalf("read of an unknown job = %v, want job not found", err)
			}
			if err := jm.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if _, err := read(jm, "vouched"); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("read after the store closed = %v, want ErrStoreClosed", err)
			}
		})
	}
}

// Closed job output is read through one opened regular file, never through a
// symlink planted at the output path.
func TestReadOutputRefusesASymlinkedOutputFile(t *testing.T) {
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	const jobID = "job_symlinked_output"
	target := filepath.Join(t.TempDir(), "elsewhere.log")
	if err := os.WriteFile(target, []byte("not this job's output\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, outputPath); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1, 0).UTC()
	if err := jm.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: jobtest.OwnerSessionID, VisibleToSession: jobtest.OwnerSessionID, StartedAt: &start, OutputPath: outputPath,
	}); err != nil {
		t.Fatal(err)
	}

	if content, _, _, err := jm.readOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput through a symlink = %q, nil; want an error", content)
	}
	if content, _, _, err := jm.readOutputFromHead(jobID, 1024); err == nil {
		t.Fatalf("readOutputFromHead through a symlink = %q, nil; want an error", content)
	}
}

// A finished job's output file that grew past the lifetime total its record
// pins is refused rather than served with the extra bytes.
func TestReadOutputRefusesAClosedFileThatGrewPastItsRecord(t *testing.T) {
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	const jobID = "job_grown_output"
	outputPath := writeFinishedJobWithOutput(t, jm, jobID, jobstore.JobShell, "done\n")
	f, err := os.OpenFile(outputPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("later\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if content, _, _, err := jm.readOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput of a grown closed file = %q, nil; want an error", content)
	}
	if content, _, _, err := jm.readOutputFromHead(jobID, 1024); err == nil {
		t.Fatalf("readOutputFromHead of a grown closed file = %q, nil; want an error", content)
	}
}

// TestReadOutputFromHeadLiveAndStorePaths covers readOutputFromHead
// for both the live-running path and the store-only fallback path.
func TestReadOutputFromHeadLiveAndStorePaths(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.appendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, []byte("hello world\nsecond line\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Live running path.
	content, total, truncated, err := jm.readOutputFromHead(rec.JobID, 5)
	if err != nil {
		t.Fatalf("readOutputFromHead live: %v", err)
	}
	if content != "hello" {
		t.Fatalf("content = %q, want 'hello'", content)
	}
	if total != int64(len("hello world\nsecond line\n")) {
		t.Fatalf("total = %d, want %d", total, len("hello world\nsecond line\n"))
	}
	if !truncated {
		t.Fatal("should be truncated")
	}

	// Store-only path after finalize.
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	content, total, truncated, err = jm.readOutputFromHead(rec.JobID, 100)
	if err != nil {
		t.Fatalf("readOutputFromHead store: %v", err)
	}
	if content != "hello world\nsecond line\n" {
		t.Fatalf("content = %q", content)
	}
	if truncated {
		t.Fatal("should not be truncated when reading full content")
	}
	if total != int64(len("hello world\nsecond line\n")) {
		t.Fatalf("total = %d, want %d", total, len("hello world\nsecond line\n"))
	}

	// Not found.
	_, _, _, err = jm.readOutputFromHead("job_missing", 100)
	if err == nil {
		t.Fatal("missing job should error")
	}
}

// TestReadOutputHeadTailReportsBytesDroppedByTheRetentionCap covers the dropped
// byte count the terminal excerpt reports: the same pruned count reads back from
// the live store and from the closed file, and an unpruned job reports none.
func TestReadOutputHeadTailReportsBytesDroppedByTheRetentionCap(t *testing.T) {
	t.Parallel()
	const retentionCap = 64
	jm := newTestJM(t)
	jm.createOutput = func(path string, _ int64) (*jobstore.OutputStore, error) {
		return jobstore.CreateOutputNoSync(path, retentionCap)
	}
	pruned, err := jm.createShell(createShellOpts{Command: "pruned"})
	if err != nil {
		t.Fatalf("create pruned job: %v", err)
	}
	unpruned, err := jm.createShell(createShellOpts{Command: "unpruned"})
	if err != nil {
		t.Fatalf("create unpruned job: %v", err)
	}
	payload := strings.Repeat("discard-", 24) + "retained\n"
	if _, err := jm.appendJobOutput(pruned.JobID, runningJobByID(t, jm, pruned.JobID).Output, []byte(payload)); err != nil {
		t.Fatalf("append pruned payload: %v", err)
	}
	if _, err := jm.appendJobOutput(unpruned.JobID, runningJobByID(t, jm, unpruned.JobID).Output, []byte("short\n")); err != nil {
		t.Fatalf("append unpruned payload: %v", err)
	}
	read := func(jobID string) jobview.OutputExcerpt {
		t.Helper()
		parts, err := jm.readOutputHeadTail(jobID, retentionCap, retentionCap, retentionCap)
		if err != nil {
			t.Fatalf("readOutputHeadTail(%s): %v", jobID, err)
		}
		return parts
	}

	live := read(pruned.JobID)
	if live.RetainedStart <= 0 || live.RetainedStart >= int64(len(payload)) || live.TotalBytes != int64(len(payload)) {
		t.Fatalf("live parts = %+v, want a positive dropped count inside %d total bytes", live, len(payload))
	}
	code := 0
	for _, id := range []string{pruned.JobID, unpruned.JobID} {
		if err := jm.finalize(id, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize %s: %v", id, err)
		}
	}
	if closed := read(pruned.JobID); closed.RetainedStart != live.RetainedStart || closed.TotalBytes != live.TotalBytes {
		t.Fatalf("closed parts = %+v, want the live retainedStart %d and total %d", closed, live.RetainedStart, live.TotalBytes)
	}
	if closed := read(unpruned.JobID); closed.RetainedStart != 0 {
		t.Fatalf("unpruned closed parts = %+v, want no dropped bytes", closed)
	}
}
