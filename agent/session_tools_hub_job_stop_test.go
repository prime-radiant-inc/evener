package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/llm"
)

func createManagerStopJob(t *testing.T, jm *jobmgr.Manager, command, parentID string) *jobstore.JobRecord {
	t.Helper()
	jm.TestSetParentJobID(parentID)
	defer jm.TestSetParentJobID("")
	rec, err := createTestShell(jm, createShellOpts{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestManagerStopJobOwner(t *testing.T) {
	for _, includeChildren := range []bool{false, true} {
		t.Run(map[bool]string{false: "job_only", true: "immediate_children"}[includeChildren], func(t *testing.T) {
			jm := newTestJM(t)
			s := &Session{jobManager: jm, id: jm.SessionID()}
			parent := createManagerStopJob(t, jm, "parent", "")
			child := createManagerStopJob(t, jm, "child", parent.JobID)
			grandchild := createManagerStopJob(t, jm, "grandchild", child.JobID)
			before, err := loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			result, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
			if err != nil || result.JobID != parent.JobID {
				t.Fatalf("job stop=%+v err=%v", result, err)
			}
			after, err := loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != string(jobstore.StatusCancelled) || runningJobByID(t, jm, parent.JobID).StopStatus != jobstore.StatusCancelled {
				t.Fatalf("parent stop not admitted: %+v", result)
			}
			if (runningJobByID(t, jm, child.JobID).StopStatus == jobstore.StatusCancelled) != includeChildren {
				t.Fatalf("child stop flag mismatch: %+v", runningJobByID(t, jm, child.JobID))
			}
			if !reflect.DeepEqual(before[grandchild.JobID], after[grandchild.JobID]) {
				t.Fatal("grandchild stopped, but human include_children stops only immediate children")
			}
			if !includeChildren && !reflect.DeepEqual(before[child.JobID], after[child.JobID]) {
				t.Fatal("unflagged stop changed child")
			}
			if err := jm.Finalize(parent.JobID, jobstore.StatusCancelled, "stopped_by_parent", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: parent.JobID}); err == nil {
				t.Fatal("terminal job accepted")
			}
			settled, err := loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			if settled[parent.JobID].Status != jobstore.StatusCancelled || !reflect.DeepEqual(after[child.JobID], settled[child.JobID]) {
				t.Fatal("terminal refusal changed journal")
			}
			baseline := settled
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: "job_unknown"}); err == nil {
				t.Fatal("unknown job accepted")
			}
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: "dlg_other"}); err == nil {
				t.Fatal("delegate ID accepted as shell job")
			}
			settled, err = loadStoredJobs(jm)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(baseline, settled) {
				t.Fatal("rejected stop changed journal")
			}
		})
	}
}

func TestManagerStopOwnedDelegateOwner(t *testing.T) {
	s := newSession(t)
	seedStableToolRunningDelegate(t, s, "dlg_manager_parent", "", time.Unix(10, 0).UTC())
	seedStableToolRunningDelegate(t, s, "dlg_manager_child", "dlg_manager_parent", time.Unix(11, 0).UTC())
	result, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: "dlg_manager_parent"})
	if err != nil || result.JobID != "dlg_manager_parent" {
		t.Fatalf("delegate stop=%+v err=%v", result, err)
	}
	s.delegateController.mu.Lock()
	_, childCovered := s.delegateController.stop.members["dlg_manager_child"]
	s.delegateController.mu.Unlock()
	if !childCovered {
		t.Fatal("owned delegate subtree not stopped")
	}
	if _, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: "job_wrong"}); err == nil {
		t.Fatal("job ID accepted as stable delegate")
	}
	if _, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: "dlg_unknown"}); err == nil {
		t.Fatal("unknown stable delegate accepted")
	}
}

