package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/llm"
)

// Task 20: real liveWorkUnder plumbing (spec §5 remove step 4, §7
// liveWorkUnder). These tests exercise the production scan directly — real
// background shell jobs and real live subagent envs — never the
// worktreeLiveWorkStub test seam
// (session_tools_worktree_remove_test.go's stub tests cover the guard CALL
// site only).
//
// The subject throughout is evener's own guard: what liveWorkUnder enumerates from
// evener's shell jobs, stable delegate descriptors, and subagent envs, and how
// remove and sweep respond to it.
// The blockers stay real (real background shell jobs, real child sessions); only
// the lane the guard is asked about is built on the scripted git boundary
// (scriptedLaneRepo, driven through wtRepo's shared operation helpers). See
// docs/developing-evener/testing.md for the rule.

// --- real background shell job ---

// TestWorktreeRemove_LiveWorkGuardRefusesRealBackgroundShellJob covers the
// brief's core failing-test list: a background shell job launched with its
// working dir rooted exactly at the worktree records that launch workdir,
// liveWorkUnder finds it, and remove refuses even after the session has
// since switched elsewhere (spec §5 remove step 4: "A child may have been
// started with a working dir under a worktree while the parent has already
// switched elsewhere").
func TestWorktreeRemove_LiveWorkGuardRefusesRealBackgroundShellJob(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	// Launch the background shell job exactly the way the registered shell
	// tool does (session_tools_shell.go): WorkingDir comes from the executing
	// env, not the model. The session is currently inside the lane, so this
	// is the "equal to path" case.
	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}

	// Switch elsewhere: the parent leaves the lane, but the background job's
	// recorded launch workdir still points at it.
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err == nil {
		t.Fatal("expected remove to be refused by the live shell job")
	} else if !strings.Contains(err.Error(), shellRes.JobID) {
		t.Errorf("error should surface the live job id, got: %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the live shell job: %v", statErr)
	}

	// Stop the job; once it has left jm.running, remove proceeds.
	if _, err := r.s.jobManager.stop(shellRes.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitForShellDone(t, r.s.jobManager, shellRes.JobID)
	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove after the shell job stopped: %v", err)
	}
}

// --- real live subagent env ---

// TestWorktreeRemove_LiveWorkGuardRefusesLiveSubagentEnv covers the brief's
// "subagent envs enumerated too": a live subagent (no delegate job record —
// plain subagents mint none, subagents.go) rooted under (not at) the
// worktree still refuses removal, and it does so via the child's CURRENT
// env, not a launch-time snapshot.
func TestWorktreeRemove_LiveWorkGuardRefusesLiveSubagentEnv(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	// sub.id mirrors production (subagents.go: "id: subSess.id") — liveWorkUnder
	// reports the live CHILD SESSION's id (child.id), the identifier that
	// actually appears in job records and tool-visible ids, not an arbitrary
	// subagent-local label.
	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	sub := &subagent{id: child.id, sess: child}
	r.s.subagents.track(sub)

	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err == nil {
		t.Fatal("expected remove to be refused by the live subagent env")
	} else if !strings.Contains(err.Error(), child.id) {
		t.Errorf("error should surface the live subagent id %q, got: %v", child.id, err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the live subagent: %v", statErr)
	}

	r.s.subagents.remove(child.id)
	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove after untracking the subagent: %v", err)
	}
}

// --- negative: unrelated live work must not false-positive ---

// TestWorktreeRemove_LiveWorkGuardIgnoresUnrelatedWork checks a live shell
// job rooted in a SIBLING worktree lane (a different worktree under the same
// Project.ID); that unrelated sibling shell job does not block removing the
// target lane.
func TestWorktreeRemove_LiveWorkGuardIgnoresUnrelatedWork(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	target, err := r.create(t, map[string]any{"name": "target-lane"})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	targetPath := target["path"].(string)
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	sibling, err := r.create(t, map[string]any{"name": "sibling-lane"})
	if err != nil {
		t.Fatalf("create sibling: %v", err)
	}
	siblingPath := sibling["path"].(string)

	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}
	t.Cleanup(func() {
		_, _ = r.s.jobManager.stop(shellRes.JobID)
	})
	if siblingPath != env.WorkingDirectory() {
		t.Fatalf("sibling lane path mismatch: %q vs %q", siblingPath, env.WorkingDirectory())
	}

	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit sibling: %v", err)
	}
	if _, err := r.removeOp(t, map[string]any{"name": "target-lane"}); err != nil {
		t.Fatalf("remove target-lane refused by unrelated live work: %v", err)
	}
	if _, statErr := os.Stat(targetPath); statErr == nil {
		t.Errorf("target-lane still present after a clean remove")
	}
}

// TestWorktreeLiveWorkUnder_SkipsSubagentEmptyWorkingDirectory covers
// liveWorkUnder's defensive skip for a tracked subagent whose env reports an
// empty WorkingDirectory() — a state a real LocalExecutionEnvironment never
// produces (RootDir is always non-empty), but reachable via any other
// ExecutionEnvironment implementation, so the scan must not treat "" as a
// (false) match against every target path via identifier.PathUnder's "under root"
// arithmetic. A SECOND, genuinely live subagent rooted under the target lane
// is tracked alongside it to prove the skip doesn't swallow real live work.
//
// The sibling branch (a tracked subagent whose env is nil) is not exercised
// here: forcing that state by directly nilling a live *Session's env field
// breaks the session's OTHER invariants (session_lifecycle.go's close path
// dereferences the env unconditionally and panics), so it is not a state a
// real *Session can safely reach — see the doc comment on that branch in
// liveWorkUnder itself.
func TestWorktreeLiveWorkUnder_SkipsSubagentEmptyWorkingDirectory(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	emptyWDChild := newSession(t, withDir(r.mainRoot), withConfig(worktreeTestSessionConfig()))
	emptyWDChild.mu.Lock()
	emptyWDChild.env = &timeoutEnv{wd: ""}
	emptyWDChild.mu.Unlock()
	r.s.subagents.track(&subagent{id: emptyWDChild.id, sess: emptyWDChild})
	t.Cleanup(func() { r.s.subagents.remove(emptyWDChild.id) })
	// Restore a real env before the session's own Close() cleanup runs.
	t.Cleanup(func() {
		emptyWDChild.mu.Lock()
		emptyWDChild.env = execenv.NewLocalExecutionEnvironment(r.mainRoot)
		emptyWDChild.mu.Unlock()
	})

	liveChild := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	r.s.subagents.track(&subagent{id: liveChild.id, sess: liveChild})
	t.Cleanup(func() { r.s.subagents.remove(liveChild.id) })

	live := r.s.liveWorkUnder(path)
	found := false
	for _, l := range live {
		if strings.Contains(l, liveChild.id) {
			found = true
		}
		if strings.Contains(l, emptyWDChild.id) {
			t.Errorf("liveWorkUnder reported the empty-WorkingDirectory subagent: %v", live)
		}
	}
	if !found {
		t.Errorf("liveWorkUnder = %v, want it to still find the genuinely live subagent %s", live, liveChild.id)
	}
}

