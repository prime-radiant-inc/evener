package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

func TestManagerApprovalClosedUnionAndRealOwner(t *testing.T) {
	for _, raw := range []string{`{}`, `{"approval":null}`, `{"stop":{"ref":"local:worker"}}`, `{"approval":{"ref":"local:worker","escalationId":"esc","approve":true,"actor":{"kind":"human"}}}`} {
		var request appwire.SessionControlRequest
		if err := json.Unmarshal([]byte(raw), &request); err == nil {
			t.Fatalf("unimplemented or forged approval decoded: %s", raw)
		}
	}
	owner := &sessionOperations{cfg: hubcore.WebConfig{HubID: "hub-test"}, sources: appsource.NewRegistry()}
	result, err := owner.Control(context.Background(), appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{Ref: "local:missing", EscalationID: "esc", Approve: true}})
	if err == nil {
		t.Fatalf("missing target approval falsely succeeded: %+v", result)
	}
}

func TestSessionOperationsControl_ResumeHonorsAutomaticFlag(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	prov := &scheduleScriptedProvider{}
	f := newScheduleRPCWebFixture(t, prov)
	locks := hubcore.NewResumeLocks()
	f.web.cfg.ResumeLocks = locks
	f.web.cfg.Roster = hubcore.NewRoster("", nil)
	f.web.schedules.operations.cfg = f.web.cfg

	daemon := newScheduleTestDaemon(t, f.spawner.stateDir, f.workDir, true, prov)
	f.spawner.addExistingDaemon(daemon)
	sessID := daemon.entry.SessionID
	f.spawner.stopDaemon(sessID)
	f.web.cfg.Past.RefreshOne(sessID)

	finish := locks.BeginForceStop([]string{sessID})
	if _, err := locks.PersistForceStop([]string{sessID}, sessID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}
	if err := locks.ConfirmForceStop(sessID); err != nil {
		t.Fatal(err)
	}
	finish.Finish(true)

	// Automatic: true must be refused with sessionRecoveryAdmissionError and leave the Force-Stop fence intact.
	if _, err := f.web.schedules.operations.Control(ctx, appwire.SessionControlRequest{
		Action: "resume",
		Resume: &appwire.ThreadResumeParams{Ref: "local:" + sessID, Automatic: true},
	}); !isSessionRecoveryAdmissionError(err) {
		t.Fatalf("Control(resume Automatic:true on force-stopped local) = %v, want sessionRecoveryAdmissionError", err)
	}
	if !locks.RecoveryState(sessID).ResumeRequired {
		t.Fatal("Control(resume Automatic:true) cleared local Force-Stop ResumeRequired fence")
	}

	// Without Automatic, explicit resume still clears the fence and resumes the session.
	res, err := f.web.schedules.operations.Control(ctx, appwire.SessionControlRequest{
		Action: "resume",
		Resume: &appwire.ThreadResumeParams{Ref: "local:" + sessID},
	})
	if err != nil || res.Resume == nil || res.Resume.Thread.ID == "" {
		t.Fatalf("Control(resume explicit) = (%+v, %v), want resumed thread", res, err)
	}
	if locks.RecoveryState(sessID).ResumeRequired {
		t.Fatal("Control(resume explicit) did not clear Force-Stop ResumeRequired fence")
	}
}

// effortRelayReadErrorSource is the one method ensureEffortRelay's
// preparation reads: a local source whose thread read answers the test's
// error. The embedded nil Source satisfies the rest of the interface because
// the failing read returns before any other method is reached.
type effortRelayReadErrorSource struct {
	appsource.Source
	readErr error
}

func (s *effortRelayReadErrorSource) ID() string { return "local" }

func (s *effortRelayReadErrorSource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	return appwire.ThreadReadResponse{}, s.readErr
}

// TestEnsureEffortRelayColdVsPrepFailure pins the error split the low review
// finding asked for: a cold session's failed read defers to the resume path's
// afterResume hook, while any other preparation failure is surfaced instead of
// letting the change apply with no listener for its frame.
func TestEnsureEffortRelayColdVsPrepFailure(t *testing.T) {
	newRelays := func(t *testing.T, readErr error) (*hubRelay, *appsource.Registry) {
		t.Helper()
		sources := appsource.NewRegistry()
		sources.Add(&effortRelayReadErrorSource{readErr: readErr})
		relays := newHubRelay(appserver.NewServer(appserver.ServerConfig{}), hubcore.WebConfig{}, sources)
		return relays, sources
	}

	t.Run("cold session defers to the resume path", func(t *testing.T) {
		relays, sources := newRelays(t, appwire.SessionUnavailable("daemon exited"))
		if err := ensureEffortRelay(context.Background(), hubcore.WebConfig{}, relays, sources, "local:th"); err != nil {
			t.Fatalf("cold session relay prep = %v, want nil so afterResume attaches it", err)
		}
	})

	t.Run("other preparation failure is surfaced", func(t *testing.T) {
		relays, sources := newRelays(t, appwire.Unavailable("relay admission refused"))
		if err := ensureEffortRelay(context.Background(), hubcore.WebConfig{}, relays, sources, "local:th"); err == nil {
			t.Fatal("preparation failure was swallowed; the change would apply with a stale subscriber footer")
		}
	})

	t.Run("no relay registry is a no-op", func(t *testing.T) {
		sources := appsource.NewRegistry()
		if err := ensureEffortRelay(context.Background(), hubcore.WebConfig{}, nil, sources, "local:th"); err != nil {
			t.Fatalf("nil relays = %v, want nil", err)
		}
	})
}

