package hub

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func newBlockingTurnProvider(blockCallIdx int) (*scheduleScriptedProvider, <-chan struct{}, func()) {
	entered := make(chan struct{})
	releaseCh := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == blockCallIdx {
				enterOnce.Do(func() { close(entered) })
				select {
				case <-releaseCh:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	return prov, entered, func() { releaseOnce.Do(func() { close(releaseCh) }) }
}

// scriptedSource answers source RPCs from test-supplied functions.
type scriptedSource struct {
	appsource.Source
	id               string
	onRead           func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error)
	onListTurns      func(context.Context, appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error)
	onStart          func(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error)
	onInterrupt      func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error)
	onMutationStatus func(context.Context, appwire.MutationStatusParams) (appwire.MutationStatusResponse, error)
	onMetadataRead   func(context.Context, string) (appwire.ThreadReadResponse, error)
}

func (s *scriptedSource) ID() string { return s.id }

func (s *scriptedSource) SubscribeThread(ctx context.Context, _ appwire.ThreadReadParams) (<-chan appwire.Notification, error) {
	ch := make(chan appwire.Notification)
	go func() {
		<-ctx.Done()
		close(ch)
	}()
	return ch, nil
}

func (s *scriptedSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.onRead != nil {
		return s.onRead(ctx, params)
	}
	return appwire.ThreadReadResponse{}, errors.New("unexpected ReadThread")
}

func (s *scriptedSource) ListTurns(ctx context.Context, params appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
	if s.onListTurns != nil {
		return s.onListTurns(ctx, params)
	}
	return appwire.ThreadTurnsListResponse{}, nil
}

func (s *scriptedSource) StartTurn(ctx context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	if s.onStart != nil {
		return s.onStart(ctx, params)
	}
	return appwire.TurnStartResponse{}, errors.New("unexpected StartTurn")
}

func (s *scriptedSource) InterruptTurn(ctx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
	if s.onInterrupt != nil {
		return s.onInterrupt(ctx, params)
	}
	return appwire.TurnInterruptResponse{}, errors.New("unexpected InterruptTurn")
}

func (s *scriptedSource) MutationStatus(ctx context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
	if s.onMutationStatus != nil {
		return s.onMutationStatus(ctx, params)
	}
	return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{}}, nil
}

func (s *scriptedSource) ReadThreadMetadata(ctx context.Context, ref string) (appwire.ThreadReadResponse, error) {
	if s.onMetadataRead != nil {
		return s.onMetadataRead(ctx, ref)
	}
	return appwire.ThreadReadResponse{}, errors.New("unexpected ReadThreadMetadata")
}

func stubThreadReadResp(bootGen, id, ref, instID, statusType string, turns ...appwire.Turn) appwire.ThreadReadResponse {
	return appwire.ThreadReadResponse{
		BootGeneration: bootGen,
		Thread: appwire.Thread{
			ID:        id,
			SessionID: id,
			Status:    appwire.ThreadStatus{Type: statusType},
			Evener:    appwire.EvenerThread{Ref: ref, InstanceID: instID},
			Turns:     turns,
		},
	}
}

func TestScheduleAdapter_CreateSendsInputOnce(t *testing.T) {
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	turnSeen := make(chan struct{}, 16)
	prov := &scheduleScriptedProvider{handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
		select {
		case turnSeen <- struct{}{}:
		default:
		}
		return activityRelayTool("communicate", map[string]any{"content": "done", "next": "send_and_end_turn"}), nil
	}}
	f := newScheduleRPCWebFixture(t, prov)
	if err := os.WriteFile(filepath.Join(f.launchRoot, "launch.toml"), []byte("sandbox = \"workspace-write\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	mutID := schedule.ClientMutationID("job-explicit", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), "CREATE-TURN-1-TOKEN")
	res, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-explicit", Model: "openai/gpt-5.2", Effort: "high", CWD: f.workDir,
		Input: "CREATE-TURN-1-TOKEN", Sandbox: schedule.SandboxReadOnly, NonInteractive: true,
		ClientMutationID: mutID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if res.Ref == "" || res.SessionID == "" || res.InstanceID == "" || res.TurnID == "" {
		t.Fatalf("CreateSession result missing identity fields: %+v", res)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("initial turn did not reach scripted provider")
	}
	cancel()
	f.waitTurnSucceeded(t, res.Ref, res.SessionID, res.TurnID)
	if got := prov.callCount(); got != 1 {
		t.Fatalf("scripted provider calls = %d, want 1 (input must be sent once inside create)", got)
	}
	reqs := f.spawner.recordedRequests()
	if len(reqs) != 1 {
		t.Fatalf("spawn requests = %d, want 1", len(reqs))
	}
	eff := reqs[0].Resolved.Effective
	if eff.NonInteractive == nil || !*eff.NonInteractive || eff.Sandbox != schedule.SandboxReadOnly || eff.ReasoningEffort != "high" {
		t.Fatalf("spawn knobs = %+v, want NonInteractive=true Sandbox=%q Effort=high", eff, schedule.SandboxReadOnly)
	}

	// Omitting Sandbox must omit LaunchOverrides so launch.toml's sandbox survives.
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	mutInherit := schedule.ClientMutationID("job-inherit", time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC), "INHERIT-SANDBOX-TOKEN")
	res2, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-inherit", Model: "openai/gpt-5.2", CWD: f.workDir,
		Input: "INHERIT-SANDBOX-TOKEN", NonInteractive: true, ClientMutationID: mutInherit,
	})
	if err != nil {
		t.Fatalf("CreateSession(inherited sandbox): %v", err)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("second create turn did not reach scripted provider")
	}
	cancel()
	f.waitTurnSucceeded(t, res2.Ref, res2.SessionID, res2.TurnID)
	reqs = f.spawner.recordedRequests()
	if len(reqs) != 2 || reqs[1].Resolved.Effective.Sandbox != "workspace-write" {
		t.Fatalf("spawn requests = %d sandbox = %q, want inherited workspace-write", len(reqs), reqs[1].Resolved.Effective.Sandbox)
	}
}

