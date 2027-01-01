package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/watch"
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
