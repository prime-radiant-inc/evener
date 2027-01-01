package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

const (
	completedJobID = "job_02wMz5TxvEMoJEDTDGOTi1"
	timeoutJobID   = "job_02wMz5TxvEMoJEDTDGOTi2"
	absentJobID    = "job_02wMz5TxvEMoJEDTDGOTi9"
)

// jobsFixtureEvents records the two job shapes a diagnostician meets: a shell
// job that completed, a shell job the run timeout stopped with no output at all
// (the 2026-07-31 diagnosis shape) whose terminal notification never landed.
func jobsFixtureEvents() []jobstore.Event {
	exitOK, exitTimeout := 0, -1
	// The timeout job is appended FIRST although its id sorts after the completed
	// job's, so the expected order can only come from the log's append order — an
	// id sort would produce a different list.
	return []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: timeoutJobID, Type: jobstore.JobShell, Command: "npm run dev",
			Description: "dev server", OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},
		{Kind: jobstore.EventJobFinished, JobID: timeoutJobID, Status: jobstore.StatusStopped, Reason: "run_timeout",
			ExitCode: &exitTimeout, EndedAt: &jobEndedAt, OutputBytes: 0, TerminalGen: "tg2"},
		{Kind: jobstore.EventJobNotificationPending, JobID: timeoutJobID, TerminalGen: "tg2"},

		{Kind: jobstore.EventJobStarted, JobID: completedJobID, Type: jobstore.JobShell, Command: "make test",
			OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt,
			OutputPath: "/state/jobs/" + completedJobID + ".log"},
		{Kind: jobstore.EventJobFinished, JobID: completedJobID, Status: jobstore.StatusCompleted,
			ExitCode: &exitOK, EndedAt: &jobEndedAt, OutputBytes: 4096, TerminalGen: "tg1"},
	}
}

func jobsFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	writeJobsEvents(t, filepath.Join(bucket, "sessions", sid, "jobs.jsonl"), jobsFixtureEvents())
	return base, sid
}

func findJob(r JobReport, jobID string) *JobView {
	for i := range r.Jobs {
		if r.Jobs[i].JobID == jobID {
			return &r.Jobs[i]
		}
	}
	return nil
}

// The list answers "what jobs has this session run", in the durable append order
// the log defines — not a map order that shuffles between runs.
func TestJobs_ListsFoldedRecordsInAppendOrder(t *testing.T) {
	base, sid := jobsFixture(t)
	r, err := Jobs(t.Context(), base, sid, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if r.SessionID != sid {
		t.Errorf("SessionID = %q, want %q", r.SessionID, sid)
	}
	got := make([]string, 0, len(r.Jobs))
	for _, j := range r.Jobs {
		got = append(got, j.JobID)
	}
	want := []string{timeoutJobID, completedJobID}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("job order = %v, want %v", got, want)
	}
}

// "What state is job X in": the terminal facts the live /status endpoint was the
// only route to — status, reason, exit code, output bytes, and both timestamps.
func TestJobs_TerminalStateOfOneJob(t *testing.T) {
	base, sid := jobsFixture(t)
	r, err := Jobs(t.Context(), base, sid, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	j := findJob(r, timeoutJobID)
	if j == nil {
		t.Fatalf("%s missing from report", timeoutJobID)
	}
	if j.Status != "stopped" || j.Reason != "run_timeout" {
		t.Errorf("status/reason = %q/%q, want stopped/run_timeout", j.Status, j.Reason)
	}
	if j.ExitCode == nil || *j.ExitCode != -1 {
		t.Errorf("ExitCode = %v, want -1", j.ExitCode)
	}
	if j.OutputBytes != 0 {
		t.Errorf("OutputBytes = %d, want 0", j.OutputBytes)
	}
	if !j.StartedAt.Equal(jobStartedAt) {
		t.Errorf("StartedAt = %v, want %v", j.StartedAt, jobStartedAt)
	}
	if j.EndedAt == nil || !j.EndedAt.Equal(jobEndedAt) {
		t.Errorf("EndedAt = %v, want %v", j.EndedAt, jobEndedAt)
	}
	if j.Type != "shell" || j.Command != "npm run dev" {
		t.Errorf("type/command = %q/%q, want shell/npm run dev", j.Type, j.Command)
	}
	// The caller was never told this job died: the notification is still pending.
	if j.NotifyState != "pending" {
		t.Errorf("NotifyState = %q, want pending", j.NotifyState)
	}
}

func TestJobs_JobIDFilter(t *testing.T) {
	base, sid := jobsFixture(t)
	r, err := Jobs(t.Context(), base, sid, JobOpts{JobID: timeoutJobID})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Jobs) != 1 || r.Jobs[0].JobID != timeoutJobID {
		t.Fatalf("--job filter should yield only %s, got %d jobs", timeoutJobID, len(r.Jobs))
	}
	if r.Filtered != "job:"+timeoutJobID {
		t.Errorf("Filtered = %q, want job:%s", r.Filtered, timeoutJobID)
	}
}

func TestRenderJobs_MissingJobsFileShowsSessionIdentity(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	if err := os.Remove(filepath.Join(bucket, "sessions", sidA, "jobs.jsonl")); err != nil {
		t.Fatal(err)
	}

	r, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs on a session that never ran jobs: %v", err)
	}
	if len(r.Jobs) != 0 {
		t.Errorf("Jobs = %d, want 0", len(r.Jobs))
	}
	out := RenderJobs(r)
	if !strings.Contains(out, "no jobs recorded") {
		t.Errorf("render should say no jobs were recorded; got:\n%s", out)
	}
	if !strings.Contains(out, r.JobsPath) {
		t.Errorf("render should name the jobs path; got:\n%s", out)
	}
	if withoutPath := strings.ReplaceAll(out, r.JobsPath, ""); !strings.Contains(withoutPath, sidA) {
		t.Errorf("render should name the session independently of the jobs path; got:\n%s", out)
	}
	filtered, err := Jobs(t.Context(), base, sidA, JobOpts{JobID: absentJobID})
	if err != nil {
		t.Fatalf("Jobs with an unmatched job filter: %v", err)
	}
	if out == RenderJobs(filtered) {
		t.Errorf("a missing jobs file must not render like an unmatched job filter:\n%s", out)
	}
}

func TestJobs_EmptyJobsFileIsCleanAnswer(t *testing.T) {
	base := t.TempDir()
	writeSession(t, stateHomeBucket(base, hash1), sidA)

	r, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs on an empty jobs.jsonl: %v", err)
	}
	if len(r.Jobs) != 0 {
		t.Errorf("Jobs = %d, want 0", len(r.Jobs))
	}
}