func TestScheduleAdapter_StartTurnRequiresInstanceID(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	turnSeen := make(chan struct{}, 8)
	prov := &scheduleScriptedProvider{handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
		select {
		case turnSeen <- struct{}{}:
		default:
		}
		return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
	}}
	f := newScheduleRPCWebFixture(t, prov)
	daemon := f.addDaemon(t, true, prov)

	if _, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: "   ", ClientMutationID: "mut-blank", Input: "MUST-NOT-REACH-DAEMON",
	}); !errors.Is(err, schedule.ErrLaunchRejected) {
		t.Fatalf("StartTurn(blank ExpectedInstanceID) err = %v, want ErrLaunchRejected", err)
	}
	if got := daemon.startCalls.Load(); got != 0 {
		t.Fatalf("daemon startCalls = %d, want 0 when ExpectedInstanceID is empty", got)
	}

	target, err := f.adapter.ReadTarget(ctx, daemon.ref, false)
	if err != nil || !target.Exists || target.InstanceID == "" {
		t.Fatalf("ReadTarget = (%+v, %v), want existing target with instance ID", target, err)
	}
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: target.InstanceID, ClientMutationID: "mut-valid-instance", Input: "SEND-WITH-INSTANCE-TOKEN",
	})
	if err != nil {
		t.Fatalf("StartTurn with instance ID: %v", err)
	}
	if res.TurnID == "" || res.InstanceID != target.InstanceID {
		t.Fatalf("StartTurn result = %+v, want TurnID and InstanceID=%q", res, target.InstanceID)
	}
	select {
	case <-turnSeen:
	case <-ctx.Done():
		t.Fatal("StartTurn prompt did not reach scripted provider")
	}
}

func TestScheduleAdapter_ReadTargetReportsBusyTurn(t *testing.T) {
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	prov, turnEntered, releaseTurn := newBlockingTurnProvider(1)
	defer releaseTurn()
	f := newScheduleRPCWebFixture(t, prov)

	created, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "job-busy", Model: "openai/gpt-5.2", CWD: f.workDir, Input: "turn-1", NonInteractive: true,
		ClientMutationID: schedule.ClientMutationID("job-busy", time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC), "turn-1"),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	f.waitTurnSucceeded(t, created.Ref, created.SessionID, created.TurnID)
	idle := f.waitIdle(t, created.Ref)

	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	started, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: created.Ref, ExpectedInstanceID: idle.InstanceID,
		ClientMutationID: schedule.ClientMutationID("job-busy", time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), "turn-2"), Input: "turn-2",
	})
	if err != nil {
		t.Fatalf("StartTurn(turn 2): %v", err)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("turn 2 did not reach provider")
	}
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "ReadTarget reports turn 2 ActiveTurnID", func() bool {
		tgt, readErr := f.adapter.ReadTarget(waitCtx, created.Ref, false)
		return readErr == nil && tgt.ActiveTurnID == started.TurnID && tgt.Busy
	})
}

func TestScheduleAdapter_CancelOrphanedLaunchAfterLostReply(t *testing.T) {
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	prov, entered, release := newBlockingTurnProvider(0)
	defer release()
	f := newScheduleRPCWebFixture(t, prov)
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	key := schedule.ClientMutationID("orphan", slot, "run")
	created, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "orphan", Input: "run", Model: "openai/gpt-5.2", CWD: f.workDir, ClientMutationID: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The creation reached the hub but the scheduler only persisted its pre-send record.
	dir := t.TempDir()
	store := schedule.NewStore(filepath.Join(dir, "state.json"))
	p := &schedule.PendingAttempt{RunID: "run1", Slot: slot, StartMutationID: key, CWD: f.workDir}
	if err := store.Save(schedule.State{Jobs: map[string]*schedule.JobState{"orphan": {Pending: p}}}); err != nil {
		t.Fatal(err)
	}
	if err := schedule.NewLoop(dir, store, f.adapter).Tick(ctx); err != nil {
		t.Fatal(err)
	}
	state, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	js := state.Jobs["orphan"]
	if js.Pending != nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].TurnID != created.TurnID || js.Runs[0].Ref != created.Ref || js.Runs[0].Status != schedule.StatusCancelled {
		t.Fatalf("orphan: %+v", js)
	}
	f.waitIdle(t, created.Ref)
}

func TestScheduleAdapter_PollTurnMidRunClearReportsDaemonDead(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	daemon := f.addDaemon(t, true, f.spawner.provider)
	origSessionID := daemon.entry.SessionID
	res := f.startCompletedTurn(t, daemon, "mut-before-clear", "BEFORE-CLEAR-TURN")

	daemon.replaceInstance(t)
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	rs, err := f.adapter.PollTurn(ctx, daemon.ref, origSessionID, res.TurnID)
	if err != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn after mid-run thread/clear = (%+v, %v), want DaemonDead=true", rs, err)
	}
}

