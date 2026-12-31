package agent

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

// startDelegateCommand starts a command the way a running helper does, with a
// receipt for its process in the tree's controller.
func startDelegateCommand(t *testing.T, jm *jobManager, jobID string) *job.Run {
	t.Helper()
	jm.newJobID = func(string) (string, error) { return jobID, nil }
	createDelegateShell(t, jm, jobID)
	_, _, begin := jm.currentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin the receipt of %s: %v", jobID, err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit the receipt of %s: %v", jobID, err)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run, _ := jm.runs.Get(jobID)
	run.DelegateShell = receipt
	return run
}

func delegateJournalEvents(t *testing.T, jm *jobManager) []jobstore.Event {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jm.dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", jm.sessionID, err)
	}
	return events
}

// requireOneWriter fails when the numbers of a journal do not rise from record
// to record, which only a second writer can cause.
func requireOneWriter(t *testing.T, jms ...*jobManager) {
	t.Helper()
	for _, jm := range jms {
		last := int64(0)
		for _, event := range delegateJournalEvents(t, jm) {
			if event.Seq <= last {
				t.Fatalf("journal of %s: %s of %s has number %d after %d", jm.sessionID, event.Kind, event.JobID, event.Seq, last)
			}
			last = event.Seq
		}
	}
}

// recordedEnds lists every end the journal holds for the job.
func recordedEnds(t *testing.T, jm *jobManager, jobID string) []jobstore.Status {
	t.Helper()
	var ends []jobstore.Status
	for _, event := range delegateJournalEvents(t, jm) {
		if event.Kind == jobstore.EventJobFinished && event.JobID == jobID {
			ends = append(ends, event.Status)
		}
	}
	return ends
}

// reconcileStopOnce runs one pass of the stop's drain.
func reconcileStopOnce(t *testing.T, c *delegateTreeController, stop *delegateStopState) {
	t.Helper()
	requirements, current := c.stopReconcileRequirements(stop)
	if !current {
		t.Fatal("the stop is over")
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
	if err != nil {
		t.Fatalf("collect the stop's evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if plans.retirementRelease != nil {
		defer plans.retirementRelease()
	}
	if err != nil {
		t.Fatalf("reconcile the stop: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, c.now()); err != nil {
			t.Fatalf("repair the journal of %s: %v", plan.delegateID, err)
		}
	}
}

func beginDelegateStop(t *testing.T, tree *delegateShellTree, id string) *delegateStopState {
	t.Helper()
	result, _, _, err := tree.controller.StopSubtree(rootDelegateActor(tree.root.ID()), id)
	if err != nil {
		t.Fatalf("stop %s: %v", id, err)
	}
	stop := tree.controller.stopForResult(result)
	if stop == nil {
		t.Fatalf("stop of %s is not under way", id)
	}
	return stop
}

func TestStoppingAHelperLeavesTheCommandsOfOthersRunning(t *testing.T) {
	tree := newDelegateShellTree(t)
	seedDelegateControllerIdle(t, tree.controller, "dlg_other", "")
	answered := startDelegateCommand(t, tree.childJM, "job_answered")
	code := 0
	// The helper has this command's whole result already, so no notice is due.
	if err := tree.childJM.finalizeKeptSync(answered, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finish the answered command: %v", err)
	}
	startDelegateCommand(t, tree.childJM, "job_of_child")
	startDelegateCommand(t, tree.grandJM, "job_of_grandchild")
	journals := []*jobManager{tree.childJM, tree.grandJM}
	before := [][]jobstore.Event{delegateJournalEvents(t, tree.childJM), delegateJournalEvents(t, tree.grandJM)}

	stop := beginDelegateStop(t, tree, "dlg_other")
	if err := tree.controller.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	for i, jm := range journals {
		if after := delegateJournalEvents(t, jm); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("the stop of another helper wrote to the journal of %s: %+v", jm.sessionID, after[len(before[i]):])
		}
	}
	finishDelegateShell(t, tree.grandJM, "job_of_grandchild")
	finishDelegateShell(t, tree.childJM, "job_of_child")
	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm    *jobManager
		jobID string
	}{{tree.childJM, "job_of_child"}, {tree.childJM, "job_of_grandchild"}, {tree.grandJM, "job_of_grandchild"}} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
			t.Errorf("journal of %s: ends of %s = %v, want the one it had", end.jm.sessionID, end.jobID, ends)
		}
	}
}

func TestStoppingAHelperSettlesEachCommandBelowItOnce(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_stopped")
	startDelegateCommand(t, tree.grandJM, "job_completed")

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop) // both processes still run

	finishDelegateShell(t, tree.grandJM, "job_completed")
	reconcileStopOnce(t, c, stop)
	if err := tree.childJM.finalize("job_stopped", jobstore.StatusStopped, "cancelled", nil); err != nil {
		t.Fatalf("finish the stopped command: %v", err)
	}
	for _, id := range []string{"dlg_grandchild", "dlg_child"} {
		if _, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{}); err != nil {
			t.Fatalf("finish the run of %s: %v", id, err)
		}
	}
	if err := c.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm     *jobManager
		jobID  string
		status jobstore.Status
		reason string
	}{
		{tree.childJM, "job_stopped", jobstore.StatusStopped, "cancelled"},
		{tree.childJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
		{tree.grandJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
	} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{end.status}) {
			t.Errorf("journal of %s: ends of %s = %v, want one", end.jm.sessionID, end.jobID, ends)
		}
		if rec := loadStableShellRecord(t, end.jm, end.jobID); rec.Status != end.status || rec.Reason != end.reason {
			t.Errorf("journal of %s: %s ended %s/%s, want %s/%s", end.jm.sessionID, end.jobID, rec.Status, rec.Reason, end.status, end.reason)
		}
	}
}

// A command is admitted before its job is known, and its parent's journal can
// hold the start by then.
func TestStoppingAHelperWaitsForACommandThatIsStarting(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	_, _, begin := tree.grandJM.currentJobParent()
	receipt, err := begin("job_starting")
	if err != nil {
		t.Fatalf("begin the receipt: %v", err)
	}
	tree.grandJM.newJobID = func(string) (string, error) { return "job_starting", nil }
	createDelegateShell(t, tree.grandJM, "starting")
	before := delegateJournalEvents(t, tree.childJM)

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if after := delegateJournalEvents(t, tree.childJM); !reflect.DeepEqual(after, before) {
		t.Fatalf("the stop settled a command that is starting: %+v", after[len(before):])
	}
	receipt.Abort()
}

func TestStoppingAHelperKeepsTheOneWriterOfALiveJournal(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_running")
	// The helper that ran this one is gone, and nothing will report its end.
	started := c.now()
	if err := tree.childJM.forwardEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_lost", Type: jobstore.JobShell,
		OwnerSessionID: "child-dlg_gone", ParentDelegateID: "dlg_gone", StartedAt: &started,
	}); err != nil {
		t.Fatalf("record the lost command: %v", err)
	}

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if rec := loadStableShellRecord(t, tree.childJM, "job_lost"); !rec.Status.IsTerminal() {
		t.Fatalf("the lost command is %s after the stop, want an end", rec.Status)
	}
	finishDelegateShell(t, tree.childJM, "job_running")
	requireOneWriter(t, tree.childJM)
	if ends := recordedEnds(t, tree.childJM, "job_running"); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
		t.Fatalf("ends of the running command = %v, want the one it had", ends)
	}
}