// Malformed lines get exactly the treatment watches gives the same file: an
// unparsable trailing line is a tolerated in-flight append, an earlier one is
// reported corruption. One reader, one rule.
func TestJobs_MalformedLineHandlingMatchesWatches(t *testing.T) {
	valid := `{"kind":"job_started","seq":1,"job_id":"` + completedJobID + `","type":"shell","command":"make test"}`

	t.Run("trailing partial line tolerated", func(t *testing.T) {
		base := t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		writeSession(t, bucket, sidA)
		writeFile(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), valid+"\n{\"kind\":\"job_fin")

		r, err := Jobs(t.Context(), base, sidA, JobOpts{})
		_, watchErr := Watches(t.Context(), base, sidA, WatchOpts{})
		if (err == nil) != (watchErr == nil) {
			t.Fatalf("jobs err = %v but watches err = %v; the two readers must agree", err, watchErr)
		}
		if err != nil {
			t.Fatalf("trailing partial line should be tolerated: %v", err)
		}
		if len(r.Jobs) != 1 {
			t.Errorf("Jobs = %d, want the one complete record", len(r.Jobs))
		}
	})

	t.Run("earlier malformed line is corruption", func(t *testing.T) {
		base := t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		writeSession(t, bucket, sidA)
		writeFile(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), "{not json}\n"+valid+"\n")

		_, err := Jobs(t.Context(), base, sidA, JobOpts{})
		_, watchErr := Watches(t.Context(), base, sidA, WatchOpts{})
		if (err == nil) != (watchErr == nil) {
			t.Fatalf("jobs err = %v but watches err = %v; the two readers must agree", err, watchErr)
		}
		if err == nil {
			t.Fatal("a malformed non-trailing line should be reported, not silently dropped")
		}
	})
}

func TestJobs_RenderTellsTheTerminalStory(t *testing.T) {
	base, sid := jobsFixture(t)
	r, _ := Jobs(t.Context(), base, sid, JobOpts{})
	out := RenderJobs(r)

	for _, want := range []string{
		"job " + timeoutJobID + "  (stopped: run_timeout)",
		"exit=-1",
		"output_bytes=0",
		"started=2026-07-31T18:00:00Z",
		"ended=2026-07-31T18:02:00Z",
		"command=npm run dev",
		"notify=pending",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; got:\n%s", want, out)
		}
	}
}

func TestRenderJobs_EmptyReportReflectsJobFilter(t *testing.T) {
	t.Parallel()
	for filtered, want := range map[string]string{
		"":                   "no jobs recorded",
		"job:" + absentJobID: "job " + absentJobID + " not found in this session",
	} {
		if got := emptyJobsMessage(filtered); got != want {
			t.Errorf("emptyJobsMessage(%q) = %q, want %q", filtered, got, want)
		}
	}
	base, sid := jobsFixture(t)
	r, err := Jobs(t.Context(), base, sid, JobOpts{JobID: absentJobID})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Jobs) != 0 {
		t.Fatalf("Jobs = %d, want 0 for an unmatched job filter", len(r.Jobs))
	}
	if r.Filtered != "job:"+absentJobID {
		t.Errorf("Filtered = %q, want job:%s", r.Filtered, absentJobID)
	}
	out := RenderJobs(r)
	if strings.Contains(out, "no jobs recorded") {
		t.Errorf("an unmatched --job filter should not say 'no jobs recorded':\n%s", out)
	}
	if !strings.Contains(out, "job "+absentJobID+" not found in this session") {
		t.Errorf("expected the not-found message:\n%s", out)
	}
	header, _, _ := strings.Cut(out, "\n")
	if !strings.Contains(strings.ReplaceAll(header, r.JobsPath, ""), "session "+sid) {
		t.Errorf("filtered empty render should name the session in its header independently of the jobs path; got:\n%s", out)
	}
	unfiltered, err := Jobs(t.Context(), base, sid, JobOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if out == RenderJobs(unfiltered) {
		t.Errorf("an unmatched --job filter must not render like a session with no jobs:\n%s", out)
	}
}

const (
	legacyDelegateJobID = "job_legacydelegate_01"
	legacyWatchID       = "watch_legacy_01"
	delegateJobForWatch = "job_legacydelegate_02"
)

// richJobFixtureEvents produces a job carrying every optional field RenderJobs
// prints: task, description, owner/visible, parent job, output path, and
// exhaustion metadata.
func richJobFixtureEvents() []jobstore.Event {
	started := time.Date(2026, 7, 31, 18, 0, 0, 0, time.UTC)
	ended := time.Date(2026, 7, 31, 18, 2, 0, 0, time.UTC)
	exitOK := 0
	return []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_rich_01", Type: jobstore.JobShell,
			Command: "make all", Task: "build the thing", Description: "full build",
			OwnerSessionID: "owner_sentinel_session", VisibleToSession: "visible_sentinel_session", ParentJobID: "job_parent_01",
			StartedAt: &started, OutputPath: "/state/jobs/job_rich_01.log"},
		{Kind: jobstore.EventJobFinished, JobID: "job_rich_01", Status: jobstore.StatusCompleted,
			ExitCode: &exitOK, EndedAt: &ended, OutputBytes: 100, TerminalGen: "tg1",
			ExhaustionBudget: "max_turns", ExhaustionLimit: 500},
	}
}

// legacyDelegateJobEvents produces delegate-type job records and a watch on
// one of them, which the jobs report must surface as state failures.
func legacyDelegateJobEvents() []jobstore.Event {
	return []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: legacyDelegateJobID, Type: "delegate", OwnerSessionID: sidA},
		{Kind: jobstore.EventJobStarted, JobID: delegateJobForWatch, Type: "delegate", OwnerSessionID: sidA},
		{Kind: jobstore.EventWatchRegistered, WatchID: legacyWatchID,
			Watch: &jobstore.WatchEvent{Target: "job:" + delegateJobForWatch,
				OwnerSessionID: sidA, VisibleSessionID: sidA,
				Generation: "gen1", ConfigHash: "hash1"}},
	}
}

