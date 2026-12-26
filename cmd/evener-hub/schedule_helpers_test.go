package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	daemonserver "primeradiant.com/evener/server"
)

// scheduleScriptedProvider is a deterministic LLM provider adapter for hub
// schedule adapter and RPC tests. Every non-namer model call invokes handler.
type scheduleScriptedProvider struct {
	name    string
	mu      sync.Mutex
	calls   []llm.Request
	handler func(ctx context.Context, callIndex int, req llm.Request) (llm.Response, error)
}

func newScheduleTestDaemon(t *testing.T, stateDir, workDir string, nonInteractive bool, prov *scheduleScriptedProvider) *scheduleTestDaemon {
	t.Helper()
	if prov == nil {
		prov = &scheduleScriptedProvider{}
	}
	return wrapScheduleTestDaemon(t, stateDir, workDir, prov, newScheduleTestSession(t, stateDir, workDir, nonInteractive, prov))
}

func wrapScheduleTestDaemon(t *testing.T, stateDir, workDir string, prov *scheduleScriptedProvider, sess *agent.Session) *scheduleTestDaemon {
	t.Helper()
	ref := appwire.LocalRef(sess.ID()).String()
	daemon := daemonserver.NewServer(daemonserver.ServerConfig{HubToken: "schedule-test-token"})
	identity, err := daemonserver.PrepareAppIdentityForRef("local", sess.ID(), ref, sess.TranscriptPath())
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef: %v", err)
	}
	daemon.ReplaceAppIdentity(identity, nil)
	daemon.UpdateSessionInfo(sess.ID(), "openai/gpt-5.2", "openai")
	daemon.SetState("idle")
	daemon.SetWorkingDir(workDir)

	env := &scheduleDaemonEnvelopeSource{sess: sess}
	daemon.SetThreadEnvelopeSource(env)
	daemon.RefreshThreadEnvelope()
	daemon.WireTranscriptHistory(sess)
	sess.SetExecutionStartedFunc(daemon.SetProcessingTurn)

	loopCtx, stopLoop := context.WithCancel(context.Background())
	td := &scheduleTestDaemon{
		t:        t,
		ref:      ref,
		stateDir: stateDir,
		workDir:  workDir,
		provider: prov,
		daemon:   daemon,
		envelope: env,
		sess:     sess,
		wake:     make(chan struct{}, 8),
		stopLoop: stopLoop,
		loopDone: make(chan struct{}),
	}
	td.bridgeEvents(sess)

	daemon.SetRetrySafeTurnFunctions(daemonserver.RetrySafeTurnFunctions{
		Start: func(params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			td.startCalls.Add(1)
			resp, err := td.currentSession().AcceptClientMutationStart(params)
			if err == nil {
				td.signalWake()
			}
			return resp, err
		},
		StartAs: func(params appwire.TurnStartParams, actor schema.SessionActor) (appwire.TurnStartResponse, error) {
			td.startCalls.Add(1)
			resp, err := td.currentSession().AcceptClientMutationStartAs(params, actor)
			if err == nil {
				td.signalWake()
			}
			return resp, err
		},
		Interrupt: func(waitCtx context.Context, params appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			return td.currentSession().InterruptClientMutation(waitCtx, params, td.cancelAndWaitRunner)
		},
	})
	daemon.SetClientMutationStatusFunc(func(ids []string) []appwire.MutationReceipt {
		return td.currentSession().ClientMutationStatus(ids)
	})

	httpSrv := httptest.NewServer(http.HandlerFunc(daemon.AppServer().ServeWebSocket))
	td.httpSrv = httpSrv
	td.entry = rendezvous.Entry{
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     httpSrv.URL,
		SourceID:     appwire.LocalSourceID,
		ThreadID:     sess.ID(),
		SessionID:    sess.ID(),
		WorkspaceRef: ref,
		InstanceID:   sess.ID(),
		HubToken:     "schedule-test-token",
		WorkingDir:   workDir,
		StateDir:     stateDir,
	}

	go td.runServeLoop(loopCtx)

	t.Cleanup(func() {
		td.close()
	})
	return td
}

