package hub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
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
