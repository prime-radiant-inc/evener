package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Shrink the graceful-shutdown grace so tests whose jobs never naturally
// terminate don't each pay the full production window at teardown. The value is
// build-tagged (see closegrace_{race,norace}_test.go): a generous window under
// -race, where finalization is ~10x slower and a too-short grace would abandon a
// still-finalizing job before its done channel closes (a false timeout on slow
// CI), and a small one otherwise where teardown speed matters.
func init() {
	defaultCloseGrace = testCloseGrace
}

func newTestJM(t *testing.T) *jobManager {
	t.Helper()
	jm, err := newJobManagerNoSync(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	return jm
}

// Feeds arriving after a job's exit must not resurrect offset-guard state for
// the exited job: a pump tail blocked on the manager lock while the job exited
// must not re-arm the guard so a second late feed gets dropped. The offset
// state lives on the run and dies with it.
func TestLateFeedsAfterJobExitDoNotResurrectOffsetGuard(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }

	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	runningJobByID(t, jm, rec.JobID)
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("hello\n"), 6, nil)
	finishRunningTestJob(t, jm, rec.JobID)
	baseline := len(notified) // the job's own completion notice, if any
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("late1\n"), 11, nil)
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("late2\n"), 5, nil)
	if len(notified) != baseline {
		t.Fatalf("late feeds after exit produced %d new notifications (baseline %d); the offset guard must not outlive the job", len(notified), baseline)
	}
}

func requireNoOutputArtifacts(t *testing.T, path string) {
	t.Helper()
	metaPath := path + ".meta.json"
	for _, artifact := range []string{
		path,
		metaPath,
		metaPath + ".tmp",
		metaPath + ".pending",
		metaPath + ".pending.tmp",
	} {
		if _, err := os.Stat(artifact); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("output artifact %q remains: %v", artifact, err)
		}
	}
}

func requireOutputEvidence(t *testing.T, path string) {
	t.Helper()
	for _, artifact := range []string{path, path + ".meta.json"} {
		if _, err := os.Stat(artifact); err != nil {
			t.Fatalf("output evidence %q missing: %v", artifact, err)
		}
	}
}

func TestPreDurableJobStartFailureRemovesOutputArtifacts(t *testing.T) {
	t.Parallel()
	t.Run("delayed shell manager closing", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := jobstore.NewJobID(jm.sessionID)
		jm.newJobID = func(string) (string, error) { return jobID, nil }
		jm.mu.Lock()
		jm.closing = true
		jm.mu.Unlock()

		if _, err := jm.newDelayedShell(shelltool.Request{Command: "true"}); !errors.Is(err, errJobManagerClosing) {
			t.Fatalf("newDelayedShell error = %v, want errJobManagerClosing", err)
		}
		requireNoOutputArtifacts(t, filepath.Join(jm.dir, "jobs", jobID+".log"))
	})

	t.Run("delayed shell start append", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := jobstore.NewJobID(jm.sessionID)
		jm.newJobID = func(string) (string, error) { return jobID, nil }
		res := runShell(context.Background(), jm, s1cov_instantExitExecutor{}, shelltool.Request{Command: "true"})
		if res.Settle == nil {
			t.Fatalf("runShell result = %+v, want settle callback", res)
		}
		jm.appendEvent = func(jobstore.Event) error { return errors.New("append failed") }
		if got := res.Settle(true); got != "" {
			t.Fatalf("settle after append failure = %q, want empty", got)
		}
		requireNoOutputArtifacts(t, filepath.Join(jm.dir, "jobs", jobID+".log"))
	})

}

func TestShellDurableStartForwardFailureRetainsOutputArtifacts(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := jobstore.NewJobID(jm.sessionID)
	jm.newJobID = func(string) (string, error) { return jobID, nil }
	jm.forward = func(jobstore.Event) error { return errors.New("forward failed") }
	jm.parentJobID = "job_parent"

	if _, err := jm.createShell(createShellOpts{Command: "true"}); err == nil {
		t.Fatal("createShell succeeded, want forward failure")
	}
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	requireOutputEvidence(t, outputPath)
	t.Cleanup(func() { _ = jobstore.RemoveOutputArtifacts(outputPath) })
}

type feedKey struct {
	jm    *jobManager
	jobID string
}

var (
	feedOffsetsMu sync.Mutex
	feedOffsets   = map[feedKey]int64{}
)

// feedJob drives feedJobOutputWithProvenance with the running lifetime offset for a job,
// mirroring the production contract where each chunk's end offset is the job's
// cumulative output byte count. Tests that feed the matcher directly (without an
// OutputStore append) use this so the matcher's monotone-offset invariant holds
// across sequential feeds to the same job.
func feedJob(jm *jobManager, jobID string, chunk []byte) {
	feedOffsetsMu.Lock()
	key := feedKey{jm: jm, jobID: jobID}
	feedOffsets[key] += int64(len(chunk))
	end := feedOffsets[key]
	feedOffsetsMu.Unlock()
	jm.feedJobOutputWithProvenance(jobID, chunk, end, nil)
}

func TestJobManagerCreateAndList(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "make test", Description: "tests"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if rec.JobID == "" || rec.Type != jobstore.JobShell || rec.Status != jobstore.StatusRunning {
		t.Fatalf("bad record: %+v", rec)
	}
	jobs := jm.listing().List(jobview.Filter{})
	if len(jobs) != 1 || jobs[0].JobID != rec.JobID {
		t.Fatalf("list = %+v", jobs)
	}
}

// A running job's listed output_bytes must reflect the live retained output,
// not stay 0 until the job finishes — the contract's job_list example shows a
// running job with a non-zero count.
func TestJobListReportsLiveOutputBytesForRunningJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	payload := []byte("live output so far\n")
	if _, err := jm.appendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, payload); err != nil {
		t.Fatalf("append output: %v", err)
	}

	jobs := jm.listing().List(jobview.Filter{})
	listed := findListedJob(jobs, rec.JobID)
	if listed == nil {
		t.Fatalf("job %q not listed: %+v", rec.JobID, jobs)
	}
	if listed.Status != jobstore.StatusRunning {
		t.Fatalf("status = %q, want running", listed.Status)
	}
	if listed.OutputBytes != int64(len(payload)) {
		t.Fatalf("output_bytes = %d, want %d (live retained bytes)", listed.OutputBytes, len(payload))
	}
}

// The terminal owner notification must be enqueued BEFORE the job's done
// channel closes: anything that wakes on done (blocked reads, tests waiting for
// completion) must find the notification already queued, or a notification turn
// driven right after the wake drains an empty queue.
func TestFinalizeEnqueuesNotificationBeforeDoneCloses(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done, ok := jm.jobDone(rec.JobID)
	if !ok {
		t.Fatalf("jobDone(%q) not found", rec.JobID)
	}

	var enqueued, doneClosedAtEnqueue atomic.Bool
	jm.enqueue = func(delivery.JobNotification) {
		enqueued.Store(true)
		select {
		case <-done:
			doneClosedAtEnqueue.Store(true)
		default:
		}
	}

	finishRunningTestJob(t, jm, rec.JobID)

	if !enqueued.Load() {
		t.Fatal("finalize did not enqueue a terminal notification")
	}
	if doneClosedAtEnqueue.Load() {
		t.Fatal("done channel closed before the terminal notification was enqueued; done-wakers can observe a finished job with an empty notification queue")
	}
}

func TestAbandonRunningJobsClosesCapturedDoneChannels(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done, ok := jm.jobDone(rec.JobID)
	if !ok {
		t.Fatalf("jobDone(%q) not found", rec.JobID)
	}

	jm.abandonRunningJobs()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("captured done channel did not close after abandon")
	}
	if _, ok := jm.jobDone(rec.JobID); ok {
		t.Fatalf("job %q still has a running done channel after abandon", rec.JobID)
	}
}

func TestJobManagerReadOutput(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, _ = runningJobByID(t, jm, rec.JobID).Output.Append([]byte("hello\n"))
	content, total, truncated, err := jm.readOutput(rec.JobID, 1024)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if content != "hello\n" || total != int64(len("hello\n")) || truncated {
		t.Errorf("readOutput = %q, %d, %v", content, total, truncated)
	}
}

func TestJobManagerReadOutputPagePagesBackwards(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, _ = runningJobByID(t, jm, rec.JobID).Output.Append([]byte("0123456789"))

	// An omitted selector reads the latest window.
	w, _, found, err := jm.readOutputPage(rec.JobID, nil, 4)
	if err != nil || !found {
		t.Fatalf("tail window: %v", err)
	}
	if string(w.Content) != "6789" || w.Start != 6 || w.End != 10 || w.TotalBytes != 10 || w.RetainedStart != 0 {
		t.Fatalf("tail window = %+v, want 6789 [6,10) of 10", w)
	}

	// Each earlier page ends where the previous one began.
	before := int64(6)
	w, _, found, err = jm.readOutputPage(rec.JobID, &before, 4)
	if err != nil || !found {
		t.Fatalf("page: %v", err)
	}
	if string(w.Content) != "2345" || w.Start != 2 || w.End != 6 {
		t.Fatalf("page = %+v, want 2345 [2,6)", w)
	}

	before = 2
	w, _, found, err = jm.readOutputPage(rec.JobID, &before, 4)
	if err != nil || !found {
		t.Fatalf("head page: %v", err)
	}
	if string(w.Content) != "01" || w.Start != 0 || w.End != 2 {
		t.Fatalf("head page = %+v, want 01 [0,2)", w)
	}
}

// Not parallel: AllocsPerRun counts allocations across the process.
func TestJobManagerRecordForReadClonesOnlyRequestedJob(t *testing.T) {
	const jobs = 64
	dir := t.TempDir()
	events := make([]jobstore.Event, jobs)
	for i := range events {
		events[i] = jobstore.Event{Kind: jobstore.EventJobStarted, Type: jobstore.JobShell, JobID: "job_" + strconv.Itoa(i)}
	}
	exit := 0
	events = append(events, jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_0", Status: jobstore.StatusCompleted, ExitCode: &exit})
	path := s1cov_writeJobLog(t, dir, jobtest.OwnerSessionID, events...)
	jm, err := newJobManagerNoSync(dir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = jm.close() }()

	// AllocsPerRun warms the fold first. A whole snapshot would allocate at
	// least one record per job for either the lookup or the miss.
	allocs := testing.AllocsPerRun(5, func() {
		_, rec, err := jm.recordForRead("job_0")
		if err != nil || rec == nil || rec.ExitCode == nil || *rec.ExitCode != 0 {
			t.Fatalf("settled read = %+v, %v", rec, err)
		}
		*rec.ExitCode = 1
		if _, missing, err := jm.recordForRead("job_missing"); err != nil || missing != nil {
			t.Fatalf("absent read = %+v, %v", missing, err)
		}
	})
	if allocs >= jobs {
		t.Fatalf("one warm hit and miss allocated %.0f times for %d jobs", allocs, jobs)
	}
	if err := jm.store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, Type: jobstore.JobShell, JobID: "job_missing"}); err != nil {
		t.Fatal(err)
	}
	if _, rec, err := jm.recordForRead("job_missing"); err != nil || rec == nil {
		t.Fatalf("appended job = %+v, %v", rec, err)
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, rec, err := jm.recordForRead("job_0"); err != nil || rec != nil {
		t.Fatalf("truncated journal read = %+v, %v", rec, err)
	}
}