type faultReadSource struct {
	*appsource.LocalDaemonSource
	mu      sync.Mutex
	readErr error
}

func (s *faultReadSource) setReadErr(err error) {
	s.mu.Lock()
	s.readErr = err
	s.mu.Unlock()
}

func (s *faultReadSource) ReadThread(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	s.mu.Lock()
	err := s.readErr
	s.mu.Unlock()
	if err != nil {
		return appwire.ThreadReadResponse{}, err
	}
	return s.LocalDaemonSource.ReadThread(ctx, params)
}

func TestScheduleAdapter_PollTurnLiveReadErrorKeepsSavedOutcome(t *testing.T) {
	prov, turn2Entered, releaseTurn2 := newBlockingTurnProvider(1)
	defer releaseTurn2()
	f := newScheduleRPCWebFixture(t, prov)
	daemon := f.addDaemon(t, true, prov)
	faultSrc := &faultReadSource{LocalDaemonSource: f.localSource}
	f.web.sources.Add(faultSrc)

	t1 := f.startCompletedTurn(t, daemon, "mut-poll-t1", "turn 1")
	f.web.cfg.Past.RefreshOne(daemon.entry.SessionID)
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	t2, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: daemon.ref, ExpectedInstanceID: daemon.entry.InstanceID,
		ClientMutationID: "mut-poll-t2", Input: "turn 2",
	})
	if err != nil {
		t.Fatalf("StartTurn(2): %v", err)
	}
	<-turn2Entered
	// Drain the daemon's history writer so saved reads won't race its index lock.
	// Server.Close leaves the route registered and turn 2 blocked in the provider.
	daemon.daemon.Close()

	transientErr := appwire.SessionUnavailable("local daemon unavailable: connection reset")
	faultSrc.setReadErr(transientErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t2.TurnID); pollErr == nil || rs.DaemonDead {
		t.Fatalf("PollTurn(transient live err) = (%+v, %v), want error and DaemonDead=false", rs, pollErr)
	}
	faultSrc.setReadErr(context.Canceled)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t2.TurnID); !errors.Is(pollErr, context.Canceled) || rs.DaemonDead {
		t.Fatalf("PollTurn(ctx.Canceled) = (%+v, %v), want context.Canceled", rs, pollErr)
	}
	faultSrc.setReadErr(transientErr)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, t1.TurnID); pollErr != nil || rs.Status != schedule.StatusSucceeded {
		t.Fatalf("PollTurn(saved terminal turn on live err) = (%+v, %v), want StatusSucceeded", rs, pollErr)
	}
	faultSrc.setReadErr(nil)
	f.spawner.stopDaemon(daemon.entry.SessionID)
	f.web.cfg.Past.RefreshOne(daemon.entry.SessionID)
	if rs, pollErr := f.adapter.PollTurn(ctx, daemon.ref, daemon.entry.SessionID, "turn-unrecorded-dead"); pollErr != nil || !rs.DaemonDead {
		t.Fatalf("PollTurn(dead local daemon) = (%+v, %v), want DaemonDead=true", rs, pollErr)
	}
}

func TestScheduleAdapter_PollTurnReadsOutlineAndBoundsScan(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f := newScheduleRPCWebFixture(t, nil)
	var sawOutline atomic.Bool
	src := &scriptedSource{id: "peer-deep",
		onRead: func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			sawOutline.Store(params.ItemsView == appwire.ItemsViewOutline)
			resp := stubThreadReadResp("live-deep", "sess-deep", params.Ref, "inst-deep", appwire.ThreadStatusIdle,
				appwire.Turn{ID: "turn-newest", Status: appwire.TurnStatusCompleted})
			resp.OlderCursor = "page-1"
			return resp, nil
		},
		onListTurns: func(_ context.Context, _ appwire.ThreadTurnsListParams) (appwire.ThreadTurnsListResponse, error) {
			return appwire.ThreadTurnsListResponse{Data: []appwire.Turn{{ID: "turn-deep", Status: appwire.TurnStatusCompleted}}}, nil
		},
	}
	f.web.sources.Add(src)
	rs, err := f.adapter.PollTurn(ctx, "peer-deep:sess-deep", "sess-deep", "turn-deep")
	if err != nil || rs.Status != schedule.StatusSucceeded || !sawOutline.Load() {
		t.Fatalf("PollTurn(buried turn) = (%+v, %v) outline=%v, want StatusSucceeded via outline view", rs, err, sawOutline.Load())
	}
	// A live miss beyond both the latest page and the window settles instead of wedging.
	if rs, err := f.adapter.PollTurn(ctx, "peer-deep:sess-deep", "sess-deep", "turn-unknown"); err != nil || rs.Status != schedule.StatusInterrupted {
		t.Fatalf("PollTurn(unfindable turn) = (%+v, %v), want StatusInterrupted", rs, err)
	}
}