// --- remove refusal legibility: dispose hint ---

func seedStableRetainedDelegateAtPath(t *testing.T, s *Session, path, isolation string) (delegateID, childID string) {
	t.Helper()
	c := s.delegateController
	delegateID = c.newDelegateID()
	childID = "child-" + delegateID
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   childID,
		TranscriptRef:    bucketref.RefFor("", childID),
		OwnerSessionID:   s.id,
		VisibleSessionID: s.id,
		Task:             "stable retained fixture",
		AgentType:        "default",
		ToolNameCeiling:  []string{"communicate"},
		WorkingDir:       path,
		LocalEnvPolicy:   "default",
		Isolation:        isolation,
		Resumable:        true,
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append delegate: %v", err)
	}
	return delegateID, childID
}

// TestWorktreeRemove_RetainedIdleDelegate_SuggestsDispose covers the brief's
// refusal-copy deliverable (spec §P1 step 3): when remove is blocked ONLY by
// retained, idle delegate children, the refusal names the delegate id and
// suggests `manage_worktree op=dispose id=<dlg_…>` instead of dead-ending the
// caller with an opaque "live work" refusal it (correctly) will not bypass.
// force is deliberately false here: this pins the HINT text on the plain
// refusal path. WS8 Task 2's force-cascade tests
// (session_tools_worktree_remove_force_dispose_test.go) cover what force:true
// does instead — it attempts the sanctioned dispose cascade rather than just
// suggesting it, so the stable retained descriptor remains scoped to these
// hint-text assertions.
func TestWorktreeRemove_RetainedIdleDelegate_SuggestsDispose(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	delegateID, childID := seedStableRetainedDelegateAtPath(t, r.s, nested, "worktree")

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": false})
	if err == nil {
		t.Fatal("expected remove to be refused by the retained idle delegate")
	}
	msg := err.Error()
	if !strings.Contains(msg, childID) {
		t.Errorf("refusal should still name the blocker %q, got: %v", childID, msg)
	}
	if !strings.Contains(msg, delegateID) {
		t.Errorf("refusal should name the delegate id %q, got: %v", delegateID, msg)
	}
	if !strings.Contains(msg, "op=dispose") {
		t.Errorf("refusal should suggest op=dispose, got: %v", msg)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane should remain after refusal: %v", err)
	}
}

// TestWorktreeRemove_RetainedIdleSubagent_NoDisposeHint keeps an unowned
// retained idle subagent as a removal blocker without suggesting an operation
// that can only reclaim an isolated worktree lane.
func TestWorktreeRemove_RetainedIdleSubagent_NoDisposeHint(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	r.s.subagents.track(&subagent{id: child.id, sess: child})

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil {
		t.Fatal("expected remove to be refused by the retained ordinary delegate")
	}
	msg := err.Error()
	if !strings.Contains(msg, child.id) {
		t.Errorf("refusal should still name the blocker %q, got: %v", child.id, msg)
	}
	if strings.Contains(msg, "op=dispose") {
		t.Errorf("ordinary delegate must not get a dispose hint, got: %v", msg)
	}
}

// TestWorktreeRemove_RunningBlocker_NoDisposeHint confirms the hint fires ONLY
// when every blocker is a retained idle delegate: a genuine running shell under
// the lane (alongside the retained delegate) leaves the generic refusal in
// place, since disposing the idle delegate would not clear the running work.
func TestWorktreeRemove_RunningBlocker_NoDisposeHint(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}

	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}
	t.Cleanup(func() { _, _ = r.s.jobManager.stop(shellRes.JobID) })
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	_, _ = seedStableRetainedDelegateAtPath(t, r.s, nested, "worktree")

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil {
		t.Fatal("expected remove to be refused")
	}
	if strings.Contains(err.Error(), "op=dispose") {
		t.Errorf("running shell blocker must NOT get a dispose hint, got: %v", err)
	}
}

