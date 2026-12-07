package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/identifier"
)

// TestJobOutputPageLiveCarriesJobMetadata pins the wire contract Task 2-6
// consume: the live owner's output page response carries the job's
// owner-authoritative projection, so a reader of the tail also holds the
// status/settlement facts in one call. The live record's own facts are the
// projection's source (a forwarded copy's launch facts would belong to
// another job's launch).
func TestJobOutputPageLiveCarriesJobMetadata(t *testing.T) {
	t.Parallel()
	jm, executor := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	result := runShell(context.Background(), jm, executor, shellArgs{Command: "printf hello; sleep 5", Background: true})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background start = %+v", result)
	}
	session := &Session{}
	session.jobManager = jm
	page, found, err := session.JobOutputPage(result.JobID, nil, 64)
	if err != nil || !found {
		t.Fatalf("page: found=%v, error %v", found, err)
	}
	if page.Job == nil {
		t.Fatal("page.Job = nil, want the live owner's projection on the output page")
	}
	if page.Job.Status != string(jobstore.StatusRunning) {
		t.Fatalf("page.Job.Status = %q, want %q: the live owner's running record is the projection's source", page.Job.Status, jobstore.StatusRunning)
	}
	if page.Job.StartedAt == "" {
		t.Fatal("page.Job.StartedAt is empty, want the launch's start time: a run fact is never withheld")
	}
	// A running job's record carries no terminal count yet (the manager sets
	// OutputBytes at settlement), but the page this rider rides just measured
	// the live log: the projection states that count, not zero, so the card
	// that shows "N bytes" beside an empty tail agrees with its own page. The
	// held-open command keeps the job running while the read lands.
	deadline := time.Now().Add(4 * time.Second)
	var pageWithBytes JobOutputPage
	for pageWithBytes.TotalBytes == 0 {
		pageWithBytes, _, err = session.JobOutputPage(result.JobID, nil, 64)
		if err != nil {
			t.Fatalf("page read: %v", err)
		}
		if pageWithBytes.Job != nil && pageWithBytes.Job.Terminal {
			t.Fatal("the held-open job settled before its output was read")
		}
		if time.Now().After(deadline) {
			t.Fatal("the live job wrote no output before the deadline")
		}
	}
	if pageWithBytes.Job == nil {
		t.Fatal("page.Job = nil on a page with bytes")
	}
	if pageWithBytes.Job.OutputBytes != pageWithBytes.TotalBytes {
		t.Fatalf("page.Job.OutputBytes = %d, want %d: the live projection states the page's own byte count", pageWithBytes.Job.OutputBytes, pageWithBytes.TotalBytes)
	}
	waitForShellDone(t, jm, result.JobID)
}

// TestJobOutputPageRetainedCarriesJobMetadata pins the same contract on the
// retained path: the owner-authoritative record the output read resolves
// supplies the projection, so the response carries the launch facts the
// owner's start declared and the finish's terminal facts.
func TestJobOutputPageRetainedCarriesJobMetadata(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	ended := started.Add(90 * time.Second)
	exit := 3

	// The ancestor's forwarded copy carries the launch metadata; the owner's
	// journal holds the terminal facts only the forwarded copy never got.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		Command: "printf hello", Description: "say hello", StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ownerLogPath := filepath.Join(ownerLogDir, jobID+".log")
	ownerOutput, err := jobstore.CreateOutputNoSync(ownerLogPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerOutput.Append([]byte("owner bytes")); err != nil {
		_ = ownerOutput.Close()
		t.Fatal(err)
	}
	if err := ownerOutput.Close(); err != nil {
		t.Fatal(err)
	}
	ownerLogInfo, err := os.Stat(ownerLogPath)
	if err != nil {
		t.Fatal(err)
	}
	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, Reason: "exit_nonzero", ExitCode: &exit,
		EndedAt: &ended, TerminalGen: "gen_owner", OutputBytes: ownerLogInfo.Size(),
	})
	closeJobJournal(t, ownerStore)

	page, found, err := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 64, nil)
	if err != nil || !found {
		t.Fatalf("page: found=%v, error %v", found, err)
	}
	if page.Job == nil {
		t.Fatal("page.Job = nil, want the owner-authoritative projection on the output page")
	}
	if page.Job.Command != "printf hello" {
		t.Fatalf("page.Job.Command = %q, want %q recovered from the scoped start: an end alone cannot say what was launched", page.Job.Command, "printf hello")
	}
	if page.Job.Description != "say hello" {
		t.Fatalf("page.Job.Description = %q, want %q recovered from the scoped start", page.Job.Description, "say hello")
	}
	if page.Job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("page.Job.Status = %q, want %q from the owner journal", page.Job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if page.Job.ExitCode == nil || *page.Job.ExitCode != exit {
		t.Fatalf("page.Job.ExitCode = %v, want %d from the owner journal", page.Job.ExitCode, exit)
	}
	if page.Job.Terminal != true {
		t.Fatal("page.Job.Terminal = false, want true: the owner journal's finish is the projection's source")
	}
	if page.Job.StartedAt == "" {
		t.Fatal("page.Job.StartedAt is empty, want the launch's start time")
	}
	if page.Job.EndedAt == "" {
		t.Fatal("page.Job.EndedAt is empty, want the owner journal's end time")
	}
}