func TestJobManagerReadOutputPageTerminalLog(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := runningJobByID(t, jm, rec.JobID).Output.Append([]byte("hello\nworld\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	// The terminal path pages through the on-disk log the same way the live
	// path pages through the output store.
	before := int64(6)
	w, _, found, err := jm.readOutputPage(rec.JobID, &before, 6)
	if err != nil || !found {
		t.Fatalf("page: %v", err)
	}
	if string(w.Content) != "hello\n" || w.Start != 0 || w.End != 6 || w.TotalBytes != 12 {
		t.Fatalf("terminal page = %+v, want hello\\n [0,6) of 12", w)
	}
	if _, _, found, err := jm.readOutputPage("job_missing", nil, 4); err != nil || found {
		t.Fatalf("missing job found=%v err=%v, want false nil", found, err)
	}
}

func TestJobManagerReadOutputTerminalLog(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := runningJobByID(t, jm, rec.JobID).Output.Append([]byte("hello\nworld\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	content, total, truncated, err := jm.readOutput(rec.JobID, len("world\n"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if content != "world\n" || total != int64(len("hello\nworld\n")) || !truncated {
		t.Fatalf("readOutput = %q, %d, %v", content, total, truncated)
	}
}

func TestJobManagerReadOutputMissingTerminalLogReturnsError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := runningJobByID(t, jm, rec.JobID).Output.Append([]byte("hello\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if err := os.Remove(rec.OutputPath); err != nil {
		t.Fatalf("remove output: %v", err)
	}

	content, total, truncated, err := jm.readOutput(rec.JobID, 1024)
	if err == nil {
		t.Fatalf("readOutput content=%q total=%d truncated=%v, want error", content, total, truncated)
	}
	if _, statErr := os.Stat(rec.OutputPath); !os.IsNotExist(statErr) {
		t.Fatalf("output stat after readOutput = %v, want not exist", statErr)
	}
}

func TestJobManagerTerminalOutputValidatesRetainedSidecar(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := "job_terminal"
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	out, err := jobstore.OpenOutput(outputPath, int64(len("keep\n")))
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	appendOutput := func(s string) {
		t.Helper()
		if _, err := out.Append([]byte(s)); err != nil {
			t.Fatalf("append output %q: %v", s, err)
		}
	}
	appendOutput("drop\n")
	appendOutput("keep\n")
	if err := out.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}

	start := time.Unix(1, 0).UTC()
	end := time.Unix(2, 0).UTC()
	if err := jm.store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		OwnerSessionID:   jobtest.OwnerSessionID,
		VisibleToSession: jobtest.OwnerSessionID,
		StartedAt:        &start,
		OutputPath:       outputPath,
	}); err != nil {
		t.Fatalf("append start event: %v", err)
	}
	if err := jm.store.Append(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		JobID:       jobID,
		Status:      jobstore.StatusCompleted,
		EndedAt:     &end,
		OutputBytes: int64(len("drop\nkeep\n")),
		TerminalGen: "GEN1",
	}); err != nil {
		t.Fatalf("append finish event: %v", err)
	}
	if err := os.WriteFile(outputPath, []byte("more\n"), 0o644); err != nil {
		t.Fatalf("replace retained output: %v", err)
	}

	if content, total, truncated, err := jm.readOutput(jobID, 1024); err == nil {
		t.Fatalf("readOutput content=%q total=%d truncated=%v, want sidecar validation error", content, total, truncated)
	}
}

func TestJobManagerRunningRecordOutputUsesSidecarTotal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := "job_running_forwarded"
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	out, err := jobstore.OpenOutput(outputPath, job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	if _, err := out.Append([]byte("still running\n")); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}

	start := time.Unix(1, 0).UTC()
	if err := jm.store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		OwnerSessionID:   "child",
		VisibleToSession: jobtest.OwnerSessionID,
		StartedAt:        &start,
		OutputPath:       outputPath,
	}); err != nil {
		t.Fatalf("append start event: %v", err)
	}

	content, total, truncated, err := jm.readOutput(jobID, 1024)
	if err != nil {
		t.Fatalf("readOutput returned error: %v", err)
	}
	if content != "still running\n" || total != int64(len("still running\n")) || truncated {
		t.Fatalf("readOutput = %q, %d, %v", content, total, truncated)
	}
}

func TestJobOutputShellStoreEnforcesRetentionCap(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	assertJobOutputRetentionCap(t, runningJobByID(t, jm, rec.JobID))
}

func assertJobOutputRetentionCap(t *testing.T, run *job.Run) {
	t.Helper()
	data := bytes.Repeat([]byte("x"), job.MaxOutputRetentionBytes+1)
	n, err := run.Output.Append(data)
	if err != nil {
		t.Fatalf("append retained output: %v", err)
	}
	if n != len(data) {
		t.Fatalf("append wrote %d bytes, want %d", n, len(data))
	}

	// Compaction waits until the file holds twice the cap, so the file may keep
	// older bytes; readers see exactly the last cap bytes.
	info, err := os.Stat(run.Rec.OutputPath)
	if err != nil {
		t.Fatalf("stat output: %v", err)
	}
	if info.Size() > 2*job.MaxOutputRetentionBytes {
		t.Fatalf("output file size = %d, want at most twice the %d-byte cap", info.Size(), job.MaxOutputRetentionBytes)
	}
	tail, total, truncated, err := run.Output.Tail(2 * job.MaxOutputRetentionBytes)
	if err != nil {
		t.Fatalf("tail retained output: %v", err)
	}
	if len(tail) != job.MaxOutputRetentionBytes || run.Output.RetainedStart() != 1 {
		t.Fatalf("visible output = %d bytes from %d, want the last %d", len(tail), run.Output.RetainedStart(), job.MaxOutputRetentionBytes)
	}
	if total != int64(len(data)) || !truncated {
		t.Fatalf("tail total=%d truncated=%v, want lifetime %d and truncated", total, truncated, len(data))
	}
}

func TestJobManagerStopMarksLiveJobCancelled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := jm.stop(rec.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}

	run := runningJobByID(t, jm, rec.JobID)
	if run == nil {
		t.Fatal("running job missing after stop")
	}
	status, reason, exitCode := jm.shellTerminal(run, 143, false, nil)
	if err := jm.finalize(rec.JobID, status, reason, exitCode); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := recs[rec.JobID]
	if got.Status != jobstore.StatusCancelled || got.Reason != "stopped_by_parent" {
		t.Fatalf("record = %+v, want cancelled/stopped_by_parent", got)
	}
}

func TestJobManagerCloseMarksRunningJobsCancelled(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	run := runningJobByID(t, jm, rec.JobID)
	run.Signal = func() {
		status, reason, exitCode := jm.shellTerminal(run, 143, false, nil)
		_ = jm.finalize(rec.JobID, status, reason, exitCode)
	}

	if err := jm.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st, err := jobstore.OpenNoSync(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()
	recs, err := st.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := recs[rec.JobID]
	if got.Status != jobstore.StatusCancelled || got.Reason != "stopped_by_parent" {
		t.Fatalf("record = %+v, want cancelled/stopped_by_parent", got)
	}
}

func TestJobManagerCloseContinuesAfterWatchSendCleanupFailure(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watch.Send{To: watch.Caller},
	}); err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             rec.JobID,
		ResolvedWatchedIdentity: rec.JobID,
		ResolvedSendTo:          watch.Caller,
	}
	jm.mu.Lock()
	var cfg *watchConfig
	for candidate := range jm.watches.Values() {
		cfg = candidate
	}
	if cfg == nil {
		jm.mu.Unlock()
		t.Fatal("configured watch not found")
	}
	pendingKey.WatchGeneration = cfg.generation
	if cfg.pending == nil {
		cfg.pending = make(map[jobstore.WatchSendKey]*jobstore.WatchSendState)
	}
	cfg.pendingOrder = append(cfg.pendingOrder, pendingKey)
	cfg.pending[pendingKey] = &jobstore.WatchSendState{
		Key:        pendingKey,
		DeliveryID: jobstore.NewWatchSendDeliveryID(),
		Frame:      "observe",
	}
	jm.mu.Unlock()
	run := runningJobByID(t, jm, rec.JobID)
	run.Signal = func() {
		status, reason, exitCode := jm.shellTerminal(run, 143, false, nil)
		_ = jm.finalize(rec.JobID, status, reason, exitCode)
	}

	cleanupErr := errors.New("drop watch send failed")
	realAppendEvents := jm.appendEvents
	jm.appendEvents = func(events []jobstore.Event) error {
		for _, event := range events {
			if event.Kind == jobstore.EventWatchSendDropped {
				return cleanupErr
			}
		}
		return realAppendEvents(events)
	}

	if err := jm.close(); !errors.Is(err, cleanupErr) {
		t.Fatalf("close error = %v, want watch cleanup error", err)
	}

	st, err := jobstore.OpenNoSync(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()
	recs, err := st.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := recs[rec.JobID]
	if got.Status != jobstore.StatusCancelled || got.Reason != "stopped_by_parent" {
		t.Fatalf("record = %+v, want cancelled/stopped_by_parent despite watch cleanup failure", got)
	}
}

func TestJobManagerCreateDoesNotPersistWhenOutputOpenFails(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	outputDir := filepath.Join(jm.dir, "jobs")
	if err := os.RemoveAll(outputDir); err != nil {
		t.Fatalf("remove jobs dir: %v", err)
	}
	if err := os.WriteFile(outputDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("replace jobs dir: %v", err)
	}

	if _, err := jm.createShell(createShellOpts{Command: "x"}); err == nil {
		t.Fatal("createShell succeeded with invalid output dir")
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("records = %+v, want none", recs)
	}
}