// TestWorktreeRemove_RetainedIdleSharedDelegate_ForceRetiresIt covers #1610: a
// lane that hosted the caller's own shared-workspace delegates (the default
// isolation, no lane of their own) could never be removed. The retained-idle
// children were reported honestly as blockers, but neither the dispose hint nor
// remove's force cascade could resolve them, because resolution only knew
// worktree-isolated delegates. Force now retires exactly those children —
// owned, retained-idle, shared-workspace, recorded working directory under the
// lane — and closes their durable resumability before tearing the process down.
func TestWorktreeRemove_RetainedIdleSharedDelegate_ForceRetiresIt(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	delegateID := seedRetainedSharedDelegateAtPath(t, r.s, child, nested)

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": false})
	if err == nil {
		t.Fatal("expected remove to be refused by the retained idle shared delegate")
	}
	msg := err.Error()
	if !strings.Contains(msg, child.id) {
		t.Errorf("refusal should name the blocker %q, got: %v", child.id, msg)
	}
	if !strings.Contains(msg, "force") {
		t.Errorf("refusal should point at the force cascade, got: %v", msg)
	}
	if strings.Contains(msg, "op=dispose") {
		t.Errorf("a shared-workspace child has no lane to dispose; got: %v", msg)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane should remain after refusal: %v", err)
	}

	res, err = r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err != nil {
		t.Fatalf("force remove of a lane with a retained idle shared delegate: %v", err)
	}
	if r.s.subagents.get(child.id) != nil {
		t.Fatal("retained shared-workspace subagent stayed tracked after the force cascade")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	if aggregate.Resumable || aggregate.NotResumableReason == "" {
		t.Fatalf("shared delegate after lane removal = %#v, want permanently closed with %q", aggregate, sharedWorkspaceLaneRemovalReason)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("lane still present after the force cascade")
	}
	if warning, _ := res["warning"].(string); warning == "" {
		t.Fatal("remove result carries no warning for the retired shared-workspace child")
	}
}

// newSharedRetainedLane builds a clean lane with one retained-idle shared
// delegate whose working directory is under it.
func newSharedRetainedLane(t *testing.T) (*wtRepo, string, *Session, string) {
	t.Helper()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	delegateID := seedRetainedSharedDelegateAtPath(t, r.s, child, nested)
	return r, path, child, delegateID
}

// TestWorktreeRemove_RetainedIdleSharedDelegate_ArmedWatchRefusesRetirement
// mirrors the isolated-delegate disposal guard: closing the receiver while an
// armed or pending watch still targets it leaves a registration that outlives
// the child and fails its later deliveries.
func TestWorktreeRemove_RetainedIdleSharedDelegate_ArmedWatchRefusesRetirement(t *testing.T) {
	t.Parallel()
	r, path, child, delegateID := newSharedRetainedLane(t)
	key := watchKey{
		VisibleSessionID:   r.s.id,
		Target:             "job_source",
		SendTo:             watch.StableReceiverTarget,
		ReceiverSessionID:  child.id,
		ReceiverDelegateID: delegateID,
	}
	cfg := &watchConfig{
		watchID:            "w1",
		target:             "job_source",
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  child.id,
		receiverDelegateID: delegateID,
		stableReceiver:     true,
	}
	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches.Put(key, cfg)
	r.s.jobManager.mu.Unlock()

	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err == nil {
		t.Fatal("remove retired a shared-workspace child that was the target of an armed watch")
	}
	if r.s.subagents.get(child.id) == nil {
		t.Fatal("watched shared-workspace child was retired")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lane was removed while its child was watched: %v", err)
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	if !aggregate.Resumable {
		t.Fatal("watched shared-workspace child had its resumability closed")
	}

	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches.Remove(key)
	r.s.jobManager.mu.Unlock()
	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err != nil {
		t.Fatalf("remove after clearing the watch: %v", err)
	}
	if r.s.subagents.get(child.id) != nil {
		t.Fatal("shared-workspace child stayed tracked after the watch was cleared")
	}
}

// TestWorktreeRemove_RetainedIdleSharedDelegate_CompetingActivityRefused pins
// the disposal gate at the point of effect: a notification drive or finalizer
// that started after the live-work scan must refuse retirement rather than be
// torn down underneath. The gate is acquired atomically with the quiescence
// check, so the refusal holds for both states.
func TestWorktreeRemove_RetainedIdleSharedDelegate_CompetingActivityRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(*subagent)
	}{
		{"notification drive", func(sub *subagent) { sub.driving = true }},
		{"finalizer", func(sub *subagent) { sub.finalizing = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, path, child, delegateID := newSharedRetainedLane(t)
			sub := r.s.subagents.get(child.id)
			if sub == nil {
				t.Fatal("shared child was not tracked")
			}
			sub.mu.Lock()
			tc.set(sub)
			sub.mu.Unlock()

			if err := r.s.retireRetainedSharedChild(context.Background(), path, child.id); err == nil {
				t.Fatalf("retirement proceeded while a %s was in flight", tc.name)
			}
			if r.s.subagents.get(child.id) == nil {
				t.Fatalf("child was retired while a %s was in flight", tc.name)
			}
			aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
			if !aggregate.Resumable {
				t.Fatalf("child resumability closed while a %s was in flight", tc.name)
			}

			sub.mu.Lock()
			sub.driving, sub.finalizing = false, false
			sub.mu.Unlock()
			if err := r.s.retireRetainedSharedChild(context.Background(), path, child.id); err != nil {
				t.Fatalf("retirement after the %s settled: %v", tc.name, err)
			}
			if r.s.subagents.get(child.id) != nil {
				t.Fatalf("child stayed tracked after the %s settled", tc.name)
			}
		})
	}
}

// seedRetainedSharedDelegateAtPath seeds a durable shared-workspace delegate
// descriptor for child and tracks the child as its resident retained subagent,
// the production shape liveWorkUnder reports: a child whose recorded working
// directory is under the lane, with no isolation lane of its own.
func seedRetainedSharedDelegateAtPath(t *testing.T, s *Session, child *Session, path string) (delegateID string) {
	t.Helper()
	c := s.delegateController
	delegateID = c.newDelegateID()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   child.id,
		TranscriptRef:    bucketref.RefFor("", child.id),
		OwnerSessionID:   s.id,
		VisibleSessionID: s.id,
		Task:             "shared retained fixture",
		AgentType:        "default",
		ToolNameCeiling:  []string{"communicate"},
		WorkingDir:       path,
		LocalEnvPolicy:   "default",
		Resumable:        true,
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append shared delegate: %v", err)
	}
	child.owningDelegateID = delegateID
	s.subagents.track(&subagent{id: child.id, sess: child, stableDescriptor: &descriptor})
	return delegateID
}

// --- real sweep plumbing (not the stub) ---

// TestWorktreeSweep_Sweep1_SkipsLiveRealBackgroundShellJob mirrors
// TestWorktreeSweep_Sweep1_SkipsLiveViaStub but drives a real background
// shell job through the same liveWorkUnder scan remove uses, confirming
// sweep's call site (session_tools_worktree.go's sweep 1) sees the real
// plumbing too, not just the stub seam.
func TestWorktreeSweep_Sweep1_SkipsLiveRealBackgroundShellJob(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "live-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	e := findSweepEntry(t, sweepEntries(t, out, "skipped"), "live-lane")
	if e == nil {
		t.Fatal("live-lane not reported skipped")
	}
	reason, _ := e["reason"].(string)
	if !strings.Contains(reason, shellRes.JobID) {
		t.Errorf("reason = %q, want it to surface the live job id", reason)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("live-work worktree removed by sweep: %v", statErr)
	}

	if _, err := r.s.jobManager.stop(shellRes.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitForShellDone(t, r.s.jobManager, shellRes.JobID)

	out2, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep after the shell job stopped: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out2, "removed"), "live-lane") == nil {
		t.Fatal("live-lane not collected once the live shell job stopped")
	}
}

// ---------------------------------------------------------------------------
// isDelegateID
// ---------------------------------------------------------------------------

func TestIsDelegateID(t *testing.T) {
	t.Parallel()
	tests := []struct {
		id   string
		want bool
	}{
		{"dlg_abc123", true},
		{"dlg_", true},
		{"dlg_034BxDnVFQ8wWCICfOqgk5", true},
		{"job_abc", false},
		{"abc123", false},
		{"", false},
		{"DLG_abc", false}, // case sensitive
		{" dlg_abc", false},
	}
	for _, tc := range tests {
		if got := isDelegateID(tc.id); got != tc.want {
			t.Errorf("isDelegateID(%q) = %v, want %v", tc.id, got, tc.want)
		}
	}
}

