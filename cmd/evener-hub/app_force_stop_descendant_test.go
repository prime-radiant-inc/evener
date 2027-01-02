package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestProjectManagerForceStopChecksOwnedSessions(t *testing.T) {
	stateDir, runDir := t.TempDir(), t.TempDir()
	parent := buildRPCParentSession(t, stateDir)
	child := buildUpgradeDelegate(t, stateDir, parent)
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir})
	var events []string
	owner, _, _, caller := managerReadFixture(t)
	owner.cfg.RunDir, owner.cfg.StateDir = runDir, stateDir
	owner.cfg.ResumeLocks = hubcore.NewResumeLocks()
	owner.cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		return &forceStopProcess{events: &events}, nil
	})
	caller.ProjectManager = true
	request := appwire.SessionOperationRequest{Stop: &appwire.SessionStopRequest{Mode: "force_stop", ForceStop: &appwire.ThreadForceStopParams{Ref: localAppRef(parent)}}}
	home := schema.EnvironmentInfo{WorkingDir: t.TempDir()}
	setChildProject := func(project schema.EnvironmentInfo) {
		web := NewWebServer(testWebConfig(t, hubcore.WebConfig{}))
		web.injectMetasForTest([]schema.SessionMeta{
			{ID: "manager", Manager: true, ProjectManager: true, EnvInfo: home},
			{ID: parent, EnvInfo: home},
			{ID: child, ParentSessionID: parent, IsSubagent: true, EnvInfo: project},
		})
		owner.navigation = web.navigation
	}
	setChildProject(schema.EnvironmentInfo{WorkingDir: t.TempDir()})
	_, err := owner.Invoke(t.Context(), caller, request)
	if state := owner.cfg.ResumeLocks.RecoveryState(child); slices.Contains(events, "kill") || state.Epoch != 0 {
		t.Fatalf("cross-project force stop: events=%v child=%+v err=%v", events, state, err)
	}
	assertWireCode(t, err, appwire.CodeInvalidRequest)
	setChildProject(home)
	managerInvoke(t, owner, caller, request)
	if !slices.Contains(events, "kill") {
		t.Fatalf("in-project stop did not reach daemon: %v", events)
	}
}

func TestForceStopInvalidatesQueuedOwnedChild(t *testing.T) {
	stateDir, runDir := t.TempDir(), t.TempDir()
	parent := buildRPCParentSession(t, stateDir)
	child := buildUpgradeDelegate(t, stateDir, parent)
	fork, err := agent.ForkSession(stateDir, parent, 1, "fork", "")
	if err != nil {
		t.Fatal(err)
	}
	locks := hubcore.NewResumeLocks()
	cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) { return nil, daemonprocess.ErrExited })}
	ctx := admitSessionConnection(t.Context(), cfg)
	epoch := sessionRequestRecoveryEpoch(ctx, cfg, "local:"+child, "")
	forkEpoch := sessionRequestRecoveryEpoch(ctx, cfg, "local:"+fork, "")
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir})
	if err := forceStopThread(context.Background(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil); err != nil {
		t.Fatal(err)
	}
	if err := sessionActionRecoveryError(ctx, cfg, "local:"+child, "", epoch); err == nil {
		t.Fatal("queued child action survived owner force stop")
	}
	if err := sessionActionRecoveryError(ctx, cfg, "local:"+fork, "", forkEpoch); err != nil {
		t.Fatalf("independent fork fenced: %v", err)
	}
	launches := 0
	cfg.Spawner = &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		launches++
		if req.SessionID != child {
			t.Errorf("child redirected to %s", req.SessionID)
		}
		return rendezvous.Entry{}, errors.New("launcher observed")
	}}
	if _, err := hubThreadResume(ctx, cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + child}); !isSessionRecoveryAdmissionError(err) {
		t.Fatalf("stale resume error=%v", err)
	}
	if launches != 0 {
		t.Fatal("stale resume launched")
	}
	fresh := admitSessionConnection(t.Context(), cfg)
	if err := sessionActionRecoveryError(fresh, cfg, "local:"+child, "", locks.RecoveryState(child).Epoch); err != nil {
		t.Fatalf("fresh child intent blocked: %v", err)
	}
	_, _ = hubThreadResume(fresh, cfg, nil, appwire.ThreadResumeParams{Ref: "local:" + child})
	if launches != 1 {
		t.Fatalf("fresh child resume launches=%d", launches)
	}
	if state := locks.RecoveryState(child); state.ResumeRequired || state.ResumeSessionID != "" {
		t.Fatalf("child acquired root resume authority: %+v", state)
	}

}

type forceStopDelegateFenceCase struct {
	name       string
	waitErr    error
	duringWait bool
	createLate bool
}

func TestForceStopFencesDelegatesAroundTermination(t *testing.T) {
	for _, tc := range []forceStopDelegateFenceCase{
		{name: "created during termination", duringWait: true},
		{name: "created before failed exit confirmation", waitErr: context.DeadlineExceeded, duringWait: true},
		{name: "created after failed confirmation", waitErr: context.DeadlineExceeded, createLate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir, runDir := t.TempDir(), t.TempDir()
			parent := buildRPCParentSession(t, stateDir)
			locks := hubcore.NewResumeLocks()
			var events []string
			var child string
			cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks,
				DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
					return &forceStopProcess{events: &events, waitErr: tc.waitErr, onWait: func() {
						if tc.duringWait {
							child = buildUpgradeDelegate(t, stateDir, parent)
						}
					}}, nil
				})}
			old := admitSessionConnection(t.Context(), cfg)
			writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir})
			err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil)
			if tc.waitErr != nil {
				if err == nil {
					t.Fatal("expected exit confirmation failure")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.createLate {
				child = buildUpgradeDelegate(t, stateDir, parent)
			}
			if child == "" {
				t.Fatal("fixture did not create child")
			}
			if err := sessionConnectionRecoveryError(old, cfg, "local:"+child, ""); err == nil {
				t.Fatal("late child escaped recovery fence")
			}
		})
	}
}

func TestForceStopConfirmsExitedOwnerWithTornDelegateTail(t *testing.T) {
	stateDir, runDir := t.TempDir(), t.TempDir()
	parent := buildRPCParentSession(t, stateDir)
	child := buildUpgradeDelegate(t, stateDir, parent)
	path := filepath.Join(stateDir, "sessions", parent, "delegates.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"events\":["); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	locks := hubcore.NewResumeLocks()
	cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) { return nil, daemonprocess.ErrExited })}
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir})
	for range 2 {
		old := admitSessionConnection(t.Context(), cfg)
		if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil); err != nil {
			t.Fatal(err)
		}
		if err := sessionConnectionRecoveryError(old, cfg, "local:"+child, ""); err == nil {
			t.Fatal("committed child escaped fence")
		}
	}
}

