package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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
	seedRunningJobJournal(t, stateDir, owner, jobID, logPath, "")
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

func seedRunningJobJournal(t *testing.T, stateDir, ownerSessionID, jobID, outputPath, parentDelegateID string) {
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
		ParentDelegateID: parentDelegateID,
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
		envelope, ok := result.(readMarkdownEnvelope)
		if !ok {
			t.Fatalf("read job transcript result = %T, want readMarkdownEnvelope", result)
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

func TestFlushLiveJobOutputFlushesALiveDescendantOwnersJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		parentID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		delegateID := identifier.MustNewDelegateID()
		jobID := identifier.MustNewJobID(childID)

		childLogPath := filepath.Join(jobsDir(stateDir, childID), "jobs", jobID+".log")
		if err := os.MkdirAll(filepath.Dir(childLogPath), 0o755); err != nil {
			t.Fatalf("create child job output dir: %v", err)
		}
		store, err := jobstore.CreateOutput(childLogPath, maxJobOutputRetentionBytes)
		if err != nil {
			t.Fatalf("create child output: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		seedRunningJobJournal(t, stateDir, childID, jobID, childLogPath, delegateID)
		if _, err := store.Append([]byte("delegate line\n")); err != nil {
			t.Fatalf("append child output: %v", err)
		}
		published, _, err := jobstore.OutputFileStats(childLogPath)
		if err != nil {
			t.Fatalf("read published child output stats: %v", err)
		}
		if published == store.Len() {
			t.Fatalf("fixture: child append published at once (sidecar %d, live %d)", published, store.Len())
		}

		// The parent's store carries the forwarded running record that names the
		// child as owner; ownerJobManagerFor resolves the live manager from it.
		parentJournal := filepath.Join(jobsDir(stateDir, parentID), "jobs.jsonl")
		if err := os.MkdirAll(filepath.Dir(parentJournal), 0o755); err != nil {
			t.Fatalf("create parent job dir: %v", err)
		}
		parentStore, err := jobstore.OpenNoSync(parentJournal)
		if err != nil {
			t.Fatalf("open parent event store: %v", err)
		}
		started := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		if err := parentStore.Append(jobstore.Event{
			Kind:             jobstore.EventJobStarted,
			TS:               started,
			JobID:            jobID,
			Type:             jobstore.JobShell,
			OwnerSessionID:   childID,
			VisibleToSession: parentID,
			ParentDelegateID: delegateID,
			StartedAt:        &started,
			OutputPath:       childLogPath,
			Command:          "printf delegate",
		}); err != nil {
			_ = parentStore.Close()
			t.Fatalf("append forwarded job start: %v", err)
		}
		t.Cleanup(func() { _ = parentStore.Close() })

		childJournal := openTestJobJournal(t, stateDir, childID)

		childJM := &jobManager{
			store: childJournal,
			running: map[string]*runningJob{
				jobID: {
					rec: &jobstore.JobRecord{
						JobID:          jobID,
						OwnerSessionID: childID,
						Type:           jobstore.JobShell,
						Status:         jobstore.StatusRunning,
					},
					output: store,
				},
			},
		}
		parent := &Session{
			id:         parentID,
			jobManager: &jobManager{store: parentStore},
			subagents:  newSubagentManager(0),
		}
		parent.subagents.track(&subagent{
			id:   childID,
			sess: &Session{id: childID, jobManager: childJM, owningDelegateID: delegateID},
		})

		if err := parent.flushLiveJobOutput(jobID); err != nil {
			t.Fatalf("flush descendant job output: %v", err)
		}
		got, _, err := jobstore.OutputFileStats(childLogPath)
		if err != nil {
			t.Fatalf("read child output stats after flush: %v", err)
		}
		if got != store.Len() {
			t.Fatalf("child sidecar total = %d, want live total %d", got, store.Len())
		}
	})
}

func TestFlushLiveJobOutputFlushesANestedDescendantOwnersJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		coordinatorID := identifier.MustNewSessionID()
		workerID := identifier.MustNewSessionID()
		workerDelegateID := identifier.MustNewDelegateID()
		jobID := identifier.MustNewJobID(workerID)

		workerLogPath := filepath.Join(jobsDir(stateDir, workerID), "jobs", jobID+".log")
		if err := os.MkdirAll(filepath.Dir(workerLogPath), 0o755); err != nil {
			t.Fatalf("create worker job output dir: %v", err)
		}
		store, err := jobstore.CreateOutput(workerLogPath, maxJobOutputRetentionBytes)
		if err != nil {
			t.Fatalf("create worker output: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		seedRunningJobJournal(t, stateDir, workerID, jobID, workerLogPath, workerDelegateID)
		if _, err := store.Append([]byte("worker line\n")); err != nil {
			t.Fatalf("append worker output: %v", err)
		}
		published, _, err := jobstore.OutputFileStats(workerLogPath)
		if err != nil {
			t.Fatalf("read published worker output stats: %v", err)
		}
		if published == store.Len() {
			t.Fatalf("fixture: worker append published at once (sidecar %d, live %d)", published, store.Len())
		}

		// The coordinator's store carries the forwarded running record whose owner
		// is the worker; root must reach the worker through the live subtree.
		coordinatorJournal := openTestJobJournal(t, stateDir, coordinatorID)
		started := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
		if err := coordinatorJournal.Append(jobstore.Event{
			Kind:             jobstore.EventJobStarted,
			TS:               started,
			JobID:            jobID,
			Type:             jobstore.JobShell,
			OwnerSessionID:   workerID,
			VisibleToSession: coordinatorID,
			ParentDelegateID: workerDelegateID,
			StartedAt:        &started,
			OutputPath:       workerLogPath,
			Command:          "printf worker",
		}); err != nil {
			t.Fatalf("append forwarded worker job start: %v", err)
		}

		workerJournal := openTestJobJournal(t, stateDir, workerID)
		workerJM := &jobManager{
			store: workerJournal,
			running: map[string]*runningJob{
				jobID: {
					rec: &jobstore.JobRecord{
						JobID:          jobID,
						OwnerSessionID: workerID,
						Type:           jobstore.JobShell,
						Status:         jobstore.StatusRunning,
					},
					output: store,
				},
			},
		}
		worker := &Session{id: workerID, jobManager: workerJM, owningDelegateID: workerDelegateID}
		coordinator := &Session{
			id:         coordinatorID,
			jobManager: &jobManager{store: coordinatorJournal},
			subagents:  newSubagentManager(0),
		}
		coordinator.subagents.track(&subagent{id: workerID, sess: worker})
		root := &Session{
			id:         rootID,
			jobManager: &jobManager{store: openTestJobJournal(t, stateDir, rootID)},
			subagents:  newSubagentManager(0),
		}
		root.subagents.track(&subagent{id: coordinatorID, sess: coordinator})

		if err := root.flushLiveJobOutput(jobID); err != nil {
			t.Fatalf("flush nested descendant job output: %v", err)
		}
		got, _, err := jobstore.OutputFileStats(workerLogPath)
		if err != nil {
			t.Fatalf("read worker output stats after flush: %v", err)
		}
		if got != store.Len() {
			t.Fatalf("worker sidecar total = %d, want live total %d", got, store.Len())
		}
	})
}