// ---------------------------------------------------------------------------
// disposeAlreadyDisposedGone
// ---------------------------------------------------------------------------

func TestDisposeAlreadyDisposedGone(t *testing.T) {
	t.Parallel()
	t.Run("not-exist error", func(t *testing.T) {
		result := disposeAlreadyDisposedGone("dlg_1", "/lane/path", os.ErrNotExist)
		if result.DelegateID != "dlg_1" {
			t.Fatalf("delegateID = %q", result.DelegateID)
		}
		if result.LanePath != "/lane/path" {
			t.Fatalf("lanePath = %q", result.LanePath)
		}
		if result.Branch != "dlg_1" {
			t.Fatalf("branch = %q", result.Branch)
		}
		if !result.AlreadyDisposed {
			t.Fatalf("expected alreadyDisposed=true")
		}
		if !strings.Contains(result.Message, "already gone") {
			t.Fatalf("message = %q", result.Message)
		}
	})
	t.Run("other error", func(t *testing.T) {
		result := disposeAlreadyDisposedGone("dlg_2", "/path", errors.New("permission denied"))
		if !result.AlreadyDisposed {
			t.Fatalf("expected alreadyDisposed=true")
		}
		if !strings.Contains(result.Message, "permission denied") {
			t.Fatalf("expected error message in: %q", result.Message)
		}
		if !strings.Contains(result.Message, "could not be read") {
			t.Fatalf("expected 'could not be read' in: %q", result.Message)
		}
	})
}

// ---------------------------------------------------------------------------
// stableWorktreeDisposalReason constant
// ---------------------------------------------------------------------------

func TestStableWorktreeDisposalReason(t *testing.T) {
	t.Parallel()
	if stableWorktreeDisposalReason != "isolation_disposed" {
		t.Fatalf("stableWorktreeDisposalReason = %q", stableWorktreeDisposalReason)
	}
}

// ---------------------------------------------------------------------------
// subtreeWatchesTargeting with nil jobManager and no subagents
// ---------------------------------------------------------------------------

func TestSubtreeWatchesTargetingNoJobManager(t *testing.T) {
	t.Parallel()
	s := &Session{
		subagents: &subagentManager{},
	}
	// jobManager is nil, subagents is initialized but empty
	if s.subtreeWatchesTargeting("dlg_test", "") {
		t.Fatalf("expected false with no jobManager or subagents")
	}
}

// ---------------------------------------------------------------------------
// jobManager.watchesTargeting with no watches
// ---------------------------------------------------------------------------

func TestWatchesTargetingEmpty(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	// Call watchesTargeting — it will lock jm.mu and iterate the empty watch registry
	if jm.watchesTargeting("dlg_test", "") {
		t.Fatalf("expected false with empty watches")
	}
}

// ---------------------------------------------------------------------------
// disposeAlreadyDisposedGone: verifies Branch is set to the delegate id
// ---------------------------------------------------------------------------

func TestDisposeAlreadyDisposedGoneBranch(t *testing.T) {
	t.Parallel()
	result := disposeAlreadyDisposedGone("dlg_branch_test", "/path", os.ErrNotExist)
	if result.Branch != "dlg_branch_test" {
		t.Fatalf("branch = %q, want 'dlg_branch_test'", result.Branch)
	}
}

// TestWorktreeDispose_CleansResidentPointerWhenCleanupKeepsLane covers the
// retry path after cleanup preserves late dirty residue: the first dispose
// tears the child down but keeps the lane, so it must clear the controller's
// exact runtime pointer or the retry sees an untracked resident runtime.
func TestWorktreeDispose_CleansResidentPointerWhenCleanupKeepsLane(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	_, childID := attachResidentUnlockChild(t, r, delegateID)
	r.s.worktree.Seams.DisposeBeforeRemove = func(path string) {
		_ = os.WriteFile(filepath.Join(path, "late-dirty.txt"), []byte("late\n"), 0o644)
	}

	if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("first dispose: %v", err)
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("first dispose should keep the late-dirty lane: %v", err)
	}
	if r.s.subagents.get(childID) != nil {
		t.Fatal("first dispose left the torn-down child in the subagent registry")
	}
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	untracked := live != nil && live.runtime != nil
	c.mu.Unlock()
	if untracked {
		t.Fatal("first dispose left the controller's resident runtime pointer in place")
	}

	if _, err := r.s.worktreeDispose(context.Background(), delegateID, worktree.DisposeOptions{ForceDirty: true}); err != nil {
		t.Fatalf("dispose retry after kept lane: %v", err)
	}
}

// ---------------------------------------------------------------------------
// isDelegateID + worktreeDispose validation (empty id)
// ---------------------------------------------------------------------------

func TestWorktreeDisposeEmptyID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// This will fail at beginDispose or earlier, depending on session state.
	// We can't easily call worktreeDispose without a valid Session, but
	// the validation for empty id happens before beginDispose.
	_, err := s.worktreeDispose(context.TODO(), "", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for empty id")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Fatalf("expected 'id is required' error, got %v", err)
	}
}

func TestWorktreeDisposeNonDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, err := s.worktreeDispose(context.TODO(), "not_a_delegate_id", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for non-delegate id")
	}
	if !strings.Contains(err.Error(), "not a delegate id") {
		t.Fatalf("expected 'not a delegate id' error, got %v", err)
	}
}

// The closing gate refuses the whole op before the controller is consulted.
func TestWorktreeDisposeRefusesOnClosingSession(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.closing = true
	_, err := s.worktreeDispose(context.TODO(), "dlg_valid", worktree.DisposeOptions{})
	if err == nil {
		t.Fatal("expected a refusal on a closing session")
	}
	if !strings.Contains(err.Error(), "session is closing") {
		t.Fatalf("expected closing refusal, got %v", err)
	}
}

// A refused admission must release the close-gate registration it took:
// Close() joins disposeWG before draining, so a registration leaked by a
// refusal would hang the session's teardown forever.
func TestWorktreeDisposeRefusedAdmissionReleasesCloseGate(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := s.worktreeDispose(context.TODO(), "dlg_never_seeded", worktree.DisposeOptions{}); err == nil {
		t.Fatal("expected a refusal for an unseeded delegate id")
	}
	done := make(chan struct{})
	go func() {
		s.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not return after a refused admission; the close-gate registration leaked")
	}
}

