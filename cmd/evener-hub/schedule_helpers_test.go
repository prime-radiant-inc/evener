package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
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

func (p *scheduleScriptedProvider) Name() string {
	if p.name != "" {
		return p.name
	}
	return "openai"
}

func (p *scheduleScriptedProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (p *scheduleScriptedProvider) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	// Background session namer calls carry no tools; answer deterministically
	// without counting them as session turn requests.
	if len(req.Tools) == 0 {
		return llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: `{"name":"Scheduled Test"}`}},
			},
		}, nil
	}
	p.mu.Lock()
	idx := len(p.calls)
	p.calls = append(p.calls, req)
	fn := p.handler
	p.mu.Unlock()
	if fn == nil {
		return activityRelayTool("communicate", map[string]any{"content": "ok", "next": "send_and_end_turn"}), nil
	}
	return fn(ctx, idx, req)
}

func (p *scheduleScriptedProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

// scheduleDaemonEnvelopeSource mirrors cmd/evener/serve_status.go's live
// envelope source over a real agent.Session so Thread.Evener reports real
// AskPending, PendingQuestion, AwaitingAnswer, and PendingEscalations.
type scheduleDaemonEnvelopeSource struct {
	mu   sync.RWMutex
	sess *agent.Session
}

func (s *scheduleDaemonEnvelopeSource) current() *agent.Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sess
}

func (s *scheduleDaemonEnvelopeSource) setSession(sess *agent.Session) {
	s.mu.Lock()
	s.sess = sess
	s.mu.Unlock()
}

func (s *scheduleDaemonEnvelopeSource) LatestExecutionTurnID() string {
	return s.current().LatestExecutionTurnID()
}

func (s *scheduleDaemonEnvelopeSource) ContextStatus() (daemonserver.ContextMetrics, float64) {
	return daemonserver.ContextMetrics{}, 0
}

func (s *scheduleDaemonEnvelopeSource) DetailedStatus() daemonserver.DetailedStatus {
	return daemonserver.DetailedStatus{}
}

func (s *scheduleDaemonEnvelopeSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return s.current().ClientMutationProjectionSnapshot()
}

func (s *scheduleDaemonEnvelopeSource) TaskAggregate() *appwire.TaskAggregate { return nil }

func (s *scheduleDaemonEnvelopeSource) WorkMetrics() (int64, *appwire.EvenerUsage, int64) {
	return 0, nil, 0
}

func (s *scheduleDaemonEnvelopeSource) FailedToolCalls() (int, bool) { return 0, false }

func (s *scheduleDaemonEnvelopeSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return s.current().PendingAskSnapshot()
}

func (s *scheduleDaemonEnvelopeSource) AwaitingAnswerState() (bool, string) {
	return s.current().AwaitingAnswerState()
}

func (s *scheduleDaemonEnvelopeSource) RestingFailure() *appwire.ThreadFailure {
	return s.current().RestingFailure()
}

func (s *scheduleDaemonEnvelopeSource) PendingEscalations() []appwire.SandboxEscalationRequested {
	return nil
}

func (s *scheduleDaemonEnvelopeSource) ReasoningInfo() (string, []string, bool, string) {
	return "", nil, false, ""
}

func (s *scheduleDaemonEnvelopeSource) VisionModel() string { return "" }

func (s *scheduleDaemonEnvelopeSource) SessionMeta() schema.SessionMeta { return schema.SessionMeta{} }

// scheduleTestDaemon runs a real agent.Session inside a real daemonserver.Server
// served over httptest.Server, executing StartTurn and Interrupt mutations via
// ProcessClientMutationStart just like `evener serve`.
type scheduleTestDaemon struct {
	t          *testing.T
	ref        string
	stateDir   string
	workDir    string
	provider   *scheduleScriptedProvider
	daemon     *daemonserver.Server
	httpSrv    *httptest.Server
	envelope   *scheduleDaemonEnvelopeSource
	entry      rendezvous.Entry
	startCalls atomic.Int32

	closeOnce  sync.Once
	mu         sync.Mutex
	sess       *agent.Session
	cancelTurn context.CancelFunc
	turnDone   chan struct{}
	wake       chan struct{}
	stopLoop   context.CancelFunc
	loopDone   chan struct{}
}

func (d *scheduleTestDaemon) currentSession() *agent.Session {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sess
}

