package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/jobstore"
)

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