func TestWorktreeDisposeWhitespaceID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// Whitespace-only id should be trimmed to empty
	_, err := s.worktreeDispose(context.TODO(), "   ", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error for whitespace id")
	}
	if !strings.Contains(err.Error(), "id is required") {
		t.Fatalf("expected 'id is required' after trim, got %v", err)
	}
}

func TestWorktreeDisposeValidDelegateID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	// A valid delegate id passes the id check but fails at disposeDelegateLane
	// since delegateController is nil
	_, err := s.worktreeDispose(context.TODO(), "dlg_abc123", worktree.DisposeOptions{})
	if err == nil {
		t.Fatalf("expected error (session not initialized)")
	}
	// Should fail at delegateController nil check, not at id validation
	if strings.Contains(err.Error(), "id is required") || strings.Contains(err.Error(), "not a delegate id") {
		t.Fatalf("should not fail on id validation for valid delegate id: %v", err)
	}
	if !strings.Contains(err.Error(), "delegate controller is unavailable") {
		t.Fatalf("expected controller unavailable error, got %v", err)
	}
}

var _ = fmt.Sprintf

// TestWatchesTargeting_SendMatch covers the cfg.send.To == id branch (lines 422-424).
func TestWatchesTargeting_SendMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send: &watch.Send{To: "dlg_target"},
	})
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for send.To match")
	}
}

// TestWatchesTargeting_PendingMatch covers the cfg.pending match branch (lines 425-428).
func TestWatchesTargeting_PendingMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	})
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for pending match")
	}
}

// TestWatchesTargeting_TerminalFlushMatch covers the terminalFlush match branch (lines 431-435).
func TestWatchesTargeting_TerminalFlushMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		pending: map[jobstore.WatchSendKey]*jobstore.WatchSendState{
			{ResolvedSendTo: "dlg_target"}: {},
		},
	}
	jm := &jobManager{}
	jm.watches.MarkDetached(cfg)
	if !jm.watchesTargeting("dlg_target", "") {
		t.Fatal("expected true for terminalFlush match")
	}
}

// TestWatchesTargeting_ReceiverMatch covers the watchConfigMatchesReceiver
// branch (#695): a stable-receiver watch's send.To is the
// stableWatchReceiverTarget sentinel, never the delegate id, so only
// receiver-identity matching catches it.
func TestWatchesTargeting_ReceiverMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	if !jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for receiver-identity match despite sentinel send.To")
	}
}

// TestWatchesTargeting_ReceiverSessionMismatch covers watchConfigMatchesReceiver
// requiring BOTH receiverSessionID and receiverDelegateID: a delegate-id match
// alone, with the wrong session, must not count as targeting.
func TestWatchesTargeting_ReceiverSessionMismatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "other-session",
		receiverDelegateID: "dlg_target",
	})
	if jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: receiverDelegateID matches but receiverSessionID does not")
	}
}

// TestWatchesTargeting_TerminalFlushReceiverMatch covers the receiver-identity
// check in the terminalFlush loop.
func TestWatchesTargeting_TerminalFlushReceiverMatch(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	}
	jm := &jobManager{}
	jm.watches.MarkDetached(cfg)
	if !jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for terminalFlush receiver-identity match")
	}
}

// TestSubtreeWatchesTargeting_ReceiverMatchInSubagent covers receiverSessionID
// propagating unchanged through the subagent recursion (#695): a
// receiver-routed watch armed in a subagent's own job manager must still be
// found from the ancestor's subtree scan.
func TestSubtreeWatchesTargeting_ReceiverMatchInSubagent(t *testing.T) {
	t.Parallel()
	childJM := &jobManager{}
	childJM.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  "child-session",
		receiverDelegateID: "dlg_target",
	})
	child := &Session{
		jobManager: childJM,
		subagents:  &subagentManager{},
	}
	s := &Session{
		subagents: &subagentManager{},
	}
	s.subagents.children.Track("child-session", &subagent{sess: child})
	if !s.subtreeWatchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected true for a receiver-routed watch armed in a subagent's job manager")
	}
}

// TestWatchesTargeting_DescendantReceiverClassDoesNotMatch pins a KNOWN,
// verified-benign gap surfaced by the #695 adversarial review (round 2):
// configureDescendantReceiverWatch (session_tools_jobs.go) always stamps an
// empty receiverDelegateID (session.ID() only, never owningDelegateID), so
// watchConfigMatchesReceiver -- which requires both fields -- can never match
// this class here, regardless of receiverSessionID. This is intentionally
// left uncaught: the watch lives in the owner descendant's own job manager,
// which Session.close's subagent cascade tears down synchronously within the
// same dispose call (see TestDescendantReceiverWatchSurvivesJobManagerClose
// for the proof that its delivery closure cannot fire afterward). If this
// test starts failing because receiverDelegateID stops being empty for this
// class, the doc comment on watchesTargeting needs re-reviewing, not just
// this assertion.
func TestWatchesTargeting_DescendantReceiverClassDoesNotMatch(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	jm.watches.Put(watchKey{Target: "job_1"}, &watchConfig{
		receiverSessionID:  "child-session",
		receiverDelegateID: "", // configureDescendantReceiverWatch's actual shape
	})
	if jm.watchesTargeting("dlg_target", "child-session") {
		t.Fatal("expected false: the descendant-receiver class always carries an empty receiverDelegateID and cannot match here today")
	}
}

// These tests cover the dispose-only manage_worktree surface (delegate-lane
// disposal spec §P1 "Availability"; test 17):
//
//   - leaf delegate (allowance 0)                 -> no manage_worktree at all
//   - non-isolated coordinator (allowance>0)      -> full tool incl. dispose
//   - isolated coordinator (allowance>0, worktree) -> dispose-only variant:
//       schema op enum lists only "dispose"; every other op refused in-handler
//       with the isolation rationale; dispose itself proceeds to its ladder.
//
// Both the spawn and restore paths run initSessionState, so a subagent session
// built directly with the spawn config exercises the same chokepoint.

