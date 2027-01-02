package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestOneShotDrainDiscardsWatchFramesQueuedBeforeTheFinalAnswer: a watch frame
// (an output match the model asked for) and the job's completion both land
// during the final answer's generation. The completion is news the model never
// heard and is delivered on one extra turn; the watch frame is work the model
// already declined to wait for, so the drain discards it on entry and records
// it in a warning, never delivering it.
func TestOneShotDrainDiscardsWatchFramesQueuedBeforeTheFinalAnswer(t *testing.T) {
	t.Parallel()
	const firstAnswer = "first answer, written before the build finished"
	const finalAnswer = "FINAL-ANSWER: the build passed"
	var sess *Session
	var jobID string
	var releaseShell func()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		// The final-answer request is built. Fire the watch, then finish the
		// job, so both a watch frame and the completion are queued before
		// the reply.
		feedJob(sess.jobManager, jobID, []byte("READY\n"))
		finalizeShell(t, sess.jobManager, jobID, releaseShell)
		if n := sess.peekNotifications(); n < 2 {
			t.Errorf("queued notifications before the reply = %d, want the watch frame and the completion", n)
		}
		return agenttest.FinalResponse(firstAnswer)
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse(finalAnswer) })
	sess = newSession(t, withAdapter(adapter), withConfig(SessionConfig{
		TurnEndsProcess: true,
	}))
	jobID, releaseShell = startControlledBackgroundShell(t, sess, "controlled build")
	watchRes := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "watch-it", Name: "job_watch",
		Arguments: json.RawMessage(`{"operation":"create","source":"` + jobID + `","output_match":"READY"}`),
	})
	if watchRes.IsError {
		t.Fatalf("job_watch create: %s", watchRes.Output)
	}

	ctx := tripwireCtx(t)
	res, err := sess.ProcessInput(ctx, "build it and report", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if res != firstAnswer {
		t.Fatalf("ProcessInput result = %q, want %q", res, firstAnswer)
	}
	if early := collectStallWarnings(sess); len(early) != 0 {
		t.Fatalf("want no warnings before the drain, got %+v", early)
	}

	drained, err := sess.DrainJobTree(ctx)
	if err != nil {
		t.Fatalf("DrainJobTree: %v", err)
	}
	if drained != finalAnswer {
		t.Fatalf("drain result = %q, want %q", drained, finalAnswer)
	}
	warnings := collectStallWarnings(sess)
	if len(warnings) != 1 {
		t.Fatalf("warnings after the drain = %d, want exactly one recording the discarded watch frame: %+v", len(warnings), warnings)
	}
	if msg := warnings[0].Data.(events.WarningData).Message; !strings.Contains(msg, jobID) || !strings.Contains(msg, "watch notification") {
		t.Fatalf("discard warning must name the job and say what was dropped, got: %q", msg)
	}
	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("model calls = %d, want exactly 2: the answer, then one turn carrying only the completion", len(reqs))
	}
	last := lastMessageText(reqs[1])
	if !strings.Contains(last, "<job-notification") || !strings.Contains(last, jobID) {
		t.Fatalf("the notification turn did not carry the completion: %q", last)
	}
	if strings.Contains(last, `event="watch"`) {
		t.Fatalf("the notification turn delivered a watch frame queued before the final answer: %q", last)
	}
	if p := sess.peekNotifications(); p != 0 {
		t.Fatalf("queued notifications after the drain = %d, want 0", p)
	}
	requireNotificationState(t, sess.jobManager, jobID, jobstore.NotifyDelivered)
	requireNeverConsumed(t, sess.jobManager, jobID)
}

// inputRunning is the comm-level effect of one input on a session: it starts
// with a fresh communicate result, and a terminal communicate then fills it.
func inputRunning(s *Session, reply string) {
	s.mu.Lock()
	s.comm = communicateResult{}
	s.mu.Unlock()
	if reply != "" {
		s.acceptCommunicateTerminal(context.Background(), reply, reply, reply, nil)
	}
}

// drainKeepingReport runs one notification input after an earlier input of the
// same drain call accepted REPORT_A. body stands in for the later input and
// returns its housekeeping error.
func drainKeepingReport(t *testing.T, body func(*Session) error) (*Session, error) {
	t.Helper()
	s := newSession(t)
	inputRunning(s, "REPORT_A")
	process := s.keepingReport(func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		inputRunning(s, "")
		return "", body(s)
	})
	_, err := process(context.Background(), "", nil, EntryNotification)
	return s, err
}

// One drain call can run several inputs. A report accepted by an earlier input
// of the call survives a later input that reports nothing.
func TestDrainTurnKeepsTheLatestAcceptedReport(t *testing.T) {
	t.Parallel()
	output := map[string]any{"message": "SUMMARY_B", "data": map[string]any{"generation": 2}}
	s, err := drainKeepingReport(t, func(s *Session) error {
		if !s.acceptCommunicateTerminal(context.Background(), "REPORT_B", "REPLY_B", "OUTPUT_B", output) {
			t.Fatal("report B was not accepted")
		}
		if s.acceptCommunicateTerminal(context.Background(), "LOSING_REPORT", "LOSING_REPLY", "LOSING_OUTPUT", map[string]any{"lost": true}) {
			t.Fatal("competing report was accepted")
		}
		inputRunning(s, "")
		return errBareTextWithoutResultTool
	})
	if err != nil {
		t.Fatalf("the housekeeping failure of a turn without a report propagated: %v", err)
	}
	if reply, reported := s.communicatedReply(); !reported || reply != "REPLY_B" || s.communicateOutput() != "OUTPUT_B" {
		t.Fatalf("reply=%q reported=%v output=%q, want report B restored", reply, reported, s.communicateOutput())
	}
	assertDelegateReportMessage(t, buildDelegateFinish(s, "REPLY_B", nil), "REPORT_B", output)
	assertDelegateReportMessage(t, (&subagent{sess: s}).buildDelegateFinish("REPLY_B", nil, nil), "REPORT_B", output)
}

// Only the failure of a turn that reported nothing is swallowed: an unrelated
// error joined with it still propagates.
func TestDrainTurnWithoutAReportKeepsOtherErrors(t *testing.T) {
	t.Parallel()
	journalFailure := errors.New("mutation completion journal failed")
	for name, turnErr := range map[string]error{
		"joined with a bare-text failure": errors.Join(errBareTextWithoutResultTool, journalFailure),
		"unrelated":                       journalFailure,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, err := drainKeepingReport(t, func(*Session) error { return turnErr })
			if !errors.Is(err, journalFailure) {
				t.Fatalf("error = %v, want the journal failure to propagate", err)
			}
			if s.communicateOutput() != "REPORT_A" {
				t.Fatalf("output = %q, want report A kept", s.communicateOutput())
			}
		})
	}
}

// A drain input that sent its parent an end_turn=false update and then ended
// without a report keeps that fact across the report restore, so a later
// missing-report reminder acknowledges the update instead of claiming the
// delegate never called the result tool (#3734).
func TestDrainTurnKeepsTheNonTerminalUpdateFlag(t *testing.T) {
	t.Parallel()
	s, err := drainKeepingReport(t, func(s *Session) error {
		s.mu.Lock()
		s.comm.updated = true
		s.mu.Unlock()
		return errBareTextWithoutResultTool
	})
	if err != nil {
		t.Fatalf("the housekeeping failure of a turn without a report propagated: %v", err)
	}
	if !s.communicateUpdate() {
		t.Fatal("the report restore wiped the input's non-terminal update flag")
	}
	if reply, reported := s.communicatedReply(); !reported || reply != "REPORT_A" {
		t.Fatalf("reply=%q reported=%v, want report A restored", reply, reported)
	}
}

// A queued job notification no turn has accepted yet is work the drain still
// owes the model, so it counts as outstanding and as a live component even when
// the session owns no running job.
func TestDrainTreatsAQueuedJobNotificationAsOutstandingWork(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || outstanding {
		t.Fatalf("idle session: outstanding = %v, err = %v; want false", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("idle session: live = %v, err = %v; want false", live, err)
	}

	s.enqueueJobNotification(delivery.FromRecord(&jobstore.JobRecord{
		JobID:          "job-queued",
		Type:           jobstore.JobShell,
		OwnerSessionID: s.id,
		Status:         jobstore.StatusCompleted,
		Reason:         "exit_zero",
		TerminalGen:    jobstore.NewTerminalGeneration(),
	}))

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || !outstanding {
		t.Fatalf("queued notification: outstanding = %v, err = %v; want true", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || !live {
		t.Fatalf("queued notification: live = %v, err = %v; want true", live, err)
	}
}

// Session.JobGet resolves a live session's own job record and projects it into
// the activity-tree job shape, so the web UI can render the untruncated command
// beside the job's output.
func TestSessionJobGetReturnsUntruncatedCommand(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := time.Now()
	if err := jm.store.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
		Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: "sess_1", VisibleToSession: "sess_1",
		Command: "go test ./... -count=1", Description: "run tests",
		StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	sess := &Session{}
	sess.jobManager = jm

	job, found, err := sess.JobGet("job_x")
	if err != nil || !found {
		t.Fatalf("JobGet: found=%v err=%v", found, err)
	}
	if job.JobID != "job_x" || job.Command != "go test ./... -count=1" || job.Description != "run tests" {
		t.Errorf("job = %+v", job)
	}
	if job.OwnerRef != "local:sess_1" {
		t.Errorf("OwnerRef = %q, want local:sess_1", job.OwnerRef)
	}
}

func TestSessionJobGetNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	sess := &Session{}
	sess.jobManager = jm
	job, found, err := sess.JobGet("job_missing")
	if err != nil || found {
		t.Fatalf("JobGet(missing): found=%v err=%v, want found=false err=nil", found, err)
	}
	if job.JobID != "" {
		t.Errorf("job = %+v, want zero value", job)
	}
}

func TestSessionJobGetNilManager(t *testing.T) {
	t.Parallel()
	var s *Session
	if _, found, err := s.JobGet("job_1"); err != nil || found {
		t.Errorf("nil session JobGet: found=%v err=%v", found, err)
	}
}

// LoadSessionJobGet reads one persisted session's jobs.jsonl for the hub's
// past-session fallback and projects the record's untruncated command.
func TestLoadSessionJobGetReturnsUntruncatedCommand(t *testing.T) {
	t.Parallel()
	dir, sessionID := t.TempDir(), identifier.MustNewSessionID()
	st := openJobJournal(t, jobsDir(dir, sessionID))
	now := time.Now()
	if err := st.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
		Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: sessionID, VisibleToSession: sessionID,
		Command: "make build -j8", Description: "build",
		StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	job, found, err := LoadSessionJobGet(dir, sessionID, "job_x", nil)
	if err != nil || !found {
		t.Fatalf("LoadSessionJobGet: found=%v err=%v", found, err)
	}
	if job.JobID != "job_x" || job.Command != "make build -j8" {
		t.Errorf("job = %+v", job)
	}
	if job.OwnerRef != "local:"+sessionID {
		t.Errorf("OwnerRef = %q, want local:%s", job.OwnerRef, sessionID)
	}
}

func TestLoadSessionJobGetNotFound(t *testing.T) {
	t.Parallel()
	dir, sessionID := t.TempDir(), identifier.MustNewSessionID()
	st := openJobJournal(t, jobsDir(dir, sessionID))
	now := time.Now()
	if err := st.Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: now, JobID: "job_other",
		Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	_, found, err := LoadSessionJobGet(dir, sessionID, "job_missing", nil)
	if err != nil || found {
		t.Fatalf("LoadSessionJobGet(missing): found=%v err=%v, want found=false err=nil", found, err)
	}
}

func TestLoadSessionJobGetRejectsUnsafeJournal(t *testing.T) {
	t.Parallel()

	t.Run("symlink returns not found", func(t *testing.T) {
		dir := t.TempDir()
		sessionID := identifier.MustNewSessionID()
		journalDir := jobsDir(dir, sessionID)
		if err := os.MkdirAll(journalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "jobs.jsonl")
		store, err := jobstore.OpenNoSync(outside)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := store.Append(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x",
			Type: jobstore.JobShell, Status: jobstore.StatusRunning,
			OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(journalDir, "jobs.jsonl")); err != nil {
			t.Fatal(err)
		}
		_, found, err := LoadSessionJobGet(dir, sessionID, "job_x", nil)
		if found {
			t.Fatalf("LoadSessionJobGet(symlink) followed external journal: err=%v", err)
		}
	})
}

// LoadSessionJobGet joins sessionID into a jobsDir path, so a traversal-shaped
// ID must be refused before that join.
func TestLoadSessionJobGetRejectsUnsafeSessionID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, found, err := LoadSessionJobGet(dir, "../escaped", "job_x", nil)
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("LoadSessionJobGet(%q) error = %v, want schema.ErrInvalidSessionID", "../escaped", err)
	}
	if found {
		t.Errorf("LoadSessionJobGet(%q) found = true, want false", "../escaped")
	}
}

