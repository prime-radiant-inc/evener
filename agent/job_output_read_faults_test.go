package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
)

// journalFinishedJob records a finished shell job whose output lives at path
// and which the record says holds recordedBytes bytes of it.
func journalFinishedJob(t *testing.T, jm *jobManager, jobID, path string, recordedBytes int64) {
	t.Helper()
	started := agenttest.ClockStart()
	if err := jm.appendJobEvents([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started, OutputPath: path},
		{Kind: jobstore.EventJobFinished, TS: started, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &started, OutputBytes: recordedBytes, TerminalGen: "tg-" + jobID},
	}); err != nil {
		t.Fatal(err)
	}
}

// Every way of reading a job's output refuses to serve output the job record
// does not vouch for, and says plainly when the job or the store is gone.
func TestReadJobOutputRefusesUnreadableOrUnvouchedOutput(t *testing.T) {
	t.Parallel()
	const written = "abc"
	readers := map[string]func(*jobManager, string) (string, error){
		"tail": func(jm *jobManager, id string) (string, error) {
			content, _, _, err := jm.readOutput(id, 10)
			return content, err
		},
		"head": func(jm *jobManager, id string) (string, error) {
			content, _, _, err := jm.readOutputFromHead(id, 10)
			return content, err
		},
		"head_and_tail": func(jm *jobManager, id string) (string, error) {
			parts, err := jm.readOutputHeadTail(id, 10, 5, 5)
			return parts.Head, err
		},
	}
	for name, read := range readers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			vouched := filepath.Join(t.TempDir(), "vouched.log")
			unvouched := filepath.Join(t.TempDir(), "unvouched.log")
			for _, path := range []string{vouched, unvouched} {
				if err := os.WriteFile(path, []byte(written), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			journalFinishedJob(t, jm, "vouched", vouched, int64(len(written)))
			journalFinishedJob(t, jm, "unvouched", unvouched, 99)

			if got, err := read(jm, "vouched"); err != nil || got != written {
				t.Fatalf("read of a vouched job = (%q, %v), want (%q, nil)", got, err, written)
			}
			if got, err := read(jm, "unvouched"); err == nil || errors.Is(err, jobview.ErrNotFound) || got != "" {
				t.Fatalf("read of output the record does not vouch for = (%q, %v), want an error and no content", got, err)
			}
			if _, err := read(jm, "missing"); !errors.Is(err, jobview.ErrNotFound) {
				t.Fatalf("read of an unknown job = %v, want job not found", err)
			}
			if err := jm.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if _, err := read(jm, "vouched"); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("read after the store closed = %v, want ErrStoreClosed", err)
			}
		})
	}
}

// Listing applies the offset and then the limit to the newest-first order, with
// jobs that started together in id order, and still reports how many matched.
func TestJobListAppliesOffsetAndLimitNewestFirst(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for _, job := range []struct {
		id     string
		offset time.Duration
	}{
		{"job_tied_b", 0}, {"job_tied_a", 0}, {"job_middle", time.Second}, {"job_newest", 2 * time.Second},
	} {
		id, started := job.id, agenttest.ClockStart().Add(job.offset)
		if err := jm.appendJobEvents([]jobstore.Event{
			{Kind: jobstore.EventJobStarted, TS: started, JobID: id, Type: jobstore.JobShell, OwnerSessionID: jm.sessionID, VisibleToSession: jm.sessionID, StartedAt: &started},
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
			jobs, total, err := jm.listWithError(tc.filter)
			if err != nil || total != 4 {
				t.Fatalf("listWithError = (%d jobs of %d, %v), want a total of 4", len(jobs), total, err)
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
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := jm.listWithError(jobview.Filter{}); !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("listWithError on a closed store = %v, want ErrStoreClosed", err)
	}
}
