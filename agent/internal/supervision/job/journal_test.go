package job

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// The test-only createShell helper and the production commit path both persist
// StartedEvent, so folding it must reproduce every start field of the record.
func TestJobStartedEventFoldsBackToRecord(t *testing.T) {
	t.Parallel()
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	prov := &provenance.Causal{ChainTruncated: true}
	tests := []struct {
		name string
		rec  jobstore.JobRecord
	}{
		{"minimal", jobstore.JobRecord{JobID: "job_1", Type: jobstore.JobShell, Command: "true", StartedAt: startedAt}},
		{"full", jobstore.JobRecord{
			JobID: "job_2", Type: jobstore.JobShell, Command: "make", Background: true,
			Intent: "build", Description: "build it", OwnerSessionID: "own", VisibleToSession: "vis",
			ParentJobID: "job_1", ParentDelegateID: "del_1", StartedAt: startedAt,
			OutputPath: "/tmp/out", WorkingDir: "/work", Provenance: prov,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := tc.rec
			got := jobstore.Fold([]jobstore.Event{StartedEvent(&rec)})[rec.JobID]
			if got == nil {
				t.Fatal("event did not fold to a record")
			}
			want := rec
			want.Status, want.NotifyState = got.Status, got.NotifyState
			if !reflect.DeepEqual(*got, want) {
				t.Fatalf("folded record = %+v, want %+v", *got, want)
			}
		})
	}
}

func startJournalShell(t *testing.T) (*jobstore.Store, *Run) {
	t.Helper()
	dir, store := openJobStore(t)
	id := "job_" + owner + "_000000000000"
	rec := &jobstore.JobRecord{
		JobID: id, Type: jobstore.JobShell, Command: "x", Status: jobstore.StatusRunning,
		StartedAt: time.Now(), OwnerSessionID: owner, OutputPath: filepath.Join(dir, "jobs", id+".log"),
	}
	output, err := jobstore.CreateOutputNoSync(rec.OutputPath, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	if err := store.Append(StartedEvent(rec)); err != nil {
		t.Fatal(err)
	}
	run := NewRun(rec, output, nil)
	run.DurableStarted = true
	return store, run
}

func TestFinalizeRetriesOnlyUnrecordedWork(t *testing.T) {
	t.Parallel()
	store, run := startJournalShell(t)
	_, closed := openJobStore(t)
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var runs Registry
	rec := run.Rec
	runs.Put(run)
	prepare := func(*Run) (jobstore.Status, string, *int, error) {
		code := 7
		return jobstore.StatusFailed, "exit_nonzero", &code, nil
	}
	forwardFault := errors.New("forward fault")
	finish := func(journal *jobstore.Store, publishErr error) error {
		return runs.Finalize(&mu, rec.JobID, func(current *Run, terminal *TerminalJob) error {
			if current != run || current.Finalize == nil {
				t.Fatal("finalization did not claim the live run")
			}
			got, err := runs.FinishOrReplay(&mu, current, terminal, prepare, time.Now, journal.Append)
			if err != nil {
				return err
			}
			if got == nil || got != run.Terminal || got.Generation == "" || got.Generation != rec.TerminalGen {
				t.Fatalf("terminal = %+v, live record = %+v", got, rec)
			}
			return publishErr
		})
	}
	if err := finish(closed, nil); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("append failure = %v", err)
	}
	if runs.Get(rec.JobID) != run || run.Finalize != nil || run.Terminal != nil || rec.Status != jobstore.StatusRunning || rec.TerminalGen != "" {
		t.Fatalf("failed append left run %+v, record %+v", run, rec)
	}
	if err := finish(store, forwardFault); !errors.Is(err, forwardFault) {
		t.Fatalf("publish failure = %v", err)
	}
	first := run.Terminal
	prepare = func(*Run) (jobstore.Status, string, *int, error) {
		t.Fatal("retry prepared a second outcome")
		return "", "", nil, nil
	}
	if err := finish(store, nil); err != nil {
		t.Fatal(err)
	}
	events, err := store.LoadEvents()
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Kind != jobstore.EventJobFinished || events[1].TerminalGen != first.Generation || run.Terminal != first {
		t.Fatalf("retry terminal = %+v, first = %+v, journal = %+v", run.Terminal, first, events)
	}
	if rec.Status != jobstore.StatusFailed || rec.Reason != "exit_nonzero" || rec.ExitCode == nil || *rec.ExitCode != 7 || rec.EndedAt == nil || !rec.EndedAt.Equal(events[1].TS) {
		t.Fatalf("live record = %+v, finish = %+v", rec, events[1])
	}
}