// recordForRead hands out a SNAPSHOT of the live record, never the running
// record itself. Session.JobGet projects that record after the lock is
// released, while the job path mutates the live one in place under the lock
// (finalizeJob, stampLastActivityLocked, noteJobActivity), so handing out the
// live pointer is a data race the -race lane can flag and can yield a torn
// snapshot. Every other live-record reader in jobs.go clones under the lock
// (job.Listing.Live, JobRecord.Clone).
func TestRecordForReadSnapshotsTheLiveRecord(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Seed the running job directly rather than launch a real command: the
	// behavior under test is recordForRead's cloning, and a command that exits
	// could be finalized out of jm.runs before the snapshot is taken.
	rec := &jobstore.JobRecord{
		JobID: "job_live", Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		OwnerSessionID: "sess_1", StartedAt: time.Now(),
	}
	jm.runs.Put(&job.Run{Rec: rec})

	_, got, err := jm.recordForRead(rec.JobID)
	if err != nil || got == nil {
		t.Fatalf("recordForRead: rec=%v err=%v", got, err)
	}
	if got == rec {
		t.Fatal("recordForRead returned the live record by pointer; its caller reads it after the lock is released")
	}
	if got.JobID != rec.JobID {
		t.Errorf("snapshot JobID = %q, want %q", got.JobID, rec.JobID)
	}
}

// OwnerDeletionFence is agent's defined public callback type, not an alias for
// another package's type: callers depend on its public type identity.
func TestOwnerDeletionFenceKeepsAgentTypeIdentity(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeFor[OwnerDeletionFence]()
	if got := typ.PkgPath() + "." + typ.Name(); got != "primeradiant.com/evener/agent.OwnerDeletionFence" {
		t.Fatalf("OwnerDeletionFence type = %s, want primeradiant.com/evener/agent.OwnerDeletionFence", got)
	}
}

func TestJobOutputPageSavedBoundsAndRawBytes(t *testing.T) {
	t.Parallel()
	dir, sessionID, jobID, path := newSavedPageJob(t, []byte("abécd"), 6, 1024)
	for _, tc := range []struct {
		name   string
		before *int64
		max    int64
		start  int64
		bytes  []byte
	}{
		{"latest split", nil, 3, 3, []byte{0xa9, 0x63, 0x64}},
		{"backward split", pageBefore(3), 3, 0, []byte{0x61, 0x62, 0xc3}},
		{"complete", nil, 100, 0, []byte("abécd")},
		{"explicit zero", pageBefore(0), 3, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, found, err := LoadSessionJobOutputPage(dir, sessionID, jobID, tc.before, tc.max, nil)
			if err != nil || !found {
				t.Fatalf("page: found=%v, error %v", found, err)
			}
			if page.OffsetBytes != tc.start || page.BytesReturned != int64(len(tc.bytes)) || page.TotalBytes != 6 || page.RetainedStartBytes != 0 || !bytes.Equal(rawPageBytes(t, page), tc.bytes) {
				t.Fatalf("page = %+v, want %x at %d, total 6, floor 0", page, tc.bytes, tc.start)
			}
		})
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_, found, err := LoadSessionJobOutputPage(dir, sessionID, jobID, nil, 4, nil)
	if !found || err == nil {
		t.Fatalf("missing output found=%v, error %v, want transient read failure", found, err)
	}
}

func TestJobOutputPageSavedPruningAndLimits(t *testing.T) {
	t.Parallel()
	dir, sessionID, jobID, _ := newSavedPageJob(t, bytes.Repeat([]byte("s"), 200), 200, 100)
	for _, before := range []int64{0, 99} {
		_, found, err := LoadSessionJobOutputPage(dir, sessionID, jobID, &before, 64, nil)
		var wire appwire.WireError
		if !found || !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
			t.Fatalf("pruned page found=%v, error %v, want typed unavailable", found, err)
		}
		data, marshalErr := json.Marshal(wire.Data)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if string(data) != `{"evenerErrorInfo":"jobOutputPruned","retainedStartBytes":100,"totalBytes":200}` {
			t.Fatalf("pruning bounds = %s", data)
		}
	}
	page, found, err := LoadSessionJobOutputPage(dir, sessionID, jobID, pageBefore(100), 64, nil)
	if err != nil || !found || page.OffsetBytes != 100 || page.BytesReturned != 0 || page.TotalBytes != 200 || page.RetainedStartBytes != 100 {
		t.Fatalf("floor page = %+v, found=%v, error %v", page, found, err)
	}
	for _, before := range []int64{-1, 201} {
		_, found, err := LoadSessionJobOutputPage(dir, sessionID, jobID, &before, 64, nil)
		var wire appwire.WireError
		if !found || !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("invalid selector found=%v, error %v, want invalid parameters", found, err)
		}
	}
	dir, sessionID, jobID, _ = newSavedPageJob(t, bytes.Repeat([]byte("a"), 80000), 80000, 80000)
	for _, tc := range []struct{ max, count int64 }{{0, 4096}, {-1, 4096}, {100000, 65536}} {
		page, found, err := LoadSessionJobOutputPage(dir, sessionID, jobID, nil, tc.max, nil)
		if err != nil || !found || page.OffsetBytes != 80000-tc.count || page.BytesReturned != tc.count || page.TotalBytes != 80000 || page.RetainedStartBytes != 0 || !bytes.Equal(rawPageBytes(t, page), bytes.Repeat([]byte("a"), int(tc.count))) {
			t.Fatalf("limit %d page = %+v, found=%v, error %v", tc.max, page, found, err)
		}
	}
}

func TestJobOutputPageRealShellLiveAndSettled(t *testing.T) {
	t.Parallel()
	jm, executor := newShellTestRig(t)
	t.Cleanup(func() { _ = jm.close() })
	dir := t.TempDir()
	gate, ready := filepath.Join(dir, "gate"), filepath.Join(dir, "ready")
	command := fmt.Sprintf("mkfifo %q; printf 'ab\\303\\251cd'; : > %q; cat %q >/dev/null; printf FINAL", gate, ready, gate)
	result := runShell(context.Background(), jm, executor, shelltool.Request{Command: command, Background: true})
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background start = %+v", result)
	}
	session := &Session{}
	session.jobManager = jm
	testwait.Until(t, "real shell to write its complete first output", func() bool {
		page, found, err := session.JobOutputPage(result.JobID, nil, 6)
		return err == nil && found && page.TotalBytes == 6
	})
	page, found, err := session.JobOutputPage(result.JobID, nil, 3)
	if err != nil || !found || page.OffsetBytes != 3 || page.BytesReturned != 3 || page.TotalBytes != 6 || page.RetainedStartBytes != 0 || !bytes.Equal(rawPageBytes(t, page), []byte{0xa9, 0x63, 0x64}) {
		t.Fatalf("live page = %+v, found=%v, error %v", page, found, err)
	}
	testwait.Until(t, "real shell to open its output gate", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})
	f, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("release\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	waitForShellDone(t, jm, result.JobID)
	page, found, err = session.JobOutputPage(result.JobID, nil, 5)
	if err != nil || !found || page.OffsetBytes != 6 || page.BytesReturned != 5 || page.TotalBytes != 11 || string(rawPageBytes(t, page)) != "FINAL" {
		t.Fatalf("settled page = %+v, found=%v, error %v", page, found, err)
	}
}

// TestJobOutputPage_NilSession covers the nil-session guard (line 45-46).
func TestJobOutputPage_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	_, found, err := s.JobOutputPage("job1", nil, 0)
	if found || err != nil {
		t.Fatalf("nil session: found=%v err=%v, want false nil", found, err)
	}
}

// TestLoadSessionJobOutputPage_InvalidSessionID covers the session-ID
// validation error (line 77-78).
func TestLoadSessionJobOutputPage_InvalidSessionID(t *testing.T) {
	t.Parallel()
	_, _, err := LoadSessionJobOutputPage(t.TempDir(), "../escaped", "job1", nil, 0, nil)
	if err == nil {
		t.Fatal("expected error for invalid session ID")
	}
}

// TestLoadSessionJobOutputPage_NoJobsFile covers the missing-jobs-file path
// (line 82-83).
func TestLoadSessionJobOutputPage_NoJobsFile(t *testing.T) {
	t.Parallel()
	_, found, err := LoadSessionJobOutputPage(t.TempDir(), "sess123", "job1", nil, 0, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if found {
		t.Fatal("expected found=false for missing jobs file")
	}
}

// TestLoadSessionJobOutputPage_ReadError covers the ReadEvents error path
// (line 87-89).
func TestLoadSessionJobOutputPage_ReadError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := "sessreaderr"
	jobsPath := filepath.Join(jobsDir(dir, sessionID), "jobs.jsonl")
	os.MkdirAll(filepath.Dir(jobsPath), 0o755)
	os.WriteFile(jobsPath, []byte("not valid jsonl\n"), 0o644)
	_, _, err := LoadSessionJobOutputPage(dir, sessionID, "job1", nil, 0, nil)
	if err == nil {
		t.Fatal("expected error for malformed jobs.jsonl")
	}
}

// TestLoadSessionJobOutputPage_TerminalRecordMismatch covers the error path at
// the page read: checkOutputTotalForRecord returns a non-NotExist error because
// the terminal record's OutputBytes does not match the file's actual size.
func TestLoadSessionJobOutputPage_TerminalRecordMismatch(t *testing.T) {
	t.Parallel()
	dir, sessionID, logDir, st := newPageJobSession(t)
	outPath := filepath.Join(logDir, "job_mismatch.log")
	if err := os.WriteFile(outPath, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_mismatch", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now, OutputPath: outPath}); err != nil {
		t.Fatal(err)
	}
	// Terminal record claims 999 bytes but file has 10.
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: now, JobID: "job_mismatch", Status: jobstore.StatusCompleted, OutputBytes: 999, TerminalGen: "tg-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	_, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_mismatch", nil, 4, nil)
	if err == nil {
		t.Fatal("expected error for terminal record mismatch")
	}
	if !found {
		t.Fatal("expected found=true (job exists)")
	}
}

// TestLoadSessionJobOutputPage_OutputIsDirectory verifies a non-NotExist
// read error when the output path is a directory.
func TestLoadSessionJobOutputPage_OutputIsDirectory(t *testing.T) {
	t.Parallel()
	dir, sessionID, logDir, st := newPageJobSession(t)
	// Create a directory where the output file should be.
	outPath := filepath.Join(logDir, "job_dir.log")
	if err := os.Mkdir(outPath, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Use a running (non-terminal) job so checkOutputTotalForRecord
	// does not enforce OutputBytes matching.
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_dir", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now, OutputPath: outPath}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	_, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_dir", nil, 4, nil)
	if err == nil {
		t.Fatal("expected error for directory-as-output")
	}
	if !found {
		t.Fatal("expected found=true (job exists)")
	}
}

// TestLoadSessionJobOutputPage_NoOutputFile covers the not-exist path at
// the page read: opening the output returns os.ErrNotExist for a
// running job whose output file does not exist.
func TestLoadSessionJobOutputPage_NoOutputFile(t *testing.T) {
	t.Parallel()
	dir, sessionID, logDir, st := newPageJobSession(t)
	// Do NOT create the output file.
	outPath := filepath.Join(logDir, "job_missing.log")
	now := time.Now()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_missing", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now, OutputPath: outPath}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	tail, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_missing", nil, 4, nil)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("missing output error = %v, want unavailable", err)
	}
	if !found {
		t.Fatal("expected found=true (job exists)")
	}
	if tail != (appwire.JobOutputPage{}) {
		t.Fatalf("unavailable output fabricated a page: %+v", tail)
	}
}

// TestLoadSessionJobOutputPage_EmptyOutputPath covers the default-path path at
// line 98: rec.OutputPath is empty, so outPath is built from stateDir/sessionID/jobs.
func TestLoadSessionJobOutputPage_EmptyOutputPath(t *testing.T) {
	t.Parallel()
	dir, sessionID, logDir, st := newPageJobSession(t)
	// Create the default-named output file.
	outPath := filepath.Join(logDir, "job_default.log")
	if err := os.WriteFile(outPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Start a job with NO OutputPath — the code builds one from the default.
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_default", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	tail, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_default", nil, 5, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected found=true")
	}
	if tail.Data != "hello" {
		t.Fatalf("tail = %q, want 'hello'", tail.Data)
	}
}

// TestSessionJobOutputPage_JobNotFound covers the isJobNotFoundErr branch: a missing job id returns found=false, no error.
func TestSessionJobOutputPage_JobNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	s := &Session{jobManager: jm}
	_, found, err := s.JobOutputPage("job_does_not_exist", nil, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if found {
		t.Fatal("expected found=false for missing job")
	}
}