func TestScheduleAdapter_RemoteReadTargetDefersOnUnconfirmedRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newScheduleRPCWebFixture(t, nil)
	var restart atomic.Bool
	f.web.sources.Add(&scriptedSource{id: "peer-unconfirmed", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		if restart.Load() {
			return stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-r", "peer-unconfirmed:sess-r", "inst-r", appwire.ThreadStatusRestartRequired), nil
		}
		resp := stubThreadReadResp("live-r", "sess-r", "peer-unconfirmed:sess-r", "inst-r", appwire.ThreadStatusIdle)
		resp.ServingFacts = &appwire.HistoryServingFacts{FallbackReason: "served saved transcript"}
		return resp, nil
	}})

	for _, wantRestart := range []bool{false, true} {
		restart.Store(wantRestart)
		tgt, err := f.adapter.ReadTarget(ctx, "peer-unconfirmed:sess-r", false)
		data, ok := typedWireErrorData(err)
		if err == nil || tgt.Exists || !ok || data.RetryDisposition != appwire.RetryDispositionAutomatic {
			t.Fatalf("ReadTarget(restart=%v) = (%+v, %v, data=%+v ok=%v), want retryable deferral", wantRestart, tgt, err, data, ok)
		}
	}
}

func TestScheduleAdapter_InterruptConflictMapsToErrInterruptConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newScheduleRPCWebFixture(t, nil)
	daemon := f.addDaemon(t, true, nil)
	for i := range 2 {
		if err := f.adapter.Interrupt(ctx, daemon.ref, daemon.entry.InstanceID, "mut-idle-cancel"); !errors.Is(err, schedule.ErrInterruptConflict) {
			t.Fatalf("Interrupt(idle call %d) = %v, want ErrInterruptConflict", i+1, err)
		}
	}
}

func TestScheduleAdapter_ClassifyTurnErrors(t *testing.T) {
	withJournaledCause := func(w appwire.WireError, mutID string) appwire.WireError {
		w = w.NotAccepted(mutID)
		data, _ := appwire.ErrorDataOf(w.Data)
		data.Cause = appwire.JournaledRejectionCause
		w.Data = data
		return w
	}
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"hub_launch_error", appwire.HubLaunchError("expired credentials"), schedule.ErrLaunchRejected},
		{"provider_unavailable", appwire.WireError{Code: appwire.CodeUnavailable, Message: "provider unavailable", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorProviderUnavailable}}, schedule.ErrLaunchRejected},
		{"invalid_params", appwire.InvalidParams("invalid input"), schedule.ErrLaunchRejected},
		{"not_accepted_non_conflict", appwire.InternalError("refused").NotAccepted("mut-refused"), schedule.ErrLaunchRejected},
		{"journaled_rejection", withJournaledCause(appwire.InvalidParams("max_turns exhausted at limit 25"), "mut-budget"), schedule.ErrLaunchRejected},
		{"acp_owner_disconnected", appwire.Unavailable("ACP owner disconnected; resume the thread explicitly"), schedule.ErrLaunchRejected},
		{"typed_target_busy", withJournaledCause(appwire.TargetBusy("target session is busy"), "mut-busy"), schedule.ErrTargetBusy},
		{"legacy_active_conflict_maps_busy", appwire.Conflict("turn is already active"), schedule.ErrTargetBusy},
		{"resource_not_found", appwire.ResourceNotFound("session not found: peer-1:sess-start-classify"), schedule.ErrTargetMissing},
		{"start_unknown_outcome_stays_retryable", appwire.WireError{Code: appwire.CodeConflict, Message: "turn outcome unknown", Data: appwire.ErrorData{EvenerErrorInfo: appwire.ErrorConflict, MutationOutcome: appwire.MutationOutcomeUnknown}}, nil},
		{"remote_dead_session_stays_transient", appwire.SessionUnavailable("thread not found: sess-start-classify"), nil},
		{"unserved_session_stays_retryable", unservedMutationError("mut-unserved", errors.New("resume: launch lock closed")), nil},
		{"peer_disconnected_stays_transient", appwire.Unavailable("peer disconnected"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyScheduleTurnError(tc.err)
			if tc.want != nil {
				if !errors.Is(got, tc.want) {
					t.Fatalf("classifyScheduleTurnError = %v, want %v", got, tc.want)
				}
				return
			}
			for _, sentinel := range []error{schedule.ErrLaunchRejected, schedule.ErrTargetBusy, schedule.ErrTargetMissing} {
				if errors.Is(got, sentinel) {
					t.Fatalf("transient error mapped to %v (%v), want unclassified", sentinel, got)
				}
			}
		})
	}
	if got := classifyScheduleTurnError(context.Canceled); !errors.Is(got, context.Canceled) {
		t.Fatalf("classifyScheduleTurnError(context.Canceled) = %v, want context.Canceled", got)
	}
}

func TestScheduleAdapter_LookupAcceptedStartUsesMutationStatus(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	var got appwire.MutationStatusParams
	f.web.sources.Add(&scriptedSource{
		id: "peer-pre",
		onMutationStatus: func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
			got = params
			return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{{
				ClientMutationID: "sched-retry:accepted",
				Disposition:      appwire.MutationDispositionApplied,
				ThreadID:         "sess-1",
				InstanceID:       "inst-1",
				TurnID:           "turn-accepted",
			}}}, nil
		},
	})

	result, found, err := f.adapter.LookupAcceptedStart(t.Context(), "peer-pre:sess-1", []string{"sched-retry:accepted", "sched:base"})
	if err != nil || !found {
		t.Fatalf("LookupAcceptedStart = (%+v, %v, %v), want accepted start", result, found, err)
	}
	if result.TurnID != "turn-accepted" || result.SessionID != "sess-1" || result.InstanceID != "inst-1" {
		t.Fatalf("LookupAcceptedStart result = %+v", result)
	}
	if got.Ref != "peer-pre:sess-1" || !slices.Equal(got.ClientMutationIDs, []string{"sched-retry:accepted", "sched:base"}) {
		t.Fatalf("mutation status params = %+v", got)
	}

	result, found, err = f.adapter.LookupAcceptedStart(t.Context(), "peer-pre:sess-1", []string{"sched:missing"})
	if err != nil || found {
		t.Fatalf("LookupAcceptedStart(missing) = (%+v, %v, %v), want not found", result, found, err)
	}
}