func TestFinalizeDoesNotInstallOverReplacement(t *testing.T) {
	t.Parallel()
	store, run := startJournalShell(t)
	var mu sync.Mutex
	var runs Registry
	next := NewRun(run.Rec.Clone(), nil, nil)
	attempt := &FinalizeAttempt{Done: make(chan struct{})}
	next.Finalize = attempt
	runs.Put(run)
	prepare := func(*Run) (jobstore.Status, string, *int, error) {
		return jobstore.StatusCompleted, "exit_zero", nil, nil
	}
	appendEvent := func(e jobstore.Event) error {
		if !mu.TryLock() {
			t.Fatal("journal append held the manager lock")
		}
		runs.Put(next)
		mu.Unlock()
		return store.Append(e)
	}
	err := runs.Finalize(&mu, run.Rec.JobID, func(current *Run, terminal *TerminalJob) error {
		_, err := runs.FinishOrReplay(&mu, current, terminal, prepare, time.Now, appendEvent)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if runs.Get(run.Rec.JobID) != next || next.Finalize != attempt || next.Terminal != nil || next.Rec.Status != jobstore.StatusRunning {
		t.Fatalf("stale completion modified replacement: %+v", next)
	}
	if run.Terminal != nil || run.Rec.Status != jobstore.StatusRunning {
		t.Fatalf("finish installed after replacement: %+v", run)
	}
}

// The finish record names the output's byte count, so the output's metadata
// must already agree with it when the record is written.
func TestWriteFinishJobMakesOutputMetadataAgreeWithRecordedBytes(t *testing.T) {
	t.Parallel()
	store, run := startJournalShell(t)
	var mu sync.Mutex
	var runs Registry
	runs.Put(run)
	if _, err := run.Output.Append([]byte("kept output")); err != nil {
		t.Fatal(err)
	}

	prepare := func(*Run) (jobstore.Status, string, *int, error) {
		return jobstore.StatusCompleted, "exit_zero", nil, nil
	}
	terminal, err := runs.FinishOrReplay(&mu, run, nil, prepare, time.Now, store.Append)
	if err != nil {
		t.Fatalf("FinishOrReplay: %v", err)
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
	stored, err := store.LoadJob(run.Rec.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || stored.OutputBytes != meta.TotalBytes || run.Rec.OutputBytes != meta.TotalBytes {
		t.Fatalf("journal = %+v, live = %+v, metadata = %+v", stored, run.Rec, meta)
	}
}

func TestCovTerminalRecordPersistError(t *testing.T) {
	t.Parallel()
	_, store := openJobStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	rec := &jobstore.JobRecord{JobID: "job_closed"}
	_, err := WriteFinish(rec, nil, jobstore.StatusFailed, "", nil, time.Now, store.Append)
	failure, ok := errors.AsType[*terminalRecordPersistError](err)
	if !ok || failure.status != jobstore.StatusFailed || !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("terminal append failure = %#v", err)
	}
	prefix, ok := strings.CutSuffix(err.Error(), jobstore.ErrStoreClosed.Error())
	if !ok || strings.TrimSpace(prefix) == "" {
		t.Fatalf("missing context or underlying error: %q", err)
	}
}

func TestCovAppendStartForwardFailure(t *testing.T) {
	t.Parallel()
	store, run := startJournalShell(t)
	rec, output := run.Rec, run.Output
	content := []byte("some output\n")
	if _, err := output.Append(content); err != nil {
		t.Fatalf("appendJobOutput: %v", err)
	}
	wantEndedAt := time.Now()
	sourceProvenance := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "gen_1"}},
		Chain:     []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
	}
	rec.Provenance = sourceProvenance
	err := AppendStartForwardFailure(rec, output, func() time.Time { return wantEndedAt }, store.Append)
	if err != nil {
		t.Fatalf("with output: %v", err)
	}
	sourceProvenance.WatchKeys[0].WatchID = "mutated"
	sourceProvenance.Chain[0].DeliveryID = "mutated"

	// Verify the event was appended.
	recs, err := store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	failedRec := recs[rec.JobID]
	if failedRec == nil {
		t.Fatal("failed job record should exist")
	}
	if failedRec.Status != jobstore.StatusFailed || failedRec.Reason != "forward_failed" || failedRec.OutputBytes != int64(len(content)) {
		t.Fatalf("forward-failed outcome = %+v, want failed/forward_failed/%d bytes", failedRec, len(content))
	}
	if failedRec.TerminalGen == "" || failedRec.EndedAt == nil || !failedRec.EndedAt.Equal(wantEndedAt) {
		t.Fatalf("terminal generation/end time = (%q, %v), want non-empty/%v", failedRec.TerminalGen, failedRec.EndedAt, wantEndedAt)
	}
	wantProvenance := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "gen_1"}},
		Chain:     []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
	}
	if !reflect.DeepEqual(failedRec.Provenance, wantProvenance) {
		t.Fatalf("forward-failed provenance = %#v, want %#v", failedRec.Provenance, wantProvenance)
	}
}
