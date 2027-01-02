//go:build unix

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// TestCLIClassificationEvidenceTreatsAnUnreadableLayerAsUnknown is H2: the
// evidence read must not be a plain whole-file read of a repository-controlled
// path. A named pipe there blocks forever, and a read that blocks while a caller
// holds s.mu wedges the session.
//
// The assertion is on REACHING an answer, not on the file's contents: a FIFO with
// no writer is exactly the shape that hangs os.ReadFile, so the property under
// test is that the call returns at all, and that its answer leaves the names
// eligible rather than excluding them.
func TestCLIClassificationEvidenceTreatsAnUnreadableLayerAsUnknown(t *testing.T) {
	// Not parallel: hermeticInfraEnv calls t.Setenv.
	hermeticInfraEnv(t)
	root := realTempDirForTest(t)
	// A real git root, so the recorded path actually matches what discovery
	// resolves and the read below is reached. Without it the path check rejects
	// the evidence first and this test would pass without exercising the read.
	//
	// The canonical root above is load-bearing for that same reason: git reports
	// the RESOLVED root, so on a symlinked temp directory (Darwin's /var) an
	// unresolved fixture root makes the recorded and resolved paths differ, and
	// the check returns at the comparison without reading — the exact false pass
	// this test was built to rule out.
	runInfraGit(t, root, "init", "-q")
	layer := filepath.Join(root, ".evener", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(layer), 0o755); err != nil {
		t.Fatal(err)
	}
	// A REGULAR file first, and real evidence for it, so both layers verify
	// before the FIFO replaces this one. The evidence has to be discovery's own:
	// a hand-built project-only value leaves the global layer unrecorded, and
	// hermeticInfraEnv resolves a nonempty global path, so the comparison would
	// return false at the GLOBAL layer and never reach this read at all — the
	// test would pass with the read hanging.
	if err := os.WriteFile(layer, []byte(`{"mcpServers":{"svc":{"command":"/bin/a"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	_, _, evidence, _, err := mcpconfig.DiscoverWithCLIOnlyAndEvidenceForProjectEnv(env, nil, nil, nil, false, false, approveAll)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if evidence.Project.Path != layer {
		t.Fatalf("fixture is wrong: evidence path %q, want %q", evidence.Project.Path, layer)
	}
	if err := os.Remove(layer); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(layer, 0o600); err != nil {
		t.Skipf("this platform cannot create a named pipe: %v", err)
	}
	result := make(chan bool, 1)
	go func() {
		result <- evidence.EvidenceCurrent(env)
	}()
	select {
	case current := <-result:
		if current {
			t.Errorf("an unreadable project layer verified its evidence; unknown must mean eligible")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the evidence check blocked on a named pipe: the project layer is read without execenv.ReadFileCapped")
	}
}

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
	got := delegatetree.StableShellNotificationExcerpt("/some/store/jobs.jsonl", rec, delivery.TranscriptReaderAbsent)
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
	got := delegatetree.StableShellNotificationExcerpt(storePath, rec, delivery.TranscriptReaderAbsent)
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
	got := delegatetree.StableShellAttentionContent("/store/jobs.jsonl", desc, rec)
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
	largeGot := delegatetree.StableShellAttentionContent("/store/jobs.jsonl", desc, largeRec)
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
	codeGot := delegatetree.StableShellAttentionContent("/store/jobs.jsonl", codeDesc, largeRec)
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
	got := delegatetree.StableShellAttentionContent(filepath.Join(dir, "store.jsonl"), desc, rec)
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

// scratchLeaseHeld reports whether a live owner still holds dir's scratch lease
// by trying the real OS-level lock: there is no exported way to introspect
// lease state. ".evener-session.lock" mirrors sandbox.SessionScratch's lease
// filename convention (agent/sandbox/session_scratch.go).
func scratchLeaseHeld(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, ".evener-session.lock"), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open scratch lease in %s: %v", dir, err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true
		}
		t.Fatalf("probe scratch lease in %s: %v", dir, err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// startInFlightProcess runs a shell through env that reports its PID and then
// waits to be released, standing in for a parent tool's in-flight process. done
// receives ExecCommand's error once the shell exits; release lets it exit.
func startInFlightProcess(t *testing.T, env *execenv.LocalExecutionEnvironment) (pid int, done <-chan error, release func()) {
	t.Helper()
	signals := t.TempDir()
	pidPath := filepath.Join(signals, "pid")
	releasePath := filepath.Join(signals, "release")
	command := fmt.Sprintf("printf '%%s' $$ > %s; while test ! -e %s; do sleep 0.01; done",
		strconv.Quote(pidPath), strconv.Quote(releasePath))
	execDone := make(chan error, 1)
	go func() {
		_, err := env.ExecCommand(context.Background(), command, 30_000, "", nil)
		execDone <- err
	}()
	release = func() { _ = os.WriteFile(releasePath, nil, 0o600) }
	t.Cleanup(release)
	// The shell writes its PID within milliseconds of the spawn and nothing in
	// process signals that write, so this is a poll with a hang guard only.
	testwait.Until(t, "the in-flight process to report its PID", func() bool {
		data, err := os.ReadFile(pidPath)
		if err != nil || len(data) == 0 {
			return false
		}
		pid, err = strconv.Atoi(string(data))
		return err == nil
	})
	return pid, execDone, release
}

// assertInFlightProcessSurvived fails the test if the process
// startInFlightProcess launched has been ended by what.
func assertInFlightProcessSurvived(t *testing.T, what string, pid int, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s ended the parent's in-flight process %d: %v", what, pid, err)
	default:
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Errorf("the parent's in-flight process %d is gone after %s: %v", pid, what, err)
	}
}

// heldParentScratch returns the scratch the parent's environment is working in,
// failing unless the parent still holds its lease.
func heldParentScratch(t *testing.T, env *execenv.LocalExecutionEnvironment) string {
	t.Helper()
	scratch := env.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the parent minted no session scratch, so there is nothing to protect")
	}
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the parent's scratch lease is not held while it is working")
	}
	return scratch
}

// assertParentScratchUntouched fails the test if what removed the parent's
// scratch or released the lease the parent is still holding.
func assertParentScratchUntouched(t *testing.T, what, scratch string) {
	t.Helper()
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("%s removed the parent's scratch %s: %v", what, scratch, err)
	}
	if !scratchLeaseHeld(t, scratch) {
		t.Errorf("%s released the parent's scratch %s lease while the parent is still working in it", what, scratch)
	}
}

// A child spawned into its own working directory owns a clone of the parent's
// environment. Its teardown at parent close must never Cleanup that clone (the
// clone shares the parent's process table), but it has to release the scratch
// the clone minted, both kinds. Unsandboxed is the default shape, and its
// scratch is the one an env mints lazily on its first command; a teardown that
// retains only the sandbox-provisioned kind holds this lease for the rest of
// the daemon's uptime.
func TestParentCloseSettlesAnOwnedUnsandboxedChildScratch(t *testing.T) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	parentLocal, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}
	// The shape prepareSubagentEnvironment builds for a working_dir child.
	childEnv := parentLocal.WithWorkingDirectory(t.TempDir())
	child, err := NewSession(client, parent.currentProfile(), childEnv, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the child's clone: %v", err)
	}
	// The child's first command is what mints its scratch and takes the lease.
	if _, err := childEnv.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand: %v", err)
	}
	scratch := childEnv.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the child minted no session scratch, so there is nothing to release")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the child's scratch lease is not held before the parent closes")
	}
	child.ownsEnv = true
	parent.subagents.track(&subagent{id: child.id, sess: child, done: make(chan struct{})})

	parent.Close()

	if got := child.State(); got != SessionClosed {
		t.Errorf("owned child state after parent close = %q, want %q", got, SessionClosed)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", scratch, err)
	} else if scratchLeaseHeld(t, scratch) {
		t.Errorf("the named scratch %s lease is still held after close", scratch)
	}
}

// Stable-controller reclamation releases a retained terminal delegate runtime's
// residency to admit a new one, non-terminally. The runtime's environment is
// the root's own or a clone sharing the root's process table, and the root is
// mid-create when this runs, so the release must not reach that environment.
func TestReclaimedDelegateRuntimeLeavesTheRootEnvironmentAlone(t *testing.T) {
	root, client, profile := newDelegateResourceBootstrapSession(t)
	shared, ok := root.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("root env = %T, want a local environment", root.currentEnv())
	}
	pid, done, release := startInFlightProcess(t, shared)
	sharedScratch := heldParentScratch(t, shared)

	resident, err := NewSession(client, profile, shared, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the root's environment: %v", err)
	}
	// Production child runtimes always record whether their environment was
	// built for them or handed over; this fixture builds one by hand on the
	// parent's own object, so it must record the same ownership. Without this
	// the non-terminal release would read the parent's live scratch as its own.
	resident.recordEnvironmentOwnership(shared, false)
	root.delegateController.maxRetainedTerminal = 1
	seedDelegateReclaimRuntimeSession(t, root.delegateController, "dlg_old", "", time.Unix(5, 0).UTC(), false, false, resident)

	if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
		t.Fatalf("reclaimDelegateRuntimeCapacity: %v", err)
	}

	// The release is residency-only: the durable session stays resumable, so it
	// is not closed and its teardown pass is spent.
	if got := resident.State(); got == SessionClosed {
		t.Errorf("reclaimed runtime state = %q, want a non-terminal release", got)
	}
	if err := resident.releaseRuntime(context.Background(), closeOptions{}, releaseRetirement); !errors.Is(err, errRetirementTeardownSpent) {
		t.Errorf("reclaimed runtime teardown = %v, want errRetirementTeardownSpent", err)
	}
	assertInFlightProcessSurvived(t, "reclamation", pid, done)
	assertParentScratchUntouched(t, "reclamation", sharedScratch)

	release()
	if err := <-done; err != nil {
		t.Fatalf("the root's process after release: %v", err)
	}
}

// Disposing a stable delegate's isolation lane closes its resident child
// first. The child owns a clone rooted in the lane, and the clone shares the
// root's process table, so the disposal must not Cleanup it: the root is
// mid-tool when this runs. The child's own scratch is retained for the
// handoff like any other child close.
func TestDisposedLaneChildLeavesTheRootEnvironmentAlone(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	id, lanePath, _ := r.seedStableIsolationLane(t)
	rootLocal, ok := root.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("root env = %T, want a local environment", root.currentEnv())
	}
	childEnv := rootLocal.WithWorkingDirectory(lanePath)
	child, err := NewSession(root.client, root.currentProfile(), childEnv, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the lane clone: %v", err)
	}
	if _, err := childEnv.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the lane clone: %v", err)
	}
	childScratch := childEnv.SessionScratchDir()
	if childScratch == "" {
		t.Fatal("the lane child minted no session scratch")
	}
	t.Cleanup(func() { _ = os.RemoveAll(childScratch) })
	ended := time.Now()
	child.ownsEnv = true
	root.subagents.track(&subagent{id: "child-" + id, sess: child, status: SubagentFailed, endedAt: &ended, done: make(chan struct{})})
	pid, done, release := startInFlightProcess(t, rootLocal)
	rootScratch := heldParentScratch(t, rootLocal)

	if _, err := root.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("worktreeDispose: %v", err)
	}

	if got := child.State(); got != SessionClosed {
		t.Errorf("disposed lane child state = %q, want %q", got, SessionClosed)
	}
	if worktree.CheckoutPresent(lanePath) {
		t.Errorf("disposal retained the lane %s", lanePath)
	}
	if _, err := os.Stat(childScratch); err != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", childScratch, err)
	} else if scratchLeaseHeld(t, childScratch) {
		t.Errorf("the named scratch %s lease is still held after close", childScratch)
	}
	assertInFlightProcessSurvived(t, "lane disposal", pid, done)
	assertParentScratchUntouched(t, "lane disposal", rootScratch)

	release()
	if err := <-done; err != nil {
		t.Fatalf("the root's process after release: %v", err)
	}
}

// The stable controller's own close policy tears down every resident runtime
// it still holds. Those runtimes are child sessions on the root's environment
// or on clones sharing its process table, so the policy is a child teardown
// like every other: it must not reach the root's environment.
func TestControllerCloseRuntimeTreeLeavesTheRootEnvironmentAlone(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	root := &Session{delegateController: c}
	c.rootRuntime = root
	// The environment the resident runs on stands in for the root's own: the
	// resident does not own it, and the root is still working in it.
	shared := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(shared.Cleanup)
	pid, done, release := startInFlightProcess(t, shared)
	sharedScratch := heldParentScratch(t, shared)

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	resident, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), shared, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the shared environment: %v", err)
	}
	seedDelegateReclaimRuntimeSession(t, c, "dlg_resident", "", time.Unix(5, 0).UTC(), false, false, resident)

	if err := c.closeRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeRuntimeTree: %v", err)
	}

	if got := resident.State(); got != SessionClosed {
		t.Errorf("resident runtime state after the controller close = %q, want %q", got, SessionClosed)
	}
	assertInFlightProcessSurvived(t, "the controller close", pid, done)
	assertParentScratchUntouched(t, "the controller close", sharedScratch)

	release()
	if err := <-done; err != nil {
		t.Fatalf("the root's process after release: %v", err)
	}
}

// A stable delegate's runtime can be resident in the controller's tree while
// the owner's subagent map never tracked it: the create path attaches the
// runtime to the controller before the owner adopts the child, so a start that
// loses to a concurrent stop leaves the controller holding a runtime no map
// entry names. Such a runtime still owns its clone's scratch, and the root's
// close of the runtime tree is the only teardown it ever gets: it has to
// release the lease and keep the directory, like every other child teardown.
func TestRootCloseSettlesAnUntrackedResidentRuntimeScratch(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 4)
	shared := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(shared.Cleanup)
	root := &Session{delegateController: c, ownsDelegateController: true, env: shared}
	c.rootRuntime = root
	pid, done, release := startInFlightProcess(t, shared)
	sharedScratch := heldParentScratch(t, shared)

	// The shape prepareSubagentEnvironment builds for a working_dir delegate.
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	childEnv := shared.WithWorkingDirectory(t.TempDir())
	resident, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), childEnv, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the delegate's clone: %v", err)
	}
	resident.ownsEnv = true
	if _, err := childEnv.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the delegate's clone: %v", err)
	}
	scratch := childEnv.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the resident runtime minted no session scratch, so there is nothing to release")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the resident runtime's scratch lease is not held before the root closes")
	}
	// Resident in the tree, and named by no entry in the root's subagent map.
	seedDelegateReclaimRuntimeSession(t, c, "dlg_untracked", "", time.Unix(5, 0).UTC(), false, false, resident)

	if err := root.closeOwnedDelegateRuntimeTree(context.Background()); err != nil {
		t.Fatalf("closeOwnedDelegateRuntimeTree: %v", err)
	}

	if got := resident.State(); got != SessionClosed {
		t.Errorf("untracked resident runtime state after the root close = %q, want %q", got, SessionClosed)
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("close removed the named scratch %s, which is kept until its root is archived: %v", scratch, err)
	} else if scratchLeaseHeld(t, scratch) {
		t.Errorf("the named scratch %s lease is still held after close", scratch)
	}
	assertInFlightProcessSurvived(t, "the root's delegate tree close", pid, done)
	assertParentScratchUntouched(t, "the root's delegate tree close", sharedScratch)

	release()
	if err := <-done; err != nil {
		t.Fatalf("the root's process after release: %v", err)
	}
}

// A delegate with neither a working dir nor a box of its own runs on the
// parent's very environment: prepareSubagentRun hands the child that env
// untouched, and the parent is still working in it. The child has to record
// that it does NOT own it, because that record is the whole gate on the
// teardown's environment step — a wrong "owned" releases the parent's live
// scratch lease and retires the file-tool layers its in-flight tools use.
func TestSpawnedChildOnTheParentEnvironmentRecordsNoOwnership(t *testing.T) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	shared, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}
	pid, done, release := startInFlightProcess(t, shared)
	sharedScratch := heldParentScratch(t, shared)

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task", DelegationAllowance: new(0)})
	t.Cleanup(func() {
		prepared.disposeUnadopted()
	})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's environment; this test would prove nothing")
	}
	if child.ownsEnv {
		t.Error("a child spawned onto the parent's environment recorded that it owns it")
	}

	teardownChildSession(context.Background(), child)

	if got := child.State(); got != SessionClosed {
		t.Errorf("child state after its teardown = %q, want %q", got, SessionClosed)
	}
	assertInFlightProcessSurvived(t, "the shared child's teardown", pid, done)
	assertParentScratchUntouched(t, "the shared child's teardown", sharedScratch)

	release()
	if err := <-done; err != nil {
		t.Fatalf("the parent's process after release: %v", err)
	}
}

// restoredCloneRuntime is a committed delegate brought up through the
// production restore path, with everything the ownership pins measure against
// it: the runtime, the clone the restore re-rooted for it, that clone's own
// scratch, and a root still working — an in-flight process and a held scratch
// of its own — so a teardown that reaches the root's environment shows up.
type restoredCloneRuntime struct {
	runtime     *Session
	scratch     string
	rootScratch string
	pid         int
	done        <-chan error
	release     func()
}

// restoreDelegateRuntimeOnAClone restores a root from a cold committed
// delegate and hands its runtime back through restoreIdle. It fails the test
// unless the runtime really did land on a clone of its own holding a scratch
// no one else holds, since that is the premise every assertion about ownership
// rests on. The root's close is registered FIRST so it runs LAST: the
// committed lease has to be failed before the close, or closeRuntimeTree
// drains a still-committed stop for its whole budget.
func restoreDelegateRuntimeOnAClone(t *testing.T) restoredCloneRuntime {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(func() { root.Close() })
	rootLocal, ok := root.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("root env = %T, want a local environment", root.currentEnv())
	}
	pid, done, release := startInFlightProcess(t, rootLocal)
	rootScratch := heldParentScratch(t, rootLocal)

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	sub, restored, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored {
		t.Fatal("restoreIdle reused a resident child; this test would prove nothing")
	}
	t.Cleanup(func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(context.Canceled, "test_cleanup"))
	})

	runtime := sub.sess
	clone, ok := runtime.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("restored runtime env = %T, want a local environment", runtime.currentEnv())
	}
	if clone == rootLocal {
		t.Fatal("the restore reused the root's environment; this test would prove nothing")
	}
	scratch := clone.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the restored runtime holds no session scratch, so there is nothing to settle")
	}
	if scratch == rootScratch {
		t.Fatal("the restored runtime holds the root's scratch; this test would prove nothing")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the restored runtime's scratch lease is not held before its teardown")
	}
	return restoredCloneRuntime{runtime: runtime, scratch: scratch, rootScratch: rootScratch, pid: pid, done: done, release: release}
}

// A restored stable delegate never shares its root's environment: its committed
// descriptor carries a working dir, so the restore re-roots a clone for it and
// the clone owns whatever scratch it mints. The runtime has to record that, or
// its teardown leaves the clone's lease held for the rest of the daemon's
// uptime — and it must record it without reaching the root's environment, which
// the clone shares a process table with while the root is mid-restore.
func TestRestoredDelegateRuntimeOwnsItsCloneScratch(t *testing.T) {
	r := restoreDelegateRuntimeOnAClone(t)
	if !r.runtime.ownsEnv {
		t.Error("a restored delegate on a clone of its own recorded that it does not own it")
	}

	teardownChildSession(context.Background(), r.runtime)

	if got := r.runtime.State(); got != SessionClosed {
		t.Errorf("restored runtime state after its teardown = %q, want %q", got, SessionClosed)
	}
	// The delegate's scratch is named after it in its root's tree, so it outlives
	// the teardown (it goes when the root is archived); the lease does not.
	if _, err := os.Stat(r.scratch); err != nil {
		t.Errorf("the teardown removed the delegate's scratch %s: %v", r.scratch, err)
	} else if scratchLeaseHeld(t, r.scratch) {
		t.Errorf("the delegate's scratch %s lease is still held after its teardown", r.scratch)
	}
	assertInFlightProcessSurvived(t, "the restored runtime's teardown", r.pid, r.done)
	assertParentScratchUntouched(t, "the restored runtime's teardown", r.rootScratch)

	r.release()
	if err := <-r.done; err != nil {
		t.Fatalf("the root's process after release: %v", err)
	}
}

// A discarded restore candidate makes the same ownership decision: the scratch
// is the delegate's own, named in its root's tree, and holds its earlier work,
// so the discard keeps it for a later restore and releases its lease. The
// record has to be right for that too — a candidate that believed it shared the
// root's environment would leave the lease held with no owner left to settle it.
func TestDiscardedRestoreCandidateKeepsItsCloneScratch(t *testing.T) {
	r := restoreDelegateRuntimeOnAClone(t)

	r.runtime.discardRestoredCandidate()

	if _, err := os.Stat(r.scratch); err != nil {
		t.Errorf("the discarded candidate removed the delegate's scratch %s: %v", r.scratch, err)
	} else if scratchLeaseHeld(t, r.scratch) {
		t.Errorf("the discarded candidate left the scratch %s lease held", r.scratch)
	}
	assertInFlightProcessSurvived(t, "the candidate's discard", r.pid, r.done)
	assertParentScratchUntouched(t, "the candidate's discard", r.rootScratch)

	r.release()
	if err := <-r.done; err != nil {
		t.Fatalf("the root's process after release: %v", err)
	}
}

// A delegate spawned with neither a working dir nor a box of its own runs on
// its parent's very environment object, and it keeps manage_worktree, so it can
// enter a worktree from there. The environment it enters is a clone the child
// built for itself, whatever it started on, and the scratch that clone
// provisions is the child's own: its teardown is the only thing that will ever
// reach that lease. It has to release it — while leaving the parent's own
// environment alone, scratch and process table alike.
func TestSharedEnvChildTeardownReleasesTheEnteredWorktreeScratch(t *testing.T) {
	r := newWorktreeRepo(t)
	parent := r.s
	shared := currentLocalEnv(t, parent)
	pid, done, release := startInFlightProcess(t, shared)
	sharedScratch := heldParentScratch(t, shared)
	sibling := r.addSiblingWorktree(t, "child-lane", "child-branch")

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task", DelegationAllowance: new(2)})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's environment; this test would prove nothing")
	}
	if child.ownsEnv {
		t.Fatal("the spawned child recorded that it owns the parent's environment; this test would prove nothing")
	}
	child.mu.Lock()
	child.worktree.SetGitVersionOK(true)
	child.stateDir = r.stateDir
	child.mu.Unlock()

	rt := child.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	if _, err := rt.Exec(t.Context(), child.currentEnv(), map[string]any{"operation": "switch", "path": sibling}); err != nil {
		t.Fatalf("switch by path onto the sibling worktree: %v", err)
	}
	clone := currentLocalEnv(t, child)
	if clone == shared {
		t.Fatal("the switch left the child on the parent's environment; this test would prove nothing")
	}
	if _, err := clone.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the entered clone: %v", err)
	}
	scratch := clone.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the entered clone minted no session scratch, so there is nothing to release")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	if !scratchLeaseHeld(t, scratch) {
		t.Fatal("the entered clone's scratch lease is not held before the child's teardown")
	}

	teardownChildSession(context.Background(), child)

	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("close left the scratch %s: %v", scratch, err)
	}
	assertParentScratchUntouched(t, "the shared child's teardown", sharedScratch)
	assertInFlightProcessSurvived(t, "the shared child's teardown", pid, done)

	release()
	if err := <-done; err != nil {
		t.Fatalf("the parent's process after release: %v", err)
	}
}

// An owning child — a working-dir delegate, any child that spawned its own
// environment — can enter a worktree like every other child. The enter parks
// the environment the child spawned with in worktreeRestoreEnv and works in a
// clone, and a grandchild sharing the parked object mints a scratch there
// afterwards. teardownChildSession runs no cleanupEnv block, so nothing in it
// reaches that parked environment unless the teardown itself settles it — the
// clone the child holds now is a different object. Without that step the
// grandchild's lease is held for the process lifetime and the directory is left
// to the crashed-scratch sweeper. The settlement is guarded on ownership: a
// child that started on its parent's own object parks THAT environment, and its
// teardown must leave the live parent's scratch lease alone (the sibling test
// above pins that half).
func TestOwnedChildTeardownKeepsTheParkedWorktreeEnvironmentScratch(t *testing.T) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	parentLocal, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}

	// The shape prepareSubagentEnvironment builds for a working_dir child: a
	// clone of the parent's environment that the child owns outright.
	childEnv := parentLocal.WithWorkingDirectory(t.TempDir())
	child, err := NewSession(client, parent.currentProfile(), childEnv, SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession on the child's clone: %v", err)
	}
	child.ownsEnv = true

	// The child enters a worktree: its spawn-built environment is parked and the
	// clone it works in becomes the environment the child holds. Nothing here
	// needs a real git worktree — the assertion is about the environment the
	// enter parks, not about git — so a plain temp dir exercises the swap.
	if err := child.enterWorktree(t.TempDir(), true); err != nil {
		t.Fatalf("enterWorktree: %v", err)
	}
	child.mu.Lock()
	parked := child.worktree.RestoreEnv()
	child.mu.Unlock()
	if parked != childEnv {
		t.Fatalf("parked environment = %p, want the child's spawn-built %p", parked, childEnv)
	}
	if currentLocalEnv(t, child) == parked {
		t.Fatal("the enter did not swap the child off its spawn-built environment; this test would prove nothing")
	}

	// What a grandchild sharing the parked object does after the move: its
	// command mints a scratch on the object the enter just emptied.
	if _, err := parked.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("grandchild command on the parked environment: %v", err)
	}
	parkedScratch := parked.SessionScratchDir()
	if parkedScratch == "" {
		t.Fatal("the grandchild's command minted no scratch on the parked environment")
	}
	t.Cleanup(func() { _ = os.RemoveAll(parkedScratch) })
	if !scratchLeaseHeld(t, parkedScratch) {
		t.Fatal("the grandchild's scratch lease is not held before the child's teardown")
	}

	teardownChildSession(context.Background(), child)

	// The parked environment is the child's own and its scratch is named, so the
	// teardown keeps it for the root's archive and releases the lease.
	if _, err := os.Stat(parkedScratch); err != nil {
		t.Errorf("the child's teardown removed its parked environment's scratch %s: %v", parkedScratch, err)
	} else if scratchLeaseHeld(t, parkedScratch) {
		t.Errorf("the parked environment's scratch %s lease is still held after the teardown", parkedScratch)
	}
}

// The same shared-environment child must not take the scratch OFF the
// environment it shares with its still-working parent: the parent is working in
// that directory, and a child that carried it into a worktree would silently
// change the parent's scratch and then release a lease the parent still needs.
// The entered clone provisions one of its own, an exit hands it to nobody, and
// the child's teardown settles the clone it left behind — the parent's scratch
// is the parent's throughout.
func TestSharedEnvChildKeepsItsWorktreeScratchAcrossExit(t *testing.T) {
	r := newWorktreeRepo(t)
	parent := r.s
	shared := currentLocalEnv(t, parent)
	if _, err := shared.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand to mint the parent's scratch: %v", err)
	}
	parentScratch := heldParentScratch(t, shared)
	sibling := r.addSiblingWorktree(t, "child-lane", "child-branch")

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task", DelegationAllowance: new(2)})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's environment; this test would prove nothing")
	}
	if child.ownsEnv {
		t.Fatal("the spawned child recorded that it owns the parent's environment; this test would prove nothing")
	}
	child.mu.Lock()
	child.worktree.SetGitVersionOK(true)
	child.stateDir = r.stateDir
	child.mu.Unlock()

	rt := child.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	if _, err := rt.Exec(t.Context(), child.currentEnv(), map[string]any{"operation": "switch", "path": sibling}); err != nil {
		t.Fatalf("switch by path onto the sibling worktree: %v", err)
	}
	clone := currentLocalEnv(t, child)
	if clone == shared {
		t.Fatal("the switch left the child on the parent's environment; this test would prove nothing")
	}
	if _, err := clone.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the entered clone: %v", err)
	}
	cloneScratch := clone.SessionScratchDir()
	if cloneScratch == "" {
		t.Fatal("the entered clone minted no session scratch, so there is nothing to settle")
	}
	t.Cleanup(func() { _ = os.RemoveAll(cloneScratch) })
	if cloneScratch == parentScratch {
		t.Errorf("the entered clone's scratch is the parent's own %s, want a scratch of its own", parentScratch)
	}

	if _, err := rt.Exec(t.Context(), child.currentEnv(), map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit back to the parent's environment: %v", err)
	}
	if got := shared.SessionScratchDir(); got != parentScratch {
		t.Errorf("the child's exit changed the parent's environment scratch to %q, want its own %q", got, parentScratch)
	}
	assertParentScratchUntouched(t, "the child's exit", parentScratch)

	teardownChildSession(context.Background(), child)

	if _, err := os.Lstat(cloneScratch); !os.IsNotExist(err) {
		t.Errorf("close left the scratch %s: %v", cloneScratch, err)
	}
	assertParentScratchUntouched(t, "the shared child's teardown", parentScratch)
}

// A shared child spawned inside its parent's kernel box (a bwrap-backed
// sandbox) enters a second worktree the same way any shared child does — no
// working dir of its own, so it starts on its parent's very environment
// object, and manage_worktree's own re-root swaps it onto a clone. The
// parent's wrapper carries the box's session tmp, and WithWorkingDirectory
// re-roots the wrapper while carrying that same tmp forward (see
// agent/sandbox/reroot.go's Wrapper.ReRoot), so the entered clone works in the
// box's tmp without any scratch move — and the LEASE stays the parent's the
// whole time: the clone never records itself as owning it, so the child's
// teardown settles nothing on the box.
func TestSharedEnvChildInsideTheParentBoxKeepsTheParentScratchLease(t *testing.T) {
	_, laneA, laneB, home := sbxMainAndLanes(t)
	facts := sbxBwrapFacts(home)
	parent := sbxWorktreeSession(t)
	boxed := execenv.NewLocalExecutionEnvironment(laneA)
	if err := boxed.EnableSandbox(sbxResolve(t, facts, laneA, sandbox.ModeWorkspaceWrite)); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	parent.mu.Lock()
	parent.env = boxed
	parent.mu.Unlock()
	boxTmp := boxed.SessionScratchDir()
	if boxTmp == "" {
		t.Fatal("EnableSandbox minted no session scratch for the box")
	}
	if !scratchLeaseHeld(t, boxTmp) {
		t.Fatal("the box's scratch lease is not held")
	}

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task", DelegationAllowance: new(2)})
	child := prepared.sub.sess
	if child.currentEnv() != parent.currentEnv() {
		t.Fatal("the spawned child did not land on the parent's boxed environment; this test would prove nothing")
	}
	if child.ownsEnv {
		t.Fatal("the spawned child recorded that it owns the parent's boxed environment; this test would prove nothing")
	}

	// Enter with the env-swap primitive, not the manage_worktree tool: a
	// wrappered env would try to spawn /usr/bin/bwrap for the tool's own git
	// commands, and there is no real bwrap on this host. The tool surface for a
	// shared child entering a worktree is covered by the unsandboxed tests
	// above in this file.
	if err := child.enterWorktree(laneB, true); err != nil {
		t.Fatalf("enterWorktree: %v", err)
	}
	clone := currentLocalEnv(t, child)
	if clone == boxed {
		t.Fatal("the enter left the child on the parent's own environment object; this test would prove nothing")
	}
	if got := clone.SessionScratchDir(); got != boxTmp {
		t.Errorf("entered clone scratch = %q, want the box's own %q carried by the re-rooted wrapper", got, boxTmp)
	}

	teardownChildSession(context.Background(), child)

	if _, err := os.Stat(boxTmp); err != nil {
		t.Errorf("the child's teardown removed the box's scratch %s, want it retained for the live parent: %v", boxTmp, err)
	}
	if !scratchLeaseHeld(t, boxTmp) {
		t.Errorf("the child's teardown released the box's scratch %s lease while the parent is still working in it", boxTmp)
	}
}

// A child's teardown settles the environments it swapped away from under the
// same disposition as the environment it still holds: a handoff keeps the
// directories with their leases released, a discard drops both. The scratch of
// a child being dropped is dropped wherever it sits.
//
// No production caller reaches the discard side with a swapped child — an
// abandoned environment is recorded only by a manage_worktree op, which takes a
// turn, and every teardown that discards fires before the child's run loop
// starts — so this drives teardownChildSession directly rather than faking a
// production path into it.
func TestChildTeardownSettlesAbandonedEnvironmentScratch(t *testing.T) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	parent := newSession(t, withClient(client), withDir(t.TempDir()))
	parentLocal, ok := parent.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("parent env = %T, want a local environment", parent.currentEnv())
	}

	// A child holding one environment it swapped away from, with the scratch a
	// command minted there while it was still the child's own.
	childWithAbandonedScratch := func(t *testing.T) (*Session, string) {
		t.Helper()
		child, err := NewSession(client, parent.currentProfile(), parentLocal.WithWorkingDirectory(t.TempDir()), SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true},
		})
		if err != nil {
			t.Fatalf("NewSession on the child's clone: %v", err)
		}
		child.ownsEnv = true
		abandoned := parentLocal.WithWorkingDirectory(t.TempDir())
		if _, err := abandoned.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
			t.Fatalf("ExecCommand on the abandoned environment: %v", err)
		}
		scratch := abandoned.SessionScratchDir()
		if scratch == "" {
			t.Fatal("the abandoned environment minted no session scratch, so there is nothing to settle")
		}
		if !scratchLeaseHeld(t, scratch) {
			t.Fatal("the abandoned environment's scratch lease is not held before the teardown")
		}
		child.mu.Lock()
		child.abandonedEnvs = append(child.abandonedEnvs, abandoned)
		child.mu.Unlock()
		return child, scratch
	}

	child, scratch := childWithAbandonedScratch(t)
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })

	teardownChildSession(context.Background(), child)

	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Errorf("a child's abandoned scratch %s survived its teardown (stat: %v), want it removed", scratch, err)
	}
}

// assertScratchSettledAtEnd checks what a session end does to one scratch: a
// named one (in a root's scratch tree) is kept for the root's archive
// with its lease released, and a disposable one is removed.
func assertScratchSettledAtEnd(t *testing.T, name, dir string) {
	t.Helper()
	if filepath.Base(filepath.Dir(filepath.Dir(dir))) == "scratch" {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("the end removed the %s named scratch %s, which is kept until its root is archived: %v", name, dir, err)
		} else if scratchLeaseHeld(t, dir) {
			t.Errorf("the %s named scratch %s lease is still held after the end", name, dir)
		}
		return
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("the end left the %s disposable scratch %s: %v", name, dir, err)
	}
}