func TestForceStopResumedDelegateFencesHistoricalDescendants(t *testing.T) {
	stateDir, runDir := t.TempDir(), t.TempDir()
	root := buildRPCParentSession(t, stateDir)
	resumed := buildUpgradeDelegate(t, stateDir, root)
	seq := 1
	addDelegate := func(parent, parentEdge, edge string) string {
		t.Helper()
		child, err := agent.ForkSession(stateDir, parent, 1, "nested delegate", "")
		if err != nil {
			t.Fatal(err)
		}
		meta, err := schema.LoadSessionMeta(stateDir, child)
		if err != nil {
			t.Fatal(err)
		}
		meta.IsSubagent, meta.JobTreeRootSessionID = true, root
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		seq++
		descriptor := map[string]any{"child_session_id": child, "transcript_ref": "local:" + child, "owner_session_id": root, "parent_delegate_id": parentEdge, "task": "nested", "agent_type": "explorer", "tool_name_ceiling": []string{"communicate"}, "resumable": true, "config": map[string]any{}}
		batch, err := json.Marshal(map[string]any{"events": []map[string]any{{"kind": "delegate_created", "seq": seq, "delegate_id": edge, "created": map[string]any{"descriptor": descriptor}}}})
		if err != nil {
			t.Fatal(err)
		}
		journal, err := os.OpenFile(filepath.Join(stateDir, "sessions", root, "delegates.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := journal.Write(append(batch, '\n')); err != nil {
			t.Fatal(err)
		}
		if err := journal.Close(); err != nil {
			t.Fatal(err)
		}
		return child
	}
	child := addDelegate(resumed, "dlg_upgrade", "dlg_nested")
	grandchild := addDelegate(child, "dlg_nested", "dlg_deep")
	sibling := addDelegate(root, "", "dlg_sibling")
	ids, err := agent.SessionOwnedDelegateIDs(t.Context(), stateDir, resumed)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{child, grandchild}
	slices.Sort(want)
	if !slices.Equal(ids, want) {
		t.Fatalf("resumed owner descendants=%v, want %v", ids, want)
	}
	locks := hubcore.NewResumeLocks()
	var events []string
	var late string
	cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks, DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		return &forceStopProcess{events: &events, onWait: func() { late = addDelegate(child, "dlg_nested", "dlg_late") }}, nil
	})}
	old := admitSessionConnection(t.Context(), cfg)
	epochs := map[string]uint64{}
	for _, id := range want {
		epochs[id] = sessionRequestRecoveryEpoch(old, cfg, "local:"+id, "")
	}
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: resumed, ThreadID: resumed, StateDir: stateDir})
	if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + resumed}, nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range want {
		if locks.RecoveryState(id).Epoch == epochs[id] {
			t.Fatal("historical descendant admission epoch did not advance")
		}
		if err := sessionActionRecoveryError(old, cfg, "local:"+id, "", epochs[id]); err == nil {
			t.Fatal("queued historical descendant survived force stop")
		}
	}
	if late == "" {
		t.Fatal("late descendant not created")
	}
	if err := sessionConnectionRecoveryError(old, cfg, "local:"+late, ""); err == nil {
		t.Fatal("late descendant escaped resumed owner fence")
	}
	for _, id := range []string{root, sibling} {
		if locks.RecoveryState(id).Epoch != 0 {
			t.Fatal("unrelated controller or sibling was fenced")
		}
		if err := sessionConnectionRecoveryError(old, cfg, "local:"+id, ""); err != nil {
			t.Fatalf("unrelated session rejected: %v", err)
		}
	}
}

func TestForceStopFailedTerminationBlocksFreshDescendantActions(t *testing.T) {
	for _, failure := range []string{"kill", "wait", "late"} {
		t.Run(failure, func(t *testing.T) {
			stateDir, runDir, recoveryDir := t.TempDir(), t.TempDir(), t.TempDir()
			parent := buildRPCParentSession(t, stateDir)
			child := ""
			if failure != "late" {
				child = buildUpgradeDelegate(t, stateDir, parent)
			}
			locks, err := hubcore.NewPersistentResumeLocks(recoveryDir)
			if err != nil {
				t.Fatal(err)
			}
			var events []string
			process := &forceStopProcess{events: &events}
			if failure == "kill" {
				process.killErr = errors.New("signal failed")
			} else {
				process.waitErr = context.DeadlineExceeded
			}
			cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks,
				DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) { return process, nil })}
			writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir})
			if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil); err == nil {
				t.Fatal("expected failed termination")
			}
			if failure == "late" {
				child = buildUpgradeDelegate(t, stateDir, parent)
			}
			for _, restart := range []bool{false, true} {
				if restart {
					cfg.ResumeLocks, err = hubcore.NewPersistentResumeLocks(recoveryDir)
					if err != nil {
						t.Fatal(err)
					}
				}
				fresh := admitSessionConnection(t.Context(), cfg)
				called := false
				_, err := withSessionActionOwnership(fresh, cfg, "local:"+child, "", func() (bool, error) { called = true; return true, nil })
				if called || !isSessionRecoveryAdmissionError(err) {
					t.Fatalf("restart=%v descendant action ran=%v error=%v", restart, called, err)
				}
				if state := cfg.ResumeLocks.RecoveryState(child); state.ResumeSessionID != "" {
					t.Fatalf("child acquired root identity: %+v", state)
				}
			}
			process.killErr, process.waitErr = nil, nil
			if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil); err != nil {
				t.Fatal(err)
			}
			cfg.ResumeLocks, err = hubcore.NewPersistentResumeLocks(recoveryDir)
			if err != nil {
				t.Fatal(err)
			}
			fresh := admitSessionConnection(t.Context(), cfg)
			if err := sessionActionRecoveryError(fresh, cfg, "local:"+child, "", cfg.ResumeLocks.RecoveryState(child).Epoch); err != nil {
				t.Fatalf("confirmed stop still blocks child: %v", err)
			}
			if !cfg.ResumeLocks.RecoveryState(parent).ResumeRequired {
				t.Fatal("exit confirmation acknowledged root Resume")
			}

		})
	}
}