// TestEnsureEffortRelayRefreshesDiscovery pins the motivating race: another
// caller's daemon appears after the roster's initial scan, so the snapshot the
// hub started with cannot name it. Relay preparation must refresh discovery
// before resolving, or it treats a running session as cold and the change goes
// out with no listener.
func TestEnsureEffortRelayRefreshesDiscovery(t *testing.T) {
	runDir := t.TempDir()
	roster := hubcore.NewRoster(runDir, fakeProber{sessionID: "discovered"}).SetProcessAlive(func(int) bool { return true })
	roster.Refresh()
	if _, ok := roster.Find("discovered"); ok {
		t.Fatal("fixture: roster already knows the daemon")
	}
	writeRendezvous(t, runDir, rendezvous.Entry{
		PID:        os.Getpid(),
		Protocol:   appwire.ProtocolVersion,
		Endpoint:   "ws://127.0.0.1:1/discovered",
		SourceID:   "local",
		ThreadID:   "discovered",
		SessionID:  "discovered",
		InstanceID: "discovered",
	})

	sources := appsource.NewRegistry()
	sources.Add(&effortRelayReadErrorSource{readErr: appwire.SessionUnavailable("daemon exited")})
	cfg := hubcore.WebConfig{Roster: roster}
	relays := newHubRelay(appserver.NewServer(appserver.ServerConfig{}), cfg, sources)

	if err := ensureEffortRelay(context.Background(), cfg, relays, sources, "local:discovered"); err != nil {
		t.Fatalf("cold relay prep = %v, want nil", err)
	}
	if _, ok := roster.Find("discovered"); !ok {
		t.Fatal("ensureEffortRelay did not refresh daemon discovery; a just-started daemon stays invisible")
	}
}

// The daemon's read fails after Spawn returns, before the owner can answer.
// Both wire calls traverse the real hub router, which discards results on error.
func TestManagerCreatePostSpawnFailure(t *testing.T) {
	for _, remote := range []bool{false, true} {
		name := "local"
		if remote {
			name = "remote forwarding"
		}
		t.Run(name, func(t *testing.T) {
			session := hubtest.SessionID(t)
			instance := "instance-creation-1"
			daemon, recorder := startSkillInputHubDaemon(t, session, appwire.ThreadCapabilities{}, appwire.SessionUnavailable("read failed after spawn"))
			runDir := t.TempDir()
			spawned := 0
			entry := rendezvous.Entry{PID: 404, Protocol: appwire.ProtocolVersion, Endpoint: "ws" + daemon.URL[len("http"):], SourceID: "local", ThreadID: session, SessionID: session, InstanceID: instance, WorkingDir: t.TempDir(), Model: "gpt-5"}
			owner := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
				RunDir: runDir,
				Roster: hubcore.NewRoster(runDir, fakeProber{sessionID: session, status: appwire.ThreadStatusActive}),
				Spawner: &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
					spawned++
					writeRendezvous(t, runDir, entry)
					return entry, nil
				}},
			}))
			defer owner.Close()
			caller := owner
			params := appwire.ThreadStartParams{Model: "openai/gpt-5", CWD: entry.WorkingDir, Input: skillInputHubSelection()}
			if remote {
				controller, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{}))
				defer controller.Close()
				remoteClient := dialHubRPC(t, owner)
				defer remoteClient.Close()
				mustInitializeHubClient(t, remoteClient)
				web.sources.Add(appsource.NewRemoteHubSource("host", nil, func(context.Context, string) (*appwire.Client, error) { return remoteClient, nil }))
				caller = controller
				params.Source = "host"
			}
			client := dialHubRPC(t, caller)
			defer client.Close()
			mustInitializeHubClient(t, client)
			_, err := appwiretest.ThreadStart(t.Context(), client, params)
			wire, data := wireErrorData(t, err)
			if wire.Code != appwire.CodeInvalidParams || data.EvenerErrorInfo != appwire.ErrorInvalidParams || data.RetryDisposition == appwire.RetryDispositionAutomatic || data.MutationOutcome == appwire.MutationOutcomeNotAccepted {
				t.Fatalf("classification changed: %+v data=%+v", wire, data)
			}
			raw, marshalErr := json.Marshal(wire.Data)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			var partial appwire.ThreadStartPartialErrorData
			if err := json.Unmarshal(raw, &partial); err != nil {
				t.Fatal(err)
			}
			wantRef := "local:" + session
			if remote {
				wantRef = "host:" + session
			}
			if partial.CreatedRef != wantRef || partial.CreatedInstanceID != instance || spawned != 1 || recorder.startCount() != 0 {
				t.Fatalf("known creation lost or repeated: partial=%+v wantRef=%q spawned=%d submitted=%d error=%v", partial, wantRef, spawned, recorder.startCount(), err)
			}
			if !errors.As(err, &wire) {
				t.Fatal("wire error classification lost")
			}
		})
	}
}

