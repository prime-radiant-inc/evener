package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
)

// hubEndedInLaunch is a hub that got as far as launching a session program for
// one start and ended there: its answer never comes and its record stays as the
// launch left it.
type hubEndedInLaunch struct {
	*scheduleRPCWebFixture
	root     string
	launched hubcore.SpawnRequest
}

// endHubInLaunch runs start on a hub that ends inside the launch. The program
// got as far as program takes it.
func endHubInLaunch(t *testing.T, prov *scheduleScriptedProvider, program func(*scheduleTestSpawner, hubcore.SpawnRequest), start func(*scheduleRPCWebFixture)) hubEndedInLaunch {
	t.Helper()
	root := t.TempDir()
	reached, release, done := make(chan hubcore.SpawnRequest, 1), make(chan struct{}), make(chan struct{})
	spawner := &scheduleTestSpawner{provider: prov, runDir: filepath.Join(root, "run")}
	spawner.onSpawn = func(req hubcore.SpawnRequest) (rendezvous.Entry, error) {
		if program != nil {
			program(spawner, req)
		}
		reached <- req
		<-release
		return rendezvous.Entry{}, preExecSpawnError{err: errors.New("hub ended")}
	}
	ended := hubEndedInLaunch{scheduleRPCWebFixture: newScheduleRPCWebFixtureAt(t, root, spawner), root: root}
	go func() {
		defer close(done)
		start(ended.scheduleRPCWebFixture)
	}()
	t.Cleanup(func() {
		close(release)
		<-done
	})
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	select {
	case ended.launched = <-reached:
	case <-done:
		t.Fatal("the start ended before it launched a session program")
	case <-ctx.Done():
		t.Fatal("the start launched no session program")
	}
	return ended
}

// restart starts the hub again over what the ended one left. The session
// programs still running stay reachable.
func (h hubEndedInLaunch) restart(t *testing.T) *scheduleRPCWebFixture {
	t.Helper()
	spawner := &scheduleTestSpawner{provider: h.spawner.provider, runDir: h.spawner.runDir}
	h.spawner.mu.Lock()
	spawner.daemons = h.spawner.daemons
	h.spawner.mu.Unlock()
	return newScheduleRPCWebFixtureAt(t, h.root, spawner)
}

func savedSessionIDs(t *testing.T, stateDir string) []string {
	t.Helper()
	metas, err := filepath.Glob(filepath.Join(schema.SessionsDir(stateDir), "*"+schema.SessionMetaSuffix))
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(metas))
	for _, meta := range metas {
		base := filepath.Base(meta)
		ids = append(ids, base[:len(base)-len(schema.SessionMetaSuffix)])
	}
	return ids
}

// sessionLockHeld is the refusal of a session program that finds its session
// held by another one, as the hub reads it from the program's error output.
func sessionLockHeld() error {
	return errors.New("daemon spawn: exit status 1: " + llm.ErrAPILogTargetLocked.Error())
}

