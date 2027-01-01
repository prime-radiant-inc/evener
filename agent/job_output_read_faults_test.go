package agent

import (
	"errors"
	"os"
	"path/filepath"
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
