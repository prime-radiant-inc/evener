package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// A job that starts while a listing is being selected is in the store but not
// in the live snapshot the listing began with. It is still listed with the
// fields only its live record carries.
func TestListingOverlaysAJobThatStartsDuringSelection(t *testing.T) {
	jm := newTestJM(t)
	const jobID = "job_started_mid_listing"
	started := jm.now()
	if err := jm.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := jm.store.LoadJob(jobID)
	if err != nil || stored == nil {
		t.Fatalf("LoadJob = %v, %v", stored, err)
	}

	const phase = "phase only the live record knows"
	jobs, err := jm.selectListedJobs(listFilter{}, func(jobs []*jobstore.JobRecord) []*jobstore.JobRecord {
		live := stored.Clone()
		live.Phase = phase
		jm.mu.Lock()
		jm.running[jobID] = &runningJob{rec: live, durableStarted: true, done: make(chan struct{})}
		jm.mu.Unlock()
		return jobs
	})
	jm.mu.Lock()
	delete(jm.running, jobID)
	jm.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].JobID != jobID || jobs[0].Phase != phase {
		t.Fatalf("listing = %+v, want %s with its live phase", jobs, jobID)
	}
}