func newSubagentSessionForAvailability(t *testing.T, isolation string, allowance int) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	cfg := SessionConfig{
		MaxSubagentDepth: 3,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	cfg.spawn.parentSessionID = "parent-session-id"
	cfg.spawn.depth = 1
	cfg.spawn.delegationAllowance = allowance
	cfg.spawn.isolation = isolation
	s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func manageWorktreeOpEnum(t *testing.T, def llm.ToolDefinition) []string {
	t.Helper()
	props, ok := def.Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("manage_worktree parameters missing properties: %+v", def.Parameters)
	}
	op, ok := props["operation"].(map[string]any)
	if !ok {
		t.Fatalf("manage_worktree missing operation property: %+v", props)
	}
	rawEnum, ok := op["enum"].([]string)
	if !ok {
		t.Fatalf("manage_worktree operation enum not []string: %+v", op["enum"])
	}
	return rawEnum
}

func TestWorktreeAvailability_LeafDelegateHasNoTool(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "", 0)
	if s.reg.Get("manage_worktree") != nil {
		t.Error("leaf delegate (allowance 0) must not have manage_worktree at all")
	}
}

func TestWorktreeAvailability_LeafIsolatedDelegateHasNoTool(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 0)
	if s.reg.Get("manage_worktree") != nil {
		t.Error("isolated leaf delegate (allowance 0) must not have manage_worktree at all")
	}
}

func TestWorktreeAvailability_NonIsolatedCoordinatorHasFullTool(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("non-isolated coordinator (allowance>0) must have the full manage_worktree tool")
	}
	enum := manageWorktreeOpEnum(t, rt.Definition)
	for _, want := range []string{"create", "list", "switch", "exit", "remove", "sweep", "unlock", "dispose"} {
		if !slices.Contains(enum, want) {
			t.Errorf("full tool op enum %v missing %q", enum, want)
		}
	}
}

func TestWorktreeAvailability_IsolatedCoordinatorHasDisposeOnlyVariant(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("isolated coordinator (allowance>0) must have the dispose-only manage_worktree surface")
	}
	enum := manageWorktreeOpEnum(t, rt.Definition)
	if len(enum) != 1 || enum[0] != "dispose" {
		t.Fatalf("dispose-only variant op enum = %v, want exactly [\"dispose\"]", enum)
	}
}

func TestWorktreeAvailability_IsolatedCoordinatorRefusesNonDisposeOps(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("isolated coordinator must have the dispose-only surface")
	}
	env := s.currentEnv()
	for _, op := range []string{"create", "list", "switch", "exit", "remove", "sweep", "unlock"} {
		_, err := rt.Exec(context.Background(), env, map[string]any{"operation": op, "name": "x"})
		if err == nil {
			t.Errorf("op %q on the dispose-only surface must be refused in-handler", op)
			continue
		}
		if !strings.Contains(err.Error(), "isolation worktree lane") {
			t.Errorf("op %q refusal = %q, want the isolation rationale", op, err.Error())
		}
	}
}

func TestWorktreeAvailability_IsolatedCoordinatorDisposePassesGate(t *testing.T) {
	t.Parallel()
	s := newSubagentSessionForAvailability(t, "worktree", 1)
	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("isolated coordinator must have the dispose-only surface")
	}
	// dispose with an unknown id must reach the dispose ladder (not the surface
	// gate). Assert the error is NOT the surface refusal.
	_, err := rt.Exec(context.Background(), s.currentEnv(), map[string]any{"operation": "dispose", "id": "dlg_nonexistent"})
	if err != nil && strings.Contains(err.Error(), "isolation worktree lane") {
		t.Errorf("dispose must pass the surface gate; got surface refusal: %v", err)
	}
}

// initSessionState is the shared chokepoint for spawn AND restore, so a
// restored worktree-isolated coordinator must be served the same dispose-only
// variant (spec §P1 "Availability"; test 17 restore-path case).
func TestWorktreeAvailability_IsolatedCoordinatorDisposeOnlyAfterRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	cfg := SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 3,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	cfg.spawn.parentSessionID = "parent-session-id"
	cfg.spawn.depth = 1
	cfg.spawn.delegationAllowance = 1
	cfg.spawn.isolation = "worktree"
	s, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := s.Meta()
	s.Close()

	restoreCfg := RestoreSessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
	restoreCfg.spawn.parentSessionID = "parent-session-id"
	restoreCfg.spawn.depth = 1
	restoreCfg.spawn.delegationAllowance = 1
	restoreCfg.spawn.isolation = "worktree"
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })

	rt := restored.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("restored isolated coordinator must have the dispose-only manage_worktree surface")
	}
	enum := manageWorktreeOpEnum(t, rt.Definition)
	if len(enum) != 1 || enum[0] != "dispose" {
		t.Fatalf("restored dispose-only variant op enum = %v, want exactly [\"dispose\"]", enum)
	}
	_, err = rt.Exec(context.Background(), restored.currentEnv(), map[string]any{"operation": "create", "name": "x"})
	if err == nil || !strings.Contains(err.Error(), "isolation worktree lane") {
		t.Errorf("restored surface must refuse create with the isolation rationale, got: %v", err)
	}
}

// Guard the pure schema shape independently of session wiring.
func TestDefManageWorktreeDisposeOnly_SchemaListsOnlyDispose(t *testing.T) {
	t.Parallel()
	def := tool.DefManageWorktreeDisposeOnly()
	if def.Name != "manage_worktree" {
		t.Errorf("dispose-only variant name = %q, want manage_worktree (same tool name)", def.Name)
	}
	enum := manageWorktreeOpEnum(t, def)
	if len(enum) != 1 || enum[0] != "dispose" {
		t.Fatalf("dispose-only variant op enum = %v, want exactly [\"dispose\"]", enum)
	}
}

// unlockThroughTool drives the registered manage_worktree tool, so the test
// covers the schema/dispatch wiring as well as the operation body.
func (r *wtRepo) unlockThroughTool(t *testing.T, id string) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "unlock", "id": id})
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("unlock result is %T, want map[string]any", out)
	}
	return m, nil
}

// attachResidentUnlockChild installs a resident runtime for a seeded delegate,
// the shape a delegate presents after its last generation finished but before
// the idle release evicted it.
func attachResidentUnlockChild(t *testing.T, r *wtRepo, delegateID string) (*Session, string) {
	t.Helper()
	child := newSession(t)
	c := r.s.delegateController
	c.mu.Lock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		c.mu.Unlock()
		t.Fatalf("delegate %s has no durable aggregate", delegateID)
	}
	childID := aggregate.Descriptor.ChildSessionID
	live := c.live[delegateID]
	if live == nil {
		live = &delegateLiveState{}
		c.live[delegateID] = live
	}
	// A finished generation has no open binding; the resident pointer is what
	// the unlock release must evict.
	live.binding = nil
	live.runtime = child
	c.evidenceVersion++
	c.mu.Unlock()

	r.s.subagents.mu.Lock()
	r.s.subagents.children.Track(childID, &subagent{id: childID, sess: child})
	r.s.subagents.mu.Unlock()
	t.Cleanup(func() { r.s.subagents.removeSession(childID, child) })
	return child, childID
}