func jobsFixtureWithDelegate(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	// The job's owner and visibility name other sessions so the rendered
	// report carries them only through those fields.
	writeJobsEvents(t, filepath.Join(bucket, "sessions", sid, "jobs.jsonl"), append(richJobFixtureEvents(), legacyDelegateJobEvents()...))
	writeDelegateEvents(t, filepath.Join(bucket, "sessions", sid, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_jobs_01", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			OwnerSessionID: sid, VisibleSessionID: sid, ChildSessionID: "child_01",
			TranscriptRef: "proj:" + hash1 + ":child_01", Task: "do work", AgentType: "worker",
			ResolvedModel: "model-x", Resumable: true, ToolNameCeiling: []string{"communicate"},
		}}},
	})
	return base, sid
}

// RenderJobs prints every optional field a job or delegate carries.
func TestJobs_RenderAllFormattingBranches(t *testing.T) {
	base, sid := jobsFixtureWithDelegate(t)
	r, err := Jobs(t.Context(), base, sid, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	out := RenderJobs(r)
	for _, want := range []string{
		"build the thing",
		"full build",
		"owner_sentinel_session",
		"visible_sentinel_session",
		"job_parent_01",
		"/state/jobs/job_rich_01.log",
		"max_turns",
		"500",
		"dlg_jobs_01",
		"child_01",
		"model-x",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q; got:\n%s", want, out)
		}
	}
}

// A retired delegate-type job and a watch on one are reported as state
// failures naming them, and rendered with the report.
func TestJobs_LegacyDelegateFailures(t *testing.T) {
	base, sid := jobsFixtureWithDelegate(t)
	r, err := Jobs(t.Context(), base, sid, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Failures) != 2 || r.Failures[0].Code != "legacy_delegate_state" || r.Failures[1].Code != "legacy_delegate_watch_state" {
		t.Fatalf("failures = %+v, want the legacy job and watch failures", r.Failures)
	}
	out := RenderJobs(r)
	for _, want := range []string{legacyDelegateJobID, delegateJobForWatch, legacyWatchID} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered failures missing %q; got:\n%s", want, out)
		}
	}
}

// The bounded legacy-failure fold caps a single line at its own window, not
// just the whole file. jobstore consults MaxBytes only after a whole line is
// read, so a MaxBytes-only scan of a journal whose head line is huge pays that
// line's full cost — up to jobstore.DefaultMaxLineBytes, 128 MiB — before the
// window is ever consulted. A refused line contributes no events, so the fold
// reports no failures for a journal it could not read into, and never fails the
// session row that carries it: the failures are a summary of retired state, not
// an inventory that must be complete.
// Not parallel: overrides legacyFailureScanMaxBytes and the scan seam.
func TestJobLegacyFailuresBoundedCapsASingleLine(t *testing.T) {
	t.Run("requests a line cap within the byte window", func(t *testing.T) {
		origScan := scanLegacyFailuresJournal
		var got jobstore.ScanLimits
		scanLegacyFailuresJournal = func(ctx context.Context, path string, limits jobstore.ScanLimits) ([]jobstore.Event, error) {
			got = limits
			return nil, nil
		}
		t.Cleanup(func() { scanLegacyFailuresJournal = origScan })

		if _, err := legacyDelegateFailuresBounded(context.Background(), filepath.Join(t.TempDir(), "jobs.jsonl")); err != nil {
			t.Fatalf("legacyDelegateFailuresBounded: %v", err)
		}
		if got.MaxBytes != legacyFailureScanMaxBytes {
			t.Fatalf("MaxBytes = %d, want the head window %d", got.MaxBytes, legacyFailureScanMaxBytes)
		}
		if got.MaxLineBytes <= 0 || got.MaxLineBytes > got.MaxBytes {
			t.Fatalf("MaxLineBytes = %d with MaxBytes = %d; a line cap within the byte window is what stops one line buffering up to jobstore.DefaultMaxLineBytes", got.MaxLineBytes, got.MaxBytes)
		}
	})

	// The line cap's refusal is absorbed like the byte ceiling's, proved
	// through the sessions-row caller that carries the result: pairing the caps
	// moves a journal with an oversized in-window line from
	// ErrScanLimitExceeded (partial events, no error) to ErrLineTooLong (no
	// events, error), and that must cost the failures summary, not the row.
	// Not parallel: overrides legacyFailureScanMaxBytes.
	t.Run("an oversized journal line costs the summary, not the row", func(t *testing.T) {
		origMax := legacyFailureScanMaxBytes
		legacyFailureScanMaxBytes = 1 << 12
		t.Cleanup(func() { legacyFailureScanMaxBytes = origMax })

		base := t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		sid := newSessionsTestSID(t)
		writeSessionsFixtureSession(t, bucket, sid,
			transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
			[]schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}})},
			schema.SessionMeta{}, legacyFailureJournalEvents(sid, time.Unix(100, 0).UTC()), time.Unix(2, 0).UTC())

		// A line past the window, written raw because it is far larger than any
		// event the Store itself would append for this fixture.
		jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")
		appendRawLine(t, jobsPath, fmt.Sprintf(`{"kind":"job_started","seq":99,"job_id":"job_huge","type":"shell","command":"%s"}`+"\n", strings.Repeat("x", 4<<12)))

		res, err := ListSessions(context.Background(), base, SessionsOpts{})
		if err != nil {
			t.Fatalf("ListSessions: %v", err)
		}
		if len(res.Sessions) != 1 || len(res.Unreadable) != 0 {
			t.Fatalf("sessions = %d, unreadable = %+v; an oversized journal line must not cost the row", len(res.Sessions), res.Unreadable)
		}
	})
}

// When a session's meta names a job-tree root, its delegates come from the
// root session's journal.
func TestJobs_JobTreeRootSessionIDRedirect(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	rootSID := "root_session_01"
	childSID := sidA
	writeSession(t, bucket, rootSID)
	writeSession(t, bucket, childSID)
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: childSID, JobTreeRootSessionID: rootSID}); err != nil {
		t.Fatal(err)
	}
	writeJobsEvents(t, filepath.Join(bucket, "sessions", childSID, "jobs.jsonl"), nil)
	writeDelegateEvents(t, filepath.Join(bucket, "sessions", rootSID, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_redirect_01", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			OwnerSessionID: childSID, ChildSessionID: "child_redirect", TranscriptRef: "proj:" + hash1 + ":child_redirect",
			AgentType: "worker", Task: "redirect test", ToolNameCeiling: []string{"communicate"},
		}}},
	})

	r, err := Jobs(t.Context(), base, childSID, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Delegates) != 1 || r.Delegates[0].DelegateID != "dlg_redirect_01" {
		t.Errorf("expected 1 delegate via redirect, got %v", r.Delegates)
	}
}