func TestStartRepeatedAfterHubEndedInLaunchFindsOneSession(t *testing.T) {
	run := func(s *scheduleTestSpawner, req hubcore.SpawnRequest) { s.run(req) }
	for _, tc := range []struct {
		name string
		// program is how far the first hub's session program got.
		program func(*scheduleTestSpawner, hubcore.SpawnRequest)
		// before changes the world between the two hubs.
		before func(t *testing.T, ended hubEndedInLaunch)
		// competing answers the second hub's launch while the first program is
		// still coming up.
		competing     func(*scheduleTestSpawner, hubcore.SpawnRequest) (rendezvous.Entry, error)
		wantLaunches  int
		wantResumes   int
		withoutPrompt bool
	}{
		{name: "before the program ran", wantLaunches: 1},
		{name: "before the program ran, without a message", wantLaunches: 1, withoutPrompt: true},
		{
			name: "after the program ended before it saved the session",
			program: func(s *scheduleTestSpawner, req hubcore.SpawnRequest) {
				if err := os.MkdirAll(schema.SessionsDir(s.stateDir), 0o700); err != nil {
					s.t.Error(err)
				}
				for _, path := range []string{schema.SessionTranscriptPath(s.stateDir, req.SessionID), schema.SessionAPILogPath(s.stateDir, req.SessionID)} {
					if err := os.WriteFile(path, []byte("{\n"), 0o600); err != nil {
						s.t.Error(err)
					}
				}
			},
			wantLaunches: 1,
		},
		{name: "while the program serves the session", program: run},
		{name: "while the program serves the session, without a message", program: run, withoutPrompt: true},
		{
			name: "after the program ended with the session saved", program: run,
			before:      func(_ *testing.T, ended hubEndedInLaunch) { ended.spawner.stopDaemon(ended.launched.SessionID) },
			wantResumes: 1,
		},
		{
			name: "while the program is coming up",
			competing: func(s *scheduleTestSpawner, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
				s.run(req)
				return rendezvous.Entry{}, sessionLockHeld()
			},
			wantLaunches: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &scheduleScriptedProvider{}
			params := appwire.ThreadStartParams{ClientMutationID: "start-over-restart", Model: "openai/gpt-5.2"}
			if !tc.withoutPrompt {
				params.Input = []appwire.InputItem{{Type: "text", Text: "first message"}}
			}
			ended := endHubInLaunch(t, prov, tc.program, func(f *scheduleRPCWebFixture) {
				first := params
				first.CWD = f.workDir
				_, _ = appwiretest.ThreadStart(context.Background(), f.client, first)
			})
			sessionID := ended.launched.SessionID
			if sessionID == "" {
				t.Fatal("the launch named no session")
			}
			if tc.before != nil {
				tc.before(t, ended)
			}

			hub := ended.restart(t)
			if tc.competing != nil {
				hub.spawner.onSpawn = func(req hubcore.SpawnRequest) (rendezvous.Entry, error) { return tc.competing(hub.spawner, req) }
			}
			params.CWD = hub.workDir
			ctx, cancel := scheduleBoundedContext(t)
			defer cancel()
			resp, err := appwiretest.ThreadStart(ctx, hub.client, params)
			if err != nil {
				t.Fatalf("the repeated start after the restart: %v", err)
			}
			again, err := appwiretest.ThreadStart(ctx, hub.client, params)
			if err != nil {
				t.Fatalf("the start repeated once more: %v", err)
			}
			if resp.Thread.ID != sessionID || again.Thread.ID != sessionID {
				t.Fatalf("answers name sessions %q and %q, want %q", resp.Thread.ID, again.Thread.ID, sessionID)
			}
			if saved := savedSessionIDs(t, hub.spawner.stateDir); len(saved) != 1 || saved[0] != sessionID {
				t.Fatalf("saved sessions = %v, want only %q", saved, sessionID)
			}
			if got := len(hub.spawner.recordedRequests()); got != tc.wantLaunches {
				t.Fatalf("launches after the restart = %d, want %d", got, tc.wantLaunches)
			}
			if got := len(hub.spawner.resumed); got != tc.wantResumes {
				t.Fatalf("resumes after the restart = %d, want %d", got, tc.wantResumes)
			}
			if tc.withoutPrompt {
				return
			}
			if resp.Turn.ID == "" || again.Turn.ID != resp.Turn.ID {
				t.Fatalf("answers name turns %q and %q, want one", resp.Turn.ID, again.Turn.ID)
			}
			hub.waitTurnSucceeded(t, localAppRef(sessionID), sessionID, resp.Turn.ID)
			hub.waitIdle(t, localAppRef(sessionID))
			if got := prov.callCount(); got != 1 {
				t.Fatalf("model calls = %d, want the first message answered once", got)
			}
		})
	}
}

