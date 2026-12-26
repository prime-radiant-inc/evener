package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
)

// ---------------------------------------------------------------------------
// stableShellNotificationExcerpt
// ---------------------------------------------------------------------------

func TestStableShellNotificationExcerpt_NilRecord(t *testing.T) {
	t.Parallel()
	got := stableShellNotificationExcerpt("/some/store/jobs.jsonl", nil)
	if got.text != "" || got.complete {
		t.Fatalf("expected empty excerpt for nil record, got %#v", got)
	}
}

func TestStableShellNotificationExcerpt_NonTerminalRecord(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "j1", Status: jobstore.StatusRunning}
	got := stableShellNotificationExcerpt("/some/store/jobs.jsonl", rec)
	if got.text != "" || got.complete {
		t.Fatalf("expected empty excerpt for non-terminal record, got %#v", got)
	}
}

func TestStableShellNotificationExcerptWithReadTranscript_OutputPathError(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  "/nonexistent/path/output.log",
		OutputBytes: 0,
	}
	got := stableShellNotificationExcerptWithReadTranscript("/some/store/jobs.jsonl", rec, transcriptReaderAbsent)
	// readClosedJobOutput fails to open the nonexistent path.
	if got.text != "" {
		t.Fatalf("expected empty excerpt for stat error, got %#v", got)
	}
}

func TestStableShellNotificationExcerptWithReadTranscript_OutputBytesMismatch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte("hello world"), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: 999, // mismatch with actual file size
	}
	got := stableShellNotificationExcerptWithReadTranscript("/some/store/jobs.jsonl", rec, transcriptReaderAbsent)
	if got.text != "" {
		t.Fatalf("expected empty excerpt for bytes mismatch, got %#v", got)
	}
}

func TestStableShellNotificationExcerptWithReadTranscript_ValidOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := "line one\nline two\nline three\n"
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
	}
	got := stableShellNotificationExcerptWithReadTranscript("/some/store/jobs.jsonl", rec, transcriptReaderAbsent)
	if got.text == "" {
		t.Fatalf("expected non-empty excerpt, got %#v", got)
	}
	if !got.complete {
		t.Fatal("expected complete excerpt")
	}
}

func TestStableShellNotificationExcerptWithReadTranscript_EmptyOutputFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte{}, 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: 0,
	}
	got := stableShellNotificationExcerptWithReadTranscript("/some/store/jobs.jsonl", rec, transcriptReaderAbsent)
	if got.text != "" {
		t.Fatalf("expected empty excerpt for empty file, got %#v", got)
	}
}

func TestStableShellNotificationExcerptWithReadTranscript_DefaultPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	jobsDir := filepath.Join(dir, "jobs")
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		t.Fatalf("mkdir jobs: %v", err)
	}
	content := "some output\n"
	outputPath := filepath.Join(jobsDir, "job-shell.log")
	if err := os.WriteFile(outputPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	// No OutputPath set: the function derives it from storePath + jobs/<JobID>.log
	storePath := filepath.Join(dir, "jobs.jsonl")
	rec := &jobstore.JobRecord{
		JobID:       "job-shell",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputBytes: int64(len(content)),
	}
	got := stableShellNotificationExcerptWithReadTranscript(storePath, rec, transcriptReaderAbsent)
	if got.text == "" {
		t.Fatalf("expected non-empty excerpt from default path, got %#v", got)
	}
}

func TestStableShellNotificationExcerpt_TruncatedOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Create output larger than terminalExcerptBytes.
	content := make([]byte, terminalExcerptBytes+100)
	for i := range content {
		content[i] = 'x'
	}
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, content, 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
	}
	got := stableShellNotificationExcerpt("/some/store/jobs.jsonl", rec)
	if got.text == "" {
		t.Fatalf("expected non-empty excerpt, got %#v", got)
	}
	if got.complete {
		t.Fatal("expected incomplete (truncated) excerpt")
	}
	if !contains(got.text, "[excerpt truncated]") {
		t.Fatalf("expected truncated marker, got %q", got.text)
	}
}

// ---------------------------------------------------------------------------
// stableShellAttentionContent
// ---------------------------------------------------------------------------

