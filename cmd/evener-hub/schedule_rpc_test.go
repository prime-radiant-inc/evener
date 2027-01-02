package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

func TestRoutes_ListRunsSetEnabledRunNowDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	turnEntered := make(chan struct{}, 4)
	releaseTurn := make(chan struct{})
	holdSecondTurn := make(chan struct{}, 1)
	prov := &scheduleScriptedProvider{
		handler: func(callCtx context.Context, callIndex int, _ llm.Request) (llm.Response, error) {
			select {
			case turnEntered <- struct{}{}:
			default:
			}
			if callIndex > 0 {
				select {
				case <-holdSecondTurn:
				case <-callCtx.Done():
					return llm.Response{}, callCtx.Err()
				}
			}
			select {
			case <-releaseTurn:
			case <-callCtx.Done():
				return llm.Response{}, callCtx.Err()
			}
			return activityRelayTool("communicate", map[string]any{"content": "manual run ok", "next": "send_and_end_turn"}), nil
		},
	}

	f := newScheduleRPCWebFixture(t, prov)
	client := f.client
	// One valid hand-authored TOML (with a comment so set_enabled can prove
	// comment preservation) and one broken TOML to verify Warnings.
	validPath := filepath.Join(f.schedDir(), "morning.toml")
	f.writeJob(t, "morning", fmt.Sprintf(`# Keep this hand-authored comment intact.
name = "Morning Review"
enabled = true
cron = "30 8 * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = %q
prompt = "ROUTE-RUN-NOW-TOKEN"
`, f.workDir))
	f.writeJob(t, "broken", "cron = \"not a cron\"\n")

	var listResp appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listResp); err != nil {
		t.Fatalf("schedule/list: %v", err)
	}
	if listResp.SchedulesDir != f.schedDir() || len(listResp.Jobs) != 1 || listResp.Jobs[0].ID != "morning" ||
		!listResp.Jobs[0].Enabled || len(listResp.Jobs[0].NextOccurrences) != 3 || len(listResp.Warnings) == 0 {
		t.Fatalf("list = %+v, want 1 enabled job 'morning', 3 nextOccurrences, and a broken-file warning", listResp)
	}

	var runNowResp appwire.ScheduleRunNowResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "morning"}, &runNowResp); err != nil {
		t.Fatalf("schedule/run_now: %v", err)
	}
	if !runNowResp.Run.Manual || runNowResp.Run.Status != schedule.StatusRunning || runNowResp.Run.TurnID == "" {
		t.Fatalf("run_now response = %+v, want manual running run with turnId", runNowResp)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("manual run turn did not reach provider")
	}

	// A second run_now while active_run is live must be refused with active_run.
	var conflictResp appwire.ScheduleRunNowResponse
	err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "morning"}, &conflictResp)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("second run_now err = %T (%v), want WireError", err, err)
	}
	if data, ok := appwire.DecodedErrorData(wireErr.Data); wireErr.Code != appwire.CodeConflict || !ok || data.Cause != "active_run" {
		t.Fatalf("second run_now wire error = code %d data %+v, want CodeConflict with cause %q", wireErr.Code, data, "active_run")
	}

	close(releaseTurn)
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "manual run settles to succeeded", func() bool {
		if err := f.web.schedules.loop.Tick(waitCtx); err != nil {
			return false
		}
		var runsResp appwire.ScheduleRunsResponse
		if err := client.Request(waitCtx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "morning", Limit: 10}, &runsResp); err != nil {
			return false
		}
		return len(runsResp.Runs) == 1 && runsResp.Runs[0].Status == schedule.StatusSucceeded
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()

	var runsPage appwire.ScheduleRunsResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "morning", Limit: 1, Offset: 0}, &runsPage); err != nil {
		t.Fatalf("schedule/runs: %v", err)
	}
	if len(runsPage.Runs) != 1 || runsPage.Runs[0].RunID != runNowResp.Run.RunID {
		t.Fatalf("runs page = %+v, want run %q", runsPage.Runs, runNowResp.Run.RunID)
	}
	var emptyPage appwire.ScheduleRunsResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "morning", Limit: 1, Offset: 1}, &emptyPage); err != nil {
		t.Fatalf("schedule/runs offset=1: %v", err)
	}
	if len(emptyPage.Runs) != 0 {
		t.Fatalf("runs offset=1 = %+v, want empty", emptyPage.Runs)
	}

	var empty appwire.EmptyResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "morning", Enabled: false}, &empty); err != nil {
		t.Fatalf("schedule/set_enabled(false): %v", err)
	}
	rawAfterDisable, err := os.ReadFile(validPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawAfterDisable), "enabled = false") {
		t.Fatalf("TOML after disable = %q, want enabled = false", string(rawAfterDisable))
	}
	var listAfterDisable appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listAfterDisable); err != nil {
		t.Fatalf("schedule/list after disable: %v", err)
	}
	if len(listAfterDisable.Jobs) != 1 || listAfterDisable.Jobs[0].Enabled {
		t.Fatalf("job after disable = %+v, want Enabled=false", listAfterDisable.Jobs)
	}
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "morning", Enabled: true}, &empty); err != nil {
		t.Fatalf("schedule/set_enabled(true): %v", err)
	}
	var listAfterEnable appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listAfterEnable); err != nil {
		t.Fatalf("schedule/list after enable: %v", err)
	}
	if len(listAfterEnable.Jobs) != 1 || !listAfterEnable.Jobs[0].Enabled {
		t.Fatalf("job after enable = %+v, want Enabled=true", listAfterEnable.Jobs)
	}

	// delete removes the definition file and cancels a live run.
	f.waitIdle(t, runNowResp.Run.Ref)
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()
	var liveRunResp appwire.ScheduleRunNowResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "morning"}, &liveRunResp); err != nil {
		t.Fatalf("schedule/run_now(second): %v", err)
	}
	select {
	case <-turnEntered:
	case <-ctx.Done():
		t.Fatal("second manual run did not reach provider")
	}
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleDelete, appwire.ScheduleDeleteParams{ID: "morning"}, &empty); err != nil {
		t.Fatalf("schedule/delete: %v", err)
	}
	if _, statErr := os.Stat(validPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stat(%q) after delete = %v, want ENOENT", validPath, statErr)
	}
	var listAfterDelete appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listAfterDelete); err != nil {
		t.Fatalf("schedule/list after delete: %v", err)
	}
	if len(listAfterDelete.Jobs) != 0 {
		t.Fatalf("list after delete = %+v, want 0 jobs", listAfterDelete.Jobs)
	}
	var runsAfterDelete appwire.ScheduleRunsResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "morning", Limit: 5}, &runsAfterDelete); err == nil {
		t.Fatalf("schedule/runs after delete = %+v, want not-found error after state removal", runsAfterDelete)
	}
	close(holdSecondTurn)
}

