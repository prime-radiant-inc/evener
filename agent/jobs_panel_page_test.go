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
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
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