func assertUnlockLaneStillLocked(t *testing.T, r *wtRepo, lanePath, delegateID string) {
	t.Helper()
	registered, locked, reason := r.laneLocked(t, lanePath)
	if !registered {
		t.Fatalf("lane %s is no longer registered", lanePath)
	}
	if !locked {
		t.Fatalf("lane %s lost its lock", lanePath)
	}
	m, ok := worktree.ParseMarker(reason)
	if !ok || m.DelegateID != delegateID || m.SessionID != r.s.id {
		t.Fatalf("lane lock reason = %q, want this parent's evener:dlg marker for %s", reason, delegateID)
	}
}

func TestManageWorktreeUnlock_ReleasesDelegateLaneWithoutRetiring(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	dirtyPath := filepath.Join(lanePath, "uncommitted-recovery.txt")
	if err := os.WriteFile(dirtyPath, []byte("work the parent must recover\n"), 0o600); err != nil {
		t.Fatalf("seed uncommitted lane work: %v", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)

	res, err := r.unlockThroughTool(t, delegateID)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if res["status"] != "unlocked" || res["id"] != delegateID || res["path"] != lanePath {
		t.Fatalf("unlock result = %#v, want status unlocked id/path for %s at %s", res, delegateID, lanePath)
	}
	registered, locked, _ := r.laneLocked(t, lanePath)
	if !registered {
		t.Fatal("unlock deregistered the lane")
	}
	if locked {
		t.Fatal("unlock left the delegate lane locked")
	}
	if _, err := os.Stat(lanePath); err != nil {
		t.Fatalf("lane directory is gone after unlock: %v", err)
	}
	if !r.branchExists(t, delegateID) {
		t.Fatal("unlock deleted the delegate branch")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	if !aggregate.Resumable || aggregate.NotResumableReason != "" {
		t.Fatalf("unlock closed resumability: resumable=%t reason=%q", aggregate.Resumable, aggregate.NotResumableReason)
	}
	if r.stableDisposalClosurePresent(t, delegateID) {
		t.Fatal("unlock marked the delegate disposed")
	}

	// The issue's outcome: after unlock the parent can switch in and read the
	// delegate's uncommitted work. switch takes the session marker, proving the
	// delegate's lock really is gone rather than merely hidden.
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "switch", "path": lanePath})
	if err != nil {
		t.Fatalf("switch into the unlocked lane: %v", err)
	}
	if status := out.(map[string]any)["status"]; status != "switched" {
		t.Fatalf("switch status = %v, want switched", status)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked || reason != worktree.FormatSessionMarker(r.s.id) {
		t.Fatalf("lane after switch = locked=%t reason=%q, want this session's marker", locked, reason)
	}
	got, err := os.ReadFile(dirtyPath)
	if err != nil || string(got) != "work the parent must recover\n" {
		t.Fatalf("uncommitted lane work after switch = %q err=%v", got, err)
	}
	if _, err := rt.Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit the recovered lane: %v", err)
	}
}

func TestManageWorktreeUnlock_RefusesWhenCallerIsNotTheParent(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	other := newSession(t)

	if _, err := other.worktreeUnlock(context.Background(), delegateID); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("unlock from a non-parent error = %v, want the ownership refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
}

func TestManageWorktreeUnlock_RefusesADelegateMarkerOwnedByAnotherParent(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	foreign := worktree.FormatDelegateMarker(delegateID, "some-other-parent")
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", foreign, lanePath)

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneLockNotOwned) {
		t.Fatalf("unlock on a foreign lock error = %v, want the parent-marker refusal", err)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked || reason != foreign {
		t.Fatalf("foreign lock = locked=%t reason=%q, want it untouched", locked, reason)
	}
}

func TestManageWorktreeUnlock_RefusesASessionMarker(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	wtGit(t, r.mainRoot, "worktree", "unlock", lanePath)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "evener:some-other-session", lanePath)

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneLockNotOwned) {
		t.Fatalf("unlock on a session marker error = %v, want the state-machine refusal", err)
	}
	_, locked, reason := r.laneLocked(t, lanePath)
	if !locked || reason != "evener:some-other-session" {
		t.Fatalf("session lock = locked=%t reason=%q, want it untouched", locked, reason)
	}
}