// A delegates journal ending in a torn, unterminated batch still loads, and
// the report carries a diagnostic for the ignored tail.
// A jobs.jsonl ending in a torn, unterminated event still loads, and the report
// carries a diagnostic for the ignored tail — the job-journal counterpart of
// TestJobs_DelegateDiagnosticsTornTail below, which is what makes the two
// stores' integrity reports the same shape. The rows before the torn append are
// still shown: the read recovers them and only the tail is lost.
func TestJobs_JobJournalTornTailDiagnostic(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	writeJobsEvents(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: completedJobID, Type: jobstore.JobShell},
	})
	appendRawLine(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), `{"kind":"job_finished","seq":2,`)

	r, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Diagnostics) != 1 {
		t.Fatalf("diagnostics = %v, want exactly one torn-tail diagnostic", r.Diagnostics)
	}
	if len(r.Jobs) != 1 || r.Jobs[0].JobID != completedJobID {
		t.Fatalf("jobs = %+v, want the recovered %s row alongside the diagnostic", r.Jobs, completedJobID)
	}
}

// A jobs.jsonl whose only event is a finish folds to a record, but the report
// must say the lifecycle is incomplete rather than presenting the row as an
// ordinary job.
func TestJobs_JobJournalIncompleteLifecycleDiagnostic(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	writeJobsEvents(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), []jobstore.Event{
		{Kind: jobstore.EventJobFinished, JobID: "job_orphan", Status: jobstore.StatusCompleted, TerminalGen: "gen"},
	})

	r, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Diagnostics) != 1 {
		t.Fatalf("diagnostics = %v, want exactly one incomplete-lifecycle diagnostic", r.Diagnostics)
	}
	if len(r.Jobs) != 1 {
		t.Fatalf("jobs = %+v, want the best-effort row alongside the diagnostic", r.Jobs)
	}
}

// A journal whose only content is a torn append folds to zero rows, so the
// default text output said "no jobs recorded" — an ordinary empty history for a
// journal that is in fact damaged. The text report must name the diagnosis, in
// the no-rows case too.
func TestJobs_RenderReportsDiagnosticsWithNoRows(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	writeFile(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), `{"kind":"job_started","seq":1,"job_id":"job_torn`)

	r, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Jobs) != 0 {
		t.Fatalf("jobs = %+v, want none from a journal holding only a torn append", r.Jobs)
	}
	if len(r.Diagnostics) == 0 {
		t.Fatal("diagnostics is empty, want the torn-tail diagnostic")
	}
	out := RenderJobs(r)
	for _, diagnostic := range r.Diagnostics {
		if !strings.Contains(out, diagnostic) {
			t.Errorf("render missing diagnostic %q; got:\n%s", diagnostic, out)
		}
	}
}

func TestJobs_DelegateDiagnosticsTornTail(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	writeJobsEvents(t, filepath.Join(bucket, "sessions", sidA, "jobs.jsonl"), nil)
	delPath := filepath.Join(bucket, "sessions", sidA, "delegates.jsonl")
	writeDelegateEvents(t, delPath, []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_torn_01", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			OwnerSessionID: sidA, ChildSessionID: "child_torn", TranscriptRef: "proj:" + hash1 + ":child_torn",
			AgentType: "worker", Task: "torn tail test", ToolNameCeiling: []string{"communicate"},
		}}},
	})
	appendRawLine(t, delPath, `{"kind":"delegate_created","delegate_id":"dlg_torn`)

	r, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(r.Delegates) != 1 || len(r.Diagnostics) != 1 {
		t.Errorf("delegates = %v, diagnostics = %v; want the stored delegate and one torn-tail diagnostic", r.Delegates, r.Diagnostics)
	}
}

// In doctor.Jobs, delegate records must normalize transcript_ref to match the
// canonical proj:<bucket>:<id> scheme (or empty when unlocatable/missing),
// never leaking local:<id> recorded in delegates.jsonl (issue #6179).
func TestJobs_DelegateChildRefMatchesRootProjScheme(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	rootSID := sidA
	childSID := "02wMz5Txv2enqVTitaig6F"
	missingSID := "01MISSINGCHILDSESSIONXXXXXX"

	writeSession(t, bucket, rootSID)
	writeSession(t, bucket, childSID)
	writeJobsEvents(t, filepath.Join(bucket, "sessions", rootSID, "jobs.jsonl"), nil)

	writeDelegateEvents(t, filepath.Join(bucket, "sessions", rootSID, "delegates.jsonl"), []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: "dlg_1",
			Created: &delegatestore.DelegateCreated{
				Descriptor: delegatestore.Descriptor{
					OwnerSessionID:   rootSID,
					VisibleSessionID: rootSID,
					ChildSessionID:   childSID,
					TranscriptRef:    "local:" + childSID,
					AgentType:        "worker",
					Task:             "inspect child",
					Resumable:        true,
					ToolNameCeiling:  []string{"communicate"},
				},
			},
		},
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: "dlg_missing",
			Created: &delegatestore.DelegateCreated{
				Descriptor: delegatestore.Descriptor{
					OwnerSessionID:   rootSID,
					VisibleSessionID: rootSID,
					ChildSessionID:   missingSID,
					TranscriptRef:    "local:" + missingSID,
					AgentType:        "worker",
					Task:             "inspect missing child",
					Resumable:        true,
					ToolNameCeiling:  []string{"communicate"},
				},
			},
		},
	})

	report, err := Jobs(t.Context(), base, rootSID, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(report.Delegates) != 2 {
		t.Fatalf("expected 2 delegates, got %d", len(report.Delegates))
	}
	// Existing child must have canonical proj: ref
	wantChildRef := "proj:" + hash1 + ":" + childSID
	if got := report.Delegates[0].TranscriptRef; got != wantChildRef {
		t.Errorf("Delegates[0].TranscriptRef = %q, want %q", got, wantChildRef)
	}
	// Missing child must have empty ref, never local:
	if got := report.Delegates[1].TranscriptRef; got != "" {
		t.Errorf("Delegates[1].TranscriptRef = %q, want empty", got)
	}
}

