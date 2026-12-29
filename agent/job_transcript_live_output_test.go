package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/identifier"
)

type liveJobTranscriptFixture struct {
	deps  *toolDeps
	sess  *Session
	store *jobstore.OutputStore
	jobID string
}

// newLiveJobTranscriptFixture builds a running job whose live output store has
// one appended line the sidecar has not published. synctest holds the store's
// one-second publish clock while the handlers run, so "unpublished" does not
// depend on how long the machine takes between setup and the read.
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
	sess := &Session{id: owner, jobManager: jm}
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
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		result, err := readJobTranscript(fixture.deps, "job:"+fixture.jobID, "", "")
		if err != nil {
			t.Fatalf("read job transcript: %v", err)
		}
		envelope, ok := result.(transcriptview.MarkdownEnvelope)
		if !ok {
			t.Fatalf("read job transcript result = %T, want transcriptview.MarkdownEnvelope", result)
		}
		if !strings.Contains(envelope.Content, "live line") {
			t.Fatalf("job transcript content %q does not contain the appended line", envelope.Content)
		}
	})
}

func TestPageJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestSearchJobTranscriptFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestOpenJobRetainedTargetFlushesARunningJobsPendingOutput(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture := newLiveJobTranscriptFixture(t)

		_, _, meta, err := fixture.sess.openJobRetainedTarget(fixture.deps, "job:"+fixture.jobID)
		if err != nil {
			t.Fatalf("open job retained target: %v", err)
		}
		if meta.TotalBytes != fixture.store.Len() {
			t.Fatalf("retained target total = %d, want live total %d", meta.TotalBytes, fixture.store.Len())
		}
	})
}

type liveJob struct {
	id    string
	path  string
	store *jobstore.OutputStore
}

type liveJobTreeFixture struct {
	root, coordinator, worker *Session
	rootJob, coordinatorJob   liveJob
	workerJob                 liveJob
}

// newLiveJobTreeFixture wires a root, a coordinator delegate below it, and a
// worker delegate below the coordinator, each running one job. Every session
// shares the live controller, as production sessions do, so the encoded owner
// is reachable from any reader.
func newLiveJobTreeFixture(t *testing.T) liveJobTreeFixture {
	t.Helper()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	coordinatorID := identifier.MustNewSessionID()
	workerID := identifier.MustNewSessionID()
	root := &Session{id: rootID, jobManager: &jobManager{}, subagents: newSubagentManager(0, nil)}
	coordinator := &Session{id: coordinatorID, jobManager: &jobManager{}, subagents: newSubagentManager(0, nil)}
	worker := &Session{id: workerID, jobManager: &jobManager{}}
	controller := &delegateTreeController{
		rootRuntime: root,
		live: map[string]*delegateLiveState{
			coordinatorID: {runtime: coordinator},
			workerID:      {runtime: worker},
		},
	}
	for _, sess := range []*Session{root, coordinator, worker} {
		sess.delegateController = controller
	}
	root.subagents.track(&subagent{id: coordinatorID, sess: coordinator})
	coordinator.subagents.track(&subagent{id: workerID, sess: worker})
	return liveJobTreeFixture{
		root:           root,
		coordinator:    coordinator,
		worker:         worker,
		rootJob:        startLiveJob(t, stateDir, root, "root line\n"),
		coordinatorJob: startLiveJob(t, stateDir, coordinator, "coordinator line\n"),
		workerJob:      startLiveJob(t, stateDir, worker, "worker line\n"),
	}
}

// startLiveJob opens a running job whose live store holds one appended line the
// sidecar has not published, and registers the store on its owner's manager.
func startLiveJob(t *testing.T, stateDir string, owner *Session, line string) liveJob {
	t.Helper()
	jobID := identifier.MustNewJobID(owner.id)
	logPath := filepath.Join(jobsDir(stateDir, owner.id), "jobs", jobID+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatalf("create job output dir: %v", err)
	}
	store, err := jobstore.CreateOutput(logPath, maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Append([]byte(line)); err != nil {
		t.Fatalf("append output: %v", err)
	}
	published, _, err := jobstore.OutputFileStats(logPath)
	if err != nil {
		t.Fatalf("read published output stats: %v", err)
	}
	if published == store.Len() {
		t.Fatalf("fixture: append published at once (sidecar %d, live %d)", published, store.Len())
	}
	owner.jobManager.mu.Lock()
	owner.jobManager.running = map[string]*runningJob{
		jobID: {
			rec: &jobstore.JobRecord{
				JobID:          jobID,
				OwnerSessionID: owner.id,
				Type:           jobstore.JobShell,
				Status:         jobstore.StatusRunning,
			},
			output: store,
		},
	}
	owner.jobManager.mu.Unlock()
	return liveJob{id: jobID, path: logPath, store: store}
}

// TestFlushLiveJobOutputFlushesEveryLiveOwner covers the owner directions a
// running job read can take: the reader's own manager, a direct child, a
// nested descendant, an ancestor, and a sibling delegate.
func TestFlushLiveJobOutputFlushesEveryLiveOwner(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		flush func(liveJobTreeFixture) error
		job   func(liveJobTreeFixture) liveJob
	}{
		{
			name:  "own job",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.rootJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.rootJob },
		},
		{
			name:  "direct child",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.coordinatorJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.coordinatorJob },
		},
		{
			name:  "nested descendant",
			flush: func(f liveJobTreeFixture) error { return f.root.flushLiveJobOutput(f.workerJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.workerJob },
		},
		{
			name:  "ancestor from a delegate",
			flush: func(f liveJobTreeFixture) error { return f.worker.flushLiveJobOutput(f.rootJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.rootJob },
		},
		{
			name:  "sibling delegate",
			flush: func(f liveJobTreeFixture) error { return f.worker.flushLiveJobOutput(f.coordinatorJob.id) },
			job:   func(f liveJobTreeFixture) liveJob { return f.coordinatorJob },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				fixture := newLiveJobTreeFixture(t)
				job := tc.job(fixture)
				if err := tc.flush(fixture); err != nil {
					t.Fatalf("flush live job output: %v", err)
				}
				got, _, err := jobstore.OutputFileStats(job.path)
				if err != nil {
					t.Fatalf("read output stats after flush: %v", err)
				}
				if got != job.store.Len() {
					t.Fatalf("sidecar total = %d, want live total %d", got, job.store.Len())
				}
			})
		})
	}
}
