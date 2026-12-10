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
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

func newScheduleRPCWebFixture(t *testing.T, prov *scheduleScriptedProvider) (hubStateRoot, workDir string, spawner *scheduleTestSpawner, web *WebServer, srvURL func() *appwire.Client, client *appwire.Client) {
	t.Helper()
	root := t.TempDir()
	hubStateRoot = filepath.Join(root, "hub")
	stateDir := filepath.Join(root, "projects", "proj-rpc-0123456789")
	workDir = filepath.Join(root, "work")
	launchRoot := filepath.Join(root, "launch")
	runDir := filepath.Join(root, "run")
	for _, dir := range []string{hubStateRoot, stateDir, workDir, launchRoot, runDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if prov == nil {
		prov = &scheduleScriptedProvider{}
	}
	spawner = &scheduleTestSpawner{t: t, stateDir: stateDir, provider: prov}
	localSrc := appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, spawner.localEntries, &http.Client{})
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()

	cfg := hubcore.WebConfig{
		HubID:            "hub-schedule-test",
		HubStateRoot:     hubStateRoot,
		LaunchConfigRoot: launchRoot,
		StateDir:         filepath.Join(root, "projects"),
		Past:             hubcore.NewPastIndex(filepath.Join(root, "projects", "*")),
		Roster:           roster,
		Spawner:          spawner,
	}
	// Wire our in-process local source into the hub server built by NewWebServer.
	srv, w := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(srv.Close)
	w.sources.Add(localSrc)
	web = w
	dial := func() *appwire.Client {
		t.Helper()
		c := dialHubRPCInitialized(t, srv)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	client = dial()
	return hubStateRoot, workDir, spawner, web, dial, client
}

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
			return activityRelayTool("communicate", map[string]any{"message": "manual run ok", "next": "send_and_end_turn"}), nil
		},
	}

	hubStateRoot, workDir, _, web, _, client := newScheduleRPCWebFixture(t, prov)
	schedDir := filepath.Join(hubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Write one valid hand-authored TOML file (with a comment so set_enabled can
	// prove comment preservation) and one broken TOML file to verify Warnings.
	validPath := filepath.Join(schedDir, "morning.toml")
	validTOML := fmt.Sprintf(`# Keep this hand-authored comment intact.
name = "Morning Review"
enabled = true
cron = "30 8 * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = %q
prompt = "ROUTE-RUN-NOW-TOKEN"
`, workDir)
	if err := os.WriteFile(validPath, []byte(validTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schedDir, "broken.toml"), []byte("cron = \"not a cron\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. evener/hub/schedule/list
	var listResp appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listResp); err != nil {
		t.Fatalf("schedule/list: %v", err)
	}
	if listResp.SchedulesDir != schedDir {
		t.Fatalf("SchedulesDir = %q, want %q", listResp.SchedulesDir, schedDir)
	}
	if len(listResp.Jobs) != 1 || listResp.Jobs[0].ID != "morning" || !listResp.Jobs[0].Enabled || len(listResp.Jobs[0].NextOccurrences) != 3 {
		t.Fatalf("list jobs = %+v, want 1 enabled job 'morning' with 3 nextOccurrences", listResp.Jobs)
	}
	if len(listResp.Warnings) == 0 {
		t.Fatal("list Warnings empty, want warning for broken.toml")
	}

	// 2. evener/hub/schedule/run_now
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

	// 3. Second run_now while active_run is live must be refused with active_run.
	var conflictResp appwire.ScheduleRunNowResponse
	err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "morning"}, &conflictResp)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("second run_now err = %T (%v), want WireError", err, err)
	}
	data, ok := appwire.DecodedErrorData(wireErr.Data)
	if wireErr.Code != appwire.CodeConflict || !ok || data.Cause != "active_run" {
		t.Fatalf("second run_now wire error = code %d data %+v, want CodeConflict with cause %q", wireErr.Code, data, "active_run")
	}

	// Complete the turn and let the loop settle it to terminal status.
	close(releaseTurn)
	testwait.Until(t, "manual run settles to succeeded", func() bool {
		if err := web.schedules.loop.Tick(ctx); err != nil {
			return false
		}
		var runsResp appwire.ScheduleRunsResponse
		if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "morning", Limit: 10}, &runsResp); err != nil {
			return false
		}
		return len(runsResp.Runs) == 1 && runsResp.Runs[0].Status == schedule.StatusSucceeded
	})

	// 4. evener/hub/schedule/runs paging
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

	// 5. evener/hub/schedule/set_enabled (disable preserves comments, then re-enable)
	var empty appwire.EmptyResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "morning", Enabled: false}, &empty); err != nil {
		t.Fatalf("schedule/set_enabled(false): %v", err)
	}
	rawAfterDisable, err := os.ReadFile(validPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawAfterDisable), "# Keep this hand-authored comment intact.") || !strings.Contains(string(rawAfterDisable), "enabled = false") {
		t.Fatalf("TOML after disable = %q, want comment preserved and enabled = false", string(rawAfterDisable))
	}
	var listAfterDisable appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listAfterDisable); err != nil {
		t.Fatalf("schedule/list after disable: %v", err)
	}
	if len(listAfterDisable.Jobs) != 1 || listAfterDisable.Jobs[0].Enabled || listAfterDisable.Jobs[0].PausedBy != schedule.PausedByUser {
		t.Fatalf("job after disable = %+v, want Enabled=false PausedBy=user", listAfterDisable.Jobs)
	}
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "morning", Enabled: true}, &empty); err != nil {
		t.Fatalf("schedule/set_enabled(true): %v", err)
	}
	var listAfterEnable appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listAfterEnable); err != nil {
		t.Fatalf("schedule/list after enable: %v", err)
	}
	if len(listAfterEnable.Jobs) != 1 || !listAfterEnable.Jobs[0].Enabled || listAfterEnable.Jobs[0].PausedBy != "" {
		t.Fatalf("job after enable = %+v, want Enabled=true PausedBy=''", listAfterEnable.Jobs)
	}

	// 6. evener/hub/schedule/delete removes definition file and cancels a live run.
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
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "morning", Limit: 5}, &runsAfterDelete); err != nil {
		t.Fatalf("schedule/runs after delete: %v", err)
	}
	if len(runsAfterDelete.Runs) < 1 || runsAfterDelete.Runs[0].Status != schedule.StatusCancelled {
		t.Fatalf("runs after delete = %+v, want newest status=cancelled", runsAfterDelete.Runs)
	}
	close(holdSecondTurn)
}