func TestManageWorktreeUnlock_RefusesARunningResidentChild(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	_, childID := attachResidentUnlockChild(t, r, delegateID)
	sub := r.s.subagents.get(childID)
	sub.mu.Lock()
	sub.running = true
	sub.mu.Unlock()
	t.Cleanup(func() {
		sub.mu.Lock()
		sub.running = false
		sub.mu.Unlock()
	})

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneBusy) {
		t.Fatalf("unlock with a running resident child error = %v, want the gate refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
	if r.s.subagents.get(childID) == nil {
		t.Fatal("refused unlock dropped the resident child")
	}
}

func TestManageWorktreeUnlock_RefusesAnUntrackedResidentRuntime(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	child := newSession(t)
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	live.binding = nil
	live.runtime = child
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		if live := c.live[delegateID]; live != nil && live.runtime == child {
			live.runtime = nil
		}
		c.mu.Unlock()
	})

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneRuntimeUntracked) {
		t.Fatalf("unlock with an untracked resident runtime error = %v, want the fail-closed refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
}

func TestManageWorktreeUnlock_RefusesWhileRuntimeReleaseIsInFlight(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	child := newSession(t)
	c := r.s.delegateController
	entries := []delegateRuntimeReclamationEntry{{delegateID: delegateID, runtime: child}}
	c.beginRuntimeReleaseInFlight(entries)
	t.Cleanup(func() { c.endRuntimeReleaseInFlight(entries) })

	_, err := r.unlockThroughTool(t, delegateID)
	if !errors.Is(err, errWorktreeLaneBusy) {
		t.Fatalf("unlock while a runtime release is in flight error = %v, want the handoff refusal", err)
	}
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
}

func TestClaimIdleRuntimeReleaseRefusesUnderLaneHandoff(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, _, _ := r.seedIsolationLane(t)
	attachResidentUnlockChild(t, r, delegateID)
	c := r.s.delegateController
	if admission := c.beginSubtreeLaneHandoff(delegateID); admission != laneHandoffAcquired {
		t.Fatalf("begin handoff admission = %v, want acquired", admission)
	}
	defer c.endSubtreeLaneHandoff(delegateID)

	claim, retryable, err := c.ClaimIdleRuntimeRelease(delegateID)
	if err != nil {
		t.Fatalf("claim idle runtime release under handoff: %v", err)
	}
	if claim != nil || !retryable {
		t.Fatalf("claim under handoff = (%v, retryable=%t), want nil and retryable", claim, retryable)
	}
}

// TestManageWorktreeUnlock_EvictsBeforeUnlockAndRetriesAfterSpentRelease covers
// #2066 (never hand the lane off while the child is resident) and #4530 (a
// release that consumed its one-time teardown pass and reported failure must
// not make every later unlock impossible).
func TestManageWorktreeUnlock_EvictsBeforeUnlockAndRetriesAfterSpentRelease(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, lanePath, _ := r.seedIsolationLane(t)
	child, childID := attachResidentUnlockChild(t, r, delegateID)

	lockedAtReleaseFailure := false
	restoreFault := setRetirementReleaseFault(func(point string) error {
		if point == "transcript_close" {
			// Observe the lock AT the failure, not after any compensating
			// re-lock: #2066 is about the window before the lane is released.
			_, locked, _ := r.laneLocked(t, lanePath)
			lockedAtReleaseFailure = locked
			return errors.New("injected resident-release failure")
		}
		return nil
	})
	_, err := r.unlockThroughTool(t, delegateID)
	restoreFault()
	if !errors.Is(err, errWorktreeRuntimeRelease) {
		t.Fatalf("unlock with a failing resident release error = %v, want the release failure", err)
	}
	if !lockedAtReleaseFailure {
		t.Fatal("unlock released the lane before the resident runtime release failed")
	}
	if !child.retirementTeardownSpent() {
		t.Fatal("first release failure did not consume the child's one-time teardown pass")
	}
	// #2066: the lock must still be held while the child is retained.
	assertUnlockLaneStillLocked(t, r, lanePath, delegateID)
	if r.s.subagents.get(childID) == nil {
		t.Fatal("failed unlock dropped the resident child")
	}
	c := r.s.delegateController
	c.mu.Lock()
	live := c.live[delegateID]
	resident := live != nil && live.runtime == child
	c.mu.Unlock()
	if !resident {
		t.Fatal("failed unlock dropped the controller's resident runtime pointer")
	}

	// The first attempt consumed the child's single teardown pass. #4530: the
	// retry must treat that spent pass as already-released and proceed.
	res, err := r.unlockThroughTool(t, delegateID)
	if err != nil {
		t.Fatalf("retry after a spent release pass: %v", err)
	}
	if res["status"] != "unlocked" {
		t.Fatalf("retry result = %#v, want status unlocked", res)
	}
	_, locked, _ := r.laneLocked(t, lanePath)
	if locked {
		t.Fatal("retry left the delegate lane locked")
	}
	if r.s.subagents.get(childID) != nil {
		t.Fatal("retry left the released child in the subagent registry")
	}
	c.mu.Lock()
	live = c.live[delegateID]
	resident = live != nil && live.runtime != nil
	c.mu.Unlock()
	if resident {
		t.Fatal("retry left the controller's resident runtime pointer in place")
	}
	aggregate := delegateAggregateSnapshot(t, c, delegateID)
	if !aggregate.Resumable {
		t.Fatalf("retry closed resumability: reason=%q", aggregate.NotResumableReason)
	}
}

func TestDelegateHasResidentDescendants(t *testing.T) {
	r := newWorktreeRepo(t)
	parentID, lanePath, _ := r.seedIsolationLane(t)
	const nestedID = "dlg_nested_unlock_fixture"
	seedNestedIdleDelegate(t, r.s.delegateController, nestedID, parentID, lanePath)

	c := r.s.delegateController
	if c.delegateHasResidentDescendants(parentID) {
		t.Fatal("idle descendant without a runtime reported resident")
	}
	child := newSession(t)
	c.mu.Lock()
	c.live[nestedID] = &delegateLiveState{runtime: child}
	c.mu.Unlock()
	if !c.delegateHasResidentDescendants(parentID) {
		t.Fatal("descendant with a resident runtime was not reported")
	}
	c.mu.Lock()
	c.live[nestedID].runtime = nil
	c.mu.Unlock()
	if c.delegateHasResidentDescendants(parentID) {
		t.Fatal("descendant runtime cleared but still reported resident")
	}

	// A nested isolated delegate's resident runtime also blocks unlock:
	// releasing the parent would leave that runtime in the parent's registry.
	nestedChild := newSession(t)
	c.mu.Lock()
	nested := c.durable[nestedID]
	nested.Descriptor.Isolation = "worktree"
	nested.Descriptor.WorkingDir = filepath.Join(t.TempDir(), "nested-lane")
	c.live[nestedID] = &delegateLiveState{runtime: nestedChild}
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		if live := c.live[nestedID]; live != nil && live.runtime == nestedChild {
			live.runtime = nil
		}
		c.mu.Unlock()
	})
	if !c.delegateHasResidentDescendants(parentID) {
		t.Fatal("nested isolated delegate's resident runtime was not reported")
	}
}

// The admission ladder unlock shares with dispose refuses malformed ids
// before any lane state is touched, and refuses the whole operation once the
// session is closing, naming the unlock operation in both refusals.
func TestManageWorktreeUnlock_RefusesAtAdmission(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]string{
		"empty id":        "",
		"whitespace id":   "  ",
		"non-delegate id": "job_1",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := (&Session{}).worktreeUnlock(context.Background(), id)
			if err == nil {
				t.Fatal("expected a refusal")
			}
			if !strings.Contains(err.Error(), "invalid_request: manage_worktree unlock:") {
				t.Fatalf("refusal = %v, want unlock's invalid_request form", err)
			}
		})
	}
	t.Run("closing session", func(t *testing.T) {
		s := &Session{}
		s.closing = true
		_, err := s.worktreeUnlock(context.Background(), "dlg_valid")
		if err == nil {
			t.Fatal("expected a refusal on a closing session")
		}
		if !strings.Contains(err.Error(), "session is closing") {
			t.Fatalf("refusal = %v, want the closing refusal", err)
		}
	})
}