// jobsDelegateFixture builds the delegate shape a jobs command meets on a
// real state root: a root session whose journal names children in its own
// bucket, children in a sibling project bucket, and children whose sessions
// are gone. The six rows are what made the command re-enumerate the bucket
// set once per child.
func jobsDelegateFixture(t *testing.T) (base, rootSID string) {
	t.Helper()
	base = t.TempDir()
	rootBucket := stateHomeBucket(base, hash1)
	otherBucket := stateHomeBucket(base, hash2)
	rootSID = sidA
	writeSession(t, rootBucket, rootSID)
	writeSession(t, rootBucket, sidB)
	writeSession(t, rootBucket, childSID)
	writeSession(t, otherBucket, grandchildSID)
	writeSession(t, otherBucket, obsSID)

	descriptors := []delegatestore.Descriptor{
		{ChildSessionID: sidB, TranscriptRef: "local:" + sidB},
		{ChildSessionID: childSID, TranscriptRef: "local:" + childSID},
		{ChildSessionID: grandchildSID, TranscriptRef: "proj:" + hash2 + ":" + grandchildSID},
		{ChildSessionID: obsSID, TranscriptRef: "local:" + obsSID},
		{ChildSessionID: "01MISSINGCHILDSESSIONXXXXXX", TranscriptRef: "local:01MISSINGCHILDSESSIONXXXXXX"},
		{ChildSessionID: "02MISSINGCHILDSESSIONYYYYYY", TranscriptRef: "proj:" + hash1 + ":02MISSINGCHILDSESSIONYYYYYY"},
	}
	events := make([]delegatestore.Event, 0, len(descriptors))
	for i := range descriptors {
		descriptors[i].OwnerSessionID = rootSID
		descriptors[i].VisibleSessionID = rootSID
		descriptors[i].Task = "inspect a child"
		descriptors[i].AgentType = "worker"
		descriptors[i].ToolNameCeiling = []string{"communicate"}
		events = append(events, delegatestore.Event{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: fmt.Sprintf("dlg_%d", i),
			Created:    &delegatestore.DelegateCreated{Descriptor: descriptors[i]},
		})
	}
	writeDelegateEvents(t, filepath.Join(rootBucket, "sessions", rootSID, "delegates.jsonl"), events)
	return base, rootSID
}

// One jobs command resolves the bucket set once, not once per delegate row.
func TestJobsEnumeratesBucketsOnce(t *testing.T) {
	base, rootSID := jobsDelegateFixture(t)

	originalGlob := globProjectBuckets
	globs := 0
	globProjectBuckets = func(pattern string) ([]string, error) {
		globs++
		return originalGlob(pattern)
	}
	t.Cleanup(func() { globProjectBuckets = originalGlob })

	report, err := Jobs(context.Background(), base, rootSID, JobOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Delegates) != 6 {
		t.Fatalf("delegates = %d, want 6: %+v", len(report.Delegates), report.Delegates)
	}
	if globs != 1 {
		t.Fatalf("project bucket enumerations = %d, want 1 for the whole jobs command", globs)
	}
}

// delegateRefsByPerCallLocate is the retired per-child resolution: Locate
// re-enumerates the bucket set for every delegate row. The report's
// TranscriptRef values must match exactly what that path produced.
func delegateRefsByPerCallLocate(t *testing.T, base string, report JobReport) map[string]string {
	t.Helper()
	paths, err := Locate(base, report.SessionID)
	if err != nil {
		t.Fatalf("Locate(%q): %v", report.SessionID, err)
	}
	_, state, _, err := stableDoctorDelegates(context.Background(), paths)
	if err != nil {
		t.Fatalf("stableDoctorDelegates: %v", err)
	}
	want := map[string]string{}
	for id, aggregate := range state {
		if aggregate == nil || aggregate.Descriptor.OwnerSessionID != report.SessionID {
			continue
		}
		sel := strings.TrimSpace(aggregate.Descriptor.TranscriptRef)
		if sel == "" {
			sel = aggregate.Descriptor.ChildSessionID
		}
		ref := ""
		if sel != "" {
			if childPaths, err := Locate(base, sel); err == nil {
				ref = childPaths.TranscriptRef
			}
		}
		want[id] = ref
	}
	return want
}

// Jobs' delegate refs are byte-identical to the per-call Locate path across
// the layouts the resolver accepts: a state home with cross-bucket children,
// an override/scratch root, and a session whose delegates come from its
// job-tree root.
func TestJobs_DelegateRefsMatchPerCallLocateOracle(t *testing.T) {
	tests := []struct {
		name    string
		fixture func(t *testing.T) (base, sid string)
	}{
		{
			name:    "state home with cross-bucket children",
			fixture: jobsDelegateFixture,
		},
		{
			name: "override scratch root",
			fixture: func(t *testing.T) (string, string) {
				base := t.TempDir()
				rootSID := sidA
				writeSession(t, base, rootSID)
				writeSession(t, base, sidB)
				writeDelegateEvents(t, filepath.Join(base, "sessions", rootSID, "delegates.jsonl"), []delegatestore.Event{
					{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_scratch", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
						OwnerSessionID: rootSID, VisibleSessionID: rootSID, ChildSessionID: sidB,
						TranscriptRef: "local:" + sidB,
						Task:          "inspect a child", AgentType: "worker", ToolNameCeiling: []string{"communicate"},
					}}},
				})
				return base, rootSID
			},
		},
		{
			name: "delegates from the job-tree root",
			fixture: func(t *testing.T) (string, string) {
				base := t.TempDir()
				bucket := stateHomeBucket(base, hash1)
				rootSID, delegatedSID := sidA, sidB
				writeSession(t, bucket, rootSID)
				writeSession(t, bucket, delegatedSID)
				writeSession(t, bucket, obsSID)
				if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: delegatedSID, JobTreeRootSessionID: rootSID}); err != nil {
					t.Fatal(err)
				}
				writeDelegateEvents(t, filepath.Join(bucket, "sessions", rootSID, "delegates.jsonl"), []delegatestore.Event{
					{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_redirect", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
						OwnerSessionID: delegatedSID, VisibleSessionID: delegatedSID, ChildSessionID: obsSID,
						TranscriptRef: "proj:" + hash1 + ":" + obsSID,
						Task:          "inspect a child", AgentType: "worker", ToolNameCeiling: []string{"communicate"},
					}}},
				})
				return base, delegatedSID
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base, sid := tc.fixture(t)
			report, err := Jobs(context.Background(), base, sid, JobOpts{})
			if err != nil {
				t.Fatal(err)
			}
			want := delegateRefsByPerCallLocate(t, base, report)
			if len(want) != len(report.Delegates) {
				t.Fatalf("delegates = %d, per-call oracle rows = %d", len(report.Delegates), len(want))
			}
			for _, row := range report.Delegates {
				if row.TranscriptRef != want[row.DelegateID] {
					t.Errorf("delegate %s TranscriptRef = %q, per-call Locate oracle = %q", row.DelegateID, row.TranscriptRef, want[row.DelegateID])
				}
			}
		})
	}
}

