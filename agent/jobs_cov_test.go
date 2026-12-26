package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// TestNoteJobActivityTerminalJobGuard covers the terminal-job early-return in
// noteJobActivity: a terminal job in jm.running does not
// update LastActivity or Phase.
func TestNoteJobActivityTerminalJobGuard(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	// Capture the persisted record after finalize.
	recs, err := jm.store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	persisted, ok := recs[rec.JobID]
	if !ok {
		t.Fatalf("job %s not found in store after finalize", rec.JobID)
	}
	prevPhase := persisted.Phase
	prevActivity := persisted.LastActivity
	// After finalize the job is removed from jm.running, so noteJobActivity
	// is a no-op. Verify it does not mutate the persisted record.
	jm.noteJobActivity(rec.JobID, "newphase")
	recs2, err := jm.store.Load()
	if err != nil {
		t.Fatalf("store.Load after note: %v", err)
	}
	after, ok := recs2[rec.JobID]
	if !ok {
		t.Fatalf("job %s disappeared from store after noteJobActivity", rec.JobID)
	}
	if after.Phase != prevPhase {
		t.Fatalf("Phase changed by noteJobActivity on finalized job: got %q, want %q", after.Phase, prevPhase)
	}
	if after.LastActivity != prevActivity {
		t.Fatalf("LastActivity changed by noteJobActivity on finalized job: got %v, want %v", after.LastActivity, prevActivity)
	}
}

// TestReadOutputFromHeadLiveAndStorePaths covers readOutputFromHead
// for both the live-running path and the store-only fallback path.
func TestReadOutputFromHeadLiveAndStorePaths(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("hello world\nsecond line\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Live running path.
	content, total, truncated, err := jm.readOutputFromHead(rec.JobID, 5)
	if err != nil {
		t.Fatalf("readOutputFromHead live: %v", err)
	}
	if content != "hello" {
		t.Fatalf("content = %q, want 'hello'", content)
	}
	if total != int64(len("hello world\nsecond line\n")) {
		t.Fatalf("total = %d, want %d", total, len("hello world\nsecond line\n"))
	}
	if !truncated {
		t.Fatal("should be truncated")
	}

	// Store-only path after finalize.
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	content, total, truncated, err = jm.readOutputFromHead(rec.JobID, 100)
	if err != nil {
		t.Fatalf("readOutputFromHead store: %v", err)
	}
	if content != "hello world\nsecond line\n" {
		t.Fatalf("content = %q", content)
	}
	if truncated {
		t.Fatal("should not be truncated when reading full content")
	}
	if total != int64(len("hello world\nsecond line\n")) {
		t.Fatalf("total = %d, want %d", total, len("hello world\nsecond line\n"))
	}

	// Not found.
	_, _, _, err = jm.readOutputFromHead("job_missing", 100)
	if err == nil {
		t.Fatal("missing job should error")
	}
}

// TestReadOutputFromHeadStorePathStatsError covers the error path when the output
// file stats fail for a store-only job.
func TestReadOutputFromHeadStorePathStatsError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, []byte("data\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	// Delete the output file to trigger a stats error.
	recs, _ := jm.store.Load()
	r := recs[rec.JobID]
	outputPath := jm.outputPathForJob(r, rec.JobID)
	_ = os.Remove(outputPath)
	_, _, _, err := jm.readOutputFromHead(rec.JobID, 100)
	if err == nil {
		t.Fatal("missing output file should error")
	}
}

// TestReadOutputHeadTailReportsBytesDroppedByTheRetentionCap covers the dropped
// byte count the terminal excerpt reports: the same pruned count reads back from
// the live store and from the closed file, and an unpruned job reports none.
func TestReadOutputHeadTailReportsBytesDroppedByTheRetentionCap(t *testing.T) {
	t.Parallel()
	const retentionCap = 64
	jm := newTestJM(t)
	jm.createOutput = func(path string, _ int64) (*jobstore.OutputStore, error) {
		return jobstore.CreateOutputNoSync(path, retentionCap)
	}
	pruned, err := jm.createShell(createShellOpts{Command: "pruned"})
	if err != nil {
		t.Fatalf("create pruned job: %v", err)
	}
	unpruned, err := jm.createShell(createShellOpts{Command: "unpruned"})
	if err != nil {
		t.Fatalf("create unpruned job: %v", err)
	}
	payload := strings.Repeat("discard-", 24) + "retained\n"
	if _, err := jm.appendJobOutput(pruned.JobID, jm.running[pruned.JobID].output, []byte(payload)); err != nil {
		t.Fatalf("append pruned payload: %v", err)
	}
	if _, err := jm.appendJobOutput(unpruned.JobID, jm.running[unpruned.JobID].output, []byte("short\n")); err != nil {
		t.Fatalf("append unpruned payload: %v", err)
	}
	read := func(jobID string) jobOutputExcerptParts {
		t.Helper()
		parts, err := jm.readOutputHeadTail(jobID, retentionCap, retentionCap, retentionCap)
		if err != nil {
			t.Fatalf("readOutputHeadTail(%s): %v", jobID, err)
		}
		return parts
	}

	live := read(pruned.JobID)
	if live.retainedStart <= 0 || live.retainedStart >= int64(len(payload)) || live.totalBytes != int64(len(payload)) {
		t.Fatalf("live parts = %+v, want a positive dropped count inside %d total bytes", live, len(payload))
	}
	code := 0
	for _, id := range []string{pruned.JobID, unpruned.JobID} {
		if err := jm.finalize(id, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
			t.Fatalf("finalize %s: %v", id, err)
		}
	}
	if closed := read(pruned.JobID); closed.retainedStart != live.retainedStart || closed.totalBytes != live.totalBytes {
		t.Fatalf("closed parts = %+v, want the live retainedStart %d and total %d", closed, live.retainedStart, live.totalBytes)
	}
	if closed := read(unpruned.JobID); closed.retainedStart != 0 {
		t.Fatalf("unpruned closed parts = %+v, want no dropped bytes", closed)
	}
}

// TestReadOutputWindowLivePath covers readOutputWindow
// for the live-running path.
func TestReadOutputWindowLivePath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := []byte("line one\nline two\nline three\n")
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, output); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Live running path — read tail (beforeBytes <= 0 reads tail).
	win, _, found, err := jm.readOutputPage(rec.JobID, nil, 100)
	if err != nil || !found {
		t.Fatalf("readOutputWindow live: %v", err)
	}
	if win.TotalBytes != int64(len(output)) {
		t.Fatalf("total = %d, want %d", win.TotalBytes, len(output))
	}
	if !strings.Contains(string(win.Content), "line three") {
		t.Fatalf("content = %q, want last line", win.Content)
	}
}

