package job

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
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
	dir, store := openJobStore(t)
	jobID := "job_" + owner + "_000000000000"
	output, err := jobstore.CreateOutputNoSync(filepath.Join(dir, "jobs", jobID+".log"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	rec := &jobstore.JobRecord{JobID: jobID, Type: jobstore.JobShell, Command: "x", StartedAt: time.Now(), OwnerSessionID: owner}
	if err := store.Append(StartedEvent(rec)); err != nil {
		t.Fatal(err)
	}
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
	err = AppendStartForwardFailure(rec, output, func() time.Time { return wantEndedAt }, store.Append)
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
	failedRec := recs[jobID]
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