func TestSessionJobOutputPage_EmptyThenMissingFile(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	// Finalization leaves the already-created empty output file readable.
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	s := &Session{jobManager: jm}
	tail, found, err := s.JobOutputPage(rec.JobID, nil, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected found=true (job exists)")
	}
	if tail.Data != "" || tail.BytesReturned != 0 || tail.OffsetBytes != 0 || tail.TotalBytes != 0 || tail.RetainedStartBytes != 0 || tail.Encoding != "utf8" {
		t.Fatalf("expected an explicit empty page, got %+v", tail)
	}
	if err := os.Remove(jm.outputPathForJob(rec, rec.JobID)); err != nil {
		t.Fatal(err)
	}
	tail, found, err = s.JobOutputPage(rec.JobID, nil, 0)
	var wire appwire.WireError
	if !found || !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || tail != (appwire.JobOutputPage{}) {
		t.Fatalf("missing output: page=%+v found=%v err=%v, want unavailable", tail, found, err)
	}
}

// TestSessionJobOutputPage_Success covers the success path: a live job with output returns the tail content.
func TestSessionJobOutputPage_Success(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := []byte("hello world output\n")
	if _, err := jm.appendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, output); err != nil {
		t.Fatalf("append: %v", err)
	}
	s := &Session{jobManager: jm}
	tail, found, err := s.JobOutputPage(rec.JobID, nil, 4096)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !found {
		t.Fatal("expected found=true")
	}
	if !strings.Contains(tail.Data, "hello world") {
		t.Fatalf("tail = %q, want output content", tail.Data)
	}
}

// TestLoadSessionJobOutputPageRejectsUnsafeSessionID is a kata 1gc4 sibling
// site: LoadSessionJobOutputPage joins sessionID into a jobsDir path with no
// validation on the call, so a traversal-shaped ID must be refused before
// that join.
func TestLoadSessionJobOutputPageRejectsUnsafeSessionID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, found, err := LoadSessionJobOutputPage(dir, "../escaped", "job_x", nil, 4, nil)
	if !errors.Is(err, schema.ErrInvalidSessionID) {
		t.Fatalf("LoadSessionJobOutputPage(%q) error = %v, want schema.ErrInvalidSessionID", "../escaped", err)
	}
	if found {
		t.Errorf("LoadSessionJobOutputPage(%q) found = true, want false", "../escaped")
	}
}

// Paging ends at beforeBytes; the page offset is distinct from the storage floor.
func TestLoadSessionJobOutputPagePagesBackwards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	logDir := filepath.Join(jobsDir(dir, sessionID), "jobs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(logDir, "job_x.log")
	if err := os.WriteFile(outPath, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.Open(filepath.Join(jobsDir(dir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_x", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now, OutputPath: outPath}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: now, JobID: "job_x", Status: jobstore.StatusCompleted, OutputBytes: 10, TerminalGen: "tg-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	page, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_x", nil, 4, nil)
	if err != nil || !found {
		t.Fatalf("tail: found=%v err=%v", found, err)
	}
	if page.Data != "6789" || page.OffsetBytes != 6 || page.BytesReturned != 4 || page.RetainedStartBytes != 0 {
		t.Fatalf("tail page: %+v, want 6789 at 6 with earlier pages", page)
	}

	page, found, err = LoadSessionJobOutputPage(dir, sessionID, "job_x", &page.OffsetBytes, 4, nil)
	if err != nil || !found {
		t.Fatalf("middle page: found=%v err=%v", found, err)
	}
	if page.Data != "2345" || page.OffsetBytes != 2 || page.BytesReturned != 4 || page.RetainedStartBytes != 0 {
		t.Fatalf("middle page: %+v, want 2345 at 2 with earlier pages", page)
	}

	page, found, err = LoadSessionJobOutputPage(dir, sessionID, "job_x", &page.OffsetBytes, 4, nil)
	if err != nil || !found {
		t.Fatalf("head page: found=%v err=%v", found, err)
	}
	if page.Data != "01" || page.OffsetBytes != 0 || page.BytesReturned != 2 || page.RetainedStartBytes != 0 {
		t.Fatalf("head page: %+v, want 01 at 0 with no earlier pages", page)
	}
}

// Raw pages preserve a split scalar; encoding must not alter source-byte counts.
func TestLoadSessionJobOutputPagePreservesMultiByteWindow(t *testing.T) {
	t.Parallel()
	// Three 4-byte emoji: a 6-byte window opens 2 bytes into the second one.
	dir, sessionID, logDir, st := newPageJobSession(t)
	outPath := filepath.Join(logDir, "job_e.log")
	if err := os.WriteFile(outPath, []byte("😀😀😀"), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_e", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now, OutputPath: outPath}); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: now, JobID: "job_e", Status: jobstore.StatusCompleted, OutputBytes: 12, TerminalGen: "tg-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	tail, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_e", nil, 6, nil)
	if err != nil || !found {
		t.Fatalf("tail: found=%v err=%v", found, err)
	}
	if !bytes.Equal(rawPageBytes(t, tail), []byte{0x98, 0x80, 0xf0, 0x9f, 0x98, 0x80}) || tail.TotalBytes != 12 || tail.Encoding != "base64" {
		t.Errorf("tail: %+v", tail)
	}
	if tail.OffsetBytes != 6 || tail.BytesReturned != 6 || tail.RetainedStartBytes != 0 {
		t.Errorf("caption math: %+v carries 6 source bytes", tail)
	}
}

func TestLoadSessionJobOutputPageMissingOutputFile(t *testing.T) {
	t.Parallel()
	dir, sessionID, _, st := newPageJobSession(t)
	now := time.Now()
	if err := st.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: "job_y", Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, VisibleToSession: sessionID, StartedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// No output file was ever written: the default <jobs>/<id>.log is absent.
	tail, found, err := LoadSessionJobOutputPage(dir, sessionID, "job_y", nil, 0, nil)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || !found {
		t.Fatalf("missing output file: found=%v err=%v", found, err)
	}
	if tail != (appwire.JobOutputPage{}) {
		t.Errorf("unavailable output fabricated a success page: %+v", tail)
	}
}

func TestSessionJobOutputPageNilManager(t *testing.T) {
	t.Parallel()
	var s *Session
	if _, found, err := s.JobOutputPage("job_1", nil, 0); err != nil || found {
		t.Errorf("nil session JobOutputPage: found=%v err=%v", found, err)
	}
}

// TestJobOutputPageLiveCarriesJobMetadata pins the wire contract Task 2-6
// consume: the live owner's output page response carries the job's
// owner-authoritative projection, so a reader of the tail also holds the
// status/settlement facts in one call. The live record's own facts are the
// projection's source (a forwarded copy's launch facts would belong to
// another job's launch).
func TestJobOutputPageLiveCarriesJobMetadata(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	t.Cleanup(func() { _ = jm.close() })
	// The delayed executor writes its output and then blocks on an explicit
	// release, so the running read lands deterministically — no race with a
	// real process finishing first.
	executor := newDelayedExitStreamingExecutor()
	t.Cleanup(func() {
		select {
		case <-executor.release:
		default:
			close(executor.release)
		}
	})
	result := runShell(context.Background(), jm, executor, shelltool.Request{Command: "printf running", Background: true})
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
	// that shows "N bytes" beside an empty tail agrees with its own page.
	if page.Job.OutputBytes != page.TotalBytes {
		t.Fatalf("page.Job.OutputBytes = %d, want %d: the live projection states the page's own byte count", page.Job.OutputBytes, page.TotalBytes)
	}
	close(executor.release)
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

// newPageJobSession prepares a fresh session state directory with its jobs log
// directory present and the jobs journal open for appends.
func newPageJobSession(t *testing.T) (dir, sessionID, logDir string, store *jobstore.Store) {
	t.Helper()
	dir, sessionID = t.TempDir(), identifier.MustNewSessionID()
	logDir = filepath.Join(jobsDir(dir, sessionID), "jobs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.OpenNoSync(filepath.Join(jobsDir(dir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return dir, sessionID, logDir, store
}

func newSavedPageJob(t *testing.T, content []byte, total, retentionCap int64) (dir, sessionID, jobID, path string) {
	t.Helper()
	jobID = "job_page"
	dir, sessionID, logDir, store := newPageJobSession(t)
	t.Cleanup(func() { _ = store.Close() })
	path = filepath.Join(logDir, jobID+".log")
	output, err := jobstore.CreateOutputNoSync(path, retentionCap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := output.Append(content); err != nil {
		_ = output.Close()
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	for _, event := range []jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: now, JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: sessionID, StartedAt: &now, OutputPath: path},
		{Kind: jobstore.EventJobFinished, TS: now, JobID: jobID, Status: jobstore.StatusCompleted, OutputBytes: total, TerminalGen: "page-generation"},
	} {
		if err := store.Append(event); err != nil {
			t.Fatal(err)
		}
	}
	return dir, sessionID, jobID, path
}

func rawPageBytes(t *testing.T, page appwire.JobOutputPage) []byte {
	t.Helper()
	switch page.Encoding {
	case "utf8":
		return []byte(page.Data)
	case "base64":
		bytes, err := base64.StdEncoding.DecodeString(page.Data)
		if err != nil {
			t.Fatal(err)
		}
		return bytes
	default:
		t.Fatalf("unknown output encoding %q", page.Encoding)
		return nil
	}
}

func pageBefore(before int64) *int64 { return new(before) }

// openJobJournal opens a session's jobs.jsonl for a fixture, creating the
// directory the store lives in.
func openJobJournal(t *testing.T, dir string) *jobstore.Store {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create job dir: %v", err)
	}
	store, err := jobstore.OpenNoSync(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open job journal: %v", err)
	}
	return store
}

func appendJobEvent(t *testing.T, store *jobstore.Store, event jobstore.Event) {
	t.Helper()
	if err := store.Append(event); err != nil {
		t.Fatalf("append job event: %v", err)
	}
}

func closeJobJournal(t *testing.T, store *jobstore.Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("close job journal: %v", err)
	}
}

// writeJobJournalLines writes raw journal lines to dir/jobs.jsonl, for fixtures
// that must control the exact bytes (a torn append, a corrupt line).
func writeJobJournalLines(t *testing.T, dir string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create job dir: %v", err)
	}
	content := strings.Join(lines, "")
	if err := os.WriteFile(filepath.Join(dir, "jobs.jsonl"), []byte(content), 0o644); err != nil {
		t.Fatalf("write job journal: %v", err)
	}
}

// writeSessionTombstone places the durable marker a removed session leaves
// beside its metadata, so a reader can tell that session was deleted.
func writeSessionTombstone(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	sessionsDir := filepath.Join(stateDir, schema.SessionsSubdir)
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatalf("create sessions dir: %v", err)
	}
	if err := schema.TombstoneSessionMeta(stateDir, sessionID, nil); err != nil {
		t.Fatalf("write session tombstone: %v", err)
	}
}

// jobStartedLine is the JSON a job's start lands in the journal as, so a raw
// fixture and a store-appended one describe the same event.
func jobStartedLine(jobID, ownerSession string, started time.Time) string {
	return `{"kind":"job_started","seq":1,"ts":"` + started.Format(time.RFC3339) +
		`","job_id":"` + jobID + `","type":"shell","owner_session_id":"` + ownerSession +
		`","visible_to_session_id":"` + ownerSession +
		`","started_at":"` + started.Format(time.RFC3339) + `"}`
}

// TestLoadSessionJobGetPreferOwnerCompletedOverForwardedRunning pins the defect
// the issue names: a cold consumer that deduplicates by JobID alone keeps a
// forwarded `running` row even when the owner's journal holds the completed
// status, end time and exit code.
func TestLoadSessionJobGetPreferOwnerCompletedOverForwardedRunning(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	ended := started.Add(90 * time.Second)
	exit := 3

	// The ancestor's journal holds the FORWARDED copy: the owner's start event as
	// the ancestor saw it, with the forwarding session's visibility. No terminal
	// forward landed, so it folds to a running record.
	rootStore := openJobJournal(t, jobsDir(stateDir, rootSession))
	appendJobEvent(t, rootStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: rootSession,
		StartedAt: &started,
	})
	closeJobJournal(t, rootStore)

	// The owner's journal holds the authoritative lifecycle: the completed
	// status, the end time and the exit code the forwarded copy never got.
	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, Reason: "exit_nonzero", ExitCode: &exit,
		EndedAt: &ended, TerminalGen: "gen_owner",
	})
	closeJobJournal(t, ownerStore)

	// Read the job from the ANCESTOR's session: that is where a hub past-session
	// fallback lands when it is pointed at the wrong branch of the tree, and it is
	// where the stale copy lives.
	job, found, err := LoadSessionJobGet(stateDir, rootSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's completed record")
	}
	if job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("status = %q, want %q from the owner journal (the forwarded copy is stale running)",
			job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if job.EndedAt == "" {
		t.Fatal("endedAt is empty, want the owner journal's end time")
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d from the owner journal", job.ExitCode, exit)
	}
	if job.OwnerSessionID != ownerSession {
		t.Fatalf("ownerSessionId = %q, want the owner %q", job.OwnerSessionID, ownerSession)
	}
}

// TestLoadSessionJobRecordContradictoryAncestorRowIsNotAuthoritative pins the
// round-two medium: a stale ancestor row that DECLARES the ancestor as its owner
// while the job ID encodes the descendant. The fold flags the contradiction, and
// an authority rule reading the row's claim would rank that ancestor row as
// owner-authored and keep its stale running row over the real owner's finish.
func TestLoadSessionJobRecordContradictoryAncestorRowIsNotAuthoritative(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 11, 0, 0, 0, time.UTC)
	ended := started.Add(30 * time.Second)
	exit := 7

	// The ancestor's row claims the ANCESTOR as its owner. Read against the job
	// ID, that claim is a contradiction, not an authority.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_owner",
	})
	closeJobJournal(t, ownerStore)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's completed record")
	}
	if job.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q from the owner journal: the ancestor row's claim contradicts the job ID, so it is not owner-authored",
			job.Status, jobstore.StatusCompleted)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d from the owner journal", job.ExitCode, exit)
	}
}