func TestManagerCreatePostSpawnFailureNoSpawnEvidence(t *testing.T) {
	spawned := 0
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		Spawner: &fakeRPCSpawner{spawn: func(context.Context, hubcore.SpawnRequest) (rendezvous.Entry, error) {
			spawned++
			return rendezvous.Entry{}, errors.New("spawn refused")
		}},
	}))
	defer hub.Close()
	client := dialHubRPC(t, hub)
	defer client.Close()
	mustInitializeHubClient(t, client)
	_, err := appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{Model: "openai/gpt-5", CWD: t.TempDir()})
	wire, data := wireErrorData(t, err)
	if wire.Code != appwire.CodeUnavailable || data.EvenerErrorInfo != appwire.ErrorHubLaunch || spawned != 1 {
		t.Fatalf("spawn refusal changed: wire=%+v data=%+v spawned=%d", wire, data, spawned)
	}
	raw, marshalErr := json.Marshal(wire.Data)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	var partial appwire.ThreadStartPartialErrorData
	if err := json.Unmarshal(raw, &partial); err != nil {
		t.Fatal(err)
	}
	if partial.CreatedRef != "" || partial.CreatedInstanceID != "" {
		t.Fatalf("failed spawn falsely claimed creation: %s", raw)
	}
}

// TestSessionDeleteCanceledWhileOwnershipHeldReportsError is the Low
// regression: a single-session delete whose context is canceled while it waits
// for another holder's alias lock must report the cancellation, not answer
// success-with-skip. The fresh project-delete path already fails on ctx.Err();
// the single-session path must agree.
func TestSessionDeleteCanceledWhileOwnershipHeldReportsError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		projectDir := filepath.Join(root, "project")
		if err := os.MkdirAll(projectDir, 0o755); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(root, "projects", "session-delete-0123456789")
		project, err := identifier.ResolveProject(projectDir)
		if err != nil {
			t.Fatal(err)
		}
		writeSession(t, stateDir, webTestSessionID, project.CanonicalPath)
		past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
		if _, err := past.Rebuild(); err != nil {
			t.Fatal(err)
		}
		locks := hubcore.NewResumeLocks()
		web := NewWebServer(hubcore.WebConfig{
			StateDir: root, Past: past, Roster: hubcore.NewRosterWithEntries(), ResumeLocks: locks,
		})

		blocked := locks.For(webTestSessionID)
		blocked.Lock()
		release := sync.OnceFunc(blocked.Unlock)
		defer release()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type result struct {
			response appwire.SessionDeleteResponse
			err      error
		}
		completed := make(chan result, 1)
		go func() {
			response, err := web.sessionDelete(ctx, appwire.SessionDeleteParams{Ref: "local:" + webTestSessionID})
			completed <- result{response, err}
		}()
		synctest.Wait()
		select {
		case got := <-completed:
			t.Fatalf("canceled session delete returned before cancellation: %+v", got)
		default:
		}

		cancel()
		synctest.Wait()
		select {
		case got := <-completed:
			if got.err == nil {
				t.Errorf("canceled session delete reported success-with-skip: %+v", got.response)
			}
		default:
			t.Error("canceled session delete still waits for ownership")
		}
		if _, err := os.Stat(filepath.Join(stateDir, "sessions", webTestSessionID+".meta.json")); err != nil {
			t.Fatalf("canceled session delete removed saved data: %v", err)
		}
	})
}

// TestSessionDeleteCanceledBeforeNoPastScrubReportsError pins the no-past
// cancellation gap: a canceled request for a session already absent from the
// past index must fail, not still scrub the session's archive/favorite
// decisions before answering success.
func TestSessionDeleteCanceledBeforeNoPastScrubReportsError(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "index.db")
	past := closeOnCleanup(t, hubcore.NewPastIndexWithDB(filepath.Join(root, "projects", "*"), dbPath))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(dbPath))
	favorite := closeOnCleanup(t, hubcore.NewFavoriteStore(dbPath))
	seedProjectDeleteDecisions(t, archive, favorite, "no-project", webTestSessionID)
	web := NewWebServer(hubcore.WebConfig{
		StateDir: root, Past: past, Archive: archive, Favorite: favorite, Roster: hubcore.NewRosterWithEntries(),
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := web.sessionDelete(ctx, appwire.SessionDeleteParams{Ref: "local:" + webTestSessionID})
	if err == nil {
		t.Fatal("canceled no-past session delete reported success")
	}
	assertArchiveDecisionPresent(t, archive, "session", webTestSessionID, true)
}

// cancelAfterAcquireContext models a request canceled in the window between an
// acquired deletion-ownership reservation and the destructive cleanup it
// authorizes: the acquisition's own post-acquire check still sees an uncanceled
// request, and the next check sees it canceled.
type cancelAfterAcquireContext struct {
	context.Context
	done   chan struct{}
	closed bool
	checks int
}

func (c *cancelAfterAcquireContext) Done() <-chan struct{} { return c.done }

func (c *cancelAfterAcquireContext) Err() error {
	c.checks++
	if c.checks > 1 {
		return context.Canceled
	}
	if !c.closed {
		c.closed = true
		close(c.done)
	}
	return nil
}

// TestSessionDeleteCanceledAfterOwnershipReportsError pins the post-acquisition
// cancellation gap: once ownership is held, a canceled request must fail before
// the destructive cleanup rather than remove artifacts for a request that was
// abandoned before it could decide. Mirrors the fresh project-delete path's
// ctx.Err() check after acquireProjectDeletionCandidates.
func TestSessionDeleteCanceledAfterOwnershipReportsError(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "project")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "projects", "session-delete-0123456789")
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	writeSession(t, stateDir, webTestSessionID, project.CanonicalPath)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	// Roster is nil so ownership acquisition observes the request context only
	// through the alias reservation, leaving the post-acquire check as the next
	// observer.
	web := NewWebServer(hubcore.WebConfig{StateDir: root, Past: past, ResumeLocks: hubcore.NewResumeLocks()})
	ctx := &cancelAfterAcquireContext{Context: t.Context(), done: make(chan struct{})}

	_, err = web.sessionDelete(ctx, appwire.SessionDeleteParams{Ref: "local:" + webTestSessionID})
	if err == nil {
		t.Fatal("canceled post-acquisition session delete reported success")
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "sessions", webTestSessionID+".meta.json")); statErr != nil {
		t.Fatalf("canceled delete removed saved data: %v", statErr)
	}
}

