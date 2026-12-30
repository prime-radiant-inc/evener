package jobstore

import (
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/provenance"
)

type noReopenFs struct {
	afero.Fs
	denyOpen atomic.Bool
}

func (f *noReopenFs) Open(name string) (afero.File, error) {
	if f.denyOpen.Load() {
		return nil, os.ErrPermission
	}
	return f.Fs.Open(name)
}

func (f *noReopenFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if f.denyOpen.Load() {
		return nil, os.ErrPermission
	}
	return f.Fs.OpenFile(name, flag, perm)
}

// A long session starts thousands of jobs under a few lineages, so the
// retained fold keeps one copy of a lineage that consecutive jobs repeat. A
// record handed out is still the caller's own: editing it reaches no other.
func TestRetainedJobsShareARepeatedLineage(t *testing.T) {
	t.Parallel()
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

// Once the cursor has folded the journal and no new bytes were appended,
// Load, LoadJob, LoadJobsWhere, and SelectJobs serve complete finished and
// running records from memory without reopening or decoding the journal.
func TestRetainedFoldAnswersWithoutReopeningUnchangedJournal(t *testing.T) {
	// Not parallel: wraps the package-level DecodeJournalEvent seam.
	fs := &noReopenFs{Fs: afero.NewMemMapFs()}
	const path = "/jobs.jsonl"
	store, err := openFs(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	store.disableSync = true
	t.Cleanup(func() { _ = store.Close() })

	at := time.Unix(100, 0).UTC()
	written := []Event{
		{Kind: EventJobStarted, TS: at, JobID: "job_a", Type: JobShell, StartedAt: &at, OwnerSessionID: "owner", Command: "cmd_a", Description: "desc_a", Intent: "intent_a", Task: "task_a", OutputPath: "/out/a"},
		{Kind: EventJobStarted, TS: at, JobID: "job_b", Type: JobShell, StartedAt: &at, OwnerSessionID: "owner", Command: "cmd_b", Description: "desc_b", Intent: "intent_b", Task: "task_b", OutputPath: "/out/b"},
		{Kind: EventJobStarted, TS: at, JobID: "job_c", Type: JobShell, StartedAt: &at, OwnerSessionID: "owner", Command: "cmd_c", Description: "desc_c", Intent: "intent_c", Task: "task_c", OutputPath: "/out/c"},
		{Kind: EventJobFinished, TS: at, JobID: "job_a", Status: StatusCompleted, EndedAt: &at, TerminalGen: "gen_a"},
		{Kind: EventJobFinished, TS: at, JobID: "job_b", Status: StatusCompleted, EndedAt: &at, TerminalGen: "gen_b"},
	}
	if err := store.AppendBatch(written); err != nil {
		t.Fatal(err)
	}
	for i := range written {
		written[i].Seq = int64(i + 1)
	}
	if _, err := store.Load(); err != nil {
		t.Fatal(err)
	}

	fs.denyOpen.Store(true)
	var decoded atomic.Int64
	oldDecode := DecodeJournalEvent
	DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { DecodeJournalEvent = oldDecode })

	want := Fold(written)
	all, err := store.Load()
	if err != nil {
		t.Fatalf("Load on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("Load = %+v, want %+v", all, want)
	}
	one, err := store.LoadJob("job_a")
	if err != nil {
		t.Fatalf("LoadJob on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(one, want["job_a"]) {
		t.Fatalf("LoadJob = %+v, want %+v", one, want["job_a"])
	}
	finishedOnly, err := store.LoadJobsWhere(func(r *JobRecord) bool { return r.Status == StatusCompleted })
	if err != nil {
		t.Fatalf("LoadJobsWhere on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(finishedOnly["job_a"], want["job_a"]) || !reflect.DeepEqual(finishedOnly["job_b"], want["job_b"]) {
		t.Fatalf("LoadJobsWhere = %+v, want finished jobs intact", finishedOnly)
	}
	chosen, err := store.SelectJobs(func(jobs map[string]*JobRecord) []*JobRecord {
		for _, id := range []string{"job_a", "job_b", "job_c"} {
			if jobs[id].Command == "" || jobs[id].OutputPath == "" {
				t.Errorf("retained fold dropped fields for %s: %+v", id, jobs[id])
			}
		}
		return []*JobRecord{jobs["job_c"], jobs["job_a"]}
	})
	if err != nil {
		t.Fatalf("SelectJobs on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(chosen, []*JobRecord{want["job_c"], want["job_a"]}) {
		t.Fatalf("SelectJobs = %+v, want %+v", chosen, []*JobRecord{want["job_c"], want["job_a"]})
	}
	if got := decoded.Load(); got != 0 {
		t.Fatalf("reads of an unchanged journal decoded %d events, want 0", got)
	}
}