// TestLoadSessionJobGetRequiresRequestedScope pins scope proof: a job the
// requested session has no record of is not in its scope, however well-formed
// the job ID looks. Without that evidence the lookup would serve an unrelated
// session's data behind the ref the caller asked about.
func TestLoadSessionJobGetRequiresRequestedScope(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	askedSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 13, 0, 0, 0, time.UTC)

	// The owner's journal holds the job. The asked session's journal holds a
	// DIFFERENT job, so it never forwarded this one and has no claim on it.
	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ownerStore)

	askedStore := openJobJournal(t, jobsDir(stateDir, askedSession))
	appendJobEvent(t, askedStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: identifier.MustNewJobID(askedSession),
		Type: jobstore.JobShell, Status: jobstore.StatusRunning, OwnerSessionID: askedSession,
		VisibleToSession: askedSession, StartedAt: &started,
	})
	closeJobJournal(t, askedStore)

	job, found, err := LoadSessionJobGet(stateDir, askedSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if found {
		t.Fatalf("found = true (job %+v), want false: the asked session holds no record of this job, so the lookup would serve another session's data behind its ref", job)
	}
}

// TestLoadSessionJobGetReportsUnresolvedScopeOnTornTail pins the difference
// between "this job is not here" and "this journal cannot say". The requested
// session's journal is an unterminated append whose intact prefix mentions no
// other job, so the torn line could BE the requested job's record. Answering
// not-found asserts an absence the scan never established, and the hub turns
// that into a permanent "job not found". The condition is retryable, so it must
// surface as unavailable.
func TestLoadSessionJobGetReportsUnresolvedScopeOnTornTail(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(sessionID)
	otherJob := identifier.MustNewJobID(sessionID)
	started := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)

	// A complete record for a DIFFERENT job, then an append that never ended.
	writeJobJournalLines(t, jobsDir(stateDir, sessionID),
		jobStartedLine(otherJob, sessionID, started)+"\n",
		`{"kind":"job_started","seq":2,"job_id":"`+jobID+`","type":"shell"`,
	)

	_, found, err := LoadSessionJobGet(stateDir, sessionID, jobID, nil)
	if found {
		t.Fatal("found = true, want the torn append to leave the job unresolved")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %v, want a wire error: an unresolved scope is retryable, not a permanent miss", err)
	}
	if wireErr.Code != appwire.CodeUnavailable {
		t.Fatalf("error code = %d, want %d (unavailable): not-found would assert absence the scan never established",
			wireErr.Code, appwire.CodeUnavailable)
	}
}

// TestLoadSessionJobGetKeepsForwardedTerminalOverDamagedOwnerPrefix pins the
// governing invariant: a record that is not fully established must not outrank
// one that is.
//
// The owner's journal decodes a start and then stops at a corrupt line, so its
// folded row reads `running` — but the finish may be the very line that failed
// to decode. The ancestor holds a forwarded terminal observation, which is a
// complete statement however stale the copy around it. The owner row is
// authoritative on what the job IS, and it still may not displace the only
// settled answer there is.
func TestLoadSessionJobGetKeepsForwardedTerminalOverDamagedOwnerPrefix(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 14, 0, 0, 0, time.UTC)
	ended := started.Add(45 * time.Second)
	exit := 9

	// The ancestor holds both halves: a forwarded start and a forwarded finish.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_fwd",
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal has its start, then a line that cannot decode. The
	// finish is unreachable, so the prefix folds to a running row.
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`","status":"completed"`+"\n",
	)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the forwarded terminal observation")
	}
	if job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("status = %q, want %q: the owner's prefix cannot establish that the job finished, so its running row may not displace the forwarded finish",
			job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d: the forwarded terminal observation is a complete statement", job.ExitCode, exit)
	}
}

// TestLoadSessionJobGetKeepsForwardedTerminalOverTornOwnerTail pins the same
// invariant on the other kind of incomplete evidence. A torn tail is an append
// that landed without its newline — the in-flight finish, or one that will never
// complete — and the scan returns a NIL error for it. A rule that read "clean
// scan" as "established" would let the owner's running prefix hide a known exit
// code and end time.
func TestLoadSessionJobGetKeepsForwardedTerminalOverTornOwnerTail(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	ended := started.Add(20 * time.Second)
	exit := 4

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_fwd",
	})
	closeJobJournal(t, ancestorStore)

	// The owner's start, terminated, then a finish whose JSON never closes.
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`","status":"completed"`,
	)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the forwarded terminal observation")
	}
	if job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("status = %q, want %q: a torn tail leaves the finish unaccounted for, and a nil scan error is not evidence that it landed",
			job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d: the forwarded terminal observation is a complete statement", job.ExitCode, exit)
	}
}

// TestLoadSessionJobGetKeepsForwardedTerminalOverStatuslessOwnerRow pins the
// third form of "not established": a journal that holds only a notification for
// the job folds a row for it because the job was NAMED, not because anyone said
// what it did. That row has no status at all, and a clean scan of a journal that
// never described the state is not evidence about the state.
func TestLoadSessionJobGetKeepsForwardedTerminalOverStatuslessOwnerRow(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 16, 0, 0, 0, time.UTC)
	ended := started.Add(10 * time.Second)
	exit := 2

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_fwd",
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal names the job only through a notification, which folds
	// a row for it with no status.
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		`{"kind":"job_notification_pending","seq":1,"ts":"`+started.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","owner_session_id":"`+ownerSession+`"}`+"\n",
	)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the forwarded terminal observation")
	}
	if job.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q: a statusless owner fragment established nothing, so it cannot displace an observed finish",
			job.Status, jobstore.StatusCompleted)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d: the forwarded terminal observation is a complete statement", job.ExitCode, exit)
	}
}

// TestLoadSessionJobGetPreservesLaunchFieldsFromScopedStart pins the merge that
// keeps a finish-only owner record useful: the owner journal describes the END,
// and the command and type live in the start event only the scoped journal still
// has. The owner's terminal facts win; the launch fields fill from that start.
func TestLoadSessionJobGetPreservesLaunchFieldsFromScopedStart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 17, 0, 0, 0, time.UTC)
	ended := started.Add(5 * time.Second)
	exit := 0

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		Command: "printf hello", Description: "say hello", StartedAt: &started,
	})
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_fwd",
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds ONLY the finish: no start, so no command and no
	// type survive there.
	//
	// Its end time and exit code are DELIBERATELY DIFFERENT from the ancestor's
	// copy. Without that difference the assertions below would also pass if the
	// reader returned the ancestor's record unchanged, which is what made an
	// earlier version of this test unable to fail. The owner finished later and
	// exited differently; only a read that selected the owner's record can report
	// those, and only a read that also filled the launch fields can report the
	// command.
	ownerEnded := ended.Add(7 * time.Second)
	ownerExit := 42
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		`{"kind":"job_finished","seq":1,"ts":"`+ownerEnded.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","status":"command_exited_nonzero","exit_code":`+strconv.Itoa(ownerExit)+
			`,"ended_at":"`+ownerEnded.Format(time.RFC3339)+`","terminal_generation":"gen_owner"}`+"\n",
	)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's finish")
	}
	if job.Command != "printf hello" {
		t.Fatalf("command = %q, want %q recovered from the scoped start: an end alone cannot say what was launched",
			job.Command, "printf hello")
	}
	if job.Description != "say hello" {
		t.Fatalf("description = %q, want %q recovered from the scoped start", job.Description, "say hello")
	}
	// The owner's terminal facts, which the ancestor's copy does not carry. These
	// are what prove the selected record is the OWNER's, not the ancestor's.
	if job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("status = %q, want the owner's %q, not the ancestor's copy", job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if job.ExitCode == nil || *job.ExitCode != ownerExit {
		t.Fatalf("exitCode = %v, want the owner's %d, not the ancestor's %d", job.ExitCode, ownerExit, exit)
	}
	if wantEnded := ownerEnded.UTC().Format(time.RFC3339); job.EndedAt != wantEnded {
		t.Fatalf("endedAt = %q, want the owner's %q, not the ancestor's copy", job.EndedAt, wantEnded)
	}
}

// TestLoadSessionJobGetIgnoresLaunchFieldsFromContradictoryStart pins the limit
// of that merge: a scoped start whose own owner claim the job ID contradicts
// never described this job, so its command and explicit output path belong to
// some other session's launch. Copying them would show a foreign command and
// send the output read to a path that is not this job's log.
func TestLoadSessionJobGetIgnoresLaunchFieldsFromContradictoryStart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 18, 0, 0, 0, time.UTC)
	ended := started.Add(5 * time.Second)
	foreignPath := filepath.Join(t.TempDir(), "another-job.log")

	// The scoped start names the ANCESTOR as owner, which the job ID contradicts,
	// and it carries a command and an explicit path of its own.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", StartedAt: &started, OutputPath: foreignPath,
	})
	closeJobJournal(t, ancestorStore)

	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		`{"kind":"job_finished","seq":1,"ts":"`+ended.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","status":"completed","terminal_generation":"gen_owner"}`+"\n",
	)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's finish")
	}
	if job.Command != "" {
		t.Fatalf("command = %q, want empty: the start named an owner the job ID contradicts, so its command belongs to another job", job.Command)
	}
}

// TestLoadSessionJobGetWithholdsLaunchFieldsWhenTheContradictedRowIsSelected
// covers the case where the contradictory start is not merely a launch source
// but the SELECTED record: the owner's journal is unreadable, so the forwarded
// copy is the fallback answer. Its running status is the best surviving evidence
// of what the job is doing, but the command and description it carries describe
// the launch of some other session's job, and a pane that showed them would
// label this job's recovered output with the wrong command.
//
// The started-at time is the counter-evidence that the projection withholds a
// CONTRADICTION rather than blanking the record: it is a fact about this job's
// run and stays.
func TestLoadSessionJobGetWithholdsLaunchFieldsWhenTheContradictedRowIsSelected(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", Description: "another session's job",
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)
	// The encoded owner's journal does not exist, so the forwarded copy is the
	// fallback answer and nothing replaces it.

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the forwarded copy as fallback evidence")
	}
	if job.Command != "" {
		t.Fatalf("command = %q, want empty: the selected record's owner claim contradicts the job ID, so its command belongs to another job", job.Command)
	}
	if job.Description != "" {
		t.Fatalf("description = %q, want empty for the same reason as the command", job.Description)
	}
	if job.StartedAt != started.UTC().Format(time.RFC3339) {
		t.Fatalf("startedAt = %q, want %q: the start time is a fact about this job's run and is not withheld",
			job.StartedAt, started.UTC().Format(time.RFC3339))
	}
}

// TestLoadSessionJobGetKeepsStoredLegacyOwnerWhenForwardedCopyWins pins the
// owner a pre-owner job ID cannot state for itself. Such an ID encodes nothing,
// so the record's stored OwnerSessionID is the only statement of which session
// ran the job. When the ancestor's forwarded copy is the record that wins, that
// field must survive: overwriting it with the ancestor's own id attributes the
// job to the session that merely forwarded it.
func TestLoadSessionJobGetKeepsStoredLegacyOwnerWhenForwardedCopyWins(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	// A pre-owner id: not shaped as job_<owner>_<suffix>, so it encodes no owner.
	jobID := "job_legacy"
	started := time.Date(2026, 11, 19, 13, 0, 0, 0, time.UTC)

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the forwarded copy")
	}
	if job.OwnerSessionID != ownerSession {
		t.Fatalf("ownerSessionID = %q, want the stored %q: the ancestor merely forwarded the job, it did not run it",
			job.OwnerSessionID, ownerSession)
	}
}