func TestManagerInputClosedOperationAndAdmission(t *testing.T) {
	manager := appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance"}
	owner := &sessionOperations{cfg: hubcore.WebConfig{HubID: "hub-test"}, sources: appsource.NewRegistry()}
	input := []appwire.InputItem{{Type: "text", Text: "answer"}}
	start := appwire.SessionOperationRequest{Start: &appwire.TurnStartParams{Ref: "local:worker", ClientMutationID: "one", Input: input}}
	if err := start.Validate(); err != nil {
		t.Fatalf("start is a closed union member: %v", err)
	}
	if _, err := owner.Invoke(context.Background(), manager, start); err == nil {
		t.Fatal("Manager input admitted while disabled")
	}
	if _, err := owner.Invoke(context.Background(), manager, start); err == nil {
		t.Fatal("missing source accepted Manager input")
	}
	if err := (appwire.SessionOperationRequest{Start: start.Start, Queue: &appwire.TurnQueueParams{}}).Validate(); err == nil {
		t.Fatal("multiple input actions accepted")
	}
	if err := (appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{Ref: "local:worker", EscalationID: "esc", Approve: true}}}).Validate(); err != nil {
		t.Fatalf("real approval action missing: %v", err)
	}
}

func TestManagerApprovalClosedAction(t *testing.T) {
	if err := (appwire.SessionControlRequest{}).Validate(); err == nil {
		t.Fatal("empty approval action accepted")
	}
	if err := (appwire.SessionControlRequest{Action: "approval", Approval: &appwire.SandboxEscalationResolveParams{Ref: "local:worker", EscalationID: "esc", Approve: true}}).Validate(); err != nil {
		t.Fatal(err)
	}
}

// Both sockets are real: the manager's authenticated binding invokes the hub,
// which relays through the worker's own AppWire runtime and mutation journal.
func TestManagerInputRealHubRuntimePersistsCallerNotTarget(t *testing.T) {
	t.Run("global", func(t *testing.T) { checkManagerInput(t, false) })
	t.Run("project", func(t *testing.T) { checkManagerInput(t, true) })
}