// TestStartRefusedWhileAnEarlierProgramIsComingUp repeats a start that cannot be
// launched again while the program of the ended hub is still coming up.
func TestStartRefusedWhileAnEarlierProgramIsComingUp(t *testing.T) {
	for _, tc := range []struct {
		name string
		// launch answers the second hub's launch.
		launch func(*scheduleTestSpawner, hubcore.SpawnRequest) (rendezvous.Entry, error)
		// folderAway takes the session's folder away during the second start.
		folderAway bool
	}{
		{name: "before the program runs", launch: func(*scheduleTestSpawner, hubcore.SpawnRequest) (rendezvous.Entry, error) {
			return rendezvous.Entry{}, preExecSpawnError{err: errors.New("launch check timed out")}
		}},
		{name: "before the launch", folderAway: true},
		{name: "by a program that ends", launch: func(*scheduleTestSpawner, hubcore.SpawnRequest) (rendezvous.Entry, error) {
			return rendezvous.Entry{}, errors.New("daemon exited after start before rendezvous")
		}},
		{name: "with a program that names its session itself", launch: func(s *scheduleTestSpawner, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
			if err := req.ForgetSessionID(); err != nil {
				return rendezvous.Entry{}, preExecSpawnError{err: err}
			}
			req.SessionID = ""
			return s.run(req), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &scheduleScriptedProvider{}
			params := appwire.ThreadStartParams{
				ClientMutationID: "start-refused-over-restart", Model: "openai/gpt-5.2",
				Input: []appwire.InputItem{{Type: "text", Text: "first message"}},
			}
			ended := endHubInLaunch(t, prov, nil, func(f *scheduleRPCWebFixture) {
				first := params
				first.CWD = f.workDir
				_, _ = appwiretest.ThreadStart(context.Background(), f.client, first)
			})
			sessionID := ended.launched.SessionID

			hub := ended.restart(t)
			if tc.launch != nil {
				hub.spawner.onSpawn = func(req hubcore.SpawnRequest) (rendezvous.Entry, error) { return tc.launch(hub.spawner, req) }
			}
			params.CWD = hub.workDir
			away := hub.workDir + "-away"
			if tc.folderAway {
				if err := os.Rename(hub.workDir, away); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := scheduleBoundedContext(t)
			defer cancel()
			resp, err := appwiretest.ThreadStart(ctx, hub.client, params)
			if err == nil {
				t.Fatalf("the start that could not be launched again answered %+v", resp)
			}
			if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeUnknown || data.RetryDisposition != appwire.RetryDispositionAutomatic {
				t.Fatalf("answer = %+v, want an open outcome that the client asks for again", data)
			}
			if tc.folderAway {
				if err := os.Rename(away, hub.workDir); err != nil {
					t.Fatal(err)
				}
			}

			launches := len(hub.spawner.recordedRequests())
			hub.spawner.run(ended.launched)
			resp, err = appwiretest.ThreadStart(ctx, hub.client, params)
			if err != nil {
				t.Fatalf("the same start once the first program registered: %v", err)
			}
			if saved := savedSessionIDs(t, hub.spawner.stateDir); resp.Thread.ID != sessionID || len(saved) != 1 || saved[0] != sessionID {
				t.Fatalf("answer names session %q of the saved %v, want only %q", resp.Thread.ID, saved, sessionID)
			}
			if got := len(hub.spawner.recordedRequests()); got != launches {
				t.Fatalf("launches = %d, want no more than %d", got, launches)
			}
			hub.waitTurnSucceeded(t, localAppRef(sessionID), sessionID, resp.Turn.ID)
			hub.waitIdle(t, localAppRef(sessionID))
			if got := prov.callCount(); got != 1 {
				t.Fatalf("model calls = %d, want the first message answered once", got)
			}
		})
	}
}

// TestStartRefusedOnceAnEarlierLaunchIsOver repeats a start long after the
// launch that a hub ended in: its refusal is final, and the same request starts
// the session later.
func TestStartRefusedOnceAnEarlierLaunchIsOver(t *testing.T) {
	params := appwire.ThreadStartParams{ClientMutationID: "start-refused-later", Model: "openai/gpt-5.2"}
	ended := endHubInLaunch(t, &scheduleScriptedProvider{}, nil, func(f *scheduleRPCWebFixture) {
		first := params
		first.CWD = f.workDir
		_, _ = appwiretest.ThreadStart(context.Background(), f.client, first)
	})
	path := filepath.Join(ended.hubStateRoot, "creations", "state.json")
	var journal struct {
		Version uint64                   `json:"version"`
		Records []hubcore.CreationRecord `json:"records"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatal(err)
	}
	if len(journal.Records) != 1 {
		t.Fatalf("creation records = %+v, want the one of the cut-off start", journal.Records)
	}
	journal.Records[0].UpdatedAt = journal.Records[0].UpdatedAt.Add(-time.Hour)
	if raw, err = json.Marshal(journal); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	hub := ended.restart(t)
	hub.spawner.onSpawn = func(hubcore.SpawnRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{}, preExecSpawnError{err: errors.New("launch check timed out")}
	}
	params.CWD = hub.workDir
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	_, err = appwiretest.ThreadStart(ctx, hub.client, params)
	if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("refusal data = %+v, want a start that was not accepted", data)
	}
	hub.spawner.onSpawn = nil
	resp, err := appwiretest.ThreadStart(ctx, hub.client, params)
	if err != nil {
		t.Fatalf("the same start once it can be launched: %v", err)
	}
	if saved := savedSessionIDs(t, hub.spawner.stateDir); len(saved) != 1 || saved[0] != resp.Thread.ID {
		t.Fatalf("saved sessions = %v, want only %q", saved, resp.Thread.ID)
	}
}

// TestStartWhoseProgramEndedWithoutASessionIsRefused holds a start to the
// outcome of its own launch: the program ended, no session was saved, and the
// same request starts one later.
func TestStartWhoseProgramEndedWithoutASessionIsRefused(t *testing.T) {
	root := t.TempDir()
	spawner := &scheduleTestSpawner{runDir: filepath.Join(root, "run")}
	spawner.onSpawn = func(hubcore.SpawnRequest) (rendezvous.Entry, error) {
		return rendezvous.Entry{}, errors.New("daemon exited after start before rendezvous")
	}
	f := newScheduleRPCWebFixtureAt(t, root, spawner)
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	params := appwire.ThreadStartParams{ClientMutationID: "start-refused", Model: "openai/gpt-5.2", CWD: f.workDir}
	_, err := appwiretest.ThreadStart(ctx, f.client, params)
	if _, data := wireErrorData(t, err); data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("refusal data = %+v, want a start that was not accepted", data)
	}
	spawner.onSpawn = nil
	resp, err := appwiretest.ThreadStart(ctx, f.client, params)
	if err != nil {
		t.Fatalf("the same start once the program runs: %v", err)
	}
	if saved := savedSessionIDs(t, spawner.stateDir); len(saved) != 1 || saved[0] != resp.Thread.ID {
		t.Fatalf("saved sessions = %v, want only %q", saved, resp.Thread.ID)
	}
}

// TestStartWhoseSessionCouldNotBeRecordedIsFound repeats a start whose session
// runs while the hub failed to write that down.
func TestStartWhoseSessionCouldNotBeRecordedIsFound(t *testing.T) {
	root := t.TempDir()
	spawner := &scheduleTestSpawner{runDir: filepath.Join(root, "run")}
	f := newScheduleRPCWebFixtureAt(t, root, spawner)
	writes := 0
	f.web.cfg.CreationStore.SetFaultsForTest(func() error {
		if writes++; writes == 1 { // the record made before the launch
			return nil
		}
		return errors.New("disk full")
	}, nil)
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	params := appwire.ThreadStartParams{ClientMutationID: "start-unrecorded", Model: "openai/gpt-5.2", CWD: f.workDir}
	if resp, err := appwiretest.ThreadStart(ctx, f.client, params); err == nil {
		t.Fatalf("a start whose outcome was not recorded answered %+v", resp)
	}
	f.web.cfg.CreationStore.SetFaultsForTest(nil, nil)
	resp, err := appwiretest.ThreadStart(ctx, f.client, params)
	if err != nil {
		t.Fatalf("the same start once the disk has room: %v", err)
	}
	if saved := savedSessionIDs(t, spawner.stateDir); len(saved) != 1 || saved[0] != resp.Thread.ID || len(spawner.recordedRequests()) != 1 {
		t.Fatalf("saved sessions = %v after %d launches, want only %q after one", saved, len(spawner.recordedRequests()), resp.Thread.ID)
	}
}

// TestHubSpawnerNamesTheSessionOnlyToAProgramThatTakesIt launches programs with
// and without the flag. One without it starts all the same, and the hub hears
// before the launch that the name does not count.
func TestHubSpawnerNamesTheSessionOnlyToAProgramThatTakesIt(t *testing.T) {
	sessionID := hubtest.SessionID(t)
	for _, tc := range []struct{ name, advertised, wantArg string }{
		{name: "takes it", advertised: `["api-log","peer-messaging","session-id"]`, wantArg: sessionID},
		{name: "does not know it", advertised: `["api-log","peer-messaging"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			argsOut := filepath.Join(dir, "args.txt")
			t.Setenv("ARGS_OUT", argsOut)
			bin := filepath.Join(dir, "fake-evener")
			writeFakeEvener(t, bin, `#!/bin/sh
if [ "$1" = "launch-check" ]; then
  printf '{"protocol":"`+appwire.ProtocolVersion+`","launch_flags":`+tc.advertised+`}\n'
  exit 0
fi
printf '%s\n' "$@" > "$ARGS_OUT"
mkdir -p "$EVENER_RUN_DIR"
cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
sleep 1
`)
			cfg := DefaultConfig()
			cfg.SpawnTimeout = 10 * time.Second
			spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: filepath.Join(dir, "run")}
			forgotten := false
			req := hubcore.SpawnRequest{
				Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/test"}},
				WorkingDir: dir, Provider: "ollama", SessionID: sessionID,
				ForgetSessionID: func() error {
					if _, err := os.Stat(argsOut); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the name was dropped after the launch (stat: %v)", err)
					}
					forgotten = true
					return nil
				},
			}
			if _, err := spawner.Spawn(t.Context(), req); err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			args, err := os.ReadFile(argsOut)
			if err != nil {
				t.Fatal(err)
			}
			if got := argValue(strings.Fields(string(args)), "--session-id"); got != tc.wantArg || forgotten != (tc.wantArg == "") {
				t.Fatalf("session named to the program = %q, name dropped = %v; want %q", got, forgotten, tc.wantArg)
			}
			if tc.wantArg != "" {
				return
			}
			if err := os.Remove(argsOut); err != nil {
				t.Fatal(err)
			}
			req.ForgetSessionID = func() error { return errors.New("disk full") }
			if _, err := spawner.Spawn(t.Context(), req); !spawnRefusedBeforeCreation(err, "") {
				t.Fatalf("Spawn whose record still names the session = %v, want a refusal before the launch", err)
			}
			if _, err := os.Stat(argsOut); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the program ran although its record still names a session (stat: %v)", err)
			}
		})
	}
}

