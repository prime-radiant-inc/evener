package jobstore

import "testing"

func TestJobTranscriptRef(t *testing.T) {
	t.Parallel()
	// Nil record.
	if got := JobTranscriptRef(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	// Shell job.
	if got := JobTranscriptRef(&JobRecord{Type: JobShell, JobID: "job_123"}); got != "job:job_123" {
		t.Fatalf("shell: %q", got)
	}
	// Non-shell job.
	if got := JobTranscriptRef(&JobRecord{Type: JobType("other"), JobID: "job_123"}); got != "" {
		t.Fatalf("non-shell: %q", got)
	}
}

func TestShellTranscriptRef(t *testing.T) {
	t.Parallel()
	if got := ShellTranscriptRef("job_abc"); got != "job:job_abc" {
		t.Fatalf("ShellTranscriptRef = %q", got)
	}
}