func TestSchedulePendingPreUpgradeDaemonUsesUnusedStartIDAfterInterrupt(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	f := newScheduleRPCWebFixture(t, nil)
	clock := &scheduleIntegrationClock{now: t0}
	f.adapter.now = clock.Now

	const sessionID = "sess-1"
	const ref = "peer-pre:" + sessionID
	originalID := schedule.ClientMutationID("pre", t0, "PRE-UPGRADE-TOKEN")
	var (
		mu             sync.Mutex
		approvalHolds  = true
		activeTurnID   string
		startIDs       []string
		rejected       = map[string]bool{}
		interruptCalls int
	)
	f.web.sources.Add(&scriptedSource{
		id: "peer-pre",
		onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			resp := stubThreadReadResp("live-boot", sessionID, ref, "inst-1", appwire.ThreadStatusActive)
			if approvalHolds {
				resp.Thread.Evener.PendingEscalations = []appwire.SandboxEscalationRequested{{EscalationID: "esc-1"}}
				return resp, nil
			}
			if activeTurnID != "" {
				resp.Thread.Evener.ActiveTurnID = activeTurnID
				return resp, nil
			}
			resp.Thread.Status.Type = appwire.ThreadStatusIdle
			return resp, nil
		},
		onInterrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			interruptCalls++
			activeTurnID = ""
			return appwire.TurnInterruptResponse{}, nil
		},
		onStart: func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			startIDs = append(startIDs, params.ClientMutationID)
			if params.ClientMutationID == originalID || rejected[params.ClientMutationID] {
				rejected[params.ClientMutationID] = true
				return appwire.TurnStartResponse{}, appwire.TargetBusy("target session is busy")
			}
			activeTurnID = "turn-scheduled"
			return appwire.TurnStartResponse{
				Turn:    appwire.Turn{ID: "turn-scheduled", Status: appwire.TurnStatusInProgress},
				Receipt: appwire.MutationReceipt{ClientMutationID: params.ClientMutationID, ThreadID: sessionID, InstanceID: "inst-1"},
			}, nil
		},
		onMutationStatus: func(_ context.Context, params appwire.MutationStatusParams) (appwire.MutationStatusResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			// Pre-upgrade daemon journaled durable rejections; status omits
			// rejected and unknown IDs and has no accepted start to report.
			_ = params
			return appwire.MutationStatusResponse{Receipts: []appwire.MutationReceipt{}}, nil
		},
	})

	jobPath := filepath.Join(f.schedDir(), "pre.toml")
	f.writeJob(t, "pre", fmt.Sprintf(`name = "Pre"
enabled = true
cron = "* * * * *"
timezone = "UTC"
session = %q
prompt = "PRE-UPGRADE-TOKEN"
grace = "1h"
max_run = "45m"
created_at = %q
created_by = "user"
`, ref, t0.Add(-48*time.Hour).Format(time.RFC3339)))
	oldMtime := t0.Add(-48 * time.Hour)
	if err := os.Chtimes(jobPath, oldMtime, oldMtime); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("first tick: %v", err)
	}
	st, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Jobs["pre"] == nil || st.Jobs["pre"].Pending == nil || st.Jobs["pre"].Pending.Reason != schedule.ReasonTargetBusy {
		t.Fatalf("state after approval wait = %+v, want pending target_busy", st.Jobs["pre"])
	}

	mu.Lock()
	approvalHolds = false
	activeTurnID = "turn-human"
	mu.Unlock()
	clock.Set(t0.Add(time.Minute))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("second tick: %v", err)
	}

	st, err = f.web.schedules.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	js := st.Jobs["pre"]
	if js == nil || js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.TurnID != "turn-scheduled" {
		t.Fatalf("state after interrupt = %+v, want delivered scheduled run", js)
	}
	mu.Lock()
	defer mu.Unlock()
	if interruptCalls != 1 || len(startIDs) != 1 {
		t.Fatalf("interrupts=%d starts=%v, want one interrupt and one post-interrupt start", interruptCalls, startIDs)
	}
	wantRetryID := schedule.RetryClientMutationID("pre", t0, "PRE-UPGRADE-TOKEN", "turn-human")
	if startIDs[0] != wantRetryID || startIDs[0] == originalID {
		t.Fatalf("start ID = %q, want unused retry ID %q", startIDs[0], wantRetryID)
	}
	if rejected[originalID] {
		t.Fatalf("original start ID %q was submitted and durably rejected", originalID)
	}
}