// TestForceStopRefusalRejectsDescendantFences is the Medium RoboRev reported
// against the descendant fence lifecycle: fenceDescendants always finished
// normally, even when the request was refused before any cancellation (an
// identity or deletion conflict under the fence), so the refusal advanced
// descendant admission epochs and connection sequences and invalidated
// existing clients although the refusal canceled nothing. A refusal that has
// canceled nothing must reject the descendant fences it installed; they finish
// normally only once the stop committed or termination was attempted.
func TestForceStopRefusalRejectsDescendantFences(t *testing.T) {
	for _, refusal := range []string{"deletion conflict", "identity conflict"} {
		t.Run(refusal, func(t *testing.T) {
			stateDir, runDir := t.TempDir(), t.TempDir()
			parent := buildRPCParentSession(t, stateDir)
			child := buildUpgradeDelegate(t, stateDir, parent)
			entry := rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir, StartedAt: time.Now()}
			writeRendezvous(t, runDir, entry)
			locks := hubcore.NewResumeLocks()
			store, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			original := deletionTargetState
			calls := 0
			deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
				calls++
				if refusal == "deletion conflict" {
					// The request's entry fence check passes; the deletion record
					// is published before the validation that runs under the alias
					// reservations, after the descendant fences exist.
					return hubcore.DeletionStateDeleting, calls > 1
				}
				// The identity revalidation under the fence must observe a
				// replacement claim: rewrite the entry's identity after the
				// descendant fences exist, before the revalidation.
				if calls == 2 {
					entry.StartedAt = entry.StartedAt.Add(time.Minute)
					writeRendezvous(t, runDir, entry)
				}
				return hubcore.DeletionStateDeleting, false
			}
			defer func() { deletionTargetState = original }()
			var events []string
			cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
				DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
					events = append(events, "open")
					return &forceStopProcess{events: &events}, nil
				})}
			params := appwire.ThreadForceStopParams{Ref: "local:" + parent}
			if refusal == "identity conflict" {
				expected := daemonIdentity(entry)
				params.ExpectedDaemon = &expected
			}
			before := locks.RecoveryState(child)
			stopped := forceStopThread(t.Context(), cfg, params, nil)
			if stopped == nil {
				t.Fatal("force stop with a pre-cancellation refusal succeeded")
			}
			if refusal == "deletion conflict" && !isTargetDeletedError(stopped) {
				t.Fatalf("force stop error = %v, want the target-deleted refusal", stopped)
			}
			if after := locks.RecoveryState(child); after != before {
				t.Fatalf("refused force stop left the descendant fence applied: before=%+v, after=%+v", before, after)
			}
			if slices.Contains(events, "kill") {
				t.Fatalf("a refused force stop reached process control: %v", events)
			}
		})
	}
}

// TestForceStopPostDrainRefusalRejectsPreCancellationDescendantFences is the
// Medium RoboRev reported against the post-drain refusal path: refuseStop
// rejected only the main recovery fence when the drain canceled nothing, so
// the descendant fences installed before the cancellation stayed advanced and
// a refused stop permanently staled existing descendant clients — their Epoch
// and connection-level recovery sequence kept the advance the refusal should
// have rolled back, exactly as TestForceStopRefusedAfterUncanceledDrainRollsBackFence
// pins for the main fence. A post-drain refusal that canceled nothing must
// reject the fences installed before the drain alongside its own; fences the
// post-termination scan installs later stay non-rejected.
func TestForceStopPostDrainRefusalRejectsPreCancellationDescendantFences(t *testing.T) {
	stateDir, runDir := t.TempDir(), t.TempDir()
	parent := buildRPCParentSession(t, stateDir)
	child := buildUpgradeDelegate(t, stateDir, parent)
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir, StartedAt: time.Now()})
	locks := hubcore.NewResumeLocks()
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	original := deletionTargetState
	calls := 0
	// The request's entry fence check (call 1) and the pre-cancellation check
	// under the alias reservations (call 2) pass; the deletion publishes after
	// the uncanceled drain, so the post-ownership re-validation (call 3)
	// refuses through refuseStop.
	deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
		calls++
		return hubcore.DeletionStateDeleting, calls > 2
	}
	defer func() { deletionTargetState = original }()
	var events []string
	cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
			events = append(events, "open")
			return &forceStopProcess{events: &events}, nil
		})}
	beforeParent, beforeChild := locks.RecoveryState(parent), locks.RecoveryState(child)
	stopped := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil)
	if stopped == nil {
		t.Fatal("force stop with a post-drain deletion succeeded")
	}
	if !isTargetDeletedError(stopped) {
		t.Fatalf("force stop error = %v, want the target-deleted refusal", stopped)
	}
	if after := locks.RecoveryState(child); after != beforeChild {
		t.Fatalf("refused force stop left the descendant fence applied: before=%+v, after=%+v", beforeChild, after)
	}
	if after := locks.RecoveryState(parent); after != beforeParent {
		t.Fatalf("refused force stop left the recovery fence applied: before=%+v, after=%+v", beforeParent, after)
	}
	if slices.Contains(events, "kill") {
		t.Fatalf("a refused force stop reached process control: %v", events)
	}
}

// forceStopExitFixture is one verified-exit force stop: a live rendezvous entry,
// persistent recovery locks, and a deletion store, so the stop can reach its
// confirmation write the way production does.
type forceStopExitFixture struct {
	runDir, stateRoot, sessionID string
	entry                        rendezvous.Entry
	locks                        *hubcore.ResumeLocks
	cfg                          hubcore.WebConfig
	events                       []string
	commits                      int
}