func checkManagerInput(t *testing.T, project bool) {
	t.Helper()
	// TRIPWIRE: socket handshakes and durable mutation admission normally take milliseconds.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const managerRef, managerID = "local:manager-origin", "manager-instance"
	managerDaemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer managerDaemon.Close()
	managerIdentity, err := daemonserver.PrepareAppIdentityForRef("local", managerID, managerRef, "")
	if err != nil {
		t.Fatal(err)
	}
	managerDaemon.ReplaceAppIdentity(managerIdentity, nil)
	managerDaemon.UpdateSessionInfo(managerID, "", "")
	managerDaemon.SetState("idle")
	managerClients := make(chan appwire.SessionHubClient, 1)
	managerDaemon.AppServer().InstallSessionTools(func(_ context.Context, binding appwire.SessionBinding, client appwire.SessionHubClient) error {
		if binding.Ref != managerRef {
			return appwire.InvalidRequest("unexpected manager binding")
		}
		managerClients <- client
		return nil
	})
	managerHTTP := httptest.NewServer(http.HandlerFunc(managerDaemon.AppServer().ServeWebSocket))
	defer managerHTTP.Close()

	stateDir, workDir := t.TempDir(), t.TempDir()
	worker, err := agent.NewSession(llm.NewClient(), provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(workDir), agent.SessionConfig{StateDir: stateDir, Sandbox: "off"})
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close()
	workerRef := "local:" + worker.ID()
	if workerRef == managerRef {
		t.Fatal("worker unexpectedly shares the manager's identity")
	}
	workerDaemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "test-token"})
	defer workerDaemon.Close()
	workerIdentity, err := daemonserver.PrepareAppIdentityForRef("local", worker.ID(), workerRef, worker.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	workerDaemon.ReplaceAppIdentity(workerIdentity, nil)
	workerDaemon.UpdateSessionInfo(worker.ID(), "", "")
	workerDaemon.SetState("idle")
	workerDaemon.SetWorkingDir(workDir)
	workerDaemon.SetSessionTools(func() *agent.Session { return worker })
	workerDaemon.SetRetrySafeTurnFunctions(daemonserver.RetrySafeTurnFunctions{
		Start: worker.AcceptClientMutationStart,
		StartAs: func(p appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
			return worker.AcceptClientMutationStartAs(p, actor)
		},
		Drain:     worker.AcceptClientMutationDrainAsSteer,
		DrainAs:   worker.AcceptClientMutationDrainAsSteerAs,
		Promote:   worker.AcceptClientMutationPromoteQueuedAsSteer,
		PromoteAs: worker.AcceptClientMutationPromoteQueuedAsSteerAs,
	})
	workerDaemon.WireTranscriptHistory(worker)
	workerHTTP := httptest.NewServer(http.HandlerFunc(workerDaemon.AppServer().ServeWebSocket))
	defer workerHTTP.Close()

	entries := []appsource.LocalDaemonEntry{
		{Entry: rendezvous.Entry{PID: 1, Protocol: appwire.ProtocolVersion, Endpoint: managerHTTP.URL, SourceID: "local", ThreadID: managerID, SessionID: managerID, WorkspaceRef: managerRef, InstanceID: managerID, HubToken: "test-token", WorkingDir: workDir}, SessionID: managerID, Manager: true, ProjectManager: project},
		{Entry: rendezvous.Entry{PID: 2, Protocol: appwire.ProtocolVersion, Endpoint: workerHTTP.URL, SourceID: "local", ThreadID: worker.ID(), SessionID: worker.ID(), WorkspaceRef: workerRef, InstanceID: worker.ID(), HubToken: "test-token", WorkingDir: workDir, StateDir: stateDir}, SessionID: worker.ID()},
	}
	source := appsource.NewLocalDaemonSourceWithEntries("local", func() []appsource.LocalDaemonEntry { return entries }, workerHTTP.Client())
	sources := appsource.NewRegistry()
	sources.Add(source)
	cfg := testWebConfig(t, hubcore.WebConfig{HubID: "hub-test"})
	home, err := threadProjectResolver(cfg)(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Roster = hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{Entry: entries[0].Entry, SessionID: managerID, Project: home, Status: "active", Manager: true, ProjectManager: project},
		hubcore.LiveEntry{Entry: entries[1].Entry, SessionID: worker.ID(), Project: home, Status: "active"},
	)
	web := NewWebServer(cfg)
	_ = newHubAppServerWithNavigation(cfg, sources, web.navigation, web.resolveTopLevelSessionRef)
	var workers sync.WaitGroup
	startSessionTools(ctx, sources, func(f func()) { workers.Go(f) })
	defer func() { cancel(); workers.Wait() }()
	var managerClient appwire.SessionHubClient
	select {
	case managerClient = <-managerClients:
	case <-ctx.Done():
		t.Fatal("manager runtime did not bind to hub")
	}
	// A canonical read makes the worker's websocket and runtime binding live.
	parsed, err := appwire.ParseRef(workerRef)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := source.AcquireRelaySession(parsed)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	read, err := lease.Read(ctx, appwire.ThreadReadParams{Ref: workerRef})
	if err != nil {
		t.Fatal(err)
	}
	if !read.Handoff.Commit() {
		t.Fatal("worker's canonical snapshot did not commit")
	}
	const mutationID = "manager-to-worker"
	response, err := managerClient.Invoke(ctx, appwire.SessionOperationRequest{Start: &appwire.TurnStartParams{
		Ref: workerRef, ClientMutationID: mutationID, ExpectedInstanceID: worker.ID(), Input: []appwire.InputItem{{Type: "text", Text: "answer"}},
	}})
	if err != nil || response.Start == nil || response.Actor.ProjectManager != project {
		t.Fatalf("real manager-to-worker input: response=%+v err=%v", response, err)
	}
	// A drain can append new input; a promotion creates a new steering record
	// from queued input. Check their durable actors, not just hub receipts.
	assertActor := func(id, kind, ref string) schema.SessionActor {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(stateDir, "mutations", worker.ID()+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var saved struct {
			Journal map[string]struct {
				Actor schema.SessionActor `json:"actor"`
			} `json:"journal"`
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatal(err)
		}
		got, ok := saved.Journal[id]
		want := schema.SessionActor{Kind: kind, ManagerRef: ref, ProjectManager: project && kind == "manager"}
		if !ok || got.Actor != want {
			t.Fatalf("durable mutation %q actor=%+v exists=%v, want %+v", id, got.Actor, ok, want)
		}
		return got.Actor
	}
	actor := assertActor(mutationID, "manager", managerRef)
	queue, _ := worker.ClientMutationProjection()
	managerDrain := appwire.TurnDrainAsSteerParams{Ref: workerRef, ClientMutationID: "manager-drain", ExpectedInstanceID: worker.ID(), ExpectedQueueRevision: queue.Revision, Input: []appwire.InputItem{{Type: "text", Text: "manager drain input"}}}
	if response, err := managerClient.Invoke(ctx, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "drain_queue", DrainQueue: &managerDrain}}); err != nil || response.Control == nil || response.Control.DrainQueue == nil {
		t.Fatalf("manager drain response=%+v err=%v", response, err)
	}
	assertActor("manager-drain", "manager", managerRef)
	queue, _ = worker.ClientMutationProjection()
	humanDrain := appwire.TurnDrainAsSteerParams{Ref: workerRef, ClientMutationID: "human-drain", ExpectedInstanceID: worker.ID(), ExpectedQueueRevision: queue.Revision, Input: []appwire.InputItem{{Type: "text", Text: "human drain input"}}}
	if result, err := worker.AcceptClientMutationDrainAsSteer(humanDrain); err != nil {
		t.Fatalf("human drain: %v", err)
	} else if result.Receipt.Actor.Kind != "" || result.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("human drain receipt changed: %+v", result.Receipt)
	}
	assertActor("human-drain", "human", "")
	for _, id := range []string{"manager-promote", "human-promote"} {
		if _, err := worker.AcceptClientMutationQueue(appwire.TurnQueueParams{Ref: workerRef, ClientMutationID: "queue-" + id, ExpectedInstanceID: worker.ID(), Input: []appwire.InputItem{{Type: "text", Text: id}}}); err != nil {
			t.Fatalf("seed queue for %s: %v", id, err)
		}
		queue, _ = worker.ClientMutationProjection()
		promote := appwire.TurnPromoteQueuedAsSteerParams{Ref: workerRef, ClientMutationID: id, ExpectedInstanceID: worker.ID(), ExpectedEntryID: queue.IDs[0]}
		if id == "manager-promote" {
			if response, err := managerClient.Invoke(ctx, appwire.SessionOperationRequest{Control: &appwire.SessionControlRequest{Action: "promote_queued", PromoteQueued: &promote}}); err != nil || response.Control == nil || response.Control.PromoteQueued == nil {
				t.Fatalf("manager promote response=%+v err=%v", response, err)
			}
			assertActor(id, "manager", managerRef)
		} else {
			if result, err := worker.AcceptClientMutationPromoteQueuedAsSteer(promote); err != nil {
				t.Fatalf("human promote: %v", err)
			} else if result.Receipt.Actor.Kind != "" || result.Receipt.Disposition != appwire.MutationDispositionApplied {
				t.Fatalf("human promote receipt changed: %+v", result.Receipt)
			}
			assertActor(id, "human", "")
		}
	}
	const childID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{ID: childID, ParentSessionID: worker.ID(), EnvInfo: schema.EnvironmentInfo{WorkingDir: workDir}}); err != nil {
		t.Fatal(err)
	}
	beforeChildWrite, err := os.ReadFile(filepath.Join(stateDir, "mutations", worker.ID()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := managerClient.Invoke(ctx, appwire.SessionOperationRequest{Start: &appwire.TurnStartParams{
		Ref: "local:" + childID, ClientMutationID: "unsupported-child", ExpectedInstanceID: worker.ID(), Input: []appwire.InputItem{{Type: "text", Text: "do not deliver to parent"}},
	}}); err == nil {
		t.Fatal("unsupported descendant write was accepted")
	}
	afterChildWrite, err := os.ReadFile(filepath.Join(stateDir, "mutations", worker.ID()+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeChildWrite, afterChildWrite) {
		t.Fatal("rejected descendant input altered the parent's durable mutations")
	}
	items, _ := apptranscript.ProjectTurnParts("turn_1", 0, schema.Turn{Kind: schema.TurnUserInput, Actor: &actor}, apptranscript.NewToolCallRegistry(), nil, nil)
	if len(items) != 1 || items[0].Actor == nil || items[0].Actor.ManagerRef != managerRef || items[0].Actor.ProjectManager != project {
		t.Fatalf("rendered transcript actor=%+v, want caller %q, not target %q", items, managerRef, workerRef)
	}
}

func TestSessionSpawnRequiresBoundCaller(t *testing.T) {
	caller := appwire.ManagerView{Ref: "local:parent", InstanceID: "first", Manager: true}
	req := appwire.SessionOperationRequest{Spawn: &appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{
		t.Context(),
		context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller.Ref, InstanceID: "replaced", BindingID: "bound"}),
	} {
		_, err := (&sessionOperations{}).Invoke(ctx, caller, req)
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
			t.Fatalf("unbound spawn: %v", err)
		}
	}
}

