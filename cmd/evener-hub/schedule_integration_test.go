package hub

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

type scheduleIntegrationClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *scheduleIntegrationClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *scheduleIntegrationClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

// newScheduleIntegrationFixture builds the shared hub fixture and installs a
// controllable clock on its adapter.
func newScheduleIntegrationFixture(t *testing.T, prov *scheduleScriptedProvider, now time.Time) (*scheduleRPCWebFixture, *scheduleIntegrationClock) {
	f := newScheduleRPCWebFixture(t, prov)
	clock := &scheduleIntegrationClock{now: now}
	f.adapter.now = clock.Now
	return f, clock
}

func TestScheduleIntegration_StickyLifecycleOverlapAndBoundedRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	const promptToken = "SCHEDULE-INTEGRATION-STICKY-PROMPT"
	turn1Seen := make(chan struct{}, 1)
	turn2Entered := make(chan struct{}, 1)
	releaseTurn2 := make(chan struct{})
	var releaseTurn2Once sync.Once
	unblockTurn2 := func() { releaseTurn2Once.Do(func() { close(releaseTurn2) }) }
	t.Cleanup(unblockTurn2)

	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			switch callIndex {
			case 0:
				turn1Seen <- struct{}{}
			case 1:
				turn2Entered <- struct{}{}
				select {
				case <-releaseTurn2:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"content": "turn done", "next": "send_and_end_turn"}), nil
		},
	}

	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	f, clock := newScheduleIntegrationFixture(t, prov, t0)

	keepRuns := 2
	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Sticky E2E", Cron: "* * * * *", Timezone: "UTC", Session: schedule.SessionSticky,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: promptToken, KeepRuns: &keepRuns, CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("service.Create: %v", err)
	}
	jobID := created.Definition.ID

	// Fire 1 creates the sticky session and sends turn 1 inside create.
	t1 := t0.Add(time.Minute)
	clock.Set(t1)
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 1): %v", err)
	}
	select {
	case <-turn1Seen:
	case <-ctx.Done():
		t.Fatal("fire 1 turn did not reach scripted provider")
	}
	clock.Set(t1.Add(10 * time.Second))
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "fire 1 settles", func() bool {
		if err := f.web.schedules.loop.Tick(waitCtx); err != nil {
			return false
		}
		st, roErr := f.web.schedules.store.Load()
		return roErr == nil && st.Jobs[jobID] != nil && st.Jobs[jobID].ActiveRun == nil
	})
	if reqs := f.spawner.recordedRequests(); len(reqs) != 1 {
		t.Fatalf("spawn requests after fire 1 = %d, want 1", len(reqs))
	}
	f.spawner.mu.Lock()
	daemon := f.spawner.daemons[0]
	f.spawner.mu.Unlock()
	if got := daemon.startCalls.Load(); got != 1 {
		t.Fatalf("daemon startCalls after fire 1 = %d, want 1 (create must send turn 1 once)", got)
	}
	st1, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load after fire 1: %v", err)
	}
	js1 := st1.Jobs[jobID]
	if js1 == nil || js1.TargetSession != daemon.ref || len(js1.Runs) != 1 {
		t.Fatalf("job state after fire 1 = %+v, want target %q and one run", js1, daemon.ref)
	}
	run1 := js1.Runs[0]
	if run1.Status != schedule.StatusSucceeded || !run1.Slot.Equal(t1) || run1.Manual ||
		run1.Ref != daemon.ref || run1.SessionID != daemon.entry.SessionID || run1.TurnID == "" {
		t.Fatalf("fire 1 run record = %+v, want succeeded turn 1 on %s/%s", run1, daemon.ref, daemon.entry.SessionID)
	}

	// Fire 2 reuses the sticky session and blocks mid-turn.
	f.waitIdle(t, daemon.ref)
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	t2 := t0.Add(2 * time.Minute)
	clock.Set(t2)
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 2): %v", err)
	}
	select {
	case <-turn2Entered:
	case <-ctx.Done():
		t.Fatal("fire 2 turn did not reach scripted provider")
	}
	if reqs := f.spawner.recordedRequests(); len(reqs) != 1 {
		t.Fatalf("spawn requests after fire 2 = %d, want 1 (sticky job must reuse session)", len(reqs))
	}
	st2, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load during fire 2: %v", err)
	}
	js2 := st2.Jobs[jobID]
	if js2 == nil || js2.ActiveRun == nil || js2.ActiveRun.Status != schedule.StatusRunning ||
		!js2.ActiveRun.Slot.Equal(t2) || js2.ActiveRun.SessionID != run1.SessionID || js2.ActiveRun.TurnID == run1.TurnID {
		t.Fatalf("fire 2 active_run = %+v, want running new turn in sticky session %s", js2.ActiveRun, run1.SessionID)
	}
	run2ID := js2.ActiveRun.RunID

	// Fire 3 while turn 2 runs records an overlap skip and leaves active_run alone.
	t3 := t0.Add(3 * time.Minute)
	clock.Set(t3)
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 3 overlap): %v", err)
	}
	st3, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load after fire 3: %v", err)
	}
	js3 := st3.Jobs[jobID]
	if js3 == nil || js3.ActiveRun == nil || js3.ActiveRun.RunID != run2ID || !js3.LastSlot.Equal(t3) {
		t.Fatalf("job state after overlap = %+v, want running %q and consumed slot %s", js3, run2ID, t3)
	}
	if len(js3.Runs) != 2 || js3.Runs[0].Status != schedule.StatusSkipped ||
		js3.Runs[0].Reason != schedule.ReasonOverlapSkip || !js3.Runs[0].Slot.Equal(t3) || js3.Runs[1].RunID != run1.RunID {
		t.Fatalf("runs after overlap = %+v, want [skipped/%s at %s, %s]", js3.Runs, schedule.ReasonOverlapSkip, t3, run1.RunID)
	}
	run3SkippedID := js3.Runs[0].RunID

	// Settling turn 2 bounds persisted runs to keep_runs: [run2, skipped].
	unblockTurn2()
	clock.Set(t3.Add(10 * time.Second))
	waitCtx2, cancelWait2 := scheduleBoundedContext(t)
	defer cancelWait2()
	testwait.Until(t, "fire 2 settles", func() bool {
		if err := f.web.schedules.loop.Tick(waitCtx2); err != nil {
			return false
		}
		st, roErr := f.web.schedules.store.Load()
		return roErr == nil && st.Jobs[jobID] != nil && st.Jobs[jobID].ActiveRun == nil
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	st4, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load after settle: %v", err)
	}
	js4 := st4.Jobs[jobID]
	if len(js4.Runs) != keepRuns || js4.Runs[0].RunID != run2ID || js4.Runs[0].Status != schedule.StatusSucceeded ||
		js4.Runs[1].RunID != run3SkippedID || js4.Runs[1].Status != schedule.StatusSkipped {
		t.Fatalf("runs after settle = %+v, want bounded [%s succeeded, %s skipped]", js4.Runs, run2ID, run3SkippedID)
	}

	var listResp appwire.ScheduleListResponse
	if err := f.client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listResp); err != nil {
		t.Fatalf("schedule/list: %v", err)
	}
	if len(listResp.Jobs) != 1 || listResp.Jobs[0].TargetSession != daemon.ref || listResp.Jobs[0].ActiveRun != nil ||
		listResp.Jobs[0].LastRun == nil || listResp.Jobs[0].LastRun.RunID != run2ID {
		t.Fatalf("schedule/list = %+v, want job settled on %s", listResp.Jobs, run2ID)
	}
}

