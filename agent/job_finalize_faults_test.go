package agent

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

// finalizeFixture is a job manager with one running shell job and a record of
// the completion notices it enqueued and the events it forwarded to a parent.
type finalizeFixture struct {
	jm        *jobManager
	jobID     string
	notices   []delivery.JobNotification
	forwarded []jobstore.Event
}

func newFinalizeFixture(t *testing.T) *finalizeFixture {
	t.Helper()
	f := &finalizeFixture{jm: newTestJM(t)}
	f.jm.enqueue = func(n delivery.JobNotification) { f.notices = append(f.notices, n) }
	rec, err := f.jm.createShell(createShellOpts{Command: "sleep"})
	if err != nil {
		t.Fatal(err)
	}
	f.jobID = rec.JobID
	return f
}

func (f *finalizeFixture) forwardToParent(fail func(jobstore.Event) error) {
	f.jm.parentJobID = "parent"
	f.jm.forward = func(e jobstore.Event) error {
		if err := fail(e); err != nil {
			return err
		}
		f.forwarded = append(f.forwarded, e)
		return nil
	}
}

func (f *finalizeFixture) status(t *testing.T) jobstore.Status {
	t.Helper()
	rec, err := f.jm.loadStoredJob(f.jobID)
	if err != nil {
		t.Fatal(err)
	}
	return rec.Status
}

func (f *finalizeFixture) stillRunning() bool {
	_, live := f.jm.jobDone(f.jobID)
	return live
}

func (f *finalizeFixture) complete() error {
	code := 0
	return f.jm.finalize(f.jobID, jobstore.StatusCompleted, "exit_zero", &code)
}

// A failed prepare step finishes nothing: the job keeps running and a later
// finalize still completes it.
func TestFinalizePrepareFaultKeepsJobRunningAndRetryable(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("prepare fault")

	err := f.jm.finalizeWithRun(f.jobID, func(*job.Run) (jobstore.Status, string, *int, error) {
		return "", "", nil, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("finalizeWithRun = %v, want the prepare fault", err)
	}
	if !f.stillRunning() || f.status(t) != jobstore.StatusRunning || len(f.notices) != 0 {
		t.Fatalf("prepare fault finished the job: running=%v status=%q notices=%d", f.stillRunning(), f.status(t), len(f.notices))
	}
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the prepare fault: %v", err)
	}
	if got := f.status(t); got != jobstore.StatusCompleted || len(f.notices) != 1 {
		t.Fatalf("retry left status=%q notices=%d, want completed with one notice", got, len(f.notices))
	}
}

// A job that is not running finalizes to nothing and records nothing.
func TestFinalizeUnknownJobIsANoOp(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	if err := f.jm.finalizeWithRun("job_missing", func(*job.Run) (jobstore.Status, string, *int, error) {
		t.Fatal("prepare ran for a job that is not running")
		return "", "", nil, nil
	}); err != nil {
		t.Fatalf("finalizeWithRun of an unknown job = %v", err)
	}
	if !f.stillRunning() || f.status(t) != jobstore.StatusRunning {
		t.Fatal("finalizing an unknown job disturbed the running job")
	}
}

// When the finish record cannot be journaled the job is not reported finished:
// it stays running, nobody is notified, and a retry finishes it once.
func TestFinalizeAppendFaultKeepsJobRunningUntilRetry(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("finish append fault")
	realAppend := f.jm.appendEvent
	failing := true
	f.jm.appendEvent = func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventJobFinished {
			return want
		}
		return realAppend(e)
	}

	if err := f.complete(); !errors.Is(err, want) {
		t.Fatalf("finalize = %v, want the append fault", err)
	}
	if !f.stillRunning() || f.status(t) != jobstore.StatusRunning || len(f.notices) != 0 {
		t.Fatalf("append fault finished the job: running=%v status=%q notices=%d", f.stillRunning(), f.status(t), len(f.notices))
	}
	failing = false
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the append fault healed: %v", err)
	}
	if got := f.status(t); got != jobstore.StatusCompleted || len(f.notices) != 1 {
		t.Fatalf("retry left status=%q notices=%d, want completed with one notice", got, len(f.notices))
	}
}