func TestStableShellAttentionContent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := "completed output\n"
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
	}
	desc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"read_transcript"},
	}
	got := stableShellAttentionContent("/store/jobs.jsonl", desc, rec)
	if got == "" {
		t.Fatal("expected non-empty content")
	}

	largeContent := "HEAD_MARKER_" + string(make([]byte, 8000)) + "_TAIL_MARKER"
	largePath := filepath.Join(dir, "large.log")
	if err := os.WriteFile(largePath, []byte(largeContent), 0o644); err != nil {
		t.Fatalf("write large output: %v", err)
	}
	largeRec := &jobstore.JobRecord{
		JobID:       "j2",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  largePath,
		OutputBytes: int64(len(largeContent)),
	}
	largeGot := stableShellAttentionContent("/store/jobs.jsonl", desc, largeRec)
	if !contains(largeGot, "HEAD_MARKER_") || !contains(largeGot, "_TAIL_MARKER") {
		t.Fatalf("expected head and tail markers in large stable shell attention, got %q", largeGot)
	}
	if !contains(largeGot, `read_transcript(transcript_ref="job:j2", offset_bytes=2048)`) {
		t.Fatalf("expected offset_bytes=2048 continuation in large stable shell attention, got %q", largeGot)
	}

	// A code_mode_only delegate reads through run_code's bridge; its replay
	// must stay byte-identical to the live path's nested wording, since a
	// differing body under the same attention ID makes the durable append
	// refuse and blocks resume.
	codeDesc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"read_transcript", "run_code"},
		Config:          schema.ConfigSnapshot{CodeMode: true, ToolMode: ToolModeCodeModeOnly},
	}
	codeGot := stableShellAttentionContent("/store/jobs.jsonl", codeDesc, largeRec)
	if !contains(codeGot, "tools.read_transcript") {
		t.Fatalf("a code_mode_only delegate's stable shell attention must route through run_code's bridge: %q", codeGot)
	}
	if contains(codeGot, "inspect with read_transcript(") {
		t.Fatalf("the repair must not teach a direct call a code_mode_only delegate rejects: %q", codeGot)
	}
}

// A failed gate's pending notification that survives a daemon restart replays
// through this path; the replayed notice keeps the search cue the live path
// delivers, pointing the model at the retained output instead of paging it.
func TestStableShellAttentionContent_FailedJobCarriesSearchCue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "failed.log")
	out, err := jobstore.OpenOutput(outputPath, maxJobOutputRetentionBytes)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	head := "HEAD_MARKER_" + strings.Repeat("h", 4000)
	middle := strings.Repeat("filler line\n", 200) +
		"--- FAIL: TestWidget\n" +
		"    widget_test.go:42: want 3, got 4\n" +
		strings.Repeat("m", 10000) + "\n"
	tail := strings.Repeat("t", 4000) + "_TAIL_MARKER"
	content := head + middle + tail
	if _, err := out.Append([]byte(content)); err != nil {
		t.Fatalf("append output: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}
	exit := 1
	rec := &jobstore.JobRecord{
		JobID:       "jfail",
		Status:      jobstore.StatusCommandExitedNonzero,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
		ExitCode:    &exit,
	}
	desc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"read_transcript"},
	}
	got := stableShellAttentionContent(filepath.Join(dir, "store.jsonl"), desc, rec)
	for _, want := range []string{
		`search failures with read_transcript(transcript_ref="job:jfail"`,
		"HEAD_MARKER_",
	} {
		if !contains(got, want) {
			t.Errorf("replayed failed-job notice missing %q, got %q", want, got)
		}
	}
}

func TestStableShellAttentionContent_NoReadTranscriptCeiling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := "completed output\n"
	outputPath := filepath.Join(dir, "output.log")
	if err := os.WriteFile(outputPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	rec := &jobstore.JobRecord{
		JobID:       "j1",
		Status:      jobstore.StatusCompleted,
		Type:        jobstore.JobShell,
		OutputPath:  outputPath,
		OutputBytes: int64(len(content)),
	}
	desc := delegatestore.Descriptor{
		ChildSessionID:  "child-sess",
		ToolNameCeiling: []string{"communicate"},
	}
	got := stableShellAttentionContent("/store/jobs.jsonl", desc, rec)
	if got == "" {
		t.Fatal("expected non-empty content")
	}
}

// ---------------------------------------------------------------------------
// repairStableShellAttentionForBootstrap
// ---------------------------------------------------------------------------