func newForceStopExitFixture(t *testing.T) *forceStopExitFixture {
	t.Helper()
	f := &forceStopExitFixture{
		runDir:    t.TempDir(),
		stateRoot: t.TempDir(),
		sessionID: hubtest.SessionID(t),
	}
	f.entry = rendezvous.Entry{
		PID: 4301, SessionID: f.sessionID, ThreadID: f.sessionID,
		WorkspaceRef: "local:" + f.sessionID, Protocol: appwire.ProtocolVersion,
		Endpoint: "ws://127.0.0.1:1/rpc", StartedAt: time.Now(),
	}
	writeRendezvous(t, f.runDir, f.entry)
	locks, err := hubcore.NewPersistentResumeLocks(f.stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	f.locks = locks
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = hubcore.WebConfig{
		RunDir: f.runDir, HubStateRoot: f.stateRoot, ResumeLocks: locks, DeletionStore: store,
	}
	return f
}

// failSecondRecoveryCommit arms the recovery store so its second write fails:
// the force stop's PersistForceStop commits first, and the
// ConfirmForceStop the stop ends with is the write this refusal describes.
func (f *forceStopExitFixture) failSecondRecoveryCommit(boom error) {
	f.locks.SetRecoveryStoreFaultsForTest(func() error {
		f.commits++
		if f.commits == 2 {
			return boom
		}
		return nil
	}, nil)
}

func (f *forceStopExitFixture) run(t *testing.T) error {
	t.Helper()
	return forceStopThread(t.Context(), f.cfg, appwire.ThreadForceStopParams{Ref: "local:" + f.sessionID}, nil)
}

// TestForceStopConfirmFailureOnTheKilledPath drives the stop through signal and
// wait and fails its trailing ConfirmForceStop write. The exit was observed, but
// the durable confirmation did not land, so the request reports the persistence
// failure and the recovery obligation stays unconfirmed for the explicit Resume
// to answer.
func TestForceStopConfirmFailureOnTheKilledPath(t *testing.T) {
	f := newForceStopExitFixture(t)
	f.cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		return &forceStopProcess{events: &f.events}, nil
	})
	boom := errors.New("confirm-force-stop write refused")
	f.failSecondRecoveryCommit(boom)

	err := f.run(t)
	assertForceStopUnavailable(t, err, "ConfirmForceStop failure")
	if f.commits != 2 {
		t.Fatalf("recovery commits = %d, want the force-stop persist then its confirmation", f.commits)
	}
	if !slices.Contains(f.events, "kill") || !slices.Contains(f.events, "wait") {
		t.Fatalf("events = %v, want the killed path to signal and wait", f.events)
	}
	state := f.locks.RecoveryState(f.sessionID)
	if !state.ResumeRequired || state.ExitConfirmed {
		t.Fatalf("state = %+v, want the stop obligation left unconfirmed", state)
	}
}

// TestForceStopConfirmFailureOnTheExitedPath is the same refusal on the arm
// that found the process already gone: no signal is sent, but the trailing
// confirmation write still fails and must surface the same way.
func TestForceStopConfirmFailureOnTheExitedPath(t *testing.T) {
	f := newForceStopExitFixture(t)
	f.cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		return nil, daemonprocess.ErrExited
	})
	boom := errors.New("confirm-force-stop write refused")
	f.failSecondRecoveryCommit(boom)

	err := f.run(t)
	assertForceStopUnavailable(t, err, "ConfirmForceStop failure")
	if f.commits != 2 {
		t.Fatalf("recovery commits = %d, want the force-stop persist then its confirmation", f.commits)
	}
	if slices.Contains(f.events, "kill") {
		t.Fatal("the exited path signaled a process that was already gone")
	}
	state := f.locks.RecoveryState(f.sessionID)
	if !state.ResumeRequired || state.ExitConfirmed {
		t.Fatalf("state = %+v, want the stop obligation left unconfirmed", state)
	}
}

// assertForceStopUnavailable checks the wire class the stop's persistence
// refusals answer with, without asserting on the message copy.
func assertForceStopUnavailable(t *testing.T, err error, what string) {
	t.Helper()
	var wire appwire.WireError
	if err == nil || !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("%s = %v, want an Unavailable wire error", what, err)
	}
}

// TestForceStopCancelAfterOwnershipConfirmation covers the request-context
// cancellation that lands after every ownership check passed and before
// recovery persistence: confirmOwnership's final ctx check is the only thing
// that can stop the stop there. Nothing was signaled and no recovery obligation
// was installed, so the refusal stays admission-neutral.
func TestForceStopCancelAfterOwnershipConfirmation(t *testing.T) {
	f := newForceStopExitFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	opens := 0
	f.cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		opens++
		if opens == 2 {
			// The second open is confirmOwnership's exit re-check: cancel after
			// the last phase boundary, while it still believes the stop can go on.
			cancel()
		}
		return nil, daemonprocess.ErrExited
	})
	before := f.locks.RecoveryState(f.sessionID)

	err := forceStopThread(ctx, f.cfg, appwire.ThreadForceStopParams{Ref: "local:" + f.sessionID}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stop error = %v, want context.Canceled", err)
	}
	if opens != 2 {
		t.Fatalf("process opens = %d, want open then the ownership re-check", opens)
	}
	if f.commits != 0 {
		t.Fatalf("recovery commits = %d, want none: the cancel landed before persistence", f.commits)
	}
	after := f.locks.RecoveryState(f.sessionID)
	if after.ResumeRequired || after.ExitConfirmed || after.Stopping != 0 {
		t.Fatalf("canceled stop installed a recovery obligation: before=%+v after=%+v", before, after)
	}
}

// TestForceStopCancelAfterProcessVerification covers the earlier phase
// boundary: the process was opened and verified, then the request context
// canceled before the descendant scan. Nothing was signaled and no recovery
// obligation was installed.
func TestForceStopCancelAfterProcessVerification(t *testing.T) {
	f := newForceStopExitFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	f.cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		cancel()
		return &forceStopProcess{events: &f.events}, nil
	})
	before := f.locks.RecoveryState(f.sessionID)

	err := forceStopThread(ctx, f.cfg, appwire.ThreadForceStopParams{Ref: "local:" + f.sessionID}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled stop error = %v, want context.Canceled", err)
	}
	if slices.Contains(f.events, "kill") || slices.Contains(f.events, "wait") {
		t.Fatalf("events = %v, want a stop that canceled before signaling", f.events)
	}
	if f.commits != 0 {
		t.Fatalf("recovery commits = %d, want none: the cancel landed before persistence", f.commits)
	}
	after := f.locks.RecoveryState(f.sessionID)
	if after.ResumeRequired || after.ExitConfirmed || after.Stopping != 0 {
		t.Fatalf("canceled stop installed a recovery obligation: before=%+v after=%+v", before, after)
	}
}

