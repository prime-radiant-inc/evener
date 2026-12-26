package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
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

// productionCloseGrace is the window init replaces. Package variables are
// initialized before any init runs, so it holds production's own value.
var productionCloseGrace = defaultCloseGrace

// useProductionCloseGrace gives a session that closes over a live background
// job production's graceful-shutdown window instead of the short test one.
// Under load a job's finalization can outlast the short window; close then
// abandons the job, which goes on writing to a state directory the test is
// about to inspect or remove. Close returns as soon as the job finishes, so the
// wider window costs nothing on a normal run.
// TRIPWIRE: the window only runs out on a genuine finalization hang.
func useProductionCloseGrace(s *Session) {
	s.jobManager.closeGrace = productionCloseGrace
}

func newTestJM(t *testing.T) *jobManager {
	t.Helper()
	jm, err := newJobManagerNoSync(t.TempDir(), testOwnerSessionID, func(jobNotification) {})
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
	var notified []jobNotification
	jm.enqueue = func(n jobNotification) { notified = append(notified, n) }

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

func TestCreateJobOutputRetriesWithoutOverwritingCollision(t *testing.T) {
	const owner = "02wMz5TxvEMoJEDTDGOTil"
	jm, err := newJobManagerNoSync(t.TempDir(), owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jm.store.Close() })
	first := "job_" + owner + "_000000000000"
	second := "job_" + owner + "_000000000001"
	occupied := filepath.Join(jm.dir, "jobs", first+".log")
	if err := os.WriteFile(occupied, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ids := []string{first, second}
	jm.newJobID = func(string) (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}
	jobID, _, output, err := jm.createJobOutput()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if jobID != second {
		t.Fatalf("job id = %q, want %q", jobID, second)
	}
	if got, _ := os.ReadFile(occupied); string(got) != "keep me\n" {
		t.Fatalf("occupied artifact changed: %q", got)
	}
}

func TestCreateJobOutputRetriesDurableRecordCollision(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	first := "job_" + jm.sessionID + "_000000000000"
	second := "job_" + jm.sessionID + "_000000000001"
	startedAt := jm.now()
	if err := jm.appendEvent(jobstore.Event{
		Kind:           jobstore.EventJobStarted,
		TS:             startedAt,
		JobID:          first,
		Type:           jobstore.JobShell,
		OwnerSessionID: jm.sessionID,
		StartedAt:      &startedAt,
	}); err != nil {
		t.Fatal(err)
	}
	ids := []string{first, second}
	jm.newJobID = func(string) (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}

	jobID, _, output, err := jm.createJobOutput()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if jobID != second {
		t.Fatalf("job id = %q, want %q", jobID, second)
	}
}

func TestCreateJobOutputExhaustsExactlyEightCollisions(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := "job_" + jm.sessionID + "_000000000000"
	generationCalls := 0
	creationCalls := 0
	jm.newJobID = func(string) (string, error) {
		generationCalls++
		return jobID, nil
	}
	jm.createOutput = func(string, int64) (*jobstore.OutputStore, error) {
		creationCalls++
		return nil, &os.PathError{Op: "open", Path: "occupied", Err: os.ErrExist}
	}

	gotID, gotPath, output, err := jm.createJobOutput()
	if gotID != "" || gotPath != "" || output != nil {
		t.Fatalf("createJobOutput = (%q, %q, %v, %v), want empty allocation", gotID, gotPath, output, err)
	}
	if !errors.Is(err, errJobIDAllocationExhausted) {
		t.Fatalf("createJobOutput error = %v, want %v", err, errJobIDAllocationExhausted)
	}
	if generationCalls != 8 || creationCalls != 8 {
		t.Fatalf("allocation attempts = generation:%d creation:%d, want 8/8", generationCalls, creationCalls)
	}
}

func TestCreateJobOutputRandomSourceFailureReturnsImmediately(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	want := errors.New("random source failed")
	generationCalls := 0
	jm.newJobID = func(string) (string, error) {
		generationCalls++
		return "", want
	}
	jm.createOutput = func(string, int64) (*jobstore.OutputStore, error) {
		t.Fatal("random source failure reached output creation")
		return nil, nil
	}

	_, _, output, err := jm.createJobOutput()
	if output != nil || !errors.Is(err, want) {
		t.Fatalf("createJobOutput = (%v, %v), want nil/%v", output, err, want)
	}
	if generationCalls != 1 {
		t.Fatalf("job ID generation calls = %d, want 1", generationCalls)
	}
}

func TestCreateJobOutputOrdinaryCreationFailureReturnsImmediately(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := "job_" + jm.sessionID + "_000000000000"
	want := errors.New("output filesystem failed")
	generationCalls := 0
	creationCalls := 0
	jm.newJobID = func(string) (string, error) {
		generationCalls++
		return jobID, nil
	}
	jm.createOutput = func(string, int64) (*jobstore.OutputStore, error) {
		creationCalls++
		return nil, want
	}

	_, _, output, err := jm.createJobOutput()
	if output != nil || !errors.Is(err, want) {
		t.Fatalf("createJobOutput = (%v, %v), want nil/%v", output, err, want)
	}
	if generationCalls != 1 || creationCalls != 1 {
		t.Fatalf("allocation attempts = generation:%d creation:%d, want 1/1", generationCalls, creationCalls)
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
	t.Run("shell manager closing", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := jobstore.NewJobID(jm.sessionID)
		jm.newJobID = func(string) (string, error) { return jobID, nil }
		jm.mu.Lock()
		jm.closing = true
		jm.mu.Unlock()

		if _, err := jm.createShell(createShellOpts{Command: "true"}); !errors.Is(err, errJobManagerClosing) {
			t.Fatalf("createShell error = %v, want errJobManagerClosing", err)
		}
		requireNoOutputArtifacts(t, filepath.Join(jm.dir, "jobs", jobID+".log"))
	})

	t.Run("shell start append", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := jobstore.NewJobID(jm.sessionID)
		jm.newJobID = func(string) (string, error) { return jobID, nil }
		jm.appendEvent = func(jobstore.Event) error { return errors.New("append failed") }

		if _, err := jm.createShell(createShellOpts{Command: "true"}); err == nil {
			t.Fatal("createShell succeeded, want append failure")
		}
		requireNoOutputArtifacts(t, filepath.Join(jm.dir, "jobs", jobID+".log"))
	})

	t.Run("delayed shell manager closing", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := jobstore.NewJobID(jm.sessionID)
		jm.newJobID = func(string) (string, error) { return jobID, nil }
		jm.mu.Lock()
		jm.closing = true
		jm.mu.Unlock()

		if _, err := jm.newDelayedShell(shellArgs{Command: "true"}); !errors.Is(err, errJobManagerClosing) {
			t.Fatalf("newDelayedShell error = %v, want errJobManagerClosing", err)
		}
		requireNoOutputArtifacts(t, filepath.Join(jm.dir, "jobs", jobID+".log"))
	})

	t.Run("delayed shell start append", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := jobstore.NewJobID(jm.sessionID)
		jm.newJobID = func(string) (string, error) { return jobID, nil }
		res := runShell(context.Background(), jm, s1cov_instantExitExecutor{}, shellArgs{Command: "true"})
		if res.settle == nil {
			t.Fatalf("runShell result = %+v, want settle callback", res)
		}
		jm.appendEvent = func(jobstore.Event) error { return errors.New("append failed") }
		if got := res.settle(true); got != "" {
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

func TestCreateJobOutputForIDValidatesOwnerBeforeFilesystemAccess(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	filesystemAccessed := false
	jm.createOutput = func(string, int64) (*jobstore.OutputStore, error) {
		filesystemAccessed = true
		return nil, errors.New("unexpected filesystem access")
	}
	for _, jobID := range []string{
		"job_invalid",
		"job_02wMz5Txv1C3Hut0M8GCeB_000000000000",
	} {
		if _, _, err := jm.createJobOutputForID(jobID); err == nil {
			t.Fatalf("createJobOutputForID(%q) succeeded", jobID)
		}
	}
	if filesystemAccessed {
		t.Fatal("createJobOutputForID reached filesystem before rejecting the owner")
	}
}

type feedKey struct {
	jm    *jobManager
	jobID string
}

var (
	feedOffsetsMu sync.Mutex
	feedOffsets   = map[feedKey]int64{}
)

// feedJob drives feedJobOutput with the running lifetime offset for a job,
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
	jobs := jm.list(listFilter{})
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
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, payload); err != nil {
		t.Fatalf("append output: %v", err)
	}

	jobs := jm.list(listFilter{})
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
	done, ok := jobDone(jm, rec.JobID)
	if !ok {
		t.Fatalf("jobDone(%q) not found", rec.JobID)
	}

	var enqueued, doneClosedAtEnqueue atomic.Bool
	jm.enqueue = func(jobNotification) {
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
	done, ok := jobDone(jm, rec.JobID)
	if !ok {
		t.Fatalf("jobDone(%q) not found", rec.JobID)
	}

	jm.abandonRunningJobs()

	select {
	case <-done:
	// TRIPWIRE: abandonRunningJobs closes captured done channels
	// synchronously before it returns; this only fires if that
	// invariant regresses into an async close, not on a slow machine.
	case <-time.After(30 * time.Second):
		t.Fatal("captured done channel did not close after abandon")
	}
	if _, ok := jobDone(jm, rec.JobID); ok {
		t.Fatalf("job %q still has a running done channel after abandon", rec.JobID)
	}
}

func TestJobManagerReadOutput(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	_, _ = jm.running[rec.JobID].output.Append([]byte("hello\n"))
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
	_, _ = jm.running[rec.JobID].output.Append([]byte("0123456789"))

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
	path := s1cov_writeJobLog(t, dir, testOwnerSessionID, events...)
	jm, err := newJobManagerNoSync(dir, testOwnerSessionID, nil)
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
	if _, err := jm.running[rec.JobID].output.Append([]byte("hello\nworld\n")); err != nil {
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
	if _, err := jm.running[rec.JobID].output.Append([]byte("hello\nworld\n")); err != nil {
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
	if _, err := jm.running[rec.JobID].output.Append([]byte("hello\n")); err != nil {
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
		OwnerSessionID:   testOwnerSessionID,
		VisibleToSession: testOwnerSessionID,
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
	if matches, err := jm.grepOutput(jobID, regexp.MustCompile(`more`)); err == nil {
		t.Fatalf("grepOutput matches=%+v, want sidecar validation error", matches)
	}
}

func TestJobManagerRunningRecordOutputUsesSidecarTotal(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := "job_running_forwarded"
	outputPath := filepath.Join(jm.dir, "jobs", jobID+".log")
	out, err := jobstore.OpenOutput(outputPath, maxJobOutputRetentionBytes)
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
		VisibleToSession: testOwnerSessionID,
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
	matches, err := jm.grepOutput(jobID, regexp.MustCompile(`running`))
	if err != nil {
		t.Fatalf("grepOutput returned error: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != "still running" {
		t.Fatalf("grepOutput matches = %+v, want retained running output", matches)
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

	assertJobOutputRetentionCap(t, jm.running[rec.JobID])
}

func assertJobOutputRetentionCap(t *testing.T, run *runningJob) {
	t.Helper()
	data := bytes.Repeat([]byte("x"), maxJobOutputRetentionBytes+1)
	n, err := run.output.Append(data)
	if err != nil {
		t.Fatalf("append retained output: %v", err)
	}
	if n != len(data) {
		t.Fatalf("append wrote %d bytes, want %d", n, len(data))
	}

	// Compaction waits until the file holds twice the cap, so the file may keep
	// older bytes; readers see exactly the last cap bytes.
	info, err := os.Stat(run.rec.OutputPath)
	if err != nil {
		t.Fatalf("stat output: %v", err)
	}
	if info.Size() > 2*maxJobOutputRetentionBytes {
		t.Fatalf("output file size = %d, want at most twice the %d-byte cap", info.Size(), maxJobOutputRetentionBytes)
	}
	tail, total, truncated, err := run.output.Tail(2 * maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("tail retained output: %v", err)
	}
	if len(tail) != maxJobOutputRetentionBytes || run.output.RetainedStart() != 1 {
		t.Fatalf("visible output = %d bytes from %d, want the last %d", len(tail), run.output.RetainedStart(), maxJobOutputRetentionBytes)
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

	run := jm.running[rec.JobID]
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
	run := jm.running[rec.JobID]
	run.signal = func() {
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
	if _, err := jm.configureWatch(watchArgs{
		Target:      rec.JobID,
		OutputMatch: "ready",
		Send:        &watchSendArgs{To: runtimeMessageAliasCaller},
	}); err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	pendingKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             rec.JobID,
		ResolvedWatchedIdentity: rec.JobID,
		ResolvedSendTo:          runtimeMessageAliasCaller,
	}
	jm.mu.Lock()
	var cfg *watchConfig
	for _, candidate := range jm.watches {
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
	run := jm.running[rec.JobID]
	run.signal = func() {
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

func TestGrepOutputFileSkipsOverlongLine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "job_A.log")
	overlong := strings.Repeat("x", maxJobGrepLineBytes+1024) + "ready\n"
	if err := os.WriteFile(path, []byte(overlong+"later ready\n"), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}

	matches, err := grepOutputFile(path, regexp.MustCompile(`ready`), 4096, nil)
	if err != nil {
		t.Fatalf("grepOutputFile: %v", err)
	}
	if len(matches) != 1 || matches[0].Line != "later ready" {
		t.Fatalf("matches = %+v, want only bounded later line", matches)
	}
	if matches[0].ByteOffset != int64(len(overlong)) {
		t.Fatalf("byte offset = %d, want %d", matches[0].ByteOffset, len(overlong))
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

func TestJobManagerListWithErrorSurfacesLoadFailure(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	if _, _, err := jm.listWithError(listFilter{}); err == nil {
		t.Fatal("listWithError returned nil error")
	}
	if jobs := jm.list(listFilter{}); jobs != nil {
		t.Fatalf("list = %+v, want nil on load error", jobs)
	}
}

func TestJobManagerFinalize(t *testing.T) {
	t.Parallel()
	var queued []jobNotification
	jm, err := newJobManager(t.TempDir(), testOwnerSessionID, func(n jobNotification) {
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
	done := jm.running[rec.JobID].done
	_, _ = jm.running[rec.JobID].output.Append([]byte("hello\n"))

	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", nil); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	select {
	case <-done:
	default:
		t.Fatal("done was not closed")
	}
	if _, ok := jm.running[rec.JobID]; ok {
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
	var queued []jobNotification
	jm, err := newJobManager(t.TempDir(), testOwnerSessionID, func(n jobNotification) {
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
	done := jm.running[rec.JobID].done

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
	if _, ok := jm.running[rec.JobID]; !ok {
		t.Fatal("job removed after failed terminal append")
	}
	if _, err := jm.running[rec.JobID].output.Append([]byte("still running\n")); err != nil {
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
	var queued []jobNotification
	jm, err := newJobManager(t.TempDir(), testOwnerSessionID, func(n jobNotification) {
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
	done := jm.running[rec.JobID].done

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
	if _, ok := jm.running[rec.JobID]; !ok {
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
	jobs := jm.list(listFilter{})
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
	if _, ok := jm.running[rec.JobID]; ok {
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
	jm, err := newJobManager(t.TempDir(), testOwnerSessionID, func(jobNotification) {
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
	done := jm.running[rec.JobID].done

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
	// TRIPWIRE: appendEvent is called in-process with no real I/O;
	// the pending append is reached in well under a second normally.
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
	// TRIPWIRE: not a hang guard -- this window is the assertion itself.
	// jm.finalize's second, concurrent call is expected to block behind the
	// first call's held-open append (releasePending is not yet closed), so
	// the test proves that by outracing waitErrc. 50ms is deliberately kept
	// short: raising it would only slow the test, since the passing path
	// always waits out the full duration.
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
	// TRIPWIRE: releasePending is already closed above; finalize
	// completes in-process in well under a second normally.
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first finalize")
	}
	select {
	case err := <-waitErrc:
		if err != nil {
			t.Fatalf("concurrent finalize: %v", err)
		}
	// TRIPWIRE: releasePending is already closed above; finalize
	// completes in-process in well under a second normally.
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for concurrent finalize")
	}
	select {
	case <-done:
	default:
		t.Fatal("done was not closed")
	}
	if _, ok := jm.running[rec.JobID]; ok {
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
	jm, err := newJobManager(t.TempDir(), testOwnerSessionID, func(jobNotification) {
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
	done := jm.running[rec.JobID].done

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
	// TRIPWIRE: appendEvent is called in-process with no real I/O;
	// the pending append is reached in well under a second normally.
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
	// TRIPWIRE: not a hang guard -- this window is the assertion itself.
	// jm.finalize's second, concurrent call is expected to block behind the
	// first call's held-open append (releasePending is not yet closed), so
	// the test proves that by outracing waitErrc. 50ms is deliberately kept
	// short: raising it would only slow the test, since the passing path
	// always waits out the full duration.
	case <-time.After(50 * time.Millisecond):
	}

	close(releasePending)
	select {
	case err := <-errc:
		if !errors.Is(err, appendErr) {
			t.Fatalf("first finalize error = %v, want %v", err, appendErr)
		}
	// TRIPWIRE: releasePending is already closed above; finalize
	// completes in-process in well under a second normally.
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for first finalize")
	}
	select {
	case err := <-waitErrc:
		if !errors.Is(err, appendErr) {
			t.Fatalf("concurrent finalize error = %v, want %v", err, appendErr)
		}
	// TRIPWIRE: releasePending is already closed above; finalize
	// completes in-process in well under a second normally.
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for concurrent finalize")
	}
	select {
	case <-done:
		t.Fatal("done closed after failed notification-pending append")
	default:
	}
	if _, ok := jm.running[rec.JobID]; !ok {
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
	jm, err := newJobManager(stateDir, testOwnerSessionID, func(jobNotification) {})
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

	var queued []jobNotification
	restarted, err := newJobManager(stateDir, testOwnerSessionID, func(n jobNotification) {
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
	jm, err := newJobManager(stateDir, testOwnerSessionID, func(jobNotification) {})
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

	var queued []jobNotification
	restarted, err := newJobManager(stateDir, testOwnerSessionID, func(n jobNotification) {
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
	jm, err := newJobManager(stateDir, testOwnerSessionID, func(jobNotification) {})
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

	var queued []jobNotification
	restarted, err := newJobManager(stateDir, testOwnerSessionID, func(n jobNotification) {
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
	run := &runningJob{
		rec:  &jobstore.JobRecord{JobID: "job_hung"},
		done: make(chan struct{}),
	}
	jm.running[run.rec.JobID] = run

	start := time.Now()
	err := jm.close()
	if err == nil {
		t.Fatal("close error = nil, want timeout")
	}
	if time.Since(start) > 6*time.Second {
		t.Fatal("close waited longer than expected")
	}
	if len(jm.running) != 0 {
		t.Fatalf("running jobs after timed-out close = %d, want 0", len(jm.running))
	}
	if _, loadErr := jm.store.Load(); !errors.Is(loadErr, jobstore.ErrStoreClosed) {
		t.Fatalf("store.Load after timed-out close err = %v, want ErrStoreClosed", loadErr)
	}
}