func TestArm_DispatchesToService(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	hubStateRoot, workDir, _, web, _, client := newScheduleRPCWebFixture(t, nil)
	ops := web.schedules.operations
	if ops == nil {
		t.Fatal("web.schedules.operations is nil")
	}

	// Non-Manager caller must be refused.
	nonManager := appwire.ManagerView{Ref: "local:worker-1", InstanceID: "worker-1", Manager: false}
	if _, err := ops.Invoke(ctx, nonManager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionList},
	}); err == nil {
		t.Fatal("non-Manager caller was admitted to Schedule arm")
	}

	manager := appwire.ManagerView{Ref: "local:manager-1", InstanceID: "manager-1", Manager: true}

	// 1. create via arm
	createResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{
			Action: appwire.ScheduleActionCreate,
			Job: &appwire.ScheduleJobInput{
				Name:           "Daily Sync",
				DeclarationKey: "daily-sync",
				Cron:           "0 9 * * *",
				Timezone:       "UTC",
				Session:        schedule.SessionFresh,
				Model:          "openai/gpt-5.2",
				CWD:            workDir,
				Prompt:         "ARM-DISPATCH-TOKEN",
			},
		},
	})
	if err != nil {
		t.Fatalf("Invoke(create): %v", err)
	}
	if createResp.Schedule == nil || createResp.Schedule.Created == nil {
		t.Fatalf("Invoke(create) response = %+v, want Schedule.Created", createResp)
	}
	created := createResp.Schedule.Created
	if created.Outcome != appwire.ScheduleCreateOutcomeCreated || !strings.HasPrefix(created.Job.ID, "sch_") {
		t.Fatalf("created = %+v, want outcome=created and sch_ ID", created)
	}
	if created.Job.CreatedBy != "model:local:manager-1" {
		t.Fatalf("CreatedBy = %q, want model:local:manager-1", created.Job.CreatedBy)
	}
	if len(created.Job.NextOccurrences) != 3 {
		t.Fatalf("NextOccurrences = %v, want 3", created.Job.NextOccurrences)
	}

	// Same job is immediately visible through the hub RPC route (two doors, one service).
	var rpcList appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &rpcList); err != nil {
		t.Fatalf("schedule/list via RPC: %v", err)
	}
	if len(rpcList.Jobs) != 1 || rpcList.Jobs[0].ID != created.Job.ID {
		t.Fatalf("RPC list = %+v, want created job %q", rpcList.Jobs, created.Job.ID)
	}

	// 2. upsert via declarationKey
	upsertResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{
			Action: appwire.ScheduleActionCreate,
			Job: &appwire.ScheduleJobInput{
				Name:           "Daily Sync v2",
				DeclarationKey: "daily-sync",
				Cron:           "15 9 * * *",
				Timezone:       "UTC",
				Session:        schedule.SessionFresh,
				Model:          "openai/gpt-5.2",
				CWD:            workDir,
				Prompt:         "ARM-DISPATCH-TOKEN-V2",
			},
		},
	})
	if err != nil {
		t.Fatalf("Invoke(upsert): %v", err)
	}
	if upsertResp.Schedule == nil || upsertResp.Schedule.Created == nil || upsertResp.Schedule.Created.Outcome != appwire.ScheduleCreateOutcomeUpdated || upsertResp.Schedule.Created.Job.ID != created.Job.ID {
		t.Fatalf("upsert response = %+v, want outcome=updated with same ID %q", upsertResp.Schedule, created.Job.ID)
	}

	// 3. get via arm
	getResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionGet, ID: created.Job.ID},
	})
	if err != nil || getResp.Schedule == nil || getResp.Schedule.Job == nil || getResp.Schedule.Job.Name != "Daily Sync v2" {
		t.Fatalf("Invoke(get) = (%+v, %v), want Daily Sync v2", getResp.Schedule, err)
	}

	// 4. list via arm
	listResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionList},
	})
	if err != nil || listResp.Schedule == nil || listResp.Schedule.List == nil || len(listResp.Schedule.List.Jobs) != 1 {
		t.Fatalf("Invoke(list) = (%+v, %v), want 1 job", listResp.Schedule, err)
	}

	// 5. update via arm
	updateResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{
			Action: appwire.ScheduleActionUpdate,
			ID:     created.Job.ID,
			Job: &appwire.ScheduleJobInput{
				Name:           "Daily Sync v3",
				DeclarationKey: "daily-sync",
				Cron:           "30 9 * * *",
				Timezone:       "UTC",
				Session:        schedule.SessionFresh,
				Model:          "openai/gpt-5.2",
				CWD:            workDir,
				Prompt:         "ARM-DISPATCH-TOKEN-V3",
			},
		},
	})
	if err != nil || updateResp.Schedule == nil || !updateResp.Schedule.Updated {
		t.Fatalf("Invoke(update) = (%+v, %v), want Updated=true", updateResp.Schedule, err)
	}

	// 6. run_now and runs via arm
	runResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionRunNow, ID: created.Job.ID},
	})
	if err != nil || runResp.Schedule == nil || runResp.Schedule.Run == nil || !runResp.Schedule.Run.Manual {
		t.Fatalf("Invoke(run_now) = (%+v, %v), want manual run", runResp.Schedule, err)
	}
	testwait.Until(t, "arm manual run completes", func() bool {
		if err := web.schedules.loop.Tick(ctx); err != nil {
			return false
		}
		runsResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
			Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionRuns, ID: created.Job.ID, Limit: 5},
		})
		return err == nil && runsResp.Schedule != nil && runsResp.Schedule.Runs != nil && len(runsResp.Schedule.Runs.Runs) == 1
	})

	// 7. delete via arm
	delResp, err := ops.Invoke(ctx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionDelete, ID: created.Job.ID},
	})
	if err != nil || delResp.Schedule == nil || !delResp.Schedule.Deleted {
		t.Fatalf("Invoke(delete) = (%+v, %v), want Deleted=true", delResp.Schedule, err)
	}
	if _, statErr := os.Stat(filepath.Join(hubStateRoot, "schedules", created.Job.ID+".toml")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("definition file still exists after arm delete: %v", statErr)
	}
}