func TestScheduleIntegration_HubRestartReconcilesRunningAndCompletedTurns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	turnStarted := make(chan struct{}, 2)
	releaseTurn := make(chan struct{})
	var releaseOnce sync.Once
	unblockTurn := func() { releaseOnce.Do(func() { close(releaseTurn) }) }
	t.Cleanup(unblockTurn)

	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			select {
			case turnStarted <- struct{}{}:
			default:
			}
			if callIndex == 0 {
				select {
				case <-releaseTurn:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			return activityRelayTool("communicate", map[string]any{"content": "restart-reconcile ok", "next": "send_and_end_turn"}), nil
		},
	}

	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	f, clock := newScheduleIntegrationFixture(t, prov, t0)

	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Restart Reconcile", Cron: "0 * * * *", Timezone: "UTC", Session: schedule.SessionSticky,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "RESTART-RECONCILE-PROMPT", CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Definition.ID

	clock.Set(t0.Add(time.Hour))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire): %v", err)
	}
	select {
	case <-turnStarted:
	case <-ctx.Done():
		t.Fatal("scheduled turn did not reach provider")
	}

	// A fresh hubSchedules stack over the same state must keep the live run.
	restarted := newHubSchedules(f.web.cfg, f.web.sources, f.web.schedules.adapter.relays, f.web.schedules.operations, nil)
	restarted.adapter.now = clock.Now
	if err := restarted.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(while running): %v", err)
	}
	st1, err := restarted.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after restart 1): %v", err)
	}
	js1 := st1.Jobs[jobID]
	if js1 == nil || js1.ActiveRun == nil || js1.ActiveRun.Status != schedule.StatusRunning {
		t.Fatalf("state after restart while running = %+v, want ActiveRun StatusRunning", js1)
	}
	runID, targetRef := js1.ActiveRun.RunID, js1.ActiveRun.Ref

	// Complete the turn while the hub is "down"; the next boot settles it.
	unblockTurn()
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "turn finishes on surviving daemon", func() bool {
		rs, pollErr := restarted.adapter.PollTurn(waitCtx, targetRef, js1.ActiveRun.SessionID, js1.ActiveRun.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	clock.Set(t0.Add(time.Hour + 5*time.Second))
	restarted2 := newHubSchedules(f.web.cfg, f.web.sources, f.web.schedules.adapter.relays, f.web.schedules.operations, nil)
	restarted2.adapter.now = clock.Now
	if err := restarted2.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(after completion): %v", err)
	}
	st2, err := restarted2.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after restart 2): %v", err)
	}
	if js2 := st2.Jobs[jobID]; js2 == nil || js2.ActiveRun != nil || len(js2.Runs) != 1 ||
		js2.Runs[0].RunID != runID || js2.Runs[0].Status != schedule.StatusSucceeded {
		t.Fatalf("state after restart 2 = %+v, want settled StatusSucceeded for %s", js2, runID)
	}
}