// TestForceStopExpectedDaemonConflictAfterValidation reaches the early
// expectedDaemonConflict arm that follows forceStopEntry in openProcess. The
// caller's identity passes validateForceStopRequest, then the entry-active
// Resume drain pauses the stop long enough for a replacement daemon to publish
// under the same session. The stop must refuse the replacement before opening
// any process; validation alone cannot see a claim that lands after it.
func TestForceStopExpectedDaemonConflictAfterValidation(t *testing.T) {
	f := newForceStopExitFixture(t)
	f.cfg.DaemonProcesses = forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
		t.Error("openProcess opened a process after the addressed daemon was replaced")
		return nil, daemonprocess.ErrExited
	})
	expected := daemonIdentity(f.entry)
	active, err := f.locks.RegisterResume(t.Context(), f.sessionID, []string{f.sessionID},
		map[string]uint64{f.sessionID: f.locks.RecoveryState(f.sessionID).Epoch})
	if err != nil {
		t.Fatalf("RegisterResume: %v", err)
	}
	stopDone := make(chan struct{})
	defer close(stopDone)
	setupErr := make(chan error, 1)
	go func() {
		select {
		case <-active.Context().Done():
		case <-stopDone:
			return
		}
		if err := rendezvous.Remove(f.runDir, f.entry.PID); err != nil {
			setupErr <- err
			active.Complete(nil)
			return
		}
		replacement := f.entry
		replacement.PID = f.entry.PID + 1
		replacement.StartedAt = f.entry.StartedAt.Add(time.Second)
		if _, err := rendezvous.Write(f.runDir, replacement); err != nil {
			setupErr <- err
			active.Complete(nil)
			return
		}
		setupErr <- nil
		active.Complete(nil)
	}()

	err = forceStopThread(t.Context(), f.cfg, appwire.ThreadForceStopParams{
		Ref: "local:" + f.sessionID, ExpectedDaemon: &expected,
	}, nil)
	replaceErr := testwait.Receive(t, "the replacement rendezvous entry", setupErr)
	if replaceErr != nil {
		t.Fatalf("replace rendezvous entry: %v", replaceErr)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("replaced-daemon stop error = %v, want the identity Conflict", err)
	}
}

// The escape's unconfirmed-claim check must be the sibling predicate's: an
// unconfirmed claim whose workspace ref needs canonicalization still names
// the alias (localSpawnWorkspaceRef parses and trims), and an unconfirmed
// claim whose identity cannot be resolved at all can never be excluded. A
// hand-rolled raw-field match misses both and would let the escape confirm
// the old owner's exit and launch a replacement while a live unknown process
// may hold the group.
func TestResumeRefusesClaimlessRecoveryWithNonCanonicalWorkspaceClaim(t *testing.T) {
	runDir := t.TempDir()
	sessionID := "noncanonical-claim-owner"
	forkAlias := "noncanonical-claim-fork"
	// The claim's only identity is a workspace ref that parses to the group's
	// other alias but does not equal it byte-for-byte.
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 1007, Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc", WorkspaceRef: " local:" + forkAlias})
	roster := liveClaimRoster(runDir, &fakeProber{shouldFail: true})
	roster.Refresh()
	if len(roster.UnconfirmedEntries()) != 1 {
		t.Fatal("setup did not stage an unconfirmed claim")
	}
	locks, _, owner := persistedUnconfirmedRecovery(t, sessionID)
	if _, err := locks.PersistForceStop([]string{forkAlias, sessionID}, sessionID, owner); err != nil {
		t.Fatal(err)
	}
	spawned := false
	cfg := hubcore.WebConfig{
		Roster:      roster,
		ResumeLocks: locks,
		DaemonProcesses: forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
			// The persisted owner is provably gone, so only the unconfirmed
			// claim can keep the refusal.
			return nil, daemonprocess.ErrExited
		}),
		Spawner: &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			spawned = true
			return rendezvous.Entry{}, errors.New("spawn sentinel")
		}},
	}
	_, err := hubThreadResume(context.Background(), cfg, nil, appwire.ThreadResumeParams{Session: sessionID})
	if spawned {
		t.Fatal("resume launched a replacement while an unconfirmed live process claimed the group's workspace")
	}
	if !errors.Is(err, errResumeOwnerExitUnconfirmed) {
		t.Fatalf("non-canonical workspace claim did not keep the refusal: %v", err)
	}
}

type forceStopPersistRefusalCase struct {
	name  string
	arm   func(t *testing.T, locks *hubcore.ResumeLocks, stateRoot string) func()
	check func(t *testing.T, before, after hubcore.SessionRecoveryState, stateRoot, sessionID string)
}

func TestForceStopPersistRefusalPublishesOnlyCommittedState(t *testing.T) {
	for _, tc := range []forceStopPersistRefusalCase{
		{
			name: "uncommitted obstruction",
			arm: func(t *testing.T, _ *hubcore.ResumeLocks, stateRoot string) func() {
				if err := os.MkdirAll(filepath.Join(stateRoot, "recovery"), 0o755); err != nil {
					t.Fatal(err)
				}
				return obstructRecoveryDirectory(t, stateRoot)
			},
			check: func(t *testing.T, before, after hubcore.SessionRecoveryState, _, _ string) {
				if after.Epoch != before.Epoch || after.LastRecoverySequence != before.LastRecoverySequence || after.Stopping != before.Stopping {
					t.Fatalf("uncommitted refusal left the fence published: before=%+v after=%+v", before, after)
				}
			},
		},
		{
			name: "committed rename with after-rename sync failure",
			arm: func(t *testing.T, locks *hubcore.ResumeLocks, _ string) func() {
				boom := errors.New("after-rename sync failed")
				locks.SetRecoveryStoreFaultsForTest(nil, func() error { return boom })
				return func() {}
			},
			check: func(t *testing.T, before, after hubcore.SessionRecoveryState, stateRoot, sessionID string) {
				if after.Epoch != before.Epoch+1 {
					t.Fatalf("committed refusal did not mint exactly one epoch advance: before=%+v after=%+v", before, after)
				}
				if !after.ResumeRequired || after.ResumeSessionID != sessionID {
					t.Fatalf("committed refusal lost the recovery obligation: %+v", after)
				}
				restored, err := hubcore.NewPersistentResumeLocks(stateRoot)
				if err != nil {
					t.Fatal(err)
				}
				if !restored.RecoveryState(sessionID).ResumeRequired {
					t.Fatal("committed record was not visible to a reload")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			stateRoot := t.TempDir()
			sessionID := hubtest.SessionID(t)
			entry := rendezvous.Entry{
				PID: 4301, SessionID: sessionID, ThreadID: sessionID, WorkspaceRef: "local:" + sessionID,
				Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc", StartedAt: time.Now(),
			}
			writeRendezvous(t, runDir, entry)
			locks, err := hubcore.NewPersistentResumeLocks(stateRoot)
			if err != nil {
				t.Fatal(err)
			}
			store, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			var events []string
			cfg := hubcore.WebConfig{
				RunDir: runDir, HubStateRoot: stateRoot, ResumeLocks: locks, DeletionStore: store,
				DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
					events = append(events, "open")
					return &forceStopProcess{events: &events}, nil
				}),
			}
			before := locks.RecoveryState(sessionID)
			restore := tc.arm(t, locks, stateRoot)
			defer restore()
			err = forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
			if !errors.Is(err, errPersistSessionRecovery) {
				t.Fatalf("persist refusal did not surface as the stop's error: %v", err)
			}
			after := locks.RecoveryState(sessionID)
			tc.check(t, before, after, stateRoot, sessionID)
			if slices.Contains(events, "kill") {
				t.Fatal("persist failure still signaled the daemon")
			}
		})
	}
}