func TestManagerStopJobOwnedDelegateSession(t *testing.T) {
	for _, includeChildren := range []bool{false, true} {
		root := newSession(t)
		child := newSession(t)
		child.owningDelegateID = "dlg_owned_child"
		child.jobManager.BindDelegateParent(nil, child.owningDelegateID, nil, root.jobManager.Store().Append, nil)
		root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
		parent := createManagerStopJob(t, child.jobManager, "owned parent", "")
		junior := createManagerStopJob(t, child.jobManager, "owned junior", parent.JobID)
		grandchild := createManagerStopJob(t, child.jobManager, "owned grandchild", junior.JobID)
		result, err := root.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
		if err != nil || result.JobID != parent.JobID || runningJobByID(t, child.jobManager, parent.JobID).StopStatus != jobstore.StatusCancelled {
			t.Fatalf("direct owned job stop=%+v err=%v", result, err)
		}
		if got := runningJobByID(t, child.jobManager, junior.JobID).StopStatus == jobstore.StatusCancelled; got != includeChildren {
			t.Fatalf("child stopped=%v, includeChildren=%v", got, includeChildren)
		}
		if runningJobByID(t, child.jobManager, grandchild.JobID).StopStatus == jobstore.StatusCancelled {
			t.Fatal("grandchild stopped outside human stopChildren depth")
		}
	}
}

func TestManagerStopOwnedDelegateAlreadySettled(t *testing.T) {
	s := newSession(t)
	const id = "dlg_already_settled"
	descriptor := stableReadonlyDescriptor(s, id)
	started := time.Unix(10, 0).UTC()
	finish := delegateFinishFromRun(delegateTerminalRunInputs{result: "done", communicated: true, descriptor: descriptor, startedAt: started, latestActivityAt: started, endedAt: time.Unix(11, 0).UTC()})
	seedStableReadonlyFinish(t, s, id, descriptor, started, finish, true)
	before := s.delegateController.Snapshot().rows
	for range 2 {
		result, err := s.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: id})
		if err != nil || result.Outcome != "already_stopped" {
			t.Fatalf("settled stop=%+v err=%v", result, err)
		}
	}
	if after := s.delegateController.Snapshot().rows; !reflect.DeepEqual(before, after) {
		t.Fatal("settled stop wrote another stop event")
	}
	if s.delegateController.stop != nil {
		t.Fatal("settled stop started another cancellation cascade")
	}
}

func TestManagerStopJobTerminalRace(t *testing.T) {
	t.Parallel()
	for _, status := range []jobstore.Status{jobstore.StatusCompleted, jobstore.StatusCancelled} {
		for _, includeChildren := range []bool{false, true} {
			name := string(status) + "/job_only"
			if includeChildren {
				name = string(status) + "/include_children"
			}
			t.Run(name, func(t *testing.T) {
				jm := newTestJM(t)
				t.Cleanup(func() { _ = jm.CloseStoreOnly() })
				s := &Session{jobManager: jm, id: jm.SessionID()}
				parent := createManagerStopJob(t, jm, "parent", "")
				child := createManagerStopJob(t, jm, "child", parent.JobID)
				t.Cleanup(func() { _ = jm.Finalize(child.JobID, jobstore.StatusCompleted, "finished", nil) })

				// The hub's earlier JobGet admits this live owned shell. The
				// daemon's own preflight runs only after the real job finishes.
				owner, precheck, err := s.nestedOrLocalJobManager(parent.JobID)
				if err != nil || owner != jm || precheck == nil || precheck.Status != jobstore.StatusRunning || precheck.Type != jobstore.JobShell || precheck.OwnerSessionID != s.id {
					t.Fatalf("live owned precheck: owner=%p record=%+v err=%v", owner, precheck, err)
				}
				if err := jm.Finalize(parent.JobID, status, "finished", nil); err != nil {
					t.Fatal(err)
				}
				journal := filepath.Join(jm.Dir(), "jobs.jsonl")
				before, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				result, err := s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
				wire := appserver.WireError(err)
				if err == nil || wire.Code != appwire.CodeInvalidParams {
					t.Errorf("terminal stop result=%+v wire code=%d, want %d: %v", result, wire.Code, appwire.CodeInvalidParams, err)
				}
				after, err := os.ReadFile(journal)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(before, after) {
					t.Fatal("terminal stop appended to the job journal")
				}
				records, err := loadStoredJobs(jm)
				if err != nil {
					t.Fatal(err)
				}
				if records[parent.JobID].Status != status || records[child.JobID].Status != jobstore.StatusRunning || runningJobByID(t, jm, child.JobID).StopStatus != "" {
					t.Fatalf("terminal stop affected parent or child: parent=%+v child=%+v child stop=%q", records[parent.JobID], records[child.JobID], runningJobByID(t, jm, child.JobID).StopStatus)
				}
			})
		}
	}
	t.Run("unrelated_errors", func(t *testing.T) {
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.CloseStoreOnly() })
		s := &Session{jobManager: jm, id: jm.SessionID()}
		for _, params := range []appwire.SessionJobStopParams{
			{JobID: "dlg_not_a_job"},
			{JobID: "job_unknown", MaxWaitMS: -1},
		} {
			_, err := s.StopJobForManager(t.Context(), params)
			if err == nil || appserver.WireError(err).Code != appwire.CodeInvalidParams {
				t.Fatalf("invalid job stop params=%+v: %v", params, err)
			}
		}
		_, err := s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: "job_unknown"})
		if !errors.Is(err, jobview.ErrNotFound) || appserver.WireError(err).Code != appwire.CodeInternalError {
			t.Fatalf("unknown job should retain not-found error and InternalError wire code: %v", err)
		}
		if err := jm.CloseStoreOnly(); err != nil {
			t.Fatal(err)
		}
		_, err = s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: "job_unknown"})
		if !errors.Is(err, jobstore.ErrStoreClosed) || appserver.WireError(err).Code != appwire.CodeInternalError {
			t.Fatalf("closed store should retain storage error and InternalError wire code: %v", err)
		}
	})
}

