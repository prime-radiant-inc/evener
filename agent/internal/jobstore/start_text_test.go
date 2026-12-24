package jobstore

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func startTextEvents() []Event {
	at := time.Unix(100, 0).UTC()
	var events []Event
	for _, id := range []string{"job_a", "job_b", "job_c"} {
		events = append(events, Event{
			Kind: EventJobStarted, TS: at, JobID: id, Type: JobShell, StartedAt: &at, OwnerSessionID: "owner",
			Command: "run " + id, Description: "describe " + id, Intent: "intend " + id, Task: "task " + id, OutputPath: "/out/" + id,
		})
	}
	for _, id := range []string{"job_a", "job_b"} {
		events = append(events, Event{Kind: EventJobFinished, TS: at, JobID: id, Status: StatusCompleted, EndedAt: &at, TerminalGen: "gen_" + id})
	}
	return events
}

// The store leaves a finished job's text in the journal, and no snapshot shows it.
func TestFinishedJobsLeaveTheirStartTextInTheJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var written []Event
	appendEvent := func(e Event) {
		t.Helper()
		if err := store.Append(e); err != nil {
			t.Fatal(err)
		}
		e.Seq = int64(len(written) + 1)
		written = append(written, e)
	}
	for _, e := range startTextEvents() {
		appendEvent(e)
	}
	check := func(when string) {
		t.Helper()
		want := Fold(written)
		all, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(all, want) {
			t.Errorf("%s: Load = %+v, want %+v", when, all, want)
		}
		one, err := store.LoadJob("job_a")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(one, want["job_a"]) {
			t.Errorf("%s: LoadJob = %+v, want %+v", when, one, want["job_a"])
		}
		chosen, err := store.SelectJobs(func(jobs map[string]*JobRecord) []*JobRecord {
			for _, id := range []string{"job_a", "job_b"} {
				if jobs[id].Command != "" || jobs[id].OutputPath != "" {
					t.Errorf("%s: the store retains the text of finished %s", when, id)
				}
			}
			if jobs["job_c"].Command == "" {
				t.Errorf("%s: a running job lost its text", when)
			}
			return []*JobRecord{jobs["job_c"], jobs["job_b"]}
		})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(chosen, []*JobRecord{want["job_c"], want["job_b"]}) {
			t.Errorf("%s: SelectJobs = %+v", when, chosen)
		}
	}
	check("as appended")
	// A second start replaces the text of the first, finished or not.
	restarted := startTextEvents()[0]
	restarted.Command = "run it again"
	appendEvent(restarted)
	check("after a second start")

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = Open(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	check("reopened")
}

// Text the journal can no longer give back is an error, never an empty command.
func TestFinishedJobWhoseStartWasRewrittenFailsToLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.AppendBatch(startTextEvents()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The same length and time, so nothing tells the store its folds are stale.
	if err := os.WriteFile(path, make([]byte, info.Size()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if record, err := store.LoadJob("job_a"); err == nil {
		t.Errorf("LoadJob = %+v, want an error", record)
	}
	if record, err := store.LoadJob("job_c"); err != nil || record == nil {
		t.Errorf("a running job = %+v, %v; want its record", record, err)
	}
}
