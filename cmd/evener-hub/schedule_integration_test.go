package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func TestScheduleIntegration_StickyLifecycleOverlapAndBoundedRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	const promptToken = "SCHEDULE-INTEGRATION-STICKY-PROMPT"

	turn1Seen := make(chan struct{}, 1)
	turn2Entered := make(chan struct{}, 1)
	releaseTurn2 := make(chan struct{})
	var releaseTurn2Once sync.Once
	unblockTurn2 := func() {
		releaseTurn2Once.Do(func() { close(releaseTurn2) })
	}
	t.Cleanup(unblockTurn2)

	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			switch callIndex {
			case 0:
				select {
				case turn1Seen <- struct{}{}:
				default:
				}
				return activityRelayTool("communicate", map[string]any{
					"message": "turn 1 done",
					"next":    "send_and_end_turn",
				}), nil
			case 1:
				select {
				case turn2Entered <- struct{}{}:
				default:
				}
				select {
				case <-releaseTurn2:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
				return activityRelayTool("communicate", map[string]any{
					"message": "turn 2 done",
					"next":    "send_and_end_turn",
				}), nil
			default:
				return activityRelayTool("communicate", map[string]any{
					"message": "unexpected extra turn",
					"next":    "send_and_end_turn",
				}), nil
			}
		},
	}

	hubStateRoot, workDir, spawner, web, _, client := newScheduleRPCWebFixture(t, prov)

	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	clock := &scheduleIntegrationClock{now: t0}
	web.schedules.adapter.now = clock.Now

	schedDir := filepath.Join(hubStateRoot, "schedules")
	statePath := filepath.Join(schedDir, "state.json")

	// Create a sticky job through the hub's real schedule.Service with keep_runs = 2.
	keepRuns := 2
	created, err := web.schedules.service.Create(ctx, schedule.JobInput{
		Name:      "Sticky E2E",
		Cron:      "* * * * *",
		Timezone:  "UTC",
		Session:   schedule.SessionSticky,
		Model:     "openai/gpt-5.2",
		CWD:       workDir,
		Prompt:    promptToken,
		KeepRuns:  &keepRuns,
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("service.Create: %v", err)
	}
	if created.Outcome != schedule.CreateOutcomeCreated {
		t.Fatalf("Create outcome = %q, want %q", created.Outcome, schedule.CreateOutcomeCreated)
	}
	jobID := created.Job.Definition.ID
	if !strings.HasPrefix(jobID, "sch_") {
		t.Fatalf("created job ID = %q, want sch_ prefix", jobID)
	}
	if created.Job.Definition.Session != schedule.SessionSticky {
		t.Fatalf("created job Session = %q, want %q", created.Job.Definition.Session, schedule.SessionSticky)
	}
	if created.Job.Definition.KeepRuns != keepRuns {
		t.Fatalf("created job KeepRuns = %d, want %d", created.Job.Definition.KeepRuns, keepRuns)
	}
	if _, err := os.Stat(filepath.Join(schedDir, jobID+".toml")); err != nil {
		t.Fatalf("expected TOML definition file on disk: %v", err)
	}

	// Fire 1 (09:01): creates the sticky target session and runs the prompt as
	// turn 1 inside create — never issuing a second Start.
	t1 := t0.Add(time.Minute)
	clock.Set(t1)
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 1): %v", err)
	}
	select {
	case <-turn1Seen:
	case <-ctx.Done():
		t.Fatal("fire 1 turn did not reach scripted provider")
	}

	// Settle turn 1 within the same minute before the next slot arrives.
	clock.Set(t1.Add(10 * time.Second))
	testwait.Until(t, "fire 1 settles in state.json", func() bool {
		if err := web.schedules.loop.Tick(ctx); err != nil {
			return false
		}
		st, roErr := schedule.LoadState(statePath)
		if roErr != nil {
			return false
		}
		js := st.Jobs[jobID]
		return js != nil && js.ActiveRun == nil && len(js.Runs) == 1
	})

	if reqs := spawner.recordedRequests(); len(reqs) != 1 {
		t.Fatalf("spawn requests after fire 1 = %d, want 1", len(reqs))
	}
	spawner.mu.Lock()
	if len(spawner.daemons) != 1 {
		spawner.mu.Unlock()
		t.Fatalf("spawned daemons after fire 1 = %d, want 1", len(spawner.daemons))
	}
	daemon := spawner.daemons[0]
	spawner.mu.Unlock()

	if got := daemon.startCalls.Load(); got != 1 {
		t.Fatalf("daemon startCalls after fire 1 = %d, want 1 (create must send turn 1 once)", got)
	}
	if got := prov.callCount(); got != 1 {
		t.Fatalf("scripted provider calls after fire 1 = %d, want 1", got)
	}
	if texts := prov.userTexts(); !slices.Contains(texts, promptToken) {
		t.Fatalf("provider user texts = %v, want %q", texts, promptToken)
	}

	st1, roErr := schedule.LoadState(statePath)
	if roErr != nil {
		t.Fatalf("LoadState after fire 1: %v", roErr)
	}
	js1 := st1.Jobs[jobID]
	if js1 == nil {
		t.Fatalf("state.json missing job %q after fire 1", jobID)
	}
	if js1.TargetSession != daemon.ref {
		t.Fatalf("TargetSession = %q, want %q", js1.TargetSession, daemon.ref)
	}
	if !js1.LastSlot.Equal(t1) {
		t.Fatalf("LastSlot = %s, want %s", js1.LastSlot, t1)
	}
	if js1.ActiveRun != nil {
		t.Fatalf("ActiveRun after fire 1 settled = %+v, want nil", js1.ActiveRun)
	}
	if len(js1.Runs) != 1 {
		t.Fatalf("len(Runs) after fire 1 = %d, want 1", len(js1.Runs))
	}
	run1 := js1.Runs[0]
	if run1.Status != schedule.StatusSucceeded || !run1.Slot.Equal(t1) || run1.Manual ||
		run1.Ref != daemon.ref || run1.SessionID != daemon.entry.SessionID || run1.TurnID == "" ||
		run1.Attempt != 1 || run1.TargetRecreated {
		t.Fatalf("fire 1 run record = %+v, want succeeded turn 1 on %s/%s", run1, daemon.ref, daemon.entry.SessionID)
	}

	// Fire 2 (09:02): reuses the same sticky session and blocks mid-turn.
	t2 := t0.Add(2 * time.Minute)
	clock.Set(t2)
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 2): %v", err)
	}
	select {
	case <-turn2Entered:
	case <-ctx.Done():
		t.Fatal("fire 2 turn did not reach scripted provider")
	}

	if reqs := spawner.recordedRequests(); len(reqs) != 1 {
		t.Fatalf("spawn requests after fire 2 = %d, want 1 (sticky job must reuse session)", len(reqs))
	}
	if got := daemon.startCalls.Load(); got != 2 {
		t.Fatalf("daemon startCalls after fire 2 = %d, want 2", got)
	}
	if got := prov.callCount(); got != 2 {
		t.Fatalf("scripted provider calls after fire 2 = %d, want 2", got)
	}

	st2, roErr := schedule.LoadState(statePath)
	if roErr != nil {
		t.Fatalf("LoadState during fire 2: %v", roErr)
	}
	js2 := st2.Jobs[jobID]
	if js2 == nil || js2.ActiveRun == nil {
		t.Fatalf("job state during fire 2 = %+v, want active_run", js2)
	}
	if js2.ActiveRun.Status != schedule.StatusRunning || !js2.ActiveRun.Slot.Equal(t2) ||
		js2.ActiveRun.Ref != daemon.ref || js2.ActiveRun.SessionID != run1.SessionID ||
		js2.ActiveRun.TurnID == "" || js2.ActiveRun.TurnID == run1.TurnID {
		t.Fatalf("fire 2 active_run = %+v, want running new turn in sticky session %s", js2.ActiveRun, run1.SessionID)
	}
	run2ID := js2.ActiveRun.RunID
	run2TurnID := js2.ActiveRun.TurnID

	// Fire 3 (09:03) while turn 2 is still running: records skipped (overlap_skip)
	// and consumes the slot without starting a third turn or disturbing active_run.
	t3 := t0.Add(3 * time.Minute)
	clock.Set(t3)
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 3 overlap): %v", err)
	}

	if reqs := spawner.recordedRequests(); len(reqs) != 1 {
		t.Fatalf("spawn requests after fire 3 = %d, want 1", len(reqs))
	}
	if got := daemon.startCalls.Load(); got != 2 {
		t.Fatalf("daemon startCalls after fire 3 = %d, want 2 (overlap must not dispatch)", got)
	}
	if got := prov.callCount(); got != 2 {
		t.Fatalf("scripted provider calls after fire 3 = %d, want 2", got)
	}

	st3, roErr := schedule.LoadState(statePath)
	if roErr != nil {
		t.Fatalf("LoadState after fire 3 overlap: %v", roErr)
	}
	js3 := st3.Jobs[jobID]
	if js3 == nil {
		t.Fatalf("state.json missing job %q after fire 3", jobID)
	}
	if !js3.LastSlot.Equal(t3) {
		t.Fatalf("LastSlot after overlap = %s, want %s", js3.LastSlot, t3)
	}
	if js3.ActiveRun == nil || js3.ActiveRun.RunID != run2ID || js3.ActiveRun.Status != schedule.StatusRunning {
		t.Fatalf("ActiveRun after overlap = %+v, want running %q untouched", js3.ActiveRun, run2ID)
	}
	if len(js3.Runs) != 2 {
		t.Fatalf("len(Runs) after overlap = %d, want 2 ([skipped, run1])", len(js3.Runs))
	}
	run3Skipped := js3.Runs[0]
	if run3Skipped.Status != schedule.StatusSkipped || run3Skipped.Reason != schedule.ReasonOverlapSkip || !run3Skipped.Slot.Equal(t3) {
		t.Fatalf("overlap run record = %+v, want skipped/%s at %s", run3Skipped, schedule.ReasonOverlapSkip, t3)
	}
	if js3.Runs[1].RunID != run1.RunID {
		t.Fatalf("Runs[1] after overlap = %+v, want run1 %q", js3.Runs[1], run1.RunID)
	}

	// Finish turn 2 and settle: 3 terminal runs occurred (run1, skipped, run2),
	// so state.json must bound runs to keep_runs = 2 ([run2, skipped]) and drop run1.
	unblockTurn2()
	clock.Set(t3.Add(10 * time.Second))
	testwait.Until(t, "fire 2 settles and state.json trims runs", func() bool {
		if err := web.schedules.loop.Tick(ctx); err != nil {
			return false
		}
		st, roErr := schedule.LoadState(statePath)
		if roErr != nil {
			return false
		}
		js := st.Jobs[jobID]
		return js != nil && js.ActiveRun == nil
	})

	// Verify the persisted state.json file bytes directly on disk.
	rawStateBytes, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", statePath, err)
	}
	var rawState struct {
		Version int `json:"version"`
		Jobs    map[string]struct {
			LastSlot      string          `json:"last_slot"`
			FailStreak    int             `json:"fail_streak"`
			TargetSession string          `json:"target_session"`
			ActiveRun     json.RawMessage `json:"active_run"`
			Runs          []struct {
				RunID     string `json:"run_id"`
				Slot      string `json:"slot"`
				Status    string `json:"status"`
				Reason    string `json:"reason"`
				Ref       string `json:"ref"`
				SessionID string `json:"session_id"`
				TurnID    string `json:"turn_id"`
			} `json:"runs"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(rawStateBytes, &rawState); err != nil {
		t.Fatalf("json.Unmarshal(state.json): %v", err)
	}
	if rawState.Version != schedule.StateVersion {
		t.Fatalf("state.json version = %d, want %d", rawState.Version, schedule.StateVersion)
	}
	rawJob, ok := rawState.Jobs[jobID]
	if !ok {
		t.Fatalf("state.json missing job %q", jobID)
	}
	if rawJob.TargetSession != daemon.ref {
		t.Fatalf("state.json target_session = %q, want %q", rawJob.TargetSession, daemon.ref)
	}
	if rawJob.LastSlot != t3.Format(time.RFC3339) {
		t.Fatalf("state.json last_slot = %q, want %q", rawJob.LastSlot, t3.Format(time.RFC3339))
	}
	if rawJob.FailStreak != 0 {
		t.Fatalf("state.json fail_streak = %d, want 0", rawJob.FailStreak)
	}
	if string(rawJob.ActiveRun) != "null" {
		t.Fatalf("state.json active_run = %s, want null", string(rawJob.ActiveRun))
	}
	if len(rawJob.Runs) != keepRuns {
		t.Fatalf("state.json len(runs) = %d, want %d (bounded by keep_runs): %+v", len(rawJob.Runs), keepRuns, rawJob.Runs)
	}
	if rawJob.Runs[0].RunID != run2ID || rawJob.Runs[0].Status != schedule.StatusSucceeded ||
		rawJob.Runs[0].Slot != t2.Format(time.RFC3339) || rawJob.Runs[0].Ref != daemon.ref ||
		rawJob.Runs[0].SessionID != run1.SessionID || rawJob.Runs[0].TurnID != run2TurnID {
		t.Fatalf("state.json runs[0] = %+v, want settled run2 (%s/%s)", rawJob.Runs[0], run2ID, run2TurnID)
	}
	if rawJob.Runs[1].RunID != run3Skipped.RunID || rawJob.Runs[1].Status != schedule.StatusSkipped ||
		rawJob.Runs[1].Reason != schedule.ReasonOverlapSkip || rawJob.Runs[1].Slot != t3.Format(time.RFC3339) {
		t.Fatalf("state.json runs[1] = %+v, want skipped run3 (%s)", rawJob.Runs[1], run3Skipped.RunID)
	}

	// Verify the hub RPC surface and sticky target thread agree with state.json.
	var listResp appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listResp); err != nil {
		t.Fatalf("evener/hub/schedule/list: %v", err)
	}
	if len(listResp.Jobs) != 1 || listResp.Jobs[0].ID != jobID ||
		listResp.Jobs[0].TargetSession != daemon.ref || listResp.Jobs[0].ActiveRun != nil ||
		listResp.Jobs[0].LastRun == nil || listResp.Jobs[0].LastRun.RunID != run2ID ||
		listResp.Jobs[0].LastRun.Status != schedule.StatusSucceeded {
		t.Fatalf("schedule/list = %+v, want job %s settled on %s", listResp.Jobs, jobID, run2ID)
	}

	var runsResp appwire.ScheduleRunsResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: jobID, Limit: 10}, &runsResp); err != nil {
		t.Fatalf("evener/hub/schedule/runs: %v", err)
	}
	if len(runsResp.Runs) != keepRuns || runsResp.Runs[0].RunID != run2ID || runsResp.Runs[1].RunID != run3Skipped.RunID {
		t.Fatalf("schedule/runs = %+v, want bounded [%s, %s]", runsResp.Runs, run2ID, run3Skipped.RunID)
	}

	var threadResp appwire.ThreadReadResponse
	if err := client.Request(ctx, appwire.MethodThreadRead, appwire.ThreadReadParams{
		Ref:          daemon.ref,
		IncludeTurns: true,
	}, &threadResp); err != nil {
		t.Fatalf("thread/read(%s): %v", daemon.ref, err)
	}
	completedTurnIDs := make(map[string]string, len(threadResp.Thread.Turns))
	for _, tr := range threadResp.Thread.Turns {
		completedTurnIDs[tr.ID] = tr.Status
	}
	if completedTurnIDs[run1.TurnID] != appwire.TurnStatusCompleted || completedTurnIDs[run2TurnID] != appwire.TurnStatusCompleted {
		t.Fatalf("sticky session turns = %v, want both %q and %q completed", completedTurnIDs, run1.TurnID, run2TurnID)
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
			return activityRelayTool("communicate", map[string]any{
				"message": "restart-reconcile ok",
				"next":    "send_and_end_turn",
			}), nil
		},
	}

	hubStateRoot, workDir, spawner, web, _, _ := newScheduleRPCWebFixture(t, prov)
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	clock := &scheduleIntegrationClock{now: t0}
	web.schedules.adapter.now = clock.Now

	created, err := web.schedules.service.Create(ctx, schedule.JobInput{
		Name:      "Restart Reconcile",
		Cron:      "0 * * * *",
		Timezone:  "UTC",
		Session:   schedule.SessionSticky,
		Model:     "openai/gpt-5.2",
		CWD:       workDir,
		Prompt:    "RESTART-RECONCILE-PROMPT",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Job.Definition.ID

	// Fire 1 at 11:00: turn stays running while we tear down and recreate hubSchedules.
	clock.Set(t0.Add(time.Hour))
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire): %v", err)
	}
	select {
	case <-turnStarted:
	case <-ctx.Done():
		t.Fatal("scheduled turn did not reach provider")
	}

	// Simulate hub restart #1 while the turn is still live on the surviving daemon:
	// a fresh hubSchedules stack over the same hubStateRoot must keep ActiveRun running.
	restarted1 := newHubSchedules(web.cfg, web.sources, web.schedules.adapter.relays, web.schedules.operations, nil)
	restarted1.adapter.now = clock.Now
	if err := restarted1.loop.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile(while running): %v", err)
	}
	st1, err := restarted1.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after restart 1): %v", err)
	}
	if js := st1.Jobs[jobID]; js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusRunning {
		t.Fatalf("state after restart while running = %+v, want ActiveRun StatusRunning", js)
	}
	runID := st1.Jobs[jobID].ActiveRun.RunID
	targetSessionID := st1.Jobs[jobID].ActiveRun.SessionID
	targetRef := st1.Jobs[jobID].ActiveRun.Ref
	runTurnID := st1.Jobs[jobID].ActiveRun.TurnID

	// Complete the turn while the hub is "down", then simulate hub restart #2:
	// Reconcile must observe the completed turn and settle it as StatusSucceeded.
	unblockTurn()
	testwait.Until(t, "turn finishes on surviving daemon", func() bool {
		rs, pollErr := restarted1.adapter.PollTurn(ctx, targetRef, targetSessionID, runTurnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
	_ = spawner

	clock.Set(t0.Add(time.Hour + 5*time.Second))
	restarted2 := newHubSchedules(web.cfg, web.sources, web.schedules.adapter.relays, web.schedules.operations, nil)
	restarted2.adapter.now = clock.Now
	if err := restarted2.loop.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile(after completion): %v", err)
	}
	st2, err := restarted2.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after restart 2): %v", err)
	}
	js2 := st2.Jobs[jobID]
	if js2 == nil || js2.ActiveRun != nil || len(js2.Runs) != 1 || js2.Runs[0].RunID != runID || js2.Runs[0].Status != schedule.StatusSucceeded {
		t.Fatalf("state after restart 2 = %+v, want settled StatusSucceeded for %s (dir=%s)", js2, runID, hubStateRoot)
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
			return activityRelayTool("communicate", map[string]any{
				"message": "remote hub ok",
				"next":    "send_and_end_turn",
			}), nil
		},
	}

	_, peerWorkDir, peerSpawner, peerWeb, dialPeer, _ := newScheduleRPCWebFixture(t, peerProv)
	peerLocks := hubcore.NewResumeLocks()
	peerWeb.cfg.ResumeLocks = peerLocks
	peerWeb.schedules.operations.cfg = peerWeb.cfg
	peerDaemon := newScheduleTestDaemon(t, peerSpawner.stateDir, peerWorkDir, false, peerProv)
	peerSpawner.addExistingDaemon(peerDaemon)
	peerSessID := peerDaemon.entry.SessionID

	peerClient := dialPeer()
	defer func() { _ = peerClient.Close() }()

	// Controller hub connects to peer hub over a real RemoteHubSource.
	_, ctrlWorkDir, _, ctrlWeb, _, _ := newScheduleRPCWebFixture(t, nil)
	remoteSrc := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) {
		return peerClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	ctrlWeb.sources.Add(remoteSrc)
	ctrlWeb.schedules.operations.sources = ctrlWeb.sources
	ctrlWeb.schedules.adapter.sources = ctrlWeb.sources

	t0 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	clock := &scheduleIntegrationClock{now: t0}
	ctrlWeb.schedules.adapter.now = clock.Now

	remoteRef := "peer:" + peerSessID
	created, err := ctrlWeb.schedules.service.Create(ctx, schedule.JobInput{
		Name:      "Remote Peer Job",
		Cron:      "* * * * *",
		Timezone:  "UTC",
		Session:   remoteRef,
		CWD:       ctrlWorkDir,
		Prompt:    "REMOTE-INTEGRATION-PROMPT",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create(remote): %v", err)
	}
	jobID := created.Job.Definition.ID

	// 1. Healthy idle remote target: dispatches turn 1 over RemoteHubSource and settles succeeded.
	clock.Set(t0.Add(time.Minute))
	if err := ctrlWeb.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote fire 1): %v", err)
	}
	testwait.Until(t, "remote turn 1 completes on peer daemon", func() bool {
		stNow, _ := ctrlWeb.schedules.store.Load()
		if js := stNow.Jobs[jobID]; js != nil && js.ActiveRun != nil {
			rs, pollErr := ctrlWeb.schedules.adapter.PollTurn(ctx, remoteRef, js.ActiveRun.SessionID, js.ActiveRun.TurnID)
			return pollErr == nil && rs.Status == schedule.StatusSucceeded
		}
		return false
	})
	clock.Set(t0.Add(time.Minute + 5*time.Second))
	if err := ctrlWeb.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote settle 1): %v", err)
	}
	st, _ := ctrlWeb.schedules.store.Load()
	if js := st.Jobs[jobID]; js == nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != schedule.StatusSucceeded {
		t.Fatalf("state after remote fire 1 = %+v, want settled StatusSucceeded", js)
	}

	// 2. Peer session raises ask_user (callIndex 1): controller must refuse with
	//    ErrTargetBusy / StatusPending without answering the pending question.
	if _, err := peerWeb.schedules.operations.Start(ctx, appwire.TurnStartParams{
		Ref:                peerDaemon.ref,
		ExpectedInstanceID: peerSessID,
		ClientMutationID:   "mut-trigger-remote-ask",
		Input:              []appwire.InputItem{{Type: "text", Text: "ask user now"}},
	}); err != nil {
		t.Fatalf("start ask turn on peer: %v", err)
	}
	testwait.Until(t, "peer daemon parks on ask_user", func() bool {
		return peerDaemon.currentSession().HasPendingAsk()
	})

	clock.Set(t0.Add(2 * time.Minute))
	if err := ctrlWeb.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(remote busy ask): %v", err)
	}
	if !peerDaemon.currentSession().HasPendingAsk() {
		t.Fatal("scheduled remote fire answered peer's pending ask_user")
	}
	if got := peerProv.callCount(); got != 2 {
		t.Fatalf("peer provider calls = %d, want 2", got)
	}
	st, _ = ctrlWeb.schedules.store.Load()
	if js := st.Jobs[jobID]; js == nil || js.ActiveRun == nil || js.ActiveRun.Status != schedule.StatusPending {
		t.Fatalf("state while peer rests on ask_user = %+v, want StatusPending", js)
	}

	// 3. Stop peer daemon cleanly (cold/archived remote session, NO Force-Stop fence yet):
	//    controller ReadTarget must succeed with Exists=true, Busy=false so cold-resume works.
	peerSpawner.stopDaemon(peerSessID)
	peerWeb.cfg.Past.RefreshOne(peerSessID)
	coldTarget, err := ctrlWeb.schedules.adapter.ReadTarget(ctx, remoteRef)
	if err != nil || !coldTarget.Exists || coldTarget.Busy {
		t.Fatalf("ReadTarget(cold archived remote session) = (%+v, %v), want Exists=true, Busy=false, nil err", coldTarget, err)
	}

	// 4. Place a Force-Stop ResumeRequired fence on peerWeb:
	//    controller StartTurn (RequireIdle: true) must refuse with ErrLaunchRejected
	//    and leave peer's ResumeRequired fence intact.
	finishStop := peerLocks.BeginForceStop([]string{peerSessID})
	if _, err := peerLocks.PersistForceStop([]string{peerSessID}, peerSessID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	if err := peerLocks.ConfirmForceStop(peerSessID); err != nil {
		t.Fatal(err)
	}
	finishStop.Finish(true)
	if _, err := ctrlWeb.schedules.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                remoteRef,
		ExpectedInstanceID: peerSessID,
		ClientMutationID:   "mut-remote-force-stop-integration",
		Input:              "MUST-NOT-CLEAR-PEER-FENCE",
	}); !errors.Is(err, schedule.ErrLaunchRejected) {
		t.Fatalf("StartTurn(remote Force-Stop) = %v, want ErrLaunchRejected", err)
	}
	if !peerLocks.RecoveryState(peerSessID).ResumeRequired {
		t.Fatal("peer Force-Stop ResumeRequired fence was cleared by controller StartTurn")
	}
}

func TestScheduleIntegration_StickyMaxRunTimeoutDoesNotWedgeNextFire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	turn1Entered := make(chan struct{}, 1)
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			if callIndex == 0 {
				select {
				case turn1Entered <- struct{}{}:
				default:
				}
				<-callCtx.Done()
				return llm.Response{}, callCtx.Err()
			}
			return activityRelayTool("communicate", map[string]any{
				"message": "turn after timeout succeeded",
				"next":    "send_and_end_turn",
			}), nil
		},
	}

	_, workDir, _, web, _, _ := newScheduleRPCWebFixture(t, prov)

	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	clock := &scheduleIntegrationClock{now: t0}
	web.schedules.adapter.now = clock.Now

	created, err := web.schedules.service.Create(ctx, schedule.JobInput{
		Name:      "Sticky Timeout Recovery",
		Cron:      "*/5 * * * *",
		Timezone:  "UTC",
		Session:   schedule.SessionSticky,
		Model:     "openai/gpt-5.2",
		CWD:       workDir,
		Prompt:    "TIMED-RUN-PROMPT",
		MaxRun:    "1m",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("service.Create: %v", err)
	}
	jobID := created.Job.Definition.ID

	// Fire 1 starts the sticky session at 09:05 and blocks until max_run interrupts it.
	clock.Set(t0.Add(5 * time.Minute))
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 1): %v", err)
	}
	select {
	case <-turn1Entered:
	case <-ctx.Done():
		t.Fatal("timed out waiting for turn 1 to enter provider")
	}

	// Exceed max_run at 09:06:05 so the loop interrupts turn 1 (which sets QueueHeld=true on empty queue).
	clock.Set(t0.Add(6*time.Minute + 5*time.Second))
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(max_run interrupt): %v", err)
	}
	testwait.Until(t, "turn 1 settles after max_run interrupt", func() bool {
		if err := web.schedules.loop.Tick(ctx); err != nil {
			return false
		}
		st, err := web.schedules.store.Load()
		if err != nil {
			return false
		}
		js := st.Jobs[jobID]
		return js != nil && js.ActiveRun == nil && len(js.Runs) == 1 && js.Runs[0].Status == schedule.StatusInterrupted
	})
	st, err := web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after timeout): %v", err)
	}
	stickyRef := st.Jobs[jobID].TargetSession
	if stickyRef == "" {
		t.Fatal("expected TargetSession to be persisted after fire 1")
	}

	// Fire 2 at 09:10 MUST succeed on the same sticky session rather than
	// permanently wedging in StatusPending behind QueueHeld=true.
	clock.Set(t0.Add(10 * time.Minute))
	if err := web.schedules.loop.Tick(ctx); err != nil {
		t.Fatalf("Tick(fire 2): %v", err)
	}
	testwait.Until(t, "fire 2 settles succeeded on the same sticky session", func() bool {
		if err := web.schedules.loop.Tick(ctx); err != nil {
			return false
		}
		stNow, err := web.schedules.store.Load()
		if err != nil {
			return false
		}
		js := stNow.Jobs[jobID]
		return js != nil && js.ActiveRun == nil && len(js.Runs) == 2 && js.Runs[0].Status == schedule.StatusSucceeded
	})
	st, err = web.schedules.store.Load()
	if err != nil {
		t.Fatalf("store.Load(after fire 2): %v", err)
	}
	if st.Jobs[jobID].TargetSession != stickyRef {
		t.Fatalf("TargetSession = %q, want %q (same sticky session reused)", st.Jobs[jobID].TargetSession, stickyRef)
	}
}