func TestLoop_WiredAtBootAndStoppedAtShutdown(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	schedDir := filepath.Join(cfg.HubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	slot := time.Date(2026, 12, 7, 6, 0, 0, 0, time.UTC)
	workDir := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jobTOML := fmt.Sprintf(`
name = "Boot Reconcile"
enabled = false
cron = "0 6 * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = %q
prompt = "reconcile test"
created_at = "2026-12-07T05:00:00Z"
`, workDir)
	if err := os.WriteFile(filepath.Join(schedDir, "bootjob.toml"), []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	// A claimed run whose target daemon no longer exists must be reconciled to
	// interrupted on the loop's first tick at boot.
	stateStore := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	if err := stateStore.Save(schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"bootjob": {
				LastSlot: slot,
				ActiveRun: &schedule.Run{
					RunID:     "run_boot_1",
					Slot:      slot,
					StartedAt: slot,
					Status:    schedule.StatusRunning,
					Ref:       "local:boot-sess-1",
					SessionID: "boot-sess-1",
					TurnID:    "turn_boot_1",
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	deps.serve = func(ctx context.Context, _ hubHTTPServer) error {
		testwait.Until(t, "boot schedule loop reconciles claimed run", func() bool {
			st, roErr := stateStore.Load()
			if roErr != nil {
				return false
			}
			js := st.Jobs["bootjob"]
			return js != nil && js.ActiveRun == nil && len(js.Runs) == 1 && js.Runs[0].Status == schedule.StatusInterrupted
		})
		return nil
	}

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v (stderr=%s)", err, stderr.String())
	}
}

func TestRoutes_RunNowStartTurnBusyRacePreservesTargetBusyCause(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	f := newScheduleRPCWebFixture(t, nil)

	// Build a real daemon that reports idle on ReadThread, then races into
	// Conflict("turn is already active") when StartTurn arrives.
	const targetRef = "local:race-target"
	const instID = "race-inst"
	raceDaemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "schedule-test-token"})
	identity, err := daemonserver.PrepareAppIdentityForRef("local", instID, targetRef, "")
	if err != nil {
		t.Fatal(err)
	}
	raceDaemon.ReplaceAppIdentity(identity, nil)
	raceDaemon.SetState("idle")
	raceDaemon.SetRetrySafeTurnFunctions(daemonserver.RetrySafeTurnFunctions{
		Start: func(_ appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			return appwire.TurnStartResponse{}, appwire.Conflict("turn is already active")
		},
	})
	raceHTTP := httptest.NewServer(http.HandlerFunc(raceDaemon.AppServer().ServeWebSocket))
	t.Cleanup(func() {
		raceDaemon.Close()
		raceHTTP.CloseClientConnections()
		raceHTTP.Close()
	})
	raceSrc := appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: rendezvous.Entry{
			Protocol: appwire.ProtocolVersion, Endpoint: raceHTTP.URL, SourceID: appwire.LocalSourceID,
			ThreadID: instID, SessionID: instID, WorkspaceRef: targetRef, InstanceID: instID,
			HubToken: "schedule-test-token",
		}, SessionID: instID}}
	}, raceHTTP.Client())
	f.web.sources.Add(raceSrc)

	f.writeJob(t, "racejob", fmt.Sprintf(`
name = "Race Job"
cron = "0 9 * * *"
timezone = "UTC"
session = %q
prompt = "RACE-TOKEN"
`, targetRef))

	var resp appwire.ScheduleRunNowResponse
	err = f.client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "racejob"}, &resp)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("run_now race err = %T (%v), want WireError", err, err)
	}
	if data, ok := appwire.DecodedErrorData(wireErr.Data); wireErr.Code != appwire.CodeConflict || !ok || data.Cause != schedule.ReasonTargetBusy {
		t.Fatalf("run_now race wire error = code %d data %+v, want CodeConflict with cause %q", wireErr.Code, data, schedule.ReasonTargetBusy)
	}
}