func TestLoop_WiredAtBootAndStoppedAtShutdown(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)

	// Pre-seed a sticky job with a claimed active_run and a matching CreationStore
	// record so we can prove the loop goroutine actually booted AND executed
	// Reconcile on its first pass.
	schedDir := filepath.Join(cfg.HubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	slot := time.Date(2026, 12, 7, 6, 0, 0, 0, time.UTC)
	mutID := schedule.ClientMutationID("bootjob", slot, 1)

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

	creationStore, err := hubcore.NewCreationStore(cfg.HubStateRoot)
	if err != nil {
		t.Fatalf("NewCreationStore: %v", err)
	}
	payloadHash, err := hubcore.CreationPayloadHash(appwire.ThreadStartParams{CWD: workDir, Model: "openai/gpt-5.2"})
	if err != nil {
		t.Fatal(err)
	}
	acq, err := creationStore.Acquire(t.Context(), mutID, payloadHash, true, "turn-init")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creationStore.CommitSpawned(mutID, "local:adopted-sess-1", "adopted-sess-1", "adopted-sess-1"); err != nil {
		t.Fatal(err)
	}
	creationStore.ReleaseOwner(acq.Owner, appwire.ThreadStartResponse{}, nil)

	stateStore := schedule.NewStore(filepath.Join(schedDir, "state.json"))
	if err := stateStore.Save(schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"bootjob": {
				LastSlot: slot,
				ActiveRun: &schedule.Run{
					RunID:   "run_boot_1",
					Slot:    slot,
					Status:  schedule.StatusClaimed,
					Attempt: 1,
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	reconciledWhileRunning := false
	loopGoroutineSeenWhileRunning := false
	deps.serve = func(ctx context.Context, _ hubHTTPServer) error {
		testwait.Until(t, "boot schedule loop reconciles claimed run", func() bool {
			st, roErr := stateStore.Load()
			if roErr != nil {
				return false
			}
			js := st.Jobs["bootjob"]
			return js != nil && js.ActiveRun == nil && js.TargetSession == "local:adopted-sess-1" && len(js.Runs) == 1 && js.Runs[0].Status == schedule.StatusInterrupted
		})
		reconciledWhileRunning = true
		loopGoroutineSeenWhileRunning = hasScheduleLoopGoroutine()
		return nil
	}

	var stderr bytes.Buffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", "/bin/evener"}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v (stderr=%s)", err, stderr.String())
	}
	if !reconciledWhileRunning {
		t.Fatal("schedule loop did not reconcile on first pass at boot")
	}
	if !loopGoroutineSeenWhileRunning {
		t.Fatal("schedule loop goroutine was not running during serve")
	}
	if hasScheduleLoopGoroutine() {
		t.Fatal("schedule loop goroutine leaked after hub shutdown")
	}
}

func hasScheduleLoopGoroutine() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), "internal/schedule.(*Loop).run")
}