func TestRepairStableShellAttentionForBootstrap_NilController(t *testing.T) {
	t.Parallel()
	err := repairStableShellAttentionForBootstrap(nil)
	if err == nil || !contains(err.Error(), "controller is nil") {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}

func TestRepairStableShellAttentionForBootstrap_NoTargets(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	// No durable delegates, so no targets to repair.
	if err := repairStableShellAttentionForBootstrap(c); err != nil {
		t.Fatalf("expected nil for no targets, got %v", err)
	}
}

func TestRepairStableShellAttentionForBootstrap_NoStoreFile(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	// The jobs.jsonl for this delegate does not exist yet, so the target is skipped.
	if err := repairStableShellAttentionForBootstrap(c); err != nil {
		t.Fatalf("expected nil when store file absent, got %v", err)
	}
}

func TestRepairStableShellAttentionForBootstrap_DirectoryStoreFile(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	// Create a directory where jobs.jsonl should be — os.Stat succeeds but it's not a regular file.
	storePath := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	if err := os.MkdirAll(storePath, 0o755); err != nil {
		t.Fatalf("mkdir store path: %v", err)
	}
	err := repairStableShellAttentionForBootstrap(c)
	if err == nil || !contains(err.Error(), "not a regular file") {
		t.Fatalf("expected not-a-regular-file error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// collectShellRuntimeLossEvidence
// ---------------------------------------------------------------------------

func TestCollectShellRuntimeLossEvidence_Empty(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, false, false)
	got, err := collectShellRuntimeLossEvidence(path)
	if err != nil {
		t.Fatalf("collectShellRuntimeLossEvidence: %v", err)
	}
	if len(got.runningJobIDs) != 0 || len(got.pendingNotification) != 0 {
		t.Fatalf("expected empty evidence, got %#v", got)
	}
}

func TestCollectShellRuntimeLossEvidence_RunningAndPending(t *testing.T) {
	t.Parallel()
	path := seedDelegateShellStore(t, true, true)
	got, err := collectShellRuntimeLossEvidence(path)
	if err != nil {
		t.Fatalf("collectShellRuntimeLossEvidence: %v", err)
	}
	if len(got.runningJobIDs) != 1 || got.runningJobIDs[0] != "job-shell" {
		t.Fatalf("expected one running job 'job-shell', got %#v", got.runningJobIDs)
	}
	if len(got.pendingNotification) != 1 || got.pendingNotification[0].jobID != "job-terminal" {
		t.Fatalf("expected one pending notification 'job-terminal', got %#v", got.pendingNotification)
	}
}

// ---------------------------------------------------------------------------
// executeDelegateShellRepair error paths
// ---------------------------------------------------------------------------

func TestExecuteDelegateShellRepair_EmptyStorePath(t *testing.T) {
	t.Parallel()
	plan := delegateShellRepairPlan{delegateID: "dlg_1", storePath: ""}
	err := executeDelegateShellRepair(plan, testNow())
	if err == nil || !contains(err.Error(), "store path is empty") {
		t.Fatalf("expected empty store path error, got %v", err)
	}
}

func TestExecuteDelegateShellRepair_DirectoryStorePath(t *testing.T) {
	t.Parallel()
	plan := delegateShellRepairPlan{
		delegateID: "dlg_1",
		storePath:  t.TempDir(), // a directory, not a file
	}
	err := executeDelegateShellRepair(plan, testNow())
	if err == nil || !contains(err.Error(), "not a regular file") {
		t.Fatalf("expected not-a-regular-file error, got %v", err)
	}
}

func TestExecuteDelegateShellRepair_NonexistentStorePath(t *testing.T) {
	t.Parallel()
	plan := delegateShellRepairPlan{
		delegateID: "dlg_1",
		storePath:  "/nonexistent/path/jobs.jsonl",
	}
	err := executeDelegateShellRepair(plan, testNow())
	if err == nil {
		t.Fatalf("expected error for nonexistent store path")
	}
}

// ---------------------------------------------------------------------------
// collectDelegateReconcileEvidence
// ---------------------------------------------------------------------------

func TestCollectDelegateReconcileEvidence_Empty(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	req := c.ReconcileRequirements()
	got, err := collectDelegateReconcileEvidence(c.stateDir, req)
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if len(got.shells) != 0 || len(got.attention) != 0 {
		t.Fatalf("expected empty evidence, got %#v", got)
	}
}

func TestCollectDelegateReconcileEvidence_ShellStoreOnly(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	path := filepath.Join(jobsDir(c.stateDir, "child-dlg_target"), "jobs.jsonl")
	seedDelegateShellStoreAt(t, path)
	req := c.ReconcileRequirements()
	got, err := collectDelegateReconcileEvidence(c.stateDir, req)
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	if _, ok := got.shells["dlg_target"]; !ok {
		t.Fatalf("expected shell evidence for dlg_target, got %#v", got.shells)
	}
}

// testNow returns a fixed time for deterministic tests.
func testNow() time.Time {
	return time.Unix(100, 0).UTC()
}
