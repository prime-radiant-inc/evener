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
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
)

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
	dir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	logDir := filepath.Join(jobsDir(dir, sessionID), "jobs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Three 4-byte emoji: a 6-byte window opens 2 bytes into the second one.
	outPath := filepath.Join(logDir, "job_e.log")
	if err := os.WriteFile(outPath, []byte("😀😀😀"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(filepath.Join(jobsDir(dir, sessionID), "jobs.jsonl"))
	if err != nil {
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
	dir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	logDir := filepath.Join(jobsDir(dir, sessionID), "jobs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(filepath.Join(jobsDir(dir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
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