// The committed-with-error refusal must publish the ROOT fence — the
// obligation landed — while the pre-cancellation descendant fences still
// reject: no signal ever reached the shared process, so nothing happened to
// the descendants, and leaving their fences published would stale child
// clients for a stop that never touched them. RoboRev reported the split on
// the committed-signal fix.
func TestForceStopCommittedPersistErrorRejectsDescendantFences(t *testing.T) {
	stateDir, runDir := t.TempDir(), t.TempDir()
	parent := buildRPCParentSession(t, stateDir)
	child := buildUpgradeDelegate(t, stateDir, parent)
	stateRoot := t.TempDir()
	locks, err := hubcore.NewPersistentResumeLocks(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	entry := rendezvous.Entry{PID: 4242, SessionID: parent, ThreadID: parent, StateDir: stateDir, Protocol: appwire.ProtocolVersion, Endpoint: "ws://127.0.0.1:1/rpc", StartedAt: time.Now()}
	writeRendezvous(t, runDir, entry)
	var events []string
	cfg := hubcore.WebConfig{StateDir: stateDir, RunDir: runDir, HubStateRoot: stateRoot, ResumeLocks: locks,
		DeletionStore: func() *hubcore.DeletionStore {
			s, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return s
		}(),
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
			events = append(events, "open")
			return &forceStopProcess{events: &events}, nil
		})}
	parentBefore := locks.RecoveryState(parent)
	childBefore := locks.RecoveryState(child)
	boom := errors.New("after-rename sync failed")
	locks.SetRecoveryStoreFaultsForTest(nil, func() error { return boom })
	err = forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + parent}, nil)
	if !errors.Is(err, errPersistSessionRecovery) {
		t.Fatalf("committed-with-error did not surface as the stop's error: %v", err)
	}
	parentAfter := locks.RecoveryState(parent)
	childAfter := locks.RecoveryState(child)
	if parentAfter.Epoch != parentBefore.Epoch+1 || !parentAfter.ResumeRequired {
		t.Fatalf("root fence did not publish the committed obligation: before=%+v after=%+v", parentBefore, parentAfter)
	}
	if childAfter.Epoch != childBefore.Epoch || childAfter.LastRecoverySequence != childBefore.LastRecoverySequence {
		t.Fatalf("descendant fence published though nothing signaled the shared process: before=%+v after=%+v", childBefore, childAfter)
	}
	if slices.Contains(events, "kill") {
		t.Fatal("persist failure still signaled the daemon")
	}
}

func TestForceStopDescendantsScanWithoutAJournalFencesNothing(t *testing.T) {
	locks := hubcore.NewResumeLocks()
	for name, stateDir := range map[string]string{"no state dir": "", "no delegate journal": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			d := &forceStopDescendants{locks: locks, stateDir: stateDir, sessionID: "01ABCDEFGHJKMNPQRSTVWXYZ01", fenced: map[string]bool{}}
			if err := d.scan(context.Background(), nil); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if len(d.fences) != 0 {
				t.Fatalf("fences = %d, want none", len(d.fences))
			}
			d.reject()
			d.finish()
		})
	}
}

func TestForceStopDescendantsScanRefusesAnUnreadableJournalAsUnavailable(t *testing.T) {
	d := &forceStopDescendants{locks: hubcore.NewResumeLocks(), stateDir: t.TempDir(), sessionID: "not a session id", fenced: map[string]bool{}}
	err := d.scan(context.Background(), nil)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("scan error = %v, want an unavailable wire error", err)
	}
	if len(d.fences) != 0 {
		t.Fatalf("a failed scan installed %d fences", len(d.fences))
	}
}

func TestDrainEntryResumeWithNoActiveResumeIsANoOp(t *testing.T) {
	cfg := hubcore.WebConfig{ResumeLocks: hubcore.NewResumeLocks()}
	canceled, aliases, release, err := drainEntryResume(context.Background(), cfg, appwire.Ref{SourceID: "local", ThreadID: "01ABCDEFGHJKMNPQRSTVWXYZ01"})
	if err != nil || canceled || aliases != nil {
		t.Fatalf("drain = canceled %v aliases %v err %v, want none", canceled, aliases, err)
	}
	release()
}

// scriptedForceStopHost wires a controller WebConfig with one configured host
// "h1" whose RemoteHubSource forwards to a scripted remote hub (no SSH, no
// network: newScriptedRemoteHub's in-memory AppWire transport). online controls
// the component-05 attachment signal.
func scriptedForceStopHost(t *testing.T, online bool) (hubcore.WebConfig, *appsource.Registry, func() []remoteHubCall) {
	t.Helper()
	hosts, err := hostreg.New([]hostreg.Host{{Name: "h1", SSH: "h1.example"}})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	sources, calls := forceStopSources(t, "h1", online, appwire.SessionDelegatesResponse{})
	return hubcore.WebConfig{RemoteHostRegistry: hosts}, sources, calls
}

func forceStopSources(t *testing.T, host string, online bool, page appwire.SessionDelegatesResponse) (*appsource.Registry, func() []remoteHubCall) {
	t.Helper()
	reply := scriptedRemoteHubReplying(appwire.MethodEvenerThreadDelegatesList, page)
	client, calls := newScriptedRemoteHub(t, func(method string, raw json.RawMessage) any {
		switch method {
		case appwire.MethodInitialize:
			return appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local", Features: allRemoteThreadFeatures()}
		case appwire.MethodThreadRead:
			return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: page.Context.SessionID, Evener: appwire.EvenerThread{
				Ref: page.Context.Ref, InstanceID: page.Context.SessionID, Capabilities: appwire.ThreadCapabilities{Clear: true, Shutdown: true},
			}}}
		}
		if method == appwire.MethodEvenerThreadDelegatesList && len(page.Delegates) != 0 {
			var params appwire.SessionActivityListParams
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Errorf("decode delegate page: %v", err)
			}
			if params.Cursor == "" {
				return appwire.SessionDelegatesResponse{Context: page.Context, Scope: page.Scope, Page: appwire.SessionActivityPage{NextCursor: "children"}}
			}
		}
		return reply(method, raw)
	})
	source := appsource.NewRemoteHubSource(host, nil, func(context.Context, string) (*appwire.Client, error) {
		return client, nil
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)
	return sources, calls
}

