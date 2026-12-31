package jobstore

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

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

func TestRetainedJobsShareInterleavedLineagesAndInternStrings(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Build each lineage with freshly allocated strings so pointer sharing
	// comes from interning rather than shared string headers.
	freshString := func(s string) string {
		b := []byte(s)
		return string(b)
	}
	lineage := func(delivery string) *provenance.Causal {
		return &provenance.Causal{
			WatchKeys:         []provenance.WatchKey{{WatchID: freshString("watch_shared"), WatchGeneration: freshString("gen_1")}},
			Chain:             []provenance.Entry{{Kind: freshString("watch"), WatchID: freshString("watch_shared"), WatchGeneration: freshString("gen_1"), DeliveryID: freshString(delivery), SessionID: freshString("sess_1"), JobID: freshString("job_origin")}},
			FireKeys:          []provenance.FireKey{{WatchID: freshString("watch_shared"), WatchGeneration: freshString("gen_1"), DeliveryID: freshString(delivery)}},
			SessionMessageIDs: []string{freshString("msg_shared")},
		}
	}

	jobs := []struct{ id, delivery string }{
		{"job_1", "alpha"},
		{"job_2", "beta"},
		{"job_3", "gamma"},
		{"job_4", "alpha"},
		{"job_5", "beta"},
		{"job_6", "gamma"},
		{"job_7", "alpha"},
	}
	for _, job := range jobs {
		for _, event := range []Event{
			{Kind: EventJobStarted, JobID: job.id, Type: JobShell, Provenance: lineage(job.delivery)},
			{Kind: EventJobFinished, JobID: job.id, Status: StatusCompleted, TerminalGen: "g", Provenance: lineage(job.delivery)},
			{Kind: EventJobNotificationPending, JobID: job.id, TerminalGen: "g", Provenance: lineage(job.delivery)},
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
	recs := folds.jobs
	if recs["job_1"].Provenance != recs["job_4"].Provenance || recs["job_1"].Provenance != recs["job_7"].Provenance {
		t.Error("interleaved jobs sharing lineage alpha retained distinct pointers")
	}
	if recs["job_2"].Provenance != recs["job_5"].Provenance {
		t.Error("interleaved jobs sharing lineage beta retained distinct pointers")
	}
	if recs["job_3"].Provenance != recs["job_6"].Provenance {
		t.Error("interleaved jobs sharing lineage gamma retained distinct pointers")
	}
	if recs["job_1"].NotificationProvenance != recs["job_1"].Provenance {
		t.Error("matching NotificationProvenance did not share Provenance pointer")
	}
	if recs["job_1"].Provenance == recs["job_2"].Provenance || recs["job_2"].Provenance == recs["job_3"].Provenance {
		t.Error("distinct lineages collapsed to the same pointer")
	}
	// Distinct lineages share interned low-cardinality strings (e.g. WatchID)
	// without pinning high-cardinality delivery, job, or session-message IDs.
	if unsafe.StringData(recs["job_1"].Provenance.WatchKeys[0].WatchID) != unsafe.StringData(recs["job_2"].Provenance.WatchKeys[0].WatchID) {
		t.Error("distinct lineages did not share interned WatchID backing storage")
	}
	for _, uninterned := range []string{"alpha", "beta", "gamma", "job_origin", "msg_shared"} {
		if _, pinned := folds.repeated.strings[uninterned]; pinned {
			t.Errorf("high-cardinality string %q was pinned in repeated.strings", uninterned)
		}
	}
	if !reflect.DeepEqual(recs["job_4"].Provenance, lineage("alpha")) || !reflect.DeepEqual(recs["job_5"].Provenance, lineage("beta")) || !reflect.DeepEqual(recs["job_6"].Provenance, lineage("gamma")) {
		t.Error("interned lineages lost equality with source values")
	}

	// Verify cloning on read still isolates callers from the interned values.
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded["job_1"].Provenance.FireKeys[0].DeliveryID = "mutated"
	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloaded["job_4"].Provenance, lineage("alpha")) {
		t.Fatalf("mutating loaded job_1 leaked into job_4: %+v", reloaded["job_4"].Provenance)
	}
}

func TestRepeatedJobValuesBoundsInternedLineages(t *testing.T) {
	t.Parallel()
	var repeated repeatedJobValues
	total := maxInternedLineages + 25
	for i := range total {
		delivery := fmt.Sprintf("delivery_%d", i)
		jobID := fmt.Sprintf("job_%d", i)
		msgID := fmt.Sprintf("msg_%d", i)
		watchID := fmt.Sprintf("watch_cap_%d", i)
		watchGen := fmt.Sprintf("gen_cap_%d", i)
		rec := &JobRecord{
			JobID: jobID,
			Provenance: &provenance.Causal{
				WatchKeys:         []provenance.WatchKey{{WatchID: watchID, WatchGeneration: watchGen}},
				Chain:             []provenance.Entry{{Kind: "watch", WatchID: watchID, WatchGeneration: watchGen, DeliveryID: delivery, SessionID: "sess_cap", JobID: jobID}},
				FireKeys:          []provenance.FireKey{{WatchID: watchID, WatchGeneration: watchGen, DeliveryID: delivery}},
				SessionMessageIDs: []string{msgID},
			},
		}
		repeated.share(rec)
		if repeated.lineageCount > maxInternedLineages || len(repeated.lineages) > maxInternedLineages {
			t.Fatalf("after %d lineages: lineageCount=%d len(lineages)=%d, want <= %d", i+1, repeated.lineageCount, len(repeated.lineages), maxInternedLineages)
		}
		if len(repeated.strings) > maxInternedStrings {
			t.Fatalf("after %d lineages: len(strings)=%d, want <= %d", i+1, len(repeated.strings), maxInternedStrings)
		}
		for _, highCard := range []string{delivery, jobID, msgID} {
			if _, pinned := repeated.strings[highCard]; pinned {
				t.Fatalf("high-cardinality string %q was pinned in repeated.strings", highCard)
			}
		}
	}

	// Oldest lineage was evicted by FIFO; newest lineage is still interned.
	oldest := &JobRecord{
		Provenance: &provenance.Causal{
			WatchKeys:         []provenance.WatchKey{{WatchID: "watch_cap_0", WatchGeneration: "gen_cap_0"}},
			Chain:             []provenance.Entry{{Kind: "watch", WatchID: "watch_cap_0", WatchGeneration: "gen_cap_0", DeliveryID: "delivery_0", SessionID: "sess_cap", JobID: "job_0"}},
			FireKeys:          []provenance.FireKey{{WatchID: "watch_cap_0", WatchGeneration: "gen_cap_0", DeliveryID: "delivery_0"}},
			SessionMessageIDs: []string{"msg_0"},
		},
	}
	if _, stillCached := repeated.lineages[hashCausal(oldest.Provenance)]; stillCached {
		t.Error("oldest lineage was not evicted after exceeding maxInternedLineages")
	}

	newest := fmt.Sprintf("delivery_%d", total-1)
	newestJob := fmt.Sprintf("job_%d", total-1)
	newestMsg := fmt.Sprintf("msg_%d", total-1)
	newestWatch := fmt.Sprintf("watch_cap_%d", total-1)
	newestGen := fmt.Sprintf("gen_cap_%d", total-1)
	recA := &JobRecord{
		Provenance: &provenance.Causal{
			WatchKeys:         []provenance.WatchKey{{WatchID: newestWatch, WatchGeneration: newestGen}},
			Chain:             []provenance.Entry{{Kind: "watch", WatchID: newestWatch, WatchGeneration: newestGen, DeliveryID: newest, SessionID: "sess_cap", JobID: newestJob}},
			FireKeys:          []provenance.FireKey{{WatchID: newestWatch, WatchGeneration: newestGen, DeliveryID: newest}},
			SessionMessageIDs: []string{newestMsg},
		},
	}
	recB := &JobRecord{Provenance: provenance.Clone(recA.Provenance)}
	repeated.share(recA)
	repeated.share(recB)
	if recA.Provenance != recB.Provenance {
		t.Error("newest active lineage failed to share pointer")
	}

	// A digest collision leaves the incoming lineage unshared without replacing
	// the cached pointer or allocating a bucket slice.
	collider := &JobRecord{
		Provenance: &provenance.Causal{
			WatchKeys: []provenance.WatchKey{{WatchID: "watch_collide", WatchGeneration: "gen_collide"}},
		},
	}
	collideSum := hashCausal(collider.Provenance)
	sentinel := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_sentinel", WatchGeneration: "gen_sentinel"}},
	}
	repeated.lineages[collideSum] = sentinel
	original := collider.Provenance
	repeated.share(collider)
	if collider.Provenance != original {
		t.Error("digest collision incorrectly replaced incoming lineage")
	}
	if repeated.lineages[collideSum] != sentinel {
		t.Error("digest collision overwrote existing cached lineage")
	}
}