// TestLoadSessionJobGetLegacyOwnerJournalFinishDrivesTheRead pins the
// corroborated half of the legacy-owner rule. A pre-owner job ID encodes no
// owner, so the row's stored OwnerSessionID is only a HINT — until the journal
// that hint names holds a row agreeing the hinted session owns the job. Then
// that journal is the authority on what the job IS, and its finish must drive
// the read: the corroborated record wins, its status and exit code answer, and
// the launch facts only the forwarded start carries are preserved beside them.
//
// The existing legacy test covers an absent owner journal; this one covers the
// journal that corroborates, which a regression skipping the hint would leave
// untested while every owner-selection test still passed.
func TestLoadSessionJobGetLegacyOwnerJournalFinishDrivesTheRead(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	// A pre-owner id: not shaped as job_<owner>_<suffix>, so it encodes no owner.
	jobID := "job_legacy"
	started := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	ended := started.Add(90 * time.Second)
	exit := 6

	// The ancestor's forwarded copy carries the launch metadata. The command and
	// description were declared in the start event, and this journal is the only
	// place they survive when the owner's holds nothing but the lifecycle.
	const (
		command     = "make legacy-panel"
		description = "forwarded legacy launch"
	)
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		Command: command, Description: description, StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The hinted owner's journal corroborates the claim and holds the finish the
	// forwarded copy never got: a completed status, an exit code and the
	// terminal generation. Its start leaves the launch fields empty, so the
	// forwarded copy is the only source for them.
	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_legacy_owner",
	})
	closeJobJournal(t, ownerStore)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the corroborated owner journal's completed record")
	}
	if job.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q from the corroborated owner journal: the forwarded copy is stale running",
			job.Status, jobstore.StatusCompleted)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d from the owner journal's finish", job.ExitCode, exit)
	}
	if job.Command != command {
		t.Fatalf("command = %q, want %q preserved from the forwarded start: a finish does not restate the launch",
			job.Command, command)
	}
	if job.Description != description {
		t.Fatalf("description = %q, want %q preserved from the forwarded start",
			job.Description, description)
	}
}

// TestLoadSessionJobOutputPageIgnoresContradictoryRecordsOutputPath pins the
// read-side counterpart of that guard: an explicit path on a contradictory
// record must not be honored either, because the record states where some other
// job's bytes are.
func TestLoadSessionJobOutputPageIgnoresContradictoryRecordsOutputPath(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 19, 0, 0, 0, time.UTC)

	// A real file at the contradictory path, so a read that honored it would
	// return ANOTHER job's bytes rather than failing — the silent-wrong-output
	// case, which a missing-file fixture could not distinguish from a plain miss.
	stalePath := filepath.Join(t.TempDir(), "stale.log")
	if err := os.WriteFile(stalePath, []byte("someone else's output"), 0o644); err != nil {
		t.Fatalf("write stale log: %v", err)
	}

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		StartedAt: &started, OutputPath: stalePath,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's own default log, which is where this job's bytes actually are.
	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create owner log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte("this job's output"), 0o644); err != nil {
		t.Fatalf("write owner log: %v", err)
	}

	page, found, err := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 0, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobOutputPage: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's default log")
	}
	if strings.Contains(page.Data, "someone else") {
		t.Fatalf("page data = %q, want the owner's log: a contradictory record's explicit path reaches another job's bytes", page.Data)
	}
	if !strings.Contains(page.Data, "this job") {
		t.Fatalf("page data = %q, want the owner's default log under the validated owner's directory", page.Data)
	}
}

// TestLoadSessionJobOutputPageHonorsAgreeingRecordsOutputPath is the
// counter-evidence for the guard above: a record that DOES describe this job
// keeps its explicit path, so the fix did not narrow the rule until everything
// fell back to the default.
func TestLoadSessionJobOutputPageHonorsAgreeingRecordsOutputPath(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 20, 0, 0, 0, time.UTC)

	explicitPath := filepath.Join(t.TempDir(), "explicit.log")
	if err := os.WriteFile(explicitPath, []byte("explicit output"), 0o644); err != nil {
		t.Fatalf("write explicit log: %v", err)
	}

	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started, OutputPath: explicitPath,
	})
	closeJobJournal(t, ownerStore)

	page, found, err := LoadSessionJobOutputPage(stateDir, ownerSession, jobID, nil, 0, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobOutputPage: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the explicit log")
	}
	if !strings.Contains(page.Data, "explicit output") {
		t.Fatalf("page data = %q, want the explicit path's bytes: an agreeing record still states where its log is", page.Data)
	}
}

// TestLoadSessionJobOutputPageReadsOwnerLogWhenAncestorSuppliedTheStatus pins the
// independence of "what happened" from "where the bytes are". The status comes
// from the ancestor's complete forwarded finish because the owner's journal is
// torn; the LOG still lives under the owner's directory, because that is the
// session that ran the job and wrote it.
func TestLoadSessionJobOutputPageReadsOwnerLogWhenAncestorSuppliedTheStatus(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 18, 21, 0, 0, 0, time.UTC)
	ended := started.Add(8 * time.Second)
	exit := 1

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_fwd",
		// A forwarded finish is a copy of the owner's own, so it carries the byte
		// count the owner recorded. A terminal record whose count disagrees with
		// its log is a different defect (checkOutputTotalForRecord); this fixture
		// is about which directory the bytes are read from.
		OutputBytes: int64(len("owner bytes")),
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal has its start and a torn finish, so it cannot establish
	// the status — but the log was still written beside it.
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`","status":"completed"`,
	)
	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create owner log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte("owner bytes"), 0o644); err != nil {
		t.Fatalf("write owner log: %v", err)
	}

	page, found, err := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 0, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobOutputPage: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's log")
	}
	if !strings.Contains(page.Data, "owner bytes") {
		t.Fatalf("page data = %q, want the owner's log: the finish supplied the status, and that is a different question from where the bytes were written", page.Data)
	}
}

// TestLoadSessionJobGetReportsCorruptStatusAsUnavailable pins what a corrupt
// finish line means for a caller. The decoded prefix proves the job exists and
// what it ran, but the finish may be the very line that failed to decode, so the
// surviving `running` row is not a statement that the job is still running.
// Serving it with a nil error would report a finished job as running forever.
//
// The second half is the line that keeps this narrow: the same state directory
// with a readable finish is an ordinary settled read, because a terminal
// observation is complete on its own.
func TestLoadSessionJobGetReportsCorruptStatusAsUnavailable(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(sessionID)
	started := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	ended := started.Add(12 * time.Second)
	exit := 6

	// The start survives; the finish line cannot decode. No other journal holds
	// this job, so nothing else can state how it ended.
	corrupt := jobStartedLine(jobID, sessionID, started) + "\n" +
		`{"kind":"job_finished","seq":2,"job_id":"` + jobID + `","status":"completed"` + "\n"
	writeJobJournalLines(t, jobsDir(stateDir, sessionID), corrupt)

	_, found, err := LoadSessionJobGet(stateDir, sessionID, jobID, nil)
	if found {
		t.Fatal("found = true, want unavailable: the prefix cannot say whether the job finished")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %v, want a wire error: a damaged history is unreadable, not absent", err)
	}
	if wireErr.Code != appwire.CodeUnavailable {
		t.Fatalf("error code = %d, want %d (unavailable): the job exists, its outcome does not decode",
			wireErr.Code, appwire.CodeUnavailable)
	}

	// The output reader is independent of that verdict, and the bytes that did
	// land stay readable — recovering what happened is how a person settles it.
	ownerLogDir := filepath.Join(jobsDir(stateDir, sessionID), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte("prefix bytes"), 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	page, pageFound, pageErr := LoadSessionJobOutputPage(stateDir, sessionID, jobID, nil, 0, nil)
	if pageErr != nil || !pageFound {
		t.Fatalf("LoadSessionJobOutputPage: found=%v err=%v, want the readable output beside a corrupt finish", pageFound, pageErr)
	}
	if !strings.Contains(page.Data, "prefix bytes") {
		t.Fatalf("page data = %q, want the bytes that did land", page.Data)
	}

	// Same state directory, readable finish: an ordinary settled read.
	writeJobJournalLines(t, jobsDir(stateDir, sessionID),
		jobStartedLine(jobID, sessionID, started)+"\n",
		`{"kind":"job_finished","seq":2,"ts":"`+ended.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","status":"command_exited_nonzero","exit_code":6,`+
			`"ended_at":"`+ended.Format(time.RFC3339)+`","terminal_generation":"gen_ok"}`+"\n",
	)
	job, found, err := LoadSessionJobGet(stateDir, sessionID, jobID, nil)
	if err != nil || !found {
		t.Fatalf("readable finish: found=%v err=%v, want the settled terminal record", found, err)
	}
	if job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("status = %q, want the recorded %q once the finish decodes", job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d", job.ExitCode, exit)
	}
}

// TestLoadSessionJobGetFencedOwnerFallsBackToForwardedCopy pins the deletion
// fence on the resolved owner. The owner's journal holds the terminal details
// the ancestor never saw forwarded, and the owner's log still exists on disk.
// A deleted session is out of scope for the reads its ancestor answers: serving
// its unforwarded finish would report a deleted session's job state, and
// reading its log would hand out bytes from a session that is going away. The
// forwarded copy the ancestor already holds is the answer.
func TestLoadSessionJobGetFencedOwnerFallsBackToForwardedCopy(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 14, 0, 0, 0, time.UTC)
	ended := started.Add(30 * time.Second)
	exit := 5

	// The ancestor holds only the forwarded start, so its copy reads running.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		Command: "make forwarded", StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds the finish the ancestor never received.
	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_owner",
	})
	closeJobJournal(t, ownerStore)

	// The owner's log survives its journal, so an unfenced read would serve it.
	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create owner log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte("fenced bytes"), 0o644); err != nil {
		t.Fatalf("write owner log: %v", err)
	}

	// The durable marker a removed session leaves behind.
	writeSessionTombstone(t, stateDir, ownerSession)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the ancestor's forwarded copy")
	}
	if job.Status != string(jobstore.StatusRunning) {
		t.Fatalf("status = %q, want %q from the forwarded copy: the fenced owner's journal is not this read's to open",
			job.Status, jobstore.StatusRunning)
	}
	if job.ExitCode != nil {
		t.Fatalf("exitCode = %v, want nil: the finish belongs to the fenced owner", *job.ExitCode)
	}
	if job.EndedAt != "" {
		t.Fatalf("endedAt = %q, want empty: the finish belongs to the fenced owner", job.EndedAt)
	}

	page, pageFound, pageErr := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 0, nil)
	if pageErr != nil {
		t.Fatalf("LoadSessionJobOutputPage: %v", pageErr)
	}
	if pageFound {
		t.Fatalf("found = true (page %+v), want false: the log belongs to a fenced owner", page)
	}
}

// TestLoadSessionJobGetReportsUnavailableWhenOwnerJournalIsCorrupt pins the
// separation of the owner's scan damage from the selected record's own. The
// ancestor holds a forwarded start that reads running, and the owner's journal
// decodes its start but stops at a corrupt finish line. The selected copy is
// intact, yet no journal consulted can say how the job ended: the finish may be
// the very line the owner's scan could not decode. Reporting the forwarded
// running row would assert an end state nothing observed.
//
// Three guards keep this narrow: a forwarded terminal observation is still
// served, output paging is independent of the verdict because the bytes that
// landed stay readable, and the owner's own decoded finish is served as usual.
func TestLoadSessionJobGetReportsUnavailableWhenOwnerJournalIsCorrupt(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 15, 0, 0, 0, time.UTC)
	ended := started.Add(15 * time.Second)
	exit := 4

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's start decodes; the finish line cannot.
	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`","status":"completed"`+"\n",
	)

	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create owner log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte("landed bytes"), 0o644); err != nil {
		t.Fatalf("write owner log: %v", err)
	}

	_, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if found {
		t.Fatal("found = true, want unavailable: the owner's corrupt history left the end unresolved")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %v, want a wire error: the job exists, its outcome does not decode", err)
	}
	if wireErr.Code != appwire.CodeUnavailable {
		t.Fatalf("error code = %d, want %d (unavailable)", wireErr.Code, appwire.CodeUnavailable)
	}

	// Output paging does not consult the status verdict.
	page, pageFound, pageErr := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 0, nil)
	if pageErr != nil || !pageFound {
		t.Fatalf("LoadSessionJobOutputPage: found=%v err=%v, want the readable output", pageFound, pageErr)
	}
	if !strings.Contains(page.Data, "landed bytes") {
		t.Fatalf("page data = %q, want the bytes that did land", page.Data)
	}

	// The ancestor's own terminal observation settles the job on its own: the
	// owner's damage may not hide a finish that was already forwarded.
	ancestorStore = openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCommandExitedNonzero, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_fwd",
	})
	closeJobJournal(t, ancestorStore)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil || !found {
		t.Fatalf("forwarded finish: found=%v err=%v, want the settled record", found, err)
	}
	if job.Status != string(jobstore.StatusCommandExitedNonzero) {
		t.Fatalf("status = %q, want %q from the forwarded finish", job.Status, jobstore.StatusCommandExitedNonzero)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d from the forwarded finish", job.ExitCode, exit)
	}
}

