package agent

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type delegateShellTree struct {
	controller *delegateTreeController
	root       *Session
	child      *Session
	grandchild *Session
	rootJM     *jobManager
	childJM    *jobManager
	grandJM    *jobManager
}

func TestDelegateShell_ParentDelegateIDReplacesSyntheticParentJob(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "typed parent")

	stored := loadStableShellRecord(t, tree.childJM, rec.JobID)
	fields := stableShellRecordFields(t, stored)
	if got := fields["parent_delegate_id"]; got != "dlg_child" {
		t.Fatalf("shell parent_delegate_id = %v, want dlg_child", got)
	}
	if got := fields["parent_job_id"]; got != nil {
		t.Fatalf("shell retained synthetic parent_job_id = %v", got)
	}
	if !strings.HasPrefix(rec.JobID, "job_") || rec.Type != jobstore.JobShell {
		t.Fatalf("stable delegate shell identity = %q/%q, want job_*/shell", rec.JobID, rec.Type)
	}
}

func TestDelegateShell_CompletionAttentionReachesDirectOwner(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "notify direct owner")
	finishDelegateShell(t, tree.childJM, rec.JobID)

	stored := loadStableShellRecord(t, tree.childJM, rec.JobID)
	attentionID := job.ShellAttentionID(rec.JobID, stored.TerminalGen)
	childFold, err := attentionfold.Read(transcriptPath(tree.controller.stateDir, tree.child.ID()), tree.child.ID())
	if err != nil {
		t.Fatalf("read direct owner attention: %v", err)
	}
	message, pending := childFold.Content[attentionID]
	if !pending {
		t.Fatalf("direct owner attention missing exact shell identity %q", attentionID)
	}
	rootFold, err := attentionfold.Read(transcriptPath(tree.controller.stateDir, tree.root.ID()), tree.root.ID())
	if err != nil {
		t.Fatalf("read ancestor attention: %v", err)
	}
	if _, leaked := rootFold.Content[attentionID]; leaked {
		t.Fatalf("ancestor transcript received child-owned shell attention %q", attentionID)
	}
	if !strings.Contains(message.Text(), `<job-notification job_id="`+rec.JobID+`"`) ||
		!strings.Contains(message.Text(), `job_type="shell"`) || strings.Contains(message.Text(), "delegate-notification") {
		t.Fatalf("shell completion attention = %q", message.Text())
	}
	if stored.TerminalGen == "" || stored.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("terminal shell = %+v, want durable generation and acknowledged direct-owner attention", stored)
	}
	if got := tree.child.peekNotifications(); got != 0 {
		t.Fatalf("direct owner retained %d legacy shell notifications", got)
	}

	retryTree := newDelegateShellTree(t)
	retryTree.child.sessionCtx = t.Context()
	run, err := retryTree.childJM.newDelayedShell(shelltool.Request{Command: "true", Description: "retry direct owner arm"})
	if err != nil {
		t.Fatal(err)
	}
	if err := retryTree.childJM.commitDelayedShell(run); err != nil {
		t.Fatal(err)
	}
	jobID := run.rec.JobID
	injected := errors.New("injected stable shell arm failure")
	faulted := false
	retryTree.child.cfg.testOnly.delegateAttentionArmFault = func() error {
		if faulted {
			return nil
		}
		faulted = true
		return injected
	}
	code := 0
	if err := retryTree.childJM.finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); !errors.Is(err, injected) {
		t.Fatalf("first shell finalization error = %v, want %v", err, injected)
	}
	pendingRecord := loadStableShellRecord(t, retryTree.childJM, jobID)
	if pendingRecord.NotifyState != jobstore.NotifyPending || pendingRecord.TerminalGen == "" {
		t.Fatalf("failed shell arm = %+v, want pending with a terminal generation", pendingRecord)
	}
	retryTree.childJM.mu.Lock()
	_, running := retryTree.childJM.running[jobID]
	retryTree.childJM.mu.Unlock()
	retryTree.child.laneEvidenceMu.Lock()
	jobs := retryTree.child.laneEvidenceJobs
	retryTree.child.laneEvidenceMu.Unlock()
	if !running || jobs != 1 {
		t.Fatalf("failed shell arm: running=%t held jobs=%d, want true/1", running, jobs)
	}
	// The ancestor goes away after the owner arms the wake, before the
	// manager forwards the acknowledgement. The direct owner stays live.
	retryTree.childJM.testOnlyAfterStableAttentionArm = func(string) {
		lease := delegateLease{delegateID: "dlg_child", generation: 1}
		retryTree.childJM.bindDelegateParent(retryTree.controller, lease.delegateID, retryTree.controller.shellAdmission(lease), nil, retryTree.child.stableJobBinding())
	}
	finishDelegateShell(t, retryTree.childJM, jobID)
	retryStored := loadStableShellRecord(t, retryTree.childJM, jobID)
	retryAttentionID := job.ShellAttentionID(jobID, pendingRecord.TerminalGen)
	entries := countAttentionEntries(t, transcriptPath(retryTree.controller.stateDir, retryTree.child.ID()), retryAttentionID)
	if retryStored.NotifyState != jobstore.NotifyDelivered || retryStored.TerminalGen != pendingRecord.TerminalGen || entries != 1 || retryTree.child.peekNotifications() != 0 {
		t.Fatalf("retried shell = %+v, entries=%d, want one direct delivery of %s", retryStored, entries, retryAttentionID)
	}
	if ancestor := loadStableShellRecord(t, retryTree.rootJM, jobID); ancestor.NotifyState != jobstore.NotifyPending {
		t.Fatalf("detached ancestor got acknowledgement: %+v", ancestor)
	}
	retryTree.child.laneEvidenceMu.Lock()
	jobs, stop := retryTree.child.laneEvidenceJobs, retryTree.child.laneEvidenceStop
	retryTree.child.laneEvidenceMu.Unlock()
	if jobs != 0 || stop != nil {
		t.Fatalf("retried shell: held jobs=%d ticker=%t, want 0/false", jobs, stop != nil)
	}
}