func TestScheduleIntegration_ProjectTargetUnavailableAtOwner(t *testing.T) {
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ctrl, clock := newScheduleIntegrationFixture(t, nil, t0)
	peer := newScheduleRPCWebFixture(t, nil)
	remote := appsource.NewRemoteHubSource("remote", nil, func(context.Context, string) (*appwire.Client, error) {
		return peer.client, nil
	})
	remote.SetHostOnline(func() bool { return true })
	ctrl.web.sources.Add(remote)
	// The controller lists the worker, but the owner has no daemon or saved index entry.
	nav := managerProjectFixture(t, ctrl.web.schedules.operations)
	project := resolvedProject(t, ctrl.workDir)
	nav.mu.Lock()
	nav.inputs.Tree.Projects[0].Key = project.ID
	nav.inputs.SessionProjects["shared"] = project
	nav.revision++
	nav.mu.Unlock()
	ctx := schedule.WithProject(t.Context(), appwire.SessionCallerScope{Repository: "example.org/repo"})
	explicit, err := ctrl.service.Create(ctx, schedule.JobInput{
		Name: "Check worker", Cron: "* * * * *", Timezone: "UTC", Session: "remote:shared", Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	sticky, err := ctrl.service.Create(ctx, schedule.JobInput{
		Name: "Continue review", Cron: "* * * * *", Timezone: "UTC", Session: schedule.SessionSticky,
		CWD: ctrl.workDir, Model: "openai/gpt-5.2", Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	store := ctrl.web.schedules.store
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Jobs[sticky.Definition.ID].TargetSession = "local:shared"
	if err := store.Save(st); err != nil {
		t.Fatal(err)
	}
	if target, err := ctrl.adapter.ReadTarget(t.Context(), "local:shared", false); err != nil || target.Exists {
		t.Fatalf("unscoped target read = %+v, %v, want missing", target, err)
	}
	targets := []struct{ id, ref string }{
		{explicit.Definition.ID, "remote:shared"},
		{sticky.Definition.ID, "local:shared"},
	}
	for _, target := range targets {
		if run, err := ctrl.service.RunNow(ctx, target.id); !isSessionUnavailableError(err) {
			t.Errorf("manual fire on %s = %+v, %v, want unavailable", target.ref, run, err)
		}
	}
	clock.Set(t0.Add(time.Minute))
	if err := ctrl.web.schedules.loop.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	st, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range targets {
		js := st.Jobs[target.id]
		if js.Pending == nil || js.Pending.Ref != target.ref || js.Pending.Reason != schedule.ReasonTargetUnavailable || len(js.Runs) != 0 || js.ActiveRun != nil {
			t.Errorf("scheduled fire on %s = %+v, want pending on the same worker", target.ref, js)
		}
	}
	if got := st.Jobs[sticky.Definition.ID].TargetSession; got != "local:shared" {
		t.Errorf("sticky target = %q, want local:shared", got)
	}
}

func TestScheduleIntegration_TwoHubRemoteDispatchBusyAndFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Peer hub owns a real scripted daemon whose 2nd turn raises ask_user.
	peerProv := &scheduleScriptedProvider{
		handler: func(_ context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 1 {
				return scheduleAskUserResponse("call_remote_ask", "Approve remote deploy?"), nil
			}
			return activityRelayTool("communicate", map[string]any{"content": "remote hub ok", "next": "send_and_end_turn"}), nil
		},
	}

	peer := newScheduleRPCWebFixture(t, peerProv)
	peerLocks := hubcore.NewResumeLocks()
	peer.web.cfg.ResumeLocks = peerLocks
	peer.web.schedules.operations.cfg = peer.web.cfg
	peerDaemon := peer.addDaemon(t, false, peerProv)
	peerSessID := peerDaemon.entry.SessionID
	peerClient := peer.dial()
	defer func() { _ = peerClient.Close() }()

	// Controller hub connects to peer hub over a real RemoteHubSource.
	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	ctrl, clock := newScheduleIntegrationFixture(t, nil, t0)
	remoteSrc := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	ctrl.web.sources.Add(remoteSrc)
	ctrl.web.schedules.operations.sources = ctrl.web.sources
	ctrl.adapter.sources = ctrl.web.sources

	remoteRef := "peer:" + peerSessID
	created, err := ctrl.service.Create(ctx, schedule.JobInput{
		Name: "Remote Peer Job", Cron: "* * * * *", Timezone: "UTC", Session: remoteRef,
		CWD: ctrl.workDir, Prompt: "REMOTE-INTEGRATION-PROMPT", CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create(remote): %v", err)
	}
	jobID := created.Definition.ID

	// 1. Healthy idle remote target: dispatches turn 1 over RemoteHubSource and settles succeeded.
	clock.Set(t0.Add(time.Minute))
	if err := ctrl.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote fire 1): %v", err)
	}
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "remote turn 1 completes on peer daemon", func() bool {
		stNow, _ := ctrl.web.schedules.store.Load()
		if js := stNow.Jobs[jobID]; js != nil && js.ActiveRun != nil {
			rs, pollErr := ctrl.adapter.PollTurn(waitCtx, remoteRef, js.ActiveRun.SessionID, js.ActiveRun.TurnID)
			return pollErr == nil && rs.Status == schedule.StatusSucceeded
		}
		return false
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	clock.Set(t0.Add(time.Minute + 5*time.Second))
	if err := ctrl.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote settle 1): %v", err)
	}
	if st, _ := ctrl.web.schedules.store.Load(); st.Jobs[jobID] == nil || st.Jobs[jobID].ActiveRun != nil ||
		len(st.Jobs[jobID].Runs) != 1 || st.Jobs[jobID].Runs[0].Status != schedule.StatusSucceeded {
		t.Fatalf("state after remote fire 1 = %+v, want settled StatusSucceeded", st.Jobs[jobID])
	}

	// 2. Peer session parks on ask_user: the controller queues the scheduled
	//    prompt behind the pending ask without answering or clearing it.
	if _, err := peer.web.schedules.operations.Start(ctx, appwire.TurnStartParams{
		Ref:                peerDaemon.ref,
		ExpectedInstanceID: peerSessID,
		ClientMutationID:   "mut-trigger-remote-ask",
		Input:              []appwire.InputItem{{Type: "text", Text: "ask user now"}},
	}); err != nil {
		t.Fatalf("start ask turn on peer: %v", err)
	}
	testwait.Until(t, "peer daemon parks on ask_user", func() bool {
		if !peerDaemon.currentSession().HasPendingAsk() {
			return false
		}
		tgt, readErr := ctrl.adapter.ReadTarget(ctx, remoteRef, false)
		return readErr == nil && tgt.AwaitingHuman
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()

	clock.Set(t0.Add(2 * time.Minute))
	if err := ctrl.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote busy ask): %v", err)
	}
	if !peerDaemon.currentSession().HasPendingAsk() {
		t.Fatal("scheduled remote fire answered peer's pending ask_user")
	}
	if got := peerProv.callCount(); got != 2 {
		t.Fatalf("peer provider calls = %d, want 2", got)
	}
	st, _ := ctrl.web.schedules.store.Load()
	if js := st.Jobs[jobID]; js == nil || js.ActiveRun != nil || js.Pending == nil ||
		js.Pending.Reason != schedule.ReasonQueuedBehindAsk || len(js.Runs) != 1 ||
		!hasNotice(js.Notices, schedule.NoticeKindQueuedBehindAsk) {
		t.Fatalf("state while peer rests on ask_user = %+v, want pending/%s newest notice", js, schedule.ReasonQueuedBehindAsk)
	}

	// 2b. The human answers the pending ask; the queued fire delivers after it.
	if _, err := peer.web.schedules.operations.Start(ctx, appwire.TurnStartParams{
		Ref:                peerDaemon.ref,
		ExpectedInstanceID: peerSessID,
		ClientMutationID:   "mut-answer-remote-ask",
		Input:              []appwire.InputItem{{Type: "text", Text: "Approve remote deploy? Yes"}},
	}); err != nil {
		t.Fatalf("human answer ask on peer: %v", err)
	}
	testwait.Until(t, "peer returns idle after answering ask", func() bool {
		tgt, readErr := ctrl.adapter.ReadTarget(ctx, remoteRef, false)
		return readErr == nil && tgt.Exists && !tgt.Busy && !tgt.ActiveTurn && !tgt.AwaitingHuman
	})
	clock.Set(t0.Add(2*time.Minute + 5*time.Second))
	if err := ctrl.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote deliver after ask answer): %v", err)
	}
	st, _ = ctrl.web.schedules.store.Load()
	if js := st.Jobs[jobID]; js == nil || js.Pending != nil || js.ActiveRun == nil ||
		js.ActiveRun.TurnID == "" || !hasNotice(js.Notices, schedule.NoticeKindDelivered) ||
		!hasNotice(js.Notices, schedule.NoticeKindQueuedBehindAsk) {
		t.Fatalf("state after human answered ask = %+v, want delivered notice and active run", js)
	}
	testwait.Until(t, "scheduled prompt reaches provider after ask answer", func() bool {
		return peerProv.callCount() == 4
	})
	if got := peerProv.callCount(); got != 4 {
		t.Fatalf("peer provider calls after queued delivery = %d, want 4 (answer + scheduled fire)", got)
	}

	// 3. Stop peer daemon cleanly (cold archived remote session, no fence yet):
	//    ReadTarget must succeed with Exists=true, Busy=false so cold-resume works.
	peer.spawner.stopDaemon(peerSessID)
	peer.web.cfg.Past.RefreshOne(peerSessID)
	coldTarget, err := ctrl.adapter.ReadTarget(ctx, remoteRef, false)
	if err != nil || !coldTarget.Exists || coldTarget.Busy {
		t.Fatalf("ReadTarget(cold archived remote session) = (%+v, %v), want Exists=true, Busy=false, nil err", coldTarget, err)
	}

	// 4. A Force-Stop ResumeRequired fence must make StartTurn refuse with
	//    ErrLaunchRejected and leave peer's fence intact.
	finishStop := peerLocks.BeginForceStop([]string{peerSessID})
	if _, err := peerLocks.PersistForceStop([]string{peerSessID}, peerSessID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	if err := peerLocks.ConfirmForceStop(peerSessID); err != nil {
		t.Fatal(err)
	}
	finishStop.Finish(true)
	if _, err := ctrl.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: remoteRef, ExpectedInstanceID: peerSessID,
		ClientMutationID: "mut-remote-force-stop-integration", Input: "MUST-NOT-CLEAR-PEER-FENCE",
	}); !errors.Is(err, schedule.ErrLaunchRejected) {
		t.Fatalf("StartTurn(remote Force-Stop) = %v, want ErrLaunchRejected", err)
	}
	if !peerLocks.RecoveryState(peerSessID).ResumeRequired {
		t.Fatal("peer Force-Stop ResumeRequired fence was cleared by controller StartTurn")
	}
}