func TestIsScheduleThreadBusyIncludesPendingStartAndQueue(t *testing.T) {
	for _, method := range []string{appwire.MethodTurnStart, appwire.MethodTurnQueue} {
		thread := appwire.Thread{
			Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			Evener: appwire.EvenerThread{
				PendingMutations: []appwire.PendingMutation{
					{ClientMutationID: "m-1", Method: method, ExecutionState: "accepted"},
				},
			},
		}
		if !isScheduleThreadBusy(thread) {
			t.Fatalf("isScheduleThreadBusy(%s accepted) = false, want true", method)
		}
	}
}

func TestScheduleThreadSignalsSeparateAwaitingHumanFromActiveTurn(t *testing.T) {
	cases := []struct {
		name           string
		thread         appwire.Thread
		wantBusy       bool
		wantAwaiting   bool
		wantActiveTurn bool
	}{
		{
			name: "ask_user pending",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusAwaiting},
				Evener: appwire.EvenerThread{AskPending: true, PendingQuestion: &appwire.PendingQuestion{Question: "which?"}},
			},
			wantBusy: true, wantAwaiting: true,
		},
		{
			name: "awaiting answer",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{AwaitingAnswer: true, AwaitingAnswerTurnID: "turn-a"},
			},
			wantBusy: true, wantAwaiting: true,
		},
		{
			name: "running active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{ActiveTurnID: "turn-live"},
			},
			wantBusy: true, wantActiveTurn: true,
		},
		{
			name: "pending escalation blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID:       "turn-live",
					PendingEscalations: []appwire.SandboxEscalationRequested{{EscalationID: "esc-1"}},
				},
			},
			wantBusy: true,
		},
		{
			name: "pending ACP permission blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID:          "turn-live",
					PendingACPPermissions: []appwire.ACPPermission{{RequestID: "req-1"}},
				},
			},
			wantBusy: true,
		},
		{
			name: "queued input waits without interrupt",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{Queue: appwire.QueueState{Depth: 1}},
			},
			wantBusy: true,
		},
		{
			name: "queued input blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{ActiveTurnID: "turn-live", Queue: appwire.QueueState{Depth: 1}},
			},
			wantBusy: true,
		},
		{
			name: "pending steer blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-steer", Method: appwire.MethodTurnSteer, ExecutionState: "accepted", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "incorporated steer leaves active turn interruptable",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-steer", Method: appwire.MethodTurnSteer, ExecutionState: "incorporated", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true, wantActiveTurn: true,
		},
		{
			name: "pending start blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-start", Method: appwire.MethodTurnStart, ExecutionState: "accepted", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "pending note blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-note", Method: appwire.MethodNotesHumanSet, ExecutionState: "accepted", TurnID: "turn-live"},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "claimed queue entry blocks interrupt even with active turn",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
				Evener: appwire.EvenerThread{
					ActiveTurnID: "turn-live",
					PendingMutations: []appwire.PendingMutation{
						{ClientMutationID: "m-claimed", Method: appwire.MethodTurnQueue, ExecutionState: "claimed", QueueEntryIDs: []string{"q-1"}},
					},
				},
			},
			wantBusy: true,
		},
		{
			name: "pending permission waits without interrupt",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener: appwire.EvenerThread{PendingACPPermissions: []appwire.ACPPermission{{RequestID: "r1"}}},
			},
			wantBusy: true,
		},
		{
			name: "idle target",
			thread: appwire.Thread{
				Status: appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			busy, awaiting, active := scheduleThreadSignals(tc.thread)
			if busy != tc.wantBusy || awaiting != tc.wantAwaiting || active != tc.wantActiveTurn {
				t.Fatalf("signals = (busy=%v awaiting=%v active=%v), want (busy=%v awaiting=%v active=%v)",
					busy, awaiting, active, tc.wantBusy, tc.wantAwaiting, tc.wantActiveTurn)
			}
		})
	}
}

func TestTargetFromThreadReadBlocksInterruptForWaitingInputAndDecisions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*appwire.EvenerThread)
	}{
		{
			name: "sandbox escalation",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingEscalations = []appwire.SandboxEscalationRequested{{EscalationID: "esc-1"}}
			},
		},
		{
			name: "ACP permission",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingACPPermissions = []appwire.ACPPermission{{RequestID: "req-1"}}
			},
		},
		{
			name: "queued input",
			mutate: func(ev *appwire.EvenerThread) {
				ev.Queue = appwire.QueueState{Depth: 2}
			},
		},
		{
			name: "pending steer",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-steer", Method: appwire.MethodTurnSteer, ExecutionState: "accepted", TurnID: "turn-live"},
				}
			},
		},
		{
			name: "pending note",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-note", Method: appwire.MethodNotesHumanSet, ExecutionState: "accepted", TurnID: "turn-live"},
				}
			},
		},
		{
			name: "pending start",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-start", Method: appwire.MethodTurnStart, ExecutionState: "accepted", TurnID: "turn-live"},
				}
			},
		},
		{
			name: "claimed queue entry",
			mutate: func(ev *appwire.EvenerThread) {
				ev.PendingMutations = []appwire.PendingMutation{
					{ClientMutationID: "m-claimed", Method: appwire.MethodTurnQueue, ExecutionState: "claimed", QueueEntryIDs: []string{"q-1"}},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := stubThreadReadResp("live-boot", "sess-1", "local:sess-1", "inst-1", appwire.ThreadStatusActive)
			resp.Thread.Evener.ActiveTurnID = "turn-live"
			tc.mutate(&resp.Thread.Evener)
			target := targetFromThreadRead(resp)
			if !target.Exists || !target.Busy || target.ActiveTurn || target.ActiveTurnID != "turn-live" {
				t.Fatalf("target = %+v, want noninterruptible blocker keeping raw active turn id", target)
			}
		})
	}
}