// Mutation caught: removing the settled Manager outcome, or changing terminal
// shell outcomes when stopping a naturally settled delegate tree.
// Both delegates and the background shell are created through actual tools.
func TestManagerSettledDelegateAfterRealTreeDrain(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("SETTLED-COORD", "SETTLED-WORKER")
	adapter.script("root", func(llm.Request) llm.Response {
		return delegateToolResponse("coordinator", "SETTLED-COORD")
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("root") })
	adapter.script("SETTLED-COORD", func(llm.Request) llm.Response {
		return delegateToolResponse("worker", "SETTLED-WORKER")
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("coordinator") })
	adapter.script("SETTLED-WORKER", func(llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"command": "printf settled", "mode": "background"})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: args, Type: "function"})
	}, func(llm.Request) llm.Response { return agenttest.FinalResponse("worker") })
	root := newMessagingRoot(t, adapter, nil)
	if _, err := root.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatal(err)
	}
	awaitRootReport(t, root)
	rows := root.delegateController.Snapshot().rows
	if len(rows) != 2 {
		t.Fatalf("delegate rows=%d, want 2", len(rows))
	}
	var coordinator, workerSession string
	for _, row := range rows {
		if row.parentID == "" {
			coordinator = row.id
		} else {
			workerSession = row.descriptor.ChildSessionID
			// A root report can precede a shell-notification resumed turn.
			// The live parent, not the root authority owner in the descriptor,
			// holds this nested worker's existing supervision registry.
			root.delegateController.mu.Lock()
			parent := root.delegateController.live[row.parentID].runtime
			root.delegateController.mu.Unlock()
			waitForStableSupervisionRun(t, parent, workerSession)
		}
	}
	for _, row := range rows {
		if row.id == coordinator {
			waitForStableSupervisionRun(t, root, row.descriptor.ChildSessionID)
		}
	}
	for _, row := range root.delegateController.Snapshot().rows {
		if row.currentRunOpen || row.pendingStopSeq != 0 {
			t.Fatalf("unsettled delegate: %s generation=%d", row.id, row.generation)
		}
	}
	store, err := jobstore.Open(filepath.Join(jobmgr.JobsDir(root.stateDir, workerSession), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("worker shells=%d, want 1", len(records))
	}
	for _, record := range records {
		if !record.Status.IsTerminal() {
			t.Fatalf("settled tree retains running shell: %+v", record)
		}
	}
	result, err := root.StopOwnedDelegateForManager(t.Context(), appwire.SessionOwnedDelegateStopParams{DelegateID: coordinator})
	if err != nil || result.Outcome != "already_stopped" {
		t.Fatalf("Manager stop=%+v err=%v", result, err)
	}
	// Compare actual human stop outcome, not its additional idle journal event.
	if _, err := jobStopTool(t.Context(), root, map[string]any{"job_id": coordinator}, 0); err != nil {
		t.Fatal(err)
	}
	for _, row := range root.delegateController.Snapshot().rows {
		if row.currentRunOpen {
			t.Fatalf("human stop exposed live run: %+v", row)
		}
	}
	after, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for id, record := range after {
		if !record.Status.IsTerminal() || record.Status != records[id].Status {
			t.Fatalf("human stop changed shell outcome: %+v", record)
		}
	}
}