func newScheduleTestSession(t *testing.T, stateDir, workDir string, nonInteractive bool, prov *scheduleScriptedProvider) *agent.Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(prov)
	sess, err := agent.NewSession(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		agent.SessionConfig{
			StateDir:       stateDir,
			Sandbox:        "off",
			NonInteractive: nonInteractive,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(provider.EmbeddedRegistry(), ref)
			},
		},
	)
	if err != nil {
		t.Fatalf("agent.NewSession: %v", err)
	}
	return sess
}

// scheduleRPCWebFixture is the one hub fixture shared by the adapter, RPC, and
// integration schedule tests: a real WebServer wired to an in-process local
// source backed by scheduleTestSpawner.
type scheduleRPCWebFixture struct {
	hubStateRoot string
	workDir      string
	launchRoot   string
	spawner      *scheduleTestSpawner
	localSource  *appsource.LocalDaemonSource
	web          *WebServer
	dial         func() *appwire.Client
	client       *appwire.Client
	adapter      *hubScheduleAdapter
	service      *schedule.Service
}

func newScheduleRPCWebFixture(t *testing.T, prov *scheduleScriptedProvider) *scheduleRPCWebFixture {
	t.Helper()
	root := t.TempDir()
	f := &scheduleRPCWebFixture{
		hubStateRoot: filepath.Join(root, "hub"),
		workDir:      filepath.Join(root, "work"),
		launchRoot:   filepath.Join(root, "launch"),
	}
	stateDir := filepath.Join(root, "projects", "proj-rpc-0123456789")
	runDir := filepath.Join(root, "run")
	for _, dir := range []string{f.hubStateRoot, stateDir, f.workDir, f.launchRoot, runDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if prov == nil {
		prov = &scheduleScriptedProvider{}
	}
	f.spawner = &scheduleTestSpawner{t: t, stateDir: stateDir, provider: prov}
	localSrc := appsource.NewLocalDaemonSourceWithEntries(appwire.LocalSourceID, f.spawner.localEntries, &http.Client{})
	roster := hubcore.NewRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()
	cfg := hubcore.WebConfig{
		HubID:            "hub-schedule-test",
		HubStateRoot:     f.hubStateRoot,
		LaunchConfigRoot: f.launchRoot,
		StateDir:         filepath.Join(root, "projects"),
		Past:             hubcore.NewPastIndex(filepath.Join(root, "projects", "*")),
		Roster:           roster,
		Spawner:          f.spawner,
	}
	// Wire our in-process local source into the hub server built by NewWebServer.
	srv, w := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(srv.Close)
	w.sources.Add(localSrc)
	f.web, f.adapter, f.service, f.localSource = w, w.schedules.adapter, w.schedules.service, localSrc
	f.dial = func() *appwire.Client {
		t.Helper()
		c := dialHubRPCInitialized(t, srv)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	f.client = f.dial()
	return f
}

// scheduleBoundedContext gives one wait or test phase fresh time up to the
// shared testwait ceiling, rooted in t.Context so an earlier per-test timeout
// cannot shorten it. A wait creates it once so every poll sees only the time
// left until that wait's absolute deadline.
func scheduleBoundedContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithTimeout(t.Context(), testwait.Budget(t))
}

func scheduleAskUserResponse(callID, question string) llm.Response {
	args, _ := json.Marshal(map[string]any{
		"questions": []any{
			map[string]any{
				"question": question,
				"options": []any{
					map[string]any{"label": "Yes", "description": "Go"},
					map[string]any{"label": "No", "description": "Stop"},
				},
			},
		},
	})
	return llm.Response{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: callID, Name: "ask_user", Arguments: args},
			}},
		},
	}
}