func TestSessionSpawnRequiresLiveGrant(t *testing.T) {
	binding := appwire.SessionBinding{Ref: "local:parent", InstanceID: "first", BindingID: "bound"}
	req := appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}
	for _, tc := range []struct {
		name   string
		change func(*appwire.EvenerThread)
	}{
		{"disabled", func(e *appwire.EvenerThread) { e.SessionSpawning = false }},
		{"manager without grant", func(e *appwire.EvenerThread) { e.Manager, e.SessionSpawning = true, false }},
		{"different session", func(e *appwire.EvenerThread) { e.Ref = "local:other" }},
		{"replaced", func(e *appwire.EvenerThread) { e.InstanceID = "second" }},
		{"delegate", func(e *appwire.EvenerThread) { e.ParentRef = "local:owner" }},
		{"foreign harness", func(e *appwire.EvenerThread) { e.Harness = "pi" }},
		{"unknown access", func(e *appwire.EvenerThread) { e.Access = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := appwire.Thread{CWD: t.TempDir(), ModelProvider: "example/model", Evener: appwire.EvenerThread{
				Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Access: appwire.SessionAccess("off", nil),
			}}
			tc.change(&parent.Evener)
			if _, err := sessionSpawnParams(binding, parent, req); err == nil {
				t.Fatal("start permitted")
			}
		})
	}
}