func TestJobManagerFinalize(t *testing.T) {
	t.Parallel()
	var queued []delivery.JobNotification
	jm, err := newJobManager(t.TempDir(), jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		queued = append(queued, n)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)

	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done := runningJobByID(t, jm, rec.JobID).Done()
	_, _ = runningJobByID(t, jm, rec.JobID).Output.Append([]byte("hello\n"))

	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	select {
	case <-done:
	default:
		t.Fatal("done was not closed")
	}
	if jm.runs.Get(rec.JobID) != nil {
		t.Fatal("job still running")
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := recs[rec.JobID]
	if got.Status != jobstore.StatusCompleted || got.Reason != "exit_zero" || got.OutputBytes != int64(len("hello\n")) {
		t.Fatalf("record = %+v", got)
	}
	if got.NotifyState != jobstore.NotifyPending {
		t.Fatalf("notify state = %q, want pending", got.NotifyState)
	}
	if len(queued) != 1 || queued[0].JobID != rec.JobID || queued[0].Status != string(jobstore.StatusCompleted) {
		t.Fatalf("queued = %+v", queued)
	}
}

func TestJobManagerFinalizeFinishAppendFailureKeepsRuntime(t *testing.T) {
	t.Parallel()
	var queued []delivery.JobNotification
	jm, err := newJobManager(t.TempDir(), jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		queued = append(queued, n)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done := runningJobByID(t, jm, rec.JobID).Done()

	appendErr := errors.New("finish append failed")
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobFinished {
			return appendErr
		}
		return origAppend(e)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); !errors.Is(err, appendErr) {
		t.Fatalf("finalize error = %v, want %v", err, appendErr)
	}
	select {
	case <-done:
		t.Fatal("done closed after failed terminal append")
	default:
	}
	if jm.runs.Get(rec.JobID) == nil {
		t.Fatal("job removed after failed terminal append")
	}
	if _, err := runningJobByID(t, jm, rec.JobID).Output.Append([]byte("still running\n")); err != nil {
		t.Fatalf("output append after failed terminal append: %v", err)
	}
	if len(queued) != 0 {
		t.Fatalf("queued = %+v, want none", queued)
	}

	jm.appendEvent = origAppend
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("retry finalize: %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("done was not closed after retry")
	}
}

func TestJobManagerFinalizePendingAppendFailureCanRetryWithSameGeneration(t *testing.T) {
	t.Parallel()
	var queued []delivery.JobNotification
	jm, err := newJobManager(t.TempDir(), jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		queued = append(queued, n)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done := runningJobByID(t, jm, rec.JobID).Done()

	appendErr := errors.New("pending append failed")
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobNotificationPending {
			return appendErr
		}
		return origAppend(e)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); !errors.Is(err, appendErr) {
		t.Fatalf("finalize error = %v, want %v", err, appendErr)
	}
	select {
	case <-done:
		t.Fatal("done closed after failed notification-pending append")
	default:
	}
	if jm.runs.Get(rec.JobID) == nil {
		t.Fatal("job removed after failed notification-pending append")
	}
	if len(queued) != 0 {
		t.Fatalf("queued = %+v, want none", queued)
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got := recs[rec.JobID]
	if got.Status != jobstore.StatusCompleted {
		t.Fatalf("status = %q, want completed", got.Status)
	}
	if got.NotifyState != jobstore.NotifyNotArmed {
		t.Fatalf("notify state = %q, want not_armed", got.NotifyState)
	}
	jobs := jm.listing().List(jobview.Filter{})
	if len(jobs) != 1 || jobs[0].Status != jobstore.StatusCompleted {
		t.Fatalf("list during retry window = %+v", jobs)
	}
	firstGeneration := got.TerminalGen
	if firstGeneration == "" {
		t.Fatal("terminal generation is empty")
	}

	jm.appendEvent = origAppend
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("retry finalize: %v", err)
	}
	select {
	case <-done:
	default:
		t.Fatal("done was not closed after retry")
	}
	if jm.runs.Get(rec.JobID) != nil {
		t.Fatal("job still running after retry")
	}
	if len(queued) != 1 || queued[0].JobID != rec.JobID {
		t.Fatalf("queued = %+v, want one job notification", queued)
	}
	recs, err = jm.store.Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got = recs[rec.JobID]
	if got.NotifyState != jobstore.NotifyPending {
		t.Fatalf("notify state after retry = %q, want pending", got.NotifyState)
	}
	if got.TerminalGen != firstGeneration {
		t.Fatalf("terminal generation after retry = %q, want %q", got.TerminalGen, firstGeneration)
	}
}

func TestJobManagerFinalizeConcurrentArmDoesNotDoubleNotify(t *testing.T) {
	t.Parallel()
	var queued atomic.Int32
	jm, err := newJobManager(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {
		queued.Add(1)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done := runningJobByID(t, jm, rec.JobID).Done()

	pendingStarted := make(chan struct{})
	releasePending := make(chan struct{})
	var pendingAppends atomic.Int32
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobNotificationPending {
			if pendingAppends.Add(1) == 1 {
				close(pendingStarted)
				<-releasePending
			}
		}
		return origAppend(e)
	}

	errc := make(chan error, 1)
	go func() {
		errc <- jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil)
	}()

	select {
	case <-pendingStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first pending append")
	}
	waitErrc := make(chan error, 1)
	go func() {
		waitErrc <- jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil)
	}()
	select {
	case err := <-waitErrc:
		t.Fatalf("concurrent finalize returned before pending append completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if got := pendingAppends.Load(); got != 1 {
		t.Fatalf("pending appends before release = %d, want 1", got)
	}

	close(releasePending)
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("first finalize: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first finalize")
	}
	select {
	case err := <-waitErrc:
		if err != nil {
			t.Fatalf("concurrent finalize: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for concurrent finalize")
	}
	select {
	case <-done:
	default:
		t.Fatal("done was not closed")
	}
	if jm.runs.Get(rec.JobID) != nil {
		t.Fatal("job still running")
	}
	if got := pendingAppends.Load(); got != 1 {
		t.Fatalf("pending appends = %d, want 1", got)
	}
	if got := queued.Load(); got != 1 {
		t.Fatalf("queued = %d, want 1", got)
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if recs[rec.JobID].NotifyState != jobstore.NotifyPending {
		t.Fatalf("notify state = %q, want pending", recs[rec.JobID].NotifyState)
	}
}

func TestJobManagerFinalizeConcurrentArmWaitsForPendingFailure(t *testing.T) {
	t.Parallel()
	var queued atomic.Int32
	jm, err := newJobManager(t.TempDir(), jobtest.OwnerSessionID, func(delivery.JobNotification) {
		queued.Add(1)
	})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	done := runningJobByID(t, jm, rec.JobID).Done()

	appendErr := errors.New("pending append failed")
	pendingStarted := make(chan struct{})
	releasePending := make(chan struct{})
	var pendingAppends atomic.Int32
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobNotificationPending {
			if pendingAppends.Add(1) == 1 {
				close(pendingStarted)
				<-releasePending
				return appendErr
			}
		}
		return origAppend(e)
	}

	errc := make(chan error, 1)
	go func() {
		errc <- jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil)
	}()

	select {
	case <-pendingStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first pending append")
	}
	waitErrc := make(chan error, 1)
	go func() {
		waitErrc <- jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil)
	}()
	select {
	case err := <-waitErrc:
		t.Fatalf("concurrent finalize returned before pending append failed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releasePending)
	select {
	case err := <-errc:
		if !errors.Is(err, appendErr) {
			t.Fatalf("first finalize error = %v, want %v", err, appendErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first finalize")
	}
	select {
	case err := <-waitErrc:
		if !errors.Is(err, appendErr) {
			t.Fatalf("concurrent finalize error = %v, want %v", err, appendErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for concurrent finalize")
	}
	select {
	case <-done:
		t.Fatal("done closed after failed notification-pending append")
	default:
	}
	if jm.runs.Get(rec.JobID) == nil {
		t.Fatal("job removed after failed notification-pending append")
	}
	if got := pendingAppends.Load(); got != 1 {
		t.Fatalf("pending appends = %d, want 1", got)
	}
	if got := queued.Load(); got != 0 {
		t.Fatalf("queued = %d, want 0", got)
	}
}

func TestJobManagerArmPendingTerminalNotificationsRecoversAfterRestart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	jm, err := newJobManager(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	appendErr := errors.New("pending append failed")
	origAppend := jm.appendEvent
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobNotificationPending {
			return appendErr
		}
		return origAppend(e)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); !errors.Is(err, appendErr) {
		t.Fatalf("finalize error = %v, want %v", err, appendErr)
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	firstGeneration := recs[rec.JobID].TerminalGen
	if recs[rec.JobID].NotifyState != jobstore.NotifyNotArmed || firstGeneration == "" {
		t.Fatalf("record before recovery = %+v", recs[rec.JobID])
	}

	var queued []delivery.JobNotification
	restarted, err := newJobManager(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		queued = append(queued, n)
	})
	if err != nil {
		t.Fatalf("restart newJobManager: %v", err)
	}
	freezeClockAt(restarted, time.Unix(1001, 0).UTC())

	if err := restarted.armPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm pending: %v", err)
	}
	recs, err = restarted.store.Load()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got := recs[rec.JobID]
	if got.NotifyState != jobstore.NotifyPending {
		t.Fatalf("notify state = %q, want pending", got.NotifyState)
	}
	if got.TerminalGen != firstGeneration {
		t.Fatalf("terminal generation = %q, want %q", got.TerminalGen, firstGeneration)
	}
	if len(queued) != 1 || queued[0].JobID != rec.JobID || queued[0].Status != string(jobstore.StatusCompleted) {
		t.Fatalf("queued = %+v", queued)
	}
}

func TestJobManagerArmPendingTerminalNotificationsEnqueuesAlreadyPending(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	jm, err := newJobManager(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if recs[rec.JobID].NotifyState != jobstore.NotifyPending {
		t.Fatalf("notify state before restart = %q, want pending", recs[rec.JobID].NotifyState)
	}

	var queued []delivery.JobNotification
	restarted, err := newJobManager(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		queued = append(queued, n)
	})
	if err != nil {
		t.Fatalf("restart newJobManager: %v", err)
	}
	restarted.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobNotificationPending {
			t.Fatalf("unexpected pending append for already-pending record: %+v", e)
		}
		return restarted.store.Append(e)
	}

	if err := restarted.armPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm pending: %v", err)
	}
	if len(queued) != 1 || queued[0].JobID != rec.JobID || queued[0].Status != string(jobstore.StatusCompleted) {
		t.Fatalf("queued = %+v", queued)
	}
}

func TestJobManagerArmPendingTerminalNotificationsSkipsDelivered(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	jm, err := newJobManager(stateDir, jobtest.OwnerSessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	freezeClock(jm)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := jm.store.Append(jobstore.Event{
		Kind:        jobstore.EventJobNotificationDelivered,
		TS:          jm.now(),
		JobID:       rec.JobID,
		TerminalGen: recs[rec.JobID].TerminalGen,
	}); err != nil {
		t.Fatalf("append delivered: %v", err)
	}

	var queued []delivery.JobNotification
	restarted, err := newJobManager(stateDir, jobtest.OwnerSessionID, func(n delivery.JobNotification) {
		queued = append(queued, n)
	})
	if err != nil {
		t.Fatalf("restart newJobManager: %v", err)
	}
	if err := restarted.armPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm pending: %v", err)
	}
	if len(queued) != 0 {
		t.Fatalf("queued = %+v, want none", queued)
	}
}

func TestJobManagerCloseClosesStoreAfterRuntimeWaitTimeout(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	run := job.NewRun(&jobstore.JobRecord{JobID: "job_hung"}, nil, nil)
	jm.runs.Put(run)

	start := time.Now()
	err := jm.close()
	if err == nil {
		t.Fatal("close error = nil, want timeout")
	}
	if time.Since(start) > 6*time.Second {
		t.Fatal("close waited longer than expected")
	}
	if jm.runs.Len() != 0 {
		t.Fatalf("running jobs after timed-out close = %d, want 0", jm.runs.Len())
	}
	if _, loadErr := jm.store.Load(); !errors.Is(loadErr, jobstore.ErrStoreClosed) {
		t.Fatalf("store.Load after timed-out close err = %v, want ErrStoreClosed", loadErr)
	}
}

// TestCloseRuntimeStateSettlesOnInheritedCloseBudget pins LIFE-04: the
// running-job wait must honor the shared close-cascade context passed in from
// the session close, rather than minting a fresh closeGrace window that a serial
// child teardown could renew once per child. Virtual time never advances, so
// only the inherited budget (a real context, cancelled here) can settle the
// wait; a regression that ignored ctx would hang on closeGrace instead.
func TestCloseRuntimeStateSettlesOnInheritedCloseBudget(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	// A long local grace: only the inherited deadline may settle the wait, so a
	// regression cannot pass by merely waiting out a short closeGrace.
	jm.closeGrace = time.Hour

	held := newDelayedSuccessStreamingExecutor()
	releaseHeld := sync.OnceFunc(func() { close(held.release) })
	t.Cleanup(releaseHeld)
	res := runShell(context.Background(), jm, held, shelltool.Request{Command: "held", Background: true})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want a held background job", res)
	}
	if _, live := shellDoneChannel(jm, res.JobID); !live {
		t.Fatalf("job %s is not in the running map before close", res.JobID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blockedBefore := clk.BlockedCount()
	resultCh := make(chan error, 1)
	go func() { resultCh <- jm.closeRuntimeState(ctx) }()
	// Wait until closeRuntimeState has parked on its closeGrace timer. Virtual
	// time never advances, so without the inherited context the wait can never
	// settle and the select below is the only escape.
	clk.BlockUntil(blockedBefore + 1)
	select {
	case err := <-resultCh:
		t.Fatalf("closeRuntimeState settled before the inherited budget expired: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-resultCh:
		if err == nil || !strings.Contains(err.Error(), "timed out waiting for running jobs") {
			t.Fatalf("closeRuntimeState = %v, want inherited-budget abandon", err)
		}
	case <-time.After(10 * time.Second):
		releaseHeld()
		t.Fatal("closeRuntimeState did not settle on the inherited close budget")
	}

	if _, stillRunning := jm.jobDone(res.JobID); stillRunning {
		t.Fatalf("job %s was not abandoned when the inherited budget expired", res.JobID)
	}
}

// holdFinishingJob finalizes a job and holds it where it has left the running
// map but has not signaled done: inside the enqueue of its owner notice. The
// returned func lets it finish.
func holdFinishingJob(t *testing.T) (*jobManager, func()) {
	t.Helper()
	jm := newTestJM(t)
	held := make(chan struct{})
	jm.enqueue = func(delivery.JobNotification) { <-held }
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	go func() {
		exitCode := 0
		if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &exitCode); err != nil {
			t.Errorf("finalize: %v", err)
		}
	}()
	synctest.Wait()

	if _, running := jm.jobDone(rec.JobID); running {
		t.Fatal("the held job is still in the running map")
	}
	return jm, func() { close(held) }
}

// A finishing job closes its output and tells its owner after it has left the
// running map. Close returns to a caller that may delete the session's
// directory, so it waits for that work too.
func TestCloseRuntimeStateWaitsForAFinishingJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jm, release := holdFinishingJob(t)

		closed := make(chan error, 1)
		go func() { closed <- jm.closeRuntimeState(context.Background()) }()
		synctest.Wait()
		select {
		case err := <-closed:
			release()
			t.Fatalf("closeRuntimeState returned (%v) while a job was still finishing", err)
		default:
		}

		release()
		if err := <-closed; err != nil {
			t.Fatalf("closeRuntimeState = %v after the job finished, want nil", err)
		}
	})
}

// A job that never finishes holds close no longer than a running one does.
func TestCloseRuntimeStateStopsWaitingForAStuckFinishingJob(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		jm, release := holdFinishingJob(t)
		defer release()

		started := time.Now()
		if err := jm.closeRuntimeState(context.Background()); err == nil {
			t.Fatal("closeRuntimeState reported a clean close with a job still finishing")
		}
		if waited := time.Since(started); waited != jm.closeGrace {
			t.Fatalf("closeRuntimeState waited %v, want the close grace of %v", waited, jm.closeGrace)
		}
	})
}

// A job that finished before close began is not one close can time out on, even
// when earlier teardown steps have spent the whole budget.
func TestCloseRuntimeStateIgnoresAJobThatAlreadyFinished(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	finishRunningTestJob(t, jm, rec.JobID)
	spent, cancel := context.WithCancel(context.Background())
	cancel()

	// The finished job and the spent budget are both ready, and select picks
	// between ready cases at random, so one clean close proves nothing.
	for range 64 {
		if err := jm.closeRuntimeState(spent); err != nil {
			t.Fatalf("closeRuntimeState = %v with no unfinished job", err)
		}
	}
}

