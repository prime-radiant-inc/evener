package agent

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

type createShellOpts struct {
	Command     string
	Intent      string
	Description string
}

func createTestShell(jm *jobmgr.Manager, opts createShellOpts) (*jobstore.JobRecord, error) {
	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{
		Command:     opts.Command,
		Intent:      opts.Intent,
		Description: opts.Description,
	})
	if err != nil {
		return nil, err
	}
	if err := jm.CommitDelayedShell(run); err != nil {
		return nil, err
	}
	return run.Rec.Clone(), nil
}

func runningJobByID(t *testing.T, jm *jobmgr.Manager, jobID string) *job.Run {
	t.Helper()
	run, _, err := jm.RecordForRead(jobID)
	if err != nil || run == nil {
		t.Fatalf("job %q is not running", jobID)
	}
	return run
}

func loadStoredJobs(jm *jobmgr.Manager) (map[string]*jobstore.JobRecord, error) {
	return jm.Store().Load()
}

func loadJobStoreEvents(t *testing.T, jm *jobmgr.Manager) []jobstore.Event {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(jm.Dir(), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read jobs.jsonl: %v", err)
	}
	var evs []jobstore.Event
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e jobstore.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("parse event %q: %v", line, err)
		}
		evs = append(evs, e)
	}
	return evs
}

func loadWatchSendRecord(t *testing.T, jm *jobmgr.Manager) jobstore.WatchSendRecord {
	t.Helper()
	rec, err := jm.Store().LoadWatchSends()
	if err != nil {
		t.Fatalf("LoadWatchSends: %v", err)
	}
	return rec
}

func waitForTestSignal(t *testing.T, ch <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

func fireCommunicate(jm *jobmgr.Manager, message string) {
	jm.OnSessionEvent(events.SessionEvent{
		Kind:      events.EventCommunicate,
		SessionID: jm.SessionID(),
		Data:      events.CommunicateData{Message: message},
	})
}

func restoredWatchSendPendingEvents(sessionID, watchedJobID, sendTo string, now time.Time) []jobstore.Event {
	return []jobstore.Event{{
		Kind: jobstore.EventWatchSendPending,
		TS:   now,
		WatchSend: &jobstore.WatchSendState{
			Key: jobstore.WatchSendKey{
				VisibleSessionID:        sessionID,
				WatchTarget:             watchedJobID,
				ResolvedWatchedIdentity: watchedJobID,
				ResolvedSendTo:          sendTo,
				WatchGeneration:         "watch_restore_generation",
			},
			DeliveryID:      "delivery_restore_pending",
			UpdateSeq:       1,
			Frame:           "restored observe\n\ndelivery_id: delivery_restore_pending",
			TriggerIdentity: watchedJobID,
			TriggerReason:   "output_match: ready",
			CreatedAt:       now,
			UpdatedAt:       now,
		},
	}}
}

// shellDoneChannel returns the running job's done channel, which
// armFinalizedJob closes only after the owner notification is enqueued, and
// false when the job is no longer in the run registry.
func shellDoneChannel(jm *jobmgr.Manager, jobID string) (<-chan struct{}, bool) {
	return jm.JobDone(jobID)
}

func s1cov_writeJobLog(t *testing.T, stateDir, sessID string, events ...jobstore.Event) string {
	t.Helper()
	dir := jobmgr.JobsDir(stateDir, sessID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jobs.jsonl")
	store, err := jobstore.OpenNoSync(path)
	if err != nil {
		t.Fatalf("open jobstore: %v", err)
	}
	for _, event := range events {
		if err := store.Append(event); err != nil {
			t.Fatalf("append %s: %v", event.Kind, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close jobstore: %v", err)
	}
	return path
}

func s1cov_corruptJobLog(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open for corrupt: %v", err)
	}
	if _, err := f.WriteString("{not valid json\n"); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// activityJobListFromEvents folds a journal of events through the cached fold
// a page reads, so a projection test hands projection the list shape
// production builds instead of a hand-made one.
func activityJobListFromEvents(t *testing.T, events ...jobstore.Event) *jobstore.List {
	t.Helper()
	jobsPath := s1cov_writeJobLog(t, t.TempDir(), "list-fixture", events...)
	list, _, _, err := historicalJobFoldCache.Load(context.Background(), jobsPath, scanJobJournal)
	if err != nil {
		t.Fatalf("fold fixture journal: %v", err)
	}
	return list
}

// activityJobListLen returns how many records a list projects across every
// session, shell and unsupported alike.
func activityJobListLen(list *jobstore.List) int {
	counts := list.Counts("")
	return counts.Shell + counts.Unsupported
}

// finishRunningTestJob completes a test shell through the real job-manager
// finalization path and waits for its durable completion boundary.
func finishRunningTestJob(t *testing.T, jm *jobmgr.Manager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.Finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize job %q: %v", jobID, err)
	}
}

func findListedJob(records []*jobstore.JobRecord, jobID string) *jobstore.JobRecord {
	for _, record := range records {
		if record != nil && record.JobID == jobID {
			return record
		}
	}
	return nil
}

// scriptedShellExecutor is a StreamingExecutor that never forks a process. It
// writes its chunks to the job's output synchronously, before returning the
// handle, then hands back a StreamHandle whose Wait returns exitCode and
// waitErr and whose Signal closes signaled when set. On startErr it returns
// (nil, startErr); otherwise it always returns a handle with non-nil Wait and
// Signal.
type scriptedShellExecutor struct {
	chunks   [][]byte
	exitCode int
	waitErr  error
	startErr error
	signaled chan struct{}
}

func (e *scriptedShellExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	if e.startErr != nil {
		return nil, e.startErr
	}
	// Writes flow through shellOutputWriter -> appendJobOutput -> OutputStore in
	// runShell's own goroutine, so the whole log is durable before Wait returns
	// and the foreground capture path reads a settled store.
	for _, c := range e.chunks {
		_, _ = out.Write(c)
	}
	return &execenv.StreamHandle{
		Wait: func() (int, error) { return e.exitCode, e.waitErr },
		Signal: func() {
			if e.signaled != nil {
				select {
				case <-e.signaled:
				default:
					close(e.signaled)
				}
			}
		},
	}, nil
}

func installWatchBelowValidation(t *testing.T, jm *jobmgr.Manager, a watch.Request) string {
	t.Helper()
	id, err := jm.TestInstallWatchBelowValidation(a)
	if err != nil {
		t.Fatalf("TestInstallWatchBelowValidation: %v", err)
	}
	return id
}

func onSessionEventKD(jm *jobmgr.Manager, kind events.EventKind, data events.EventData) {
	jm.OnSessionEvent(events.SessionEvent{Kind: kind, SessionID: jm.SessionID(), Data: data})
}

func drainAndAccept(t *testing.T, s *Session) {
	t.Helper()
	if err := s.drainPendingWatchSends(context.Background()); err != nil {
		t.Fatalf("drain: %v", err)
	}
	_ = s.acceptNotificationInput(context.Background(), "")
}