func TestDelegateShell_CompletionUsesExactDurableAttention(t *testing.T) {
	tree := newDelegateShellTree(t)
	path := transcriptPath(tree.controller.stateDir, tree.child.ID())
	rec := createDelegateShell(t, tree.childJM, "exact durable attention")
	lease := delegateLease{delegateID: "dlg_child", generation: 1}
	finish := delegateFinishFromRun(delegateTerminalRunInputs{result: "owner idle", communicated: true})
	continued, _, err := tree.controller.prepareSettlementForTest(lease, finish.packet)
	if err != nil || continued {
		t.Fatalf("settle owning delegate generation = continued:%t err:%v", continued, err)
	}
	_, err = tree.controller.FinishGeneration(lease, finish)
	if err != nil {
		t.Fatalf("finish owning delegate generation: %v", err)
	}
	finishDelegateShell(t, tree.childJM, rec.JobID)

	stored := loadStableShellRecord(t, tree.childJM, rec.JobID)
	attentionID := "shell:" + rec.JobID + ":" + stored.TerminalGen
	fold, err := attentionfold.Read(path, tree.child.ID())
	if err != nil {
		t.Fatalf("read shell attention: %v", err)
	}
	message, pending := fold.Content[attentionID]
	if !pending || !strings.Contains(message.Text(), `<job-notification job_id="`+rec.JobID+`"`) {
		t.Fatalf("shell attention %q = %#v, want exact durable terminal block", attentionID, message)
	}
	if stored.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("terminal shell notify state = %q, want delivered after receiver fsync", stored.NotifyState)
	}
	if got := tree.child.peekNotifications(); got != 0 {
		t.Fatalf("stable shell left %d legacy notification tokens", got)
	}
}