// Input that no daemon runs waits for the next start, so it cannot hold a turn
// that would be that start. The same input under a running daemon does.
func TestTargetFromThreadReadUnfinishedInputHoldsATurnOnlyWhileADaemonRuns(t *testing.T) {
	for _, tc := range []struct {
		status   string
		wantBusy bool
	}{
		{appwire.ThreadStatusNotLoaded, false},
		{appwire.ThreadStatusClosed, false},
		{appwire.ThreadStatusIdle, true},
	} {
		t.Run(tc.status, func(t *testing.T) {
			for name, evener := range map[string]appwire.EvenerThread{
				"queued":  {Queue: appwire.QueueState{Depth: 1}},
				"pending": {PendingMutations: []appwire.PendingMutation{{ClientMutationID: "m", Method: appwire.MethodTurnStart, ExecutionState: "accepted", TurnID: "turn-m"}}},
			} {
				resp := stubThreadReadResp("boot", "sess-1", "local:sess-1", "inst-1", tc.status)
				resp.Thread.Evener.Queue, resp.Thread.Evener.PendingMutations = evener.Queue, evener.PendingMutations
				if target := targetFromThreadRead(resp); !target.Exists || target.Busy != tc.wantBusy || target.ActiveTurn {
					t.Errorf("%s input: target = %+v, want busy=%v", name, target, tc.wantBusy)
				}
			}
		})
	}
}

func TestScheduleAdapter_PollTurnColdRemoteCrashedAndLocalVanished(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	t.Run("cold_remote_inProgress_turn_reports_DaemonDead", func(t *testing.T) {
		f := newScheduleRPCWebFixture(t, nil)
		f.web.sources.Add(&scriptedSource{id: "peer-cold", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			resp := stubThreadReadResp(appwire.DaemonlessBootGeneration, "sess-crashed", "peer-cold:sess-crashed", "sess-crashed", appwire.ThreadStatusNotLoaded)
			resp.Thread.Turns = []appwire.Turn{{ID: "turn-crashed", Status: appwire.TurnStatusInProgress}}
			resp.ServingFacts = &appwire.HistoryServingFacts{ServedFrom: "saved-index"}
			return resp, nil
		}})
		rs, err := f.adapter.PollTurn(ctx, "peer-cold:sess-crashed", "sess-crashed", "turn-crashed")
		if err != nil || !rs.DaemonDead {
			t.Fatalf("PollTurn(cold remote crashed) = (%+v, %v), want DaemonDead=true, nil err", rs, err)
		}
	})

	t.Run("vanished_local_session_without_past_returns_ErrTargetMissing", func(t *testing.T) {
		f := newScheduleRPCWebFixture(t, nil)
		_, err := f.adapter.PollTurn(ctx, "local:02wMz5Txv5aIxgf9yVdd9Z", "02wMz5Txv5aIxgf9yVdd9Z", "turn-gone")
		if !errors.Is(err, schedule.ErrTargetMissing) {
			t.Fatalf("PollTurn(vanished local) = %v, want ErrTargetMissing", err)
		}
	})

	t.Run("unattached_configured_remote_host_returns_Unavailable_not_missing", func(t *testing.T) {
		f := newScheduleRPCWebFixture(t, nil)
		f.adapter.cfg.RemoteHosts = []hostreg.Host{{Name: "peer-offline"}}
		tgt, err := f.adapter.ReadTarget(ctx, "peer-offline:sess-1", false)
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || tgt.Exists {
			t.Fatalf("ReadTarget(unregistered configured host) = (%+v, %v), want CodeUnavailable, Exists=false", tgt, err)
		}

		// Also cover a registered-but-unattached RemoteHubSource returning
		// remoteHubUnavailable("peer-offline", "").
		f.web.sources.Add(&scriptedSource{id: "peer-offline", onRead: func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{}, appwire.SessionUnavailable("remote hub unavailable: peer-offline")
		}})
		tgt2, err2 := f.adapter.ReadTarget(ctx, "peer-offline:sess-1", false)
		var wire2 appwire.WireError
		if !errors.As(err2, &wire2) || wire2.Code != appwire.CodeUnavailable || tgt2.Exists {
			t.Fatalf("ReadTarget(registered unattached host) = (%+v, %v), want CodeUnavailable, Exists=false", tgt2, err2)
		}
		if data, ok := typedWireErrorData(err2); !ok || data.EvenerErrorInfo != appwire.ErrorActionUnavailable {
			t.Fatalf("registered unattached host ErrorData = %+v (ok=%v), want ErrorActionUnavailable (reclassified from SessionUnavailable)", data, ok)
		}
	})
}