// TestLoadSessionJobGetReportsUnavailableWhenOwnerJournalHasNoDecodableRecord
// covers the other shape of the same damage: the owner's journal is corrupt
// from its first line, so its scan produced no record at all. The absence of a
// decoded row is not evidence that the journal holds nothing — the damage
// itself is the answer, and the forwarded running copy cannot state the end
// either.
func TestLoadSessionJobGetReportsUnavailableWhenOwnerJournalHasNoDecodableRecord(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 16, 0, 0, 0, time.UTC)

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	writeJobJournalLines(t, jobsDir(stateDir, ownerSession),
		`{"kind":"job_started","seq":1,"job_id":"`+jobID+`","type":"shell"`+"\n",
	)

	_, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if found {
		t.Fatal("found = true, want unavailable: the owner's journal is unreadable")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
		t.Fatalf("error = %v, want wire code %d", err, appwire.CodeUnavailable)
	}
}

// TestLoadSessionJobOutputPageServesOwnerLogDespiteContradictoryTerminalTotal
// pins which log a terminal byte count describes. The selected record claims an
// owner the job ID contradicts and a byte total from that other job's log; the
// read deliberately discards its explicit path and serves the default log under
// the validated owner. The total check must follow the log being read: enforcing
// the discarded record's count would reject bytes that are this job's own.
func TestLoadSessionJobOutputPageServesOwnerLogDespiteContradictoryTerminalTotal(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 17, 0, 0, 0, time.UTC)
	ended := started.Add(9 * time.Second)
	foreignPath := filepath.Join(t.TempDir(), "foreign.log")

	// The ancestor's row names itself as owner, which the job ID contradicts,
	// carries the foreign log's explicit path, and finishes with that log's
	// byte count.
	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		StartedAt: &started, OutputPath: foreignPath,
	})
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, OutputBytes: 999, EndedAt: &ended, TerminalGen: "gen_foreign",
	})
	closeJobJournal(t, ancestorStore)

	// The owner's default log, which is this job's own output.
	const ownerOutput = "owner output"
	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create owner log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte(ownerOutput), 0o644); err != nil {
		t.Fatalf("write owner log: %v", err)
	}

	page, found, err := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 0, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobOutputPage: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner's default log")
	}
	if page.Data != ownerOutput || page.TotalBytes != int64(len(ownerOutput)) {
		t.Fatalf("page = %+v, want %q at %d bytes: a contradicting record's total describes a log this read never opens",
			page, ownerOutput, len(ownerOutput))
	}
}

// TestLoadSessionJobGetPrefersRowThatEstablishesStateOnAuthorityTie pins the
// authority tie between two rows that are both non-authoritative. The ancestor
// holds only a notification, which folds a row for the job because the job was
// NAMED, not because anyone said what it did. The owner's journal holds a
// contradictory start — so neither row is authoritative — and the only decoded
// finish. Between two equally unauthoritative rows the settled one answers:
// keeping the earlier statusless row would discard the only statement of how
// the job ended.
func TestLoadSessionJobGetPrefersRowThatEstablishesStateOnAuthorityTie(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 18, 0, 0, 0, time.UTC)
	ended := started.Add(21 * time.Second)
	exit := 8

	// The ancestor's journal names the job only through a notification.
	writeJobJournalLines(t, jobsDir(stateDir, ancestorSession),
		`{"kind":"job_notification_pending","seq":1,"ts":"`+started.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","owner_session_id":"`+ownerSession+`"}`+"\n",
	)

	// The owner's journal holds a start claiming the ANCESTOR as owner, which
	// the job ID contradicts, and the decoded finish.
	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_owner",
	})
	closeJobJournal(t, ownerStore)

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, nil)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the owner journal's decoded finish")
	}
	if job.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q: a statusless notification states nothing, and the owner's finish is the only settled row",
			job.Status, jobstore.StatusCompleted)
	}
	if job.ExitCode == nil || *job.ExitCode != exit {
		t.Fatalf("exitCode = %v, want %d from the owner journal's finish", job.ExitCode, exit)
	}
	if job.OwnerSessionID != ownerSession {
		t.Fatalf("ownerSessionID = %q, want the encoded owner %q", job.OwnerSessionID, ownerSession)
	}
}

// TestLoadSessionJobGetConsultsTheFenceCallback pins the callback half of
// the deletion fence. A hub's in-memory deletion store knows about a deletion
// that has not yet left a tombstone on disk, so the reader takes the answer
// from the caller as well as from the durable marker.
func TestLoadSessionJobGetConsultsTheFenceCallback(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ancestorSession := identifier.MustNewSessionID()
	ownerSession := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(ownerSession)
	started := time.Date(2026, 11, 19, 20, 0, 0, 0, time.UTC)
	ended := started.Add(11 * time.Second)
	exit := 2

	ancestorStore := openJobJournal(t, jobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	ownerStore := openJobJournal(t, jobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID,
		Status: jobstore.StatusCompleted, ExitCode: &exit, EndedAt: &ended, TerminalGen: "gen_owner",
	})
	closeJobJournal(t, ownerStore)

	ownerLogDir := filepath.Join(jobsDir(stateDir, ownerSession), "jobs")
	if err := os.MkdirAll(ownerLogDir, 0o755); err != nil {
		t.Fatalf("create owner log dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ownerLogDir, jobID+".log"), []byte("fenced bytes"), 0o644); err != nil {
		t.Fatalf("write owner log: %v", err)
	}

	// No tombstone on disk: only the callback knows the owner is going away.
	var consulted []string
	fence := func(sessionID string) bool {
		consulted = append(consulted, sessionID)
		return sessionID == ownerSession
	}

	job, found, err := LoadSessionJobGet(stateDir, ancestorSession, jobID, fence)
	if err != nil {
		t.Fatalf("LoadSessionJobGet: %v", err)
	}
	if !found {
		t.Fatal("found = false, want the ancestor's forwarded copy")
	}
	if job.Status != string(jobstore.StatusRunning) {
		t.Fatalf("status = %q, want %q: a callback-fenced owner's journal is not this read's to open",
			job.Status, jobstore.StatusRunning)
	}
	if !slices.Contains(consulted, ownerSession) {
		t.Fatalf("fence consulted %v, want the resolved owner %q", consulted, ownerSession)
	}

	page, pageFound, pageErr := LoadSessionJobOutputPage(stateDir, ancestorSession, jobID, nil, 0, fence)
	if pageErr != nil {
		t.Fatalf("LoadSessionJobOutputPage: %v", pageErr)
	}
	if pageFound {
		t.Fatalf("found = true (page %+v), want false: the log belongs to a fenced owner", page)
	}
}

// TestLiveWatchStatuses_StructuredFields pins the structured projection for
// each trigger kind. It installs one real watch per case through the same
// configureWatch path job_watch uses, then compares the rows formatWatchStatuses
// projects from the manager's visible snapshots against the fields read straight
// off the config.
func TestLiveWatchStatuses_StructuredFields(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		install func(t *testing.T, jm *jobManager) (string, WatchStatusInfo)
	}{
		{
			name: "one-shot timer",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Source: "self", Target: watch.Caller,
					AfterSeconds: 600, Note: "wake me",
				})
				if err != nil {
					t.Fatalf("configure one-shot timer: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source: "self",
					Target: watch.Caller,
					Note:   "wake me",
					Cadence: []WatchCadenceInfo{{
						Kind: "after", Seconds: 600,
						DerivedNextFireAt: agenttest.ClockStart().Add(600 * time.Second).UTC().Format(time.RFC3339Nano),
					}},
					Active:     true,
					Deliveries: 0,
				}
			},
		},
		{
			name: "repeating timer",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Source: "self", Target: watch.Caller,
					RepeatSeconds: 300,
				})
				if err != nil {
					t.Fatalf("configure repeating timer: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source: "self",
					Target: watch.Caller,
					Cadence: []WatchCadenceInfo{{
						Kind: "every", Seconds: 300,
						DerivedNextFireAt: agenttest.ClockStart().Add(300 * time.Second).UTC().Format(time.RFC3339Nano),
					}},
					Active: true,
				}
			},
		},
		{
			name: "output match",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				rec, _ := jm.createShell(createShellOpts{Command: "x"})
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Target: rec.JobID, OutputMatch: "ready", Note: "deploy gate",
				})
				if err != nil {
					t.Fatalf("configure output match: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source:      rec.JobID,
					Target:      rec.JobID,
					Note:        "deploy gate",
					Cadence:     []WatchCadenceInfo{{Kind: "output"}},
					OutputMatch: "ready",
					Active:      true,
				}
			},
		},
		{
			name: "event watch",
			install: func(t *testing.T, jm *jobManager) (string, WatchStatusInfo) {
				res, err := jm.configureWatch(watch.Request{
					Operation: "create", Source: "self", Target: watch.Caller,
					Events: []string{"communicate", "assistant.tool", "communicate"},
				})
				if err != nil {
					t.Fatalf("configure event watch: %v", err)
				}
				return res.WatchID, WatchStatusInfo{
					Source:  "self",
					Target:  watch.Caller,
					Cadence: []WatchCadenceInfo{{Kind: "events"}},
					Events:  []string{"assistant.tool", "communicate"},
					Active:  true,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			watchID, want := tc.install(t, jm)
			want.ID = watchID
			want.CreatedAt = agenttest.ClockStart().UTC().Format(time.RFC3339Nano)

			got := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
			if len(got) != 1 {
				t.Fatalf("live watch statuses = %+v, want exactly one row", got)
			}
			if !reflect.DeepEqual(got[0], want) {
				t.Fatalf("live watch statuses[0] = %+v, want %+v", got[0], want)
			}
			// A caller owns its result slices, even when the event names in the
			// frozen snapshot come directly from the installed trigger.
			clear(got[0].Events)
			clear(got[0].Cadence)
			if again := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID)); !reflect.DeepEqual(again, []WatchStatusInfo{want}) {
				t.Fatalf("caller mutation reached the next status projection: %+v", again)
			}
		})
	}
}

// TestWatchConditionSummaryAndListUnchanged proves the structured projection
// left job_list's model-facing output alone: watchConditionSummary still
// renders the exact same prose, and liveWatchSummaries still returns the same
// five fields with the same values.
func TestWatchConditionSummaryAndListUnchanged(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  *watchConfig
		want string
	}{
		{"output match with note", &watchConfig{outputMatch: "ready", note: "why I care"}, "output_match: ready; note: why I care"},
		{"one-shot timer", &watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000}, "after_seconds: 600"},
		{"repeating timer", &watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "n"}, "repeat_seconds: 300; note: n"},
		{"progress interval", &watchConfig{progressIntervalMS: 300000}, "progress_interval_ms: 300000"},
		{"event watch", &watchConfig{events: []string{"assistant.tool"}}, "events: [assistant.tool]"},
		{"wildcard events", &watchConfig{wildcardEvents: true}, "events: [*]"},
	} {
		if got := watchConditionSummary(tc.cfg); got != tc.want {
			t.Errorf("watchConditionSummary(%s) = %q, want %q", tc.name, got, tc.want)
		}
	}

	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	})
	if err != nil {
		t.Fatalf("configure timer: %v", err)
	}
	live := jm.liveWatchSummaries()
	wantEntry := watch.Summary{
		ID:         res.WatchID,
		Source:     "self",
		Condition:  "after_seconds: 600; note: wake me",
		Deliveries: 0,
		CreatedAt:  agenttest.ClockStart().UTC().Format(time.RFC3339Nano),
	}
	if len(live) != 1 || live[0] != wantEntry {
		t.Fatalf("liveWatchSummaries = %+v, want [%+v]", live, wantEntry)
	}
}

// TestSessionDetailedStatusProjectsWatches proves DetailedStatus.Watches is
// populated from the session's live watches for both a timer and an output
// watch, with the structured cadence the wire projection consumes.
func TestSessionDetailedStatusProjectsWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if _, err := s.jobManager.configureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	}); err != nil {
		t.Fatalf("install timer watch: %v", err)
	}
	rec, err := s.jobManager.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := s.jobManager.configureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	ds := s.DetailedStatus()
	if len(ds.Watches) != 2 {
		t.Fatalf("DetailedStatus.Watches = %+v, want 2 rows", ds.Watches)
	}
	bySource := map[string]WatchStatusInfo{}
	for _, w := range ds.Watches {
		bySource[w.Source] = w
	}
	timer, ok := bySource["self"]
	if !ok {
		t.Fatalf("timer watch missing from %+v", ds.Watches)
	}
	// A clock cadence now also carries its derived next-fire instant, so this
	// checks the interval fields and that the instant is present rather than a
	// DeepEqual against the pre-derivation shape.
	timerCadence := timer.Cadence
	if timer.Note != "wake me" || len(timerCadence) != 1 || timerCadence[0].Kind != "after" ||
		timerCadence[0].Seconds != 600 || timerCadence[0].DerivedNextFireAt == "" || !timer.Active {
		t.Fatalf("timer watch = %+v, want note/cadence/active", timer)
	}
	output, ok := bySource[rec.JobID]
	if !ok {
		t.Fatalf("output watch missing from %+v", ds.Watches)
	}
	if output.OutputMatch != "ready" || !reflect.DeepEqual(output.Cadence, []WatchCadenceInfo{{Kind: "output"}}) || !output.Active {
		t.Fatalf("output watch = %+v, want output_match/cadence/active", output)
	}
}