func TestRPC_StoreNotHeldAcrossSpawn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	hubStateRoot, workDir, spawner, web, dial, client := newScheduleRPCWebFixture(t, nil)
	client2 := dial()
	schedDir := filepath.Join(hubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}

	slowTOML := fmt.Sprintf(`
name = "Slow Spawn"
cron = "0 9 * * *"
timezone = "UTC"
session = "fresh"
model = "openai/gpt-5.2"
cwd = %q
prompt = "SLOW-SPAWN-TOKEN"
`, workDir)
	otherTOML := fmt.Sprintf(`
name = "Sibling Job"
cron = "0 10 * * *"
timezone = "UTC"
session = "fresh"
model = "openai/gpt-5.2"
cwd = %q
prompt = "SIBLING-TOKEN"
`, workDir)
	if err := os.WriteFile(filepath.Join(schedDir, "slow.toml"), []byte(slowTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schedDir, "sibling.toml"), []byte(otherTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	spawnEntered := make(chan struct{})
	releaseSpawn := make(chan struct{})
	spawner.mu.Lock()
	spawner.onSpawn = func(spawnCtx context.Context, _ hubcore.SpawnRequest) error {
		close(spawnEntered)
		select {
		case <-releaseSpawn:
			return nil
		case <-spawnCtx.Done():
			return spawnCtx.Err()
		}
	}
	spawner.mu.Unlock()

	runNowDone := make(chan error, 1)
	var runNowResp appwire.ScheduleRunNowResponse
	go func() {
		runNowDone <- client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "slow"}, &runNowResp)
	}()

	select {
	case <-spawnEntered:
	case <-ctx.Done():
		t.Fatal("run_now did not reach Spawn")
	}

	// While CreateSession/Spawn is actively blocked on client 1, a concurrent
	// schedule/list and schedule/set_enabled on another job over client 2 must
	// complete immediately without waiting for the spawn to finish.
	var listResp appwire.ScheduleListResponse
	if err := client2.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listResp); err != nil {
		t.Fatalf("concurrent schedule/list blocked/failed during slow spawn: %v", err)
	}
	if len(listResp.Jobs) != 2 {
		t.Fatalf("concurrent list jobs = %d, want 2", len(listResp.Jobs))
	}
	var empty appwire.EmptyResponse
	if err := client2.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "sibling", Enabled: false}, &empty); err != nil {
		t.Fatalf("concurrent schedule/set_enabled(sibling) failed during slow spawn: %v", err)
	}

	// Unblock spawn and confirm run_now finishes cleanly.
	close(releaseSpawn)
	if err := <-runNowDone; err != nil {
		t.Fatalf("run_now after spawn release: %v", err)
	}
	if !runNowResp.Run.Manual || runNowResp.Run.Status != schedule.StatusRunning {
		t.Fatalf("run_now response = %+v, want manual running run", runNowResp)
	}

	// Also verify a slow scheduled Tick spawn does not hold the store mutex
	// across CreateSession while a concurrent schedule/list RPC runs.
	tickEntered := make(chan struct{})
	releaseTick := make(chan struct{})
	spawner.mu.Lock()
	spawner.onSpawn = func(spawnCtx context.Context, _ hubcore.SpawnRequest) error {
		close(tickEntered)
		select {
		case <-releaseTick:
			return nil
		case <-spawnCtx.Done():
			return spawnCtx.Err()
		}
	}
	spawner.mu.Unlock()
	futureNow := time.Now().UTC().Add(5 * time.Minute)
	web.schedules.adapter.now = func() time.Time { return futureNow }
	dueTOML := fmt.Sprintf(`
name = "Due Slow"
cron = "* * * * *"
timezone = "UTC"
session = "fresh"
model = "openai/gpt-5.2"
cwd = %q
prompt = "DUE-SLOW-TOKEN"
created_at = "2026-12-07T00:00:00Z"
`, workDir)
	if err := os.WriteFile(filepath.Join(schedDir, "dueslow.toml"), []byte(dueTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	tickDone := make(chan error, 1)
	go func() { tickDone <- web.schedules.loop.Tick(ctx) }()
	select {
	case <-tickEntered:
	case <-ctx.Done():
		t.Fatal("Tick did not reach Spawn")
	}
	var listDuringTick appwire.ScheduleListResponse
	if err := client2.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listDuringTick); err != nil {
		t.Fatalf("schedule/list blocked during Tick spawn: %v", err)
	}
	close(releaseTick)
	if err := <-tickDone; err != nil {
		t.Fatalf("Tick after spawn release: %v", err)
	}
}