// TestResolveDelegateRestoreProfileRef_NilResolver_MismatchedProfile covers
// the nil-resolver path where profileID differs from base.ID() (lines 130-132).
func TestResolveDelegateRestoreProfileRef_NilResolver_MismatchedProfile(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{}
	_, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err == nil {
		t.Fatal("expected error for mismatched profileID with nil resolver")
	}
}

// TestResolveDelegateRestoreProfileRef_NilResolver_MatchingProfile covers
// the nil-resolver path where profileID matches base.ID() (lines 133).
func TestResolveDelegateRestoreProfileRef_NilResolver_MatchingProfile(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{}
	p, err := s.resolveDelegateRestoreProfileRef(base, base.ID(), "claude-3.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil profile")
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverError covers the resolver
// returning an error (lines 118-120).
func TestResolveDelegateRestoreProfileRef_ResolverError(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return nil, errors.New("resolver boom")
		},
	}
	_, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err == nil || err.Error() != "resolver boom" {
		t.Fatalf("expected resolver error, got %v", err)
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverNilProfile covers the resolver
// returning a nil profile (lines 122-123).
func TestResolveDelegateRestoreProfileRef_ResolverNilProfile(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return nil, nil
		},
	}
	_, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err == nil {
		t.Fatal("expected error for nil resolved profile")
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverSameID covers the resolver
// returning a profile with the same ID as base (lines 125, 128).
func TestResolveDelegateRestoreProfileRef_ResolverSameID(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	resolved := newAnthropicProfile("claude-3.5")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return resolved, nil
		},
	}
	p, err := s.resolveDelegateRestoreProfileRef(base, base.ID(), "claude-3.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil profile")
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverDifferentID covers the resolver
// returning a profile with a different ID from base, triggering
// WithCommunicateOverridesFrom (lines 125-127).
func TestResolveDelegateRestoreProfileRef_ResolverDifferentID(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	resolved := provider.NewOpenAIProfile("gpt-4")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return resolved, nil
		},
	}
	p, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil profile")
	}
	if p.ID() == base.ID() {
		t.Fatal("expected different ID after WithCommunicateOverridesFrom")
	}
}

// TestDelegateWorktreeReport_EmptyWorkDir covers the empty working-directory
// path (line 189-191).
func TestDelegateWorktreeReport_EmptyWorkDir(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.delegateWorktreeReport("worktree", ""); got != nil {
		t.Fatalf("expected nil for empty workdir, got %+v", got)
	}
	if got := s.delegateWorktreeReport("worktree", "  "); got != nil {
		t.Fatalf("expected nil for whitespace workdir, got %+v", got)
	}
}

// TestUseDelegateWorktreeControlPolicy_CustomPolicy covers the custom policy
// path (lines 248-249).
func TestUseDelegateWorktreeControlPolicy_CustomPolicy(t *testing.T) {
	orig := delegateWorktreeControlPolicy
	called := false
	delegateWorktreeControlPolicy = func(env *execenv.LocalExecutionEnvironment, mainRoot string) error {
		called = true
		return errors.New("custom policy error")
	}
	defer func() { delegateWorktreeControlPolicy = orig }()

	s := &Session{}
	err := s.useDelegateWorktreeControlPolicy(nil, "/some/root")
	if !called {
		t.Fatal("expected custom policy to be called")
	}
	if err == nil || !strings.Contains(err.Error(), "custom policy error") {
		t.Fatalf("error = %v, want custom policy error", err)
	}
}

// TestValidGrantRange covers the validGrantRange function (lines 150-154).
func TestValidGrantRange(t *testing.T) {
	t.Parallel()
	if got := validGrantRange(0); got != "0" {
		t.Fatalf("validGrantRange(0) = %q, want '0'", got)
	}
	if got := validGrantRange(1); got != "0" {
		t.Fatalf("validGrantRange(1) = %q, want '0'", got)
	}
	if got := validGrantRange(5); got != "0..4" {
		t.Fatalf("validGrantRange(5) = %q, want '0..4'", got)
	}
}

// TestValidateDelegateGrant covers the validateDelegateGrant function
// (lines 157-158).
func TestValidateDelegateGrant(t *testing.T) {
	t.Parallel()
	// requested < own: valid.
	ok, rangeStr := validateDelegateGrant(2, 5)
	if !ok || rangeStr != "0..4" {
		t.Fatalf("validateDelegateGrant(2, 5) = (%v, %q), want (true, '0..4')", ok, rangeStr)
	}
	// requested >= own: invalid.
	ok, rangeStr = validateDelegateGrant(5, 5)
	if ok || rangeStr != "0..4" {
		t.Fatalf("validateDelegateGrant(5, 5) = (%v, %q), want (false, '0..4')", ok, rangeStr)
	}
}

// A stop that finds the job already ended by something other than the stop
// reports that end as completed_during_stop, whichever terminal status the
// job's own finish recorded.
func TestClassifyStopOutcomeReportsAJobsOwnEndAsCompletedDuringStop(t *testing.T) {
	t.Parallel()
	for _, status := range []jobstore.Status{
		jobstore.StatusFailed,
		jobstore.StatusStopped,
		jobstore.StatusCommandExitedNonzero,
		jobstore.StatusCommandKilled,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			got := jobview.ClassifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: status})
			if got != "completed_during_stop" {
				t.Fatalf("jobview.ClassifyStopOutcome(running, %s) = %q, want completed_during_stop", status, got)
			}
		})
	}
}

// TestClassifyStopOutcome covers all branches of classifyStopOutcome.
func TestClassifyStopOutcome(t *testing.T) {
	t.Parallel()
	// Previous terminal.
	if got := jobview.ClassifyStopOutcome(jobstore.StatusCompleted, &jobstore.JobRecord{Status: jobstore.StatusCompleted}); got != "already_terminal" {
		t.Fatalf("already terminal: %q", got)
	}
	// Nil record.
	if got := jobview.ClassifyStopOutcome(jobstore.StatusRunning, nil); got != "stop_requested" {
		t.Fatalf("nil rec: %q", got)
	}
	// Non-terminal record.
	if got := jobview.ClassifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusRunning}); got != "stop_requested" {
		t.Fatalf("non-terminal: %q", got)
	}
	// Cancelled by request.
	if got := jobview.ClassifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusCancelled}); got != "cancelled_by_request" {
		t.Fatalf("cancelled: %q", got)
	}
	// Completed during stop.
	if got := jobview.ClassifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusCompleted}); got != "completed_during_stop" {
		t.Fatalf("completed: %q", got)
	}
}

func readJobListEntry(t *testing.T, s *Session, jobID string) jobListToolEntry {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "list",
		Name:      "job_list",
		Arguments: json.RawMessage(`{"include_nested":true,"status":["running","completed","failed","cancelled","stopped"]}`),
	})
	if res.IsError {
		t.Fatalf("job_list returned error: %s", res.Output)
	}
	var out jobListToolOutput
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal job_list output: %v (output: %s)", err, res.Output)
	}
	entry := findJobListToolOutput(out.Jobs, jobID)
	if entry == nil {
		t.Fatalf("job_list missing job %q; jobs = %+v", jobID, out.Jobs)
	}
	return *entry
}

func readJobStatus(t *testing.T, s *Session, jobID string) jobStatusToolOutput {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "status",
		Name:      "job_status",
		Arguments: json.RawMessage(fmt.Sprintf(`{"job_id":%q}`, jobID)),
	})
	if res.IsError {
		t.Fatalf("job_status returned error: %s", res.Output)
	}
	var out jobStatusToolOutput
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal job_status: %v (output: %s)", err, res.Output)
	}
	return out
}

type jobStatusToolOutput struct {
	JobID              string `json:"job_id"`
	Kind               string `json:"kind"`
	Status             string `json:"status"`
	Phase              string `json:"phase"`
	Reason             string `json:"reason"`
	RunningForMS       int64  `json:"running_for_ms"`
	DurationMS         int64  `json:"duration_ms"`
	QuietForMS         int64  `json:"quiet_for_ms"`
	StartedAt          string `json:"started_at"`
	EndedAt            string `json:"ended_at"`
	LastEventAt        string `json:"last_event_at"`
	TranscriptRef      string `json:"transcript_ref"`
	NotificationStatus string `json:"notification_status"`
}

func TestJobStatusRunningShellProjectsSupervisionFields(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(5000, 0).UTC())
	s := newSession(t, withConfig(SessionConfig{clock: clk}))
	jm := s.jobManager

	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	clk.Advance(90 * time.Second)
	out := readJobStatus(t, s, rec.JobID)
	if out.JobID != rec.JobID {
		t.Fatalf("job_id = %q, want %q", out.JobID, rec.JobID)
	}
	if out.Kind != "shell" {
		t.Fatalf("kind = %q, want shell", out.Kind)
	}
	if out.Status != "running" {
		t.Fatalf("status = %q, want running", out.Status)
	}
	if out.Phase != "process_running" {
		t.Fatalf("phase = %q, want process_running", out.Phase)
	}
	if out.RunningForMS != 90000 {
		t.Fatalf("running_for_ms = %d, want 90000", out.RunningForMS)
	}
	if out.QuietForMS != 90000 {
		t.Fatalf("quiet_for_ms = %d, want 90000", out.QuietForMS)
	}
	if out.TranscriptRef != "job:"+rec.JobID {
		t.Fatalf("transcript_ref = %q, want job:%s", out.TranscriptRef, rec.JobID)
	}
	if out.StartedAt == "" || out.LastEventAt == "" {
		t.Fatalf("missing timestamps: %+v", out)
	}
	if out.NotificationStatus != "" {
		t.Fatalf("notification_status leaked into normal status: %+v", out)
	}

	run := runningJobByID(t, jm, rec.JobID)
	jm.mu.Lock()
	run.Rec.Phase = "live_phase"
	jm.mu.Unlock()
	if live := readJobStatus(t, s, rec.JobID); live.Phase != "live_phase" {
		t.Fatalf("explicit live phase = %q, want live_phase", live.Phase)
	}

	jm.mu.Lock()
	run.Rec.Phase = ""
	jm.mu.Unlock()
	if fallback := readJobStatus(t, s, rec.JobID); fallback.Phase != "process_running" {
		t.Fatalf("default shell phase = %q, want process_running", fallback.Phase)
	}
}

func TestJobListRowsIncludeStatusSupervisionFields(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(6000, 0).UTC())
	s := newSession(t, withConfig(SessionConfig{clock: clk}))
	jm := s.jobManager

	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	clk.Advance(3 * time.Second)
	entry := readJobListEntry(t, s, rec.JobID)
	if entry.Kind != "shell" {
		t.Fatalf("kind = %q, want shell", entry.Kind)
	}
	if entry.Phase != "process_running" {
		t.Fatalf("phase = %q, want process_running", entry.Phase)
	}
	if entry.RunningForMS != 3000 {
		t.Fatalf("running_for_ms = %d, want 3000", entry.RunningForMS)
	}
	if entry.QuietForMS != 3000 {
		t.Fatalf("quiet_for_ms = %d, want 3000", entry.QuietForMS)
	}
	if entry.TranscriptRef == nil || *entry.TranscriptRef != "job:"+rec.JobID {
		t.Fatalf("transcript_ref = %v, want job:%s", entry.TranscriptRef, rec.JobID)
	}
}

func TestJobListLastActivityAdvancesWithShellOutput(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(1000, 0).UTC())
	s := newSession(t, withConfig(SessionConfig{clock: clk}))
	jm := s.jobManager

	rec, err := jm.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, jm, rec.JobID) })

	start := readJobListEntry(t, s, rec.JobID)
	if start.LastActivity == nil || *start.LastActivity != start.StartedAt {
		t.Fatalf("initial last_activity = %v, want StartedAt %q", start.LastActivity, start.StartedAt)
	}

	clk.Advance(5 * time.Minute)
	run := runningJobByID(t, jm, rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.Output, []byte("progress\n")); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}

	after := readJobListEntry(t, s, rec.JobID)
	if after.LastActivity == nil {
		t.Fatal("after output, last_activity is nil")
	}
	want := clk.Now().Format(time.RFC3339Nano)
	if *after.LastActivity != want {
		t.Fatalf("last_activity after output = %q, want %q", *after.LastActivity, want)
	}
	if *after.LastActivity == *start.LastActivity {
		t.Fatalf("last_activity did not advance after output: %q", *after.LastActivity)
	}
}