const childSID = "02wMz5Txv2enqVTitaig6F"
const obsSID = "02wMz5Txv47YP64RR3B9YJ"
const grandchildSID = "02wMz5Txv1C3Hut0M8GCeB"

// treeFixture builds: root (hash1) --delegate--> child (hash2, cross-bucket),
// with root observed by an observer session (hash1). Each descriptorMutate
// hook, when given, adjusts the delegate's created descriptor before it is
// journaled (the name-label test uses one to give the delegate a Name).
func treeFixture(t *testing.T, descriptorMutate ...func(*delegatestore.Descriptor)) (base, rootSID string) {
	t.Helper()
	base = t.TempDir()
	rootBucket := stateHomeBucket(base, hash1)
	childBucket := stateHomeBucket(base, hash2)
	rootSID = sidA

	writeSession(t, rootBucket, rootSID)
	writeSession(t, childBucket, childSID) // child lives in a DIFFERENT bucket
	writeSession(t, rootBucket, obsSID)    // observer session

	// Root's stable delegate journal contains a running delegate to the child.
	rootDelegates := filepath.Join(rootBucket, "sessions", rootSID, "delegates.jsonl")
	descriptor := delegatestore.Descriptor{
		ChildSessionID: childSID, TranscriptRef: "proj:" + hash2 + ":" + childSID,
		OwnerSessionID: rootSID, VisibleSessionID: rootSID, Task: "inspect child",
		AgentType: "explorer", ToolNameCeiling: []string{"communicate"}, Resumable: true,
	}
	for _, mutate := range descriptorMutate {
		mutate(&descriptor)
	}
	writeDelegateEvents(t, rootDelegates, []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "del1", Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		{Kind: delegatestore.EventDelegateRunStarted, DelegateID: "del1", RunStarted: &delegatestore.RunStarted{
			Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: time.Unix(1, 0).UTC(),
		}},
	})

	// Stamp the root's meta with the observer link.
	meta := schema.SessionMeta{ID: rootSID, ObservedBy: []string{obsSID}}
	if err := schema.SaveSessionMeta(rootBucket, meta); err != nil {
		t.Fatal(err)
	}
	return base, rootSID
}

func TestTree_DelegateEdgeCrossBucket(t *testing.T) {
	base, rootSID := treeFixture(t)
	root, err := Tree(t.Context(), base, rootSID, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if root.SessionID != rootSID {
		t.Fatalf("root SID = %q, want %q", root.SessionID, rootSID)
	}
	if len(root.Children) != 1 {
		t.Fatalf("root should have 1 delegate child, got %d", len(root.Children))
	}
	c := root.Children[0]
	if c.SessionID != childSID || c.Edge != "delegate" {
		t.Errorf("child = %+v, want delegate edge to %s", c, childSID)
	}
	if c.AgentType != "explorer" {
		t.Errorf("child AgentType = %q, want explorer", c.AgentType)
	}
	if c.TranscriptRef != "proj:"+hash2+":"+childSID {
		t.Errorf("child ref = %q, want cross-bucket proj ref", c.TranscriptRef)
	}
	if c.Status != "running" {
		t.Errorf("child status = %q, want %q", c.Status, "running")
	}
}

func TestTreeEnumeratesBucketsOnce(t *testing.T) {
	base, rootSID := treeFixture(t)

	originalGlob := globProjectBuckets
	globs := 0
	globProjectBuckets = func(pattern string) ([]string, error) {
		globs++
		return originalGlob(pattern)
	}
	t.Cleanup(func() { globProjectBuckets = originalGlob })

	if _, err := Tree(t.Context(), base, rootSID, TreeOpts{Observers: true}); err != nil {
		t.Fatal(err)
	}
	if globs != 1 {
		t.Fatalf("project bucket enumerations = %d, want 1 for the whole tree", globs)
	}
}

// In doctor.Tree, a delegate child in the same project bucket must emit the
// canonical proj:<bucket>:<id> ref matching the root node's ref, even when
// delegates.jsonl recorded a local:<id> descriptor (issue #6179).
func TestTree_SameBucketChildRefMatchesRootProjScheme(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	rootSID := sidA
	childSID := "02wMz5Txv2enqVTitaig6F"

	writeSession(t, bucket, rootSID)
	writeSession(t, bucket, childSID) // child lives in the SAME bucket as root

	rootDelegates := filepath.Join(bucket, "sessions", rootSID, "delegates.jsonl")
	writeDelegateEvents(t, rootDelegates, []delegatestore.Event{
		{
			Kind:       delegatestore.EventDelegateCreated,
			DelegateID: "del1",
			Created: &delegatestore.DelegateCreated{
				Descriptor: delegatestore.Descriptor{
					ChildSessionID:   childSID,
					TranscriptRef:    "local:" + childSID,
					OwnerSessionID:   rootSID,
					VisibleSessionID: rootSID,
					Task:             "inspect child",
					AgentType:        "explorer",
					ToolNameCeiling:  []string{"communicate"},
					Resumable:        true,
				},
			},
		},
		{
			Kind:       delegatestore.EventDelegateRunStarted,
			DelegateID: "del1",
			RunStarted: &delegatestore.RunStarted{
				Generation: 1,
				Trigger:    delegatestore.TriggerInitial,
				StartedAt:  time.Unix(1, 0).UTC(),
			},
		},
	})

	root, err := Tree(t.Context(), base, rootSID, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	wantRootRef := "proj:" + hash1 + ":" + rootSID
	if root.TranscriptRef != wantRootRef {
		t.Fatalf("root.TranscriptRef = %q, want %q", root.TranscriptRef, wantRootRef)
	}
	if len(root.Children) != 1 {
		t.Fatalf("root should have 1 child, got %d", len(root.Children))
	}
	child := root.Children[0]
	wantChildRef := "proj:" + hash1 + ":" + childSID
	if child.TranscriptRef != wantChildRef {
		t.Errorf("child.TranscriptRef = %q, want canonical %q", child.TranscriptRef, wantChildRef)
	}
}

func TestTree_ObserversOptIn(t *testing.T) {
	base, rootSID := treeFixture(t)

	without, _ := Tree(t.Context(), base, rootSID, TreeOpts{Observers: false})
	for _, c := range without.Children {
		if c.Edge == "observer" {
			t.Error("observer edge should not appear without Observers opt-in")
		}
	}

	with, _ := Tree(t.Context(), base, rootSID, TreeOpts{Observers: true})
	var sawObserver bool
	for _, c := range with.Children {
		if c.Edge == "observer" && c.SessionID == obsSID {
			sawObserver = true
		}
	}
	if !sawObserver {
		t.Errorf("observer edge to %s missing with Observers opt-in: %+v", obsSID, with.Children)
	}
}

func TestTree_DepthLimit(t *testing.T) {
	base, rootSID := treeFixture(t)

	// Give childSID a delegate child of its own so depthLimitNote has a real
	// grandchild to report and the depth-1 suppression is observable in the note.
	childBucket := stateHomeBucket(base, hash2)
	childDelegates := filepath.Join(childBucket, "sessions", childSID, "delegates.jsonl")
	writeSession(t, childBucket, grandchildSID)
	writeDelegateEvents(t, childDelegates, []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "del2", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID: grandchildSID, TranscriptRef: "proj:" + hash2 + ":" + grandchildSID,
			OwnerSessionID: childSID, VisibleSessionID: childSID, Task: "inspect grandchild",
			AgentType: "leaf", ToolNameCeiling: []string{"communicate"}, Resumable: true,
		}}},
	})

	root, _ := Tree(t.Context(), base, rootSID, TreeOpts{Depth: 1})
	if len(root.Children) != 1 {
		t.Fatalf("depth 1 should still list immediate children, got %d", len(root.Children))
	}
	child := root.Children[0]
	if len(child.Children) != 0 {
		t.Errorf("depth 1 should not expand grandchildren, got %d", len(child.Children))
	}
	if !strings.Contains(child.Note, "depth limit") {
		t.Errorf("depth-limit note should indicate suppression, got %q", child.Note)
	}
}