func forceStopCalls(t *testing.T, calls []remoteHubCall) []appwire.ThreadForceStopParams {
	t.Helper()
	return scriptedRemoteHubParams[appwire.ThreadForceStopParams](t, calls, appwire.MethodEvenerThreadForceStop)
}

func TestProjectManagerDaemonControlsCheckRemoteSessions(t *testing.T) {
	owner, _, _, caller := managerReadFixture(t)
	ctx := context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller.Ref, InstanceID: caller.InstanceID, BindingID: "manager-binding"})
	nav := managerProjectFixture(t, owner)
	page := appwire.SessionDelegatesResponse{
		Context: appwire.SessionActivityContext{Ref: "local:shared", SessionID: "shared", RootRef: "local:shared", AncestryKnown: true},
		Scope:   appwire.SessionActivityScopeSubtree, Page: appwire.SessionActivityPage{Complete: true},
		Delegates: []appwire.SessionDelegate{{DelegateID: "dlg_child", RootRef: "local:shared", OwnerRef: "local:shared", ChildRef: "local:unknown"}},
	}
	sources, calls := forceStopSources(t, "remote", true, page)
	owner.sources = sources
	forceStop := appwire.SessionOperationRequest{Stop: &appwire.SessionStopRequest{Mode: "force_stop", ForceStop: &appwire.ThreadForceStopParams{Ref: "remote:shared"}}}
	shutdown := appwire.SessionStopRequest{Mode: "shutdown", Shutdown: &appwire.ThreadShutdownParams{Ref: "remote:shared"}}
	clearParams := appwire.ThreadClearParams{Ref: "remote:shared", ClientMutationID: "clear-1", ExpectedInstanceID: "shared"}
	controls := []struct {
		method  string
		request appwire.SessionOperationRequest
	}{
		{appwire.MethodEvenerThreadForceStop, forceStop},
		{appwire.MethodThreadShutdown, appwire.SessionOperationRequest{Stop: &shutdown}},
		{appwire.MethodThreadClear, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "clear", Clear: &clearParams}}},
	}
	project := caller
	project.ProjectManager = true
	assertForwarded := func(t *testing.T, manager appwire.ManagerView, method string, request appwire.SessionOperationRequest) {
		t.Helper()
		before := len(calls())
		if _, err := owner.Invoke(ctx, manager, request); err != nil {
			t.Fatal(err)
		}
		if got := scriptedRemoteHubParams[struct{ Ref string }](t, calls()[before:], method); len(got) != 1 || got[0].Ref != "local:shared" {
			t.Fatalf("%s calls = %+v", method, got)
		}
	}
	for _, control := range controls {
		t.Run(control.method, func(t *testing.T) {
			before := len(calls())
			_, err := owner.Invoke(ctx, project, control.request)
			if got := scriptedRemoteHubParams[struct{ Ref string }](t, calls()[before:], control.method); len(got) != 0 {
				t.Fatalf("unconfirmed child control forwarded: %+v", got)
			}
			assertWireCode(t, err, appwire.CodeInvalidRequest)
			if pages := scriptedRemoteHubParams[appwire.SessionActivityListParams](t, calls()[before:], appwire.MethodEvenerThreadDelegatesList); len(pages) != 2 || pages[1].Cursor != "children" {
				t.Fatalf("remote subtree pages = %+v, err = %v", pages, err)
			}
			assertForwarded(t, caller, control.method, control.request)
		})
	}
	// A stale Clear can only recover its receipt, even if the replacement has an unknown child.
	stale := appwire.ThreadClearParams{Ref: clearParams.Ref, ClientMutationID: "prior-clear", ExpectedInstanceID: "prior"}
	lookup := appwire.SessionControlRequest{Action: "clear", Clear: &stale}
	assertForwarded(t, project, appwire.MethodThreadClear, appwire.SessionOperationRequest{Control: &lookup})
	nav.mu.Lock()
	nav.inputs.OrdinarySubagents = map[string]bool{"remote:unknown": true}
	nav.inputs.SessionProjects["remote:unknown"] = nav.inputs.SessionProjects["remote:shared"]
	nav.revision++
	nav.mu.Unlock()
	for _, control := range controls {
		assertForwarded(t, project, control.method, control.request)
	}
	// A resumed delegate owns a daemon but keeps its historical tree root.
	page.Context.Ref, page.Context.SessionID, page.Context.DelegateID = "local:unknown", "unknown", "dlg_child"
	page.Delegates = nil
	owner.sources, calls = forceStopSources(t, "remote", true, page)
	forceStop.Stop.ForceStop.Ref = "remote:unknown"
	managerInvoke(t, owner, project, forceStop)
	if got := forceStopCalls(t, calls()); len(got) != 1 || got[0].Ref != "local:unknown" {
		t.Fatalf("resumed delegate force stop calls = %+v", got)
	}
}

// TestForceStopRemoteHostTranslatesRefAndForwards drives forceStopThread with a
// host-namespaced ref and asserts it resolves the host through the registry,
// translates the ref into the host's own "local:" spelling, and issues
// evener/thread/forceStop on that host's client — never through
// evener/host/request.
func TestForceStopRemoteHostTranslatesRefAndForwards(t *testing.T) {
	cfg, sources, calls := scriptedForceStopHost(t, true)

	if err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, sources); err != nil {
		t.Fatalf("remote force stop: %v", err)
	}

	got := forceStopCalls(t, calls())
	if len(got) != 1 {
		t.Fatalf("forceStop calls = %+v, want exactly one on the host's client", calls())
	}
	if got[0].Ref != "local:t1" {
		t.Fatalf("forwarded ref = %q, want %q", got[0].Ref, "local:t1")
	}
	for _, call := range calls() {
		if call.method == appwire.MethodEvenerHostRequest {
			t.Fatalf("force stop went through evener/host/request: %+v", call)
		}
	}
}