func sessionSpawnStarter(t *testing.T) (context.Context, appwire.SessionBinding) {
	binding := appwire.SessionBinding{Ref: "local:parent", InstanceID: "first", BindingID: "bound"}
	ctx := context.WithValue(t.Context(), sessionStarterKey{}, appwire.SessionActorProof{
		CallerRef: binding.Ref,
		Actor:     appwire.SessionActor{Kind: "agent", AgentSessionID: binding.InstanceID},
	})
	return ctx, binding
}

func TestSessionSpawnSandbox(t *testing.T) {
	ctx, binding := sessionSpawnStarter(t)
	req := appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}
	for _, tc := range []struct {
		name, parent, host string
		parentNet, hostNet *bool
		want               string
		wantNet            bool
	}{
		{"host tightened", "off", "read-only", nil, nil, "read-only", true},
		{"parent stricter, host offline", "read-only", "workspace-write", nil, new(false), "read-only", false},
		{"host stricter, parent offline", "workspace-write", "restricted", new(false), new(true), "restricted", false},
		{"incomparable", "restricted", "read-only", nil, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := appwire.Thread{CWD: t.TempDir(), ModelProvider: "gpt-5", Evener: appwire.EvenerThread{
				Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Profile: "openai",
				Access: appwire.SessionAccess(tc.parent, tc.parentNet),
			}}
			params, err := sessionSpawnParams(binding, parent, req)
			if err != nil {
				t.Fatal(err)
			}
			cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir(), Spawner: &fakeRPCSpawner{}}
			paths, err := launchconfig.PathsFor(cfg.LaunchConfigRoot, parent.CWD)
			if err != nil {
				t.Fatal(err)
			}
			if err := launchconfig.SaveLayer(paths.Global, launchconfig.Layer{Sandbox: tc.host, SandboxNet: tc.hostNet}); err != nil {
				t.Fatal(err)
			}
			plan, err := prepareLocalSpawn(ctx, cfg, params)
			if tc.want == "" {
				wire, _ := wireErrorData(t, err)
				if wire.Code != appwire.CodeInvalidParams {
					t.Fatalf("refusal code = %d, want %d", wire.Code, appwire.CodeInvalidParams)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			eff := plan.resolved.Effective
			if got := appwire.SessionAccess(eff.Sandbox, eff.SandboxNet); got.Sandbox != tc.want || got.Network != tc.wantNet {
				t.Fatalf("child access = %+v, want sandbox %q, network %t", got, tc.want, tc.wantNet)
			}
		})
	}
}

func TestSessionSpawnIndependentTask(t *testing.T) {
	binding := appwire.SessionBinding{Ref: "local:parent", InstanceID: "first", BindingID: "bound"}
	parent := appwire.Thread{CWD: t.TempDir(), ModelProvider: "example/model", Evener: appwire.EvenerThread{
		Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Manager: true,
		Access: appwire.SessionAccess("read-only", new(false)), NonInteractive: true, DisableMemory: true,
		ReasoningEffort: "high", Profile: "provider",
	}}
	req := appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}
	start := func() appwire.ThreadStartParams {
		t.Helper()
		p, err := sessionSpawnParams(binding, parent, req)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := start()
	if p.Manager || p.Source != "" || p.Harness != "" || p.CWD != parent.CWD || p.Model != "provider/example/model" || p.Profile != "" || p.ReasoningEffort != "high" || len(p.Input) != 1 || p.Input[0].Type != "text" || p.Input[0].Text != req.Task {
		t.Fatalf("unexpected child: %+v", p)
	}
	o := p.LaunchOverrides
	if o == nil || o.SessionSpawning != nil || o.Sandbox != "read-only" || o.SandboxNet == nil || *o.SandboxNet || o.MemoryEnabled == nil || *o.MemoryEnabled || o.NonInteractive == nil || !*o.NonInteractive {
		t.Fatalf("child overrides: %+v", o)
	}
	parent.Evener.Manager = false
	binding.BindingID = "reconnected"
	if p.ClientMutationID == "" || p.ClientMutationID == req.ClientMutationID || start().ClientMutationID != p.ClientMutationID {
		t.Fatal("creation key not stable across reconnect")
	}
	binding.Ref, parent.Evener.Ref = "local:other", "local:other"
	if start().ClientMutationID == p.ClientMutationID {
		t.Fatal("sessions share creation key")
	}
}