func TestRoutes_RunNowStartTurnBusyRacePreservesTargetBusyCause(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	hubStateRoot, _, _, web, _, client := newScheduleRPCWebFixture(t, nil)
	schedDir := filepath.Join(hubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}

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
	raceEntry := rendezvous.Entry{
		Protocol: appwire.ProtocolVersion, Endpoint: raceHTTP.URL, SourceID: appwire.LocalSourceID,
		ThreadID: instID, SessionID: instID, WorkspaceRef: targetRef, InstanceID: instID,
		HubToken: "schedule-test-token",
	}
	raceSrc := appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, func() []appsource.LocalDaemonEntry {
		return []appsource.LocalDaemonEntry{{Entry: raceEntry, SessionID: instID}}
	}, raceHTTP.Client())
	web.sources.Add(raceSrc)

	jobTOML := fmt.Sprintf(`
name = "Race Job"
cron = "0 9 * * *"
timezone = "UTC"
session = %q
prompt = "RACE-TOKEN"
`, targetRef)
	if err := os.WriteFile(filepath.Join(schedDir, "racejob.toml"), []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	var resp appwire.ScheduleRunNowResponse
	err = client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "racejob"}, &resp)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("run_now race err = %T (%v), want WireError", err, err)
	}
	data, ok := appwire.DecodedErrorData(wireErr.Data)
	if wireErr.Code != appwire.CodeConflict || !ok || data.Cause != schedule.ReasonTargetBusy {
		t.Fatalf("run_now race wire error = code %d data %+v, want CodeConflict with cause %q", wireErr.Code, data, schedule.ReasonTargetBusy)
	}
}

func TestRoutes_ListSurfacesFileAndReadOnlyStateWarningsInOneRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	hubStateRoot, _, _, web, _, client := newScheduleRPCWebFixture(t, nil)
	schedDir := filepath.Join(hubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schedDir, "broken.toml"), []byte("cron = \"bad\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schedDir, "state.json"), []byte(`{"version": 99, "jobs": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	views, warnings, err := web.schedules.service.ListWithWarnings(ctx)
	if err != nil {
		t.Fatalf("ListWithWarnings: %v", err)
	}
	if len(views) != 0 || len(warnings) != 2 {
		t.Fatalf("ListWithWarnings = (%d views, %v warnings), want 0 views and 2 warnings (broken file + read-only state)", len(views), warnings)
	}

	var listResp appwire.ScheduleListResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleList, appwire.EmptyParams{}, &listResp); err != nil {
		t.Fatalf("schedule/list: %v", err)
	}
	if len(listResp.Warnings) != 2 {
		t.Fatalf("schedule/list Warnings = %v, want 2 warnings", listResp.Warnings)
	}
}

func TestRoutes_BrokenDefinitionMapsToInvalidParams(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	hubStateRoot, _, _, _, _, client := newScheduleRPCWebFixture(t, nil)
	schedDir := filepath.Join(hubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schedDir, "broken.toml"), []byte("cron = \"bad\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var runResp appwire.ScheduleRunNowResponse
	err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: "broken"}, &runResp)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("run_now(broken) err = %v, want CodeInvalidParams", err)
	}

	var enableResp appwire.EmptyResponse
	err = client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{ID: "broken", Enabled: true}, &enableResp)
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("set_enabled(true, broken) err = %v, want CodeInvalidParams", err)
	}
}