func hasNotice(notices []schedule.Notice, kind string) bool {
	for _, notice := range notices {
		if notice.Kind == kind {
			return true
		}
	}
	return false
}

func TestScheduleIntegration_InterruptsActiveTurnAndDelivers(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	t0 := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	turn2Entered := make(chan struct{}, 1)
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 1 {
				select {
				case turn2Entered <- struct{}{}:
				default:
				}
				<-callCtx.Done()
				return llm.Response{}, callCtx.Err()
			}
			return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
		},
	}
	f, clock := newScheduleIntegrationFixture(t, prov, t0)

	created, err := f.adapter.CreateSession(ctx, schedule.LaunchInput{
		JobID: "setup", Model: "openai/gpt-5.2", CWD: f.workDir,
		Input: "setup turn", NonInteractive: true,
		ClientMutationID: schedule.ClientMutationID("setup", t0, "setup turn"),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	testwait.Until(t, "setup session turn completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(ctx, created.Ref, created.SessionID, created.TurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	testwait.Until(t, "setup session is idle", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, created.Ref, false)
		return readErr == nil && tgt.Exists && !tgt.Busy
	})

	idle, err := f.adapter.ReadTarget(ctx, created.Ref, false)
	if err != nil {
		t.Fatalf("ReadTarget(idle): %v", err)
	}
	active, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref: created.Ref, ExpectedInstanceID: idle.InstanceID,
		ClientMutationID: "long-active-turn", Input: "LONG-ACTIVE-TURN",
	})
	if err != nil {
		t.Fatalf("StartTurn(active): %v", err)
	}
	select {
	case <-turn2Entered:
	case <-ctx.Done():
		t.Fatal("active turn did not reach provider")
	}
	testwait.Until(t, "ReadTarget sees active turn", func() bool {
		tgt, readErr := f.adapter.ReadTarget(ctx, created.Ref, false)
		return readErr == nil && tgt.ActiveTurn && tgt.ActiveTurnID == active.TurnID
	})

	job, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Interrupt Job", Cron: "* * * * *", Timezone: "UTC", Session: created.Ref,
		CWD: f.workDir, Prompt: "SCHEDULED-AFTER-INTERRUPT", CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create schedule: %v", err)
	}
	clock.Set(t0.Add(time.Minute))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(interrupt active): %v", err)
	}
	st, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	js := st.Jobs[job.Definition.ID]
	if js == nil || js.ActiveRun == nil || js.Pending != nil || js.ActiveRun.TurnID == active.TurnID ||
		!hasNotice(js.Notices, schedule.NoticeKindInterruptedActiveTurn) ||
		!hasNotice(js.Notices, schedule.NoticeKindDelivered) {
		t.Fatalf("state after interrupt-deliver = %+v, want delivered active run with interrupt notice", js)
	}
	testwait.Until(t, "scheduled prompt reaches provider after interrupt", func() bool {
		return prov.callCount() == 3
	})
}