// TestForceStopRemoteHostRefusals pins the two typed refusals the spec names:
// an unknown host is InvalidParams, and a configured-but-unattached host is
// Unavailable — neither forwards anything.
func TestForceStopRemoteHostRefusals(t *testing.T) {
	t.Run("unknown host is invalid params", func(t *testing.T) {
		cfg, sources, calls := scriptedForceStopHost(t, true)

		err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "nope:t1"}, sources)
		assertWireCode(t, err, appwire.CodeInvalidParams)
		if got := forceStopCalls(t, calls()); len(got) != 0 {
			t.Fatalf("unknown host forwarded: %+v", got)
		}
	})

	t.Run("unattached host is unavailable", func(t *testing.T) {
		cfg, sources, calls := scriptedForceStopHost(t, false)

		err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, sources)
		assertWireCode(t, err, appwire.CodeUnavailable)
		if got := forceStopCalls(t, calls()); len(got) != 0 {
			t.Fatalf("unattached host forwarded: %+v", got)
		}
	})

	t.Run("host with no source is unavailable", func(t *testing.T) {
		hosts, err := hostreg.New([]hostreg.Host{{Name: "h1", SSH: "h1.example"}})
		if err != nil {
			t.Fatalf("hostreg.New: %v", err)
		}
		cfg := hubcore.WebConfig{RemoteHostRegistry: hosts}

		err = forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, appsource.NewRegistry())
		assertWireCode(t, err, appwire.CodeUnavailable)
	})
}

// TestForceStopRemoteHostOriginGuardRefusesBeforeForwarding asserts the
// shared host-routing origin guard refuses a remote-originated force-stop typed
// before any request reaches the host's client.
func TestForceStopRemoteHostOriginGuardRefusesBeforeForwarding(t *testing.T) {
	cfg, sources, calls := scriptedForceStopHost(t, true)
	ctx := withHostRoutingOrigin(t.Context(), hostRoutingOriginBridge)

	err := forceStopThread(ctx, cfg, appwire.ThreadForceStopParams{Ref: "h1:t1"}, sources)
	assertWireCode(t, err, appwire.CodeInvalidParams)
	if got := forceStopCalls(t, calls()); len(got) != 0 {
		t.Fatalf("remote-originated force stop forwarded: %+v", got)
	}
}

// TestForceStopLocalRefNeverRoutesToRemoteHost proves the local path is
// unchanged: a local ref follows the shipped local ownership path and never
// consults the host registry or forwards to a remote client.
func TestForceStopLocalRefNeverRoutesToRemoteHost(t *testing.T) {
	cfg, sources, calls := scriptedForceStopHost(t, true)

	err := forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:owner"}, sources)
	// No local ownership configured: the shipped local path refuses Unavailable.
	assertWireCode(t, err, appwire.CodeUnavailable)
	if got := forceStopCalls(t, calls()); len(got) != 0 {
		t.Fatalf("local ref forwarded to a remote host: %+v", got)
	}
}

// stageHeldGroupAlias stages a force stop whose entry-active Resume owns a
// group alias that the daemon's own entry does not claim, and holds that
// alias's reservation the way an unrelated in-flight action does. The request
// cannot take its reservations up front and must fall back to waiting for the
// held alias.
func stageHeldGroupAlias(t *testing.T) (cfg hubcore.WebConfig, locks *hubcore.ResumeLocks, sessionID, groupAliasID string, events *[]string) {
	t.Helper()
	locks = hubcore.NewResumeLocks()
	runDir := t.TempDir()
	sessionID, entryThreadID, groupAliasID := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	writeRendezvous(t, runDir, rendezvous.Entry{PID: 4243, SessionID: sessionID, ThreadID: entryThreadID, StartedAt: time.Now()})
	active, err := locks.RegisterResume(t.Context(), sessionID, []string{sessionID, groupAliasID}, map[string]uint64{
		sessionID:    locks.RecoveryState(sessionID).Epoch,
		groupAliasID: locks.RecoveryState(groupAliasID).Epoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-active.Context().Done()
		active.Complete(nil)
	}()
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	events = new([]string)
	cfg = hubcore.WebConfig{RunDir: runDir, ResumeLocks: locks, DeletionStore: store,
		DaemonProcesses: forceStopControllerFunc(func(daemonprocess.Target) (daemonprocess.Process, error) {
			return &forceStopProcess{events: events}, nil
		})}
	locks.For(groupAliasID).Lock()
	return cfg, locks, sessionID, groupAliasID, events
}

// A group alias held by another action does not refuse the stop: the request
// waits for it, takes the complete alias set, and stops the daemon once the
// holder lets go.
func TestForceStopWaitsForAHeldGroupAliasReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, locks, sessionID, groupAliasID, events := stageHeldGroupAlias(t)
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(t.Context(), cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		synctest.Wait()
		select {
		case err := <-stopped:
			t.Fatalf("force stop finished while the group alias was held: %v", err)
		default:
		}
		if slices.Contains(*events, "kill") {
			t.Fatal("daemon was signaled before the held group alias was reserved")
		}
		locks.For(groupAliasID).Unlock()
		if err := <-stopped; err != nil {
			t.Fatalf("force stop after the holder released: %v", err)
		}
		if !slices.Contains(*events, "kill") {
			t.Fatal("daemon was not signaled once the group alias was reserved")
		}
		if !locks.For(groupAliasID).TryLock() {
			t.Fatal("force stop kept the group alias reserved after returning")
		}
	})
}

// A request abandoned while it waits for a held alias refuses without
// signaling the daemon, persists no recovery obligation, and releases the
// reservations it had taken. The Resume it already canceled stays canceled, so
// the fence publishes its epoch advance for that cancellation.
func TestForceStopCanceledWhileWaitingForAliasReservationSignalsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, locks, sessionID, groupAliasID, events := stageHeldGroupAlias(t)
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan error, 1)
		go func() {
			stopped <- forceStopThread(ctx, cfg, appwire.ThreadForceStopParams{Ref: "local:" + sessionID}, nil)
		}()
		synctest.Wait()
		cancel()
		if err := <-stopped; !errors.Is(err, context.Canceled) {
			t.Fatalf("abandoned force stop = %v, want the cancellation", err)
		}
		if slices.Contains(*events, "kill") {
			t.Fatal("abandoned force stop still signaled the daemon")
		}
		if after := locks.RecoveryState(sessionID); after.Stopping != 0 || after.ResumeRequired {
			t.Fatalf("abandoned force stop persisted a recovery obligation: %+v", after)
		}
		locks.For(groupAliasID).Unlock()
		if !locks.For(sessionID).TryLock() {
			t.Fatal("abandoned force stop kept its reservations")
		}
	})
}