func openTestJobJournal(t *testing.T, stateDir, sessionID string) *jobstore.Store {
	t.Helper()
	dir := jobsDir(stateDir, sessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create job journal dir: %v", err)
	}
	store, err := jobstore.OpenNoSync(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open job journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestFlushLiveJobOutputFlushesAnAncestorOwnersJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		stateDir := t.TempDir()
		rootID := identifier.MustNewSessionID()
		delegateID := identifier.MustNewSessionID()
		jobID := identifier.MustNewJobID(rootID)

		rootLogPath := filepath.Join(jobsDir(stateDir, rootID), "jobs", jobID+".log")
		if err := os.MkdirAll(filepath.Dir(rootLogPath), 0o755); err != nil {
			t.Fatalf("create root job output dir: %v", err)
		}
		store, err := jobstore.CreateOutput(rootLogPath, maxJobOutputRetentionBytes)
		if err != nil {
			t.Fatalf("create root output: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		seedRunningJobJournal(t, stateDir, rootID, jobID, rootLogPath, "")
		if _, err := store.Append([]byte("root line\n")); err != nil {
			t.Fatalf("append root output: %v", err)
		}
		published, _, err := jobstore.OutputFileStats(rootLogPath)
		if err != nil {
			t.Fatalf("read published root output stats: %v", err)
		}
		if published == store.Len() {
			t.Fatalf("fixture: root append published at once (sidecar %d, live %d)", published, store.Len())
		}

		rootJM := &jobManager{
			store: openTestJobJournal(t, stateDir, rootID),
			running: map[string]*runningJob{
				jobID: {
					rec: &jobstore.JobRecord{
						JobID:          jobID,
						OwnerSessionID: rootID,
						Type:           jobstore.JobShell,
						Status:         jobstore.StatusRunning,
					},
					output: store,
				},
			},
		}
		root := &Session{id: rootID, jobManager: rootJM, subagents: newSubagentManager(0)}
		delegate := &Session{
			id:         delegateID,
			jobManager: &jobManager{store: openTestJobJournal(t, stateDir, delegateID)},
			subagents:  newSubagentManager(0),
		}
		delegate.delegateController = &delegateTreeController{
			rootRuntime: root,
			live:        map[string]*delegateLiveState{delegateID: {runtime: delegate}},
		}

		if err := delegate.flushLiveJobOutput(jobID); err != nil {
			t.Fatalf("flush ancestor job output: %v", err)
		}
		got, _, err := jobstore.OutputFileStats(rootLogPath)
		if err != nil {
			t.Fatalf("read root output stats after flush: %v", err)
		}
		if got != store.Len() {
			t.Fatalf("root sidecar total = %d, want live total %d", got, store.Len())
		}
	})
}