func TestScheduleIntegration_StickyMaxRunTimeoutDoesNotWedgeNextFire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	turn1Entered := make(chan struct{}, 1)
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				turn1Entered <- struct{}{}
				<-callCtx.Done()
				return llm.Response{}, callCtx.Err()
			}
			return activityRelayTool("communicate", map[string]any{"content": "turn after timeout succeeded", "next": "send_and_end_turn"}), nil
		},
	}

	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	f, clock := newScheduleIntegrationFixture(t, prov, t0)

	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Sticky Timeout Recovery", Cron: "*/5 * * * *", Timezone: "UTC", Session: schedule.SessionSticky,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "TIMED-RUN-PROMPT", MaxRun: "1m", CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("service.Create: %v", err)
	}
	jobID := created.Definition.ID

	clock.Set(t0.Add(5 * time.Minute))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 1): %v", err)
	}
	select {
	case <-turn1Entered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for turn 1 to enter provider")
	}

	// Past max_run the loop interrupts turn 1, which sets QueueHeld on empty queue.
	clock.Set(t0.Add(6*time.Minute + 5*time.Second))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(max_run interrupt): %v", err)
	}
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.UntilSeen(t, "turn 1 settles after max_run interrupt", func() (bool, string) {
		if err := f.web.schedules.loop.Tick(waitCtx); err != nil {
			return false, fmt.Sprintf("Tick: %v", err)
		}
		st, loadErr := f.web.schedules.store.Load()
		if loadErr != nil {
			return false, fmt.Sprintf("Load: %v", loadErr)
		}
		js := st.Jobs[jobID]
		if js == nil {
			return false, "job missing from store"
		}
		return js.ActiveRun == nil && len(js.Runs) == 1 && js.Runs[0].Status == schedule.StatusInterrupted,
			fmt.Sprintf("activeRun=%+v runs=%+v pause=%q", js.ActiveRun, js.Runs, js.PausedBy)
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	st, err := f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after timeout): %v", err)
	}
	stickyRef := st.Jobs[jobID].TargetSession
	if stickyRef == "" {
		t.Fatal("expected TargetSession to be persisted after fire 1")
	}

	// The next fire must succeed on the same sticky session rather than wedging
	// behind QueueHeld=true.
	clock.Set(t0.Add(10 * time.Minute))
	if err := f.web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 2): %v", err)
	}
	waitCtx2, cancelWait2 := scheduleBoundedContext(t)
	defer cancelWait2()
	testwait.UntilSeen(t, "fire 2 settles succeeded on the same sticky session", func() (bool, string) {
		if err := f.web.schedules.loop.Tick(waitCtx2); err != nil {
			return false, fmt.Sprintf("Tick: %v", err)
		}
		stNow, loadErr := f.web.schedules.store.Load()
		if loadErr != nil {
			return false, fmt.Sprintf("Load: %v", loadErr)
		}
		js := stNow.Jobs[jobID]
		if js == nil {
			return false, "job missing from store"
		}
		return js.ActiveRun == nil && len(js.Runs) == 2 && js.Runs[0].Status == schedule.StatusSucceeded,
			fmt.Sprintf("activeRun=%+v runs=%+v pause=%q", js.ActiveRun, js.Runs, js.PausedBy)
	})
	st, err = f.web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after fire 2): %v", err)
	}
	if st.Jobs[jobID].TargetSession != stickyRef {
		t.Fatalf("TargetSession = %q, want %q (same sticky session reused)", st.Jobs[jobID].TargetSession, stickyRef)
	}
}

