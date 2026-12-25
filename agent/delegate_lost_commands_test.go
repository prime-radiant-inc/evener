package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// lostCrew is what a daemon leaves behind that died while a delegate and that
// one's own delegate were at work, each with commands in the background.
type lostCrew struct {
	coldDelegateFixture
	outer, inner lostDelegate
}

// lostDelegate is one delegate of a lostCrew. running has no end in any
// journal. ended has one its delegate was told of, in the delegate's own
// journal alone: the daemon died before the parent's copy got it.
type lostDelegate struct {
	delegateID, sessionID, parentSessionID string
	running, ended                         string
}

func newLostCrew(t *testing.T) *lostCrew {
	t.Helper()
	crew := &lostCrew{coldDelegateFixture: newColdDelegateFixture(t, "")}
	crew.outer = lostDelegate{delegateID: crew.delegateID, sessionID: crew.childID, parentSessionID: crew.meta.ID}
	crew.inner = lostDelegate{delegateID: identifier.MustNewDelegateID(), sessionID: identifier.MustNewSessionID(), parentSessionID: crew.childID}
	at := time.Unix(1_700_000_300, 0).UTC()

	stored, err := delegatestore.ReadEvents(delegateResourceStorePath(crew.stateDir, crew.meta.ID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	state, err := delegatestore.Fold(stored)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	descriptor := cloneDelegateStartDescriptor(state[crew.outer.delegateID].Descriptor)
	descriptor.ChildSessionID = crew.inner.sessionID
	descriptor.TranscriptRef = encodeRef("", crew.inner.sessionID)
	descriptor.OwnerSessionID = crew.outer.sessionID
	descriptor.ParentDelegateID = crew.outer.delegateID
	started := func(delegateID string) delegatestore.Event {
		return delegatestore.Event{
			Kind: delegatestore.EventDelegateRunStarted, TS: at, DelegateID: delegateID,
			RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: at},
		}
	}
	appendColdFixtureEvents(t, crew.coldDelegateFixture,
		started(crew.outer.delegateID),
		delegatestore.Event{
			Kind: delegatestore.EventDelegateCreated, TS: at, DelegateID: crew.inner.delegateID,
			Created: &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		started(crew.inner.delegateID),
	)
	meta := crew.meta
	meta.ID, meta.ParentSessionID, meta.IsSubagent = crew.inner.sessionID, crew.outer.sessionID, true
	if err := schema.SaveSessionMeta(crew.stateDir, meta); err != nil {
		t.Fatalf("save inner session meta: %v", err)
	}
	writer, err := transcript.NewWriter(transcriptPath(crew.stateDir, crew.inner.sessionID), transcript.Header{
		SessionID: crew.inner.sessionID, ParentSessionID: crew.outer.sessionID, Task: descriptor.Task,
		ProfileID: descriptor.ResolvedProfileID, Model: descriptor.ResolvedModel, WorkingDir: crew.workspace, Depth: 2,
	})
	if err != nil {
		t.Fatalf("create inner transcript: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close inner transcript: %v", err)
	}

	crew.startCommands(t, &crew.outer, &crew.inner)
	return crew
}

// startCommands gives every delegate its commands, each copied to the parent.
// Parents come before their own delegates.
func (crew *lostCrew) startCommands(t *testing.T, delegates ...*lostDelegate) {
	t.Helper()
	at := time.Unix(1_700_000_300, 0).UTC()
	journals := make(map[string]*jobManager)
	open := func(sessionID, delegateID string) *jobManager {
		jm, err := newJobManagerNoSync(crew.stateDir, sessionID, nil)
		if err != nil {
			t.Fatalf("open the journal of %s: %v", sessionID, err)
		}
		jm.now = func() time.Time { return at }
		jm.parentDelegateID = delegateID
		journals[sessionID] = jm
		return jm
	}
	open(crew.meta.ID, "")
	for _, delegate := range delegates {
		jm := open(delegate.sessionID, delegate.delegateID)
		jm.forward = journals[delegate.parentSessionID].forwardEvent
		delegate.startCommands(t, jm)
	}
	for _, jm := range journals {
		if err := jm.closeStoreOnly(); err != nil {
			t.Fatalf("close a journal: %v", err)
		}
	}
}

// damageJournal leaves of a session's record of its commands one line that is
// no record.
func (crew *lostCrew) damageJournal(t *testing.T, sessionID string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(jobsDir(crew.stateDir, sessionID), "jobs.jsonl"), []byte("damaged\n{}\n"), 0o600); err != nil {
		t.Fatalf("damage the journal of %s: %v", sessionID, err)
	}
}

func (d *lostDelegate) startCommands(t *testing.T, jm *jobManager) {
	t.Helper()
	for _, id := range []*string{&d.running, &d.ended} {
		rec, err := jm.createShell(createShellOpts{Command: "sleep 600"})
		if err != nil {
			t.Fatalf("start a command: %v", err)
		}
		*id = rec.JobID
		if err := jm.running[rec.JobID].output.Close(); err != nil {
			t.Fatalf("close a command's output: %v", err)
		}
	}
	at := jm.now()
	const generation = "seen-end"
	for _, event := range []jobstore.Event{
		{Kind: jobstore.EventJobFinished, TS: at, JobID: d.ended, Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: generation},
		{Kind: jobstore.EventJobNotificationPending, TS: at, JobID: d.ended, TerminalGen: generation},
		{Kind: jobstore.EventJobNotificationDelivered, TS: at, JobID: d.ended, TerminalGen: generation},
	} {
		if err := jm.store.Append(event); err != nil {
			t.Fatalf("record a command's end: %v", err)
		}
	}
}

// recorded returns what the journal of a session says of a job, and how often
// it says that the job ended.
func (crew *lostCrew) recorded(t *testing.T, sessionID, jobID string) (*jobstore.JobRecord, int) {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jobsDir(crew.stateDir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", sessionID, err)
	}
	rec := jobstore.Fold(events)[jobID]
	if rec == nil {
		t.Fatalf("the journal of %s has no job %s", sessionID, jobID)
	}
	ends := 0
	for _, event := range events {
		if event.JobID == jobID && event.Kind == jobstore.EventJobFinished {
			ends++
		}
	}
	return rec, ends
}

// requireSettled requires that each command of the crew ended once, in its
// delegate's journal and in the copy the parent has, and that nobody is woken for it.
func (crew *lostCrew) requireSettled(t *testing.T, root *Session) {
	t.Helper()
	for name, delegate := range map[string]lostDelegate{"outer": crew.outer, "inner": crew.inner} {
		for jobID, want := range map[string]jobstore.Status{delegate.running: jobstore.StatusStopped, delegate.ended: jobstore.StatusCompleted} {
			for journal, sessionID := range map[string]string{"own": delegate.sessionID, "parent's": delegate.parentSessionID} {
				if rec, ends := crew.recorded(t, sessionID, jobID); rec.Status != want || ends != 1 {
					t.Errorf("%s delegate's %s journal has a command as %s with %d ends, want %s with one", name, journal, rec.Status, ends, want)
				}
			}
		}
		if rec, _ := crew.recorded(t, delegate.sessionID, delegate.running); rec.Reason != "runtime_lost" {
			t.Errorf("%s delegate's lost command ended for the reason %q", name, rec.Reason)
		}
		if root.subagents.get(delegate.sessionID) != nil {
			t.Errorf("the restart opened the %s delegate", name)
		}
		// What the outer delegate is owed is the report on its own lost delegate.
		for _, id := range root.delegateController.unheldDelegateAttentionIDs(delegate.delegateID) {
			if !strings.HasPrefix(id, delegateAttentionID("")) {
				t.Errorf("the restart owes the %s delegate a wake for %s", name, id)
			}
		}
	}
	if got := len(crew.adapter.Requests()); got != 0 {
		t.Errorf("the restart made %d model requests", got)
	}
}

// A daemon that settles the delegates its predecessor lost ends their commands
// too, whichever start gets that far, and the next one finds nothing to do.
func TestRestartEndsTheCommandsOfLostDelegates(t *testing.T) {
	t.Parallel()
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("a start died behind the runs=%v", interrupted), func(t *testing.T) {
			t.Parallel()
			crew := newLostCrew(t)
			if interrupted {
				crew.settleRunsOnly(t)
			}
			for range 2 {
				root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
				crew.requireSettled(t, root)
				root.Close()
			}
		})
	}
}