func TestJobListTerminalLastActivityFallsBackToEndedAt(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClockAt(time.Unix(4000, 0).UTC())
	s := newSession(t, withConfig(SessionConfig{clock: clk}))
	jm := s.jobManager

	rec, err := jm.createShell(createShellOpts{Command: "true"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	clk.Advance(2 * time.Minute)
	finishRunningTestJob(t, jm, rec.JobID)

	entry := readJobListEntry(t, s, rec.JobID)
	if entry.EndedAt == nil || entry.LastActivity == nil {
		t.Fatalf("terminal job row missing ended_at or last_activity: %+v", entry)
	}
	if *entry.LastActivity != *entry.EndedAt {
		t.Fatalf("terminal last_activity = %q, want EndedAt fallback %q", *entry.LastActivity, *entry.EndedAt)
	}
	if *entry.LastActivity == entry.StartedAt {
		t.Fatalf("terminal last_activity fell back to StartedAt %q, want EndedAt %q", entry.StartedAt, *entry.EndedAt)
	}
}

func TestQuietWatchdogMessageNamesProductionWindow(t *testing.T) {
	t.Parallel()
	last := time.Unix(1000, 0).UTC()
	msg := quietWatchdogMessage(10*time.Minute, last)
	if !strings.HasPrefix(msg, "quiet for 10m;") {
		t.Fatalf("production quiet message = %q, want it to start with %q", msg, "quiet for 10m;")
	}
	if !strings.Contains(msg, last.Format(time.RFC3339Nano)) {
		t.Fatalf("quiet message = %q, want it to carry last activity %q", msg, last.Format(time.RFC3339Nano))
	}
}

func TestJobTreeRevisionSharedAcrossSpawnAndRestore(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	root := newSession(t,
		withClient(client),
		withDir(stateDir),
		withConfig(SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 3,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)

	childPrepared := prepareStableChild(t, root, delegateArgs{Task: "child task"})
	defer childPrepared.runCancel()
	child := childPrepared.sub.sess
	defer child.Close()
	if child.jobActivityClock != root.jobActivityClock {
		t.Fatal("child did not inherit root tree clock")
	}

	grandPrepared := prepareStableChild(t, child, delegateArgs{Task: "grandchild task"})
	defer grandPrepared.runCancel()
	grandchild := grandPrepared.sub.sess
	defer grandchild.Close()
	if grandchild.jobActivityClock != root.jobActivityClock {
		t.Fatal("grandchild did not inherit root tree clock")
	}

	rootStarted := createShellAndReadJobStarted(t, root, "printf root")
	// Creating the delegates advanced the tree's revision already; every job
	// after this one must advance the same counter by exactly one.
	baseRevision := rootStarted.TreeRevision
	if rootStarted.RootSessionID != root.ID() || baseRevision < 1 {
		t.Fatalf("root started=%+v, want root_session_id=%q and a positive revision", rootStarted, root.ID())
	}

	childStarted := createShellAndReadJobStarted(t, child, "printf child")
	if childStarted.RootSessionID != root.ID() || childStarted.TreeRevision != baseRevision+1 {
		t.Fatalf("child started=%+v, want root_session_id=%q revision=%d", childStarted, root.ID(), baseRevision+1)
	}

	grandStarted := createShellAndReadJobStarted(t, grandchild, "printf grandchild")
	if grandStarted.RootSessionID != root.ID() || grandStarted.TreeRevision != baseRevision+2 {
		t.Fatalf("grandchild started=%+v, want root_session_id=%q revision=%d", grandStarted, root.ID(), baseRevision+2)
	}

	childMeta := child.Meta()
	child.Close()
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		childMeta,
		RestoreSessionConfig{StateDir: stateDir, spawn: child.cfg.spawn},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()
	if restored.jobActivityClock != root.jobActivityClock {
		t.Fatal("restored child did not inherit root tree clock")
	}

	restoredStarted := createShellAndReadJobStarted(t, restored, "printf restored")
	if restoredStarted.RootSessionID != root.ID() || restoredStarted.TreeRevision != baseRevision+3 {
		t.Fatalf("restored child started=%+v, want root_session_id=%q revision=%d", restoredStarted, root.ID(), baseRevision+3)
	}
}

func TestJobTreeRevisionBareChildRestoreStartsIndependentRootTree(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	root := newSession(t,
		withClient(client),
		withDir(stateDir),
		withConfig(SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 2,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)

	prepared := prepareStableChild(t, root, delegateArgs{Task: "child task"})
	defer prepared.runCancel()
	child := prepared.sub.sess
	childMeta := child.Meta()
	child.Close()

	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		childMeta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	started := createShellAndReadJobStarted(t, restored, "printf standalone")
	if started.RootSessionID != child.ID() {
		t.Fatalf("bare restored child root_session_id=%q, want independent root %q", started.RootSessionID, child.ID())
	}
}

func createShellAndReadJobStarted(t *testing.T, sess *Session, command string) events.JobStartedData {
	t.Helper()
	rec, err := sess.jobManager.createShell(createShellOpts{Command: command, Description: command})
	if err != nil {
		t.Fatalf("createShell(%q): %v", command, err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, sess.jobManager, rec.JobID) })

	deadline := time.After(30 * time.Second)
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind != events.EventJobStarted {
				continue
			}
			data, ok := ev.Data.(events.JobStartedData)
			if !ok {
				t.Fatalf("job started payload=%T", ev.Data)
			}
			return data
		case <-deadline:
			t.Fatalf("timed out waiting for job start event from %s", sess.ID())
		}
	}
}

// forwardingChild returns a child job manager whose forwarded events land in
// the returned parent job manager's journal.
func forwardingChild(t *testing.T) (parent, child *jobManager) {
	t.Helper()
	parent = newTestJM(t)
	child = newTestJM(t)
	child.parentJobID = "parent-job"
	child.forward = parent.forwardEvent
	return parent, child
}

// finishChildJob appends a started+finished pair for a background shell job to
// the child's own journal.
func finishChildJob(t *testing.T, child *jobManager, jobID, gen string) {
	t.Helper()
	started := child.now()
	ended := child.now()
	code := 0
	for _, e := range []jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, Command: "true", Background: true,
			OwnerSessionID: child.sessionID, VisibleToSession: child.sessionID, ParentJobID: "parent-job", StartedAt: &started},
		{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, ExitCode: &code, EndedAt: &ended, TerminalGen: gen},
	} {
		if err := child.store.Append(e); err != nil {
			t.Fatalf("append %s for %s: %v", e.Kind, jobID, err)
		}
	}
}

func countParentEvents(t *testing.T, parent *jobManager, kind jobstore.EventKind, jobID, gen string) int {
	t.Helper()
	events, err := parent.store.LoadEvents()
	if err != nil {
		t.Fatalf("load parent events: %v", err)
	}
	n := 0
	for _, e := range events {
		if e.Kind == kind && e.JobID == jobID && (gen == "" || e.TerminalGen == gen) {
			n++
		}
	}
	return n
}

func TestChildRestoreDoesNotReforwardDeliveredTerminalJobs(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-a")
	finishChildJob(t, child, "job-b", "gen-b")

	for range 3 {
		if err := child.recoverForwardedTerminalEvents(); err != nil {
			t.Fatalf("recover forwarded terminal events: %v", err)
		}
	}

	for jobID, gen := range map[string]string{"job-a": "gen-a", "job-b": "gen-b"} {
		if got := countParentEvents(t, parent, jobstore.EventJobStarted, jobID, ""); got != 1 {
			t.Errorf("%s: parent job_started count = %d, want 1", jobID, got)
		}
		if got := countParentEvents(t, parent, jobstore.EventJobFinished, jobID, gen); got != 1 {
			t.Errorf("%s: parent job_finished count = %d, want 1", jobID, got)
		}
	}
	recs, err := parent.store.Load()
	if err != nil {
		t.Fatalf("load parent records: %v", err)
	}
	if rec := recs["job-a"]; rec == nil || !rec.Background || rec.TerminalGen != "gen-a" {
		t.Fatalf("parent record for job-a = %+v, want background with terminal generation", rec)
	}
}

func TestChildRestoreForwardsSecondGenerationFromAnotherJournalOnce(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-1")
	if err := child.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("first recovery: %v", err)
	}

	// The child later settles the same job under a new generation.
	child2 := newTestJM(t)
	child2.parentJobID = "parent-job"
	child2.forward = parent.forwardEvent
	finishChildJob(t, child2, "job-a", "gen-2")
	for range 2 {
		if err := child2.recoverForwardedTerminalEvents(); err != nil {
			t.Fatalf("second recovery: %v", err)
		}
	}

	for _, gen := range []string{"gen-1", "gen-2"} {
		if got := countParentEvents(t, parent, jobstore.EventJobFinished, "job-a", gen); got != 1 {
			t.Errorf("parent job_finished count for %s = %d, want 1", gen, got)
		}
	}
}

func TestChildRestoreRecoversTerminalJobParentLacks(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-a")
	finishChildJob(t, child, "job-b", "gen-b")

	// The parent saw job-a start but crashed before it recorded the finish.
	started := child.now()
	if err := parent.store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-a", Type: jobstore.JobShell,
		OwnerSessionID: child.sessionID, ParentJobID: "parent-job", StartedAt: &started}); err != nil {
		t.Fatalf("seed parent: %v", err)
	}

	if err := child.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("recover forwarded terminal events: %v", err)
	}

	for jobID, gen := range map[string]string{"job-a": "gen-a", "job-b": "gen-b"} {
		if got := countParentEvents(t, parent, jobstore.EventJobStarted, jobID, ""); got != 1 {
			t.Errorf("%s: parent job_started count = %d, want 1", jobID, got)
		}
		if got := countParentEvents(t, parent, jobstore.EventJobFinished, jobID, gen); got != 1 {
			t.Errorf("%s: parent job_finished count = %d, want 1", jobID, got)
		}
	}
}

func TestChildRestoreDoesNotReforwardPendingNotification(t *testing.T) {
	parent, child := forwardingChild(t)
	finishChildJob(t, child, "job-a", "gen-a")
	finishChildJob(t, child, "job-unarmed", "gen-unarmed")
	journalJobRecord(t, child, "job-running", child.sessionID, child.parentJobID, jobstore.StatusRunning, "", "")
	if err := child.store.Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: child.now(), JobID: "job-a", TerminalGen: "gen-a"}); err != nil {
		t.Fatalf("append pending: %v", err)
	}

	for range 3 {
		if err := child.recoverForwardedTerminalEvents(); err != nil {
			t.Fatalf("recover terminal events: %v", err)
		}
		if err := child.recoverForwardedPendingNotifications(); err != nil {
			t.Fatalf("recover pending notifications: %v", err)
		}
	}

	events, err := parent.store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	var pending []jobstore.Event
	for _, e := range events {
		if e.Kind == jobstore.EventJobNotificationPending {
			pending = append(pending, e)
		}
	}
	if len(pending) != 1 || pending[0].JobID != "job-a" || pending[0].TerminalGen != "gen-a" {
		t.Fatalf("forwarded %+v, want only the pending notice for job-a once", pending)
	}
}

// TestCovOwnerJobManagerFor_NilSession covers ownerJobManagerFor nil guards.
func TestCovOwnerJobManagerFor_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	jm, rec := s.ownerJobManagerFor("job1")
	if jm != nil || rec != nil {
		t.Fatalf("nil session: jm=%v, rec=%v", jm, rec)
	}
}

// TestCovNotControllableDescendantError_NilSession covers the nil-session path.
func TestCovNotControllableDescendantError_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.notControllableDescendantError("job1"); err != nil {
		t.Fatalf("nil session should return nil, got %v", err)
	}
}

// TestCovStopNestedOrLocal_NilSession covers stopNestedOrLocal nil guard.
func TestCovStopNestedOrLocal_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	_, err := s.stopNestedOrLocal("job1")
	if err == nil {
		t.Fatal("nil session should return error")
	}
}

// TestCovLiveSubagentSession covers liveSubagentSession.
func TestCovLiveSubagentSession(t *testing.T) {
	t.Parallel()
	// nil manager — nil.
	if liveSubagentSession(nil, "child_1") != nil {
		t.Fatal("nil manager should return nil")
	}

	// Non-existent child — nil.
	mgr := newSubagentManager(nil)
	if liveSubagentSession(mgr, "nonexistent") != nil {
		t.Fatal("non-existent child should return nil")
	}
}

