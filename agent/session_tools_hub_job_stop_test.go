package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

func createManagerStopJob(t *testing.T, jm *jobManager, command, parentID string) *jobstore.JobRecord {
	t.Helper()
	jm.setParentJobID(parentID)
	defer jm.setParentJobID("")
	rec, err := jm.createShell(createShellOpts{Command: command})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestManagerStopJobOwner(t *testing.T) {
	for _, includeChildren := range []bool{false, true} {
		t.Run(map[bool]string{false: "job_only", true: "immediate_children"}[includeChildren], func(t *testing.T) {
			jm := newTestJM(t)
			s := &Session{jobManager: jm, id: jm.sessionID}
			parent := createManagerStopJob(t, jm, "parent", "")
			child := createManagerStopJob(t, jm, "child", parent.JobID)
			grandchild := createManagerStopJob(t, jm, "grandchild", child.JobID)
			before, err := jm.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			result, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
			if err != nil || result.JobID != parent.JobID {
				t.Fatalf("job stop=%+v err=%v", result, err)
			}
			after, err := jm.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			if result.Status != string(jobstore.StatusCancelled) || jm.running[parent.JobID].stopStatus != jobstore.StatusCancelled {
				t.Fatalf("parent stop not admitted: %+v", result)
			}
			if (jm.running[child.JobID].stopStatus == jobstore.StatusCancelled) != includeChildren {
				t.Fatalf("child stop flag mismatch: %+v", jm.running[child.JobID])
			}
			if !reflect.DeepEqual(before[grandchild.JobID], after[grandchild.JobID]) {
				t.Fatal("grandchild stopped, but human include_children stops only immediate children")
			}
			if !includeChildren && !reflect.DeepEqual(before[child.JobID], after[child.JobID]) {
				t.Fatal("unflagged stop changed child")
			}
			if err := jm.finalize(parent.JobID, jobstore.StatusCancelled, "stopped_by_parent", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := s.StopJobForManager(context.Background(), appwire.SessionJobStopParams{JobID: parent.JobID}); err == nil {
				t.Fatal("terminal job accepted")
			}
			settled, err := jm.store.Load()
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
			settled, err = jm.store.Load()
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
		child.jobManager.parentDelegateID = child.owningDelegateID
		root.subagents.children.Track(child.ID(), &subagent{id: child.ID(), sess: child, running: true})
		child.jobManager.forward = root.jobManager.store.Append
		parent := createManagerStopJob(t, child.jobManager, "owned parent", "")
		junior := createManagerStopJob(t, child.jobManager, "owned junior", parent.JobID)
		grandchild := createManagerStopJob(t, child.jobManager, "owned grandchild", junior.JobID)
		result, err := root.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: parent.JobID, IncludeChildren: includeChildren})
		if err != nil || result.JobID != parent.JobID || child.jobManager.running[parent.JobID].stopStatus != jobstore.StatusCancelled {
			t.Fatalf("direct owned job stop=%+v err=%v", result, err)
		}
		if got := child.jobManager.running[junior.JobID].stopStatus == jobstore.StatusCancelled; got != includeChildren {
			t.Fatalf("child stopped=%v, includeChildren=%v", got, includeChildren)
		}
		if child.jobManager.running[grandchild.JobID].stopStatus == jobstore.StatusCancelled {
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
				t.Cleanup(func() { _ = jm.store.Close() })
				s := &Session{jobManager: jm, id: jm.sessionID}
				parent := createManagerStopJob(t, jm, "parent", "")
				child := createManagerStopJob(t, jm, "child", parent.JobID)
				t.Cleanup(func() { _ = jm.finalize(child.JobID, jobstore.StatusCompleted, "finished", nil) })

				// The hub's earlier JobGet admits this live owned shell. The
				// daemon's own preflight runs only after the real job finishes.
				owner, precheck, err := s.nestedOrLocalJobManager(parent.JobID)
				if err != nil || owner != jm || precheck == nil || precheck.Status != jobstore.StatusRunning || precheck.Type != jobstore.JobShell || precheck.OwnerSessionID != s.id {
					t.Fatalf("live owned precheck: owner=%p record=%+v err=%v", owner, precheck, err)
				}
				if err := jm.finalize(parent.JobID, status, "finished", nil); err != nil {
					t.Fatal(err)
				}
				journal := filepath.Join(jm.dir, "jobs.jsonl")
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
				records, err := jm.store.Load()
				if err != nil {
					t.Fatal(err)
				}
				if records[parent.JobID].Status != status || records[child.JobID].Status != jobstore.StatusRunning || jm.running[child.JobID].stopStatus != "" {
					t.Fatalf("terminal stop affected parent or child: parent=%+v child=%+v child stop=%q", records[parent.JobID], records[child.JobID], jm.running[child.JobID].stopStatus)
				}
			})
		}
	}
	t.Run("unrelated_errors", func(t *testing.T) {
		jm := newTestJM(t)
		t.Cleanup(func() { _ = jm.store.Close() })
		s := &Session{jobManager: jm, id: jm.sessionID}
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
		if err := jm.store.Close(); err != nil {
			t.Fatal(err)
		}
		_, err = s.StopJobForManager(t.Context(), appwire.SessionJobStopParams{JobID: "job_unknown"})
		if !errors.Is(err, jobstore.ErrStoreClosed) || appserver.WireError(err).Code != appwire.CodeInternalError {
			t.Fatalf("closed store should retain storage error and InternalError wire code: %v", err)
		}
	})
}