// TestTree_DisposedDelegate covers delegate-lane disposal spec §P1 doctor
// visibility: a delegate whose lane was disposed renders with the "disposed"
// note so it reads as non-resumable in the tree.
func TestTree_DisposedDelegate(t *testing.T) {
	base, rootSID := treeFixture(t)

	// Append a mid-life resumability closure for the fixture's delegate.
	rootBucket := stateHomeBucket(base, hash1)
	rootDelegates := filepath.Join(rootBucket, "sessions", rootSID, "delegates.jsonl")
	writeDelegateEvents(t, rootDelegates, []delegatestore.Event{
		{Kind: delegatestore.EventDelegateResumabilityClosed, DelegateID: "del1", ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "disposed"}},
	})

	root, err := Tree(t.Context(), base, rootSID, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Children) != 1 {
		t.Fatalf("root should have 1 delegate child, got %d", len(root.Children))
	}
	child := root.Children[0]
	if !strings.Contains(child.Note, "disposed") {
		t.Errorf("disposed delegate child note = %q, want it to mention disposed", child.Note)
	}
	if !strings.Contains(RenderTree(root), "disposed") {
		t.Errorf("render should surface disposed marker:\n%s", RenderTree(root))
	}
}

func TestTree_Render(t *testing.T) {
	base, rootSID := treeFixture(t)
	root, _ := Tree(t.Context(), base, rootSID, TreeOpts{Observers: true})
	out := RenderTree(root)
	if !strings.Contains(out, childSID) || !strings.Contains(out, "explorer") {
		t.Errorf("render missing delegate child:\n%s", out)
	}
	if !strings.Contains(out, "observer "+obsSID) {
		t.Errorf("render missing observer edge:\n%s", out)
	}
	if !strings.Contains(out, "proj:"+hash2) {
		t.Errorf("render missing cross-bucket ref:\n%s", out)
	}
}

// A named delegate's tree node carries the label (display-only; the node stays
// addressed by session id), and an unnamed delegate's node has no label slot.
func TestTree_DelegateNameLabel(t *testing.T) {
	base, rootSID := treeFixture(t, func(d *delegatestore.Descriptor) { d.Name = "tree-label" })
	root, err := Tree(t.Context(), base, rootSID, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Children) != 1 {
		t.Fatalf("root should have 1 delegate child, got %d", len(root.Children))
	}
	if root.Children[0].Name != "tree-label" {
		t.Errorf("named child Name = %q, want tree-label", root.Children[0].Name)
	}
	if rendered := RenderTree(root); !strings.Contains(rendered, "tree-label") {
		t.Errorf("render missing the delegate label:\n%s", rendered)
	}

	// The unmutated fixture's delegate has no name: its node projects the
	// zero label, which renders as absent.
	fixtureBase, fixtureRoot := treeFixture(t)
	fixtureRootTree, _ := Tree(t.Context(), fixtureBase, fixtureRoot, TreeOpts{})
	if len(fixtureRootTree.Children) != 1 || fixtureRootTree.Children[0].Name != "" {
		t.Errorf("unnamed child = %#v, want an empty label", fixtureRootTree.Children)
	}
}

// TestWithDelegateReason covers all branches of withDelegateReason.
func TestWithDelegateReason(t *testing.T) {
	if got := withDelegateReason("", ""); got != "" {
		t.Errorf("withDelegateReason(empty, empty) = %q, want empty", got)
	}
	if got := withDelegateReason("note", ""); got != "note" {
		t.Errorf("withDelegateReason(note, empty) = %q, want note", got)
	}
	if got := withDelegateReason("", "disposed"); got != "disposed" {
		t.Errorf("withDelegateReason(empty, disposed) = %q, want disposed", got)
	}
	if got := withDelegateReason("note", "disposed"); got != "disposed; note" {
		t.Errorf("withDelegateReason(note, disposed) = %q, want 'disposed; note'", got)
	}
}