func TestScheduleAdapter_StartTurnLeavesUnwatchedDaemonSubscribersZero(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	daemon := f.addDaemon(t, false, f.spawner.provider)

	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 0 {
		t.Fatalf("initial daemon SubscriberCount(%q) = %d, want 0", daemon.ref, got)
	}

	// Scheduled RequireIdle start on an unwatched interactive session must leave
	// the daemon's subscriber count at zero so escalation never waits on a phantom viewer.
	f.startCompletedTurn(t, daemon, "sched-unwatched-1", "run without viewer")
	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 0 {
		t.Fatalf("daemon SubscriberCount(%q) after unwatched RequireIdle StartTurn = %d, want 0", daemon.ref, got)
	}

	// A genuine viewer subscription stays active across a subsequent scheduled StartTurn.
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	var readResp appwire.ThreadReadResponse
	if err := f.client.Request(ctx, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: daemon.ref, Subscribe: true}, &readResp); err != nil {
		t.Fatalf("viewer thread/read Subscribe: %v", err)
	}
	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 1 {
		t.Fatalf("daemon SubscriberCount(%q) with viewer = %d, want 1", daemon.ref, got)
	}
	f.startCompletedTurn(t, daemon, "sched-watched-2", "run with viewer")
	if got := daemon.daemon.AppServer().SubscriberCount(daemon.ref); got != 1 {
		t.Fatalf("daemon SubscriberCount(%q) after watched RequireIdle StartTurn = %d, want 1", daemon.ref, got)
	}
}

func TestScheduleAdapter_TargetProjectRemoteOwnerDeletion(t *testing.T) {
	const remoteRef = "remote:shared"
	wantProject := appwire.SessionCallerScope{Repository: "example.org/repo"}
	notLoaded := stubThreadReadResp("live-boot", "shared", remoteRef, "inst-remote", appwire.ThreadStatusNotLoaded)
	notLoaded.Thread.Evener.Manager = true
	for _, tc := range []struct {
		name        string
		detachOwner bool
		listed      bool
		metadata    appwire.ThreadReadResponse
		ownerErr    error
		wantMissing bool
	}{
		{name: "in_project_uses_navigation_without_owner_read", listed: true},
		{name: "owner_typed_deletion_maps_to_target_missing", ownerErr: targetDeletedError(remoteRef, ""), wantMissing: true},
		{name: "transient_owner_unavailable_stays_unknown", ownerErr: appwire.SessionUnavailable("remote hub unavailable: remote")},
		{name: "temporary_unavailable_stays_unknown", ownerErr: appwire.Unavailable("source temporarily unavailable")},
		{name: "owner_resource_not_found_is_not_confirmed_deletion", ownerErr: appwire.ResourceNotFound("session not found: remote:shared")},
		{name: "owner_not_loaded_stays_unknown_without_exposing_metadata", metadata: notLoaded},
		{name: "unattached_owner_stays_unknown", detachOwner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metadataCalls := 0
			remote := &scriptedSource{
				id: "remote",
				onRead: func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
					t.Error("unexpected full thread read")
					return appwire.ThreadReadResponse{}, errors.New("unexpected ReadThread")
				},
				onMetadataRead: func(_ context.Context, ref string) (appwire.ThreadReadResponse, error) {
					metadataCalls++
					if ref != remoteRef {
						t.Errorf("owner metadata ref = %q, want %q", ref, remoteRef)
					}
					return tc.metadata, tc.ownerErr
				},
			}
			sources := appsource.NewRegistry()
			if !tc.detachOwner {
				sources.Add(remote)
			}
			owner := &sessionOperations{sources: sources}
			nav := managerProjectFixture(t, owner)
			wantReads := 0
			if !tc.listed {
				nav.mu.Lock()
				nav.inputs.Tree.Projects[1].Archived = nil
				delete(nav.inputs.SessionProjects, remoteRef)
				nav.revision++
				nav.mu.Unlock()
				if !tc.detachOwner {
					wantReads = 1
				}
			}
			adapter := newHubScheduleAdapter(owner.cfg, sources, nil, owner, nil)
			scope, manager, err := adapter.TargetProject(t.Context(), remoteRef, "")
			if metadataCalls != wantReads {
				t.Fatalf("owner metadata reads = %d, want %d", metadataCalls, wantReads)
			}
			// A queued completion must settle on confirmed deletion, but survive
			// incomplete navigation and transient owner failures.
			view := appwire.ManagerView{Ref: "local:manager", Manager: true, ProjectManager: true}
			watch, watchErr := owner.Invoke(t.Context(), view, appwire.SessionOperationRequest{WatchTargets: []string{remoteRef}})
			if metadataCalls != 2*wantReads {
				t.Fatalf("combined owner metadata reads = %d, want %d", metadataCalls, 2*wantReads)
			}
			if manager || !tc.listed && (scope != (appwire.SessionCallerScope{}) || len(watch.WatchTargets) != 0) {
				t.Fatalf("unexpected target metadata: scope=%+v manager=%v targets=%v", scope, manager, watch.WatchTargets)
			}
			switch {
			case tc.listed:
				if err != nil || scope != wantProject || watchErr != nil || !slices.Equal(watch.WatchTargets, []string{remoteRef}) {
					t.Fatalf("listed: scope=%+v err=%v targets=%v watchErr=%v", scope, err, watch.WatchTargets, watchErr)
				}
			case tc.wantMissing:
				if !errors.Is(err, schedule.ErrTargetMissing) || !isTargetDeletedError(watchErr) {
					t.Fatalf("deleted: schedule=%v watch=%v", err, watchErr)
				}
			default:
				if err == nil || errors.Is(err, schedule.ErrTargetMissing) || watchErr == nil || isTargetDeletedError(watchErr) {
					t.Fatalf("unconfirmed: schedule=%v watch=%v", err, watchErr)
				}
			}
		})
	}
}