func TestScheduledJobAfterHubEndedInLaunch(t *testing.T) {
	fire := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		program func(*scheduleTestSpawner, hubcore.SpawnRequest)
		// unnamed is a session program that picks its session's ID itself.
		unnamed      bool
		wantLaunches int
	}{
		{name: "before the program ran", wantLaunches: 1},
		{name: "while the program serves the session", program: func(s *scheduleTestSpawner, req hubcore.SpawnRequest) { s.run(req) }},
		{name: "with a program that names its session itself", unnamed: true, program: func(s *scheduleTestSpawner, req hubcore.SpawnRequest) {
			if err := req.ForgetSessionID(); err != nil {
				s.t.Error(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &scheduleScriptedProvider{}
			jobID := make(chan string, 1)
			ended := endHubInLaunch(t, prov, tc.program, func(f *scheduleRPCWebFixture) {
				clock := &scheduleIntegrationClock{now: fire.Add(-time.Hour)}
				f.adapter.now = clock.Now
				created, err := f.service.Create(context.Background(), schedule.JobInput{
					Name: "Job", Cron: "0 * * * *", Timezone: "UTC", Session: schedule.SessionFresh,
					Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "scheduled message", CreatedBy: "user",
				})
				if err != nil {
					t.Errorf("Create: %v", err)
					return
				}
				jobID <- created.Definition.ID
				clock.Set(fire)
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				_ = f.web.schedules.loop.Tick(ctx)
			})

			hub := ended.restart(t)
			hub.adapter.now = func() time.Time { return fire.Add(5 * time.Second) }
			ctx, cancel := scheduleBoundedContext(t)
			defer cancel()
			if err := hub.web.schedules.loop.Tick(ctx); err != nil {
				t.Fatalf("Tick after the restart: %v", err)
			}
			state, err := hub.web.schedules.store.Load()
			if err != nil {
				t.Fatal(err)
			}
			job := state.Jobs[<-jobID]
			if job == nil || job.Pending != nil {
				t.Fatalf("job after the restart = %+v, want its slot settled", job)
			}
			if got := len(hub.spawner.recordedRequests()); got != tc.wantLaunches {
				t.Fatalf("launches after the restart = %d, want %d", got, tc.wantLaunches)
			}
			if tc.unnamed {
				if job.ActiveRun != nil || len(job.Runs) != 1 || job.Runs[0].Status != schedule.StatusFailed || job.Runs[0].Error == "" {
					t.Fatalf("job after the restart = %+v, want one failed run that says why", job)
				}
				return
			}
			sessionID := ended.launched.SessionID
			if job.ActiveRun == nil || job.ActiveRun.SessionID != sessionID {
				t.Fatalf("job after the restart = %+v, want a run in session %q", job, sessionID)
			}
			if saved := savedSessionIDs(t, hub.spawner.stateDir); len(saved) != 1 || saved[0] != sessionID {
				t.Fatalf("saved sessions = %v, want only %q", saved, sessionID)
			}
			hub.waitTurnSucceeded(t, job.ActiveRun.Ref, sessionID, job.ActiveRun.TurnID)
			if got := prov.callCount(); got != 1 {
				t.Fatalf("model calls = %d, want the prompt answered once", got)
			}
		})
	}
}

// TestScheduledJobWhoseOwnLaunchStaysUnknownEndsOnce fires a job through a
// program that names its session itself and ends with an error after it ran. The
// launch is over and nothing shows whether it saved a session.
func TestScheduledJobWhoseOwnLaunchStaysUnknownEndsOnce(t *testing.T) {
	fire := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	f, clock := newScheduleIntegrationFixture(t, nil, fire.Add(-time.Hour))
	f.spawner.onSpawn = func(req hubcore.SpawnRequest) (rendezvous.Entry, error) {
		if err := req.ForgetSessionID(); err != nil {
			return rendezvous.Entry{}, err
		}
		return rendezvous.Entry{}, errors.New("daemon exited after start before rendezvous")
	}
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	created, err := f.service.Create(ctx, schedule.JobInput{
		Name: "Job", Cron: "0 * * * *", Timezone: "UTC", Session: schedule.SessionFresh,
		Model: "openai/gpt-5.2", CWD: f.workDir, Prompt: "scheduled message", CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	tickAt := func(after time.Duration) *schedule.JobState {
		t.Helper()
		clock.Set(fire.Add(after))
		if err := f.web.schedules.loop.Tick(ctx); err != nil {
			t.Fatalf("Tick %v after the slot: %v", after, err)
		}
		state, err := f.web.schedules.store.Load()
		if err != nil {
			t.Fatal(err)
		}
		return state.Jobs[created.Definition.ID]
	}

	if job := tickAt(0); job == nil || job.Pending == nil || job.Pending.Error == "" || len(job.Runs) != 0 || len(job.Notices) != 0 {
		t.Fatalf("job after its launch = %+v, want a pending attempt that says why and no outcome", job)
	}
	for _, after := range []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second} {
		job := tickAt(after)
		if job.Pending != nil || job.ActiveRun != nil || len(job.Runs) != 1 || job.Runs[0].Status != schedule.StatusFailed || job.Runs[0].Error == "" {
			t.Fatalf("job %v after the slot = %+v, want one failed run that says why", after, job)
		}
		if len(job.Notices) != 1 || job.Notices[0].Kind != schedule.NoticeKindBlocked || job.Notices[0].Error == "" {
			t.Fatalf("notices %v after the slot = %+v, want one that says why", after, job.Notices)
		}
	}
	if got := len(f.spawner.recordedRequests()); got != 1 {
		t.Fatalf("launches = %d, want one", got)
	}
}
