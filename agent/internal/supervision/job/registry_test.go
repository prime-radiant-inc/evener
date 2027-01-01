package job

import (
	"maps"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestRegistryPutGetRemoveReplace(t *testing.T) {
	t.Parallel()
	var reg Registry
	if reg.Len() != 0 || reg.Get("job_1") != nil {
		t.Fatal("zero registry contains a run")
	}
	first := &Run{Rec: &jobstore.JobRecord{JobID: "job_1"}}
	second := &Run{Rec: &jobstore.JobRecord{JobID: "job_2"}}
	reg.Put(first)
	reg.Put(second)
	if got := reg.Get("job_1"); got != first {
		t.Fatalf("Get(job_1) = %p, want first run", got)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() = %d, want 2", got)
	}
	replacement := &Run{Rec: &jobstore.JobRecord{JobID: "job_1"}}
	reg.Put(replacement)
	if got := reg.Get("job_1"); got != replacement {
		t.Fatalf("Get(job_1) after replace = %p, want replacement", got)
	}
	if got := reg.Len(); got != 2 {
		t.Fatalf("Len() after replace = %d, want 2", got)
	}
	reg.Remove("job_1")
	if reg.Get("job_1") != nil {
		t.Fatal("removed run is still registered")
	}
	reg.Remove("job_1")
	if runs := maps.Collect(reg.All()); len(runs) != 1 || runs["job_2"] != second {
		t.Fatalf("All() = %v, want only job_2", runs)
	}
	if got := slices.Collect(reg.Finishing()); len(got) != 0 {
		t.Fatalf("removing a run left finishing channels: %v", got)
	}
}

func TestRegistryCompletionSurvivesReplacement(t *testing.T) {
	t.Parallel()
	var reg Registry
	run := NewRun(&jobstore.JobRecord{JobID: "job_1"}, nil, nil)
	reg.Put(run)
	reg.Finish(run)
	if reg.Len() != 0 || reg.Get("job_1") != nil {
		t.Fatal("finishing run is still live")
	}
	waiting := slices.Collect(reg.Finishing())
	replacement := NewRun(run.Rec, nil, nil)
	reg.Put(replacement)
	if len(waiting) != 1 || waiting[0] != run.Done() || reg.Get("job_1") != replacement {
		t.Fatal("the replacement displaced the pending completion")
	}
	run.CloseDoneDurable()
	select {
	case <-waiting[0]:
	default:
		t.Fatal("original completion did not release the waiter")
	}
	select {
	case <-replacement.Done():
		t.Fatal("original completion released the replacement")
	default:
	}
}

func TestRegistryFinishingTracking(t *testing.T) {
	t.Parallel()
	var reg Registry
	finish := func(id string) *Run {
		run := NewRun(&jobstore.JobRecord{JobID: id}, nil, nil)
		reg.Put(run)
		reg.Finish(run)
		return run
	}
	first := finish("job_1")
	second := finish("job_2")
	if got := slices.Collect(reg.Finishing()); len(got) != 2 || got[0] != first.Done() || got[1] != second.Done() {
		t.Fatalf("Finishing() = %v, want [first second]", got)
	}
	first.CloseDoneDurable()
	third := finish("job_3")
	got := slices.Collect(reg.Finishing())
	if len(got) != 2 || got[0] != second.Done() || got[1] != third.Done() {
		t.Fatalf("Finishing() after prune = %v, want [second third]", got)
	}
	second.CloseDoneDurable()
	finish("job_4")
	if got[0] != second.Done() || got[1] != third.Done() {
		t.Fatal("pruning changed captured completion channels")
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

func TestRunTransitionState(t *testing.T) {
	t.Parallel()
	run := NewRun(&jobstore.JobRecord{JobID: "job_1"}, nil, nil)
	if run.IsTransitioningLocked() {
		t.Fatal("fresh run is transitioning")
	}
	run.StopStatus = jobstore.StatusCancelled
	if !run.IsTransitioningLocked() {
		t.Fatal("stopped run is not transitioning")
	}
	var nilRun *Run
	if nilRun.IsTransitioningLocked() {
		t.Fatal("nil run reported transitioning")
	}
}
