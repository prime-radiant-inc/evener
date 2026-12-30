package agent

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/identifier"
)

// Job transcript reads refuse each unreadable request, and each refusal is
// the only thing that stops the read: the same request succeeds once the one
// bad input is corrected.
func TestReadJobTranscriptRefusesAnUnservableRequest(t *testing.T) {
	stateDir := t.TempDir()
	ownerSessionID := identifier.MustNewSessionID()
	jm, err := newJobManagerNoSync(stateDir, ownerSessionID, nil)
	if err != nil {
		t.Fatalf("new job manager: %v", err)
	}
	t.Cleanup(func() { _ = jm.close() })
	deps := &toolDeps{stateDir: stateDir, sessionID: ownerSessionID}

	jobID := identifier.MustNewJobID(ownerSessionID)
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	output, err := jobstore.OpenOutputNoSync(outputPath, maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	if _, err := output.Append([]byte("job output\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := output.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}
	now := time.Unix(1, 0).UTC()
	if err := jm.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: jobID,
		Type: jobstore.JobShell, OwnerSessionID: ownerSessionID, VisibleToSession: ownerSessionID,
		StartedAt: &now, OutputPath: outputPath,
	}); err != nil {
		t.Fatalf("seed job: %v", err)
	}
	if _, err := readJobTranscript(deps, "job:"+jobID, "", ""); err != nil {
		t.Fatalf("a servable request failed: %v", err)
	}

	t.Run("no job manager", func(t *testing.T) {
		if _, err := readJobTranscript(nil, "job:"+jobID, "", ""); err == nil {
			t.Fatal("a read without dependencies succeeded")
		}
	})
	t.Run("a format other than markdown", func(t *testing.T) {
		if _, err := readJobTranscript(deps, "job:"+jobID, "", transcriptview.FormatJSONL); err == nil {
			t.Fatal("a jsonl read of a job transcript succeeded")
		}
	})
	t.Run("a reference naming no job", func(t *testing.T) {
		_, err := readJobTranscript(deps, "job: ", "", transcriptview.FormatMarkdown)
		if err == nil || !strings.HasPrefix(err.Error(), "invalid_request:") {
			t.Fatalf("error = %v, want an invalid_request error", err)
		}
	})
	t.Run("an identifier that encodes no owner", func(t *testing.T) {
		// A malformed identifier is refused before any lookup, so it is
		// not reported as a well-formed job that is merely absent.
		_, err := readJobTranscript(deps, "job:missing", "", "")
		if err == nil || errors.Is(err, jobview.ErrNotFound) {
			t.Fatalf("error = %v, want a refusal that is not a missing job", err)
		}
	})
	t.Run("a job that left no output file", func(t *testing.T) {
		bare := identifier.MustNewJobID(ownerSessionID)
		if err := jm.appendEvent(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: bare,
			Type: jobstore.JobShell, OwnerSessionID: ownerSessionID, VisibleToSession: ownerSessionID,
			StartedAt: &now,
		}); err != nil {
			t.Fatalf("seed job: %v", err)
		}
		_, err := readJobTranscript(deps, "job:"+bare, "", transcriptview.FormatMarkdown)
		if err == nil || !strings.HasPrefix(err.Error(), "output_unavailable:") {
			t.Fatalf("error = %v, want an output_unavailable error", err)
		}
	})
}