func TestRoutes_RunsOnCorruptStateMapsToUnavailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	hubStateRoot, _, _, _, _, client := newScheduleRPCWebFixture(t, nil)
	schedDir := filepath.Join(hubStateRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jobTOML := `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "openai/gpt-5.2"
cwd = "/tmp"
prompt = "hello"
`
	if err := os.WriteFile(filepath.Join(schedDir, "corrupt-runs.toml"), []byte(jobTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schedDir, "state.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	var runsResp appwire.ScheduleRunsResponse
	err := client.Request(ctx, appwire.MethodEvenerHubScheduleRuns, appwire.ScheduleRunsParams{ID: "corrupt-runs", Limit: 20}, &runsResp)
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeUnavailable {
		t.Fatalf("schedule/runs on corrupt state err = %v (resp=%+v), want CodeUnavailable", err, runsResp)
	}
}

func TestArm_RunNowRemoteSendsPlainTurnStartNotSessionToolsInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var plainStarts, wrappedInputs atomic.Int32
	var seenProof atomic.Bool

	remoteSrv := appserver.NewServer(appserver.ServerConfig{ServerName: "remote-w3", Version: "test", SourceID: "local"})
	t.Cleanup(func() { _ = remoteSrv.Shutdown(context.Background()) })
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodEvenerThreadMetadataRead, func(_ context.Context, p appwire.ThreadMetadataReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{
			BootGeneration: "live-w3",
			Thread: appwire.Thread{
				ID:        "sess-remote-w3",
				SessionID: "sess-remote-w3",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener:    appwire.EvenerThread{Ref: p.Ref, InstanceID: "inst-w3"},
			},
		}, nil
	})
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodThreadRead, func(_ context.Context, p appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{
			BootGeneration: "live-w3",
			Thread: appwire.Thread{
				ID:        "sess-remote-w3",
				SessionID: "sess-remote-w3",
				Status:    appwire.ThreadStatus{Type: appwire.ThreadStatusIdle},
				Evener:    appwire.EvenerThread{Ref: p.Ref, InstanceID: "inst-w3"},
			},
		}, nil
	})
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodTurnStart, func(_ context.Context, p appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
		plainStarts.Add(1)
		if p.ManagerProof != nil {
			seenProof.Store(true)
		}
		return appwire.TurnStartResponse{
			Turn:    appwire.Turn{ID: "turn-plain-w3", Status: appwire.TurnStatusInProgress},
			Receipt: appwire.MutationReceipt{ThreadID: "sess-remote-w3", InstanceID: "inst-w3", TurnID: "turn-plain-w3", ClientMutationID: p.ClientMutationID},
		}, nil
	})
	appserver.HandleTyped(remoteSrv.Router(), appwire.MethodHubSessionToolsInput, func(_ context.Context, p appwire.SessionToolsInput) (appwire.TurnStartResponse, error) {
		wrappedInputs.Add(1)
		return appwire.TurnStartResponse{
			Turn:    appwire.Turn{ID: "turn-wrapped-w3", Status: appwire.TurnStatusInProgress},
			Receipt: appwire.MutationReceipt{ThreadID: "sess-remote-w3", InstanceID: "inst-w3", TurnID: "turn-wrapped-w3"},
		}, nil
	})

	remoteHTTP := httptest.NewServer(http.HandlerFunc(remoteSrv.ServeWebSocket))
	t.Cleanup(func() {
		remoteHTTP.CloseClientConnections()
		remoteHTTP.Close()
	})
	remoteClient := dialHubRPC(t, remoteHTTP)
	t.Cleanup(func() { _ = remoteClient.Close() })
	mustInitializeHubClient(t, remoteClient)

	_, _, _, web, _, _ := newScheduleRPCWebFixture(t, nil)
	remoteSrc := appsource.NewRemoteHubSource("peer-w3", nil, func(context.Context, string) (*appwire.Client, error) {
		return remoteClient, nil
	})
	remoteSrc.SetHostOnline(func() bool { return true })
	web.sources.Add(remoteSrc)

	ops := web.schedules.operations
	manager := appwire.ManagerView{Ref: "local:mgr-w3", InstanceID: "mgr-w3", Manager: true}
	mgrCtx := context.WithValue(ctx, sessionBindingContextKey{}, appwire.SessionBinding{BindingID: "bind-w3", Ref: manager.Ref})

	// 1. Create remote-target job and trigger run_now via Manager schedule arm:
	// must send plain turn/start with ManagerProof == nil (0 session-tools/input).
	createResp, err := ops.Invoke(mgrCtx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{
			Action: appwire.ScheduleActionCreate,
			Job: &appwire.ScheduleJobInput{
				Name:     "Remote Target Job",
				Cron:     "0 9 * * *",
				Timezone: "UTC",
				Session:  "peer-w3:sess-remote-w3",
				Prompt:   "run scheduled remote",
			},
		},
	})
	if err != nil || createResp.Schedule == nil || createResp.Schedule.Created == nil {
		t.Fatalf("Invoke(create remote job) = (%+v, %v)", createResp.Schedule, err)
	}
	runResp, err := ops.Invoke(mgrCtx, manager, appwire.SessionOperationRequest{
		Schedule: &appwire.ScheduleRequest{Action: appwire.ScheduleActionRunNow, ID: createResp.Schedule.Created.Job.ID},
	})
	if err != nil || runResp.Schedule == nil || runResp.Schedule.Run == nil {
		t.Fatalf("Invoke(run_now remote) = (%+v, %v)", runResp.Schedule, err)
	}
	if got := plainStarts.Load(); got != 1 {
		t.Fatalf("plain turn/start count for Manager schedule run_now = %d, want 1", got)
	}
	if got := wrappedInputs.Load(); got != 0 {
		t.Fatalf("session-tools/input count for Manager schedule run_now = %d, want 0", got)
	}
	if seenProof.Load() {
		t.Fatal("scheduled turn/start carried non-nil ManagerProof")
	}

	// 2. Manager Start arm on the same remote ref still wraps via session-tools/input.
	if _, err := ops.Invoke(mgrCtx, manager, appwire.SessionOperationRequest{
		Start: &appwire.TurnStartParams{
			Ref:                "peer-w3:sess-remote-w3",
			ExpectedInstanceID: "inst-w3",
			ClientMutationID:   "mut-mgr-start-w3",
			Input:              []appwire.InputItem{{Type: "text", Text: "manager direct input"}},
		},
	}); err != nil {
		t.Fatalf("Invoke(Manager Start remote): %v", err)
	}
	if got := wrappedInputs.Load(); got != 1 {
		t.Fatalf("session-tools/input count after Manager Start = %d, want 1", got)
	}
}

