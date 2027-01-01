//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
)

// TestDelegateShellRepairLeavesALiveSiblingsForwardedJobAlone proves a forwarded
// job_started copy never carries the owner's process identity. The copy lives in
// an ancestor delegate's journal, and the reconcile pass repairs every journal it
// knows at once, so without this a stop of an unrelated sibling branch would
// SIGKILL the nested delegate's live background job (#4843 review).
func TestDelegateShellRepairLeavesALiveSiblingsForwardedJobAlone(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_branch_a", "")
	seedDelegateControllerIdle(t, c, "dlg_branch_b", "")

	sleeper := startProcessGroup(t)
	// One Wait for the whole test: the group leader is this test's own child, so a
	// killed leader stays a zombie that a liveness probe would still report alive.
	exited := make(chan error, 1)
	go func() { exited <- sleeper.cmd.Wait() }()
	started := time.Unix(10, 0).UTC()

	// The nested delegate under branch A reports its background job to its parent,
	// branch A's session, through the live forwarding path.
	const branchASession = "child-dlg_branch_a"
	parentJM, err := newJobManagerNoSync(c.stateDir, branchASession, nil)
	if err != nil {
		t.Fatalf("open branch A job manager: %v", err)
	}
	if err := parentJM.forwardEvent(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            "job_nested_bg",
		Type:             jobstore.JobShell,
		Background:       true,
		OwnerSessionID:   "child-dlg_branch_a1",
		VisibleToSession: branchASession,
		ParentDelegateID: "dlg_branch_a1",
		StartedAt:        &started,
		ProcessGroupID:   sleeper.pid,
		ProcessStartTime: &sleeper.started,
	}); err != nil {
		t.Fatalf("forward the nested job start: %v", err)
	}
	if err := parentJM.closeStoreOnly(); err != nil {
		t.Fatalf("close branch A job store: %v", err)
	}

	// Stopping the sibling branch reconciles every journal, branch A's included.
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collectDelegateReconcileEvidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	repaired := false
	for _, plan := range plans.shellRepairs {
		if plan.delegateID == "dlg_branch_a" {
			repaired = true
		}
		if err := executeDelegateShellRepair(plan, time.Unix(30, 0).UTC()); err != nil {
			t.Fatalf("executeDelegateShellRepair: %v", err)
		}
	}
	if !repaired {
		t.Fatal("no repair plan for branch A, so the sibling-stop path was not exercised")
	}
	select {
	case <-exited:
		t.Fatal("repairing a sibling branch killed a nested delegate's live background job")
	case <-time.After(500 * time.Millisecond):
	}

	// The owner's own journal still names the group, so crash recovery of that
	// journal reaps it once its runtime is gone.
	const nestedSession = "child-dlg_branch_a1"
	ownerJM, err := newJobManagerNoSync(c.stateDir, nestedSession, nil)
	if err != nil {
		t.Fatalf("open nested job manager: %v", err)
	}
	if err := ownerJM.store.Append(jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               started,
		JobID:            "job_nested_bg",
		Type:             jobstore.JobShell,
		Background:       true,
		OwnerSessionID:   nestedSession,
		VisibleToSession: nestedSession,
		StartedAt:        &started,
		ProcessGroupID:   sleeper.pid,
		ProcessStartTime: &sleeper.started,
	}); err != nil {
		t.Fatalf("append the owner's job start: %v", err)
	}
	if err := ownerJM.closeStoreOnly(); err != nil {
		t.Fatalf("close nested job store: %v", err)
	}
	if reaped := reapBackgroundJournal(c.stateDir, nestedSession); reaped != 1 {
		t.Fatalf("owner journal reap ended %d groups, want 1", reaped)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("crash recovery left the nested job's group running with its owner gone")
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
	got := stableShellNotificationExcerptWithReadTranscript("/some/store/jobs.jsonl", rec, delivery.TranscriptReaderAbsent)
	if got.Text != "" {
		t.Fatalf("expected empty excerpt for bytes mismatch, got %#v", got)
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
	got := stableShellNotificationExcerptWithReadTranscript(storePath, rec, delivery.TranscriptReaderAbsent)
	if got.Text == "" {
		t.Fatalf("expected non-empty excerpt from default path, got %#v", got)
	}
}

// ---------------------------------------------------------------------------
// stableShellAttentionContent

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
	out, err := jobstore.OpenOutput(outputPath, job.MaxOutputRetentionBytes)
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

func TestRepairStableShellAttentionForBootstrap_NilController(t *testing.T) {
	t.Parallel()
	err := repairStableShellAttentionForBootstrap(nil)
	if err == nil || !contains(err.Error(), "controller is nil") {
		t.Fatalf("expected nil controller error, got %v", err)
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

func TestExecuteDelegateShellRepair_EmptyStorePath(t *testing.T) {
	t.Parallel()
	plan := delegateShellRepairPlan{delegateID: "dlg_1", storePath: ""}
	err := executeDelegateShellRepair(plan, testNow())
	if err == nil || !contains(err.Error(), "store path is empty") {
		t.Fatalf("expected empty store path error, got %v", err)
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