func (d *scheduleTestDaemon) signalWake() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *scheduleTestDaemon) cancelAndWaitRunner() {
	d.mu.Lock()
	cancel := d.cancelTurn
	done := d.turnDone
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (d *scheduleTestDaemon) runServeLoop(ctx context.Context) {
	defer close(d.loopDone)
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			for {
				if ctx.Err() != nil {
					return
				}
				sess := d.currentSession()
				turnCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				d.mu.Lock()
				d.cancelTurn = cancel
				d.turnDone = done
				d.mu.Unlock()

				_, processed, _ := sess.ProcessClientMutationStart(turnCtx, func(_ string, phase agent.ClientMutationStartPhase) {
					if phase == agent.ClientMutationStartClaimed {
						d.daemon.SetProcessing(true)
					}
				})
				cancel()
				d.daemon.SetProcessing(false)
				d.daemon.SetState("idle")
				d.daemon.RefreshThreadEnvelope()
				// Publish the idle projection before the runner-done barrier
				// opens, matching production: an interrupt's wait must not
				// acknowledge until the daemon can answer as idle.
				close(done)
				d.mu.Lock()
				d.cancelTurn = nil
				d.turnDone = nil
				d.mu.Unlock()
				if !processed {
					break
				}
			}
		}
	}
}

// replaceInstance simulates thread/clear replacing the session instance behind
// the same workspace ref while keeping the old session saved on disk.
func (d *scheduleTestDaemon) replaceInstance(t *testing.T) *agent.Session {
	t.Helper()
	d.currentSession().Close()
	next := newScheduleTestSession(t, d.stateDir, d.workDir, false, d.provider)
	d.mu.Lock()
	d.sess = next
	d.mu.Unlock()
	d.envelope.setSession(next)
	identity, err := daemonserver.PrepareAppIdentityForRef("local", next.ID(), d.ref, next.TranscriptPath())
	if err != nil {
		t.Fatalf("PrepareAppIdentityForRef(replacement): %v", err)
	}
	d.daemon.ReplaceAppIdentity(identity, nil)
	d.daemon.UpdateSessionInfo(next.ID(), "openai/gpt-5.2", "openai")
	d.daemon.SetState("idle")
	d.daemon.RefreshThreadEnvelope()
	d.daemon.WireTranscriptHistory(next)
	next.SetExecutionStartedFunc(d.daemon.SetProcessingTurn)
	d.bridgeEvents(next)
	d.entry.ThreadID = next.ID()
	d.entry.SessionID = next.ID()
	d.entry.InstanceID = next.ID()
	return next
}

func (d *scheduleTestDaemon) bridgeEvents(sess *agent.Session) {
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		daemonserver.BridgeEvent(d.daemon, ev, nil)
	}, func() {})
}

func (d *scheduleTestDaemon) close() {
	d.closeOnce.Do(func() {
		d.stopLoop()
		d.cancelAndWaitRunner()
		<-d.loopDone
		d.daemon.Close()
		d.httpSrv.CloseClientConnections()
		d.httpSrv.Close()
		d.currentSession().Close()
	})
}

// scheduleTestSpawner implements hubcore.Spawner in-process: each Spawn creates
// a real scheduleTestDaemon backed by the scripted provider and adds it to the
// hub's live entries so hubThreadStart runs the full spawn -> read -> turn 1
// pipeline end-to-end without exec'ing an external binary.
type scheduleTestSpawner struct {
	t        *testing.T
	stateDir string
	provider *scheduleScriptedProvider

	mu       sync.Mutex
	requests []hubcore.SpawnRequest
	daemons  []*scheduleTestDaemon
}

func (s *scheduleTestSpawner) Spawn(_ context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	nonInteractive := req.Resolved.Effective.NonInteractive != nil && *req.Resolved.Effective.NonInteractive
	td := newScheduleTestDaemon(s.t, s.stateDir, req.WorkingDir, nonInteractive, s.provider)
	s.mu.Lock()
	s.daemons = append(s.daemons, td)
	s.mu.Unlock()
	return td.entry, nil
}

func (s *scheduleTestSpawner) Resume(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
	stateDir := req.StateDir
	if stateDir == "" {
		stateDir = s.stateDir
	}
	meta, err := schema.LoadSessionMeta(stateDir, req.SessionID)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	workDir := req.WorkingDir
	if workDir == "" {
		workDir = meta.EnvInfo.WorkingDir
	}
	client := llm.NewClient()
	client.Register(s.provider)
	restored, err := agent.RestoreSessionFromMetaWithConfig(
		client,
		provider.NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workDir),
		meta,
		agent.RestoreSessionConfig{
			StateDir: stateDir,
			ResolveProfile: func(ref string) (*provider.Profile, error) {
				return provider.Resolve(provider.EmbeddedRegistry(), ref)
			},
		},
	)
	if err != nil {
		return rendezvous.Entry{}, err
	}
	td := wrapScheduleTestDaemon(s.t, stateDir, workDir, s.provider, restored)
	s.mu.Lock()
	s.daemons = append(s.daemons, td)
	s.mu.Unlock()
	return td.entry, nil
}