func TestScheduleWireError_LaunchAndMutationRejected(t *testing.T) {
	// 1. Bare ErrLaunchRejected (e.g. Force-Stop ResumeRequired refusal) maps to CodeUnavailable.
	bareLaunch := fmt.Errorf("%w: target session requires explicit user resume", schedule.ErrLaunchRejected)
	var wire appwire.WireError
	if got := scheduleWireError(bareLaunch); !errors.As(got, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("scheduleWireError(bare ErrLaunchRejected) = %v, want CodeUnavailable", got)
	}

	// 2. ErrLaunchRejected wrapping an inner WireError preserves that inner WireError.
	innerLaunch := fmt.Errorf("%w: %w", schedule.ErrLaunchRejected, appwire.InvalidParams("unknown model"))
	wire = appwire.WireError{}
	if got := scheduleWireError(innerLaunch); !errors.As(got, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("scheduleWireError(wrapped ErrLaunchRejected) = %v, want preserved CodeInvalidParams", got)
	}

	// 3. Bare ErrMutationRejected maps to CodeConflict (not CodeInternalError) and preserves inner WireError.
	bareMut := fmt.Errorf("%w: expectedInstanceId is required", schedule.ErrMutationRejected)
	wire = appwire.WireError{}
	if got := scheduleWireError(bareMut); !errors.As(got, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("scheduleWireError(bare ErrMutationRejected) = %v, want CodeConflict", got)
	}
	innerMut := fmt.Errorf("%w: %w", schedule.ErrMutationRejected, appwire.Conflict("payload hash mismatch"))
	wire = appwire.WireError{}
	if got := scheduleWireError(innerMut); !errors.As(got, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("scheduleWireError(wrapped ErrMutationRejected) = %v, want CodeConflict", got)
	}

	// 4. Interrupt-pending conflict surfaces CodeConflict with Cause: target_busy.
	intPending := classifyScheduleStartTurnError(hubcore.WebConfig{}, "local:sess-int", appwire.Conflict("turn interrupt is pending"))
	wire = appwire.WireError{}
	if got := scheduleWireError(intPending); !errors.As(got, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("scheduleWireError(interrupt-pending) = %v, want CodeConflict", got)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.Cause != schedule.ReasonTargetBusy {
		t.Fatalf("scheduleWireError(interrupt-pending) data = %+v (ok=%v), want Cause=%q", data, ok, schedule.ReasonTargetBusy)
	}
}

func TestScheduleUpdatedBroadcastOnMutations(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	_, workDir, _, web, dial, client := newScheduleRPCWebFixture(t, nil)
	observer := dial()
	defer func() { _ = observer.Close() }()

	var jobID string
	waitForReason := func(wantReason string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case n := <-observer.Notifications():
				if n.Method != appwire.NotifyEvenerHubScheduleUpdated {
					continue
				}
				var ev appwire.ScheduleUpdatedNotification
				if len(n.Params) > 0 {
					_ = json.Unmarshal(n.Params, &ev)
				}
				if ev.JobID == jobID && ev.Reason == wantReason {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s broadcast for job %q reason %q", appwire.NotifyEvenerHubScheduleUpdated, jobID, wantReason)
			}
		}
	}

	created, err := web.schedules.service.Create(ctx, schedule.JobInput{
		Name:     "Broadcast Test",
		Cron:     "0 9 * * *",
		Timezone: "UTC",
		Model:    "anthropic/claude-sonnet-4-6",
		CWD:      workDir,
		Prompt:   "ping",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID = created.Job.Definition.ID
	waitForReason("created")

	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleSetEnabled, appwire.ScheduleSetEnabledParams{
		ID:      jobID,
		Enabled: false,
	}, &appwire.EmptyResponse{}); err != nil {
		t.Fatalf("set_enabled: %v", err)
	}
	waitForReason("enabled_changed")

	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleDelete, appwire.ScheduleDeleteParams{
		ID: jobID,
	}, &appwire.EmptyResponse{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	waitForReason("deleted")
}

func TestScheduleRunNowDoesNotSubscribeCallerConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{
		handler: func(_ context.Context, _ int, _ llm.Request) (llm.Response, error) {
			return activityRelayTool("communicate", map[string]any{
				"message": "manual run ok",
				"next":    "send_and_end_turn",
			}), nil
		},
	}
	_, workDir, _, web, _, client := newScheduleRPCWebFixture(t, prov)

	created, err := web.schedules.service.Create(ctx, schedule.JobInput{
		Name:     "No Sub Leak",
		Cron:     "0 9 * * *",
		Timezone: "UTC",
		Session:  schedule.SessionSticky,
		Model:    "openai/gpt-5.2",
		CWD:      workDir,
		Prompt:   "run now without subscribing browser",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Job.Definition.ID

	// Fire 1: CreateSession path via browser WS connection.
	var resp1 appwire.ScheduleRunNowResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: jobID}, &resp1); err != nil {
		t.Fatalf("run_now (create): %v", err)
	}
	if resp1.Run.Ref == "" {
		t.Fatal("expected non-empty Run.Ref from create run_now")
	}
	if got := web.appRPC.SubscriberCount(resp1.Run.Ref); got != 0 {
		t.Fatalf("SubscriberCount(%q) after create run_now = %d, want 0", resp1.Run.Ref, got)
	}

	// Wait for Fire 1 to settle so Fire 2 takes the StartTurn path on the sticky session.
	testwait.Until(t, "fire 1 settles", func() bool {
		_ = web.schedules.loop.Tick(ctx)
		st, err := web.schedules.store.Load()
		return err == nil && st.Jobs[jobID] != nil && st.Jobs[jobID].ActiveRun == nil
	})

	// Fire 2: StartTurn path via browser WS connection.
	var resp2 appwire.ScheduleRunNowResponse
	if err := client.Request(ctx, appwire.MethodEvenerHubScheduleRunNow, appwire.ScheduleRunNowParams{ID: jobID}, &resp2); err != nil {
		t.Fatalf("run_now (start turn): %v", err)
	}
	if got := web.appRPC.SubscriberCount(resp1.Run.Ref); got != 0 {
		t.Fatalf("SubscriberCount(%q) after start_turn run_now = %d, want 0", resp1.Run.Ref, got)
	}
}

func TestScheduleRPCRefusesBridgeOrigin(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, workDir, _, web, _, _ := newScheduleRPCWebFixture(t, nil)
	created, err := web.schedules.service.Create(ctx, schedule.JobInput{
		Name:     "Bridge Guard Target",
		Cron:     "0 9 * * *",
		Timezone: "UTC",
		Model:    "openai/gpt-5.2",
		CWD:      workDir,
		Prompt:   "guarded",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	jobID := created.Job.Definition.ID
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
			_, callErr := web.appRPC.Router().Dispatch(bridgeCtx, appwire.Request{
				ID:     appwire.NewIntID(1),
				Method: tc.method,
				Params: raw,
			})
			var wire appwire.WireError
			if !errors.As(callErr, &wire) || wire.Code != appwire.CodeInvalidParams {
				t.Fatalf("Dispatch(%s, bridge) = %v, want CodeInvalidParams", tc.method, callErr)
			}
		})
	}
	// Confirm bridge calls did not disable or delete the job.
	listed, err := web.schedules.service.List(ctx)
	if err != nil || len(listed) != 1 || !listed[0].Definition.Enabled {
		t.Fatalf("job mutated by bridge calls: listed=%+v err=%v", listed, err)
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