// TestSessionDetailedStatusOrdersWatches pins the order of the projected rows.
// The projection walks the live-watch map, so without an explicit order two
// snapshots of unchanged state can differ run to run: the wire output is
// unstable and a consumer rebuilding its rows sees churn where nothing changed.
// Every other projection of these rows orders them by (source, id), and this one
// must agree. Enough rows are installed that a map walk cannot plausibly land in
// sorted order by chance.
func TestSessionDetailedStatusOrdersWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	const timers = 8
	for i := range timers {
		if _, err := s.jobManager.configureWatch(watch.Request{
			Operation: "create", Source: "self", Target: watch.Caller,
			AfterSeconds: 600, Note: "wake me",
		}); err != nil {
			t.Fatalf("install timer watch %d: %v", i, err)
		}
	}
	// A job-sourced row too, so the assertion exercises both legs of the
	// (source, id) order rather than only the id leg.
	rec, err := s.jobManager.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := s.jobManager.configureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	const want = timers + 1
	ds := s.DetailedStatus()
	if len(ds.Watches) != want {
		t.Fatalf("DetailedStatus.Watches = %+v, want %d rows", ds.Watches, want)
	}
	for i := 1; i < len(ds.Watches); i++ {
		prev, cur := ds.Watches[i-1], ds.Watches[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("DetailedStatus.Watches row %d is out of order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, ds.Watches)
		}
	}
}

// installOutputWatchForDeliveryTimes installs a real output-match watch through
// the same configureWatch path job_watch uses and returns its id, target, and a
// feeder that drives exactly one real delivery per call. The watch carries no
// send, so each match counts a model-facing delivery through the notification
// rail and never settles a frame.
func installOutputWatchForDeliveryTimes(t *testing.T, jm *jobManager) (string, string, func()) {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	res, err := jm.configureWatch(watch.Request{
		Operation: "create", Source: rec.JobID, Target: rec.JobID, OutputMatch: "hit",
	})
	if err != nil {
		t.Fatalf("configureWatch: %v", err)
	}
	if res.WatchID == "" {
		t.Fatal("configureWatch returned no watch id")
	}
	var offset int64
	feed := func() {
		chunk := []byte("hit\n")
		offset += int64(len(chunk))
		jm.feedJobOutputWithProvenance(rec.JobID, chunk, offset, nil)
	}
	return res.WatchID, rec.JobID, feed
}

func watchAccounting(deliveries int, stamps ...time.Time) watch.Accounting {
	var a watch.Accounting
	for range deliveries {
		a.CountDelivery()
	}
	for _, stamp := range stamps {
		a.StampDelivery(stamp)
	}
	return a
}

const watchDeliveryTimeCap = 32

func fullWatchTimeline() watch.Accounting {
	var a watch.Accounting
	for i := range watchDeliveryTimeCap {
		a.CountDelivery()
		a.StampDelivery(agenttest.ClockStart().Add(time.Duration(i) * time.Second))
	}
	return a
}

func checkFrozenWatchTimeline(t *testing.T, jm *jobManager, snapshot *watch.Snapshot) {
	t.Helper()
	jm.mu.Lock()
	live := jm.watches.Get(watchKey{Target: "job_one"})
	jm.countWatchDeliveryLocked(live)
	jm.mu.Unlock()
	liveSnapshot, _ := jm.observeWatchByID(snapshot.ID)
	if liveSnapshot == nil {
		t.Fatalf("live watch %s is no longer installed after delivery", snapshot.ID)
	}
	count := liveSnapshot.Accounting.Deliveries()
	if count != watchDeliveryTimeCap+1 || snapshot.Accounting.Deliveries() != watchDeliveryTimeCap {
		t.Fatalf("after delivery: live count = %d, snapshot count = %d", count, snapshot.Accounting.Deliveries())
	}
	times := snapshot.Accounting.DeliveryTimes()
	if len(times) != watchDeliveryTimeCap || times[0] != agenttest.ClockStart().Format(time.RFC3339Nano) {
		t.Fatalf("snapshot timeline after live overwrite = %v", times)
	}
}

// TestWatchDeliveryTimesRingCapsOldestFirst installs a real output-match watch
// and drives more deliveries than the ring holds, stepping the job manager
// clock once per delivery. After every delivery the count and the ring must
// have advanced together; once the ring is full it keeps exactly
// watchDeliveryTimeCap instants, drops the oldest, and projects them
// oldest-first while the delivery count still reports every delivery.
func TestWatchDeliveryTimesRingCapsOldestFirst(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var seq atomic.Int64
	jm.now = func() time.Time { return agenttest.ClockStart().Add(time.Duration(seq.Load()) * time.Second) }

	watchID, _, feed := installOutputWatchForDeliveryTimes(t, jm)

	const dropped = 5
	total := watchDeliveryTimeCap + dropped
	for step := 1; step <= total; step++ {
		seq.Store(int64(step))
		feed()

		live, _ := jm.observeWatchByID(watchID)
		if live == nil {
			t.Fatalf("watch %s left the live set after delivery %d", watchID, step)
		}
		deliveries := live.Accounting.Deliveries()
		ring := live.Accounting.DeliveryTimes()
		if deliveries != step {
			t.Fatalf("after delivery %d: deliveries = %d, want the count to track every delivery", step, deliveries)
		}
		if want := min(step, watchDeliveryTimeCap); len(ring) != want {
			t.Fatalf("after delivery %d: deliveryTimes holds %d instants, want %d", step, len(ring), want)
		}
		newest := ring[len(ring)-1]
		if want := agenttest.ClockStart().Add(time.Duration(step) * time.Second).Format(time.RFC3339Nano); newest != want {
			t.Fatalf("after delivery %d: newest instant = %s, want the job manager clock's %s", step, newest, want)
		}
	}

	statuses := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
	if len(statuses) != 1 {
		t.Fatalf("live watch statuses = %+v, want exactly the one live watch", statuses)
	}
	if statuses[0].Deliveries != total {
		t.Fatalf("Deliveries = %d, want %d", statuses[0].Deliveries, total)
	}
	got := statuses[0].DeliveryTimes
	if len(got) != watchDeliveryTimeCap {
		t.Fatalf("DeliveryTimes holds %d instants, want the %d-instant cap", len(got), watchDeliveryTimeCap)
	}
	prev := time.Time{}
	for i, stamp := range got {
		want := agenttest.ClockStart().Add(time.Duration(dropped+i+1) * time.Second).Format(time.RFC3339Nano)
		if stamp != want {
			t.Fatalf("DeliveryTimes[%d] = %q, want %q (oldest-first, oldest %d dropped)", i, stamp, want, dropped)
		}
		parsed, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			t.Fatalf("DeliveryTimes[%d] = %q is not RFC3339Nano: %v", i, stamp, err)
		}
		if i > 0 && parsed.Before(prev) {
			t.Fatalf("DeliveryTimes[%d] = %s moved backwards from %s", i, parsed, prev)
		}
		prev = parsed
	}
}

// TestWatchDeliveryTimesStampFromTheJobManagerClock pins the instant source:
// a delivery is stamped with jm.now() at delivery time, not with the config's
// createdAt, and an empty ring projects as nil so the wire field stays omitted.
func TestWatchDeliveryTimesStampFromTheJobManagerClock(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	watchID, _, feed := installOutputWatchForDeliveryTimes(t, jm)

	installed, _ := jm.observeWatchByID(watchID)
	if installed == nil {
		t.Fatalf("watch %s is not installed", watchID)
	}
	before := installed.Accounting.DeliveryTimes()
	createdAt := installed.CreatedAt
	if before != nil {
		t.Fatalf("a watch with no deliveries projects %#v, want nil", before)
	}

	deliveredAt := agenttest.ClockStart().Add(90 * time.Second)
	jm.now = func() time.Time { return deliveredAt }
	feed()

	statuses := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
	if len(statuses) != 1 {
		t.Fatalf("live watch statuses = %+v, want one row", statuses)
	}
	want := []string{deliveredAt.UTC().Format(time.RFC3339Nano)}
	if !reflect.DeepEqual(statuses[0].DeliveryTimes, want) {
		t.Fatalf("DeliveryTimes = %#v, want %#v", statuses[0].DeliveryTimes, want)
	}
	if statuses[0].CreatedAt == want[0] || !createdAt.Equal(agenttest.ClockStart()) {
		t.Fatalf("createdAt = %s, want the distinct install time %s (a delivery must not re-stamp it)", statuses[0].CreatedAt, agenttest.ClockStart())
	}
}

// TestFormatWatchStatusesIsPureAndOrdersRows exercises the extracted formatter
// directly: it is a free function over configs, so it runs with no manager and no
// lock, and it must render each instant as the same RFC3339Nano string the live
// projection always did. The input arrives in reverse (source, id) order so the
// assertion pins that the ordering comes from the formatter and not from the
// caller that collected the configs.
func TestFormatWatchStatusesIsPureAndOrdersRows(t *testing.T) {
	t.Parallel()
	created := time.Date(2024, 5, 6, 7, 8, 9, 123456789, time.UTC)
	firstFire := created.Add(90 * time.Second)
	secondFire := created.Add(2 * time.Minute)

	jobWatch := watch.Snapshot{
		ID: "watch_a", Source: "job_1", Target: "job_1",
		OutputMatch: "ready", CreatedAt: created,
	}
	timerWatch := watch.Snapshot{
		ID: "watch_b", Source: "self", Target: watch.Caller,
		Timer: true, TimerSeconds: 300, ProgressIntervalMS: 300000,
		CreatedAt: created, Accounting: watchAccounting(2, firstFire, secondFire),
	}

	got := formatWatchStatuses([]watch.Snapshot{timerWatch, jobWatch})
	want := []WatchStatusInfo{
		{
			ID: "watch_a", Source: "job_1", Target: "job_1",
			OutputMatch: "ready",
			Cadence:     []WatchCadenceInfo{{Kind: "output"}},
			CreatedAt:   "2024-05-06T07:08:09.123456789Z",
			Active:      true,
		},
		{
			ID: "watch_b", Source: "self", Target: watch.Caller,
			Cadence:       []WatchCadenceInfo{{Kind: "every", Seconds: 300, DerivedNextFireAt: "2024-05-06T07:13:09.123456789Z"}},
			Deliveries:    2,
			DeliveryTimes: []string{"2024-05-06T07:09:39.123456789Z", "2024-05-06T07:10:09.123456789Z"},
			CreatedAt:     "2024-05-06T07:08:09.123456789Z",
			Active:        true,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("formatWatchStatuses = %+v, want %+v", got, want)
	}
}

// TestLiveWatchStatusesProjectionMatchesPureFormatter pins both halves of the
// projection: the manager walk (under jm.mu) selects exactly the configs the
// formatter turns into the projection's rows, and the rows come back in
// (source, id) order regardless of the order the collector produced. Repeated
// calls over unchanged state must agree.
func TestLiveWatchStatusesProjectionMatchesPureFormatter(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for i := range 3 {
		if _, err := jm.configureWatch(watch.Request{
			Operation: "create", Source: "self", Target: watch.Caller,
			RepeatSeconds: 300,
		}); err != nil {
			t.Fatalf("install timer watch %d: %v", i, err)
		}
	}
	// One output watch per job: a watch's key is (visible session, target, send,
	// receiver), so a second watch on the same job replaces the first.
	for i := range 2 {
		rec, err := jm.createShell(createShellOpts{Command: "x"})
		if err != nil {
			t.Fatalf("create shell %d: %v", i, err)
		}
		if _, err := jm.configureWatch(watch.Request{
			Operation: "create", Target: rec.JobID, OutputMatch: "ready",
		}); err != nil {
			t.Fatalf("install output watch %d: %v", i, err)
		}
	}

	cfgs := jm.visibleWatchConfigSnapshots(jm.sessionID)
	if len(cfgs) != 5 {
		t.Fatalf("visibleWatchConfigSnapshots = %d configs, want the 5 installed", len(cfgs))
	}
	// Reverse the walk's order so the formatter, not the collector, owns the
	// order the two must agree on.
	for i, j := 0, len(cfgs)-1; i < j; i, j = i+1, j-1 {
		cfgs[i], cfgs[j] = cfgs[j], cfgs[i]
	}
	want := formatWatchStatuses(cfgs)

	got := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("live watch statuses = %+v, want the pure formatter's %+v", got, want)
	}
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("row %d is out of (source, id) order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, got)
		}
	}
	if again := formatWatchStatuses(jm.visibleWatchConfigSnapshots(jm.sessionID)); !reflect.DeepEqual(again, got) {
		t.Fatalf("live watch statuses are not stable across calls:\n%+v\n%+v", got, again)
	}

	// A manager with no watches keeps the non-nil empty answer the projection's
	// callers rely on to tell "no watches now" from "cannot answer for this
	// session".
	empty := newTestJM(t)
	if rows := formatWatchStatuses(empty.visibleWatchConfigSnapshots(empty.sessionID)); rows == nil || len(rows) != 0 {
		t.Fatalf("live watch statuses for a manager with no watches = %#v, want a non-nil empty slice", rows)
	}
}

