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
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
)

// Session.JobGet resolves a live session's own job record and projects it into
// the activity-tree job shape, so the web UI can render the untruncated command
// beside the job's output.
func TestSessionJobGetReturnsUntruncatedCommand(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	now := time.Now()
	if err := jm.Store().Append(jobstore.Event{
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
	st := openJobJournal(t, jobmgr.JobsDir(dir, sessionID))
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
	st := openJobJournal(t, jobmgr.JobsDir(dir, sessionID))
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
		journalDir := jobmgr.JobsDir(dir, sessionID)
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
	jm.TestStageRun(&job.Run{Rec: rec})

	_, got, err := jm.RecordForRead(rec.JobID)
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
	t.Cleanup(func() { _ = jm.Close() })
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
	jobsPath := filepath.Join(jobmgr.JobsDir(dir, sessionID), "jobs.jsonl")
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	// Finalization leaves the already-created empty output file readable.
	code := 0
	if err := jm.Finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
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
	if err := os.Remove(jm.OutputPathForJob(rec, rec.JobID)); err != nil {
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
	rec, _ := createTestShell(jm, createShellOpts{Command: "x"})
	output := []byte("hello world output\n")
	if _, err := jm.AppendJobOutput(rec.JobID, runningJobByID(t, jm, rec.JobID).Output, output); err != nil {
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
	logDir := filepath.Join(jobmgr.JobsDir(dir, sessionID), "jobs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(logDir, "job_x.log")
	if err := os.WriteFile(outPath, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.Open(filepath.Join(jobmgr.JobsDir(dir, sessionID), "jobs.jsonl"))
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
	t.Cleanup(func() { _ = jm.Close() })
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		Command: "printf hello", Description: "say hello", StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", Description: "another session's job", StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds ONLY the finish: no start, so no command and
	// no description survive there.
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", Description: "another session's job", StartedAt: &started,
		OutputBytes: 999,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds ONLY the output log this read serves: no job
	// record, so the contradictory forwarded copy wins selection.
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
	logDir = filepath.Join(jobmgr.JobsDir(dir, sessionID), "jobs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.OpenNoSync(filepath.Join(jobmgr.JobsDir(dir, sessionID), "jobs.jsonl"))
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
	rootStore := openJobJournal(t, jobmgr.JobsDir(stateDir, rootSession))
	appendJobEvent(t, rootStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: rootSession,
		StartedAt: &started,
	})
	closeJobJournal(t, rootStore)

	// The owner's journal holds the authoritative lifecycle: the completed
	// status, the end time and the exit code the forwarded copy never got.
	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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
	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
	appendJobEvent(t, ownerStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ownerSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ownerStore)

	askedStore := openJobJournal(t, jobmgr.JobsDir(stateDir, askedSession))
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, sessionID),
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		Command: "rm -rf /tmp/other", StartedAt: &started, OutputPath: foreignPath,
	})
	closeJobJournal(t, ancestorStore)

	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ancestorSession, VisibleToSession: ancestorSession,
		StartedAt: &started, OutputPath: stalePath,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's own default log, which is where this job's bytes actually are.
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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

	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`","status":"completed"`,
	)
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, sessionID), corrupt)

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
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs")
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, sessionID),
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		Command: "make forwarded", StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's journal holds the finish the ancestor never received.
	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	// The owner's start decodes; the finish line cannot.
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
		jobStartedLine(jobID, ownerSession, started)+"\n",
		`{"kind":"job_finished","seq":2,"job_id":"`+jobID+`","status":"completed"`+"\n",
	)

	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
	ancestorStore = openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ownerSession),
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
	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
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
	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
	writeJobJournalLines(t, jobmgr.JobsDir(stateDir, ancestorSession),
		`{"kind":"job_notification_pending","seq":1,"ts":"`+started.Format(time.RFC3339)+
			`","job_id":"`+jobID+`","owner_session_id":"`+ownerSession+`"}`+"\n",
	)

	// The owner's journal holds a start claiming the ANCESTOR as owner, which
	// the job ID contradicts, and the decoded finish.
	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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

	ancestorStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ancestorSession))
	appendJobEvent(t, ancestorStore, jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Status: jobstore.StatusRunning, OwnerSessionID: ownerSession, VisibleToSession: ancestorSession,
		StartedAt: &started,
	})
	closeJobJournal(t, ancestorStore)

	ownerStore := openJobJournal(t, jobmgr.JobsDir(stateDir, ownerSession))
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

	ownerLogDir := filepath.Join(jobmgr.JobsDir(stateDir, ownerSession), "jobs")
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