// TestCovForwardEvent covers forwardEvent.
func TestCovForwardEvent(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Simple event append — should succeed.
	e := jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             jm.now(),
		JobID:          "job_test",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child_session",
		Description:    "forwarded shell",
	}
	if err := jm.forwardEvent(e); err != nil {
		t.Fatalf("forwardEvent: %v", err)
	}
	forwarded, err := jm.loadStoredJob("job_test")
	if err != nil {
		t.Fatalf("load forwarded start: %v", err)
	}
	if forwarded == nil || forwarded.VisibleToSession != jm.sessionID || forwarded.OwnerSessionID != "child_session" || forwarded.Type != jobstore.JobShell || forwarded.Description != "forwarded shell" {
		t.Fatalf("forwarded start record = %+v", forwarded)
	}

	// NotificationPending event with nil enqueue — should append and not enqueue.
	jm.enqueue = nil
	if err := jm.forwardEvent(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             jm.now(),
		JobID:          "job_pending",
		Type:           jobstore.JobShell,
		OwnerSessionID: "child_session_2",
		Description:    "pending shell",
	}); err != nil {
		t.Fatalf("forward pending start: %v", err)
	}
	if err := jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          jm.now(),
		JobID:       "job_pending",
		Status:      jobstore.StatusCompleted,
		TerminalGen: "gen_1",
	}); err != nil {
		t.Fatalf("finish pending job: %v", err)
	}
	e2 := jobstore.Event{
		Kind:        jobstore.EventJobNotificationPending,
		TS:          jm.now(),
		JobID:       "job_pending",
		TerminalGen: "gen_1",
	}
	if err := jm.forwardEvent(e2); err != nil {
		t.Fatalf("forwardEvent pending: %v", err)
	}
	pendingRec, err := jm.loadStoredJob("job_pending")
	if err != nil {
		t.Fatalf("load forwarded pending event: %v", err)
	}
	if rec := pendingRec; rec == nil || rec.VisibleToSession != jm.sessionID || rec.TerminalGen != "gen_1" || rec.NotifyState != jobstore.NotifyPending {
		t.Fatalf("forwarded pending record = %+v", rec)
	}

	// A forwarded descendant-owned notification is persisted for parent
	// visibility but must never be enqueued on the parent's interruption rail.
	var queued []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { queued = append(queued, n) }
	e3 := jobstore.Event{
		Kind:        jobstore.EventJobNotificationPending,
		TS:          jm.now(),
		JobID:       "job_descendant",
		TerminalGen: "gen_2",
	}
	if err := jm.forwardEvent(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             jm.now(),
		JobID:          "job_descendant",
		Type:           jobstore.JobType(jobstore.DelegateResourceType),
		OwnerSessionID: "child_session_3",
		Description:    "descendant delegate",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jm.appendEvent(jobstore.Event{
		Kind:        jobstore.EventJobFinished,
		TS:          jm.now(),
		JobID:       "job_descendant",
		Status:      jobstore.StatusCompleted,
		TerminalGen: "gen_2",
	}); err != nil {
		t.Fatal(err)
	}
	if err := jm.forwardEvent(e3); err != nil {
		t.Fatalf("forward descendant notification: %v", err)
	}
	if len(queued) != 0 {
		t.Fatalf("parent enqueued descendant-owned forwarded notifications: %+v", queued)
	}
	descendantRec, err := jm.loadStoredJob("job_descendant")
	if err != nil {
		t.Fatalf("load descendant forwarding: %v", err)
	}
	if rec := descendantRec; rec == nil || rec.OwnerSessionID != "child_session_3" || rec.VisibleToSession != jm.sessionID || rec.Status != jobstore.StatusCompleted || rec.NotifyState != jobstore.NotifyPending || rec.TerminalGen != "gen_2" {
		t.Fatalf("persisted descendant terminal record = %+v", rec)
	}
}

type createShellOpts struct {
	Command     string
	Intent      string
	Description string
}

func (jm *jobManager) createShell(opts createShellOpts) (*jobstore.JobRecord, error) {
	release, err := jm.beginRetirementMutation("job")
	if err != nil {
		return nil, err
	}
	defer release()
	startedAt := jm.now()
	jobID, outputPath, output, err := job.CreateOutput(jm.store, jm.dir, jm.sessionID, job.MaxOutputRetentionBytes, jm.newJobID, jm.createOutput)
	if err != nil {
		return nil, err
	}
	parentJobID, parentDelegateID, _ := jm.currentJobParent()
	jobProvenance := jm.currentCausalProvenance()
	rec := &jobstore.JobRecord{
		JobID:            jobID,
		Type:             jobstore.JobShell,
		Status:           jobstore.StatusRunning,
		Command:          opts.Command,
		Intent:           opts.Intent,
		Description:      opts.Description,
		OwnerSessionID:   jm.sessionID,
		VisibleToSession: jm.sessionID,
		ParentJobID:      parentJobID,
		ParentDelegateID: parentDelegateID,
		StartedAt:        startedAt,
		Phase:            jobview.PhaseProcessRunning,
		LastActivity:     &startedAt,
		OutputPath:       outputPath,
		Provenance:       provenance.Clone(jobProvenance),
	}
	run := job.NewRun(rec, output, func() {})
	run.DurableStarted = true

	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, errJobManagerClosing
	}
	started := job.StartedEvent(rec)
	if err := jm.appendEvent(started); err != nil {
		jm.mu.Unlock()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, err
	}
	if err := jm.forwardLocked(started); err != nil {
		_ = output.Close()
		if terminalErr := job.AppendStartForwardFailure(rec, output, jm.now, jm.appendEvent); terminalErr != nil {
			run.ForwardDisabled = true
			jm.runs.Put(run)
			jm.mu.Unlock()
			go jm.shellFinalization(jobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.clock)
			return nil, errors.Join(err, terminalErr)
		}
		jm.mu.Unlock()
		return nil, errors.Join(errDelayedShellStartForwardFailed, err)
	}
	jm.runs.Put(run)
	jm.mu.Unlock()
	jm.emitJobStarted(started, run)
	return rec, nil
}

func runningJobByID(t *testing.T, jm *jobManager, jobID string) *job.Run {
	t.Helper()
	run, _, err := jm.recordForRead(jobID)
	if err != nil || run == nil {
		t.Fatalf("job %q is not running", jobID)
	}
	return run
}

func loadStoredJobs(jm *jobManager) (map[string]*jobstore.JobRecord, error) {
	return jm.store.Load()
}

// shellDoneChannel returns the running job's done channel, which
// armFinalizedJob closes only after the owner notification is enqueued, and
// false when the job is no longer in the run registry.
func shellDoneChannel(jm *jobManager, jobID string) (<-chan struct{}, bool) {
	return jm.jobDone(jobID)
}

func s1cov_writeJobLog(t *testing.T, stateDir, sessID string, events ...jobstore.Event) string {
	t.Helper()
	dir := jobsDir(stateDir, sessID)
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

// activityJobListLen returns how many records a list projects across every
// session, shell and unsupported alike.
func activityJobListLen(list *jobstore.List) int {
	counts := list.Counts("")
	return counts.Shell + counts.Unsupported
}

// finishRunningTestJob completes a test shell through the real job-manager
// finalization path and waits for its durable completion boundary.
func finishRunningTestJob(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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

func newShellTestRig(t *testing.T) (*jobManager, execenv.StreamingExecutor) {
	t.Helper()
	jm := newTestJM(t)
	env := &execenv.LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	return jm, env
}

func newFakeClockShellTestRig(t *testing.T) (*jobManager, execenv.StreamingExecutor, *agenttest.FakeClock) {
	t.Helper()
	jm, env := newShellTestRig(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	return jm, env, clk
}

// waitForShellDone blocks until jobID has finished. Finalization removes the
// job from jm.runs before it resolves the stable-delegate receipt, enqueues
// the owner notification and closes done, so absence from the run registry is
// not a finish signal: a job that has already left it settles on its shell
// receipt and on the end of its notice emission instead. The emission spans
// the output's close, which can still write into the job's directory.
func waitForShellDone(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	done, live := shellDoneChannel(jm, jobID)
	if !live {
		waitForShellReceiptResolved(t, jm, jobID)
		testwait.Until(t, "job "+jobID+" to finish emitting its notices", func() bool {
			return !jm.hasNoticeEmissionInFlight()
		})
		return
	}

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("job %s did not finish", jobID)
	}
}

// waitForAllJobsSettled blocks until every running or finishing job on jm has
// closed its done channel and finished emitting notices, so a session can close
// without racing its testCloseGrace deadline against already-released test jobs.
func waitForAllJobsSettled(t *testing.T, jm *jobManager) {
	t.Helper()
	if jm == nil {
		return
	}
	jm.mu.Lock()
	dones := make([]<-chan struct{}, 0, jm.runs.Len())
	for _, run := range jm.runs.All() {
		if run != nil && run.Done() != nil {
			dones = append(dones, run.Done())
		}
	}
	for done := range jm.runs.Finishing() {
		if done != nil && !supervision.ChannelClosed(done) {
			dones = append(dones, done)
		}
	}
	jm.mu.Unlock()

	for _, done := range dones {
		testwait.Receive(t, "released background job to finish", done)
	}
	testwait.Until(t, "all background jobs and notice emissions to settle", func() bool {
		jm.mu.Lock()
		busy := jm.runs.Len() > 0
		if !busy {
			for done := range jm.runs.Finishing() {
				if !supervision.ChannelClosed(done) {
					busy = true
					break
				}
			}
		}
		jm.mu.Unlock()
		return !busy && !jm.hasNoticeEmissionInFlight()
	})
}

// waitForShellReceiptResolved blocks until the stable-delegate controller holds
// no shell receipt for jobID. The receipt is the one piece of a finishing
// shell's state that outlives its running-map entry: finalization drops it
// after the removal and before it closes done.
func waitForShellReceiptResolved(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	testwait.Until(t, "job "+jobID+" to release its delegate shell receipt", func() bool {
		return !shellReceiptHeld(jm, jobID)
	})
}

// shellReceiptPollHook observes a receipt wait's look at a job, so a test can
// stage the finish that wait is watching for on the wait itself rather than on
// a timing window. Reads and writes are guarded because parallel tests wait on
// shells while it is installed.
var shellReceiptPollHook struct {
	mu   sync.Mutex
	fire func(jobID string)
}

func setShellReceiptPollHook(t *testing.T, fire func(jobID string)) {
	t.Helper()
	shellReceiptPollHook.mu.Lock()
	shellReceiptPollHook.fire = fire
	shellReceiptPollHook.mu.Unlock()
	t.Cleanup(func() {
		shellReceiptPollHook.mu.Lock()
		shellReceiptPollHook.fire = nil
		shellReceiptPollHook.mu.Unlock()
	})
}

// shellReceiptHeld reports whether the stable-delegate controller still holds a
// committed process receipt for jobID. Only a job manager bound to a stable
// delegate parent reserves shell work, so root-owned shells never hold one.
func shellReceiptHeld(jm *jobManager, jobID string) bool {
	shellReceiptPollHook.mu.Lock()
	fire := shellReceiptPollHook.fire
	shellReceiptPollHook.mu.Unlock()
	if fire != nil {
		fire(jobID)
	}
	jm.mu.Lock()
	controller, _ := jm.watchTree.(*delegateTreeController)
	jm.mu.Unlock()
	if controller == nil {
		return false
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	for _, work := range controller.work {
		if work.jobID == jobID {
			return true
		}
	}
	return false
}

func loadShellRecord(t *testing.T, jm *jobManager, jobID string) *jobstore.JobRecord {
	t.Helper()
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load jobs: %v", err)
	}
	rec := recs[jobID]
	if rec == nil {
		t.Fatalf("job %s not found", jobID)
	}
	return rec
}

func assertNoShellJobArtifacts(t *testing.T, jm *jobManager) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(jm.dir, "jobs"))
	if err != nil {
		t.Fatalf("read shell job artifacts: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("foreground shell left job artifacts: %+v", entries)
	}
}

func TestRunShellForegroundEphemeral(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "printf done", BlockTimeoutMS: 5000})
	// Within-bound results carry a settle closure; discard to exercise the
	// ephemeral path and clean up any pre-commit artifacts.
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	if res.JobID != "" {
		t.Errorf("ephemeral job must have no job_id, got %q", res.JobID)
	}
	if res.Status != string(jobstore.StatusCompleted) || res.RunningInBackground {
		t.Errorf("res = %+v, want completed/foreground", res)
	}
	if len(jm.listing().List(jobview.Filter{})) != 0 {
		t.Errorf("ephemeral job must not appear in job_list")
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellForegroundEphemeralReturnsFullOutput(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shelltool.Request{
		Command:        "head -c 70000 </dev/zero | tr '\\0' 'x'",
		BlockTimeoutMS: 5000,
	})
	if res.Status != string(jobstore.StatusCompleted) || res.RunningInBackground {
		t.Fatalf("res = %+v, want completed/foreground", res)
	}
	if got := len(res.Output); got != 70000 {
		t.Fatalf("output len = %d, want full 70000-byte foreground output", got)
	}
	if res.Truncated {
		t.Fatalf("truncated = true, want false for full foreground output")
	}
	if len(jm.listing().List(jobview.Filter{})) != 0 {
		t.Errorf("ephemeral job must not appear in job_list")
	}
}