func (s *scheduleTestSpawner) stopDaemon(sessionID string) {
	s.mu.Lock()
	var target *scheduleTestDaemon
	kept := s.daemons[:0]
	for _, d := range s.daemons {
		if d.entry.SessionID == sessionID || d.entry.ThreadID == sessionID {
			target = d
			continue
		}
		kept = append(kept, d)
	}
	s.daemons = kept
	s.mu.Unlock()
	if target != nil {
		target.close()
	}
}

func (s *scheduleTestSpawner) localEntries() []appsource.LocalDaemonEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]appsource.LocalDaemonEntry, 0, len(s.daemons))
	for _, d := range s.daemons {
		out = append(out, appsource.LocalDaemonEntry{Entry: d.entry, SessionID: d.entry.SessionID})
	}
	return out
}

func (s *scheduleTestSpawner) recordedRequests() []hubcore.SpawnRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *scheduleTestSpawner) addExistingDaemon(d *scheduleTestDaemon) {
	s.mu.Lock()
	s.daemons = append(s.daemons, d)
	s.mu.Unlock()
}

func (f *scheduleRPCWebFixture) schedDir() string { return filepath.Join(f.hubStateRoot, "schedules") }

// writeJob writes a schedule definition TOML file under the fixture's schedules dir.
func (f *scheduleRPCWebFixture) writeJob(t *testing.T, id, toml string) {
	t.Helper()
	dir := f.schedDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *scheduleRPCWebFixture) waitTurnSucceeded(t *testing.T, ref, sessionID, turnID string) {
	t.Helper()
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.Until(t, "turn "+turnID+" completes", func() bool {
		rs, pollErr := f.adapter.PollTurn(waitCtx, ref, sessionID, turnID)
		return pollErr == nil && rs.Status == schedule.StatusSucceeded
	})
}

func (f *scheduleRPCWebFixture) waitIdle(t *testing.T, ref string) schedule.Target {
	t.Helper()
	var idle schedule.Target
	var lastObserved string
	waitCtx, cancelWait := scheduleBoundedContext(t)
	defer cancelWait()
	testwait.UntilSeen(t, "target "+ref+" becomes idle", func() (bool, string) {
		tgt, readErr := f.adapter.ReadTarget(waitCtx, ref, false)
		if readErr == nil && tgt.Exists && !tgt.Busy && tgt.ActiveTurnID == "" {
			idle = tgt
			return true, ""
		}
		seen := fmt.Sprintf("ctxErr=%v readErr=%v exists=%v busy=%v activeTurn=%q pending=%v resumeRequired=%v target=%+v",
			waitCtx.Err(), readErr, tgt.Exists, tgt.Busy, tgt.ActiveTurnID, tgt.PendingTurnIDs, tgt.ResumeRequired, tgt)
		if readErr == nil {
			lastObserved = seen
		} else if lastObserved != "" {
			seen += " lastObserved=" + lastObserved
		}
		return false, seen
	})
	return idle
}

func (f *scheduleRPCWebFixture) startCompletedTurn(t *testing.T, daemon *scheduleTestDaemon, mutID, input string) schedule.TurnResult {
	t.Helper()
	ctx, cancel := scheduleBoundedContext(t)
	defer cancel()
	sessionID := daemon.entry.SessionID
	res, err := f.adapter.StartTurn(ctx, schedule.TurnInput{
		Ref:                daemon.ref,
		ExpectedInstanceID: sessionID,
		ClientMutationID:   mutID,
		Input:              input,
	})
	if err != nil {
		t.Fatalf("StartTurn(%s): %v", mutID, err)
	}
	f.waitTurnSucceeded(t, daemon.ref, sessionID, res.TurnID)
	f.waitIdle(t, daemon.ref)
	return res
}

// addDaemon starts a real scripted daemon under the fixture's local source and
// registers it with the spawner so the hub sees it as a live entry.
func (f *scheduleRPCWebFixture) addDaemon(t *testing.T, nonInteractive bool, prov *scheduleScriptedProvider) *scheduleTestDaemon {
	t.Helper()
	daemon := newScheduleTestDaemon(t, f.spawner.stateDir, f.workDir, nonInteractive, prov)
	f.spawner.addExistingDaemon(daemon)
	return daemon
}