// TestJobOutputPageWithholdsLaunchFieldsFromContradictoryStart pins the
// read-side counterpart of the projection guard: a record whose owner claim
// the job ID contradicts never described this job, so its command and
// description belong to another job's launch, and a pane that showed them
// would label this job's output with the wrong command. The startedAt time
// is the counter-evidence that the projection withholds a CONTRADICTION
// rather than blanking the record: it is a fact about this job's run and
// stays. OutputBytes is not kept from a contradictory record: a terminal
// count describes one specific log, and this record's path is the one the
// page reader discards as contradictory.
func TestJobOutputPageWithholdsLaunchFieldsFromContradictoryStart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 18, 0, 0, 0, time.UTC)
	ended := started.Add(5 * time.Second)

	// The ancestor's start names the ANCESTOR as owner, which the job ID
	// contradicts, and it carries a command and a description of its own.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", Description: "another session's job", StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds ONLY the finish: no start, so no command and
	// no description survive there.
	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ownerLogPath := filepath.Join(ownerLogDir, jobID+".log")
	ownerOutput, err := jobstore.CreateOutputNoSync(ownerLogPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerOutput.Append([]byte("owner bytes")); err != nil {
		_ = ownerOutput.Close()
		t.Fatal(err)
	}
	if err := ownerOutput.Close(); err != nil {
		t.Fatal(err)
	}
	ownerLogInfo, err := os.Stat(ownerLogPath)
	if err != nil {
		t.Fatal(err)
	}
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		`{"kind":"job_finished","seq":1,"ts":"`+ended.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","status":"completed","exit_code":0,"ended_at":"`+ended.Format(time.RFC3339)+`","terminal_generation":"gen_owner","output_bytes":`+strconv.FormatInt(ownerLogInfo.Size(), 10)+`}`+"\n",
	)

	page, found, err := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 64, nil)
	if err != nil || !found {
		t.Fatalf("page: found=%v, error %v", found, err)
	}
	if page.Job == nil {
		t.Fatal("page.Job = nil, want the forwarded copy as fallback evidence")
	}
	if page.Job.Command != "" {
		t.Fatalf("page.Job.Command = %q, want empty: the start named an owner the job ID contradicts, so its command belongs to another job", page.Job.Command)
	}
	if page.Job.Description != "" {
		t.Fatalf("page.Job.Description = %q, want empty for the same reason as the command", page.Job.Description)
	}
	if page.Job.StartedAt != "0001-01-01T00:00:00Z" {
		t.Fatalf("page.Job.StartedAt = %q, want the zero start: the owner's finish-only record is fully established and is the projection's source; the contradicted ancestor's start-only row is not established and never displaces it",
			page.Job.StartedAt)
	}
	if page.Job.OutputBytes != ownerLogInfo.Size() {
		t.Fatalf("page.Job.OutputBytes = %d, want %d: the selected record is the owner's own finish, so its terminal count describes the one log this read serves", page.Job.OutputBytes, ownerLogInfo.Size())
	}
}

// TestJobOutputPageRiderWithholdsLaunchFieldsFromWinningContradiction pins
// the rider's projection guard on the case that actually exercises it: the
// contradictory forwarded copy WINS selection (the owner's journal holds no
// competing record), so the page serves the owner's bytes from a record whose
// owner claim the job ID contradicts. The rider that rides those bytes must
// not carry the contradiction's launch facts or owner claim — the same rule
// LoadSessionJobGet applies through jobRecordForProjection and the validated
// identifier.
func TestJobOutputPageRiderWithholdsLaunchFieldsFromWinningContradiction(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 19, 0, 0, 0, time.UTC)

	// The ancestor's forwarded copy names the ANCESTOR as owner, which the job
	// ID contradicts, and it carries another job's launch facts and count.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", Description: "another session's job", StartedAt: &started,
		OutputBytes: 999,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds ONLY the output log this read serves: no job
	// record, so the contradictory forwarded copy wins selection.
	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ownerLogPath := filepath.Join(ownerLogDir, jobID+".log")
	ownerOutput, err := jobstore.CreateOutputNoSync(ownerLogPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerOutput.Append([]byte("owner bytes")); err != nil {
		_ = ownerOutput.Close()
		t.Fatal(err)
	}
	if err := ownerOutput.Close(); err != nil {
		t.Fatal(err)
	}

	page, found, err := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 64, nil)
	if err != nil || !found {
		t.Fatalf("page: found=%v, error %v", found, err)
	}
	if page.Data != "owner bytes" {
		t.Fatalf("page.Data = %q, want the owner's own bytes: the contradiction's path is never opened", page.Data)
	}
	if page.Job == nil {
		t.Fatal("page.Job = nil, want the fallback record's projection with its launch facts withheld")
	}
	if page.Job.Command != "" {
		t.Fatalf("page.Job.Command = %q, want empty: the winning record's command belongs to another job's launch", page.Job.Command)
	}
	if page.Job.Description != "" {
		t.Fatalf("page.Job.Description = %q, want empty for the same reason as the command", page.Job.Description)
	}
	if page.Job.Type != "" {
		t.Fatalf("page.Job.Type = %q, want empty for the same reason as the command", page.Job.Type)
	}
	if page.Job.OutputBytes != 0 {
		t.Fatalf("page.Job.OutputBytes = %d, want 0: the contradiction's count describes a log this read never opens", page.Job.OutputBytes)
	}
	if page.Job.OwnerSessionID != ownerSession {
		t.Fatalf("page.Job.OwnerSessionID = %q, want %q: the validated identifier names the owner, not the contradiction's claim", page.Job.OwnerSessionID, ownerSession)
	}
}