func TestManagerStopModesTypedScopes(t *testing.T) {
	t.Parallel()
	base := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"job_id": map[string]any{"type": "string"}, "include_children": map[string]any{"type": "boolean"}}, "required": []string{"job_id"}}
	schema := managerStopSchema(base)
	props := schema["properties"].(map[string]any)
	if _, ordinary := props["job_id"]; !ordinary {
		t.Fatal("ordinary recursive job_stop job_id disappeared")
	}
	branches := props["hub"].(map[string]any)["oneOf"].([]any)
	if len(branches) != 6 {
		t.Fatalf("human stop branches=%d, want interrupt, delegate, owned_delegate, job, shutdown, force_stop", len(branches))
	}
	if _, ordinaryRequired := schema["required"]; ordinaryRequired {
		t.Fatal("ordinary target incorrectly required for Manager mode")
	}
	for _, tc := range []struct {
		mode string
		wire appwire.SessionStopRequest
	}{
		{"interrupt", appwire.SessionStopRequest{Mode: "interrupt", Interrupt: &appwire.TurnInterruptParams{Ref: "local:worker", ClientMutationID: "id"}}},
		{"delegate", appwire.SessionStopRequest{Mode: "delegate", Delegate: &appwire.DelegateStopParams{Ref: "local:worker", DelegateID: "dlg_1"}}},
		{"owned_delegate", appwire.SessionStopRequest{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{Ref: "local:worker", DelegateID: "dlg_1"}}},
		{"job", appwire.SessionStopRequest{Mode: "job", Job: &appwire.SessionJobStopParams{Ref: "local:worker", JobID: "job_1", IncludeChildren: true, MaxWaitMS: 1}}},
		{"shutdown", appwire.SessionStopRequest{Mode: "shutdown", Shutdown: &appwire.ThreadShutdownParams{Ref: "local:worker"}}},
		{"force_stop", appwire.SessionStopRequest{Mode: "force_stop", ForceStop: &appwire.ThreadForceStopParams{Ref: "local:worker"}}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			raw, err := json.Marshal(tc.wire)
			if err != nil {
				t.Fatal(err)
			}
			var decoded appwire.SessionStopRequest
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decoded, tc.wire) {
				t.Fatalf("stop mode changed payload: got %+v want %+v", decoded, tc.wire)
			}
			mismatched := tc.wire
			mismatched.Mode = "other"
			if err := mismatched.Validate(); err == nil {
				t.Fatal("mismatched stop payload accepted")
			}
		})
	}
	if err := (appwire.SessionStopRequest{Mode: "interrupt", Interrupt: &appwire.TurnInterruptParams{}, Delegate: &appwire.DelegateStopParams{}}).Validate(); err == nil {
		t.Fatal("multiple stop payloads accepted")
	}
	for _, request := range []appwire.SessionStopRequest{
		{Mode: "job", Job: &appwire.SessionJobStopParams{JobID: "dlg_wrong"}},
		{Mode: "job", Job: &appwire.SessionJobStopParams{JobID: "job_valid", MaxWaitMS: -1}},
		{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{DelegateID: "job_wrong"}},
		{Mode: "owned_delegate", OwnedDelegate: &appwire.SessionOwnedDelegateStopParams{DelegateID: "dlg_valid", MaxWaitMS: -1}},
		{Mode: "delegate", Delegate: &appwire.DelegateStopParams{DelegateID: "job_wrong"}},
		{Mode: "delegate", Delegate: &appwire.DelegateStopParams{DelegateID: "dlg_ok"}, Job: &appwire.SessionJobStopParams{JobID: "job_smuggled"}},
	} {
		if err := request.Validate(); err == nil {
			t.Fatalf("accepted wrong-prefix or smuggled payload: %+v", request)
		}
	}
}