func TestDelegateShell_AncestorCanSeeDescendantShell(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.grandJM, "visible descendant")

	out, err := jobListTool(tree.root, map[string]any{"include_descendants": true}, 1<<20)
	if err != nil {
		t.Fatalf("job_list(include_descendants): %v", err)
	}
	var payload struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(handlerJSON(t, out), &payload); err != nil {
		t.Fatalf("decode descendant list: %v", err)
	}
	row := stableShellJobRow(payload.Items, rec.JobID)
	if row == nil {
		t.Fatalf("ancestor items = %+v, want descendant shell %q", payload.Items, rec.JobID)
	}
	if got := row["parent_delegate_id"]; got != "dlg_grandchild" {
		t.Fatalf("descendant public parent_delegate_id = %v, want dlg_grandchild", got)
	}
	if got := row["parent_job_id"]; got != nil {
		t.Fatalf("descendant public row retained synthetic parent_job_id = %v", got)
	}
}

func TestDelegateShell_AncestorCannotControlWithoutDirectDelegateHandle(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.grandJM, "direct edge only")
	var signals atomic.Int32
	tree.grandJM.setShellSignal(tree.grandJM.running[rec.JobID], func() { signals.Add(1) })

	if _, err := tree.root.stopNestedOrLocal(rec.JobID); err == nil || !strings.Contains(err.Error(), `direct delegate "dlg_child"`) {
		t.Fatalf("ancestor stop error = %v, want direct delegate dlg_child guidance", err)
	}
	if got := signals.Load(); got != 0 {
		t.Fatalf("ancestor stop signalled descendant shell %d times, want 0", got)
	}
	if _, err := tree.child.stopNestedOrLocal(rec.JobID); err != nil {
		t.Fatalf("direct stable delegate owner could not stop job-addressed shell: %v", err)
	}
	if got := signals.Load(); got != 1 {
		t.Fatalf("direct owner stop signals = %d, want 1", got)
	}
}

func TestDelegateShell_OutputStatusWatchAndStopRemainJobAddressed(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "job controls")
	var signals atomic.Int32
	tree.childJM.setShellSignal(tree.childJM.running[rec.JobID], func() { signals.Add(1) })
	output := tree.childJM.running[rec.JobID].output
	if _, err := tree.childJM.appendJobOutput(rec.JobID, output, []byte("stable shell output\n")); err != nil {
		t.Fatalf("append shell output: %v", err)
	}

	status, err := jobStatusTool(tree.root, map[string]any{"job_id": rec.JobID}, 1<<20)
	if err != nil {
		t.Fatalf("job_status(%s): %v", rec.JobID, err)
	}
	var statusState map[string]any
	if err := json.Unmarshal(handlerJSON(t, status), &statusState); err != nil {
		t.Fatalf("decode job_status: %v", err)
	}
	if statusState["job_id"] != rec.JobID || statusState["kind"] != "shell" {
		t.Fatalf("job_status state = %+v, want job-addressed shell", statusState)
	}

	ownerJM, ownerRec, err := tree.root.nestedOrLocalJobManager(rec.JobID)
	if err != nil || ownerJM != tree.childJM || ownerRec == nil {
		t.Fatalf("job output route = manager %p record %+v err %v, want direct child manager", ownerJM, ownerRec, err)
	}
	text, _, _, err := ownerJM.readOutput(rec.JobID, 1024)
	if err != nil || text != "stable shell output\n" {
		t.Fatalf("job output = %q, %v", text, err)
	}

	watch, err := jobWatchTool(tree.root, map[string]any{
		"operation":    "create",
		"source":       rec.JobID,
		"output_match": "next line",
	}, 1<<20)
	if err != nil {
		t.Fatalf("job_watch(%s): %v", rec.JobID, err)
	}
	if !strings.Contains(string(handlerJSON(t, watch)), rec.JobID) {
		t.Fatalf("job watch state = %s, want job source %q", handlerJSON(t, watch), rec.JobID)
	}

	stopped, err := jobStopTool(context.Background(), tree.root, map[string]any{"job_id": rec.JobID}, 1<<20)
	if err != nil {
		t.Fatalf("job_stop(%s): %v", rec.JobID, err)
	}
	if !strings.Contains(string(handlerJSON(t, stopped)), rec.JobID) || signals.Load() != 1 {
		t.Fatalf("job stop = %s signals=%d, want job-addressed stop", handlerJSON(t, stopped), signals.Load())
	}
}