func TestRunShellPipelineExitStatus(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pipeline status contract is for the POSIX shell path")
	}

	tests := []struct {
		name       string
		command    string
		wantStatus string
		wantExit   int
	}{
		{name: "failure in first stage is reported", command: "false | tail -1", wantStatus: string(jobstore.StatusCommandExitedNonzero), wantExit: 1},
		{name: "successful pipeline remains successful", command: "printf 'ok\\n' | tail -1", wantStatus: string(jobstore.StatusCompleted), wantExit: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jm, se := newShellTestRig(t)
			res := runShell(context.Background(), jm, se, shelltool.Request{Command: tt.command, BlockTimeoutMS: 5000})
			if res.Settle != nil {
				if jobID := res.Settle(false); jobID != "" {
					t.Fatalf("discarded foreground shell returned job_id %q", jobID)
				}
			}
			if res.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q (result: %+v)", res.Status, tt.wantStatus, res)
			}
			if res.ExitCode == nil {
				t.Fatalf("exit code is nil (result: %+v)", res)
			}
			if *res.ExitCode != tt.wantExit {
				t.Fatalf("exit code = %d, want %d (result: %+v)", *res.ExitCode, tt.wantExit, res)
			}
		})
	}
}

func TestRunShellSignalKilledReportsSignalOutcome(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("signal outcome contract is for the POSIX shell path")
	}
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "kill -KILL $$", BlockTimeoutMS: 5000})
	if res.Settle != nil {
		if jobID := res.Settle(false); jobID != "" {
			t.Fatalf("discarded foreground shell returned job_id %q", jobID)
		}
	}
	if res.Status != string(jobstore.StatusCommandKilled) || res.Reason != "killed_by_signal: SIGKILL" {
		t.Fatalf("res = %+v, want command_killed/killed_by_signal: SIGKILL", res)
	}
	if res.ExitCode == nil || *res.ExitCode != -1 {
		t.Fatalf("exit code = %v, want -1 for a signal-killed process", res.ExitCode)
	}
}

func TestRunShellBackgroundSignalKilledPersistsSignalOutcome(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("signal outcome contract is for the POSIX shell path")
	}
	jm, se := newShellTestRig(t)
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "kill -KILL $$", Background: true})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want a background job", res)
	}
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCommandKilled || rec.Reason != "killed_by_signal: SIGKILL" {
		t.Fatalf("record = %+v, want command_killed/killed_by_signal: SIGKILL", rec)
	}
	if rec.ExitCode == nil || *rec.ExitCode != -1 {
		t.Fatalf("record exit code = %v, want -1 for a signal-killed process", rec.ExitCode)
	}
}

type delayedExitStreamingExecutor struct {
	release chan struct{}
	signals atomic.Int32
}

func newDelayedExitStreamingExecutor() *delayedExitStreamingExecutor {
	return &delayedExitStreamingExecutor{release: make(chan struct{})}
}

func (e *delayedExitStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("running"))
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			return 143, nil
		},
		Signal: func() {
			e.signals.Add(1)
		},
	}, nil
}

type delayedSuccessStreamingExecutor struct {
	release chan struct{}
}

func newDelayedSuccessStreamingExecutor() *delayedSuccessStreamingExecutor {
	return &delayedSuccessStreamingExecutor{release: make(chan struct{})}
}

func (e *delayedSuccessStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			_, _ = out.Write([]byte("survived"))
			return 0, nil
		},
		Signal: func() {},
	}, nil
}

type signalCompletesStreamingExecutor struct {
	started chan struct{}
	done    chan struct{}
	once    sync.Once
	signals atomic.Int32
}

func newSignalCompletesStreamingExecutor() *signalCompletesStreamingExecutor {
	return &signalCompletesStreamingExecutor{started: make(chan struct{}), done: make(chan struct{})}
}

func (e *signalCompletesStreamingExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("running"))
	close(e.started)
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.done
			return 143, nil
		},
		Signal: func() {
			e.signals.Add(1)
			e.once.Do(func() { close(e.done) })
		},
	}, nil
}

func waitForJobManagerClosing(t *testing.T, jm *jobManager) {
	t.Helper()
	// jm.closing has no dedicated completion signal -- it is a mutex-guarded
	// bool flipped mid-close -- so this polls the flag directly.
	testwait.Until(t, "job manager to set closing", func() bool {
		jm.mu.Lock()
		defer jm.mu.Unlock()
		return jm.closing
	})
}

func TestRunShellPromotesOnTimeout(t *testing.T) {
	t.Parallel()
	jm, se, clk := newFakeClockShellTestRig(t)
	resCh := make(chan shelltool.Result, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", BlockTimeoutMS: 100})
	}()
	clk.BlockUntil(1)
	clk.Advance(time.Second)

	var res shelltool.Result
	select {
	case res = <-resCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after foreground timeout")
	}
	if res.JobID == "" {
		t.Fatal("promoted job must have a job_id")
	}
	if res.Reason != "foreground_timeout" || !res.RunningInBackground || !res.TimedOut {
		t.Errorf("res = %+v, want foreground_timeout/background/timed_out", res)
	}
	if len(jm.listing().List(jobview.Filter{})) != 1 {
		t.Errorf("promoted job must appear in job_list")
	}
	_, _ = jm.stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("stopped promoted job = %+v, want cancelled/stopped_by_parent", rec)
	}
}

func TestRunShellForegroundMaxRuntimeCreatesDurableStoppedJob(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	se := newSignalCompletesStreamingExecutor()
	resCh := make(chan shelltool.Result, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shelltool.Request{
			Command:        "fake long-running command",
			BlockTimeoutMS: 5000,
			MaxRuntimeMS:   500,
		})
	}()
	clk.BlockUntil(2)
	clk.Advance(500 * time.Millisecond)

	var res shelltool.Result
	select {
	case res = <-resCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after max runtime")
	}
	if res.JobID == "" {
		t.Fatal("max runtime timeout must return a durable job_id")
	}
	if res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" || res.TimedOut || res.RunningInBackground {
		t.Errorf("res = %+v, want stopped/run_timeout/not_timed_out/foreground", res)
	}

	jobs := jm.listing().List(jobview.Filter{})
	if len(jobs) != 1 {
		t.Fatalf("max runtime job must appear in job_list, got %+v", jobs)
	}
	if jobs[0].JobID != res.JobID || jobs[0].Status != jobstore.StatusStopped || jobs[0].Reason != "run_timeout" {
		t.Fatalf("job_list = %+v, want durable stopped/run_timeout job", jobs)
	}
	output, _, _, err := jm.readOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "running" {
		t.Fatalf("output = %q, want preserved runtime log", output)
	}
}

func TestRunShellBackgroundReturnsImmediately(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	start := time.Now()
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", Background: true, BlockTimeoutMS: 120000})
	if time.Since(start) > 3*time.Second {
		t.Error("background must return promptly")
	}
	if res.JobID == "" || !res.RunningInBackground {
		t.Errorf("res = %+v", res)
	}
	_, _ = jm.stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("stopped background job = %+v, want cancelled/stopped_by_parent", rec)
	}
}

// TestRunShellBackgroundRecordsLaunchWorkingDirForLiveWorkGuard is Task 20's
// "background shell job records env.WorkingDirectory() at launch" (spec §5
// remove step 4's "New plumbing", §7 liveWorkUnder): shellArgs.WorkingDir
// (set by the shell tool handler from the executing env, not the model) rides
// onto the job record, is visible to jm.liveShellHandles() while the job is
// running, and survives a durable store reload.
func TestRunShellBackgroundRecordsLaunchWorkingDirForLiveWorkGuard(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	wd := se.(*execenv.LocalExecutionEnvironment).WorkingDirectory()
	res := runShell(context.Background(), jm, se, shelltool.Request{Command: "sleep 30", Background: true, WorkingDir: wd})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}

	handles := jm.liveShellHandles()
	var found *liveWorkHandle
	for i := range handles {
		if handles[i].dir == wd {
			found = &handles[i]
		}
	}
	if found == nil || !strings.Contains(found.handle, res.JobID) {
		t.Fatalf("liveShellHandles() = %+v, want an entry for job %s at %s", handles, res.JobID, wd)
	}

	_, _ = jm.stop(res.JobID)
	waitForShellDone(t, jm, res.JobID)

	rec := loadShellRecord(t, jm, res.JobID)
	if rec.WorkingDir != wd {
		t.Fatalf("durable record working dir = %q, want %q", rec.WorkingDir, wd)
	}
}

func TestRunShellBackgroundStopWinsOverLaterRuntimeTimeout(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	clk := agenttest.NewFakeClock()
	jm.clock = clk
	se := newDelayedExitStreamingExecutor()
	res := runShell(context.Background(), jm, se, shelltool.Request{
		Command:      "sleep 30",
		Background:   true,
		MaxRuntimeMS: 50,
	})
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}
	clk.BlockUntil(1)

	if _, err := jm.stop(res.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	clk.Advance(50 * time.Millisecond)
	waitForSignalCount(t, se, 2)
	close(se.release)

	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("record = %+v, want cancelled/stopped_by_parent despite later runtime timeout", rec)
	}
	if se.signals.Load() < 2 {
		t.Fatalf("signals = %d, want stop signal and later runtime-timeout signal", se.signals.Load())
	}
}

func waitForSignalCount(t *testing.T, se *delayedExitStreamingExecutor, want int32) {
	t.Helper()
	// se.signals has no dedicated completion signal, so this polls the atomic
	// counter directly.
	testwait.Until(t, "signal count to reach threshold", func() bool {
		return se.signals.Load() >= want
	})
}

func TestRunShellBackgroundSurvivesToolContextCancellation(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	se := newDelayedSuccessStreamingExecutor()
	ctx, cancel := context.WithCancel(context.Background())
	res := runShell(ctx, jm, se, shelltool.Request{Command: "delayed success", Background: true})
	cancel()
	if res.JobID == "" || !res.RunningInBackground {
		t.Fatalf("res = %+v, want background job", res)
	}

	close(se.release)
	waitForShellDone(t, jm, res.JobID)
	rec := loadShellRecord(t, jm, res.JobID)
	if rec.Status != jobstore.StatusCompleted || rec.Reason != "exit_zero" {
		t.Fatalf("record = %+v, want completed/exit_zero", rec)
	}
	output, _, _, err := jm.readOutput(res.JobID, 1024)
	if err != nil {
		t.Fatalf("readOutput: %v", err)
	}
	if output != "survived" {
		t.Fatalf("output = %q, want survived", output)
	}
}

func TestRunShellForegroundCancelsBeforePromotion(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	se := newSignalCompletesStreamingExecutor()
	ctx, cancel := context.WithCancel(context.Background())

	resultCh := make(chan shelltool.Result, 1)
	go func() {
		resultCh <- runShell(ctx, jm, se, shelltool.Request{Command: "sleep 30", BlockTimeoutMS: 5000})
	}()

	select {
	case <-se.started:
	case <-time.After(30 * time.Second):
		t.Fatal("streaming executor did not start")
	}
	cancel()

	var res shelltool.Result
	select {
	case res = <-resultCh:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after cancellation")
	}
	if res.Status != string(jobstore.StatusStopped) || res.Reason != "cancelled" || res.RunningInBackground {
		t.Fatalf("res = %+v, want stopped/cancelled foreground", res)
	}
	if se.signals.Load() == 0 {
		t.Fatal("foreground cancellation did not signal the shell")
	}
	if jobs := jm.listing().List(jobview.Filter{}); len(jobs) != 0 {
		t.Fatalf("cancelled foreground job must not be durable, got %+v", jobs)
	}
	assertNoShellJobArtifacts(t, jm)
}