func TestLaunchController_SessionSpawningDefaultAndGlobalRoundtrip(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	ctx := context.Background()
	off := false

	fresh, err := c.GetLayer(ctx, appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
	if err != nil {
		t.Fatalf("GetLayer fresh: %v", err)
	}
	if fresh.SessionSpawning != nil {
		t.Fatalf("fresh global SessionSpawning = %v, want unset", *fresh.SessionSpawning)
	}
	if got := rawSessionSpawning(t, fresh); got != "" {
		t.Fatalf("fresh global wire sessionSpawning = %q, want omitted", got)
	}

	resolved, err := c.Resolve(ctx, appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve fresh: %v", err)
	}
	if resolved.Effective.SessionSpawning == nil || *resolved.Effective.SessionSpawning {
		t.Fatalf("fresh Effective.SessionSpawning = %v, want builtin false", resolved.Effective.SessionSpawning)
	}
	if got := resolved.Provenance[launchconfig.SessionSpawningField]; got != string(launchconfig.LayerBuiltin) {
		t.Fatalf("fresh provenance = %q, want builtin", got)
	}

	saved, err := c.SetLayer(ctx, appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &off},
	})
	if err != nil {
		t.Fatalf("SetLayer explicit false: %v", err)
	}
	if saved.Effective.SessionSpawning == nil || *saved.Effective.SessionSpawning {
		t.Fatalf("saved Effective.SessionSpawning = %v, want explicit false", saved.Effective.SessionSpawning)
	}
	if got := saved.Provenance[launchconfig.SessionSpawningField]; got != string(launchconfig.LayerGlobal) {
		t.Fatalf("saved provenance = %q, want global", got)
	}

	got, err := c.GetLayer(ctx, appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
	if err != nil {
		t.Fatalf("GetLayer after save: %v", err)
	}
	if got.SessionSpawning == nil || *got.SessionSpawning {
		t.Fatalf("loaded global SessionSpawning = %v, want explicit false", got.SessionSpawning)
	}
	if raw := rawSessionSpawning(t, got); raw != "false" {
		t.Fatalf("loaded global wire sessionSpawning = %q, want false", raw)
	}
}

func rawSessionSpawning(t *testing.T, layer appwire.LaunchConfigLayer) string {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(testRawJSON(t, layer), &fields); err != nil {
		t.Fatalf("decode launch layer: %v", err)
	}
	return string(fields["sessionSpawning"])
}

func TestLaunchController_SessionSpawningRejectsProjectLayer(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	paths, err := launchconfig.PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	on, off := true, false
	for _, value := range []*bool{&on, &off} {
		_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
			CWD: cwd, Layer: "project",
			Config: appwire.LaunchConfigLayer{SessionSpawning: value},
		})
		if !errors.Is(err, errSessionSpawningScope) {
			t.Fatalf("value %v: SetLayer error = %v, want scope rejection", *value, err)
		}
		if _, statErr := os.Stat(paths.ProjectFile); !os.IsNotExist(statErr) {
			t.Fatalf("value %v: project layer was persisted, stat error = %v", *value, statErr)
		}
	}
}

func TestBuildSpawnArgsSessionSpawning(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name    string
		harness string
		value   *bool
		want    bool
	}{
		{name: "native enabled", value: &on, want: true},
		{name: "native disabled", value: &off, want: false},
		{name: "acp enabled", harness: "pi", value: &on, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := buildSpawnArgs(hubcore.SpawnRequest{
				ACPHarness: tc.harness,
				Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{SessionSpawning: tc.value}},
			})
			if got := slices.Contains(args, "--session-spawning"); got != tc.want {
				t.Fatalf("args = %v, --session-spawning present = %v, want %v", args, got, tc.want)
			}
		})
	}
}

func TestBuildResumeArgsSessionSpawning(t *testing.T) {
	on := true
	for _, layer := range []launchconfig.LayerName{launchconfig.LayerGlobal, launchconfig.LayerLaunch, ""} {
		args := buildResumeArgs(hubcore.ResumeRequest{
			SessionID: "sess",
			Resolved: launchconfig.Resolved{
				Effective:  launchconfig.Layer{SessionSpawning: &on},
				Provenance: map[string]launchconfig.LayerName{launchconfig.SessionSpawningField: layer},
			},
		})
		if slices.Contains(args, "--session-spawning") {
			t.Fatalf("layer %q: session-spawning leaked into resume args: %v", layer, args)
		}
	}

	launchRoot := t.TempDir()
	cwd := t.TempDir()
	c := newHubLaunchController(launchRoot, false)
	saved, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{SessionSpawning: &on},
	})
	if err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	if saved.Effective.SessionSpawning == nil || !*saved.Effective.SessionSpawning {
		t.Fatalf("saved global SessionSpawning = %v, want true", saved.Effective.SessionSpawning)
	}
	past := hubcore.NewPastIndex("")
	id := identifier.MustNewSessionID()
	past.SeedForTest([]schema.SessionMeta{{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-test",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: cwd},
	}})
	req, err := resumeRequestForConfig(hubcore.WebConfig{Past: past, LaunchConfigRoot: launchRoot}, id)
	if err != nil {
		t.Fatalf("resumeRequestForConfig: %v", err)
	}
	// The resumed daemon restores the session's saved state, so the current
	// global default must not be injected as a fresh launch layer.
	if req.Resolved.Effective.SessionSpawning != nil {
		t.Fatalf("resume Resolved.SessionSpawning = %v, want nil", req.Resolved.Effective.SessionSpawning)
	}
	if args := buildResumeArgs(req); slices.Contains(args, "--session-spawning") {
		t.Fatalf("resume argv %v, want no session-spawning token", args)
	}
}