// settleRunsOnly is a start that settled the lost runs and got no further.
func (crew *lostCrew) settleRunsOnly(t *testing.T) {
	t.Helper()
	store, err := delegatestore.Open(delegateResourceStorePath(crew.stateDir, crew.meta.ID))
	if err != nil {
		t.Fatalf("open delegate journal: %v", err)
	}
	defer func() { _ = store.Close() }()
	controller, err := openDelegateTreeController(delegateTreeControllerConfig{store: store, rootSessionID: crew.meta.ID, stateDir: crew.stateDir})
	if err != nil {
		t.Fatalf("open delegate controller: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(crew.stateDir, controller.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := controller.Reconcile(evidence)
	if err != nil {
		t.Fatalf("settle the lost runs: %v", err)
	}
	if plans.retirementRelease != nil {
		plans.retirementRelease()
	}
}

// A session takes the ends its copies missed from every owner it can read. One
// it cannot read keeps neither these back nor the session, which says so once at
// each start.
func TestSessionOpensBesideAnOwnerWhoseCommandsCannotBeRead(t *testing.T) {
	t.Parallel()
	crew := &lostCrew{coldDelegateFixture: newColdDelegateFixture(t, "")}
	for _, owner := range []*lostDelegate{&crew.outer, &crew.inner} {
		*owner = lostDelegate{delegateID: identifier.MustNewDelegateID(), sessionID: identifier.MustNewSessionID(), parentSessionID: crew.meta.ID}
	}
	crew.startCommands(t, &crew.outer, &crew.inner)
	crew.damageJournal(t, crew.outer.sessionID)
	for range 2 {
		root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
		if rec, ends := crew.recorded(t, crew.meta.ID, crew.inner.ended); rec.Status != jobstore.StatusCompleted || ends != 1 {
			t.Errorf("the copy with a readable owner is %s with %d ends, want %s with one", rec.Status, ends, jobstore.StatusCompleted)
		}
		if rec, ends := crew.recorded(t, crew.meta.ID, crew.outer.ended); rec.Status != jobstore.StatusRunning || ends != 0 {
			t.Errorf("the copy with an unreadable owner is %s with %d ends, want it untouched", rec.Status, ends)
		}
		if warnings := drainSessionWarnings(root); len(warnings) != 1 {
			t.Errorf("the session gave the warnings %+v, want one", warnings)
		}
		root.Close()
	}
}

// The repair of a delegate's journal is written although a delegate of its own
// left a journal that cannot be read; its copies then end as lost.
func TestDelegateRepairGoesOnWithoutAnUnreadableOwner(t *testing.T) {
	t.Parallel()
	crew := newLostCrew(t)
	crew.damageJournal(t, crew.inner.sessionID)
	controller := &delegateTreeController{now: time.Now}
	warnings, err := controller.repairShells(delegateShellRepairPlan{
		delegateID:    crew.outer.delegateID,
		storePath:     filepath.Join(jobsDir(crew.stateDir, crew.outer.sessionID), "jobs.jsonl"),
		runningJobIDs: []string{crew.outer.running, crew.inner.running, crew.inner.ended},
		ownerRests:    true,
	})
	if err != nil {
		t.Errorf("repair the journal: %v", err)
	}
	if len(warnings) != 1 {
		t.Errorf("the repair gave the warnings %+v, want one", warnings)
	}
	for _, jobID := range []string{crew.outer.running, crew.inner.running, crew.inner.ended} {
		if rec, ends := crew.recorded(t, crew.outer.sessionID, jobID); rec.Status != jobstore.StatusStopped || ends != 1 {
			t.Errorf("a command is %s with %d ends, want %s with one", rec.Status, ends, jobstore.StatusStopped)
		}
	}
}

// A lost delegate hears of its commands when somebody writes to it, once.
func TestMessageToALostDelegateTellsItOfItsCommandsOnce(t *testing.T) {
	t.Parallel()
	crew := newLostCrew(t)
	notices := 0
	answer := func(request llm.Request) llm.Response {
		notices = 0
		for _, message := range request.Messages {
			notices += strings.Count(message.Text(), `<job-notification job_id="`+crew.outer.running+`"`)
		}
		return agenttest.CommunicateResponse(true, "done")
	}
	crew.adapter.setSteps([]func(llm.Request) llm.Response{answer, answer, answer, answer})
	root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
	call := root.reg.ExecuteCall(context.Background(), root.env, llm.ToolCallData{
		ID: "go-on", Name: "delegate_send",
		Arguments: json.RawMessage(fmt.Sprintf(`{"to":%q,"content":"go on"}`, crew.outer.delegateID)),
	})
	if call.IsError {
		t.Fatalf("write to the lost delegate: %s", call.Output)
	}
	waitForStableSupervisionRun(t, root, crew.outer.sessionID)
	if notices != 1 {
		t.Errorf("the delegate's last request shows its lost command's notice %d times, want once", notices)
	}
	for _, sessionID := range []string{crew.outer.sessionID, crew.meta.ID} {
		if _, ends := crew.recorded(t, sessionID, crew.outer.running); ends != 1 {
			t.Errorf("the journal of %s says %d times that the command ended, want once", sessionID, ends)
		}
	}
}