func TestDelegateShell_RestartRepairsCompletionAttentionOnce(t *testing.T) {
	tree := newDelegateShellTree(t)
	rec := createDelegateShell(t, tree.childJM, "repair after restart")
	run := tree.childJM.running[rec.JobID]
	if err := run.output.Close(); err != nil {
		t.Fatalf("close crashed shell output: %v", err)
	}
	if err := tree.childJM.closeStoreOnly(); err != nil {
		t.Fatalf("close crashed shell store: %v", err)
	}

	plan := delegateShellRepairPlan{
		delegateID:    "dlg_child",
		storePath:     filepath.Join(jobsDir(tree.controller.stateDir, tree.child.ID()), "jobs.jsonl"),
		runningJobIDs: []string{rec.JobID},
	}
	for i := range 2 {
		if err := executeDelegateShellRepair(plan, time.Unix(200+int64(i), 0).UTC()); err != nil {
			t.Fatalf("restart shell repair %d: %v", i+1, err)
		}
	}

	restoredJM, err := newJobManagerNoSync(tree.controller.stateDir, tree.child.ID(), tree.child.enqueueJobNotificationAndNotify)
	if err != nil {
		t.Fatalf("reopen child job manager: %v", err)
	}
	t.Cleanup(func() { _ = restoredJM.closeStoreOnly() })
	restoredJM.watchTree = tree.controller
	tree.child.jobManager = restoredJM
	bindDelegateActivity(tree.child, tree.controller, delegateLease{delegateID: "dlg_child", generation: 1})
	if err := restoredJM.recoverForwardedTerminalEvents(); err != nil {
		t.Fatalf("recover forwarded terminal shell: %v", err)
	}
	if err := restoredJM.armPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm repaired shell completion: %v", err)
	}
	if err := restoredJM.recoverForwardedPendingNotifications(); err != nil {
		t.Fatalf("recover forwarded shell attention: %v", err)
	}

	events, err := restoredJM.store.LoadEvents()
	if err != nil {
		t.Fatalf("load repaired shell events: %v", err)
	}
	finished, pending := 0, 0
	for _, event := range events {
		if event.JobID != rec.JobID {
			continue
		}
		switch event.Kind {
		case jobstore.EventJobFinished:
			finished++
		case jobstore.EventJobNotificationPending:
			pending++
		}
	}
	if finished != 1 || pending != 1 {
		t.Fatalf("repaired shell durable events = finished:%d pending:%d, want 1/1", finished, pending)
	}
	attentionID := job.ShellAttentionID(rec.JobID, loadStableShellRecord(t, restoredJM, rec.JobID).TerminalGen)
	fold, err := attentionfold.Read(transcriptPath(tree.controller.stateDir, tree.child.ID()), tree.child.ID())
	if err != nil {
		t.Fatalf("read repaired shell attention: %v", err)
	}
	message, pendingAttention := fold.Content[attentionID]
	if !pendingAttention || !strings.Contains(message.Text(), `<job-notification job_id="`+rec.JobID+`"`) || !strings.Contains(message.Text(), `job_type="shell"`) {
		t.Fatalf("repaired shell completion attention %q = %#v", attentionID, message)
	}
	if got := tree.child.peekNotifications(); got != 0 {
		t.Fatalf("repaired shell queued %d legacy notification tokens", got)
	}
	forwarded := loadStableShellRecord(t, tree.rootJM, rec.JobID)
	if !forwarded.Status.IsTerminal() || forwarded.TerminalGen == "" {
		t.Fatalf("ancestor repaired shell visibility = %+v, want terminal generation", forwarded)
	}
}