// TestReadOutputWindowStorePath covers the store-only fallback path of
// readOutputWindow for a finalized job.
func TestReadOutputWindowStorePath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	rec, _ := jm.createShell(createShellOpts{Command: "x"})
	output := []byte("stored line one\nstored line two\n")
	if _, err := jm.appendJobOutput(rec.JobID, jm.running[rec.JobID].output, output); err != nil {
		t.Fatalf("append: %v", err)
	}
	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	win, _, found, err := jm.readOutputPage(rec.JobID, nil, 100)
	if err != nil || !found {
		t.Fatalf("readOutputWindow store: %v", err)
	}
	if !strings.Contains(string(win.Content), "stored line two") {
		t.Fatalf("content = %q", win.Content)
	}
	if win.TotalBytes != int64(len(output)) {
		t.Fatalf("total = %d, want %d", win.TotalBytes, len(output))
	}
}

// TestReadOutputWindowNotFound covers the not-found error path.
func TestReadOutputWindowNotFound(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	_, _, found, err := jm.readOutputPage("job_missing", nil, 100)
	if err != nil || found {
		t.Fatalf("missing job found=%v err=%v, want false nil", found, err)
	}
}

// TestValidateStructuredResultSchemaValidation covers validateStructuredResult
// with a conforming value and a value missing a required field.
func TestValidateStructuredResultSchemaValidation(t *testing.T) {
	t.Parallel()
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"required_field": map[string]any{"type": "string"}},
		"required":   []string{"required_field"},
	}
	if err := validateStructuredResult(map[string]any{"required_field": "ok"}, schema); err != nil {
		t.Fatalf("conforming value failed validation: %v", err)
	}
	if err := validateStructuredResult(map[string]any{"wrong": "value"}, schema); err == nil {
		t.Fatal("non-conforming value should fail validation")
	}
}

// TestReadClosedJobOutputChecksTheRecordTotal covers the record-total check: a
// terminal record that disagrees is refused, a matching one reads, and a
// running record skips the check.
func TestReadClosedJobOutputChecksTheRecordTotal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "test.log")
	if err := os.WriteFile(logPath, []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 999}
	_, _, _, err := readClosedJobOutput(logPath, rec, 1024, false)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched OutputBytes: err = %v, want mismatch message", err)
	}
	rec.OutputBytes = int64(len("hello world\n"))
	if _, total, _, err := readClosedJobOutput(logPath, rec, 1024, false); err != nil || total != rec.OutputBytes {
		t.Fatalf("matching record: total %d, %v", total, err)
	}
	running := &jobstore.JobRecord{Status: jobstore.StatusRunning, OutputBytes: 999}
	if _, _, _, err := readClosedJobOutput(logPath, running, 1024, false); err != nil {
		t.Fatalf("non-terminal record should skip the total check: %v", err)
	}
}
