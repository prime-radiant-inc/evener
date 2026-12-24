package jobstore

import (
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/provenance"
)

// A long session starts thousands of jobs under a few lineages, so the
// retained fold keeps one copy of a lineage that consecutive jobs repeat. A
// record handed out is still the caller's own: editing it reaches no other.
func TestRetainedJobsShareARepeatedLineage(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	lineage := func(delivery string) *provenance.Causal {
		return &provenance.Causal{Chain: []provenance.Entry{{Kind: "watch", WatchID: "watch_one", DeliveryID: delivery}}}
	}
	for _, job := range []struct{ id, delivery string }{{"job_a", "first"}, {"job_b", "first"}, {"job_c", "second"}} {
		for _, event := range []Event{
			{Kind: EventJobStarted, JobID: job.id, Type: JobShell, Provenance: lineage(job.delivery)},
			{Kind: EventJobFinished, JobID: job.id, Status: StatusCompleted, TerminalGen: "g", Provenance: lineage(job.delivery)},
		} {
			if err := store.Append(event); err != nil {
				t.Fatal(err)
			}
		}
	}

	store.mu.Lock()
	folds, err := store.foldsLocked()
	store.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	jobs := folds.jobs
	if jobs["job_a"].Provenance != jobs["job_b"].Provenance {
		t.Error("two jobs of one lineage retain a copy each")
	}
	if !reflect.DeepEqual(jobs["job_c"].Provenance, lineage("second")) {
		t.Errorf("job_c lineage = %+v, want its own", jobs["job_c"].Provenance)
	}

	records, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records["job_a"].Provenance.Chain[0].DeliveryID = "edited"
	again, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"job_a", "job_b"} {
		if !reflect.DeepEqual(again[id].Provenance, lineage("first")) {
			t.Errorf("%s lineage = %+v after a caller edited its copy of job_a", id, again[id].Provenance)
		}
	}
}
