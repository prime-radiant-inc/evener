package job

import (
	"errors"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
)

// A job that starts while a listing is being selected is in the store but not
// in the live snapshot the listing began with. It is still listed with the
// fields only its live record carries.
func TestListingOverlaysAJobThatStartsDuringSelection(t *testing.T) {
	t.Parallel()
	_, store := openJobStore(t)
	const jobID = "job_started_mid_listing"
	started := time.Unix(1000, 0).UTC()
	if err := store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: owner, VisibleToSession: owner, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadJob(jobID)
	if err != nil || stored == nil {
		t.Fatalf("LoadJob = %v, %v", stored, err)
	}

	const phase = "phase only the live record knows"
	run := NewRun(stored.Clone(), nil, nil)
	var runs Registry
	var mu sync.Mutex
	mu.Lock()
	runs.Put(run)
	mu.Unlock()
	listing := NewListing(store, owner, &runs, &mu)
	jobs, err := listing.selectListedJobs(jobview.Filter{}, func(jobs []*jobstore.JobRecord) []*jobstore.JobRecord {
		// This test owns the only goroutine using run. Publish the durable
		// start between snapshots without taking the listing lock under the
		// store lock.
		run.Rec.Phase = phase
		run.DurableStarted = true
		return jobs
	})
	mu.Lock()
	runs.Remove(jobID)
	mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].JobID != jobID || jobs[0].Phase != phase {
		t.Fatalf("listing = %+v, want %s with its live phase", jobs, jobID)
	}
}

func TestListingSurfacesLoadFailure(t *testing.T) {
	t.Parallel()
	_, store := openJobStore(t)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	var runs Registry
	var mu sync.Mutex
	listing := NewListing(store, owner, &runs, &mu)

	if _, _, err := listing.ListPage(jobview.Filter{}); err == nil {
		t.Fatal("ListPage returned nil error")
	}
	if jobs := listing.List(jobview.Filter{}); jobs != nil {
		t.Fatalf("List = %+v, want nil on load error", jobs)
	}
}

// Listing applies the offset and then the limit to the newest-first order, with
// jobs that started together in id order, and still reports how many matched.
func TestListingAppliesOffsetAndLimitNewestFirst(t *testing.T) {
	t.Parallel()
	_, store := openJobStore(t)
	var runs Registry
	var mu sync.Mutex
	listing := NewListing(store, owner, &runs, &mu)
	base := time.Unix(1000, 0).UTC()
	for _, job := range []struct {
		id     string
		offset time.Duration
	}{
		{"job_tied_b", 0}, {"job_tied_a", 0}, {"job_middle", time.Second}, {"job_newest", 2 * time.Second},
	} {
		id, started := job.id, base.Add(job.offset)
		if err := store.AppendBatch([]jobstore.Event{
			{Kind: jobstore.EventJobStarted, TS: started, JobID: id, Type: jobstore.JobShell, OwnerSessionID: owner, VisibleToSession: owner, StartedAt: &started},
			{Kind: jobstore.EventJobFinished, TS: started, JobID: id, Status: jobstore.StatusCompleted, EndedAt: &started, TerminalGen: "tg-" + id},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		filter jobview.Filter
		want   []string
	}{
		{name: "limit", filter: jobview.Filter{Limit: 1}, want: []string{"job_newest"}},
		{name: "offset_and_limit", filter: jobview.Filter{Offset: 1, Limit: 1}, want: []string{"job_middle"}},
		{name: "same_start_time_in_id_order", filter: jobview.Filter{Offset: 2}, want: []string{"job_tied_a", "job_tied_b"}},
		{name: "offset_past_end", filter: jobview.Filter{Offset: 5}, want: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs, total, err := listing.ListPage(tc.filter)
			if err != nil || total != 4 {
				t.Fatalf("ListPage = (%d jobs of %d, %v), want a total of 4", len(jobs), total, err)
			}
			var got []string
			for _, rec := range jobs {
				got = append(got, rec.JobID)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("listed %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("listed %v, want %v", got, tc.want)
				}
			}
		})
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listing.ListPage(jobview.Filter{}); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("ListPage on a closed store = %v, want ErrStoreClosed", err)
	}
}