func TestDelegateShell_ColdRestartRearmsExactCompletionAttention(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	childJM, err := newJobManagerNoSync(fixture.stateDir, fixture.childID, nil)
	if err != nil {
		t.Fatalf("open cold child job manager: %v", err)
	}
	childJM.parentDelegateID = fixture.delegateID
	childJM.now = func() time.Time { return time.Unix(300, 0).UTC() }
	rec, err := childJM.createShell(createShellOpts{Command: "true", Description: "cold shell attention"})
	if err != nil {
		_ = childJM.closeStoreOnly()
		t.Fatalf("create cold stable shell: %v", err)
	}
	code := 0
	if err := childJM.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		_ = childJM.closeStoreOnly()
		t.Fatalf("finish cold stable shell: %v", err)
	}
	if err := childJM.closeStoreOnly(); err != nil {
		t.Fatalf("close cold child job manager: %v", err)
	}

	attentionSeen := false
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(request llm.Request) llm.Response {
			attentionSeen = requestContainsText(request, `<job-notification job_id="`+rec.JobID+`"`)
			return agenttest.CommunicateResponse(true, "cold shell completion handled")
		},
		func(llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "root drained cold shell delegate completion")
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	if got := len(fixture.adapter.Requests()); got != 0 {
		t.Fatalf("provider requests during cold shell repair = %d, want 0", got)
	}
	if !root.sessionWorkPending() {
		t.Fatal("cold stable shell completion did not rearm root work-pending")
	}
	if _, err := root.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("drive cold shell attention: %v", err)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !attentionSeen {
		t.Fatal("cold shell attention generation omitted the exact durable terminal block")
	}
	if _, err := root.DrainJobTree(context.Background()); err != nil {
		t.Fatalf("drain cold shell attention: %v", err)
	}
	restoredJM, err := newJobManagerNoSync(fixture.stateDir, fixture.childID, nil)
	if err != nil {
		t.Fatalf("reopen cold child job manager: %v", err)
	}
	t.Cleanup(func() { _ = restoredJM.closeStoreOnly() })
	stored := loadStableShellRecord(t, restoredJM, rec.JobID)
	attentionID := job.ShellAttentionID(rec.JobID, stored.TerminalGen)
	sub := root.subagents.get(fixture.childID)
	if sub == nil {
		t.Fatalf("cold shell child %q was not tracked", fixture.childID)
	}
	controller := sub.sess.delegateController
	controller.mu.Lock()
	aggregate := controller.durable[sub.sess.owningDelegateID]
	var stillQueued bool
	if aggregate != nil {
		for _, row := range aggregate.PendingAttention {
			if row.AttentionID == attentionID {
				stillQueued = true
			}
		}
	}
	controller.mu.Unlock()
	if stillQueued {
		t.Fatalf("cold shell attention %q is still queued, want consumed", attentionID)
	}
	if stored.NotifyState != jobstore.NotifyDelivered {
		t.Fatalf("cold shell notification state = %q, want delivered", stored.NotifyState)
	}
}

