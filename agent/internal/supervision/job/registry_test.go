package job

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestRegistryPutGetRemoveReplace(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	first := &Run{Rec: &jobstore.JobRecord{JobID: "job_1"}}
	second := &Run{Rec: &jobstore.JobRecord{JobID: "job_2"}}
	reg.Put(first)
	reg.Put(second)
	if got, ok := reg.Get("job_1"); !ok || got != first {
		t.Fatalf("Get(job_1) = (%p, %t), want first run", got, ok)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
	replacement := &Run{Rec: &jobstore.JobRecord{JobID: "job_1"}}
	reg.Put(replacement)
	if got, ok := reg.Get("job_1"); !ok || got != replacement {
		t.Fatalf("Get(job_1) after replace = (%p, %t), want replacement", got, ok)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() after replace = %d, want 2", got)
	}
	if removed, ok := reg.Remove("job_1"); !ok || removed != replacement {
		t.Fatalf("Remove(job_1) = (%p, %t), want replacement", removed, ok)
	}
	if _, ok := reg.Get("job_1"); ok {
		t.Fatal("removed run is still registered")
	}
	if removed, ok := reg.Remove("job_1"); ok || removed != nil {
		t.Fatalf("second Remove(job_1) = (%p, %t), want absent", removed, ok)
	}
	if ids := reg.IDs(); !slices.Equal(ids, []string{"job_2"}) {
		t.Fatalf("IDs() = %v, want [job_2]", ids)
	}
	if runs := reg.List(); len(runs) != 1 || runs[0] != second {
		t.Fatalf("List() = %v, want [second]", runs)
	}
}

func TestRegistryListSnapshotIsolation(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	run := &Run{Rec: &jobstore.JobRecord{JobID: "job_1"}}
	reg.Put(run)
	snapshot := reg.List()
	snapshot[0] = &Run{Rec: &jobstore.JobRecord{JobID: "other"}}
	if got, ok := reg.Get("job_1"); !ok || got != run {
		t.Fatalf("mutating List snapshot changed registry: Get(job_1) = (%p, %t)", got, ok)
	}
	if got := reg.Len(); got != 1 {
		t.Fatalf("Len() = %d, want 1", got)
	}
}

func TestRegistryDurableViews(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	durable := &Run{Rec: &jobstore.JobRecord{JobID: "job_durable"}, DurableStarted: true}
	pending := &Run{Rec: &jobstore.JobRecord{JobID: "job_pending"}}
	reg.Put(durable)
	reg.Put(pending)
	if got := reg.LenDurable(); got != 1 {
		t.Fatalf("LenDurable() = %d, want 1", got)
	}
	if ids := reg.DurableIDs(); !slices.Equal(ids, []string{"job_durable"}) {
		t.Fatalf("DurableIDs() = %v, want [job_durable]", ids)
	}
	if !reg.HasDurable("job_durable") || reg.HasDurable("job_pending") || reg.HasDurable("missing") {
		t.Fatal("HasDurable disagreed with DurableStarted")
	}
	if got, ok := reg.GetDurable("job_durable"); !ok || got != durable {
		t.Fatalf("GetDurable(job_durable) = (%p, %t), want durable run", got, ok)
	}
	if got, ok := reg.GetDurable("job_pending"); ok || got != nil {
		t.Fatalf("GetDurable(job_pending) = (%p, %t), want not durable", got, ok)
	}
}

func TestRegistryFinishingTracking(t *testing.T) {
	t.Parallel()
	reg := NewRegistry()
	first := make(chan struct{})
	second := make(chan struct{})
	reg.AddFinishing(first)
	reg.AddFinishing(second)
	if got := reg.Finishing(); len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("Finishing() = %v, want [first second]", got)
	}
	close(first)
	third := make(chan struct{})
	reg.AddFinishing(third)
	got := reg.Finishing()
	if len(got) != 2 || got[0] != second || got[1] != third {
		t.Fatalf("Finishing() after prune = %v, want [second third]", got)
	}
	got[0] = nil
	if refreshed := reg.Finishing(); len(refreshed) != 2 || refreshed[0] != second {
		t.Fatalf("mutating Finishing snapshot changed registry: %v", refreshed)
	}
}

func TestRunCloseDoneClosesOnceWithEachCompletionKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		close func(*Run)
		want  RunCompletion
	}{
		{name: "unknown", close: (*Run).CloseDone, want: RunCompletionUnknown},
		{name: "durable", close: (*Run).CloseDoneDurable, want: RunCompletionDurable},
		{name: "abandoned", close: (*Run).CloseDoneAbandoned, want: RunCompletionAbandoned},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := NewRun(&jobstore.JobRecord{JobID: "job_1"}, nil, nil)
			done := run.Done()
			tc.close(run)
			tc.close(run)
			run.CloseDoneWith(RunCompletionAbandoned)
			select {
			case <-done:
			default:
				t.Fatal("completion channel is not closed")
			}
			if got := RunCompletion(run.Completion.Load()); got != tc.want {
				t.Fatalf("completion = %v, want %v", got, tc.want)
			}
			if run.Done() != done {
				t.Fatal("Done() returned a different channel")
			}
		})
	}
	var nilRun *Run
	nilRun.CloseDone()
	nilRun.CloseDoneDurable()
	nilRun.CloseDoneAbandoned()
}

func TestRunSignalAndTransitionState(t *testing.T) {
	t.Parallel()
	run := NewRun(&jobstore.JobRecord{JobID: "job_1"}, nil, nil)
	if run.IsTransitioningLocked() {
		t.Fatal("fresh run is transitioning")
	}
	called := false
	run.SetSignal(func() { called = true })
	run.Signal()()
	if !called {
		t.Fatal("Signal() did not return the installed callback")
	}
	run.StopStatus = jobstore.StatusCancelled
	if !run.IsTransitioningLocked() {
		t.Fatal("stopped run is not transitioning")
	}
	var nilRun *Run
	if nilRun.IsTransitioningLocked() || nilRun.Signal() != nil || nilRun.Done() != nil {
		t.Fatal("nil run reported live state")
	}
}