func TestRoutes_SurfacesWarningsAndMapsBrokenState(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	f := newScheduleRPCWebFixture(t, nil)
	f.writeJob(t, "broken", "cron = \"bad\"\n")
	if err := os.WriteFile(filepath.Join(f.schedDir(), "state.json"), []byte(`{"version": 99, "jobs": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	views, warnings, err := f.service.ListWithWarnings(ctx)
	if err != nil {
		t.Fatalf("ListWithWarnings: %v", err)
	}
	if len(views) != 0 || len(warnings) != 2 {
		t.Fatalf("ListWithWarnings = (%d views, %v warnings), want 0 views and 2 warnings (broken file + read-only state)", len(views), warnings)
	}

	var runResp appwire.ScheduleRunNowResponse
	var wireErr appwire.WireError
	err = f.client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "broken"}, &runResp)
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("run_now(broken) err = %v, want CodeInvalidParams", err)
	}
	err = f.client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "broken", Enabled: true}, &appwire.EmptyResponse{})
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("set_enabled(true, broken) err = %v, want CodeInvalidParams", err)
	}

	if err := os.WriteFile(filepath.Join(f.schedDir(), "state.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	var runsResp appwire.ScheduleRunsResponse
	err = f.client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "broken", Limit: 20}, &runsResp)
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
		t.Fatalf("schedule/runs on corrupt state err = %v (resp=%+v), want CodeUnavailable", err, runsResp)
	}
}

func TestScheduleWireError(t *testing.T) {
	// Depending on where the rejection originates, a launch refusal surfaces
	// either as an explicit WireError or as a bare ErrLaunchRejected.
	bareLaunch := fmt.Errorf("%w: target session requires explicit user resume", schedule.ErrLaunchRejected)
	var wire appwire.WireError
	if got := scheduleWireError(bareLaunch); !errors.As(got, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("scheduleWireError(bare ErrLaunchRejected) = %v, want CodeUnavailable", got)
	}
	innerLaunch := fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, appwire.InvalidParams("unknown model"))
	wire = appwire.WireError{}
	if got := scheduleWireError(innerLaunch); !errors.As(got, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("scheduleWireError(wrapped ErrLaunchRejected) = %v, want preserved CodeInvalidParams", got)
	}

	// Interrupt-pending conflicts surface CodeConflict with Cause: target_busy.
	intPending := classifyScheduleTurnError(appwire.TargetBusy("turn interrupt is pending"))
	wire = appwire.WireError{}
	if got := scheduleWireError(intPending); !errors.As(got, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("scheduleWireError(interrupt-pending) = %v, want CodeConflict", got)
	}
	if data, ok := appwire.DecodedErrorData(wire.Data); !ok || data.Cause != schedule.ReasonTargetBusy {
		t.Fatalf("scheduleWireError(interrupt-pending) data = %+v (ok=%v), want Cause=%q", data, ok, schedule.ReasonTargetBusy)
	}
}

func TestScheduleUpdatedBroadcastOnMutations(t *testing.T) {
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()

	f := newScheduleRPCWebFixture(t, nil)
	observer := f.dial()
	defer func() { _ = observer.Close() }()

	waitForUpdate := func() {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case n := <-observer.Notifications():
				if n.Method == appwire.NotifyEvenerHubScheduleUpdated {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s broadcast", appwire.NotifyEvenerHubScheduleUpdated)
			}
		}
	}

	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Broadcast Test", Cron: "0 9 * * *", Timezone: "UTC",
		Model: "anthropic/claude-sonnet-4-6", CWD: f.workDir, Prompt: "ping",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Definition.ID
	waitForUpdate()
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()

	if err := f.client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: jobID, Enabled: false}, &appwire.EmptyResponse{}); err != nil {
		t.Fatalf("set_enabled: %v", err)
	}
	waitForUpdate()
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()

	if err := f.client.Request(ctx, appwire.MethodEvenerHubScheduleDelete, appwire.ScheduleDeleteParams{ID: jobID}, &appwire.EmptyResponse{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	waitForUpdate()
}

func TestScheduleRunNowDoesNotSubscribeCallerConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	f := newScheduleRPCWebFixture(t, nil)
	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "No Sub Leak", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionSticky,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "run now without subscribing browser",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Definition.ID

	// Fire 1 creates the sticky session through the caller's WebSocket.
	var resp1 appwire.ScheduleRunNowResponse
	if err := f.client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: jobID}, &resp1); err != nil {
		t.Fatalf("run_now (create): %v", err)
	}
	if resp1.Run.Ref == "" {
		t.Fatal("expected non-empty Run.Ref from create run_now")
	}
	if got := f.web.appRPC.SubscriberCount(resp1.Run.Ref); got != 0 {
		t.Fatalf("SubscriberCount(%q) after create run_now = %d, want 0", resp1.Run.Ref, got)
	}

	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "fire 1 settles and target becomes idle", func() bool {
		_ = f.web.schedules.loop.Tick(waitCtx)
		st, err := f.web.schedules.store.Load()
		if err != nil || st.Jobs[jobID] == nil || st.Jobs[jobID].ActiveRun != nil {
			return false
		}
		target, err := f.web.schedules.adapter.ReadTarget(waitCtx, resp1.Run.Ref, false)
		return err == nil && target.Exists && !target.Busy
	})
	cancel()
	ctx, cancel = scheduleBoundedContext(t)
	defer cancel()

	// Fire 2 starts a turn on the existing sticky session.
	var resp2 appwire.ScheduleRunNowResponse
	if err := f.client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: jobID}, &resp2); err != nil {
		t.Fatalf("run_now (start turn): %v", err)
	}
	if got := f.web.appRPC.SubscriberCount(resp1.Run.Ref); got != 0 {
		t.Fatalf("SubscriberCount(%q) after start_turn run_now = %d, want 0", resp1.Run.Ref, got)
	}
}

func TestScheduleRPCRefusesBridgeOrigin(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	f := newScheduleRPCWebFixture(t, nil)
	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Bridge Guard Target", Cron: "0 9 * * *", Timezone: "UTC",
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "guarded",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Definition.ID
	bridgeCtx := withHostRoutingOrigin(ctx, hostRoutingOriginBridge)

	methods := []struct {
		method string
		params any
	}{
		{appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}},
		{appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: jobID}},
		{appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: jobID, Enabled: false}},
		{appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: jobID}},
		{appwire.MethodEvenerHubScheduleDelete, appwire.ScheduleDeleteParams{ID: jobID}},
	}
	for _, tc := range methods {
		t.Run(tc.method, func(t *testing.T) {
			raw, err := json.Marshal(tc.params)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			_, callErr := f.web.appRPC.Router().Dispatch(bridgeCtx, appwire.Request{
				ID: appwire.NewIntID(1), Method: tc.method, Params: raw,
			})
			var wire appwire.WireError
			if !errors.As(callErr, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("Dispatch(%s, bridge) = %v, want CodeInvalidParams", tc.method, callErr)
			}
		})
	}
	// Confirm bridge calls did not disable or delete the job.
	listed, _, err := f.service.ListWithWarnings(ctx)
	if err != nil || len(listed) != 1 || !listed[0].Definition.Enabled {
		t.Fatalf("job mutated by bridge calls: listed=%+v err=%v", listed, err)
	}
}

func TestScheduleProjectManagerUsesCurrentProjectOnSharedService(t *testing.T) {
	f := newScheduleRPCWebFixture(t, nil)
	owner := f.web.schedules.operations
	source := managerProjectFixture(t, owner)
	project := resolvedProject(t, f.workDir)
	source.mu.Lock()
	source.inputs.Tree.Projects[0].Key = project.ID
	source.inputs.SessionProjects["manager"] = project
	source.inputs.SessionProjects["shared"] = project
	source.revision++
	source.mu.Unlock()
	caller := appwire.ManagerView{Ref: "local:manager", Manager: true, ProjectManager: true}
	invoke := func(req appwire.ScheduleRequest) *appwire.ScheduleResponse {
		t.Helper()
		return managerInvoke(t, owner, caller, appwire.SessionOperationRequest{Schedule: &req}).Schedule
	}
	archived, err := f.service.Create(t.Context(), schedule.JobInput{
		Name: "Archive", Cron: "0 9 * * *", Timezone: "UTC", Session: "remote:shared", Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := f.service.Create(t.Context(), schedule.JobInput{
		Name: "Manager", Cron: "0 9 * * *", Timezone: "UTC", Session: caller.Ref, Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	list := appwire.ScheduleRequest{Action: appwire.ScheduleActionList}
	if jobs := invoke(list).List.Jobs; len(jobs) != 1 || jobs[0].ID != archived.Definition.ID {
		t.Errorf("project schedule list = %+v", jobs)
	}
	get := appwire.ScheduleRequest{Action: appwire.ScheduleActionGet, ID: manager.Definition.ID}
	if _, err := owner.Invoke(t.Context(), caller, appwire.SessionOperationRequest{Schedule: &get}); err == nil {
		t.Error("scoped get exposed a Manager target")
	}
	global := caller
	global.ProjectManager = false
	if got := managerInvoke(t, owner, global, appwire.SessionOperationRequest{Schedule: &get}); got.Schedule.Job.ID != get.ID {
		t.Fatalf("global get = %+v", got.Schedule)
	}
	job := invoke(appwire.ScheduleRequest{Action: appwire.ScheduleActionCreate, Job: &appwire.ScheduleJobInput{
		Name: "Launch", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "launch",
	}}).Job
	run := invoke(appwire.ScheduleRequest{Action: appwire.ScheduleActionRunNow, ID: job.ID}).Run
	if !run.Manual || run.TurnID == "" || run.Ref == "" {
		t.Fatalf("manual launch = %+v", run)
	}
	source.mu.Lock()
	source.inputs.Tree.Projects[0].Repository = ""
	source.revision++
	source.mu.Unlock()
	if jobs := invoke(list).List.Jobs; len(jobs) != 0 {
		t.Errorf("regrouped Manager still sees jobs = %+v", jobs)
	}
	var operator appwire.ScheduleListResponse
	if err := f.client.Request(t.Context(), appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &operator); err != nil || len(operator.Jobs) != 3 {
		t.Fatalf("operator list = %+v, %v", operator, err)
	}
}

func TestScheduleProjectManagerAuthorizesActualLaunchDirectory(t *testing.T) {
	root := t.TempDir()
	trimmed := filepath.Join(root, "work")
	spaced := trimmed + " "
	alias := filepath.Join(root, "alias")
	spacedAlias := filepath.Join(root, "spaced-alias")
	for _, dir := range []string{trimmed, spaced} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(trimmed, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(spaced, spacedAlias); err != nil {
		t.Fatal(err)
	}
	trimmedProject := resolvedProject(t, trimmed)
	spacedProject := resolvedProject(t, spaced)
	if trimmedProject.ID == spacedProject.ID {
		t.Fatalf("distinct directories share project identity %q", trimmedProject.ID)
	}

	t0 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name          string
		session       string
		cwd           string
		project       identifier.Project
		wantLaunchDir string
		wantStatus    string
		wantReason    string
	}{
		{
			name: "fresh wrong project is blocked", session: schedule.SessionFresh, cwd: spaced, project: spacedProject,
			wantStatus: schedule.StatusSkipped, wantReason: schedule.ReasonProjectMismatch,
		},
		{
			name: "first sticky wrong project is blocked", session: schedule.SessionSticky, cwd: spaced, project: spacedProject,
			wantStatus: schedule.StatusSkipped, wantReason: schedule.ReasonProjectMismatch,
		},
		{
			name: "fresh launch authorizes trimmed directory", session: schedule.SessionFresh, cwd: spaced, project: trimmedProject,
			wantLaunchDir: trimmedProject.CanonicalPath, wantStatus: schedule.StatusRunning,
		},
		{
			name: "first sticky launch authorizes trimmed directory", session: schedule.SessionSticky, cwd: spaced, project: trimmedProject,
			wantLaunchDir: trimmedProject.CanonicalPath, wantStatus: schedule.StatusRunning,
		},
		{
			name: "symlink alias launches in target project", session: schedule.SessionFresh, cwd: alias, project: trimmedProject,
			wantLaunchDir: trimmedProject.CanonicalPath, wantStatus: schedule.StatusRunning,
		},
		{
			name: "symlink to whitespace-suffixed directory", session: schedule.SessionFresh, cwd: spacedAlias, project: spacedProject,
			wantLaunchDir: spacedProject.CanonicalPath, wantStatus: schedule.StatusRunning,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newScheduleIntegrationFixture(t, nil, t0)
			owner := f.web.schedules.operations
			owner.navigation = projectsNavigation(t, map[string]string{spaced: "", trimmed: ""})
			const id = "launch-dir"
			jobPath := filepath.Join(f.schedDir(), id+".toml")
			f.writeJob(t, id, fmt.Sprintf(`name = "Launch Directory"
enabled = true
cron = "* * * * *"
timezone = "UTC"
session = %q
model = "openai/gpt-5.2"
cwd = %q
prompt = "PROJECT-BOUND-PROMPT"
grace = "1h"
max_run = "45m"
created_at = %q
created_by = "user"

[project]
Directory = %q
Host = %q
`, tc.session, tc.cwd, t0.Add(-time.Minute).Format(time.RFC3339), tc.project.ID, appwire.LocalSourceID))
			old := t0.Add(-time.Minute)
			if err := os.Chtimes(jobPath, old, old); err != nil {
				t.Fatal(err)
			}
			wantProject := appwire.SessionCallerScope{Directory: tc.project.ID, Host: appwire.LocalSourceID}
			if view, err := f.service.Get(t.Context(), id); err != nil || view.Definition.Project == nil || *view.Definition.Project != wantProject {
				t.Fatalf("loaded project = %+v, %v; want %+v", view.Definition.Project, err, wantProject)
			}
			if err := f.web.schedules.loop.Tick(t.Context()); err != nil {
				t.Fatalf("Tick: %v", err)
			}
			st, err := f.web.schedules.store.Load()
			if err != nil {
				t.Fatalf("store.Load: %v", err)
			}
			js := st.Jobs[id]
			requests := f.spawner.recordedRequests()
			if tc.wantStatus == schedule.StatusSkipped {
				if len(requests) != 0 {
					t.Fatalf("spawned %d sessions, want none", len(requests))
				}
				if js == nil || js.Pending != nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != tc.wantStatus || js.Runs[0].Reason != tc.wantReason {
					t.Fatalf("state = %+v, want one %s/%s run and no active or pending attempt", js, tc.wantStatus, tc.wantReason)
				}
				return
			}
			if len(requests) != 1 || requests[0].WorkingDir != tc.wantLaunchDir || requests[0].Project.ID != tc.project.ID {
				t.Fatalf("spawn = %+v, want one launch in %s (%s)", requests, tc.wantLaunchDir, tc.project.ID)
			}
			if js == nil || js.ActiveRun == nil || js.ActiveRun.Status != tc.wantStatus {
				t.Fatalf("state = %+v, want active %s run", js, tc.wantStatus)
			}
		})
	}
}

func TestScheduleTargetProjectDistinguishesDeletionFromMissingEvidence(t *testing.T) {
	cfg, id := confirmedStoppedDeletionFixture(t)
	owner := &sessionOperations{cfg: cfg}
	managerProjectFixture(t, owner)
	adapter := newHubScheduleAdapter(cfg, nil, nil, owner, nil)
	ref := localAppRef(id)
	if _, _, err := adapter.TargetProject(t.Context(), ref, ""); err == nil || errors.Is(err, schedule.ErrTargetMissing) {
		t.Fatalf("unconfirmed target = %v", err)
	}
	markStoppedTargetDeleted(t, cfg, id, hubcore.DeletionStateDeleted)
	if _, _, err := adapter.TargetProject(t.Context(), ref, ""); !errors.Is(err, schedule.ErrTargetMissing) {
		t.Fatalf("deleted sticky target = %v", err)
	}
	if target, err := adapter.ReadTarget(t.Context(), ref, true); err != nil || target.Exists {
		t.Fatalf("deleted target read = %+v, %v", target, err)
	}
}

func TestScheduleManagerSandboxBoundary(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	f := newScheduleRPCWebFixture(t, nil)
	caller := appwire.ManagerView{Ref: "local:manager-1", Manager: true}

	// Manager create must refuse an explicit sandbox override.
	_, err := handleScheduleArm(ctx, f.web.schedules, caller, appwire.ScheduleRequest{
		Action: appwire.ScheduleActionCreate,
		Job: &appwire.ScheduleJobInput{
			Name: "Relaxed", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
			Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "hi", Sandbox: schedule.SandboxOff,
		},
	})
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("Manager create with sandbox = %v, want CodeInvalidParams", err)
	}

	// Operator-authored TOML with sandbox = "read-only" is preserved across Manager updates.
	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Operator Sandboxed", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "v1", Sandbox: schedule.SandboxReadOnly,
	})
	if err != nil {
		t.Fatalf("operator Create: %v", err)
	}
	jobID := created.Definition.ID

	// Manager update supplying sandbox is refused and leaves operator sandbox intact.
	_, err = handleScheduleArm(ctx, f.web.schedules, caller, appwire.ScheduleRequest{
		Action: appwire.ScheduleActionUpdate,
		ID:     jobID,
		Job: &appwire.ScheduleJobInput{
			Name: "Operator Sandboxed", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
			Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "v2", Sandbox: schedule.SandboxOff,
		},
	})
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("Manager update with sandbox = %v, want CodeInvalidParams", err)
	}

	// Manager update omitting sandbox preserves the applicable operator-authored sandbox.
	if _, err := handleScheduleArm(ctx, f.web.schedules, caller, appwire.ScheduleRequest{
		Action: appwire.ScheduleActionUpdate,
		ID:     jobID,
		Job: &appwire.ScheduleJobInput{
			Name: "Operator Sandboxed", Cron: "0 10 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
			Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "v2",
		},
	}); err != nil {
		t.Fatalf("Manager update preserving sandbox: %v", err)
	}
	got, err := f.service.Get(ctx, jobID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Definition.Sandbox != schedule.SandboxReadOnly {
		t.Fatalf("Sandbox after Manager update = %q, want %q", got.Definition.Sandbox, schedule.SandboxReadOnly)
	}

	// Manager update retargeting to an explicit session ref drops inapplicable sandbox cleanly.
	if _, err := handleScheduleArm(ctx, f.web.schedules, caller, appwire.ScheduleRequest{
		Action: appwire.ScheduleActionUpdate,
		ID:     jobID,
		Job: &appwire.ScheduleJobInput{
			Name: "Operator Sandboxed", Cron: "0 10 * * *", Timezone: "UTC", Session: "local:sess_existing",
			Prompt: "v3",
		},
	}); err != nil {
		t.Fatalf("Manager update to explicit ref: %v", err)
	}
	got, err = f.service.Get(ctx, jobID)
	if err != nil {
		t.Fatalf("Get after explicit ref: %v", err)
	}
	if got.Definition.Sandbox != "" {
		t.Fatalf("Sandbox after retarget to explicit ref = %q, want empty", got.Definition.Sandbox)
	}

	// Operator-authored unsandboxed job: Manager may update scheduling metadata
	// only, never prompt/launch settings that would run unsandboxed.
	unsandboxed, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Operator Unsandboxed", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "trusted prompt", Sandbox: schedule.SandboxOff,
	})
	if err != nil {
		t.Fatalf("operator Create unsandboxed: %v", err)
	}
	unsandboxedID := unsandboxed.Definition.ID

	// Changing prompt or cwd on an unsandboxed job must be refused.
	for _, mutated := range []appwire.ScheduleJobInput{
		{Name: "Operator Unsandboxed", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh, Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "hijacked prompt"},
		{Name: "Operator Unsandboxed", Cron: "0 9 * * *", Timezone: "UTC", Session: schedule.SessionFresh, Model: "openai/gpt-5.2", CWD: "/tmp", Prompt: "trusted prompt"},
	} {
		_, err = handleScheduleArm(ctx, f.web.schedules, caller, appwire.ScheduleRequest{
			Action: appwire.ScheduleActionUpdate,
			ID:     unsandboxedID,
			Job:    &mutated,
		})
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
			t.Fatalf("Manager workload update on unsandboxed job (%+v) = %v, want CodeInvalidParams", mutated, err)
		}
	}

	// Editing scheduling metadata only on an unsandboxed job succeeds and preserves sandbox="off".
	if _, err := handleScheduleArm(ctx, f.web.schedules, caller, appwire.ScheduleRequest{
		Action: appwire.ScheduleActionUpdate,
		ID:     unsandboxedID,
		Job: &appwire.ScheduleJobInput{
			Name: "Operator Unsandboxed Renamed", Cron: "0 11 * * *", Timezone: "UTC", Session: schedule.SessionFresh,
			Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "trusted prompt",
		},
	}); err != nil {
		t.Fatalf("Manager schedule-metadata update on unsandboxed job: %v", err)
	}
	got, err = f.service.Get(ctx, unsandboxedID)
	if err != nil {
		t.Fatalf("Get unsandboxed: %v", err)
	}
	if got.Definition.Sandbox != schedule.SandboxOff || got.Definition.Cron != "0 11 * * *" || got.Definition.Prompt != "trusted prompt" {
		t.Fatalf("unsandboxed after metadata update = %+v", got.Definition)
	}
}

func TestWireScheduleJobViewIncludesPendingAndLatestNotice(t *testing.T) {
	slot := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	view := schedule.JobView{
		Definition: schedule.Definition{ID: "job", Name: "Job", Session: schedule.SessionFresh},
		Pending: &schedule.PendingAttempt{
			RunID: "run_pending", Slot: slot, Reason: schedule.ReasonQueuedBehindAsk, StartedAt: slot,
		},
		LastNotice: &schedule.Notice{
			Kind: schedule.NoticeKindQueuedBehindAsk, Slot: slot, At: slot, Reason: schedule.ReasonQueuedBehindAsk, RunID: "run_pending",
		},
	}
	got := wireScheduleJobView(view)
	if got.Pending == nil || got.Pending.RunID != "run_pending" || got.Pending.Reason != schedule.ReasonQueuedBehindAsk ||
		got.Pending.Slot != schedule.FormatUTCTime(slot) {
		t.Fatalf("wire pending = %+v, want queued pending attempt", got.Pending)
	}
	if got.LastNotice == nil || got.LastNotice.Kind != schedule.NoticeKindQueuedBehindAsk ||
		got.LastNotice.Reason != schedule.ReasonQueuedBehindAsk || got.LastNotice.At != schedule.FormatUTCTime(slot) {
		t.Fatalf("wire lastNotice = %+v, want queued notice", got.LastNotice)
	}
}