func newDelegateShellTree(t *testing.T) *delegateShellTree {
	t.Helper()
	controller, _ := newDelegateControllerTestHarness(t, 3, 1)
	seedDelegateControllerRunning(t, controller, "dlg_child", "")
	seedDelegateControllerRunning(t, controller, "dlg_grandchild", "dlg_child")

	newManager := func(sessionID string) *jobManager {
		jm, err := newJobManagerNoSync(controller.stateDir, sessionID, nil)
		if err != nil {
			t.Fatalf("new job manager %s: %v", sessionID, err)
		}
		jm.now = func() time.Time { return time.Unix(100, 0).UTC() }
		jm.newJobID = func(string) (string, error) {
			return "job_" + strings.ReplaceAll(sessionID, "-", "_"), nil
		}
		jm.watchTree = controller
		return jm
	}
	rootJM := newManager("root-session")
	childJM := newManager("child-dlg_child")
	grandJM := newManager("child-dlg_grandchild")
	root := &Session{
		id: "root-session", stateDir: controller.stateDir, jobManager: rootJM,
		delegateController: controller, delegateRootSessionID: "root-session",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	child := &Session{
		id: "child-dlg_child", stateDir: controller.stateDir, jobManager: childJM,
		delegateController: controller, delegateRootSessionID: "root-session", owningDelegateID: "dlg_child",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	grandchild := &Session{
		id: "child-dlg_grandchild", stateDir: controller.stateDir, jobManager: grandJM,
		delegateController: controller, delegateRootSessionID: "root-session", owningDelegateID: "dlg_grandchild",
		subagents: newSubagentManager(nil), state: SessionIdle,
	}
	for _, session := range []*Session{root, child, grandchild} {
		writer, err := transcript.NewWriter(transcriptPath(controller.stateDir, session.ID()), transcript.Header{SessionID: session.ID()})
		if err != nil {
			t.Fatalf("create %s transcript: %v", session.ID(), err)
		}
		session.attachTranscript(writer, nil)
		t.Cleanup(func() { _ = session.closeAttachedTranscript() })
	}
	rootJM.enqueue = root.enqueueJobNotificationAndNotify
	childJM.enqueue = child.enqueueJobNotificationAndNotify
	grandJM.enqueue = grandchild.enqueueJobNotificationAndNotify
	root.subagents.track(&subagent{id: child.id, sess: child, status: SubagentRunning})
	child.subagents.track(&subagent{id: grandchild.id, sess: grandchild, status: SubagentRunning})
	controller.mu.Lock()
	controller.rootRuntime = root
	controller.live["dlg_child"].bindFixtureRuntime(child)
	controller.live["dlg_grandchild"].bindFixtureRuntime(grandchild)
	controller.mu.Unlock()
	bindDelegateActivity(child, controller, delegateLease{delegateID: "dlg_child", generation: 1})
	bindDelegateActivity(grandchild, controller, delegateLease{delegateID: "dlg_grandchild", generation: 1})

	tree := &delegateShellTree{
		controller: controller, root: root, child: child, grandchild: grandchild,
		rootJM: rootJM, childJM: childJM, grandJM: grandJM,
	}
	t.Cleanup(func() {
		for _, jm := range []*jobManager{grandJM, childJM, rootJM} {
			jm.mu.Lock()
			ids := make([]string, 0, len(jm.running))
			for id := range jm.running {
				ids = append(ids, id)
			}
			jm.mu.Unlock()
			for _, id := range ids {
				code := 0
				_ = jm.finalize(id, jobstore.StatusCompleted, "test_cleanup", &code)
			}
		}
		_ = grandJM.closeStoreOnly()
		_ = childJM.closeStoreOnly()
		_ = rootJM.closeStoreOnly()
	})
	return tree
}

func createDelegateShell(t *testing.T, jm *jobManager, description string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "sleep 30", Description: description})
	if err != nil {
		t.Fatalf("create stable delegate shell: %v", err)
	}
	return rec
}

func finishDelegateShell(t *testing.T, jm *jobManager, jobID string) {
	t.Helper()
	code := 0
	if err := jm.finalize(jobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finalize stable delegate shell: %v", err)
	}
}

func stableShellRecordFields(t *testing.T, rec *jobstore.JobRecord) map[string]any {
	t.Helper()
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal shell record: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode shell record: %v", err)
	}
	return fields
}

func stableShellJobRow(rows []map[string]any, jobID string) map[string]any {
	for _, row := range rows {
		if row["job_id"] == jobID {
			return row
		}
	}
	return nil
}

func loadStableShellRecord(t *testing.T, jm *jobManager, jobID string) *jobstore.JobRecord {
	t.Helper()
	records, err := jm.store.Load()
	if err != nil {
		t.Fatalf("load shell records: %v", err)
	}
	rec := records[jobID]
	if rec == nil {
		t.Fatalf("shell record %q missing", jobID)
	}
	return rec
}