// A node whose jobs log cannot be read carries a note saying so instead of
// failing the tree.
func TestTree_JobsUnreadable(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	if err := writeDirAt(filepath.Join(bucket, "sessions", sidA, "jobs.jsonl")); err != nil {
		t.Fatal(err)
	}
	root, err := Tree(t.Context(), base, sidA, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if root.Note == "" || len(root.Children) != 0 {
		t.Errorf("root = %+v, want a note and no children", root)
	}
}

// The node's failures fold reads the journal bounded, like the sessions row
// since #6324: the corrupt line beyond the head window must not fail the node,
// and the legacy delegate activation inside the window must still surface.
// Not parallel: overrides legacyFailureScanMaxBytes.
func TestTree_BoundedJobsScan(t *testing.T) {
	origMax := legacyFailureScanMaxBytes
	legacyFailureScanMaxBytes = 512
	t.Cleanup(func() { legacyFailureScanMaxBytes = origMax })

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)

	startedAt := time.Unix(100, 0).UTC()
	jobsPath := filepath.Join(bucket, "sessions", sidA, "jobs.jsonl")
	writeJobsEvents(t, jobsPath, legacyFailureJournalEvents(sidA, startedAt))

	// The corrupt line is the one byte sequence the Store cannot write, so it
	// lands raw after the Store-shaped fixture lines, beyond the head window:
	// a full scan fails the node on it, the bounded scan never reaches it.
	appendRawLine(t, jobsPath, "{not json}\n")

	root, err := Tree(t.Context(), base, sidA, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if root.Note != "" {
		t.Fatalf("root.Note = %q, want empty; the corrupt line beyond the window must not fail the node", root.Note)
	}
	if !hasFailureCode(root.Failures, "legacy_delegate_state") {
		t.Fatalf("Failures = %+v, want the head-window legacy delegate activation reported", root.Failures)
	}
}

// A delegate whose child transcript is missing is listed with a note rather
// than being dropped.
func TestTree_DelegateChildTranscriptMissing(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	missing := "01MISSINGCHILDSESSIONXXXXXX"
	writeDelegateEvents(t, filepath.Join(bucket, "sessions", sidA, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "d1", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID: missing, TranscriptRef: "local:" + missing,
			OwnerSessionID: sidA, VisibleSessionID: sidA, Task: "inspect missing child",
			AgentType: "ghost", ToolNameCeiling: []string{"communicate"}, Resumable: true,
		}}},
	})
	root, err := Tree(t.Context(), base, sidA, TreeOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Children) != 1 || root.Children[0].SessionID != missing || root.Children[0].Note == "" {
		t.Errorf("children = %+v, want the missing child listed with a note", root.Children)
	}
	if root.Children[0].TranscriptRef != "" {
		t.Errorf("missing child TranscriptRef = %q, want empty", root.Children[0].TranscriptRef)
	}
}

// writeDirAt removes any file at path and creates a directory there, so a
// subsequent read of that path fails.
func writeDirAt(path string) error {
	_ = os.Remove(path)
	return os.MkdirAll(path, 0o755)
}

func TestDoctorDelegateReportsLegacyStateAndWatchFailures(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSession(t, bucket, sidA)
	jobsPath := filepath.Join(bucket, "sessions", sidA, "jobs.jsonl")
	startedAt := time.Unix(100, 0).UTC()
	legacyID := "job_legacy_delegate"
	writeJobsEvents(t, jobsPath, []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: legacyID, Type: jobstore.JobType("delegate"), OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &startedAt},
		{Kind: jobstore.EventWatchRegistered, WatchID: "watch_legacy_delegate", Watch: &jobstore.WatchEvent{
			Generation: "wg_legacy", OwnerSessionID: sidA, VisibleSessionID: sidA,
			Target: legacyID, ConfigHash: "legacy-config",
		}},
	})

	jobs, err := Jobs(t.Context(), base, sidA, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	watches, err := Watches(t.Context(), base, sidA, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	wire, err := json.Marshal(struct {
		Jobs    JobReport
		Watches WatchReport
	}{jobs, watches})
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"legacy_delegate_state", "legacy_delegate_watch_state"} {
		if !bytes.Contains(wire, []byte(code)) {
			t.Errorf("doctor omitted fail-closed diagnostic %q: %s", code, wire)
		}
	}
	if bytes.Contains(wire, []byte("migrated")) {
		t.Fatalf("doctor claimed legacy migration: %s", wire)
	}
}

func TestDoctorDelegatePreservesShellAndWatchDiagnostics(t *testing.T) {
	base, sid, _, _ := stableDoctorFixture(t)
	jobs, err := Jobs(t.Context(), base, sid, JobOpts{})
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	watches, err := Watches(t.Context(), base, sid, WatchOpts{})
	if err != nil {
		t.Fatalf("Watches: %v", err)
	}
	wire, err := json.Marshal(struct {
		Jobs    JobReport
		Watches WatchReport
	}{jobs, watches})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"job_doctor_shell", "dlg_doctor_stable", "watch_doctor", "output_match:ready"} {
		if !strings.Contains(string(wire), want) {
			t.Errorf("doctor projection dropped %q: %s", want, wire)
		}
	}
}

func stableDoctorFixture(t *testing.T) (base, sid, jobsPath, delegatesPath string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	writeSession(t, bucket, sidB)
	jobsPath = filepath.Join(bucket, "sessions", sid, "jobs.jsonl")
	startedAt := time.Unix(100, 0).UTC()
	writeJobsEvents(t, jobsPath, []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_doctor_shell", Type: jobstore.JobShell, Command: "make verify", OwnerSessionID: sid, VisibleToSession: sid, StartedAt: &startedAt},
		{Kind: jobstore.EventWatchRegistered, WatchID: "watch_doctor", Watch: &jobstore.WatchEvent{
			Generation: "wg_doctor", OwnerSessionID: sid, VisibleSessionID: sid,
			Target: "job_doctor_shell", Condition: "output_match:ready", ConfigHash: "doctor-config",
		}},
	})
	delegatesPath = filepath.Join(bucket, "sessions", sid, "delegates.jsonl")
	store, err := delegatestore.Open(delegatesPath)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := delegatestore.Descriptor{
		ChildSessionID: sidB, TranscriptRef: "proj:" + hash1 + ":" + sidB,
		OwnerSessionID: sid, VisibleSessionID: sid, Task: "inspect doctor state",
		Description: "stable forensic row", AgentType: "explorer",
		ResolvedModel: "gpt-5.2", ToolNameCeiling: []string{"communicate"}, Resumable: true,
	}
	_, _, err = store.AppendBatch(make(delegatestore.State), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "dlg_doctor_stable", Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
		{Kind: delegatestore.EventDelegateRunStarted, DelegateID: "dlg_doctor_stable", RunStarted: &delegatestore.RunStarted{
			Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: startedAt,
		}},
	})
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{jobsPath, delegatesPath} {
		if err := os.Chmod(path, 0o400); err != nil {
			t.Fatal(err)
		}
		fixed := time.Unix(1234, 0).UTC()
		if err := os.Chtimes(path, fixed, fixed); err != nil {
			t.Fatal(err)
		}
	}
	return base, sid, jobsPath, delegatesPath
}