// A session whose daemon died with input it had accepted still takes its
// scheduled turns: the fire starts the daemon, waits while that input runs, and
// is delivered after it. "Run now" starts the daemon the same way.
func TestScheduleIntegration_DeadSessionWithUnfinishedInputTakesItsTurn(t *testing.T) {
	setup := func(t *testing.T) (*scheduleRPCWebFixture, *scheduleIntegrationClock, schedule.Definition) {
		t.Helper()
		t0 := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
		prov := &scheduleScriptedProvider{handler: func(context.Context, int, llm.Request) (llm.Response, error) {
			return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
		}}
		f, clock := newScheduleIntegrationFixture(t, prov, t0)
		running := t.TempDir()
		sess := newScheduleTestSession(t, running, f.workDir, true, prov)
		t.Cleanup(func() { sess.Close() })
		ref := localAppRef(sess.ID())
		accept := func(id string) {
			t.Helper()
			if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
				Ref: ref, ClientMutationID: id, Input: []appwire.InputItem{{Type: "text", Text: id}},
			}); err != nil {
				t.Fatalf("accept %s: %v", id, err)
			}
		}
		accept("recorded")
		if _, ran, err := sess.ProcessClientMutationStart(t.Context(), nil); err != nil || !ran {
			t.Fatalf("recorded turn: ran=%v err=%v", ran, err)
		}
		accept("unfinished")
		// The files as they are now are the ones a kill leaves: closing the
		// session would settle it first. A save still under way can rename its
		// temporary file while the copy is taken; that copy is taken again.
		killed := t.TempDir()
		for err := os.CopyFS(killed, os.DirFS(running)); err != nil; err = os.CopyFS(killed, os.DirFS(running)) {
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			killed = t.TempDir()
		}
		if err := os.CopyFS(f.spawner.stateDir, os.DirFS(killed)); err != nil {
			t.Fatal(err)
		}
		f.web.cfg.Past.RefreshOne(sess.ID())
		// The first read of a copied session indexes its history.
		testwait.UntilSeen(t, "the stopped session's history is served", func() (bool, string) {
			target, err := f.adapter.ReadTarget(t.Context(), ref, false)
			return err == nil && target.Exists, fmt.Sprintf("target=%+v err=%v", target, err)
		})
		created, err := f.service.Create(t.Context(), schedule.JobInput{
			Name: "Wake", Cron: "* * * * *", Timezone: "UTC", Session: ref, CWD: f.workDir, Prompt: "SCHEDULED", CreatedBy: "user",
		})
		if err != nil {
			t.Fatalf("Create schedule: %v", err)
		}
		return f, clock, created.Definition
	}
	// finishInput lets the started daemon run the input it took over, as a
	// served daemon does by itself.
	finishInput := func(t *testing.T, f *scheduleRPCWebFixture, ref string) {
		t.Helper()
		f.spawner.mu.Lock()
		daemons := slices.Clone(f.spawner.daemons)
		f.spawner.mu.Unlock()
		if len(daemons) != 1 {
			t.Fatalf("started daemons = %d, want the one the turn started", len(daemons))
		}
		daemons[0].signalWake()
		f.waitIdle(t, ref)
	}

	t.Run("scheduled", func(t *testing.T) {
		f, clock, job := setup(t)
		state := func() *schedule.JobState {
			t.Helper()
			st, err := f.web.schedules.store.Load()
			if err != nil || st.Jobs[job.ID] == nil {
				t.Fatalf("job state = %+v (err %v)", st, err)
			}
			return st.Jobs[job.ID]
		}
		clock.Set(clock.Now().Add(time.Minute))
		if err := f.web.schedules.loop.Tick(t.Context()); err != nil {
			t.Fatalf("Tick(dead session): %v", err)
		}
		if js := state(); js.Pending == nil || js.Pending.Reason != schedule.ReasonTargetBusy || js.ActiveRun != nil {
			t.Fatalf("job state = %+v, want the fire waiting for the accepted input", js)
		}
		finishInput(t, f, job.Session)
		if err := f.web.schedules.loop.Tick(t.Context()); err != nil {
			t.Fatalf("Tick(input finished): %v", err)
		}
		js := state()
		if js.Pending != nil || js.ActiveRun == nil || !hasNotice(js.Notices, schedule.NoticeKindDelivered) {
			t.Fatalf("job state = %+v, want the fire delivered", js)
		}
		f.waitTurnSucceeded(t, js.ActiveRun.Ref, js.ActiveRun.SessionID, js.ActiveRun.TurnID)
	})

	t.Run("run now", func(t *testing.T) {
		f, _, job := setup(t)
		if _, err := f.service.RunNow(t.Context(), job.ID); !errors.Is(err, schedule.ErrTargetBusy) {
			t.Fatalf("RunNow(dead session) = %v, want busy while the accepted input runs", err)
		}
		finishInput(t, f, job.Session)
		run, err := f.service.RunNow(t.Context(), job.ID)
		if err != nil {
			t.Fatalf("RunNow(input finished): %v", err)
		}
		f.waitTurnSucceeded(t, run.Ref, run.SessionID, run.TurnID)
	})
}