// TestLiveWatchSummariesProjectionMatchesPureFormatter pins job_list's
// model-facing projection the same way: liveWatchSummaries must equal
// watch.Summaries over the configs the locked walk selected, in (source, id)
// order, so moving the formatting out of the lock changed nothing observable.
func TestLiveWatchSummariesProjectionMatchesPureFormatter(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Operation: "create", Source: "self", Target: watch.Caller,
		AfterSeconds: 600, Note: "wake me",
	}); err != nil {
		t.Fatalf("install timer watch: %v", err)
	}
	if _, err := jm.configureWatch(watch.Request{
		Operation: "create", Target: rec.JobID, OutputMatch: "ready",
	}); err != nil {
		t.Fatalf("install output watch: %v", err)
	}

	want := watch.Summaries(jm.visibleWatchConfigSnapshots(jm.sessionID))
	got := jm.liveWatchSummaries()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("liveWatchSummaries = %+v, want the pure formatter's %+v", got, want)
	}
	for i := 1; i < len(got); i++ {
		prev, cur := got[i-1], got[i]
		if prev.Source > cur.Source || (prev.Source == cur.Source && prev.ID >= cur.ID) {
			t.Fatalf("row %d is out of (source, id) order: (%q, %q) then (%q, %q) in\n%+v",
				i, prev.Source, prev.ID, cur.Source, cur.ID, got)
		}
	}
}

// TestAppendWatchStatusesByRowKeepsRowKeysAndFormatterOutput pins the hub thread
// list's per-manager fan-out after its formatting moved outside jm.mu: every live
// config is still projected onto its receiver's row when it has one and onto the
// manager's own session's row when it does not, and each row carries what the
// projection always carried.
func TestAppendWatchStatusesByRowKeepsRowKeysAndFormatterOutput(t *testing.T) {
	t.Parallel()
	root := newDescendantWatchSession(t)
	receiver := newDescendantWatchSession(t)
	registerDescendantSession(t, root, receiver)
	jm := root.jobManager
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_own"}, &watchConfig{
		watchID: "watch-own", sourcePublic: "self", target: "job_own",
		createdAt: agenttest.ClockStart(),
	})
	jm.watches.Put(watchKey{Target: "job_receiver", ReceiverSessionID: receiver.ID()}, &watchConfig{
		watchID: "watch-receiver", sourcePublic: "self", target: "job_receiver",
		receiverSessionID: receiver.ID(), createdAt: agenttest.ClockStart(),
	})
	jm.mu.Unlock()

	rows := root.LiveWatchRowsForSessions([]string{root.ID(), receiver.ID()})

	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want exactly the manager's own row and the receiver's", rows)
	}
	for row, wantID := range map[string]string{root.ID(): "watch-own", receiver.ID(): "watch-receiver"} {
		got := rows[row]
		if len(got) != 1 || got[0].ID != wantID {
			t.Fatalf("rows[%q] = %+v, want the single %s watch", row, got, wantID)
		}
		if got[0].Source != "self" || got[0].CreatedAt != agenttest.ClockStart().Format(time.RFC3339Nano) || !got[0].Active {
			t.Fatalf("rows[%q][0] = %+v, want the watch's projected row", row, got[0])
		}
	}
}

// TestWatchProjectionCollectsUnderTheLockAndFormatsWithoutIt pins the seam the
// fix turns on without timing anything. After the collector returns, jm.mu is
// free -- a non-blocking TryLock proves it, and formatting that ran under the
// lock could not leave it free -- and the configs it hands back are private
// copies, not the live configs whose delivery ring the delivery path rewrites in
// place under jm.mu. Formatting therefore runs outside the lock on state the
// delivery path cannot be mutating concurrently.
func TestWatchProjectionCollectsUnderTheLockAndFormatsWithoutIt(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.mu.Lock()
	jm.watches.Put(watchKey{Target: "job_one"}, &watchConfig{
		watchID: "watch-one", sourcePublic: "self", target: "job_one",
		createdAt: agenttest.ClockStart(), accounting: fullWatchTimeline(),
	})
	jm.mu.Unlock()

	cfgs := jm.visibleWatchConfigSnapshots(jm.sessionID)
	if len(cfgs) != 1 {
		t.Fatalf("collector returned %d configs, want the one installed", len(cfgs))
	}
	if !jm.mu.TryLock() {
		t.Fatal("visibleWatchConfigSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	pending := jm.watchStatusSnapshots()
	if len(pending) != 1 || pending[0].row != jm.sessionID {
		t.Fatalf("watchStatusSnapshots = %+v, want the one live watch on the manager's row", pending)
	}
	if !jm.mu.TryLock() {
		t.Fatal("watchStatusSnapshots returned with jm.mu still held: the formatting that follows would run under the lock")
	}
	jm.mu.Unlock()

	checkFrozenWatchTimeline(t, jm, &cfgs[0])
	times := pending[0].cfg.Accounting.DeliveryTimes()
	if pending[0].cfg.Accounting.Deliveries() != watchDeliveryTimeCap || len(times) != watchDeliveryTimeCap || times[0] != agenttest.ClockStart().Format(time.RFC3339Nano) {
		t.Fatalf("watchStatusSnapshots copy = deliveries %d, timeline %v, want the detached %d-entry cap",
			pending[0].cfg.Accounting.Deliveries(), times, watchDeliveryTimeCap)
	}

	rows := formatWatchStatuses(cfgs)
	if len(rows) != 1 || rows[0].ID != "watch-one" || rows[0].Deliveries != watchDeliveryTimeCap || len(rows[0].DeliveryTimes) != watchDeliveryTimeCap {
		t.Fatalf("formatWatchStatuses(collector's copies) = %+v, want the watch's row", rows)
	}
	row := watchStatusInfo(&pending[0].cfg)
	if row.ID != "watch-one" || row.Deliveries != watchDeliveryTimeCap || len(row.DeliveryTimes) != watchDeliveryTimeCap {
		t.Fatalf("watchStatusInfo(watchStatusSnapshots copy) = %+v, want the watch's row", row)
	}
}

// TestCovFormatQuietDuration covers formatQuietDuration.
func TestCovFormatQuietDuration(t *testing.T) {
	t.Parallel()
	if got := formatQuietDuration(10 * time.Minute); got != "10m" {
		t.Fatalf("10m = %q", got)
	}
	if got := formatQuietDuration(10*time.Minute + 29*time.Second); got != "10m" {
		t.Fatalf("floored = %q", got)
	}
	if got := formatQuietDuration(63 * time.Minute); got != "1h3m" {
		t.Fatalf("1h3m = %q", got)
	}
	if got := formatQuietDuration(time.Hour); got != "1h" {
		t.Fatalf("1h = %q", got)
	}
	if got := formatQuietDuration(3*time.Hour + 5*time.Minute); got != "3h5m" {
		t.Fatalf("3h5m = %q", got)
	}
	if got := formatQuietDuration(2 * time.Hour); got != "2h" {
		t.Fatalf("2h = %q", got)
	}
	if got := formatQuietDuration(50 * time.Millisecond); got != "50ms" {
		t.Fatalf("50ms = %q", got)
	}
}

// TestCovWatchSendKeyMatchesWatchKey covers watchSendKeyMatchesWatchKey.
func TestCovWatchSendKeyMatchesWatchKey(t *testing.T) {
	t.Parallel()
	pending := jobstore.WatchSendKey{
		VisibleSessionID:        "sess1",
		WatchTarget:             "job_1",
		ResolvedSendTo:          "caller",
		ResolvedWatchedIdentity: "watched",
	}
	key := watchKey{
		VisibleSessionID: "sess1",
		Target:           "job_1",
		SendTo:           "caller",
	}

	// Exact match.
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("exact match should be true")
	}

	// Mismatched session.
	key.VisibleSessionID = "sess2"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("session mismatch should be false")
	}
	key.VisibleSessionID = "sess1"

	// Mismatched target.
	key.Target = "job_2"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("target mismatch should be false")
	}
	key.Target = "job_1"

	// Empty SendTo → matches.
	key.SendTo = ""
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("empty SendTo should match")
	}

	// runtimeMessageAliasWatched → matches via ResolvedWatchedIdentity.
	pending.ResolvedSendTo = pending.ResolvedWatchedIdentity
	key.SendTo = watch.Watched
	if !watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("watched alias should match")
	}

	// Mismatched SendTo.
	key.SendTo = "other"
	if watchSendKeyMatchesWatchKey(pending, key) {
		t.Fatal("send mismatch should be false")
	}
}

// TestCovWatchConfigReceiverMatchesWatchKey covers watchConfigReceiverMatchesWatchKey.
func TestCovWatchConfigReceiverMatchesWatchKey(t *testing.T) {
	t.Parallel()
	// Nil → false.
	if watchConfigReceiverMatchesWatchKey(nil, watchKey{}) {
		t.Fatal("nil should be false")
	}

	// Empty key receiver → matches.
	cfg := &watchConfig{}
	if !watchConfigReceiverMatchesWatchKey(cfg, watchKey{}) {
		t.Fatal("empty key receiver should match")
	}

	// Matching receiver.
	cfg = &watchConfig{receiverSessionID: "sess1", receiverDelegateID: "dlg_1"}
	key := watchKey{ReceiverSessionID: "sess1", ReceiverDelegateID: "dlg_1"}
	if !watchConfigReceiverMatchesWatchKey(cfg, key) {
		t.Fatal("matching receiver should be true")
	}

	// Mismatched receiver.
	key.ReceiverSessionID = "sess2"
	if watchConfigReceiverMatchesWatchKey(cfg, key) {
		t.Fatal("mismatched receiver should be false")
	}
}

// TestCovAvailableEventKindNames covers availableEventKindNames.
func TestCovAvailableEventKindNames(t *testing.T) {
	t.Parallel()
	names := availableEventKindNames()
	want := []string{"assistant.tool", "communicate", "job.notification"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("event names = %v, want literal vocabulary %v", names, want)
	}
	// Verify it returns a copy.
	names[0] = "modified"
	names2 := availableEventKindNames()
	if names2[0] == "modified" {
		t.Fatal("availableEventKindNames should return a copy")
	}
}

// TestCovLimitWatchText covers delivery.LimitWatchText.
func TestCovLimitWatchText(t *testing.T) {
	t.Parallel()
	// No limit → unchanged.
	if got := delivery.LimitWatchText("hello", 0); got != "hello" {
		t.Fatalf("no limit = %q", got)
	}

	// Within limit → unchanged.
	if got := delivery.LimitWatchText("hello", 10); got != "hello" {
		t.Fatalf("within limit = %q", got)
	}

	// Exceeds limit → truncated with indicator.
	long := strings.Repeat("x", 100)
	got := delivery.LimitWatchText(long, 20)
	if got != "xxxxxxxx\n[truncated]" || len([]rune(got)) != 20 {
		t.Fatalf("20-rune truncation = %q (%d runes), want exact retained prefix and indicator", got, len([]rune(got)))
	}

	// Limit smaller than indicator → hard truncation.
	got = delivery.LimitWatchText(long, 3)
	if got != "xxx" || len([]rune(got)) != 3 {
		t.Fatalf("hard truncation = %q (%d runes), want xxx", got, len([]rune(got)))
	}

	// Multibyte input retains whole runes before the same indicator.
	got = delivery.LimitWatchText("αβγδεζηθικλμνξοπρστυφχψω", 15)
	if got != "αβγ\n[truncated]" || len([]rune(got)) != 15 {
		t.Fatalf("multibyte truncation = %q (%d runes)", got, len([]rune(got)))
	}
}

// TestCovCurrentCausalProvenance covers currentCausalProvenance.
func TestCovCurrentCausalProvenance(t *testing.T) {
	t.Parallel()
	// Nil manager.
	var jm *jobManager
	if got := jm.currentCausalProvenance(); got != nil {
		t.Fatal("nil manager should return nil")
	}

	// Manager with nil provenance source.
	jm = &jobManager{}
	if got := jm.currentCausalProvenance(); got != nil {
		t.Fatal("nil provenance source should return nil")
	}

	source := &provenance.Causal{
		WatchKeys:      []provenance.WatchKey{{WatchID: "watch_1", WatchGeneration: "gen_1"}},
		Chain:          []provenance.Entry{{Kind: "watch", DeliveryID: "delivery_1"}},
		ChainTruncated: true,
	}
	jm.currentProvenance = func() *provenance.Causal { return source }
	got := jm.currentCausalProvenance()
	if !reflect.DeepEqual(got, source) || got == source {
		t.Fatalf("provenance snapshot = %#v, want independent %#v", got, source)
	}
	got.WatchKeys[0].WatchID = "changed"
	got.Chain[0].DeliveryID = "changed"
	if source.WatchKeys[0].WatchID != "watch_1" || source.Chain[0].DeliveryID != "delivery_1" {
		t.Fatalf("mutating snapshot changed source: %#v", source)
	}
}
