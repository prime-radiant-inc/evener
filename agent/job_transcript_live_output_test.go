package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/identifier"
)

type liveJobTranscriptFixture struct {
	deps  *toolDeps
	sess  *Session
	store *jobstore.OutputStore
	jobID string
}

// newLiveJobTranscriptFixture builds a running job whose live output store has
// one appended line the sidecar has not published. The store publishes on a
// one-second tick, and the append follows CreateOutput immediately, so the
// fixture asserts the barrier still holds before the read under test.
func newLiveJobTranscriptFixture(t *testing.T) liveJobTranscriptFixture {
	t.Helper()
	stateDir := t.TempDir()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	logPath := filepath.Join(jobsDir(stateDir, owner), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	store, err := jobstore.CreateOutput(logPath, maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	seedRunningJobJournal(t, stateDir, owner, jobID, logPath)
	if _, err := store.Append([]byte("live line\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	published, _, err := jobstore.OutputFileStats(logPath)
	if err != nil {
		t.Fatalf("read published output stats: %v", err)
	}
	if published == store.Len() {
		t.Fatalf("fixture: append published at once (sidecar %d, live %d); the barrier did not hold", published, store.Len())
	}
	jm := &jobManager{running: map[string]*runningJob{
		jobID: {
			rec: &jobstore.JobRecord{
				JobID:          jobID,
				OwnerSessionID: owner,
				Type:           jobstore.JobShell,
				Status:         jobstore.StatusRunning,
			},
			output: store,
		},
	}}
	sess := &Session{jobManager: jm}
	return liveJobTranscriptFixture{
		deps: &toolDeps{
			stateDir:           stateDir,
			sessionID:          owner,
			flushLiveJobOutput: sess.flushLiveJobOutput,
		},
		sess:  sess,
		store: store,
		jobID: jobID,
	}
}

func seedRunningJobJournal(t *testing.T, stateDir, ownerSessionID, jobID, outputPath string) {
	t.Helper()
	store, err := jobstore.OpenNoSync(filepath.Join(jobsDir(stateDir, ownerSessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open event store: %v", err)
	}
	started := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if err := store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		OwnerSessionID:   ownerSessionID,
		VisibleToSession: ownerSessionID,
		StartedAt:        &started,
		OutputPath:       outputPath,
		Command:          "printf live",
	}); err != nil {
		_ = store.Close()
		t.Fatalf("append job start: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close event store: %v", err)
	}
}

func TestReadJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	fixture := newLiveJobTranscriptFixture(t)

	result, err := readJobTranscript(fixture.deps, "job:"+fixture.jobID, "", "")
	if err != nil {
		t.Fatalf("read job transcript: %v", err)
	}
	envelope, ok := result.(readMarkdownEnvelope)
	if !ok {
		t.Fatalf("read job transcript result = %T, want readMarkdownEnvelope", result)
	}
	if !strings.Contains(envelope.Content, "live line") {
		t.Fatalf("job transcript content %q does not contain the appended line", envelope.Content)
	}
}

func TestPageJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	fixture := newLiveJobTranscriptFixture(t)

	result, err := pageJobTranscript(fixture.deps, retainedReadArgs{Ref: "job:" + fixture.jobID})
	if err != nil {
		t.Fatalf("page job transcript: %v", err)
	}
	envelope, ok := result.(retainedPageEnvelope)
	if !ok {
		t.Fatalf("page job transcript result = %T, want retainedPageEnvelope", result)
	}
	if envelope.Page.Data != "live line\n" || envelope.Page.TotalBytes != fixture.store.Len() {
		t.Fatalf("page = %+v, want %q at total %d", envelope.Page, "live line\n", fixture.store.Len())
	}
}

func TestSearchJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	fixture := newLiveJobTranscriptFixture(t)

	result, err := searchJobTranscript(fixture.deps, retainedReadArgs{
		Ref:         "job:" + fixture.jobID,
		OutputMatch: "live line",
	})
	if err != nil {
		t.Fatalf("search job transcript: %v", err)
	}
	search, ok := result.(retainedSearchResult)
	if !ok {
		t.Fatalf("search job transcript result = %T, want retainedSearchResult", result)
	}
	if len(search.Matches) != 1 || search.Matches[0].Line != "live line" {
		t.Fatalf("search matches = %+v, want one match for the appended line", search.Matches)
	}
}

func TestOpenJobRetainedTargetFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	fixture := newLiveJobTranscriptFixture(t)

	_, _, meta, err := fixture.sess.openJobRetainedTarget(fixture.deps, "job:"+fixture.jobID)
	if err != nil {
		t.Fatalf("open job retained target: %v", err)
	}
	if meta.TotalBytes != fixture.store.Len() {
		t.Fatalf("retained target total = %d, want live total %d", meta.TotalBytes, fixture.store.Len())
	}
}