// A finish that is journaled but cannot be forwarded to the parent reports the
// fault each time it is retried and, once the parent is reachable, forwards the
// same terminal record rather than writing a second one.
func TestFinalizeForwardFaultRetriesTheSameJobTerminalRecord(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		armNotice   bool
		wantNotices int
	}{
		{name: "notified", armNotice: true, wantNotices: 1},
		{name: "kept", armNotice: false, wantNotices: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFinalizeFixture(t)
			want := errors.New("forward fault")
			failing := true
			f.forwardToParent(func(jobstore.Event) error {
				if failing {
					return want
				}
				return nil
			})
			run := runningJobByID(t, f.jm, f.jobID)
			finalize := func() error {
				code := 0
				if !tc.armNotice {
					return f.jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code)
				}
				return f.jm.finalizeWithRun(f.jobID, func(*job.Run) (jobstore.Status, string, *int, error) {
					return jobstore.StatusCompleted, "exit_zero", &code, nil
				})
			}

			if err := finalize(); !errors.Is(err, want) {
				t.Fatalf("finalize = %v, want the forward fault", err)
			}
			journaled, err := f.jm.loadStoredJob(f.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if journaled.Status != jobstore.StatusCompleted || journaled.TerminalGen == "" {
				t.Fatalf("journaled job = %+v, want the finish recorded despite the forward fault", journaled)
			}
			if err := finalize(); !errors.Is(err, want) {
				t.Fatalf("finalize while the parent is still unreachable = %v, want the forward fault", err)
			}

			failing = false
			if err := finalize(); err != nil {
				t.Fatalf("finalize after the forward healed: %v", err)
			}
			rec, err := f.jm.loadStoredJob(f.jobID)
			if err != nil {
				t.Fatal(err)
			}
			if got := rec.TerminalGen; got != journaled.TerminalGen {
				t.Fatalf("retry wrote a second terminal record: generation %q, want %q", got, journaled.TerminalGen)
			}
			finishes := slices.DeleteFunc(slices.Clone(f.forwarded), func(e jobstore.Event) bool { return e.Kind != jobstore.EventJobFinished })
			if len(finishes) != 1 || finishes[0].TerminalGen != journaled.TerminalGen {
				t.Fatalf("forwarded finishes = %+v, want exactly the journaled record", finishes)
			}
			if f.stillRunning() || len(f.notices) != tc.wantNotices {
				t.Fatalf("running=%v notices=%d, want the job gone with %d notices", f.stillRunning(), len(f.notices), tc.wantNotices)
			}
		})
	}
}

// When only the completion notice cannot be forwarded the finish stays
// journaled, the fault is reported, and the retry raises the notice once.
func TestFinalizeNoticeForwardFaultRetriesWithoutDuplicatingNotice(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("notice forward fault")
	failing := true
	f.forwardToParent(func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventJobNotificationPending {
			return want
		}
		return nil
	})

	if err := f.complete(); !errors.Is(err, want) {
		t.Fatalf("finalize = %v, want the notice forward fault", err)
	}
	if f.status(t) != jobstore.StatusCompleted {
		t.Fatalf("status = %q, want the finish journaled", f.status(t))
	}
	failing = false
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the forward healed: %v", err)
	}
	if f.stillRunning() || len(f.notices) != 1 {
		t.Fatalf("running=%v notices=%d, want the job gone with exactly one notice", f.stillRunning(), len(f.notices))
	}
	var forwarded []jobstore.EventKind
	for _, e := range f.forwarded {
		forwarded = append(forwarded, e.Kind)
	}
	if want := []jobstore.EventKind{jobstore.EventJobFinished, jobstore.EventJobNotificationPending}; !slices.Equal(forwarded, want) {
		t.Fatalf("forwarded %v, want the finish once and then the notice once", forwarded)
	}
}