// TestRunShellReachesTheArgvFastPath pins the runtime choice at the boundary that
// matters: the shell tool does not call ExecCommand. registerShellTools selects
// the StreamingExecutor and runShell calls StreamCommand, so a runtime choice made
// only in ExecCommand left every ordinary shell tool call paying the
// `bash -o pipefail -c` wrapper (#6447).
//
// The route is observed through $SHLVL, which only a shell sets. The program
// under test is printenv, not a script: a `#!/bin/sh` fixture would set SHLVL
// itself wherever /bin/sh is bash, which reports a shell on the argv route too.
// The child environment is built from a core-only policy that carries no SHLVL
// in, so a value means bash ran the command and an empty one means printenv ran
// as argv. A PID assertion cannot show this: bash execs a lone simple command, so
// the parent is the same either way.
func TestRunShellReachesTheArgvFastPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process tree only")
	}
	root := t.TempDir()
	if _, err := exec.LookPath("printenv"); err != nil {
		t.Skip("printenv not available")
	}

	jm := newTestJM(t)
	env := execenv.NewLocalExecutionEnvironment(root)
	// A controlled child environment: the platform's tools on PATH. It rides
	// LoginPATH because that is the session's developer-PATH override, so the
	// test depends on nothing this process happens to have exported.
	env.EnvPolicy = execenv.EnvPolicyCoreOnly
	env.LoginPATH = strings.Join([]string{"/usr/local/bin", "/usr/bin", "/bin"}, string(os.PathListSeparator))
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Cleanup)

	// A lone program runs as argv, and no shell ran, so the child environment
	// carries no SHLVL for printenv to print.
	res := runShell(context.Background(), jm, env, shelltool.Request{Command: "printenv", BlockTimeoutMS: 5000})
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("shell tool result = %+v, want completed", res)
	}
	if got := res.Output; strings.Contains(got, "SHLVL=") {
		t.Fatalf("`printenv` through the shell tool printed a SHLVL (%q) — a shell ran the command", got)
	}

	// A command with a pipe still needs the shell, so bash sets SHLVL itself.
	res = runShell(context.Background(), jm, env, shelltool.Request{Command: "printenv | grep ^SHLVL=", BlockTimeoutMS: 5000})
	if res.Settle != nil {
		_ = res.Settle(false)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("shell tool result = %+v, want completed", res)
	}
	if got := res.Output; !strings.Contains(got, "SHLVL=") {
		t.Fatalf("`printenv | grep ^SHLVL=` through the shell tool printed %q, want a SHLVL — a pipe must keep the shell", got)
	}
}

func backgroundFromJournal(t *testing.T, jm *jobManager, id string) bool {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	record := jobstore.Fold(events)[id]
	if record == nil {
		t.Fatalf("missing durable job %s", id)
	}
	return record.Background
}

func TestRunShellImmediateBackgroundRetainsEligibility(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	result := runShell(t.Context(), jm, env, shelltool.Request{
		Command: "printf 'background evidence\\n'", Background: true,
	})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background handoff: %+v", result)
	}
	if !backgroundFromJournal(t, jm, result.JobID) {
		t.Fatal("handoff acknowledged without durable background evidence")
	}
	waitForShellDone(t, jm, result.JobID)
	if !backgroundFromJournal(t, jm, result.JobID) {
		t.Fatal("completion lost background evidence")
	}
}

func TestRunShellForegroundRetentionIsNotBackground(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "printf retained-output", BlockTimeoutMS: 5000})
	if result.RunningInBackground || result.Status != string(jobstore.StatusCompleted) || result.Settle == nil {
		t.Fatalf("foreground result: %+v", result)
	}
	id := result.Settle(true)
	if id == "" || backgroundFromJournal(t, jm, id) {
		t.Fatalf("retained foreground output is missing or claimed background evidence: %q", id)
	}
	output, _, _, err := jm.readOutput(id, 1024)
	if err != nil || output != "retained-output" {
		t.Fatalf("retained output = %q, error = %v", output, err)
	}
}

// awaitShellReady observes a real command's readiness file, written after its
// output. Waiting on process completion then drains that output before assertions.
func awaitShellReady(t *testing.T, env execenv.StreamingExecutor) {
	t.Helper()
	root := env.(*execenv.LocalExecutionEnvironment).WorkingDirectory()
	testwait.Until(t, "real shell readiness file", func() bool {
		_, err := os.Stat(filepath.Join(root, "ready"))
		return err == nil
	})
}

func receiveShellResult(t *testing.T, results <-chan shelltool.Result) shelltool.Result {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(30 * time.Second):
		t.Fatal("shell did not return after staged transition")
		return shelltool.Result{}
	}
}

func TestRunShellForegroundRuntimeLimitIsNotBackground(t *testing.T) {
	t.Parallel()
	jm, env, clk := newFakeClockShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	results := make(chan shelltool.Result, 1)
	go func() {
		results <- runShell(t.Context(), jm, env, shelltool.Request{
			Command: "printf runtime-output; touch ready; sleep 30", BlockTimeoutMS: 5000, MaxRuntimeMS: 500,
		})
	}()
	clk.BlockUntil(2)
	awaitShellReady(t, env)
	clk.Advance(500 * time.Millisecond)
	result := receiveShellResult(t, results)
	if result.Status != string(jobstore.StatusStopped) || result.Reason != "run_timeout" || result.RunningInBackground || result.JobID == "" {
		t.Fatalf("foreground runtime result: %+v", result)
	}
	if backgroundFromJournal(t, jm, result.JobID) {
		t.Fatal("foreground runtime limit claimed background evidence")
	}
	record := loadShellRecord(t, jm, result.JobID)
	if record.Status != jobstore.StatusStopped || record.Reason != "run_timeout" || result.Output != "runtime-output" {
		t.Fatalf("foreground runtime outcome/output changed: %+v, output %q", record, result.Output)
	}
}

func TestRunShellForegroundCancellationIsNotBackground(t *testing.T) {
	t.Parallel()
	jm, env, clk := newFakeClockShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan shelltool.Result, 1)
	go func() {
		results <- runShell(ctx, jm, env, shelltool.Request{Command: "printf cancelled-output; touch ready; sleep 30", BlockTimeoutMS: 5000})
	}()
	clk.BlockUntil(1)
	awaitShellReady(t, env)
	cancel()
	result := receiveShellResult(t, results)
	if result.Status != string(jobstore.StatusStopped) || result.Reason != "cancelled" || result.RunningInBackground || result.JobID != "" || result.Output != "cancelled-output" {
		t.Fatalf("cancelled foreground result: %+v", result)
	}
	if records, err := jm.store.Load(); err != nil || len(records) != 0 {
		t.Fatalf("cancelled foreground has durable records: %+v, error %v", records, err)
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellBackgroundOutcomesRetainEligibility(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, command, reason string
		status                jobstore.Status
		exit                  int
	}{
		{"exit zero", "printf exit-output", "exit_zero", jobstore.StatusCompleted, 0},
		{"exit seven", "printf exit-output; exit 7", "exit_nonzero", jobstore.StatusCommandExitedNonzero, 7},
		{"runtime limit", "printf exit-output; touch ready; sleep 30", "run_timeout", jobstore.StatusStopped, -1},
		{"parent stop", "printf exit-output; touch ready; sleep 30", "stopped_by_parent", jobstore.StatusCancelled, -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			jm, env, clk := newFakeClockShellTestRig(t)
			t.Cleanup(func() { _ = jm.close() })
			args := shelltool.Request{Command: test.command, Background: true}
			if test.reason == "run_timeout" {
				args.MaxRuntimeMS = 500
			}
			result := runShell(t.Context(), jm, env, args)
			if result.JobID == "" || !result.RunningInBackground {
				t.Fatalf("background result: %+v", result)
			}
			if test.reason == "run_timeout" || test.reason == "stopped_by_parent" {
				awaitShellReady(t, env)
				if test.reason == "run_timeout" {
					clk.BlockUntil(1)
					clk.Advance(500 * time.Millisecond)
				} else if _, err := jm.stop(result.JobID); err != nil {
					t.Fatal(err)
				}
			}
			waitForShellDone(t, jm, result.JobID)
			record := loadShellRecord(t, jm, result.JobID)
			if record.Status != test.status || record.Reason != test.reason || record.ExitCode == nil || *record.ExitCode != test.exit {
				t.Fatalf("terminal record = %+v, want %s/%s/%d", record, test.status, test.reason, test.exit)
			}
			if !backgroundFromJournal(t, jm, result.JobID) {
				t.Fatal("terminal outcome lost durable background evidence")
			}
		})
	}
}

func TestRunShellBackgroundStartFailureDoesNotAcknowledge(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	attempts := failAppendN(jm, jobstore.EventJobStarted, 1)
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "sleep 30", Background: true})
	if result.Status != string(jobstore.StatusFailed) || result.Reason != "start_failed" || result.JobID != "" || result.RunningInBackground || attempts.Load() != 1 {
		t.Fatalf("start failure result: %+v, attempts %d", result, attempts.Load())
	}
	if records, err := jm.store.Load(); err != nil || len(records) != 0 {
		t.Fatalf("failed start retained a record: %+v, error %v", records, err)
	}
	assertNoShellJobArtifacts(t, jm)
}

func TestRunShellBackgroundForwardFailureDoesNotAcknowledge(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	jm.parentJobID = "parent"
	jm.forward = func(jobstore.Event) error { return errors.New("transport unavailable") }
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "sleep 30", Background: true})
	if result.Status != string(jobstore.StatusFailed) || result.Reason != "start_failed" || result.JobID != "" || result.RunningInBackground {
		t.Fatalf("forward failure acknowledged background handoff: %+v", result)
	}
	records, err := jm.store.Load()
	if err != nil || len(records) != 1 {
		t.Fatalf("failed forward records: %+v, error %v", records, err)
	}
	for id, record := range records {
		if record.Status != jobstore.StatusFailed || record.Reason != "forward_failed" || record.TerminalGen == "" || shellReceiptHeld(jm, id) {
			t.Fatalf("forward failure cleanup/outcome changed: %+v", record)
		}
		if !backgroundFromJournal(t, jm, id) {
			t.Fatal("local failed forward lost durable start evidence")
		}
	}
	if jm.hasLiveRuns() {
		t.Fatal("failed forward left live jobs")
	}
}

func TestRunShellBackgroundForwardedAndReopenedEvidence(t *testing.T) {
	t.Parallel()
	jm, env := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	parentPath := filepath.Join(t.TempDir(), "jobs.jsonl")
	parent, err := jobstore.OpenNoSync(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Close() })
	jm.parentDelegateID = "parent-delegate"
	jm.forward = parent.Append
	result := runShell(t.Context(), jm, env, shelltool.Request{Command: "printf forwarded-output", Background: true})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("forwarded launch: %+v", result)
	}
	waitForShellDone(t, jm, result.JobID)
	owner := loadShellRecord(t, jm, result.JobID)
	forwardedEvents, err := jobstore.ReadEvents(parentPath)
	if err != nil {
		t.Fatal(err)
	}
	forwarded := jobstore.Fold(forwardedEvents)[result.JobID]
	if forwarded == nil || !forwarded.Background || !backgroundFromJournal(t, jm, result.JobID) {
		t.Fatalf("forwarded journal lost background evidence: %+v", forwarded)
	}
	if forwarded.OwnerSessionID != jm.sessionID || forwarded.ParentDelegateID != "parent-delegate" ||
		forwarded.ParentJobID != owner.ParentJobID || forwarded.VisibleToSession != owner.VisibleToSession ||
		forwarded.OriginTurnID != owner.OriginTurnID || forwarded.OriginToolCallID != owner.OriginToolCallID ||
		forwarded.OriginItemID != owner.OriginItemID || forwarded.Status != owner.Status || forwarded.TerminalGen != owner.TerminalGen {
		t.Fatalf("forwarded identity or terminal generation differs: owner %+v, parent %+v", owner, forwarded)
	}
	if err := jm.close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := jobstore.OpenNoSync(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	records, err := reopened.Load()
	if err != nil || records[result.JobID] == nil || !records[result.JobID].Background {
		t.Fatalf("reopened store lost evidence: %+v, error %v", records, err)
	}
	fresh, err := newJobManagerNoSync(filepath.Dir(filepath.Dir(jm.dir)), jm.sessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.close() })
	record := loadShellRecord(t, fresh, result.JobID)
	if !record.Background || record.Status != jobstore.StatusCompleted || record.Reason != "exit_zero" || record.TerminalGen != owner.TerminalGen {
		t.Fatalf("fresh manager lost eligibility or terminal evidence: %+v", record)
	}
	output, _, _, err := fresh.readOutput(result.JobID, 1024)
	if err != nil || output != "forwarded-output" {
		t.Fatalf("fresh manager output = %q, error %v", output, err)
	}
}