// When the completion notice cannot be journaled the finish stays journaled, the
// fault is reported, no notice is raised, and the retry raises it once.
func TestFinalizeNoticeAppendFaultRetriesWithoutLosingNotice(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("notice append fault")
	failing := true
	realAppend := f.jm.appendEvent
	f.jm.appendEvent = func(e jobstore.Event) error {
		if failing && e.Kind == jobstore.EventJobNotificationPending {
			return want
		}
		return realAppend(e)
	}

	if err := f.complete(); !errors.Is(err, want) {
		t.Fatalf("finalize = %v, want the notice append fault", err)
	}
	if f.status(t) != jobstore.StatusCompleted || !f.stillRunning() || len(f.notices) != 0 {
		t.Fatalf("status=%q running=%v notices=%d, want the finish journaled, the job still running, no notice", f.status(t), f.stillRunning(), len(f.notices))
	}
	failing = false
	if err := f.complete(); err != nil {
		t.Fatalf("finalize after the append healed: %v", err)
	}
	if f.stillRunning() || len(f.notices) != 1 {
		t.Fatalf("running=%v notices=%d, want the job gone with exactly one notice", f.stillRunning(), len(f.notices))
	}
}

// Stopping a job that has already finished but is still waiting to be forwarded
// leaves its recorded outcome alone.
func TestStopJobAlreadyFinishedKeepsItsOutcome(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	f.forwardToParent(func(jobstore.Event) error { return errors.New("forward fault") })
	if err := f.complete(); err == nil {
		t.Fatal("finalize reported success despite the forward fault")
	}

	rec, err := f.jm.stop(f.jobID)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if rec.Status != jobstore.StatusCompleted || f.status(t) != jobstore.StatusCompleted {
		t.Fatalf("stop changed a finished job: returned %q, journaled %q", rec.Status, f.status(t))
	}
}

// A kept job whose watch registry cannot be updated stays in the running set so
// the finalize can be retried, and finishing it never raises a completion
// notice: the model already has the result.
func TestFinalizeKeptSyncRegistryFaultKeepsJobRunningUntilRetry(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	want := errors.New("registry append fault")
	failing := true
	f.jm.appendRegistry = func([]jobstore.Event) error {
		if failing {
			return want
		}
		return nil
	}
	run := runningJobByID(t, f.jm, f.jobID)
	code := 0

	if err := f.jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, want) {
		t.Fatalf("finalizeKeptSync = %v, want the registry fault", err)
	}
	if !f.stillRunning() {
		t.Fatal("registry fault removed the job from the running set")
	}
	failing = false
	if err := f.jm.finalizeKeptSync(run, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalizeKeptSync after the registry healed: %v", err)
	}
	if f.stillRunning() || f.status(t) != jobstore.StatusCompleted || len(f.notices) != 0 {
		t.Fatalf("retry left running=%v status=%q notices=%d", f.stillRunning(), f.status(t), len(f.notices))
	}
}

// The finish record names the output's byte count, so the output's metadata
// must already agree with it when the record is written.
func TestWriteFinishJobMakesOutputMetadataAgreeWithRecordedBytes(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	run := runningJobByID(t, f.jm, f.jobID)
	if _, err := run.Output.Append([]byte("kept output")); err != nil {
		t.Fatal(err)
	}

	terminal, err := f.jm.writeFinishJob(run, jobstore.StatusCompleted, "exit_zero", nil)
	if err != nil {
		t.Fatalf("writeFinishJob: %v", err)
	}
	// The sidecar itself, not a reader's fallback to the file size, must name
	// the bytes the finish record names.
	raw, err := os.ReadFile(run.Rec.OutputPath + ".meta.json")
	if err != nil {
		t.Fatalf("read output metadata: %v", err)
	}
	var meta struct {
		TotalBytes int64 `json:"total_bytes"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("decode output metadata: %v", err)
	}
	if want := int64(len("kept output")); terminal.OutputBytes != want || meta.TotalBytes != want {
		t.Fatalf("recorded bytes = %d, output metadata total = %d, want both %d", terminal.OutputBytes, meta.TotalBytes, want)
	}
}

// Stopping a job that is not there reports that, and a closed store reports
// itself.
func TestStopJobReportsUnknownJobAndClosedStore(t *testing.T) {
	t.Parallel()
	f := newFinalizeFixture(t)
	if _, err := f.jm.stop("job_missing"); !errors.Is(err, jobview.ErrNotFound) {
		t.Fatalf("stop of an unknown job = %v, want job not found", err)
	}
	if err := f.jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.jm.stop("job_missing"); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("stop on a closed store = %v, want ErrStoreClosed", err)
	}
}
